package index

import (
	"context"
	"fmt"
	"testing"
)

// Retain keeps what it is told to, searchable and forgettable as before, and
// leaves no trace of the rest.
func TestRetainKeepsOnlyTheSourcesNamed(t *testing.T) {
	ix := newTestIndex(t)
	ctx := context.Background()
	for _, src := range []string{"pi", "codex", "memory"} {
		for i := 0; i < 3; i++ {
			id := fmt.Sprintf("%s%d", src, i)
			s := []Session{{SourceID: id, Title: "title " + id, StartedAt: int64(i + 1), MsgCount: 2}}
			m := []Message{
				{SourceID: id, Idx: 0, Role: "user", TS: 1, Text: "otter " + id},
				{SourceID: id, Idx: 1, Role: "assistant", TS: 2, Text: "heron " + id},
			}
			if err := ix.IngestBatch(ctx, src, s, m); err != nil {
				t.Fatal(err)
			}
		}
		if err := ix.SetMeta("ckpt:"+src, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ix.AddTags("codex:codex1", []string{"kept"}); err != nil {
		t.Fatal(err)
	}
	gone, err := ix.Retain(ctx, []string{"codex", "memory"})
	if err != nil || gone != 3 {
		t.Fatalf("Retain = %d, %v; want 3 gone", gone, err)
	}
	hits, err := ix.Search("otter", SearchOpts{Limit: 50})
	if err != nil || len(hits) != 6 {
		t.Fatalf("otter: %d hits, %v; want 6", len(hits), err)
	}
	for _, h := range hits {
		if h.Source == "pi" {
			t.Fatalf("pi hit survived: %+v", h)
		}
	}
	if h, _ := ix.Search("title", SearchOpts{Limit: 50}); len(h) != 6 {
		t.Errorf("title search: %d hits, want 6", len(h))
	}
	if h, _ := ix.Search("heron", SearchOpts{Tags: []string{"kept"}, Limit: 50}); len(h) != 1 {
		t.Errorf("tagged session lost its tag: %d hits", len(h))
	}
	if ix.GetMeta("ckpt:pi") != "" || ix.GetMeta("ckpt:codex") != "x" {
		t.Errorf("checkpoints: pi=%q codex=%q", ix.GetMeta("ckpt:pi"), ix.GetMeta("ckpt:codex"))
	}
	// A kept session is replaced and forgotten through its ranges as before.
	if err := ix.IngestBatch(ctx, "codex", []Session{{SourceID: "codex1", Title: "t", StartedAt: 1, MsgCount: 1}},
		[]Message{{SourceID: "codex1", Idx: 0, Role: "user", TS: 1, Text: "badger"}}); err != nil {
		t.Fatal(err)
	}
	if h, _ := ix.Search("otter", SearchOpts{SessionID: "codex:codex1", Limit: 50}); len(h) != 0 {
		t.Errorf("replaced session's old rows still found: %+v", h)
	}
	if n, err := ix.ForgetSource("memory"); err != nil || n != 3 {
		t.Fatalf("ForgetSource = %d, %v", n, err)
	}
	if h, _ := ix.Search("otter", SearchOpts{Limit: 50}); len(h) != 2 {
		t.Errorf("after forgetting memory: %d hits, want 2", len(h))
	}
}
