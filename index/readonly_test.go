//go:build unix

package index

import (
	"fmt"
	"os"
	"path/filepath"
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
		if err := copyFile(path+end, to+end); err != nil && !os.IsNotExist(err) {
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

// A search answers where it may not write beside the index, as in a sandbox,
// also through a symlink and with rows only a dead writer's WAL holds. It
// leaves no copy of the index behind.
func TestOpenReadWhereNothingMayBeWritten(t *testing.T) {
	path, ix := written(t, 3) // still open: its rows are in the WAL
	if wal, err := os.Stat(path + "-wal"); err != nil || wal.Size() == 0 {
		t.Fatalf("no WAL to test with: %v", err)
	}
	dead := sealed(t, path)
	ix.Close()
	whole := sealed(t, path)
	link := filepath.Join(t.TempDir(), "link.sqlite")
	if err := os.Symlink(dead, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"closed": whole, "dead writer": dead, "symlink": link} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			r, err := OpenRead(path)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Errorf("a killed search would leave %v", left)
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
		})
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
	soon := time.Now().Add(40 * time.Millisecond) // the longer window a busy machine needs
	if err := os.Chtimes(path, soon, soon); err != nil {
		t.Fatal(err)
	}
	if db, err := openCopy(path); err == nil {
		db.Close()
		t.Error("copied an index written this moment")
	}
	time.Sleep(100 * time.Millisecond)
	db, err := openCopy(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	whole := copyFile
	defer func() { copyFile = whole }()
	copyFile = func(from, to string) error {
		if from != path {
			return whole(from, to)
		}
		was, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		put(2)
		is, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		return os.WriteFile(to, append(was[:len(was)/2:len(was)/2], is[len(was)/2:]...), 0o600)
	}
	if db, err = openCopy(path); err == nil {
		var values int
		err := db.QueryRow(`SELECT count(DISTINCT v) FROM meta WHERE k LIKE 'probe%'`).Scan(&values)
		db.Close()
		t.Errorf("accepted a copy of two moments: %d values where every write has one, %v", values, err)
	}
}
