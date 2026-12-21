package index

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// piMsgUsage is an assistant turn carrying the usage block pi records on every
// real API response — the numbers `/usage` sums up inside the agent.
func piMsgUsage(text, ts, model string, in, out, cacheR, cacheW int64, cost float64) string {
	return fmt.Sprintf(
		`{"type":"message","timestamp":%q,"message":{"role":"assistant","model":%q,"content":%q,`+
			`"usage":{"input":%d,"output":%d,"cacheRead":%d,"cacheWrite":%d,`+
			`"cost":{"total":%g}}}}`,
		ts, model, text, in, out, cacheR, cacheW, cost)
}

// A source that reports nothing falls back to chars/charsPerToken.
func TestUsageEstimateFallback(t *testing.T) {
	s := withEstimate(Session{Chars: 3000})
	if !s.Estimated {
		t.Error("want Estimated=true when no usage was reported")
	}
	if want := int64(3000 / charsPerToken); s.TokensIn != want {
		t.Errorf("tokens = %d, want %d", s.TokensIn, want)
	}

	// Nothing to go on at all: stay at zero rather than invent a number.
	if e := withEstimate(Session{}); e.Estimated || e.TokensIn != 0 {
		t.Errorf("empty session should not be estimated, got %+v", e)
	}
}

// Usage must survive a round trip through the index and come back out of
// Stats/ModelStats aggregated.
func TestUsagePersistedAndAggregated(t *testing.T) {
	ix := newTestIndex(t)
	err := ix.IngestBatch(context.Background(), "pi",
		[]Session{
			{Source: "pi", SourceID: "a", Project: "/work/web", Title: "one",
				MsgCount: 1, Model: "opus", TokensIn: 100, TokensOut: 10,
				CacheRead: 900, CacheWrite: 5, CostUSD: 1.25},
			{Source: "pi", SourceID: "b", Project: "/work/web", Title: "two",
				MsgCount: 1, Model: "opus", TokensIn: 50, TokensOut: 5,
				CacheRead: 100, CacheWrite: 0, CostUSD: 0.75},
		},
		[]Message{
			{SourceID: "a", Idx: 0, Role: "user", Text: "hello one"},
			{SourceID: "b", Idx: 0, Role: "user", Text: "hello two"},
		})
	if err != nil {
		t.Fatal(err)
	}

	rows, err := ix.Stats(SearchOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("want 1 stat row, got %d", len(rows))
	}
	// 100+10+900+5 + 50+5+100+0
	if rows[0].Tokens != 1170 {
		t.Errorf("tokens = %d, want 1170", rows[0].Tokens)
	}
	if rows[0].CostUSD < 1.99 || rows[0].CostUSD > 2.01 {
		t.Errorf("cost = %v, want ~2.00", rows[0].CostUSD)
	}
	if rows[0].Estimated {
		t.Error("real usage must not be reported as estimated")
	}

	models, err := ix.ModelStats(SearchOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 {
		t.Fatalf("want 1 model row, got %d", len(models))
	}
	if models[0].Model != "opus" || models[0].Sessions != 2 {
		t.Errorf("model row = %+v", models[0])
	}
	if models[0].CacheRead != 1000 {
		t.Errorf("cache read = %d, want 1000", models[0].CacheRead)
	}
}

// Usage from a source that records no model must still be accounted for,
// under "(unknown)" — silently dropping it hid every codex session.
func TestModelStatsKeepsUnknown(t *testing.T) {
	ix := newTestIndex(t)
	if err := ix.IngestBatch(context.Background(), "claude",
		[]Session{{Source: "claude", SourceID: "x", Title: "no model",
			MsgCount: 1, Chars: 300}},
		[]Message{{SourceID: "x", Idx: 0, Role: "user", Text: strings.Repeat("a", 300)}},
	); err != nil {
		t.Fatal(err)
	}
	models, err := ix.ModelStats(SearchOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 {
		t.Fatalf("want 1 model row, got %+v", models)
	}
	if models[0].Model != "(unknown)" {
		t.Errorf("model = %q, want (unknown)", models[0].Model)
	}
	if want := int64(300 / charsPerToken); models[0].Tokens != want {
		t.Errorf("tokens = %d, want %d (estimate must survive)", models[0].Tokens, want)
	}
	if !models[0].Estimated {
		t.Error("want Estimated=true")
	}
}
