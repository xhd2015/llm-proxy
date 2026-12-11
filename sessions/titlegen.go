package sessions

import (
	"encoding/json"
	"strings"
)

// TitleGenScope names the child session a recognised title request is filed
// under. It is a directory name, so it is a constant rather than configuration:
// a fixed name keeps the layout predictable for a reader, and a second kind of
// side request can be discussed when it exists.
const TitleGenScope = "title-gen"

// TitleGenRole is the role a recognised title request's session.json records.
const TitleGenRole = "title-generation"

// TitleGenRule recognises a client's session-title request from the request
// itself.
//
// A client sends its title request through the same endpoint as a turn and marks
// it with nothing, so the only evidence is the shape of the request: the prompt
// wording (signal B), and the tools and budget it asks for (signal A).
//
// The conditions combine with AND. Each one alone misfires on real traffic: a
// short turn also omits tools, a conversation can also contain the word "title",
// and a small budget can also be a deliberate client choice. Requiring all of
// them is what keeps an ordinary turn from being filed as something it is not.
type TitleGenRule struct {
	// Prompt matches the request's wording; nil skips that condition.
	Prompt *PromptMatch
	// Tools states whether a matching request carries tools; nil skips it.
	Tools *ToolsMatch
	// Budget bounds the requested output budget; nil skips it.
	Budget *BudgetMatch
	// Reasoning states whether a matching request asks for reasoning; nil means
	// the condition is not used, which is the default because clients enable
	// reasoning for ordinary turns too.
	Reasoning *ReasoningMatch
	// Tag is the request kind recorded on a matched round.
	Tag string
	// SplitSession files a matched request under TitleGenScope.
	SplitSession bool
}

// PromptMatch is a substring search over a request's prompt.
type PromptMatch struct {
	// All requires every pattern to match; otherwise one is enough.
	All bool
	// Patterns are the substrings to look for. An empty list makes the condition
	// match nothing, so a rule built from it can never fire.
	Patterns []string
	// System searches the system prompt; Messages searches conversation text.
	// Both default to true at the configuration boundary.
	System   bool
	Messages bool
	// CaseSensitive makes the search case-sensitive.
	CaseSensitive bool
}

// ToolsMatch states the tools a matching request must carry.
type ToolsMatch struct {
	// Present requires tools; otherwise it requires their absence.
	Present bool
	// MaxCount bounds how many tools an absence rule tolerates. Ignored when
	// Present is set.
	MaxCount int
	// Names are tools a presence rule requires by name.
	Names []string
}

// BudgetMatch bounds the output budget a matching request asks for.
type BudgetMatch struct {
	// MaxTokens is the largest accepted max_tokens/max_output_tokens. Zero
	// disables the check.
	MaxTokens int
}

// ReasoningMatch states whether a matching request asks for reasoning.
type ReasoningMatch struct {
	// Expect is "present" or "absent"; "any" is represented by a nil rule.
	Expect string
}

// scopeOf returns the child-session scope a request belongs to, or "" for the
// conversation itself.
func scopeOf(rule *TitleGenRule, shape requestShape) string {
	if rule == nil || !rule.matches(shape) {
		return ""
	}
	if !rule.SplitSession {
		return ""
	}
	return TitleGenScope
}

// matches reports whether a request looks like a title request. Every configured
// condition must hold.
func (r *TitleGenRule) matches(shape requestShape) bool {
	if r == nil {
		return false
	}
	facts := shapeFactsOf(shape)
	if r.Prompt != nil && !r.Prompt.matches(shape, facts) {
		return false
	}
	if r.Tools != nil && !r.Tools.matches(facts) {
		return false
	}
	if r.Budget != nil && !r.Budget.matches(facts) {
		return false
	}
	if r.Reasoning != nil && !r.Reasoning.matches(facts) {
		return false
	}
	return true
}

