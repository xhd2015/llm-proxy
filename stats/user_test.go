package stats

import (
	"testing"
	"time"
)

// userEvent is event() with an identity attached. It exists so the by-user
// tests read as "this user made this round" instead of as a struct literal.
func userEvent(provider, model, user string, count int, firstAt string, durationMs int64) Event {
	e := event(provider, model, "", "dsh", count, firstAt, durationMs)
	e.User = user
	return e
}

// userBoard aggregates one day and fails on error.
func userBoard(t *testing.T, dir string, groupBy GroupBy) Board {
	t.Helper()
	board, err := Aggregate(AggregateOptions{
		Dir:     dir,
		Window:  Window24h,
		GroupBy: groupBy,
		Now:     func() time.Time { return fixedNow(t) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return board
}

// userRows indexes the board's by-user table by name.
func userRows(board Board) map[string]UserRow {
	out := map[string]UserRow{}
	for _, row := range board.Users {
		out[row.User] = row
	}
	return out
}

func TestAggregateGroupsByUser(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		userEvent("p", "m", "alice", 100, "2026-12-08T16:00:00+08:00", 1000),
		userEvent("p", "m", "alice", 50, "2026-12-08T16:01:00+08:00", 1000),
		userEvent("p", "m", "bob", 300, "2026-12-08T16:02:00+08:00", 1000),
		// Two signed-out rounds must collapse into one row, not two.
		userEvent("p", "m", "", 10, "2026-12-08T16:03:00+08:00", 1000),
		userEvent("p", "m", "", 20, "2026-12-08T16:04:00+08:00", 1000),
	})

	board := userBoard(t, dir, GroupByUser)

	if len(board.Users) != 3 {
		t.Fatalf("users = %d (%+v), want alice, bob, %s", len(board.Users), board.Users, UnattributedUser)
	}
	rows := userRows(board)
	if got := rows["alice"]; got.Rounds != 2 || got.Tokens != 150 {
		t.Fatalf("alice = %+v, want 2 rounds / 150 tokens", got)
	}
	if got := rows["bob"]; got.Rounds != 1 || got.Tokens != 300 {
		t.Fatalf("bob = %+v, want 1 round / 300 tokens", got)
	}
	if got := rows[UnattributedUser]; got.Rounds != 2 || got.Tokens != 30 {
		t.Fatalf("%s = %+v, want 2 rounds / 30 tokens", UnattributedUser, got)
	}

	// The table is only honest if it reconciles with the KPI beside it.
	total := 0
	for _, row := range board.Users {
		total += row.Rounds
	}
	if total != board.Totals.Rounds {
		t.Fatalf("user rows sum to %d rounds, totals say %d", total, board.Totals.Rounds)
	}
}

func TestAggregateUserRowIsNotSplitByProvider(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		userEvent("ais-openai", "m1", "alice", 100, "2026-12-08T16:00:00+08:00", 1000),
		userEvent("opencode", "m2", "alice", 200, "2026-12-08T16:01:00+08:00", 1000),
	})

	board := userBoard(t, dir, GroupByUser)

	if len(board.Users) != 1 {
		t.Fatalf("users = %d (%+v), want one row for alice across both providers", len(board.Users), board.Users)
	}
	row := board.Users[0]
	if row.User != "alice" || row.Rounds != 2 || row.Tokens != 300 {
		t.Fatalf("row = %+v, want one alice row of 2 rounds / 300 tokens", row)
	}
	if len(row.Providers) != 2 {
		t.Fatalf("providers = %v, want both", row.Providers)
	}
}

func TestAggregateCountsAttributedRounds(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		userEvent("p", "m", "alice", 1, "2026-12-08T16:00:00+08:00", 1000),
		userEvent("p", "m", "bob", 1, "2026-12-08T16:01:00+08:00", 1000),
		userEvent("p", "m", "", 1, "2026-12-08T16:02:00+08:00", 1000),
		userEvent("p", "m", "", 1, "2026-12-08T16:03:00+08:00", 1000),
		userEvent("p", "m", "", 1, "2026-12-08T16:04:00+08:00", 1000),
	})

	board := userBoard(t, dir, GroupByProviderModel)

	if board.Attributed != 2 {
		t.Fatalf("attributed = %d, want 2", board.Attributed)
	}
	if board.Totals.Rounds != 5 {
		t.Fatalf("rounds = %d, want 5", board.Totals.Rounds)
	}
	// The count is independent of the grouping: a provider-model board still
	// reports who signed.
	if len(board.Users) != 3 {
		t.Fatalf("users = %d, want alice, bob and %s", len(board.Users), UnattributedUser)
	}
}

func TestAggregateAttributedIsZeroWithoutIdentities(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		userEvent("p", "m", "", 10, "2026-12-08T16:00:00+08:00", 1000),
	})

	board := userBoard(t, dir, GroupByUser)

	if board.Attributed != 0 {
		t.Fatalf("attributed = %d, want 0", board.Attributed)
	}
	if len(board.Users) != 1 || board.Users[0].User != UnattributedUser {
		t.Fatalf("users = %+v, want a single %s row", board.Users, UnattributedUser)
	}
}

