package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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
				step := 1
				if kind == "lua" {
					step = 3 // the same scan code: enough to see it is used
				}
				ix := newTestIndex(t)
				for at := 1; at <= 40; at += step {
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
					ckpt := ""
					for _, table := range []string{"sessions", "sessions_fts", "messages_fts"} {
						_, err := ix.DB().Exec("DELETE FROM " + table)
						must(err)
					}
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
				if moved < 3/step {
					t.Errorf("moved at %d points only", moved)
				}
			})
		}
	}
}

// Several logs can carry one session id: a reverted thread keeps its old log,
// and a plugin can index a subagent's under its parent's id. Compressing or archiving
// the one Codex is done with leaves the session as the index has it. Read as a
// new log, it replaced the title and every message of the one in use.
func TestMovingAColdLogKeepsTheSession(t *testing.T) {
	const old, cur = "rollout-2026-05-01T10-00-00-s1.jsonl", "rollout-2026-05-20T10-00-00-s1_r2.jsonl"
	day := func(d int) time.Time { return time.Date(2026, 5, d, 10, 0, 0, 0, time.UTC) }
	for _, kind := range []string{"go", "lua"} {
		for _, to := range []string{"live/" + old + ".zst", "archived/" + old} {
			for _, upgrade := range []bool{false, true} { // upgrade: no state for the old log, as recall never read this form
				t.Run(fmt.Sprintf("%s/%s/upgrade=%v", kind, to, upgrade), func(t *testing.T) {
					root := t.TempDir()
					live, archived := filepath.Join(root, "live"), filepath.Join(root, "archived")
					if err := os.MkdirAll(archived, 0o755); err != nil {
						t.Fatal(err)
					}
					stamp := func(path string, d int) {
						if err := os.Chtimes(path, day(d), day(d)); err != nil {
							t.Fatal(err)
						}
					}
					writeLines(t, filepath.Join(live, old), codexMeta("s1", "/w", "2026-05-01T10:00:00Z"),
						codexMsg("user", "old alpha", "2026-05-01T10:00:00Z"), codexMsg("user", "old beta", "2026-05-01T10:01:00Z"))
					stamp(filepath.Join(live, old), 1)
					var ad StreamingAdapter = &CodexAdapter{Root: live, More: []string{archived}}
					if kind == "lua" {
						l := luaAdapterFor(t, "plugins/codex.lua", live)
						l.man.roots, l.batchSessions = []string{live, archived}, 0
						ad = l
					}
					ix, ckpt := newTestIndex(t), ""
					scan := func(title string, want int) {
						t.Helper()
						if err := ad.ScanStream(context.Background(), ckpt, func(ss []Session, mm []Message, next string) error {
							ckpt = next
							return ix.IngestBatch(context.Background(), "codex", ss, mm)
						}); err != nil {
							t.Fatal(err)
						}
						var got string
						var n int
						if err := ix.DB().QueryRow(`SELECT title, msg_count FROM sessions`).Scan(&got, &n); err != nil || got != title || n != want {
							t.Fatalf("title = %q, msg_count = %d, %v; want %q, %d", got, n, err, title, want)
						}
					}
					scan("old alpha", 2)
					writeLines(t, filepath.Join(live, cur), codexMeta("s1", "/w", "2026-05-20T10:00:00Z"),
						codexMsg("user", "current gamma", "2026-05-20T10:00:00Z"), codexMsg("user", "current delta", "2026-05-20T10:01:00Z"), codexMsg("user", "current epsilon", "2026-05-20T10:02:00Z"))
					stamp(filepath.Join(live, cur), 20)
					scan("current gamma", 3)
					if upgrade {
						m := parseFileCkpt(ckpt)
						delete(m, filepath.Join(live, old))
						ckpt = encodeFileCkpt(m)
					}
					data, err := os.ReadFile(filepath.Join(live, old))
					if err != nil {
						t.Fatal(err)
					}
					if strings.HasSuffix(to, ".zst") {
						data = zstCompress(t, data)
					}
					if err := os.WriteFile(filepath.Join(root, to), data, 0o644); err != nil {
						t.Fatal(err)
					}
					stamp(filepath.Join(root, to), 1) // Codex keeps the time
					if err := os.Remove(filepath.Join(live, old)); err != nil {
						t.Fatal(err)
					}
					scan("current gamma", 3)
					appendLines(t, filepath.Join(live, cur), codexMsg("user", "current zeta", "2026-05-20T10:03:00Z"))
					stamp(filepath.Join(live, cur), 21)
					scan("current gamma", 4)
				})
			}
		}
	}
}

