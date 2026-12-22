package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// zstLog reports whether path is a zstd-compressed log (<name>.zst). Codex
// with local_thread_store_compression = true rewrites its rollouts so.
func zstLog(path string) bool { return strings.HasSuffix(path, ".zst") }

// openLog opens a JSONL log for reading from offset. A .zst log is read
// decompressed from its start: a byte offset into the file is not one into
// the stream, so callers never resume one at an offset.
func openLog(path string, offset int64) (io.Reader, func(), error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	if zstLog(path) {
		zr, err := zstd.NewReader(fh)
		if err != nil {
			fh.Close()
			return nil, nil, err
		}
		return zstStream{zr}, func() { zr.Close(); fh.Close() }, nil
	}
	if offset > 0 {
		if _, err := fh.Seek(offset, io.SeekStart); err != nil {
			fh.Close()
			return nil, nil, err
		}
	}
	return fh, func() { fh.Close() }, nil
}

// zstStream marks the decoder's errors, so a caller can tell a .zst cut
// short or damaged (still being written, or a bad disk) from any other
// failure: a plugin error or timeout must not pass for one.
type zstStream struct{ r io.Reader }

func (z zstStream) Read(p []byte) (int, error) {
	n, err := z.r.Read(p)
	if err != nil && err != io.EOF {
		err = zstDamage{err}
	}
	return n, err
}

type zstDamage struct{ err error }

func (e zstDamage) Error() string { return "zstd: " + e.err.Error() }
func (e zstDamage) Unwrap() error { return e.err }

// zstDamaged reports whether err came from decoding a .zst log: the lines
// before it are good, and the session is still on disk.
func zstDamaged(err error) bool {
	var d zstDamage
	return errors.As(err, &d)
}

// logName is a log's name without a .zst suffix: plugins name a session
// after it, and a log compressed in place keeps its id.
func logName(path string) string { return strings.TrimSuffix(filepath.Base(path), ".zst") }

// supersededZst reports whether path is a .zst whose plain log is also on
// disk: Codex stopped between writing one and removing the other. The plain
// log is the live one, which Codex reads and appends to; the .zst is stale.
func supersededZst(path string) bool {
	if !zstLog(path) {
		return false
	}
	_, err := os.Stat(strings.TrimSuffix(path, ".zst"))
	return err == nil
}

// scanTwice runs visit over the logs walk lists, then over those a second
// listing adds. A tool can compress, decompress or archive a log while the
// first listing runs: gone under one name before recall reads it, there under
// another recall has passed. Without the second listing, --prune drops a
// session that is still on disk.
//
// again runs once, before the first log the second listing adds. The first
// listing may have read that session under its other name, so the caller must
// read it whole, not resume it at the last scan's offset, and in a batch of
// its own: ingest merges the messages one batch holds for a session.
func scanTwice(walk func(fn func(path string, d fs.DirEntry) error) error, visit func(path string, d fs.DirEntry) error, again func() error) error {
	visited := map[string]bool{}
	started := false
	for pass := range 2 {
		if err := walk(func(path string, d fs.DirEntry) error {
			if visited[path] || supersededZst(path) {
				return nil
			}
			if _, err := d.Info(); err != nil {
				return nil // gone since it was listed: not visited
			}
			if pass == 1 && !started {
				started = true
				if err := again(); err != nil {
					return err
				}
			}
			visited[path] = true
			return visit(path, d)
		}); err != nil {
			return err
		}
	}
	return nil
}
