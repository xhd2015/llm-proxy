package stats

import (
	"bufio"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Window names a dashboard look-back period.
type Window string

const (
	Window1h  Window = "1h"
	Window24h Window = "24h"
	Window7d  Window = "7d"
	Window30d Window = "30d"
)

// windows maps each name to its duration.
var windows = map[Window]time.Duration{
	Window1h:  time.Hour,
	Window24h: 24 * time.Hour,
	Window7d:  7 * 24 * time.Hour,
	Window30d: 30 * 24 * time.Hour,
}

// ParseWindow validates a requested window, defaulting to 24h.
func ParseWindow(value string) (Window, error) {
	if strings.TrimSpace(value) == "" {
		return Window24h, nil
	}
	window := Window(strings.ToLower(strings.TrimSpace(value)))
	if _, ok := windows[window]; !ok {
		return Window24h, errors.New(`unknown window; use "1h", "24h", "7d", or "30d"`)
	}
	return window, nil
}

// GroupBy names the dashboard's primary grouping.
type GroupBy string

const (
	GroupByProviderModel GroupBy = "provider-model"
	GroupByProvider      GroupBy = "provider"
	GroupByAccount       GroupBy = "account"
	GroupByUser          GroupBy = "user"
)

// UnattributedUser names the user row that collects rounds whose request
// carried no identity.
//
// It is a key, not a placeholder: a round nobody signed is a real share of the
// traffic, and dropping it would make the by-user table disagree with the round
// total it is shown next to. The parentheses keep it from ever colliding with a
// real name, which the identity header cannot produce.
const UnattributedUser = "(unattributed)"

// ParseGroupBy validates a grouping, defaulting to provider+model.
func ParseGroupBy(value string) (GroupBy, error) {
	if strings.TrimSpace(value) == "" {
		return GroupByProviderModel, nil
	}
	group := GroupBy(strings.ToLower(strings.TrimSpace(value)))
	switch group {
	case GroupByProviderModel, GroupByProvider, GroupByAccount, GroupByUser:
		return group, nil
	}
	return GroupByProviderModel, errors.New(`unknown groupBy; use "provider-model", "provider", "account", or "user"`)
}

// recentLimit is how many recent rounds the board carries.
const recentLimit = 7

// histogramBuckets is the width of every histogram the board returns.
const histogramBuckets = 24

// rateCeiling is the top of the rate histogram. Rates above it clamp, which is
// acceptable: a round faster than 1023 tok/s is already at the top of the chart.
const rateCeiling = 1024

// Board is the dashboard payload: everything the Stats tab renders, already
// aggregated. Raw events never leave the server.
type Board struct {
	Window  string `json:"window"`
	GroupBy string `json:"groupBy"`
	Runner  string `json:"runner,omitempty"`
	Dir     string `json:"dir"`
	ReadAt  string `json:"readAt"`
	Files   int    `json:"files"`
	Lines   int    `json:"lines"`
	Skipped int    `json:"skipped"`

	Totals Totals `json:"totals"`
	// Health is the whole window judged against the budget, across every row.
	// It is the one figure that answers "was this window's traffic served on
	// time", which no rate or percentile in Totals can.
	Health Health `json:"health"`
	// ProviderHealth is one entry per provider seen in the window, ordered by
	// rounds. The grouped rows below answer "which model", but a provider is
	// the unit a reader compares — different upstream, different failure mode —
	// and a slow model inside a healthy provider is a different claim from a
	// provider whose every model is slow.
	ProviderHealth []ProviderHealth `json:"providerHealth"`
	// HealthSeries is ProviderHealth drawn bucket by bucket, aligned with
	// Series. It is present only for a provider+model board, the same condition
	// that produces the timeline.
	HealthSeries []HealthSeries `json:"healthSeries,omitempty"`
	// HealthBudgetMs, HealthMinRate, and HealthMinCoverage echo the thresholds
	// the figures above were judged against, so a stored board stays readable
	// after the defaults change.
	HealthBudgetMs    int64        `json:"healthBudgetMs"`
	HealthMinRate     float64      `json:"healthMinRate"`
	HealthMinCoverage float64      `json:"healthMinCoverage"`
	Groups            []Group      `json:"groups"`
	Accounts          []AccountRow `json:"accounts"`
	// Users is the By user table: one row per identity, plus UnattributedUser
	// for rounds nobody signed. Always present, in every grouping, because the
	// card answers "who used this window" regardless of how the rows above are
	// split. Ordered by tokens, except that UnattributedUser is always last:
	// an unattributed share is the majority on an unauthenticated deployment,
	// and putting it first would push the real users off the top of the card.
	Users []UserRow `json:"users"`
	// Attributed counts the rounds that carried an identity. It is not the sum
	// of Users, so it stays meaningful when Users is empty.
	Attributed int           `json:"attributed"`
	Runners    []RunnerRow   `json:"runners"`
	Recent     []RecentRound `json:"recent"`
	// Series is the window as a fixed number of equal time buckets, oldest
	// first, empty buckets included. It is what the dashboard's timeline draws.
	// Only a provider+model board carries one: the other groupings do not have
	// a single line to plot.
	Series        []Bucket `json:"series,omitempty"`
	BucketSeconds int      `json:"bucketSeconds,omitempty"`
	// RunnerOptions lists every runner present in the window, ignoring the
	// runner filter, so a filtered board can still offer the others.
	RunnerOptions []string `json:"runnerOptions"`

	Notes []string `json:"notes,omitempty"`
}

// Bucket is one slot of Board.Series.
//
// A bucket is not a Group: it describes the whole window's traffic inside one
// slice of time, so its rate can be compared with its neighbours'. An empty
// bucket is present with zero totals rather than absent, because a gap in the
// data and a gap in the timeline are different claims: nothing was recorded
// between 01:10 and 03:00, which is not the same as a slow two hours. A
// renderer draws the break from the zeros.
type Bucket struct {
	// At is the bucket's start instant, in TimeLayout.
	At     string `json:"at"`
	Rounds int    `json:"rounds"`
	Tokens int    `json:"tokens"`
	// Partial marks a bucket that does not cover its full width, because the
	// window begins or ends inside it. Its totals are real but incomplete, so a
	// dip at the edge of a chart is the window cutting the bucket, not a drop in
	// traffic. Nothing is dropped to keep the bucket count round: a fixed count
	// would silently discard the rounds in those two partial buckets.
	Partial bool `json:"partial,omitempty"`
	// DurationMs is the summed token windows of the streaming rounds; a
	// buffered round contributes tokens but no duration, exactly as it does in
	// a group's rate.
	DurationMs int64   `json:"durationMs"`
	Weighted   float64 `json:"weighted"`
	P50Rate    float64 `json:"p50Rate"`
	// FirstTokenP50/P95 are the measured waits in this bucket, in ms; 0 means
	// no round in the bucket measured one.
	FirstTokenP50 float64 `json:"firstTokenP50"`
	FirstTokenP95 float64 `json:"firstTokenP95"`
}

// Totals is the top KPI row.
type Totals struct {
	Rounds     int   `json:"rounds"`
	Streaming  int   `json:"streaming"`
	Tokens     int   `json:"tokens"`
	DurationMs int64 `json:"durationMs"`
	// Weighted is Σcount ÷ Σduration: the aggregate rate, not the mean of
	// per-round rates.
	Weighted float64 `json:"weighted"`
	P50      float64 `json:"p50"`
	P95      float64 `json:"p95"`
	// FirstTokenP50/P95 are the wait before the first token, in milliseconds.
	// Zero means nothing in the window measured it, which the UI shows as a dash
	// rather than as a zero-second wait.
	FirstTokenP50 float64 `json:"firstTokenP50"`
	FirstTokenP95 float64 `json:"firstTokenP95"`
}

// Group is one provider section.
type Group struct {
	Provider   string  `json:"provider"`
	Rounds     int     `json:"rounds"`
	Tokens     int     `json:"tokens"`
	DurationMs int64   `json:"durationMs"`
	Weighted   float64 `json:"weighted"`
	P50        float64 `json:"p50"`
	P95        float64 `json:"p95"`
	// FirstTokenP50/P95 are the first-token wait for this provider, in ms.
	FirstTokenP50 float64    `json:"firstTokenP50"`
	FirstTokenP95 float64    `json:"firstTokenP95"`
	Rows          []ModelRow `json:"rows"`
}

// ModelRow is one model line inside its provider.
type ModelRow struct {
	Provider   string  `json:"provider"`
	Model      string  `json:"model"`
	Account    string  `json:"account,omitempty"`
	Rounds     int     `json:"rounds"`
	Streaming  int     `json:"streaming"`
	Tokens     int     `json:"tokens"`
	DurationMs int64   `json:"durationMs"`
	Weighted   float64 `json:"weighted"`
	P50        float64 `json:"p50"`
	P95        float64 `json:"p95"`
	// FirstTokenP50/P95 are the first-token wait in milliseconds; 0 means no
	// round in this row measured it.
	FirstTokenP50 float64  `json:"firstTokenP50"`
	FirstTokenP95 float64  `json:"firstTokenP95"`
	MedianWindow  float64  `json:"medianWindowSeconds"`
	Accounts      []string `json:"accounts"`
	// Health judges this row's rounds against the same budget the strip uses,
	// so a model's qualifier and its provider's percentage are one measurement
	// at two zoom levels.
	Health Health `json:"health"`
	// Users names the identities that hit this model, in the same spirit as
	// Accounts. UnattributedUser appears here too, because "some of this
	// model's rounds were unsigned" is a fact about the row, not a gap to hide.
	Users   []string `json:"users"`
	Runners []string `json:"runners"`
	// Hourly is the token histogram over the window, oldest first.
	Hourly []int `json:"hourly"`
}

// UserRow is one identity's line in the By user table.
type UserRow struct {
	// User is the identity from the request, or UnattributedUser.
	User      string  `json:"user"`
	Rounds    int     `json:"rounds"`
	Streaming int     `json:"streaming"`
	Tokens    int     `json:"tokens"`
	Weighted  float64 `json:"weighted"`
	P50       float64 `json:"p50"`
	P95       float64 `json:"p95"`
	// FirstTokenP50/P95 are the wait before the first token, in ms.
	FirstTokenP50 float64 `json:"firstTokenP50"`
	FirstTokenP95 float64 `json:"firstTokenP95"`
	// Sessions counts the distinct sessions this identity appeared in, and
	// Providers the distinct providers it reached. Together they separate "one
	// long session" from "many clients", which the token total alone cannot.
	Sessions  int      `json:"sessions"`
	Providers []string `json:"providers"`
}

// AccountRow is one credential's line in the By account table.
type AccountRow struct {
	Provider string  `json:"provider"`
	Account  string  `json:"account"`
	Rounds   int     `json:"rounds"`
	Tokens   int     `json:"tokens"`
	Weighted float64 `json:"weighted"`
	P95      float64 `json:"p95"`
}

// RunnerRow is one agent runner's line in the By agent-runner block.
type RunnerRow struct {
	Runner   string  `json:"runner"`
	Rounds   int     `json:"rounds"`
	Tokens   int     `json:"tokens"`
	Weighted float64 `json:"weighted"`
}

// RecentRound is one raw round for the Recent table.
type RecentRound struct {
	Provider    string  `json:"provider"`
	Model       string  `json:"model"`
	Account     string  `json:"account,omitempty"`
	AgentRunner string  `json:"agent-runner,omitempty"`
	User        string  `json:"user,omitempty"`
	SessionID   string  `json:"session-id,omitempty"`
	Count       int     `json:"count"`
	CountSource string  `json:"countSource,omitempty"`
	FirstAt     string  `json:"firstAt"`
	LastAt      string  `json:"lastAt"`
	DurationMs  int64   `json:"durationMs"`
	Rate        float64 `json:"rate"`
	// FirstTokenMs is the wait before this round's first token; 0 for a buffered
	// round, which has no first token.
	FirstTokenMs int64 `json:"firstTokenMs"`
}

// AggregateOptions configures one aggregation pass.
type AggregateOptions struct {
	Dir     string
	Window  Window
	GroupBy GroupBy
	Runner  string
	// Budget is the health yardstick. A zero Budget takes the package
	// defaults, so a caller that only wants the throughput numbers need not
	// state one.
	Budget Budget
	// Now is injectable for tests; nil means time.Now.
	Now func() time.Time
}

// Aggregate reads the day files that can contain the window and returns the
// dashboard payload. Files outside the window are skipped by name, so a 1h
// window does not read a month of history.
func Aggregate(opts AggregateOptions) (Board, error) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	at := now()
	window := opts.Window
	if window == "" {
		window = Window24h
	}
	span, ok := windows[window]
	if !ok {
		return Board{}, errors.New("unknown window " + string(window))
	}
	groupBy := opts.GroupBy
	if groupBy == "" {
		groupBy = GroupByProviderModel
	}

	expanded, err := expandPath(opts.Dir)
	if err != nil {
		return Board{}, err
	}
	board := Board{
		Window:   string(window),
		GroupBy:  string(groupBy),
		Runner:   strings.TrimSpace(opts.Runner),
		Dir:      expanded,
		ReadAt:   at.Format(TimeLayout),
		Groups:   []Group{},
		Accounts: []AccountRow{},
		Users:    []UserRow{},
		Runners:  []RunnerRow{},
		Recent:   []RecentRound{},
	}

	cutoff := at.Add(-span)
	files, err := dayFiles(expanded, cutoff)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			board.Notes = append(board.Notes, "no stats directory yet; the first recorded round creates it")
			return board, nil
		}
		return Board{}, err
	}

	budget := opts.Budget.WithDefaults()
	board.HealthBudgetMs = budget.WaitMs
	board.HealthMinRate = budget.MinRate
	board.HealthMinCoverage = budget.MinCoverage

	acc := newAccumulator(groupBy, board.Runner, cutoff, at, span)
	acc.budget = budget
	// The trailing window is measured from now, not from the file's newest
	// round: "how is it right now" is a question about the clock.
	acc.recentCutoff = at.Add(-RecentHealthWindow)
	for _, path := range files {
		board.Files++
		readDayFile(path, acc, &board)
	}
	acc.finish(&board)
	return board, nil
}

