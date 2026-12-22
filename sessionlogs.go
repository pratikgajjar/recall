package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Several logs can carry one session id: a reverted Codex thread keeps its old
// log, and a subagent's log names its parent's session. A log read whole
// replaces its session in the index, so it goes in with the session's other
// logs on disk, in one batch, which ingest merges: what an incremental scan
// leaves is what --full would. This holds however a log came to be read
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
	pending map[string]*pendingSession
	flushed int // be.flushes when pending was started
}

// pendingSession is a session in the batch not yet flushed.
type pendingSession struct {
	appended bool      // holds messages to append, not the session
	logs     []logRead // what it is read from
	at       int       // its place in be.sessions
}

func (b *pendingSession) has(name string) bool {
	return slices.ContainsFunc(b.logs, func(r logRead) bool { return logName(r.path) == name })
}

func newSessionLogs(be *batchEmitter, prev, next map[string]fileState, read func(string) (logRead, error)) *sessionLogs {
	l := &sessionLogs{be: be, prev: prev, next: next, read: read, known: map[string][]string{}, whole: map[string]bool{}}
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

// append adds the messages a log grew by.
func (l *sessionLogs) append(s Session, msgs []Message) error {
	if l.batch(s.SourceID) != nil {
		if err := l.be.flush(); err != nil {
			return err
		}
	}
	l.batch(s.SourceID)
	l.pending[s.SourceID] = &pendingSession{appended: true}
	return l.be.add(s, msgs)
}

// replace reads the log at path whole and indexes its session anew.
func (l *sessionLogs) replace(path string) error {
	r, err := l.read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return errMoved
	}
	sid := r.sess.SourceID
	if err != nil && !zstDamaged(err) || sid == "" || len(r.msgs) == 0 {
		// Nothing indexed: no SID, so growth re-reads in full (see pi.go).
		l.next[path] = fileState{Size: r.st.Size, MTime: r.st.MTime}
		return nil
	}
	name := logName(path)
	// The same log under its old name: what the batch has of it would be
	// merged with this, and its state would be stale if it moved back.
	for _, p := range l.known[sid] {
		if p != path && logName(p) == name && (gone(p) || strings.TrimSuffix(p, ".zst") == strings.TrimSuffix(path, ".zst")) {
			delete(l.next, p)
		}
	}
	if b := l.batch(sid); b != nil && (b.appended || b.has(name)) {
		if err := l.be.flush(); err != nil {
			return err
		}
	}
	b := l.batch(sid)
	if b == nil {
		b = &pendingSession{at: len(l.be.sessions)}
		l.pending[sid] = b
		l.be.sessions = append(l.be.sessions, r.sess)
	}
	b.logs = append(b.logs, r)
	l.keep(r, err)
	others := slices.Clone(l.known[sid])
	slices.Sort(others) // a plain log before its .zst
	for _, p := range others {
		if b.has(logName(p)) || gone(p) || supersededZst(p) {
			continue
		}
		o, err := l.read(p)
		if err != nil && !zstDamaged(err) || o.sess.SourceID != sid || len(o.msgs) == 0 {
			continue // its own visit deals with it
		}
		b.logs = append(b.logs, o)
		l.keep(o, err)
	}
	l.whole[sid] = true
	// Where two logs have a message at one index ingest takes the later one:
	// order them by name (Codex starts it with the time), not by when they
	// were read.
	slices.SortStableFunc(b.logs, func(a, b logRead) int { return strings.Compare(logName(a.path), logName(b.path)) })
	if len(b.logs) > 1 {
		l.be.msgs = slices.DeleteFunc(l.be.msgs, func(m Message) bool { return m.SourceID == sid })
	}
	lead := b.logs[0]
	for _, r := range b.logs {
		l.be.msgs = append(l.be.msgs, r.msgs...)
		if r.leads(lead) {
			lead = r
		}
	}
	l.be.sessions[b.at] = lead.sess
	return l.be.flushIfFull()
}

// keep saves what was read of a log. A damaged one (a .zst cut short, or a
// partial copy) saves no state: what decoded is indexed, and the next scan
// reads it again.
func (l *sessionLogs) keep(r logRead, err error) {
	if err == nil {
		l.next[r.path] = r.st
	} else {
		delete(l.next, r.path)
	}
	l.saw(r.sess.SourceID, r.path)
}

// saw notes that the log at path is one of the session's.
func (l *sessionLogs) saw(sid, path string) {
	if !slices.Contains(l.known[sid], path) {
		l.known[sid] = append(l.known[sid], path)
	}
}

// leads reports whether the session's title and counts come from r rather than
// from o: the log named after the session, then the one written last.
func (r logRead) leads(o logRead) bool {
	named := func(l logRead) bool { return strings.Contains(filepath.Base(l.path), l.sess.SourceID) }
	if named(r) != named(o) {
		return named(r)
	}
	return r.st.MTime > o.st.MTime
}

func gone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}
