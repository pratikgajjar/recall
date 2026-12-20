package index

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

// Forgetting a session must drop its msg_ranges too. A stale range outlives
// the session; once FTS reuses those rowids for another session, re-ingesting
// the first one (it came back at the source) deleted the second's rows.
func TestForgetSessionLeavesNoStaleRange(t *testing.T) {
	ix := newTestIndex(t)
	ctx := context.Background()
	ingest := func(sid, text string) {
		t.Helper()
		if err := ix.IngestBatch(ctx, "pi",
			[]Session{{Source: "pi", SourceID: sid, Title: sid, MsgCount: 1}},
			[]Message{{SourceID: sid, Idx: 0, Role: "user", Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	ingest("a", "alpha words")
	if err := ix.ForgetSession("pi:a"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := ix.db.QueryRow(`SELECT COUNT(*) FROM msg_ranges WHERE session_pk = 'pi:a'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("ForgetSession left %d msg_ranges rows", n)
	}
	ingest("c", "charlie words") // reuses a's rowid
	ingest("a", "alpha again")   // a comes back
	ingest("a", "alpha third")   // and is re-ingested
	if n := ftsRowCount(t, ix, "pi:c"); n != 1 {
		t.Fatalf("session c lost its rows: %d FTS rows, want 1", n)
	}
}

// An index written before the fix already holds orphaned ranges. A returning
// session must not inherit them.
func TestReturningSessionIgnoresOrphanRange(t *testing.T) {
	ix := newTestIndex(t)
	ctx := context.Background()
	ingest := func(sid, text string) {
		t.Helper()
		if err := ix.IngestBatch(ctx, "pi",
			[]Session{{Source: "pi", SourceID: sid, Title: sid, MsgCount: 1}},
			[]Message{{SourceID: sid, Idx: 0, Role: "user", Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	ingest("c", "charlie words")
	var rid int64
	if err := ix.db.QueryRow(`SELECT rowid FROM messages_fts WHERE session_pk = 'pi:c'`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	// Simulate the old ForgetSession: a range for pi:a pointing at c's row.
	if _, err := ix.db.Exec(`INSERT INTO msg_ranges(session_pk, lo, hi) VALUES('pi:a', ?, ?)`, rid, rid); err != nil {
		t.Fatal(err)
	}
	ingest("a", "alpha again")
	ingest("a", "alpha third")
	if n := ftsRowCount(t, ix, "pi:c"); n != 1 {
		t.Fatalf("orphan range deleted session c's rows: %d left", n)
	}
}

// Titles, outline lines and tool summaries were cut by byte count, which can
// split a multi-byte character.
func TestClipsNeverSplitARune(t *testing.T) {
	title := TitleFromPrompt(strings.Repeat("é", 60)) // 120 bytes, cut at 80
	if !utf8.ValidString(title) {
		t.Errorf("title is not valid UTF-8: %q", title)
	}
	if got := ClipUTF8("aé", 2); got != "a" {
		t.Errorf("ClipUTF8 = %q, want %q", got, "a")
	}
	if got := ClipUTF8("abc", 5); got != "abc" {
		t.Errorf("ClipUTF8 = %q", got)
	}
}
