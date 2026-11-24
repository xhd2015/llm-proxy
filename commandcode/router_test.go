package commandcode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// accountUpstream answers /alpha/generate per credential, so a test can tell
// which account served a request by the bearer token it saw.
type accountUpstream struct {
	mu            sync.Mutex
	keys          []string
	statusFor     func(key string) (int, string)
	disconnectFor func(key string) bool
}

func (u *accountUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/alpha/generate" {
		http.NotFound(w, r)
		return
	}
	_, _ = io.ReadAll(r.Body)
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	u.mu.Lock()
	u.keys = append(u.keys, key)
	u.mu.Unlock()
	if u.disconnectFor != nil && u.disconnectFor(key) {
		// Drop the connection without answering, to exercise the transport-error
		// path rather than an upstream status.
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	status, response := http.StatusOK, okStream
	if u.statusFor != nil {
		status, response = u.statusFor(key)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, response)
}

func (u *accountUpstream) served() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.keys...)
}

const okStream = `{"type":"text-delta","text":"hi"}
{"type":"finish","finishReason":"stop","totalUsage":{"inputTokens":1,"outputTokens":1}}
`

// messageBody renders an Anthropic request with the given user turns.
func messageBody(turns ...string) string {
	messages := make([]map[string]any, 0, len(turns)*2)
	for i, turn := range turns {
		if i > 0 {
			messages = append(messages, map[string]any{"role": "assistant", "content": fmt.Sprintf("reply %d", i)})
		}
		messages = append(messages, map[string]any{"role": "user", "content": turn})
	}
	payload, _ := json.Marshal(map[string]any{
		"model":      "m",
		"max_tokens": 16,
		"stream":     false,
		"messages":   messages,
	})
	return string(payload)
}

type routedFixture struct {
	handler  *handler
	server   *httptest.Server
	pool     *AccountPool
	upstream *accountUpstream
	fetcher  *fakeFetcher
	homes    map[string]string
}

// insufficientCreditsBody is Command Code's refusal for a credential with no
// credits left: HTTP 400 with code BAD_REQUEST, so only the message distinguishes
// it from a request-level error.
const insufficientCreditsBody = `{"success":false,"error":{"code":"BAD_REQUEST","status":400,"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","docs":"https://commandcode.ai/docs/reference/errors/bad_request"}}`

func TestParseQuotaRefusal(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"observed refusal", http.StatusBadRequest, insufficientCreditsBody, true},
		{"request level", http.StatusBadRequest, `{"success":false,"error":{"code":"BAD_REQUEST","status":400,"message":"max_tokens must be positive"}}`, false},
		{"quota code", http.StatusBadRequest, `{"error":{"code":"QUOTA_EXCEEDED","message":"daily quota"}}`, true},
		{"message only", http.StatusPaymentRequired, `{"error":{"message":"You have insufficient credits"}}`, true},
		{"rate limited", http.StatusTooManyRequests, `{"error":{"code":"RATE_LIMITED","message":"insufficient credits"}}`, false},
		{"not json", http.StatusBadRequest, "Bad Request", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refusal, ok := parseQuotaRefusal(tc.status, []byte(tc.body))
			if ok != tc.want {
				t.Fatalf("parsed = %v, want %v", ok, tc.want)
			}
			if ok && refusal.Message == "" {
				t.Fatal("refusal lost its message")
			}
		})
	}
}

type fixtureOptions struct {
	names         []string
	snapshots     map[string]*CreditSnapshot
	statusFor     func(key string) (int, string)
	disconnectFor func(key string) bool
	settings      PoolSettings
	now           func() time.Time
	waitForSlot   time.Duration
}

func newRoutedFixture(t *testing.T, snapshots map[string]*CreditSnapshot, statusFor func(key string) (int, string)) *routedFixture {
	t.Helper()
	return newRoutedFixtureWith(t, fixtureOptions{snapshots: snapshots, statusFor: statusFor})
}

