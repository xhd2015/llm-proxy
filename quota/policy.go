package quota

import agentquota "github.com/xhd2015/agent-pro/agent/quota"

// This file is intentionally in llm-proxy, not agent-pro: choosing an account,
// parking it after a refusal and classifying an HTTP refusal are proxy routing
// decisions, not "how to read a quota" decisions.

// RefusalKind is the routing meaning of one upstream answer.
type RefusalKind string

const (
	// RefusalRequest is a request-level refusal: another account would answer
	// the same, so the request is passed through.
	RefusalRequest RefusalKind = "request"
	// RefusalAllowance means the account has no allowance left.
	RefusalAllowance RefusalKind = "allowance"
	// RefusalAuth means the credential itself was rejected.
	RefusalAuth RefusalKind = "auth"
	// RefusalRateLimit is a short-window rate limit.
	RefusalRateLimit RefusalKind = "rate_limit"
	// RefusalTransient is a 5xx or another retryable upstream failure.
	RefusalTransient RefusalKind = "transient"
)

// Refusal is a classified upstream answer. Park is the policy's decision that
// the account itself, not this request, is the problem. The pool only reads
// Park: true parks, false cools down.
type Refusal struct {
	Kind    RefusalKind
	Message string
	Detail  string
	Park    bool
}

// Candidate is the state a policy compares. InFlight and Order are supplied by
// the pool; the policy never reads account storage.
type Candidate struct {
	Name     string
	Snapshot agentquota.Snapshot
	InFlight int
	Order    int
}

// Policy is the provider-specific routing strategy. A pool is constructed with
// exactly one Policy; the pool never branches on the source id.
type Policy interface {
	// Compare orders two candidates. Negative means a is preferred.
	Compare(a, b Candidate) int
	// Exhausted reports whether the snapshot itself means the account cannot
	// serve, with the reason to show.
	Exhausted(snapshot agentquota.Snapshot) (bool, string)
	// ShouldUnpark reports whether a parked account may serve again.
	ShouldUnpark(parked, fresh agentquota.Snapshot) bool
	// ClassifyRefusal maps an upstream answer to a routing decision. It sees the
	// account's current snapshot so a low-credit rule stays in the policy.
	ClassifyRefusal(status int, body []byte, snapshot agentquota.Snapshot) Refusal
}

// compareLoad prefers the account with fewer in-flight requests.
func compareLoad(a, b Candidate) int {
	switch {
	case a.InFlight < b.InFlight:
		return -1
	case a.InFlight > b.InFlight:
		return 1
	default:
		return 0
	}
}

// compareOrder breaks a full tie by configuration order.
func compareOrder(a, b Candidate) int {
	switch {
	case a.Order < b.Order:
		return -1
	case a.Order > b.Order:
		return 1
	default:
		return 0
	}
}

// CompareRemaining prefers the account with more remaining on the named window.
func compareRemaining(a, b Candidate, label string) int {
	left, right := a.Snapshot.Remaining(label), b.Snapshot.Remaining(label)
	switch {
	case left > right:
		return -1
	case left < right:
		return 1
	default:
		return 0
	}
}
