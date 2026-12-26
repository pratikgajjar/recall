package index

import (
	"context"
	"slices"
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
// "1:00" is a phrase of the tokens it was indexed as, so the AND pass finds it.
func TestOrTermsAndTimePhrases(t *testing.T) {
	terms := ftsTerms("picnic moves to 1:00 PM PT")
	if got := strings.Join(orTerms(terms), "|"); got != `"picnic"|"moves"` {
		t.Errorf("orTerms = %q, want picnic|moves", got)
	}
	if len(orTerms(ftsTerms("to PM 1 of the"))) != 0 {
		t.Error("stopwords and 1-2 character terms must not reach the OR pass")
	}
	ix := newTestIndex(t)
	sess := []Session{{Source: "pi", SourceID: "s", Title: "t", StartedAt: 1}}
	msgs := []Message{{SourceID: "s", Idx: 0, Role: "assistant", TS: 2,
		Text: "The picnic moves to 1:00 PM PT by the old lighthouse"}}
	if err := ix.IngestBatch(context.Background(), "pi", sess, msgs); err != nil {
		t.Fatal(err)
	}
	hits, err := ix.searchMatch(t.Context(), strings.Join(terms, " "), SearchOpts{}, limits{rank: time.Now().Add(time.Minute), fill: time.Now().Add(time.Minute)})
	if err != nil || len(hits) != 1 {
		t.Fatalf("AND pass should match a time as a phrase: %v %+v", err, hits)
	}
	// No AND match: the OR pass still answers, from the meaningful words.
	hits, err = ix.Search("picnic zzzunseen to PM", SearchOpts{})
	if err != nil || len(hits) != 1 {
		t.Fatalf("OR fallback: %v %+v", err, hits)
	}
}

// The time window rides in the MATCH as day tokens, a window too wide to list
// as the days outside it, and an undated message takes its session's start.
func TestDayFilter(t *testing.T) {
	now := time.Now()
	q := withDays(`"x"`, SearchOpts{After: now.Add(-48 * time.Hour).UnixMilli()})
	if !strings.HasPrefix(q, `("x") AND day : (`) || !strings.Contains(q, dayToken(now.UnixMilli())) {
		t.Errorf("withDays = %q", q)
	}
	if q := withDays(`"x"`, SearchOpts{After: now.Add(-365 * 24 * time.Hour).UnixMilli()}); !strings.HasPrefix(q, `("x") NOT day : (`) {
		t.Errorf("a year-wide window should name the days outside it: %q", q)
	}
	// Those prefixes match each day on the far side of a bound, and no other.
	for bound := time.Date(2023, 12, 20, 9, 0, 0, 0, time.UTC); bound.Year() < 2027; bound = bound.AddDate(0, 0, 17) {
		before, after := daysBeyond(bound.UnixMilli(), '0', -1), daysBeyond(bound.UnixMilli(), '9', 1)
		for d := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC); d.Year() < 2032; d = d.AddDate(0, 0, 1) {
			token := dayToken(d.UnixMilli())
			in := func(prefixes []string) bool {
				return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(token, strings.Trim(p, `"*`)) })
			}
			if at := dayToken(bound.UnixMilli()); in(before) != (token < at) || in(after) != (token > at) {
				t.Fatalf("%s against %s: before %v, after %v", token, at, in(before), in(after))
			}
		}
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
