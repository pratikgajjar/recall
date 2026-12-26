package index

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A search in one session, or one project, reads no other session's rows: on a
// cold cache each is a random disk read, and a common word has 100,000. The
// other rows are gone here, so FTS5 calls the index corrupt when one is read.
func TestAFilteredSearchReadsOnlyItsOwnRows(t *testing.T) {
	ix := newTestIndex(t)
	var ss []Session
	var ms []Message
	for i := range 5 {
		id := fmt.Sprint("s", i)
		ss = append(ss, Session{Source: "pi", SourceID: id, Project: "/work/" + id, Title: id, MsgCount: 1})
		ms = append(ms, Message{SourceID: id, Role: "user", Text: "a common word"})
	}
	if err := ix.IngestBatch(t.Context(), "pi", ss, ms); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.db.Exec(`DELETE FROM messages_fts_content WHERE c0 != 'pi:s3'`); err != nil {
		t.Fatal(err)
	}
	for _, o := range []SearchOpts{{SessionID: "pi:s3"}, {Project: "/work/s3"}} {
		if hits, err := ix.Search("common", o); err != nil || len(hits) != 1 || hits[0].SessionID != "pi:s3" {
			t.Errorf("%+v: %v %v", o, hits, err)
		}
	}
	if _, err := ix.Search("common", SearchOpts{}); err == nil {
		t.Error("the other rows can still be read, so this proves nothing")
	}
}

func TestASearchStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := newTestIndex(t).SearchContext(ctx, "x", SearchOpts{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context canceled", err)
	}
}

// Best-ranked matches a time window leaves out hide no match inside it, and a
// title that ranks below them does not take a message's place.
func TestASearchReadsPastAPoolItCannotShow(t *testing.T) {
	const day = 86_400_000
	add := func(ix *Index, n int, name string, at int64, title, text string) {
		t.Helper()
		var ss []Session
		var ms []Message
		for i := range n {
			id := fmt.Sprintf("%s%03d", name, i)
			ss = append(ss, Session{Source: "pi", SourceID: id, Project: "/p", Title: title, StartedAt: at, EndedAt: at + 1, MsgCount: 1})
			ms = append(ms, Message{SourceID: id, Role: "user", TS: at, Text: text})
		}
		if err := ix.IngestBatch(t.Context(), "pi", ss, ms); err != nil {
			t.Fatal(err)
		}
	}
	ix := newTestIndex(t)
	add(ix, 300, "late", 200*day, "x", "alpha beta")
	add(ix, 2, "early", day, "x", "alpha beta"+strings.Repeat(" other", 40))
	for _, q := range []string{"alpha", "alpha beta"} {
		for _, o := range []SearchOpts{{Before: 100 * day}, {Before: 100 * day, Project: "/p"}} {
			if hits, err := ix.Search(q, o); err != nil || len(hits) != 2 || hits[0].MsgIdx != 0 {
				t.Errorf("%q %+v: %d hits, %v; want the 2 early messages", q, o, len(hits), err)
			}
		}
	}

	ix = newTestIndex(t)
	add(ix, 300, "late", 200*day, "alpha", "alpha alpha")
	add(ix, 10, "said", day, "x", "alpha one two three")
	add(ix, 5, "titled", day, "alpha"+strings.Repeat(" long", 30), "y")
	add(ix, 400, "other", day, "x", "y")
	hits, err := ix.Search("alpha", SearchOpts{Before: 100 * day, Limit: 5})
	if err != nil || len(hits) != 5 {
		t.Fatal(len(hits), err)
	}
	for _, h := range hits {
		if h.Role == "title" {
			t.Errorf("a weaker title took a message's place: %s", h.SessionID)
		}
	}

	// Rows of a session that is gone take no place either.
	add(ix, 300, "gone", 2*day, "x", "beta beta")
	add(ix, 10, "here", 2*day, "x", "beta one two three")
	if _, err := ix.db.Exec("DELETE FROM sessions WHERE id LIKE 'pi:gone%'"); err != nil {
		t.Fatal(err)
	}
	if hits, err := ix.Search("beta", SearchOpts{Before: 100 * day}); err != nil || len(hits) != 10 {
		t.Errorf("%d hits, %v; want the 10 whose session is there", len(hits), err)
	}

	// Of equal matches, the newest.
	ix = newTestIndex(t)
	add(ix, 1000, "s", day, "x", "continue")
	if hits, err := ix.Search("continue", SearchOpts{Project: "/p"}); err != nil || len(hits) != 30 || hits[0].SessionID < "pi:s760" {
		t.Errorf("%d hits, %v, first %+v; want the newest of the equals", len(hits), err, hits[:min(1, len(hits))])
	}
}

