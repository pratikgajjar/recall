package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// codexRollout builds one rollout line set in the shape codex writes.
func codexRollout(ts string) []byte {
	return []byte(
		`{"type":"session_meta","payload":{"id":"sess-zst-1","cwd":"/work/acme","timestamp":"` + ts + `"}}` + "\n" +
			`{"type":"response_item","timestamp":"` + ts + `","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"zstd rollout body"}]}}` + "\n" +
			`{"type":"response_item","timestamp":"` + ts + `","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":\"go build ./...\"}"}}` + "\n")
}

// TestCodexReadsZstdRollouts pins the compression-aware path. With
// local_thread_store_compression = true codex rewrites every rollout to
// rollout-*.jsonl.zst in place; an adapter matching only ".jsonl" saw 13 of
// 16,388 sessions on a real machine, and `index --prune` then deleted the rest.
func TestCodexReadsZstdRollouts(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "2026", "05", "01")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	plain := codexRollout("2026-05-01T10:00:00Z")
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	compressed := enc.EncodeAll(plain, nil)
	enc.Close()

	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-05-01T10-00-00-sess-zst-1.jsonl.zst"), compressed, 0o644); err != nil {
		t.Fatal(err)
	}

	ad := &CodexAdapter{Root: root}
	ss, mm, _, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(ss) != 1 || ss[0].SourceID != "sess-zst-1" || ss[0].Project != "/work/acme" {
		t.Fatalf("sessions = %+v", ss)
	}
	if len(mm) != 2 {
		t.Fatalf("messages = %d, want 2 (%+v)", len(mm), mm)
	}
	if mm[0].Text != "zstd rollout body" {
		t.Errorf("message text = %q", mm[0].Text)
	}

	// Fetch must find the compressed log too, or `recall show` breaks for it.
	msgs, err := ad.Fetch(context.Background(), "sess-zst-1")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(msgs) != 2 {
		t.Errorf("fetch = %d messages, want 2", len(msgs))
	}

	// A second scan of an unchanged .zst emits nothing (size+mtime skip).
	_, _, ckpt, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	ss2, mm2, _, err := ad.Scan(context.Background(), ckpt)
	if err != nil || len(ss2) != 0 || len(mm2) != 0 {
		t.Fatalf("second scan = %d sessions, %d messages, %v; want none", len(ss2), len(mm2), err)
	}
}

func zstCompress(t *testing.T, plain []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(plain, nil)
}

// Codex archives a session by moving its rollout to ~/.codex/archived_sessions.
// One codex source over both trees keeps it at codex:<id>, indexed once: a
// second source indexed it twice (doubled hits and usage) until a prune.
func TestCodexArchiveMoveKeepsOneSession(t *testing.T) {
	live, archived := t.TempDir(), t.TempDir()
	name := "rollout-2026-05-01T10-00-00-sess-zst-1.jsonl"
	if err := os.WriteFile(filepath.Join(live, name), codexRollout("2026-05-01T10:00:00Z"), 0o644); err != nil {
		t.Fatal(err)
	}
	ad := &CodexAdapter{Root: live, More: []string{archived}}
	ix := newTestIndex(t)
	ctx := context.Background()
	ss, mm, ckpt, err := ad.Scan(ctx, "")
	if err != nil || ix.IngestBatch(ctx, "codex", ss, mm) != nil {
		t.Fatalf("scan: %v", err)
	}
	if err := os.Rename(filepath.Join(live, name), filepath.Join(archived, name)); err != nil {
		t.Fatal(err)
	}
	ss, mm, _, err = ad.Scan(ctx, ckpt)
	if err != nil || len(ss) != 1 || ss[0].Source != "codex" || ss[0].SourceID != "sess-zst-1" {
		t.Fatalf("rescan after archive = %+v, %v", ss, err)
	}
	if err := ix.IngestBatch(ctx, "codex", ss, mm); err != nil {
		t.Fatal(err)
	}
	counts, err := ix.Counts()
	if err != nil || len(counts) != 1 || counts["codex"] != 1 {
		t.Fatalf("counts = %v, %v; want codex:1 only", counts, err)
	}
	hits, err := ix.Search("zstd", SearchOpts{Limit: 10})
	if err != nil || len(hits) != 1 {
		t.Fatalf("hits = %+v, %v; want one", hits, err)
	}
	if msgs, err := ad.Fetch(ctx, "sess-zst-1"); err != nil || len(msgs) != 2 {
		t.Fatalf("fetch archived = %d, %v", len(msgs), err)
	}
}

