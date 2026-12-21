package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/pratikgajjar/recall/index"
)

// Fixtures the root tests share with package index's.

// writeLines writes lines as a newline-terminated JSONL file (creating dirs).
func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

type tBubble struct {
	id   string
	typ  int // 1=user, 2=assistant, other=tool
	text string
}

type tComposer struct {
	id        string
	name      string
	createdAt int64
	bubbles   []tBubble
}

func claudeUser(text, ts, cwd string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"cwd":%q,"message":{"role":"user","content":%q}}`, ts, cwd, text)
}

func newTestIndex(t *testing.T) *Index {
	t.Helper()
	ix, err := index.Open(filepath.Join(t.TempDir(), "sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	return ix
}

// appendLines appends more newline-terminated lines to an existing file.
func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
}

// addCursorComposers inserts composers (and their bubbles) into the global DB
// in order, so each gets a higher rowid — mirroring how Cursor appends chats.
func addCursorComposers(t *testing.T, userDir string, composers ...tComposer) {
	t.Helper()
	db, err := sql.Open("sqlite", cursorGlobalDB(t, userDir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	for _, c := range composers {
		headers := make([]map[string]any, 0, len(c.bubbles))
		for _, b := range c.bubbles {
			headers = append(headers, map[string]any{"bubbleId": b.id})
		}
		cd, _ := json.Marshal(map[string]any{
			"composerId":                  c.id,
			"name":                        c.name,
			"createdAt":                   c.createdAt,
			"fullConversationHeadersOnly": headers,
		})
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key,value) VALUES(?,?)`, "composerData:"+c.id, cd); err != nil {
			t.Fatal(err)
		}
		for _, b := range c.bubbles {
			bv, _ := json.Marshal(map[string]any{"type": b.typ, "text": b.text})
			if _, err := db.Exec(`INSERT INTO cursorDiskKV(key,value) VALUES(?,?)`,
				"bubbleId:"+c.id+":"+b.id, bv); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// cursorGlobalDB returns the path to the (created-on-demand) globalStorage DB.
func cursorGlobalDB(t *testing.T, userDir string) string {
	t.Helper()
	dir := filepath.Join(userDir, "globalStorage")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "state.vscdb")
}

func msgsFor(msgs []Message, sid string) []Message {
	var out []Message
	for _, m := range msgs {
		if m.SourceID == sid {
			out = append(out, m)
		}
	}
	return out
}

func codexMsg(role, text, ts string) string {
	return fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":%q,"content":[{"type":"text","text":%q}]}}`, ts, role, text)
}

func claudeAssistant(text, ts string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, ts, text)
}

// codex sessions live under <root>/YYYY/MM/DD/rollout-*.jsonl
func codexPath(root, sessID string) string {
	return filepath.Join(root, "2026", "05", "02", "rollout-2026-05-02-"+sessID+".jsonl")
}

func codexMeta(id, cwd, ts string) string {
	return fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":%q,"cwd":%q,"timestamp":%q}}`, ts, id, cwd, ts)
}

// addCursorWorkspace maps the given composer ids to a project folder via a
// workspaceStorage entry (workspace.json + per-workspace state.vscdb).
func addCursorWorkspace(t *testing.T, userDir, hash, folder string, composerIDs ...string) {
	t.Helper()
	dir := filepath.Join(userDir, "workspaceStorage", hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	wj, _ := json.Marshal(map[string]any{"folder": "file://" + folder})
	if err := os.WriteFile(filepath.Join(dir, "workspace.json"), wj, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "state.vscdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	all := make([]map[string]any, 0, len(composerIDs))
	for _, id := range composerIDs {
		all = append(all, map[string]any{"composerId": id})
	}
	v, _ := json.Marshal(map[string]any{"allComposers": all})
	if _, err := db.Exec(`INSERT OR REPLACE INTO ItemTable(key,value) VALUES('composer.composerData',?)`, v); err != nil {
		t.Fatal(err)
	}
}

func ftsRowCount(t *testing.T, ix *Index, pk string) int {
	t.Helper()
	var n int
	if err := ix.DB().QueryRow(`SELECT COUNT(*) FROM messages_fts WHERE session_pk = ?`, pk).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// appendRaw appends bytes verbatim (used to simulate a half-written line).
func appendRaw(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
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

func sortMessages(m []Message) {
	sort.Slice(m, func(i, j int) bool {
		if m[i].SourceID != m[j].SourceID {
			return m[i].SourceID < m[j].SourceID
		}
		return m[i].Idx < m[j].Idx
	})
}

func sortSessions(s []Session) {
	sort.Slice(s, func(i, j int) bool { return s[i].SourceID < s[j].SourceID })
}

func sessionMsgCount(t *testing.T, ix *Index, pk string) int {
	t.Helper()
	var n int
	if err := ix.DB().QueryRow(`SELECT msg_count FROM sessions WHERE id = ?`, pk).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// piMsgUsage is an assistant turn carrying the usage block pi records on every
// real API response — the numbers `/usage` sums up inside the agent.
func piMsgUsage(text, ts, model string, in, out, cacheR, cacheW int64, cost float64) string {
	return fmt.Sprintf(
		`{"type":"message","timestamp":%q,"message":{"role":"assistant","model":%q,"content":%q,`+
			`"usage":{"input":%d,"output":%d,"cacheRead":%d,"cacheWrite":%d,`+
			`"cost":{"total":%g}}}}`,
		ts, model, text, in, out, cacheR, cacheW, cost)
}

func dupIdxRows(t *testing.T, ix *Index) int {
	t.Helper()
	var n int
	if err := ix.DB().QueryRow(`SELECT COUNT(*) FROM (
		SELECT session_pk, idx, COUNT(*) c FROM messages_fts GROUP BY session_pk, idx HAVING c > 1)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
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

func codexCall(name, args, ts string) string {
	return fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"function_call","name":%q,"arguments":%q}}`, ts, name, args)
}

// addCursorBubble appends a single bubble row to an existing composer without
// rewriting its composerData header. The new row gets a higher rowid, so it's
// visible to the watermark-incremental kv scan and reaches the transform via
// the unseen-bubble tail loop.
func addCursorBubble(t *testing.T, userDir, cid string, b tBubble) {
	t.Helper()
	db, err := sql.Open("sqlite", cursorGlobalDB(t, userDir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	bv, _ := json.Marshal(map[string]any{"type": b.typ, "text": b.text})
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key,value) VALUES(?,?)`,
		"bubbleId:"+cid+":"+b.id, bv); err != nil {
		t.Fatal(err)
	}
}

func findSession(sessions []Session, sid string) (Session, bool) {
	for _, s := range sessions {
		if s.SourceID == sid {
			return s, true
		}
	}
	return Session{}, false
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
