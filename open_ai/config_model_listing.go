package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/xhd2015/less-gen/flags"
	"github.com/xhd2015/llm-proxy/commandcode"
	logutil "github.com/xhd2015/llm-proxy/log"
)

const (
	modelListingModeStatic  = "static"
	modelListingModeDynamic = "dynamic"
	defaultListingRefresh   = time.Hour
	// defaultListingProbe is how long one provider's listing probe may take. It
	// is five minutes rather than the thirty seconds this started at because the
	// slowest provider here publishes its catalogue over the public internet: a
	// thirty-second bound turned a slow-but-working fetch into a timeout, and the
	// timeout was reported as "this provider has no models".
	defaultListingProbe   = 5 * time.Minute
	defaultListingMissing = time.Hour
	defaultDemandCooldown = 30 * time.Second
)

var (
	errDemandCooldown    = errors.New("provider refresh is cooling down")
	errGenerationChanged = errors.New("config changed while listing was being fetched")
)

type listingEntry struct {
	ID            string
	Name          string
	ContextWindow *int
	MaxTokens     *int
	Reasoning     *configReasoning
	Hidden        bool
}

type providerListingStatus struct {
	FetchedAt time.Time
	Error     string
	// Warning separates "the probe answered and its answer cannot be trusted"
	// from "the probe failed". An empty listing used to be indistinguishable
	// from a confirmed one, so a gateway returning 200 with no models looked
	// exactly like a provider that had withdrawn every model.
	Warning string
	// AttemptedAt records when the last probe was tried, which Error alone does
	// not: a status could carry an error and a FetchedAt hours older than the
	// attempt that produced it.
	AttemptedAt time.Time
	// Cached reports that these routes came from the persisted last-known-good
	// listing rather than from this probe.
	Cached bool
	Source string
	Seed   bool
}

type staleRoute struct {
	route        effectiveRoute
	missingSince time.Time
}

type providerRefreshCall struct {
	done chan struct{}
	err  error
}

func modelListingDynamic(config proxyConfig) (bool, error) {
	if config.ModelListing == nil {
		return false, nil
	}
	mode := strings.TrimSpace(config.ModelListing.Mode)
	switch mode {
	case "", modelListingModeStatic:
		return false, nil
	case modelListingModeDynamic:
		return true, nil
	default:
		return false, fmt.Errorf("modelListing.mode: unsupported value %q", mode)
	}
}

func validateModelListing(config proxyConfig) (bool, error) {
	dynamic, err := modelListingDynamic(config)
	if err != nil {
		return false, err
	}
	if !dynamic || config.ModelListing == nil {
		return dynamic, nil
	}
	if value := strings.TrimSpace(config.ModelListing.RefreshInterval); value != "" {
		parsed, parseErr := time.ParseDuration(value)
		if parseErr != nil || parsed <= 0 {
			return true, fmt.Errorf("modelListing.refreshInterval: must be a positive duration")
		}
	}
	if value := strings.TrimSpace(config.ModelListing.ProbeTimeout); value != "" {
		parsed, parseErr := time.ParseDuration(value)
		if parseErr != nil || parsed <= 0 {
			return true, fmt.Errorf("modelListing.probeTimeout: must be a positive duration")
		}
	}
	if value := strings.TrimSpace(config.ModelListing.MissingTTL); value != "" {
		parsed, parseErr := time.ParseDuration(value)
		if parseErr != nil || parsed <= 0 {
			return true, fmt.Errorf("modelListing.missingTtl: must be a positive duration")
		}
	}
	return true, nil
}

func modelListingRefreshInterval(config proxyConfig) time.Duration {
	if config.ModelListing == nil || strings.TrimSpace(config.ModelListing.RefreshInterval) == "" {
		return defaultListingRefresh
	}
	parsed, err := time.ParseDuration(config.ModelListing.RefreshInterval)
	if err != nil || parsed <= 0 {
		return defaultListingRefresh
	}
	return parsed
}

func modelListingProbeTimeout(config proxyConfig) time.Duration {
	if config.ModelListing == nil || strings.TrimSpace(config.ModelListing.ProbeTimeout) == "" {
		return defaultListingProbe
	}
	parsed, err := time.ParseDuration(config.ModelListing.ProbeTimeout)
	if err != nil || parsed <= 0 {
		return defaultListingProbe
	}
	return parsed
}

func modelListingMissingTTL(config proxyConfig) time.Duration {
	if config.ModelListing == nil || strings.TrimSpace(config.ModelListing.MissingTTL) == "" {
		return defaultListingMissing
	}
	parsed, err := time.ParseDuration(config.ModelListing.MissingTTL)
	if err != nil || parsed <= 0 {
		return defaultListingMissing
	}
	return parsed
}

func validateProviderModelListMode(provider configProvider, where string) error {
	switch strings.TrimSpace(provider.ModelListMode) {
	case "", "all", "whitelist":
		return nil
	default:
		return fmt.Errorf("%s: unsupported modelListMode %q", where, provider.ModelListMode)
	}
}

func providerModelListWhitelist(provider configProvider) bool {
	return strings.TrimSpace(provider.ModelListMode) == "whitelist"
}

func validateProviderListingProtocol(provider configProvider, where string) error {
	protocol := strings.TrimSpace(provider.Protocol)
	if protocol == "" {
		return nil
	}
	if protocol != "anthropic-messages" && protocol != "openai-responses" {
		return fmt.Errorf("%s: unsupported protocol %q", where, protocol)
	}
	fixed := listingProtocolForKind(provider.Kind)
	if fixed != "" && protocol != fixed {
		return fmt.Errorf("%s: %s requires protocol %q", where, provider.Kind, fixed)
	}
	return nil
}

