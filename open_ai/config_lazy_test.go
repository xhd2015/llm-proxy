package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type mutableListing struct {
	mu     sync.Mutex
	models []string
	fail   bool
	calls  int
}

func (m *mutableListing) set(models []string, fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.models = append([]string(nil), models...)
	m.fail = fail
}

func (m *mutableListing) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *mutableListing) handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"response"}`))
		return
	}
	m.mu.Lock()
	m.calls++
	models := append([]string(nil), m.models...)
	fail := m.fail
	m.mu.Unlock()
	if fail {
		http.Error(w, "listing unavailable", http.StatusInternalServerError)
		return
	}
	data := make([]map[string]any, 0, len(models))
	for _, model := range models {
		data = append(data, map[string]any{"id": model})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func dynamicConfig(providerNames ...string) proxyConfig {
	providers := make([]configProvider, 0, len(providerNames))
	for _, name := range providerNames {
		providers = append(providers, configProvider{Name: name, Kind: "http-proxy", Protocol: "openai-responses"})
	}
	return proxyConfig{
		Listen:       "127.0.0.1:8890",
		ModelListing: &configModelListing{Mode: "dynamic", ProbeTimeout: "2s", MissingTTL: "1h"},
		Providers:    providers,
	}
}

func TestDemandRefreshFetchesOnlyTheOwnerProvider(t *testing.T) {
	one := &mutableListing{models: []string{"one-model"}}
	two := &mutableListing{models: []string{"two-model"}}
	serverOne := httptest.NewServer(http.HandlerFunc(one.handler))
	serverTwo := httptest.NewServer(http.HandlerFunc(two.handler))
	t.Cleanup(serverOne.Close)
	t.Cleanup(serverTwo.Close)

	config := dynamicConfig("one", "two")
	config.Providers[0].BaseURL = serverOne.URL + "/v1"
	config.Providers[1].BaseURL = serverTwo.URL + "/v1"
	handler, err := newConfigHandler(config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.refreshModelListing(context.Background())
	if one.count() != 1 || two.count() != 1 {
		t.Fatalf("initial fetch counts = %d, %d", one.count(), two.count())
	}

	handler.mu.Lock()
	delete(handler.routes, "one-model")
	models := handler.models[:0]
	for _, route := range handler.models {
		if route.clientModelName != "one-model" {
			models = append(models, route)
		}
	}
	handler.models = models
	handler.mu.Unlock()

	recorder := postModel(handler, "one-model")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	if one.count() != 2 {
		t.Fatalf("owner fetch count = %d, want 2", one.count())
	}
	if two.count() != 1 {
		t.Fatalf("non-owner fetch count = %d, want 1", two.count())
	}
}

func TestProviderFetchFailureKeepsPreviousRoutes(t *testing.T) {
	listing := &mutableListing{models: []string{"kept-model"}}
	server := httptest.NewServer(http.HandlerFunc(listing.handler))
	t.Cleanup(server.Close)

	config := dynamicConfig("one")
	config.Providers[0].BaseURL = server.URL + "/v1"
	handler, err := newConfigHandler(config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.refreshModelListing(context.Background())
	if _, ok := handler.lookupRoute("kept-model"); !ok {
		t.Fatal("initial route missing")
	}

	listing.set(nil, true)
	if err := handler.refreshProvider(context.Background(), "one", handler.generationSnapshot()); err == nil {
		t.Fatal("failing listing refresh returned nil")
	}
	if _, ok := handler.lookupRoute("kept-model"); !ok {
		t.Fatal("failed refresh dropped the previous route")
	}
}

func TestStaleRouteSurvivesOneListingOmission(t *testing.T) {
	listing := &mutableListing{models: []string{"stale-model"}}
	server := httptest.NewServer(http.HandlerFunc(listing.handler))
	t.Cleanup(server.Close)

	config := dynamicConfig("one")
	config.Providers[0].BaseURL = server.URL + "/v1"
	config.ModelListing.MissingTTL = "10ms"
	handler, err := newConfigHandler(config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.refreshModelListing(context.Background())
	if _, ok := handler.lookupRoute("stale-model"); !ok {
		t.Fatal("initial route missing")
	}

	listing.set([]string{"replacement-model"}, false)
	if err := handler.refreshProvider(context.Background(), "one", handler.generationSnapshot()); err != nil {
		t.Fatal(err)
	}
	if _, ok := handler.lookupRoute("stale-model"); !ok {
		t.Fatal("omission removed the route before the TTL")
	}
	if _, ok := handler.lookupRoute("replacement-model"); !ok {
		t.Fatal("new listing model missing")
	}
	modelsRecorder := httptest.NewRecorder()
	handler.ServeHTTP(modelsRecorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(modelsRecorder.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]bool, len(listed.Data))
	for _, model := range listed.Data {
		ids[model.ID] = true
	}
	if ids["stale-model"] || !ids["replacement-model"] {
		t.Fatalf("listing ids = %+v, want replacement without stale", ids)
	}

	time.Sleep(20 * time.Millisecond)
	if err := handler.refreshProvider(context.Background(), "one", handler.generationSnapshot()); err != nil {
		t.Fatal(err)
	}
	if _, ok := handler.lookupRoute("stale-model"); ok {
		t.Fatal("route survived past the stale TTL")
	}
}

func TestAccountOnlyReloadKeepsDynamicRoutes(t *testing.T) {
	listing := &mutableListing{models: []string{"kept-model"}}
	server := httptest.NewServer(http.HandlerFunc(listing.handler))
	t.Cleanup(server.Close)

	config := dynamicConfig("one")
	config.Providers[0].BaseURL = server.URL + "/v1"
	handler, err := newConfigHandler(config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.refreshModelListing(context.Background())

	next := config
	next.Providers = append([]configProvider(nil), config.Providers...)
	next.Providers[0].Token = "new-token"
	seeded, err := validateProxyConfig(next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handler.reloadFrom(next, seeded); err != nil {
		t.Fatal(err)
	}
	if _, ok := handler.lookupRoute("kept-model"); !ok {
		t.Fatal("account-only reload dropped a dynamic route")
	}
}

func TestUnknownTypoDoesNotTriggerAProviderFetch(t *testing.T) {
	listing := &mutableListing{models: []string{"known-model"}}
	server := httptest.NewServer(http.HandlerFunc(listing.handler))
	t.Cleanup(server.Close)

	config := dynamicConfig("one")
	config.Providers[0].BaseURL = server.URL + "/v1"
	handler, err := newConfigHandler(config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.refreshModelListing(context.Background())
	before := listing.count()
	recorder := postModel(handler, "typo-model")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
	if listing.count() != before {
		t.Fatalf("typo triggered %d extra fetch(es)", listing.count()-before)
	}
}
