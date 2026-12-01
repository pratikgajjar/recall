package main

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// luaAdapterFor loads a repo plugin but points its roots at a test fixture dir.
func luaAdapterFor(t *testing.T, pluginPath, root string) *luaAdapter {
	t.Helper()
	man, err := readLuaManifest(pluginPath)
	if err != nil {
		t.Fatalf("manifest %s: %v", pluginPath, err)
	}
	man.roots = []string{root}
	return &luaAdapter{path: pluginPath, man: man, batchSessions: 1}
}

func sortSessions(s []Session) {
	sort.Slice(s, func(i, j int) bool { return s[i].SourceID < s[j].SourceID })
}
func sortMessages(m []Message) {
	sort.Slice(m, func(i, j int) bool {
		if m[i].SourceID != m[j].SourceID {
			return m[i].SourceID < m[j].SourceID
		}
		return m[i].Idx < m[j].Idx
	})
}

// assertParity scans a fixture with both the built-in Go adapter and the Lua
// plugin and asserts the normalized output is identical.
func assertParity(t *testing.T, label string, goAd, luaAd Adapter) {
	t.Helper()
	gs, gm, _, err := goAd.Scan(context.Background(), "")
	if err != nil {
		t.Fatalf("%s: go scan: %v", label, err)
	}
	ls, lm, _, err := luaAd.Scan(context.Background(), "")
	if err != nil {
		t.Fatalf("%s: lua scan: %v", label, err)
	}
	compareSessions(t, label, gs, ls)
	compareMessages(t, label, gm, lm)
}

func compareSessions(t *testing.T, label string, want, got []Session) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: session count: go=%d lua=%d", label, len(want), len(got))
	}
	sortSessions(want)
	sortSessions(got)
	for i := range want {
		w, g := want[i], got[i]
		if w.Source != g.Source || w.SourceID != g.SourceID || w.Project != g.Project ||
			w.Title != g.Title || w.StartedAt != g.StartedAt || w.EndedAt != g.EndedAt ||
			w.MsgCount != g.MsgCount || w.Append != g.Append {
			t.Errorf("%s: session mismatch:\n  go  = %+v\n  lua = %+v", label, w, g)
		}
	}
}

func compareMessages(t *testing.T, label string, want, got []Message) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: message count: go=%d lua=%d", label, len(want), len(got))
	}
	sortMessages(want)
	sortMessages(got)
	for i := range want {
		w, g := want[i], got[i]
		if w.SourceID != g.SourceID || w.Idx != g.Idx || w.Role != g.Role || w.TS != g.TS || w.Text != g.Text {
			t.Errorf("%s: message %d mismatch:\n  go  = %+v\n  lua = %+v", label, i, w, g)
		}
	}
}

func TestLuaParityClaude(t *testing.T) {
	root := t.TempDir()
	writeLines(t, filepath.Join(root, "-work-acme-api", "sess-claude-1.jsonl"),
		claudeUser("fix the auth bug", "2026-05-01T10:00:00Z", "/work/acme-api"),
		claudeAssistant("On it.", "2026-05-01T10:00:05Z"),
	)
	assertParity(t, "claude", &ClaudeAdapter{Root: root}, luaAdapterFor(t, "plugins/claude.lua", root))
}

func TestLuaParityCodex(t *testing.T) {
	root := t.TempDir()
	writeLines(t, codexPath(root, "sess-codex-1"),
		codexMeta("sess-codex-1", "/work/api", "2026-05-02T09:00:00Z"),
		codexMsg("user", "add retry logic", "2026-05-02T09:00:03Z"),
		codexMsg("assistant", "Added.", "2026-05-02T09:00:08Z"),
		codexCall("shell", `{"cmd":"go test"}`, "2026-05-02T09:00:09Z"),
	)
	assertParity(t, "codex", &CodexAdapter{Root: root}, luaAdapterFor(t, "plugins/codex.lua", root))
}

func TestLuaParityPi(t *testing.T) {
	root := t.TempDir()
	writeLines(t, piPath(root, "sess-pi-1"),
		piSession("sess-pi-1", "/work/web", "2026-05-03T08:00:00Z"),
		piMsg("user", "refactor the parser", "2026-05-03T08:00:02Z"),
		piMsg("assistant", "Sure.", "2026-05-03T08:00:06Z"),
	)
	assertParity(t, "pi", &PiAdapter{Root: root}, luaAdapterFor(t, "plugins/pi.lua", root))
}

