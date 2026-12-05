package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Gap 1: pi-subagent writes each child's transcript to
// subagents/<handle>/session.jsonl, a name without the session id. Those were
// never walked, so `recall show pi:<id>` said "not found".
func TestPiSubagentSessionsIndexed(t *testing.T) {
	root, subs := t.TempDir(), t.TempDir()
	writeLines(t, filepath.Join(subs, "1b54d6", "session.jsonl"),
		piSession("sub-1", "/work/mirror", "2026-12-02T02:07:16Z"),
		piMsg("user", "watch the security channel", "2026-12-02T02:07:20Z"),
	)
	ad := &PiAdapter{Root: root, More: []string{subs}}
	if !ad.Available() {
		t.Fatal("adapter with only a subagent root should be available")
	}
	sessions, msgs, _, err := ad.Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].SourceID != "sub-1" || len(msgsFor(msgs, "sub-1")) != 1 {
		t.Fatalf("subagent session not indexed: %+v", sessions)
	}
	got, err := ad.Fetch(context.Background(), "sub-1")
	if err != nil || len(got) != 1 {
		t.Fatalf("Fetch by header id: %v %+v", err, got)
	}
	if ad.OpenURL("sub-1") == "" {
		t.Error("OpenURL should find the subagent transcript")
	}
}

// Gap 2: Slack replies, agent messages and wakeups arrive as custom_message.
// They were dropped; now they index as user turns qualified by who sent them.
func TestPiCustomMessageIndexedAsUser(t *testing.T) {
	root := t.TempDir()
	writeLines(t, piPath(root, "sess-cm"),
		piSession("sess-cm", "/work/web", "2026-12-05T08:00:00Z"),
		piMsg("user", "start", "2026-12-05T08:00:01Z"),
		`{"type":"custom_message","customType":"sova-slack","content":"pratik: we should not use UTC here","display":true,"timestamp":"2026-12-05T08:01:00Z"}`,
		`{"type":"custom_message","customType":"hidden","content":"invisible","display":false,"timestamp":"2026-12-05T08:02:00Z"}`,
	)
	_, msgs, _, err := (&PiAdapter{Root: root}).Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var cm *Message
	for i := range msgs {
		if strings.Contains(msgs[i].Text, "should not use UTC") {
			cm = &msgs[i]
		}
		if strings.Contains(msgs[i].Text, "invisible") {
			t.Error("a custom_message with display:false should stay out")
		}
	}
	if cm == nil {
		t.Fatalf("custom_message dropped: %+v", msgs)
	}
	if cm.Role != "user:sova-slack" || canonicalRole(cm.Role) != "user" {
		t.Errorf("role = %q (canonical %q), want user:sova-slack / user", cm.Role, canonicalRole(cm.Role))
	}
	if cm.TS != parseClaudeTime("2026-12-05T08:01:00Z") {
		t.Errorf("custom_message keeps its own time, got %d", cm.TS)
	}
}

// Gap 3: --since filters on when a message was said. A session that began a
// week ago still matches for what it said today, and not for what it said
// a week ago.
func TestSinceFiltersOnMessageTime(t *testing.T) {
	ix := newTestIndex(t)
	now := time.Now().UnixMilli()
	week := now - 7*24*3600*1000
	sess := []Session{{Source: "pi", SourceID: "long-pane", Title: "pane", StartedAt: week, EndedAt: now}}
	msgs := []Message{
		{SourceID: "long-pane", Idx: 0, Role: "user", TS: week, Text: "zebra crossing old"},
		{SourceID: "long-pane", Idx: 1, Role: "assistant", TS: now - 3600*1000, Text: "zebra crossing fresh"},
	}
	if err := ix.IngestBatch(context.Background(), "pi", sess, msgs); err != nil {
		t.Fatal(err)
	}
	after := now - 2*24*3600*1000
	hits, err := ix.Search("zebra", SearchOpts{After: after})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].MsgIdx != 1 || hits[0].At < after {
		t.Fatalf("--since 2d should find today's message in a week-old session: %+v", hits)
	}
	hits, err = ix.Search("old", SearchOpts{After: after})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("a week-old message must not pass --since 2d: %+v", hits)
	}
	hits, err = ix.Search("zebra", SearchOpts{Before: after, SessionID: "pi:long-pane"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].MsgIdx != 0 {
		t.Fatalf("--before bounds message time too: %+v", hits)
	}
}

