package commandcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// realTranscript is the event sequence observed from a live /alpha/generate
// call that reasoned, then answered with text, then called a tool. Note that
// tool-input-start arrives before text-end, and reasoning-end arrives after
// text-start, so the encoder must close the open block before opening the next.
const realTranscript = `{"type":"start"}
{"type":"start-step","request":{"body":{"maxOutputTokens":2048}},"warnings":[]}
{"type":"reasoning-start","id":"reasoning-0"}
{"type":"reasoning-delta","id":"reasoning-0","text":"The"}
{"type":"text-start","id":"txt-0"}
{"type":"reasoning-end","id":"reasoning-0"}
{"type":"text-delta","id":"txt-0","text":"I"}
{"type":"text-delta","id":"txt-0","text":"'ll check"}
{"type":"tool-input-start","id":"call_abc","toolName":"get_weather","dynamic":false}
{"type":"tool-input-delta","id":"call_abc","delta":"{\"city\""}
{"type":"tool-input-delta","id":"call_abc","delta":":\"Paris\"}"}
{"type":"text-end","id":"txt-0"}
{"type":"tool-input-end","id":"call_abc"}
{"type":"tool-call","toolCallId":"call_abc","toolName":"get_weather","input":{"city":"Paris"}}
{"type":"finish-step","finishReason":"tool-calls","rawFinishReason":"tool_calls","usage":{"inputTokens":7859,"outputTokens":71,"inputTokenDetails":{"noCacheTokens":307,"cacheReadTokens":7552},"outputTokenDetails":{"textTokens":49,"reasoningTokens":22}}}
{"type":"finish","finishReason":"tool-calls","rawFinishReason":"tool_calls","totalUsage":{"inputTokens":7859,"outputTokens":71}}
{"type":"provider-metadata","x":1}
`

// reasoningTranscript is the reasoning-only prefix of a live /alpha/generate
// call, followed by a plain text answer.
const reasoningTranscript = `{"type":"reasoning-start","id":"r0"}
{"type":"reasoning-delta","id":"r0","text":"We"}
{"type":"reasoning-delta","id":"r0","text":" need"}
{"type":"reasoning-delta","id":"r0","text":" 391"}
{"type":"reasoning-end","id":"r0"}
{"type":"text-delta","id":"t0","text":"391"}
{"type":"finish","finishReason":"stop","totalUsage":{"inputTokens":10,"outputTokens":5}}
`

var testAlphaTools = []alphaTool{{Name: "get_weather"}, {Name: "f"}}

type sseEvent struct {
	Event string
	Data  map[string]any
}

func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var out []sseEvent
	for _, block := range strings.Split(body, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		ev := sseEvent{Data: map[string]any{}}
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev.Data); err != nil {
					t.Fatalf("bad SSE data %q: %v", line, err)
				}
			}
		}
		out = append(out, ev)
	}
	return out
}

func collectSSE(t *testing.T, transcript string) []sseEvent {
	t.Helper()
	return collectSSECoalesce(t, transcript, false)
}

func collectSSECoalesce(t *testing.T, transcript string, coalesce bool) []sseEvent {
	t.Helper()
	rec := httptest.NewRecorder()
	sink := newSSESink(rec, "test-model", "msg_test", coalesce, false)
	if err := decodeAlpha(strings.NewReader(transcript), sink, testAlphaTools); err != nil {
		t.Fatalf("decodeAlpha: %v", err)
	}
	return parseSSE(t, rec.Body.String())
}

func thinkingDeltaCountAndText(events []sseEvent) (int, string) {
	var n int
	var text string
	for _, ev := range events {
		if ev.Event != "content_block_delta" {
			continue
		}
		delta, _ := ev.Data["delta"].(map[string]any)
		if delta["type"] != "thinking_delta" {
			continue
		}
		n++
		text += delta["thinking"].(string)
	}
	return n, text
}

func textDeltaCountAndText(events []sseEvent) (int, string) {
	var n int
	var text string
	for _, ev := range events {
		if ev.Event != "content_block_delta" {
			continue
		}
		delta, _ := ev.Data["delta"].(map[string]any)
		if delta["type"] != "text_delta" {
			continue
		}
		n++
		text += delta["text"].(string)
	}
	return n, text
}