// TestLuaCursorKVIncremental exercises the watermark-driven resume path of the
// kv kind: a first pass indexes everything, a no-op pass re-emits nothing, and
// after a new composer lands (higher rowid) only that composer comes back.
// Mirrors the Go adapter's TestCursorIncrementalByRowID.
func TestLuaCursorKVIncremental(t *testing.T) {
	userDir := t.TempDir()
	addCursorComposers(t, userDir, tComposer{
		id: "c1", createdAt: 1700000000000,
		bubbles: []tBubble{{id: "b1", typ: 1, text: "first chat"}},
	})
	db := filepath.Join(userDir, "globalStorage", "state.vscdb")
	ad := luaAdapterForKV(t, "plugins/cursor.lua", db)

	// First pass: index c1, get a non-empty checkpoint.
	s1, m1, next, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(s1) != 1 || len(m1) != 1 || s1[0].SourceID != "c1" {
		t.Fatalf("first pass: sessions=%+v msgs=%+v", s1, m1)
	}
	if next == "" {
		t.Fatal("watermark kind must emit a non-empty checkpoint")
	}

	// No-op pass: nothing changed, so nothing re-emitted.
	s0, _, next0, err := ad.Scan(context.Background(), next)
	if err != nil {
		t.Fatal(err)
	}
	if len(s0) != 0 {
		t.Fatalf("no-op resume should yield 0 sessions, got %d", len(s0))
	}

	// A new composer appears with a higher rowid.
	addCursorComposers(t, userDir, tComposer{
		id: "c2", createdAt: 1700000100000,
		bubbles: []tBubble{{id: "b9", typ: 1, text: "second chat"}},
	})
	s2, m2, _, err := ad.Scan(context.Background(), next0)
	if err != nil {
		t.Fatal(err)
	}
	if len(s2) != 1 || s2[0].SourceID != "c2" || len(m2) != 1 || m2[0].Text != "second chat" {
		t.Fatalf("incremental pass should return only c2, got sessions=%+v msgs=%+v", s2, m2)
	}
}

// TestLuaCursorKVResumeAfterEditedComposer proves that touching an existing
// composer's bubble (new bubble row → higher rowid) re-emits that whole
// composer on the next pass, so edits aren't missed.
func TestLuaCursorKVResumeAfterEditedComposer(t *testing.T) {
	userDir := t.TempDir()
	addCursorComposers(t, userDir, tComposer{
		id: "c1", createdAt: 1700000000000,
		bubbles: []tBubble{{id: "b1", typ: 1, text: "original"}},
	})
	db := filepath.Join(userDir, "globalStorage", "state.vscdb")
	ad := luaAdapterForKV(t, "plugins/cursor.lua", db)

	_, _, next, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}

	// Append a second bubble to the SAME composer (a higher rowid in the table).
	addCursorBubble(t, userDir, "c1", tBubble{id: "b2", typ: 2, text: "a reply"})
	s, m, _, err := ad.Scan(context.Background(), next)
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 1 || s[0].SourceID != "c1" {
		t.Fatalf("edited composer should re-emit c1, got %+v", s)
	}
	// The re-emitted composer carries its full message set (not just the delta),
	// since kv sessions are whole-session replaces, not appends.
	if len(m) != 2 {
		t.Fatalf("re-emit should carry all 2 bubbles, got %d", len(m))
	}
}

