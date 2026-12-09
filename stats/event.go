// Package stats records one event per proxy round and aggregates them for the
// dashboard.
//
// One round is one request/response exchange between a client and the proxy.
// The event carries what the dashboard needs: which provider and model served
// it, which account and agent runner were involved, and — for streamed rounds —
// the window in which tokens actually arrived.
//
// Two properties matter more than formatting, mirroring package logutil:
//
//   - A request must never block on disk. Recording goes through a bounded
//     queue and a single writer goroutine, so a slow filesystem cannot hold the
//     response path.
//   - A round without tokens is not an event. Errors, empty streams, and
//     non-token exchanges are dropped before they reach the queue.
package stats

import "time"

// TimeLayout is the persisted instant format: RFC3339 with the local numeric
// offset (for example 2026-12-08T17:20:01+08:00). UTC uses Z, which is also
// correct for a UTC host.
const TimeLayout = time.RFC3339

// CountSource names where Token.Count came from.
type CountSource string

const (
	// CountFromUsage means the upstream reported a token count (output_tokens
	// or completion_tokens). It is the authoritative number.
	CountFromUsage CountSource = "usage"
	// CountFromEvents means the proxy counted the token-bearing stream events
	// itself because the upstream reported no usage.
	CountFromEvents CountSource = "events"
)

// Token is the token window of one round, plus the wait before it started.
//
// Two durations describe a round and they measure different things:
//
//   - FirstTokenMs is the wait: request arrival to the first token-bearing
//     event. It is the "did it answer promptly" number.
//   - DurationMs is the window: first token to last token. It is the "how fast
//     did it then emit" number.
//
// Their sum is roughly what a user waits for. A round that produced no streamed
// token (a non-streaming response) has neither a window nor a first token, so
// both are 0 rather than a guess.
type Token struct {
	Count        int         `json:"count"`
	CountSource  CountSource `json:"countSource,omitempty"`
	FirstAt      string      `json:"firstAt"`
	LastAt       string      `json:"lastAt"`
	DurationMs   int64       `json:"durationMs"`
	FirstTokenMs int64       `json:"firstTokenMs,omitempty"`
}

// Event is one jsonl line.
type Event struct {
	Provider string `json:"provider"`
	// Model is the client-facing model id, so "provider + model" grouping
	// matches what a client asked for and variants stay distinguishable.
	Model string `json:"model"`
	// Account is the credential that served the round. Empty for providers
	// with a single credential.
	Account string `json:"account,omitempty"`
	// AgentRunner comes from the x-agent-runner request header.
	AgentRunner string `json:"agent-runner,omitempty"`
	// User is the identity the authenticating proxy put on the request, from
	// X-Llm-Proxy-User. It is empty when the deployment authenticates nothing
	// and when the request did not come from the local proxy.
	User string `json:"user,omitempty"`
	// SessionID comes from the request's session header, when it has one.
	SessionID string `json:"session-id,omitempty"`
	Token     Token  `json:"token"`
}

// Rate is the round's tokens per second, or 0 when the round has no window.
func (e Event) Rate() float64 {
	if e.Token.DurationMs <= 0 {
		return 0
	}
	return float64(e.Token.Count) * 1000 / float64(e.Token.DurationMs)
}

// firstAtTime parses the recorded window start.
func (e Event) firstAtTime() (time.Time, error) {
	return time.Parse(TimeLayout, e.Token.FirstAt)
}
