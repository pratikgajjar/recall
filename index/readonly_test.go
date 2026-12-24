//go:build unix

package index

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// readOnlyIndex is an index whose directory nothing may be written in, with a
// lock file as `recall index` leaves one.
func readOnlyIndex(t *testing.T, before func(ix *Index, path string)) string {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root writes anyway")
	}
	dir := filepath.Join(t.TempDir(), "a dir")
	path := filepath.Join(dir, "index.sqlite")
	ix, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if before != nil {
		before(ix, path)
	}
	ix.Close()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	return path
}

// writerLock takes the lock as `recall index` does, or reports that it can't.
func writerLock(t *testing.T, path string) (unlock func(), ok bool) {
	t.Helper()
	f, err := os.OpenFile(path+".lock", os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, false
	}
	return func() { f.Close() }, true
}

// A search answers where it may not write beside the index, as in a sandbox,
// and no writer starts under it: SQLite would give it wrong rows.
func TestOpenReadWhereNothingMayBeWritten(t *testing.T) {
	path := readOnlyIndex(t, nil)
	r, err := OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`DELETE FROM meta`); err == nil {
		t.Error("a read handle wrote")
	}
	if _, ok := writerLock(t, path); ok {
		t.Error("a writer could start under a reader that takes the file as unchanging")
	}
	r.Close()
	if unlock, ok := writerLock(t, path); !ok {
		t.Error("the reader still holds writers off after Close")
	} else {
		unlock()
	}
}

// While a writer holds the lock the index may change: the reader waits.
func TestOpenReadWaitsForAWriter(t *testing.T) {
	path := readOnlyIndex(t, nil)
	unlock, ok := writerLock(t, path)
	if !ok {
		t.Fatal("no lock")
	}
	const busy = 300 * time.Millisecond
	time.AfterFunc(busy, unlock)
	began := time.Now()
	r, err := OpenRead(path)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if took := time.Since(began); took < busy {
		t.Errorf("read the index as unchanging after %v, while a writer had it", took)
	}
}

// Rows only a dead writer's WAL holds are missing from the file: say so
// rather than answer without them.
func TestOpenReadRefusesAnUnfinishedWrite(t *testing.T) {
	var wal []byte
	path := readOnlyIndex(t, func(ix *Index, path string) {
		if _, err := ix.db.Exec(`INSERT INTO meta(k, v) VALUES('probe', '1')`); err != nil {
			t.Fatal(err)
		}
		var err error
		if wal, err = os.ReadFile(path + "-wal"); err != nil || len(wal) == 0 {
			t.Fatalf("no WAL to leave behind: %v", err)
		}
	})
	dir := filepath.Dir(path)
	os.Chmod(dir, 0o700)
	if err := os.WriteFile(path+"-wal", wal, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o500)
	r, err := OpenRead(path)
	if err == nil {
		r.Close()
		t.Fatal("answered without the rows in the WAL")
	}
	if !strings.Contains(err.Error(), "did not finish") {
		t.Errorf("error %q does not say what is wrong", err)
	}
}
