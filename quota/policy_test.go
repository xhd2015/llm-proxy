package quota

import (
	"testing"

	agentquota "github.com/xhd2015/agent-pro/agent/quota"
)

func TestCommandCodePolicyOnlyParksLowBalance(t *testing.T) {
	policy := NewCommandCodePolicy()
	refusal := policy.ClassifyRefusal(400, []byte(`{"error":{"code":"BAD_REQUEST","message":"You have insufficient credits"}}`), agentquota.Snapshot{Balance: &agentquota.Balance{Remaining: 20}})
	if refusal.Kind != RefusalAllowance || refusal.Park {
		t.Fatalf("healthy balance = %+v, want allowance without park", refusal)
	}
	refusal = policy.ClassifyRefusal(400, []byte(`{"error":{"code":"BAD_REQUEST","message":"You have insufficient credits"}}`), agentquota.Snapshot{Balance: &agentquota.Balance{Remaining: 0.5}})
	if !refusal.Park {
		t.Fatal("low balance was not parked")
	}
	refusal = policy.ClassifyRefusal(400, []byte(`{"error":{"code":"BAD_REQUEST","message":"You have insufficient credits"}}`), agentquota.Snapshot{})
	if refusal.Park {
		t.Fatal("unknown balance must not park on a request-size refusal")
	}
}

func TestOpenCodePolicyAlwaysParksAllowance(t *testing.T) {
	policy := NewOpenCodeGoPolicy()
	refusal := policy.ClassifyRefusal(429, []byte(`{"error":{"message":"monthly usage limit reached"}}`), agentquota.Snapshot{})
	if refusal.Kind != RefusalAllowance || !refusal.Park {
		t.Fatalf("allowance = %+v", refusal)
	}
	auth := policy.ClassifyRefusal(403, []byte(`{"error":{"type":"EntitlementError","message":"OpenCode Go subscription required."}}`), agentquota.Snapshot{})
	if auth.Kind != RefusalAuth {
		t.Fatalf("entitlement = %+v", auth)
	}
	request := policy.ClassifyRefusal(400, []byte(`{"error":{"message":"bad model"}}`), agentquota.Snapshot{})
	if request.Kind != RefusalRequest {
		t.Fatalf("request = %+v", request)
	}
}

func TestPoliciesRankWindowsInOrder(t *testing.T) {
	command := NewCommandCodePolicy()
	left := Candidate{Snapshot: agentquota.Snapshot{Windows: []agentquota.Window{{Label: "weekly", Used: 10, Cap: 40}, {Label: "5h", Used: 0, Cap: 40}}}, Order: 0}
	right := Candidate{Snapshot: agentquota.Snapshot{Windows: []agentquota.Window{{Label: "weekly", Used: 30, Cap: 40}, {Label: "5h", Used: 0, Cap: 40}}}, Order: 1}
	if command.Compare(left, right) >= 0 {
		t.Fatal("commandcode should prefer the weekly-light account")
	}
	open := NewOpenCodeGoPolicy()
	openLeft := Candidate{Snapshot: agentquota.Snapshot{Windows: []agentquota.Window{{Label: "monthly", Percent: 20}, {Label: "weekly", Percent: 80}}}, Order: 0}
	openRight := Candidate{Snapshot: agentquota.Snapshot{Windows: []agentquota.Window{{Label: "monthly", Percent: 50}, {Label: "weekly", Percent: 0}}}, Order: 1}
	if open.Compare(openLeft, openRight) >= 0 {
		t.Fatal("opencode should prefer the monthly-light account")
	}
}
