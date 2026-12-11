package sessions

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// maxBufferedResponse bounds a non-streaming body the capture keeps. A response
// larger than this contributes no assistant turn, which loses one round's output
// rather than the proxy's memory.
const maxBufferedResponse = 8 << 20

// maxPartialCaptureLine bounds the buffered incomplete SSE line.
const maxPartialCaptureLine = 1 << 20

// captureMode is how the capture reads one response body.
type captureMode int

const (
	modeUndecided captureMode = iota
	// modeStream is a text/event-stream body, inspected line by line.
	modeStream
	// modeBuffered is a whole body, parsed once when the response ends.
	modeBuffered
)

// Capture accumulates the assistant turn of one response as the proxy forwards
// it. A round constructs one, hands it every written byte, and asks for the
// messages at the end; nothing is re-read from disk.
//
// It is not safe for concurrent use. The response writer is single-goroutine for
// a given request, which is what makes that acceptable.
type Capture struct {
	protocol string
	mode     captureMode

	// partial holds an incomplete trailing SSE line between writes.
	partial []byte
	// body holds a buffered payload until Finish.
	body []byte
	// overflow records that body exceeded maxBufferedResponse.
	overflow bool

	// responsesOutput collects Responses output items in arrival order.
	responsesOutput []any
	// completedOutput is the authoritative list from response.completed.
	completedOutput []any
	// chat holds the accumulated chat-completions delta.
	chat chatAccumulator
	// anthropic holds blocks indexed by their content_block index.
	anthropic map[int]*anthropicBlock
	// anthropicOrder lists block indexes in start order.
	anthropicOrder []int

	// usage is the upstream-reported output token count, when present.
	usage int
}

// anthropicBlock is one Anthropic content block being accumulated.
type anthropicBlock struct {
	kind     string
	text     strings.Builder
	thinking strings.Builder
	name     string
	callID   string
	args     strings.Builder
}

// chatAccumulator is the chat-completions delta being accumulated.
type chatAccumulator struct {
	role      string
	text      strings.Builder
	reasoning strings.Builder
	calls     map[int]*chatToolCall
	order     []int
}

// chatToolCall is one streaming tool call.
type chatToolCall struct {
	name string
	id   string
	args strings.Builder
}

// newCapture starts a capture for one response body.
func newCapture(protocol string) *Capture {
	return &Capture{protocol: protocol, anthropic: map[int]*anthropicBlock{}}
}

// Write inspects the bytes about to be forwarded to the client.
func (c *Capture) Write(p []byte) {
	if c == nil || len(p) == 0 {
		return
	}
	c.resolveMode(p)
	if c.mode == modeBuffered {
		if c.overflow {
			return
		}
		if len(c.body)+len(p) > maxBufferedResponse {
			c.body = nil
			c.overflow = true
			return
		}
		c.body = append(c.body, p...)
		return
	}
	data := p
	if len(c.partial) > 0 {
		data = append(c.partial, p...)
	}
	for {
		index := bytes.IndexByte(data, '\n')
		if index < 0 {
			break
		}
		c.feedLine(data[:index])
		data = data[index+1:]
	}
	if len(data) > maxPartialCaptureLine {
		data = data[len(data)-maxPartialCaptureLine:]
	}
	c.partial = append(c.partial[:0], data...)
}

// resolveMode decides how the body is read: the payload's own framing decides,
// because the capture sees bytes rather than headers. A first write that is
// merely an SSE comment or a fragment still starts with an SSE field, so the
// check is on the payload, not on a line boundary.
func (c *Capture) resolveMode(first []byte) {
	if c.mode != modeUndecided {
		return
	}
	c.mode = modeBuffered
	if looksLikeSSE(first) {
		c.mode = modeStream
	}
}

// Finish returns the assistant messages this response produced. It is safe to
// call once; a second call returns nothing.
func (c *Capture) Finish() []Message {
	if c == nil {
		return nil
	}
	switch c.mode {
	case modeStream:
		if len(c.partial) > 0 {
			c.feedLine(c.partial)
			c.partial = nil
		}
	case modeBuffered:
		if len(c.body) > 0 && !c.overflow {
			c.feedBuffered(c.body)
			c.body = nil
		}
	}
	return c.messages()
}

