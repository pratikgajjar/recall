package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/pratikgajjar/recall/index"
	"github.com/pratikgajjar/recall/mask"
)

// codexLogName recognises a rollout log and whether it is zstd-compressed.
// Codex writes ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl, and with
// local_thread_store_compression = true it rewrites them to rollout-*.jsonl.zst
// in place — the whole history, not just new sessions. An adapter that only
// matched ".jsonl" would therefore see 13 sessions on a machine that has 16,388,
// and `--prune` would then delete the 16,375 it could not read.
func codexLogName(name string) (compressed, ok bool) {
	if !strings.HasPrefix(name, "rollout-") {
		return false, false
	}
	switch {
	case strings.HasSuffix(name, ".jsonl.zst"):
		return true, true
	case strings.HasSuffix(name, ".jsonl"):
		return false, true
	}
	return false, false
}

type CodexAdapter struct {
	Root string
	// More holds other directories of rollouts: ~/.codex/archived_sessions,
	// where `codex` moves a session it archives. One source over both keeps
	// a moved session at its codex:<id> key instead of indexing it twice.
	More []string
	// batchSessions caps sessions per ingest batch (0 = default). Test-only.
	batchSessions int
}

func (a *CodexAdapter) ID() string { return "codex" }

func (a *CodexAdapter) roots() []string { return append([]string{a.Root}, a.More...) }

// walk visits every file under the roots; fn returning io.EOF ends the walk.
func (a *CodexAdapter) walk(fn fs.WalkDirFunc) error {
	for _, root := range a.roots() {
		if err := filepath.WalkDir(root, fn); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
	return nil
}
func (a *CodexAdapter) Available() bool {
	for _, r := range a.roots() {
		if _, err := os.Stat(r); err == nil {
			return true
		}
	}
	return false
}

func (a *CodexAdapter) Scan(ctx context.Context, prev string) ([]Session, []Message, string, error) {
	return collectScan(ctx, a, prev)
}

func (a *CodexAdapter) ScanStream(ctx context.Context, prev string, emit EmitFunc) error {
	prevMap := parseFileCkpt(prev)
	if _, ok := prevMap[ownIDs]; !ok {
		if err := a.dropMisfiled(ctx, prevMap); err != nil {
			return err
		}
	}
	nextMap := map[string]fileState{ownIDs: {}}
	be := newBatchEmitter(emit, func() string { return encodeFileCkpt(nextMap) }, a.batchSessions)

	logs := newSessionLogs(be, prevMap, nextMap, func(path string) (logRead, error) { return a.readWhole(ctx, path) })

	err := scanTwice(func(fn func(string, fs.DirEntry) error) error {
		return a.walk(func(path string, d fs.DirEntry, err error) error {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			if err != nil || d.IsDir() {
				return nil
			}
			return fn(path, d)
		})
	}, func(path string, d fs.DirEntry) error {
		return a.scanFile(ctx, path, d, logs)
	})
	if err != nil {
		return err
	}
	return logs.finish()
}

// scanFile indexes one rollout the walk listed.
func (a *CodexAdapter) scanFile(ctx context.Context, path string, d fs.DirEntry, logs *sessionLogs) error {
	compressed, isLog := codexLogName(d.Name())
	if !isLog {
		return nil
	}
	st, statErr := d.Info()
	if statErr != nil {
		return errMoved
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()
	prevSt, ok := logs.state(path)

	if ok && prevSt.Size == size && prevSt.MTime == mtime {
		logs.next[path] = prevSt
		return nil
	}
	// A compressed log cannot be resumed at a byte offset: the offset is in
	// the decompressed stream, not in the file. Changed .zst files are
	// reparsed in full; the size+mtime check above still skips them when
	// they have not changed.
	if !compressed && ok && prevSt.SID != "" && size > prevSt.Size && prevSt.Offset <= size {
		if p, e := a.parse(ctx, path, prevSt.Offset, prevSt.Idx, prevSt.SID, true); e == nil {
			s := p.session(prevSt.SID)
			s.Append = true
			s.StartedAt, s.Project, s.Title = 0, "", ""
			return logs.append(path, fileState{Size: size, MTime: mtime, Offset: p.endOffset, Idx: p.nextIdx, SID: prevSt.SID}, s, p.msgs)
		}
	}
	return logs.replace(path)
}

// ownIDs, a key no path can be, marks a checkpoint made since dropMisfiled ran.
// An older recall, which can misfile a log again, writes one without it.
const ownIDs = "own-ids"

// dropMisfiled forgets the state of every log of a session that can hold a
// fork's messages. Up to v0.15.2 a fork's log was indexed under its parent's
// id. The fork's own state shows that, but it can be missing: v0.15.1 and older
// forgot an archived or compressed log, no version keeps a damaged one's, and
// a stopped scan loses those it did not reach. So the headers of the logs on
// disk count too: each after the first names a session the log was filed under.
func (a *CodexAdapter) dropMisfiled(ctx context.Context, prev map[string]fileState) error {
	bad := map[string]bool{}
	for p, st := range prev {
		if st.SID != "" && !nameHolds(p, st.SID) {
			bad[st.SID] = true
		}
	}
	if len(prev) > 0 {
		if err := a.walk(func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return ctx.Err()
			}
			if _, ok := codexLogName(d.Name()); ok {
				for _, id := range repeatedHeaders(ctx, path) {
					bad[id] = true
				}
			}
			return ctx.Err()
		}); err != nil {
			return err
		}
	}
	maps.DeleteFunc(prev, func(_ string, st fileState) bool { return bad[st.SID] })
	return nil
}

