package main

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
)

// Several logs can carry one session id: a reverted Codex thread keeps its old
// log, and a Claude Code subagent's log names its parent's session. A log read
// whole replaces its session in the index, so it goes in with the session's
// other logs on disk, in one batch, which ingest merges: what an incremental
// scan leaves is what --full would. This holds however a log came to be read
// whole: new, compressed, archived, or moved while the scan runs.

// logRead is one log read from its start.
type logRead struct {
	path string
	sess Session
	msgs []Message
	st   fileState
}

// sessionLogs feeds a batchEmitter from logs, for the adapters that resume one
// at an offset (codex.go, lua.go).
type sessionLogs struct {
	be         *batchEmitter
	prev, next map[string]fileState               // the last scan's states, and this one's
	read       func(path string) (logRead, error) // whole, from the start

	known   map[string][]string // session id -> its logs, of both scans
	whole   map[string]bool     // sessions this scan has replaced
	late    map[string]bool     // those to replace again when it ends
	pending map[string]*pendingSession
	flushed int // be.flushes when pending was started
}

// pendingSession is a session in the batch not yet flushed.
type pendingSession struct {
	appended bool      // holds messages to append, not the session
	logs     []logRead // what it is read from
	at       int       // its place in be.sessions
}

// moved reports whether the batch holds the log at path under a name it had
// before: archived, compressed, or back. A log of the same name that is still
// on disk elsewhere is another log.
func (b *pendingSession) moved(path string) bool {
	return slices.ContainsFunc(b.logs, func(r logRead) bool {
		return r.path == path || logName(r.path) == logName(path) && (gone(r.path) || supersededZst(r.path))
	})
}

func newSessionLogs(be *batchEmitter, prev, next map[string]fileState, read func(string) (logRead, error)) *sessionLogs {
	l := &sessionLogs{be: be, prev: prev, next: next, read: read, known: map[string][]string{}, whole: map[string]bool{}, late: map[string]bool{}}
	for p, st := range prev {
		if st.SID != "" {
			l.known[st.SID] = append(l.known[st.SID], p)
		}
	}
	return l
}

// state is what the index holds of the log at path: as this scan read it, else
// as the last one did, unless this scan replaced the session without it.
func (l *sessionLogs) state(path string) (fileState, bool) {
	if st, ok := l.next[path]; ok {
		return st, true
	}
	st, ok := l.prev[path]
	if ok && l.whole[st.SID] {
		return fileState{}, false
	}
	return st, ok
}

// batch returns the session's part of the unflushed batch, or nil.
func (l *sessionLogs) batch(sid string) *pendingSession {
	if l.pending == nil || l.flushed != l.be.flushes {
		l.pending, l.flushed = map[string]*pendingSession{}, l.be.flushes
	}
	return l.pending[sid]
}

// append adds the messages the log at path grew by, up to state st.
func (l *sessionLogs) append(path string, st fileState, s Session, msgs []Message) error {
	if len(msgs) == 0 {
		l.next[path] = st // grew by non-message lines; nothing new to index
		return nil
	}
	if l.batch(s.SourceID) != nil {
		if err := l.be.flush(); err != nil {
			return err
		}
	}
	l.batch(s.SourceID)
	l.pending[s.SourceID] = &pendingSession{appended: true}
	l.next[path] = st // not before the flush, which saves next: it does not hold msgs
	return l.be.add(s, msgs)
}

// replace reads the log at path whole and indexes its session anew.
func (l *sessionLogs) replace(path string) error {
	r, err := l.read(path)
	var unread *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errMoved
	case errors.As(err, &unread):
		delete(l.next, path) // no state: the next scan tries again
		return nil
	}
	sid := r.sess.SourceID
	if err != nil && !zstDamaged(err) || sid == "" || len(r.msgs) == 0 {
		// Nothing indexed: no SID, so growth re-reads in full (see pi.go).
		l.next[path] = fileState{Size: r.st.Size, MTime: r.st.MTime}
		return nil
	}
	b := l.batch(sid)
	if l.whole[sid] && (b == nil || b.appended || b.moved(path)) {
		// Already replaced, and flushed, or this log is in the batch under an
		// old name. All the session's logs are due again: once, at the end.
		delete(l.next, path)
		l.saw(sid, path)
		l.late[sid] = true
		return nil
	}
	if b != nil && b.appended {
		if err := l.be.flush(); err != nil {
			return err
		}
	}
	l.add(r, err)
	return l.addOthers(sid)
}

