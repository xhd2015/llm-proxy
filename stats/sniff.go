package stats

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// Protocol names the wire format of a round's response body, so the sniffer
// knows which stream events carry tokens.
type Protocol string

const (
	// ProtocolAnthropic is the Anthropic Messages event stream.
	ProtocolAnthropic Protocol = "anthropic-messages"
	// ProtocolResponses is the OpenAI Responses event stream.
	ProtocolResponses Protocol = "openai-responses"
	// ProtocolChat is the OpenAI chat-completions chunk stream.
	ProtocolChat Protocol = "openai-chat"
)

// tokenMarkers lists the substrings whose presence means "this stream event
// delivered output tokens".
type tokenMarkers []string

var (
	// Every Anthropic content delta is a token: text, thinking, tool arguments.
	// Block start/stop carry no payload and are deliberately absent.
	anthropicMarkers = tokenMarkers{`"text_delta"`, `"thinking_delta"`, `"input_json_delta"`, `"signature_delta"`}
	// Responses deltas: visible text, both reasoning shapes, and tool args.
	responsesMarkers = tokenMarkers{
		`"response.output_text.delta"`,
		`"response.reasoning_text.delta"`,
		`"response.reasoning_summary_text.delta"`,
		`"response.function_call_arguments.delta"`,
	}
)

// markersFor returns the token markers for a protocol.
func markersFor(protocol Protocol) tokenMarkers {
	switch protocol {
	case ProtocolAnthropic:
		return anthropicMarkers
	case ProtocolChat:
		return nil // chat chunks are inspected structurally, see chatHasContent
	default:
		return responsesMarkers
	}
}

// bodyMode is how the sniffer reads one response body.
type bodyMode int

const (
	// modeUnknown is the state before the first write; the content type decides.
	modeUnknown bodyMode = iota
	// modeSSE is a text/event-stream body: inspect line by line as it arrives.
	modeSSE
	// modeJSON is a buffered body: keep it and parse once at the end. A pretty
	// printed body spans lines and a compact one has no trailing newline, so
	// neither line-by-line inspection nor a trailing-line flush is enough.
	modeJSON
)

// maxBufferedBody bounds what modeJSON keeps. A completion body larger than
// this contributes no usage, which costs one round's rate rather than memory.
const maxBufferedBody = 4 << 20

// maxPartialLine bounds the buffered incomplete SSE line.
const maxPartialLine = 1 << 20

// snifferWriter wraps a ResponseWriter and feeds the response body to a Round.
//
// It is deliberately tolerant: a body that does not parse contributes no
// tokens, and the round is dropped rather than failing the request.
type snifferWriter struct {
	http.ResponseWriter
	round    *Round
	protocol Protocol
	markers  tokenMarkers

	mode bodyMode
	// partial holds an incomplete trailing SSE line between writes.
	partial []byte
	// body holds a buffered non-SSE payload until Finish.
	body []byte
	// bodyOverflow records that body exceeded maxBufferedBody and was dropped.
	bodyOverflow bool
}

// WrapResponseWriter returns a writer that records token activity for round.
// A nil round returns w unchanged, so a disabled recorder costs nothing.
//
// The caller must call FinishResponse once the body is complete: a buffered
// JSON response usually ends without a newline, so nothing else flushes it.
func WrapResponseWriter(w http.ResponseWriter, round *Round, protocol Protocol) http.ResponseWriter {
	if round == nil {
		return w
	}
	return &snifferWriter{ResponseWriter: w, round: round, protocol: protocol, markers: markersFor(protocol)}
}

// FinishResponse flushes whatever the sniffer still holds into its round. It is
// a no-op for a nil or unwrapped writer.
func FinishResponse(w http.ResponseWriter) {
	if sniffer, ok := w.(*snifferWriter); ok {
		sniffer.finish()
	}
}

// WriteHeader records the response shape before delegating.
func (s *snifferWriter) WriteHeader(status int) {
	s.resolveMode(nil)
	s.ResponseWriter.WriteHeader(status)
}

// Write feeds the payload to the round, then forwards it untouched.
func (s *snifferWriter) Write(p []byte) (int, error) {
	s.inspect(p)
	return s.ResponseWriter.Write(p)
}

