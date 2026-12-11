package sessions

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Journal event kinds. A line whose kind is "message" is a conversation entry;
// every other kind records something about the journal itself.
const (
	// KindMessage is one conversation message and carries a seq.
	KindMessage = "message"
	// KindRewind records that the client's history no longer extends what was
	// already written: the common prefix is shorter than the stored history.
	KindRewind = "rewind"
	// KindResync records that the stored history could not be trusted, so the
	// alignment restarted. It distinguishes "the client re-sent history" from
	// "the dumper forgot", which a reader must not confuse.
	KindResync = "resync"
	// KindInstructions records a system-prompt change. It takes no seq: a
	// prompt is not a conversation position.
	KindInstructions = "instructions"
	// KindSettings records a change to the call-defining envelope (tools,
	// sampling). It takes no seq.
	KindSettings = "settings"
	// KindCapped records that the session hit maxSessionBytes and stopped.
	KindCapped = "capped"
)

// line is one journal record. Message fields and event fields share the type so
// a reader can decode a file in one pass, and so the writer emits one shape.
type line struct {
	Kind string `json:"kind"`
	// Seq is the message's position in the session, from 0.
	Seq *int `json:"seq,omitempty"`
	// Round names the request that produced the line.
	Round string `json:"round,omitempty"`
	// At is when the line was written, RFC 3339.
	At string `json:"at,omitempty"`
	// Message is set on KindMessage.
	*Message
	// Digest is the message's alignment key, or an event's own key.
	Digest string `json:"digest,omitempty"`
	// Truncated marks a message shortened to fit maxMessageBytes.
	Truncated bool `json:"truncated,omitempty"`
	// FromResponse marks a message written from the upstream response. A reader
	// can then tell an unanswered tail from a rewritten history.
	FromResponse bool `json:"fromResponse,omitempty"`
	// Common, PrevLen, and Reason describe a rewind/resync.
	Common  *int   `json:"common,omitempty"`
	PrevLen *int   `json:"prevLen,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Text is an instructions payload.
	Text string `json:"text,omitempty"`
	// Value is a settings payload.
	Value json.RawMessage `json:"value,omitempty"`
	// Bytes is how much the session held when it was capped.
	Bytes int64 `json:"bytes,omitempty"`
}

// encode renders a line as one compact JSON line including the newline.
func (l line) encode() ([]byte, error) {
	encoded, err := json.Marshal(l)
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

// journalState is what a session's journal says it already holds.
type journalState struct {
	// digests are the alignment keys of the stored messages, in order.
	digests []string
	// seqs are the message sequence numbers, in order.
	seqs []int
	// fromResponse marks the positions that were written from an upstream
	// response rather than from a client request. Those are the turns a client
	// has not echoed back yet, which is what separates "the client has not sent
	// my last answer" from "the client rewrote its history".
	fromResponse []bool
	// nextSeq is the sequence number the next message takes.
	nextSeq int
	// instructions is the last stored system prompt.
	instructions string
	// envelopeDigest is the last stored settings digest.
	envelopeDigest string
	// bytes is the journal's size on disk.
	bytes int64
	// capped is true once the session reached maxSessionBytes.
	capped bool
	// torn is true when the last line was incomplete or unparsable, which means
	// the stored history may be short.
	torn bool
}

// readJournal replays a journal file into its state. A missing file is an empty
// state, not an error: the first request of a session creates it.
func readJournal(path string) (journalState, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return journalState{}, nil
		}
		return journalState{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return journalState{}, err
	}
	state := journalState{bytes: info.Size()}
	decoder := json.NewDecoder(file)
	for {
		var record line
		if err := decoder.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// A truncated tail is what a crash leaves behind. Everything before
			// it is valid, so keep what was read and flag the gap.
			state.torn = true
			break
		}
		state.apply(record)
	}
	return state, nil
}

// apply folds one decoded line into the state.
func (s *journalState) apply(record line) {
	switch record.Kind {
	case KindMessage:
		if record.Message == nil {
			return
		}
		if record.Digest != "" {
			s.digests = append(s.digests, record.Digest)
		}
		seq := s.nextSeq
		if record.Seq != nil {
			seq = *record.Seq
		}
		s.seqs = append(s.seqs, seq)
		s.fromResponse = append(s.fromResponse, record.FromResponse)
		s.nextSeq = seq + 1
	case KindInstructions:
		s.instructions = record.Text
	case KindSettings:
		s.envelopeDigest = record.Digest
	case KindCapped:
		s.capped = true
	case KindResync:
		// A resync means the alignment restarted; earlier digests stay because
		// they are still what the file holds.
	}
}

// plan is what one request does to a session's journal.
type plan struct {
	// appended are the messages the client added, in order.
	appended []Message
	// rewind is set when the stored history was not a prefix of the request.
	rewind *rewindInfo
	// instructions is set when the system prompt changed.
	instructions *string
	// settings is set when the call-defining envelope changed.
	settings json.RawMessage
	// settingsDigest is the new envelope's digest.
	settingsDigest string
}

// rewindInfo describes where the client's history stopped matching.
type rewindInfo struct {
	common  int
	prevLen int
	reason  string
}

// diffRequest computes what to append for one request against the stored state.
//
// The alignment is a longest-common-prefix over message digests. A model request
// normally re-sends the whole conversation, so the stored messages are a prefix
// of the request and the new tail is exactly what the client added since the
// previous turn. A shorter common prefix means the client rewrote history
// (compaction, truncation, an edited turn): the journal keeps its old lines and
// records the fork rather than deleting evidence.
func diffRequest(state journalState, shape requestShape, digestEnvelope string) plan {
	next := make([]string, 0, len(shape.messages))
	for _, message := range shape.messages {
		next = append(next, message.digest())
	}

	requested := make([]string, 0, len(next))
	for _, digest := range next {
		if digest != "" {
			requested = append(requested, digest)
		}
	}

	common := commonPrefix(requested, state.digests)
	if shape.continuation {
		// The client sent only what is new, so there is no prefix to match.
		common = 0
	}

	plan := plan{}
	if common < len(state.digests) {
		plan.rewind = &rewindInfo{common: common, prevLen: len(state.digests)}
		plan.rewind.reason = rewindReason(state, common, shape.continuation)
	}
	plan.appended = tailMessages(shape.messages, requested, common)

	if state.instructions != shape.instructions {
		instructions := shape.instructions
		plan.instructions = &instructions
	}
	if digestEnvelope != "" && digestEnvelope != state.envelopeDigest {
		plan.settings = shape.envelope
		plan.settingsDigest = digestEnvelope
	}
	return plan
}

// Rewind reasons. They answer different questions, and conflating them would
// make an ordinary turn look like tampering.
const (
	// rewindPending is the normal case: every stored message past the common
	// prefix is an answer this dumper wrote and the client has not echoed back
	// yet. Nothing was rewritten; the client simply sent its next turn.
	rewindPending = "pending-answer"
	// rewindHistory is a genuinely shorter or diverged history: the client
	// dropped, compacted, or edited turns it had already sent.
	rewindHistory = "history-rewritten"
	// rewindContinuation is a request that relies on server-side state, so its
	// input is a pure delta by design.
	rewindContinuation = "continuation"
)

// rewindReason classifies why the stored history was not a prefix of the request.
func rewindReason(state journalState, common int, continuation bool) string {
	if continuation {
		return rewindContinuation
	}
	// Everything the client is missing must be an answer we wrote ourselves.
	for index := common; index < len(state.fromResponse); index++ {
		if !state.fromResponse[index] {
			return rewindHistory
		}
	}
	return rewindPending
}

// tailMessages returns the messages after the first common digests.
//
// Messages with no digest (reasoning-only) never appear in requested, so the
// walk counts digests rather than positions and carries every unkeyed message it
// meets after the prefix has ended.
func tailMessages(messages []Message, requested []string, common int) []Message {
	seen := 0
	started := common == 0
	tail := make([]Message, 0, len(messages))
	for index, message := range messages {
		if !started {
			if message.digest() == "" {
				continue
			}
			if seen < common && seen < len(requested) && requested[seen] == message.digest() {
				seen++
				if seen == common {
					started = true
				}
				continue
			}
			// The prefix ended early; everything from here is new.
			started = true
		}
		tail = append(tail, messages[index])
	}
	return tail
}

// commonPrefix counts the leading equal entries of two digest lists.
func commonPrefix(left, right []string) int {
	limit := len(left)
	if len(right) < limit {
		limit = len(right)
	}
	for index := 0; index < limit; index++ {
		if left[index] != right[index] {
			return index
		}
	}
	return limit
}

// sessionDir returns the directory one session (or child session) writes to.
//
// A child session nests under its parent, which is what lets a reader see a
// title request as part of the session rather than beside it.
func sessionDir(dir, user, session, scope string) string {
	root := filepath.Join(dir, segment(user), segment(session))
	if scope == "" {
		return root
	}
	return filepath.Join(root, segment(scope))
}

// resolveJournalPath returns the journal path for a session, creating nothing.
func resolveJournalPath(dir, user, session, scope string) string {
	return filepath.Join(sessionDir(dir, user, session, scope), "messages.jsonl")
}

// segment makes an untrusted header value safe as one path component.
//
// The value decides where a file is written, so a separator or a parent
// reference must not survive. Ordinary ids are returned unchanged, which keeps
// the layout readable: only a value that needed rewriting gets a hash suffix, so
// two different ids cannot collapse onto the same directory.
func segment(value string) string {
	const maxSegment = 96
	cleaned := make([]byte, 0, len(value))
	for index := 0; index < len(value); index++ {
		char := value[index]
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z',
			char >= '0' && char <= '9', char == '.', char == '_', char == '-':
			cleaned = append(cleaned, char)
		default:
			cleaned = append(cleaned, '_')
		}
	}
	safe := bytes.TrimLeft(cleaned, ".")
	safe = bytes.TrimSpace(safe)
	if len(safe) == 0 {
		return "_"
	}
	if string(safe) == value && len(safe) <= maxSegment {
		return string(safe)
	}
	suffix := digestKey(string(cleaned))
	if len(safe) > maxSegment {
		safe = safe[:maxSegment]
	}
	return string(safe) + "-" + suffix
}

// digestKey is the short hash used where a name may collide.
func digestKey(value string) string {
	message := Message{Role: "path", Parts: []Part{{Type: PartText, Text: value}}}
	return message.digest()
}
