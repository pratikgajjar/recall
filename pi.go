package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type PiAdapter struct {
	Root string
	// More holds other directories of pi transcripts. pi-subagent keeps each
	// child agent's at subagents/<handle>/session.jsonl, a name without the
	// session id, so Fetch and OpenURL find those by their header.
	More []string
	// batchSessions caps sessions per ingest batch (0 = default). Test-only.
	batchSessions int
}

func (a *PiAdapter) ID() string { return "pi" }
func (a *PiAdapter) Available() bool {
	for _, r := range a.roots() {
		if _, err := os.Stat(r); err == nil {
			return true
		}
	}
	return false
}

func (a *PiAdapter) roots() []string { return append([]string{a.Root}, a.More...) }

// walk visits every .jsonl file under the roots; fn returning filepath.SkipAll
// ends the whole walk.
func (a *PiAdapter) walk(fn func(path string, d fs.DirEntry) error) error {
	for _, root := range a.roots() {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			return fn(path, d)
		})
		if err == filepath.SkipAll {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// find returns the transcript of one session: <ts>_<id>.jsonl, or a
// subagent's session.jsonl whose header names the id.
func (a *PiAdapter) find(sourceID string) string {
	suffix := "_" + sourceID + ".jsonl"
	var found string
	_ = a.walk(func(path string, d fs.DirEntry) error {
		if strings.HasSuffix(d.Name(), suffix) || (d.Name() == "session.jsonl" && piHeaderID(path) == sourceID) {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func piHeaderID(path string) string {
	fh, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer fh.Close()
	line, _ := bufio.NewReader(fh).ReadBytes('\n')
	var ev PiEvent
	if JSONUnmarshal(line, &ev) != nil || ev.Type != "session" {
		return ""
	}
	return ev.ID
}

func (a *PiAdapter) Scan(ctx context.Context, prev string) ([]Session, []Message, string, error) {
	return collectScan(ctx, a, prev)
}

func (a *PiAdapter) ScanStream(ctx context.Context, prev string, emit EmitFunc) error {
	prevMap := parseFileCkpt(prev)
	nextMap := map[string]fileState{}
	be := newBatchEmitter(emit, func() string { return encodeFileCkpt(nextMap) }, a.batchSessions)

	err := a.walk(func(path string, d fs.DirEntry) error {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		st, sErr := d.Info()
		if sErr != nil {
			return nil
		}
		size, mtime := st.Size(), st.ModTime().UnixNano()
		prevSt, ok := prevMap[path]

		if ok && prevSt.Size == size && prevSt.MTime == mtime {
			nextMap[path] = prevSt
			return nil
		}
		if ok && prevSt.SID != "" && size > prevSt.Size && prevSt.Offset <= size {
			if p, e := a.parse(ctx, path, prevSt.Offset, prevSt.Idx, prevSt.SID, true); e == nil {
				nextMap[path] = fileState{Size: size, MTime: mtime, Offset: p.endOffset, Idx: p.nextIdx, SID: prevSt.SID}
				if len(p.msgs) == 0 {
					return nil // grew by non-message lines; nothing new to index
				}
				s := p.session(prevSt.SID)
				s.Append = true
				s.StartedAt, s.Project, s.Title = 0, "", ""
				return be.add(s, p.msgs)
			}
		}

		p, e := a.parse(ctx, path, 0, 0, "", true)
		if e != nil || p.sessID == "" || len(p.msgs) == 0 {
			// Nothing was indexed, so record no SID: growth must re-read in full
			// and create the session, not append to one that does not exist.
			nextMap[path] = fileState{Size: size, MTime: mtime}
			return nil
		}
		nextMap[path] = fileState{Size: size, MTime: mtime, Offset: p.endOffset, Idx: p.nextIdx, SID: p.sessID}
		return be.add(p.session(p.sessID), p.msgs)
	})
	if err != nil {
		return err
	}
	return be.flush()
}

func (a *PiAdapter) Fetch(ctx context.Context, sourceID string) ([]Message, error) {
	found := a.find(sourceID)
	if found == "" {
		return nil, fmt.Errorf("pi session %s not found", sourceID)
	}
	res, err := a.parse(ctx, found, 0, 0, sourceID, false)
	return res.msgs, err
}

func (a *PiAdapter) OpenURL(sourceID string) string { return a.find(sourceID) }

type piParse struct {
	sessID, project    string
	startedAt, endedAt int64
	firstUser          string
	msgs               []Message
	endOffset          int64
	nextIdx            int
	usage              Session // usage fields only; see (piParse).session
}

// session assembles the Session this parse produced, carrying the usage pi
// records on every assistant turn — the same numbers `/usage` reports.
func (p piParse) session(sourceID string) Session {
	s := p.usage
	s.Source, s.SourceID = "pi", sourceID
	s.Project, s.Title = p.project, titleFromPrompt(p.firstUser)
	s.StartedAt, s.EndedAt = p.startedAt, p.endedAt
	s.MsgCount = len(p.msgs)
	return s
}

func (a *PiAdapter) parse(ctx context.Context, path string, startOffset int64, startIdx int, knownSID string, truncate bool) (piParse, error) {
	res := piParse{sessID: knownSID, nextIdx: startIdx}
	fh, err := os.Open(path)
	if err != nil {
		return res, err
	}
	defer fh.Close()
	if startOffset > 0 {
		if _, err := fh.Seek(startOffset, io.SeekStart); err != nil {
			return res, err
		}
	}
	idx := startIdx
	consumed, err := scanLines(ctx, fh, func(line []byte) error {
		var ev PiEvent
		if JSONUnmarshal(line, &ev) != nil {
			return nil
		}
		ts := parseClaudeTime(ev.Timestamp)
		switch ev.Type {
		case "session":
			if ev.ID != "" {
				res.sessID = ev.ID
			}
			if ev.CWD != "" {
				res.project = ev.CWD
			}
			res.startedAt = ts
		case "model_change":
			if ev.ModelID != "" {
				res.usage.Model = ev.ModelID
			}
		case "custom_message":
			// What an extension delivers into the conversation: Slack
			// replies, agent messages, wakeups. Shown ones read as user turns.
			if ev.Display != nil && !*ev.Display {
				return nil
			}
			ev.Message = PiMessage{Role: "user:" + ev.CustomType, Content: ev.Content}
			fallthrough
		case "message":
			if u := ev.Message.Usage; u != nil {
				if ev.Message.Model != "" {
					res.usage.Model = ev.Message.Model
				}
				res.usage.TokensIn += u.Input
				res.usage.TokensOut += u.Output
				res.usage.CacheRead += u.CacheRead
				res.usage.CacheWrite += u.CacheWrite
				res.usage.CostUSD += u.Cost.Total
			}
			text := ev.Message.Text()
			if text == "" {
				return nil
			}
			res.usage.Chars += int64(len(text))
			if ts > res.endedAt {
				res.endedAt = ts
			}
			if res.startedAt == 0 || (ts > 0 && ts < res.startedAt) {
				res.startedAt = ts
			}
			if ev.Message.Role == "user" && res.firstUser == "" && !looksLikeWrapper(text) {
				res.firstUser = text
			}
			if truncate && len(text) > indexTextMax {
				text = text[:indexTextMax]
			}
			res.msgs = append(res.msgs, Message{SourceID: res.sessID, Idx: idx, Role: ev.Message.qualifiedRole(), TS: ts, Text: text})
			idx++
		}
		return nil
	})
	res.endOffset = startOffset + consumed
	res.nextIdx = idx
	for i := range res.msgs {
		if res.msgs[i].SourceID == "" {
			res.msgs[i].SourceID = res.sessID
		}
	}
	return res, err
}

type PiEvent struct {
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	CWD       string    `json:"cwd"`
	Timestamp string    `json:"timestamp"`
	ModelID   string    `json:"modelId"` // on type=model_change
	Message   PiMessage `json:"message"`
	// On type=custom_message: who delivered it, whether pi shows it, and
	// its text in place of a message.
	CustomType string        `json:"customType"`
	Display    *bool         `json:"display"`
	Content    PiMessageBody `json:"content"`
}

type PiMessage struct {
	Role    string        `json:"role"`
	Model   string        `json:"model"`
	Content PiMessageBody `json:"content"`
	Usage   *PiUsage      `json:"usage"`
	// pi names the tool behind every result and flags failures. Both were being
	// dropped, leaving a reader to match results to calls by position.
	ToolName string `json:"toolName"`
	IsError  bool   `json:"isError"`
}

// qualifiedRole tags a tool result with the tool that produced it, and marks
// failures. canonicalRole still sees "tool" in the prefix, so role filtering is
// unaffected.
func (m PiMessage) qualifiedRole() string {
	if m.ToolName == "" {
		return m.Role
	}
	name := m.ToolName
	if m.IsError {
		name += "!err"
	}
	return m.Role + ":" + name
}

// PiUsage is the real per-assistant-message accounting pi writes to the
// session log. Cost is already computed against the model's price sheet.
type PiUsage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	Cost       struct {
		Total float64 `json:"total"`
	} `json:"cost"`
}

type PiMessageBody struct {
	str   string
	parts []PiPart
}

func (b *PiMessageBody) UnmarshalJSON(data []byte) error {
	for i, c := range data {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			return JSONUnmarshal(data[i:], &b.str)
		case '[':
			return JSONUnmarshal(data[i:], &b.parts)
		}
		break
	}
	return nil
}

type PiPart struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Content   PiToolResult    `json:"content"`
	Arguments json.RawMessage `json:"arguments"`
}

type PiToolResult struct {
	str   string
	parts []PiPart
}

func (r *PiToolResult) UnmarshalJSON(data []byte) error {
	for i, c := range data {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			return JSONUnmarshal(data[i:], &r.str)
		case '[':
			return JSONUnmarshal(data[i:], &r.parts)
		}
		break
	}
	return nil
}

func (m PiMessage) Text() string {
	if m.Content.str != "" {
		return m.Content.str
	}
	var b strings.Builder
	for _, p := range m.Content.parts {
		switch p.Type {
		case "text":
			if p.Text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		case "thinking":

		case "toolCall":
			if p.Name == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString("[tool:")
			b.WriteString(p.Name)
			b.WriteByte(']')
			if a := toolCallText(p.Name, p.Arguments); a != "" {
				b.WriteByte(' ')
				b.WriteString(a)
			}
		case "toolResult":
			if s := p.Content.str; s != "" {
				if len(s) > 400 {
					s = clipUTF8(s, 400)
				}
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString("[result] ")
				b.WriteString(s)
			}
			for _, inner := range p.Content.parts {
				if inner.Text == "" {
					continue
				}
				t := inner.Text
				if len(t) > 400 {
					t = clipUTF8(t, 400)
				}
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString("[result] ")
				b.WriteString(t)
			}
		}
	}
	return b.String()
}
