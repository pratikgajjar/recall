package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/pratikgajjar/recall/index"
	"github.com/pratikgajjar/recall/mask"
)

// searcher answers find over two indexes: the local one (Codex, memory,
// notes, pi sessions still on files) and Sova's, which holds the pi sessions
// it keeps and indexes them as they are written.
type searcher struct {
	ix   *Index
	sova *sovaStore
	// seen is a marker file beside the index: the store at the default URL
	// answered here once. find reads the index read-only, so not a meta row.
	seen string
	// notes are said once, after the hits: what was not searched.
	notes []string
}

func newSearcher(ix *Index) *searcher {
	return &searcher{ix: ix, sova: newSovaStore(), seen: defaultIndexPath() + ".store-seen"}
}

func (s *searcher) note(format string, args ...any) {
	n := fmt.Sprintf(format, args...)
	for _, have := range s.notes {
		if have == n {
			return
		}
	}
	s.notes = append(s.notes, n)
}

// asksSova reports whether a search reaches sessions Sova keeps.
func (s *searcher) asksSova(opts SearchOpts) bool {
	if s.sova == nil || len(opts.Tags) > 0 || opts.Source != "" && opts.Source != "pi" {
		return false
	}
	if opts.SessionID == "" {
		return true
	}
	// A pi session recall indexed from its file may have moved to Sova's
	// store since (the file renamed .jsonl.stored): what it wrote after is
	// only there. Sova answers nothing for a session it does not keep.
	return strings.HasPrefix(opts.SessionID, "pi:")
}

// asksLocal reports whether the local index can hold a hit.
func (s *searcher) asksLocal(opts SearchOpts) bool {
	if opts.SessionID == "" {
		return true
	}
	_, err := s.ix.LookupSession(opts.SessionID)
	return err == nil
}

func (s *searcher) Search(query string, opts SearchOpts) ([]Hit, error) {
	var local []Hit
	if s.asksLocal(opts) {
		var err error
		if local, err = s.ix.Search(query, opts); err != nil {
			return nil, err
		}
	}
	if !s.asksSova(opts) {
		return local, nil
	}
	res, err := s.sova.search(context.Background(), query, opts)
	if err != nil {
		if down := s.down(err); down != nil {
			s.note("// pi sessions Sova keeps were not searched: %v; RECALL_SOVA_URL=off stops asking", down)
		}
		return local, nil
	}
	s.markSeen()
	if b := res.Building; b != nil {
		s.note("// Sova's session index is being built (%d of %d sessions read): older pi sessions may be missing", b.Read, b.Sessions)
	}
	for i := range res.Hits { // a server on an older index package masks nothing
		h := &res.Hits[i]
		h.Title, h.Snippet = mask.Text(h.Title, index.Masked), mask.Text(h.Snippet, index.Masked)
	}
	return mergeHits(local, res.Hits, query, opts), nil
}

