//go:build !unix

package index

// holdOffWriters can't hold a writer off where flock is unavailable.
// Releases ship for darwin and linux only.
func holdOffWriters(string) (release func(), busy bool) { return nil, false }
