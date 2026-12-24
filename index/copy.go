package index

import (
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

var errChanged = errors.New("the index changed while it was copied")

// openCopy opens a private copy of the index at path and of the WAL beside it,
// where a writer that died leaves its last rows. The copy leaves the disk as
// soon as it is open, so a killed search leaves nothing behind.
func openCopy(path string) (*sql.DB, error) {
	path, err := filepath.EvalSymlinks(path) // SQLite keeps the WAL beside the file itself
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "recall-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	to := filepath.Join(dir, "index.sqlite")
	if err := copySettled([2]string{path, path + "-wal"}, [2]string{to, to + "-wal"}); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", indexDSN(to, true))
	if err != nil {
		return nil, err
	}
	// A second connection would look for the removed file.
	db.SetMaxOpenConns(1)
	if _, err := readVersion(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// copySettled copies the index and its WAL as they were at one moment, or
// fails with errChanged. A writer changes one of the two in every commit and
// every checkpoint.
func copySettled(from, to [2]string) error {
	var before [2]fs.FileInfo
	for i, p := range from {
		info, err := os.Stat(p)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Two writes within one tick of the file system's clock leave the
		// same time: only a file at rest for longer shows the next one.
		if info != nil && time.Since(info.ModTime()).Abs() < 50*time.Millisecond {
			return errChanged
		}
		before[i] = info
	}
	for i, info := range before {
		if info == nil {
			continue
		}
		if err := copyFile(from[i], to[i]); errors.Is(err, fs.ErrNotExist) {
			return errChanged
		} else if err != nil {
			return err
		}
	}
	for i, was := range before {
		is, err := os.Stat(from[i])
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if (was == nil) != (is == nil) || was != nil && (!os.SameFile(was, is) || was.Size() != is.Size() || !was.ModTime().Equal(is.ModTime())) {
			return errChanged
		}
	}
	return nil
}

// copyFile is a variable so that a test can write to the index halfway through.
var copyFile = func(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
