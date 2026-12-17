package stats

import (
	"testing"
	"time"
)

// healthEvent builds one event with an explicit first-token wait and window.
func healthEvent(provider, model string, count int, firstAt string, waitMs, durationMs int64) Event {
	event := event(provider, model, "", "dsh", count, firstAt, durationMs)
	event.Token.FirstTokenMs = waitMs
	return event
}

// healthNow is a fixed clock so "recent" is deterministic.
func healthNow(t *testing.T) time.Time {
	t.Helper()
	now, err := time.Parse(TimeLayout, "2026-12-17T19:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	return now
}

func TestHealthJudgesAgainstTheWaitBudget(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-17", []Event{
		// Four fast rounds, one exactly on the budget, one over it.
		healthEvent("commandcode", "m", 100, "2026-12-17T18:00:00+08:00", 1000, 1000),
		healthEvent("commandcode", "m", 100, "2026-12-17T18:01:00+08:00", 2000, 1000),
		healthEvent("commandcode", "m", 100, "2026-12-17T18:02:00+08:00", 3000, 1000),
		healthEvent("commandcode", "m", 100, "2026-12-17T18:03:00+08:00", 4000, 1000),
		healthEvent("commandcode", "m", 100, "2026-12-17T18:04:00+08:00", 30000, 1000),
		healthEvent("commandcode", "m", 100, "2026-12-17T18:05:00+08:00", 30001, 1000),
	})

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}

	health := board.Health
	if health.Rounds != 6 || health.Judged != 6 {
		t.Fatalf("rounds/judged = %d/%d, want 6/6", health.Rounds, health.Judged)
	}
	// A round exactly on the budget passes: "within 30s" includes 30s.
	if health.Passed != 5 {
		t.Fatalf("passed = %d, want 5 (the 30000ms round passes, 30001 does not)", health.Passed)
	}
	if health.Percent == nil {
		t.Fatal("percent = nil, want a figure: every round was measurable")
	}
	if got := *health.Percent; got < 83.3 || got > 83.4 {
		t.Fatalf("percent = %v, want 5/6 = 83.3", got)
	}
	if health.FloorMs != 1000 {
		t.Fatalf("floorMs = %d, want 1000", health.FloorMs)
	}
	if health.Coverage != 100 {
		t.Fatalf("coverage = %v, want 100", health.Coverage)
	}
}

func TestHealthJudgesTheEmitRate(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-17", []Event{
		// 100 tokens in 1000ms is 100 tok/s: fast enough.
		healthEvent("commandcode", "m", 100, "2026-12-17T18:00:00+08:00", 1000, 1000),
		// 10 tokens in 1000ms is 10 tok/s: under the 20 floor, so it fails even
		// though it started promptly.
		healthEvent("commandcode", "m", 10, "2026-12-17T18:01:00+08:00", 1000, 1000),
		// No window at all: the rate is undefined, not zero, so latency alone
		// decides and this round passes.
		healthEvent("commandcode", "m", 1, "2026-12-17T18:02:00+08:00", 1000, 0),
	})

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if board.Health.Passed != 2 {
		t.Fatalf("passed = %d, want 2: a slow emit fails, an undefined rate does not", board.Health.Passed)
	}
}

func TestHealthWithholdsTheFigureBelowCoverage(t *testing.T) {
	dir := t.TempDir()
	events := []Event{}
	// Nine of ten rounds have no measured first token, which is the codex shape:
	// a count was recorded but the sniffer saw no window.
	for i := 0; i < 9; i++ {
		event := healthEvent("codex", "gpt-6.2-sol", 1, "2026-12-17T18:00:00+08:00", 0, 0)
		event.Token.CountSource = CountFromEvents
		events = append(events, event)
	}
	events = append(events, healthEvent("codex", "gpt-6.2-sol", 100, "2026-12-17T18:00:00+08:00", 1000, 1000))
	writeDay(t, dir, "2026-12-17", events)

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	health := board.Health
	if health.Rounds != 10 || health.Judged != 1 {
		t.Fatalf("rounds/judged = %d/%d, want 10/1", health.Rounds, health.Judged)
	}
	// 10% coverage is under the 80% floor: the one measured round passed, but
	// publishing 100% would claim a verdict from a tenth of the traffic.
	if health.Percent != nil {
		t.Fatalf("percent = %v, want withheld at 10%% coverage", *health.Percent)
	}
	if health.Coverage != 10 {
		t.Fatalf("coverage = %v, want 10", health.Coverage)
	}
	// The raw counts survive: withholding the percentage must not hide what was
	// measured, or the reader cannot tell "unmeasurable" from "empty".
	if health.Passed != 1 {
		t.Fatalf("passed = %d, want 1", health.Passed)
	}
}

