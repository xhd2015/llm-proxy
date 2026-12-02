package quota

import (
	"context"
	"sync"
	"testing"
	"time"

	agentquota "github.com/xhd2015/agent-pro/agent/quota"
)

type fakeSource struct {
	mu        sync.Mutex
	snapshots map[string]agentquota.Snapshot
}

func (s *fakeSource) ID() string { return "fake" }

func (s *fakeSource) Fetch(_ context.Context, account agentquota.AccountRef) (agentquota.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshots[account.Name], nil
}

func (s *fakeSource) set(name string, snapshot agentquota.Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshots[name] = snapshot
}

func newTestPool(t *testing.T, source *fakeSource) *Pool {
	t.Helper()
	pool, err := NewPool([]AccountConfig{{Name: "a", Key: "a"}, {Name: "b", Key: "b"}}, Options{
		Source:         source,
		Policy:         NewOpenCodeGoPolicy(),
		DisableRefresh: true,
		Settings:       Settings{LoadBalance: true, SessionTTL: time.Minute, LiveWindow: time.Minute},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func monthly(percent int) agentquota.Snapshot {
	return agentquota.Snapshot{Windows: []agentquota.Window{{Label: "5h", Percent: 0}, {Label: "weekly", Percent: percent}, {Label: "monthly", Percent: percent}}}
}

func TestPoolSelectsLowestPressureAndParks(t *testing.T) {
	source := &fakeSource{snapshots: map[string]agentquota.Snapshot{"a": monthly(100), "b": monthly(50)}}
	pool := newTestPool(t, source)
	pool.Refresh(context.Background())
	if got, _ := pool.RouteName("", nil); got != "b" {
		t.Fatalf("selected %q, want b", got)
	}
	refusal := pool.ClassifyRefusal("a", 429, []byte(`{"error":{"message":"monthly usage limit reached"}}`))
	if refusal.Kind != RefusalAllowance || !refusal.Park {
		t.Fatalf("refusal = %+v", refusal)
	}
	if !pool.BlockRefusal("a", refusal) || !pool.AccountParked("a") {
		t.Fatal("allowance refusal did not park a")
	}
	if got, _ := pool.RouteName("", nil); got != "b" {
		t.Fatalf("selected %q after parking a, want b", got)
	}
	source.set("a", monthly(10))
	pool.Refresh(context.Background())
	if pool.AccountParked("a") {
		t.Fatal("a stayed parked after its allowance fell")
	}
	if got, _ := pool.RouteName("", nil); got != "a" {
		t.Fatalf("selected %q after unpark, want a", got)
	}
}

func TestPoolKeepsPermissionRefusalAsCooldown(t *testing.T) {
	source := &fakeSource{snapshots: map[string]agentquota.Snapshot{"a": monthly(20)}}
	pool := newTestPool(t, source)
	pool.Refresh(context.Background())
	refusal := pool.ClassifyRefusal("a", 400, []byte(`{"error":{"message":"bad model"}}`))
	if refusal.Kind != RefusalRequest {
		t.Fatalf("refusal = %+v", refusal)
	}
	if pool.BlockRefusal("a", refusal) {
		t.Fatal("request refusal parked the account")
	}
	if pool.AccountParked("a") {
		t.Fatal("request refusal parked the account")
	}
}

func TestPoolBindsSessions(t *testing.T) {
	source := &fakeSource{snapshots: map[string]agentquota.Snapshot{"a": monthly(20), "b": monthly(50)}}
	pool := newTestPool(t, source)
	pool.Refresh(context.Background())
	pool.Bind("session-1", "b")
	if got := pool.Preferred("session-1"); got != "b" {
		t.Fatalf("preferred = %q, want b", got)
	}
	stats := pool.Snapshot()
	for _, stat := range stats {
		if stat.Name == "b" && stat.Sessions != 1 {
			t.Fatalf("b sessions = %d, want 1", stat.Sessions)
		}
	}
}