// Logs that share a session id come, grow, are compressed, archived and back,
// in any order between two scans, with both adapters, any batch size, and scans
// that stop halfway. An
// incremental scan then holds every message a full scan finds, each once, and
// none that is on no log.
func TestSharedSessionIsWhatAFullScanFinds(t *testing.T) {
	seeds := 8 // CI's share; more to look further
	if n, err := strconv.Atoi(os.Getenv("RECALL_SHARED_ITER")); err == nil && n > 0 {
		seeds = n
	}
	for _, kind := range []string{"go", "lua"} {
		for seed := range uint64(seeds) {
			t.Run(fmt.Sprintf("%s/%d", kind, seed), func(t *testing.T) {
				rnd := rand.New(rand.NewPCG(seed, 31))
				root := t.TempDir()
				roots := []string{filepath.Join(root, "live"), filepath.Join(root, "archived")}
				for _, r := range roots {
					if err := os.Mkdir(r, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				batch := int(seed % 3)
				var ad StreamingAdapter = &CodexAdapter{Root: roots[0], More: roots[1:], batchSessions: batch}
				if kind == "lua" {
					l := luaAdapterFor(t, "plugins/codex.lua", roots[0])
					l.man.roots, l.batchSessions = roots, batch
					ad = l
				}
				type log struct {
					name    string
					root, n int
					zst     bool
					data    []byte
				}
				var logs []*log
				clock := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
				path := func(l *log) string {
					p := filepath.Join(roots[l.root], l.name)
					if l.zst {
						p += ".zst"
					}
					return p
				}
				write := func(l *log) {
					data := l.data
					if l.zst {
						data = zstCompress(t, data)
					}
					if err := os.WriteFile(path(l), data, 0o644); err != nil {
						t.Fatal(err)
					}
					clock = clock.Add(time.Minute)
					if err := os.Chtimes(path(l), clock, clock); err != nil {
						t.Fatal(err)
					}
				}
				say := func(l *log, n int) {
					for range n {
						l.data = append(l.data, codexMsg("user", fmt.Sprintf("%s says %d", l.name, l.n), "2026-05-01T10:00:00Z")+"\n"...)
						l.n++
					}
				}
				ix, ckpt := newTestIndex(t), ""
				var did []string
				for range 8 {
					for range 1 + rnd.IntN(3) {
						if op := rnd.IntN(5); len(logs) == 0 || op == 0 && len(logs) < 4 {
							l := &log{name: fmt.Sprintf("rollout-2026-05-01T10-%02d-00-%c.jsonl", rnd.IntN(60), 'a'+rune(len(logs)))}
							l.data = []byte(codexMeta("s1", "/w", "2026-05-01T10:00:00Z") + "\n")
							say(l, 1+rnd.IntN(4))
							logs = append(logs, l)
							write(l)
							did = append(did, "new "+l.name)
						} else {
							l := logs[rnd.IntN(len(logs))]
							was := path(l)
							switch op {
							case 1:
								l.zst = !l.zst
							case 2:
								l.root = 1 - l.root
							default:
								l.zst = false
								say(l, 1+rnd.IntN(3))
							}
							if err := os.Remove(was); err != nil {
								t.Fatal(err)
							}
							write(l)
							did = append(did, was[len(root):]+" -> "+path(l)[len(root):])
						}
					}
					did = append(did, "scan")
					if rnd.IntN(3) == 0 { // one that stops first, after some batches
						left := rnd.IntN(3)
						_ = ad.ScanStream(context.Background(), ckpt, func(ss []Session, mm []Message, next string) error {
							if left--; left < 0 {
								return errors.New("interrupted")
							}
							ckpt = next
							return ix.IngestBatch(context.Background(), "codex", ss, mm)
						})
					}
					if err := ad.ScanStream(context.Background(), ckpt, func(ss []Session, mm []Message, next string) error {
						ckpt = next
						return ix.IngestBatch(context.Background(), "codex", ss, mm)
					}); err != nil {
						t.Fatal(err)
					}
					rows, err := ix.DB().Query(`SELECT idx, text FROM messages_fts`)
					if err != nil {
						t.Fatal(err)
					}
					got := map[string]int{}
					for rows.Next() {
						var idx int
						var text string
						if err := rows.Scan(&idx, &text); err != nil {
							t.Fatal(err)
						}
						got[fmt.Sprint(idx, " ", text)]++
					}
					rows.Close()
					want := map[int]string{}
					_, mm, _, err := collectScan(context.Background(), &CodexAdapter{Root: roots[0], More: roots[1:]}, "")
					if err != nil {
						t.Fatal(err)
					}
					for _, m := range mm {
						want[m.Idx] = m.Text // the later one wins, as in ingest
					}
					for idx, text := range want {
						if got[fmt.Sprint(idx, " ", text)] == 0 {
							t.Errorf("no %d %q", idx, text)
						}
					}
					for m, n := range got {
						if n != 1 {
							t.Errorf("%q is there %d times", m, n)
						}
					}
					if t.Failed() {
						t.Fatalf("index %v\nafter %s", got, strings.Join(did, "\n"))
					}
				}
			})
		}
	}
}

// newSharedLogs is a codex source of either kind over live and archived, and a
// scan of it into an index that reports the messages it then holds.
func newSharedLogs(t *testing.T, kind string) (live, archived string, scan func(full bool) string, sent *int) {
	root := t.TempDir()
	live, archived = filepath.Join(root, "live"), filepath.Join(root, "archived")
	for _, d := range []string{live, archived} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var ad StreamingAdapter = &CodexAdapter{Root: live, More: []string{archived}}
	if kind == "lua" {
		l := luaAdapterFor(t, "plugins/codex.lua", live)
		l.man.roots, l.batchSessions = []string{live, archived}, 0
		ad = l
	}
	ix, ckpt := newTestIndex(t), ""
	sent = new(int)
	return live, archived, func(full bool) string {
		t.Helper()
		if full {
			ckpt = ""
		}
		if err := ad.ScanStream(context.Background(), ckpt, func(ss []Session, mm []Message, next string) error {
			ckpt = next
			*sent += len(mm)
			return ix.IngestBatch(context.Background(), "codex", ss, mm)
		}); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := ix.DB().QueryRow(`SELECT coalesce(group_concat(text, ' '), '') FROM (SELECT text FROM messages_fts ORDER BY idx, text)`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}, sent
}

func sharedLog(from, to int, prefix string) []string {
	lines := []string{codexMeta("s1", "/w", "2026-05-01T10:00:00Z")}
	for i := from; i < to; i++ {
		lines = append(lines, codexMsg("user", fmt.Sprint(prefix, i), "2026-05-01T10:00:00Z"))
	}
	return lines
}

// Two copies of one log on disk, an old one restored to the archive say, are
// two logs: the shorter does not replace the longer.
func TestCopyOfALogKeepsTheLongerOne(t *testing.T) {
	const name = "rollout-2026-05-01T10-00-00-s1.jsonl"
	for _, kind := range []string{"go", "lua"} {
		live, archived, scan, _ := newSharedLogs(t, kind)
		writeLines(t, filepath.Join(live, name), sharedLog(0, 5, "m")...)
		writeLines(t, filepath.Join(archived, name), sharedLog(0, 2, "m")...)
		for _, full := range []bool{false, false, true} {
			if got := scan(full); got != "m0 m1 m2 m3 m4" {
				t.Errorf("%s, full %v: %s", kind, full, got)
			}
		}
	}
}

// The longer copy also gives the session its counts and times, whichever was
// written last.
func TestCopyOfALogLeadsByLength(t *testing.T) {
	const name = "rollout-2026-05-01T10-00-00-s1.jsonl"
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, age := range []time.Duration{-time.Hour, 0, time.Hour} {
		long := logRead{path: "live/" + name, msgs: make([]Message, 3), st: fileState{MTime: base.UnixNano()}, sess: Session{SourceID: "s1"}}
		short := logRead{path: "archived/" + name + ".zst", msgs: make([]Message, 2), st: fileState{MTime: base.Add(age).UnixNano()}, sess: Session{SourceID: "s1"}}
		if !long.leads(short) || short.leads(long) {
			t.Errorf("a copy written %v later leads the longer log", age)
		}
	}
}

// A .zst that Codex wrote again, longer, is read from its start: an offset
// into one is not an offset into the other.
func TestLongerZstIsReadWhole(t *testing.T) {
	for _, kind := range []string{"go", "lua"} {
		live, _, scan, _ := newSharedLogs(t, kind)
		path := filepath.Join(live, "rollout-2026-05-01T10-00-00-s1.jsonl.zst")
		for _, n := range []int{2, 40} {
			if err := os.WriteFile(path, zstCompress(t, []byte(strings.Join(sharedLog(0, n, "m"), "\n")+"\n")), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := len(strings.Fields(scan(false))); got != n {
				t.Errorf("%s: %d messages, want %d", kind, got, n)
			}
		}
	}
}

// A log that cannot be read for one scan is read by the next that can.
func TestUnreadableLogComesBack(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	for _, kind := range []string{"go", "lua"} {
		for _, names := range [][2]string{{"a", "b"}, {"b", "a"}} {
			live, _, scan, _ := newSharedLogs(t, kind)
			long, short := filepath.Join(live, "rollout-"+names[0]+".jsonl"), filepath.Join(live, "rollout-"+names[1]+".jsonl")
			writeLines(t, long, sharedLog(0, 5, "long")...)
			writeLines(t, short, sharedLog(0, 2, "short")...)
			want := scan(false)
			if err := os.Chmod(long, 0); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(short)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(short+".zst", zstCompress(t, data), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(short); err != nil {
				t.Fatal(err)
			}
			scan(false)
			if err := os.Chmod(long, 0o644); err != nil {
				t.Fatal(err)
			}
			if got := scan(false); got != want || !strings.Contains(got, "long4") {
				t.Errorf("%s %v: %s; want %s", kind, names, got, want)
			}
		}
	}
}

// A session with more logs than a batch holds is not read again for each.
func TestManyLogsOfOneSessionStayLinear(t *testing.T) {
	const logs, each = 30, 400 // a batch holds 10,000 messages
	for _, kind := range []string{"go"} {
		live, _, scan, sent := newSharedLogs(t, kind)
		for i := range logs {
			writeLines(t, filepath.Join(live, fmt.Sprintf("rollout-%03d.jsonl", i)), sharedLog(0, each+i, fmt.Sprintf("l%d-", i))...)
		}
		if got := scan(false); !strings.Contains(got, "l29-0 ") || !strings.HasSuffix(got, fmt.Sprintf("l29-%d", each+logs-2)) {
			t.Errorf("%s: %.200s", kind, got)
		}
		if all := logs*each + logs*(logs-1)/2; *sent > 2*all {
			t.Errorf("%s: %d messages indexed for %d", kind, *sent, all)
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

// forkedLogs writes a session and two forks of it, whose logs repeat the
// parent's header and first message after their own header.
func forkedLogs(t *testing.T, dir string) (parent, fork1, fork2 string) {
	t.Helper()
	const at = "2026-05-01T10:00:00Z"
	parent = filepath.Join(dir, "rollout-2026-05-01T10-00-00-par.jsonl")
	fork1 = filepath.Join(dir, "rollout-2026-05-01T09-00-00-fk1.jsonl") // listed before the parent
	fork2 = filepath.Join(dir, "rollout-2026-05-01T11-00-00-fk2.jsonl")
	writeLines(t, parent, codexMeta("par", "/work/parent", at),
		codexMsg("user", "p0", at), codexMsg("user", "p1", at), codexMsg("user", "p2", at))
	for _, id := range []string{"fk1", "fk2"} {
		writeLines(t, map[string]string{"fk1": fork1, "fk2": fork2}[id], codexMeta(id, "/work/"+id, "2026-05-01T12:00:00Z"),
			codexMeta("par", "/work/parent", at), codexMsg("user", "p0", at), codexMsg("user", id+"-1", "2026-05-01T12:00:01Z"))
	}
	return parent, fork1, fork2
}

// sessionTexts lists each session with its project, count and messages.
func sessionTexts(t *testing.T, ix *Index) string {
	t.Helper()
	rows, err := ix.DB().Query(`SELECT source_id || ' ' || project || ' ' || msg_count || ': ' ||
		(SELECT group_concat(text, ' ') FROM (SELECT text FROM messages_fts WHERE session_pk = s.id ORDER BY idx, text))
		FROM sessions s ORDER BY source_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

const forkedWant = "fk1 /work/fk1 2: p0 fk1-1\nfk2 /work/fk2 2: p0 fk2-1\npar /work/parent 3: p0 p1 p2"

// A fork's log is its own session, also when it grows.
func TestCodexForkIsItsOwnSession(t *testing.T) {
	for _, kind := range []string{"go", "lua"} {
		root := t.TempDir()
		_, fork1, _ := forkedLogs(t, root)
		var ad StreamingAdapter = &CodexAdapter{Root: root}
		if kind == "lua" {
			ad = luaAdapterFor(t, "plugins/codex.lua", root)
		}
		ix, ckpt := newTestIndex(t), ""
		scan := func() string {
			if err := ad.ScanStream(context.Background(), ckpt, func(ss []Session, mm []Message, next string) error {
				ckpt = next
				return ix.IngestBatch(context.Background(), "codex", ss, mm)
			}); err != nil {
				t.Fatal(err)
			}
			return sessionTexts(t, ix)
		}
		if got := scan(); got != forkedWant {
			t.Errorf("%s:\n%s\nwant\n%s", kind, got, forkedWant)
		}
		// Grown by a header of the parent's again, as a second fork makes.
		appendLines(t, fork1, codexMeta("par", "/work/parent", "2026-05-01T10:00:00Z"), codexMsg("user", "fk1-2", "2026-05-01T12:00:02Z"))
		want := strings.Replace(forkedWant, "2: p0 fk1-1", "3: p0 fk1-1 fk1-2", 1)
		if got := scan(); got != want {
			t.Errorf("%s, grown:\n%s\nwant\n%s", kind, got, want)
		}
	}
}

// An index made up to v0.15.2 holds forks under the parent's id, over its
// messages. The next scan gives each its own, once, though no log changed: also
// when Codex moved a log in between, when the scan stops at any batch on the
// way, when it cannot read the parent, and when the last scan forgot the forks,
// as one stopped early does, and v0.15.1 when they are compressed or archived.
func TestCodexMisfiledForksGetTheirOwn(t *testing.T) {
	stopped := errors.New("stopped")
	const gone = "par /work/parent 3: p0 p1 p2"
	const news = "new0 /n 1: n\nnew1 /n 1: n\n"
	for _, c := range []struct {
		name string
		do   func(t *testing.T, archived, parent, fork1, fork2 string)
		want string
	}{
		{"as they were", nil, forkedWant},
		{"compressed", func(t *testing.T, _, _, fork1, fork2 string) {
			for _, p := range []string{fork1, fork2} {
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(os.WriteFile(p+".zst", zstCompress(t, b), 0o644), os.Remove(p)); err != nil {
					t.Fatal(err)
				}
			}
		}, forkedWant},
		{"archived", func(t *testing.T, archived, parent, fork1, fork2 string) {
			for _, p := range []string{parent, fork1, fork2} {
				if err := os.Rename(p, filepath.Join(archived, filepath.Base(p))); err != nil {
					t.Fatal(err)
				}
			}
		}, forkedWant},
		{"deleted", func(t *testing.T, _, _, fork1, fork2 string) {
			if err := errors.Join(os.Remove(fork1), os.Remove(fork2)); err != nil {
				t.Fatal(err)
			}
		}, gone},
		{"parent unreadable once", func(t *testing.T, _, parent, _, _ string) {
			if err := os.Chmod(parent, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := os.ReadFile(parent); err == nil {
				t.Skip("this user reads any file")
			}
		}, forkedWant},
	} {
		t.Run(c.name, func(t *testing.T) {
			for n := range 14 {
				stopAt, forgot := n%7, n >= 7 // stopAt 0: runs to its end
				if forgot && c.want == gone {
					break // nothing is left that names the parent
				}
				live, archived := t.TempDir(), t.TempDir()
				parent, fork1, fork2 := forkedLogs(t, live)
				ix, old := newTestIndex(t), map[string]fileState{}
				for _, p := range []string{parent, fork1, fork2} {
					st, err := os.Stat(p)
					if err != nil {
						t.Fatal(err)
					}
					if p == parent || !forgot {
						old[p] = fileState{Size: st.Size(), MTime: st.ModTime().UnixNano(), Offset: st.Size(), Idx: 2, SID: "par"}
					}
				}
				ckpt := encodeFileCkpt(old)
				if err := ix.IngestBatch(context.Background(), "codex", []Session{{Source: "codex", SourceID: "par", Project: "/work/parent", MsgCount: 2}},
					[]Message{{SourceID: "par", Idx: 0, Role: "user", Text: "p0"}, {SourceID: "par", Idx: 1, Role: "user", Text: "fk2-1"}, {SourceID: "par", Idx: 2, Role: "user", Text: "p2"}}); err != nil {
					t.Fatal(err)
				}
				for i := range 2 { // batches between the parent and fork2
					writeLines(t, filepath.Join(live, fmt.Sprintf("rollout-2026-05-01T10-30-00-new%d.jsonl", i)),
						codexMeta(fmt.Sprint("new", i), "/n", "2026-05-01T10:30:00Z"), codexMsg("user", "n", "2026-05-01T10:30:00Z"))
				}
				if c.do != nil {
					c.do(t, archived, parent, fork1, fork2)
				}
				sent := 0
				scan := func(stop int) {
					batches := 0
					sent = 0
					ad := &CodexAdapter{Root: live, More: []string{archived}, batchSessions: 1}
					err := ad.ScanStream(context.Background(), ckpt, func(ss []Session, mm []Message, next string) error {
						if batches++; batches == stop {
							return stopped
						}
						sent += len(mm)
						ckpt = next
						return ix.IngestBatch(context.Background(), "codex", ss, mm)
					})
					if err != nil && !errors.Is(err, stopped) {
						t.Fatal(err)
					}
				}
				scan(stopAt)
				if c.name == "parent unreadable once" {
					if err := os.Chmod(parent, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				scan(0)
				want := strings.Replace(c.want, "par ", news+"par ", 1)
				if got := sessionTexts(t, ix); got != want {
					t.Errorf("forgot %v, stopped at batch %d:\n%s\nwant\n%s", forgot, stopAt, got, want)
				}
				if scan(0); sent != 0 {
					t.Errorf("forgot %v, stopped at batch %d: %d messages sent again", forgot, stopAt, sent)
				}
			}
		})
	}
}

// A damaged .zst keeps no state, so only its headers show that it is a fork.
func TestCodexDamagedForkFreesItsParent(t *testing.T) {
	root := t.TempDir()
	parent, fork1, fork2 := forkedLogs(t, root)
	lines := []string{codexMeta("fk2", "/work/fk2", "2026-05-01T12:00:00Z"), codexMeta("par", "/work/parent", "2026-05-01T10:00:00Z")}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 { // several zstd blocks: the first ones decode
		lines = append(lines, codexMsg("user", fmt.Sprintf("%x", rng.Uint64()), "2026-05-01T12:00:01Z"))
	}
	z := zstCompress(t, []byte(strings.Join(lines, "\n")+"\n"))
	if err := errors.Join(os.Remove(fork1), os.Remove(fork2), os.WriteFile(fork2+".zst", z[:len(z)/2], 0o644)); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	ckpt := encodeFileCkpt(map[string]fileState{parent: {Size: st.Size(), MTime: st.ModTime().UnixNano(), Offset: st.Size(), Idx: 3, SID: "par"}})
	_, msgs, _, err := (&CodexAdapter{Root: root}).Scan(context.Background(), ckpt)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(msgsFor(msgs, "par")); got != 3 {
		t.Errorf("%d of the parent's messages read again, want 3", got)
	}
	if len(msgsFor(msgs, "fk2")) == 0 {
		t.Error("nothing of the damaged fork read")
	}
}

// Many forks of one session whose log is gone are read once each.
func TestCodexManyMisfiledForksAreReadOnce(t *testing.T) {
	root, old := t.TempDir(), map[string]fileState{}
	const forks = 30
	for i := range forks {
		p := filepath.Join(root, fmt.Sprintf("rollout-2026-05-01T11-00-00-fk%02d.jsonl", i))
		writeLines(t, p, codexMeta(fmt.Sprintf("fk%02d", i), "/w", "2026-05-01T11:00:00Z"), codexMeta("par", "/w", "2026-05-01T10:00:00Z"), codexMsg("user", "p0", "2026-05-01T10:00:00Z"))
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		old[p] = fileState{Size: st.Size(), MTime: st.ModTime().UnixNano(), Offset: st.Size(), Idx: 1, SID: "par"}
	}
	if err := (&CodexAdapter{Root: root}).dropMisfiled(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	reads, next := 0, map[string]fileState{}
	ad := &CodexAdapter{Root: root}
	be := newBatchEmitter(func([]Session, []Message, string) error { return nil }, func() string { return "" }, 0)
	logs := newSessionLogs(be, old, next, func(p string) (logRead, error) {
		reads++
		return ad.readWhole(context.Background(), p)
	})
	if err := ad.walk(func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return ad.scanFile(context.Background(), p, d, logs)
	}); err != nil {
		t.Fatal(err)
	}
	if err := logs.finish(); err != nil || reads != forks || len(next) != forks {
		t.Errorf("%d reads, %d states, %v; want %d of each", reads, len(next), err, forks)
	}
}

// A log whose name holds another id than its header is not read again each scan.
func TestCodexLogNamedOtherwiseIsReadOnce(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-05-01T10-00-00-other.jsonl")
	writeLines(t, path, codexMeta("s1", "/w", "2026-05-01T10:00:00Z"), codexMsg("user", "m0", "2026-05-01T10:00:00Z"))
	ad := &CodexAdapter{Root: root}
	_, _, ckpt, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 3; i++ {
		appendLines(t, path, codexMsg("user", fmt.Sprint("m", i), "2026-05-01T10:00:00Z"))
		for _, want := range []int{1, 0} {
			_, mm, next, err := ad.Scan(context.Background(), ckpt)
			if err != nil || len(mm) != want {
				t.Fatalf("%d messages, %v; want %d", len(mm), err, want)
			}
			ckpt = next
		}
	}
}