// TestLuaParityCursor proves the `kind = "kv"` plumbing reaches Cursor's
// sqlite-backed composers and that cursor.lua reproduces what the Go adapter
// extracts from the same DB. Project mapping (which the Go adapter reads from
// workspaceStorage) is intentionally not in v1 of cursor.lua, so we compare
// every Session field except Project.
//
// For an ad-hoc real-data check against your own Cursor history (not committed
// because it only runs on a macOS box that has Cursor installed):
//
//	go test -run TestLuaParityCursor  # hermetic; for live data, point a
//	# luaAdapterForKV at ~/Library/Application Support/Cursor/User/globalStorage/state.vscdb
func TestLuaParityCursor(t *testing.T) {
	userDir := t.TempDir()
	addCursorComposers(t, userDir,
		tComposer{
			id: "c1", name: "", createdAt: 1700000000000,
			bubbles: []tBubble{
				{id: "b1", typ: 1, text: "investigate the race condition"},
				{id: "b2", typ: 2, text: "Looking now."},
				{id: "b3", typ: 9, text: "[tool] grep result"},
			},
		},
		tComposer{
			id: "c2", name: "named composer", createdAt: 1700000050000,
			bubbles: []tBubble{
				{id: "bA", typ: 1, text: "hello there"},
			},
		},
	)
	addCursorWorkspace(t, userDir, "ws1", "/work/acme-api", "c1", "c2")

	goAd := &CursorAdapter{UserDir: userDir}
	db := filepath.Join(userDir, "globalStorage", "state.vscdb")
	luaAd := luaAdapterForKV(t, "plugins/cursor.lua", db)

	gs, gm, _, err := goAd.Scan(context.Background(), "")
	if err != nil {
		t.Fatalf("go scan: %v", err)
	}
	ls, lm, _, err := luaAd.Scan(context.Background(), "")
	if err != nil {
		t.Fatalf("lua scan: %v", err)
	}
	compareSessionsIgnoreProject(t, "cursor", gs, ls)
	compareMessages(t, "cursor", gm, lm)

	// Fetch round-trips through the same plugin.
	full, err := luaAd.Fetch(context.Background(), "c1")
	if err != nil {
		t.Fatalf("lua fetch: %v", err)
	}
	if len(full) != 3 || full[0].Role != "user" || full[1].Role != "assistant" || full[2].Role != "tool" {
		t.Fatalf("fetch = %+v", full)
	}
}

// luaAdapterForKV loads a kv-kind plugin but points its source at a test DB.
func luaAdapterForKV(t *testing.T, pluginPath, dbPath string) *luaAdapter {
	t.Helper()
	man, err := readLuaManifest(pluginPath)
	if err != nil {
		t.Fatalf("manifest %s: %v", pluginPath, err)
	}
	man.source = dbPath
	return &luaAdapter{path: pluginPath, man: man, batchSessions: 1}
}

// compareSessionsIgnoreProject is compareSessions minus the Project field.
// Used where the Lua port reaches a parity-tested source but its v1 manifest
// doesn't yet model the auxiliary scan that yields the project path.
func compareSessionsIgnoreProject(t *testing.T, label string, want, got []Session) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: session count: go=%d lua=%d", label, len(want), len(got))
	}
	sortSessions(want)
	sortSessions(got)
	for i := range want {
		w, g := want[i], got[i]
		if w.Source != g.Source || w.SourceID != g.SourceID ||
			w.Title != g.Title || w.StartedAt != g.StartedAt || w.EndedAt != g.EndedAt ||
			w.MsgCount != g.MsgCount || w.Append != g.Append {
			t.Errorf("%s: session mismatch:\n  go  = %+v\n  lua = %+v", label, w, g)
		}
	}
}

// TestLuaParityClaudeArrayToolResult guards the real-world case (found by
// `recall plugin test` on a live transcript) where tool_result content is an
// array, not a string. The Go adapter skips it; the Lua plugin must too.
func TestLuaParityClaudeArrayToolResult(t *testing.T) {
	root := t.TempDir()
	raw := `{"type":"assistant","timestamp":"2026-05-01T10:00:10Z","message":{"role":"assistant","content":[{"type":"text","text":"done"},{"type":"tool_result","content":[{"type":"text","text":"ignored array"}]}]}}`
	writeLines(t, filepath.Join(root, "-work-x", "sess-arr.jsonl"),
		claudeUser("run it", "2026-05-01T10:00:00Z", "/work/x"),
		raw,
	)
	assertParity(t, "claude-array-toolresult", &ClaudeAdapter{Root: root}, luaAdapterFor(t, "plugins/claude.lua", root))
}

// TestLuaParityClaudeIncremental proves the offset-resume / append path matches
// too — the hard part the Go adapters get right.
func TestLuaParityClaudeIncremental(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "-work-acme-api", "sess-claude-2.jsonl")
	writeLines(t, path,
		claudeUser("start the refactor", "2026-05-01T10:00:00Z", "/work/acme-api"),
		claudeAssistant("Sure.", "2026-05-01T10:00:05Z"),
	)
	goAd := &ClaudeAdapter{Root: root}
	luaAd := luaAdapterFor(t, "plugins/claude.lua", root)

	_, _, goNext, err := goAd.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, luaNext, err := luaAd.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}

	appendLines(t, path, claudeUser("now run the tests", "2026-05-01T10:01:00Z", "/work/acme-api"))

	gs, gm, _, err := goAd.Scan(context.Background(), goNext)
	if err != nil {
		t.Fatal(err)
	}
	ls, lm, _, err := luaAd.Scan(context.Background(), luaNext)
	if err != nil {
		t.Fatal(err)
	}
	compareSessions(t, "claude-incremental", gs, ls)
	compareMessages(t, "claude-incremental", gm, lm)
	if len(ls) != 1 || !ls[0].Append || len(lm) != 1 || lm[0].Idx != 2 || lm[0].Text != "now run the tests" {
		t.Fatalf("unexpected append delta: sessions=%+v msgs=%+v", ls, lm)
	}
}

