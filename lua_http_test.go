package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeMemory serves notes over HTTP: the ones written
// after ?since, oldest write first, one JSON object per line.
type fakeMemory struct {
	mu    sync.Mutex
	notes []map[string]any
	reqs  []string
}

func (f *fakeMemory) add(sk, text string, atMs, wroteMs int64, src ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	subject, _, _ := strings.Cut(sk, "#")
	f.notes = append(f.notes, map[string]any{"sk": sk, "subject": subject, "text": text, "src": src,
		"how": "seen", "writer": "test", "atMs": atMs, "wroteMs": wroteMs})
}

func (f *fakeMemory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	f.reqs = append(f.reqs, r.URL.Query().Get("since"))
	enc := json.NewEncoder(w)
	for _, n := range f.notes {
		if n["wroteMs"].(int64) > since {
			_ = enc.Encode(n)
		}
	}
}

func sovaMemoryAdapter(t *testing.T, url string) *luaAdapter {
	t.Helper()
	man, err := readLuaManifest("testdata/http-notes.lua")
	if err != nil {
		t.Fatal(err)
	}
	man.url = url + "/memory?since={since}"
	return &luaAdapter{path: "testdata/http-notes.lua", man: man}
}

// TestLuaHTTPSovaMemory: one document per subject with its notes in time
// order; a pass with nothing new reads only the delta and emits nothing; a
// new note re-emits just its subject, whole.
func TestLuaHTTPSovaMemory(t *testing.T) {
	f := &fakeMemory{}
	f.add("system:sova#0000000002000#00", "decisions are kept 30 days", 2000, 10, "https://github.com/x/sova/commit/dbc59f4")
	f.add("system:sova#0000000001000#00", "tasks keep their ask", 1000, 11)
	f.add("person:U1#0000000003000#00", "prefers short posts", 3000, 12)
	srv := httptest.NewServer(f)
	defer srv.Close()
	ad := sovaMemoryAdapter(t, srv.URL)
	if !ad.Available() {
		t.Fatal("a listening service is available")
	}

	sessions, msgs, ckpt, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 || ckpt != "12" {
		t.Fatalf("sessions = %+v, ckpt = %q", sessions, ckpt)
	}
	sova := sessions[0]
	if sova.SourceID != "system:sova" || sova.Title != "system:sova" || sova.MsgCount != 2 || sova.StartedAt != 1000 || sova.EndedAt != 2000 {
		t.Fatalf("system:sova = %+v", sova)
	}
	if msgs[0].Idx != 0 || !strings.HasPrefix(msgs[0].Text, "tasks keep their ask") ||
		msgs[1].Idx != 1 || !strings.Contains(msgs[1].Text, "src: https://github.com/x/sova/commit/dbc59f4") ||
		!strings.Contains(msgs[1].Text, "how: seen · id: system:sova#0000000002000#00") || msgs[1].Role != "memory" {
		t.Fatalf("messages out of time order or missing src/how: %+v", msgs[:2])
	}

	f.reqs = nil
	sessions, _, _, err = ad.Scan(context.Background(), ckpt)
	if err != nil || len(sessions) != 0 || strings.Join(f.reqs, ",") != "12" {
		t.Fatalf("unchanged pass: sessions=%d err=%v requests=%v", len(sessions), err, f.reqs)
	}

	f.add("system:sova#0000000000500#00", "an older fact written late", 500, 13)
	sessions, msgs, ckpt, err = ad.Scan(context.Background(), "12")
	if err != nil || len(sessions) != 1 || sessions[0].SourceID != "system:sova" || len(msgs) != 3 || ckpt != "13" {
		t.Fatalf("changed pass: sessions=%+v msgs=%d ckpt=%q err=%v", sessions, len(msgs), ckpt, err)
	}
	if !strings.HasPrefix(msgs[0].Text, "an older fact written late") {
		t.Fatalf("a late note sorts by when it happened: %q", msgs[0].Text)
	}

	got, err := ad.Fetch(context.Background(), "person:U1")
	if err != nil || len(got) != 1 || !strings.HasPrefix(got[0].Text, "prefers short posts") {
		t.Fatalf("fetch = %+v, %v", got, err)
	}
}

// TestLuaHTTPUnreachableIsUnavailable: where the service doesn't run, the
// plugin is skipped rather than failing the index.
func TestLuaHTTPUnreachableIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if sovaMemoryAdapter(t, url).Available() {
		t.Fatal("a closed port is not available")
	}
}

func TestCheckLocalURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"http://127.0.0.1:7717/memory?since={since}": true,
		"http://localhost:7717/x":                    true,
		"http://[::1]:7717/x":                        true,
		"http://example.com/x":                       false,
		"http://10.0.0.5:7717/x":                     false,
		"file:///etc/passwd":                         false,
		"":                                           false,
	} {
		if err := checkLocalURL(raw); (err == nil) != ok {
			t.Errorf("checkLocalURL(%q) = %v, want ok=%v", raw, err, ok)
		}
	}
}

// TestSourceFamily: source:memory also selects work-memory, so `recall
// memory` searches every memory source; other sources stay exact.
func TestSourceFamily(t *testing.T) {
	ix := newTestIndex(t)
	ctx := context.Background()
	for _, src := range []string{"memory", "work-memory", "pi"} {
		s := []Session{{SourceID: src + "-doc", Title: src + " doc", StartedAt: 1, MsgCount: 1}}
		m := []Message{{SourceID: src + "-doc", Role: "memory", TS: 1, Text: "quokka fact from " + src}}
		if err := ix.IngestBatch(ctx, src, s, m); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := ix.Search("quokka", SearchOpts{Source: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, h := range hits {
		got[h.Source] = true
	}
	if !got["memory"] || !got["work-memory"] || got["pi"] {
		t.Fatalf("source:memory selected %v", got)
	}
	hits, _ = ix.Search("quokka", SearchOpts{Source: "pi"})
	if len(hits) != 1 || hits[0].Source != "pi" {
		t.Fatalf("source:pi selected %+v", hits)
	}
}

// TestForgetSource: removing a plugin forgets its documents and only its.
func TestForgetSource(t *testing.T) {
	ix := newTestIndex(t)
	ctx := context.Background()
	for _, src := range []string{"work-memory", "pi"} {
		s := []Session{{SourceID: src + "-doc", Title: src + " doc", StartedAt: 1, MsgCount: 1}}
		m := []Message{{SourceID: src + "-doc", Role: "memory", TS: 1, Text: "wombat fact from " + src}}
		if err := ix.IngestBatch(ctx, src, s, m); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := ix.ForgetSource("work-memory"); err != nil || n != 1 {
		t.Fatalf("ForgetSource = %d, %v; want 1", n, err)
	}
	hits, err := ix.Search("wombat", SearchOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Source != "pi" {
		t.Fatalf("after forgetting work-memory: %+v", hits)
	}
}
