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

	"github.com/xhd2015/llm-proxy/stats"
)

// statsDayFile seeds a stats directory with one day of events.
func statsDayFile(t *testing.T, dir string, events ...stats.Event) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(dir, "stats-"+time.Now().Format("2006-01-02")+".jsonl"))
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
}

// statsEvent builds one event whose window is inside the current hour.
func statsEvent(provider, model, account, runner string, count int, durationMs int64) stats.Event {
	now := time.Now()
	first := now.Add(-time.Duration(durationMs) * time.Millisecond)
	return stats.Event{
		Provider: provider, Model: model, Account: account, AgentRunner: runner, SessionID: "ses_test",
		Token: stats.Token{
			Count: count, CountSource: stats.CountFromUsage,
			FirstAt: first.Format(stats.TimeLayout), LastAt: now.Format(stats.TimeLayout), DurationMs: durationMs,
		},
	}
}

func TestAdminStatsServesTheAggregatedBoard(t *testing.T) {
	dir := t.TempDir()
	statsDayFile(t, dir, statsEvent("commandcode", "deepseek/deepseek-v4.1-flash-from-dsh", "xhd2015", "dsh", 900, 3000))
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+dir+`"},
  "providers": [{"name": "p", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "http://example.invalid/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "p", "providerModelName": "m", "clientModelName": "m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	defer handler.closeStats()

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/_llmproxy/stats?window=24h", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var board stats.Board
	if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if board.Totals.Rounds != 1 || board.Totals.Tokens != 900 {
		t.Fatalf("totals = %+v", board.Totals)
	}
	if len(board.Groups) != 1 || board.Groups[0].Provider != "commandcode" {
		t.Fatalf("groups = %+v", board.Groups)
	}
	if board.Groups[0].Rows[0].Accounts[0] != "xhd2015" {
		t.Fatalf("accounts = %v", board.Groups[0].Rows[0].Accounts)
	}
	if got, want := board.Totals.Weighted, 300.0; got < want-1 || got > want+1 {
		t.Fatalf("weighted = %v, want ~%v", got, want)
	}
}

func TestAdminStatsRejectsUnknownParameters(t *testing.T) {
	path := writeConfigFile(t, gatewayConfig("http://one.invalid/v1", "http://two.invalid/v1"))
	handler := newTestHandler(t, path)
	defer handler.closeStats()

	for _, target := range []string{
		"/_llmproxy/stats?window=5m",
		"/_llmproxy/stats?groupBy=model",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", target, response.Code)
		}
	}
}

func TestAdminStatsRequiresGET(t *testing.T) {
	path := writeConfigFile(t, gatewayConfig("http://one.invalid/v1", "http://two.invalid/v1"))
	handler := newTestHandler(t, path)
	defer handler.closeStats()

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/_llmproxy/stats", strings.NewReader("{}"))
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", response.Code)
	}
}

// The dashboard must stay readable when the proxy itself records nothing: a
// viewer opened next to a disabled proxy still shows what earlier runs wrote.
func TestAdminStatsReadsTheConfiguredDirectoryWhenRecordingIsOff(t *testing.T) {
	dir := t.TempDir()
	statsDayFile(t, dir, statsEvent("codex", "gpt-6-astra", "", "dsh", 100, 1000))
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"enabled": false, "dir": "`+dir+`"},
  "providers": [{"name": "p", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "http://example.invalid/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "p", "providerModelName": "m", "clientModelName": "m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	defer handler.closeStats()
	if handler.stats != nil {
		t.Fatal("stats.enabled=false must not open a recorder")
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/_llmproxy/stats", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var board stats.Board
	if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if board.Totals.Rounds != 1 {
		t.Fatalf("rounds = %d, want the file's one round", board.Totals.Rounds)
	}
}

func TestConfigWebStatsEndpoint(t *testing.T) {
	dir := t.TempDir()
	statsDayFile(t, dir, statsEvent("commandcode", "deepseek-v4", "lukaz", "codex", 500, 2000))
	store := webTestStore(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+dir+`"},
  "providers": [],
  "models": []
}`)
	handler := webTestHandler(store)

	response := webTestRequest(handler, "POST", "/api/stats", `{"window":"7d","groupBy":"provider-model"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var board stats.Board
	if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if board.Window != "7d" || board.Totals.Rounds != 1 || board.Totals.Tokens != 500 {
		t.Fatalf("board = %+v", board)
	}
	if len(board.Groups) != 1 || board.Groups[0].Rows[0].Runners[0] != "codex" {
		t.Fatalf("groups = %+v", board.Groups)
	}

	// An unknown window is a caller error, not a silent default.
	bad := webTestRequest(handler, "POST", "/api/stats", `{"window":"5m"}`)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", bad.Code)
	}
}

