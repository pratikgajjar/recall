package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// Codex moves a rollout while recall scans, after its directory was listed:
// compressed, decompressed to resume, archived or unarchived. The session is
// on disk throughout, so the scan must emit it, or --prune drops it. The move
// runs while the scan emits "sess-first", which both listings put first.
func TestScanFindsARolloutMovedMidScan(t *testing.T) {
	const first, moved = "rollout-2026-01-01T10-00-00-first.jsonl", "rollout-2026-05-01T10-00-00-sess-zst-1.jsonl"
	plain := codexRollout("2026-05-01T10:00:00Z")
	for _, c := range []struct{ name, from, to string }{
		{"compress", "live/" + moved, "live/" + moved + ".zst"},
		{"decompress", "live/" + moved + ".zst", "live/" + moved},
		{"archive", "live/" + moved, "archived/" + moved},
		{"unarchive", "archived/" + moved, "live/" + moved},
	} {
		for _, kind := range []string{"go", "lua"} {
			t.Run(c.name+"/"+kind, func(t *testing.T) {
				root := t.TempDir()
				live, archived := filepath.Join(root, "live"), filepath.Join(root, "archived")
				write := func(rel string, plain []byte) {
					if strings.HasSuffix(rel, ".zst") {
						plain = zstCompress(t, plain)
					}
					if err := os.WriteFile(filepath.Join(root, rel), plain, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				for _, d := range []string{live, archived} {
					if err := os.Mkdir(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				write("live/"+first, bytes.ReplaceAll(plain, []byte("sess-zst-1"), []byte("sess-first")))
				write(c.from, plain)

				var ad StreamingAdapter = &CodexAdapter{Root: live, More: []string{archived}, batchSessions: 1}
				if kind == "lua" {
					l := luaAdapterFor(t, "plugins/codex.lua", live)
					l.man.roots = []string{live, archived}
					ad = l
				}
				seen, done := map[string]bool{}, false
				err := ad.ScanStream(context.Background(), "", func(ss []Session, _ []Message, _ string) error {
					for _, s := range ss {
						seen[s.SourceID] = true
					}
					if !done {
						done = true
						write(c.to, plain)
						return os.Remove(filepath.Join(root, c.from))
					}
					return nil
				})
				if err != nil || !seen["sess-first"] || !seen["sess-zst-1"] {
					t.Fatalf("seen = %v, %v; want both sessions", seen, err)
				}
			})
		}
	}
}

// moveCtx runs move at the at'th Err call: the scan asks once per entry it
// lists, so stepping at through the calls moves a log at every point of it.
type moveCtx struct {
	context.Context
	calls *int
	at    int
	move  func()
}

func (c moveCtx) Err() error {
	if *c.calls++; *c.calls == c.at {
		c.move()
	}
	return c.Context.Err()
}

// Codex moves a session between names and appends to it while scans run. At
// whatever point of a scan the move falls, the session ends up indexed once
// and whole: three messages, three rows.
func TestScanIndexesAMovingSessionOnce(t *testing.T) {
	const name = "rollout-2026-05-01T10-00-00-sess-zst-1.jsonl"
	const live, archived, zst = "live/" + name, "archived/" + name, "live/" + name + ".zst"
	plain := codexRollout("2026-05-01T10:00:00Z") // two messages
	grown := append(append([]byte{}, plain...), []byte(codexMsg("user", "resumed", "2026-05-01T11:00:00Z")+"\n")...)
	type disk map[string][]byte // what is there; the other names are not
	for _, c := range []struct {
		name          string
		first, second disk // each scanned; first may be nil
		mid, after    disk // mid: put in place during the second scan; after: before the last one
	}{
		{"decompressed and resumed", disk{live: plain}, disk{zst: plain}, disk{live: grown}, nil},
		{"unarchived and resumed", disk{live: plain}, disk{archived: plain}, disk{live: grown}, nil},
		{"both forms on disk for a while", disk{live: plain}, disk{zst: plain}, disk{zst: plain, live: grown}, disk{live: grown}},
		{"resumed, then archived again", disk{archived: plain}, disk{live: grown}, disk{archived: grown}, nil},
		{"resumed mid-scan, then archived again", nil, disk{archived: plain}, disk{live: grown}, disk{archived: grown}},
		{"continued, then archived", nil, disk{live: plain}, disk{archived: grown}, nil},
		{"continued, then compressed", disk{live: plain}, disk{live: plain}, disk{zst: grown}, nil},
	} {
		for _, kind := range []string{"go", "lua"} {
			t.Run(c.name+"/"+kind, func(t *testing.T) {
				moved := 0
				for at := 1; at <= 40; at++ {
					root := t.TempDir()
					must := func(err error) {
						if t.Helper(); err != nil {
							t.Fatal(err)
						}
					}
					put := func(d disk) {
						for _, rel := range []string{live, archived, zst} {
							if data, ok := d[rel]; !ok {
								_ = os.Remove(filepath.Join(root, rel))
							} else {
								if rel == zst {
									data = zstCompress(t, data)
								}
								must(os.WriteFile(filepath.Join(root, rel), data, 0o644))
							}
						}
					}
					roots := []string{filepath.Join(root, "live"), filepath.Join(root, "archived")}
					must(os.Mkdir(roots[0], 0o755))
					must(os.Mkdir(roots[1], 0o755))
					var ad StreamingAdapter = &CodexAdapter{Root: roots[0], More: roots[1:]}
					if kind == "lua" {
						l := luaAdapterFor(t, "plugins/codex.lua", roots[0])
						l.man.roots, l.batchSessions = roots, 0
						ad = l
					}
					ix, ckpt := newTestIndex(t), ""
					scan := func(ctx context.Context) {
						must(ad.ScanStream(ctx, ckpt, func(ss []Session, mm []Message, next string) error {
							ckpt = next
							return ix.IngestBatch(context.Background(), "codex", ss, mm)
						}))
					}
					ctx := context.Background()
					if c.first != nil {
						put(c.first)
						scan(ctx)
					}
					put(c.second)
					calls, before := 0, moved
					scan(moveCtx{ctx, &calls, at, func() { moved++; put(c.mid) }})
					if moved == before {
						break // past the scan's last call
					}
					if c.after != nil {
						put(c.after)
					}
					scan(ctx)
					var rows, distinct, count, ended int64
					must(ix.DB().QueryRow(`SELECT count(*), count(DISTINCT idx) FROM messages_fts`).Scan(&rows, &distinct))
					must(ix.DB().QueryRow(`SELECT msg_count, ended_at FROM sessions`).Scan(&count, &ended))
					if rows != 3 || distinct != 3 || count != 3 || ended != 1777633200000 {
						t.Errorf("move at call %d: rows = %d, distinct = %d, msg_count = %d, ended_at = %d; want 3 of each, ended 11:00", at, rows, distinct, count, ended)
					}
				}
				if moved < 3 {
					t.Errorf("moved at %d points only", moved)
				}
			})
		}
	}
}

// With both forms on disk Codex reads and appends to the plain log only, so
// the older .zst never replaces it in the index.
func TestPlainLogWinsOverItsStaleZst(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-05-01T10-00-00-sess-zst-1.jsonl")
	stale := codexRollout("2026-05-01T10:00:00Z")
	newer := append(append([]byte{}, stale...), []byte(codexMsg("user", "a newer message", "2026-05-01T11:00:00Z")+"\n")...)
	if err := os.WriteFile(path, newer, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".zst", zstCompress(t, stale), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, ad := range map[string]Adapter{
		"go":  &CodexAdapter{Root: root, batchSessions: 1},
		"lua": luaAdapterFor(t, "plugins/codex.lua", root),
	} {
		ss, mm, _, err := ad.Scan(context.Background(), "")
		if err != nil || len(ss) != 1 || mm[len(mm)-1].Text != "a newer message" {
			t.Errorf("%s: sessions = %+v, last message = %+v, %v", name, ss, mm[len(mm)-1], err)
		}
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