func newRoutedFixtureWith(t *testing.T, opts fixtureOptions) *routedFixture {
	t.Helper()
	names := opts.names
	if len(names) == 0 {
		names = []string{"a", "b"}
	}
	upstream := &accountUpstream{statusFor: opts.statusFor, disconnectFor: opts.disconnectFor}
	upstreamServer := httptest.NewServer(upstream)
	t.Cleanup(upstreamServer.Close)

	homes := map[string]string{}
	byHome := map[string]*CreditSnapshot{}
	accounts := make([]AccountConfig, 0, len(names))
	for _, name := range names {
		home := writeAuth(t, fmt.Sprintf(`{"apiKey":"user_%s","userName":"%s"}`, name, name))
		homes[name] = home
		accounts = append(accounts, AccountConfig{Name: name, Home: home})
		snapshot := opts.snapshots[name]
		if snapshot == nil {
			snapshot = &CreditSnapshot{}
		}
		byHome[home] = snapshot
	}
	fetcher := &fakeFetcher{snapshots: byHome}
	pool, err := NewAccountPool(accounts, PoolOptions{
		BaseURL:        upstreamServer.URL,
		DisableRefresh: true,
		Fetch:          fetcher.Fetch,
		Version:        "1.53.0",
		Settings:       opts.settings,
		Now:            opts.now,
		WaitForSlot:    opts.waitForSlot,
	})
	if err != nil {
		t.Fatalf("NewAccountPool: %v", err)
	}
	t.Cleanup(pool.Close)

	h := &handler{pool: pool, registry: pool.Registry(), opts: Options{Version: "1.53.0"}, endpoint: "http://test/v1"}
	server := httptest.NewServer(h.routes())
	t.Cleanup(server.Close)
	pool.Refresh(context.Background())

	return &routedFixture{handler: h, server: server, pool: pool, upstream: upstream, fetcher: fetcher, homes: homes}
}

// stats maps the pool's public view by account name.
func (f *routedFixture) stats() map[string]AccountStat {
	byName := map[string]AccountStat{}
	for _, stat := range f.pool.Snapshot() {
		byName[stat.Name] = stat
	}
	return byName
}

func TestRouteStickyAndLeastRemaining(t *testing.T) {
	fixture := newRoutedFixture(t, map[string]*CreditSnapshot{
		"a": {Weekly: WindowUsage{Used: 0, Cap: 35}},
		"b": {Weekly: WindowUsage{Used: 30, Cap: 35}},
	}, nil)

	postMessages(t, fixture.server.URL, messageBody("hello"))
	// Same conversation, next turn: must stay on a even though b now looks
	// emptier, because the binding beats the selection heuristic.
	fixture.fetcher.setSnapshot(fixture.homes["a"], &CreditSnapshot{Weekly: WindowUsage{Used: 30, Cap: 35}})
	fixture.fetcher.setSnapshot(fixture.homes["b"], &CreditSnapshot{Weekly: WindowUsage{Used: 0, Cap: 35}})
	fixture.pool.Refresh(context.Background())

	postMessages(t, fixture.server.URL, messageBody("hello", "next"))
	// A different conversation has no binding, so it takes the emptier account.
	postMessages(t, fixture.server.URL, messageBody("different"))

	got := fixture.upstream.served()
	want := []string{"user_a", "user_a", "user_b"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("served = %v, want %v", got, want)
	}
}

func TestRouteFailsOverOn429(t *testing.T) {
	fixture := newRoutedFixture(t, map[string]*CreditSnapshot{
		"a": {Weekly: WindowUsage{Used: 0, Cap: 35}},
		"b": {Weekly: WindowUsage{Used: 30, Cap: 35}},
	}, func(key string) (int, string) {
		if key == "user_a" {
			return http.StatusTooManyRequests, `{"error":{"code":"RATE_LIMITED","message":"weekly limit"}}`
		}
		return http.StatusOK, okStream
	})

	resp, _ := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after failover", resp.StatusCode)
	}
	if got := fixture.upstream.served(); strings.Join(got, ",") != "user_a,user_b" {
		t.Fatalf("served = %v, want a then b", got)
	}

	// The session moved: its next turn goes straight to b.
	postMessages(t, fixture.server.URL, messageBody("hello", "next"))
	served := fixture.upstream.served()
	if served[len(served)-1] != "user_b" {
		t.Fatalf("after failover the session moved back: %v", served)
	}

	// a is in cooldown, and the stats view says why.
	for _, stat := range fixture.pool.Snapshot() {
		if stat.Name == "a" && stat.Available {
			t.Fatalf("account a stayed available after a 429: %+v", stat)
		}
	}
}

