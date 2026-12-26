package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pratikgajjar/recall/index"
	"github.com/pratikgajjar/recall/mask"
)

// Sova (github.com/pratikgajjar/sova) runs pi sessions whose entries it keeps
// in its own store, not in a JSONL file pi appends to: a session moved there
// has its file renamed <file>.stored, and one born there never had a file.
// Sova indexes them itself, with this repo's package index, as their entries
// are written, so recall asks it rather than keeping a copy:
//
//	GET  /search?q=…&format=json                → {"hits":[…], "building":{…}}
//	POST /kv/session {"session","from","max"}   → {"stored","live","entries":[…],"next"}
//
// find merges Sova's hits with the local index's (Codex, memory, notes, pi
// sessions still on files); show and open read a stored session from the
// store, an entry per JSONL line, through the same pi parser.

// storePage is how many entries one read asks for, so a session of hundreds
// of MB is never one reply.
const storePage = 2000

type sovaStore struct {
	URL    string
	Client *http.Client
	// Configured is true when RECALL_SOVA_URL or SOVA_URL named the store.
	// Most machines have none, so find is silent when nothing listens at the
	// default URL, unless something else says a store is expected
	// (searcher.storeExpected).
	Configured bool
	// seen is a marker file beside the index: the store at the default URL
	// answered here once. find and show read the index read-only, so not a
	// meta row.
	seen string
}

const defaultSovaURL = "http://127.0.0.1:7717"

// atDefault reports whether the store is the one a shell with no env asks.
// The env can name it too: Sova sets SOVA_URL to it for the agents it runs.
func (s *sovaStore) atDefault() bool {
	return !s.Configured || s.URL == defaultSovaURL || s.URL == "http://localhost:7717"
}

// newSovaStore is Sova on this machine: RECALL_SOVA_URL, else SOVA_URL, else
// defaultSovaURL. "off" in the one that counts reads files only.
func newSovaStore() *sovaStore {
	u := os.Getenv("RECALL_SOVA_URL")
	if u == "" {
		u = os.Getenv("SOVA_URL")
	}
	if u == "off" {
		return nil
	}
	configured := u != ""
	if u == "" {
		u = defaultSovaURL
	}
	return &sovaStore{URL: strings.TrimRight(u, "/"), Client: &http.Client{Timeout: 2 * time.Minute}, Configured: configured,
		seen: defaultIndexPath() + ".store-seen"}
}

// markSeen records that the store at the default URL answered, whichever
// command asked. Best effort: without the marker, recall only says less when
// that store is down.
func (s *sovaStore) markSeen() {
	if s.seen == "" || !s.atDefault() {
		return // with the env unset, recall would not ask this one
	}
	if _, err := os.Stat(s.seen); err != nil {
		_ = os.WriteFile(s.seen, nil, 0o644)
	}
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
	if resp.StatusCode != http.StatusOK {
		return &statusError{path, resp.StatusCode, strings.TrimSpace(string(data))}
	}
	if JSONUnmarshal(data, out) != nil {
		return errNotJSON
	}
	s.markSeen()
	return nil
}

// sovaHits is what GET /search answers.
type sovaHits struct {
	Hits     []Hit `json:"hits"`
	Unranked int   `json:"unranked"` // see SearchOpts.Unranked
	Building *struct {
		Read     int64 `json:"read"`
		Sessions int64 `json:"sessions"`
	} `json:"building"`
}

