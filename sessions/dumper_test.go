package sessions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// dumpRoot makes a temp dump root.
func dumpRoot(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// newTestDumper builds a dumper whose whitelist holds just the given users.
func newTestDumper(t *testing.T, dir string, users ...string) *Dumper {
	t.Helper()
	whitelist := make(map[string]bool, len(users))
	for _, user := range users {
		whitelist[user] = true
	}
	dumper := New(Options{Dir: dir, UsersWhitelist: whitelist})
	if dumper == nil {
		t.Fatal("dumper is nil")
	}
	t.Cleanup(func() { _ = dumper.Close() })
	return dumper
}

// readLines decodes every line of a journal.
func readLines(t *testing.T, path string) []line {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	records := make([]line, 0, 16)
	for _, raw := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var record line
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			t.Fatalf("decode %q: %v", raw, err)
		}
		records = append(records, record)
	}
	return records
}

// countMessages counts the message lines of a journal.
func countMessages(records []line) int {
	count := 0
	for _, record := range records {
		if record.Kind == KindMessage {
			count++
		}
	}
	return count
}

// journalPathFor returns the journal path a dumper writes for a session.
func journalPathFor(dir, user, session string) string {
	return resolveJournalPath(dir, user, session, "")
}

// responsesRequest builds a Responses request with the given user/assistant
// turns, alternating from a user turn.
func responsesRequest(instructions string, texts ...string) map[string]any {
	items := make([]any, 0, len(texts))
	for index, text := range texts {
		role := "user"
		if index%2 == 1 {
			role = "assistant"
		}
		items = append(items, map[string]any{
			"type":    "message",
			"role":    role,
			"content": []any{map[string]any{"type": "input_text", "text": text}},
		})
	}
	request := map[string]any{"model": "m", "input": items}
	if instructions != "" {
		request["instructions"] = instructions
	}
	return request
}

// roundTrip runs one request/response through a dumper and returns the round.
func roundTrip(t *testing.T, dumper *Dumper, user, session, protocol string, request map[string]any, body []byte, response []byte, at time.Time) *Round {
	t.Helper()
	round := dumper.Begin(user, session, protocol, request, body, at)
	if round == nil {
		return nil
	}
	round.NoteStatus(200)
	round.WriteResponse(response)
	round.Finish()
	return round
}