func listingProtocolForKind(kind string) string {
	switch kind {
	case "commandcode":
		return "anthropic-messages"
	case "codex", "grok":
		return "openai-responses"
	default:
		return ""
	}
}

func providerListingProtocol(provider configProvider) string {
	if protocol := listingProtocolForKind(provider.Kind); protocol != "" {
		return protocol
	}
	return strings.TrimSpace(provider.Protocol)
}

func modelTriple(protocol, provider, providerModelName string) string {
	return protocol + "\x00" + provider + "\x00" + providerModelName
}

func seedListingStatus(config proxyConfig) map[string]providerListingStatus {
	status := make(map[string]providerListingStatus, len(config.Providers))
	for _, provider := range config.Providers {
		status[provider.Name] = providerListingStatus{Seed: true}
	}
	return status
}

func (h *configHandler) replaceRoutes(routes []effectiveRoute, status map[string]providerListingStatus) error {
	built := make(map[string]effectiveHandlerRoute, len(routes))
	for _, route := range routes {
		handler, err := buildProviderHandler(route, h.endpoint, h.logger)
		if err != nil {
			return fmt.Errorf("build route %q: %w", route.clientModelName, err)
		}
		built[route.clientModelName] = effectiveHandlerRoute{route: route, handler: handler}
	}
	h.mu.Lock()
	h.routes = built
	h.models = routes
	if status != nil {
		h.status = status
	}
	h.mu.Unlock()
	return nil
}

func (h *configHandler) listingStatusSnapshot() map[string]providerListingStatus {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]providerListingStatus, len(h.status))
	for name, status := range h.status {
		out[name] = status
	}
	return out
}

