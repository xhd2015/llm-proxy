package commandcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// anthropicErrorType maps an upstream HTTP status onto the Anthropic error type
// clients expect for that class of failure.
func anthropicErrorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "api_error"
	case status >= 400:
		return "invalid_request_error"
	default:
		return "api_error"
	}
}

// upstreamError is a Command Code failure translated into Anthropic terms.
type upstreamError struct {
	Status  int
	Type    string
	Message string
}

func (e *upstreamError) Error() string { return e.Message }

// translateUpstreamError converts a Command Code error body into an Anthropic
// error envelope, keeping the upstream status class.
func translateUpstreamError(status int, body []byte, version string) *upstreamError {
	var parsed alphaError
	_ = json.Unmarshal(body, &parsed)

	code := parsed.Error.Code
	message := strings.TrimSpace(parsed.Error.Message)
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	if message == "" {
		message = http.StatusText(status)
	}

	switch {
	case code == "upgrade_required":
		hint := fmt.Sprintf("Command Code rejects client version %s", version)
		if parsed.Error.MinVersion != "" {
			hint += fmt.Sprintf(" (minimum %s)", parsed.Error.MinVersion)
		}
		message = fmt.Sprintf("%s; %s — raise --commandcode-version", message, hint)
	case code != "":
		message = fmt.Sprintf("%s (%s)", message, code)
	}

	return &upstreamError{Status: status, Type: anthropicErrorType(status), Message: message}
}

type anthropicErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}

type anthropicErrorEnvelope struct {
	Type  string               `json:"type"`
	Error anthropicErrorDetail `json:"error"`
}

// alphaStreamErrorType maps an error part's own type onto the Anthropic error
// type a client understands. An unknown spelling is a server-side failure from
// the client's point of view, not an invalid request.
func alphaStreamErrorType(upstream string) string {
	switch strings.ToLower(strings.TrimSpace(upstream)) {
	case "overloaded", "overloaded_error":
		return "overloaded_error"
	case "rate_limit", "rate_limit_error", "rate_limited":
		return "rate_limit_error"
	case "invalid_request", "invalid_request_error", "bad_request":
		return "invalid_request_error"
	case "authentication", "authentication_error":
		return "authentication_error"
	case "permission", "permission_error":
		return "permission_error"
	default:
		return "api_error"
	}
}

func alphaStreamFailure(err error) anthropicErrorDetail {
	var streamErr *alphaStreamError
	if errors.As(err, &streamErr) {
		return anthropicErrorDetail{
			Type:    alphaStreamErrorType(streamErr.Type),
			Message: streamErr.Message,
		}
	}
	failure := anthropicErrorDetail{Type: "api_error", Message: err.Error()}
	if errors.Is(err, errInvalidToolCall) {
		failure.Code = "INVALID_TOOL_ARGUMENTS"
	}
	return failure
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, message string) {
	writeAnthropicJSONError(w, status, anthropicErrorDetail{Type: errType, Message: message})
}

func writeAnthropicJSONError(w http.ResponseWriter, status int, failure anthropicErrorDetail) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(anthropicErrorEnvelope{Type: "error", Error: failure})
}

// writeAnthropicStreamError terminates a response whose SSE headers were sent.
func writeAnthropicStreamError(w http.ResponseWriter, failure anthropicErrorDetail) {
	data, _ := json.Marshal(anthropicErrorEnvelope{Type: "error", Error: failure})
	fmt.Fprintf(w, "event: error\ndata: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func readErrorBody(resp *http.Response) []byte {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return body
}
