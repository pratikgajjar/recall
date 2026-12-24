//go:build unix

package index

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sealed is a copy of the index at path as it is now, WAL included, in a
// directory nothing may be written in.
func sealed(t *testing.T, path string) string {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root writes anyway")
	}
	dir := filepath.Join(t.TempDir(), "a dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dir, "index.sqlite")
	for _, end := range []string{"", "-wal"} {
		b, err := os.ReadFile(path + end)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to+end, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	return to
}

func written(t *testing.T, rows int) (path string, ix *Index) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "index.sqlite")
	ix, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	for i := range rows {
		if _, err := ix.db.Exec(`INSERT INTO meta(k, v) VALUES(?, 'x')`, fmt.Sprint("probe", i)); err != nil {
			t.Fatal(err)
		}
	}
	return path, ix
}

func probes(t *testing.T, r *Index) (n int) {
	t.Helper()
	if err := r.db.QueryRow(`SELECT count(*) FROM meta WHERE k LIKE 'probe%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func link(t *testing.T, path string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "link.sqlite")
	if err := os.Symlink(path, to); err != nil {
		t.Fatal(err)
	}
	return to
}

// A search answers where it may not write beside the index, as in a sandbox,
// and goes on answering after one was cancelled.
func TestOpenReadWhereNothingMayBeWritten(t *testing.T) {
	path, ix := written(t, 3)
	ix.Close()
	path = sealed(t, path)
	for name, path := range map[string]string{"file": path, "symlink": link(t, path)} {
		t.Run(name, func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "q?x #%41")
			if err := os.Mkdir(tmp, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMPDIR", tmp)
			r, err := OpenRead(path)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Errorf("left %v in the temp directory", left)
			}
			if n := probes(t, r); n != 3 {
				t.Errorf("%d rows, want 3", n)
			}
			if _, err := r.db.Exec(`DELETE FROM meta`); err == nil {
				t.Error("a read handle wrote")
			}
			if _, err := r.Search("probe", SearchOpts{Limit: 3}); err != nil {
				t.Error(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			var n int
			if err := r.db.QueryRowContext(ctx, `WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM i) SELECT count(*) FROM i`).Scan(&n); err == nil {
				t.Fatal("an endless query ended by itself")
			}
			if n := probes(t, r); n != 3 {
				t.Errorf("%d rows after a cancelled query, want 3", n)
			}
			// More than one connection at once.
			rows, err := r.db.Query(`SELECT k FROM meta WHERE k LIKE 'probe%'`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				if n := probes(t, r); n != 3 {
					t.Errorf("%d rows beside an open query, want 3", n)
				}
			}
		})
	}
}

// Rows only a dead writer's WAL holds are missing from the file: say so rather
// than answer without them.
func TestOpenReadRefusesAnUnfinishedWrite(t *testing.T) {
	path, _ := written(t, 3) // still open: its rows are in the WAL
	if wal, err := os.Stat(path + "-wal"); err != nil || wal.Size() == 0 {
		t.Fatalf("no WAL to test with: %v", err)
	}
	path = sealed(t, path)
	for name, path := range map[string]string{"file": path, "symlink": link(t, path)} {
		r, err := OpenRead(path)
		if err == nil {
			r.Close()
			t.Errorf("%s: answered without the rows in the WAL", name)
		} else if !errors.Is(err, errUnfinished) || strings.Contains(err.Error(), "outdated") {
			t.Errorf("%s: error %q does not say what is wrong", name, err)
		}
	}
}

// A copy is accepted only of an index at rest: not when a whole write (open,
// commit, checkpoint, close) falls within the copying, nor so soon after one
// that the next would leave the same file time.
func TestCopyIsOfOneMoment(t *testing.T) {
	path, ix := written(t, 0)
	put := func(n int) {
		w, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if _, err := w.db.Exec(`WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM i WHERE n < 3000)
			INSERT OR REPLACE INTO meta(k, v) SELECT 'probe'||n, printf('%d %0400d', ?, 0) FROM i`, n); err != nil {
			t.Fatal(err)
		}
	}
	put(1)
	ix.Close()
	at := func(when time.Time) {
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	try := func() error {
		db, done, err := openCopy(path)
		if err != nil {
			return err
		}
		defer done()
		defer db.Close()
		var values int
		err = db.QueryRow(`SELECT count(DISTINCT v) FROM meta WHERE k LIKE 'probe%'`).Scan(&values)
		if err != nil || values != 1 {
			t.Errorf("a copy of two moments: %d values where every write has one, %v", values, err)
		}
		return nil
	}

	now := time.Now()
	at(now.Add(40 * time.Millisecond)) // ahead, for a machine too busy to get here at once
	if err := try(); !errors.Is(err, errChanged) {
		t.Errorf("written this moment: %v", err)
	}
	at(now.Add(-time.Second).Truncate(time.Second)) // as where file times are whole seconds
	if err := try(); !errors.Is(err, errChanged) {
		t.Errorf("written within the last two seconds: %v", err)
	}
	at(now.Add(-time.Minute).Add(time.Nanosecond))
	if err := try(); err != nil {
		t.Errorf("at rest: %v", err)
	}

	whole := copyBytes
	defer func() { copyBytes = whole }()
	copyBytes = func(to io.Writer, from *os.File) error {
		info, err := from.Stat()
		if err != nil {
			return err
		}
		if _, err := io.CopyN(to, from, info.Size()/2); err != nil {
			return err
		}
		put(2)
		return whole(to, from)
	}
	if err := try(); !errors.Is(err, errChanged) {
		t.Errorf("written while it was copied: %v", err)
	}
}