// refreshModelListingLoop probes providers on a timer that is re-read from the
// live config every round, so an edited refreshInterval takes effect without a
// restart. A wake signal (manual refresh, reload, account switch) probes early.
// In static mode the loop idles instead of exiting: a reload can switch the
// mode to dynamic at runtime.
func (h *configHandler) refreshModelListingLoop(ctx context.Context) {
	refresh := func() {
		h.startFullRefresh()
	}
	if h.dynamicListing() {
		refresh()
	}
	for {
		timer := time.NewTimer(modelListingRefreshInterval(h.configSnapshot()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-h.wake:
			timer.Stop()
			if h.dynamicListing() {
				refresh()
			}
		case <-timer.C:
			if h.dynamicListing() {
				refresh()
			}
		}
	}
}

// wakeModelListingLoop asks the loop to probe now without blocking the caller.
func (h *configHandler) wakeModelListingLoop() {
	if h.wake == nil {
		return
	}
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *configHandler) dynamicListing() bool {
	dynamic, err := modelListingDynamic(h.configSnapshot())
	return err == nil && dynamic
}

// startFullRefresh runs one full listing pass in the background. Requests only
// wait for the pass they did not start; they never trigger another full walk.
func (h *configHandler) startFullRefresh() {
	h.mu.Lock()
	if h.listingRun {
		h.mu.Unlock()
		return
	}
	h.listingRun = true
	h.mu.Unlock()
	go h.refreshModelListing(context.Background())
}

// ensureInitialListing starts the first pass if the loop has not reached it
// yet. The request then joins that pass instead of launching its own.
func (h *configHandler) ensureInitialListing() {
	h.mu.Lock()
	if !h.warming || h.listingRun {
		h.mu.Unlock()
		return
	}
	h.listingRun = true
	h.mu.Unlock()
	go h.refreshModelListing(context.Background())
}

// waitInitialListing waits for the first pass. It returns false only when the
// caller's context expires first.
func (h *configHandler) waitInitialListing(ctx context.Context) bool {
	h.mu.RLock()
	ready := !h.warming
	done := h.listingDone
	h.mu.RUnlock()
	if ready {
		return true
	}
	h.ensureInitialListing()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *configHandler) refreshModelListing(ctx context.Context) {
	config := h.configSnapshot()
	generation := h.generationSnapshot()
	defer func() {
		h.finishWarmup(generation)
		h.mu.Lock()
		h.listingRun = false
		h.mu.Unlock()
	}()
	for _, provider := range config.Providers {
		if ctx.Err() != nil {
			return
		}
		if err := h.runProviderRefresh(ctx, provider.Name, false); err != nil && h.logger != nil {
			h.logger.Printf("model listing %s: %v", provider.Name, err)
		}
	}
}

// runProviderRefresh single-flights one provider. Full passes and on-demand
// misses share the same in-flight call; a demand call also enforces the
// provider cooldown so a typo cannot hammer an upstream.
func (h *configHandler) runProviderRefresh(ctx context.Context, providerName string, demand bool) error {
	providerName = strings.TrimSpace(providerName)
	if providerName == "" {
		return fmt.Errorf("provider name is required")
	}
	h.mu.Lock()
	if call := h.providerRuns[providerName]; call != nil {
		h.mu.Unlock()
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if demand {
		if last, ok := h.lastDemand[providerName]; ok && time.Since(last) < defaultDemandCooldown {
			entry := h.status[providerName]
			confirmed := entry.Error == "" && !entry.FetchedAt.IsZero()
			h.mu.Unlock()
			if confirmed {
				return nil
			}
			return errDemandCooldown
		}
		h.lastDemand[providerName] = time.Now()
	}
	call := &providerRefreshCall{done: make(chan struct{})}
	h.providerRuns[providerName] = call
	generation := h.generation
	h.mu.Unlock()

	call.err = h.refreshProvider(ctx, providerName, generation)
	close(call.done)
	h.mu.Lock()
	if h.providerRuns[providerName] == call {
		delete(h.providerRuns, providerName)
	}
	h.mu.Unlock()
	return call.err
}

// refreshProvider probes only one provider, merges its listing into the live
// table, and keeps that provider's previous routes when the probe fails.
func (h *configHandler) refreshProvider(ctx context.Context, providerName string, generation uint64) error {
	config := h.configSnapshot()
	var provider configProvider
	found := false
	for _, candidate := range config.Providers {
		if candidate.Name == providerName {
			provider = candidate
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("provider %q is not in the config", providerName)
	}

	timeout := modelListingProbeTimeout(config)
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	listed, source, err := fetchProviderListing(probeCtx, config, provider, timeout)
	if err != nil {
		h.recordProviderListingError(providerName, source, err, generation)
		// A provider whose seed declares none of its models has nothing to keep
		// when its probe fails, so without this it loses every route. The cache
		// is the last listing a probe actually confirmed, which is a better
		// answer than nothing.
		h.serveCachedListing(config, provider, providerName, err.Error(), source, generation)
		return err
	}
	// An empty listing is not a statement that every model was withdrawn. A
	// gateway answers 200 with `{"data":[]}` when its own backend is unhealthy,
	// and replacing this provider's routes with nothing on that basis empties a
	// provider whose seed declares none of its models — the case this whole
	// fallback exists for. Only a provider that has never had a route accepts an
	// empty answer as its truth.
	if len(listed) == 0 {
		if h.keepProviderRoutesOnEmptyListing(config, provider, providerName, source, generation) {
			return nil
		}
	}

	h.mu.RLock()
	models := append([]effectiveRoute(nil), h.models...)
	stale := cloneStaleRoutes(h.staleRoutes)
	status := cloneListingStatus(h.status)
	h.mu.RUnlock()

	byProvider := routesByProvider(models)
	for _, entry := range stale {
		byProvider[entry.route.provider.Name] = append(byProvider[entry.route.provider.Name], entry.route)
	}
	merged, mergeErr := routesForFetchedProvider(config, provider, listed, namesTakenByOthers(byProvider, providerName))
	if mergeErr != nil {
		h.recordProviderListingError(providerName, source, mergeErr, generation)
		return mergeErr
	}
	combined := combineProviderRoutes(byProvider, providerName, merged)
	if _, err := uniqueClientNames(combined); err != nil {
		h.recordProviderListingError(providerName, source, err, generation)
		return err
	}

	now := time.Now()
	ttl := modelListingMissingTTL(config)
	nextModels := replaceProviderModels(config, models, providerName, merged)
	nextStale := make(map[string]staleRoute, len(stale))
	for key, entry := range stale {
		if entry.route.provider.Name == providerName {
			continue
		}
		if now.Sub(entry.missingSince) > ttl {
			continue
		}
		nextStale[key] = entry
	}

	mergedNames := make(map[string]bool, len(merged))
	for _, route := range merged {
		mergedNames[route.clientModelName] = true
	}
	// Same set the empty-listing guard reads, from the snapshots this pass
	// already holds: a route that became stale a moment ago is still something
	// this provider serves, and its TTL clock must keep running from when it
	// first went missing rather than restarting here.
	previous := append(append([]effectiveRoute(nil), models...), staleRoutesOf(stale)...)
	previous = routesOfProvider(previous, providerName)
	for _, route := range previous {
		if mergedNames[route.clientModelName] {
			continue
		}
		if !keepStaleRoute(config, provider, route) {
			continue
		}
		key := staleRouteKey(providerName, route.clientModelName)
		missingSince := now
		if previousEntry, ok := stale[key]; ok {
			missingSince = previousEntry.missingSince
		}
		if now.Sub(missingSince) > ttl {
			continue
		}
		nextStale[key] = staleRoute{route: route, missingSince: missingSince}
	}

	routes := make([]effectiveRoute, 0, len(nextModels)+len(nextStale))
	routes = append(routes, nextModels...)
	for _, entry := range nextStale {
		routes = append(routes, entry.route)
	}
	// A confirmed non-empty answer clears whatever the previous attempt left
	// behind: leaving Error or Warning set next to a fresh FetchedAt would make
	// the status describe two different probes.
	status[providerName] = providerListingStatus{FetchedAt: now, AttemptedAt: now, Source: source}
	if err := h.replaceRoutesAtGeneration(routes, nextModels, nextStale, status, generation); err != nil {
		return err
	}
	// Persist only what this probe confirmed, and only after the routes were
	// installed: a cache written for a generation that lost the race would
	// describe a route table the process never served.
	h.listingCache.saveQuietly(listingCacheEntry{
		Provider:  providerName,
		Source:    source,
		FetchedAt: now,
		Models:    listed,
	})
	return nil
}

// serveCachedListing rebuilds one provider's routes from its persisted listing
// after a probe failed, so a provider with no static models keeps serving what
// it last confirmed.
//
// It reports nothing to its caller on purpose. The probe error is still the
// error; the cache only decides what the route table does about it. A provider
// with no cache, or a cache the config can no longer build routes from, is left
// exactly as it was.
func (h *configHandler) serveCachedListing(config proxyConfig, provider configProvider,
	providerName, reason, source string, generation uint64,
) {
	if h.listingCache == nil {
		return
	}
	entry, ok := h.listingCache.load(providerName)
	if !ok {
		return
	}
	h.applyListingRows(config, provider, providerName, entry.Models, source, generation, listingOrigin{
		cached:  true,
		fetched: entry.FetchedAt,
		reason:  reason,
	})
}

// listingOrigin describes where a set of rows came from, so the status line
// says "served from the cached listing fetched at 12:55" instead of presenting
// cached rows as a fresh answer.
type listingOrigin struct {
	cached  bool
	fetched time.Time
	reason  string
}

// applyListingRows installs one provider's routes from a set of upstream rows.
func (h *configHandler) applyListingRows(config proxyConfig, provider configProvider,
	providerName string, rows []listingEntry, source string, generation uint64, origin listingOrigin,
) bool {
	h.mu.RLock()
	models := append([]effectiveRoute(nil), h.models...)
	stale := cloneStaleRoutes(h.staleRoutes)
	status := cloneListingStatus(h.status)
	h.mu.RUnlock()

	byProvider := routesByProvider(models)
	for _, entry := range stale {
		byProvider[entry.route.provider.Name] = append(byProvider[entry.route.provider.Name], entry.route)
	}
	merged, err := routesForFetchedProvider(config, provider, rows, namesTakenByOthers(byProvider, providerName))
	if err != nil {
		if h.logger != nil {
			h.logger.Printf("model listing %s: cached rows cannot be routed: %v", providerName, err)
		}
		return false
	}
	if len(merged) == 0 {
		return false
	}
	nextModels := replaceProviderModels(config, models, providerName, merged)
	// A cached listing restores routes; it never rewinds a stale clock. A model
	// the provider really did withdraw keeps counting down from when a
	// successful refresh first missed it, so a fallback cannot keep it alive
	// forever — the failure mode a cache invites, and the reason the config's
	// missingTtl exists at all.
	//
	// Entries whose TTL has already run out are dropped rather than carried, and
	// a restored route that is still inside its TTL keeps its original
	// missingSince unchanged.
	nextStale := make(map[string]staleRoute, len(stale))
	ttl := modelListingMissingTTL(config)
	now := time.Now()
	for key, entry := range stale {
		if now.Sub(entry.missingSince) <= ttl {
			nextStale[key] = entry
		}
	}
	routes := make([]effectiveRoute, 0, len(nextModels)+len(nextStale))
	routes = append(routes, nextModels...)
	for _, entry := range nextStale {
		routes = append(routes, entry.route)
	}
	previous := status[providerName]
	entry := providerListingStatus{
		Source:      firstNonEmpty(source, previous.Source),
		AttemptedAt: now,
		Cached:      origin.cached,
	}
	if origin.cached {
		entry.FetchedAt = origin.fetched
		entry.Warning = fmt.Sprintf("%s; serving the cached listing from %s",
			origin.reason, origin.fetched.Format(time.RFC3339))
	} else {
		entry.FetchedAt = now
	}
	status[providerName] = entry
	if err := h.replaceRoutesAtGeneration(routes, nextModels, nextStale, status, generation); err != nil {
		if h.logger != nil {
			h.logger.Printf("model listing %s: cached rows not installed: %v", providerName, err)
		}
		return false
	}
	return true
}

// seedFromCache installs every provider's cached listing before the first probe
// runs, so a restart has routes before any network call. This is the case that
// made a gateway's models appear only after the first successful probe of a new
// process — minutes of an empty picker after every restart.
func (h *configHandler) seedFromCache() {
	if h.listingCache == nil {
		return
	}
	config := h.configSnapshot()
	for _, provider := range config.Providers {
		entry, ok := h.listingCache.load(provider.Name)
		if !ok {
			continue
		}
		if len(configModelsOfProvider(config, provider.Name)) > 0 {
			// The config declares rows for this provider, so the config describes
			// it until a probe says otherwise. Seeding from the cache here would
			// override an explicit statement with an older observation.
			continue
		}
		installed := h.applyListingRows(config, provider, provider.Name, entry.Models, entry.Source,
			h.generationSnapshot(), listingOrigin{cached: true, fetched: entry.FetchedAt, reason: "not probed yet"})
		if installed && h.logger != nil {
			h.logger.Printf("model listing %s: seeded %d route(s) from the cached listing of %s",
				provider.Name, len(entry.Models), entry.FetchedAt.Format(time.RFC3339))
		}
	}
}

// replaceRoutesAtGeneration installs probed routes only when the config they
// were derived from is still current.
func (h *configHandler) replaceRoutesAtGeneration(routes, models []effectiveRoute, stale map[string]staleRoute, status map[string]providerListingStatus, generation uint64) error {
	built, err := h.buildRouteTable(routes)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.generation != generation {
		return errGenerationChanged
	}
	h.routes = built
	h.models = models
	h.staleRoutes = stale
	h.status = status
	owners := make(map[string]string, len(h.modelOwners)+len(routes))
	for name, owner := range h.modelOwners {
		owners[name] = owner
	}
	for _, route := range routes {
		owners[route.clientModelName] = route.provider.Name
	}
	h.modelOwners = owners
	return nil
}

func (h *configHandler) recordProviderListingError(providerName, source string, err error, generation uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.generation != generation {
		return
	}
	status := cloneListingStatus(h.status)
	entry := status[providerName]
	entry.Error = err.Error()
	entry.Source = source
	entry.AttemptedAt = time.Now()
	status[providerName] = entry
	h.status = status
}

// recordProviderListingWarning keeps a probe's error field clear while still
// saying that its answer was not usable. The two are different facts: a failed
// probe says nothing about the provider right now, and a successful probe with
// an empty body says the gateway is up but has nothing to serve.
func (h *configHandler) recordProviderListingWarning(providerName, source, warning string, generation uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.generation != generation {
		return
	}
	status := cloneListingStatus(h.status)
	entry := status[providerName]
	entry.Warning = warning
	entry.AttemptedAt = time.Now()
	if source != "" {
		entry.Source = source
	}
	status[providerName] = entry
	h.status = status
}

// providerRoutes returns every route this provider currently serves, live and
// stale alike, in the order the live table holds them.
func (h *configHandler) providerRoutes(providerName string) []effectiveRoute {
	h.mu.RLock()
	defer h.mu.RUnlock()
	previous := make([]effectiveRoute, 0)
	for _, route := range h.models {
		if route.provider.Name == providerName {
			previous = append(previous, route)
		}
	}
	for _, entry := range h.staleRoutes {
		if entry.route.provider.Name == providerName {
			previous = append(previous, entry.route)
		}
	}
	return previous
}

// keepProviderRoutesOnEmptyListing reports whether the empty answer was
// overruled by what this provider already serves.
//
// It returns true when the routes were left untouched, which is what the caller
// should do when a gateway that was serving models a moment ago answers with an
// empty list. When the provider has nothing to keep, it returns false and the
// empty answer stands: a provider that has never published a model is a real
// state, not a failure.
func (h *configHandler) keepProviderRoutesOnEmptyListing(config proxyConfig, provider configProvider,
	providerName, source string, generation uint64,
) bool {
	previous := h.providerRoutes(providerName)
	if len(previous) == 0 {
		return false
	}
	// A whitelist provider never serves anything it did not get from a listing,
	// so holding a previous slice back would contradict its own config.
	if providerModelListWhitelist(provider) {
		return false
	}
	h.recordProviderListingWarning(providerName, source, fmt.Sprintf(
		"listing returned no models; keeping the previous %d route(s)", len(previous)), generation)
	return true
}

func replaceProviderModels(config proxyConfig, models []effectiveRoute, providerName string, replacement []effectiveRoute) []effectiveRoute {
	byProvider := routesByProvider(models)
	byProvider[providerName] = replacement
	return flattenProviderRoutes(config, byProvider)
}

func keepStaleRoute(config proxyConfig, provider configProvider, route effectiveRoute) bool {
	if providerModelListWhitelist(provider) {
		return false
	}
	for _, model := range config.Models {
		if model.Provider != provider.Name || model.ProviderModelName != route.providerModelName || model.Protocol != route.protocol {
			continue
		}
		return !model.excluded()
	}
	return true
}

func staleRouteKey(providerName, clientModelName string) string {
	return providerName + "\x00" + clientModelName
}

func cloneStaleRoutes(routes map[string]staleRoute) map[string]staleRoute {
	copied := make(map[string]staleRoute, len(routes))
	for key, entry := range routes {
		copied[key] = entry
	}
	return copied
}

func (h *configHandler) staleRoutesSnapshot() map[string]staleRoute {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return cloneStaleRoutes(h.staleRoutes)
}

func rebindProviderRoutes(routes []effectiveRoute, config proxyConfig) []effectiveRoute {
	providers := routeProvidersByName(config)
	out := make([]effectiveRoute, len(routes))
	copy(out, routes)
	for index := range out {
		if provider, ok := providers[out[index].provider.Name]; ok {
			out[index].provider = provider
		}
	}
	return out
}

func rebindStaleRoutes(routes map[string]staleRoute, config proxyConfig) map[string]staleRoute {
	providers := routeProvidersByName(config)
	out := make(map[string]staleRoute, len(routes))
	for key, entry := range routes {
		if provider, ok := providers[entry.route.provider.Name]; ok {
			entry.route.provider = provider
		}
		out[key] = entry
	}
	return out
}

func routeProvidersByName(config proxyConfig) map[string]configProvider {
	providers := make(map[string]configProvider, len(config.Providers))
	for _, provider := range config.Providers {
		applySelectedCredential(&provider)
		providers[provider.Name] = provider
	}
	return providers
}

func staleRoutesOf(routes map[string]staleRoute) []effectiveRoute {
	out := make([]effectiveRoute, 0, len(routes))
	for _, entry := range routes {
		out = append(out, entry.route)
	}
	return out
}

// routesOfProvider narrows a route list to one provider, keeping input order.
func routesOfProvider(routes []effectiveRoute, providerName string) []effectiveRoute {
	out := make([]effectiveRoute, 0, len(routes))
	for _, route := range routes {
		if route.provider.Name == providerName {
			out = append(out, route)
		}
	}
	return out
}

// configModelsOfProvider counts the model rows the config declares for one
// provider. A provider with none depends entirely on its listing, which is the
// case the cache exists for.
func configModelsOfProvider(config proxyConfig, providerName string) []configModel {
	out := make([]configModel, 0)
	for _, model := range config.Models {
		if model.Provider != providerName || model.excluded() {
			continue
		}
		out = append(out, model)
	}
	return out
}

func cloneListingStatus(status map[string]providerListingStatus) map[string]providerListingStatus {
	copied := make(map[string]providerListingStatus, len(status))
	for key, entry := range status {
		copied[key] = entry
	}
	return copied
}

func (h *configHandler) modelOwner(model string) (string, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	provider, ok := h.modelOwners[model]
	return provider, ok
}

// unloadedProviders lists providers whose first successful listing has not
// arrived. A cold-start miss may retry these even when no owner is known yet.
func (h *configHandler) unloadedProviders() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0)
	for _, provider := range h.config.Providers {
		if h.status[provider.Name].FetchedAt.IsZero() {
			out = append(out, provider.Name)
		}
	}
	return out
}

// resolveMissingRoute implements the request-side lazy load:
//   - join the first pass if it is still running;
//   - otherwise refresh only the provider that last owned the model;
//   - for a cold-start miss with no owner, retry providers that never loaded.
func (h *configHandler) resolveMissingRoute(ctx context.Context, model string) (effectiveHandlerRoute, bool, error) {
	if !h.dynamicListing() {
		return effectiveHandlerRoute{}, false, nil
	}
	if !h.waitInitialListing(ctx) {
		if err := ctx.Err(); err != nil {
			return effectiveHandlerRoute{}, false, err
		}
		return effectiveHandlerRoute{}, false, fmt.Errorf("initial model listing did not finish")
	}
	if entry, ok := h.lookupRoute(model); ok {
		return entry, true, nil
	}

	if owner, known := h.modelOwner(model); known {
		if err := h.runProviderRefresh(ctx, owner, true); err != nil {
			return effectiveHandlerRoute{}, false, err
		}
		if entry, ok := h.lookupRoute(model); ok {
			return entry, true, nil
		}
		return effectiveHandlerRoute{}, false, nil
	}

	var lastErr error
	for _, provider := range h.unloadedProviders() {
		if err := h.runProviderRefresh(ctx, provider, true); err != nil {
			lastErr = err
			continue
		}
		if entry, ok := h.lookupRoute(model); ok {
			return entry, true, nil
		}
	}
	if lastErr != nil {
		return effectiveHandlerRoute{}, false, lastErr
	}
	return effectiveHandlerRoute{}, false, nil
}

// warmingUp reports whether the first dynamic listing pass is still running.
func (h *configHandler) warmingUp() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.warming
}

