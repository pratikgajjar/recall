package main

import (
	"context"
	"fmt"
	"testing"
)

// The caller's rows must not eat the filtered path's row LIMIT.
func TestExcludeFillsFilteredPage(t *testing.T) {
	ix := newTestIndex(t)
	sessions := []Session{{Source: "pi", SourceID: "mine", Project: "/w", StartedAt: 3000}}
	msgs := []Message{}
	for i := 0; i < 5; i++ {
		msgs = append(msgs, Message{SourceID: "mine", Idx: i, Role: "user", Text: "zebra migration plan zebra zebra"})
	}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("other%d", i)
		sessions = append(sessions, Session{Source: "pi", SourceID: id, Project: "/w", StartedAt: int64(1000 + i)})
		msgs = append(msgs, Message{SourceID: id, Role: "user", Text: "zebra migration plan and a lot of other unrelated words here"})
	}
	if err := ix.IngestBatch(context.Background(), "pi", sessions, msgs); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []SearchOpts{
		{ExcludeSession: "pi:mine", Limit: 3},
		{ExcludeSession: "pi:mine", Limit: 3, Project: "/w"},
	} {
		hits, err := ix.Search("zebra migration", opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 3 {
			t.Errorf("project=%q: %d hits, want 3: %+v", opts.Project, len(hits), hits)
		}
	}
}