// The stats endpoint must not require a valid config draft: an operator
// diagnosing traffic usually has a config with no models at all.
func TestConfigWebStatsIgnoresDraftValidity(t *testing.T) {
	dir := t.TempDir()
	statsDayFile(t, dir, statsEvent("p", "m", "", "dsh", 10, 1000))
	store := webTestStore(t, `{"listen":"127.0.0.1:8890","stats":{"dir":"`+dir+`"},"providers":[],"models":[]}`)
	handler := webTestHandler(store)

	response := webTestRequest(handler, "POST", "/api/stats", `{"window":"24h"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
}

func TestStatsAttributionPrefersTheProviderSessionHeader(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("x-agent-runner", "dsh")
	request.Header.Set("x-dsh-session-id", "dsh-session")
	request.Header.Set("x-opencode-session", "opencode-session")

	runner, session, _ := statsAttribution(request, "x-opencode-session")
	if runner != "dsh" || session != "opencode-session" {
		t.Fatalf("attribution = %q/%q, want the configured session header", runner, session)
	}
	// Without a configured header the first known source wins.
	if _, session, _ := statsAttribution(request, ""); session != "dsh-session" {
		t.Fatalf("fallback session = %q", session)
	}
	// A request with no headers attributes nothing rather than guessing.
	empty := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if runner, session, user := statsAttribution(empty, ""); runner != "" || session != "" || user != "" {
		t.Fatalf("empty request = %q/%q", runner, session)
	}
}

// The identity on a round comes from the authenticating proxy in front of this
// process, and only from this machine: the header is an assertion with no proof
// of its own, so a remote client that sets it is ignored.
func TestStatsAttributionReadsTheProxiedUserFromLoopbackOnly(t *testing.T) {
	local := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	local.RemoteAddr = "127.0.0.1:5555"
	local.Header.Set("X-Llm-Proxy-User", "alice")
	if _, _, user := statsAttribution(local, ""); user != "alice" {
		t.Fatalf("user = %q, want alice", user)
	}

	remote := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	remote.RemoteAddr = "10.0.0.7:5555"
	remote.Header.Set("X-Llm-Proxy-User", "alice")
	if _, _, user := statsAttribution(remote, ""); user != "" {
		t.Fatalf("a remote request attributed user %q", user)
	}

	plain := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	plain.RemoteAddr = "127.0.0.1:5555"
	if _, _, user := statsAttribution(plain, ""); user != "" {
		t.Fatalf("user = %q, want empty", user)
	}
}

func TestStatsOptionsDefaultOnAndExplicitOff(t *testing.T) {
	if got := statsOptionsFor(proxyConfig{}); got.Dir != stats.DefaultDir {
		t.Fatalf("default = %+v, want the default directory", got)
	}
	off := false
	if got := statsOptionsFor(proxyConfig{Stats: &configStats{Enabled: &off}}); got.Dir != "" {
		t.Fatalf("disabled = %+v, want no recorder", got)
	}
	if got := statsOptionsFor(proxyConfig{Stats: &configStats{Dir: "/tmp/somewhere"}}); got.Dir != "/tmp/somewhere" {
		t.Fatalf("configured = %+v", got)
	}
}

// End to end through the HTTP surface: a proxied stream writes one line with
// the account, the runner, and the session id.
func TestStatsRoundIsRecordedForAProxiedStream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":7}}}\n\n"))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+dir+`"},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)

	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gw/m","stream":true}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-agent-runner", "dsh")
	request.Header.Set("x-dsh-session-id", "ses_e2e")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}

	// Close drains the queue, so the file is complete before assertions.
	handler.closeStats()

	file, err := os.Open(filepath.Join(dir, "stats-"+time.Now().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	var event stats.Event
	if err := decoder.Decode(&event); err != nil {
		t.Fatalf("no event recorded: %v", err)
	}
	if event.Provider != "gw" || event.Model != "gw/m" {
		t.Fatalf("event = %+v", event)
	}
	if event.AgentRunner != "dsh" || event.SessionID != "ses_e2e" {
		t.Fatalf("attribution = %+v", event)
	}
	if event.Token.Count != 7 || event.Token.CountSource != stats.CountFromUsage {
		t.Fatalf("token = %+v", event.Token)
	}
}

// A buffered upstream JSON body ends without a trailing newline; the round must
// still be recorded with the reported usage.
func TestStatsRoundIsRecordedForANonStreamingBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// json.Encoder would add a newline; a plain write is what most clients do.
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","usage":{"input_tokens":3,"output_tokens":11}}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+dir+`"},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)

	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gw/m","input":"hi"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	handler.closeStats()

	file, err := os.Open(filepath.Join(dir, "stats-"+time.Now().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatalf("no stats file: %v", err)
	}
	defer file.Close()
	var event stats.Event
	if err := json.NewDecoder(file).Decode(&event); err != nil {
		t.Fatalf("no event recorded for the buffered body: %v", err)
	}
	if event.Token.Count != 11 || event.Token.CountSource != stats.CountFromUsage {
		t.Fatalf("token = %+v", event.Token)
	}
	if event.Token.DurationMs != 0 {
		t.Fatalf("durationMs = %d, want 0 without a token window", event.Token.DurationMs)
	}
}

