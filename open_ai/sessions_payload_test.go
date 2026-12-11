package openai

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xhd2015/llm-proxy/sessions"
)

// The audit must be able to recover what actually crossed the wire. These tests
// read the dumped files as an auditor would -- they do not consult the dumper's
// own structs -- because the failure they guard against is "the journal looks
// complete but the bytes are gone".

// roundDir returns the payload directory of one round.
func roundDir(t *testing.T, dir, user, session string) string {
	t.Helper()
	root := filepath.Join(dir, user, session, "rounds")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read rounds dir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no round payload written")
	}
	return filepath.Join(root, entries[len(entries)-1].Name())
}

// readPayload reads one raw file of a round.
func readPayload(t *testing.T, dir, user, session, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(roundDir(t, dir, user, session), name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

// multimodalUpstream answers with a fixed text and echoes an id, so the test can
// tell whether the response's own content reached the dump.
func multimodalUpstream(t *testing.T, answer string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Upstream-Trace", "trace-42")
		_, _ = w.Write([]byte(`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + answer + `"}]}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"response.completed","response":{"id":"resp_abc123","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + answer + `"}]}],"usage":{"output_tokens":5}}}` + "\n\n"))
	}))
}

// An inline image must survive verbatim. The reported verification used a data
// URL whose payload was a readable marker; hashing it made that marker
// unrecoverable and the audit useless.
func TestSessionsDumpKeepsInlineImageBytes(t *testing.T) {
	upstream := multimodalUpstream(t, "I see the image")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	const marker = "SEVMTE9fQVVESVRfSU1BR0U="
	body := `{"model":"gw/m","stream":true,"input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"what is in this image"},
		{"type":"input_image","image_url":"data:image/png;base64,` + marker + `"}
	]}]}`
	response := postSessions(t, handler, body, "alice", "ses_image")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}

	// The normalized journal must carry the payload, not a digest of it.
	journal, err := os.ReadFile(filepath.Join(dir, "alice", "ses_image", "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(journal), marker) {
		t.Fatalf("the image payload is missing from messages.jsonl:\n%s", journal)
	}
	if strings.Contains(string(journal), "sha256:") {
		t.Fatalf("the image was replaced by a digest:\n%s", journal)
	}

	// The request is reconstructed from the journal rather than kept as a second
	// copy: storing the whole history again every turn is the duplication the
	// dumper exists to avoid.
	rebuilt, err := sessions.Rebuild(filepath.Join(dir, "alice", "ses_image", "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	rebuiltBody, err := rebuilt[0].Body("input")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rebuiltBody), marker) {
		t.Fatalf("the image payload is not recoverable from the journal:\n%s", rebuiltBody)
	}
	// And nothing stored a full request copy.
	if _, err := os.Stat(filepath.Join(roundDir(t, dir, "alice", "ses_image"), "request.json")); err == nil {
		t.Fatal("the round stores a full request copy, which duplicates the history")
	}
}

// A request field this proxy has never heard of must still be recorded. The
// reported verification used store and safety_identifier.
func TestSessionsDumpKeepsUnknownRequestFields(t *testing.T) {
	upstream := multimodalUpstream(t, "ok")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	body := `{"model":"gw/m","stream":true,"store":false,"safety_identifier":"audit-marker",
		"service_tier":"flex","prompt_cache_key":"cache-9","temperature":0.25,
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	if response := postSessions(t, handler, body, "alice", "ses_fields"); response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}

	journal, err := os.ReadFile(filepath.Join(dir, "alice", "ses_fields", "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	settings := settingsLineOf(t, string(journal))

	// store:false is the interesting one: a normalizer that drops falsy values
	// would lose it, and "the client asked for no storage" is exactly what an
	// auditor needs to know.
	storedSettings, ok := settings["value"].(map[string]any)
	if !ok {
		t.Fatalf("settings line holds no value: %v", settings)
	}
	if value, exists := storedSettings["store"]; !exists || value != false {
		t.Fatalf("store=false was not recorded: %v", storedSettings["store"])
	}
	if got, _ := storedSettings["safety_identifier"].(string); got != "audit-marker" {
		t.Fatalf("safety_identifier = %q, want the client's value", got)
	}
	if got, _ := storedSettings["service_tier"].(string); got != "flex" {
		t.Fatalf("service_tier = %q, want the client's value", got)
	}
	if got, _ := storedSettings["prompt_cache_key"].(string); got != "cache-9" {
		t.Fatalf("prompt_cache_key = %q, want the client's value", got)
	}
	if !strings.Contains(string(journal), `"specific"`) && !strings.Contains(string(journal), "settings") {
		t.Fatalf("no settings line: %s", journal)
	}

	// The rebuilt request holds every field, including the ones this proxy does
	// not model, without a second copy on disk.
	rebuilt, err := sessions.Rebuild(filepath.Join(dir, "alice", "ses_fields", "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	rebuiltBody, err := rebuilt[0].Body("input")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"audit-marker", "safety_identifier", "service_tier", "prompt_cache_key", `"store":false`} {
		if !strings.Contains(string(rebuiltBody), want) {
			t.Fatalf("the rebuilt request lost %q:\n%s", want, rebuiltBody)
		}
	}
}

// settingsLineOf returns the last settings line of a journal.
func settingsLineOf(t *testing.T, journal string) map[string]any {
	t.Helper()
	var found map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(journal), "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			t.Fatalf("decode %q: %v", raw, err)
		}
		if record["kind"] == "settings" {
			found = record
		}
	}
	if found == nil {
		t.Fatalf("no settings line in:\n%s", journal)
	}
	return found
}

// The response's own content -- its id, its usage, its headers, and the bytes
// the client received -- must be recoverable, not just summarized by a status
// code and a length.
func TestSessionsDumpKeepsResponseContentAndMetadata(t *testing.T) {
	upstream := multimodalUpstream(t, "the answer text")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	if response := postSessions(t, handler, `{"model":"gw/m","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, "alice", "ses_resp"); response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}

	// The raw response stream, exactly as the client received it.
	stream := readPayload(t, dir, "alice", "ses_resp", "response.txt")
	if !strings.Contains(stream, "resp_abc123") {
		t.Fatalf("the response id is missing from the raw stream:\n%s", stream)
	}
	if !strings.Contains(stream, "output_tokens") {
		t.Fatalf("the usage block is missing from the raw stream:\n%s", stream)
	}

	// The metadata file: status, byte counts, and the headers the client saw.
	meta := readPayload(t, dir, "alice", "ses_resp", "meta.json")
	var decoded map[string]any
	if err := json.Unmarshal([]byte(meta), &decoded); err != nil {
		t.Fatalf("meta.json is not JSON: %v", err)
	}
	if decoded["status"] != float64(200) {
		t.Fatalf("status = %v", decoded["status"])
	}
	if bytes, _ := decoded["responseBytes"].(float64); bytes <= 0 {
		t.Fatalf("responseBytes = %v, want the real size", decoded["responseBytes"])
	}
	headers, ok := decoded["headers"].(map[string]any)
	if !ok {
		t.Fatalf("headers missing from meta.json: %s", meta)
	}
	// A header the upstream set must be visible; the content type decides how
	// the body is read, so it is the one an auditor checks first.
	if _, exists := headers["Content-Type"]; !exists {
		t.Fatalf("Content-Type missing from recorded headers: %v", headers)
	}
}

// The round record must not contradict the files: if it names a size, that size
// is what is on disk.
func TestSessionsDumpRoundRecordReconcilesWithPayload(t *testing.T) {
	upstream := multimodalUpstream(t, "answer")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	body := `{"model":"gw/m","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	postSessions(t, handler, body, "alice", "ses_recon")

	rounds, err := os.ReadFile(filepath.Join(dir, "alice", "ses_recon", "rounds.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(rounds))), &record); err != nil {
		t.Fatal(err)
	}
	if got, want := record["requestBytes"], float64(len(body)); got != want {
		t.Fatalf("requestBytes = %v, want %v", got, want)
	}
	// The byte identity of the request is still recoverable without keeping the
	// bytes: the record carries its size and its sha256.
	hash, _ := record["requestSha256"].(string)
	if hash == "" {
		t.Fatal("the round record carries no request hash")
	}
	meta, err := os.ReadFile(filepath.Join(roundDir(t, dir, "alice", "ses_recon"), "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(meta), hash) {
		t.Fatalf("meta.json and the round record disagree about the request identity:\n%s", meta)
	}
}

// Incremental storage still holds: the payload files are per round, but the
// conversation journal must not grow by the whole history each turn.
func TestSessionsDumpDedupesHistoryWhileKeepingPayloads(t *testing.T) {
	upstream := multimodalUpstream(t, "answer")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	turnOne := `{"model":"gw/m","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]}]}`
	turnTwo := `{"model":"gw/m","stream":true,"input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"two"}]}
	]}`
	postSessions(t, handler, turnOne, "alice", "ses_both")
	postSessions(t, handler, turnTwo, "alice", "ses_both")

	journal, err := os.ReadFile(filepath.Join(dir, "alice", "ses_both", "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	messages := 0
	for _, raw := range strings.Split(strings.TrimSpace(string(journal)), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			t.Fatal(err)
		}
		if record["kind"] == "message" {
			messages++
		}
	}
	if messages != 4 {
		t.Fatalf("%d messages, want 4 (the echo must not be re-appended):\n%s", messages, journal)
	}

	// Both rounds keep their own response, so nothing is lost by deduping the
	// conversation, and neither keeps a request copy: a request is rebuilt from
	// the journal, which stores each message once.
	root := filepath.Join(dir, "alice", "ses_both", "rounds")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("%d round dirs, want 2", len(entries))
	}
	for _, entry := range entries {
		if _, err := os.Stat(filepath.Join(root, entry.Name(), "response.txt")); err != nil {
			t.Fatalf("round %s has no response payload: %v", entry.Name(), err)
		}
		if _, err := os.Stat(filepath.Join(root, entry.Name(), "request.json")); err == nil {
			t.Fatalf("round %s stores a full request copy, duplicating the history", entry.Name())
		}
	}
}

// The image's media type must be readable structurally, so a reader does not have
// to parse a data URL to learn what the model was shown.
func TestSessionsDumpRecordsImageMediaType(t *testing.T) {
	upstream := multimodalUpstream(t, "ok")
	defer upstream.Close()

	dir := t.TempDir()
	handler := newTestHandler(t, writeConfigFile(t, sessionsConfig(t, upstream.URL, dir, "alice")))
	defer handler.closeStats()

	body := `{"model":"gw/m","stream":true,"input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"describe"},
		{"type":"input_image","image_url":"data:image/jpeg;base64,/9j/4AAQ"}
	]}]}`
	postSessions(t, handler, body, "alice", "ses_mime")

	journal, err := os.ReadFile(filepath.Join(dir, "alice", "ses_mime", "messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(journal), `"mimeType":"image/jpeg"`) {
		t.Fatalf("media type not recorded structurally:\n%s", journal)
	}
	if !strings.Contains(string(journal), `"encoding":"base64"`) {
		t.Fatalf("encoding not recorded:\n%s", journal)
	}
}