// dayFiles lists the stats files whose date can intersect [cutoff, now].
func dayFiles(dir string, cutoff time.Time) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	// Events are filtered by their own timestamp below, so day-level pruning at
	// the cut-off day is exact: an older file cannot hold an in-window round.
	earliest := cutoff.Format(dayLayout)
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "stats-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		day := strings.TrimSuffix(strings.TrimPrefix(name, "stats-"), ".jsonl")
		if day < earliest {
			continue
		}
		out = append(out, filepath.Join(dir, name))
	}
	sort.Strings(out)
	return out, nil
}

// readDayFile streams one file into the accumulator.
func readDayFile(path string, acc *accumulator, board *Board) {
	file, err := os.Open(path)
	if err != nil {
		board.Notes = append(board.Notes, "cannot read "+filepath.Base(path)+": "+err.Error())
		return
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		board.Lines++
		var event Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			board.Skipped++
			continue
		}
		at, err := event.firstAtTime()
		if err != nil {
			board.Skipped++
			continue
		}
		acc.add(event, at)
	}
	if err := scanner.Err(); err != nil {
		board.Notes = append(board.Notes, "stopped reading "+filepath.Base(path)+": "+err.Error())
	}
}

// aggregateKey identifies one primary row.
type aggregateKey struct {
	provider string
	model    string
	account  string
	user     string
}

