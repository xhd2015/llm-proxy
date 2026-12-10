package stats

import (
	"encoding/json"
	"testing"
	"time"
)

// at parses an instant the way an event carries it.
func at(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(TimeLayout, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// bucketAt finds the series slot that starts at the given instant.
func bucketAt(t *testing.T, board Board, start string) (Bucket, bool) {
	t.Helper()
	for _, slot := range board.Series {
		if slot.At == start {
			return slot, true
		}
	}
	return Bucket{}, false
}

// The timeline must cover the window without holes: a gap in traffic is a
// zero-valued bucket that the renderer breaks the line at, never a missing one
// and never a silent zero that claims the proxy was slow.
func TestAggregateSeriesKeepsEmptyBuckets(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
		// Nothing between 16:10 and 16:40.
		event("p", "m", "", "dsh", 200, "2026-12-08T16:40:00+08:00", 2000),
	})

	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.BucketSeconds != 600 {
		t.Fatalf("bucketSeconds = %d, want 600 for 24h", board.BucketSeconds)
	}
	// Every bucket must be 10 minutes after the one before it, which is what
	// lets a renderer place them evenly without consulting the clock.
	for index := 1; index < len(board.Series); index++ {
		previous := at(t, board.Series[index-1].At)
		current := at(t, board.Series[index].At)
		if got := current.Sub(previous); got != 10*time.Minute {
			t.Fatalf("bucket %d starts %v after %d, want 10m", index, got, index-1)
		}
	}
	// The quiet half hour is present and empty, not absent.
	for _, start := range []string{"2026-12-08T16:10:00+08:00", "2026-12-08T16:20:00+08:00", "2026-12-08T16:30:00+08:00"} {
		slot, ok := bucketAt(t, board, start)
		if !ok {
			t.Fatalf("no bucket at %s; an empty bucket must stay in the series", start)
		}
		if slot.Rounds != 0 || slot.Tokens != 0 || slot.Weighted != 0 {
			t.Fatalf("quiet bucket %s = %+v, want zeros", start, slot)
		}
	}
}

// The series and the totals describe the same rounds, so summing the buckets
// has to reproduce the KPI cards exactly. A drift here is the one bug that
// makes a dashboard untrustworthy.
func TestAggregateSeriesSumsToTotals(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
		event("p", "m", "", "dsh", 250, "2026-12-08T16:07:00+08:00", 2500),
		event("q", "n", "", "dsh", 400, "2026-12-08T16:40:00+08:00", 2000),
		event("p", "m", "", "codex", 75, "2026-12-08T16:41:00+08:00", 1500),
	})

	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	rounds, tokens := 0, 0
	var duration int64
	for _, slot := range board.Series {
		rounds += slot.Rounds
		tokens += slot.Tokens
		duration += slot.DurationMs
	}
	if rounds != board.Totals.Rounds || tokens != board.Totals.Tokens || duration != board.Totals.DurationMs {
		t.Fatalf("series sums to rounds=%d tokens=%d duration=%d, totals are %+v",
			rounds, tokens, duration, board.Totals)
	}
}

// A runner-filtered board draws only that runner's rounds. Leaving the series
// unfiltered would make the line disagree with the KPIs above it.
func TestAggregateSeriesFollowsTheRunnerFilter(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
		event("p", "m", "", "codex", 50, "2026-12-08T16:10:00+08:00", 1000),
	})

	board, err := Aggregate(AggregateOptions{
		Dir: dir, Window: Window24h, Runner: "codex",
		Now: func() time.Time { return fixedNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	rounds := 0
	for _, slot := range board.Series {
		rounds += slot.Rounds
	}
	if rounds != 1 || rounds != board.Totals.Rounds {
		t.Fatalf("series rounds = %d, totals rounds = %d, want 1 from codex only", rounds, board.Totals.Rounds)
	}
}

// Each window gets the resolution that keeps it readable; 30d at 10 minutes
// would be 4320 points, which no phone can draw and no one reads.
func TestAggregateSeriesBucketSizePerWindow(t *testing.T) {
	cases := map[Window]int{
		Window1h:  60,
		Window24h: 600,
		Window7d:  3600,
		Window30d: 14400,
	}
	for window, want := range cases {
		if got := int(bucketSizeFor(windows[window]) / time.Second); got != want {
			t.Fatalf("window %s bucket = %ds, want %ds", window, got, want)
		}
	}
}

// The series must start at or before the cutoff and end at or after now, or a
// round inside the window would have nowhere to land. The count is therefore
// the window divided by the bucket size, rounded up.
func TestAggregateSeriesCoversTheWindow(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 10, "2026-12-08T16:30:00+08:00", 1000),
	})
	now := fixedNow(t)
	for _, window := range []Window{Window1h, Window24h, Window7d, Window30d} {
		board, err := Aggregate(AggregateOptions{Dir: dir, Window: window, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		size := time.Duration(board.BucketSeconds) * time.Second
		first := at(t, board.Series[0].At)
		last := at(t, board.Series[len(board.Series)-1].At)
		cutoff := now.Add(-windows[window])
		if first.After(cutoff) {
			t.Fatalf("window %s starts at %s, after the cutoff %s: an in-window round would be dropped",
				window, first.Format(TimeLayout), cutoff.Format(TimeLayout))
		}
		if last.Add(size).Before(now) {
			t.Fatalf("window %s ends at %s, before now %s", window, last.Add(size).Format(TimeLayout), now.Format(TimeLayout))
		}
		if want := int((now.Sub(first) + size - 1) / size); len(board.Series) != want {
			t.Fatalf("window %s has %d buckets, want %d to span %v", window, len(board.Series), want, now.Sub(first))
		}
		if len(board.Series) > 200 {
			t.Fatalf("window %s has %d buckets; the timeline must stay readable", window, len(board.Series))
		}
	}
}

// A buffered round has tokens but no window, so it contributes volume and no
// rate — the same rule a group's weighted rate follows.
func TestAggregateSeriesBufferedRoundContributesVolumeOnly(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 900, "2026-12-08T16:00:00+08:00", 0),
	})

	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window1h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	slot, ok := bucketAt(t, board, "2026-12-08T16:00:00+08:00")
	if !ok {
		t.Fatal("no bucket at 16:00")
	}
	if slot.Tokens != 900 || slot.Rounds != 1 {
		t.Fatalf("bucket = %+v, want 900 tokens in 1 round", slot)
	}
	if slot.Weighted != 0 || slot.DurationMs != 0 || slot.P50Rate != 0 {
		t.Fatalf("buffered bucket reported a rate: %+v", slot)
	}
}

