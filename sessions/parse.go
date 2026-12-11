package sessions

import (
	"encoding/json"
	"strings"
)

// Wire protocol names, matching the values open_ai routes with.
const (
	// ProtocolResponses is the OpenAI Responses API.
	ProtocolResponses = "openai-responses"
	// ProtocolChat is the OpenAI chat-completions API.
	ProtocolChat = "openai-chat"
	// ProtocolAnthropic is the Anthropic Messages API.
	ProtocolAnthropic = "anthropic-messages"
)

// conversationKeys are the request fields that hold the conversation itself.
// Everything else in the body describes the call and is kept as the envelope.
//
// This is a denylist, not an allowlist, on purpose. A gateway sees fields it has
// never heard of -- store, safety_identifier, service_tier, prompt_cache_key, and
// whatever the next protocol revision adds -- and an audit that silently drops
// them is not an audit. Keeping the whole body and removing only the messages
// means a new field is recorded the day it appears.
var conversationKeys = map[string]bool{
	"input":        true,
	"messages":     true,
	"instructions": true,
	"system":       true,
	// "model" stays in the envelope: a round must be reproducible with the model
	// the client actually asked for, and the proxy rewrites the body's model to
	// the provider's name before forwarding.
	"previous_response_id": true,
}

// requestShape is the canonical view of one proxied request.
type requestShape struct {
	// instructions is the system prompt, however the protocol spells it. It is
	// kept out of the message list so a client that re-sends or drops it does
	// not shift every message index.
	instructions string
	// envelope is the compact JSON of the call-defining fields, or nil.
	envelope json.RawMessage
	// messages is the conversation as the client sent it, in order.
	messages []Message
	// continuation is true when the request relies on server-side state
	// (previous_response_id), which makes its input a pure delta.
	continuation bool
}

// parseRequest reduces a decoded request body to its canonical shape.
//
// The protocol the caller names is a hint, not the answer. A gateway routes
// /v1/chat/completions through its Responses pipeline (protocolForPath maps both
// paths to openai-responses), so the declared protocol can disagree with the
// body. The body is what the client actually sent, so its shape wins: a request
// carrying `messages` is chat-shaped even when the route says Responses, and
// trusting the route instead would record a chat request as an empty
// conversation.
func parseRequest(protocol string, request map[string]any) requestShape {
	return parseRequestShape(protocolForBody(protocol, request), request)
}

// protocolForBody decides a request's protocol from the fields it carries.
//
// Anthropic and chat both spell the conversation `messages`, so the field name
// alone cannot separate them; the distinguishing marks are Anthropic's top-level
// `system` and its `max_tokens` requirement, against chat's system turn inside
// the list. The declared protocol breaks the remaining tie.
func protocolForBody(declared string, request map[string]any) string {
	_, hasInput := request["input"]
	_, hasMessages := request["messages"]
	_, hasSystem := request["system"]
	_, hasMaxTokens := request["max_tokens"]

	switch declared {
	case ProtocolAnthropic:
		// A caller that already knows the protocol is never overridden: the body
		// is checked only to rescue a mislabelled route.
		return ProtocolAnthropic
	case ProtocolChat:
		if hasMessages {
			return ProtocolChat
		}
	case ProtocolResponses:
		if hasInput {
			return ProtocolResponses
		}
		if hasMessages && hasMaxTokens && hasSystem {
			return ProtocolAnthropic
		}
		if hasMessages {
			return ProtocolChat
		}
	}

	if hasInput {
		return ProtocolResponses
	}
	if hasMessages {
		return ProtocolChat
	}
	if declared != "" {
		return declared
	}
	return ProtocolResponses
}

// parseRequestShape dispatches on an already-decided protocol.
func parseRequestShape(protocol string, request map[string]any) requestShape {
	switch protocol {
	case ProtocolAnthropic:
		return parseAnthropicRequest(request)
	case ProtocolChat:
		return parseChatRequest(request)
	default:
		return parseResponsesRequest(request)
	}
}

// parseResponsesRequest reads the Responses API's input list.
func parseResponsesRequest(request map[string]any) requestShape {
	shape := requestShape{envelope: envelopeOf(request)}
	if instructions, ok := request["instructions"].(string); ok {
		shape.instructions = strings.TrimSpace(instructions)
	}
	if previous, ok := request["previous_response_id"].(string); ok && strings.TrimSpace(previous) != "" {
		shape.continuation = true
	}
	var items []any
	switch input := request["input"].(type) {
	case string:
		if strings.TrimSpace(input) != "" {
			shape.messages = append(shape.messages, Message{
				Role:  "user",
				Parts: []Part{{Type: PartText, Text: input}},
				Wire:  wireOf(input),
			})
		}
	case []any:
		items = input
	}
	var systems []string
	for _, entry := range items {
		item, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := item["type"].(string)
		if kind != "" && kind != "message" {
			// function_call, function_call_output, reasoning: shaped blocks.
			parts := appendPart(nil, item)
			if len(parts) == 0 {
				continue
			}
			shape.messages = append(shape.messages, Message{Role: roleOfItem(item, parts), Parts: parts, Wire: wireOf(item)})
			continue
		}
		role, _ := item["role"].(string)
		parts := contentParts(item["content"])
		if role == "system" || role == "developer" {
			if text := joinText(parts); text != "" {
				systems = append(systems, text)
			}
			continue
		}
		if len(parts) == 0 {
			continue
		}
		shape.messages = append(shape.messages, Message{Role: normalizeRole(role), Parts: parts, Wire: wireOf(item)})
	}
	if len(systems) > 0 {
		shape.instructions = strings.TrimSpace(strings.Join(append([]string{shape.instructions}, systems...), "\n\n"))
	}
	return shape
}

