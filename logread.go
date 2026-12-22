package main

import (
	"io"
	"os"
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
		return zr, func() { zr.Close(); fh.Close() }, nil
	}
	if offset > 0 {
		if _, err := fh.Seek(offset, io.SeekStart); err != nil {
			fh.Close()
			return nil, nil, err
		}
	}
	return fh, func() { fh.Close() }, nil
}