// finishWarmup clears the warm-up flag only for the config generation that
// started the pass; a reload owns the next pass.
func (h *configHandler) finishWarmup(generation uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.generation == generation {
		if h.warming {
			close(h.listingDone)
		}
		h.warming = false
	}
}

// refreshDynamicRoutes returns the final route table for callers that only
// need the completed result.
func refreshDynamicRoutes(ctx context.Context, config proxyConfig, logger *logutil.Logger) ([]effectiveRoute, map[string]providerListingStatus, error) {
	var routes []effectiveRoute
	var status map[string]providerListingStatus
	err := walkDynamicRoutes(ctx, config, logger, func(next []effectiveRoute, nextStatus map[string]providerListingStatus) error {
		routes = next
		status = nextStatus
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return routes, status, nil
}

// walkDynamicRoutes probes one provider at a time and applies the merged table
// after each probe. The listener can therefore serve a provider's models while
// a later provider is still slow or unreachable, instead of waiting for the
// whole set before publishing any of them.
func walkDynamicRoutes(ctx context.Context, config proxyConfig, logger *logutil.Logger, apply func([]effectiveRoute, map[string]providerListingStatus) error) error {
	seed, err := validateProxyConfig(config)
	if err != nil {
		return err
	}
	status := seedListingStatus(config)
	byProvider := routesByProvider(seed)
	timeout := modelListingProbeTimeout(config)
	for _, provider := range config.Providers {
		if err := ctx.Err(); err != nil {
			return err
		}
		listed, source, fetchErr := fetchProviderListing(ctx, config, provider, timeout)
		if fetchErr != nil {
			status[provider.Name] = providerListingStatus{Seed: true, Error: fetchErr.Error(), Source: source}
			if logger != nil {
				logger.Printf("model listing %s: %v; keeping seed", provider.Name, fetchErr)
			}
		} else {
			merged, mergeErr := routesForFetchedProvider(config, provider, listed, namesTakenByOthers(byProvider, provider.Name))
			if mergeErr != nil {
				status[provider.Name] = providerListingStatus{Seed: true, Error: mergeErr.Error(), Source: source}
				if logger != nil {
					logger.Printf("model listing %s: %v; keeping seed", provider.Name, mergeErr)
				}
			} else {
				combined := combineProviderRoutes(byProvider, provider.Name, merged)
				if _, err := uniqueClientNames(combined); err != nil {
					status[provider.Name] = providerListingStatus{Seed: true, Error: err.Error(), Source: source}
					if logger != nil {
						logger.Printf("model listing %s: %v; keeping seed", provider.Name, err)
					}
				} else {
					byProvider[provider.Name] = merged
					status[provider.Name] = providerListingStatus{FetchedAt: time.Now(), Source: source}
				}
			}
		}

		// Hand the apply callback its own status map: the next provider mutates
		// the live map, and the applied snapshot must stay stable.
		statusSnapshot := make(map[string]providerListingStatus, len(status))
		for name, state := range status {
			statusSnapshot[name] = state
		}
		if err := apply(flattenProviderRoutes(config, byProvider), statusSnapshot); err != nil {
			return err
		}
	}
	return nil
}

func routesByProvider(routes []effectiveRoute) map[string][]effectiveRoute {
	out := make(map[string][]effectiveRoute)
	for _, route := range routes {
		out[route.provider.Name] = append(out[route.provider.Name], route)
	}
	return out
}

func combineProviderRoutes(byProvider map[string][]effectiveRoute, name string, replacement []effectiveRoute) []effectiveRoute {
	combined := make([]effectiveRoute, 0)
	for provider, routes := range byProvider {
		if provider == name {
			continue
		}
		combined = append(combined, routes...)
	}
	return append(combined, replacement...)
}

func flattenProviderRoutes(config proxyConfig, byProvider map[string][]effectiveRoute) []effectiveRoute {
	var routes []effectiveRoute
	for _, provider := range config.Providers {
		routes = append(routes, byProvider[provider.Name]...)
	}
	return routes
}

func uniqueClientNames(routes []effectiveRoute) (map[string]string, error) {
	seen := make(map[string]string, len(routes))
	for _, route := range routes {
		if previous, exists := seen[route.clientModelName]; exists {
			return nil, fmt.Errorf("duplicate clientModelName %q (already resolved by %s)", route.clientModelName, previous)
		}
		seen[route.clientModelName] = route.provider.Name + "/" + route.providerModelName
	}
	return seen, nil
}

func fetchProviderListing(ctx context.Context, config proxyConfig, provider configProvider, timeout time.Duration) ([]listingEntry, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch provider.Kind {
	case "http-proxy":
		return fetchHTTPListing(ctx, provider)
	case "commandcode":
		entries := make([]listingEntry, 0, len(commandcode.Catalog))
		for _, model := range commandcode.Catalog {
			entry := listingEntry{ID: model.ID, Name: model.Name}
			if model.ContextWindow > 0 {
				window := int(model.ContextWindow)
				entry.ContextWindow = &window
			}
			entries = append(entries, entry)
		}
		return entries, "compiled commandcode catalog", nil
	case "codex", "grok":
		source, err := loadCatalogSource(config, provider.Kind)
		if err != nil {
			return nil, "", err
		}
		entries := make([]listingEntry, 0, len(source.Models))
		for _, model := range source.Models {
			if model.Hidden || model.ID == "" {
				continue
			}
			entry := listingEntry{ID: model.ID, Name: model.Name, Hidden: model.Hidden}
			if model.ContextWindow > 0 {
				window := model.ContextWindow
				entry.ContextWindow = &window
			}
			if model.Reasoning != nil {
				entry.Reasoning = model.Reasoning
			}
			entries = append(entries, entry)
		}
		return entries, source.Path, nil
	default:
		return nil, "", fmt.Errorf("unsupported provider kind %q", provider.Kind)
	}
}

func fetchHTTPListing(ctx context.Context, provider configProvider) ([]listingEntry, string, error) {
	endpoint, err := httpProxyModelURL(provider)
	if err != nil {
		return nil, "", err
	}
	// refresh=true: this is the listing refresh, whose cadence the operator set
	// with modelListing.refreshInterval. Letting the editor's short-lived catalog
	// cache answer here would silently override that cadence.
	//
	// wait=true is what stops a probe that overlaps another from being reported
	// to the refresh as a provider error.
	catalog, err := loadHTTPProxyCatalog(ctx, provider, true, true)
	if err != nil {
		return nil, endpoint, err
	}
	entries := make([]listingEntry, 0, len(catalog.Models))
	for _, model := range catalog.Models {
		entry := listingEntry{ID: model.ID, Name: firstNonEmpty(model.DisplayName, model.Name)}
		if window := firstPositive(model.ContextWindow, model.ContextLength); window > 0 {
			entry.ContextWindow = &window
		}
		if tokens := firstPositive(model.MaxOutputTokens, model.MaxTokens); tokens > 0 {
			entry.MaxTokens = &tokens
		}
		entry.Reasoning = httpProxyModelReasoning(model)
		entries = append(entries, entry)
	}
	return entries, endpoint, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func firstPositive(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func namesTakenByOthers(byProvider map[string][]effectiveRoute, name string) map[string]string {
	taken := map[string]string{}
	for provider, routes := range byProvider {
		if provider == name {
			continue
		}
		for _, route := range routes {
			taken[route.clientModelName] = route.provider.Name
		}
	}
	return taken
}

func disambiguateListingNames(taken map[string]string, models []configModel) error {
	for i := range models {
		model := &models[i]
		explicit := model.ClientModelName != ""
		name := model.ClientModelName
		if name == "" {
			name = model.ProviderModelName
		}
		if owner, exists := taken[name]; exists && owner != model.Provider {
			if explicit {
				return fmt.Errorf("duplicate clientModelName %q", name)
			}
			name = model.Provider + "/" + model.ProviderModelName
			if owner, exists := taken[name]; exists && owner != model.Provider {
				return fmt.Errorf("duplicate clientModelName %q", name)
			}
			model.ClientModelName = name
		}
		taken[name] = model.Provider
	}
	return nil
}

func routesForFetchedProvider(config proxyConfig, provider configProvider, listed []listingEntry, taken map[string]string) ([]effectiveRoute, error) {
	protocol := providerListingProtocol(provider)
	if protocol == "" {
		return nil, fmt.Errorf("provider %q has no protocol", provider.Name)
	}
	overlays := make(map[string]configModel)
	for _, model := range config.Models {
		if model.Provider != provider.Name {
			continue
		}
		overlays[modelTriple(model.Protocol, model.Provider, model.ProviderModelName)] = model
	}
	generated := make([]configModel, 0, len(listed)+len(overlays))
	seen := make(map[string]bool)
	for _, entry := range listed {
		if entry.ID == "" || entry.Hidden {
			continue
		}
		key := modelTriple(protocol, provider.Name, entry.ID)
		seen[key] = true
		overlay, ok := overlays[key]
		if ok && overlay.excluded() {
			continue
		}
		if !ok && providerModelListWhitelist(provider) {
			continue
		}
		model := listingConfigModel(provider, protocol, entry)
		if ok {
			model = applyModelOverlay(model, overlay)
		}
		generated = append(generated, model)
	}
	for _, model := range config.Models {
		if model.Provider != provider.Name || model.excluded() {
			continue
		}
		if seen[modelTriple(model.Protocol, model.Provider, model.ProviderModelName)] {
			continue
		}
		generated = append(generated, model)
	}
	if err := disambiguateListingNames(taken, generated); err != nil {
		return nil, err
	}
	return modelsToRoutes(config, generated)
}

func defaultListingReasoning() *configReasoning {
	mapping := map[string]*string{}
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		value := effort
		mapping[effort] = &value
	}
	return &configReasoning{DefaultEffort: "high", EffortsMapping: mapping}
}

func listingConfigModel(provider configProvider, protocol string, entry listingEntry) configModel {
	reasoning := entry.Reasoning
	if reasoning == nil {
		reasoning = defaultListingReasoning()
	}
	model := configModel{
		Protocol:          protocol,
		Provider:          provider.Name,
		ProviderModelName: entry.ID,
		DisplayName:       entry.Name,
		Inputs:            []configInput{{Type: "text"}, {Type: "image"}},
		ContextWindow:     entry.ContextWindow,
		MaxTokens:         entry.MaxTokens,
		Reasoning:         reasoning,
	}
	return model
}

func applyModelOverlay(base, overlay configModel) configModel {
	out := base
	if overlay.ClientModelName != "" {
		out.ClientModelName = overlay.ClientModelName
	}
	if overlay.DisplayName != "" {
		out.DisplayName = overlay.DisplayName
	}
	if overlay.ProtocolAdapter != "" {
		out.ProtocolAdapter = overlay.ProtocolAdapter
	}
	if overlay.BaseInstructions != "" {
		out.BaseInstructions = overlay.BaseInstructions
	}
	if overlay.Inputs != nil {
		out.Inputs = overlay.Inputs
	}
	if overlay.ContextWindow != nil {
		out.ContextWindow = overlay.ContextWindow
	}
	if overlay.MaxTokens != nil {
		out.MaxTokens = overlay.MaxTokens
	}
	if overlay.Compat != nil {
		out.Compat = overlay.Compat
	}
	if overlay.Reasoning != nil {
		out.Reasoning = overlay.Reasoning
	}
	if overlay.NoImage != nil {
		out.NoImage = overlay.NoImage
	}
	if overlay.AdjustUsageForDSH != nil {
		out.AdjustUsageForDSH = overlay.AdjustUsageForDSH
	}
	if overlay.FeedToGrokCli != nil {
		out.FeedToGrokCli = overlay.FeedToGrokCli
	}
	if overlay.EffortMapping != nil {
		out.EffortMapping = overlay.EffortMapping
	}
	if overlay.Variants != nil {
		out.Variants = overlay.Variants
	}
	return out
}

func modelsToRoutes(config proxyConfig, models []configModel) ([]effectiveRoute, error) {
	copy := config
	copy.Models = models
	copy.ModelListing = &configModelListing{Mode: modelListingModeDynamic}
	return validateProxyConfig(copy)
}

const modelListingHelp = `
Usage: llm-proxy model-listing --config FILE
       llm-proxy model-listing refresh --config FILE
       llm-proxy --config FILE model-listing
       llm-proxy --config FILE model-listing refresh

Print the current model listing, or probe providers once.

Options:
  --config FILE       configuration file
  --provider NAME     limit output or refresh to one provider
  --json              print JSON instead of a table
  -h, --help          show this help
`

func handleModelListing(path string, args []string) error {
	refresh := false
	if len(args) > 0 && args[0] == "refresh" {
		refresh = true
		args = args[1:]
	}
	var provider string
	var asJSON bool
	args, err := flags.String("--config", &path).String("--provider", &provider).Bool("--json", &asJSON).Help("-h,--help", modelListingHelp).Parse(args)
	if err != nil {
		return err
	}
	if len(args) > 0 {
		return fmt.Errorf("unrecognized extra args: %s", strings.Join(args, " "))
	}
	if path == "" {
		return fmt.Errorf("model-listing requires --config FILE")
	}
	config, routes, err := loadProxyConfig(path)
	if err != nil {
		return fmt.Errorf("load --config: %w", err)
	}
	dynamic, _ := modelListingDynamic(config)
	status := seedListingStatus(config)
	if refresh {
		if !dynamic {
			return fmt.Errorf("model-listing refresh requires modelListing.mode=dynamic")
		}
		var logger *logutil.Logger
		routes, status, err = refreshDynamicRoutes(context.Background(), config, logger)
		if err != nil {
			return err
		}
	}
	if provider != "" {
		routes = filterRoutesByProvider(routes, provider)
		filtered := make(map[string]providerListingStatus)
		if row, ok := status[provider]; ok {
			filtered[provider] = row
		} else {
			return fmt.Errorf("unknown provider %q", provider)
		}
		status = filtered
	}
	if asJSON {
		return encodeListingJSON(os.Stdout, routes)
	}
	printListingTable(os.Stdout, config, routes, status)
	if refresh {
		failed := 0
		for _, provider := range config.Providers {
			row, ok := status[provider.Name]
			if !ok || row.Error == "" {
				continue
			}
			failed++
			fmt.Fprintf(os.Stderr, "warning: %s: %s\n", provider.Name, row.Error)
		}
		if failed > 0 && failed == len(status) && len(routes) == 0 {
			return fmt.Errorf("every provider failed and the current table is empty")
		}
	}
	return nil
}

func filterRoutesByProvider(routes []effectiveRoute, name string) []effectiveRoute {
	filtered := make([]effectiveRoute, 0, len(routes))
	for _, route := range routes {
		if route.provider.Name == name {
			filtered = append(filtered, route)
		}
	}
	return filtered
}

func encodeListingJSON(w io.Writer, routes []effectiveRoute) error {
	data := make([]map[string]any, 0, len(routes))
	for _, route := range routes {
		data = append(data, openAIModelObject(route))
	}
	return json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

func printListingTable(w io.Writer, config proxyConfig, routes []effectiveRoute, status map[string]providerListingStatus) {
	counts := make(map[string]int)
	for _, route := range routes {
		counts[route.provider.Name]++
	}
	fmt.Fprintf(w, "%-16s %-12s %-22s %6s %-12s %s\n", "provider", "kind", "protocol", "models", "age", "status")
	for _, provider := range config.Providers {
		row, ok := status[provider.Name]
		if !ok {
			continue
		}
		age := "seed"
		state := "ok"
		if row.Error != "" {
			state = "warning: " + row.Error
		} else if !row.Seed && !row.FetchedAt.IsZero() {
			age = time.Since(row.FetchedAt).Truncate(time.Second).String()
		}
		fmt.Fprintf(w, "%-16s %-12s %-22s %6d %-12s %s\n", provider.Name, provider.Kind, providerListingProtocol(provider), counts[provider.Name], age, state)
	}
}