func TestAggregatePinsUnattributedUserLast(t *testing.T) {
	dir := t.TempDir()
	// The signed-out majority would sort first on tokens alone; it must not.
	writeDay(t, dir, "2026-12-08", []Event{
		userEvent("p", "m", "alice", 10, "2026-12-08T16:00:00+08:00", 1000),
		userEvent("p", "m", "", 900, "2026-12-08T16:01:00+08:00", 1000),
		userEvent("p", "m", "bob", 50, "2026-12-08T16:02:00+08:00", 1000),
	})

	board := userBoard(t, dir, GroupByUser)

	if len(board.Users) != 3 {
		t.Fatalf("users = %d, want 3", len(board.Users))
	}
	last := board.Users[len(board.Users)-1]
	if last.User != UnattributedUser {
		t.Fatalf("last row = %q, want %s pinned last", last.User, UnattributedUser)
	}
	// The named rows are still ordered by size among themselves.
	if board.Users[0].User != "bob" || board.Users[1].User != "alice" {
		t.Fatalf("named rows = %q, %q, want bob then alice", board.Users[0].User, board.Users[1].User)
	}
}

func TestAggregateUserRowCountsSessionsAndProviders(t *testing.T) {
	dir := t.TempDir()
	first := userEvent("ais-openai", "m1", "alice", 10, "2026-12-08T16:00:00+08:00", 1000)
	first.SessionID = "ses_1"
	second := userEvent("opencode", "m2", "alice", 10, "2026-12-08T16:01:00+08:00", 1000)
	second.SessionID = "ses_2"
	third := userEvent("opencode", "m2", "alice", 10, "2026-12-08T16:02:00+08:00", 1000)
	third.SessionID = "ses_2"

	writeDay(t, dir, "2026-12-08", []Event{first, second, third})
	board := userBoard(t, dir, GroupByUser)

	if len(board.Users) != 1 {
		t.Fatalf("users = %d, want 1", len(board.Users))
	}
	row := board.Users[0]
	if row.Sessions != 2 {
		t.Fatalf("sessions = %d, want 2 (ses_1 and ses_2)", row.Sessions)
	}
	if len(row.Providers) != 2 {
		t.Fatalf("providers = %v, want 2", row.Providers)
	}
}

func TestAggregateUserRowsCarryLatencyAndRates(t *testing.T) {
	dir := t.TempDir()
	fast := userEvent("p", "m", "alice", 1000, "2026-12-08T16:00:00+08:00", 1000)
	fast.Token.FirstTokenMs = 200
	slow := userEvent("p", "m", "alice", 1000, "2026-12-08T16:01:00+08:00", 4000)
	slow.Token.FirstTokenMs = 800

	writeDay(t, dir, "2026-12-08", []Event{fast, slow})
	board := userBoard(t, dir, GroupByUser)

	row := userBoard(t, dir, GroupByUser).Users[0]
	// Σcount ÷ Σduration = 2000 tokens over 5s.
	if got := row.Weighted; got < 399 || got > 401 {
		t.Fatalf("weighted = %.1f, want 400", got)
	}
	if row.FirstTokenP50 <= 0 || row.FirstTokenP95 <= 0 {
		t.Fatalf("first-token percentiles = %v/%v, want measured waits", row.FirstTokenP50, row.FirstTokenP95)
	}
	if row.Streaming != 2 {
		t.Fatalf("streaming = %d, want 2", row.Streaming)
	}
	_ = board
}

func TestAggregateUserGroupingHasNoSeries(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		userEvent("p", "m", "alice", 10, "2026-12-08T16:00:00+08:00", 1000),
	})

	board := userBoard(t, dir, GroupByUser)

	// Same rule as the provider and account groupings: a timeline needs a
	// single line to plot, and a per-user split has one line per user.
	if len(board.Series) != 0 || board.BucketSeconds != 0 {
		t.Fatalf("series = %d buckets @ %ds, want none", len(board.Series), board.BucketSeconds)
	}
}

func TestAggregateModelRowNamesItsUsers(t *testing.T) {
	dir := t.TempDir()
	writeDay(t, dir, "2026-12-08", []Event{
		userEvent("p", "m", "alice", 10, "2026-12-08T16:00:00+08:00", 1000),
		userEvent("p", "m", "bob", 10, "2026-12-08T16:01:00+08:00", 1000),
		userEvent("p", "m", "", 10, "2026-12-08T16:02:00+08:00", 1000),
	})

	board := userBoard(t, dir, GroupByProviderModel)

	if len(board.Groups) != 1 || len(board.Groups[0].Rows) != 1 {
		t.Fatalf("groups = %+v, want one model row", board.Groups)
	}
	row := board.Groups[0].Rows[0]
	want := []string{UnattributedUser, "alice", "bob"}
	if len(row.Users) != len(want) {
		t.Fatalf("users = %v, want %v", row.Users, want)
	}
	for index, name := range want {
		if row.Users[index] != name {
			t.Fatalf("users = %v, want %v (sorted)", row.Users, want)
		}
	}
}

func TestParseGroupByAcceptsUser(t *testing.T) {
	got, err := ParseGroupBy("user")
	if err != nil {
		t.Fatalf("ParseGroupBy(user) = %v", err)
	}
	if got != GroupByUser {
		t.Fatalf("groupBy = %q, want %q", got, GroupByUser)
	}

	// A near-miss is still refused rather than silently defaulted.
	if _, err := ParseGroupBy("users"); err == nil {
		t.Fatal("ParseGroupBy(users) should be refused")
	} else if !contains(err.Error(), "user") {
		t.Fatalf("error %q should name the accepted value", err)
	}
}
