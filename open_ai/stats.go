package openai

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/xhd2015/llm-proxy/stats"
)

// StatsOptions configures round statistics. The zero value disables them.
type StatsOptions struct {
	// Dir holds stats-YYYY-MM-DD.jsonl files. Empty disables recording.
	Dir string
}

// statsOptionsFor resolves the effective stats options from the config. Stats
// are on unless explicitly disabled: the sink is one bounded queue, and the
// dashboard is useless if an operator must first discover a flag.
func statsOptionsFor(config proxyConfig) StatsOptions {
	if config.Stats != nil {
		if config.Stats.Enabled != nil && !*config.Stats.Enabled {
			return StatsOptions{}
		}
		if dir := strings.TrimSpace(config.Stats.Dir); dir != "" {
			return StatsOptions{Dir: dir}
		}
	}
	return StatsOptions{Dir: stats.DefaultDir}
}

// openStatsRecorder builds the recorder for the given options. A disabled
// option set returns nil, which the round helpers treat as "record nothing".
func openStatsRecorder(opts StatsOptions) *stats.Recorder {
	if strings.TrimSpace(opts.Dir) == "" {
		return nil
	}
	return stats.NewRecorder(stats.Options{Dir: opts.Dir})
}

// Close releases the stats sink. It is safe to call more than once and on a
// handler without one.
func (h *configHandler) Close() error {
	if h == nil {
		return nil
	}
	if h.sessions != nil {
		_ = h.sessions.Close()
		h.sessions = nil
	}
	if h.stats == nil {
		return nil
	}
	recorder := h.stats
	h.stats = nil
	return recorder.Close()
}

// statsForProtocol maps a client-facing protocol onto the sniffer vocabulary.
//
// The request path decides which one this is, because chat completions and
// responses share the "openai-responses" route protocol: a chat stream carries
// choices[].delta, which the responses markers never match, so treating it as
// responses would keep the token count from usage while losing the token window
// and therefore the rate.
func statsForProtocol(protocol, requestPath string) stats.Protocol {
	if protocol == "anthropic-messages" {
		return stats.ProtocolAnthropic
	}
	if strings.HasSuffix(strings.TrimRight(requestPath, "/"), "/chat/completions") {
		return stats.ProtocolChat
	}
	return stats.ProtocolResponses
}

// statsAttribution reads the optional request headers a round carries: the
// agent runner and the conversation id.
//
// x-agent-runner identifies the client (DSH sends "dsh"). For the session id
// the provider's configured session header wins, because that is the id the
// upstream conversation is actually keyed by; otherwise the first known
// session header is used.
func statsAttribution(r *http.Request, sessionHeader string) (agentRunner, sessionID, user string) {
	agentRunner = strings.TrimSpace(r.Header.Get("x-agent-runner"))
	user = attributedUser(r)
	sessionID = ""
	if sessionHeader != "" {
		if value := strings.TrimSpace(r.Header.Get(sessionHeader)); value != "" {
			return agentRunner, value, user
		}
	}
	for _, name := range defaultSessionHeaderSources {
		if value := strings.TrimSpace(r.Header.Get(name)); value != "" {
			return agentRunner, value, user
		}
	}
	return agentRunner, "", user
}

// proxiedUserHeader names the identity an authenticating proxy put on the
// request. llm-proxy does not authenticate clients itself: a mapping in front of
// it verifies the token and states who the caller is.
const proxiedUserHeader = "X-Llm-Proxy-User"

// attributedUser reads that identity, and only from this machine.
//
// The header is an assertion with no proof of its own, so it is believed exactly
// where the asserting proxy lives: a request from loopback. A remote client that
// sets it is ignored rather than trusted -- otherwise every caller could invent
// a user for the dashboard. The consequence of a wrong value is attribution, not
// access: whether a request may proceed is decided by the proxy, not here.
func attributedUser(r *http.Request) string {
	if !isLoopbackRemote(r.RemoteAddr) {
		return ""
	}
	return strings.TrimSpace(r.Header.Get(proxiedUserHeader))
}

// isLoopbackRemote reports whether a request came from this machine.
func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		host = strings.TrimSpace(remoteAddr)
	}
	if host == "" {
		return false
	}
	if host == "::1" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// statsRecord is one in-flight round: the recorder, the round, and the closing
// hook. It exists so ServeHTTP can start and finish a round in one defer.
type statsRecord struct {
	recorder *stats.Recorder
	round    *stats.Round
}

// beginStats starts a round for a routed request and returns the context to
// hand to the provider handler. A nil recorder returns the request untouched,
// so a disabled recorder costs one pointer check.
func (h *configHandler) beginStats(r *http.Request, route effectiveRoute, protocol string, arrival time.Time) (*http.Request, *statsRecord) {
	if h.stats == nil {
		return r, nil
	}
	agentRunner, sessionID, user := statsAttribution(r, route.provider.SessionHeader)
	// arrival is when the request reached ServeHTTP, before the body was read
	// and the route resolved: the first-token latency must include that work,
	// because the client waited through it.
	round := stats.NewRoundAt(route.provider.Name, route.clientModelName, agentRunner, sessionID, user, arrival)
	ctx := stats.WithRound(r.Context(), round)
	return r.WithContext(ctx), &statsRecord{recorder: h.stats, round: round}
}

// finish records the round when it produced tokens.
func (s *statsRecord) finish() {
	if s == nil || s.recorder == nil || s.round == nil {
		return
	}
	event, ok := s.round.Finish()
	if !ok {
		return
	}
	s.recorder.Record(event)
}

// setAccount attributes the round to the credential that served it. Provider
// transports call it once the upstream answer is known; a failover overwrites
// the earlier attempt.
func setAccount(ctx context.Context, name string) {
	if round := stats.RoundFrom(ctx); round != nil {
		round.SetAccount(name)
	}
}
