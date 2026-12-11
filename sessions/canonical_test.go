package sessions

import (
	"encoding/json"
	"strings"
	"testing"
)

// decode parses a request literal the way the proxy hands it over.
func decode(t *testing.T, literal string) map[string]any {
	t.Helper()
	var request map[string]any
	if err := json.Unmarshal([]byte(literal), &request); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	return request
}

// captureStream feeds an SSE literal to a capture and returns its messages.
func captureStream(t *testing.T, protocol, stream string) []Message {
	t.Helper()
	capture := newCapture(protocol)
	capture.Write([]byte(stream))
	return capture.Finish()
}

// digestOf returns the single digest of a one-message slice.
func digestOf(t *testing.T, messages []Message) string {
	t.Helper()
	if len(messages) != 1 {
		t.Fatalf("%d messages, want 1: %+v", len(messages), messages)
	}
	return messages[0].digest()
}

// The property the whole incremental design rests on: the assistant turn we
// wrote from the response must digest the same as the turn the client echoes
// back on the next request. If these diverge, every turn looks like rewritten
// history and the journal re-appends the entire conversation.
func TestDigestMatchesBetweenResponseAndEcho(t *testing.T) {
	t.Run("responses", func(t *testing.T) {
		stream := "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"the answer\"}]}}\n\n"
		captured := captureStream(t, ProtocolResponses, stream)
		request := parseResponsesRequest(decode(t, `{
			"model": "m",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "why"}]},
				{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "the answer"}]}
			]
		}`))
		if len(request.messages) != 2 {
			t.Fatalf("request messages = %+v", request.messages)
		}
		if got, want := digestOf(t, captured), request.messages[1].digest(); got != want {
			t.Fatalf("response digest %q != echo digest %q\nresponse: %+v\necho: %+v", got, want, captured[0], request.messages[1])
		}
	})

	t.Run("chat", func(t *testing.T) {
		stream := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"the ans\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"wer\"}}]}\n\n"
		captured := captureStream(t, ProtocolChat, stream)
		request := parseChatRequest(decode(t, `{
			"model": "m",
			"messages": [
				{"role": "user", "content": "why"},
				{"role": "assistant", "content": "the answer"}
			]
		}`))
		if got, want := digestOf(t, captured), request.messages[1].digest(); got != want {
			t.Fatalf("response digest %q != echo digest %q\nresponse: %+v\necho: %+v", got, want, captured[0], request.messages[1])
		}
	})

	t.Run("anthropic text", func(t *testing.T) {
		stream := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"the answer\"}}\n\n" +
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
		captured := captureStream(t, ProtocolAnthropic, stream)
		request := parseAnthropicRequest(decode(t, `{
			"model": "m",
			"messages": [
				{"role": "user", "content": "why"},
				{"role": "assistant", "content": [{"type": "text", "text": "the answer"}]}
			]
		}`))
		if got, want := digestOf(t, captured), request.messages[1].digest(); got != want {
			t.Fatalf("response digest %q != echo digest %q\nresponse: %+v\necho: %+v", got, want, captured[0], request.messages[1])
		}
	})

	t.Run("anthropic tool use", func(t *testing.T) {
		stream := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"read\",\"input\":{}}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\"}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"a.go\\\"}\"}}\n\n" +
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
		captured := captureStream(t, ProtocolAnthropic, stream)
		request := parseAnthropicRequest(decode(t, `{
			"model": "m",
			"messages": [
				{"role": "assistant", "content": [{"type": "tool_use", "id": "tu_1", "name": "read", "input": {"path": "a.go"}}]}
			]
		}`))
		if got, want := digestOf(t, captured), request.messages[0].digest(); got != want {
			t.Fatalf("response digest %q != echo digest %q\nresponse: %+v\necho: %+v", got, want, captured[0], request.messages[0])
		}
	})

	t.Run("responses function call", func(t *testing.T) {
		stream := "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}\n\n"
		captured := captureStream(t, ProtocolResponses, stream)
		request := parseResponsesRequest(decode(t, `{
			"model": "m",
			"input": [
				{"type": "function_call", "call_id": "call_1", "name": "read", "arguments": "{\"path\": \"a.go\"}"}
			]
		}`))
		if got, want := digestOf(t, captured), request.messages[0].digest(); got != want {
			t.Fatalf("response digest %q != echo digest %q\nresponse: %+v\necho: %+v", got, want, captured[0], request.messages[0])
		}
	})
}

