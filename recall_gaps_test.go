package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pratikgajjar/recall/index"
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
	if cm.Role != "user:sova-slack" || index.CanonicalRole(cm.Role) != "user" {
		t.Errorf("role = %q (canonical %q), want user:sova-slack / user", cm.Role, index.CanonicalRole(cm.Role))
	}
	if cm.TS != index.ParseTime("2026-12-05T08:01:00Z") {
		t.Errorf("custom_message keeps its own time, got %d", cm.TS)
	}
}

// Gap 5: what an agent posts lives in a tool call's arguments. The posted
// text has to be in the indexed message, whether sent directly or from
// codemode JavaScript.
func TestToolCallSentTextIndexed(t *testing.T) {
	say := json.RawMessage(`{"to":"https://x.slack.com/archives/D1/p1","text":"The report moves to 7:00 AM PT for the one read-only pull"}`)
	if got := index.ToolCallText("mcp__s__say", say); !strings.Contains(got, "report moves to 7:00 AM PT") {
		t.Errorf("say text missing: %q", got)
	}
	code, _ := json.Marshal(map[string]string{"code": "await tools.mcp__s__say({action: \"post\", to: \"C1\", text: \"Deploy is done.\\nNext: \\\"canary\\\"\"});\n" +
		"await tools.mcp__s__tell({to:'#s-1', text: `ship it`});"})
	got := index.ToolCallText("codemode", code)
	if !strings.Contains(got, "Deploy is done.\nNext: \"canary\"") || !strings.Contains(got, "ship it") {
		t.Errorf("codemode post text missing: %q", got)
	}
	if got := index.ToolCallText("bash", json.RawMessage(`{"command":"git log --oneline -5"}`)); got != "git log --oneline -5" {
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
