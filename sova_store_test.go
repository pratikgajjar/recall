package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pratikgajjar/recall/index"
)

// fakeSova serves Sova's GET /search over its own index (package index, as
// Sova keeps it) and POST /kv/session over the entries it holds.
type fakeSova struct {
	mu       sync.Mutex
	sessions map[string][]string
	ix       *Index
	down     bool
	within   time.Duration // of its searches
	excluded []string      // every exclude /search was sent
	srv      *httptest.Server
}

func newFakeSova(t *testing.T) *fakeSova {
	ix, err := index.Open(filepath.Join(t.TempDir(), "sova.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	f := &fakeSova{sessions: map[string][]string{}, ix: ix}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		q := r.URL.Query()
		f.excluded = append(f.excluded, q.Get("exclude"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		unranked := 0
		hits, err := f.ix.Search(q.Get("q"), SearchOpts{SessionID: q.Get("session"), ExcludeSession: q.Get("exclude"), Limit: limit,
			Within: f.within, Unranked: func(n int) { unranked = n }})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"hits": hits, "unranked": unranked})
	})
	mux.HandleFunc("POST /kv/session", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Session string `json:"session"`
			From    int64  `json:"from"`
			Max     int64  `json:"max"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		defer f.mu.Unlock()
		es, ok := f.sessions[in.Session]
		out := storedPage{Stored: ok, Next: in.From, Entries: []string{}}
		if ok && in.From < int64(len(es)) {
			end := int64(len(es))
			if in.Max > 0 && in.From+in.Max < end {
				end = in.From + in.Max
			}
			out.Entries = es[in.From:end]
			out.Next = end
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// keep stores a pi session in Sova and indexes it there.
func (f *fakeSova) keep(t *testing.T, id string, lines ...string) {
	t.Helper()
	p := index.PiParser{Truncate: true}
	var msgs []Message
	for _, l := range lines {
		if m, ok := p.Entry([]byte(l)); ok {
			m.SourceID = id
			msgs = append(msgs, m)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[id] = lines
	if err := f.ix.IngestBatch(context.Background(), "pi", []Session{p.Session(id, len(msgs))}, msgs); err != nil {
		t.Fatal(err)
	}
}

// localIndex is recall's own index holding a Codex session.
func localIndex(t *testing.T, text string) *Index {
	t.Helper()
	// The commands open RECALL_INDEX, and newSearcher keeps its marker beside
	// it: never the real one.
	path := filepath.Join(t.TempDir(), "index.sqlite")
	t.Setenv("RECALL_INDEX", path)
	ix, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	s := []Session{{Source: "codex", SourceID: "cx1", Title: "codex work", StartedAt: 1797700000000, MsgCount: 1}}
	m := []Message{{SourceID: "cx1", Idx: 0, Role: "user", TS: 1797700000000, Text: text}}
	if err := ix.IngestBatch(context.Background(), "codex", s, m); err != nil {
		t.Fatal(err)
	}
	return ix
}

const storedID = "019f5c10-2b4d-7e63-9a18-c07d5e36b9f2"

// find ranks Sova's pi hits and the local index's as one list, leaves out
// the caller in both, and reaches inside a stored session with --in.
func TestFindMergesSovasHits(t *testing.T) {
	sova := newFakeSova(t)
	sova.keep(t, storedID, piSession(storedID, "/work/web", "2026-12-20T21:40:00Z"),
		piMsg("user", "the walrus deploy broke", "2026-12-20T21:49:00Z"),
		piMsg("assistant", "walrus fixed with a retry", "2026-12-20T21:50:00Z"))
	sova.keep(t, "caller", piSession("caller", "/work", "2026-12-20T22:00:00Z"), piMsg("user", "walrus walrus walrus", "2026-12-20T22:00:01Z"))
	t.Setenv("RECALL_SOVA_URL", sova.srv.URL)
	s := newSearcher(localIndex(t, "walrus in codex"))

	hits, err := s.Search("walrus", SearchOpts{Limit: 10, ExcludeSession: "pi:caller"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, h := range hits {
		got[h.SessionID] = true
	}
	if len(hits) != 2 || !got["pi:"+storedID] || !got["codex:cx1"] {
		t.Fatalf("hits = %+v, want the stored pi session and the codex one", hits)
	}
	if last := sova.excluded[len(sova.excluded)-1]; last != "pi:caller" {
		t.Errorf("Sova was sent exclude=%q, want pi:caller", last)
	}
	// Inside a stored session: every matching message, from Sova only.
	in, err := s.Search("walrus", SearchOpts{SessionID: "pi:" + storedID, Limit: 10})
	if err != nil || len(in) != 2 || in[0].SessionID != "pi:"+storedID {
		t.Fatalf("--in stored: %+v, %v", in, err)
	}
	if len(s.notes) != 0 {
		t.Errorf("notes: %v", s.notes)
	}
}

// With Sova down, find still answers from the local index and says what it
// could not search.
func TestFindWithSovaDownSaysSo(t *testing.T) {
	sova := newFakeSova(t)
	sova.down = true
	t.Setenv("RECALL_SOVA_URL", sova.srv.URL)
	s := newSearcher(localIndex(t, "walrus in codex"))
	hits, err := s.Search("walrus", SearchOpts{Limit: 10})
	if err != nil || len(hits) != 1 || hits[0].SessionID != "codex:cx1" {
		t.Fatalf("hits = %+v, %v", hits, err)
	}
	if len(s.notes) != 1 || !strings.Contains(s.notes[0], "Sova did not answer") {
		t.Fatalf("notes = %v", s.notes)
	}
	// A source other than pi never asks Sova.
	s.notes = nil
	if _, err := s.Search("walrus", SearchOpts{Source: "codex", Limit: 10}); err != nil || len(s.notes) != 0 {
		t.Fatalf("codex-only search asked Sova: %v %v", s.notes, err)
	}
}

// A search Sova stopped for time is told to the reader here.
func TestFindSaysSovaStoppedForTime(t *testing.T) {
	sova := newFakeSova(t)
	for _, id := range []string{"a", "b"} {
		sova.keep(t, id, `{"type":"message","id":"1","timestamp":"2026-12-20T10:00:00Z","message":{"role":"user","content":"walrus"}}`)
	}
	t.Setenv("RECALL_SOVA_URL", sova.srv.URL)
	s := newSearcher(localIndex(t, "nothing"))
	told := 0
	opts := SearchOpts{Limit: 10, Unranked: func(n int) { told = n }}
	if hits, err := s.Search("walrus", opts); err != nil || len(hits) != 2 || told != 0 {
		t.Fatalf("%+v, %v, told %d", hits, err, told)
	}
	sova.within = time.Nanosecond
	if hits, err := s.Search("walrus", opts); err != nil || len(hits) != 2 || told != 1 {
		t.Fatalf("%+v, %v, told %d; want both by their titles, and to be told", hits, err, told)
	}
}

// With no store configured and none at the default URL (most machines),
// find answers from the local index and adds no note.
func TestFindWithNoStoreIsSilent(t *testing.T) {
	t.Setenv("RECALL_SOVA_URL", "")
	t.Setenv("SOVA_URL", "")
	s := newSearcher(localIndex(t, "walrus in codex"))
	s.sova.URL = "http://127.0.0.1:1" // the default URL, with nothing listening
	if s.sova.Configured {
		t.Fatal("store counted as configured with no env set")
	}
	hits, err := s.Search("walrus", SearchOpts{Limit: 10})
	if err != nil || len(hits) != 1 || hits[0].SessionID != "codex:cx1" {
		t.Fatalf("hits = %+v, %v", hits, err)
	}
	if len(s.notes) != 0 {
		t.Fatalf("notes = %v", s.notes)
	}
}

// A store that answered at the default URL once is expected from then on: when
// it is down, find says so, with no env set and no .jsonl.stored file seen (a
// session born in the store leaves none, and a pi.lua override records none).
func TestFindAfterTheStoreAnsweredSaysWhenItIsDown(t *testing.T) {
	t.Setenv("RECALL_SOVA_URL", "")
	t.Setenv("SOVA_URL", "")
	sova := newFakeSova(t)
	ix := localIndex(t, "walrus in codex")
	s := newSearcher(ix)
	s.sova.URL = sova.srv.URL // stands in for the default URL
	if _, err := s.Search("walrus", SearchOpts{Limit: 10}); err != nil || len(s.notes) != 0 {
		t.Fatalf("store up: notes = %v, err = %v", s.notes, err)
	}
	s = newSearcher(ix)
	s.sova.URL = "http://127.0.0.1:1"
	if _, err := s.Search("walrus", SearchOpts{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	if len(s.notes) != 1 || !strings.Contains(s.notes[0], "Sova did not answer") {
		t.Fatalf("notes = %v", s.notes)
	}
}

// A store named in the env leaves no marker: once the env is unset, the
// default URL has no store to miss.
func TestConfiguredStoreLeavesNoMarker(t *testing.T) {
	sova := newFakeSova(t)
	t.Setenv("RECALL_SOVA_URL", sova.srv.URL)
	s := newSearcher(localIndex(t, "walrus in codex"))
	if _, err := s.Search("walrus", SearchOpts{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.sova.seen); !os.IsNotExist(err) {
		t.Fatalf("marker: %v", err)
	}
}

// The env naming the default URL is the store a plain shell asks too: Sova
// sets SOVA_URL so for its agents.
func TestStoreAtDefaultURL(t *testing.T) {
	for u, want := range map[string]bool{"": true, "http://127.0.0.1:7717/": true, "http://localhost:7717": true, "http://127.0.0.1:9000": false} {
		t.Setenv("RECALL_SOVA_URL", "")
		t.Setenv("SOVA_URL", u)
		if got := newSovaStore().atDefault(); got != want {
			t.Errorf("SOVA_URL=%q: atDefault = %v", u, got)
		}
	}
}

// A pi session on file may have moved to the store since it was indexed, so
// --in says when that store is down.
func TestFindInAMovedSessionSaysWhenTheStoreIsDown(t *testing.T) {
	t.Setenv("RECALL_SOVA_URL", "")
	t.Setenv("SOVA_URL", "")
	ix := localIndex(t, "walrus in codex")
	if err := ix.IngestBatch(context.Background(), "pi", []Session{{SourceID: storedID, Title: "moved", StartedAt: 1, MsgCount: 1}},
		[]Message{{SourceID: storedID, Idx: 0, Role: "user", TS: 1, Text: "walrus in pi"}}); err != nil {
		t.Fatal(err)
	}
	for expected, notes := range map[string]int{"": 0, "1": 1} {
		if err := ix.SetMeta(metaStoreKeeps, expected); err != nil {
			t.Fatal(err)
		}
		s := newSearcher(ix)
		s.sova.URL = "http://127.0.0.1:1"
		hits, err := s.Search("walrus", SearchOpts{Limit: 10, SessionID: "pi:" + storedID})
		if err != nil || len(hits) != 1 || len(s.notes) != notes {
			t.Errorf("store expected %q: hits = %+v, notes = %v, %v", expected, hits, s.notes, err)
		}
	}
}

// A store that answers with an error is there, so its note comes with --in a
// session on file too, once however many searches fail.
func TestFindNotesAStoreErrorOnceWithIn(t *testing.T) {
	t.Setenv("RECALL_SOVA_URL", "")
	t.Setenv("SOVA_URL", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "broken", 500) }))
	defer srv.Close()
	ix := localIndex(t, "walrus in codex")
	if err := ix.IngestBatch(context.Background(), "pi", []Session{{SourceID: storedID, Title: "on file", StartedAt: 1, MsgCount: 1}},
		[]Message{{SourceID: storedID, Idx: 0, Role: "user", TS: 1, Text: "walrus in pi"}}); err != nil {
		t.Fatal(err)
	}
	s := newSearcher(ix)
	s.sova.URL = srv.URL
	hits, err := s.Search("walrus", SearchOpts{Limit: 10, SessionID: "pi:" + storedID})
	if err != nil || len(hits) != 1 || len(s.notes) != 1 {
		t.Fatalf("hits = %+v, notes = %v, %v; want one of each", hits, s.notes, err)
	}
	srv.Close() // now refused: the URL in the error names the query
	s = newSearcher(ix)
	s.sova.URL, s.sova.Configured = srv.URL, true
	for _, q := range []string{"walrus", "other"} {
		if _, err := s.Search(q, SearchOpts{Limit: 10}); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.notes) != 1 {
		t.Fatalf("notes = %v, want one", s.notes)
	}
}

// A session only the store keeps, with the store down: --in . and show blame
// the store, not the index, which recall index could not fix. With no store
// expected, the advice to index stays.
func TestSessionDotWithTheStoreDownNamesTheStore(t *testing.T) {
	t.Setenv("SOVA_URL", "")
	t.Setenv("PI_SESSION_ID", storedID)
	t.Setenv("RECALL_SOVA_URL", "http://127.0.0.1:1")
	ix := localIndex(t, "walrus in codex")
	id, err := resolveSessionID(ix, ".")
	if err != nil || id != "pi:"+storedID {
		t.Fatalf("resolve . = %q, %v", id, err)
	}
	s := newSearcher(ix)
	if _, err := s.Search("walrus", SearchOpts{SessionID: id, Limit: 10}); err != nil || len(s.notes) != 1 {
		t.Fatalf("notes = %v, %v; want one", s.notes, err)
	}
	if _, err := lookupSession(ix, id); err == nil || !strings.Contains(err.Error(), "Sova did not answer at http://127.0.0.1:1") {
		t.Fatalf("show: %v", err)
	}
	t.Setenv("RECALL_SOVA_URL", "off")
	if _, err := resolveSessionID(ix, "."); err == nil || !strings.Contains(err.Error(), "recall index") {
		t.Fatalf("no store: %v", err)
	}
}

// A pi session recall indexed from its file, which then moved to the store:
// with the store down, show, open and --context say so. They said "gone from
// pi; clear it with recall index --full --prune", which drops it from find.
func TestMovedSessionWithTheStoreDownIsNotGone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent", "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOVA_URL", "")
	ix := localIndex(t, "walrus in codex")
	if err := ix.IngestBatch(context.Background(), "pi", []Session{{SourceID: storedID, Title: "moved", StartedAt: 1, MsgCount: 1}},
		[]Message{{SourceID: storedID, Idx: 0, Role: "user", TS: 1, Text: "walrus in pi"}}); err != nil {
		t.Fatal(err)
	}
	ctx, id := context.Background(), "pi:"+storedID
	show := func() string {
		err := printTranscriptTo(ctx, io.Discard, ix, id, false, transcriptOpts{})
		if err == nil {
			t.Fatal("show found it")
		}
		return err.Error()
	}
	for _, c := range []struct {
		url  string
		down bool
	}{{"http://127.0.0.1:1", true}, {"off", false}} {
		t.Setenv("RECALL_SOVA_URL", c.url)
		open := runOpen([]string{"--print", id})
		if open == nil {
			t.Fatal("open found it")
		}
		for cmd, got := range map[string]string{"show": show(), "open": open.Error()} {
			if strings.Contains(got, "Sova did not answer") != c.down || c.down && strings.Contains(got, "prune") {
				t.Errorf("%s with store %s: %s", cmd, c.url, got)
			}
		}
		var out bytes.Buffer
		err := transcriptReader(ix)(ctx, &out, id, transcriptOpts{})
		if c.down != (err == nil) || c.down != strings.Contains(out.String(), "not shown: ") {
			t.Errorf("--context with store %s: %q, %v", c.url, out.String(), err)
		}
	}
	if got := show(); !strings.Contains(got, "recall index --full --prune") {
		t.Errorf("no store: %s", got)
	}
}

// The store answers whether it keeps a session, then fails to read it. That
// session is not gone either.
func TestStoreThatFailsAReadIsNotAGoneSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent", "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct{ From int64 }
		if b, _ := io.ReadAll(r.Body); JSONUnmarshal(b, &q) == nil && q.From == 1<<62 {
			fmt.Fprint(w, `{"stored":true}`)
			return
		}
		http.Error(w, "cannot read entry 7", http.StatusConflict)
	}))
	defer srv.Close()
	t.Setenv("RECALL_SOVA_URL", srv.URL)
	ix := localIndex(t, "walrus in codex")
	const moved = "019f5c10-0000-7e63-9a18-c07d5e36b9f2"
	if err := ix.IngestBatch(context.Background(), "pi", []Session{{SourceID: moved, Title: "moved", StartedAt: 1, MsgCount: 1}},
		[]Message{{SourceID: moved, Idx: 0, Role: "user", TS: 1, Text: "walrus in pi"}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pi:" + moved, "pi:" + storedID} { // one on the index, one only in the store
		err := printTranscriptTo(context.Background(), io.Discard, ix, id, false, transcriptOpts{})
		if err == nil || !strings.Contains(err.Error(), "cannot read entry 7") || strings.Contains(err.Error(), "prune") {
			t.Errorf("show %s: %v", id, err)
		}
	}
}

// Any answer from the store at the default URL marks it, not only find's: a
// user who only ran show still hears about it when it is down.
func TestShowMarksTheDefaultStoreSeen(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("RECALL_SOVA_URL", "")
	t.Setenv("SOVA_URL", "")
	localIndex(t, "walrus in codex")
	st := newSovaStore()
	st.URL = newFakeSova(t).srv.URL // stands in for the default URL
	if _, err := st.stored(context.Background(), storedID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.seen); err != nil {
		t.Fatalf("no marker: %v", err)
	}
}

// What a store error prints holds no credential: not the URL's, in any form,
// nor one in the reply.
func TestStoreErrorsAreMasked(t *testing.T) {
	token := "ghp_" + strings.Repeat("aB3dE6", 6)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/json") {
			fmt.Fprintf(w, `{"x": ["%s"x]}`, token)
			return
		}
		http.Error(w, "bad header "+token+"\n"+strings.Repeat("磁盘 ", 5000), 500)
	}))
	defer srv.Close()
	pass := "hunter2" + "Xq9"
	at := "@127.0.0.1:1"
	for _, c := range []struct{ url, says string }{
		{srv.URL, "500 bad header <masked>"},
		{srv.URL + "/t/" + pass, "status 500"},
		{srv.URL + "/json", "not the JSON"},
		{"http://127.0.0.1:1", "http://127.0.0.1:1 (connect: connection refused)"},
		{"http://bob:" + pass + at, "connection refused"},
		{"http://bob:" + pass + "'zzK" + at, "connection refused"},
		{"http://bob:86753" + at, "connection refused"},
		{"http://" + pass + at, "connection refused"},
		{"http://127.0.0.1:1/t/" + pass, "connection refused"},
		{"http://127.0.0.1:1?key=" + pass, "percent-encoded"},
		{"http://bob:" + pass + "/zzK" + at, "percent-encoded"},
		{"http://bob:" + pass + "#zzK" + at, "percent-encoded"},
		{"http://" + pass + "/zzK" + at, "percent-encoded"},
		{"http://bob:Zq@" + pass + "/zzK" + at, "percent-encoded"},
		{"http://bob:Zq@" + pass + "?zzK" + at, "percent-encoded"},
		{"http://bob@corp.invalid:86753/zzK" + at, "percent-encoded"},
		{"bob:" + pass + at, "percent-encoded"},
	} {
		t.Setenv("RECALL_SOVA_URL", c.url)
		ix := localIndex(t, "walrus in codex")
		s := newSearcher(ix)
		if _, err := s.Search("walrus", SearchOpts{Limit: 10}); err != nil || len(s.notes) != 1 {
			t.Fatalf("%s: notes = %v, %v", c.url, s.notes, err)
		}
		_, err := lookupSession(ix, "pi:"+storedID)
		if err == nil {
			t.Fatal("found it")
		}
		for _, got := range []string{s.notes[0], err.Error()} {
			low := strings.ToLower(got) // a host is printed in lower case
			if strings.Contains(low, strings.ToLower(pass)) || strings.Contains(got, token[8:20]) || strings.Contains(got, token[len(token)-8:]) || strings.Contains(got, "86753") ||
				!strings.Contains(got, c.says) || len(got) > 900 || !utf8.ValidString(got) {
				t.Errorf("%s: %q", c.url, got)
			}
		}
	}
}

func TestNothingListens(t *testing.T) {
	wrap := func(e error) error {
		return &url.Error{Op: "Get", URL: "x", Err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", e)}}
	}
	for _, e := range []error{syscall.ECONNREFUSED, syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EAFNOSUPPORT, syscall.EPERM, syscall.EACCES} {
		if !nothingListens(wrap(e)) {
			t.Errorf("%v: want no store", e)
		}
	}
	for _, e := range []error{syscall.ETIMEDOUT, syscall.ECONNRESET, context.DeadlineExceeded} {
		if nothingListens(wrap(e)) {
			t.Errorf("%v: want a note", e)
		}
	}
}

// A machine whose pi sessions a store keeps (.jsonl.stored files seen while
// indexing) gets the note when that store is down, with no env set: Sova's
// own CLI uses the default URL without one.
func TestFindWithStoredSessionsAndStoreDownSaysSo(t *testing.T) {
	t.Setenv("RECALL_SOVA_URL", "")
	t.Setenv("SOVA_URL", "")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "x_"+storedID+".jsonl.stored"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ad := &PiAdapter{Root: root}
	if _, _, _, err := ad.Scan(context.Background(), ""); err != nil || !ad.sawStored {
		t.Fatalf("scan: sawStored=%v err=%v", ad.sawStored, err)
	}
	ix := localIndex(t, "walrus in codex")
	if err := ix.SetMeta(metaStoreKeeps, "1"); err != nil {
		t.Fatal(err)
	}
	s := newSearcher(ix)
	s.sova.URL = "http://127.0.0.1:1" // the default URL, store down
	if _, err := s.Search("walrus", SearchOpts{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	if len(s.notes) != 1 || !strings.Contains(s.notes[0], "Sova did not answer") {
		t.Fatalf("notes = %v", s.notes)
	}
}

// SOVA_URL=off turns the store off as RECALL_SOVA_URL=off does.
func TestSovaURLOffTurnsTheStoreOff(t *testing.T) {
	t.Setenv("RECALL_SOVA_URL", "")
	t.Setenv("SOVA_URL", "off")
	if st := newSovaStore(); st != nil {
		t.Fatalf("store = %+v, want nil", st)
	}
}

// A store at the default URL that answers with an error (an old Sova with
// no /search) still gets its note: only a failed connect is silent.
func TestFindWithUnconfiguredStoreErrorSaysSo(t *testing.T) {
	t.Setenv("RECALL_SOVA_URL", "")
	t.Setenv("SOVA_URL", "")
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	s := newSearcher(localIndex(t, "walrus in codex"))
	s.sova.URL = srv.URL // stands in for the default URL
	hits, err := s.Search("walrus", SearchOpts{Limit: 10})
	if err != nil || len(hits) != 1 || hits[0].SessionID != "codex:cx1" {
		t.Fatalf("hits = %+v, %v", hits, err)
	}
	if len(s.notes) != 1 || !strings.Contains(s.notes[0], "update Sova") {
		t.Fatalf("notes = %v", s.notes)
	}
}

// show reads a session Sova keeps from its store; recall's index never had
// it.
func TestShowReadsAStoredSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sova := newFakeSova(t)
	sova.keep(t, storedID, piSession(storedID, "/work/web", "2026-12-20T21:40:00Z"),
		piMsg("user", "the walrus deploy broke", "2026-12-20T21:49:00Z"),
		piMsg("assistant", "walrus fixed with a retry", "2026-12-20T21:50:00Z"))
	t.Setenv("RECALL_SOVA_URL", sova.srv.URL)
	ix := localIndex(t, "nothing")
	var b bytes.Buffer
	if err := printTranscriptTo(context.Background(), &b, ix, "pi:"+storedID, false, transcriptOpts{Range: "0:2"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# the walrus deploy broke", "project=/work/web", "## 1 assistant", "walrus fixed with a retry"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, b.String())
		}
	}
	if s, err := lookupSession(ix, "pi:nope-0000"); err == nil {
		t.Errorf("unknown session found: %+v", s)
	}
}

// recall indexes only pi sessions still on files: never the copies an older
// Sova wrote of the sessions it keeps.
func TestPiIndexesFilesNotCopies(t *testing.T) {
	root, subs := t.TempDir(), t.TempDir()
	copies := filepath.Join(subs, "sova-store")
	writeLines(t, piPath(root, "loose"), piSession("loose", "/w", "2026-12-20T10:00:00Z"), piMsg("user", "a loose file", "2026-12-20T10:00:01Z"))
	writeLines(t, filepath.Join(copies, "2026-12-20T10-00-00-000Z_"+storedID+".jsonl"),
		piSession(storedID, "/w", "2026-12-20T10:00:00Z"), piMsg("user", "a stored copy", "2026-12-20T10:00:01Z"))
	ss, _, _, err := (&PiAdapter{Root: root, More: []string{subs}, Skip: copies}).Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 || ss[0].SourceID != "loose" {
		t.Fatalf("indexed %+v, want only the loose file", ss)
	}
	if _, err := os.Stat(copies); err != nil {
		t.Fatal(err)
	}
}

// An index that held stored pi sessions drops them, once, and keeps Codex:
// with Sova down, nothing of Codex goes and no pi row is left to go stale.
func TestIndexLeavesPiToSova(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ix := localIndex(t, "walrus in codex")
	s := []Session{{SourceID: storedID, Title: "stored", StartedAt: 1, MsgCount: 1}}
	m := []Message{{SourceID: storedID, Idx: 0, Role: "user", TS: 1, Text: "walrus in pi"}}
	if err := ix.IngestBatch(context.Background(), "pi", s, m); err != nil {
		t.Fatal(err)
	}
	if err := ix.IngestBatch(context.Background(), "claude", []Session{{SourceID: "c1", Title: "c", StartedAt: 1, MsgCount: 1}},
		[]Message{{SourceID: "c1", Idx: 0, Role: "user", TS: 1, Text: "walrus in claude"}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := leaveToSova(context.Background(), ix); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := ix.Search("walrus", SearchOpts{Limit: 10})
	if err != nil || len(hits) != 1 || hits[0].SessionID != "codex:cx1" {
		t.Fatalf("after leaving pi to Sova: %+v, %v", hits, err)
	}
}

// A session recall indexed from its file, then moved to Sova's store: what
// it wrote since is found inside it (--in pi:<id>, --in .), from Sova, and
// the old rows are not doubled. With Sova down, the file's rows answer, with
// a note: what the session wrote since is missing.
func TestFindInsideASessionThatMovedToSova(t *testing.T) {
	sova := newFakeSova(t)
	t.Setenv("RECALL_SOVA_URL", sova.srv.URL)
	head := piSession(storedID, "/work/web", "2026-12-20T21:40:00Z")
	old := piMsg("user", "the walrus deploy broke", "2026-12-20T21:49:00Z")
	ix := localIndex(t, "nothing")
	p := index.PiParser{Truncate: true}
	var msgs []Message
	for _, l := range []string{head, old} {
		if m, ok := p.Entry([]byte(l)); ok {
			m.SourceID = storedID
			msgs = append(msgs, m)
		}
	}
	if err := ix.IngestBatch(context.Background(), "pi", []Session{p.Session(storedID, len(msgs))}, msgs); err != nil {
		t.Fatal(err)
	}
	sova.keep(t, storedID, head, old, piMsg("assistant", "newmarker walrus fixed after the move", "2026-12-20T22:00:00Z"))

	s := newSearcher(ix)
	in, err := s.Search("newmarker", SearchOpts{SessionID: "pi:" + storedID, Limit: 10})
	if err != nil || len(in) != 1 || in[0].MsgIdx != 1 {
		t.Fatalf("--in after the move: %+v, %v", in, err)
	}
	both, _ := s.Search("walrus", SearchOpts{SessionID: "pi:" + storedID, Limit: 10})
	if len(both) != 2 {
		t.Fatalf("walrus inside: %+v, want the old and the new message once each", both)
	}
	sova.down = true
	s = newSearcher(ix)
	if h, _ := s.Search("walrus", SearchOpts{SessionID: "pi:" + storedID, Limit: 10}); len(h) != 1 || len(s.notes) != 1 {
		t.Fatalf("Sova down: %+v, notes %v", h, s.notes)
	}
}
