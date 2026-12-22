package index

import (
	"context"
	"strings"
	"testing"
	"time"
)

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
	hits, err := ix.searchMatch(t.Context(), strings.Join(terms, " "), SearchOpts{})
	if err != nil || len(hits) != 1 {
		t.Fatalf("AND pass should match a time as a phrase: %v %+v", err, hits)
	}
	// No AND match: the OR pass still answers, from the meaningful words.
	hits, err = ix.Search("report zzzunseen to AM", SearchOpts{})
	if err != nil || len(hits) != 1 {
		t.Fatalf("OR fallback: %v %+v", err, hits)
	}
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