// feedLine classifies one SSE line.
func (c *Capture) feedLine(line []byte) {
	line = bytes.TrimRight(line, "\r")
	if len(line) == 0 {
		return
	}
	payload := line
	switch {
	case bytes.HasPrefix(payload, []byte("data: ")):
		payload = payload[len("data: "):]
	case bytes.HasPrefix(payload, []byte("data:")):
		payload = payload[len("data:"):]
	}
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return
	}
	c.feedEvent(payload)
}

// feedBuffered parses a whole JSON body.
func (c *Capture) feedBuffered(body []byte) {
	switch c.protocol {
	case ProtocolAnthropic:
		var message struct {
			Content []any `json:"content"`
			Usage   *struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(body, &message); err != nil {
			return
		}
		if message.Usage != nil && message.Usage.OutputTokens > 0 {
			c.usage = message.Usage.OutputTokens
		}
		if len(message.Content) > 0 {
			c.anthropicFromContent(message.Content)
		}
	case ProtocolChat:
		var completion struct {
			Choices []struct {
				Message map[string]any `json:"message"`
			} `json:"choices"`
			Usage *struct {
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(body, &completion); err != nil {
			return
		}
		if completion.Usage != nil && completion.Usage.CompletionTokens > 0 {
			c.usage = completion.Usage.CompletionTokens
		}
		if len(completion.Choices) > 0 && completion.Choices[0].Message != nil {
			c.chatFromMessage(completion.Choices[0].Message)
		}
	default:
		var response struct {
			Output []any `json:"output"`
			Usage  *struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return
		}
		if response.Usage != nil && response.Usage.OutputTokens > 0 {
			c.usage = response.Usage.OutputTokens
		}
		if len(response.Output) > 0 {
			c.completedOutput = response.Output
		}
	}
}

// feedEvent routes one decoded stream event to its protocol accumulator.
func (c *Capture) feedEvent(payload []byte) {
	var event map[string]any
	if err := json.Unmarshal(payload, &event); err != nil {
		return
	}
	c.noteUsage(event)
	switch c.protocol {
	case ProtocolAnthropic:
		c.feedAnthropicEvent(event)
	case ProtocolChat:
		c.feedChatEvent(event)
	default:
		c.feedResponsesEvent(event)
	}
}

// noteUsage records a reported output token count from any of the three shapes.
func (c *Capture) noteUsage(event map[string]any) {
	if count := usageCounts(event); count > 0 {
		c.usage = count
	}
}

// usageCounts digs the output token count out of an event or a buffered body.
func usageCounts(event map[string]any) int {
	for _, key := range []string{"usage", "message", "response"} {
		nested, ok := event[key].(map[string]any)
		if !ok {
			continue
		}
		if key != "usage" {
			nested, ok = nested["usage"].(map[string]any)
			if !ok {
				continue
			}
		}
		if count := countOf(nested); count > 0 {
			return count
		}
	}
	return 0
}

// countOf prefers the Anthropic field name, then the OpenAI one.
func countOf(usage map[string]any) int {
	for _, key := range []string{"output_tokens", "completion_tokens"} {
		if value, ok := usage[key].(float64); ok && value > 0 {
			return int(value)
		}
	}
	return 0
}

// feedResponsesEvent accumulates Responses output items.
func (c *Capture) feedResponsesEvent(event map[string]any) {
	switch kind, _ := event["type"].(string); kind {
	case "response.output_item.done":
		if item, ok := event["item"].(map[string]any); ok {
			c.responsesOutput = append(c.responsesOutput, item)
		}
	case "response.completed":
		response, ok := event["response"].(map[string]any)
		if !ok {
			return
		}
		if output, ok := response["output"].([]any); ok && len(output) > 0 {
			c.completedOutput = output
		}
	}
}

// feedChatEvent accumulates a chat delta.
func (c *Capture) feedChatEvent(event map[string]any) {
	choices, ok := event["choices"].([]any)
	if !ok || len(choices) == 0 {
		return
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return
	}
	delta, ok := choice["delta"].(map[string]any)
	if !ok {
		if message, ok := choice["message"].(map[string]any); ok {
			c.chatFromMessage(message)
		}
		return
	}
	if role, ok := delta["role"].(string); ok && role != "" {
		c.chat.role = role
	}
	if text, ok := delta["content"].(string); ok {
		c.chat.text.WriteString(text)
	}
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if text, ok := delta[key].(string); ok {
			c.chat.reasoning.WriteString(text)
		}
	}
	calls, ok := delta["tool_calls"].([]any)
	if !ok {
		return
	}
	if c.chat.calls == nil {
		c.chat.calls = map[int]*chatToolCall{}
	}
	for _, entry := range calls {
		call, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		index := 0
		if value, ok := call["index"].(float64); ok {
			index = int(value)
		}
		slot, exists := c.chat.calls[index]
		if !exists {
			slot = &chatToolCall{}
			c.chat.calls[index] = slot
			c.chat.order = append(c.chat.order, index)
		}
		if id, ok := call["id"].(string); ok && id != "" {
			slot.id = id
		}
		function, _ := call["function"].(map[string]any)
		if name, ok := function["name"].(string); ok && name != "" {
			slot.name = name
		}
		if args, ok := function["arguments"].(string); ok {
			slot.args.WriteString(args)
		}
	}
}

// chatFromMessage folds a complete chat assistant message into the accumulator.
func (c *Capture) chatFromMessage(message map[string]any) {
	if role, ok := message["role"].(string); ok && role != "" {
		c.chat.role = role
	}
	if text, ok := message["content"].(string); ok {
		c.chat.text.WriteString(text)
	} else {
		c.chat.text.WriteString(joinText(contentParts(message["content"])))
	}
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if text, ok := message[key].(string); ok {
			c.chat.reasoning.WriteString(text)
		}
	}
	calls, ok := message["tool_calls"].([]any)
	if !ok {
		return
	}
	if c.chat.calls == nil {
		c.chat.calls = map[int]*chatToolCall{}
	}
	for position, entry := range calls {
		call, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		index := position
		if value, ok := call["index"].(float64); ok {
			index = int(value)
		}
		slot, exists := c.chat.calls[index]
		if !exists {
			slot = &chatToolCall{}
			c.chat.calls[index] = slot
			c.chat.order = append(c.chat.order, index)
		}
		if id, ok := call["id"].(string); ok && id != "" {
			slot.id = id
		}
		function, _ := call["function"].(map[string]any)
		if name, ok := function["name"].(string); ok && name != "" {
			slot.name = name
		}
		if args, ok := function["arguments"].(string); ok {
			slot.args.WriteString(args)
		}
	}
}

// feedAnthropicEvent accumulates content blocks by index.
func (c *Capture) feedAnthropicEvent(event map[string]any) {
	switch kind, _ := event["type"].(string); kind {
	case "content_block_start":
		index := indexOf(event)
		block, ok := event["content_block"].(map[string]any)
		if !ok {
			return
		}
		slot := &anthropicBlock{}
		slot.kind, _ = block["type"].(string)
		if text, ok := block["text"].(string); ok {
			slot.text.WriteString(text)
		}
		if thinking, ok := block["thinking"].(string); ok {
			slot.thinking.WriteString(thinking)
		}
		if name, ok := block["name"].(string); ok {
			slot.name = name
		}
		if id, ok := block["id"].(string); ok {
			slot.callID = id
		}
		if input, exists := block["input"]; exists {
			if encoded, err := json.Marshal(input); err == nil && string(encoded) != "{}" {
				slot.args.Write(encoded)
			}
		}
		if _, exists := c.anthropic[index]; !exists {
			c.anthropicOrder = append(c.anthropicOrder, index)
		}
		c.anthropic[index] = slot
	case "content_block_delta":
		slot, ok := c.anthropic[indexOf(event)]
		if !ok {
			return
		}
		delta, ok := event["delta"].(map[string]any)
		if !ok {
			return
		}
		switch deltaType, _ := delta["type"].(string); deltaType {
		case "text_delta":
			text, _ := delta["text"].(string)
			slot.text.WriteString(text)
		case "thinking_delta":
			thinking, _ := delta["thinking"].(string)
			slot.thinking.WriteString(thinking)
		case "input_json_delta":
			partial, _ := delta["partial_json"].(string)
			slot.args.WriteString(partial)
		}
	case "content_block_stop":
		// The block is already accumulated; stopping only confirms its end.
	}
}

// indexOf reads an event's content_block index.
func indexOf(event map[string]any) int {
	if value, ok := event["index"].(float64); ok {
		return int(value)
	}
	return 0
}

// anthropicFromContent folds a complete Anthropic content list into blocks.
func (c *Capture) anthropicFromContent(content []any) {
	for index, entry := range content {
		block, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		slot := &anthropicBlock{}
		slot.kind, _ = block["type"].(string)
		if text, ok := block["text"].(string); ok {
			slot.text.WriteString(text)
		}
		if thinking, ok := block["thinking"].(string); ok {
			slot.thinking.WriteString(thinking)
		}
		if name, ok := block["name"].(string); ok {
			slot.name = name
		}
		if id, ok := block["id"].(string); ok {
			slot.callID = id
		}
		if input, exists := block["input"]; exists {
			if encoded, err := json.Marshal(input); err == nil {
				slot.args.Write(encoded)
			}
		}
		c.anthropicOrder = append(c.anthropicOrder, index)
		c.anthropic[index] = slot
	}
}

// messages turns the accumulated response into canonical assistant messages.
//
// The granularity mirrors the request parser: the Responses protocol carries one
// message per output item, so a text item and a function_call item are two
// messages there, while chat and Anthropic pack a turn into a single message.
// Matching the parser is what lets the stored turn compare equal to the client's
// echo on the next request.
func (c *Capture) messages() []Message {
	switch c.protocol {
	case ProtocolAnthropic:
		return c.anthropicMessages()
	case ProtocolChat:
		return c.chatMessages()
	default:
		return c.responsesMessages()
	}
}

// responsesMessages builds one message per output item.
func (c *Capture) responsesMessages() []Message {
	output := c.completedOutput
	if len(output) == 0 {
		output = c.responsesOutput
	}
	if len(output) == 0 {
		return nil
	}
	messages := make([]Message, 0, len(output))
	for _, entry := range output {
		item, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := item["type"].(string)
		if kind == "" || kind == "message" {
			role, _ := item["role"].(string)
			parts := contentParts(item["content"])
			if len(parts) == 0 {
				continue
			}
			messages = append(messages, Message{Role: normalizeRole(role), Parts: parts, Wire: wireOf(item)})
			continue
		}
		parts := appendPart(nil, item)
		if len(parts) == 0 {
			continue
		}
		messages = append(messages, Message{Role: roleOfItem(item, parts), Parts: parts, Wire: wireOf(item)})
	}
	return messages
}

// chatMessages builds the single assistant message of a chat completion.
func (c *Capture) chatMessages() []Message {
	parts := make([]Part, 0, 3)
	if text := c.chat.reasoning.String(); text != "" {
		parts = append(parts, Part{Type: PartThinking, Text: text})
	}
	if text := c.chat.text.String(); text != "" {
		parts = append(parts, Part{Type: PartText, Text: text})
	}
	order := append([]int(nil), c.chat.order...)
	sort.Ints(order)
	for _, index := range order {
		call := c.chat.calls[index]
		parts = append(parts, Part{
			Type:   PartToolCall,
			Name:   call.name,
			CallID: call.id,
			Args:   normalizeArgs([]byte(call.args.String())),
		})
	}
	if len(parts) == 0 {
		return nil
	}
	return []Message{{Role: "assistant", Parts: parts}}
}

// anthropicMessages builds the single assistant message of a Messages response.
func (c *Capture) anthropicMessages() []Message {
	order := append([]int(nil), c.anthropicOrder...)
	sort.Ints(order)
	parts := make([]Part, 0, len(order))
	for _, index := range order {
		block := c.anthropic[index]
		switch block.kind {
		case "thinking", "redacted_thinking":
			if text := block.thinking.String(); text != "" {
				parts = append(parts, Part{Type: PartThinking, Text: text})
			}
		case "tool_use":
			parts = append(parts, Part{
				Type:   PartToolCall,
				Name:   block.name,
				CallID: block.callID,
				Args:   normalizeArgs([]byte(block.args.String())),
			})
		default:
			if text := block.text.String(); text != "" {
				parts = append(parts, Part{Type: PartText, Text: text})
			}
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return []Message{{Role: "assistant", Parts: parts}}
}

// looksLikeSSE reports whether a payload begins with an SSE field.
func looksLikeSSE(p []byte) bool {
	trimmed := bytes.TrimLeft(p, " \t\r\n")
	return bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:"))
}