// bucket is one row's running totals.
type bucket struct {
	rounds     int
	streaming  int
	tokens     int
	durationMs int64
	rates      []int32
	windows    []int64
	// waits holds each round's first-token latency in ms. A round that did not
	// measure one contributes nothing, so the percentile is over measured rounds
	// only: a 0 from a buffered round would otherwise drag it to zero.
	waits     []int64
	accounts  map[string]struct{}
	users     map[string]struct{}
	sessions  map[string]struct{}
	providers map[string]struct{}
	runners   map[string]struct{}
	hourly    []int
	// health judges the same rounds against the configured budget. It lives on
	// the bucket so every row, every user, and the totals are judged by one
	// pass over one event, rather than separate passes that could disagree
	// about which rounds they saw.
	health healthAcc
}

func newBucket() *bucket {
	return &bucket{
		accounts:  map[string]struct{}{},
		users:     map[string]struct{}{},
		sessions:  map[string]struct{}{},
		providers: map[string]struct{}{},
		runners:   map[string]struct{}{},
		hourly:    make([]int, histogramBuckets),
	}
}

// healthJudge carries the yardstick into every bucket an event touches, so one
// event is judged the same way on the totals, the row, the account, the user,
// and the runner.
type healthJudge struct {
	budget       Budget
	recentCutoff time.Time
}