// Every protocol must keep a tool call's payload, not just its name. Comparing
// digests would not catch a field read from the wrong key, because the request
// and the response would lose it identically.
func TestToolCallArgumentsSurviveEveryProtocol(t *testing.T) {
	t.Run("responses", func(t *testing.T) {
		captured := captureStream(t, ProtocolResponses,
			"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}\n\n")
		if len(captured) != 1 || len(captured[0].Parts) != 1 {
			t.Fatalf("messages = %+v", captured)
		}
		part := captured[0].Parts[0]
		if part.Type != PartToolCall {
			t.Fatalf("part type = %q", part.Type)
		}
		if got := string(part.Args); got != `{"path":"a.go"}` {
			t.Fatalf("args = %q, want the payload preserved", got)
		}
		if part.Name != "read" || part.CallID != "c1" {
			t.Fatalf("part = %+v", part)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		captured := captureStream(t, ProtocolAnthropic,
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"read\",\"input\":{}}}\n\n"+
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}\n\n"+
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		if len(captured) != 1 || len(captured[0].Parts) != 1 {
			t.Fatalf("messages = %+v", captured)
		}
		part := captured[0].Parts[0]
		if got := string(part.Args); got != `{"path":"a.go"}` {
			t.Fatalf("args = %q, want the payload preserved", got)
		}
	})

	t.Run("chat", func(t *testing.T) {
		// A chat stream splits one call's arguments across deltas: the first
		// carries the id and name, later ones only arguments.
		first := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read","arguments":"{\"path\":"}}]}}]}`
		second := `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}}]}}]}`
		captured := captureStream(t, ProtocolChat, "data: "+first+"\n\ndata: "+second+"\n\n")
		if len(captured) != 1 || len(captured[0].Parts) != 1 {
			t.Fatalf("messages = %+v", captured)
		}
		part := captured[0].Parts[0]
		if got := string(part.Args); got != `{"path":"a.go"}` {
			t.Fatalf("args = %q, want split arguments reassembled", got)
		}
	})
}

// A tool result must keep its output and its link to the call.
func TestToolResultKeepsItsOutput(t *testing.T) {
	shape := parseResponsesRequest(decode(t, `{
		"input": [{"type": "function_call_output", "call_id": "c1", "output": "package main"}]
	}`))
	if len(shape.messages) != 1 || len(shape.messages[0].Parts) != 1 {
		t.Fatalf("messages = %+v", shape.messages)
	}
	part := shape.messages[0].Parts[0]
	if part.Type != PartToolResult || part.Output != "package main" || part.CallID != "c1" {
		t.Fatalf("part = %+v", part)
	}
}

// Reasoning is stored but must not decide alignment: clients strip it when they
// echo an assistant turn, so a digest that included it would never match.
func TestDigestIgnoresThinking(t *testing.T) {
	stream := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"secret reasoning\"}}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"the answer\"}}\n\n"
	captured := captureStream(t, ProtocolAnthropic, stream)

	withThinking := parseAnthropicRequest(decode(t, `{
		"model": "m",
		"messages": [{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "secret reasoning"},
			{"type": "text", "text": "the answer"}
		]}]
	}`))
	withoutThinking := parseAnthropicRequest(decode(t, `{
		"model": "m",
		"messages": [{"role": "assistant", "content": [{"type": "text", "text": "the answer"}]}]
	}`))

	got := digestOf(t, captured)
	if got != withThinking.messages[0].digest() {
		t.Fatalf("digest with thinking = %q, echo = %q", got, withThinking.messages[0].digest())
	}
	if got != withoutThinking.messages[0].digest() {
		t.Fatalf("stripped echo digest = %q, want %q", withoutThinking.messages[0].digest(), got)
	}
	// The reasoning is still in the record.
	if len(captured[0].Parts) != 2 || captured[0].Parts[0].Type != PartThinking {
		t.Fatalf("stored parts = %+v, want the thinking part kept", captured[0].Parts)
	}
}

// A message whose only content is reasoning has no alignment key, so it can
// never make the prefix stop matching on its own.
func TestDigestIsEmptyForReasoningOnlyMessages(t *testing.T) {
	message := Message{Role: "assistant", Parts: []Part{{Type: PartThinking, Text: "only thoughts"}}}
	if digest := message.digest(); digest != "" {
		t.Fatalf("digest = %q, want empty", digest)
	}
	empty := Message{Role: "assistant"}
	if digest := empty.digest(); digest != "" {
		t.Fatalf("empty message digest = %q, want empty", digest)
	}
}

// Tool arguments arrive as a JSON string in one protocol and an inline object in
// another; both must digest the same, including whitespace differences.
func TestToolArgumentsNormalizeAcrossShapes(t *testing.T) {
	object := Part{Type: PartToolCall, Name: "read", CallID: "c1", Args: normalizeArgs([]byte(`{"path":"a.go"}`))}
	spaced := Part{Type: PartToolCall, Name: "read", CallID: "c1", Args: normalizeArgs([]byte(`{ "path" : "a.go" }`))}

	first := Message{Role: "assistant", Parts: []Part{object}}.digest()
	second := Message{Role: "assistant", Parts: []Part{spaced}}.digest()
	if first != second {
		t.Fatalf("argument whitespace changed the digest: %q != %q", first, second)
	}
	if first == "" {
		t.Fatal("digest is empty")
	}
}

// A large integer inside a tool argument must not be rounded through float64.
func TestToolArgumentsKeepNumberPrecision(t *testing.T) {
	args := normalizeArgs([]byte(`{"limit":1234567890123456789}`))
	if got := string(args); got != `{"limit":1234567890123456789}` {
		t.Fatalf("args = %s, want the literal preserved", got)
	}
}

func TestParseRequestKeepsSystemPromptOutOfTheMessageList(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		literal  string
		system   string
		messages int
	}{
		{
			name:     "responses instructions",
			protocol: ProtocolResponses,
			literal:  `{"instructions":"be brief","input":[{"role":"user","content":"hi"}]}`,
			system:   "be brief",
			messages: 1,
		},
		{
			name:     "responses system item",
			protocol: ProtocolResponses,
			literal:  `{"input":[{"type":"message","role":"system","content":[{"type":"input_text","text":"be brief"}]},{"role":"user","content":"hi"}]}`,
			system:   "be brief",
			messages: 1,
		},
		{
			name:     "chat system message",
			protocol: ProtocolChat,
			literal:  `{"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`,
			system:   "be brief",
			messages: 1,
		},
		{
			name:     "anthropic system",
			protocol: ProtocolAnthropic,
			literal:  `{"system":"be brief","messages":[{"role":"user","content":"hi"}]}`,
			system:   "be brief",
			messages: 1,
		},
		{
			name:     "anthropic system blocks",
			protocol: ProtocolAnthropic,
			literal:  `{"system":[{"type":"text","text":"be brief"}],"messages":[{"role":"user","content":"hi"}]}`,
			system:   "be brief",
			messages: 1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			shape := parseRequest(testCase.protocol, decode(t, testCase.literal))
			if shape.instructions != testCase.system {
				t.Fatalf("instructions = %q, want %q", shape.instructions, testCase.system)
			}
			if len(shape.messages) != testCase.messages {
				t.Fatalf("%d messages, want %d: %+v", len(shape.messages), testCase.messages, shape.messages)
			}
		})
	}
}

