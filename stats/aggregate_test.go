package stats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeDay writes one stats file with the given events, plus any raw lines the
// caller wants appended verbatim (for malformed-line coverage).
func writeDay(t *testing.T, dir, day string, events []Event, rawLines ...string) string {
	t.Helper()
	path := filepath.Join(dir, fileName(day))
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
	for _, line := range rawLines {
		if _, err := file.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// event builds one event whose window sits at firstAt.
func event(provider, model, account, runner string, count int, firstAt string, durationMs int64) Event {
	first, err := time.Parse(TimeLayout, firstAt)
	if err != nil {
		panic(err)
	}
	last := first.Add(time.Duration(durationMs) * time.Millisecond)
	return Event{
		Provider: provider, Model: model, Account: account, AgentRunner: runner, SessionID: "ses_x",
		Token: Token{Count: count, CountSource: CountFromUsage, FirstAt: first.Format(TimeLayout), LastAt: last.Format(TimeLayout), DurationMs: durationMs},
	}
}

func TestAggregateGroupsByProviderAndModel(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("commandcode", "deepseek/deepseek-v4.1-flash-from-dsh", "xhd2015", "dsh", 1000, "2026-12-08T16:00:00+08:00", 2000),
		event("commandcode", "deepseek/deepseek-v4.1-flash-from-dsh", "lukaz", "dsh", 600, "2026-12-08T16:10:00+08:00", 2000),
		event("codex", "gpt-6-astra", "", "dsh", 300, "2026-12-08T16:20:00+08:00", 3000),
	})

	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.Rounds != 3 || board.Totals.Tokens != 1900 {
		t.Fatalf("totals = %+v", board.Totals)
	}
	// 1900 tokens / 7s of window.
	if got, want := board.Totals.Weighted, 1900.0*1000/7000.0; got < want-0.5 || got > want+0.5 {
		t.Fatalf("weighted = %v, want %v", got, want)
	}
	if board.Totals.Streaming != 3 {
		t.Fatalf("streaming = %d, want 3", board.Totals.Streaming)
	}
	if len(board.Groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(board.Groups))
	}
	// Groups are ordered by tokens, so commandcode leads.
	if board.Groups[0].Provider != "commandcode" {
		t.Fatalf("first group = %q", board.Groups[0].Provider)
	}
	row := board.Groups[0].Rows[0]
	if row.Rounds != 2 || row.Tokens != 1600 {
		t.Fatalf("row = %+v", row)
	}
	if len(row.Accounts) != 2 || row.Accounts[0] != "lukaz" || row.Accounts[1] != "xhd2015" {
		t.Fatalf("accounts = %v", row.Accounts)
	}
	if row.MedianWindow != 2 {
		t.Fatalf("medianWindowSeconds = %v, want 2", row.MedianWindow)
	}
	if len(board.Accounts) != 2 {
		t.Fatalf("account rows = %d, want 2 (empty account excluded only by value)", len(board.Accounts))
	}
	if board.Files != 1 || board.Lines != 3 || board.Skipped != 0 {
		t.Fatalf("file stats = %+v", board)
	}
}

func TestAggregateHonoursTheWindow(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-07", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-07T10:00:00+08:00", 1000),
	})
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 200, "2026-12-08T16:59:00+08:00", 1000),
	})

	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window1h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.Rounds != 1 || board.Totals.Tokens != 200 {
		t.Fatalf("1h window = %+v", board.Totals)
	}
	// The older day file is skipped by name, so it is never opened.
	if board.Files != 1 {
		t.Fatalf("files = %d, want only today's file", board.Files)
	}

	board, err = Aggregate(AggregateOptions{Dir: dir, Window: Window30d, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.Rounds != 2 {
		t.Fatalf("30d window rounds = %d, want 2", board.Totals.Rounds)
	}
	if board.Files != 2 {
		t.Fatalf("30d files = %d, want 2", board.Files)
	}
}

func TestAggregateFiltersByRunner(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
		event("p", "m", "", "codex", 50, "2026-12-08T16:10:00+08:00", 1000),
		event("p", "m", "", "grok", 25, "2026-12-08T16:20:00+08:00", 1000),
	})
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Runner: "codex", Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.Rounds != 1 || board.Totals.Tokens != 50 {
		t.Fatalf("runner filter = %+v", board.Totals)
	}
	if len(board.Runners) != 1 || board.Runners[0].Runner != "codex" {
		t.Fatalf("runners = %+v", board.Runners)
	}
}