// add folds one event into the bucket. Rates are quantised because a sorted
// []int32 is far cheaper than a sorted []float64 at dashboard volumes.
//
// at is the round's start, which the health accumulator needs: judging a round
// as "recent" is a question about when it ran, not about which row it landed
// in.
func (b *bucket) add(event Event, at time.Time, hour int, judge healthJudge) {
	b.rounds++
	b.tokens += event.Token.Count
	b.health.add(event, at, judge.budget, judge.recentCutoff)
	if event.Account != "" {
		b.accounts[event.Account] = struct{}{}
	}
	if event.AgentRunner != "" {
		b.runners[event.AgentRunner] = struct{}{}
	}
	// User is collected for every bucket, not only a user-grouped one: a model
	// row reports which identities hit it, which is the same fact the by-user
	// table aggregates. An empty identity is recorded under UnattributedUser so
	// the two views name the same bucket.
	b.users[userKeyOf(event.User)] = struct{}{}
	if event.SessionID != "" {
		b.sessions[event.SessionID] = struct{}{}
	}
	if event.Provider != "" {
		b.providers[event.Provider] = struct{}{}
	}
	if hour >= 0 && hour < len(b.hourly) {
		b.hourly[hour] += event.Token.Count
	}
	if event.Token.DurationMs > 0 {
		b.streaming++
		b.durationMs += event.Token.DurationMs
		b.rates = append(b.rates, clampRate(event.Rate()))
	}
	if event.Token.FirstTokenMs > 0 {
		b.waits = append(b.waits, event.Token.FirstTokenMs)
	}
}

// withWindow also keeps the raw window lengths, which only model rows show.
func (b *bucket) withWindow(event Event) {
	if event.Token.DurationMs > 0 {
		b.windows = append(b.windows, event.Token.DurationMs)
	}
}