func TestParseRequestReadsAPlainStringInput(t *testing.T) {
	shape := parseResponsesRequest(decode(t, `{"input":"just a question"}`))
	if len(shape.messages) != 1 || shape.messages[0].Role != "user" {
		t.Fatalf("messages = %+v", shape.messages)
	}
	if got := shape.messages[0].Parts[0].Text; got != "just a question" {
		t.Fatalf("text = %q", got)
	}
}

func TestParseRequestFoldsRoles(t *testing.T) {
	chat := parseChatRequest(decode(t, `{"messages":[{"role":"developer","content":"x"},{"role":"tool","content":"y","tool_call_id":"c1"}]}`))
	if chat.instructions != "x" {
		t.Fatalf("developer message became %q, want an instruction", chat.instructions)
	}
	if len(chat.messages) != 1 || chat.messages[0].Role != "user" {
		t.Fatalf("messages = %+v", chat.messages)
	}
	if chat.messages[0].Parts[0].Type != PartToolResult {
		t.Fatalf("parts = %+v, want a tool result", chat.messages[0].Parts)
	}
}

// The envelope must not repeat the conversation: a change is recorded once, and
// an unchanged envelope produces no line at all.
func TestEnvelopeCoversCallSettingsOnly(t *testing.T) {
	request := decode(t, `{
		"model": "m",
		"temperature": 0.2,
		"tools": [{"type": "function", "function": {"name": "read"}}],
		"input": [{"role": "user", "content": "this must not reach the envelope"}]
	}`)
	envelope := envelopeOf(request)
	if len(envelope) == 0 {
		t.Fatal("envelope is empty")
	}
	var decoded map[string]any
	if err := json.Unmarshal(envelope, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, exists := decoded["input"]; exists {
		t.Fatalf("envelope holds the conversation: %s", envelope)
	}
	for _, key := range []string{"temperature", "tools"} {
		if _, exists := decoded[key]; !exists {
			t.Fatalf("envelope is missing %q: %s", key, envelope)
		}
	}
}

// The model belongs to the envelope: a round must be reproducible with the
// model the client asked for, and the proxy rewrites the body's model before
// forwarding, so the client's name is not recoverable from anywhere else.
func TestEnvelopeKeepsTheModelAndNothingElse(t *testing.T) {
	envelope := envelopeOf(decode(t, `{"model":"m","input":[]}`))
	var decoded map[string]any
	if err := json.Unmarshal(envelope, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["model"] != "m" {
		t.Fatalf("envelope = %s, want the client's model", envelope)
	}
	if _, exists := decoded["input"]; exists {
		t.Fatalf("envelope holds the conversation: %s", envelope)
	}
	if len(decoded) != 1 {
		t.Fatalf("envelope = %s, want only the model", envelope)
	}
}

// A non-streaming body ends without a newline; the capture must still parse it.
func TestCaptureReadsABufferedBody(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		body     string
		want     string
	}{
		{
			name:     "responses",
			protocol: ProtocolResponses,
			body:     `{"id":"resp_1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"the answer"}]}],"usage":{"output_tokens":11}}`,
			want:     "the answer",
		},
		{
			name:     "chat",
			protocol: ProtocolChat,
			body:     `{"choices":[{"message":{"role":"assistant","content":"the answer"}}],"usage":{"completion_tokens":11}}`,
			want:     "the answer",
		},
		{
			name:     "anthropic",
			protocol: ProtocolAnthropic,
			body:     `{"type":"message","role":"assistant","content":[{"type":"text","text":"the answer"}],"usage":{"output_tokens":11}}`,
			want:     "the answer",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			capture := newCapture(testCase.protocol)
			capture.Write([]byte(testCase.body))
			messages := capture.Finish()
			if len(messages) != 1 {
				t.Fatalf("%d messages, want 1: %+v", len(messages), messages)
			}
			if got := joinText(messages[0].Parts); got != testCase.want {
				t.Fatalf("text = %q, want %q", got, testCase.want)
			}
			if capture.usage != 11 {
				t.Fatalf("usage = %d, want 11", capture.usage)
			}
		})
	}
}