// repeatedHeaders lists the ids, but the log's own, in the headers a log holds
// before its first message.
func repeatedHeaders(ctx context.Context, path string) []string {
	src, done, err := openLog(path, 0)
	if err != nil {
		return nil
	}
	defer done()
	own, ids := "", []string(nil)
	_, _ = scanLines(ctx, src, func(line []byte) error {
		var ev CodexEvent
		if JSONUnmarshal(line, &ev) != nil {
			return nil
		}
		switch id := ev.Payload.ID; {
		case ev.Type == "response_item":
			return io.EOF
		case ev.Type != "session_meta" || id == "" || id == own:
		case own == "":
			own = id
		default:
			ids = append(ids, id)
		}
		return nil
	})
	return ids
}

func nameHolds(path, sid string) bool { return strings.Contains(logName(path), sid) }

// readWhole reads a rollout from its start.
func (a *CodexAdapter) readWhole(ctx context.Context, path string) (logRead, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return logRead{path: path}, err
	}
	p, err := a.parse(ctx, path, 0, 0, "", true)
	r := logRead{path: path, sess: p.session(p.sessID), msgs: p.msgs,
		st: fileState{Size: st.Size(), MTime: st.ModTime().UnixNano(), Offset: p.endOffset, Idx: p.nextIdx, SID: p.sessID}}
	if zstLog(path) {
		r.st.Offset = 0 // an offset into the stream is not one into the file
	}
	return r, err
}

func (a *CodexAdapter) Fetch(ctx context.Context, sourceID string) ([]Message, error) {
	suffix := sourceID + ".jsonl"
	var found string
	_ = a.walk(func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), suffix) || strings.HasSuffix(d.Name(), suffix+".zst") {
			found = path
			return io.EOF
		}
		return nil
	})
	if found == "" {
		return nil, fmt.Errorf("codex session %s not found", sourceID)
	}
	res, err := a.parse(ctx, found, 0, 0, sourceID, false)
	if err != nil && zstDamaged(err) && len(res.msgs) > 0 {
		return res.msgs, nil // what decoded, as the index has it
	}
	return res.msgs, err
}

func (a *CodexAdapter) OpenURL(sourceID string) string {
	return "codex resume " + sourceID
}

type codexParse struct {
	sessID, project    string
	startedAt, endedAt int64
	firstUser          string
	msgs               []Message
	endOffset          int64
	nextIdx            int
	usage              Session // usage fields only; see (codexParse).session
}

func (p codexParse) session(sourceID string) Session {
	s := p.usage
	s.Source, s.SourceID = "codex", sourceID
	s.Project, s.Title = p.project, index.TitleFromPrompt(p.firstUser)
	s.StartedAt, s.EndedAt = p.startedAt, p.endedAt
	s.MsgCount = len(p.msgs)
	return s
}