// accumulator folds events into rows while reading.
type accumulator struct {
	groupBy GroupBy
	runner  string
	cutoff  time.Time
	now     time.Time
	span    time.Duration

	runnerSeen map[string]struct{}

	// budget and recentCutoff are the health yardstick, copied into every
	// bucket this accumulator adds to.
	budget       Budget
	recentCutoff time.Time
	// providerHealth is the health strip's source. It is kept beside the rows
	// rather than derived from them because a provider-grouped board has one
	// row per provider anyway, while a user-grouped one has none.
	providerHealth map[string]*bucket
	providerKeys   []string

	rows       map[aggregateKey]*bucket
	rowKeys    []aggregateKey
	accounts   map[aggregateKey]*bucket
	accountKey []aggregateKey
	users      map[string]*bucket
	userKeys   []string
	attributed int
	runners    map[string]*bucket
	runnerKeys []string
	totals     *bucket
	recent     []RecentRound

	// series is the timeline: one bucket per time slot across the window, sized
	// up front so an empty slot costs an allocation and nothing else. Nil when
	// the grouping has no single line to plot.
	series      []*bucket
	bucketSize  time.Duration
	seriesStart time.Time
	// providerSeries is the same timeline split by provider, keyed by provider
	// name, so the health panel can draw one line per upstream. The per-provider
	// slices are allocated on first use: a board that never draws them (a
	// non-generic grouping) pays nothing.
	providerSeries map[string][]*bucket
}

func newAccumulator(groupBy GroupBy, runner string, cutoff, now time.Time, span time.Duration) *accumulator {
	a := &accumulator{
		groupBy:        groupBy,
		runner:         runner,
		cutoff:         cutoff,
		now:            now,
		span:           span,
		runnerSeen:     map[string]struct{}{},
		rows:           map[aggregateKey]*bucket{},
		accounts:       map[aggregateKey]*bucket{},
		users:          map[string]*bucket{},
		runners:        map[string]*bucket{},
		providerHealth: map[string]*bucket{},
		totals:         newBucket(),
	}
	if groupBy == GroupByProviderModel {
		a.bucketSize, a.seriesStart, a.series = newSeries(now, cutoff, span)
	}
	return a
}

// newSeries sizes the timeline for a window.
//
// Bucket starts align to the bucket size on the wall clock (a 10-minute series
// begins at :00, :10, :20), so every board — in any process, at any moment —
// agrees on the boundaries and two windows line up when compared.
//
// The first bucket starts at or before the cutoff and the last one ends at or
// after now, so no in-window round falls outside the series. That makes the
// count depend on where now sits inside its bucket: a 24h window is 144
// buckets when now lands on a boundary and 145 when it does not. The extra one
// is a real partially-elapsed bucket, not padding.
func newSeries(now, cutoff time.Time, span time.Duration) (time.Duration, time.Time, []*bucket) {
	size := bucketSizeFor(span)
	start := cutoff.Truncate(size)
	count := int(math.Ceil(float64(now.Sub(start)) / float64(size)))
	if count < 1 {
		count = 1
	}
	slots := make([]*bucket, count)
	for i := range slots {
		slots[i] = newBucket()
	}
	return size, start, slots
}

// addProviderSeries folds one event into its provider's copy of the timeline.
//
// The per-provider slices are allocated lazily: a window with three providers
// pays for three slices, and each slot inside them is allocated only when that
// provider actually had a round in it.
func (a *accumulator) addProviderSeries(event Event, at time.Time, index int, judge healthJudge) {
	if a.series == nil || event.Provider == "" {
		return
	}
	if a.providerSeries == nil {
		a.providerSeries = map[string][]*bucket{}
	}
	slots := a.providerSeries[event.Provider]
	if slots == nil {
		slots = make([]*bucket, len(a.series))
		a.providerSeries[event.Provider] = slots
	}
	if slots[index] == nil {
		slots[index] = newBucket()
	}
	slots[index].add(event, at, -1, judge)
}

// bucketIndex maps an instant onto its timeline slot, or -1 when it falls
// outside the series. Events are already filtered to the window, so -1 only
// happens for an instant inside the window but before the first aligned
// boundary; those rounds fold into the oldest bucket rather than vanish.
func (a *accumulator) bucketIndex(at time.Time) int {
	if a.series == nil {
		return -1
	}
	index := int(at.Sub(a.seriesStart) / a.bucketSize)
	if index < 0 {
		return 0
	}
	if index >= len(a.series) {
		return len(a.series) - 1
	}
	return index
}

// bucketSizeFor maps a window onto a bucket width. Two constraints meet here:
// a bucket must be wide enough to hold several rounds (a 1-minute bucket at
// low traffic is mostly zeros), and narrow enough that the series stays under
// seriesBuckets points.
func bucketSizeFor(span time.Duration) time.Duration {
	switch {
	case span <= time.Hour:
		return time.Minute
	case span <= 24*time.Hour:
		return 10 * time.Minute
	case span <= 7*24*time.Hour:
		return time.Hour
	default:
		return 4 * time.Hour
	}
}

