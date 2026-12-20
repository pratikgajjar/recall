package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSova serves Sova's two loopback routes over sessions held in memory.
type fakeSova struct {
	mu       sync.Mutex
	sessions map[string][]string
	froms    []int64 // every /kv/session "from", in order
	down     bool
	srv      *httptest.Server
}

func newFakeSova(t *testing.T) *fakeSova {
	f := &fakeSova{sessions: map[string][]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /kv/sessions", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		out := []storedCount{}
		for id, es := range f.sessions {
			var e struct {
				Timestamp string `json:"timestamp"`
			}
			_ = json.Unmarshal([]byte(es[len(es)-1]), &e)
			at, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
			out = append(out, storedCount{Session: id, Entries: int64(len(es)), At: at.UnixMilli()})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": out})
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
		if f.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		es, ok := f.sessions[in.Session]
		out := storedPage{Stored: ok, Next: in.From, Entries: []string{}}
		if ok && in.From < int64(len(es)) {
			f.froms = append(f.froms, in.From)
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

func (f *fakeSova) set(id string, lines ...string) {
	f.mu.Lock()
	f.sessions[id] = append([]string(nil), lines...)
	f.mu.Unlock()
}

func (f *fakeSova) add(id string, lines ...string) {
	f.mu.Lock()
	f.sessions[id] = append(f.sessions[id], lines...)
	f.mu.Unlock()
}

func (f *fakeSova) store() *sovaStore {
	return &sovaStore{URL: f.srv.URL, Client: f.srv.Client()}
}

func ingest(t *testing.T, ix *Index, ad *PiAdapter, prev string) (string, []Session, error) {
	t.Helper()
	s, m, next, err := ad.Scan(context.Background(), prev)
	if ierr := ix.IngestBatch(context.Background(), "pi", s, m); ierr != nil {
		t.Fatal(ierr)
	}
	return next, s, err
}

func findIn(t *testing.T, ix *Index, q string) int {
	t.Helper()
	res, err := ix.Search(q, SearchOpts{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return len(res)
}

// A session Sova keeps is found as its run writes it, from the store: not
// from the snapshot Sova leaves when the run ends, and not repeated.
func TestStoredSessionIndexedWhileItRuns(t *testing.T) {
	root, subs := t.TempDir(), t.TempDir()
	copies := filepath.Join(subs, "sova-store")
	sova := newFakeSova(t)
	const id = "01a2956d-cd5e-7fb1-ad8d-3b90f2ce9597"
	head := piSession(id, "/work/web", "2026-12-20T21:48:52Z")
	sova.set(id, head, piMsg("user", "alpha bravo", "2026-12-20T21:49:00Z"))
	// A stale snapshot, as Sova wrote it at an earlier run's end.
	writeLines(t, filepath.Join(copies, "2026-12-20T21-48-52-000Z_"+id+".jsonl"), head, piMsg("user", "alpha bravo", "2026-12-20T21:49:00Z"))
	ad := &PiAdapter{Root: root, More: []string{subs}, Store: sova.store(), Copies: copies}
	ix := newTestIndex(t)

	ck, _, err := ingest(t, ix, ad, "")
	if err != nil {
		t.Fatal(err)
	}
	if n := sessionMsgCount(t, ix, "pi:"+id); n != 1 {
		t.Fatalf("msg_count = %d, want 1 (the snapshot is not read too)", n)
	}
	// The run writes on; only the store has it.
	sova.add(id, piMsg("assistant", "zulu marker from the live run", "2026-12-20T22:10:00Z"))
	ck, ss, err := ingest(t, ix, ad, ck)
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 || !ss[0].Append {
		t.Fatalf("want one appended session, got %+v", ss)
	}
	if findIn(t, ix, "zulu marker") != 1 {
		t.Fatal("the live run's message is not findable")
	}
	if got := sova.froms[len(sova.froms)-1]; got != 2 {
		t.Fatalf("read from entry %d, want 2 (only what was added)", got)
	}
	if d := dupIdxRows(t, ix); d != 0 {
		t.Fatalf("%d duplicate rows", d)
	}
	// Nothing new: nothing read.
	n := len(sova.froms)
	if _, ss, err = ingest(t, ix, ad, ck); err != nil || len(ss) != 0 || len(sova.froms) != n {
		t.Fatalf("unchanged pass: %d sessions, %d reads, %v", len(ss), len(sova.froms)-n, err)
	}

	// show reads the store; open resumes it with sova open.
	msgs, err := ad.Fetch(context.Background(), id)
	if err != nil || len(msgs) != 2 || !strings.Contains(msgs[1].Text, "zulu marker") {
		t.Fatalf("Fetch = %d msgs, %v", len(msgs), err)
	}
	if got := ad.OpenURL(id); got != "sova open "+id {
		t.Fatalf("OpenURL = %q", got)
	}
}

// Moving to the store reads only what came after the snapshot recall had
// already indexed in full, so the first pass is not a reindex of every
// session; Sova going away keeps every row and says so.
func TestSnapshotSeedsAndSovaDown(t *testing.T) {
	root, subs := t.TempDir(), t.TempDir()
	copies := filepath.Join(subs, "sova-store")
	sova := newFakeSova(t)
	const id = "01a28104-cc90-74bb-846c-5e4026763e2f"
	lines := []string{
		piSession(id, "/work/web", "2026-12-16T22:41:45Z"),
		piMsg("user", "india juliet", "2026-12-16T22:41:46Z"),
		piMsg("assistant", "kilo lima", "2026-12-16T22:41:50Z"),
	}
	copyPath := filepath.Join(copies, "2026-12-16T22-41-45-987Z_"+id+".jsonl")
	writeLines(t, copyPath, lines...)
	ix := newTestIndex(t)
	// recall before the store route: snapshots only.
	ck, _, err := ingest(t, ix, &PiAdapter{Root: root, More: []string{subs}}, "")
	if err != nil {
		t.Fatal(err)
	}
	sova.set(id, append(lines, piMsg("user", "mike november", "2026-12-20T07:00:00Z"))...)
	ad := &PiAdapter{Root: root, More: []string{subs}, Store: sova.store(), Copies: copies}
	ck, ss, err := ingest(t, ix, ad, ck)
	if err != nil {
		t.Fatal(err)
	}
	if len(sova.froms) != 1 || sova.froms[0] != 3 || len(ss) != 1 || !ss[0].Append {
		t.Fatalf("reads from %v, sessions %+v: want one append from entry 3", sova.froms, ss)
	}
	if n := sessionMsgCount(t, ix, "pi:"+id); n != 3 || dupIdxRows(t, ix) != 0 {
		t.Fatalf("msg_count = %d, dups %d", n, dupIdxRows(t, ix))
	}

	// Sova stops answering: rows stay, the pass says it, and nothing that was
	// read from the store is forgotten.
	sova.mu.Lock()
	sova.down = true
	sova.mu.Unlock()
	ck2, _, err := ingest(t, ix, ad, ck)
	if err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("want a store error, got %v", err)
	}
	if findIn(t, ix, "mike november") != 1 {
		t.Fatal("a stored message was dropped while Sova was down")
	}
	if !strings.Contains(ck2, storeCkptPrefix+id) {
		t.Fatal("the stored checkpoint was dropped while Sova was down")
	}
	// The snapshot catches up meanwhile (a run ended): it replaces the
	// session's rows rather than appending at its old offset.
	appendLines(t, copyPath, piMsg("user", "mike november", "2026-12-20T07:00:00Z"), piMsg("assistant", "oscar papa", "2026-12-20T07:01:00Z"))
	ck3, ss, _ := ingest(t, ix, ad, ck2)
	if len(ss) != 1 || ss[0].Append {
		t.Fatalf("snapshot while down: want one whole session, got %+v", ss)
	}
	if n := sessionMsgCount(t, ix, "pi:"+id); n != 4 || dupIdxRows(t, ix) != 0 {
		t.Fatalf("msg_count = %d, dups %d", n, dupIdxRows(t, ix))
	}
	// Back up: the store is read whole once more and agrees.
	sova.mu.Lock()
	sova.down = false
	sova.mu.Unlock()
	sova.add(id, piMsg("assistant", "oscar papa", "2026-12-20T07:01:00Z"), piMsg("user", "quebec romeo", "2026-12-20T08:00:00Z"))
	if _, _, err := ingest(t, ix, ad, ck3); err != nil {
		t.Fatal(err)
	}
	if n := sessionMsgCount(t, ix, "pi:"+id); n != 5 || dupIdxRows(t, ix) != 0 || findIn(t, ix, "quebec romeo") != 1 {
		t.Fatalf("after Sova is back: msg_count = %d, dups %d", n, dupIdxRows(t, ix))
	}
}

// A session that goes back to a file (sova open --file) is read from that
// file whole, once Sova no longer lists it.
func TestSessionBackOnFileReplacesStoreRows(t *testing.T) {
	root, subs := t.TempDir(), t.TempDir()
	copies := filepath.Join(subs, "sova-store")
	sova := newFakeSova(t)
	const id = "01a290ba-00db-7c4d-9708-24e38c1aa857"
	lines := []string{
		piSession(id, "/work/web", "2026-12-19T23:54:00Z"),
		piMsg("user", "sierra tango", "2026-12-19T23:54:01Z"),
		piMsg("assistant", "uniform victor", "2026-12-19T23:54:02Z"),
	}
	sova.set(id, lines...)
	ad := &PiAdapter{Root: root, More: []string{subs}, Store: sova.store(), Copies: copies}
	ix := newTestIndex(t)
	ck, _, err := ingest(t, ix, ad, "")
	if err != nil {
		t.Fatal(err)
	}
	sova.mu.Lock()
	delete(sova.sessions, id)
	sova.mu.Unlock()
	writeLines(t, filepath.Join(root, "-work-web", "2026-12-19T23-54-00-027Z_"+id+".jsonl"),
		append(lines, piMsg("user", "whiskey xray", "2026-12-20T09:00:00Z"))...)
	if _, ss, err := ingest(t, ix, ad, ck); err != nil || len(ss) != 1 || ss[0].Append {
		t.Fatalf("want one whole session from the file, got %+v, %v", ss, err)
	}
	if n := sessionMsgCount(t, ix, "pi:"+id); n != 3 || dupIdxRows(t, ix) != 0 {
		t.Fatalf("msg_count = %d, dups %d", n, dupIdxRows(t, ix))
	}
	if got := ad.OpenURL(id); !strings.HasSuffix(got, "_"+id+".jsonl") {
		t.Fatalf("OpenURL = %q, want the file", got)
	}
}

// No Sova on the machine, no snapshots: files only, and nothing to report.
func TestNoSovaIsQuiet(t *testing.T) {
	root := t.TempDir()
	writeLines(t, piPath(root, "sess-1"), piSession("sess-1", "/w", "2026-05-03T08:00:00Z"), piMsg("user", "hello", "2026-05-03T08:00:01Z"))
	ad := &PiAdapter{Root: root, Store: &sovaStore{URL: "http://127.0.0.1:1", Client: http.DefaultClient}, Copies: filepath.Join(root, "nope")}
	if _, ms, _, err := ad.Scan(context.Background(), ""); err != nil || len(ms) != 1 {
		t.Fatalf("%d msgs, %v", len(ms), err)
	}
	_ = os.Remove(root)
}