func TestRouteNoCapacity(t *testing.T) {
	fixture := newRoutedFixture(t, map[string]*CreditSnapshot{
		"a": {Exceeded: true, Reason: "weekly limit reached"},
		"b": {Exceeded: true, Reason: "weekly limit reached"},
	}, nil)

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	if !strings.Contains(body, "no commandcode account has capacity") {
		t.Fatalf("body = %q", body)
	}
	if served := fixture.upstream.served(); len(served) != 0 {
		t.Fatalf("upstream was called with no capacity: %v", served)
	}
}

func TestRouteSingleAccountReportsUpstreamError(t *testing.T) {
	upstream := &accountUpstream{statusFor: func(string) (int, string) {
		return http.StatusTooManyRequests, `{"error":{"code":"RATE_LIMITED","message":"weekly limit"}}`
	}}
	upstreamServer := httptest.NewServer(upstream)
	t.Cleanup(upstreamServer.Close)

	pool, err := NewAccountPool(
		[]AccountConfig{{Name: "only", Home: writeAuth(t, `{"apiKey":"user_only","userName":"only"}`)}},
		PoolOptions{BaseURL: upstreamServer.URL, DisableRefresh: true, Fetch: (&fakeFetcher{}).Fetch, Version: "1.53.0"},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h := &handler{pool: pool, registry: pool.Registry(), opts: Options{Version: "1.53.0"}, endpoint: "http://test/v1"}
	server := httptest.NewServer(h.routes())
	t.Cleanup(server.Close)

	resp, _ := postMessages(t, server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want the upstream 429", resp.StatusCode)
	}
	if served := upstream.served(); len(served) != 1 {
		t.Fatalf("single account retried: %v", served)
	}
}

func TestAccountsEndpointReportsPool(t *testing.T) {
	fixture := newRoutedFixture(t, map[string]*CreditSnapshot{
		"a": {Weekly: WindowUsage{Used: 13, Cap: 35}, FiveHour: WindowUsage{Used: 1, Cap: 14}},
		"b": {Exceeded: true, Reason: "weekly limit reached"},
	}, nil)
	postMessages(t, fixture.server.URL, messageBody("hello"))

	resp, err := http.Get(fixture.server.URL + "/v1/accounts")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(payload), "user_") {
		t.Fatalf("accounts payload leaked a key: %s", payload)
	}
	var decoded accountsResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("decode: %v (%s)", err, payload)
	}
	if len(decoded.Accounts) != 2 {
		t.Fatalf("accounts = %d, want 2", len(decoded.Accounts))
	}
	if decoded.LiveSessionForSeconds != 600 {
		t.Fatalf("liveSessionForSeconds = %d", decoded.LiveSessionForSeconds)
	}
	byName := map[string]accountStatus{}
	for _, account := range decoded.Accounts {
		byName[account.Name] = account
	}
	if byName["a"].Weekly.Used != 13 || byName["a"].Weekly.Cap != 35 {
		t.Fatalf("account a quota = %+v", byName["a"].Weekly)
	}
	if byName["a"].Sessions != 1 {
		t.Fatalf("account a sessions = %d, want 1", byName["a"].Sessions)
	}
	if byName["b"].Available {
		t.Fatal("exhausted account reported available")
	}
}

func TestAccountsEndpointRefusesRemoteCaller(t *testing.T) {
	fixture := newRoutedFixture(t, nil, nil)
	request := httptest.NewRequest(http.MethodGet, "/v1/accounts", nil)
	request.RemoteAddr = "10.1.2.3:5555"
	recorder := httptest.NewRecorder()
	fixture.handler.routes().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("remote caller got %d, want 404", recorder.Code)
	}
}

// quotaFor refuses one credential with Command Code's insufficient-credits
// answer and serves everything else the happy path.
func quotaFor(refused string) func(key string) (int, string) {
	return func(key string) (int, string) {
		if key == refused {
			return http.StatusBadRequest, insufficientCreditsBody
		}
		return http.StatusOK, okStream
	}
}