// add folds one event. Events outside the window and outside the runner filter
// are dropped before any map lookup.
func (a *accumulator) add(event Event, at time.Time) {
	if at.Before(a.cutoff) || at.After(a.now.Add(time.Minute)) {
		return
	}
	// The option list is collected before the filter: a board filtered to one
	// runner must still be able to offer the others.
	a.runnerSeen[event.AgentRunner] = struct{}{}
	if a.runner != "" && event.AgentRunner != a.runner {
		return
	}
	hour := a.hourIndex(at)
	judge := healthJudge{budget: a.budget, recentCutoff: a.recentCutoff}
	a.totals.add(event, at, hour, judge)

	// The timeline is filtered like the totals: a runner-filtered board draws
	// only that runner's rounds, so the line and the KPI agree.
	if index := a.bucketIndex(at); index >= 0 {
		a.series[index].add(event, at, -1, judge)
		a.addProviderSeries(event, at, index, judge)
	}

	// Provider health is collected in every grouping: the strip compares
	// providers to each other, which is orthogonal to how the rows below are
	// split. It is kept apart from the rows so a provider-grouped board does not
	// have to reconstruct it from model rows.
	if event.Provider != "" {
		providerRow := a.providerHealth[event.Provider]
		if providerRow == nil {
			providerRow = newBucket()
			a.providerHealth[event.Provider] = providerRow
			a.providerKeys = append(a.providerKeys, event.Provider)
		}
		providerRow.add(event, at, -1, judge)
	}

	key := a.keyFor(event)
	row := a.rows[key]
	if row == nil {
		row = newBucket()
		a.rows[key] = row
		a.rowKeys = append(a.rowKeys, key)
	}
	row.add(event, at, hour, judge)
	if a.groupBy == GroupByProviderModel {
		row.withWindow(event)
	}

	// The By account table answers "how is the multi-credential load spread".
	// A provider with a single credential has no account to compare, so its
	// rounds stay out of this section instead of forming an empty-name row.
	if event.Account != "" {
		accountKey := aggregateKey{provider: event.Provider, account: event.Account}
		accountRow := a.accounts[accountKey]
		if accountRow == nil {
			accountRow = newBucket()
			a.accounts[accountKey] = accountRow
			a.accountKey = append(a.accountKey, accountKey)
		}
		accountRow.add(event, at, -1, judge)
	}

	// The By user table is built in every grouping, unlike By account: it
	// answers "who used this window" and that question does not depend on how
	// the rows above are split. Unattributed rounds form their own row rather
	// than vanishing, so the table sums to the round total beside it.
	userKey := userKeyOf(event.User)
	userRow := a.users[userKey]
	if userRow == nil {
		userRow = newBucket()
		a.users[userKey] = userRow
		a.userKeys = append(a.userKeys, userKey)
	}
	userRow.add(event, at, -1, judge)
	if userKey != UnattributedUser {
		a.attributed++
	}

	runnerRow := a.runners[event.AgentRunner]
	if runnerRow == nil {
		runnerRow = newBucket()
		a.runners[event.AgentRunner] = runnerRow
		a.runnerKeys = append(a.runnerKeys, event.AgentRunner)
	}
	runnerRow.add(event, at, -1, judge)

	a.pushRecent(event)
}

// hourIndex maps an instant onto the histogram, oldest first.
func (a *accumulator) hourIndex(at time.Time) int {
	step := a.span / histogramBuckets
	if step <= 0 {
		step = time.Hour
	}
	index := int(a.now.Sub(at) / step)
	if index < 0 {
		index = 0
	}
	if index >= histogramBuckets {
		index = histogramBuckets - 1
	}
	return histogramBuckets - 1 - index
}

// pushRecent keeps the newest recentLimit rounds.
func (a *accumulator) pushRecent(event Event) {
	a.recent = append(a.recent, RecentRound{
		Provider:     event.Provider,
		Model:        event.Model,
		Account:      event.Account,
		AgentRunner:  event.AgentRunner,
		User:         event.User,
		SessionID:    event.SessionID,
		Count:        event.Token.Count,
		CountSource:  string(event.Token.CountSource),
		FirstAt:      event.Token.FirstAt,
		LastAt:       event.Token.LastAt,
		DurationMs:   event.Token.DurationMs,
		Rate:         event.Rate(),
		FirstTokenMs: event.Token.FirstTokenMs,
	})
	if len(a.recent) > recentLimit*4 {
		a.recent = a.recent[len(a.recent)-recentLimit:]
	}
}

// keyFor resolves the primary grouping key.
func (a *accumulator) keyFor(event Event) aggregateKey {
	switch a.groupBy {
	case GroupByProvider:
		return aggregateKey{provider: event.Provider}
	case GroupByAccount:
		return aggregateKey{provider: event.Provider, account: event.Account}
	case GroupByUser:
		// One row per identity. The provider is deliberately not part of the
		// key: "who used how much" is one question, and splitting a user across
		// the providers they reached would answer a different one. The provider
		// set is a column instead.
		return aggregateKey{user: userKeyOf(event.User)}
	default:
		// One row per model: the accounts that served it are a column, not a
		// row split, which is what the dashboard shows as chips.
		return aggregateKey{provider: event.Provider, model: event.Model}
	}
}

