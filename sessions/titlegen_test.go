package sessions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// titleRule is the rule the example configuration produces, so the tests exercise
// the same shape an operator would configure.
func titleRule() *TitleGenRule {
	return &TitleGenRule{
		Prompt: &PromptMatch{
			Patterns: []string{"Create a concise title for an AI coding-assistant session"},
			System:   true,
			Messages: true,
		},
		Tools:        &ToolsMatch{MaxCount: 0},
		Budget:       &BudgetMatch{MaxTokens: 8192},
		Tag:          "title-generation",
		SplitSession: true,
	}
}

// titleRequest is a request shaped like a client's session-title call: the
// prompt, no tools, a small budget.
func titleRequest() map[string]any {
	return map[string]any{
		"model":            "m",
		"stream":           true,
		"max_tokens":       4096,
		"instructions":     "Create a concise title for an AI coding-assistant session from the supplied human messages.",
		"tools":            []any{},
		"reasoning":        map[string]any{"effort": "low"},
		"store":            false,
		"prompt_cache_key": "session-a4495464",
		"input": []any{map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{
				"type": "input_text",
				"text": "Generate the session title from this JSON array of human messages:\n[{\"seq\":1,\"text\":\"hi\"}]",
			}},
		}},
	}
}

// conversationRequest is a request shaped like an ordinary turn: tools present,
// a large budget, no title wording.
func conversationRequest(texts ...string) map[string]any {
	request := responsesRequest("You are a helpful assistant. Answer the user directly and concisely.", texts...)
	tools := make([]any, 0, 25)
	for index := 0; index < 25; index++ {
		tools = append(tools, map[string]any{
			"type": "function", "name": "tool" + itoaTest(index),
			"parameters": map[string]any{"type": "object"},
		})
	}
	request["tools"] = tools
	request["max_tokens"] = 128000
	request["stream"] = true
	return request
}

// A title request is filed as a child session, and the conversation journal never
// sees it.
func TestTitleGenSplitsIntoChildSession(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTitleDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_a", ProtocolResponses, titleRequest(), nil, nil, at)
	roundTrip(t, dumper, "alice", "ses_a", ProtocolResponses, conversationRequest("hello"), nil, nil, at.Add(time.Second))

	root := filepath.Join(dir, "alice", "ses_a")
	// The conversation journal holds only the turn.
	conversation := readLines(t, filepath.Join(root, "messages.jsonl"))
	if messages := messagesOf(conversation); len(messages) != 1 {
		t.Fatalf("conversation has %d messages, want 1 (the title request must not enter it): %+v", len(messages), messages)
	}
	for _, record := range conversation {
		if record.Kind == KindRewind {
			t.Fatalf("the conversation recorded a rewind, so its history was polluted:\n%+v", record)
		}
	}

	// The child session holds the title request, and says what it is.
	child := filepath.Join(root, TitleGenScope)
	header := readSessionHeader(t, child)
	if header.Parent != "ses_a" {
		t.Fatalf("child parent = %q, want ses_a", header.Parent)
	}
	if header.Role != TitleGenRole {
		t.Fatalf("child role = %q, want %q", header.Role, TitleGenRole)
	}
	if header.Session != TitleGenScope {
		t.Fatalf("child session = %q, want %q", header.Session, TitleGenScope)
	}
	if header.Schema != sessionSchema {
		t.Fatalf("child schema = %d, want %d", header.Schema, sessionSchema)
	}
	if messages := messagesOf(readLines(t, filepath.Join(child, "messages.jsonl"))); len(messages) != 1 {
		t.Fatalf("child has %d messages, want 1", len(messages))
	}

	// The root session.json belongs to the session, not the child.
	rootHeader := readSessionHeader(t, root)
	if rootHeader.Parent != "" || rootHeader.Role != "" {
		t.Fatalf("root header claims a parent or role: %+v", rootHeader)
	}
	if rootHeader.Session != "ses_a" {
		t.Fatalf("root session = %q", rootHeader.Session)
	}
}