// A body split across writes must still parse, and a split must not depend on
// line boundaries for a buffered body.
func TestCaptureHandlesSplitWrites(t *testing.T) {
	capture := newCapture(ProtocolChat)
	body := `{"choices":[{"message":{"role":"assistant","content":"split answer"}}]}`
	for index := 0; index < len(body); index += 7 {
		end := index + 7
		if end > len(body) {
			end = len(body)
		}
		capture.Write([]byte(body[index:end]))
	}
	messages := capture.Finish()
	if len(messages) != 1 || joinText(messages[0].Parts) != "split answer" {
		t.Fatalf("messages = %+v", messages)
	}
}

func TestCaptureReadsSSESplitAcrossWrites(t *testing.T) {
	capture := newCapture(ProtocolResponses)
	stream := "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"chunked\"}]}}\n\n"
	for index := 0; index < len(stream); index += 9 {
		end := index + 9
		if end > len(stream) {
			end = len(stream)
		}
		capture.Write([]byte(stream[index:end]))
	}
	messages := capture.Finish()
	if len(messages) != 1 || joinText(messages[0].Parts) != "chunked" {
		t.Fatalf("messages = %+v", messages)
	}
}

// An error response carries no assistant turn; the capture must stay empty
// rather than invent one.
func TestCaptureOfAnErrorBodyYieldsNoMessages(t *testing.T) {
	capture := newCapture(ProtocolResponses)
	capture.Write([]byte(`{"error":{"message":"upstream exploded"}}`))
	if messages := capture.Finish(); len(messages) != 0 {
		t.Fatalf("messages = %+v, want none", messages)
	}
}

