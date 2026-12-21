package index

import (
	"context"
	"testing"
)

// A caller's cursor commits with the rows it describes, and reads back by
// prefix.
func TestIngestWithMetaCommitsTheCursor(t *testing.T) {
	ix := newTestIndex(t)
	s := []Session{{Source: "pi", SourceID: "a", Title: "cursor", MsgCount: 1}}
	m := []Message{{SourceID: "a", Idx: 0, Role: "user", Text: "zanzibar cursor"}}
	if err := ix.IngestWithMeta(context.Background(), "pi", s, m, map[string]string{"sova:a": "3", "other": "x"}); err != nil {
		t.Fatal(err)
	}
	got, err := ix.MetaPrefix("sova:")
	if err != nil || len(got) != 1 || got["a"] != "3" {
		t.Fatalf("MetaPrefix = %v, %v", got, err)
	}
	if hits, _ := ix.Search("zanzibar", SearchOpts{}); len(hits) != 1 {
		t.Fatalf("hits = %d", len(hits))
	}
	if err := ix.DeleteMeta("sova:a"); err != nil || ix.GetMeta("sova:a") != "" {
		t.Fatalf("DeleteMeta: %v", err)
	}
	// A failed ingest writes no cursor.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ix.IngestWithMeta(ctx, "pi", s, m, map[string]string{"sova:b": "1"}); err == nil {
		t.Fatal("cancelled ingest succeeded")
	}
	if ix.GetMeta("sova:b") != "" {
		t.Fatal("cursor written without its rows")
	}
}
