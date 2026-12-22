package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pratikgajjar/recall/index"
)

type PiAdapter struct {
	Root string
	// More holds other directories of pi transcripts. pi-subagent keeps each
	// child agent's at subagents/<handle>/session.jsonl, a name without the
	// session id, so Fetch and OpenURL find those by their header.
	More []string
	// Store is Sova, which keeps most pi sessions in its own store and
	// searches them itself (sova_store.go): this adapter indexes only the
	// sessions still on files, and reads a stored one from Sova for show.
	// nil reads files only.
	Store *sovaStore
	// Skip is a directory under the roots not to index: the copies an
	// older Sova wrote of its stored sessions.
	Skip string
	// sawStored is set when a walk passes a .jsonl.stored file: a session
	// store keeps this machine's pi sessions, so find must say when it is down.
	sawStored bool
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
			if err == nil && d.IsDir() && a.Skip != "" && path == a.Skip {
				return filepath.SkipDir
			}
			if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".jsonl.stored") {
				a.sawStored = true
			}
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
				nextMap[path] = fileState{Size: size, MTime: mtime, Offset: p.endOffset, Idx: p.Next, SID: prevSt.SID}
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
		if e != nil || p.SessionID == "" || len(p.msgs) == 0 {
			// Nothing was indexed, so record no SID: growth must re-read in full
			// and create the session, not append to one that does not exist.
			nextMap[path] = fileState{Size: size, MTime: mtime}
			return nil
		}
		nextMap[path] = fileState{Size: size, MTime: mtime, Offset: p.endOffset, Idx: p.Next, SID: p.SessionID}
		return be.add(p.session(p.SessionID), p.msgs)
	})
	if err != nil {
		return err
	}
	return be.flush()
}

func (a *PiAdapter) Fetch(ctx context.Context, sourceID string) ([]Message, error) {
	_, msgs, err := a.FetchSession(ctx, sourceID)
	return msgs, err
}

// FetchSession reads a session whole, with what its entries say about it.
func (a *PiAdapter) FetchSession(ctx context.Context, sourceID string) (Session, []Message, error) {
	// A session Sova keeps is current only on its store.
	var storeErr error
	if a.Store != nil {
		r := &storeReader{ctx: ctx, s: a.Store, session: sourceID}
		res, err := a.parseFrom(ctx, r, 0, 0, sourceID, false)
		if err == nil && r.stored {
			return res.session(sourceID), res.msgs, nil
		}
		storeErr = err
	}
	found := a.find(sourceID)
	if found == "" {
		if storeErr != nil {
			return Session{}, nil, &noFile{session: sourceID, err: storeErr}
		}
		return Session{}, nil, fmt.Errorf("pi session %s not found", sourceID)
	}
	res, err := a.parse(ctx, found, 0, 0, sourceID, false)
	return res.session(sourceID), res.msgs, err
}

// OpenURL is how to resume the session: `sova open <id>` for one Sova keeps,
// which pi resumes on the store, else its file.
func (a *PiAdapter) OpenURL(sourceID string) string {
	if ok, _ := a.Store.stored(context.Background(), sourceID); ok {
		return "sova open " + sourceID
	}
	return a.find(sourceID)
}

type piParse struct {
	index.PiParser
	msgs      []Message
	endOffset int64
}

func (p piParse) session(sourceID string) Session { return p.Session(sourceID, len(p.msgs)) }

func (a *PiAdapter) parse(ctx context.Context, path string, startOffset int64, startIdx int, knownSID string, truncate bool) (piParse, error) {
	fh, err := os.Open(path)
	if err != nil {
		return piParse{PiParser: index.PiParser{SessionID: knownSID, Next: startIdx}}, err
	}
	defer fh.Close()
	if startOffset > 0 {
		if _, err := fh.Seek(startOffset, io.SeekStart); err != nil {
			return piParse{PiParser: index.PiParser{SessionID: knownSID, Next: startIdx}}, err
		}
	}
	return a.parseFrom(ctx, fh, startOffset, startIdx, knownSID, truncate)
}

// parseFrom reads pi entries as JSONL lines from r, which starts startOffset
// bytes into the transcript: a file, or a stored session's entries.
func (a *PiAdapter) parseFrom(ctx context.Context, r io.Reader, startOffset int64, startIdx int, knownSID string, truncate bool) (piParse, error) {
	res := piParse{PiParser: index.PiParser{SessionID: knownSID, Next: startIdx, Truncate: truncate}}
	consumed, err := scanLines(ctx, r, func(line []byte) error {
		if m, ok := res.Entry(line); ok {
			res.msgs = append(res.msgs, m)
		}
		return nil
	})
	res.endOffset = startOffset + consumed
	for i := range res.msgs {
		if res.msgs[i].SourceID == "" {
			res.msgs[i].SourceID = res.SessionID
		}
	}
	return res, err
}
