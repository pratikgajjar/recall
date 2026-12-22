package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pratikgajjar/recall/index"
)

func TestSessionDotUsesPiIdentityNotNewestInCWD(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.sqlite")
	t.Setenv("RECALL_INDEX", path)
	t.Setenv("PI_SESSION_ID", "mine")
	ix, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	project, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	sessions := []Session{
		{Source: "pi", SourceID: "mine", Project: project, StartedAt: 1000},
		{Source: "pi", SourceID: "other", Project: project, StartedAt: 2000},
	}
	msgs := []Message{
		{SourceID: "mine", Role: "user", Text: "distinctive apples"},
		{SourceID: "other", Role: "user", Text: "distinctive oranges"},
	}
	if err := ix.IngestBatch(context.Background(), "pi", sessions, msgs); err != nil {
		t.Fatal(err)
	}
	ix.Close()

	ix, err = index.OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	id, err := resolveSessionID(ix, ".")
	if err != nil || id != "pi:mine" {
		t.Fatalf("resolve . = %q, %v", id, err)
	}
	hits, err := ix.Search("distinctive", SearchOpts{SessionID: id})
	if err != nil || len(hits) != 1 || hits[0].SessionID != "pi:mine" {
		t.Fatalf("--in . scoped to wrong session: hits=%+v err=%v", hits, err)
	}
	if explicit, err := resolveSessionID(ix, "pi:other"); err != nil || explicit != "pi:other" {
		t.Fatalf("explicit id changed: %q, %v", explicit, err)
	}
}

func TestSessionDotFailsClosed(t *testing.T) {
	t.Setenv("RECALL_SOVA_URL", "off") // not the store of the shell that runs the test
	path := filepath.Join(t.TempDir(), "index.sqlite")
	t.Setenv("RECALL_INDEX", path)
	ix, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ix.IngestBatch(context.Background(), "pi", []Session{{Source: "pi", SourceID: "other"}}, []Message{{SourceID: "other", Role: "user", Text: "hello"}}); err != nil {
		t.Fatal(err)
	}
	ix.Close()

	t.Setenv("PI_SESSION_ID", "")
	if err := runFind([]string{"hello", "--in", "."}); err == nil || !strings.Contains(err.Error(), "PI_SESSION_ID") {
		t.Fatalf("missing identity must fail clearly, got %v", err)
	}
	t.Setenv("PI_SESSION_ID", "not-indexed")
	if err := runFind([]string{"hello", "--in", "."}); err == nil || !strings.Contains(err.Error(), "recall index") {
		t.Fatalf("find --in . must reject unindexed identity, got %v", err)
	}
	ix, err = index.OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	if _, err := resolveSessionID(ix, "pi:other"); err != nil {
		t.Fatalf("explicit ID should work outside Pi: %v", err)
	}
}

// find leaves out the calling Pi session: its own transcript holds the words
// it just typed and was the top hit for 12.6% of agent searches.
func TestFindExcludesCallingSession(t *testing.T) {
	ix := newTestIndex(t)
	sessions := []Session{
		{Source: "pi", SourceID: "mine", Project: "/w", StartedAt: 2000},
		{Source: "pi", SourceID: "other", Project: "/w", StartedAt: 1000},
	}
	msgs := []Message{
		{SourceID: "mine", Role: "user", Text: "zebra migration plan zebra zebra"},
		{SourceID: "other", Role: "user", Text: "zebra migration plan"},
	}
	if err := ix.IngestBatch(context.Background(), "pi", sessions, msgs); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []SearchOpts{
		{ExcludeSession: "pi:mine"},                // pooled path
		{ExcludeSession: "pi:mine", Project: "/w"}, // filtered path
	} {
		hits, err := ix.Search("zebra migration", opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].SessionID != "pi:other" {
			t.Fatalf("opts %+v: hits = %+v, want only pi:other", opts, hits)
		}
	}
	hits, err := ix.Search("", SearchOpts{ExcludeSession: "pi:mine"})
	if err != nil || len(hits) != 1 || hits[0].SessionID != "pi:other" {
		t.Fatalf("recent: hits = %+v, err = %v", hits, err)
	}
	hits, err = ix.Search("zebra", SearchOpts{SessionID: "pi:mine"})
	if err != nil || len(hits) == 0 || hits[0].SessionID != "pi:mine" {
		t.Fatalf("--in still reaches the session: hits = %+v, err = %v", hits, err)
	}
}

func TestCommandShaped(t *testing.T) {
	for arg, want := range map[string]bool{
		"read": true, "task": true, "last": true, "rv-4811": true,
		"remote chat": false, "--json": false, "Deploy": false, "": false,
	} {
		if got := commandShaped(arg); got != want {
			t.Errorf("commandShaped(%q) = %v, want %v", arg, got, want)
		}
	}
}

// TestShowHint: read verbs and bare session ids point at `recall show`;
// other words do not.
func TestShowHint(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		args []string
		want string
	}{
		{"read", []string{"pi:019e"}, "recall show pi:019e"},
		{"transcript", nil, "recall show <session-id>"},
		{"pi:019e-aa", []string{"--range", "1:5"}, "recall show pi:019e-aa --range 1:5"},
		{"source:pi", nil, ""},
		{"error:timeout", nil, ""},
		{"deploy", nil, ""},
	} {
		if got := showHint(c.cmd, c.args); got != c.want {
			t.Errorf("showHint(%q, %q) = %q, want %q", c.cmd, c.args, got, c.want)
		}
	}
}
