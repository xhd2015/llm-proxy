package openai

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/xhd2015/llm-proxy/sessions"
)

// These tests compare a rebuild against the requests the client actually sent,
// structurally, turn by turn. They exist because a rebuild that silently returns
// a *later* round's settings still looks plausible -- it just answers the wrong
// question. Reading files and diffing decoded JSON is the only way to catch it.

// sentRequest is one request the test posted, kept so the rebuild can be compared
// against it rather than against another interpretation.
type sentRequest struct {
	body   string
	parsed map[string]any
}

// sendAndRecord posts a request and returns what was sent.
func sendAndRecord(t *testing.T, handler *configHandler, body, user, session string) sentRequest {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("the test's own request is not JSON: %v", err)
	}
	if response := postSessions(t, handler, body, user, session); response.Code != 200 {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	return sentRequest{body: body, parsed: parsed}
}

// rebuildRounds rebuilds a session's requests from the real journal on disk.
func rebuildRounds(t *testing.T, dir, user, session string) []sessions.RebuiltRequest {
	t.Helper()
	requests, err := sessions.Rebuild(filepath.Join(dir, user, session, "messages.jsonl"))
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	return requests
}

// compareField reports whether one top-level field of a rebuilt request matches
// what was sent.
func compareField(t *testing.T, rebuilt map[string]any, sent map[string]any, field string) {
	t.Helper()
	want, sentIt := sent[field]
	got, gotIt := rebuilt[field]
	if sentIt != gotIt {
		t.Fatalf("%s: sent=%v (present %v), rebuilt=%v (present %v)", field, want, sentIt, got, gotIt)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%s: sent=%#v, rebuilt=%#v", field, want, got)
	}
}

// TestSessionsRebuildMatchesEachSentRequest is the property the reported failure
// was about: every round's rebuild must equal that round's request, including its
// own instructions and settings, not the last round's.
func TestSessionsRebuildMatchesEachSentRequest(t *testing.T) {
	upstream := responsesUpstream(t, "the answer")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	turnOne := `{"model":"gw/m","stream":true,"instructions":"first instruction","store":false,"safety_identifier":"first-marker","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"question one"}]}]}`
	turnTwo := `{"model":"gw/m","stream":true,"instructions":"second instruction","store":true,"safety_identifier":"second-marker","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"question one"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"the answer"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"question two"}]}
	]}`

	sent := []sentRequest{
		sendAndRecord(t, handler, turnOne, "alice", "ses_settings"),
		sendAndRecord(t, handler, turnTwo, "alice", "ses_settings"),
	}

	rebuilt := rebuildRounds(t, dir, "alice", "ses_settings")
	if len(rebuilt) != len(sent) {
		t.Fatalf("%d rebuilt rounds, want %d", len(rebuilt), len(sent))
	}

	for index, round := range rebuilt {
		body, err := round.Body("input")
		if err != nil {
			t.Fatalf("round %d body: %v", index, err)
		}
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("round %d is not JSON: %v", index, err)
		}

		// The model and every call setting must be this round's own.
		for _, field := range []string{"model", "instructions", "store", "safety_identifier", "stream"} {
			compareField(t, got, sent[index].parsed, field)
		}

		// And the conversation must be exactly what this round sent.
		wantInput, _ := sent[index].parsed["input"].([]any)
		gotInput, _ := got["input"].([]any)
		if len(gotInput) != len(wantInput) {
			t.Fatalf("round %d: %d input items, want %d\ngot:  %#v\nwant: %#v", index, len(gotInput), len(wantInput), gotInput, wantInput)
		}
		compareInputItems(t, index, gotInput, wantInput)
	}
}

// compareInputItems compares the conversation item by item, on the fields that
// carry meaning: role, type, and the text or call payload.
func compareInputItems(t *testing.T, round int, got, want []any) {
	t.Helper()
	for index := range want {
		wantItem, _ := want[index].(map[string]any)
		gotItem, _ := got[index].(map[string]any)
		for _, field := range []string{"role", "type"} {
			wantValue, wantIt := wantItem[field]
			gotValue, gotIt := gotItem[field]
			if wantIt != gotIt || !reflect.DeepEqual(wantValue, gotValue) {
				t.Fatalf("round %d item %d %s: got %#v, want %#v", round, index, field, gotValue, wantValue)
			}
		}
		compareContent(t, round, index, gotItem["content"], wantItem["content"])
	}
}

// compareContent compares a content value without depending on the protocol's
// spelling of a text block: the text and the number of parts must match.
func compareContent(t *testing.T, round, item int, got, want any) {
	t.Helper()
	// A bare string stays a bare string.
	if wantText, ok := want.(string); ok {
		gotText, isString := got.(string)
		if !isString || gotText != wantText {
			t.Fatalf("round %d item %d content: got %#v, want the bare string %q", round, item, got, wantText)
		}
		return
	}
	wantParts, _ := want.([]any)
	gotParts, _ := got.([]any)
	if len(gotParts) != len(wantParts) {
		t.Fatalf("round %d item %d: %d content parts, want %d\ngot:  %#v\nwant: %#v", round, item, len(gotParts), len(wantParts), gotParts, wantParts)
	}
	for partIndex := range wantParts {
		wantPart, _ := wantParts[partIndex].(map[string]any)
		gotPart, _ := gotParts[partIndex].(map[string]any)
		// The block type is part of the client's shape: an assistant turn is
		// output_text, and rewriting it to input_text forges what was sent.
		if wantType, _ := wantPart["type"].(string); wantType != "" {
			if gotType, _ := gotPart["type"].(string); gotType != wantType {
				t.Fatalf("round %d item %d part %d type: got %q, want %q", round, item, partIndex, gotType, wantType)
			}
		}
		for _, field := range []string{"text", "thinking", "image_url", "name", "call_id", "arguments", "output"} {
			wantValue, wantIt := wantPart[field]
			gotValue, gotIt := gotPart[field]
			if !wantIt && !gotIt {
				continue
			}
			if !reflect.DeepEqual(wantValue, gotValue) {
				t.Fatalf("round %d item %d part %d %s: got %#v, want %#v", round, item, partIndex, field, gotValue, wantValue)
			}
		}
	}
}