func manyTextDeltas(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(`{"type":"text-delta","id":"t0","text":"x"}` + "\n")
	}
	b.WriteString(`{"type":"finish","finishReason":"stop","totalUsage":{"inputTokens":1,"outputTokens":1}}` + "\n")
	return b.String()
}

func manyReasoningDeltas(n int) string {
	var b strings.Builder
	b.WriteString(`{"type":"reasoning-start","id":"r0"}` + "\n")
	for i := 0; i < n; i++ {
		b.WriteString(`{"type":"reasoning-delta","id":"r0","text":"x"}` + "\n")
	}
	b.WriteString(`{"type":"reasoning-end","id":"r0"}` + "\n")
	b.WriteString(`{"type":"finish","finishReason":"stop","totalUsage":{"inputTokens":1,"outputTokens":1}}` + "\n")
	return b.String()
}

// blockEvents maps the SSE stream into a compact (event, type, index) view for
// order assertions.
func blockEvents(events []sseEvent) []string {
	var out []string
	for _, ev := range events {
		switch ev.Event {
		case "content_block_start":
			cb := ev.Data["content_block"].(map[string]any)
			out = append(out, "start:"+cb["type"].(string))
		case "content_block_stop":
			out = append(out, "stop")
		}
	}
	return out
}

func TestDecodeAlphaEmitsAnthropicBlocksInOrder(t *testing.T) {
	events := collectSSE(t, realTranscript)

	if len(events) == 0 || events[0].Event != "message_start" {
		t.Fatalf("first event = %v, want message_start", events)
	}
	if last := events[len(events)-1]; last.Event != "message_stop" {
		t.Errorf("last event = %q, want message_stop", last.Event)
	}

	got := blockEvents(events)
	want := []string{"start:thinking", "stop", "start:text", "stop", "start:tool_use", "stop"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("block order = %v, want %v", got, want)
	}
}

func TestDecodeAlphaTextDeltasAndUsage(t *testing.T) {
	events := collectSSE(t, realTranscript)

	var text string
	var stopReason string
	usage := map[string]any{}
	for _, ev := range events {
		switch ev.Event {
		case "content_block_delta":
			delta := ev.Data["delta"].(map[string]any)
			if delta["type"] == "text_delta" {
				text += delta["text"].(string)
			}
		case "message_delta":
			stopReason = ev.Data["delta"].(map[string]any)["stop_reason"].(string)
			usage = ev.Data["usage"].(map[string]any)
		}
	}

	if text != "I'll check" {
		t.Errorf("text = %q, want %q", text, "I'll check")
	}
	if stopReason != "tool_use" {
		t.Errorf("stop_reason = %q, want tool_use", stopReason)
	}
	if usage["input_tokens"] != float64(7859) {
		t.Errorf("input_tokens = %v, want 7859", usage["input_tokens"])
	}
	if usage["output_tokens"] != float64(71) {
		t.Errorf("output_tokens = %v, want 71", usage["output_tokens"])
	}
	if usage["cache_read_input_tokens"] != float64(7552) {
		t.Errorf("cache_read_input_tokens = %v, want 7552", usage["cache_read_input_tokens"])
	}
}

func TestDecodeAlphaAdjustUsageForDSH(t *testing.T) {
	rec := httptest.NewRecorder()
	sink := newSSESink(rec, "test-model", "msg_test", false, true)
	if err := decodeAlpha(strings.NewReader(realTranscript), sink, testAlphaTools); err != nil {
		t.Fatalf("decodeAlpha: %v", err)
	}
	events := parseSSE(t, rec.Body.String())
	var usage map[string]any
	for _, ev := range events {
		if ev.Event == "message_delta" {
			usage = ev.Data["usage"].(map[string]any)
		}
	}
	if usage["input_tokens"] != float64(307) {
		t.Errorf("input_tokens = %v, want 307 (7859-7552)", usage["input_tokens"])
	}
	if usage["cache_read_input_tokens"] != float64(7552) {
		t.Errorf("cache_read_input_tokens = %v, want 7552", usage["cache_read_input_tokens"])
	}
}

