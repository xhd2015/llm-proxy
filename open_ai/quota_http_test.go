package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	agentquota "github.com/xhd2015/agent-pro/agent/quota"
	"github.com/xhd2015/llm-proxy/quota"
)

type staticQuotaSource struct {
	mu        sync.Mutex
	snapshots map[string]agentquota.Snapshot
}

func (s *staticQuotaSource) ID() string { return "test" }
func (s *staticQuotaSource) Fetch(_ context.Context, account agentquota.AccountRef) (agentquota.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshots[account.Name], nil
}

func TestQuotaTransportFailsOverAndKeepsSession(t *testing.T) {
	var served []string
	// The session header each attempt carried. "KeepsSession" in this test's name
	// is precisely what went unasserted: the failover used to delete it on every
	// attempt after the first, and opencode's Go endpoint answers that with
	// `400 MissingSessionID` instead of serving the request.
	var sessions []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		served = append(served, token)
		sessions = append(sessions, r.Header.Get("x-opencode-session"))
		mu.Unlock()
		if token == "token-a" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"monthly usage limit reached"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(upstream.Close)

	source := &staticQuotaSource{snapshots: map[string]agentquota.Snapshot{
		"a": {Windows: []agentquota.Window{{Label: "monthly", Percent: 0}}},
		"b": {Windows: []agentquota.Window{{Label: "monthly", Percent: 0}}},
	}}
	pool, err := quota.NewPool([]quota.AccountConfig{
		{Name: "a", Key: "a", Value: "token-a"},
		{Name: "b", Key: "b", Value: "token-b"},
	}, quota.Options{
		Source:         source,
		Policy:         quota.NewOpenCodeGoPolicy(),
		DisableRefresh: true,
		Settings:       quota.Settings{LoadBalance: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	pool.Refresh(context.Background())
	runtime := &quotaRuntime{
		pool:          pool,
		sessionHeader: "x-opencode-session",
		tokenOf: func(account *quota.Account) (string, error) {
			return account.Value.(string), nil
		},
	}
	transport := quotaTransport(http.DefaultTransport, runtime)
	body := []byte(`{"model":"x","input":"hello"}`)
	request, err := http.NewRequest(http.MethodPost, upstream.URL+"/v1/responses", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	request.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(string(body))), nil
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-opencode-session", "session-1")
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	mu.Lock()
	got := strings.Join(served, ",")
	gotSessions := append([]string(nil), sessions...)
	mu.Unlock()
	if got != "token-a,token-b" {
		t.Fatalf("served = %s", got)
	}
	// Every attempt, including the failover one, presents the client's session.
	if len(gotSessions) != 2 {
		t.Fatalf("attempts = %d, want 2", len(gotSessions))
	}
	for index, session := range gotSessions {
		if session != "session-1" {
			t.Fatalf("attempt %d carried session header %q, want %q; a failover must not "+
				"strip the client's session", index, session, "session-1")
		}
	}
	if !pool.AccountParked("a") {
		t.Fatal("quota refusal did not park the first account")
	}
	if pool.Preferred("session-1") != "b" {
		t.Fatalf("session preferred = %q, want b", pool.Preferred("session-1"))
	}
}

func TestOpenCodeUsageBaseURL(t *testing.T) {
	cases := map[string]string{
		"https://opencode.ai/inference/go/openai/v1": "https://opencode.ai/inference/go",
		"https://opencode.ai/inference/go/openai":    "https://opencode.ai/inference/go",
		"https://opencode.ai/inference/go/v1":        "https://opencode.ai/inference/go",
		"https://opencode.ai/inference/go":           "https://opencode.ai/inference/go",
	}
	for input, want := range cases {
		if got := openCodeUsageBaseURL(input); got != want {
			t.Fatalf("openCodeUsageBaseURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestNextViewUsesWindowLabel(t *testing.T) {
	accounts := []quotaAccountView{{Name: "a", Windows: []windowV{
		{Label: "5h", Used: 1, Cap: 100},
		{Label: "weekly", Used: 22, Cap: 100},
		{Label: "monthly", Used: 61, Cap: 100},
	}}}
	next := nextViewForAccounts(accounts, "a", "monthly")
	if next == nil || next.Window != "monthly" || next.Percent != 61 {
		t.Fatalf("next = %+v", next)
	}
}