// search asks Sova for the hits among the sessions it keeps.
func (s *sovaStore) search(ctx context.Context, query string, opts SearchOpts) (sovaHits, error) {
	q := url.Values{"q": {query}, "format": {"json"}, "limit": {strconv.Itoa(opts.Limit)}}
	set := func(k, v string) {
		if v != "" {
			q.Set(k, v)
		}
	}
	set("session", opts.SessionID)
	set("repo", opts.Project)
	// Always sent, empty included, so Sova leaves out the caller recall
	// names and no other.
	q.Set("exclude", opts.ExcludeSession)
	if opts.After > 0 {
		q.Set("after", strconv.FormatInt(opts.After, 10))
	}
	if opts.Before > 0 {
		q.Set("before", strconv.FormatInt(opts.Before, 10))
	}
	var out sovaHits
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/search?"+q.Encode(), nil)
	if err != nil {
		return out, err
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return out, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return out, errNoSearch
	}
	if resp.StatusCode != http.StatusOK {
		return out, &statusError{"/search", resp.StatusCode, strings.TrimSpace(string(data))}
	}
	if JSONUnmarshal(data, &out) != nil {
		return out, errNotJSON
	}
	s.markSeen()
	return out, nil
}

// page is up to max entries of session from entry from on.
func (s *sovaStore) page(ctx context.Context, session string, from, max int64) (storedPage, error) {
	var out storedPage
	err := s.post(ctx, "/kv/session", map[string]any{"session": session, "from": from, "max": max}, &out)
	return out, err
}

// stored reports whether Sova keeps session, with an error when Sova does
// not answer.
func (s *sovaStore) stored(ctx context.Context, session string) (bool, error) {
	if s == nil {
		return false, nil
	}
	// From past the end: whether it is stored, with no entries.
	p, err := s.page(ctx, session, 1<<62, 1)
	return err == nil && p.Stored, err
}

var (
	errNoSearch = errors.New("this Sova has no /search (update Sova)")
	// errNotJSON stands in for the decoder's error, which quotes the reply cut
	// to a few bytes: mask cannot see a token there.
	errNotJSON = errors.New("the reply is not the JSON recall expects")
)

// statusError is an answer other than 200.
type statusError struct {
	path string
	code int
	body string
}

func (e *statusError) Error() string { return fmt.Sprintf("sova %s: %d %s", e.path, e.code, e.body) }

// storeDown is a store that is expected and did not answer: what it keeps is
// unknown, not absent.
type storeDown struct {
	url string
	err error
}

func (e *storeDown) Error() string {
	if !plainURL(e.url) {
		return "Sova did not answer at the address in RECALL_SOVA_URL or SOVA_URL (" + e.kind() + "; a password in it needs its / @ : # ? percent-encoded)"
	}
	// Without the request's URL and ports, which differ between requests: a
	// second search (printOutsideFilter) then says the same note, once.
	err := e.err
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		err = ue.Err
	}
	if oe := (*net.OpError)(nil); errors.As(err, &oe) {
		err = oe.Err
	}
	// An error body can hold anything: masked, then kept to a line.
	why := strings.Join(strings.Fields(mask.Text(err.Error(), index.Masked)), " ")
	if len(why) > 300 {
		why = index.ClipUTF8(why, 300) + "…"
	}
	return fmt.Sprintf("Sova did not answer at %s (%s)", e.url, why)
}

// plainURL reports whether raw is a scheme, a host and a port only. Any other
// URL can hold a password, in more forms than mask knows, or one Go reads as
// the host: neither it nor an error, which can quote it, is printed.
func plainURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
		strings.TrimSuffix(raw, "/") == u.Scheme+"://"+u.Host
}

// kind says what failed in words that hold nothing of the URL or the reply.
func (e *storeDown) kind() string {
	var status *statusError
	var errno syscall.Errno
	var timeout net.Error
	switch {
	case errors.As(e.err, &status):
		return fmt.Sprintf("status %d", status.code)
	case errors.Is(e.err, errNoSearch), errors.Is(e.err, errNotJSON):
		return e.err.Error()
	case errors.As(e.err, &errno):
		return errno.Error()
	case errors.As(e.err, &timeout) && timeout.Timeout():
		return "timed out"
	}
	return "the request failed"
}

// noFile is a pi session with no file whose read from the store failed too.
// Whether a store is expected decides what to tell the user (unreadStored).
type noFile struct {
	session string
	err     error // of the store
}

func (e *noFile) Error() string { return "pi session " + e.session + " not found" }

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
