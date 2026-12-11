package sessions

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
)

// Rebuild turns a session's journal back into the requests it recorded.
//
// The dump stores each message once, as the wire item that carried it, so a
// request is reconstructed from the journal rather than from a per-round copy.
// That is what keeps a turn from storing the whole conversation again: the
// question "what did turn 40 send" is answered by the first 40 messages plus the
// envelope in force at that point, both of which are already on disk once.
//
// The returned slices are the messages a reader would hand to a model, in order.
func Rebuild(journalPath string) ([]RebuiltRequest, error) {
	file, err := os.Open(journalPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	records, err := readAllLines(file)
	if err != nil {
		return nil, err
	}

	var (
		// current is the message list every later round extends.
		current []json.RawMessage
		// envelope is the settings payload in force right now, nil until one is
		// written. It is snapshotted into a round when that round first appears,
		// so a later change does not rewrite history.
		envelope json.RawMessage
		// instructions is the system prompt in force right now.
		instructions string
		// order lists the rounds in the order they first appeared, so a round
		// that produced no new message is still reported.
		order []string
		// byRound collects each round's view.
		byRound = map[string]*RebuiltRequest{}
	)

	// get returns the round's view, capturing the settings in force at the moment
	// the round first appears. Capturing here rather than at the end is what makes
	// "what did turn 1 send" answerable after turn 2 changed the instructions.
	get := func(round, at string) *RebuiltRequest {
		request, exists := byRound[round]
		if exists {
			return request
		}
		request = &RebuiltRequest{
			Round:        round,
			At:           at,
			Instructions: instructions,
			Envelope:     append(json.RawMessage(nil), envelope...),
		}
		byRound[round] = request
		order = append(order, round)
		return request
	}

	for _, record := range records {
		switch record.Kind {
		case KindInstructions:
			instructions = record.Text
			// A round that only changed its prompt still exists, and must report
			// the prompt it sent rather than a later one.
			if record.Round != "" {
				get(record.Round, record.At).Instructions = instructions
			}
		case KindSettings:
			envelope = record.Value
			if record.Round != "" {
				get(record.Round, record.At).Envelope = append(json.RawMessage(nil), envelope...)
			}
		case KindRewind:
			// A rewind means the client's history forked. Later rounds extend the
			// forked history, so the rebuilt list is truncated to the common
			// prefix and the events after it decide what follows.
			if record.Common != nil && *record.Common < len(current) {
				current = current[:*record.Common]
			}
		case KindMessage:
			if record.Message == nil {
				continue
			}
			// A message is stored as canonical parts plus a residual of the
			// fields those parts do not cover. Rebuilding puts the two back
			// together, which is why nothing had to be stored twice.
			item, err := itemOf(*record.Message)
			if err != nil {
				continue
			}
			request := get(record.Round, record.At)
			if record.FromResponse {
				// The response's own turn extends the conversation for later
				// rounds, but it was not part of this round's request: the client
				// sends it back on a later turn, if at all.
				current = append(current, item)
				continue
			}
			// A client message belongs to this round's request. Its position is
			// the whole list so far, because the client re-sends the conversation.
			current = append(current, item)
			request.Messages = append([]json.RawMessage(nil), current...)
		}
	}

	requests := make([]RebuiltRequest, 0, len(order))
	for _, round := range order {
		requests = append(requests, *byRound[round])
	}
	return requests, nil
}

// itemOf rebuilds one wire item from a message's canonical parts and residual.
func itemOf(message Message) (json.RawMessage, error) {
	item := make(map[string]any, len(message.Parts)+4)
	if len(message.Wire) > 0 {
		if err := json.Unmarshal(message.Wire, &item); err != nil {
			return nil, err
		}
	}
	item["role"] = message.Role
	if _, exists := item["type"]; !exists {
		item["type"] = "message"
	}

	// Content is rebuilt from the parts, in the protocol's own spelling. Each
	// part remembers the WireType it arrived as (output_text for an assistant
	// turn, input_text for a user one, a bare string for chat), so a rebuild
	// reproduces the client's shape instead of flattening everything to
	// input_text.
	content := make([]any, 0, len(message.Parts))
	bareText := ""
	for _, part := range message.Parts {
		switch part.Type {
		case PartText:
			if part.WireType == wireBareString {
				bareText = part.Text
				continue
			}
			kind := part.WireType
			if kind == "" {
				kind = "input_text"
			}
			content = append(content, map[string]any{"type": kind, "text": part.Text})
		case PartThinking:
			content = append(content, map[string]any{"type": "thinking", "thinking": part.Text})
		case PartImage:
			kind := part.WireType
			if kind == "" {
				kind = "input_image"
			}
			content = append(content, map[string]any{"type": kind, "image_url": part.Text})
		case PartToolCall:
			item["type"] = "function_call"
			item["name"] = part.Name
			item["call_id"] = part.CallID
			if len(part.Args) > 0 {
				item["arguments"] = string(part.Args)
			}
			delete(item, "role")
			return json.Marshal(item)
		case PartToolResult:
			item["type"] = "function_call_output"
			item["call_id"] = part.CallID
			item["output"] = part.Output
			delete(item, "role")
			return json.Marshal(item)
		}
	}
	// chat-completions sends content as a bare string; a rebuilt item must keep
	// that shape or the request would not be the one the client sent.
	if bareText != "" && len(content) == 0 {
		item["content"] = bareText
		return json.Marshal(item)
	}
	if len(content) > 0 {
		item["content"] = content
	}
	return json.Marshal(item)
}

// wireBareString marks a text part a protocol sent as a plain string rather than
// a typed block (chat-completions spells content that way).
const wireBareString = "string"

// RebuiltRequest is one round as the journal can reconstruct it.
type RebuiltRequest struct {
	// Round names the request.
	Round string `json:"round"`
	// At is when the round was recorded.
	At string `json:"at"`
	// Instructions is the system prompt in force for this round.
	Instructions string `json:"instructions,omitempty"`
	// Envelope is the call-defining fields in force, as the client sent them.
	Envelope json.RawMessage `json:"envelope,omitempty"`
	// Messages is the conversation this round sent, in order.
	Messages []json.RawMessage `json:"messages"`
}

// Body assembles the request body a client sent, given the field that holds the
// conversation in its protocol.
//
// The journal deliberately does not store the request body again -- that would
// duplicate every message -- so a reader that wants the original JSON calls this
// to put the pieces back together.
func (r RebuiltRequest) Body(conversationField string) ([]byte, error) {
	if conversationField == "" {
		return nil, errors.New("a conversation field name is required (input, messages, ...)")
	}
	body := make(map[string]any, 4)
	if len(r.Envelope) > 0 {
		if err := json.Unmarshal(r.Envelope, &body); err != nil {
			return nil, err
		}
	}
	if r.Instructions != "" {
		body["instructions"] = r.Instructions
	}
	items := make([]any, 0, len(r.Messages))
	for _, message := range r.Messages {
		var decoded any
		if err := json.Unmarshal(message, &decoded); err != nil {
			return nil, err
		}
		items = append(items, decoded)
	}
	body[conversationField] = items
	return json.Marshal(body)
}

// readAllLines decodes every journal line, stopping at a torn tail.
func readAllLines(file *os.File) ([]line, error) {
	scanner := bufio.NewScanner(file)
	// A single message can be large: an inline image is stored whole.
	scanner.Buffer(make([]byte, 0, 64<<10), 64<<20)
	records := make([]line, 0, 64)
	for scanner.Scan() {
		raw := scanner.Bytes()
		if len(raw) == 0 {
			continue
		}
		var record line
		if err := json.Unmarshal(raw, &record); err != nil {
			// A crash can leave a partial last line; everything before it is
			// still valid, so the rebuild keeps what it read.
			break
		}
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		return records, nil
	}
	return records, nil
}