// A .zst cut short still indexes what decoded, so --prune keeps the session,
// and saves no state, so the next scan reads it again.
func TestCodexTruncatedZstIndexesWhatDecoded(t *testing.T) {
	root := t.TempDir()
	plain := codexRollout("2026-05-01T10:00:00Z")
	// Two frames: the first holds the meta line and the user message.
	cut := len(plain) - len(`{"type":"response_item","timestamp":"2026-05-01T10:00:00Z","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":\"go build ./...\"}"}}`+"\n")
	data := append(zstCompress(t, plain[:cut]), zstCompress(t, plain[cut:])...)
	data = data[:len(data)-4]
	path := filepath.Join(root, "rollout-2026-05-01T10-00-00-sess-zst-1.jsonl.zst")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	ad := &CodexAdapter{Root: root}
	ss, mm, ckpt, err := ad.Scan(context.Background(), "")
	if err != nil || len(ss) != 1 || len(mm) == 0 {
		t.Fatalf("scan = %+v, %d msgs, %v; want the session with what decoded", ss, len(mm), err)
	}
	ss2, _, _, err := ad.Scan(context.Background(), ckpt)
	if err != nil || len(ss2) != 1 {
		t.Fatalf("rescan = %+v, %v; want it read again", ss2, err)
	}
}

// The bundled codex plugin, which replaces the Go adapter once installed,
// reads .zst rollouts and the archive the same way.
func TestLuaParityCodexZst(t *testing.T) {
	live, archived := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(archived, "rollout-2026-05-01T10-00-00-sess-zst-1.jsonl.zst"),
		zstCompress(t, codexRollout("2026-05-01T10:00:00Z")), 0o644); err != nil {
		t.Fatal(err)
	}
	lua := luaAdapterFor(t, "plugins/codex.lua", live)
	lua.man.roots = []string{live, archived}
	assertParity(t, "codex", &CodexAdapter{Root: live, More: []string{archived}}, lua)
	ss, _, ckpt, err := lua.Scan(context.Background(), "")
	if err != nil || len(ss) != 1 {
		t.Fatalf("lua scan = %+v, %v", ss, err)
	}
	if ss2, _, _, err := lua.Scan(context.Background(), ckpt); err != nil || len(ss2) != 0 {
		t.Fatalf("lua rescan = %+v, %v; want none", ss2, err)
	}
}

// goneEntry is a directory entry whose file went away after the listing.
type goneEntry struct{ name string }

func (g goneEntry) Name() string               { return g.name }
func (g goneEntry) IsDir() bool                { return false }
func (g goneEntry) Type() fs.FileMode          { return 0 }
func (g goneEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrNotExist }

// Codex compresses a rollout while recall walks: the listing has the .jsonl,
// which is gone, and not the .zst. The scan reads the .zst, or --prune would
// drop a session still on disk.
func TestCodexReadsARolloutCompressedMidScan(t *testing.T) {
	root := t.TempDir()
	name := "rollout-2026-05-01T10-00-00-sess-zst-1.jsonl"
	if err := os.WriteFile(filepath.Join(root, name+".zst"), zstCompress(t, codexRollout("2026-05-01T10:00:00Z")), 0o644); err != nil {
		t.Fatal(err)
	}
	ad := &CodexAdapter{Root: root}
	var got []Session
	nextMap := map[string]fileState{}
	be := newBatchEmitter(func(ss []Session, _ []Message, _ string) error { got = append(got, ss...); return nil }, func() string { return "" }, 0)
	if err := ad.scanFile(context.Background(), filepath.Join(root, name), goneEntry{name}, nil, nextMap, be); err != nil {
		t.Fatal(err)
	}
	if err := be.flush(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SourceID != "sess-zst-1" {
		t.Fatalf("sessions = %+v", got)
	}
	if _, ok := nextMap[filepath.Join(root, name+".zst")]; !ok {
		t.Fatalf("state not saved under the .zst: %v", nextMap)
	}
}

// Only a decode error counts as a cut-short .zst: any other failure (a
// plugin error, a timeout) indexes nothing rather than a partial transcript.
func TestZstDamagedOnlyForDecodeErrors(t *testing.T) {
	root := t.TempDir()
	d := zstCompress(t, codexRollout("2026-05-01T10:00:00Z"))
	p := filepath.Join(root, "rollout-x.jsonl.zst")
	if err := os.WriteFile(p, d[:len(d)-4], 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := (&CodexAdapter{Root: root}).parse(context.Background(), p, 0, 0, "", true)
	if !zstDamaged(err) {
		t.Fatalf("cut-short decode error %v not marked", err)
	}
	if zstDamaged(context.DeadlineExceeded) || zstDamaged(errors.New("plugin error")) {
		t.Fatal("a non-decode error passed for damage")
	}
	if got := logName("/x/abc.jsonl.zst"); got != "abc.jsonl" {
		t.Fatalf("logName = %q", got)
	}
}

// A line plugin that names a session after its file (claude, cursor-agent)
// gives a compressed log the id it had before compression.
func TestLuaZstKeepsTheFileID(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "-work-api")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","timestamp":"2026-05-01T10:00:00Z","cwd":"/work/api","message":{"role":"user","content":"hello zst"}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "abc-123.jsonl.zst"), zstCompress(t, []byte(line)), 0o644); err != nil {
		t.Fatal(err)
	}
	ss, _, _, err := luaAdapterFor(t, "plugins/claude.lua", root).Scan(context.Background(), "")
	if err != nil || len(ss) != 1 || ss[0].SourceID != "abc-123" {
		t.Fatalf("sessions = %+v, %v; want id abc-123", ss, err)
	}
}