// refile indexes the log at path, which the index holds as part of session old,
// under its own id. Session old goes first, from its other logs: a scan that
// stops in between has saved no state for path, and takes it up again.
func (l *sessionLogs) refile(path, old string) error {
	l.known[old] = slices.DeleteFunc(l.known[old], func(p string) bool { return p == path })
	if !l.whole[old] {
		if l.batch(old) != nil {
			if err := l.be.flush(); err != nil {
				return err
			}
		}
		if err := l.addOthers(old); err != nil {
			return err
		}
	}
	return l.replace(path)
}

// finish indexes the sessions left for the end of the scan and flushes.
func (l *sessionLogs) finish() error {
	for _, sid := range slices.Sorted(maps.Keys(l.late)) {
		if l.batch(sid) != nil {
			if err := l.be.flush(); err != nil {
				return err
			}
		}
		if err := l.addOthers(sid); err != nil {
			return err
		}
	}
	return l.be.flush()
}

// add puts one log read whole in the session's batch.
func (l *sessionLogs) add(r logRead, err error) {
	sid := r.sess.SourceID
	b := l.batch(sid)
	if b == nil {
		b = &pendingSession{at: len(l.be.sessions)}
		l.pending[sid] = b
		l.be.sessions = append(l.be.sessions, r.sess)
	}
	b.logs = append(b.logs, r)
	l.whole[sid] = true
	l.saw(sid, r.path)
	if err == nil {
		l.next[r.path] = r.st
	} else {
		// Damaged: a .zst cut short, or a partial copy. What decoded is
		// indexed, and no state is saved, so the next scan reads it again.
		delete(l.next, r.path)
	}
}

// addOthers adds the session's logs on disk that its batch does not hold yet,
// and puts the batch in order.
func (l *sessionLogs) addOthers(sid string) error {
	for _, p := range slices.Clone(l.known[sid]) {
		b := l.batch(sid)
		if b != nil && slices.ContainsFunc(b.logs, func(r logRead) bool { return r.path == p }) {
			continue
		}
		// Until it is added the index holds nothing of it: no state, so that
		// a log that is back, or readable again, is read.
		delete(l.next, p)
		if supersededZst(p) {
			continue
		}
		r, err := l.read(p)
		if errors.Is(err, context.Canceled) {
			return err
		}
		if err != nil && !zstDamaged(err) || r.sess.SourceID != sid || len(r.msgs) == 0 {
			continue
		}
		l.add(r, err)
	}
	b := l.batch(sid)
	if b == nil {
		return nil // all gone
	}
	// Where two logs have a message at one index ingest takes the later one:
	// order them by name (Codex starts it with the time), not by when they
	// were read. Of two copies of one log the longer comes last.
	slices.SortStableFunc(b.logs, func(a, b logRead) int {
		return cmp.Or(strings.Compare(logName(a.path), logName(b.path)), cmp.Compare(len(a.msgs), len(b.msgs)))
	})
	if len(b.logs) > 1 {
		l.be.msgs = slices.DeleteFunc(l.be.msgs, func(m Message) bool { return m.SourceID == sid })
		lead := b.logs[0]
		for _, r := range b.logs {
			l.be.msgs = append(l.be.msgs, r.msgs...)
			if r.leads(lead) {
				lead = r
			}
		}
		l.be.sessions[b.at] = lead.sess
	} else {
		l.be.msgs = append(l.be.msgs, b.logs[0].msgs...)
	}
	return l.be.flushIfFull()
}

// saw notes that the log at path is one of the session's.
func (l *sessionLogs) saw(sid, path string) {
	if !slices.Contains(l.known[sid], path) {
		l.known[sid] = append(l.known[sid], path)
	}
}

// leads reports whether the session's title and counts come from r rather than
// from o: of two copies of one log the longer, else the log named after the
// session, then the one written last.
func (r logRead) leads(o logRead) bool {
	if logName(r.path) == logName(o.path) && len(r.msgs) != len(o.msgs) {
		return len(r.msgs) > len(o.msgs)
	}
	named := func(l logRead) bool { return nameHolds(l.path, l.sess.SourceID) }
	if named(r) != named(o) {
		return named(r)
	}
	return r.st.MTime > o.st.MTime
}

func gone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}