// mergeHits ranks two indexes' hits as one: by bm25 with the same recency
// tiebreak each index applies, one hit per session (per message inside
// one), at most opts.Limit. An empty query lists newest first.
func mergeHits(a, b []Hit, query string, opts SearchOpts) []Hit {
	key := func(h Hit) string {
		if opts.SessionID != "" {
			return fmt.Sprintf("%s#%d", h.SessionID, h.MsgIdx)
		}
		return h.SessionID
	}
	best := map[string]int{}
	var out []Hit
	for _, h := range append(append([]Hit{}, a...), b...) {
		k := key(h)
		if i, ok := best[k]; ok {
			if h.Rank < out[i].Rank {
				out[i] = h
			}
			continue
		}
		best[k] = len(out)
		out = append(out, h)
	}
	score := func(h Hit) float64 { return h.Rank - float64(h.StartedAt)/1e13 }
	sort.SliceStable(out, func(i, j int) bool {
		if strings.TrimSpace(query) == "" {
			return out[i].StartedAt > out[j].StartedAt
		}
		return score(out[i]) < score(out[j])
	})
	limit := opts.Limit
	if limit <= 0 {
		limit = 30
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// lookupSession finds a session in the local index, else among the pi
// sessions Sova keeps: those are read from its store (piSession).
func lookupSession(ix *Index, id string) (*Session, error) {
	s, err := ix.LookupSession(id)
	if err == nil {
		return s, nil
	}
	sid, ok := strings.CutPrefix(id, "pi:")
	if !ok && len(id) == 36 && strings.Count(id, "-") == 4 {
		sid, ok = id, true
	}
	if ok {
		s := newSearcher(ix)
		kept, sErr := s.sova.stored(context.Background(), sid)
		if kept {
			return &Session{Source: "pi", SourceID: sid}, nil
		}
		if down := s.down(sErr); down != nil {
			return nil, fmt.Errorf("session %s is not in recall's index, and may be one Sova keeps: %w", id, down)
		}
	}
	return nil, err
}

// metaLeftToSova marks an index whose stored pi sessions were left to Sova.
const metaLeftToSova = "left_to_sova"

// leaveToSova drops, once, the rows recall no longer keeps: pi sessions
// (Sova indexes the ones it keeps; the files left are read again), and
// Claude Code and Cursor, no longer default sources, unless a plugin of
// theirs indexes them.
func leaveToSova(ctx context.Context, ix *Index) error {
	if ix.GetMeta(metaLeftToSova) != "" {
		return nil
	}
	t0 := time.Now()
	installed := map[string]bool{}
	for _, a := range defaultAdapters() {
		installed[a.ID()] = true
	}
	counts, err := ix.Counts()
	if err != nil {
		return err
	}
	var keep, dropped, plugins []string
	for src, n := range counts {
		switch {
		case src == "pi":
			dropped = append(dropped, fmt.Sprintf("%s %d", src, n))
		case (src == "claude" || src == "cursor" || src == "cursor-agent") && !installed[src]:
			dropped = append(dropped, fmt.Sprintf("%s %d", src, n))
			plugins = append(plugins, src)
		default:
			keep = append(keep, src)
		}
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		// An empty keep list would keep nothing: name one that is not there.
		if _, err := ix.Retain(ctx, append(keep, "")); err != nil {
			return fmt.Errorf("leave pi sessions to Sova: %w", err)
		}
		fmt.Printf("  dropped %s sessions in %s: find asks Sova for the pi sessions it keeps\n",
			strings.Join(dropped, ", "), time.Since(t0).Round(time.Second))
		sort.Strings(plugins)
		for _, p := range plugins {
			fmt.Printf("  %s is a plugin now: `recall plugin install %s` indexes it again\n", p, p)
		}
	}
	return ix.SetMeta(metaLeftToSova, "1")
}

// metaStoreKeeps marks an index that saw pi sessions a store keeps (files
// renamed .jsonl.stored): this machine has a store, configured or not.
const metaStoreKeeps = "store_keeps_pi"

// storeExpected reports whether this machine has a session store: one named
// in the env, one that answered at the default URL before, or stored sessions
// seen while indexing. The env alone misses Sova's users, whose CLI uses the
// default URL; the sova CLI on PATH is no sign either, since a laptop has it
// to reach a store on another machine.
func (s *searcher) storeExpected() bool {
	if s.sova.Configured || s.ix.GetMeta(metaStoreKeeps) != "" {
		return true
	}
	_, err := os.Stat(s.seen)
	return err == nil
}

// down is a failed request to the store as one worth telling the user, or nil
// when nothing listens at the default URL and no store is expected there: the
// usual case.
func (s *searcher) down(err error) error {
	if err == nil || nothingListens(err) && !s.storeExpected() {
		return nil
	}
	return &storeDown{url: s.sova.URL, err: err}
}

// unreadStored is why a pi session on the index could not be read from its
// file: it may have moved to a store that is down. Nil when the store answers
// or none is expected, so the session is gone.
func unreadStored(ctx context.Context, ix *Index, s *Session) error {
	if s.Source != "pi" {
		return nil
	}
	sr := newSearcher(ix)
	_, err := sr.sova.stored(ctx, s.SourceID)
	if down := sr.down(err); down != nil {
		return fmt.Errorf("pi session %s has no file, and may be one Sova keeps: %w", s.SourceID, down)
	}
	return nil
}

// markSeen records that the store at the default URL answered. Best effort:
// without the marker, find only says less when that store is down.
func (s *searcher) markSeen() {
	if !s.sova.atDefault() {
		return // with the env unset, find would not ask this one
	}
	if _, err := os.Stat(s.seen); err != nil {
		_ = os.WriteFile(s.seen, nil, 0o644)
	}
}

// nothingListens reports whether err is a connect that found no store at that
// address: refused, or not allowed or routed at all (an agent's sandbox with
// no network). A store that answers with an error (an old Sova without
// /search, a 5xx), or is slow to connect, is worth a note: its sessions are
// missing.
func nothingListens(err error) bool {
	for _, e := range []error{syscall.ECONNREFUSED, syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EAFNOSUPPORT, syscall.EPERM, syscall.EACCES} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