// A window that can hold nothing is answered without a row read, and a bound
// past year 9999 leaves nothing out. The rows are gone in the first half.
func TestAnEmptyWindowReadsNoRow(t *testing.T) {
	now := time.Now()
	in := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	ix := newTestIndex(t)
	if err := ix.IngestBatch(t.Context(), "pi", []Session{{Source: "pi", SourceID: "s", Title: "x", StartedAt: in(-time.Hour), EndedAt: in(0), MsgCount: 1}},
		[]Message{{SourceID: "s", Role: "user", TS: in(-time.Minute), Text: "a common word"}}); err != nil {
		t.Fatal(err)
	}
	for _, before := range []int64{year10000 - 1, year10000, 9 * year10000} {
		for _, after := range []int64{0, in(-time.Hour), in(-300 * 24 * time.Hour)} {
			if hits, err := ix.Search("common", SearchOpts{After: after, Before: before}); err != nil || len(hits) != 1 {
				t.Errorf("after %d, before %d: %d hits, %v; want 1", after, before, len(hits), err)
			}
		}
	}
	if _, err := ix.db.Exec(`DELETE FROM messages_fts_content`); err != nil {
		t.Fatal(err)
	}
	for name, o := range map[string]SearchOpts{
		"reversed":        {After: in(0), Before: in(-2 * time.Hour)},
		"of no length":    {After: in(-time.Minute), Before: in(-time.Minute)},
		"after next week": {After: in(7 * 24 * time.Hour)},
	} {
		if hits, err := ix.Search("common", o); err != nil || len(hits) != 0 {
			t.Errorf("%s: %d hits, %v; want none and no row read", name, len(hits), err)
		}
	}
	if _, err := ix.Search("common", SearchOpts{After: in(-time.Hour)}); err == nil {
		t.Error("the row can still be read, so this proves nothing")
	}
}

// Matches past the first minRanked are ranked when those don't fill the
// page: all of them later the same day than the window ends, or in one session.
func TestASearchGoesPastTheNewestMatches(t *testing.T) {
	defer func(n int) { minRanked = n }(minRanked)
	minRanked = 10
	const noon = 200*86_400_000 + 12*3_600_000
	ix := newTestIndex(t)
	for i, at := range []int64{noon - 1, noon - 2, noon + 1} {
		id, n := fmt.Sprint("s", i), 1
		if at > noon {
			n = 95
		}
		var ms []Message
		for k := range n {
			ms = append(ms, Message{SourceID: id, Idx: k, Role: "user", TS: at, Text: "a common word"})
		}
		if err := ix.IngestBatch(t.Context(), "pi", []Session{{Source: "pi", SourceID: id, Title: "x", StartedAt: noon - 10, EndedAt: at, MsgCount: n}}, ms); err != nil {
			t.Fatal(err)
		}
	}
	for want, o := range map[int]SearchOpts{2: {Before: noon}, 3: {}, 95: {SessionID: "pi:s2", Limit: 100}} {
		if hits, err := ix.searchMatch(t.Context(), "common", o, limits{fill: time.Now().Add(time.Minute)}); err != nil || len(hits) != want {
			t.Errorf("%+v: %d hits, %v; want %d", o, len(hits), err, want)
		}
	}
}

