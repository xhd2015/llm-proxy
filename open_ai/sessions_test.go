package openai

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xhd2015/llm-proxy/sessions"
)

// sessionsConfig builds a proxy config whose dump block names the given users.
func sessionsConfig(t *testing.T, upstreamURL, dumpDir string, users ...string) string {
	t.Helper()
	whitelist := make(map[string]bool, len(users))
	for _, user := range users {
		whitelist[user] = true
	}
	encoded, err := json.Marshal(whitelist)
	if err != nil {
		t.Fatal(err)
	}
	return `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "` + t.TempDir() + `"},
  "sessions": {"dump": {"dir": "` + dumpDir + `", "usersWhitelist": ` + string(encoded) + `}},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "` + upstreamURL + `/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`
}

// postSessions sends one responses request with the identity headers a
// fronting proxy would set.
func postSessions(t *testing.T, handler *configHandler, body string, user, session string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if user != "" {
		// A loopback caller is the only one whose identity assertion is believed.
		request.RemoteAddr = "127.0.0.1:50000"
		request.Header.Set("X-Llm-Proxy-User", user)
	}
	if session != "" {
		request.Header.Set("x-dsh-session-id", session)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

// sessionJournal reads a dumped journal's message roles and texts.
func sessionJournal(t *testing.T, dir, user, session string) []map[string]any {
	t.Helper()
	path := filepath.Join(dir, user, session, "messages.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal %s: %v", path, err)
	}
	records := make([]map[string]any, 0, 8)
	for _, raw := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			t.Fatalf("decode %q: %v", raw, err)
		}
		records = append(records, record)
	}
	return records
}

// journalMessages filters a journal to its message lines.
func journalMessages(records []map[string]any) []map[string]any {
	messages := make([]map[string]any, 0, len(records))
	for _, record := range records {
		if record["kind"] == "message" {
			messages = append(messages, record)
		}
	}
	return messages
}

// journalKinds lists the non-message kinds in a journal.
func journalKinds(records []map[string]any) []string {
	kinds := make([]string, 0, 4)
	for _, record := range records {
		if record["kind"] != "message" {
			kinds = append(kinds, record["kind"].(string))
		}
	}
	return kinds
}

// responsesUpstream serves a fixed assistant answer for each turn.
func responsesUpstream(t *testing.T, answer string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + answer + `"}]}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + answer + `"}]}],"usage":{"output_tokens":5}}}` + "\n\n"))
	}))
}

// The property an auditor depends on: a turn that re-sends the whole
// conversation appends only what the client added.
func TestSessionsDumpWritesOnlyTheDelta(t *testing.T) {
	upstream := responsesUpstream(t, "first answer")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	first := postSessions(t, handler, `{"model":"gw/m","stream":true,"instructions":"be brief","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"question one"}]}]}`, "alice", "ses_a")
	if first.Code != http.StatusOK {
		t.Fatalf("turn 1 status = %d: %s", first.Code, first.Body.String())
	}
	if messages := journalMessages(sessionJournal(t, dir, "alice", "ses_a")); len(messages) != 2 {
		t.Fatalf("after turn 1: %d messages, want 2 (user + assistant)", len(messages))
	}

	// Turn 2 echoes the whole history. The assistant text is what the proxy
	// wrote, so alignment must pass through it and append only the new user turn.
	second := postSessions(t, handler, `{"model":"gw/m","stream":true,"instructions":"be brief","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"question one"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"question two"}]}
	]}`, "alice", "ses_a")
	if second.Code != http.StatusOK {
		t.Fatalf("turn 2 status = %d: %s", second.Code, second.Body.String())
	}

	records := sessionJournal(t, dir, "alice", "ses_a")
	messages := journalMessages(records)
	if len(messages) != 4 {
		t.Fatalf("after turn 2: %d messages, want 4 (the echo must not be re-dumped):\n%v", len(messages), records)
	}
	// The prompt is stored once, not once per turn: unchanged instructions
	// produce no line at all.
	kinds := journalKinds(records)
	instructions := 0
	for _, kind := range kinds {
		if kind == "instructions" {
			instructions++
		}
	}
	if instructions != 1 {
		t.Fatalf("%d instructions lines (%v), want exactly 1", instructions, kinds)
	}
	seqs := make([]float64, 0, len(messages))
	for _, message := range messages {
		seqs = append(seqs, message["seq"].(float64))
	}
	for index, seq := range seqs {
		if int(seq) != index {
			t.Fatalf("seqs = %v, want 0..%d", seqs, len(seqs)-1)
		}
	}
}

