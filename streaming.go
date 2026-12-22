package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
)

// StreamingAdapter is an optional capability for adapters that can emit results
// in batches. It lets indexing commit checkpoints as it goes — bounding memory
// and, crucially, resuming mid-provider after an interruption instead of
// re-reading the whole source. Adapters that don't implement it fall back to
// Scan (one batch, checkpoint committed once at the end).
type StreamingAdapter interface {
	ScanStream(ctx context.Context, prev string, emit EmitFunc) error
}

// EmitFunc ingests a batch of sessions/messages and persists the checkpoint
// that is valid as of that batch. After emit returns, everything up to and
// including this batch is durably indexed and safe to resume from.
type EmitFunc func(sessions []Session, msgs []Message, checkpoint string) error

// Default flush thresholds: emit a batch once it crosses either bound. Small
// enough to keep memory flat and lose little work on interrupt, large enough
// that the per-batch checkpoint write (and its re-encode) stays negligible.
// Adapters can override the session bound per instance (see newBatchEmitter).
const (
	defaultBatchMessages = 10000
	defaultBatchSessions = 1000
)

// collectScan adapts a StreamingAdapter to the one-shot Scan signature by
// accumulating every emitted batch. Lets Scan keep working for callers that
// want everything at once (tests, the MCP background refresh).
func collectScan(ctx context.Context, a StreamingAdapter, prev string) ([]Session, []Message, string, error) {
	var ss []Session
	var mm []Message
	var ck string
	err := a.ScanStream(ctx, prev, func(sessions []Session, msgs []Message, checkpoint string) error {
		ss = append(ss, sessions...)
		mm = append(mm, msgs...)
		ck = checkpoint
		return nil
	})
	return ss, mm, ck, err
}

// batchEmitter accumulates sessions/messages and flushes them via emit once a
// size threshold is crossed, tagging each flush with the current checkpoint.
type batchEmitter struct {
	emit        EmitFunc
	ckpt        func() string // current cumulative checkpoint
	maxMessages int
	maxSessions int
	sessions    []Session
	msgs        []Message
	from        map[string]string   // session id -> the log this scan took it from
	held        map[string][]string // session id -> its logs at the last scan; see indexed
}

// indexed reports whether the index already holds what the log at path, new
// to this scan and read to state st, says of session sid. So it is when the
// last scan read the log under another name and nothing was added since: it
// was compressed or archived. So it is too when another log of the session is
// on disk and was written later. Several logs can carry one id (a reverted
// Codex thread keeps its old one); a whole read replaces the session, and the
// one Codex is done with must not replace the one in use.
func (b *batchEmitter) indexed(sid, path string, st fileState, prev map[string]fileState) bool {
	if _, known := prev[path]; known || b.movedFrom(sid, path) != "" {
		return false
	}
	if b.held == nil {
		b.held = map[string][]string{}
		for p, s := range prev {
			if s.SID != "" {
				b.held[s.SID] = append(b.held[s.SID], p)
			}
		}
	}
	for _, p := range b.held[sid] {
		fi, err := os.Stat(p)
		if err == nil && fi.ModTime().UnixNano() > st.MTime {
			return true
		}
		if errors.Is(err, fs.ErrNotExist) && logName(p) == logName(path) && prev[p].Idx == st.Idx {
			return true
		}
	}
	return false
}

// took records that this scan has sid from the log at path.
func (b *batchEmitter) took(sid, path string) {
	if sid == "" {
		return
	}
	if b.from == nil {
		b.from = map[string]string{}
	}
	b.from[sid] = path
}

// movedFrom returns the log this scan took sid from under another name, or
// "": the log moved to path (archived, compressed, or back) while the scan
// ran. Two logs that share an id and both stay on disk are not a move.
func (b *batchEmitter) movedFrom(sid, path string) string {
	old := b.from[sid]
	if old == "" || old == path {
		return ""
	}
	if _, err := os.Stat(old); err == nil && strings.TrimSuffix(old, ".zst") != strings.TrimSuffix(path, ".zst") {
		return ""
	}
	return old
}

// retake prepares for a whole read of sid from path. When the log moved there
// mid-scan, what was read under its old name goes in a batch of its own, as
// ingest merges the messages one batch holds for a session, and the old
// name's state goes, or a log that moves back would resume at a stale offset.
// Call it before next has path's state: the flush saves next.
func (b *batchEmitter) retake(sid, path string, next map[string]fileState) error {
	old := b.movedFrom(sid, path)
	b.took(sid, path)
	if old == "" {
		return nil
	}
	delete(next, old)
	return b.flush()
}

// newBatchEmitter builds an emitter. maxSessions <= 0 uses the default; the
// message bound always uses the default. (Adapters expose the session bound so
// tests can force per-session flushing on small fixtures.)
func newBatchEmitter(emit EmitFunc, ckpt func() string, maxSessions int) *batchEmitter {
	if maxSessions <= 0 {
		maxSessions = defaultBatchSessions
	}
	return &batchEmitter{emit: emit, ckpt: ckpt, maxMessages: defaultBatchMessages, maxSessions: maxSessions}
}

func (b *batchEmitter) add(s Session, msgs []Message) error {
	b.sessions = append(b.sessions, s)
	b.msgs = append(b.msgs, msgs...)
	if len(b.msgs) >= b.maxMessages || len(b.sessions) >= b.maxSessions {
		return b.flush()
	}
	return nil
}

// flush emits the accumulated batch plus the current checkpoint. It is always
// safe to call, including with an empty batch — a no-op ingest still advances
// the checkpoint so trailing unchanged files persist their watermark.
func (b *batchEmitter) flush() error {
	if err := b.emit(b.sessions, b.msgs, b.ckpt()); err != nil {
		return err
	}
	b.sessions = nil
	b.msgs = nil
	return nil
}