func TestUsageForDSH(t *testing.T) {
	got := usageForDSH(usageInfo{InputTokens: 100, CacheReadTokens: 80})
	if got.InputTokens != 20 {
		t.Errorf("subtract: input = %d, want 20", got.InputTokens)
	}
	got = usageForDSH(usageInfo{InputTokens: 100, CacheReadTokens: 80, NoCacheTokens: 15})
	if got.InputTokens != 15 {
		t.Errorf("noCacheTokens: input = %d, want 15", got.InputTokens)
	}
	got = usageForDSH(usageInfo{InputTokens: 50, CacheReadTokens: 80})
	if got.InputTokens != 0 {
		t.Errorf("clamp: input = %d, want 0", got.InputTokens)
	}
}

func TestMessageSinkAdjustUsageForDSHIncludesCache(t *testing.T) {
	s := &messageSink{adjustUsageForDSH: true}
	if err := s.finished("end_turn", usageInfo{InputTokens: 100, OutputTokens: 3, CacheReadTokens: 80, CacheWriteTokens: 4}); err != nil {
		t.Fatal(err)
	}
	msg := s.message("msg_1", "deepseek/deepseek-v4.1-flash")
	usage := msg["usage"].(map[string]any)
	if usage["input_tokens"] != 20 {
		t.Errorf("input_tokens = %v, want 20", usage["input_tokens"])
	}
	if usage["cache_read_input_tokens"] != 80 {
		t.Errorf("cache_read = %v, want 80", usage["cache_read_input_tokens"])
	}
	if usage["cache_creation_input_tokens"] != 4 {
		t.Errorf("cache_write = %v, want 4", usage["cache_creation_input_tokens"])
	}
}

func TestDecodeAlphaUsesFinalToolCall(t *testing.T) {
	transcript := `{"type":"tool-input-start","id":"call_abc","toolName":"get_weather Faber"}
{"type":"tool-input-delta","id":"call_abc","delta":"{\"city\">"}
{"type":"tool-input-delta","id":"call_abc","delta":"\"London\"}"}
{"type":"text-delta","text":"Checking"}
{"type":"tool-input-end","id":"call_abc"}
{"type":"tool-call","toolCallId":"call_abc","toolName":"get_weather","input":{"city":"Paris"}}
{"type":"finish","finishReason":"tool-calls"}
`
	events := collectSSE(t, transcript)
	if got := strings.Join(blockEvents(events), ","); got != "start:text,stop,start:tool_use,stop" {
		t.Fatalf("blocks = %s, want text followed by one complete tool call", got)
	}
	var partials []string
	for _, ev := range events {
		switch ev.Event {
		case "content_block_start":
			block := ev.Data["content_block"].(map[string]any)
			if block["type"] == "tool_use" && (block["id"] != "call_abc" || block["name"] != "get_weather") {
				t.Errorf("tool block = %v, want final call", block)
			}
		case "content_block_delta":
			delta := ev.Data["delta"].(map[string]any)
			if delta["type"] == "input_json_delta" {
				partials = append(partials, delta["partial_json"].(string))
			}
		}
	}
	if len(partials) != 1 || partials[0] != `{"city":"Paris"}` {
		t.Errorf("tool input = %v, want one delta containing the final JSON", partials)
	}
}

func TestDecodeAlphaDiscardsIncompleteToolAtTokenLimit(t *testing.T) {
	events := collectSSE(t, `{"type":"text-delta","text":"Checking"}
{"type":"tool-input-start","id":"call_abc","toolName":"get_weather"}
{"type":"tool-input-delta","id":"call_abc","delta":"{\"city\":"}
{"type":"finish","finishReason":"length"}
`)
	if got := strings.Join(blockEvents(events), ","); got != "start:text,stop" {
		t.Errorf("blocks = %s, want only text", got)
	}
	last := len(events) - 1
	if events[last].Event != "message_stop" || events[last-1].Data["delta"].(map[string]any)["stop_reason"] != "max_tokens" {
		t.Errorf("terminal events = %v, want max_tokens stop", events[last-1:])
	}
}

