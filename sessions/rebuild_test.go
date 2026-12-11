package sessions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The dump stores each message once. Rebuilding must therefore recover every
// round's full request from the journal, which is what makes it acceptable to
// drop the per-round request copy.
func TestRebuildRecoversEveryRoundsRequest(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// Turn 1 sends one message, turn 2 re-sends it plus a new one.
	roundTrip(t, dumper, "alice", "ses_rebuild", ProtocolResponses,
		responsesRequest("be brief", "question one"), nil, nil, at)
	roundTrip(t, dumper, "alice", "ses_rebuild", ProtocolResponses,
		responsesRequest("be brief", "question one", "question two"), nil, nil, at.Add(time.Minute))

	requests, err := Rebuild(journalPathFor(dir, "alice", "ses_rebuild"))
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("%d rounds, want 2", len(requests))
	}
	if len(requests[0].Messages) != 1 {
		t.Fatalf("round 1 has %d messages, want 1", len(requests[0].Messages))
	}
	// Round 2's request is the whole history: that is what the client sent, even
	// though only one message was appended to the journal.
	if len(requests[1].Messages) != 2 {
		t.Fatalf("round 2 has %d messages, want 2", len(requests[1].Messages))
	}
	if requests[1].Instructions != "be brief" {
		t.Fatalf("instructions = %q", requests[1].Instructions)
	}

	// The rebuilt body must be a request a reader could send.
	body, err := requests[1].Body("input")
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Instructions string `json:"instructions"`
		Input        []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("rebuilt body is not JSON: %v", err)
	}
	if decoded.Instructions != "be brief" {
		t.Fatalf("rebuilt instructions = %q", decoded.Instructions)
	}
	if len(decoded.Input) != 2 {
		t.Fatalf("rebuilt input has %d items, want 2: %s", len(decoded.Input), body)
	}
	if decoded.Input[1].Content[0].Text != "question two" {
		t.Fatalf("rebuilt last text = %q: %s", decoded.Input[1].Content[0].Text, body)
	}
}

// An image must be recoverable in full from the journal alone, with no request
// copy on disk.
func TestRebuildRecoversInlineImageBytes(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	const marker = "SEVMTE9fQVVESVRfSU1BR0U="
	request := map[string]any{
		"model": "m",
		"input": []any{map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": "what is this"},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + marker},
			},
		}},
	}
	round := dumper.Begin("alice", "ses_img", ProtocolResponses, request, nil, at)
	round.Finish()

	requests, err := Rebuild(journalPathFor(dir, "alice", "ses_img"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := requests[0].Body("input")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), marker) {
		t.Fatalf("the image payload is not recoverable:\n%s", body)
	}
	if !strings.Contains(string(body), "input_image") {
		t.Fatalf("the image item's own shape was lost:\n%s", body)
	}
}

// A field the proxy does not model must come back in the rebuilt body.
func TestRebuildRecoversUnknownFields(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	request := map[string]any{
		"model":             "m",
		"store":             false,
		"safety_identifier": "audit-marker",
		"input": []any{map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": "hi"}},
		}},
	}
	round := dumper.Begin("alice", "ses_unknown", ProtocolResponses, request, nil, at)
	round.Finish()

	requests, err := Rebuild(journalPathFor(dir, "alice", "ses_unknown"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := requests[0].Body("input")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "audit-marker") {
		t.Fatalf("safety_identifier is not recoverable:\n%s", body)
	}
	if !strings.Contains(string(body), `"store":false`) {
		t.Fatalf("store=false is not recoverable:\n%s", body)
	}
}

// Rebuilding must respect a rewind: after the client shortens its history, later
// rounds extend the shortened one, not the old长 one.
func TestRebuildHonoursARewind(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_rw", ProtocolResponses,
		responsesRequest("", "one", "two", "three"), nil, nil, at)
	roundTrip(t, dumper, "alice", "ses_rw", ProtocolResponses,
		responsesRequest("", "one"), nil, nil, at.Add(time.Minute))
	roundTrip(t, dumper, "alice", "ses_rw", ProtocolResponses,
		responsesRequest("", "one", "fresh"), nil, nil, at.Add(2*time.Minute))

	requests, err := Rebuild(journalPathFor(dir, "alice", "ses_rw"))
	if err != nil {
		t.Fatal(err)
	}
	last := requests[len(requests)-1]
	if len(last.Messages) != 2 {
		t.Fatalf("last round has %d messages, want 2 (the shortened history plus one): %+v", len(last.Messages), last.Messages)
	}
}