// An assistant turn the client echoes back must be rebuilt as an assistant turn,
// with the type it was sent as. Flattening it to input_text changes what the
// model was asked.
func TestSessionsRebuildPreservesTheEchoedAssistantShape(t *testing.T) {
	upstream := responsesUpstream(t, "assistant says this")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	first := `{"model":"gw/m","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]}]}`
	second := `{"model":"gw/m","stream":true,"input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"assistant says this"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"two"}]}
	]}`
	sendAndRecord(t, handler, first, "alice", "ses_echo")
	sendAndRecord(t, handler, second, "alice", "ses_echo")

	rebuilt := rebuildRounds(t, dir, "alice", "ses_echo")
	body, err := rebuilt[len(rebuilt)-1].Body("input")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	input, _ := got["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("%d input items, want 3: %s", len(input), body)
	}
	assistant, _ := input[1].(map[string]any)
	if role, _ := assistant["role"].(string); role != "assistant" {
		t.Fatalf("item 1 role = %q, want assistant", role)
	}
	content, _ := assistant["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("assistant content = %#v", content)
	}
	part, _ := content[0].(map[string]any)
	if kind, _ := part["type"].(string); kind != "output_text" {
		t.Fatalf("assistant text block type = %q, want output_text: %s", kind, body)
	}
	if text, _ := part["text"].(string); text != "assistant says this" {
		t.Fatalf("assistant text = %q", text)
	}
}

// A chat request sends content as a bare string; a rebuild must not turn it into
// a typed block array.
func TestSessionsRebuildPreservesChatShapes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"role":"assistant","content":"chat answer"}}]}` + "\n\n"))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+t.TempDir()+`"},
  "sessions": {"dump": {"dir": "`+dir+`", "usersWhitelist": {"alice": true}}},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	defer handler.closeStats()

	body := `{"model":"gw/m","stream":true,"messages":[
		{"role":"system","content":"be terse"},
		{"role":"user","content":"hello"}
	]}`
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	request.RemoteAddr = "127.0.0.1:50000"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Llm-Proxy-User", "alice")
	request.Header.Set("x-dsh-session-id", "ses_chat")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}

	rebuilt := rebuildRounds(t, dir, "alice", "ses_chat")
	built, err := rebuilt[0].Body("messages")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(built, &got); err != nil {
		t.Fatal(err)
	}
	messages, _ := got["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("%d messages, want 1 (the system prompt is an instruction): %s", len(messages), built)
	}
	user, _ := messages[0].(map[string]any)
	if content, ok := user["content"].(string); !ok || content != "hello" {
		t.Fatalf("chat content = %#v, want the bare string \"hello\": %s", user["content"], built)
	}
	if got, _ := got["model"].(string); got != "gw/m" {
		t.Fatalf("model = %q: %s", got, built)
	}
}

// Unicode must survive, because the journal is read by humans and by scripts.
func TestSessionsRebuildKeepsNonASCII(t *testing.T) {
	upstream := responsesUpstream(t, "好的")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	body := `{"model":"gw/m","stream":true,"instructions":"请用中文","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"你好，世界"}]}]}`
	sendAndRecord(t, handler, body, "alice", "ses_cjk")

	rebuilt := rebuildRounds(t, dir, "alice", "ses_cjk")
	built, err := rebuilt[0].Body("input")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(built, &got); err != nil {
		t.Fatal(err)
	}
	if instruction, _ := got["instructions"].(string); instruction != "请用中文" {
		t.Fatalf("instructions = %q", instruction)
	}
	input, _ := got["input"].([]any)
	item, _ := input[0].(map[string]any)
	content, _ := item["content"].([]any)
	part, _ := content[0].(map[string]any)
	if text, _ := part["text"].(string); text != "你好，世界" {
		t.Fatalf("text = %q", text)
	}
}

// The whole point of the design: none of this required storing a request copy.
func TestSessionsRebuildNeedsNoRequestCopy(t *testing.T) {
	upstream := responsesUpstream(t, "answer")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	sendAndRecord(t, handler, `{"model":"gw/m","stream":true,"instructions":"i1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]}]}`, "alice", "ses_nocopy")
	sendAndRecord(t, handler, `{"model":"gw/m","stream":true,"instructions":"i2","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"two"}]}]}`, "alice", "ses_nocopy")

	roundsDir := filepath.Join(dir, "alice", "ses_nocopy", "rounds")
	entries, err := os.ReadDir(roundsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if _, err := os.Stat(filepath.Join(roundsDir, entry.Name(), "request.json")); err == nil {
			t.Fatalf("round %s stores a request copy", entry.Name())
		}
	}
	// And both rounds are still fully recoverable.
	if rebuilt := rebuildRounds(t, dir, "alice", "ses_nocopy"); len(rebuilt) != 2 {
		t.Fatalf("%d rebuilt rounds, want 2", len(rebuilt))
	}
}