// A window with no rounds still has a timeline; an empty board that serialises
// no series would make the renderer fall back to a different empty state.
func TestAggregateSeriesExistsWithoutTraffic(t *testing.T) {
	dir := t.TempDir()
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return fixedNow(t) }})
	if err != nil {
		t.Fatal(err)
	}
	if board.BucketSeconds != 600 || len(board.Series) == 0 {
		t.Fatalf("empty board series = %d buckets of %ds, want a full timeline", len(board.Series), board.BucketSeconds)
	}
}

// Only a provider+model board plots a single line, so only it carries a
// series. Emitting one for the other groupings would be 145 empty buckets in
// every response.
func TestAggregateSeriesOnlyForProviderModelGrouping(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:00:00+08:00", 1000),
	})
	for _, group := range []GroupBy{GroupByProvider, GroupByAccount} {
		board, err := Aggregate(AggregateOptions{
			Dir: dir, Window: Window24h, GroupBy: group,
			Now: func() time.Time { return fixedNow(t) },
		})
		if err != nil {
			t.Fatal(err)
		}
		if board.Series != nil || board.BucketSeconds != 0 {
			t.Fatalf("group %s carried a series (%d buckets)", group, len(board.Series))
		}
		encoded, err := json.Marshal(board)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(encoded); contains(got, `"series"`) || contains(got, `"bucketSeconds"`) {
			t.Fatalf("group %s serialised an empty series: %s", group, got)
		}
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}

// The bucket count follows the window divided by the bucket size, rounded up,
// so two edge buckets can be partial. That is a real cost, not a rounding
// artifact: the alternative — a fixed 144 for 24h — would drop the rounds that
// fall in the trimmed edge. Both facts are asserted here together so a future
// change cannot quietly choose the wrong one.
func TestAggregateSeriesEdgeBucketIsPartialNotDropped(t *testing.T) {
	dir := t.TempDir()
	// An hour before the cutoff: inside the leading partial bucket, outside the
	// nominal window. It must be dropped from the series by the window filter,
	// while a round inside the leading bucket but inside the window must stay.
	writeDay(t, dir, "2026-12-08", []Event{
		event("p", "m", "", "dsh", 100, "2026-12-08T16:07:00+08:00", 1000),
		event("p", "m", "", "dsh", 200, "2026-12-08T16:55:00+08:00", 1000),
	})

	// Three minutes past a boundary: the window starts inside the 17:00 bucket
	// a day earlier and ends inside the 17:00 bucket today, so both edges are
	// partial and the count is 145 rather than 144.
	now := at(t, "2026-12-08T17:03:00+08:00")
	board, err := Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Series) != 145 {
		t.Fatalf("series length = %d, want 145 for a window that starts and ends inside a bucket", len(board.Series))
	}
	if !board.Series[0].Partial {
		t.Fatalf("leading bucket %s is not marked partial", board.Series[0].At)
	}
	last := board.Series[len(board.Series)-1]
	if !last.Partial {
		t.Fatalf("trailing bucket %s is not marked partial", last.At)
	}
	// Every bucket's rounds and tokens still add up to the totals: nothing was
	// trimmed to make the count come out even.
	rounds, tokens := 0, 0
	for _, slot := range board.Series {
		rounds += slot.Rounds
		tokens += slot.Tokens
	}
	if rounds != board.Totals.Rounds || tokens != board.Totals.Tokens {
		t.Fatalf("series sums to %d rounds / %d tokens, totals are %d / %d; an edge bucket was dropped",
			rounds, tokens, board.Totals.Rounds, board.Totals.Tokens)
	}
	if board.Totals.Rounds != 2 {
		t.Fatalf("kept %d rounds, want both in-window rounds", board.Totals.Rounds)
	}

	// A board whose window lands exactly on a boundary has no partial edges.
	aligned := at(t, "2026-12-08T17:10:00+08:00")
	board, err = Aggregate(AggregateOptions{Dir: dir, Window: Window24h, Now: func() time.Time { return aligned }})
	if err != nil {
		t.Fatal(err)
	}
	if board.Series[0].Partial || board.Series[len(board.Series)-1].Partial {
		t.Fatalf("a boundary-aligned window should have no partial edge buckets")
	}
}
