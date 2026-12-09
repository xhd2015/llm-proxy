package stats

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fixedClock returns a clock that advances by step per call.
func fixedClock(at time.Time, step time.Duration) func() time.Time {
	current := at
	return func() time.Time {
		current = current.Add(step)
		return current
	}
}

func TestRoundRecordsFirstAndLastToken(t *testing.T) {
	base, err := time.Parse(TimeLayout, "2026-12-08T17:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	round := NewRound("commandcode", "deepseek/deepseek-v4.1-flash-from-dsh", "dsh", "ses_1")
	round.now = fixedClock(base, time.Second)
	round.markStreamed()

	round.NoteToken()
	round.NoteToken()
	round.NoteToken()

	event, ok := round.Finish()
	if !ok {
		t.Fatal("a round with tokens must produce an event")
	}
	if event.Token.Count != 3 || event.Token.CountSource != CountFromEvents {
		t.Fatalf("token = %+v, want 3 event-counted", event.Token)
	}
	// The clock advanced before each stamp, so the window is 2 calls wide.
	if event.Token.DurationMs != 2000 {
		t.Fatalf("durationMs = %d, want 2000", event.Token.DurationMs)
	}
	if event.Token.FirstAt != "2026-12-08T17:00:01+08:00" || event.Token.LastAt != "2026-12-08T17:00:03+08:00" {
		t.Fatalf("window = %s..%s", event.Token.FirstAt, event.Token.LastAt)
	}
	if event.AgentRunner != "dsh" || event.SessionID != "ses_1" {
		t.Fatalf("attribution = %+v", event)
	}
}

// Below one second the two RFC3339 stamps collapse onto the same second, so
// durationMs is the only sub-second evidence. It must not be rounded away.
func TestRoundKeepsSubSecondWindowInDurationOnly(t *testing.T) {
	round := NewRound("p", "m", "", "")
	round.now = fixedClock(fixedNow(t), 100*time.Millisecond)
	round.markStreamed()
	round.NoteToken()
	round.NoteToken()
	round.NoteToken()

	event, ok := round.Finish()
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.FirstAt != event.Token.LastAt {
		t.Fatalf("second-precision stamps must match: %+v", event.Token)
	}
	if event.Token.DurationMs != 200 {
		t.Fatalf("durationMs = %d, want 200", event.Token.DurationMs)
	}
}

func TestRoundPrefersReportedUsage(t *testing.T) {
	round := NewRound("p", "m", "", "")
	round.markStreamed()
	round.NoteToken()
	round.SetUsage(10)
	round.SetUsage(1843) // cumulative counter: the last value wins

	event, ok := round.Finish()
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.Count != 1843 || event.Token.CountSource != CountFromUsage {
		t.Fatalf("token = %+v", event.Token)
	}
}

func TestRoundWithoutTokensIsDropped(t *testing.T) {
	round := NewRound("p", "m", "", "")
	round.NoteWrite()
	if _, ok := round.Finish(); ok {
		t.Fatal("a round with no tokens must not become an event")
	}
}

func TestNonStreamingRoundHasNoTokenWindow(t *testing.T) {
	base := fixedNow(t)
	round := NewRound("p", "m", "", "")
	round.now = fixedClock(base, time.Second)
	round.SetUsage(500)
	round.NoteWrite()

	event, ok := round.Finish()
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.DurationMs != 0 {
		t.Fatalf("durationMs = %d, want 0 for a buffered body", event.Token.DurationMs)
	}
	if event.Token.FirstAt != event.Token.LastAt {
		t.Fatalf("a non-streaming round collapses its window: %+v", event.Token)
	}
}

func TestRoundAccountIsLastWriterWins(t *testing.T) {
	round := NewRound("p", "m", "", "")
	round.SetAccount("first")
	round.SetAccount("second")
	if got := round.Account(); got != "second" {
		t.Fatalf("account = %q, want the failover target", got)
	}
	round.SetAccount("")
	if got := round.Account(); got != "second" {
		t.Fatalf("an empty account must not clear the recorded one: %q", got)
	}
}

func TestRoundFromContext(t *testing.T) {
	if RoundFrom(nil) != nil {
		t.Fatal("nil context must have no round")
	}
	round := NewRound("p", "m", "", "")
	ctx := WithRound(httptest.NewRequest(http.MethodGet, "/", nil).Context(), round)
	if RoundFrom(ctx) != round {
		t.Fatal("RoundFrom must return the attached round")
	}
}

// --- sniffer -------------------------------------------------------------

func sniff(t *testing.T, protocol Protocol, chunks ...string) (Event, bool) {
	t.Helper()
	return sniffBody(t, protocol, "text/event-stream", chunks...)
}

// sniffBody drives the writer the way a handler would: write, finish, then
// record, so a buffered body is parsed exactly as in production.
func sniffBody(t *testing.T, protocol Protocol, contentType string, chunks ...string) (Event, bool) {
	t.Helper()
	round := NewRound("p", "m", "dsh", "")
	round.now = fixedClock(fixedNow(t), 10*time.Millisecond)
	writer := WrapResponseWriter(httptest.NewRecorder(), round, protocol)
	writer.Header().Set("Content-Type", contentType)
	writer.WriteHeader(http.StatusOK)
	for _, chunk := range chunks {
		if _, err := writer.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	FinishResponse(writer)
	return round.Finish()
}

func TestSnifferCountsAnthropicDeltas(t *testing.T) {
	event, ok := sniff(t, ProtocolAnthropic,
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\" there\"}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":42}}\n\n",
	)
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.Count != 42 || event.Token.CountSource != CountFromUsage {
		t.Fatalf("token = %+v, want the reported usage", event.Token)
	}
}