func TestRouteQuotaRefusalFailsOverToNextAccount(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 0.069, CreditsKnown: true},
			"b": {Credits: 20, CreditsKnown: true},
		},
		statusFor: quotaFor("user_a"),
	})

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if got := strings.Join(fixture.upstream.served(), ","); got != "user_a,user_b" {
		t.Fatalf("served = %s, want a then b", got)
	}
	if !fixture.pool.quotaBlocked("a") {
		t.Fatal("the exhausted account was not parked")
	}
	stat := fixture.stats()["a"]
	if stat.Available || stat.Reason != "insufficient credits" {
		t.Fatalf("stat = %+v", stat)
	}
	if stat.Credits == nil || *stat.Credits != 0.069 {
		t.Fatalf("credits = %v", stat.Credits)
	}
	if !strings.Contains(stat.LastError, "insufficient credits") {
		t.Fatalf("lastError = %q", stat.LastError)
	}

	// The conversation follows the account that answered it.
	postMessages(t, fixture.server.URL, messageBody("hello", "next"))
	served := fixture.upstream.served()
	if served[len(served)-1] != "user_b" {
		t.Fatalf("session moved back after failover: %v", served)
	}
}

func TestRouteQuotaRefusalTriggersQuotaRefresh(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 0.069, CreditsKnown: true},
			"b": {Credits: 20, CreditsKnown: true},
		},
		statusFor: quotaFor("user_a"),
	})
	home := fixture.homes["a"]
	before := fixture.fetcher.callsForHome(home)
	// The refusal-triggered poll answers with the same low balance: it must not
	// release the park, but it must land in the stats view.
	fixture.fetcher.setSnapshot(home, &CreditSnapshot{
		Credits:      0.069,
		CreditsKnown: true,
		Weekly:       WindowUsage{Used: 34.9, Cap: 35},
	})

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	waitFor(t, "refusal-triggered refresh", func() bool {
		return fixture.fetcher.callsForHome(home) > before
	})
	if !fixture.pool.quotaBlocked("a") {
		t.Fatal("an unchanged balance released the park")
	}
	stat := fixture.stats()["a"]
	if stat.Weekly.Used != 34.9 {
		t.Fatalf("refreshed snapshot was not applied: %+v", stat.Weekly)
	}
	if !strings.Contains(stat.LastError, "insufficient credits") {
		t.Fatalf("lastError = %q", stat.LastError)
	}
}

func TestRouteAllAccountsParkedReportsStableQuotaError(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 0.069, CreditsKnown: true},
			"b": {Credits: 0, CreditsKnown: true},
		},
		statusFor: func(string) (int, string) {
			return http.StatusBadRequest, insufficientCreditsBody
		},
		waitForSlot: 3 * time.Second,
	})

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	if !strings.Contains(body, "every commandcode account is out of credits") {
		t.Fatalf("body = %q", body)
	}
	served := len(fixture.upstream.served())
	if served != 2 {
		t.Fatalf("upstream calls = %d, want one per account", served)
	}

	// Every later request lands on the same answer without touching upstream.
	resp, again := postMessages(t, fixture.server.URL, messageBody("another"))
	if resp.StatusCode != http.StatusTooManyRequests || again != body {
		t.Fatalf("second answer = %d %q, want the same 429", resp.StatusCode, again)
	}
	if got := len(fixture.upstream.served()); got != served {
		t.Fatalf("upstream calls = %d, want no new call while parked", got)
	}
	if !fixture.pool.OutOfQuota() {
		t.Fatal("pool did not report itself out of quota")
	}
}

func TestRouteHealthyBalanceReplaysUpstreamRefusal(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 20, CreditsKnown: true},
			"b": {Credits: 20, CreditsKnown: true},
		},
		statusFor: func(string) (int, string) {
			return http.StatusBadRequest, insufficientCreditsBody
		},
	})

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want the upstream 400", resp.StatusCode)
	}
	if !strings.Contains(body, "insufficient credits") {
		t.Fatalf("body = %q", body)
	}
	if got := strings.Join(fixture.upstream.served(), ","); got != "user_a,user_b" {
		t.Fatalf("served = %s, want both accounts tried", got)
	}
	if fixture.pool.OutOfQuota() {
		t.Fatal("healthy balances must not read as an empty pool")
	}
	if fixture.pool.quotaBlocked("a") || fixture.pool.quotaBlocked("b") {
		t.Fatal("healthy balances must only cool down")
	}
}