// TestLuaCursorAgent verifies cursor-agent.lua against a fixture cloned from
// a real `cursor-agent --print` run (~/.cursor/projects/<slug>/agent-transcripts
// /<id>/<id>.jsonl). There is no Go adapter for cursor-agent, so we assert the
// normalized output directly: session id == file basename, project == slug,
// user text with the <timestamp>/<user_query> wrappers stripped, tool_use
// rendered as "[tool_use:Name]", per-message ts == 0, and the session dated by
// file mtime (the transcript has no per-event timestamps).
func TestLuaCursorAgent(t *testing.T) {
	root := t.TempDir()
	sid := "b7c04e91-0000-4d2e-8a3f-1c5b90247def"
	path := filepath.Join(root, "tmp-cursor-sandbox", "agent-transcripts", sid, sid+".jsonl")
	writeLines(t, path,
		`{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Friday, Apr 24, 2026, 1:10 PM (UTC-7)</timestamp> <user_query>\nCreate hello.txt\n</user_query>"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"[REDACTED]"},{"type":"tool_use","name":"Write","input":{"path":"/tmp/hello.txt","contents":"hi"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"[REDACTED]"},{"type":"tool_use","name":"Read","input":{"path":"/tmp/hello.txt"}},{"type":"tool_use","name":"StrReplace","input":{"path":"/tmp/hello.txt","old_string":"hi","new_string":"bye"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Done."}]}}`,
	)

	ad := luaAdapterFor(t, "plugins/cursor-agent.lua", root)
	sessions, msgs, _, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("want 1 session, got %d", len(sessions))
	}
	s := sessions[0]
	if s.Source != "cursor-agent" {
		t.Errorf("source = %q (want cursor-agent)", s.Source)
	}
	if s.SourceID != sid {
		t.Errorf("source_id = %q (want %s)", s.SourceID, sid)
	}
	if s.Project != "tmp-cursor-sandbox" {
		t.Errorf("project = %q (want tmp-cursor-sandbox slug)", s.Project)
	}
	// Dated by file mtime (writeLines just created it), not left at epoch 0,
	// so it sorts by recency and honors --since.
	if s.StartedAt == 0 {
		t.Error("started_at = 0; want file mtime (cursor-agent dates sessions by mtime)")
	}

	if len(msgs) != 4 {
		t.Fatalf("want 4 messages, got %d: %+v", len(msgs), msgs)
	}
	// The <timestamp> and <user_query> wrappers must be stripped from the title.
	if strings.Contains(s.Title, "<timestamp>") || strings.Contains(s.Title, "<user_query>") {
		t.Errorf("title still has wrapper markup: %q", s.Title)
	}
	want := []struct {
		role     string
		contains []string
		absent   []string
	}{
		{"user", []string{"Create hello.txt"}, []string{"<timestamp>", "<user_query>", "</user_query>"}},
		{"assistant", []string{"[REDACTED]", "[tool_use:Write]"}, nil},
		{"assistant", []string{"[tool_use:Read]", "[tool_use:StrReplace]"}, nil},
		{"assistant", []string{"Done."}, nil},
	}
	for i, w := range want {
		if msgs[i].Role != w.role {
			t.Errorf("msg[%d].role = %q (want %q)", i, msgs[i].Role, w.role)
		}
		for _, sub := range w.contains {
			if !strings.Contains(msgs[i].Text, sub) {
				t.Errorf("msg[%d].text missing %q: %q", i, sub, msgs[i].Text)
			}
		}
		for _, sub := range w.absent {
			if strings.Contains(msgs[i].Text, sub) {
				t.Errorf("msg[%d].text should have stripped %q: %q", i, sub, msgs[i].Text)
			}
		}
		if msgs[i].TS != 0 {
			t.Errorf("msg[%d].ts = %d (want 0; cursor-agent has no per-event timestamps)", i, msgs[i].TS)
		}
	}
}

