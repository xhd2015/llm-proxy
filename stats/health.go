package stats

import (
	"sort"
	"time"
)

// Health budget defaults. A round is comfortable when the first token arrives
// within half a minute and the answer then flows at a readable pace.
const (
	// DefaultWaitBudgetMs is the first-token deadline, in milliseconds.
	DefaultWaitBudgetMs int64 = 30_000
	// DefaultMinRate is the floor for the emit window, in tokens per second.
	// A round that produced no window at all (a single token, or a buffered
	// body) is judged on latency alone: there is no rate to be slow at.
	DefaultMinRate float64 = 20
	// DefaultMinCoverage is the share of rounds that must have been measured
	// before a health percentage is reported at all, in percent.
	DefaultMinCoverage float64 = 80
	// RecentHealthWindow is the trailing span the "now" figure covers. It is
	// short enough to move when a provider degrades mid-afternoon and long
	// enough that one slow round cannot drop it to zero.
	RecentHealthWindow = 15 * time.Minute
)

// Budget is the set of thresholds a round is judged against.
//
// A zero field takes its default, so a config that states only one threshold
// does not silently zero the others.
type Budget struct {
	WaitMs      int64
	MinRate     float64
	MinCoverage float64
}

// WithDefaults fills unset fields, so callers can pass a partially stated
// budget from a config file.
func (b Budget) WithDefaults() Budget {
	if b.WaitMs <= 0 {
		b.WaitMs = DefaultWaitBudgetMs
	}
	if b.MinRate <= 0 {
		b.MinRate = DefaultMinRate
	}
	if b.MinCoverage <= 0 {
		b.MinCoverage = DefaultMinCoverage
	}
	return b
}

// Health measures how much of a window's traffic met a fixed budget.
//
// The board's other numbers describe throughput: how fast tokens arrive once
// they start. They cannot say whether an answer arrived in time, and averaging
// cannot either — a provider that answered in 3s all morning and 58s all
// afternoon reports one comfortable p50 while being unusable. Health is the
// missing question: of the rounds we could actually measure, how many were
// fast enough?
//
// Three properties keep the number honest:
//
//   - The denominator is Judged, not Rounds. A round whose first token was
//     never observed is not evidence of health or of sickness; folding it in
//     would let an unmeasurable provider score 0.
//   - Coverage is reported beside the figure, so a 100% drawn from two rounds
//     out of nine hundred cannot be mistaken for a verdict.
//   - A figure below the coverage floor is withheld rather than guessed. An
//     absent Percent is not 0%: it means "not enough measured traffic to
//     judge", and the board must render it as a dash.
//
// A failed request contributes nothing, because a failed round is never
// recorded at all (see the package doc in event.go). Health therefore
// describes answered requests only, which is why the board reports Coverage
// beside it rather than presenting health as a liveness check.
type Health struct {
	// Rounds is every round in the row, judged or not.
	Rounds int `json:"rounds"`
	// Judged counts the rounds with an observed first token. Only these can
	// pass or fail.
	Judged int `json:"judged"`
	// Passed counts the judged rounds that met both budgets.
	Passed int `json:"passed"`
	// Percent is Passed÷Judged×100, present only when Coverage reaches
	// MinCoverage. Its absence means "not judged", which is not the same as a
	// zero pass rate and must not render as one.
	Percent *float64 `json:"percent,omitempty"`
	// Coverage is Judged÷Rounds×100. A row with rounds but no judged rounds
	// has 0 coverage, and says so instead of showing a healthy dash.
	Coverage float64 `json:"coverage"`
	// FloorMs is the smallest measured first-token wait. It separates the two
	// ways a provider can be slow: a floor that rises with load is a queue,
	// while a floor that stays put is a fixed stage that got slower.
	FloorMs int64 `json:"floorMs,omitempty"`
	// WaitBudgetMs and MinRate echo the thresholds used, so a board read at a
	// different time can still be interpreted.
	WaitBudgetMs int64   `json:"waitBudgetMs"`
	MinRate      float64 `json:"minRate"`
	// RecentPercent is the same ratio over the trailing RecentHealthWindow,
	// present on the same terms as Percent. It is what catches a provider that
	// degraded while the window-wide figure still looks acceptable.
	RecentPercent *float64 `json:"recentPercent,omitempty"`
	// RecentJudged counts the judged rounds inside that trailing window; it is
	// 0 when the window holds nothing measurable, which the renderer needs in
	// order to say "no recent traffic" instead of "0%".
	RecentJudged int `json:"recentJudged"`
}

// healthAcc accumulates one row's health while events stream past.
type healthAcc struct {
	rounds int
	judged int
	passed int
	floor  int64
	// recent counts only the trailing window, so a mid-day change is visible
	// without re-reading the file.
	recentRounds int
	recentJudged int
	recentPassed int
}

// add judges one event and folds it in. at is the round's start;
// recentCutoff decides whether it also belongs to the trailing window.
func (h *healthAcc) add(event Event, at time.Time, budget Budget, recentCutoff time.Time) {
	if h == nil {
		return
	}
	h.rounds++
	recent := !at.Before(recentCutoff)
	if recent {
		h.recentRounds++
	}
	wait := event.Token.FirstTokenMs
	// No observed first token: the round is not evidence either way. This is
	// the codex case — the sniffer recorded a count but no window — and it
	// must lower coverage, never health.
	if wait <= 0 {
		return
	}
	h.judged++
	if recent {
		h.recentJudged++
	}
	if h.floor == 0 || wait < h.floor {
		h.floor = wait
	}
	if wait <= budget.WaitMs && emitsFastEnough(event, budget.MinRate) {
		h.passed++
		if recent {
			h.recentPassed++
		}
	}
}

