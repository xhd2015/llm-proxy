package openai

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests drive the whole proxy: a real HTTP request in, files on disk out.
// They exist because the recognition has to survive the proxy's own rewriting --
// the body's model is renamed and the thinking fields are adjusted before
// forwarding, so a rule that ran against the rewritten body would see a different
// request than the one the client sent.

// titleGenConfig is the sessions block with recognition enabled, matching the
// documented example.
const titleGenConfig = `"titleGenRecognition": {
      "enabled": true,
      "promptMatch": {
        "mode": "any",
        "patterns": ["Create a concise title for an AI coding-assistant session"],
        "matchSystem": true,
        "matchMessages": true,
        "caseSensitive": false
      },
      "toolsMatch": {"expect": "absent", "maxCount": 0},
      "budgetMatch": {"maxTokens": 8192},
      "action": {"tag": "title-generation", "splitSession": true}
    }`

// titleGenSessionsConfig builds a config with recognition on.
func titleGenSessionsConfig(t *testing.T, upstreamURL, dumpDir string, users ...string) string {
	t.Helper()
	return strings.Replace(
		sessionsConfig(t, upstreamURL, dumpDir, users...),
		`"sessions": {"dump": {"dir": "`+dumpDir+`"`,
		`"sessions": {"dump": {`+titleGenConfig+`, "dir": "`+dumpDir+`"`,
		1,
	)
}

// titleGenTurn is a request shaped like a client's session-title call.
const titleGenTurn = `{"model":"gw/m","stream":true,"max_tokens":4096,
	"instructions":"Create a concise title for an AI coding-assistant session from the supplied human messages.",
	"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Generate the session title from this JSON array of human messages: []"}]}]}`

// conversationTurn is an ordinary turn: tools present, a large budget.
const conversationTurn = `{"model":"gw/m","stream":true,"max_tokens":128000,
	"instructions":"You are a helpful assistant.",
	"tools":[{"type":"function","name":"bash","parameters":{"type":"object"}}],
	"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`

// A title request is filed under title-gen/, and the conversation journal stays
// clean -- which is the whole point: the pollution it prevents was a rewind on
// every turn.
func TestSessionsDumpSplitsTitleGeneration(t *testing.T) {
	upstream := responsesUpstream(t, "A Title")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, titleGenSessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	postSessions(t, handler, titleGenTurn, "alice", "ses_title")
	postSessions(t, handler, conversationTurn, "alice", "ses_title")

	root := filepath.Join(dir, "alice", "ses_title")

	// The conversation journal holds only the turn, with no rewind.
	conversation := readLinesOf(t, filepath.Join(root, "messages.jsonl"))
	messages := 0
	rewinds := 0
	for _, record := range conversation {
		switch record["kind"] {
		case "message":
			messages++
		case "rewind":
			rewinds++
		}
	}
	// One turn is a user message and the answer written from the response.
	if messages != 2 {
		t.Fatalf("conversation has %d messages, want 2 (only the turn; the title request must not enter it)", messages)
	}
	if rewinds != 0 {
		t.Fatalf("conversation recorded %d rewinds, so the title request polluted its history", rewinds)
	}

	// The child session holds the title request and declares its parent.
	child := filepath.Join(root, "title-gen")
	header := readHeaderOf(t, filepath.Join(child, "session.json"))
	if header["parent"] != "ses_title" {
		t.Fatalf("child parent = %v, want ses_title", header["parent"])
	}
	if header["role"] != "title-generation" {
		t.Fatalf("child role = %v, want title-generation", header["role"])
	}
	if header["session"] != "title-gen" {
		t.Fatalf("child session = %v, want title-gen", header["session"])
	}
	if header["schema"] != float64(2) {
		t.Fatalf("child schema = %v, want 2", header["schema"])
	}
	if got := countMessages(t, filepath.Join(child, "messages.jsonl")); got != 2 {
		t.Fatalf("child has %d messages, want 2 (the title turn and its answer)", got)
	}
	// Its own payload directory exists, so the response is auditable too.
	if entries, err := os.ReadDir(filepath.Join(child, "rounds")); err != nil || len(entries) == 0 {
		t.Fatalf("child has no round payloads: %v", err)
	}

	// The root header stays the conversation's own.
	rootHeader := readHeaderOf(t, filepath.Join(root, "session.json"))
	if rootHeader["parent"] != nil || rootHeader["role"] != nil {
		t.Fatalf("root header claims a parent or role: %v", rootHeader)
	}
}

