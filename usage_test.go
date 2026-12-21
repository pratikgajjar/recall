package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

// Real usage must be summed across turns and win over any estimate.
func TestPiUsageSummed(t *testing.T) {
	root := t.TempDir()
	path := piPath(root, "sess-usage-1")
	writeLines(t, path,
		piSession("sess-usage-1", "/work/web", "2026-05-03T08:00:00Z"),
		`{"type":"model_change","modelId":"claude-opus-4-8"}`,
		piMsg("user", "add a cache", "2026-05-03T08:00:02Z"),
		piMsgUsage("Done.", "2026-05-03T08:00:06Z", "claude-opus-4-8", 10, 100, 1000, 50, 0.25),
		piMsgUsage("Also this.", "2026-05-03T08:00:09Z", "claude-opus-4-8", 5, 40, 2000, 10, 0.10),
	)
	sessions, _, _, err := (&PiAdapter{Root: root}).Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("want 1 session, got %d", len(sessions))
	}
	s := sessions[0]
	if s.Model != "claude-opus-4-8" {
		t.Errorf("model = %q, want claude-opus-4-8", s.Model)
	}
	if s.TokensIn != 15 || s.TokensOut != 140 {
		t.Errorf("tokens in/out = %d/%d, want 15/140", s.TokensIn, s.TokensOut)
	}
	if s.CacheRead != 3000 || s.CacheWrite != 60 {
		t.Errorf("cache read/write = %d/%d, want 3000/60", s.CacheRead, s.CacheWrite)
	}
	if s.CostUSD < 0.34 || s.CostUSD > 0.36 {
		t.Errorf("cost = %v, want ~0.35", s.CostUSD)
	}

	// Real numbers present ⇒ ingest must not overwrite them with an estimate.
	ix := newTestIndex(t)
	if err := ix.IngestBatch(context.Background(), "pi", sessions, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := ix.Stats(SearchOpts{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("stats = %+v, %v", rows, err)
	}
	if rows[0].Estimated {
		t.Error("session with real usage must not be flagged estimated")
	}
	if rows[0].Tokens != 15+140+3000+60 { // in, out, cache read and write
		t.Errorf("estimate clobbered real tokens: %d", rows[0].Tokens)
	}
}

// Codex reports a *running* session total, so the last event wins; summing
// them would multiply-count every earlier turn.
func TestCodexTokenCountIsRunningTotal(t *testing.T) {
	root := t.TempDir()
	path := codexPath(root, "sess-codex-usage")
	tokenCount := func(in, cached, out, total int64) string {
		return fmt.Sprintf(
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":`+
				`{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}}`,
			in, cached, out, total)
	}
	writeLines(t, path,
		codexMeta("sess-codex-usage", "/work/api", "2026-05-03T09:00:00Z"),
		`{"type":"turn_context","payload":{"model":"gpt-5.6-sol"}}`,
		codexMsg("user", "ship it", "2026-05-03T09:00:01Z"),
		tokenCount(500, 100, 50, 550),
		codexMsg("assistant", "shipped", "2026-05-03T09:00:05Z"),
		tokenCount(1200, 400, 90, 1290),
	)
	sessions, _, _, err := (&CodexAdapter{Root: root}).Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("want 1 session, got %d", len(sessions))
	}
	s := sessions[0]
	if s.Model != "gpt-5.6-sol" {
		t.Errorf("model = %q", s.Model)
	}
	// Last event only: input minus the cached portion, which is billed apart.
	if s.TokensIn != 800 || s.CacheRead != 400 || s.TokensOut != 90 {
		t.Errorf("tokens in/cache/out = %d/%d/%d, want 800/400/90",
			s.TokensIn, s.CacheRead, s.TokensOut)
	}
}

func TestFmtTokens(t *testing.T) {
	cases := []struct {
		n    int64
		est  bool
		want string
	}{
		{0, false, "-"},
		{0, true, "-"},
		{512, false, "512"},
		{2500, false, "2k"},
		{1_500_000, false, "1.5M"},
		{2_000_000_000, false, "2.0B"},
		{1_500_000, true, "~1.5M"},
	}
	for _, c := range cases {
		if got := fmtTokens(c.n, c.est); got != c.want {
			t.Errorf("fmtTokens(%d, %v) = %q, want %q", c.n, c.est, got, c.want)
		}
	}
}

func TestFmtCost(t *testing.T) {
	for _, c := range []struct {
		usd  float64
		want string
	}{{0, "-"}, {0.35, "35¢"}, {12.5, "$12.50"}} {
		if got := fmtCost(c.usd); got != c.want {
			t.Errorf("fmtCost(%v) = %q, want %q", c.usd, got, c.want)
		}
	}
}

// turn_context.summary is a bare string while response_item.summary is an
// array; strict decoding dropped the whole line and with it the model name.
func TestCodexTurnContextSummaryIsString(t *testing.T) {
	root := t.TempDir()
	writeLines(t, codexPath(root, "sess-summary"),
		codexMeta("sess-summary", "/work/api", "2026-05-03T09:00:00Z"),
		`{"type":"turn_context","payload":{"model":"gpt-5.6-sol","effort":"high","summary":"auto"}}`,
		codexMsg("user", "ship it", "2026-05-03T09:00:01Z"),
	)
	sessions, _, _, err := (&CodexAdapter{Root: root}).Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("want 1 session, got %d", len(sessions))
	}
	if sessions[0].Model != "gpt-5.6-sol" {
		t.Errorf("model = %q, want gpt-5.6-sol", sessions[0].Model)
	}
}

// The array form must still decode into reasoning text.
func TestCodexReasoningSummaryStillArray(t *testing.T) {
	root := t.TempDir()
	writeLines(t, codexPath(root, "sess-reason"),
		codexMeta("sess-reason", "/work/api", "2026-05-03T09:00:00Z"),
		`{"type":"response_item","timestamp":"2026-05-03T09:00:02Z","payload":`+
			`{"type":"reasoning","summary":[{"type":"summary_text","text":"weighing options"}]}}`,
	)
	_, msgs, _, err := (&CodexAdapter{Root: root}).Scan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, "weighing options") {
		t.Fatalf("reasoning summary lost: %+v", msgs)
	}
}

// CSV export must carry raw numbers (no 8.2B / $ / ~) so a spreadsheet can do
// arithmetic, and must keep the estimated flag as data.
func TestExportStatsCSV(t *testing.T) {
	dir := t.TempDir() + "/out-"
	err := exportStatsCSV(dir,
		[]StatRow{{Source: "pi", Project: "/work/a", Sessions: 2, Messages: 9,
			Tokens: 8200000000, CacheRead: 7900000000, CostUSD: 6687.34}},
		[]ModelRow{{Model: "opus", Source: "pi", Sessions: 2,
			Tokens: 1234, CostUSD: 0.5, Estimated: true}},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ file, want string }{
		{"projects.csv", "pi,/work/a,2,9,8200000000,7900000000,6687.34,false"},
		{"models.csv", "opus,pi,2,1234,0,0.5,true"},
	} {
		b, err := os.ReadFile(dir + tc.file)
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s missing %q, got:\n%s", tc.file, tc.want, got)
		}
		// A comma-joined cursor model name must stay one field.
		if strings.Contains(got, "8.2B") || strings.Contains(got, "$") {
			t.Errorf("%s has formatted numbers: %s", tc.file, got)
		}
	}
}
