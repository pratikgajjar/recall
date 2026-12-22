package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/pratikgajjar/recall/index"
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
	f.add("system:sova#0000000002000#00", "walruses are fed at noon", 2000, 10, "https://github.com/x/sova/commit/a1b2c3d")
	f.add("system:sova#0000000001000#00", "otters sleep holding hands", 1000, 11)
	f.add("person:U1#0000000003000#00", "likes green apples", 3000, 12)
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
	if msgs[0].Idx != 0 || !strings.HasPrefix(msgs[0].Text, "otters sleep holding hands") ||
		msgs[1].Idx != 1 || !strings.Contains(msgs[1].Text, "src: https://github.com/x/sova/commit/a1b2c3d") ||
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
	if err != nil || len(got) != 1 || !strings.HasPrefix(got[0].Text, "likes green apples") {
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
	if err := ix.SetMeta("ckpt:work-memory", "cursor"); err != nil {
		t.Fatal(err)
	}
	if n, err := ix.ForgetSource("work-memory"); err != nil || n != 1 {
		t.Fatalf("ForgetSource = %d, %v; want 1", n, err)
	}
	// A kept checkpoint made a reinstalled plugin index nothing until --full.
	if got := ix.GetMeta("ckpt:work-memory"); got != "" {
		t.Fatalf("checkpoint kept: %q", got)
	}
	hits, err := ix.Search("wombat", SearchOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Source != "pi" {
		t.Fatalf("after forgetting work-memory: %+v", hits)
	}
}

// TestPluginRemoveKeepsWhatAnotherAdapterOwns: removing a plugin that
// overrides a built-in, or shares an id with another plugin, deletes only the
// file; a name that is not a bare stem is refused.
func TestPluginRemoveKeepsWhatAnotherAdapterOwns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "index.sqlite")
	t.Setenv("RECALL_INDEX", path)
	dir := filepath.Join(home, ".recall", "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	plugin := func(file, id string) {
		src := "return { id = \"" + id + "\", kind = \"file\", roots = { \"~/notes\" }, glob = \"*.md\",\n" +
			"  file = function(doc) return { id = doc.path }, {} end }\n"
		if err := os.WriteFile(filepath.Join(dir, file), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plugin("codex.lua", "codex")
	plugin("notes.lua", "memory")
	plugin("notes2.lua", "memory")
	if err := os.WriteFile(filepath.Join(home, "victim.lua"), []byte("return { id = \"memory\" }"), 0o644); err != nil {
		t.Fatal(err)
	}
	ix, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, src := range []string{"codex", "memory"} {
		s := []Session{{SourceID: src + "-doc", Title: src, StartedAt: 1, MsgCount: 1}}
		m := []Message{{SourceID: src + "-doc", Role: "user", TS: 1, Text: "kestrel " + src}}
		if err := ix.IngestBatch(ctx, src, s, m); err != nil {
			t.Fatal(err)
		}
	}
	ix.Close()

	for _, bad := range []string{"../victim", "../../victim", ".hidden", "a/b"} {
		if err := runPluginRemove([]string{bad}); err == nil {
			t.Fatalf("remove %q: want an error", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "victim.lua")); err != nil {
		t.Fatalf("victim.lua deleted: %v", err)
	}
	for _, name := range []string{"codex", "notes"} {
		if err := runPluginRemove([]string{name}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, name+".lua")); !os.IsNotExist(err) {
			t.Fatalf("%s.lua still installed: %v", name, err)
		}
	}
	ix, err = index.OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { ix.Close() }()
	hits, err := ix.Search("kestrel", SearchOpts{})
	if err != nil || len(hits) != 2 {
		t.Fatalf("documents another adapter owns were forgotten: %+v, %v", hits, err)
	}
	ix.Close()
	// The last plugin with an id takes its documents with it.
	if err := runPluginRemove([]string{"notes2"}); err != nil {
		t.Fatal(err)
	}
	ix, err = index.OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	hits, err = ix.Search("kestrel", SearchOpts{})
	if err != nil || len(hits) != 1 || hits[0].Source != "codex" {
		t.Fatalf("after the last memory plugin went: %+v, %v", hits, err)
	}
}