func TestSnifferFallsBackToEventCount(t *testing.T) {
	event, ok := sniff(t, ProtocolAnthropic,
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"a\"}}\n\n",
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"b\"}}\n\n",
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"data: {\"type\":\"ping\"}\n\n",
	)
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.Count != 2 || event.Token.CountSource != CountFromEvents {
		t.Fatalf("token = %+v, want 2 counted deltas", event.Token)
	}
}

func TestSnifferCountsResponsesDeltas(t *testing.T) {
	event, ok := sniff(t, ProtocolResponses,
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n",
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{}}\n\n",
	)
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.Count != 1 {
		t.Fatalf("count = %d, want 1", event.Token.Count)
	}
}

func TestSnifferCountsChatChunks(t *testing.T) {
	event, ok := sniff(t, ProtocolChat,
		"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
		"data: [DONE]\n\n",
	)
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.Count != 1 {
		t.Fatalf("count = %d, want 1 nonempty content delta", event.Token.Count)
	}
}

func TestSnifferHandlesEventsSplitAcrossWrites(t *testing.T) {
	event, ok := sniff(t, ProtocolAnthropic,
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_",
		"delta\",\"text\":\"split\"}}\n\n",
	)
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.Count != 1 {
		t.Fatalf("count = %d, want 1", event.Token.Count)
	}
}

func TestSnifferIgnoresKeepaliveOnlyStreams(t *testing.T) {
	if _, ok := sniff(t, ProtocolResponses, "event: keepalive\ndata: {\"type\":\"keepalive\"}\n\n"); ok {
		t.Fatal("a keepalive-only stream must not produce an event")
	}
}

func TestSnifferNilRoundIsTransparent(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := WrapResponseWriter(recorder, nil, ProtocolAnthropic)
	if _, ok := writer.(*snifferWriter); ok {
		t.Fatal("a nil round must not wrap the writer")
	}
	if writer != recorder {
		t.Fatal("WrapResponseWriter must return w unchanged when stats are off")
	}
}

func TestSnifferFlushesThrough(t *testing.T) {
	recorder := httptest.NewRecorder()
	round := NewRound("p", "m", "", "")
	writer := WrapResponseWriter(recorder, round, ProtocolAnthropic)
	writer.WriteHeader(http.StatusOK)
	writer.Write([]byte("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n"))
	if flusher, ok := writer.(http.Flusher); ok {
		flusher.Flush()
	}
	if !recorder.Flushed {
		t.Fatal("Flush must reach the underlying writer")
	}
	if !strings.Contains(recorder.Body.String(), "text_delta") {
		t.Fatal("the body must pass through unchanged")
	}
}

// A buffered JSON response usually ends without a trailing newline, and a
// pretty-printed one spans several lines. Neither may lose its usage: the
// finish step, not the line scanner, is what records it.
func TestSnifferRecordsBufferedJSONWithoutTrailingNewline(t *testing.T) {
	body := `{"id":"msg_1","type":"message","model":"m","usage":{"input_tokens":3,"output_tokens":11}}`
	event, ok := sniffBody(t, ProtocolAnthropic, "application/json", body)
	if !ok {
		t.Fatal("a buffered JSON body must still produce an event")
	}
	if event.Token.Count != 11 || event.Token.CountSource != CountFromUsage {
		t.Fatalf("token = %+v, want the reported usage", event.Token)
	}
	if event.Token.DurationMs != 0 {
		t.Fatalf("durationMs = %d, want 0 for a buffered body", event.Token.DurationMs)
	}
}

func TestSnifferRecordsPrettyPrintedBufferedJSON(t *testing.T) {
	body := "{\n  \"id\": \"msg_2\",\n  \"usage\": {\n    \"output_tokens\": 7\n  }\n}"
	event, ok := sniffBody(t, ProtocolAnthropic, "application/json", body)
	if !ok {
		t.Fatal("a pretty-printed body must still produce an event")
	}
	if event.Token.Count != 7 {
		t.Fatalf("count = %d, want 7", event.Token.Count)
	}
}

