//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// errIndexBusy reports that another `recall index` holds the writer lock and
// the caller asked not to wait for it.
type errIndexBusy struct{ holder int }

func (e errIndexBusy) Error() string {
	if e.holder > 0 {
		return fmt.Sprintf("another `recall index` (pid %d) is running", e.holder)
	}
	return "another `recall index` is running"
}

// lockIndexWriter takes an exclusive lock that serialises `recall index` runs
// against one index, and returns its release func.
//
// The pi extension starts an incremental index after every agent turn, so with
// several pi sessions open two runs regularly overlap. Both read the same
// checkpoint, and both then append the same new messages: a real index had 191
// duplicated messages across 11 live pi sessions, with msg_count and token
// totals counted twice. SQLite's write lock does not prevent it, because the
// checkpoint is read before the write transactions begin.
//
// A background run must not wait (wait=false): it returns errIndexBusy at
// once. The holder indexes every source, and the next run picks up whatever it
// missed. Waiting is what piled up 1,319 runs on one box: each short pi
// process started one, exited, and left it queued behind a 15-hour compaction.
// Only a run someone waits for (`recall index --wait`) polls the lock, so
// Ctrl+C still cancels it.
func lockIndexWriter(ctx context.Context, indexPath string, wait bool) (func(), error) {
	f, err := os.OpenFile(indexPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	warned := false
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Name the holder for runs that find the lock taken. Best effort:
			// the flock, not this pid, is what excludes them.
			if f.Truncate(0) == nil {
				_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
			}
			return func() {
				_ = f.Truncate(0)
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
		}
		if !wait {
			holder := lockHolder(f)
			f.Close()
			return nil, errIndexBusy{holder: holder}
		}
		if !warned {
			fmt.Fprintf(os.Stderr, "  %s; waiting…\n", errIndexBusy{holder: lockHolder(f)})
			warned = true
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func lockHolder(f *os.File) int {
	buf := make([]byte, 32)
	n, _ := f.ReadAt(buf, 0)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	return pid
}