func TestDumperSkipsRequestsWithoutASessionID(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")

	for _, session := range []string{"", "   "} {
		if round := dumper.Begin("alice", session, ProtocolResponses, responsesRequest("", "hi"), []byte(`{}`), time.Now()); round != nil {
			t.Fatalf("session %q: round = %+v, want nil", session, round)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("dump root has %d entries, want none", len(entries))
	}
}

func TestDumperHonoursTheWhitelist(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")

	if round := dumper.Begin("bob", "ses_1", ProtocolResponses, responsesRequest("", "hi"), nil, time.Now()); round != nil {
		t.Fatal("bob is not whitelisted but got a round")
	}
	if round := dumper.Begin("alice", "ses_1", ProtocolResponses, responsesRequest("", "hi"), nil, time.Now()); round == nil {
		t.Fatal("alice is whitelisted but got no round")
	}
	if _, err := os.Stat(filepath.Join(dir, "bob")); !os.IsNotExist(err) {
		t.Fatalf("bob directory exists: %v", err)
	}
}

// The default-user fallback is reachable only when a policy names it; this test
// keeps the capability alive so a later admission change does not find it gone.
func TestDumperFallsBackToDefaultUser(t *testing.T) {
	t.Run("whitelist omits default", func(t *testing.T) {
		dir := dumpRoot(t)
		dumper := newTestDumper(t, dir, "alice")
		if round := dumper.Begin("", "ses_1", ProtocolResponses, responsesRequest("", "hi"), nil, time.Now()); round != nil {
			t.Fatal("empty user got a round although default is not whitelisted")
		}
		if _, err := os.Stat(filepath.Join(dir, DefaultUser)); !os.IsNotExist(err) {
			t.Fatalf("default directory exists: %v", err)
		}
	})

	t.Run("whitelist names default", func(t *testing.T) {
		dir := dumpRoot(t)
		dumper := newTestDumper(t, dir, DefaultUser)
		round := dumper.Begin("", "ses_1", ProtocolResponses, responsesRequest("", "hi"), nil, time.Now())
		if round == nil {
			t.Fatal("empty user got no round although default is whitelisted")
		}
		if round.User() != DefaultUser {
			t.Fatalf("user = %q, want %q", round.User(), DefaultUser)
		}
	})

	t.Run("wildcard covers default", func(t *testing.T) {
		dir := dumpRoot(t)
		dumper := newTestDumper(t, dir, WildcardUser)
		for _, user := range []string{"", "alice", "bob"} {
			if !dumper.Allowed(userKey(user)) {
				t.Fatalf("wildcard does not allow %q", user)
			}
		}
	})
}

func TestDumperWritesOnlyTheNewTail(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// Turn 1: one user message, one assistant answer.
	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses,
		responsesRequest("be brief", "hello"),
		[]byte(`{"model":"m"}`),
		[]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi there\"}]}}\n\n"),
		at)

	path := journalPathFor(dir, "alice", "ses_1")
	first := readLines(t, path)
	if got := countMessages(first); got != 2 {
		t.Fatalf("after turn 1: %d messages, want 2 (%+v)", got, first)
	}

	// Turn 2 re-sends both messages and adds one user turn plus its answer.
	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses,
		responsesRequest("be brief", "hello", "hi there", "second question"),
		[]byte(`{"model":"m"}`),
		[]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"second answer\"}]}}\n\n"),
		at.Add(time.Minute))

	records := readLines(t, path)
	if got := countMessages(records); got != 4 {
		t.Fatalf("after turn 2: %d messages, want 4 (the echo must not be re-appended):\n%s", got, dumpRecords(records))
	}
	for _, record := range records {
		if record.Kind == KindRewind {
			t.Fatalf("unexpected rewind: %+v", record)
		}
	}
	seqs := messageSeqs(records)
	for index, seq := range seqs {
		if seq != index {
			t.Fatalf("seqs = %v, want 0..%d", seqs, len(seqs)-1)
		}
	}
}

// dumpRecords renders a journal for a failure message.
func dumpRecords(records []line) string {
	var out strings.Builder
	for _, record := range records {
		encoded, _ := record.encode()
		out.Write(encoded)
	}
	return out.String()
}

// messageSeqs returns the seq of each message line in order.
func messageSeqs(records []line) []int {
	seqs := make([]int, 0, len(records))
	for _, record := range records {
		if record.Kind == KindMessage && record.Seq != nil {
			seqs = append(seqs, *record.Seq)
		}
	}
	return seqs
}

func TestDumperRecordsRewindWhenHistoryShrinks(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses,
		responsesRequest("", "a", "b", "c", "d"), nil, nil, at)
	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses,
		responsesRequest("", "a"), nil, nil, at.Add(time.Minute))

	records := readLines(t, journalPathFor(dir, "alice", "ses_1"))
	var rewind *line
	for index, record := range records {
		if record.Kind == KindRewind {
			rewind = &records[index]
		}
	}
	if rewind == nil {
		t.Fatalf("no rewind line: %s", dumpRecords(records))
	}
	if rewind.Common == nil || *rewind.Common != 1 {
		t.Fatalf("common = %v, want 1", rewind.Common)
	}
	if rewind.PrevLen == nil || *rewind.PrevLen != 4 {
		t.Fatalf("prevLen = %v, want 4", rewind.PrevLen)
	}
	if rewind.Reason != "history-rewritten" {
		t.Fatalf("reason = %q", rewind.Reason)
	}
	// The old lines stay: the journal is an audit record, not a mirror. The
	// shrunken request ([a]) was already stored, so nothing new is appended.
	if got := countMessages(records); got != 4 {
		t.Fatalf("%d messages, want 4 (all four kept, nothing new)", got)
	}
}