func TestAggregateSkipsMalformedLines(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
	}, `{"provider":"p","model":"m","token":{"count":1,"firstAt":"not-a-time"}}`, `{not json`, ``)
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Skipped != 2 {
		t.Fatalf("skipped = %d, want 2", board.Skipped)
	}
	if board.Totals.Rounds != 1 {
		t.Fatalf("rounds = %d, want 1", board.Totals.Rounds)
	}
}

func TestAggregateOnMissingDirectoryIsEmptyNotAnError(t *testing.T) {
	board, err := Aggregate(AggregateOptions{Dir: filepath.Join(t.TempDir(), "absent"), Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatalf("a missing directory must not fail the dashboard: %v", err)
	}
	if board.Totals.Rounds != 0 || len(board.Groups) != 0 {
		t.Fatalf("board = %+v", board)
	}
	if len(board.Notes) == 0 {
		t.Fatal("expected a note explaining the missing directory")
	}
	// Empty slices, not nil: the UI renders them without a null check.
	if board.Groups == nil || board.Recent == nil {
		t.Fatal("empty sections must be empty slices")
	}
}

func TestAggregateNonStreamingRoundsContributeNoRate(t *testing.T) {
	dir := t.TempDir()
	dirEvent := event("p", "m", "", "dsh", 400, "2026-12-08T16:00:00+08:00", 0)
	writeDay(t, dir, "2026-12-08", []Event{dirEvent})
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.Tokens != 400 {
		t.Fatalf("tokens = %d, want the count kept", board.Totals.Tokens)
	}
	if board.Totals.Weighted != 0 || board.Totals.Streaming != 0 {
		t.Fatalf("a round without a window must not produce a rate: %+v", board.Totals)
	}
	if board.Groups[0].Rows[0].Weighted != 0 {
		t.Fatalf("row rate = %v", board.Groups[0].Rows[0].Weighted)
	}
}

func TestAggregateGroupsByAccount(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("commandcode", "a", "xhd2015", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
		event("commandcode", "b", "xhd2015", "dsh", 200, "2026-12-08T16:05:00+08:00", 1000),
	})
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, GroupBy: GroupByAccount, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	var rows []ModelRow
	for _, group := range board.Groups {
		rows = append(rows, group.Rows...)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want one account row", len(rows))
	}
	if rows[0].Tokens != 300 || rows[0].Model != "account: xhd2015" {
		t.Fatalf("row = %+v", rows[0])
	}
}

func TestAggregateRecentRoundsAreNewestFirst(t *testing.T) {
	dir := t.TempDir()
	var events []Event
	for i := 0; i < 10; i++ {
		events = append(events, event("p", "m", "", "dsh", i+1, "2026-12-08T16:0"+string(rune('0'+i))+":00+08:00", 1000))
	}
	writeDay(t, dir, "2026-12-08", events)
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Recent) != recentLimit {
		t.Fatalf("recent = %d, want %d", len(board.Recent), recentLimit)
	}
	for i := 1; i < len(board.Recent); i++ {
		if board.Recent[i-1].FirstAt < board.Recent[i].FirstAt {
			t.Fatalf("recent is not newest-first: %+v", board.Recent)
		}
	}
}

func TestParseWindowAndGroupBy(t *testing.T) {
	if got, err := ParseWindow(""); err != nil || got != Window24h {
		t.Fatalf("default window = %q, %v", got, err)
	}
	if _, err := ParseWindow("5m"); err == nil {
		t.Fatal("expected an error for an unknown window")
	}
	if got, err := ParseGroupBy(""); err != nil || got != GroupByProviderModel {
		t.Fatalf("default groupBy = %q, %v", got, err)
	}
	if _, err := ParseGroupBy("model"); err == nil {
		t.Fatal("expected an error for an unknown grouping")
	}
}