// A search that is out of time with nothing on its page ends in a few reads,
// not in one for each match left.
func TestASearchOutOfTimeWithNoHitEnds(t *testing.T) {
	const noon = 200*86_400_000 + 12*3_600_000
	ix := newTestIndex(t)
	ms := make([]Message, 8_000)
	for k := range ms {
		ms[k] = Message{SourceID: "s", Idx: k, Role: "user", TS: noon - 1, Text: "a common word"}
	}
	if err := ix.IngestBatch(t.Context(), "pi", []Session{{Source: "pi", SourceID: "s", Title: "x", StartedAt: 1, MsgCount: len(ms)}}, ms); err != nil {
		t.Fatal(err)
	}
	// Against the same search with time enough, as machines differ.
	timed := func(within time.Duration) time.Duration {
		began := time.Now()
		if hits, err := ix.Search("common", SearchOpts{After: noon, Within: within}); err != nil || len(hits) != 0 {
			t.Fatalf("%+v, %v", hits, err)
		}
		return time.Since(began)
	}
	timed(time.Minute)
	if all, late := timed(time.Minute), timed(time.Nanosecond); late > 15*all {
		t.Fatalf("took %s out of time, and %s with time", late, all)
	} else {
		t.Log(late, all)
	}
}

// The best match is first however old it is, and a search that had no time to
// rank it says so.
func TestAnOldBestMatchIsFirst(t *testing.T) {
	defer func(n int) { minRanked = n }(minRanked)
	minRanked = 10
	ix := newTestIndex(t)
	if err := ix.Warm(t.Context()); err != nil { // of an empty one too
		t.Fatal(err)
	}
	for i := range 40 {
		id, text := fmt.Sprintf("s%02d", i), "never "+strings.Repeat("other words ", 20)
		if i == 0 {
			text = "never never never"
		}
		if err := ix.IngestBatch(t.Context(), "pi", []Session{{Source: "pi", SourceID: id, Title: "x", MsgCount: 1}},
			[]Message{{SourceID: id, Role: "user", Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	ranked := 0
	o := SearchOpts{Limit: 5, Unranked: func(n int) { ranked = n }}
	if hits, err := ix.Search("never", o); err != nil || len(hits) != 5 || hits[0].SessionID != "pi:s00" || ranked != 0 {
		t.Fatalf("%+v, %v, %d ranked; want s00 first of all", hits, err, ranked)
	}
	o.Within = time.Nanosecond
	if hits, err := ix.Search("never", o); err != nil || len(hits) == 0 || hits[0].SessionID == "pi:s00" || ranked == 0 || ranked > 10 {
		t.Fatalf("%+v, %v, %d ranked; want some of the newest 10", hits, err, ranked)
	}
	// Also when a later round, of older ones, is the last: s00 alone is in it.
	minRanked, o.SessionID, ranked = 39, "pi:s00", 0
	if hits, err := ix.Search("never", o); err != nil || len(hits) != 1 || ranked == 0 {
		t.Fatalf("%+v, %v, %d ranked; want s00, and to be told", hits, err, ranked)
	}
}

// Only the first and last day of a window hold rows outside it. They are left
// out as their session is named, not by one read each time a session's next row
// is outside.
func TestABusyDayIsReadOnce(t *testing.T) {
	const noon = 200*86_400_000 + 12*3_600_000
	ix := newTestIndex(t)
	var ms []Message
	for k := range 20_000 {
		ms = append(ms, Message{SourceID: "s", Idx: k, Role: "user", TS: noon - 1, Text: "a common word"})
	}
	ms = append(ms, Message{SourceID: "s", Idx: len(ms), Role: "user", TS: noon + 1, Text: "a common word " + strings.Repeat("and more ", 40)})
	if err := ix.IngestBatch(t.Context(), "pi", []Session{{Source: "pi", SourceID: "s", Title: "x", StartedAt: noon - 1, EndedAt: noon + 1, MsgCount: len(ms)}}, ms); err != nil {
		t.Fatal(err)
	}
	// Against the same search without a window, as machines differ and -race is
	// slow: about as long, where one read a row took a hundred times that.
	timed := func(o SearchOpts) (took time.Duration) {
		began := time.Now()
		if hits, err := ix.Search("common", o); err != nil || len(hits) != 1 || o.After > 0 && hits[0].MsgIdx != 20_000 {
			t.Fatalf("%+v, %v", hits, err)
		}
		return time.Since(began)
	}
	timed(SearchOpts{})
	if all, busy := timed(SearchOpts{}), timed(SearchOpts{After: noon}); busy > 10*all {
		t.Fatalf("took %s, and %s with no window", busy, all)
	} else {
		t.Log(busy, all)
	}
}
