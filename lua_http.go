package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// --- http kind: index a local service -------------------------------------
//
// The manifest names a URL on this machine whose body lists records, with
// {since} where the service takes a cursor. recall does the request; the
// plugin's docs(body, st) turns the body into documents and sets st.since to
// the cursor for the next pass. The wire never enters Lua.
//
// A pass first asks for what changed after the stored cursor. An empty body
// ends the pass. Otherwise recall reads the whole set (since=0) and the plugin
// returns the documents that changed, each replaced whole. A service that is
// not running makes the plugin unavailable, and recall skips it.

// httpTimeout bounds one request. Var for tests.
var httpTimeout = 10 * time.Second

// httpMaxBody caps a response so a runaway service can't exhaust memory.
const httpMaxBody = 256 << 20

// checkLocalURL accepts only http(s) on a loopback host: a plugin indexes a
// service on this machine, not the network.
func checkLocalURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("http kind requires url")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url %q: http or https", raw)
	}
	switch h := u.Hostname(); h {
	case "localhost":
	default:
		if ip := net.ParseIP(h); ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("url %q: host must be localhost or a loopback address", raw)
		}
	}
	return nil
}

func (a *luaAdapter) httpURL(since string) string {
	return strings.ReplaceAll(a.man.url, "{since}", url.QueryEscape(since))
}

// httpAvailable reports whether the service accepts a connection.
func (a *luaAdapter) httpAvailable() bool {
	u, err := url.Parse(a.man.url)
	if err != nil {
		return false
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(u.Hostname(), port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (a *luaAdapter) httpGet(ctx context.Context, since string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.httpURL(since), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, httpMaxBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", a.httpURL(since), resp.Status)
	}
	return body, nil
}

func (a *luaAdapter) httpScanStream(ctx context.Context, prev string, emit EmitFunc) error {
	since := strings.TrimSpace(prev)
	if since == "" {
		since = "0"
	}
	if since != "0" {
		delta, err := a.httpGet(ctx, since)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(delta)) == 0 {
			return nil // nothing changed; the cursor stays
		}
	}
	body, err := a.httpGet(ctx, "0")
	if err != nil {
		return err
	}
	L, mod, err := a.newPlugin(ctx)
	if err != nil {
		return err
	}
	defer L.Close()
	docs, next, err := a.callDocs(L, mod, body, since, true)
	if err != nil {
		return err
	}
	be := newBatchEmitter(emit, func() string { return next }, a.batchSessions)
	for _, d := range docs {
		if err := be.add(d.sess, d.msgs); err != nil {
			return err
		}
	}
	return be.flush()
}

func (a *luaAdapter) httpFetch(ctx context.Context, sourceID string) ([]Message, error) {
	body, err := a.httpGet(ctx, "0")
	if err != nil {
		return nil, err
	}
	L, mod, err := a.newPlugin(ctx)
	if err != nil {
		return nil, err
	}
	defer L.Close()
	docs, _, err := a.callDocs(L, mod, body, "0", false)
	if err != nil {
		return nil, err
	}
	for _, d := range docs {
		if d.sess.SourceID == sourceID {
			return d.msgs, nil
		}
	}
	return nil, fmt.Errorf("%s session %s not found", a.man.id, sourceID)
}

type luaDoc struct {
	sess Session
	msgs []Message
}

// callDocs invokes the plugin's docs(body, st) -> {session...}, where each
// session table carries its messages under `messages`. st.since holds the
// cursor of the last pass ("0" for all); the plugin returns the documents
// that changed after it and sets st.since to the next cursor.
func (a *luaAdapter) callDocs(L *lua.LState, mod *lua.LTable, body []byte, since string, truncate bool) ([]luaDoc, string, error) {
	fn, ok := mod.RawGetString("docs").(*lua.LFunction)
	if !ok {
		return nil, "", fmt.Errorf("plugin %s: no docs() function", a.man.id)
	}
	ctx, cancel := context.WithTimeout(ctx2(L), luaFileTimeout)
	defer cancel()
	parent := ctx2(L)
	L.SetContext(ctx)
	defer L.SetContext(parent)

	st := L.NewTable()
	st.RawSetString("since", lua.LString(since))
	if err := L.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: true}, lua.LString(body), st); err != nil {
		return nil, "", err
	}
	rv := L.Get(-1)
	L.Pop(1)
	next := lvStr(st.RawGetString("since"))
	t, ok := rv.(*lua.LTable)
	if !ok {
		return nil, next, nil
	}
	var docs []luaDoc
	for i := 1; i <= t.Len(); i++ {
		dt, ok := t.RawGetInt(i).(*lua.LTable)
		if !ok {
			continue
		}
		sess, msgs := a.sessionFromTable(dt, dt.RawGetString("messages"), truncate)
		if sess.SourceID == "" || len(msgs) == 0 {
			continue
		}
		docs = append(docs, luaDoc{sess, msgs})
	}
	return docs, next, nil
}
