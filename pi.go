package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type PiAdapter struct {
	Root string
	// More holds other directories of pi transcripts. pi-subagent keeps each
	// child agent's at subagents/<handle>/session.jsonl, a name without the
	// session id, so Fetch and OpenURL find those by their header.
	More []string
	// Store is Sova's session store (sova_store.go); nil reads files only.
	Store *sovaStore
	// Copies is where Sova writes a snapshot of each stored session. They lag
	// a running session, so they are read only while Store does not answer.
	Copies string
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

	// Sessions Sova keeps are read from its store, which is current while a
	// run writes them; their files are gone or renamed. Without Sova, the
	// snapshots it left (Copies) are read instead, and every stored
	// checkpoint stays, so nothing read from the store is dropped.
	var listed map[string]storedCount
	var storeErr error
	if a.Store != nil {
		var list []storedCount
		if list, storeErr = a.Store.list(ctx); storeErr == nil {
			listed = make(map[string]storedCount, len(list))
			for _, c := range list {
				listed[c.Session] = c
			}
		}
	}
	storeUp := listed != nil
	wasStored := map[string]bool{}
	for k, v := range prevMap {
		if id, ok := strings.CutPrefix(k, storeCkptPrefix); ok {
			wasStored[id] = true
			if !storeUp {
				nextMap[k] = v
			}
		}
	}
	// A copy indexed in full before recall read the store seeds the store
	// checkpoint: its lines are the session's first entries, so only what
	// came after is read again.
	seeds := map[string]fileState{}

	err := a.walk(func(path string, d fs.DirEntry) error {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		prevSt, ok := prevMap[path]
		isCopy := a.Copies != "" && strings.HasPrefix(path, a.Copies+string(filepath.Separator))
		id := piFileID(d.Name())
		if storeUp && (isCopy || listed[id].Session != "") {
			// Sova's store has this session; the file is a snapshot or stale.
			if ok {
				nextMap[path] = prevSt
				if isCopy && prevSt.SID != "" && !wasStored[prevSt.SID] {
					if seed, sOK := copySeed(path, d, prevSt); sOK {
						seeds[prevSt.SID] = seed
					}
				}
			}
			return nil
		}
		st, sErr := d.Info()
		if sErr != nil {
			return nil
		}
		size, mtime := st.Size(), st.ModTime().UnixNano()

		if ok && prevSt.Size == size && prevSt.MTime == mtime {
			nextMap[path] = prevSt
			return nil
		}
		// Rows of a session read from the store are replaced whole by its
		// file (Sova down, or the session went back to a file): appending
		// at the file's old offset would repeat what the store added.
		replace := wasStored[id] || (prevSt.SID != "" && wasStored[prevSt.SID])
		if replace {
			delete(nextMap, storeCkptPrefix+id)
			delete(nextMap, storeCkptPrefix+prevSt.SID)
		}
		if !replace && ok && prevSt.SID != "" && size > prevSt.Size && prevSt.Offset <= size {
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
		if wasStored[p.sessID] {
			delete(nextMap, storeCkptPrefix+p.sessID)
		}
		nextMap[path] = fileState{Size: size, MTime: mtime, Offset: p.endOffset, Idx: p.nextIdx, SID: p.sessID}
		return be.add(p.session(p.sessID), p.msgs)
	})
	if err != nil {
		return err
	}
	if storeUp {
		if err := a.scanStore(ctx, listed, prevMap, seeds, nextMap, be); err != nil {
			return err
		}
	}
	if err := be.flush(); err != nil {
		return err
	}
	if a.Store != nil && !storeUp && (len(wasStored) > 0 || a.copiesExist()) {
		// Said, not swallowed: stored sessions keep the rows they had, but a
		// running one is not refreshed, and a full pass must not prune.
		return fmt.Errorf("Sova's session store did not answer at %s (%v): stored sessions read from snapshots, not refreshed", a.Store.URL, storeErr)
	}
	return nil
}

func (a *PiAdapter) copiesExist() bool {
	if a.Copies == "" {
		return false
	}
	_, err := os.Stat(a.Copies)
	return err == nil
}

// scanStore indexes what each stored session gained since the last pass.
func (a *PiAdapter) scanStore(ctx context.Context, listed map[string]storedCount, prevMap, seeds, nextMap map[string]fileState, be *batchEmitter) error {
	ids := make([]string, 0, len(listed))
	for id := range listed {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var failed []string
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := listed[id]
		key := storeCkptPrefix + id
		prevSt, ok := prevMap[key]
		if !ok {
			prevSt, ok = seeds[id]
		}
		// Unchanged: as many entries as read through, the newest one the
		// same (0: not known yet, as for a seed).
		if ok && prevSt.Size == c.Entries && prevSt.Offset == c.Entries && (prevSt.MTime == c.At || prevSt.MTime == 0) {
			prevSt.MTime = c.At
			nextMap[key] = prevSt
			continue
		}
		if ok && prevSt.SID != "" && c.Entries > prevSt.Offset {
			r := &storeReader{ctx: ctx, s: a.Store, session: id, next: prevSt.Offset}
			p, err := a.parseFrom(ctx, r, 0, prevSt.Idx, prevSt.SID, true)
			if err != nil {
				failed = append(failed, id)
				nextMap[key] = prevSt
				continue
			}
			nextMap[key] = storeState(c, r.next, p.nextIdx, prevSt.SID)
			if len(p.msgs) == 0 {
				continue
			}
			s := p.session(prevSt.SID)
			s.Append = true
			s.StartedAt, s.Project, s.Title = 0, "", ""
			if err := be.add(s, p.msgs); err != nil {
				return err
			}
			continue
		}
		r := &storeReader{ctx: ctx, s: a.Store, session: id}
		p, err := a.parseFrom(ctx, r, 0, 0, "", true)
		if err != nil {
			failed = append(failed, id)
			if ok {
				nextMap[key] = prevSt
			}
			continue
		}
		if p.sessID == "" || len(p.msgs) == 0 {
			nextMap[key] = storeState(c, r.next, 0, "")
			continue
		}
		nextMap[key] = storeState(c, r.next, p.nextIdx, p.sessID)
		if err := be.add(p.session(p.sessID), p.msgs); err != nil {
			return err
		}
	}
	if len(failed) > 0 {
		if err := be.flush(); err != nil {
			return err
		}
		return fmt.Errorf("Sova's store: %d stored sessions not read (first %s); the next pass retries them", len(failed), failed[0])
	}
	return nil
}

// storeState is a stored session's checkpoint after reading through entry
// next. The newest entry's time marks it unchanged only when the read ended
// where the list said; a run that wrote more meanwhile is read again.
func storeState(c storedCount, next int64, idx int, sid string) fileState {
	at := c.At
	if next != c.Entries {
		at = 0
	}
	return fileState{Size: next, MTime: at, Offset: next, Idx: idx, SID: sid}
}

// copySeed is the store checkpoint a snapshot indexed in full stands for:
// its line count is the number of entries it holds. Only a snapshot unchanged
// since it was indexed qualifies.
func copySeed(path string, d fs.DirEntry, st fileState) (fileState, bool) {
	info, err := d.Info()
	if err != nil || info.Size() != st.Size || info.ModTime().UnixNano() != st.MTime || st.Offset != st.Size {
		return fileState{}, false
	}
	fh, err := os.Open(path)
	if err != nil {
		return fileState{}, false
	}
	defer fh.Close()
	var lines int64
	buf := make([]byte, 1<<20)
	for {
		n, err := fh.Read(buf)
		lines += int64(bytes.Count(buf[:n], []byte{'\n'}))
		if err == io.EOF {
			break
		}
		if err != nil {
			return fileState{}, false
		}
	}
	// MTime 0: the newest entry's time is not known until the list says it.
	return fileState{Size: lines, Offset: lines, Idx: st.Idx, SID: st.SID}, true
}

// piFileID is the session id in a pi transcript's name (<ts>_<id>.jsonl);
// "" for a subagent's session.jsonl.
func piFileID(name string) string {
	stem := strings.TrimSuffix(name, ".jsonl")
	if i := strings.LastIndexByte(stem, '_'); i >= 0 {
		return stem[i+1:]
	}
	return ""
}

func (a *PiAdapter) Fetch(ctx context.Context, sourceID string) ([]Message, error) {
	// A session Sova keeps is current only on its store.
	if a.Store != nil {
		r := &storeReader{ctx: ctx, s: a.Store, session: sourceID}
		if res, err := a.parseFrom(ctx, r, 0, 0, sourceID, false); err == nil && r.stored {
			return res.msgs, nil
		}
	}
	found := a.find(sourceID)
	if found == "" {
		return nil, fmt.Errorf("pi session %s not found", sourceID)
	}
	res, err := a.parse(ctx, found, 0, 0, sourceID, false)
	return res.msgs, err
}

// OpenURL is how to resume the session: `sova open <id>` for one Sova keeps,
// which pi resumes on the store, else its file.
func (a *PiAdapter) OpenURL(sourceID string) string {
	if a.Store.stored(context.Background(), sourceID) {
		return "sova open " + sourceID
	}
	return a.find(sourceID)
}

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
	fh, err := os.Open(path)
	if err != nil {
		return piParse{sessID: knownSID, nextIdx: startIdx}, err
	}
	defer fh.Close()
	if startOffset > 0 {
		if _, err := fh.Seek(startOffset, io.SeekStart); err != nil {
			return piParse{sessID: knownSID, nextIdx: startIdx}, err
		}
	}
	return a.parseFrom(ctx, fh, startOffset, startIdx, knownSID, truncate)
}

// parseFrom reads pi entries as JSONL lines from r, which starts startOffset
// bytes into the transcript: a file, or a stored session's entries.
func (a *PiAdapter) parseFrom(ctx context.Context, r io.Reader, startOffset int64, startIdx int, knownSID string, truncate bool) (piParse, error) {
	res := piParse{sessID: knownSID, nextIdx: startIdx}
	idx := startIdx
	consumed, err := scanLines(ctx, r, func(line []byte) error {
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
