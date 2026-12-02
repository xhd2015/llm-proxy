package quota

import (
	"net/http"
	"strings"

	agentquota "github.com/xhd2015/agent-pro/agent/quota"
)

// OpenCodeGoPolicy is the routing strategy for OpenCode Go accounts: monthly is
// the long-term allowance that decides spread, weekly and 5h break ties, and an
// allowance refusal always parks the account.
type OpenCodeGoPolicy struct{}

// NewOpenCodeGoPolicy returns the OpenCode Go strategy.
func NewOpenCodeGoPolicy() *OpenCodeGoPolicy { return &OpenCodeGoPolicy{} }

// Compare implements Policy.
func (p *OpenCodeGoPolicy) Compare(a, b Candidate) int {
	if result := compareLoad(a, b); result != 0 {
		return result
	}
	if result := compareRemaining(a, b, "monthly"); result != 0 {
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
func (p *OpenCodeGoPolicy) Exhausted(snapshot agentquota.Snapshot) (bool, string) {
	if snapshot.Exhausted {
		if snapshot.Reason != "" {
			return true, snapshot.Reason
		}
		return true, "allowance reached"
	}
	if exceeded, label := snapshot.AnyExceeded(); exceeded {
		return true, label + " allowance reached"
	}
	return false, ""
}

// ShouldUnpark implements Policy: any window that was at its cap must have
// fallen below it.
func (p *OpenCodeGoPolicy) ShouldUnpark(parked, fresh agentquota.Snapshot) bool {
	exhaustedBefore, _ := p.Exhausted(parked)
	if !exhaustedBefore {
		// A refusal without a capped window is not evidence that a poll can
		// release the account; wait for the park TTL instead.
		return false
	}
	exhaustedNow, _ := p.Exhausted(fresh)
	return !exhaustedNow
}

// ClassifyRefusal implements Policy.
func (p *OpenCodeGoPolicy) ClassifyRefusal(status int, body []byte, _ agentquota.Snapshot) Refusal {
	message, code := refusalMessage(body)
	lower := strings.ToLower(message + " " + code)
	switch {
	case status == http.StatusUnauthorized:
		return Refusal{Kind: RefusalAuth, Message: messageOr(message, "credential rejected")}
	case status == http.StatusForbidden:
		if strings.Contains(lower, "entitlement") || strings.Contains(lower, "subscription") ||
			strings.Contains(lower, "api key") || strings.Contains(lower, "unauthorized") {
			return Refusal{Kind: RefusalAuth, Message: messageOr(message, "subscription required")}
		}
		return Refusal{Kind: RefusalTransient, Message: messageOr(message, "forbidden")}
	case status == http.StatusPaymentRequired:
		return Refusal{Kind: RefusalAllowance, Message: "allowance reached", Detail: messageOr(message, "allowance reached"), Park: true}
	case status == http.StatusTooManyRequests:
		if strings.Contains(lower, "quota") || strings.Contains(lower, "usage") ||
			strings.Contains(lower, "allowance") || strings.Contains(lower, "limit") ||
			strings.Contains(lower, "subscription") || strings.Contains(lower, "credit") {
			return Refusal{Kind: RefusalAllowance, Message: "allowance reached", Detail: messageOr(message, "allowance reached"), Park: true}
		}
		return Refusal{Kind: RefusalRateLimit, Message: messageOr(message, "rate limited")}
	case status >= 500:
		return Refusal{Kind: RefusalTransient, Message: messageOr(message, http.StatusText(status))}
	default:
		return Refusal{Kind: RefusalRequest, Message: message}
	}
}
