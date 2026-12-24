//go:build unix

package index

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// holdOffWriters takes the lock `recall index` holds while it writes, shared,
// and returns what lets it go: nil when it can't be had, busy when that is
// because a writer has it. A file opened to read is enough for that. An index
// without a lock file (a copy, say) has had no such writer.
func holdOffWriters(path string) (release func(), busy bool) {
	f, err := os.Open(path + ".lock")
	if errors.Is(err, fs.ErrNotExist) {
		return func() {}, false
	}
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR)
	}
	return func() { f.Close() }, false
}
