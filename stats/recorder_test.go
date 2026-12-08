package stats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixedNow is the instant every test reasons about. It carries a fixed +08:00
// offset so assertions never depend on the host zone.
func fixedNow(t *testing.T) time.Time {
	t.Helper()
	at, err := time.Parse(TimeLayout, "2026-12-08T17:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestRecorderWritesOneJSONLinePerEvent(t *testing.T) {
	dir := t.TempDir()
	recorder := NewRecorder(Options{Dir: dir, FlushEvery: 5 * time.Millisecond, SyncEvery: 20 * time.Millisecond, Now: func() time.Time { return fixedNow(t) }})
	defer recorder.Close()

	recorder.Record(Event{
		Provider: "commandcode", Model: "deepseek/deepseek-v4.1-flash-from-dsh",
		Account: "xhd2015", AgentRunner: "dsh", SessionID: "ses_abc123",
		Token: Token{Count: 1843, CountSource: CountFromUsage, FirstAt: "2026-12-08T16:55:19+08:00", LastAt: "2026-12-08T16:55:21+08:00", DurationMs: 2400},
	})
	recorder.Record(Event{Provider: "codex", Model: "gpt-6-astra", Token: Token{Count: 12, CountSource: CountFromEvents, FirstAt: "2026-12-08T16:56:00+08:00", LastAt: "2026-12-08T16:56:01+08:00", DurationMs: 1000}})

	path := filepath.Join(dir, "stats-2026-12-08.jsonl")
	waitForLines(t, path, 2)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	var first Event
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if first.Provider != "commandcode" || first.Account != "xhd2015" || first.AgentRunner != "dsh" || first.SessionID != "ses_abc123" {
		t.Fatalf("event = %+v", first)
	}
	if first.Token.Count != 1843 || first.Token.DurationMs != 2400 {
		t.Fatalf("token = %+v", first.Token)
	}
	// The offset must survive: an event written at +08:00 must not become Z.
	if !strings.HasSuffix(first.Token.FirstAt, "+08:00") {
		t.Fatalf("firstAt = %q, want a local offset", first.Token.FirstAt)
	}
	// Optional fields must be omitted rather than written empty.
	if strings.Contains(lines[1], `"account"`) || strings.Contains(lines[1], `"agent-runner"`) {
		t.Fatalf("second line kept empty optional fields: %s", lines[1])
	}
}

func TestRecorderKeepsOneFilePerDay(t *testing.T) {
	dir := t.TempDir()
	day := fixedNow(t)
	recorder := NewRecorder(Options{Dir: dir, FlushEvery: 5 * time.Millisecond, SyncEvery: 10 * time.Millisecond, Now: func() time.Time { return day }})
	defer recorder.Close()

	recorder.Record(Event{Provider: "p", Model: "m", Token: Token{Count: 1, FirstAt: "2026-12-08T10:00:00+08:00", LastAt: "2026-12-08T10:00:01+08:00", DurationMs: 1000}})
	waitForLines(t, filepath.Join(dir, "stats-2026-12-08.jsonl"), 1)

	day = day.AddDate(0, 0, 1)
	recorder.Record(Event{Provider: "p", Model: "m", Token: Token{Count: 1, FirstAt: "2026-12-09T09:00:00+08:00", LastAt: "2026-12-09T09:00:01+08:00", DurationMs: 1000}})
	waitForLines(t, filepath.Join(dir, "stats-2026-12-09.jsonl"), 1)
}

func TestRecorderDropsWhenQueueIsFull(t *testing.T) {
	// A recorder whose writer never runs (no Close, no reads) fills its queue.
	recorder := NewRecorder(Options{Dir: t.TempDir(), QueueSize: 1, FlushEvery: time.Hour, SyncEvery: time.Hour, Now: func() time.Time { return fixedNow(t) }})
	defer recorder.Close()
	for i := 0; i < 50; i++ {
		recorder.Record(Event{Provider: "p", Model: "m", Token: Token{Count: 1}})
	}
	if recorder.Dropped() == 0 {
		t.Fatal("expected the full queue to drop events")
	}
	if recorder.Written()+recorder.Dropped() > 50 {
		t.Fatalf("written(%d)+dropped(%d) exceeds recorded events", recorder.Written(), recorder.Dropped())
	}
}

func TestRecorderCloseDrainsQueue(t *testing.T) {
	dir := t.TempDir()
	recorder := NewRecorder(Options{Dir: dir, FlushEvery: time.Hour, SyncEvery: time.Hour, Now: func() time.Time { return fixedNow(t) }})
	for i := 0; i < 5; i++ {
		recorder.Record(Event{Provider: "p", Model: "m", Token: Token{Count: i + 1, FirstAt: "2026-12-08T10:00:00+08:00", LastAt: "2026-12-08T10:00:01+08:00", DurationMs: 1000}})
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "stats-2026-12-08.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimSpace(string(data)), "\n") + 1; got != 5 {
		t.Fatalf("lines = %d, want 5", got)
	}
	// A closed recorder must accept writes without panicking.
	recorder.Record(Event{Provider: "p", Model: "m"})
}

func TestExpandPathRejectsEmpty(t *testing.T) {
	if _, err := expandPath("   "); err == nil {
		t.Fatal("expected an error for an empty path")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	got, err := expandPath("~/stats")
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(home, "stats") {
		t.Fatalf("expandPath = %q", got)
	}
}

// waitForLines polls path until it has at least want newline-terminated lines.
func waitForLines(t *testing.T, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && strings.Count(string(data), "\n") >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	data, _ := os.ReadFile(path)
	t.Fatalf("%s has %d lines, want %d: %q", path, strings.Count(string(data), "\n"), want, string(data))
}