// TestLuaParityCursorAgent pins the built-in CursorAgentAdapter and the bundled
// cursor-agent.lua to identical output, so the Go adapter (which auto-indexes)
// and the Lua override template can't drift — same contract as the other core
// sources.
func TestLuaParityCursorAgent(t *testing.T) {
	root := t.TempDir()
	sid := "a1b2c3d4-0000-4444-8888-aaaabbbbcccc"
	writeLines(t, filepath.Join(root, "home-user-proj", "agent-transcripts", sid, sid+".jsonl"),
		`{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Friday, Apr 24, 2026, 1:10 PM (UTC-7)</timestamp> <user_query> refactor the parser </user_query>"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"[REDACTED]"},{"type":"tool_use","name":"Read","input":{"path":"/x"}}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Write"}]}}`,
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Done."}]}}`,
	)
	assertParity(t, "cursor-agent", &CursorAgentAdapter{Root: root}, luaAdapterFor(t, "plugins/cursor-agent.lua", root))
}

// TestLuaObsidian proves recall is not chat-specific: a Markdown vault indexes
// through the same contract, with no Go changes.
func TestLuaObsidian(t *testing.T) {
	root := t.TempDir()
	note := filepath.Join(root, "vault", "architecture.md")
	writeLines(t, note, "# Indexing design", "", "We use FTS5 over excerpts.")

	ad := luaAdapterFor(t, "plugins/obsidian.lua", root)
	sessions, msgs, _, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("want 1 note-session, got %d", len(sessions))
	}
	s := sessions[0]
	if s.Source != "obsidian" || s.SourceID != note {
		t.Errorf("session id = %q (want %q)", s.SourceID, note)
	}
	if s.Title != "Indexing design" {
		t.Errorf("title = %q (want first heading)", s.Title)
	}
	if len(msgs) != 1 || msgs[0].Role != "note" {
		t.Fatalf("want 1 note record, got %+v", msgs)
	}
	if !strings.Contains(msgs[0].Text, "FTS5 over excerpts") {
		t.Errorf("note body not indexed: %q", msgs[0].Text)
	}

	// Fetch round-trips the full note by its id.
	full, err := ad.Fetch(context.Background(), note)
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 1 || !strings.Contains(full[0].Text, "Indexing design") {
		t.Fatalf("fetch = %+v", full)
	}
}

func TestLuaMemoryIndexesTopicsNotGeneratedIndex(t *testing.T) {
	root := t.TempDir()
	writeLines(t, filepath.Join(root, "MEMORY.md"), "# generated index", "- feedback.md")
	topic := filepath.Join(root, "feedback.md")
	writeLines(t, topic, "---", "name: Prefer direct tools", "description: Avoid wrappers", "type: feedback", "---", "", "Use the native CLI.")

	ad := luaAdapterFor(t, "plugins/memory.lua", root)
	sessions, msgs, _, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].SourceID != topic || sessions[0].Title != "Prefer direct tools" {
		t.Fatalf("sessions = %+v", sessions)
	}
	if len(msgs) != 1 || msgs[0].Role != "memory" || !strings.Contains(msgs[0].Text, "Use the native CLI") {
		t.Fatalf("messages = %+v", msgs)
	}
}

func TestLuaSkillIndexesMirroredCatalog(t *testing.T) {
	root := t.TempDir()
	original := "/skills/librarian/SKILL.md"
	base := "/skills/librarian"
	doc := filepath.Join(root, "librarian.md")
	writeLines(t, doc,
		"# librarian",
		"Source: "+original,
		"Base: "+base,
		"Description: Cache remote repository checkouts",
		"",
		"Use checkout.sh before inspecting a remote repository.",
	)

	ad := luaAdapterFor(t, "plugins/skill.lua", root)
	sessions, msgs, _, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Source != "skill" || sessions[0].SourceID != original {
		t.Fatalf("sessions = %+v", sessions)
	}
	if sessions[0].Title != "librarian" || sessions[0].Project != base {
		t.Fatalf("skill metadata = %+v", sessions[0])
	}
	if len(msgs) != 1 || msgs[0].Role != "skill" || !strings.Contains(msgs[0].Text, "checkout.sh") {
		t.Fatalf("messages = %+v", msgs)
	}

	full, err := ad.Fetch(context.Background(), original)
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 1 || !strings.Contains(full[0].Text, "remote repository") {
		t.Fatalf("fetch = %+v", full)
	}
}

