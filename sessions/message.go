// Package sessions dumps the conversation behind a proxied request to disk, one
// journal per user and session, so a gateway's traffic can be audited later.
//
// A model request re-sends the whole conversation every turn. Writing that to
// disk verbatim would store the same history once per turn, so the dumper keeps
// a per-session digest list of what it already wrote and appends only the tail
// the client added. The journal is therefore both the record and the thing the
// next request is diffed against.
package sessions

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// Part types name a canonical piece of a message. The three wire protocols
// spell these differently; every request and every response is reduced to this
// vocabulary so the same message compares equal on both sides.
const (
	// PartText is visible text: assistant output, user input, or a tool result
	// rendered as text.
	PartText = "text"
	// PartToolCall is an assistant tool invocation: a name plus JSON arguments.
	PartToolCall = "tool_call"
	// PartToolResult is the caller's answer to a tool call: an id plus output.
	PartToolResult = "tool_result"
	// PartThinking is a reasoning block. It is stored but excluded from digests.
	PartThinking = "thinking"
	// PartImage is an image reference: a URL, or a hash standing in for inline
	// bytes.
	PartImage = "image"
)

// Part is one canonical piece of a message.
type Part struct {
	Type string `json:"type"`
	// Text carries PartText/PartImage payloads and PartThinking content.
	Text string `json:"text,omitempty"`
	// Name is the tool name of a PartToolCall.
	Name string `json:"name,omitempty"`
	// CallID links a PartToolCall to its PartToolResult.
	CallID string `json:"callId,omitempty"`
	// Args holds a PartToolCall's arguments as compact JSON.
	Args json.RawMessage `json:"args,omitempty"`
	// Output is the text a PartToolResult returned.
	Output string `json:"output,omitempty"`
	// MimeType names an image part's media type, read from its data URL.
	MimeType string `json:"mimeType,omitempty"`
	// Encoding is "base64" or "urlencoded" for an inline data URL, and empty
	// for a remote reference.
	Encoding string `json:"encoding,omitempty"`
	// WireType is the block type the protocol actually used, kept so a rebuild
	// reproduces the client's shape: a Responses assistant turn carries
	// output_text, a user turn input_text, chat sends a bare string. It is
	// excluded from digests, because alignment must not depend on which spelling
	// a protocol chose.
	WireType string `json:"wireType,omitempty"`
}

// Message is one canonical conversation entry.
type Message struct {
	Role  string `json:"role"`
	Parts []Part `json:"parts"`
	// Wire is the item's residual: every field the canonical parts do not
	// already hold. Fields the proxy models -- a message's content text, a tool
	// call's name and arguments -- live in Parts, so repeating them here would
	// store the same bytes twice in one line. What remains is the provider's own
	// vocabulary: ids, statuses, annotations, and any field this proxy has never
	// heard of.
	//
	// It is excluded from digests: alignment uses the canonical parts, so a
	// response and the client's echo of it still compare equal even though their
	// residual fields differ.
	Wire json.RawMessage `json:"wire,omitempty"`
}

// contentKeys are the item fields the canonical parts already represent, per
// protocol. They are removed from the residual so nothing is stored twice.
var contentKeys = map[string]bool{
	"content": true, "role": true, "input": true, "arguments": true,
	"name": true, "output": true, "tool_calls": true, "tool_call_id": true,
	"image_url": true, "url": true, "source": true, "text": true,
	"thinking": true, "call_id": true, "id": true,
	"tool_use_id": true, "summary": true,
	// "type" stays: Parts carries the canonical type, but only the wire item
	// knows the protocol's own spelling ("input_text" vs "text"), which a
	// rebuild needs to send the request again.
}

// wireOf renders one protocol item's residual: the fields its canonical parts do
// not carry. A nil result means the parts described the item fully.
func wireOf(value any) json.RawMessage {
	item, ok := value.(map[string]any)
	if !ok {
		// A plain string input carries no fields beyond its text, which Parts
		// already holds.
		return nil
	}
	residual := make(map[string]any, len(item))
	for key, entry := range item {
		if contentKeys[key] {
			continue
		}
		residual[key] = entry
	}
	if len(residual) == 0 {
		return nil
	}
	encoded, err := json.Marshal(residual)
	if err != nil {
		return nil
	}
	return encoded
}