// userKeyOf maps an identity onto its row key. An absent identity is a key of
// its own rather than an empty string, so it sorts and filters like a name and
// never collapses into a row that happens to have no user either.
func userKeyOf(user string) string {
	trimmed := strings.TrimSpace(user)
	if trimmed == "" {
		return UnattributedUser
	}
	return trimmed
}

// finish converts the accumulator into the board's sections.
func (a *accumulator) finish(board *Board) {
	byProvider := map[string]int{}
	providerRates := map[string][]int32{}
	providerWaits := map[string][]int64{}
	for _, key := range a.rowKeys {
		row := a.rows[key]
		index, exists := byProvider[key.provider]
		if !exists {
			index = len(board.Groups)
			byProvider[key.provider] = index
			board.Groups = append(board.Groups, Group{Provider: key.provider, Rows: []ModelRow{}})
		}
		group := &board.Groups[index]
		group.Rounds += row.rounds
		group.Tokens += row.tokens
		group.DurationMs += row.durationMs
		providerRates[key.provider] = append(providerRates[key.provider], row.rates...)
		providerWaits[key.provider] = append(providerWaits[key.provider], row.waits...)
		group.Rows = append(group.Rows, ModelRow{
			Provider:      key.provider,
			Model:         displayName(key),
			Account:       key.account,
			Rounds:        row.rounds,
			Streaming:     row.streaming,
			Tokens:        row.tokens,
			DurationMs:    row.durationMs,
			Weighted:      weighted(row.tokens, row.durationMs),
			P50:           percentile(row.rates, 0.50),
			P95:           percentile(row.rates, 0.95),
			FirstTokenP50: latencyPercentile(row.waits, 0.50),
			FirstTokenP95: latencyPercentile(row.waits, 0.95),
			MedianWindow:  medianWindow(row.windows),
			Health:        row.health.result(a.budget),
			Accounts:      sortedKeys(row.accounts),
			Users:         sortedKeys(row.users),
			Runners:       sortedKeys(row.runners),
			Hourly:        row.hourly,
		})
	}

	sort.SliceStable(board.Groups, func(i, j int) bool {
		return board.Groups[i].Tokens > board.Groups[j].Tokens
	})
	for index := range board.Groups {
		group := &board.Groups[index]
		group.Weighted = weighted(group.Tokens, group.DurationMs)
		group.P50 = percentile(providerRates[group.Provider], 0.50)
		group.P95 = percentile(providerRates[group.Provider], 0.95)
		group.FirstTokenP50 = latencyPercentile(providerWaits[group.Provider], 0.50)
		group.FirstTokenP95 = latencyPercentile(providerWaits[group.Provider], 0.95)
		sort.SliceStable(group.Rows, func(i, j int) bool {
			return group.Rows[i].Weighted > group.Rows[j].Weighted
		})
	}

	for _, key := range a.accountKey {
		row := a.accounts[key]
		board.Accounts = append(board.Accounts, AccountRow{
			Provider: key.provider,
			Account:  key.account,
			Rounds:   row.rounds,
			Tokens:   row.tokens,
			Weighted: weighted(row.tokens, row.durationMs),
			P95:      percentile(row.rates, 0.95),
		})
	}
	sort.SliceStable(board.Accounts, func(i, j int) bool {
		return board.Accounts[i].Tokens > board.Accounts[j].Tokens
	})

	for _, key := range a.userKeys {
		row := a.users[key]
		board.Users = append(board.Users, UserRow{
			User:          key,
			Rounds:        row.rounds,
			Streaming:     row.streaming,
			Tokens:        row.tokens,
			Weighted:      weighted(row.tokens, row.durationMs),
			P50:           percentile(row.rates, 0.50),
			P95:           percentile(row.rates, 0.95),
			FirstTokenP50: latencyPercentile(row.waits, 0.50),
			FirstTokenP95: latencyPercentile(row.waits, 0.95),
			Sessions:      len(row.sessions),
			Providers:     sortedKeys(row.providers),
		})
	}
	// Biggest consumer first, except that the unattributed row is pinned last.
	// On an unauthenticated deployment it is the majority, and letting it lead
	// would bury the one row a reader opened this table to see.
	sort.SliceStable(board.Users, func(i, j int) bool {
		left, right := board.Users[i], board.Users[j]
		if (left.User == UnattributedUser) != (right.User == UnattributedUser) {
			return right.User == UnattributedUser
		}
		return left.Tokens > right.Tokens
	})
	board.Attributed = a.attributed

	for _, name := range a.runnerKeys {
		row := a.runners[name]
		board.Runners = append(board.Runners, RunnerRow{
			Runner:   name,
			Rounds:   row.rounds,
			Tokens:   row.tokens,
			Weighted: weighted(row.tokens, row.durationMs),
		})
	}
	sort.SliceStable(board.Runners, func(i, j int) bool {
		return board.Runners[i].Rounds > board.Runners[j].Rounds
	})

	board.Totals = Totals{
		Rounds:        a.totals.rounds,
		Streaming:     a.totals.streaming,
		Tokens:        a.totals.tokens,
		DurationMs:    a.totals.durationMs,
		Weighted:      weighted(a.totals.tokens, a.totals.durationMs),
		P50:           percentile(a.totals.rates, 0.50),
		P95:           percentile(a.totals.rates, 0.95),
		FirstTokenP50: latencyPercentile(a.totals.waits, 0.50),
		FirstTokenP95: latencyPercentile(a.totals.waits, 0.95),
	}

	// Health is filled from the same buckets the rows above came from, so the
	// strip, a model row, and the totals cannot disagree: they are one
	// accumulator judging the same events.
	board.Health = a.totals.health.result(a.budget)
	board.ProviderHealth = a.providerHealthRows()

	// The timeline is emitted last but describes the same rounds as Totals, so
	// summing every bucket must reproduce them. Empty slots stay in the slice:
	// the renderer breaks the line there instead of drawing a false zero.
	if a.series != nil {
		board.BucketSeconds = int(a.bucketSize / time.Second)
		board.Series = make([]Bucket, len(a.series))
		for index, slot := range a.series {
			start := a.seriesStart.Add(time.Duration(index) * a.bucketSize)
			board.Series[index] = Bucket{
				At:     start.Format(TimeLayout),
				Rounds: slot.rounds,
				Tokens: slot.tokens,
				// The first and last slots can begin before the cutoff or end
				// after now, so they hold fewer rounds than their width allows.
				Partial:       start.Before(a.cutoff) || start.Add(a.bucketSize).After(a.now),
				DurationMs:    slot.durationMs,
				Weighted:      weighted(slot.tokens, slot.durationMs),
				P50Rate:       percentile(slot.rates, 0.50),
				FirstTokenP50: latencyPercentile(slot.waits, 0.50),
				FirstTokenP95: latencyPercentile(slot.waits, 0.95),
			}
		}
		board.HealthSeries = a.providerHealthSeries()
	}

	if len(a.recent) > recentLimit {
		a.recent = a.recent[len(a.recent)-recentLimit:]
	}
	sort.SliceStable(a.recent, func(i, j int) bool {
		return a.recent[i].FirstAt > a.recent[j].FirstAt
	})
	if len(a.recent) > 0 {
		board.Recent = append(board.Recent, a.recent...)
	}
	board.RunnerOptions = sortedKeys(a.runnerSeen)
}

