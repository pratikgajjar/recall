package index

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// A credential in a session shows in no search hit, transcript or outline,
// also from rows an index holds from before it masked.
func TestCredentialsAreMasked(t *testing.T) {
	ix := newTestIndex(t)
	word := func(prefix string, n int) string { return prefix + strings.Repeat("Zq7Xk2Vb", 20)[:n] }
	pat := word("github_pat_", 22) + "_" + word("", 59)
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + word("ghp_", 36)))
	filler := strings.Repeat("the quick brown fox reads logs ", 60)
	texts := []string{
		"clone the walrus repo with " + pat + " from the runner",
		"curl -H 'Authorization: Basic " + basic + "' walrus api",
		filler + "the pelican key is " + pat + " and stays " + filler,
	}
	var msgs []Message
	for i, s := range texts {
		msgs = append(msgs, Message{SourceID: "s", Idx: i, Role: "user", TS: 1, Text: s})
	}
	title := "deploy " + pat
	if err := ix.IngestBatch(context.Background(), "pi", []Session{{Source: "pi", SourceID: "s", Title: title, StartedAt: 1, MsgCount: len(msgs)}}, msgs); err != nil {
		t.Fatal(err)
	}
	// The same rows as an index from before kept them, the last a window that
	// starts inside the token.
	old := func(head, tail string) {
		if _, err := ix.db.Exec(`INSERT INTO messages_fts(session_pk, idx, role, at, text, tail, day) VALUES('pi:s', 9, 'user', 1, ?, ?, '')`, head, tail); err != nil {
			t.Fatal(err)
		}
	}
	old(texts[0]+" narwhal", "")
	old(texts[1]+" narwhal", "")
	old("", pat[30:]+" ocelot from the runner")

	clean := func(what, got string) {
		t.Helper()
		for _, secret := range []string{pat, basic} {
			for i := 12; i+8 <= len(secret); i++ {
				if strings.Contains(got, secret[i:i+8]) {
					t.Fatalf("%s shows a credential: %s", what, got)
				}
			}
		}
		if !strings.Contains(got, Masked) {
			t.Fatalf("%s says nothing was masked: %s", what, got)
		}
	}
	for _, q := range []string{"walrus", "narwhal", "pelican", "ocelot", "walrus runner", "deploy", "github"} {
		for _, session := range []string{"", "pi:s"} { // the two query shapes
			hits, err := ix.Search(q, SearchOpts{SessionID: session})
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) == 0 && (session == "" || q != "deploy") {
				t.Fatalf("%q found nothing", q)
			}
			raw, _ := json.Marshal(hits)
			if len(hits) > 0 {
				clean(q, strings.ReplaceAll(string(raw), `\u003cmasked\u003e`, Masked))
			}
		}
	}
	// A row masked when written has no cut credential at its start: its first
	// word stays, though it holds a digit.
	if err := ix.IngestBatch(context.Background(), "pi", []Session{{Source: "pi", SourceID: "w", StartedAt: 1, MsgCount: 1}},
		[]Message{{SourceID: "w", TS: 3 * 86_400_000, Role: "user", Text: strings.Repeat("lpha2759 kiwi7 ", 2000)}}); err != nil {
		t.Fatal(err)
	}
	if hits, err := ix.Search("kiwi7", SearchOpts{SessionID: "pi:w"}); err != nil || len(hits) == 0 || strings.Contains(hits[0].Snippet, Masked) {
		t.Fatalf("%v %v", hits, err)
	}
	if hits, err := ix.Search("kiwi7", SearchOpts{After: 2 * 86_400_000, Before: 4 * 86_400_000}); err != nil || len(hits) == 0 {
		t.Fatalf("the day filter finds nothing: %v %v", hits, err)
	}
	s := &Session{Source: "pi", SourceID: "s", Title: title, MsgCount: len(msgs)}
	for _, opts := range []TranscriptOpts{{}, {Outline: true}, {ToolChars: 60}} {
		var out strings.Builder
		if err := RenderTranscript(&out, s, msgs, opts); err != nil {
			t.Fatal(err)
		}
		clean("transcript", out.String())
	}
	raw, _ := json.Marshal(map[string]string{"command": strings.Repeat("x", toolArgMax-20) + " " + pat})
	if got := ArgSummary(raw); strings.Contains(got, "github_pat_") {
		t.Fatalf("a cut argument shows a credential's start: %s", got)
	}
}