func TestSessionsDumpCapturesNonStreamingResponses(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// No trailing newline: the shape most clients actually receive.
		_, _ = w.Write([]byte(`{"id":"resp_1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"buffered answer"}]}],"usage":{"output_tokens":4}}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	postSessions(t, handler, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "alice", "ses_buf")

	messages := journalMessages(sessionJournal(t, dir, "alice", "ses_buf"))
	if len(messages) != 2 {
		t.Fatalf("%d messages, want user + assistant", len(messages))
	}
	if role, _ := messages[1]["role"].(string); role != "assistant" {
		t.Fatalf("second message role = %q", role)
	}
	parts, _ := messages[1]["parts"].([]any)
	if len(parts) != 1 {
		t.Fatalf("assistant parts = %v", parts)
	}
	part, _ := parts[0].(map[string]any)
	if text, _ := part["text"].(string); text != "buffered answer" {
		t.Fatalf("assistant text = %q", text)
	}
}

// A user outside the whitelist must leave nothing behind, and a request with no
// session id must not invent a session.
func TestSessionsDumpSkipsUnlistedUsersAndSessionlessRequests(t *testing.T) {
	upstream := responsesUpstream(t, "answer")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	postSessions(t, handler, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "bob", "ses_bob")
	postSessions(t, handler, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "alice", "")
	postSessions(t, handler, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "", "ses_anon")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("dump root holds %v, want nothing", names)
	}
}

// Dumping is opt-in: a config without a sessions block must not write anything.
func TestSessionsDumpIsOffByDefault(t *testing.T) {
	upstream := responsesUpstream(t, "answer")
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+t.TempDir()+`"},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	defer handler.closeStats()
	if handler.sessions != nil {
		t.Fatal("a config without a sessions block built a dumper")
	}

	postSessions(t, handler, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "alice", "ses_off")

	if entries, err := os.ReadDir(dir); err == nil && len(entries) != 0 {
		t.Fatalf("dump root holds %v, want nothing", entries)
	}
}

// The audit must record what the caller sent, not the model name the proxy
// resolved it to.
func TestSessionsDumpIgnoresTheClientModelRewrite(t *testing.T) {
	upstream := responsesUpstream(t, "answer")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	postSessions(t, handler, `{"model":"gw/m","temperature":0.3,"tools":[{"type":"function","name":"read"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "alice", "ses_model")

	records := sessionJournal(t, dir, "alice", "ses_model")
	settings := 0
	for _, record := range records {
		if record["kind"] != "settings" {
			continue
		}
		settings++
		value, _ := record["value"].(map[string]any)
		if _, exists := value["temperature"]; !exists {
			t.Fatalf("settings lost temperature: %v", value)
		}
		if _, exists := value["tools"]; !exists {
			t.Fatalf("settings lost tools: %v", value)
		}
	}
	if settings != 1 {
		t.Fatalf("%d settings lines, want 1", settings)
	}

	// The round record keeps both names so an auditor can tell them apart: the
	// config rewrites the body to the provider's model, so the client's name has
	// to be captured before that happens.
	rounds, err := os.ReadFile(filepath.Join(dir, "alice", "ses_model", "rounds.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(rounds))), &record); err != nil {
		t.Fatalf("decode round: %v (%s)", err, rounds)
	}
	if record["model"] != "gw/m" {
		t.Fatalf("round model = %v, want the client-facing name gw/m", record["model"])
	}
	if record["provider"] != "gw" {
		t.Fatalf("round provider = %v", record["provider"])
	}
	if record["providerModel"] != "upstream-m" {
		t.Fatalf("round providerModel = %v", record["providerModel"])
	}
	if record["protocol"] != "openai-responses" {
		t.Fatalf("round protocol = %v", record["protocol"])
	}
	if record["messages"] != float64(1) {
		t.Fatalf("round messages = %v", record["messages"])
	}
}

func TestSessionsDumpRecordsAnUpstreamError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream exploded"}}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	response := postSessions(t, handler, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "alice", "ses_err")
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}

	records := sessionJournal(t, dir, "alice", "ses_err")
	messages := journalMessages(records)
	if len(messages) != 1 {
		t.Fatalf("%d messages, want the user turn only", len(messages))
	}

	rounds, err := os.ReadFile(filepath.Join(dir, "alice", "ses_err", "rounds.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rounds), `"status":500`) {
		t.Fatalf("round record = %s", rounds)
	}
}

// A second dumper on the same root must not re-dump history: this is what makes
// a proxy restart safe.
func TestSessionsDumpSurvivesARestart(t *testing.T) {
	upstream := responsesUpstream(t, "the answer")
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice"))

	first := newTestHandler(t, path)
	postSessions(t, first, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]}]}`, "alice", "ses_restart")
	first.closeStats()

	second := newTestHandler(t, path)
	defer second.closeStats()
	// The client re-sends everything it has.
	postSessions(t, second, `{"model":"gw/m","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"the answer"}]}
	]}`, "alice", "ses_restart")

	records := sessionJournal(t, dir, "alice", "ses_restart")
	messages := journalMessages(records)
	if len(messages) != 3 {
		t.Fatalf("%d messages, want 3 (the echo was re-dumped):\n%v", len(messages), records)
	}
	users := 0
	for _, message := range messages {
		if role, _ := message["role"].(string); role == "user" {
			users++
		}
	}
	if users != 1 {
		t.Fatalf("%d user messages, want 1", users)
	}
}

// The dump must not depend on which provider protocol serves the model.
func TestSessionsDumpCapturesAnthropicStreams(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"anthropic answer\"}}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"message_stop\"}\n\n"))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+t.TempDir()+`"},
  "sessions": {"dump": {"dir": "`+dir+`", "usersWhitelist": {"alice": true}}},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "anthropic-messages", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/a", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	defer handler.closeStats()

	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"gw/a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.RemoteAddr = "127.0.0.1:50000"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Llm-Proxy-User", "alice")
	request.Header.Set("x-dsh-session-id", "ses_ant")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}

	messages := journalMessages(sessionJournal(t, dir, "alice", "ses_ant"))
	if len(messages) != 2 {
		t.Fatalf("%d messages, want user + assistant", len(messages))
	}
	parts, _ := messages[1]["parts"].([]any)
	part, _ := parts[0].(map[string]any)
	if text, _ := part["text"].(string); text != "anthropic answer" {
		t.Fatalf("assistant text = %q", text)
	}
}

// An empty identity is filed under "default", and the capability works as soon
// as a policy names it, even though the shipped whitelist never does.
func TestSessionsDumpFilesAnEmptyUserUnderDefault(t *testing.T) {
	upstream := responsesUpstream(t, "answer")
	defer upstream.Close()

	dir := t.TempDir()
	dumpConfig := `{"dir": "` + dir + `", "usersWhitelist": {"` + sessions.DefaultUser + `": true}}`
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+t.TempDir()+`"},
  "sessions": {"dump": `+dumpConfig+`},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	defer handler.closeStats()

	postSessions(t, handler, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "", "ses_anon")

	messages := journalMessages(sessionJournal(t, dir, sessions.DefaultUser, "ses_anon"))
	if len(messages) != 2 {
		t.Fatalf("%d messages, want user + assistant", len(messages))
	}
}