// TestMergeAdaptersOverride proves a Lua plugin replaces a built-in of the same
// id, and that new ids are appended.
func TestMergeAdaptersOverride(t *testing.T) {
	builtin := &ClaudeAdapter{Root: "/x"}
	override := &luaAdapter{path: "claude.lua", man: luaManifest{id: "claude", kind: "line"}}
	extra := &luaAdapter{path: "obsidian.lua", man: luaManifest{id: "obsidian", kind: "file"}}

	out := mergeAdapters([]Adapter{builtin}, []Adapter{override, extra})
	if len(out) != 2 {
		t.Fatalf("want 2 adapters, got %d", len(out))
	}
	var claude, obsidian Adapter
	for _, a := range out {
		switch a.ID() {
		case "claude":
			claude = a
		case "obsidian":
			obsidian = a
		}
	}
	if _, ok := claude.(*luaAdapter); !ok {
		t.Errorf("lua plugin should override built-in claude, got %T", claude)
	}
	if obsidian == nil {
		t.Error("new lua source should be appended")
	}
}

// TestLuaRunawayPluginSkipped proves the per-file timeout interrupts a runaway
// transform: the bad file is skipped and the scan returns instead of hanging.
func TestLuaRunawayPluginSkipped(t *testing.T) {
	root := t.TempDir()
	plug := filepath.Join(root, "runaway.lua")
	if err := os.WriteFile(plug, []byte(`return {
	  id = "runaway", kind = "line", glob = "*.jsonl", resume = "",
	  line = function(line, st) while true do end end,
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLines(t, filepath.Join(root, "data", "x.jsonl"), `{"a":1}`)

	man, err := readLuaManifest(plug)
	if err != nil {
		t.Fatal(err)
	}
	man.roots = []string{filepath.Join(root, "data")}
	ad := &luaAdapter{path: plug, man: man, batchSessions: 1}

	old := luaFileTimeout
	luaFileTimeout = 150 * time.Millisecond
	defer func() { luaFileTimeout = old }()

	done := make(chan struct{})
	var sessions []Session
	go func() {
		sessions, _, _, _ = ad.Scan(context.Background(), "")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runaway plugin was not interrupted by the per-file timeout")
	}
	if len(sessions) != 0 {
		t.Fatalf("runaway plugin should yield no sessions, got %d", len(sessions))
	}
}

// TestPluginTestSample exercises the `recall plugin test <file> <sample>`
// dry-run path for both kinds.
func TestPluginTestSample(t *testing.T) {
	root := t.TempDir()

	// line kind
	jsonl := filepath.Join(root, "s.jsonl")
	writeLines(t, jsonl,
		claudeUser("hello sample", "2026-05-01T10:00:00Z", "/work/x"),
		claudeAssistant("hi", "2026-05-01T10:00:05Z"),
	)
	man, err := readLuaManifest("plugins/claude.lua")
	if err != nil {
		t.Fatal(err)
	}
	ad := &luaAdapter{path: "plugins/claude.lua", man: man}
	ss, mm, err := ad.testSample(jsonl)
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 || ss[0].SourceID != "s" || len(mm) != 2 {
		t.Fatalf("line sample = %+v / %+v", ss, mm)
	}

	// file kind
	md := filepath.Join(root, "note.md")
	writeLines(t, md, "# Title", "body text here")
	man2, err := readLuaManifest("plugins/obsidian.lua")
	if err != nil {
		t.Fatal(err)
	}
	ad2 := &luaAdapter{path: "plugins/obsidian.lua", man: man2}
	ss2, mm2, err := ad2.testSample(md)
	if err != nil {
		t.Fatal(err)
	}
	if len(ss2) != 1 || ss2[0].Title != "Title" || len(mm2) != 1 || mm2[0].Role != "note" {
		t.Fatalf("file sample = %+v / %+v", ss2, mm2)
	}
}

// TestLuaSandbox proves the VM has no I/O or code-loading escape hatches.
func TestLuaSandbox(t *testing.T) {
	L := newLuaState(context.Background())
	defer L.Close()
	if err := L.DoString(`
		assert(os == nil, "os must be unavailable")
		assert(io == nil, "io must be unavailable")
		assert(require == nil, "require must be unavailable")
		assert(load == nil, "load must be unavailable")
		assert(loadfile == nil, "loadfile must be unavailable")
		assert(dofile == nil, "dofile must be unavailable")
		assert(type(recall.get) == "function", "recall helpers must be present")
	`); err != nil {
		t.Fatalf("sandbox check failed: %v", err)
	}
}

// TestIDFromRelatedKey pins the related-key → header-id recovery used by the
// kv watermark scan, including the edge cases the reviewer flagged: the
// first-delimiter split (correct when ids can't contain relSuf), empty-id
// rejection, and prefix/suffix mismatches.
func TestIDFromRelatedKey(t *testing.T) {
	cases := []struct {
		name          string
		key, pre, suf string
		wantID        string
		wantOK        bool
	}{
		{"cursor shape", "bubbleId:c1:b2", "bubbleId:", ":", "c1", true},
		{"uuid id", "bubbleId:0006e07f-93cf:bX", "bubbleId:", ":", "0006e07f-93cf", true},
		{"first-delimiter split", "p:a:b:c", "p:", ":", "a", true},
		{"empty id rejected", "bubbleId::b2", "bubbleId:", ":", "", false},
		{"no suffix present", "bubbleId:c1", "bubbleId:", ":", "", false},
		{"wrong prefix", "other:c1:b2", "bubbleId:", ":", "", false},
		{"empty suffix takes rest", "note:c1", "note:", "", "c1", true},
		{"empty suffix empty rest", "note:", "note:", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id, ok := idFromRelatedKey(c.key, c.pre, c.suf)
			if id != c.wantID || ok != c.wantOK {
				t.Fatalf("idFromRelatedKey(%q,%q,%q) = (%q,%v), want (%q,%v)",
					c.key, c.pre, c.suf, id, ok, c.wantID, c.wantOK)
			}
		})
	}
}

// TestAllShippedPluginsValid guards every plugins/*.lua as a shippable
// artifact: it must load in the sandbox, declare a valid manifest, expose the
// transform function its kind requires, and carry a resume template that
// OpenURL can substitute. This catches a broken or half-finished plugin the
// moment it lands, without needing a bespoke parity test for each one.
func TestAllShippedPluginsValid(t *testing.T) {
	paths, err := filepath.Glob("plugins/*.lua")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) < 5 {
		t.Fatalf("expected at least 5 shipped plugins, found %d (%v)", len(paths), paths)
	}

	// transform fn required per kind.
	wantFn := map[string]string{"line": "line", "file": "file", "kv": "session", "http": "docs"}
	seenID := map[string]string{}

	for _, p := range paths {
		t.Run(filepath.Base(p), func(t *testing.T) {
			man, err := readLuaManifest(p)
			if err != nil {
				t.Fatalf("manifest invalid: %v", err)
			}
			if prev, dup := seenID[man.id]; dup {
				t.Fatalf("duplicate plugin id %q (also in %s)", man.id, prev)
			}
			seenID[man.id] = p

			// kind is constrained by readLuaManifest, but assert the fn exists.
			L := newLuaState(context.Background())
			defer L.Close()
			mod, err := loadModule(L, p)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			ad := &luaAdapter{path: p, man: man}
			fn := wantFn[man.kind]
			if _, ok := mod.RawGetString(fn).(*lua.LFunction); !ok {
				t.Errorf("kind %q requires a %s() function", man.kind, fn)
			}

			// A shipped plugin must be resumable into its source tool. A local
			// service (http kind) may have no tool to open.
			if man.kind == "http" && man.resume == "" {
				_ = ad.Available()
				return
			}
			if man.resume == "" || !strings.Contains(man.resume, "{id}") {
				t.Errorf("resume = %q, want a non-empty template containing {id}", man.resume)
			}
			if got := ad.OpenURL("ABC123"); !strings.Contains(got, "ABC123") {
				t.Errorf("OpenURL did not substitute id: %q", got)
			}
			// Available() must not panic regardless of host filesystem.
			_ = ad.Available()
		})
	}
}

// TestDiscoverSkipsBrokenPlugin: a malformed plugin is skipped at load and the
// valid ones still load.
func TestDiscoverSkipsBrokenPlugin(t *testing.T) {
	dir := t.TempDir()
	// valid
	if err := os.WriteFile(filepath.Join(dir, "good.lua"), []byte(`return {
		id = "good", kind = "file", glob = "*.md", resume = "x://{id}",
		file = function(doc) return {id=doc.path}, {{role="note",text=doc.text}} end,
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// broken: syntax error
	if err := os.WriteFile(filepath.Join(dir, "broken.lua"), []byte(`return { id = "broken"`), 0o644); err != nil {
		t.Fatal(err)
	}
	// broken: valid Lua, invalid manifest (kv without source)
	if err := os.WriteFile(filepath.Join(dir, "badman.lua"), []byte(`return {
		id = "badman", kind = "kv", prefix = "x:", table = "t",
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	ads := discoverLuaAdapters(dir)
	if len(ads) != 1 || ads[0].ID() != "good" {
		var ids []string
		for _, a := range ads {
			ids = append(ids, a.ID())
		}
		t.Fatalf("want only [good], got %v", ids)
	}
}

// TestBrokenPluginContained: a transform error is swallowed per-file (the scan
// returns no sessions, no crash) rather than aborting the run.
func TestBrokenPluginContained(t *testing.T) {
	root := t.TempDir()
	plug := filepath.Join(root, "boom.lua")
	if err := os.WriteFile(plug, []byte(`return {
		id = "boom", kind = "file", glob = "*.md", resume = "x://{id}",
		file = function(doc) error("boom") end,
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLines(t, filepath.Join(root, "data", "x.md"), "hello")

	man, err := readLuaManifest(plug)
	if err != nil {
		t.Fatal(err)
	}
	man.roots = []string{filepath.Join(root, "data")}
	ad := &luaAdapter{path: plug, man: man, batchSessions: 1}

	sessions, _, _, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatalf("transform error should be swallowed per-file, got scan err: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("erroring transform should yield no sessions, got %d", len(sessions))
	}
}

// The Lua plugins are the documented extension surface, so they must render a
// tool call exactly as the built-in adapters do — including the clipped
// argument. This pins the agreement on a call that HAS an argument, which the
// existing parity fixtures happened not to cover.
func TestLuaParityToolArguments(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "-work-app", "20260503T080000_sess-args.jsonl")
	writeLines(t, path,
		`{"type":"session","id":"sess-args","cwd":"/work/app","timestamp":"2026-05-03T08:00:00Z"}`,
		`{"type":"message","timestamp":"2026-05-03T08:00:02Z","message":{"role":"user","content":"check the log"}}`,
		`{"type":"message","timestamp":"2026-05-03T08:00:03Z","message":{"role":"assistant","content":[`+
			`{"type":"text","text":"Looking."},`+
			`{"type":"toolCall","name":"bash","arguments":{"command":"git log --oneline -5"}}]}}`,
	)
	assertParity(t, "pi", &PiAdapter{Root: root}, luaAdapterFor(t, "plugins/pi.lua", root))

	// And the argument must actually be rendered, not silently dropped by both.
	_, msgs, _, err := (&PiAdapter{Root: root}).Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, m := range msgs {
		if strings.Contains(m.Text, "[tool:bash] git log --oneline -5") {
			found = true
		}
	}
	if !found {
		t.Errorf("tool argument missing from rendered text: %+v", msgs)
	}
}

// Claude Code carries {id,name,input} on a tool_use and {tool_use_id} on the
// matching tool_result. Both were discarded, so a claude transcript showed
// neither what a tool was asked to do nor which tool produced a result. This
// machine has 3 claude sessions and none contain a tool call, so the shape is
// pinned by fixture instead of by corpus.
func TestClaudeToolCallsAreAttributed(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "-work-app", "sess-claude-tools.jsonl")
	writeLines(t, path,
		`{"type":"user","cwd":"/work/app","timestamp":"2026-05-03T08:00:00Z","message":{"role":"user","content":"check the log"}}`,
		`{"type":"assistant","timestamp":"2026-05-03T08:00:02Z","message":{"role":"assistant","content":[`+
			`{"type":"text","text":"Looking."},`+
			`{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"git log --oneline -5"}}]}}`,
		`{"type":"user","timestamp":"2026-05-03T08:00:03Z","message":{"role":"user","content":[`+
			`{"type":"tool_result","tool_use_id":"toolu_1","content":"abc123 fix the thing"}]}}`,
	)
	_, msgs, _, err := (&ClaudeAdapter{Root: root}).Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var sawArg, sawAttribution bool
	for _, m := range msgs {
		if strings.Contains(m.Text, "[tool_use:Bash] git log --oneline -5") {
			sawArg = true
		}
		if strings.HasPrefix(m.Role, "toolResult:Bash") {
			sawAttribution = true
			if canonicalRole(m.Role) != "tool" {
				t.Errorf("qualified role must still filter as tool, got %q", m.Role)
			}
		}
	}
	if !sawArg {
		t.Errorf("tool argument not rendered: %+v", msgs)
	}
	if !sawAttribution {
		t.Errorf("tool_result not attributed to its tool_use: %+v", msgs)
	}
	assertParity(t, "claude", &ClaudeAdapter{Root: root}, luaAdapterFor(t, "plugins/claude.lua", root))
}
