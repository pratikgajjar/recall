package index

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// Tags are the only thing in the index that cannot be rebuilt from source: the
// help text calls the index disposable *because* tags survive. A schema upgrade
// now drops and recreates tables, so that promise is one careless DROP away from
// being false, and nothing would notice until someone looked for a bookmark.
func TestTagsSurviveRebuildAndSchemaUpgrade(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "i.sqlite")

	ix, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	sid := "pi:s1"
	if err := ix.IngestBatch(context.Background(), "pi",
		[]Session{{Source: "pi", SourceID: "s1", Title: "t", MsgCount: 1}},
		[]Message{{SourceID: "s1", Idx: 0, Role: "user", Text: "a decision worth bookmarking"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.AddTags(sid, []string{"important-decision"}); err != nil {
		t.Fatal(err)
	}
	ix.Close()

	// Pretend an older build wrote this, so reopening runs the migration.
	raw, err := sql.Open("sqlite", indexDSN(path, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE meta SET v='4' WHERE k='schema_version'`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	ix2, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	defer ix2.Close()

	tags, err := ix2.SessionTags(sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) == 0 {
		t.Fatal("the tag did not survive the schema upgrade — it cannot be rebuilt from source")
	}
	var found bool
	for _, tg := range tags {
		if tg == "important-decision" {
			found = true
		}
	}
	if !found {
		t.Errorf("tags after upgrade = %v, want important-decision", tags)
	}
}
