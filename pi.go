package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pratikgajjar/recall/index"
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
		if wasStored[p.SessionID] {
			delete(nextMap, storeCkptPrefix+p.SessionID)
		}
		nextMap[path] = fileState{Size: size, MTime: mtime, Offset: p.endOffset, Idx: p.Next, SID: p.SessionID}
		return be.add(p.session(p.SessionID), p.msgs)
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
			nextMap[key] = storeState(c, r.next, p.Next, prevSt.SID)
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
		if p.SessionID == "" || len(p.msgs) == 0 {
			nextMap[key] = storeState(c, r.next, 0, "")
			continue
		}
		nextMap[key] = storeState(c, r.next, p.Next, p.SessionID)
		if err := be.add(p.session(p.SessionID), p.msgs); err != nil {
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