// ruleFacts are the request details a rule inspects, read from the envelope once
// per round instead of per condition.
type ruleFacts struct {
	toolCount    int
	toolNames    []string
	maxTokens    int
	hasMaxTokens bool
	hasReasoning bool
}

// shapeFactsOf reads the call-defining details out of a request's envelope.
func shapeFactsOf(shape requestShape) ruleFacts {
	facts := ruleFacts{}
	if len(shape.envelope) == 0 {
		return facts
	}
	var envelope map[string]any
	if err := json.Unmarshal(shape.envelope, &envelope); err != nil {
		return facts
	}
	if tools, ok := envelope["tools"].([]any); ok {
		facts.toolCount = len(tools)
		for _, entry := range tools {
			tool, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if name, ok := tool["name"].(string); ok && name != "" {
				facts.toolNames = append(facts.toolNames, name)
				continue
			}
			// chat-completions nests the name under function.
			if function, ok := tool["function"].(map[string]any); ok {
				if name, ok := function["name"].(string); ok && name != "" {
					facts.toolNames = append(facts.toolNames, name)
				}
			}
		}
	}
	// Two spellings: Responses asks for max_output_tokens, chat and Anthropic for
	// max_tokens.
	for _, key := range []string{"max_output_tokens", "max_tokens"} {
		if value, ok := numberField(envelope, key); ok {
			facts.maxTokens = value
			facts.hasMaxTokens = true
			break
		}
	}
	for _, key := range []string{"reasoning", "thinking"} {
		if value, exists := envelope[key]; exists && value != nil {
			facts.hasReasoning = true
			break
		}
	}
	return facts
}

// numberField reads a JSON number, which decodes to float64.
func numberField(envelope map[string]any, key string) (int, bool) {
	switch value := envelope[key].(type) {
	case float64:
		return int(value), true
	case int:
		return value, true
	}
	return 0, false
}

// matches reports whether the request's prompt carries the configured wording.
func (p *PromptMatch) matches(shape requestShape, facts ruleFacts) bool {
	if len(p.Patterns) == 0 {
		return false
	}
	var subjects []string
	if p.System {
		subjects = append(subjects, shape.instructions)
	}
	if p.Messages {
		var builder strings.Builder
		for _, message := range shape.messages {
			for _, part := range message.Parts {
				if part.Text != "" {
					builder.WriteString(part.Text)
					builder.WriteString("\n")
				}
			}
		}
		subjects = append(subjects, builder.String())
	}
	haystack := strings.Join(subjects, "\n")
	if haystack == "" {
		return false
	}
	if !p.CaseSensitive {
		haystack = strings.ToLower(haystack)
	}
	matched := 0
	for _, pattern := range p.Patterns {
		needle := pattern
		if !p.CaseSensitive {
			needle = strings.ToLower(needle)
		}
		hit := needle != "" && strings.Contains(haystack, needle)
		if hit {
			matched++
			if !p.All {
				return true
			}
		}
	}
	return p.All && matched == len(p.Patterns)
}

// matches reports whether the request carries the tools the rule requires.
func (t *ToolsMatch) matches(facts ruleFacts) bool {
	if !t.Present {
		return facts.toolCount <= t.MaxCount
	}
	if facts.toolCount == 0 {
		return false
	}
	for _, want := range t.Names {
		found := false
		for _, name := range facts.toolNames {
			if name == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// matches reports whether the request's output budget is within the bound.
func (b *BudgetMatch) matches(facts ruleFacts) bool {
	if b.MaxTokens <= 0 {
		return true
	}
	// A request that states no budget cannot be bounded; treat it as not matching
	// rather than assuming a default, because the assumption would be invented.
	if !facts.hasMaxTokens {
		return false
	}
	return facts.maxTokens <= b.MaxTokens
}

// matches reports whether the request asks for reasoning as required.
func (r *ReasoningMatch) matches(facts ruleFacts) bool {
	switch r.Expect {
	case "present":
		return facts.hasReasoning
	case "absent":
		return !facts.hasReasoning
	}
	return true
}