func TestDumperRecordsRewindOnDivergence(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses, responsesRequest("", "a", "b", "c"), nil, nil, at)
	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses, responsesRequest("", "a", "X", "c"), nil, nil, at.Add(time.Minute))

	records := readLines(t, journalPathFor(dir, "alice", "ses_1"))
	var rewind *line
	for index, record := range records {
		if record.Kind == KindRewind {
			rewind = &records[index]
		}
	}
	if rewind == nil || rewind.Common == nil || *rewind.Common != 1 {
		t.Fatalf("rewind = %+v, want common 1:\n%s", rewind, dumpRecords(records))
	}
	// Two new messages (X, c) are appended after the rewind.
	if got := countMessages(records); got != 5 {
		t.Fatalf("%d messages, want 5", got)
	}
}

// An ordinary turn leaves the answer the client has not echoed back yet at the
// end of the journal. That is not tampering, and saying so keeps a real rewrite
// visible instead of crying wolf every turn.
func TestDumperNamesAnUnansweredAnswerInsteadOfAReplay(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// Turn 1 stores the question and writes an answer from the response.
	roundTrip(t, dumper, "alice", "ses_pending", ProtocolResponses,
		responsesRequest("", "question"),
		nil,
		[]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"answer\"}]}}\n\n"),
		at)
	// Turn 2 sends the next question without echoing that answer.
	roundTrip(t, dumper, "alice", "ses_pending", ProtocolResponses,
		responsesRequest("", "question", "next question"),
		nil, nil, at.Add(time.Minute))

	records := readLines(t, journalPathFor(dir, "alice", "ses_pending"))
	reasons := rewindReasons(records)
	if len(reasons) != 1 || reasons[0] != rewindPending {
		t.Fatalf("rewind reasons = %v, want exactly one %q\n%s", reasons, rewindPending, dumpRecords(records))
	}
	// The unanswered answer was not echoed, so the new question is the only
	// thing appended from this request.
	if got := countMessages(records); got != 3 {
		t.Fatalf("%d messages, want 3 (question, answer, next question)", got)
	}
}

// Dropping a turn the client had already sent is a rewrite: the record must say
// so, or an auditor would read a truncated conversation as complete.
func TestDumperDistinguishesARewriteFromAPendingAnswer(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// Three client turns are stored, so nothing past the prefix is ours.
	roundTrip(t, dumper, "alice", "ses_rewrite", ProtocolResponses,
		responsesRequest("", "one", "two", "three"), nil, nil, at)
	// The client then sends a history that drops the last of them.
	roundTrip(t, dumper, "alice", "ses_rewrite", ProtocolResponses,
		responsesRequest("", "one", "two"), nil, nil, at.Add(time.Minute))

	records := readLines(t, journalPathFor(dir, "alice", "ses_rewrite"))
	reasons := rewindReasons(records)
	if len(reasons) != 1 || reasons[0] != rewindHistory {
		t.Fatalf("rewind reasons = %v, want exactly one %q\n%s", reasons, rewindHistory, dumpRecords(records))
	}
}

// rewindReasons lists the reason of every rewind line.
func rewindReasons(records []line) []string {
	reasons := make([]string, 0, 2)
	for _, record := range records {
		if record.Kind == KindRewind {
			reasons = append(reasons, record.Reason)
		}
	}
	return reasons
}

func TestDumperTreatsContinuationAsPureDelta(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses, responsesRequest("", "a", "b"), nil, nil, at)

	// A continuation carries only the new turn and a previous_response_id.
	continuation := responsesRequest("", "c")
	continuation["previous_response_id"] = "resp_123"
	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses, continuation, nil, nil, at.Add(time.Minute))

	records := readLines(t, journalPathFor(dir, "alice", "ses_1"))
	if got := countMessages(records); got != 3 {
		t.Fatalf("%d messages, want 3:\n%s", got, dumpRecords(records))
	}
	found := false
	for _, record := range records {
		if record.Kind == KindRewind && record.Reason == "continuation" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no continuation rewind:\n%s", dumpRecords(records))
	}
}