// Every condition must hold: a request that only looks like a title request by
// one signal stays in the conversation.
func TestTitleGenRequiresEveryCondition(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(map[string]any)
		matches bool
	}{
		{"all signals", func(map[string]any) {}, true},
		{"tools present", func(request map[string]any) {
			request["tools"] = []any{map[string]any{"type": "function", "name": "bash"}}
		}, false},
		{"budget too large", func(request map[string]any) { request["max_tokens"] = 128000 }, false},
		{"prompt missing", func(request map[string]any) { request["instructions"] = "You are a helpful assistant." }, false},
		{"no budget stated", func(request map[string]any) { delete(request, "max_tokens") }, false},
	}
	rule := titleRule()
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			request := titleRequest()
			testCase.mutate(request)
			shape := parseRequest(ProtocolResponses, request)
			if got := rule.matches(shape); got != testCase.matches {
				t.Fatalf("matches = %v, want %v", got, testCase.matches)
			}
		})
	}
}

// The prompt condition can search messages as well as the system prompt.
func TestTitleGenPromptMatchesMessagesAndSystem(t *testing.T) {
	request := titleRequest()
	request["instructions"] = "You are a helpful assistant."
	shape := parseRequest(ProtocolResponses, request)

	systemOnly := &PromptMatch{Patterns: []string{"Create a concise title"}, System: true, Messages: false}
	if systemOnly.matches(shape, shapeFactsOf(shape)) {
		t.Fatal("the system-only rule matched a request whose system prompt lacks the pattern")
	}
	messagesOnly := &PromptMatch{Patterns: []string{"Generate the session title"}, System: false, Messages: true}
	if !messagesOnly.matches(shape, shapeFactsOf(shape)) {
		t.Fatal("the messages-only rule did not match the framed prompt in a user turn")
	}
}

// mode "all" needs every pattern.
func TestTitleGenPromptMatchAll(t *testing.T) {
	request := titleRequest()
	shape := parseRequest(ProtocolResponses, request)
	all := &PromptMatch{All: true, Patterns: []string{"Create a concise title", "not present anywhere"}, System: true, Messages: true}
	if all.matches(shape, shapeFactsOf(shape)) {
		t.Fatal(`mode "all" matched although one pattern is absent`)
	}
	one := &PromptMatch{Patterns: []string{"Create a concise title", "not present anywhere"}, System: true, Messages: true}
	if !one.matches(shape, shapeFactsOf(shape)) {
		t.Fatal(`mode "any" did not match on the first pattern`)
	}
}

// Case sensitivity is opt-in.
func TestTitleGenPromptCaseSensitivity(t *testing.T) {
	request := titleRequest()
	shape := parseRequest(ProtocolResponses, request)
	lower := strings.ToLower("Create a concise title")

	insensitive := &PromptMatch{Patterns: []string{lower}, System: true, Messages: false}
	if !insensitive.matches(shape, shapeFactsOf(shape)) {
		t.Fatal("the default search should be case-insensitive")
	}
	sensitive := &PromptMatch{Patterns: []string{lower}, System: true, Messages: false, CaseSensitive: true}
	if sensitive.matches(shape, shapeFactsOf(shape)) {
		t.Fatal("a case-sensitive search matched a differently-cased pattern")
	}
}

// A disabled or absent rule leaves the dump exactly as it was, which is the
// default an operator gets without configuring anything.
func TestTitleGenOffByDefault(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTestDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_off", ProtocolResponses, titleRequest(), nil, nil, at)

	root := filepath.Join(dir, "alice", "ses_off")
	if _, err := os.Stat(filepath.Join(root, TitleGenScope)); err == nil {
		t.Fatal("a child session was created although recognition is off")
	}
	if messages := messagesOf(readLines(t, filepath.Join(root, "messages.jsonl"))); len(messages) != 1 {
		t.Fatalf("the title request did not land in the conversation as before: %d messages", len(messages))
	}
}

// splitSession false recognises the request but files it in place, tagging the
// round so a reader still learns what it was.
func TestTitleGenTagOnlyWhenSplittingIsOff(t *testing.T) {
	dir := dumpRoot(t)
	rule := titleRule()
	rule.SplitSession = false
	dumper := New(Options{Dir: dir, UsersWhitelist: map[string]bool{"alice": true}, TitleGen: rule, Now: fixedNow(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC))})
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_tag", ProtocolResponses, titleRequest(), nil, nil, at)

	root := filepath.Join(dir, "alice", "ses_tag")
	if _, err := os.Stat(filepath.Join(root, TitleGenScope)); err == nil {
		t.Fatal("a child session was created although splitSession is false")
	}
	rounds := readRoundRecords(t, filepath.Join(root, "rounds.jsonl"))
	if len(rounds) != 1 {
		t.Fatalf("%d round records, want 1", len(rounds))
	}
	if rounds[0].RequestKind != "title-generation" {
		t.Fatalf("requestKind = %q, want title-generation", rounds[0].RequestKind)
	}
}

