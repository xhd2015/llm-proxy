package stats

import (
	"context"
	"sync"
	"time"
)

// Round is the in-flight state of one proxied request. The response writer
// wrapper and the provider transports share one Round through the request
// context, so account attribution can land after the response has started.
//
// Every method is safe for concurrent use: the streaming copy runs on its own
// goroutine and can finish after the handler that created the Round.
type Round struct {
	provider    string
	model       string
	agentRunner string
	sessionID   string
	startedAt   time.Time
	now         func() time.Time

	mu          sync.Mutex
	account     string
	user        string
	first       time.Time
	last        time.Time
	tokenEvents int
	usage       int
	hasUsage    bool
	streamed    bool
	lastWrite   time.Time
}

// NewRound starts a round. sessionID and agentRunner may be empty; the event
// simply omits them.
func NewRound(provider, model, agentRunner, sessionID string) *Round {
	return NewRoundAt(provider, model, agentRunner, sessionID, "", time.Time{})
}

// NewRoundAt starts a round that remembers when the request arrived.
//
// arrival is the instant the proxy accepted the request, which is earlier than
// the moment the body has been read and routed. Passing the zero time means
// "start counting now", which is right for a caller with no earlier point.
func NewRoundAt(provider, model, agentRunner, sessionID, user string, arrival time.Time) *Round {
	if arrival.IsZero() {
		arrival = time.Now()
	}
	return &Round{
		provider:    provider,
		model:       model,
		agentRunner: agentRunner,
		sessionID:   sessionID,
		user:        user,
		startedAt:   arrival,
		now:         time.Now,
	}
}

// SetAccount records the credential that ultimately served the round. A
// failover overwrites an earlier attempt, so the event names the account the
// client actually received bytes from.
func (r *Round) SetAccount(name string) {
	if r == nil || name == "" {
		return
	}
	r.mu.Lock()
	r.account = name
	r.mu.Unlock()
}

// Account reports the account recorded so far. Tests and logs use it.
func (r *Round) Account() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.account
}

// markStreamed records that the response is an event stream, so a first token
// can arrive incrementally.
func (r *Round) markStreamed() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.streamed = true
	r.mu.Unlock()
}

// NoteToken records one token-bearing stream event.
func (r *Round) NoteToken() {
	if r == nil {
		return
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.first.IsZero() {
		r.first = now
	}
	r.last = now
	r.tokenEvents++
}

// NoteWrite records the completion time of a non-streaming body. The round
// keeps no token window in that case; the timestamp only matters once usage is
// parsed.
func (r *Round) NoteWrite() {
	if r == nil {
		return
	}
	now := r.now()
	r.mu.Lock()
	r.lastWrite = now
	r.mu.Unlock()
}

// SetUsage records an upstream-reported output token count. Later reports win:
// anthropic streams a cumulative counter, and the final value is the total.
func (r *Round) SetUsage(count int) {
	if r == nil || count <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usage = count
	r.hasUsage = true
}

// Finish turns the round into an Event. It reports false when the round
// produced no tokens at all, which is the one case worth dropping.
func (r *Round) Finish() (Event, bool) {
	if r == nil {
		return Event{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	count := r.tokenEvents
	source := CountFromEvents
	if r.hasUsage {
		count = r.usage
		source = CountFromUsage
	}
	if count <= 0 {
		return Event{}, false
	}

	first, last := r.first, r.last
	duration := int64(0)
	firstToken := int64(0)
	if r.streamed && !first.IsZero() {
		if last.Before(first) {
			last = first
		}
		duration = last.Sub(first).Milliseconds()
		// The wait, measured from arrival so it covers routing, the upstream
		// connection, and the model's own latency. Rounded up: a sub-millisecond
		// wait would otherwise truncate to 0, which the board reads as "not
		// measured" and drops from the percentiles.
		if wait := first.Sub(r.startedAt); wait > 0 {
			firstToken = int64((wait + time.Millisecond - 1) / time.Millisecond)
		}
	} else {
		// No token window: a buffered or non-streaming body. The two timestamps
		// collapse onto the write so the line still says when it happened.
		first, last = r.lastWrite, r.lastWrite
		if first.IsZero() {
			now := r.now()
			first, last = now, now
		}
	}

	return Event{
		Provider:    r.provider,
		Model:       r.model,
		Account:     r.account,
		AgentRunner: r.agentRunner,
		User:        r.user,
		SessionID:   r.sessionID,
		Token: Token{
			Count:        count,
			CountSource:  source,
			FirstAt:      first.Format(TimeLayout),
			LastAt:       last.Format(TimeLayout),
			DurationMs:   duration,
			FirstTokenMs: firstToken,
		},
	}, true
}

type roundKey struct{}

// WithRound attaches r to ctx.
func WithRound(ctx context.Context, r *Round) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, roundKey{}, r)
}

// RoundFrom returns the Round attached to ctx, or nil when stats are off.
func RoundFrom(ctx context.Context) *Round {
	if ctx == nil {
		return nil
	}
	round, _ := ctx.Value(roundKey{}).(*Round)
	return round
}