// A restart must not re-dump history: a new dumper pointed at the same root
// rebuilds its alignment state from the journal.
func TestDumperRebuildsPrevFromTheJournal(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_1", ProtocolResponses,
		responsesRequest("sys", "hello"),
		nil,
		[]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}}\n\n"),
		at)
	_ = dumper.Close()

	restarted := newTestDumper(t, dir, "alice")
	// The client re-sends the whole conversation: nothing is new.
	roundTrip(t, restarted, "alice", "ses_1", ProtocolResponses,
		responsesRequest("sys", "hello", "hi"),
		nil,
		[]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}}\n\n"),
		at.Add(time.Minute))

	records := readLines(t, journalPathFor(dir, "alice", "ses_1"))
	// The request echoed two messages that are already stored, so the restart
	// appended nothing from it; only this round's own assistant turn is new.
	if got := countMessages(records); got != 3 {
		t.Fatalf("%d messages, want 3 (echo not re-appended):\n%s", got, dumpRecords(records))
	}
	users := 0
	for _, record := range records {
		if record.Kind == KindMessage && record.Message != nil && record.Message.Role == "user" {
			users++
		}
	}
	if users != 1 {
		t.Fatalf("%d user messages, want 1 (the echo was re-dumped):\n%s", users, dumpRecords(records))
	}
}

func TestDumperSerializesConcurrentRoundsOfOneSession(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// Each goroutine sends a distinct single-turn session of its own, plus they
	// share one session to prove the seq stays dense.
	var wait sync.WaitGroup
	for index := 0; index < 8; index++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			request := responsesRequest("", "parallel-"+string(rune('a'+index)))
			round := dumper.Begin("alice", "ses_shared", ProtocolResponses, request, nil, at)
			round.NoteStatus(200)
			round.Finish()
		}(index)
	}
	wait.Wait()

	records := readLines(t, journalPathFor(dir, "alice", "ses_shared"))
	seqs := messageSeqs(records)
	if len(seqs) != 8 {
		t.Fatalf("%d messages, want 8:\n%s", len(seqs), dumpRecords(records))
	}
	for index, seq := range seqs {
		if seq != index {
			t.Fatalf("seqs = %v, want 0..7", seqs)
		}
	}
}

func TestDumperAppliesCapsWhenConfigured(t *testing.T) {
	dir := dumpRoot(t)
	dumper := New(Options{
		Dir:             dir,
		UsersWhitelist:  map[string]bool{"alice": true},
		MaxMessageBytes: 16,
		MaxSessionBytes: 512,
	})
	defer dumper.Close()
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	long := strings.Repeat("x", 200)
	round := dumper.Begin("alice", "ses_cap", ProtocolResponses, responsesRequest("", long), nil, at)
	round.Finish()

	records := readLines(t, journalPathFor(dir, "alice", "ses_cap"))
	if len(records) == 0 {
		t.Fatal("no lines written")
	}
	truncated := false
	for _, record := range records {
		if record.Kind == KindMessage && record.Truncated {
			truncated = true
			if record.Message == nil || len(record.Message.Parts[0].Text) > 16 {
				t.Fatalf("clamped message = %+v", record.Message)
			}
		}
	}
	if !truncated {
		t.Fatalf("no truncated message:\n%s", dumpRecords(records))
	}

	// Push the journal past maxSessionBytes so the capped sentinel appears.
	for index := 0; index < 40; index++ {
		more := dumper.Begin("alice", "ses_cap", ProtocolResponses, responsesRequest("", long+string(rune('a'+index))), nil, at.Add(time.Duration(index)*time.Second))
		more.Finish()
	}
	records = readLines(t, journalPathFor(dir, "alice", "ses_cap"))
	capped := false
	for _, record := range records {
		if record.Kind == KindCapped {
			capped = true
		}
	}
	if !capped {
		t.Fatalf("no capped sentinel after exceeding maxSessionBytes:\n%s", dumpRecords(records)[:400])
	}
}