// The property the reported failure was about: storing a new turn must not write
// the old history's bytes a second time anywhere in the dump.
func TestDumpDoesNotGrowWithTheWholeHistory(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// A long first history, then ten turns that re-send it plus one message.
	base := make([]string, 0, 40)
	for index := 0; index < 40; index++ {
		base = append(base, "filler message "+strings.Repeat("p", 400)+" "+itoaTest(index))
	}
	texts := append([]string{"first"}, base...)
	roundTrip(t, dumper, "alice", "ses_grow", ProtocolResponses, responsesRequest("", texts...), nil, nil, at)

	sizeAfterFirst := journalSize(t, dir, "alice", "ses_grow")
	for turn := 0; turn < 10; turn++ {
		texts = append(texts, "turn "+itoaTest(turn))
		roundTrip(t, dumper, "alice", "ses_grow", ProtocolResponses, responsesRequest("", texts...), nil, nil, at.Add(time.Duration(turn+1)*time.Minute))
	}
	sizeFinal := journalSize(t, dir, "alice", "ses_grow")

	// Ten small turns must add far less than ten full histories.
	perTurn := int64(len(strings.Repeat("p", 400)) * 41)
	added := sizeFinal - sizeAfterFirst
	if added > perTurn*2 {
		t.Fatalf("ten turns added %d bytes, which is more than two histories (%d): the whole history is being stored again", added, perTurn*2)
	}
	// No request copies exist at all.
	roundsDir := filepath.Join(dir, "alice", "ses_grow", "rounds")
	if entries, err := os.ReadDir(roundsDir); err == nil {
		for _, entry := range entries {
			if _, err := os.Stat(filepath.Join(roundsDir, entry.Name(), "request.json")); err == nil {
				t.Fatalf("round %s stores a full request copy", entry.Name())
			}
		}
	}
}

// The reported failure was exact: the journal deduped, but every round also
// wrote a full request copy, so the history landed on disk again each turn.
//
// Two checks, because they fail differently: the dump must not contain a request
// copy at all (the direct property), and its total size must not scale with turns
// times history (the property a future refactor could quietly break).
func TestWholeDumpStoresNoDuplicateHistory(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	const (
		filler  = 600
		history = 30
		turns   = 10
	)
	texts := make([]string, 0, history+turns)
	for index := 0; index < history; index++ {
		texts = append(texts, strings.Repeat("h", filler))
	}

	// Each round carries a real response, because that is the path a payload
	// directory is written on.
	stream := "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}}\n\n"
	first := responsesRequest("", texts...)
	firstBody, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, dumper, "alice", "ses_total", ProtocolResponses, first, firstBody, []byte(stream), at)

	for turn := 0; turn < turns; turn++ {
		texts = append(texts, "t"+itoaTest(turn))
		request := responsesRequest("", texts...)
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		roundTrip(t, dumper, "alice", "ses_total", ProtocolResponses, request, body, []byte(stream), at.Add(time.Duration(turn+1)*time.Minute))
	}

	// Direct: no round directory may hold a copy of the request.
	roundsDir := filepath.Join(dir, "alice", "ses_total", "rounds")
	entries, err := os.ReadDir(roundsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != turns+1 {
		t.Fatalf("%d round directories, want %d", len(entries), turns+1)
	}
	for _, entry := range entries {
		if _, err := os.Stat(filepath.Join(roundsDir, entry.Name(), "request.json")); err == nil {
			t.Fatalf("round %s stores the whole request again", entry.Name())
		}
	}

	// Size: the payload directory holds a response per turn and no request copy,
	// so its size must not depend on how long the history is. A per-turn request
	// copy would make it grow with history *turns*, which is the failure this
	// guards against. Measuring it directly beats guessing a byte budget.
	payloadSize := dirSize(t, roundsDir)
	oneHistory := int64(history * filler)
	if payloadSize > oneHistory/2 {
		t.Fatalf("the payload directory holds %d bytes for %d turns, so a whole history is being stored per turn", payloadSize, turns+1)
	}

	// And the rebuild still recovers every round's full request from the journal.
	requests, err := Rebuild(filepath.Join(dir, "alice", "ses_total", "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	// The last round's request is the whole conversation, so the rebuild must
	// reproduce all of it -- far more than one turn's delta, and far less than
	// one copy per turn.
	last := len(requests[len(requests)-1].Messages)
	if last < history {
		t.Fatalf("the last rebuilt request has %d messages, want at least the %d original ones", last, history)
	}
	if last > history+turns*3 {
		t.Fatalf("the last rebuilt request has %d messages, which is more than the conversation holds", last)
	}
	// Each round's request is a prefix of the next, which is what makes a single
	// stored copy of each message sufficient.
	for index := 1; index < len(requests); index++ {
		if len(requests[index].Messages) < len(requests[index-1].Messages) {
			t.Fatalf("round %d has fewer messages than round %d", index, index-1)
		}
	}
}

// dirSize sums every file under root.
func dirSize(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}

// journalSize reports the journal's size on disk.
func journalSize(t *testing.T, dir, user, session string) int64 {
	t.Helper()
	info, err := os.Stat(journalPathFor(dir, user, session))
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

// itoaTest formats an int without importing strconv into this file twice.
func itoaTest(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 8)
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}