// emitsFastEnough reports whether a round's emit window met the rate floor.
//
// A round with no window is not slow: either the whole answer arrived as one
// event or the body was buffered, and in both cases the rate is undefined
// rather than low. Judging those as failures would blame a provider for a
// measurement the sniffer could not take.
func emitsFastEnough(event Event, minRate float64) bool {
	if event.Token.DurationMs <= 0 {
		return true
	}
	return event.Rate() >= minRate
}

// result renders the accumulator as the board's payload.
func (h *healthAcc) result(budget Budget) Health {
	out := Health{
		Rounds:       h.rounds,
		Judged:       h.judged,
		Passed:       h.passed,
		FloorMs:      h.floor,
		WaitBudgetMs: budget.WaitMs,
		MinRate:      budget.MinRate,
	}
	if h.rounds > 0 {
		out.Coverage = percent(h.judged, h.rounds)
	}
	// Withhold the figure rather than publish one drawn from a handful of
	// rounds. The raw counts above still let a reader see what was measured.
	if out.Coverage >= budget.MinCoverage && h.judged > 0 {
		value := percent(h.passed, h.judged)
		out.Percent = &value
	}
	// The recent figure is guarded by its own coverage, not the window's: a
	// quiet fifteen minutes with two measurable rounds must not report 100%.
	if h.recentRounds > 0 && h.recentJudged > 0 &&
		percent(h.recentJudged, h.recentRounds) >= budget.MinCoverage {
		value := percent(h.recentPassed, h.recentJudged)
		out.RecentPercent = &value
		out.RecentJudged = h.recentJudged
	}
	return out
}

// percent is a share in percent, guarding the zero denominator.
func percent(part, whole int) float64 {
	if whole <= 0 {
		return 0
	}
	return float64(part) * 100 / float64(whole)
}

// HealthSeries is one provider's health drawn bucket by bucket, aligned with
// Board.Series. Two parallel arrays rather than a percentage per slot: a slot
// with no judged round has no percentage, and a sentinel number there would be
// drawn as a real reading.
type HealthSeries struct {
	Provider string `json:"provider"`
	// Judged and Passed are the same length as Board.Series.
	Judged []int `json:"judged"`
	Passed []int `json:"passed"`
}

// ProviderHealth is one provider's line in the board's health strip.
//
// It carries the provider name beside the Health figures because the strip is
// ordered by traffic, not grouped by model: a reader comparing providers needs
// to know which is which without looking up a group.
type ProviderHealth struct {
	Provider string `json:"provider"`
	Health
	// Models is how many distinct models this provider had in the window. One
	// slow model out of eight is a different story from a provider-wide stall,
	// and the share of models that are unhealthy is what separates them.
	Models int `json:"models"`
}

// providerHealthRows renders the strip, busiest provider first.
//
// Ordering by rounds rather than by health is deliberate: a provider serving
// one slow request is 0% healthy and must not lead the list. Traffic is what
// makes a row worth reading, and the percentage says how it went.
func (a *accumulator) providerHealthRows() []ProviderHealth {
	// Model counts come from the row keys, not from the provider bucket: a
	// provider bucket's own provider set always holds exactly one name, so it
	// could only ever report 1.
	models := map[string]int{}
	for _, key := range a.rowKeys {
		if key.model != "" {
			models[key.provider]++
		}
	}
	out := make([]ProviderHealth, 0, len(a.providerKeys))
	for _, name := range a.providerKeys {
		row := a.providerHealth[name]
		if row == nil {
			continue
		}
		out = append(out, ProviderHealth{
			Provider: name,
			Health:   row.health.result(a.budget),
			Models:   models[name],
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Rounds != out[j].Rounds {
			return out[i].Rounds > out[j].Rounds
		}
		return out[i].Provider < out[j].Provider
	})
	return out
}

// providerHealthSeries renders one health series per provider, aligned with the
// board's timeline.
//
// Two arrays per provider rather than percentages, because an empty slot has no
// pass rate at all and a zero there would draw a cliff that never happened. The
// arrays are always the series' length so the renderer can index them by slot.
func (a *accumulator) providerHealthSeries() []HealthSeries {
	if a.series == nil || len(a.providerSeries) == 0 {
		return nil
	}
	out := make([]HealthSeries, 0, len(a.providerSeries))
	for _, name := range a.providerKeys {
		slots := a.providerSeries[name]
		if slots == nil {
			// A provider with no in-window round here can only come from the
			// filtered option list; it has nothing to draw.
			continue
		}
		series := HealthSeries{
			Provider: name,
			Judged:   make([]int, len(slots)),
			Passed:   make([]int, len(slots)),
		}
		for index, slot := range slots {
			if slot == nil {
				continue
			}
			series.Judged[index] = slot.health.judged
			series.Passed[index] = slot.health.passed
		}
		out = append(out, series)
	}
	// The busiest provider draws last so it is not hidden under a thin line.
	sort.SliceStable(out, func(i, j int) bool {
		left := a.providerHealth[out[i].Provider]
		right := a.providerHealth[out[j].Provider]
		if left == nil || right == nil {
			return out[i].Provider < out[j].Provider
		}
		return left.rounds < right.rounds
	})
	return out
}
