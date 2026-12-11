package openai

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/xhd2015/llm-proxy/sessions"
)

// validateSessionsConfig rejects a dump block that could never work, and keeps
// the size caps honest: a negative limit is a typo, not an intent. Every problem
// is reported at once, so one run of lint fixes them all.
func validateSessionsConfig(config *configSessions) error {
	if config == nil || config.Dump == nil {
		return nil
	}
	dump := config.Dump
	var failures []error
	failures = append(failures, validateTitleGenRecognition(dump.TitleGenRecognition)...)
	if dump.MaxMessageBytes < 0 {
		failures = append(failures, fmt.Errorf("sessions.dump.maxMessageBytes: must not be negative"))
	}
	if dump.MaxSessionBytes < 0 {
		failures = append(failures, fmt.Errorf("sessions.dump.maxSessionBytes: must not be negative"))
	}
	users := make([]string, 0, len(dump.UsersWhitelist))
	for user := range dump.UsersWhitelist {
		users = append(users, user)
	}
	sort.Strings(users)
	for _, user := range users {
		trimmed := strings.TrimSpace(user)
		if trimmed == "" {
			failures = append(failures, fmt.Errorf("sessions.dump.usersWhitelist: a user name must not be empty; use %q for unauthenticated callers", sessions.DefaultUser))
			continue
		}
		if trimmed != user {
			failures = append(failures, fmt.Errorf("sessions.dump.usersWhitelist[%q]: leading or trailing spaces", user))
		}
	}
	return errors.Join(failures...)
}

// validateTitleGenRecognition checks a title-generation block.
//
// The rejections are all about a configuration that looks enabled but can never
// match: silence would leave an operator believing the split works while every
// title request keeps landing in the conversation journal.
func validateTitleGenRecognition(config *configTitleGenRecognition) []error {
	if config == nil || !config.Enabled {
		return nil
	}
	var failures []error
	prompt := config.PromptMatch
	tools := config.ToolsMatch
	hasPatterns := prompt != nil && len(prompt.Patterns) > 0
	if !hasPatterns && tools == nil {
		failures = append(failures, fmt.Errorf("sessions.dump.titleGenRecognition: enabled, but neither promptMatch.patterns nor toolsMatch is set, so nothing can match"))
	}
	if prompt != nil {
		switch prompt.Mode {
		case "", "any", "all":
		default:
			failures = append(failures, fmt.Errorf("sessions.dump.titleGenRecognition.promptMatch.mode: %q is not \"any\" or \"all\"", prompt.Mode))
		}
		for index, pattern := range prompt.Patterns {
			if strings.TrimSpace(pattern) == "" {
				failures = append(failures, fmt.Errorf("sessions.dump.titleGenRecognition.promptMatch.patterns[%d]: must not be empty", index))
			}
		}
	}
	if tools != nil {
		switch tools.Expect {
		case "", "absent", "present":
		default:
			failures = append(failures, fmt.Errorf("sessions.dump.titleGenRecognition.toolsMatch.expect: %q is not \"absent\" or \"present\"", tools.Expect))
		}
		if tools.MaxCount != nil && *tools.MaxCount < 0 {
			failures = append(failures, fmt.Errorf("sessions.dump.titleGenRecognition.toolsMatch.maxCount: must not be negative"))
		}
		if tools.Expect == "absent" && len(tools.Names) > 0 {
			failures = append(failures, fmt.Errorf("sessions.dump.titleGenRecognition.toolsMatch.names: only meaningful with expect \"present\"; an absent rule requires no tools"))
		}
	}
	if budget := config.BudgetMatch; budget != nil && budget.MaxTokens < 0 {
		failures = append(failures, fmt.Errorf("sessions.dump.titleGenRecognition.budgetMatch.maxTokens: must not be negative"))
	}
	if reasoning := config.ReasoningMatch; reasoning != nil {
		switch reasoning.Expect {
		case "", "any", "present", "absent":
		default:
			failures = append(failures, fmt.Errorf("sessions.dump.titleGenRecognition.reasoningMatch.expect: %q is not \"any\", \"present\", or \"absent\"", reasoning.Expect))
		}
	}
	return failures
}