// Gap 4: the OR fallback ORs only words that carry meaning, and a time like
// "7:00" is a phrase of the tokens it was indexed as, so the AND pass finds it.
func TestOrTermsAndTimePhrases(t *testing.T) {
	terms := ftsTerms("report moves to 7:00 AM PT")
	if got := strings.Join(orTerms(terms), "|"); got != `"report"|"moves"` {
		t.Errorf("orTerms = %q, want report|moves", got)
	}
	if len(orTerms(ftsTerms("to AM 7 of the"))) != 0 {
		t.Error("stopwords and 1-2 character terms must not reach the OR pass")
	}
	ix := newTestIndex(t)
	sess := []Session{{Source: "pi", SourceID: "s", Title: "t", StartedAt: 1}}
	msgs := []Message{{SourceID: "s", Idx: 0, Role: "assistant", TS: 2,
		Text: "The report moves to 7:00 AM PT for the one read-only pull"}}
	if err := ix.IngestBatch(context.Background(), "pi", sess, msgs); err != nil {
		t.Fatal(err)
	}
	hits, err := ix.searchMatch(strings.Join(terms, " "), SearchOpts{})
	if err != nil || len(hits) != 1 {
		t.Fatalf("AND pass should match a time as a phrase: %v %+v", err, hits)
	}
	// No AND match: the OR pass still answers, from the meaningful words.
	hits, err = ix.Search("report zzzunseen to AM", SearchOpts{})
	if err != nil || len(hits) != 1 {
		t.Fatalf("OR fallback: %v %+v", err, hits)
	}
}

// Gap 5: what an agent posts lives in a tool call's arguments. The posted
// text has to be in the indexed message, whether sent directly or from
// codemode JavaScript.
func TestToolCallSentTextIndexed(t *testing.T) {
	say := json.RawMessage(`{"to":"https://x.slack.com/archives/D1/p1","text":"The report moves to 7:00 AM PT for the one read-only pull"}`)
	if got := toolCallText("mcp__s__say", say); !strings.Contains(got, "report moves to 7:00 AM PT") {
		t.Errorf("say text missing: %q", got)
	}
	code, _ := json.Marshal(map[string]string{"code": "await tools.mcp__s__say({action: \"post\", to: \"C1\", text: \"Deploy is done.\\nNext: \\\"canary\\\"\"});\n" +
		"await tools.mcp__s__tell({to:'#s-1', text: `ship it`});"})
	got := toolCallText("codemode", code)
	if !strings.Contains(got, "Deploy is done.\nNext: \"canary\"") || !strings.Contains(got, "ship it") {
		t.Errorf("codemode post text missing: %q", got)
	}
	if got := toolCallText("bash", json.RawMessage(`{"command":"git log --oneline -5"}`)); got != "git log --oneline -5" {
		t.Errorf("other calls keep the clipped summary, got %q", got)
	}
	root := t.TempDir()
	writeLines(t, piPath(root, "sess-say"),
		piSession("sess-say", "/work/web", "2026-12-05T12:00:00Z"),
		`{"type":"message","timestamp":"2026-12-05T12:30:02Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"mcp__s__say","arguments":`+string(say)+`}]}}`,
	)
	_, msgs, _, err := (&PiAdapter{Root: root}).Scan(context.Background(), "")
	if err != nil || len(msgs) != 1 || !strings.Contains(msgs[0].Text, "[tool:mcp__s__say] The report moves to 7:00 AM PT") {
		t.Fatalf("pi did not index the post: %v %+v", err, msgs)
	}
}

// plugins/pi.lua documents the pi format for plugin authors; it must index
// custom_message and posted text the same way the Go adapter does.
func TestLuaParityCustomMessageAndPosts(t *testing.T) {
	root := t.TempDir()
	writeLines(t, piPath(root, "sess-lua-cm"),
		piSession("sess-lua-cm", "/work/web", "2026-12-05T08:00:00Z"),
		piMsg("user", "start", "2026-12-05T08:00:01Z"),
		`{"type":"custom_message","customType":"sova-intercom","content":"from #s-1: review done","display":true,"timestamp":"2026-12-05T08:01:00Z"}`,
		`{"type":"message","timestamp":"2026-12-05T08:02:00Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"mcp__s__say","arguments":{"to":"D1","text":"Shipped at 9 AM PT"}}]}}`,
	)
	assertParity(t, "pi", &PiAdapter{Root: root}, luaAdapterFor(t, "plugins/pi.lua", root))
}

// The time window rides in the MATCH as day tokens; a window too wide to list
// falls back to the exact `at` filter alone, and an undated message takes its
// session's start.
func TestDayFilter(t *testing.T) {
	now := time.Now()
	q := withDays(`"x"`, SearchOpts{After: now.Add(-48 * time.Hour).UnixMilli()})
	if !strings.HasPrefix(q, `("x") AND day : (`) || !strings.Contains(q, dayToken(now.UnixMilli())) {
		t.Errorf("withDays = %q", q)
	}
	if q := withDays(`"x"`, SearchOpts{After: now.Add(-365 * 24 * time.Hour).UnixMilli()}); q != `"x"` {
		t.Errorf("a year-wide window should not list days: %q", q)
	}
	ix := newTestIndex(t)
	sess := []Session{{Source: "memory", SourceID: "note", Title: "n", StartedAt: now.UnixMilli()}}
	if err := ix.IngestBatch(context.Background(), "memory", sess,
		[]Message{{SourceID: "note", Idx: 0, Role: "user", Text: "undated walrus"}}); err != nil {
		t.Fatal(err)
	}
	hits, err := ix.Search("walrus", SearchOpts{After: now.Add(-time.Hour).UnixMilli()})
	if err != nil || len(hits) != 1 {
		t.Fatalf("undated message should be dated by its session: %v %+v", err, hits)
	}
}