func TestRouteRequestLevelErrorIsNotFailover(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 20, CreditsKnown: true},
			"b": {Credits: 20, CreditsKnown: true},
		},
		statusFor: func(key string) (int, string) {
			if key == "user_a" {
				return http.StatusBadRequest, `{"success":false,"error":{"code":"BAD_REQUEST","status":400,"message":"max_tokens must be positive","docs":"https://commandcode.ai/docs/reference/errors/bad_request"}}`
			}
			return http.StatusOK, okStream
		},
	})

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if !strings.Contains(body, "max_tokens must be positive") {
		t.Fatalf("body = %q", body)
	}
	if got := strings.Join(fixture.upstream.served(), ","); got != "user_a" {
		t.Fatalf("served = %s, want no failover for a request-level error", got)
	}
	if fixture.pool.quotaBlocked("a") {
		t.Fatal("a request-level error parked the account")
	}
}

func TestRouteModelPermissionRefusalFailsOver(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 20, CreditsKnown: true},
			"b": {Credits: 20, CreditsKnown: true},
		},
		statusFor: func(key string) (int, string) {
			if key == "user_a" {
				return http.StatusForbidden, `{"success":false,"error":{"code":"FORBIDDEN","status":403,"message":"model not in plan"}}`
			}
			return http.StatusOK, okStream
		},
	})

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if got := strings.Join(fixture.upstream.served(), ","); got != "user_a,user_b" {
		t.Fatalf("served = %s, want a then b", got)
	}
}

func TestRouteFailsOverPastTwoAccounts(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		names: []string{"a", "b", "c", "d"},
		statusFor: func(key string) (int, string) {
			if key == "user_a" || key == "user_b" {
				return http.StatusTooManyRequests, `{"error":{"code":"RATE_LIMITED","message":"weekly limit"}}`
			}
			return http.StatusOK, okStream
		},
	})

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if got := strings.Join(fixture.upstream.served(), ","); got != "user_a,user_b,user_c" {
		t.Fatalf("served = %s, want a, b then c", got)
	}
}

func TestRouteQuotaErrorStableWhenLoadBalanceOff(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 0.069, CreditsKnown: true},
			"b": {Credits: 20, CreditsKnown: true},
		},
		settings:    PoolSettings{LoadBalance: false, Selected: "a"},
		statusFor:   quotaFor("user_a"),
		waitForSlot: 3 * time.Second,
	})

	start := time.Now()
	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a parked pool waited %s for a slot", elapsed)
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	if !strings.Contains(body, "every commandcode account is out of credits") {
		t.Fatalf("body = %q", body)
	}
	if got := strings.Join(fixture.upstream.served(), ","); got != "user_a" {
		t.Fatalf("served = %s, want the selected account only", got)
	}
	if !fixture.pool.OutOfQuota() {
		t.Fatal("the parked selected account is the whole routable set")
	}

	// The later request takes the same path and the same wording.
	resp, again := postMessages(t, fixture.server.URL, messageBody("another"))
	if resp.StatusCode != http.StatusTooManyRequests || again != body {
		t.Fatalf("second answer = %d %q, want the same 429", resp.StatusCode, again)
	}
}

func TestRouteTransportErrorReportsBadGateway(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 20, CreditsKnown: true},
			"b": {Credits: 20, CreditsKnown: true},
		},
		disconnectFor: func(string) bool { return true },
	})

	resp, body := postMessages(t, fixture.server.URL, messageBody("hello"))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "api_error") {
		t.Fatalf("body = %q", body)
	}
	if got := len(fixture.upstream.served()); got != 2 {
		t.Fatalf("upstream calls = %d, want one per account", got)
	}
}

func TestAccountsEndpointReportsCredits(t *testing.T) {
	fixture := newRoutedFixtureWith(t, fixtureOptions{
		snapshots: map[string]*CreditSnapshot{
			"a": {Credits: 0.069, CreditsKnown: true},
			// b never answered the credits endpoint: unknown, not zero.
		},
	})

	resp, err := http.Get(fixture.server.URL + "/v1/accounts")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(payload), `"credits":0.069`) {
		t.Fatalf("known balance missing from %s", payload)
	}
	if !strings.Contains(string(payload), `"credits":null`) {
		t.Fatalf("unknown balance must stay null in %s", payload)
	}
	var decoded accountsResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("decode: %v (%s)", err, payload)
	}
	byName := map[string]accountStatus{}
	for _, account := range decoded.Accounts {
		byName[account.Name] = account
	}
	if byName["a"].Credits == nil || *byName["a"].Credits != 0.069 {
		t.Fatalf("account a credits = %v", byName["a"].Credits)
	}
	if byName["b"].Credits != nil {
		t.Fatalf("account b credits = %v, want nil", byName["b"].Credits)
	}
}