// With recognition off -- the default -- the dump is byte-for-byte what it was
// before the feature existed.
func TestSessionsDumpTitleGenOffByDefault(t *testing.T) {
	upstream := responsesUpstream(t, "A Title")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	postSessions(t, handler, titleGenTurn, "alice", "ses_plain")

	root := filepath.Join(dir, "alice", "ses_plain")
	if _, err := os.Stat(filepath.Join(root, "title-gen")); err == nil {
		t.Fatal("a child session was created although recognition was never configured")
	}
	if got := countMessages(t, filepath.Join(root, "messages.jsonl")); got != 2 {
		t.Fatalf("the title request did not land in the conversation as before: %d messages", got)
	}
}

// An ordinary turn must not be mistaken for a title request.
func TestSessionsDumpKeepsOrdinaryTurnsInTheConversation(t *testing.T) {
	upstream := responsesUpstream(t, "hello")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, titleGenSessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	postSessions(t, handler, conversationTurn, "alice", "ses_turn")

	root := filepath.Join(dir, "alice", "ses_turn")
	if _, err := os.Stat(filepath.Join(root, "title-gen")); err == nil {
		t.Fatal("an ordinary turn was filed as a title request")
	}
	if got := countMessages(t, filepath.Join(root, "messages.jsonl")); got != 2 {
		t.Fatalf("conversation has %d messages, want 2", got)
	}
}

// A turn that only matches the prompt -- tools present -- stays in the
// conversation, which is what proves the conditions combine with AND.
func TestSessionsDumpTitleGenNeedsEveryCondition(t *testing.T) {
	upstream := responsesUpstream(t, "A Title")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, titleGenSessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	// Same prompt wording, but the request carries tools and a large budget.
	turn := `{"model":"gw/m","stream":true,"max_tokens":128000,
		"instructions":"Create a concise title for an AI coding-assistant session from the supplied human messages.",
		"tools":[{"type":"function","name":"bash","parameters":{"type":"object"}}],
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`
	postSessions(t, handler, turn, "alice", "ses_and")

	root := filepath.Join(dir, "alice", "ses_and")
	if _, err := os.Stat(filepath.Join(root, "title-gen")); err == nil {
		t.Fatal("a request matching only the prompt was filed as a title request; the conditions must all hold")
	}
}

// The child-first order must leave both session.json files correct.
func TestSessionsDumpTitleGenChildFirst(t *testing.T) {
	upstream := responsesUpstream(t, "A Title")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, titleGenSessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	// Only the title request: the conversation journal must not appear.
	postSessions(t, handler, titleGenTurn, "alice", "ses_only_title")
	root := filepath.Join(dir, "alice", "ses_only_title")
	if _, err := os.Stat(filepath.Join(root, "messages.jsonl")); err == nil {
		t.Fatal("a conversation journal exists although no turn was sent")
	}
	header := readHeaderOf(t, filepath.Join(root, "title-gen", "session.json"))
	if header["parent"] != "ses_only_title" {
		t.Fatalf("child parent = %v", header["parent"])
	}

	// Then a turn: the root header must belong to the conversation.
	postSessions(t, handler, conversationTurn, "alice", "ses_only_title")
	rootHeader := readHeaderOf(t, filepath.Join(root, "session.json"))
	if rootHeader["session"] != "ses_only_title" {
		t.Fatalf("root session = %v, want ses_only_title", rootHeader["session"])
	}
	if rootHeader["parent"] != nil {
		t.Fatalf("the child wrote the root header: %v", rootHeader)
	}
}

// readLinesOf decodes a jsonl file into generic records.
func readLinesOf(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	records := make([]map[string]any, 0, 8)
	for _, text := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(text) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(text), &record); err != nil {
			t.Fatalf("decode %q: %v", text, err)
		}
		records = append(records, record)
	}
	return records
}

// readHeaderOf decodes a session.json.
func readHeaderOf(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var header map[string]any
	if err := json.Unmarshal(raw, &header); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return header
}

// countMessages counts message lines in a journal.
func countMessages(t *testing.T, path string) int {
	t.Helper()
	count := 0
	for _, record := range readLinesOf(t, path) {
		if record["kind"] == "message" {
			count++
		}
	}
	return count
}
