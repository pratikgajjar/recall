package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Sova (github.com/pratikgajjar/sova) runs pi sessions whose entries it keeps
// in its own store, not in a JSONL file pi appends to: a session moved there
// has its file renamed <file>.stored, and one born there never had a file.
// The store is the only place such a session is current, so recall reads it
// through Sova's loopback routes:
//
//	POST /kv/sessions  {}                         → {"sessions":[{"session","entries","at","live"}]}
//	POST /kv/session   {"session","from","max"}   → {"stored","live","entries":[…],"next"}
//
// Each entry is one line of the session's JSONL, so the pi parser reads it
// unchanged. Sova also writes a snapshot of each stored session under
// ~/.pi/agent/subagents/sova-store when a run ends; recall reads those only
// while Sova does not answer, because they lag a running session.

// storeCkptPrefix marks a stored session's checkpoint entry, keyed as Sova
// names a stored session's path ("sova-store:<id>"). Its fileState holds
// Size = entries seen, MTime = the newest entry's time (ms), Offset = entries
// consumed.
const storeCkptPrefix = "sova-store:"

// storePage is how many entries one read asks for, so a session of hundreds
// of MB is never one reply.
const storePage = 2000

// errStoreRoute is an older Sova without /kv/sessions.
var errStoreRoute = errors.New("this Sova has no /kv/sessions route (update Sova)")

type sovaStore struct {
	URL    string
	Client *http.Client
}

// newSovaStore is Sova on this machine: RECALL_SOVA_URL, else SOVA_URL, else
// http://127.0.0.1:7717. RECALL_SOVA_URL=off reads files only.
func newSovaStore() *sovaStore {
	u := os.Getenv("RECALL_SOVA_URL")
	if u == "off" {
		return nil
	}
	if u == "" {
		u = os.Getenv("SOVA_URL")
	}
	if u == "" {
		u = "http://127.0.0.1:7717"
	}
	return &sovaStore{URL: strings.TrimRight(u, "/"), Client: &http.Client{Timeout: 2 * time.Minute}}
}

type storedCount struct {
	Session string `json:"session"`
	Entries int64  `json:"entries"`
	At      int64  `json:"at"`
	Live    bool   `json:"live"`
}

type storedPage struct {
	Stored  bool     `json:"stored"`
	Live    bool     `json:"live"`
	Entries []string `json:"entries"`
	Next    int64    `json:"next"`
}

func (s *sovaStore) post(ctx context.Context, path string, body any, out any) error {
	raw, err := JSONMarshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound && path == "/kv/sessions" {
		return errStoreRoute
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sova %s: %d %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return JSONUnmarshal(data, out)
}

// list is every session Sova keeps, with its entry count.
func (s *sovaStore) list(ctx context.Context) ([]storedCount, error) {
	var out struct {
		Sessions []storedCount `json:"sessions"`
	}
	if err := s.post(ctx, "/kv/sessions", struct{}{}, &out); err != nil {
		return nil, err
	}
	return out.Sessions, nil
}

// page is up to max entries of session from entry from on.
func (s *sovaStore) page(ctx context.Context, session string, from, max int64) (storedPage, error) {
	var out storedPage
	err := s.post(ctx, "/kv/session", map[string]any{"session": session, "from": from, "max": max}, &out)
	return out, err
}

// stored reports whether Sova keeps session; false when Sova does not answer.
func (s *sovaStore) stored(ctx context.Context, session string) bool {
	if s == nil {
		return false
	}
	// From past the end: whether it is stored, with no entries.
	p, err := s.page(ctx, session, 1<<62, 1)
	return err == nil && p.Stored
}

// storeReader reads a stored session's entries as JSONL lines, a page at a
// time as they are consumed. Next is how many entries it has read through.
type storeReader struct {
	ctx     context.Context
	s       *sovaStore
	session string
	next    int64
	buf     bytes.Buffer
	done    bool
	stored  bool
}

func (r *storeReader) Read(p []byte) (int, error) {
	for r.buf.Len() == 0 && !r.done {
		page, err := r.s.page(r.ctx, r.session, r.next, storePage)
		if err != nil {
			return 0, err
		}
		r.stored = page.Stored
		for _, e := range page.Entries {
			r.buf.WriteString(e)
			r.buf.WriteByte('\n')
		}
		if page.Next < r.next+int64(len(page.Entries)) {
			page.Next = r.next + int64(len(page.Entries))
		}
		r.next = page.Next
		// An older Sova ignores max and returns every entry at once.
		r.done = !page.Stored || len(page.Entries) < storePage
	}
	if r.buf.Len() == 0 {
		return 0, io.EOF
	}
	return r.buf.Read(p)
}
