package index

import (
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite/vfs"
)

var (
	errChanged    = errors.New("the index changed while it was copied")
	errUnfinished = errors.New("its last write did not finish: run `recall index` where it may write")
)

// openCopy opens a private copy of the index at path, and returns what lets go
// of it once the database is closed. The copy is a file without a name, so a
// search killed at any moment leaves none of its text on the disk, and each
// connection reads it through the one handle.
func openCopy(path string) (*sql.DB, func(), error) {
	path, err := filepath.EvalSymlinks(path) // SQLite keeps the WAL beside the file itself
	if err != nil {
		return nil, nil, err
	}
	f, err := os.CreateTemp("", "recall-")
	if err != nil {
		return nil, nil, err
	}
	unnamed := os.Remove(f.Name()) == nil
	drop := func() {
		f.Close()
		if !unnamed { // Windows removes no open file
			os.Remove(f.Name())
		}
	}
	if err := copySettled(path, f); err != nil {
		drop()
		return nil, nil, err
	}
	name, files, err := vfs.New(oneFile{f})
	if err != nil {
		drop()
		return nil, nil, err
	}
	done := func() {
		files.Close()
		drop()
	}
	// immutable, as nothing writes to the copy: SQLite then wants no WAL.
	db, err := sql.Open("sqlite", "file:"+copyName+"?vfs="+name+"&immutable=1&"+dsnParams(true))
	if err != nil {
		done()
		return nil, nil, err
	}
	if _, err := readVersion(db); err != nil {
		db.Close()
		done()
		return nil, nil, err
	}
	return db, done, nil
}

// copySettled copies the index at path as it was at one moment, or fails: with
// errUnfinished when rows are only in the WAL, with errChanged when a writer
// was at work.
func copySettled(path string, to io.Writer) error {
	if wal, err := os.Stat(path + "-wal"); err == nil && wal.Size() > 0 {
		return errUnfinished
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	from, err := os.Open(path)
	if err != nil {
		return err
	}
	defer from.Close()
	was, err := from.Stat()
	if err != nil {
		return err
	}
	// Two writes within one tick of the file system's clock leave the same
	// time: only a file at rest for longer shows the next one. Some keep whole
	// seconds, or two of them.
	tick := 50 * time.Millisecond
	if was.ModTime().Nanosecond() == 0 {
		tick = 2500 * time.Millisecond
	}
	if time.Since(was.ModTime()).Abs() < tick {
		return errChanged
	}
	if err := copyBytes(to, from); err != nil {
		return err
	}
	is, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(was, is) || was.Size() != is.Size() || !was.ModTime().Equal(is.ModTime()) {
		return errChanged
	}
	return nil
}

// copyBytes is a variable so that a test can write to the index halfway.
var copyBytes = func(to io.Writer, from *os.File) error {
	_, err := io.Copy(to, from)
	return err
}

const copyName = "copy.sqlite"

// oneFile is a file system of one open file. Each Open reads it from the start
// on its own.
type oneFile struct{ f *os.File }

func (o oneFile) Open(name string) (fs.File, error) {
	if name != copyName {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	info, err := o.f.Stat()
	if err != nil {
		return nil, err
	}
	return reading{io.NewSectionReader(o.f, 0, info.Size()), info}, nil
}

type reading struct {
	*io.SectionReader
	info fs.FileInfo
}

func (r reading) Stat() (fs.FileInfo, error) { return r.info, nil }
func (r reading) Close() error               { return nil }