func TestHealthZeroCoverageIsNotZeroHealth(t *testing.T) {
	dir := t.TempDir()
	events := []Event{}
	for i := 0; i < 5; i++ {
		event := healthEvent("codex", "gpt-6.2-sol", 1, "2026-12-17T18:00:00+08:00", 0, 0)
		event.Token.CountSource = CountFromEvents
		events = append(events, event)
	}
	writeDay(t, dir, "2026-12-17", events)

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	// The provider served traffic, so it appears in the strip rather than
	// vanishing, and its figure is absent rather than 0%.
	if len(board.ProviderHealth) != 1 {
		t.Fatalf("provider rows = %d, want 1", len(board.ProviderHealth))
	}
	row := board.ProviderHealth[0]
	if row.Provider != "codex" {
		t.Fatalf("provider = %q, want codex", row.Provider)
	}
	if row.Rounds != 5 || row.Judged != 0 {
		t.Fatalf("rounds/judged = %d/%d, want 5/0", row.Rounds, row.Judged)
	}
	if row.Percent != nil {
		t.Fatalf("percent = %v, want nil: nothing was measurable", *row.Percent)
	}
	if row.Coverage != 0 {
		t.Fatalf("coverage = %v, want 0", row.Coverage)
	}
	if row.Models != 1 {
		t.Fatalf("models = %d, want 1", row.Models)
	}
}

func TestHealthOrdersProvidersByTraffic(t *testing.T) {
	dir := t.TempDir()
	events := []Event{}
	// The names deliberately run against the traffic order: "aaa" carries one
	// round and "zzz" carries three. Ordering by name or by health would put
	// them the wrong way round, so only traffic can produce zzz first.
	for i := 0; i < 3; i++ {
		events = append(events, healthEvent("zzz", "m", 100, "2026-12-17T18:00:00+08:00", 1000, 1000))
	}
	events = append(events, healthEvent("aaa", "m", 100, "2026-12-17T18:00:00+08:00", 29000, 1000))
	writeDay(t, dir, "2026-12-17", events)

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(board.ProviderHealth) != 2 {
		t.Fatalf("provider rows = %d, want 2", len(board.ProviderHealth))
	}
	if board.ProviderHealth[0].Provider != "zzz" {
		t.Fatalf("first provider = %q, want zzz (most rounds, and alphabetically last)",
			board.ProviderHealth[0].Provider)
	}
}

func TestHealthRecentWindowCatchesADegradation(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-17", []Event{
		// Morning: ten fast rounds, outside the trailing 15 minutes of 19:00.
		healthEvent("commandcode", "m", 100, "2026-12-17T10:00:00+08:00", 1000, 1000),
		healthEvent("commandcode", "m", 100, "2026-12-17T10:01:00+08:00", 1000, 1000),
		healthEvent("commandcode", "m", 100, "2026-12-17T10:02:00+08:00", 1000, 1000),
		healthEvent("commandcode", "m", 100, "2026-12-17T10:03:00+08:00", 1000, 1000),
		// Afternoon: one slow round inside the trailing window.
		healthEvent("commandcode", "m", 100, "2026-12-17T18:55:00+08:00", 59000, 1000),
	})

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	health := board.Health
	if health.Percent == nil || *health.Percent != 80 {
		t.Fatalf("percent = %v, want 80 (4 of 5)", health.Percent)
	}
	// The recent figure is 0%: the only round in the last quarter hour was slow.
	// That disagreement is the whole reason the field exists.
	if health.RecentPercent == nil {
		t.Fatal("recentPercent = nil, want a figure")
	}
	if got := *health.RecentPercent; got != 0 {
		t.Fatalf("recentPercent = %v, want 0", got)
	}
	if health.RecentJudged != 1 {
		t.Fatalf("recentJudged = %d, want 1", health.RecentJudged)
	}
}

func TestHealthRecentWithheldOnThinCoverage(t *testing.T) {
	dir := t.TempDir()
	events := []Event{}
	// Fifteen trailing-window rounds, only one measurable. Reporting "0% now"
	// from a single measured round out of fifteen would be a guess dressed as a
	// reading.
	for i := 0; i < 14; i++ {
		event := healthEvent("codex", "m", 1, "2026-12-17T18:55:00+08:00", 0, 0)
		event.Token.CountSource = CountFromEvents
		events = append(events, event)
	}
	events = append(events, healthEvent("codex", "m", 100, "2026-12-17T18:55:00+08:00", 1000, 1000))
	writeDay(t, dir, "2026-12-17", events)

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if board.Health.RecentPercent != nil {
		t.Fatalf("recentPercent = %v, want withheld: 1 of 15 recent rounds was measured", *board.Health.RecentPercent)
	}
}