func TestDecodeAlphaEmitsThinkingBlock(t *testing.T) {
	events := collectSSE(t, reasoningTranscript)

	var thinking string
	var sawSignature, stopped, sawFirstBlock bool
	for _, ev := range events {
		switch ev.Event {
		case "content_block_start":
			if !sawFirstBlock {
				sawFirstBlock = true
				cb := ev.Data["content_block"].(map[string]any)
				if cb["type"] != "thinking" {
					t.Fatalf("first content block = %v, want thinking", cb["type"])
				}
				// Grok's ContentBlock::Thinking requires the field on the block
				// itself, not only in the trailing signature_delta.
				if sig, _ := cb["signature"].(string); sig == "" {
					t.Error("thinking content_block_start is missing a signature")
				}
			}
		case "content_block_delta":
			delta := ev.Data["delta"].(map[string]any)
			switch delta["type"] {
			case "thinking_delta":
				thinking += delta["thinking"].(string)
			case "signature_delta":
				if sig, _ := delta["signature"].(string); sig == "" {
					t.Error("signature_delta carried an empty signature")
				}
				sawSignature = true
				// Anthropic requires the signature inside the block, before it stops.
				if stopped {
					t.Error("signature_delta arrived after content_block_stop")
				}
			}
		case "content_block_stop":
			stopped = true
		}
	}

	if thinking != "We need 391" {
		t.Errorf("thinking = %q, want %q", thinking, "We need 391")
	}
	if !sawSignature {
		t.Error("no signature_delta emitted for the thinking block")
	}
	if !sawFirstBlock {
		t.Error("no content block was opened")
	}
}

func TestDecodeAlphaThinkingClosesBeforeText(t *testing.T) {
	// reasoning-end arrives before the first text-delta here, but the encoder
	// must not leave the thinking block open across the text block either way.
	events := collectSSE(t, reasoningTranscript)

	var open string
	for _, ev := range events {
		switch ev.Event {
		case "content_block_start":
			if open != "" {
				t.Fatalf("content_block_start %v while %q is still open", ev.Data, open)
			}
			open = ev.Data["content_block"].(map[string]any)["type"].(string)
		case "content_block_stop":
			if open == "" {
				t.Fatal("content_block_stop with no open block")
			}
			open = ""
		}
	}
	if open != "" {
		t.Errorf("block %q left open at end of stream", open)
	}
}

func TestDecodeAlphaToolCallWithoutDeltas(t *testing.T) {
	transcript := `{"type":"clear"}
{"type":"tool-call","toolCallId":"c1","toolName":"f","input":{"a":1}}
{"type":"finish","finishReason":"tool-calls","totalUsage":{"inputTokens":3,"outputTokens":2}}
`
	events := collectSSE(t, transcript)
	got := blockEvents(events)
	want := []string{"start:tool_use", "stop"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("block order = %v, want %v", got, want)
	}

	// The complete input must still be delivered as one JSON delta.
	var partial string
	for _, ev := range events {
		if ev.Event == "content_block_delta" {
			partial += ev.Data["delta"].(map[string]any)["partial_json"].(string)
		}
	}
	if partial != `{"a":1}` {
		t.Errorf("partial_json = %q, want {\"a\":1}", partial)
	}
}

func TestDecodeAlphaPlainTextFinishReason(t *testing.T) {
	transcript := `{"type":"text-delta","id":"t","text":"hi"}
{"type":"finish","finishReason":"stop","totalUsage":{"inputTokens":1,"outputTokens":1}}
`
	events := collectSSE(t, transcript)
	for _, ev := range events {
		if ev.Event == "message_delta" {
			if got := ev.Data["delta"].(map[string]any)["stop_reason"]; got != "end_turn" {
				t.Errorf("stop_reason = %v, want end_turn", got)
			}
		}
	}
}

func TestDecodeAlphaEmptyStreamIsAnError(t *testing.T) {
	for name, transcript := range map[string]string{
		"empty body": "",
		"finish only": `{"type":"start"}
{"type":"finish","finishReason":"stop","totalUsage":{"inputTokens":3,"outputTokens":0}}
`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			sink := newSSESink(rec, "test-model", "msg_test", false, false)
			err := decodeAlpha(strings.NewReader(transcript), sink, testAlphaTools)
			var streamErr *alphaStreamError
			if !errors.As(err, &streamErr) {
				t.Fatalf("error = %v (%T), want *alphaStreamError", err, err)
			}
			if streamErr.Message != "Command Code stream ended with no content" {
				t.Errorf("message = %q, want the no-content reason", streamErr.Message)
			}
			if body := rec.Body.String(); strings.Contains(body, "message_stop") {
				t.Errorf("an empty stream must not finish the message, got:\n%s", body)
			}
		})
	}
}

