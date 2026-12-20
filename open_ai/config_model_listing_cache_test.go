package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// isolateListingCache points the default cache root at a temp directory for one
// test. Without it a test writes into ~/.llm-proxy/listing-cache and the next
// test reads those rows back as if a probe had confirmed them.
func isolateListingCache(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	previous := listingCacheRoot
	listingCacheRoot = dir
	t.Cleanup(func() { listingCacheRoot = previous })
	return dir
}

// cacheCountingGateway serves a listing this test can change and counts probes.
type cacheCountingGateway struct {
	mu     sync.Mutex
	models []string
	fail   bool
	probes int
}

func (g *cacheCountingGateway) set(models []string, fail bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.models = append([]string(nil), models...)
	g.fail = fail
}

func (g *cacheCountingGateway) probeCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.probes
}

func (g *cacheCountingGateway) handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"response"}`))
		return
	}
	g.mu.Lock()
	g.probes++
	models := append([]string(nil), g.models...)
	fail := g.fail
	g.mu.Unlock()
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

func newCacheTestHandler(t *testing.T, gateway *cacheCountingGateway, cacheDir string) *configHandler {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(gateway.handler))
	t.Cleanup(server.Close)
	config := dynamicConfig("one")
	config.Providers[0].BaseURL = server.URL + "/v1"
	config.ModelListing.CacheDir = cacheDir
	handler, err := newConfigHandler(config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

// TestSuccessfulProbeWritesTheListingCache is the precondition for every other
// cache behaviour: a confirmed listing has to reach disk, or the fallback has
// nothing to fall back to.
func TestSuccessfulProbeWritesTheListingCache(t *testing.T) {
	cacheDir := isolateListingCache(t)
	gateway := &cacheCountingGateway{models: []string{"kept-model"}}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	handler.refreshModelListing(context.Background())

	path := filepath.Join(cacheDir, "one.json")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("cache file %s: %v", path, err)
	}
	var entry listingCacheEntry
	if err := json.Unmarshal(body, &entry); err != nil {
		t.Fatalf("cache is not valid JSON: %v", err)
	}
	if entry.Version != listingCacheVersion || entry.Provider != "one" {
		t.Fatalf("entry = %+v", entry)
	}
	if len(entry.Models) != 1 || entry.Models[0].ID != "kept-model" {
		t.Fatalf("cached models = %+v", entry.Models)
	}
}

// TestProbeFailureServesTheCachedListing is the case that made a gateway's
// models disappear: a provider whose seed declares none of its rows lost them
// all when its only probe timed out.
func TestProbeFailureServesTheCachedListing(t *testing.T) {
	cacheDir := isolateListingCache(t)
	gateway := &cacheCountingGateway{models: []string{"cached-model"}}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	handler.refreshModelListing(context.Background())
	if _, ok := handler.lookupRoute("cached-model"); !ok {
		t.Fatal("seed route missing before the failure")
	}

	// Drop the live routes to model a restart that has not probed yet, then fail
	// the probe: only the cache can put the route back.
	handler.mu.Lock()
	handler.routes = map[string]effectiveHandlerRoute{}
	handler.models = nil
	handler.staleRoutes = map[string]staleRoute{}
	handler.mu.Unlock()

	gateway.set(nil, true)
	if err := handler.refreshProvider(context.Background(), "one", handler.generationSnapshot()); err == nil {
		t.Fatal("failing probe returned nil")
	}
	if _, ok := handler.lookupRoute("cached-model"); !ok {
		t.Fatal("a failed probe dropped the cached route")
	}
	status := handler.listingStatusSnapshot()["one"]
	if !status.Cached {
		t.Fatalf("status = %+v, want Cached", status)
	}
	if !strings.Contains(status.Warning, "cached listing") {
		t.Fatalf("warning = %q", status.Warning)
	}
}

// TestEmptyListingDoesNotEmptyTheProvider pins defect 2 at its source: a 200
// with `{"data":[]}` is a gateway with an unhealthy backend, not a provider that
// withdrew every model.
func TestEmptyListingDoesNotEmptyTheProvider(t *testing.T) {
	cacheDir := isolateListingCache(t)
	gateway := &cacheCountingGateway{models: []string{"kept-model"}}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	handler.refreshModelListing(context.Background())

	gateway.set(nil, false) // 200 with an empty data array
	// The http-proxy parser already refuses a body with no model ids, so this
	// arrives as an error rather than as an empty slice. Either way the route
	// must survive, which is what this pins.
	_ = handler.refreshProvider(context.Background(), "one", handler.generationSnapshot())
	if _, ok := handler.lookupRoute("kept-model"); !ok {
		t.Fatal("an empty listing removed the route")
	}
	status := handler.listingStatusSnapshot()["one"]
	if status.Error == "" && status.Warning == "" {
		t.Fatal("an empty listing was not reported at all")
	}
}

// TestEmptyListingOnAProviderWithNoRoutesIsAccepted is the other side of the
// rule: a provider that never had a route has nothing to protect, so its empty
// answer stands instead of being retried into a warning forever.
func TestEmptyListingOnAProviderWithNoRoutesIsAccepted(t *testing.T) {
	cacheDir := isolateListingCache(t)
	gateway := &cacheCountingGateway{}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	gateway.set(nil, false)
	// No routes and no cache: whether the empty body surfaces as an error or an
	// empty slice, the provider still ends up with nothing, which is the honest
	// description of a provider that publishes nothing.
	_ = handler.refreshProvider(context.Background(), "one", handler.generationSnapshot())
	if got := len(handler.modelsSnapshot()); got != 0 {
		t.Fatalf("routes = %d, want none", got)
	}
}

// TestEmptyListingDoesNotOverwriteAGoodCache keeps the fallback from being
// destroyed by the very condition it exists for.
func TestEmptyListingDoesNotOverwriteAGoodCache(t *testing.T) {
	cacheDir := isolateListingCache(t)
	gateway := &cacheCountingGateway{models: []string{"kept-model"}}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	handler.refreshModelListing(context.Background())

	gateway.set(nil, false)
	_ = handler.refreshProvider(context.Background(), "one", handler.generationSnapshot())
	entry, ok := handler.listingCache.load("one")
	if !ok || len(entry.Models) != 1 || entry.Models[0].ID != "kept-model" {
		t.Fatalf("cache after an empty listing = %+v (ok=%v)", entry, ok)
	}
}

// TestCacheSeedsRoutesBeforeTheFirstProbe is the restart case: the picker must
// not be empty while the slowest provider is still being probed.
func TestCacheSeedsRoutesBeforeTheFirstProbe(t *testing.T) {
	cacheDir := isolateListingCache(t)
	if err := (&listingCache{dir: cacheDir}).save(listingCacheEntry{
		Provider:  "one",
		Source:    "http://example.invalid/v1/models",
		FetchedAt: time.Now().Add(-time.Hour),
		Models:    []listingEntry{{ID: "cached-model"}},
	}); err != nil {
		t.Fatal(err)
	}

	gateway := &cacheCountingGateway{models: []string{"fresh-model"}}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	// No refresh: the rows can only have come from the cache.
	if gateway.probeCount() != 0 {
		t.Fatalf("probes = %d, want none before refresh", gateway.probeCount())
	}
	if _, ok := handler.lookupRoute("cached-model"); !ok {
		t.Fatal("the cached listing was not installed before the first probe")
	}
	status := handler.listingStatusSnapshot()["one"]
	if !status.Cached || !strings.Contains(status.Warning, "not probed yet") {
		t.Fatalf("status = %+v", status)
	}
}

// TestCacheSeedDoesNotOverrideDeclaredSeedRows keeps the cache in its lane: a
// provider whose config declares its own models is described by the config until
// a probe says otherwise.
func TestCacheSeedDoesNotOverrideDeclaredSeedRows(t *testing.T) {
	cacheDir := isolateListingCache(t)
	if err := (&listingCache{dir: cacheDir}).save(listingCacheEntry{
		Provider:  "one",
		FetchedAt: time.Now(),
		Models:    []listingEntry{{ID: "cached-model"}},
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "declared-model"}}})
	}))
	t.Cleanup(server.Close)
	config := dynamicConfig("one")
	config.Providers[0].BaseURL = server.URL + "/v1"
	config.ModelListing.CacheDir = cacheDir
	config.Models = []configModel{{
		Protocol: "openai-responses", Provider: "one", ProviderModelName: "declared-model",
		Reasoning: &configReasoning{Disabled: true},
	}}
	// The seed is what the caller materializes from config.Models before the
	// handler exists, so the test has to build it the same way.
	seed, err := validateProxyConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newConfigHandler(config, seed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := handler.lookupRoute("cached-model"); ok {
		t.Fatal("the cache overrode a provider that declares its own models")
	}
	if _, ok := handler.lookupRoute("declared-model"); !ok {
		t.Fatal("the declared seed row is missing")
	}
}

// TestCorruptCacheIsIgnored: a cache is a fallback, so a broken one must cost
// nothing but the fallback.
func TestCorruptCacheIsIgnored(t *testing.T) {
	cacheDir := isolateListingCache(t)
	if err := os.WriteFile(filepath.Join(cacheDir, "one.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	gateway := &cacheCountingGateway{models: []string{"fresh-model"}}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	if got := len(handler.modelsSnapshot()); got != 0 {
		t.Fatalf("routes = %d, want none from a corrupt cache", got)
	}
	handler.refreshModelListing(context.Background())
	if _, ok := handler.lookupRoute("fresh-model"); !ok {
		t.Fatal("a corrupt cache prevented the probe from serving routes")
	}
	// And the probe repaired it.
	if _, ok := handler.listingCache.load("one"); !ok {
		t.Fatal("the probe did not replace the corrupt cache")
	}
}

// TestCacheFromAnotherVersionIsIgnored is why the file carries a version at all.
func TestCacheFromAnotherVersionIsIgnored(t *testing.T) {
	cacheDir := isolateListingCache(t)
	entry := listingCacheEntry{Version: listingCacheVersion + 1, Provider: "one", Models: []listingEntry{{ID: "stale-shape"}}}
	body, _ := json.Marshal(entry)
	if err := os.WriteFile(filepath.Join(cacheDir, "one.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	gateway := &cacheCountingGateway{models: []string{"fresh-model"}}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	if _, ok := handler.lookupRoute("stale-shape"); ok {
		t.Fatal("a cache from another version was served")
	}
}

// TestUnwritableCacheDirIsHarmless: persistence is best-effort, the probe is not.
func TestUnwritableCacheDirIsHarmless(t *testing.T) {
	parent := t.TempDir()
	readonly := filepath.Join(parent, "readonly")
	if err := os.Mkdir(readonly, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readonly, 0o755) })
	gateway := &cacheCountingGateway{models: []string{"kept-model"}}
	handler := newCacheTestHandler(t, gateway, filepath.Join(readonly, "cache"))
	handler.refreshModelListing(context.Background())
	if _, ok := handler.lookupRoute("kept-model"); !ok {
		t.Fatal("an unwritable cache dir broke the refresh")
	}
}

// TestCachedRoutesKeepTheStaleClockRunning: restoring a listing must not restart
// the TTL on a route the provider really did drop, or a withdrawn model would
// come back every time the cache was used.
func TestCachedRoutesKeepTheStaleClockRunning(t *testing.T) {
	cacheDir := isolateListingCache(t)
	gateway := &cacheCountingGateway{models: []string{"kept-model"}}
	handler := newCacheTestHandler(t, gateway, cacheDir)
	handler.refreshModelListing(context.Background())

	// A successful refresh that omits the model starts its TTL clock.
	gateway.set([]string{"replacement-model"}, false)
	if err := handler.refreshProvider(context.Background(), "one", handler.generationSnapshot()); err != nil {
		t.Fatal(err)
	}
	handler.mu.RLock()
	before := handler.staleRoutes[staleRouteKey("one", "kept-model")].missingSince
	handler.mu.RUnlock()
	if before.IsZero() {
		t.Fatal("the omitted model is not stale")
	}

	time.Sleep(10 * time.Millisecond)
	gateway.set(nil, true)
	if err := handler.refreshProvider(context.Background(), "one", handler.generationSnapshot()); err == nil {
		t.Fatal("the failing probe returned nil")
	}
	handler.mu.RLock()
	after := handler.staleRoutes[staleRouteKey("one", "kept-model")].missingSince
	handler.mu.RUnlock()
	if !after.Equal(before) {
		t.Fatalf("stale clock restarted: %s -> %s", before, after)
	}
}