// digestKeyLength is how many bytes of the sha256 a digest keeps. Eight bytes
// is 64 bits: a session holds thousands of messages, so a collision is far less
// likely than a corrupted line, which the reader detects separately.
const digestKeyLength = 8

// digest is the message's alignment key, or "" when it has nothing to align on.
//
// Thinking parts are excluded on purpose. Anthropic-style clients strip
// reasoning when they echo an assistant turn back, so a digest that included it
// would never match and every turn would look like a rewritten history. The
// parts are still stored; they simply do not decide where the new tail starts.
func (m Message) digest() string {
	parts := make([]Part, 0, len(m.Parts))
	for _, part := range m.Parts {
		if part.Type == PartThinking || part.Type == "" {
			continue
		}
		// WireType is a rendering hint, not content: a Responses output_text and
		// an Anthropic text carry the same message, so it must not decide
		// alignment.
		part.WireType = ""
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return ""
	}
	// Only Role and Parts are hashed. Wire is excluded on purpose: it carries the
	// provider's own item, whose extra fields vary between a response and the
	// client's echo of it, and including it would break every alignment.
	encoded, err := json.Marshal(Message{Role: m.Role, Parts: parts})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:digestKeyLength])
}

// digestsOf returns the alignment key for each alignable message, together with
// the message index each key came from. Messages that carry only reasoning are
// skipped rather than digested, so a client that drops them when echoing still
// matches.
func digestsOf(messages []Message) ([]string, []int) {
	digests := make([]string, 0, len(messages))
	indexes := make([]int, 0, len(messages))
	for index, message := range messages {
		if digest := message.digest(); digest != "" {
			digests = append(digests, digest)
			indexes = append(indexes, index)
		}
	}
	return digests, indexes
}

// normalizeArgs compacts a tool-call argument blob so that the same call
// compares equal whether it arrived as a JSON string (OpenAI) or a JSON object
// (Anthropic). Numbers keep their literal form, so a large integer in a tool
// argument is not rounded through float64 on the way to disk.
func normalizeArgs(raw []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}

// argsOf accepts a tool-call argument value in either wire shape: a JSON string
// holding JSON, or an inline object.
func argsOf(value any) json.RawMessage {
	switch typed := value.(type) {
	case string:
		return normalizeArgs([]byte(typed))
	case json.RawMessage:
		return normalizeArgs(typed)
	case nil:
		return nil
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return nil
		}
		return normalizeArgs(encoded)
	}
}

// textOf renders a content value that may be a plain string or a list of typed
// parts, joining text parts with newlines.
func textOf(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		parts := partsOf(typed, "")
		texts := make([]string, 0, len(parts))
		for _, part := range parts {
			if part.Type == PartText && part.Text != "" {
				texts = append(texts, part.Text)
			}
		}
		return strings.Join(texts, "\n")
	default:
		if value == nil {
			return ""
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return ""
		}
		return string(encoded)
	}
}

// partsOf reduces a protocol-specific content list to canonical parts. The role
// is used only to name a tool result's counterpart, which Anthropic carries
// without an id on the part itself.
func partsOf(content []any, role string) []Part {
	parts := make([]Part, 0, len(content))
	for _, entry := range content {
		switch typed := entry.(type) {
		case string:
			parts = append(parts, Part{Type: PartText, Text: typed})
		case map[string]any:
			parts = appendPart(parts, typed)
		}
	}
	return parts
}