// The runner dropdown must keep offering the other runners after one is
// selected, so the board reports the unfiltered option list separately.
func TestAggregateReportsAllRunnerOptionsWhileFiltered(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
		event("p", "m", "", "grok", 50, "2026-12-08T16:10:00+08:00", 1000),
		event("p", "n", "", "codex", 25, "2026-12-08T16:20:00+08:00", 1000),
	})
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Runner: "grok", Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.Rounds != 1 {
		t.Fatalf("filtered rounds = %d, want 1", board.Totals.Rounds)
	}
	if len(board.RunnerOptions) != 3 {
		t.Fatalf("runnerOptions = %v, want all three", board.RunnerOptions)
	}
	if board.RunnerOptions[0] != "codex" || board.RunnerOptions[1] != "dsh" || board.RunnerOptions[2] != "grok" {
		t.Fatalf("runnerOptions = %v, want sorted", board.RunnerOptions)
	}
}

// eventWithWait builds one round whose first-token latency is explicit.
func eventWithWait(provider, model, runner string, count int, firstAt string, durationMs, firstTokenMs int64) Event {
	e := event(provider, model, "", runner, count, firstAt, durationMs)
	e.Token.FirstTokenMs = firstTokenMs
	return e
}

func TestAggregateReportsFirstTokenPercentiles(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		eventWithWait("p", "m", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000, 200),
		eventWithWait("p", "m", "dsh", 100, "2026-12-08T16:01:00+08:00", 1000, 400),
		eventWithWait("p", "m", "dsh", 100, "2026-12-08T16:02:00+08:00", 1000, 900),
	})
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.FirstTokenP50 != 400 {
		t.Fatalf("totals p50 = %v, want 400", board.Totals.FirstTokenP50)
	}
	if board.Totals.FirstTokenP95 != 900 {
		t.Fatalf("totals p95 = %v, want 900", board.Totals.FirstTokenP95)
	}
	row := board.Groups[0].Rows[0]
	if row.FirstTokenP50 != 400 || row.FirstTokenP95 != 900 {
		t.Fatalf("row = %v/%v", row.FirstTokenP50, row.FirstTokenP95)
	}
	if board.Groups[0].FirstTokenP50 != 400 {
		t.Fatalf("group p50 = %v", board.Groups[0].FirstTokenP50)
	}
	if board.Recent[0].FirstTokenMs == 0 {
		t.Fatalf("recent round lost its latency: %+v", board.Recent[0])
	}
}

// A round written before this field existed has firstTokenMs 0. Counting it as
// a zero-length wait would collapse the median, so it is excluded instead.
func TestAggregateExcludesUnmeasuredFirstTokenFromPercentiles(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		// Three legacy rows with no measurement...
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
		event("p", "m", "", "dsh", 100, "2026-12-08T16:01:00+08:00", 1000),
		event("p", "m", "", "dsh", 100, "2026-12-08T16:02:00+08:00", 1000),
		// ...and one measured round.
		eventWithWait("p", "m", "dsh", 100, "2026-12-08T16:03:00+08:00", 1000, 750),
	})
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.FirstTokenP50 != 750 || board.Totals.FirstTokenP95 != 750 {
		t.Fatalf("p50/p95 = %v/%v, want the only measured value", board.Totals.FirstTokenP50, board.Totals.FirstTokenP95)
	}
	// The legacy rounds still count for everything else.
	if board.Totals.Rounds != 4 || board.Totals.Tokens != 400 {
		t.Fatalf("totals = %+v", board.Totals)
	}
}

// Nothing measured means 0, which the UI renders as a dash rather than "0ms".
func TestAggregateWithoutAnyLatencyReportsZero(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
	})
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Totals.FirstTokenP50 != 0 || board.Groups[0].Rows[0].FirstTokenP50 != 0 {
		t.Fatalf("unmeasured latency = %v", board.Totals.FirstTokenP50)
	}
}

// Percentiles use nearest rank, so a small sample reports its maximum as p95
// instead of collapsing onto p50.
func TestPercentileIndexUsesNearestRank(t *testing.T) {
	cases := []struct {
		n    int
		p    float64
		want int
	}{
		{1, 0.50, 0}, {1, 0.95, 0},
		{3, 0.50, 1}, {3, 0.95, 2},
		{10, 0.50, 5}, {10, 0.95, 9},
		{100, 0.95, 95},
		{2, 1.0, 1},
	}
	for _, tc := range cases {
		if got := percentileIndex(tc.n, tc.p); got != tc.want {
			t.Fatalf("percentileIndex(%d, %v) = %d, want %d", tc.n, tc.p, got, tc.want)
		}
	}
}
