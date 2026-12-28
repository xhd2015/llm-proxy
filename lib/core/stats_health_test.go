package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xhd2015/llm-proxy/stats"
)

// statsHealthConfig builds a config whose only interesting part is the health
// budget, so a test can state one threshold without the rest of the file.
func statsHealthConfig(t *testing.T, dir string, health *configStatsHealth) proxyConfig {
	t.Helper()
	return proxyConfig{
		Listen: "127.0.0.1:0",
		Stats:  &configStats{Dir: dir, Health: health},
	}
}

func TestStatsBudgetDefaultsWhenAbsent(t *testing.T) {
	budget, err := statsBudgetFor(statsHealthConfig(t, "/tmp/x", nil))
	if err != nil {
		t.Fatal(err)
	}
	// An absent block must resolve to the defaults rather than to zeroes: a
	// zero wait budget would fail every round, and a zero coverage floor would
	// publish figures drawn from a single round.
	resolved := budget.WithDefaults()
	if resolved.WaitMs != stats.DefaultWaitBudgetMs {
		t.Fatalf("waitMs = %d, want %d", resolved.WaitMs, stats.DefaultWaitBudgetMs)
	}
	if resolved.MinRate != stats.DefaultMinRate {
		t.Fatalf("minRate = %v, want %v", resolved.MinRate, stats.DefaultMinRate)
	}
	if resolved.MinCoverage != stats.DefaultMinCoverage {
		t.Fatalf("minCoverage = %v, want %v", resolved.MinCoverage, stats.DefaultMinCoverage)
	}
}

func TestStatsBudgetCarriesStatedThresholds(t *testing.T) {
	budget, err := statsBudgetFor(statsHealthConfig(t, "/tmp/x", &configStatsHealth{
		WaitMs: 5000, MinRate: 40, MinCoverage: 50,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if budget.WaitMs != 5000 || budget.MinRate != 40 || budget.MinCoverage != 50 {
		t.Fatalf("budget = %+v, want the stated thresholds", budget)
	}
}

func TestStatsHealthValidationRejectsUnitMistakes(t *testing.T) {
	cases := []struct {
		name   string
		health *configStatsHealth
		want   string
	}{
		{
			// 30 as a wait budget is seconds written into a millisecond field.
			// Accepting it would classify every round as unhealthy.
			name:   "waitMs in seconds",
			health: &configStatsHealth{WaitMs: 30},
			want:   "waitMs",
		},
		{
			name:   "negative wait",
			health: &configStatsHealth{WaitMs: -1},
			want:   "waitMs",
		},
		{
			name:   "coverage above 100",
			health: &configStatsHealth{MinCoverage: 200},
			want:   "minCoverage",
		},
		{
			name:   "negative coverage",
			health: &configStatsHealth{MinCoverage: -5},
			want:   "minCoverage",
		},
		{
			name:   "negative rate",
			health: &configStatsHealth{MinRate: -1},
			want:   "minRate",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStatsHealth(&configStats{Health: tc.health})
			if err == nil {
				t.Fatalf("validateStatsHealth(%+v) = nil, want an error", tc.health)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to name %q", err.Error(), tc.want)
			}
		})
	}
}

func TestStatsHealthValidationAcceptsReasonableValues(t *testing.T) {
	for _, health := range []*configStatsHealth{
		nil,
		{},
		{WaitMs: 1000},
		{WaitMs: 30000, MinRate: 20, MinCoverage: 80},
		{MinCoverage: 100},
	} {
		if err := validateStatsHealth(&configStats{Health: health}); err != nil {
			t.Fatalf("validateStatsHealth(%+v) = %v, want nil", health, err)
		}
	}
}

// The board the page reads must carry the budget it was judged against,
// otherwise a percentage cannot be interpreted after the config changes.
func TestStatsBoardEchoesTheConfiguredBudget(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeStatsDay(t, dir, now.Format("2006-01-02"), []map[string]any{
		statsEventLine("commandcode", "m", 100, now.Add(-time.Hour).Format(stats.TimeLayout), 4000, 1000),
	})

	handler := &configHandler{config: statsHealthConfig(t, dir, &configStatsHealth{WaitMs: 3000})}
	board, err := handler.statsBoard("24h", "provider-model", "")
	if err != nil {
		t.Fatal(err)
	}
	if board.HealthBudgetMs != 3000 {
		t.Fatalf("healthBudgetMs = %d, want the configured 3000", board.HealthBudgetMs)
	}
	// A 4s round breaks a 3s budget, so the figure must reflect the config
	// rather than the package default that would have passed it.
	if board.Health.Passed != 0 {
		t.Fatalf("passed = %d, want 0 under a 3s budget", board.Health.Passed)
	}
	if board.Health.Percent == nil || *board.Health.Percent != 0 {
		t.Fatalf("percent = %v, want 0", board.Health.Percent)
	}
}

// A board whose jsonl predates the health fields must not crash the page: the
// counts come back zero and the strip hides itself.
func TestStatsBoardWithoutMeasuredRoundsHasNoPercent(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeStatsDay(t, dir, now.Format("2006-01-02"), []map[string]any{
		statsEventLine("codex", "gpt-6.2-sol", 1, now.Add(-time.Hour).Format(stats.TimeLayout), 0, 0),
	})

	handler := &configHandler{config: statsHealthConfig(t, dir, nil)}
	board, err := handler.statsBoard("24h", "provider-model", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(board.ProviderHealth) != 1 {
		t.Fatalf("provider rows = %d, want 1", len(board.ProviderHealth))
	}
	row := board.ProviderHealth[0]
	if row.Percent != nil {
		t.Fatalf("percent = %v, want nil for an unmeasurable provider", *row.Percent)
	}
	if row.Coverage != 0 {
		t.Fatalf("coverage = %v, want 0", row.Coverage)
	}
}

// writeStatsDay writes one day file of raw event objects, bypassing the
// recorder so a test can control every field.
func writeStatsDay(t *testing.T, dir, day string, events []map[string]any) {
	t.Helper()
	path := filepath.Join(dir, "stats-"+day+".jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(string(encoded) + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

// statsEventLine builds one jsonl line in the wire shape the recorder writes.
func statsEventLine(provider, model string, count int, firstAt string, waitMs, durationMs int64) map[string]any {
	first, err := time.Parse(stats.TimeLayout, firstAt)
	if err != nil {
		panic(err)
	}
	last := first.Add(time.Duration(durationMs) * time.Millisecond)
	token := map[string]any{
		"count":       count,
		"countSource": string(stats.CountFromUsage),
		"firstAt":     first.Format(stats.TimeLayout),
		"lastAt":      last.Format(stats.TimeLayout),
		"durationMs":  durationMs,
	}
	if waitMs > 0 {
		token["firstTokenMs"] = waitMs
	}
	return map[string]any{
		"provider": provider,
		"model":    model,
		"token":    token,
	}
}
