package index

import (
	"context"
	"errors"
	"fmt"
	"testing"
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