// A title request that arrives first must not stop the conversation from being
// created later, and each session.json stays where it belongs.
func TestTitleGenChildFirstThenConversation(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTitleDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	roundTrip(t, dumper, "alice", "ses_first", ProtocolResponses, titleRequest(), nil, nil, at)
	if _, err := os.Stat(filepath.Join(dir, "alice", "ses_first", "messages.jsonl")); err == nil {
		t.Fatal("the conversation journal exists before any turn")
	}
	roundTrip(t, dumper, "alice", "ses_first", ProtocolResponses, conversationRequest("one"), nil, nil, at.Add(time.Second))

	root := filepath.Join(dir, "alice", "ses_first")
	rootHeader := readSessionHeader(t, root)
	if rootHeader.Role != "" || rootHeader.Parent != "" {
		t.Fatalf("the root header was written by the child: %+v", rootHeader)
	}
	if rootHeader.Session != "ses_first" {
		t.Fatalf("root session = %q", rootHeader.Session)
	}
}

// Within the child session, repeated title requests still align incrementally.
func TestTitleGenChildKeepsItsOwnHistory(t *testing.T) {
	dir := dumpRoot(t)
	dumper := newTitleDumper(t, dir, "alice")
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// Two title requests that share their first message, as a client re-sends.
	first := titleRequest()
	roundTrip(t, dumper, "alice", "ses_hist", ProtocolResponses, first, nil, nil, at)

	second := titleRequest()
	items := second["input"].([]any)
	second["input"] = append(items, map[string]any{
		"type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_text", "text": "Update the session title from this JSON object:\n{}"}},
	})
	roundTrip(t, dumper, "alice", "ses_hist", ProtocolResponses, second, nil, nil, at.Add(time.Second))

	child := filepath.Join(dir, "alice", "ses_hist", TitleGenScope)
	rounds := readRoundRecords(t, filepath.Join(child, "rounds.jsonl"))
	if len(rounds) != 2 {
		t.Fatalf("%d child rounds, want 2", len(rounds))
	}
	if rounds[1].Appended != 1 {
		t.Fatalf("the second child round appended %d messages, want 1", rounds[1].Appended)
	}
	for _, record := range readLines(t, filepath.Join(child, "messages.jsonl")) {
		if record.Kind == KindRewind {
			t.Fatalf("the child session rewound although its history was re-sent in order: %+v", record)
		}
	}
}

// readRoundRecords decodes rounds.jsonl.
func readRoundRecords(t *testing.T, path string) []roundRecord {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	records := make([]roundRecord, 0, 4)
	for _, text := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(text) == "" {
			continue
		}
		var record roundRecord
		if err := json.Unmarshal([]byte(text), &record); err != nil {
			t.Fatalf("decode round record %q: %v", text, err)
		}
		records = append(records, record)
	}
	return records
}

// newTitleDumper builds a dumper with recognition enabled.
func newTitleDumper(t *testing.T, dir, user string) *Dumper {
	t.Helper()
	return New(Options{
		Dir:            dir,
		UsersWhitelist: map[string]bool{user: true},
		TitleGen:       titleRule(),
	})
}

// readSessionHeader decodes a session.json.
func readSessionHeader(t *testing.T, dir string) sessionHeader {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "session.json"))
	if err != nil {
		t.Fatalf("read session.json in %s: %v", dir, err)
	}
	var header sessionHeader
	if err := json.Unmarshal(raw, &header); err != nil {
		t.Fatalf("decode session.json: %v", err)
	}
	return header
}

// messagesOf returns the message records of a journal.
func messagesOf(records []line) []line {
	out := make([]line, 0, len(records))
	for _, record := range records {
		if record.Kind == KindMessage {
			out = append(out, record)
		}
	}
	return out
}

// fixedNow returns a clock pinned to one instant.
func fixedNow(at time.Time) func() time.Time {
	return func() time.Time { return at }
}