// The body can also arrive split across writes, which is what a chunked
// non-streaming response does.
func TestSnifferReassemblesSplitBufferedJSON(t *testing.T) {
	event, ok := sniffBody(t, ProtocolAnthropic, "application/json",
		`{"id":"msg_3","usage":{"output_`,
		`tokens":23}}`,
	)
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.Count != 23 {
		t.Fatalf("count = %d, want 23", event.Token.Count)
	}
}

// A chat stream carries choices[].delta, so it must be sniffed as chat even
// though the route protocol is shared with responses.
func TestSnifferCountsChatCompletionStream(t *testing.T) {
	event, ok := sniffBody(t, ProtocolChat, "text/event-stream",
		"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"llo\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"completion_tokens\":9}}\n\n",
		"data: [DONE]\n\n",
	)
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.Count != 9 || event.Token.CountSource != CountFromUsage {
		t.Fatalf("token = %+v, want the reported usage", event.Token)
	}
	// The token window must survive, otherwise the round has no rate.
	if event.Token.DurationMs <= 0 {
		t.Fatalf("durationMs = %d, want a chat token window", event.Token.DurationMs)
	}
}

// A body that never arrives leaves nothing to attribute and must not panic.
func TestSnifferFinishWithoutBody(t *testing.T) {
	round := NewRound("p", "m", "", "")
	writer := WrapResponseWriter(httptest.NewRecorder(), round, ProtocolAnthropic)
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	FinishResponse(writer)
	if _, ok := round.Finish(); ok {
		t.Fatal("an empty body must not produce an event")
	}
	// Finishing twice is a no-op, so a handler that flushes defensively is safe.
	FinishResponse(writer)
}

// An oversized buffered body is dropped rather than held in memory, and the
// round keeps whatever usage an earlier write reported.
func TestSnifferDropsOversizedBufferedBody(t *testing.T) {
	round := NewRound("p", "m", "", "")
	writer := WrapResponseWriter(httptest.NewRecorder(), round, ProtocolAnthropic)
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	chunk := make([]byte, 1<<20)
	writer.Write(chunk)
	writer.Write(chunk)
	writer.Write(chunk)
	writer.Write(chunk)
	writer.Write(chunk)
	FinishResponse(writer)
	if _, ok := round.Finish(); ok {
		t.Fatal("an oversized body must not invent tokens")
	}
}

// FirstTokenMs is the wait: arrival to the first token. It must be measured
// from the arrival the caller supplies, not from the moment the round object was
// built, so routing and body-reading time is included.
func TestRoundRecordsFirstTokenLatency(t *testing.T) {
	base := fixedNow(t)
	round := NewRoundAt("p", "m", "", "", "", base)
	// The clock advances 100ms per call: one call in NoteToken records the first
	// token, so the wait is 100ms.
	round.now = fixedClock(base, 100*time.Millisecond)
	round.markStreamed()
	round.NoteToken()
	round.now = fixedClock(base.Add(time.Second), 100*time.Millisecond)
	round.NoteToken()

	event, ok := round.Finish()
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.FirstTokenMs != 100 {
		t.Fatalf("firstTokenMs = %d, want 100", event.Token.FirstTokenMs)
	}
	if event.Token.DurationMs <= 0 {
		t.Fatalf("durationMs = %d, want a positive window", event.Token.DurationMs)
	}
}

// A buffered round has no first token, so it reports 0 rather than a guess.
func TestRoundBufferedHasNoFirstTokenLatency(t *testing.T) {
	round := NewRoundAt("p", "m", "", "", "", fixedNow(t))
	round.SetUsage(11)
	round.NoteWrite()
	event, ok := round.Finish()
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.FirstTokenMs != 0 || event.Token.DurationMs != 0 {
		t.Fatalf("buffered round = %+v, want both durations 0", event.Token)
	}
}

// A first token that arrives before the recorded arrival cannot produce a
// negative wait.
func TestRoundFirstTokenLatencyNeverNegative(t *testing.T) {
	base := fixedNow(t)
	round := NewRoundAt("p", "m", "", "", "", base.Add(time.Second))
	round.now = func() time.Time { return base }
	round.markStreamed()
	round.NoteToken()
	event, ok := round.Finish()
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.FirstTokenMs != 0 {
		t.Fatalf("firstTokenMs = %d, want 0", event.Token.FirstTokenMs)
	}
}

// A sub-millisecond wait rounds up to 1ms instead of truncating to 0, which
// would be indistinguishable from "not measured".
func TestRoundFirstTokenLatencyRoundsUp(t *testing.T) {
	base := fixedNow(t)
	round := NewRoundAt("p", "m", "", "", "", base)
	round.now = func() time.Time { return base.Add(300 * time.Microsecond) }
	round.markStreamed()
	round.NoteToken()
	event, ok := round.Finish()
	if !ok {
		t.Fatal("expected an event")
	}
	if event.Token.FirstTokenMs != 1 {
		t.Fatalf("firstTokenMs = %d, want 1", event.Token.FirstTokenMs)
	}
}