// A chat-completions stream must be sniffed as chat, so its token window exists
// and the round contributes a rate.
func TestStatsRoundIsRecordedForAChatStream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		send := func(chunk string) {
			_, _ = w.Write([]byte(chunk))
			// A real SSE upstream flushes per event; without the flush the client
			// sees one write and the token window collapses to zero.
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(5 * time.Millisecond)
		}
		send("data: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\n")
		send("data: {\"choices\":[{\"delta\":{\"content\":\"llo\"}}]}\n\n")
		send("data: [DONE]\n\n")
	}))
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+dir+`"},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)

	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gw/m","stream":true}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	handler.closeStats()

	file, err := os.Open(filepath.Join(dir, "stats-"+time.Now().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatalf("no stats file: %v", err)
	}
	defer file.Close()
	var event stats.Event
	if err := json.NewDecoder(file).Decode(&event); err != nil {
		t.Fatalf("no event recorded for the chat stream: %v", err)
	}
	if event.Token.Count != 2 || event.Token.CountSource != stats.CountFromEvents {
		t.Fatalf("token = %+v, want two counted deltas", event.Token)
	}
	if event.Token.DurationMs <= 0 {
		t.Fatalf("durationMs = %d, want a chat token window so the round has a rate", event.Token.DurationMs)
	}
}

func TestStatsForProtocolSplitsChatFromResponses(t *testing.T) {
	cases := []struct {
		protocol, path string
		want           stats.Protocol
	}{
		{"anthropic-messages", "/v1/messages", stats.ProtocolAnthropic},
		{"openai-responses", "/v1/responses", stats.ProtocolResponses},
		{"openai-responses", "/v1/chat/completions", stats.ProtocolChat},
		{"openai-responses", "/v1/chat/completions/", stats.ProtocolChat},
	}
	for _, tc := range cases {
		if got := statsForProtocol(tc.protocol, tc.path); got != tc.want {
			t.Fatalf("statsForProtocol(%q, %q) = %q, want %q", tc.protocol, tc.path, got, tc.want)
		}
	}
}

// The editor's stats endpoint must honour the runner filter: it is a control on
// the board, not a decoration.
func TestConfigWebStatsFiltersByRunner(t *testing.T) {
	dir := t.TempDir()
	statsDayFile(t, dir,
		statsEvent("commandcode", "deepseek-v4", "foxmail", "dsh", 500, 2000),
		statsEvent("codex", "gpt-6-astra", "", "grok", 100, 1000),
	)
	store := webTestStore(t, `{"listen":"127.0.0.1:8890","stats":{"dir":"`+dir+`"},"providers":[],"models":[]}`)
	handler := webTestHandler(store)

	response := webTestRequest(handler, "POST", "/api/stats", `{"window":"24h","runner":"grok"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var board stats.Board
	if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if board.Totals.Rounds != 1 || board.Totals.Tokens != 100 {
		t.Fatalf("totals = %+v, want only the grok round", board.Totals)
	}
	if len(board.Groups) != 1 || board.Groups[0].Provider != "codex" {
		t.Fatalf("groups = %+v, want only codex", board.Groups)
	}
	// Every runner stays selectable, and the filter is echoed for the UI.
	if len(board.RunnerOptions) != 2 || board.Runner != "grok" {
		t.Fatalf("runnerOptions = %v runner = %q", board.RunnerOptions, board.Runner)
	}
}

