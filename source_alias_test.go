package main

import (
	"context"
	"testing"
)

// A deleted document stays indexed until a full prune, and newest-first alone
// printed it: `recall skill web-browser` sent agents to a deleted worktree.
func TestNewestReadableSkipsDocumentsGoneFromTheirSource(t *testing.T) {
	ix := newTestIndex(t)
	sessions := []Session{
		{Source: "skill", SourceID: "/main/web-browser/SKILL.md", Title: "web-browser", StartedAt: 100},
		{Source: "skill", SourceID: "/wt/gone/web-browser/SKILL.md", Title: "web-browser", StartedAt: 200},
	}
	msgs := []Message{
		{SourceID: "/main/web-browser/SKILL.md", Role: "skill", Text: "main", TS: 100},
		{SourceID: "/wt/gone/web-browser/SKILL.md", Role: "skill", Text: "gone", TS: 200},
	}
	if err := ix.IngestBatch(context.Background(), "skill", sessions, msgs); err != nil {
		t.Fatal(err)
	}
	live := func(_, sourceID string) bool { return sourceID != "/wt/gone/web-browser/SKILL.md" }
	if got := newestReadable(ix, "skill", "web-browser", live); got != "skill:/main/web-browser/SKILL.md" {
		t.Fatalf("newestReadable = %q, want the live main copy", got)
	}
	if got := newestReadable(ix, "skill", "web-browser", func(string, string) bool { return true }); got != "skill:/wt/gone/web-browser/SKILL.md" {
		t.Fatalf("with both readable, want the newest; got %q", got)
	}
	if got := newestReadable(ix, "skill", "nothing", live); got != "" {
		t.Fatalf("unknown title = %q, want empty", got)
	}
}
