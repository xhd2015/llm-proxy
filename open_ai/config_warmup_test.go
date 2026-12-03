package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func postModel(handler *configHandler, model string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"`+model+`","input":[]}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestConfigHandlerWarmingUnknownModelIsRetryable(t *testing.T) {
	handler, err := newConfigHandler(proxyConfig{
		Listen:       "127.0.0.1:8890",
		ModelListing: &configModelListing{Mode: "dynamic"},
		Providers: []configProvider{{
			Name: "gw", Kind: "http-proxy", Protocol: "openai-responses",
			BaseURL: "http://127.0.0.1:1/v1",
		}},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !handler.warmingUp() {
		t.Fatal("dynamic handler must start in the warming state")
	}

	recorder := postModel(handler, "not-listed-yet")
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
	if got := recorder.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	if !strings.Contains(recorder.Body.String(), "warming up") {
		t.Fatalf("body = %q", recorder.Body.String())
	}

	handler.finishWarmup(handler.generationSnapshot())
	recorder = postModel(handler, "not-listed-yet")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status after warm-up = %d, want %d", recorder.Code, http.StatusNotFound)
	}
	if !strings.Contains(recorder.Body.String(), "unknown model") {
		t.Fatalf("body after warm-up = %q", recorder.Body.String())
	}
}

func TestWalkDynamicRoutesAppliesEachProviderBeforeTheNext(t *testing.T) {
	releaseSlowProvider := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-releaseSlowProvider
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": "slow-model"}},
		})
	}))
	t.Cleanup(slow.Close)

	config := proxyConfig{
		Listen:       "127.0.0.1:8890",
		ModelListing: &configModelListing{Mode: "dynamic", ProbeTimeout: "2s"},
		Providers: []configProvider{
			{Name: "commandcode", Kind: "commandcode", Subscription: true},
			{Name: "slow", Kind: "http-proxy", Protocol: "openai-responses", BaseURL: slow.URL + "/v1"},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	applied := make(chan []effectiveRoute, 2)
	done := make(chan error, 1)
	go func() {
		done <- walkDynamicRoutes(ctx, config, nil, func(routes []effectiveRoute, _ map[string]providerListingStatus) error {
			applied <- routes
			return nil
		})
	}()

	var first []effectiveRoute
	select {
	case first = <-applied:
	case <-time.After(2 * time.Second):
		t.Fatal("first provider was not applied before the slow provider responded")
	}
	if len(first) == 0 {
		t.Fatal("first apply has no Command Code routes")
	}
	for _, route := range first {
		if route.provider.Name != "commandcode" {
			t.Fatalf("first apply leaked route %q from %q", route.clientModelName, route.provider.Name)
		}
	}

	close(releaseSlowProvider)
	var second []effectiveRoute
	select {
	case second = <-applied:
	case <-time.After(2 * time.Second):
		t.Fatal("slow provider was not applied after it responded")
	}
	names := make(map[string]bool, len(second))
	for _, route := range second {
		names[route.clientModelName] = true
	}
	if !names["slow-model"] {
		t.Fatalf("second apply lacks slow-model: %+v", names)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("walkDynamicRoutes did not finish")
	}
}

func TestRefreshModelListingPublishesDynamicRoute(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": "gpt-6.2-sol"}},
		})
	}))
	t.Cleanup(server.Close)

	config := proxyConfig{
		Listen:       "127.0.0.1:8890",
		ModelListing: &configModelListing{Mode: "dynamic"},
		Providers: []configProvider{{
			Name: "codex", Kind: "http-proxy", Protocol: "openai-responses",
			BaseURL: server.URL + "/v1",
		}},
	}
	handler, err := newConfigHandler(config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if recorder := postModel(handler, "gpt-6.2-sol"); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status before refresh = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}

	handler.refreshModelListing(context.Background())
	if _, ok := handler.lookupRoute("gpt-6.2-sol"); !ok {
		t.Fatal("dynamic listing did not publish gpt-6.2-sol")
	}
	if handler.warmingUp() {
		t.Fatal("warm-up flag stayed set after the first refresh")
	}
	if recorder := postModel(handler, "still-missing"); recorder.Code != http.StatusNotFound {
		t.Fatalf("status after refresh = %d, want %d", recorder.Code, http.StatusNotFound)
	}
}