func (a *CodexAdapter) parse(ctx context.Context, path string, startOffset int64, startIdx int, knownSID string, truncate bool) (codexParse, error) {
	res := codexParse{sessID: knownSID, nextIdx: startIdx}
	src, done, err := openLog(path, startOffset)
	if err != nil {
		return res, err
	}
	defer done()
	idx := startIdx
	callNames := map[string]string{} // call_id -> tool name, for attributing outputs
	consumed, err := scanLines(ctx, src, func(line []byte) error {
		var ev CodexEvent
		if JSONUnmarshal(line, &ev) != nil {
			return nil
		}
		ts := index.ParseTime(ev.Timestamp)
		switch ev.Type {
		case "session_meta":
			// The first header is the log's own. A fork's or subagent's log
			// repeats its parent's after it, with the history it starts from.
			if ev.Payload.ID != "" {
				if res.sessID != "" && res.sessID != ev.Payload.ID {
					return nil
				}
				res.sessID = ev.Payload.ID
			}
			if ev.Payload.CWD != "" {
				res.project = ev.Payload.CWD
			}
			if t := index.ParseTime(ev.Payload.Timestamp); t > 0 {
				res.startedAt = t
			} else if ts > 0 {
				res.startedAt = ts
			}
		case "turn_context":
			if ev.Payload.Model != "" {
				res.usage.Model = ev.Payload.Model
			}
		case "event_msg":
			// token_count reports a running total for the session, so the last
			// one wins — summing them would multiply-count every earlier turn.
			if tu := ev.Payload.Info.TotalTokenUsage; tu.TotalTokens > 0 {
				res.usage.TokensIn = tu.InputTokens - tu.CachedInputTokens
				res.usage.TokensOut = tu.OutputTokens
				res.usage.CacheRead = tu.CachedInputTokens
			}
		case "response_item":
			role, text := ev.Payload.flatten(callNames)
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
			if role == "user" && res.firstUser == "" && !index.LooksLikeWrapper(text) {
				res.firstUser = text
			}
			if truncate && len(text) > index.IndexTextMax {
				text = text[:index.IndexTextMax]
			}
			res.msgs = append(res.msgs, Message{SourceID: res.sessID, Idx: idx, Role: role, TS: ts, Text: text})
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

type CodexEvent struct {
	Type      string       `json:"type"`
	Timestamp string       `json:"timestamp"`
	Payload   CodexPayload `json:"payload"`
}

type CodexPayload struct {
	ID  string `json:"id"`
	CWD string `json:"cwd"`

	Model string         `json:"model"` // on type=turn_context
	Info  CodexUsageInfo `json:"info"`  // on type=event_msg (token_count)

	ItemType  string       `json:"type"`
	Role      string       `json:"role"`
	Content   []CodexPart  `json:"content"`
	Name      string       `json:"name"`
	Arguments string       `json:"arguments"`
	CallID    string       `json:"call_id"` // links a call to its output
	Output    CodexCallOut `json:"output"`
	Summary   codexParts   `json:"summary"`

	Timestamp string `json:"timestamp"`
}

// CodexUsageInfo carries the running token tally codex emits in token_count
// events. Cost is absent: codex logs usage but not what it billed.
type CodexUsageInfo struct {
	TotalTokenUsage struct {
		InputTokens       int64 `json:"input_tokens"`
		CachedInputTokens int64 `json:"cached_input_tokens"`
		OutputTokens      int64 `json:"output_tokens"`
		TotalTokens       int64 `json:"total_tokens"`
	} `json:"total_token_usage"`
}

type CodexPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type CodexCallOut struct {
	Content string `json:"content"`
}

// codexParts decodes codex's `summary`, which is an array of parts on a
// response_item but a bare string ("auto") on a turn_context. Decoding it
// strictly fails the whole turn_context line — and that line is the only place
// the model name appears, so every codex session indexed as model-unknown.
type codexParts []CodexPart

func (s *codexParts) UnmarshalJSON(data []byte) error {
	for i, c := range data {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '[':
			type alias codexParts
			return JSONUnmarshal(data[i:], (*alias)(s))
		}
		break
	}
	return nil // a scalar summary carries no parts
}

func (o *CodexCallOut) UnmarshalJSON(data []byte) error {
	for i, c := range data {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			return JSONUnmarshal(data[i:], &o.Content)
		case '{':
			type alias CodexCallOut
			return JSONUnmarshal(data[i:], (*alias)(o))
		}
		break
	}
	return nil
}

// flatten renders one payload. callNames maps a call_id to the tool that was
// invoked, so a result can be attributed the way pi's already is: codex records
// the link but the transcript was throwing it away, leaving "## 7 tool" with no
// indication of which tool produced the output below it.
func (p CodexPayload) flatten(callNames map[string]string) (role, text string) {
	switch p.ItemType {
	case "message":
		var b strings.Builder
		for _, part := range p.Content {
			if part.Text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(part.Text)
		}
		return p.Role, b.String()
	case "function_call":
		// Was 400 characters of raw JSON per call, which buries the one field that
		// identifies the call. Same clipped summary every other adapter uses.
		if p.CallID != "" && p.Name != "" && callNames != nil {
			callNames[p.CallID] = p.Name
		}
		// The role names the tool, so repeating it in the body is the same
		// redundancy the message header used to carry.
		if a := index.ArgSummary(json.RawMessage(p.Arguments)); a != "" {
			return "tool:" + p.Name, a
		}
		args := mask.Text(p.Arguments, index.Masked) // before a cut hides what it is
		if len(args) > 400 {
			args = index.ClipUTF8(args, 400)
		}
		return "tool:" + p.Name, args
	case "function_call_output":
		s := mask.Text(p.Output.Content, index.Masked)
		if len(s) > 400 {
			s = index.ClipUTF8(s, 400)
		}
		// The "[output] " prefix said what the role already says; naming the tool
		// in the role is both shorter and more informative.
		role = "tool"
		if n := callNames[p.CallID]; n != "" {
			role = "tool:" + n
		}
		return role, s
	case "reasoning":
		var b strings.Builder
		for _, part := range p.Summary {
			if part.Text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(part.Text)
		}
		return "assistant", b.String()
	}
	return "", ""
}
