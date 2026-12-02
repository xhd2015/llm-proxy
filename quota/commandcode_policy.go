package quota

import (
	"encoding/json"
	"net/http"
	"strings"

	agentquota "github.com/xhd2015/agent-pro/agent/quota"
)

// CommandCodePolicy is the routing strategy for Command Code accounts: weekly
// is the balance that decides long-term spread, 5h breaks ties, and a refusal
// only parks the account when its credit balance is low (or unknown).
type CommandCodePolicy struct {
	// LowBalance is the balance at or below which an "insufficient credits"
	// refusal parks the account. A healthy account refused for one oversized
	// request keeps serving smaller ones.
	LowBalance float64
}

// NewCommandCodePolicy returns the Command Code strategy.
func NewCommandCodePolicy() *CommandCodePolicy {
	return &CommandCodePolicy{LowBalance: 1.0}
}

// Compare implements Policy.
func (p *CommandCodePolicy) Compare(a, b Candidate) int {
	if result := compareLoad(a, b); result != 0 {
		return result
	}
	if result := compareRemaining(a, b, "weekly"); result != 0 {
		return result
	}
	if result := compareRemaining(a, b, "5h"); result != 0 {
		return result
	}
	return compareOrder(a, b)
}

// Exhausted implements Policy.
func (p *CommandCodePolicy) Exhausted(snapshot agentquota.Snapshot) (bool, string) {
	if snapshot.Exhausted {
		if snapshot.Reason != "" {
			return true, snapshot.Reason
		}
		return true, "limit reached"
	}
	if exceeded, label := snapshot.AnyExceeded(); exceeded {
		return true, label + " limit reached"
	}
	return false, ""
}

// ShouldUnpark implements Policy: only a balance that grew is evidence of a
// refill. A window moving is not enough for a zero-credit account.
func (p *CommandCodePolicy) ShouldUnpark(parked, fresh agentquota.Snapshot) bool {
	if parked.Balance == nil || fresh.Balance == nil {
		return false
	}
	return fresh.Balance.Remaining > parked.Balance.Remaining+0.01
}

// ClassifyRefusal implements Policy.
func (p *CommandCodePolicy) ClassifyRefusal(status int, body []byte, snapshot agentquota.Snapshot) Refusal {
	message, code := refusalMessage(body)
	switch {
	case status == http.StatusUnauthorized:
		return Refusal{Kind: RefusalAuth, Message: messageOr(message, "credential rejected")}
	case status == http.StatusBadRequest || status == http.StatusPaymentRequired:
		if isAllowanceRefusal(code, message) {
			low := snapshot.Balance != nil && snapshot.Balance.Remaining <= p.LowBalance
			return Refusal{Kind: RefusalAllowance, Message: "insufficient credits", Detail: messageOr(message, "insufficient credits"), Park: low}
		}
		return Refusal{Kind: RefusalRequest, Message: message}
	case status == http.StatusTooManyRequests:
		return Refusal{Kind: RefusalRateLimit, Message: messageOr(message, "rate limited")}
	case status == http.StatusForbidden || status >= 500:
		return Refusal{Kind: RefusalTransient, Message: messageOr(message, http.StatusText(status))}
	default:
		return Refusal{Kind: RefusalRequest, Message: message}
	}
}

func isAllowanceRefusal(code, message string) bool {
	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "INSUFFICIENT_CREDITS", "QUOTA_EXCEEDED", "USAGE_EXCEEDED":
		return true
	}
	return strings.Contains(strings.ToLower(message), "insufficient credit") ||
		strings.Contains(strings.ToLower(message), "quota exceeded") ||
		strings.Contains(strings.ToLower(message), "usage exceeded")
}

// refusalMessage extracts the common error.message/code shapes.
func refusalMessage(body []byte) (message, code string) {
	var parsed struct {
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return strings.TrimSpace(string(body)), ""
	}
	message = strings.TrimSpace(parsed.Error.Message)
	if message == "" {
		message = strings.TrimSpace(parsed.Message)
	}
	code = strings.TrimSpace(parsed.Error.Code)
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	return message, code
}

func messageOr(message, fallback string) string {
	if strings.TrimSpace(message) != "" {
		return message
	}
	return fallback
}
