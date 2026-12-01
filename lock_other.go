//go:build !unix

package main

import "context"

// errIndexBusy is never returned here; see lock_unix.go.
type errIndexBusy struct{ holder int }

func (errIndexBusy) Error() string { return "another `recall index` is running" }

// lockIndexWriter is a no-op where flock is unavailable; see lock_unix.go.
// Releases ship for darwin and linux only.
func lockIndexWriter(context.Context, string, bool) (func(), error) { return func() {}, nil }
