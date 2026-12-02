package commandcode

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// QuotaRefusal is the upstream answer that says a credential has no credits
// left. Command Code encodes it as HTTP 400 with code BAD_REQUEST, so the
// message is the only reliable discriminator.
type QuotaRefusal struct {
	Status  int
	Code    string
	Message string
}

func (r QuotaRefusal) String() string {
	switch {
	case r.Code != "" && r.Status != 0:
		return fmt.Sprintf("upstream %d %s: %s", r.Status, r.Code, r.Message)
	case r.Status != 0:
		return fmt.Sprintf("upstream %d: %s", r.Status, r.Message)
	default:
		return r.Message
	}
}

// parseQuotaRefusal recognises Command Code's "this credential has no credits"
// answer. It is kept for the compatibility path; the routing decision itself
// lives in llm-proxy/quota.CommandCodePolicy.
func parseQuotaRefusal(status int, body []byte) (QuotaRefusal, bool) {
	if status != http.StatusBadRequest && status != http.StatusPaymentRequired {
		return QuotaRefusal{}, false
	}
	var parsed struct {
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)
	message := strings.TrimSpace(parsed.Error.Message)
	if message == "" {
		message = strings.TrimSpace(parsed.Message)
	}
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	code := strings.TrimSpace(parsed.Error.Code)
	refusal := QuotaRefusal{Status: status, Code: code, Message: message}
	switch strings.ToUpper(code) {
	case "INSUFFICIENT_CREDITS", "QUOTA_EXCEEDED", "USAGE_EXCEEDED":
		return refusal, true
	}
	lower := strings.ToLower(message)
	if strings.Contains(lower, "insufficient credit") || strings.Contains(lower, "quota exceeded") || strings.Contains(lower, "usage exceeded") {
		return refusal, true
	}
	return QuotaRefusal{}, false
}

// quotaBlockTTL bounds the park for tests and the compatibility wrapper.
const quotaBlockTTL = 15 * time.Minute