// Flush forwards the flush so streamed responses keep their timing.
func (s *snifferWriter) Flush() {
	if flusher, ok := s.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying writer to http.ResponseController, which the
// reverse proxy uses to flush and to hijack.
func (s *snifferWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// resolveMode decides how the body is read. The content type is authoritative;
// a body that starts with SSE framing is treated as a stream even when the
// upstream lied about its type.
func (s *snifferWriter) resolveMode(first []byte) {
	if s.mode != modeUnknown {
		return
	}
	contentType := s.Header().Get("Content-Type")
	switch {
	case strings.HasPrefix(contentType, "text/event-stream"):
		s.mode = modeSSE
	case strings.HasPrefix(contentType, "application/json"), strings.HasPrefix(contentType, "text/plain"):
		s.mode = modeJSON
	default:
		if looksLikeSSE(first) {
			s.mode = modeSSE
		} else {
			s.mode = modeJSON
		}
	}
	if s.mode == modeSSE {
		s.round.markStreamed()
	}
}

// looksLikeSSE reports whether a payload begins with an SSE field.
func looksLikeSSE(p []byte) bool {
	trimmed := bytes.TrimLeft(p, " \t\r\n")
	return bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:"))
}

// inspect consumes p according to the resolved mode.
func (s *snifferWriter) inspect(p []byte) {
	if len(p) == 0 {
		return
	}
	s.resolveMode(p)
	if s.mode == modeJSON {
		if s.bodyOverflow {
			return
		}
		if len(s.body)+len(p) > maxBufferedBody {
			s.body = nil
			s.bodyOverflow = true
			return
		}
		s.body = append(s.body, p...)
		return
	}
	data := p
	if len(s.partial) > 0 {
		data = append(s.partial, p...)
	}
	for {
		index := bytes.IndexByte(data, '\n')
		if index < 0 {
			break
		}
		s.inspectLine(data[:index])
		data = data[index+1:]
	}
	if len(data) > maxPartialLine {
		data = data[len(data)-maxPartialLine:]
	}
	s.partial = append(s.partial[:0], data...)
}

// finish reads what is still buffered: the last SSE line, or the whole JSON
// body. Called once when the response is complete.
func (s *snifferWriter) finish() {
	switch s.mode {
	case modeSSE:
		if len(s.partial) > 0 {
			s.inspectLine(s.partial)
			s.partial = nil
		}
	case modeJSON:
		// A response that was never written has nothing to attribute; the round
		// then keeps whatever usage an earlier write reported.
		if len(s.body) == 0 || s.bodyOverflow {
			return
		}
		s.inspectPayload(s.body, false)
		s.body = nil
	}
}

// inspectLine classifies one SSE line.
func (s *snifferWriter) inspectLine(line []byte) {
	line = bytes.TrimRight(line, "\r")
	if len(line) == 0 {
		return
	}
	payload := line
	if bytes.HasPrefix(payload, []byte("data: ")) {
		payload = payload[len("data: "):]
	} else if bytes.HasPrefix(payload, []byte("data:")) {
		payload = payload[len("data:"):]
	} else {
		// A bare JSON line inside a stream (some upstreams omit the framing).
		s.inspectPayload(line, false)
		return
	}
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return
	}
	s.inspectPayload(payload, true)
}

// inspectPayload updates the round for one JSON payload. streamed reports
// whether the payload arrived as an SSE data line.
func (s *snifferWriter) inspectPayload(payload []byte, streamed bool) {
	if bytes.Contains(payload, []byte(`"usage"`)) {
		s.noteUsage(payload)
	}
	if s.protocol == ProtocolChat {
		if chatHasContent(payload) {
			s.round.NoteToken()
		}
		return
	}
	for _, marker := range s.markers {
		if bytes.Contains(payload, []byte(marker)) {
			s.round.NoteToken()
			return
		}
	}
	if !streamed {
		// A buffered body: the round has tokens but no incremental window.
		s.round.NoteWrite()
	}
}

// usageProbe is the tolerant shape shared by the three protocols.
type usageProbe struct {
	Usage   *usageCounts `json:"usage"`
	Message *struct {
		Usage *usageCounts `json:"usage"`
	} `json:"message"`
	Response *struct {
		Usage *usageCounts `json:"usage"`
	} `json:"response"`
}

type usageCounts struct {
	OutputTokens     int `json:"output_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// count returns the reported output token count, preferring the Anthropic
// field name when both are absent.
func (u *usageCounts) count() int {
	if u == nil {
		return 0
	}
	if u.OutputTokens > 0 {
		return u.OutputTokens
	}
	return u.CompletionTokens
}

// noteUsage records an upstream-reported output token count. A later report
// replaces an earlier one, because Anthropic streams a cumulative counter.
func (s *snifferWriter) noteUsage(payload []byte) {
	var probe usageProbe
	if err := json.Unmarshal(payload, &probe); err != nil {
		return
	}
	count := probe.Usage.count()
	if count == 0 && probe.Message != nil {
		count = probe.Message.Usage.count()
	}
	if count == 0 && probe.Response != nil {
		count = probe.Response.Usage.count()
	}
	if count > 0 {
		s.round.SetUsage(count)
	}
}

// chatHasContent reports whether an OpenAI chat chunk carries nonempty delta
// content or tool arguments. It is a narrow check rather than a full decode:
// the stream sits on the request path.
func chatHasContent(payload []byte) bool {
	if bytes.Contains(payload, []byte(`"tool_calls"`)) {
		return true
	}
	index := bytes.Index(payload, []byte(`"delta"`))
	if index < 0 {
		return false
	}
	rest := payload[index:]
	for _, key := range [][]byte{[]byte(`"content"`), []byte(`"reasoning_content"`), []byte(`"reasoning"`)} {
		at := bytes.Index(rest, key)
		if at < 0 {
			continue
		}
		value := bytes.TrimLeft(rest[at+len(key):], " \t:")
		if len(value) == 0 || value[0] != '"' {
			continue // null or an object: nothing streamed
		}
		if len(value) > 1 && value[1] != '"' {
			return true
		}
	}
	return false
}