// With no caps configured, an oversized message is stored whole: the default is
// to keep the audit complete until real data says otherwise.
func TestDumperWritesUnlimitedWhenCapsAreZero(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	long := strings.Repeat("y", 4096)
	for index := 0; index < 8; index++ {
		round := dumper.Begin("alice", "ses_big", ProtocolResponses, responsesRequest("", long+string(rune('a'+index))), nil, at.Add(time.Duration(index)*time.Second))
		round.Finish()
	}
	records := readLines(t, journalPathFor(dir, "alice", "ses_big"))
	for _, record := range records {
		if record.Kind == KindMessage && record.Truncated {
			t.Fatalf("message truncated although no cap is configured: %+v", record)
		}
		if record.Kind == KindCapped {
			t.Fatalf("session capped although no cap is configured")
		}
	}
	if got := countMessages(records); got != 8 {
		t.Fatalf("%d messages, want 8", got)
	}
}

func TestSanitizePathSegment(t *testing.T) {
	// A segment must stay one component, must never climb, and must stay
	// distinct from the ids it rewrote. Untouched ids are returned verbatim so
	// the layout stays readable.
	unchanged := map[string]string{
		"xhw404-cq":             "xhw404-cq",
		"session-5ffa37d6-160c": "session-5ffa37d6-160c",
		"ses_1":                 "ses_1",
	}
	for input, want := range unchanged {
		if got := segment(input); got != want {
			t.Fatalf("segment(%q) = %q, want %q", input, got, want)
		}
	}
	hostile := []string{
		"../../etc/passwd",
		"a/b",
		"..hidden",
		"...",
		"",
		"   ",
		"a\\b",
		".",
		"..",
	}
	for _, input := range hostile {
		got := segment(input)
		if got == "" {
			t.Fatalf("segment(%q) is empty", input)
		}
		if strings.ContainsAny(got, `/\`) {
			t.Fatalf("segment(%q) = %q still holds a separator", input, got)
		}
		if got == "." || got == ".." {
			t.Fatalf("segment(%q) = %q climbs a directory", input, got)
		}
		if strings.HasPrefix(got, ".") {
			t.Fatalf("segment(%q) = %q starts with a dot", input, got)
		}
	}
}

// The resolved journal path must stay inside the dump root for any header value,
// which is the property that matters: the value decides where a file is written.
func TestResolveJournalPathStaysInsideTheRoot(t *testing.T) {
	root := t.TempDir()
	sessions := []struct{ user, session string }{
		{"alice", "ses_1"},
		{"../../etc", "passwd"},
		{"alice", "../../../../tmp/escape"},
		{".", ".."},
		{"", ""},
		{"a/b", "c/d"},
	}
	for _, pair := range sessions {
		path := resolveJournalPath(root, pair.user, pair.session, "")
		relative, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatal(err)
		}
		if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			t.Fatalf("user %q session %q resolved outside the root: %s", pair.user, pair.session, path)
		}
		if filepath.IsAbs(relative) {
			t.Fatalf("user %q session %q resolved to an absolute path outside: %s", pair.user, pair.session, path)
		}
	}
}

func TestSanitizePathSegmentKeepsLongValuesDistinct(t *testing.T) {
	long := strings.Repeat("a", 200)
	first := segment(long + "1")
	second := segment(long + "2")
	if first == second {
		t.Fatalf("two long ids collapsed onto %q", first)
	}
	for _, value := range []string{first, second} {
		if len(value) > 128 {
			t.Fatalf("segment %q is not shortened", value)
		}
	}
}

func TestDumperWritesNothingForAnUnwritableRoot(t *testing.T) {
	dir := filepath.Join(dumpRoot(t), "blocked")
	if err := os.MkdirAll(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)

	dumper := New(Options{Dir: dir, UsersWhitelist: map[string]bool{"alice": true}})
	defer dumper.Close()
	round := dumper.Begin("alice", "ses_1", ProtocolResponses, responsesRequest("", "hi"), nil, time.Now())
	if round == nil {
		t.Fatal("round is nil")
	}
	// The write fails; the caller must not panic and the process must keep going.
	round.Finish()
}