// displayName is the row title: the model id for a model row, the account for
// an account-grouped row, and the provider name for a provider-grouped one.
func displayName(key aggregateKey) string {
	if key.user != "" {
		// A user-grouped row has no provider or model to fall back on, and the
		// key already holds the identity (or UnattributedUser).
		return key.user
	}
	if key.model != "" {
		return key.model
	}
	if key.account != "" {
		return "account: " + key.account
	}
	return key.provider
}

// clampRate quantises a rate into the histogram's range.
func clampRate(rate float64) int32 {
	if rate <= 0 {
		return 0
	}
	if rate >= rateCeiling-1 {
		return rateCeiling - 1
	}
	return int32(rate)
}

// weighted is Σcount ÷ Σduration in tokens per second.
func weighted(tokens int, durationMs int64) float64 {
	if durationMs <= 0 {
		return 0
	}
	return float64(tokens) * 1000 / float64(durationMs)
}

// percentile reads a p-quantile from quantised rates.
func percentile(rates []int32, p float64) float64 {
	if len(rates) == 0 {
		return 0
	}
	sorted := make([]int32, len(rates))
	copy(sorted, rates)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return float64(sorted[percentileIndex(len(sorted), p)])
}

// percentileIndex picks the sample at quantile p by nearest rank: floor(n*p),
// clamped to the last element. Every percentile in this package uses it, so a
// small sample reports p95 as its maximum rather than collapsing onto p50.
func percentileIndex(n int, p float64) int {
	if n <= 0 {
		return 0
	}
	index := int(float64(n) * p)
	if index >= n {
		index = n - 1
	}
	if index < 0 {
		index = 0
	}
	return index
}

// latencyPercentile reads a p-quantile from measured first-token waits, in ms.
// An empty sample returns 0, which every caller treats as "not measured".
func latencyPercentile(waits []int64, p float64) float64 {
	if len(waits) == 0 {
		return 0
	}
	sorted := make([]int64, len(waits))
	copy(sorted, waits)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return float64(sorted[percentileIndex(len(sorted), p)])
}

// medianWindow reads the median token window in seconds.
func medianWindow(windows []int64) float64 {
	if len(windows) == 0 {
		return 0
	}
	sorted := make([]int64, len(windows))
	copy(sorted, windows)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return float64(sorted[len(sorted)/2]) / 1000
}

// sortedKeys renders a set as a sorted slice.
func sortedKeys(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