// roleOfItem names the author of a non-message Responses item.
func roleOfItem(item map[string]any, parts []Part) string {
	if role, ok := item["role"].(string); ok && role != "" {
		return normalizeRole(role)
	}
	for _, part := range parts {
		if part.Type == PartToolCall {
			return "assistant"
		}
		if part.Type == PartToolResult {
			return "user"
		}
	}
	return "assistant"
}

// parseChatRequest reads the chat-completions messages list.
func parseChatRequest(request map[string]any) requestShape {
	shape := requestShape{envelope: envelopeOf(request)}
	messages, _ := request["messages"].([]any)
	var systems []string
	for _, entry := range messages {
		message, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		role, _ := message["role"].(string)
		// A tool reply carries its payload in content and names the call it
		// answers. Reading content as text as well would store the same output
		// twice and split one message into two parts.
		var parts []Part
		if callID, ok := message["tool_call_id"].(string); ok && callID != "" {
			parts = chatToolParts(message)
		} else {
			parts = contentParts(message["content"])
			parts = append(parts, chatToolParts(message)...)
		}
		if role == "system" || role == "developer" {
			if text := joinText(parts); text != "" {
				systems = append(systems, text)
			}
			continue
		}
		if len(parts) == 0 {
			continue
		}
		shape.messages = append(shape.messages, Message{Role: normalizeRole(role), Parts: parts, Wire: wireOf(message)})
	}
	if len(systems) > 0 {
		shape.instructions = strings.TrimSpace(strings.Join(systems, "\n\n"))
	}
	return shape
}

// chatToolParts lifts a chat message's tool_calls and tool_call_id into parts.
func chatToolParts(message map[string]any) []Part {
	var parts []Part
	if calls, ok := message["tool_calls"].([]any); ok {
		for _, entry := range calls {
			call, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			function, _ := call["function"].(map[string]any)
			name, _ := function["name"].(string)
			callID, _ := call["id"].(string)
			parts = append(parts, Part{
				Type:   PartToolCall,
				Name:   name,
				CallID: callID,
				Args:   argsOf(function["arguments"]),
			})
		}
	}
	if callID, ok := message["tool_call_id"].(string); ok && callID != "" {
		parts = append(parts, Part{
			Type:   PartToolResult,
			CallID: callID,
			Output: textOf(message["content"]),
		})
	}
	return parts
}

// parseAnthropicRequest reads the Messages API's system field and messages.
func parseAnthropicRequest(request map[string]any) requestShape {
	shape := requestShape{envelope: envelopeOf(request)}
	if text := textOf(request["system"]); text != "" {
		shape.instructions = strings.TrimSpace(text)
	}
	messages, _ := request["messages"].([]any)
	for _, entry := range messages {
		message, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		role, _ := message["role"].(string)
		parts := contentParts(message["content"])
		if len(parts) == 0 {
			continue
		}
		shape.messages = append(shape.messages, Message{Role: normalizeRole(role), Parts: parts, Wire: wireOf(message)})
	}
	return shape
}

// contentParts canonicalizes a content value that may be a string or a list of
// typed blocks.
func contentParts(value any) []Part {
	switch typed := value.(type) {
	case string:
		if typed == "" {
			return nil
		}
		// A bare string is a shape, not just a value: a rebuild has to put it
		// back as a string rather than wrap it in a typed block.
		return []Part{{Type: PartText, Text: typed, WireType: wireBareString}}
	case []any:
		return partsOf(typed, "")
	default:
		return nil
	}
}

// joinText concatenates the visible text of a part list.
func joinText(parts []Part) string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Type == PartText && part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// normalizeRole folds the spellings of a role onto the two the journal uses for
// alignment. Anything unrecognized is kept as-is so the record stays truthful.
func normalizeRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "assistant", "model":
		return "assistant"
	case "user", "tool", "function":
		return "user"
	case "":
		return "user"
	default:
		return strings.ToLower(strings.TrimSpace(role))
	}
}

// envelopeOf keeps every request field except the conversation. The result is
// the caller's own JSON, so a field this proxy does not understand survives.
func envelopeOf(request map[string]any) json.RawMessage {
	if len(request) == 0 {
		return nil
	}
	fields := make(map[string]any, len(request))
	for key, value := range request {
		if conversationKeys[key] {
			continue
		}
		fields[key] = value
	}
	if len(fields) == 0 {
		return nil
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return encoded
}