// sessionsDumpWarnings reports a dump block that enables nothing. It is a
// warning rather than an error because an operator may be staging the block
// before naming the users, and refusing to start would be worse than silence.
func sessionsDumpWarnings(config *configSessions) []configDiagnostic {
	if config == nil || config.Dump == nil {
		return nil
	}
	enabled := 0
	for _, allowed := range config.Dump.UsersWhitelist {
		if allowed {
			enabled++
		}
	}
	if enabled > 0 {
		return nil
	}
	return []configDiagnostic{{
		"warning",
		"sessions.dump.usersWhitelist",
		"no user is enabled; no conversation will be dumped",
	}}
}

// sessionsOptionsFor resolves the dump options from the config. A missing block,
// or a whitelist that enables nobody, disables dumping: the audit trail must be
// opt-in per user, because turning it on writes conversations to disk.
func sessionsOptionsFor(config proxyConfig) sessions.Options {
	if config.Sessions == nil || config.Sessions.Dump == nil {
		return sessions.Options{}
	}
	dump := config.Sessions.Dump
	whitelist := make(map[string]bool, len(dump.UsersWhitelist))
	for user, allowed := range dump.UsersWhitelist {
		if allowed {
			whitelist[user] = true
		}
	}
	if len(whitelist) == 0 {
		return sessions.Options{}
	}
	dir := strings.TrimSpace(dump.Dir)
	if dir == "" {
		dir = sessions.DefaultDir
	}
	return sessions.Options{
		Dir:             dir,
		UsersWhitelist:  whitelist,
		MaxMessageBytes: dump.MaxMessageBytes,
		MaxSessionBytes: dump.MaxSessionBytes,
		TitleGen:        titleGenRuleFor(dump.TitleGenRecognition),
	}
}

// titleGenRuleFor translates a title-generation block into the rule the sessions
// package applies. Nil means recognition is off.
//
// Defaults live here rather than in the sessions package: the zero value of a
// settings struct must mean "not configured", so the decisions about what an
// omitted field means belong with the configuration surface.
func titleGenRuleFor(config *configTitleGenRecognition) *sessions.TitleGenRule {
	if config == nil || !config.Enabled {
		return nil
	}
	rule := &sessions.TitleGenRule{
		Tag:          "title-generation",
		SplitSession: true,
	}
	if prompt := config.PromptMatch; prompt != nil && len(prompt.Patterns) > 0 {
		rule.Prompt = &sessions.PromptMatch{
			All:           prompt.Mode == "all",
			Patterns:      append([]string(nil), prompt.Patterns...),
			System:        boolOr(prompt.MatchSystem, true),
			Messages:      boolOr(prompt.MatchMessages, true),
			CaseSensitive: prompt.CaseSensitive,
		}
	}
	if tools := config.ToolsMatch; tools != nil {
		rule.Tools = &sessions.ToolsMatch{
			Present:  tools.Expect == "present",
			MaxCount: intOr(tools.MaxCount, 0),
			Names:    append([]string(nil), tools.Names...),
		}
	}
	if budget := config.BudgetMatch; budget != nil && budget.MaxTokens > 0 {
		rule.Budget = &sessions.BudgetMatch{MaxTokens: budget.MaxTokens}
	}
	if reasoning := config.ReasoningMatch; reasoning != nil {
		switch reasoning.Expect {
		case "present", "absent":
			rule.Reasoning = &sessions.ReasoningMatch{Expect: reasoning.Expect}
		}
	}
	if action := config.Action; action != nil {
		if tag := strings.TrimSpace(action.Tag); tag != "" {
			rule.Tag = tag
		}
		rule.SplitSession = boolOr(action.SplitSession, true)
	}
	return rule
}

// boolOr reads an optional bool, falling back when it is unset.
func boolOr(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

// intOr reads an optional int, falling back when it is unset.
func intOr(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	return *value
}

// openSessionsDumper builds the dumper for the given options. A disabled option
// set returns nil, which every caller treats as "dump nothing".
func openSessionsDumper(opts sessions.Options) *sessions.Dumper {
	if strings.TrimSpace(opts.Dir) == "" {
		return nil
	}
	return sessions.New(opts)
}

// sessionsDumpDir reports the configured dump root, for the startup banner.
func sessionsDumpDir(config proxyConfig) string {
	return sessionsOptionsFor(config).Dir
}

// sessionsDumpUsers summarizes who is dumped, for the startup banner.
func sessionsDumpUsers(config proxyConfig) []string {
	opts := sessionsOptionsFor(config)
	users := make([]string, 0, len(opts.UsersWhitelist))
	for user := range opts.UsersWhitelist {
		users = append(users, user)
	}
	return users
}

// sessionsRecord is one in-flight dumped request. It mirrors statsRecord so
// ServeHTTP can begin and finish in one defer.
type sessionsRecord struct {
	round *sessions.Round
}

// beginSessionsDump starts a dump for a routed request, unless the request
// carries no session id or its user is not whitelisted.
//
// The body handed over is the client's own bytes, not the rewritten upstream
// body: the audit must show what the caller sent. The route supplies the
// provider's session header, so the dumped session is the same one the provider
// keys upstream conversations by.
func (h *configHandler) beginSessionsDump(r *http.Request, route effectiveRoute, protocol string, request map[string]any, body []byte, arrival time.Time) *sessionsRecord {
	if h == nil || h.sessions == nil {
		return nil
	}
	_, sessionID, user := statsAttribution(r, route.provider.SessionHeader)
	round := h.sessions.Begin(user, sessionID, protocol, request, body, arrival)
	if round == nil {
		return nil
	}
	return &sessionsRecord{round: round}
}

// finish closes the dump record. It runs after the client has the whole
// response, so the write is off the request's critical path.
func (s *sessionsRecord) finish() {
	if s == nil || s.round == nil {
		return
	}
	s.round.Finish()
}

// noteRoute tells the record which model served the round. The client-facing
// name matters because the request body is rewritten to the provider's name
// before it is forwarded.
func (s *sessionsRecord) noteRoute(route effectiveRoute, protocol string) {
	if s == nil || s.round == nil {
		return
	}
	s.round.NoteRoute(route.clientModelName, route.provider.Name, route.providerModelName, protocol)
}

// sessionsWriter feeds the response bytes to the dump before forwarding them.
// The bytes are forwarded untouched: the audit sees exactly what the client saw.
type sessionsWriter struct {
	http.ResponseWriter
	round *sessions.Round
}

// wrapSessionsWriter returns w instrumented for dumping, or w itself when there
// is nothing to dump.
func wrapSessionsWriter(w http.ResponseWriter, record *sessionsRecord) http.ResponseWriter {
	if record == nil || record.round == nil {
		return w
	}
	return &sessionsWriter{ResponseWriter: w, round: record.round}
}

// WriteHeader records the status and the headers before delegating. The headers
// are copied here because the reverse proxy may add or rewrite them afterwards,
// and an audit should hold what the client actually received.
func (w *sessionsWriter) WriteHeader(status int) {
	w.round.NoteStatus(status)
	w.round.NoteResponseHeaders(w.Header())
	if isStreamingContentType(w.Header().Get("Content-Type")) {
		w.round.NoteStreamed()
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write inspects the payload, then forwards it unchanged.
func (w *sessionsWriter) Write(p []byte) (int, error) {
	if contentType := w.Header().Get("Content-Type"); isStreamingContentType(contentType) {
		w.round.NoteStreamed()
	}
	w.round.WriteResponse(p)
	return w.ResponseWriter.Write(p)
}

// Flush forwards the flush so a streamed response keeps its timing.
func (w *sessionsWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying writer to http.ResponseController, which the
// reverse proxy uses to flush and to hijack.
func (w *sessionsWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// isStreamingContentType reports whether a response is an event stream.
func isStreamingContentType(contentType string) bool {
	return strings.HasPrefix(contentType, "text/event-stream")
}