func TestDecodeAlphaSurfacesUpstreamErrorPart(t *testing.T) {
	transcript := `{"type":"start"}
{"type":"error","error":{"type":"server_error","message":"Tool result is missing for tool call call_req_1_0."}}
`
	rec := httptest.NewRecorder()
	sink := newSSESink(rec, "test-model", "msg_test", false, false)
	err := decodeAlpha(strings.NewReader(transcript), sink, testAlphaTools)
	var streamErr *alphaStreamError
	if !errors.As(err, &streamErr) {
		t.Fatalf("error = %v (%T), want *alphaStreamError", err, err)
	}
	if streamErr.Type != "server_error" || streamErr.Message != "Tool result is missing for tool call call_req_1_0." {
		t.Errorf("stream error = %+v", streamErr)
	}
	if body := rec.Body.String(); strings.Contains(body, "message_stop") {
		t.Errorf("an error part must not finish the message, got:\n%s", body)
	}
}

func TestDecodeAlphaSurfacesErrorTextPart(t *testing.T) {
	rec := httptest.NewRecorder()
	sink := newSSESink(rec, "test-model", "msg_test", false, false)
	err := decodeAlpha(strings.NewReader(`{"type":"error","errorText":"upstream says no"}`+"\n"), sink, testAlphaTools)
	var streamErr *alphaStreamError
	if !errors.As(err, &streamErr) {
		t.Fatalf("error = %v (%T), want *alphaStreamError", err, err)
	}
	if streamErr.Message != "upstream says no" {
		t.Errorf("message = %q, want the errorText", streamErr.Message)
	}
}

func TestDecodeAlphaFinishReasonErrorIsAnError(t *testing.T) {
	for name, tc := range map[string]struct {
		transcript string
		want       string
	}{
		"with error text": {
			transcript: `{"type":"start"}
{"type":"finish-step","finishReason":"error","errorText":"Command Code failed the request"}
`,
			want: "Command Code failed the request",
		},
		"without error text": {
			transcript: `{"type":"start"}
{"type":"finish","finishReason":"error"}
`,
			want: "Command Code stream finished with an error",
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			sink := newSSESink(rec, "test-model", "msg_test", false, false)
			err := decodeAlpha(strings.NewReader(tc.transcript), sink, testAlphaTools)
			var streamErr *alphaStreamError
			if !errors.As(err, &streamErr) {
				t.Fatalf("error = %v (%T), want *alphaStreamError", err, err)
			}
			if streamErr.Message != tc.want {
				t.Errorf("message = %q, want %q", streamErr.Message, tc.want)
			}
		})
	}
}

func TestAlphaStreamFailureMapsUpstreamTypes(t *testing.T) {
	for _, tc := range []struct{ upstream, want string }{
		{"server_error", "api_error"},
		{"internal_error", "api_error"},
		{"overloaded_error", "overloaded_error"},
		{"overloaded", "overloaded_error"},
		{"rate_limit", "rate_limit_error"},
		{"invalid_request_error", "invalid_request_error"},
		{"authentication_error", "authentication_error"},
		{"permission_error", "permission_error"},
		{"something_new", "api_error"},
		{"", "api_error"},
	} {
		failure := alphaStreamFailure(&alphaStreamError{Type: tc.upstream, Message: "Tool result is missing for tool call call_x."})
		if failure.Type != tc.want {
			t.Errorf("type %q -> %q, want %q", tc.upstream, failure.Type, tc.want)
		}
		if failure.Message != "Tool result is missing for tool call call_x." {
			t.Errorf("type %q: message = %q, want the upstream message preserved", tc.upstream, failure.Message)
		}
		if failure.Code != "" {
			t.Errorf("type %q: code = %q, want empty", tc.upstream, failure.Code)
		}
	}
	invalid := alphaStreamFailure(fmt.Errorf("%w: nope", errInvalidToolCall))
	if invalid.Type != "api_error" || invalid.Code != "INVALID_TOOL_ARGUMENTS" {
		t.Errorf("invalid tool call failure = %+v, want INVALID_TOOL_ARGUMENTS untouched", invalid)
	}
}