func TestHealthSeriesAlignsWithTheTimeline(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-17", []Event{
		healthEvent("commandcode", "m", 100, "2026-12-17T16:00:00+08:00", 1000, 1000),
		healthEvent("opencode", "n", 100, "2026-12-17T17:00:00+08:00", 59000, 1000),
	})

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(board.HealthSeries) != 2 {
		t.Fatalf("health series = %d, want 2 providers", len(board.HealthSeries))
	}
	for _, series := range board.HealthSeries {
		// The renderer indexes by slot, so a short array would silently drop the
		// tail of the window rather than fail.
		if len(series.Judged) != len(board.Series) {
			t.Fatalf("%s: judged length %d, want %d (the series length)",
				series.Provider, len(series.Judged), len(board.Series))
		}
		if len(series.Passed) != len(board.Series) {
			t.Fatalf("%s: passed length %d, want %d", series.Provider, len(series.Passed), len(board.Series))
		}
	}
}

func TestHealthBudgetDefaultsFillMissingFields(t *testing.T) {
	// A config that states only the wait budget must not zero the other two,
	// which would silently make every round healthy regardless of its rate.
	budget := Budget{WaitMs: 5000}.WithDefaults()
	if budget.WaitMs != 5000 {
		t.Fatalf("waitMs = %d, want the stated 5000", budget.WaitMs)
	}
	if budget.MinRate != DefaultMinRate {
		t.Fatalf("minRate = %v, want the default %v", budget.MinRate, DefaultMinRate)
	}
	if budget.MinCoverage != DefaultMinCoverage {
		t.Fatalf("minCoverage = %v, want the default %v", budget.MinCoverage, DefaultMinCoverage)
	}
}

func TestHealthBudgetIsApplied(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-17", []Event{
		healthEvent("commandcode", "m", 100, "2026-12-17T18:00:00+08:00", 4000, 1000),
	})

	// With the default 30s budget this round passes.
	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if board.Health.Passed != 1 {
		t.Fatalf("default budget: passed = %d, want 1", board.Health.Passed)
	}
	if board.HealthBudgetMs != DefaultWaitBudgetMs {
		t.Fatalf("echoed budget = %d, want %d", board.HealthBudgetMs, DefaultWaitBudgetMs)
	}

	// A 3s budget reclassifies the same round, and the board says which budget
	// it used so the two reads cannot be confused.
	board, err = Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
		Budget: Budget{WaitMs: 3000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if board.Health.Passed != 0 {
		t.Fatalf("3s budget: passed = %d, want 0", board.Health.Passed)
	}
	if board.HealthBudgetMs != 3000 {
		t.Fatalf("echoed budget = %d, want 3000", board.HealthBudgetMs)
	}
}

func TestHealthModelRowCarriesItsOwnVerdict(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-17", []Event{
		healthEvent("commandcode", "fast", 100, "2026-12-17T18:00:00+08:00", 1000, 1000),
		healthEvent("commandcode", "slow", 100, "2026-12-17T18:01:00+08:00", 59000, 1000),
	})

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Groups) != 1 || len(board.Groups[0].Rows) != 2 {
		t.Fatalf("groups = %+v, want one provider with two models", board.Groups)
	}
	byModel := map[string]Health{}
	for _, row := range board.Groups[0].Rows {
		byModel[row.Model] = row.Health
	}
	if got := byModel["fast"]; got.Passed != 1 || got.Percent == nil || *got.Percent != 100 {
		t.Fatalf("fast row health = %+v, want 100%%", got)
	}
	if got := byModel["slow"]; got.Passed != 0 || got.Percent == nil || *got.Percent != 0 {
		t.Fatalf("slow row health = %+v, want 0%%", got)
	}
	// The provider aggregates both, so its figure sits between them.
	if board.ProviderHealth[0].Passed != 1 {
		t.Fatalf("provider passed = %d, want 1", board.ProviderHealth[0].Passed)
	}
}

func TestHealthSurvivesARunnerFilter(t *testing.T) {
	dir := t.TempDir()
	slow := healthEvent("commandcode", "m", 100, "2026-12-17T18:00:00+08:00", 59000, 1000)
	slow.AgentRunner = "dsh"
	fast := healthEvent("commandcode", "m", 100, "2026-12-17T18:01:00+08:00", 1000, 1000)
	fast.AgentRunner = "grok"
	writeDay(t, dir, "2026-12-17", []Event{slow, fast})

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Runner: "dsh",
		Now: func() time.Time { return healthNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	// The filtered board judges only the filtered rounds; a 50% figure would
	// mean the filter leaked into the health accumulator.
	if board.Health.Rounds != 1 {
		t.Fatalf("rounds = %d, want 1", board.Health.Rounds)
	}
	if board.Health.Passed != 0 {
		t.Fatalf("passed = %d, want 0: the dsh round was slow", board.Health.Passed)
	}
}