func TestSessionsOptionsResolveFromConfig(t *testing.T) {
	if opts := sessionsOptionsFor(proxyConfig{}); opts.Dir != "" {
		t.Fatalf("default options = %+v, want disabled", opts)
	}
	// A block with nobody enabled is still disabled: dumping is per user.
	if opts := sessionsOptionsFor(proxyConfig{Sessions: &configSessions{Dump: &configSessionsDump{UsersWhitelist: map[string]bool{"alice": false}}}}); opts.Dir != "" {
		t.Fatalf("options = %+v, want disabled", opts)
	}
	opts := sessionsOptionsFor(proxyConfig{Sessions: &configSessions{Dump: &configSessionsDump{
		UsersWhitelist: map[string]bool{"alice": true},
	}}})
	if opts.Dir != sessions.DefaultDir {
		t.Fatalf("dir = %q, want the default", opts.Dir)
	}
	if !opts.UsersWhitelist["alice"] {
		t.Fatalf("whitelist = %v", opts.UsersWhitelist)
	}
	// Caps are not configured in this release unless an operator sets them.
	if opts.MaxMessageBytes != 0 || opts.MaxSessionBytes != 0 {
		t.Fatalf("caps = %d/%d, want unlimited", opts.MaxMessageBytes, opts.MaxSessionBytes)
	}
}