func TestMessageSinkBuildsAnthropicMessage(t *testing.T) {
	sink := &messageSink{}
	if err := decodeAlpha(strings.NewReader(realTranscript), sink, testAlphaTools); err != nil {
		t.Fatalf("decodeAlpha: %v", err)
	}
	msg := sink.message("msg_x", "test-model")

	if msg["type"] != "message" || msg["role"] != "assistant" {
		t.Errorf("message header = %v", msg)
	}
	if msg["stop_reason"] != "tool_use" {
		t.Errorf("stop_reason = %v", msg["stop_reason"])
	}
	content := msg["content"].([]map[string]any)
	if len(content) != 3 {
		t.Fatalf("content blocks = %d, want 3 (thinking, text, tool_use)", len(content))
	}
	if content[0]["type"] != "thinking" || content[0]["thinking"] != "The" {
		t.Errorf("thinking block = %v", content[0])
	}
	if sig, _ := content[0]["signature"].(string); sig == "" {
		t.Error("thinking block is missing a signature")
	}
	if content[1]["type"] != "text" || content[1]["text"] != "I'll check" {
		t.Errorf("text block = %v", content[1])
	}
	if content[2]["type"] != "tool_use" || content[2]["name"] != "get_weather" {
		t.Errorf("tool block = %v", content[2])
	}
	if string(content[2]["input"].(json.RawMessage)) != `{"city":"Paris"}` {
		t.Errorf("tool input = %v", content[2]["input"])
	}
	usage := msg["usage"].(map[string]any)
	if usage["input_tokens"] != 7859 || usage["output_tokens"] != 71 {
		t.Errorf("usage = %v", usage)
	}
}

func TestCoalesceThinkingDeltasReducesEventCount(t *testing.T) {
	const n = 200
	events := collectSSECoalesce(t, manyReasoningDeltas(n), true)
	gotN, text := thinkingDeltaCountAndText(events)
	wantText := strings.Repeat("x", n)
	if text != wantText {
		t.Errorf("thinking text len = %d, want %d", len(text), len(wantText))
	}
	wantN := (n + thinkingFlushRunes - 1) / thinkingFlushRunes
	if gotN != wantN {
		t.Errorf("thinking_delta count = %d, want %d", gotN, wantN)
	}
}

func TestCoalesceThinkingOffKeepsOneDeltaPerToken(t *testing.T) {
	const n = 200
	events := collectSSECoalesce(t, manyReasoningDeltas(n), false)
	gotN, text := thinkingDeltaCountAndText(events)
	if text != strings.Repeat("x", n) {
		t.Errorf("thinking text len = %d, want %d", len(text), n)
	}
	if gotN != n {
		t.Errorf("thinking_delta count = %d, want %d", gotN, n)
	}
}

func TestCoalesceThinkingPreservesInterleaveOrder(t *testing.T) {
	events := collectSSECoalesce(t, realTranscript, true)
	got := blockEvents(events)
	want := []string{"start:thinking", "stop", "start:text", "stop", "start:tool_use", "stop"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("block order = %v, want %v", got, want)
	}
	_, thinking := thinkingDeltaCountAndText(events)
	if thinking != "The" {
		t.Errorf("thinking = %q, want %q", thinking, "The")
	}
	_, text := textDeltaCountAndText(events)
	if text != "I'll check" {
		t.Errorf("text = %q, want %q", text, "I'll check")
	}
}

func TestCoalesceTextDeltasReducesEventCount(t *testing.T) {
	const n = 200
	events := collectSSECoalesce(t, manyTextDeltas(n), true)
	gotN, text := textDeltaCountAndText(events)
	if text != strings.Repeat("x", n) {
		t.Errorf("text len = %d, want %d", len(text), n)
	}
	wantN := (n + thinkingFlushRunes - 1) / thinkingFlushRunes
	if gotN != wantN {
		t.Errorf("text_delta count = %d, want %d", gotN, wantN)
	}
}

func TestCoalesceTextOffKeepsOneDeltaPerToken(t *testing.T) {
	const n = 200
	events := collectSSECoalesce(t, manyTextDeltas(n), false)
	gotN, text := textDeltaCountAndText(events)
	if text != strings.Repeat("x", n) {
		t.Errorf("text len = %d, want %d", len(text), n)
	}
	if gotN != n {
		t.Errorf("text_delta count = %d, want %d", gotN, n)
	}
}