// A keepalive-only stream says nothing, so it must not be stored as an empty
// assistant turn.
func TestCaptureOfKeepalivesYieldsNoMessages(t *testing.T) {
	capture := newCapture(ProtocolResponses)
	capture.Write([]byte(": keepalive\n\n"))
	capture.Write([]byte("data: {\"type\":\"response.created\"}\n\n"))
	if messages := capture.Finish(); len(messages) != 0 {
		t.Fatalf("messages = %+v, want none", messages)
	}
}

// The completed event's output is authoritative; the per-item events are only a
// fallback for upstreams that never send it.
func TestCapturePrefersCompletedOutput(t *testing.T) {
	stream := "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"partial\"}]}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"final\"}]}]}}\n\n"
	messages := captureStream(t, ProtocolResponses, stream)
	if len(messages) != 1 || joinText(messages[0].Parts) != "final" {
		t.Fatalf("messages = %+v, want the completed output", messages)
	}
}

// An image must survive intact: an audit that cannot reproduce the bytes the
// model was shown is not an audit. The payload stays verbatim and the media type
// is recorded beside it.
func TestImagePartsKeepTheirBytes(t *testing.T) {
	const payload = "iVBORw0KGgoAAAANSUhEUg=="
	dataURL := "data:image/png;base64," + payload

	t.Run("openai image_url", func(t *testing.T) {
		parts := appendPart(nil, map[string]any{
			"type":      "image",
			"image_url": map[string]any{"url": dataURL},
		})
		if len(parts) != 1 || parts[0].Type != PartImage {
			t.Fatalf("parts = %+v", parts)
		}
		if parts[0].Text != dataURL {
			t.Fatalf("text = %q, want the data URL verbatim", parts[0].Text)
		}
		if parts[0].MimeType != "image/png" || parts[0].Encoding != "base64" {
			t.Fatalf("part = %+v, want image/png base64", parts[0])
		}
	})

	t.Run("anthropic source", func(t *testing.T) {
		parts := appendPart(nil, map[string]any{
			"type":   "image",
			"source": map[string]any{"type": "base64", "media_type": "image/jpeg", "data": payload},
		})
		if len(parts) != 1 {
			t.Fatalf("parts = %+v", parts)
		}
		if parts[0].MimeType != "image/jpeg" {
			t.Fatalf("mimeType = %q", parts[0].MimeType)
		}
		// The provider split the media type from the bytes; the journal rebuilds
		// the single data URL form so both protocols read the same way.
		if want := "data:image/jpeg;base64," + payload; parts[0].Text != want {
			t.Fatalf("text = %q, want %q", parts[0].Text, want)
		}
	})

	t.Run("plain url", func(t *testing.T) {
		parts := appendPart(nil, map[string]any{"type": "image", "url": "https://example.com/a.png"})
		if len(parts) != 1 || parts[0].Text != "https://example.com/a.png" {
			t.Fatalf("parts = %+v, want the URL kept", parts)
		}
		if parts[0].MimeType != "" || parts[0].Encoding != "" {
			t.Fatalf("part = %+v, want no data-URL metadata on a remote reference", parts[0])
		}
	})
}

// The old behaviour hashed an inline image, which made the bytes unrecoverable.
// This test states the property that replaced it.
func TestImagePayloadIsNotReplacedByADigest(t *testing.T) {
	payload := strings.Repeat("QUJD", 4096) // 16 KiB of base64
	parts := appendPart(nil, map[string]any{
		"type":      "image",
		"image_url": map[string]any{"url": "data:image/png;base64," + payload},
	})
	if len(parts) != 1 {
		t.Fatalf("parts = %+v", parts)
	}
	if !strings.Contains(parts[0].Text, payload) {
		t.Fatalf("payload was not preserved: %q", parts[0].Text[:min(60, len(parts[0].Text))])
	}
	if strings.HasPrefix(parts[0].Text, "sha256:") {
		t.Fatalf("image was replaced by a digest: %q", parts[0].Text)
	}
}