func TestValidateSessionsConfig(t *testing.T) {
	cases := []struct {
		name    string
		config  *configSessions
		wantErr bool
	}{
		{"absent", nil, false},
		{"empty block", &configSessions{}, false},
		{"empty dump", &configSessions{Dump: &configSessionsDump{}}, false},
		{"negative message cap", &configSessions{Dump: &configSessionsDump{MaxMessageBytes: -1}}, true},
		{"negative session cap", &configSessions{Dump: &configSessionsDump{MaxSessionBytes: -1}}, true},
		{"blank user", &configSessions{Dump: &configSessionsDump{UsersWhitelist: map[string]bool{" ": true}}}, true},
		{"padded user", &configSessions{Dump: &configSessionsDump{UsersWhitelist: map[string]bool{" alice": true}}}, true},
		{"ordinary", &configSessions{Dump: &configSessionsDump{UsersWhitelist: map[string]bool{"alice": true}}}, false},
		{"title gen off", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{}}}, false},
		{"title gen enabled with nothing to match", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{Enabled: true}}}, true},
		{"title gen prompt only", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, PromptMatch: &configPromptMatch{Patterns: []string{"title"}},
		}}}, false},
		{"title gen tools only", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, ToolsMatch: &configToolsMatch{},
		}}}, false},
		{"title gen bad mode", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, PromptMatch: &configPromptMatch{Mode: "some", Patterns: []string{"t"}},
		}}}, true},
		{"title gen empty pattern", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, PromptMatch: &configPromptMatch{Patterns: []string{"  "}},
		}}}, true},
		{"title gen bad expect", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, ToolsMatch: &configToolsMatch{Expect: "maybe"},
		}}}, true},
		{"title gen negative maxCount", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, ToolsMatch: &configToolsMatch{MaxCount: intPtr(-1)},
		}}}, true},
		{"title gen names with absent", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, ToolsMatch: &configToolsMatch{Expect: "absent", Names: []string{"bash"}},
		}}}, true},
		{"title gen negative budget", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, BudgetMatch: &configBudgetMatch{MaxTokens: -1}, PromptMatch: &configPromptMatch{Patterns: []string{"t"}},
		}}}, true},
		{"title gen bad reasoning", &configSessions{Dump: &configSessionsDump{TitleGenRecognition: &configTitleGenRecognition{
			Enabled: true, ReasoningMatch: &configReasoningMatch{Expect: "sometimes"}, PromptMatch: &configPromptMatch{Patterns: []string{"t"}},
		}}}, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateSessionsConfig(testCase.config)
			if testCase.wantErr && err == nil {
				t.Fatal("want an error")
			}
			if !testCase.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// Every problem is reported at once, so one lint run fixes them all instead of
// revealing the next one after each edit.
func TestValidateSessionsConfigReportsEveryProblem(t *testing.T) {
	err := validateSessionsConfig(&configSessions{Dump: &configSessionsDump{
		MaxMessageBytes: -1,
		MaxSessionBytes: -2,
		UsersWhitelist:  map[string]bool{" ": true, " alice": true},
	}})
	if err == nil {
		t.Fatal("want an error")
	}
	message := err.Error()
	for _, want := range []string{"maxMessageBytes", "maxSessionBytes", "must not be empty", "leading or trailing spaces"} {
		if !strings.Contains(message, want) {
			t.Fatalf("error %q does not mention %q", message, want)
		}
	}
}

// A dump block that enables nobody is a warning, not an error: the proxy still
// starts, and lint says why nothing is written.
func TestSessionsDumpWarnsWhenNobodyIsEnabled(t *testing.T) {
	warnings := sessionsDumpWarnings(&configSessions{Dump: &configSessionsDump{}})
	if len(warnings) != 1 || warnings[0].severity != "warning" {
		t.Fatalf("warnings = %+v", warnings)
	}
	if got := sessionsDumpWarnings(&configSessions{Dump: &configSessionsDump{UsersWhitelist: map[string]bool{"alice": true}}}); len(got) != 0 {
		t.Fatalf("unexpected warnings: %+v", got)
	}
	if got := sessionsDumpWarnings(nil); len(got) != 0 {
		t.Fatalf("unexpected warnings: %+v", got)
	}
}

// The editor writes whatever the operator typed; a dump block must survive a
// normalize round trip with its directory expanded.
func TestSessionsDumpDirIsExpanded(t *testing.T) {
	config := normalizeProxyConfig(proxyConfig{Sessions: &configSessions{Dump: &configSessionsDump{Dir: "~/sessions-dump"}}})
	if strings.HasPrefix(config.Sessions.Dump.Dir, "~") {
		t.Fatalf("dir = %q, want it expanded", config.Sessions.Dump.Dir)
	}
}

// The dump must not slow a response down to the point of changing it: the client
// receives exactly the bytes the upstream sent.
func TestSessionsDumpForwardsTheResponseUnchanged(t *testing.T) {
	body := `data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"verbatim"}]}}` + "\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	response := postSessions(t, handler, `{"model":"gw/m","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "alice", "ses_verbatim")
	if response.Body.String() != body {
		t.Fatalf("client body =\n%s\nwant\n%s", response.Body.String(), body)
	}
}

