package index_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/pratikgajjar/recall/index"
)

// Index two sessions, then search them. What a search returns has its
// credentials masked.
func Example() {
	dir, err := os.MkdirTemp("", "recall-example")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ix, err := index.Open(filepath.Join(dir, "index.sqlite"))
	if err != nil {
		log.Fatal(err)
	}
	defer ix.Close()

	sessions := []index.Session{
		{Source: "notes", SourceID: "monday", Title: "Deploy", StartedAt: 1_760_000_000_000, MsgCount: 1},
		{Source: "notes", SourceID: "tuesday", Title: "Lunch", StartedAt: 1_760_086_400_000, MsgCount: 1},
	}
	messages := []index.Message{
		{SourceID: "monday", Role: "user", TS: 1_760_000_000_000, Text: "the migration failed with password=hT7qLw93ZbXk2Rv8"},
		{SourceID: "tuesday", Role: "user", TS: 1_760_086_400_000, Text: "soup again"},
	}
	if err := ix.IngestBatch(context.Background(), "notes", sessions, messages); err != nil {
		log.Fatal(err)
	}

	hits, err := ix.Search("migration", index.SearchOpts{Limit: 5})
	if err != nil {
		log.Fatal(err)
	}
	for _, h := range hits {
		fmt.Println(h.SourceID, h.Snippet)
	}
	// Output: monday the «migration» failed with password=<masked>
}