// appendPart classifies one typed content block across all three protocols. The
// same block shapes appear in requests and responses, so one classifier serves
// both, which is what lets a stored assistant turn match the client's echo.
func appendPart(parts []Part, block map[string]any) []Part {
	kind, _ := block["type"].(string)
	switch kind {
	case "text", "input_text", "output_text", "summary_text":
		text, _ := block["text"].(string)
		return append(parts, Part{Type: PartText, Text: text, WireType: kind})
	case "thinking", "reasoning_text", "redacted_thinking":
		text, _ := block["thinking"].(string)
		if text == "" {
			text, _ = block["text"].(string)
		}
		return append(parts, Part{Type: PartThinking, Text: text})
	case "tool_use", "function_call":
		name, _ := block["name"].(string)
		callID, _ := block["id"].(string)
		if callID == "" {
			callID, _ = block["call_id"].(string)
		}
		// Anthropic names the arguments "input" (an inline object); the
		// Responses API names them "arguments" (a JSON string). Reading only one
		// of them loses the call's payload in every journal from the other
		// protocol -- and, worse, loses it identically on both sides, so a
		// request/response digest comparison would still pass.
		args := block["input"]
		if args == nil {
			args = block["arguments"]
		}
		return append(parts, Part{Type: PartToolCall, Name: name, CallID: callID, Args: argsOf(args)})
	case "tool_result", "function_call_output":
		callID, _ := block["tool_use_id"].(string)
		if callID == "" {
			callID, _ = block["call_id"].(string)
		}
		output := block["output"]
		if output == nil {
			output = block["content"]
		}
		return append(parts, Part{Type: PartToolResult, CallID: callID, Output: textOf(output)})
	case "image", "image_url", "input_image":
		return append(parts, imagePart(block))
	case "reasoning":
		return append(parts, Part{Type: PartThinking, Text: reasoningSummary(block)})
	default:
		// An unknown block still belongs in the record; its text or nothing at
		// all is better than silently dropping the turn.
		text, _ := block["text"].(string)
		return append(parts, Part{Type: PartText, Text: text})
	}
}

// reasoningSummary flattens a Responses reasoning item's summary list.
func reasoningSummary(block map[string]any) string {
	summary, ok := block["summary"].([]any)
	if !ok {
		return ""
	}
	texts := make([]string, 0, len(summary))
	for _, entry := range summary {
		part, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if text, ok := part["text"].(string); ok {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

// imagePart stores an image exactly as the client sent it. An audit must be able
// to reproduce the bytes, so a data URL keeps its full payload rather than a
// digest, and a remote URL keeps its address: it is a reference, not a copy.
func imagePart(block map[string]any) Part {
	if source, ok := block["source"].(map[string]any); ok {
		if url, ok := source["url"].(string); ok && url != "" {
			return imagePartFromURL(url)
		}
		// Anthropic sends base64 data plus a separate media type.
		if data, ok := source["data"].(string); ok && data != "" {
			mediaType, _ := source["media_type"].(string)
			return Part{Type: PartImage, Text: dataURLOf(mediaType, data), MimeType: mediaType, Encoding: "base64"}
		}
	}
	for _, key := range []string{"image_url", "url"} {
		switch value := block[key].(type) {
		case map[string]any:
			if url, ok := value["url"].(string); ok && url != "" {
				return imagePartFromURL(url)
			}
		case string:
			if value != "" {
				return imagePartFromURL(value)
			}
		}
	}
	return Part{Type: PartImage}
}

// imagePartFromURL keeps a URL or a data URL whole, recording the media type and
// the encoding it found.
func imagePartFromURL(url string) Part {
	part := Part{Type: PartImage, Text: url}
	if mediaType, encoding, ok := parseDataURL(url); ok {
		part.MimeType = mediaType
		part.Encoding = encoding
	}
	return part
}

// dataURLOf rebuilds the data URL a provider split into a media type and bytes,
// so the journal holds the same form whichever protocol delivered it.
func dataURLOf(mediaType, data string) string {
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	return "data:" + mediaType + ";base64," + data
}

// parseDataURL reports a data URL's media type and encoding. A plain URL is not
// a data URL, which is how a caller tells a copy from a reference.
func parseDataURL(url string) (mediaType, encoding string, ok bool) {
	const prefix = "data:"
	if !strings.HasPrefix(url, prefix) {
		return "", "", false
	}
	comma := strings.IndexByte(url, ',')
	if comma < 0 {
		return "", "", false
	}
	header := url[len(prefix):comma]
	encoding = "base64"
	if strings.HasSuffix(header, ";base64") {
		header = strings.TrimSuffix(header, ";base64")
	} else if header != "" {
		encoding = "urlencoded"
	}
	mediaType = header
	if mediaType == "" {
		mediaType = "text/plain"
	}
	return mediaType, encoding, true
}