// The dump is a side channel: a broken dump root must not fail the request.
func TestSessionsDumpFailureDoesNotFailTheRequest(t *testing.T) {
	upstream := responsesUpstream(t, "answer")
	defer upstream.Close()

	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.MkdirAll(blocked, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(blocked, 0o700)

	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, blocked, "alice")))
	defer handler.closeStats()

	response := postSessions(t, handler, `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "alice", "ses_blocked")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 even though the dump failed", response.Code)
	}
}

// Repeating a request verbatim after its answer was stored is not a no-op: the
// client did not send the assistant turn this time. It is not tampering either,
// so the record names the pending answer rather than claiming a rewritten
// history, and it must not append a second copy of the repeated user turn.
func TestSessionsDumpRecordsARepeatedRequestAsAPendingAnswer(t *testing.T) {
	upstream := responsesUpstream(t, "answer")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	body := `{"model":"gw/m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	postSessions(t, handler, body, "alice", "ses_dup")
	postSessions(t, handler, body, "alice", "ses_dup")

	rounds, err := os.ReadFile(filepath.Join(dir, "alice", "ses_dup", "rounds.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rounds)), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d round lines, want 2:\n%s", len(lines), rounds)
	}
	var second map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if second["rewind"] != "pending-answer" {
		t.Fatalf("second round = %s, want a pending-answer rewind", lines[1])
	}
	if appended, _ := second["appended"].(float64); appended != 0 {
		t.Fatalf("appended = %v, want 0 (the repeated turn is already stored)", second["appended"])
	}
	// Two user turns and two answers: the repeated user turn was not re-stored.
	if messages := journalMessages(sessionJournal(t, dir, "alice", "ses_dup")); len(messages) != 3 {
		t.Fatalf("%d messages, want 3 (one user turn + two answers):\n%v", len(messages), messages)
	}
}

func TestSessionsWriterUnwrapsForResponseController(t *testing.T) {
	base := httptest.NewRecorder()
	round := sessions.New(sessions.Options{Dir: t.TempDir(), UsersWhitelist: map[string]bool{"alice": true}})
	defer round.Close()

	started := round.Begin("alice", "ses_1", sessions.ProtocolResponses, map[string]any{"input": []any{}}, nil, time.Now())
	if started == nil {
		t.Fatal("round is nil")
	}
	writer := wrapSessionsWriter(base, &sessionsRecord{round: started})
	if writer == base {
		t.Fatal("the writer was not wrapped")
	}
	controller := http.NewResponseController(writer)
	if err := controller.Flush(); err != nil {
		t.Fatalf("flush through the wrapper: %v", err)
	}
	if !base.Flushed {
		t.Fatal("the flush did not reach the recorder")
	}
}