// The end-to-end path must record a positive first-token wait that is shorter
// than the whole response, and it must be measured from request arrival.
func TestStatsRoundRecordsFirstTokenLatency(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		// A deliberate wait before the first token, then a second one, so the
		// wait and the window are distinguishable.
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"a\"}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"b\"}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+dir+`"},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	issued := time.Now()
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gw/m","stream":true}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	elapsed := time.Since(issued)
	handler.closeStats()

	file, err := os.Open(filepath.Join(dir, "stats-"+time.Now().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var event stats.Event
	if err := json.NewDecoder(file).Decode(&event); err != nil {
		t.Fatal(err)
	}
	if event.Token.FirstTokenMs <= 0 {
		t.Fatalf("firstTokenMs = %d, want a positive wait", event.Token.FirstTokenMs)
	}
	if event.Token.FirstTokenMs > elapsed.Milliseconds()+5 {
		t.Fatalf("firstTokenMs = %d exceeds the whole request (%dms)", event.Token.FirstTokenMs, elapsed.Milliseconds())
	}
	if event.Token.DurationMs <= 0 {
		t.Fatalf("durationMs = %d, want the token window", event.Token.DurationMs)
	}
}

// A buffered response has no first token to wait for.
func TestStatsBufferedRoundHasNoFirstTokenLatency(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"output_tokens":5}}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+dir+`"},
  "providers": [{"name": "gw", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "`+upstream.URL+`/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "gw", "providerModelName": "upstream-m", "clientModelName": "gw/m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gw/m","input":"hi"}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(responseRecorder(), request)
	handler.closeStats()

	file, err := os.Open(filepath.Join(dir, "stats-"+time.Now().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var event stats.Event
	if err := json.NewDecoder(file).Decode(&event); err != nil {
		t.Fatal(err)
	}
	if event.Token.FirstTokenMs != 0 {
		t.Fatalf("firstTokenMs = %d, want 0 for a buffered round", event.Token.FirstTokenMs)
	}
}

// The board must carry the latency through to the API response.
func TestAdminStatsReportsFirstTokenPercentiles(t *testing.T) {
	dir := t.TempDir()
	e := statsEvent("commandcode", "deepseek-v4", "foxmail", "dsh", 500, 2000)
	e.Token.FirstTokenMs = 640
	statsDayFile(t, dir, e)
	path := writeConfigFile(t, `{
  "listen": "127.0.0.1:8890",
  "stats": {"dir": "`+dir+`"},
  "providers": [{"name": "p", "kind": "http-proxy", "credentials": [{"selected": true, "baseUrl": "http://example.invalid/v1", "dummyToken": "t"}]}],
  "models": [{"protocol": "openai-responses", "provider": "p", "providerModelName": "m", "clientModelName": "m", "reasoning": {"disabled": true}}]
}`)
	handler := newTestHandler(t, path)
	defer handler.closeStats()

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/_llmproxy/stats?window=24h", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var board stats.Board
	if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if board.Totals.FirstTokenP50 != 640 {
		t.Fatalf("p50 = %v, want 640", board.Totals.FirstTokenP50)
	}
	if board.Groups[0].Rows[0].FirstTokenP50 != 640 {
		t.Fatalf("row p50 = %v", board.Groups[0].Rows[0].FirstTokenP50)
	}
	if board.Recent[0].FirstTokenMs != 640 {
		t.Fatalf("recent = %+v", board.Recent[0])
	}
}

// responseRecorder is a tiny helper so the buffered test reads the same as the
// streaming one.
func responseRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }
