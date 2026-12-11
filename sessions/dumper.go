package sessions

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultDir is where sessions are dumped when the config names no directory.
const DefaultDir = "~/.llm-proxy/sessions-dump"

// DefaultUser is the user key an unauthenticated caller is filed under.
//
// llm-proxy does not authenticate clients: a mapping in front of it states the
// identity. A deployment with no such mapping therefore has no user, and its
// traffic still deserves a home if an operator asks for it. The whitelist
// normally holds real users only, so this key is unreachable until a policy
// change asks for it -- which is why it is implemented rather than stubbed.
const DefaultUser = "default"

// WildcardUser in the whitelist dumps every user, including DefaultUser.
const WildcardUser = "*"

// defaultStateLimit is how many sessions keep their alignment state in memory.
const defaultStateLimit = 1024

// Options configures a Dumper. The zero value is disabled.
type Options struct {
	// Dir is the dump root; empty disables dumping.
	Dir string
	// UsersWhitelist names the users whose traffic is dumped. A WildcardUser
	// entry dumps everyone.
	UsersWhitelist map[string]bool
	// MaxMessageBytes caps one stored message; 0 stores it whole.
	MaxMessageBytes int
	// MaxSessionBytes caps one session's journal; 0 stores it whole.
	MaxSessionBytes int64
	// Now is injectable for tests; nil means time.Now.
	Now func() time.Time
	// StateLimit bounds the in-memory alignment cache; 0 uses the default.
	StateLimit int
	// TitleGen recognises a client's title requests so they can be filed as a
	// child session. Nil disables recognition, which is the default.
	TitleGen *TitleGenRule
}

// Dumper writes conversation journals. It is safe for concurrent use: requests
// for different sessions write concurrently, and requests for one session are
// serialized so their sequence numbers cannot interleave.
type Dumper struct {
	dir             string
	usersWhitelist  map[string]bool
	maxMessageBytes int
	maxSessionBytes int64
	titleGen        *TitleGenRule
	now             func() time.Time
	stateLimit      int

	mu     sync.Mutex
	states map[string]*sessionState
	order  []string
	closed bool

	// warnings throttles repeated write failures so a broken disk does not fill
	// the log with one line per request.
	warnMu   sync.Mutex
	warnedAt map[string]time.Time
}

// sessionState is one session's in-memory alignment state and write lock.
type sessionState struct {
	mu    sync.Mutex
	state journalState
	// loaded is true once the journal has been read.
	loaded bool
}

// New prepares a dumper. It touches no files: directories appear on the first
// dumped request, so a proxy that never sees whitelisted traffic leaves nothing
// behind.
func New(opts Options) *Dumper {
	if strings.TrimSpace(opts.Dir) == "" {
		return nil
	}
	limit := opts.StateLimit
	if limit <= 0 {
		limit = defaultStateLimit
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	whitelist := make(map[string]bool, len(opts.UsersWhitelist))
	for user, allowed := range opts.UsersWhitelist {
		if allowed {
			whitelist[user] = true
		}
	}
	return &Dumper{
		dir:             opts.Dir,
		usersWhitelist:  whitelist,
		maxMessageBytes: opts.MaxMessageBytes,
		maxSessionBytes: opts.MaxSessionBytes,
		titleGen:        opts.TitleGen,
		now:             now,
		stateLimit:      limit,
		states:          map[string]*sessionState{},
		warnedAt:        map[string]time.Time{},
	}
}

// Allowed reports whether a user's traffic is dumped. An empty user is filed
// under DefaultUser before the check, so a policy that enables it works without
// touching the caller.
func (d *Dumper) Allowed(user string) bool {
	if d == nil {
		return false
	}
	if d.usersWhitelist[WildcardUser] {
		return true
	}
	return d.usersWhitelist[userKey(user)]
}

// userKey maps an empty identity onto DefaultUser.
func userKey(user string) string {
	trimmed := strings.TrimSpace(user)
	if trimmed == "" {
		return DefaultUser
	}
	return trimmed
}

// Round is one in-flight request being dumped. A nil Round accepts writes and
// discards them, so the caller needs no nil checks.
type Round struct {
	dumper  *Dumper
	user    string
	session string
	at      time.Time
	number  string

	// shape is the parsed request, kept until Finish compares the response.
	shape requestShape

	// clientModel, provider, providerModel and protocol name what served the
	// round, so the record stays readable after the config changes.
	clientModel   string
	provider      string
	providerModel string
	protocol      string

	capture *Capture
	// scope names the child session this round belongs to, or "" for the
	// conversation itself. A recognised title request writes under TitleGenScope
	// so its own history never enters the conversation's alignment.
	scope string
	// requestKind tags a round that recognition identified without splitting the
	// session, so a reader still learns what the request was.
	requestKind string
	// requestBytes and requestHash describe the original client body.
	requestBytes int
	requestHash  string
	// requestBody is the client's own bytes, kept so the round can be replayed.
	requestBody []byte
	// responseBody is every byte the client received, kept verbatim.
	responseBody []byte
	// responseHeaders are the response headers as they were sent.
	responseHeaders http.Header
	// status is the response status code.
	status int
	// streamed records that the response was an event stream.
	streamed bool
}

// Begin starts dumping one request. It returns nil when the request is not
// dumped: no session id, or a user outside the whitelist. A nil round is the
// common case and must stay cheap.
func (d *Dumper) Begin(user, session, protocol string, request map[string]any, body []byte, at time.Time) *Round {
	if d == nil {
		return nil
	}
	trimmedSession := strings.TrimSpace(session)
	if trimmedSession == "" {
		// Without a session id there is no conversation to append to, and
		// inventing one would make every request its own session.
		return nil
	}
	key := userKey(user)
	if !d.Allowed(key) {
		return nil
	}
	if at.IsZero() {
		at = d.now()
	}
	shape := parseRequest(protocol, request)
	// Recognition runs before the round is built so the scope decides the paths
	// and the state slot from the first write.
	scope, kind := "", ""
	if d.titleGen != nil && d.titleGen.matches(shape) {
		kind = d.titleGen.Tag
		if d.titleGen.SplitSession {
			scope = TitleGenScope
		}
	}
	return &Round{
		dumper:       d,
		user:         key,
		session:      trimmedSession,
		scope:        scope,
		requestKind:  kind,
		at:           at,
		number:       at.Format("20060102T150405.000"),
		shape:        shape,
		requestBytes: len(body),
		requestHash:  bodyDigest(body),
		requestBody:  append([]byte(nil), body...),
		capture:      newCapture(protocol),
	}
}

// sessionName is the name this round's own directory records: the session id for
// the conversation, the scope for a child session.
func (r *Round) sessionName() string {
	if r == nil {
		return ""
	}
	if r.scope != "" {
		return r.scope
	}
	return r.session
}

// parentSession names the session this round belongs to, empty for the
// conversation itself.
func (r *Round) parentSession() string {
	if r == nil || r.scope == "" {
		return ""
	}
	return r.session
}

// Session reports the session id this round writes to.
func (r *Round) Session() string {
	if r == nil {
		return ""
	}
	return r.session
}

// User reports the user key this round writes under.
func (r *Round) User() string {
	if r == nil {
		return ""
	}
	return r.user
}

// NoteStatus records the response status before the body is inspected.
func (r *Round) NoteStatus(status int) {
	if r == nil || status == 0 {
		return
	}
	r.status = status
}

// NoteRoute records which model served the round: the name the client asked for
// and the name it was resolved to. An auditor reading a journal needs both, or a
// round cannot be tied to an upstream after the config changes.
func (r *Round) NoteRoute(clientModel, provider, providerModel, protocol string) {
	if r == nil {
		return
	}
	r.clientModel = clientModel
	r.provider = provider
	r.providerModel = providerModel
	r.protocol = protocol
}

// NoteStreamed records that the response is an event stream.
func (r *Round) NoteStreamed() {
	if r == nil {
		return
	}
	r.streamed = true
}

// WriteResponse inspects bytes on their way to the client. It never modifies
// them: the audit must see exactly what the client saw.
func (r *Round) WriteResponse(p []byte) {
	if r == nil || len(p) == 0 {
		return
	}
	// Keep the bytes the client received. The audit must be able to reproduce
	// the response, not just describe it, so this is the raw stream rather than
	// a re-encoding of the parsed turn.
	r.responseBody = append(r.responseBody, p...)
	r.capture.Write(p)
}

// NoteResponseHeaders records the headers the client received, so a round can be
// read without the journal's own interpretation standing in for them.
func (r *Round) NoteResponseHeaders(header http.Header) {
	if r == nil || header == nil {
		return
	}
	cloned := make(http.Header, len(header))
	for name, values := range header {
		cloned[name] = append([]string(nil), values...)
	}
	r.responseHeaders = cloned
}

// Finish writes this round's appended messages and its round record. It is safe
// to call once per round and does nothing afterwards.
func (r *Round) Finish() {
	if r == nil || r.dumper == nil {
		return
	}
	assistant := r.capture.Finish()
	r.dumper.finish(r, assistant)
}

// finish is the write path: read state, diff, append, record.
func (d *Dumper) finish(round *Round, assistant []Message) {
	state := d.stateFor(round.user, round.session, round.scope)
	state.mu.Lock()
	defer state.mu.Unlock()

	if !state.loaded {
		loaded, err := readJournal(resolveJournalPath(d.dir, round.user, round.session, round.scope))
		if err != nil {
			d.warn("read", round, err)
		}
		state.state = loaded
		state.loaded = true
	}
	if state.state.capped {
		return
	}

	plan := diffRequest(state.state, round.shape, envelopeDigest(round.shape.envelope))
	if state.state.torn {
		plan.rewind = &rewindInfo{
			common:  len(state.state.digests),
			prevLen: len(state.state.digests),
			reason:  "torn-tail",
		}
	}

	lines := make([]line, 0, len(plan.appended)+len(assistant)+4)
	seq := state.state.nextSeq
	appendMessage := func(message Message, fromResponse bool) {
		record := line{
			Kind:         KindMessage,
			Seq:          intPtr(seq),
			Round:        round.number,
			At:           round.at.Format(TimeLayout),
			Message:      &message,
			Digest:       message.digest(),
			FromResponse: fromResponse,
		}
		message, truncated := d.clampMessage(message)
		if truncated {
			record.Message = &message
			record.Digest = message.digest()
			record.Truncated = true
		}
		lines = append(lines, record)
		seq++
	}

	if plan.rewind != nil {
		lines = append(lines, line{
			Kind:    KindRewind,
			Round:   round.number,
			At:      round.at.Format(TimeLayout),
			Common:  intPtr(plan.rewind.common),
			PrevLen: intPtr(plan.rewind.prevLen),
			Reason:  plan.rewind.reason,
		})
	}
	if plan.instructions != nil {
		lines = append(lines, line{
			Kind:   KindInstructions,
			Round:  round.number,
			At:     round.at.Format(TimeLayout),
			Digest: instructionsDigest(*plan.instructions),
			Text:   *plan.instructions,
		})
	}
	if len(plan.settings) > 0 {
		lines = append(lines, line{
			Kind:   KindSettings,
			Round:  round.number,
			At:     round.at.Format(TimeLayout),
			Digest: plan.settingsDigest,
			Value:  plan.settings,
		})
	}
	for _, message := range plan.appended {
		appendMessage(message, false)
	}
	// The response's own messages are appended after the request tail. They are
	// what the client echoes on the next turn, so storing them now is what makes
	// the next diff a pure append.
	assistantSeqs := make([]int, 0, len(assistant))
	for _, message := range assistant {
		assistantSeqs = append(assistantSeqs, seq)
		appendMessage(message, true)
	}

	if err := d.writeJournal(round, state, lines); err != nil {
		d.warn("write", round, err)
		return
	}
	// The payload is written before the round record, so a record never claims
	// files that are not on disk yet.
	if err := d.writePayload(round); err != nil {
		d.warn("payload", round, err)
	}
	d.writeRound(round, plan, assistantSeqs, len(plan.appended))
}

// writePayload stores what the journal does not already hold: the response
// exactly as it crossed the wire, and the round's metadata.
//
// The request is deliberately NOT stored again. Its content lives in the journal
// as one wire item per message, written once when the message first appears, so
// a full copy here would store the whole history again on every turn -- the very
// duplication this package exists to avoid. A reader reconstructs the request
// from the journal's items in `seq` order plus the stored envelope.
func (d *Dumper) writePayload(round *Round) error {
	if len(round.responseBody) == 0 && len(round.responseHeaders) == 0 {
		return nil
	}
	dir := filepath.Join(sessionDir(d.dir, round.user, round.session, round.scope), "rounds", segment(round.number))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	meta := payloadMeta{
		Round:         round.number,
		At:            round.at.Format(TimeLayout),
		Status:        round.status,
		Stream:        round.streamed,
		RequestBytes:  len(round.requestBody),
		RequestSHA256: round.requestHash,
		ResponseBytes: len(round.responseBody),
		Headers:       round.responseHeaders,
	}
	if encoded, err := json.MarshalIndent(meta, "", "  "); err == nil {
		if err := writeFileSync(filepath.Join(dir, "meta.json"), append(encoded, '\n')); err != nil {
			return err
		}
	}
	if len(round.responseBody) > 0 {
		return writeFileSync(filepath.Join(dir, "response.txt"), round.responseBody)
	}
	return nil
}

// payloadMeta describes one round's raw files.
type payloadMeta struct {
	Round         string      `json:"round"`
	At            string      `json:"at"`
	Status        int         `json:"status,omitempty"`
	Stream        bool        `json:"stream,omitempty"`
	RequestBytes  int         `json:"requestBytes"`
	RequestSHA256 string      `json:"requestSha256,omitempty"`
	ResponseBytes int         `json:"responseBytes"`
	Headers       http.Header `json:"headers,omitempty"`
}

// writeFileSync replaces path with payload and flushes it to the device.
func writeFileSync(path string, payload []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.Write(payload); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// clampMessage applies maxMessageBytes to one message.
func (d *Dumper) clampMessage(message Message) (Message, bool) {
	if d.maxMessageBytes <= 0 {
		return message, false
	}
	total := 0
	for _, part := range message.Parts {
		total += len(part.Text) + len(part.Output) + len(part.Args)
	}
	if total <= d.maxMessageBytes {
		return message, false
	}
	clamped := Message{Role: message.Role, Parts: make([]Part, 0, len(message.Parts))}
	remaining := d.maxMessageBytes
	for _, part := range message.Parts {
		if remaining <= 0 {
			break
		}
		size := len(part.Text) + len(part.Output) + len(part.Args)
		if size <= remaining {
			clamped.Parts = append(clamped.Parts, part)
			remaining -= size
			continue
		}
		switch {
		case len(part.Text) > 0:
			if remaining > len(part.Text) {
				remaining = len(part.Text)
			}
			part.Text = part.Text[:remaining]
		case len(part.Output) > 0:
			if remaining > len(part.Output) {
				remaining = len(part.Output)
			}
			part.Output = part.Output[:remaining]
		}
		clamped.Parts = append(clamped.Parts, part)
		remaining = 0
	}
	return clamped, true
}

// writeJournal appends the prepared lines, honouring maxSessionBytes.
func (d *Dumper) writeJournal(round *Round, state *sessionState, lines []line) error {
	if len(lines) == 0 {
		return nil
	}
	path := resolveJournalPath(d.dir, round.user, round.session, round.scope)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := d.ensureSessionFile(filepath.Dir(path), round); err != nil {
		return err
	}
	var payload []byte
	for _, record := range lines {
		encoded, err := record.encode()
		if err != nil {
			return err
		}
		payload = append(payload, encoded...)
	}
	if d.maxSessionBytes > 0 && state.state.bytes+int64(len(payload)) > d.maxSessionBytes {
		capped, err := line{Kind: KindCapped, Round: round.number, At: round.at.Format(TimeLayout), Bytes: state.state.bytes}.encode()
		if err != nil {
			return err
		}
		if err := appendFile(path, capped); err != nil {
			return err
		}
		state.state.bytes += int64(len(capped))
		state.state.capped = true
		return nil
	}
	if err := appendFile(path, payload); err != nil {
		return err
	}
	state.state.bytes += int64(len(payload))
	for _, record := range lines {
		state.state.apply(record)
	}
	state.state.torn = false
	return nil
}

// writeRound appends the round record. It is separate from the journal because a
// round with no appended messages still produced a request and a response.
func (d *Dumper) writeRound(round *Round, plan plan, assistantSeqs []int, appended int) {
	record := roundRecord{
		Round:          round.number,
		At:             round.at.Format(TimeLayout),
		User:           round.user,
		Session:        round.sessionName(),
		ParentSession:  round.parentSession(),
		ClientModel:    round.clientModel,
		Provider:       round.provider,
		ProviderModel:  round.providerModel,
		Protocol:       round.protocol,
		Status:         round.status,
		RequestKind:    round.requestKind,
		Stream:         round.streamed,
		RequestBytes:   round.requestBytes,
		RequestSHA256:  round.requestHash,
		Messages:       len(round.shape.messages),
		Continuation:   round.shape.continuation,
		Appended:       appended,
		AssistantSeqs:  assistantSeqs,
		Instructions:   plan.instructions != nil,
		SettingsChange: len(plan.settings) > 0,
	}
	if plan.rewind != nil {
		record.Rewind = plan.rewind.reason
		record.RewindCommon = plan.rewind.common
		record.RewindPrevLen = plan.rewind.prevLen
	}
	path := filepath.Join(sessionDir(d.dir, round.user, round.session, round.scope), "rounds.jsonl")
	encoded, err := record.encode()
	if err != nil {
		return
	}
	if err := appendFile(path, encoded); err != nil {
		d.warn("round", round, err)
	}
}

// ensureSessionFile writes session.json once, so a later reader knows which user
// and session the directory belongs to without decoding the path.
//
// A child session declares its parent and role, which is what makes the nesting
// on disk mean something a reader can act on rather than an unexplained
// subdirectory.
func (d *Dumper) ensureSessionFile(dir string, round *Round) error {
	path := filepath.Join(dir, "session.json")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	header := sessionHeader{
		Schema:    sessionSchema,
		User:      round.user,
		Session:   round.sessionName(),
		CreatedAt: round.at.Format(TimeLayout),
	}
	if round.scope != "" {
		header.Parent = round.session
		header.Role = TitleGenRole
	}
	encoded, err := json.MarshalIndent(header, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return nil
		}
		return err
	}
	defer file.Close()
	_, err = file.Write(encoded)
	return err
}

// sessionSchema is the session.json layout version.
//
// 2 added parent and role, so a child session can name the session it belongs
// to. A reader that only understands 1 still finds every file it needs; it just
// cannot tell a child from a root on its own.
const sessionSchema = 2

// sessionHeader is the immutable session.json payload.
type sessionHeader struct {
	Schema int    `json:"schema"`
	User   string `json:"user"`
	// Session is this session's own name, not a path: a child records
	// TitleGenScope and names its parent separately.
	Session string `json:"session"`
	// Parent names the session this one belongs to; empty for a root session.
	Parent string `json:"parent,omitempty"`
	// Role says why a child session exists, empty for the conversation itself.
	Role      string `json:"role,omitempty"`
	CreatedAt string `json:"createdAt"`
}

// roundRecord is one line of rounds.jsonl.
type roundRecord struct {
	Round          string `json:"round"`
	At             string `json:"at"`
	User           string `json:"user"`
	Session        string `json:"session"`
	ClientModel    string `json:"model,omitempty"`
	Provider       string `json:"provider,omitempty"`
	ProviderModel  string `json:"providerModel,omitempty"`
	Protocol       string `json:"protocol,omitempty"`
	Status         int    `json:"status,omitempty"`
	Stream         bool   `json:"stream,omitempty"`
	RequestBytes   int    `json:"requestBytes"`
	RequestSHA256  string `json:"requestSha256"`
	Messages       int    `json:"messages"`
	Continuation   bool   `json:"continuation,omitempty"`
	Appended       int    `json:"appended"`
	AssistantSeqs  []int  `json:"assistantSeqs,omitempty"`
	Instructions   bool   `json:"instructions,omitempty"`
	SettingsChange bool   `json:"settingsChange,omitempty"`
	// ParentSession names the session a child round belongs to.
	ParentSession string `json:"parentSession,omitempty"`
	// RequestKind tags a round recognition identified, so a reader learns what
	// the request was even when the session was not split.
	RequestKind   string `json:"requestKind,omitempty"`
	Rewind        string `json:"rewind,omitempty"`
	RewindCommon  int    `json:"rewindCommon,omitempty"`
	RewindPrevLen int    `json:"rewindPrevLen,omitempty"`
}

func (r roundRecord) encode() ([]byte, error) {
	encoded, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

// stateFor returns the session's state slot, evicting the oldest when the cache
// is full. An evicted session simply re-reads its journal on the next request.
func (d *Dumper) stateFor(user, session, scope string) *sessionState {
	key := user + "\x00" + session + "\x00" + scope
	d.mu.Lock()
	defer d.mu.Unlock()
	if state, ok := d.states[key]; ok {
		return state
	}
	if len(d.order) >= d.stateLimit {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.states, oldest)
	}
	state := &sessionState{}
	d.states[key] = state
	d.order = append(d.order, key)
	return state
}

// Close stops accepting writes. Files are opened per write, so there is nothing
// to flush, but a closed dumper must not create more sessions.
func (d *Dumper) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	d.closed = true
	d.states = map[string]*sessionState{}
	d.order = nil
	d.mu.Unlock()
	return nil
}

// warn prints a throttled warning about a dump failure. Dumping is an audit
// side channel: a failure is reported and otherwise ignored, never returned to
// the client.
func (d *Dumper) warn(what string, round *Round, err error) {
	d.warnMu.Lock()
	last, seen := d.warnedAt[what]
	now := d.now()
	report := !seen || now.Sub(last) >= time.Minute
	if report {
		d.warnedAt[what] = now
	}
	d.warnMu.Unlock()
	if !report {
		return
	}
	fmt.Fprintf(os.Stderr, "warning: sessions dump %s: %v (user %q session %q)\n", what, err, round.user, round.session)
}

// appendFile appends payload to path, creating it when missing.
func appendFile(path string, payload []byte) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.Write(payload); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func intPtr(value int) *int { return &value }

// TimeLayout is the timestamp format every line carries.
const TimeLayout = time.RFC3339

// bodyDigest is the short sha256 written into a round record.
func bodyDigest(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	message := Message{Role: "body", Parts: []Part{{Type: PartText, Text: string(body)}}}
	return message.digest()
}

// envelopeDigest keys the call-defining envelope, or "" when there is none.
func envelopeDigest(envelope json.RawMessage) string {
	if len(envelope) == 0 {
		return ""
	}
	message := Message{Role: "envelope", Parts: []Part{{Type: PartText, Text: string(envelope)}}}
	return message.digest()
}

// instructionsDigest keys a system prompt.
func instructionsDigest(text string) string {
	if text == "" {
		return ""
	}
	message := Message{Role: "instructions", Parts: []Part{{Type: PartText, Text: text}}}
	return message.digest()
}
