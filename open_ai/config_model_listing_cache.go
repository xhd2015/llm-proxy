package openai

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	logutil "github.com/xhd2015/llm-proxy/log"
)

// listingCacheVersion bumps when the persisted shape changes. A cache written by
// another version is ignored rather than migrated: it is only ever a fallback,
// so discarding it costs one probe and cannot serve a wrong route.
const listingCacheVersion = 1

// DefaultListingCacheDir is where last-known-good listings live when the config
// names no directory. It sits beside stats/ under the same runtime state root,
// because a listing cache is a runtime artifact and not configuration.
const DefaultListingCacheDir = "~/.llm-proxy/listing-cache"

// listingCacheRoot is DefaultListingCacheDir behind a variable so a test binary
// can redirect it. A test that leaves it alone would write into the operator's
// real cache and let one test's rows leak into the next.
var listingCacheRoot = DefaultListingCacheDir

// listingCacheEntry is one provider's last listing that a probe actually
// confirmed. Models is the upstream shape, not a route: a route carries the
// provider's protocol, baseUrl and credential, so caching one would pin a stale
// provider definition and produce routes that answer on the wrong wire after a
// config edit. Rebuilding routes from the upstream rows on load keeps the cache
// valid across any provider change that leaves the upstream itself alone.
type listingCacheEntry struct {
	Version   int            `json:"version"`
	Provider  string         `json:"provider"`
	Source    string         `json:"source"`
	FetchedAt time.Time      `json:"fetchedAt"`
	Models    []listingEntry `json:"models"`
}

// listingCache persists the last known-good listing per provider.
//
// It exists because a failed probe had nothing to fall back to when a provider
// declares no static models: the seed carried none of its rows, so the first
// probe that timed out left the provider with zero routes and nothing to say
// why. A cache also survives a restart, which the in-memory route table does
// not — that is the case that made a gateway's models appear only after the
// first successful probe of a new process.
type listingCache struct {
	// dir is resolved once at construction. Empty disables persistence, which is
	// what an embedded host with no writable data directory gets.
	dir string
	// logf reports a save failure. A cache that cannot be written is not fatal:
	// the probe still worked and the routes are still installed.
	logf func(format string, args ...any)
}

func newListingCache(dir string, logf func(string, ...any)) *listingCache {
	resolved := strings.TrimSpace(dir)
	if resolved == "" {
		resolved = listingCacheRoot
	}
	if expanded, err := expandListingCachePath(resolved); err == nil {
		resolved = expanded
	} else {
		resolved = ""
	}
	return &listingCache{dir: resolved, logf: logf}
}

func expandListingCachePath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
	}
	return path, nil
}

// path names one provider's cache file. The provider name is escaped because it
// comes from the config and a name with a path separator would otherwise write
// outside the cache directory.
func (c *listingCache) path(provider string) string {
	return filepath.Join(c.dir, escapeListingCacheName(provider)+".json")
}

func escapeListingCacheName(name string) string {
	replacer := strings.NewReplacer("/", "%2F", "\\", "%5C", string(os.PathSeparator), "%2F", "..", "%2E%2E")
	return replacer.Replace(strings.TrimSpace(name))
}

// load returns a provider's cached listing, or false when there is no usable
// one. Every failure mode here — missing file, unreadable file, malformed JSON,
// another version — is the same answer: no cache, so the caller falls back to
// whatever the probe returned.
func (c *listingCache) load(provider string) (listingCacheEntry, bool) {
	if c == nil || c.dir == "" {
		return listingCacheEntry{}, false
	}
	body, err := os.ReadFile(c.path(provider))
	if err != nil {
		return listingCacheEntry{}, false
	}
	var entry listingCacheEntry
	if err := json.Unmarshal(body, &entry); err != nil {
		return listingCacheEntry{}, false
	}
	if entry.Version != listingCacheVersion || entry.Provider != provider || len(entry.Models) == 0 {
		return listingCacheEntry{}, false
	}
	return entry, true
}

// save writes one provider's listing atomically: a reader either sees the
// previous file or the new one, never a half-written document.
func (c *listingCache) save(entry listingCacheEntry) error {
	if c == nil || c.dir == "" {
		return nil
	}
	if entry.Provider == "" || len(entry.Models) == 0 {
		return nil
	}
	entry.Version = listingCacheVersion
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return fmt.Errorf("create listing cache dir: %w", err)
	}
	tmp, err := os.CreateTemp(c.dir, ".listing-*.tmp")
	if err != nil {
		return fmt.Errorf("create listing cache file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	encoder := json.NewEncoder(tmp)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(entry); err != nil {
		tmp.Close()
		return fmt.Errorf("encode listing cache: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close listing cache file: %w", err)
	}
	if err := os.Rename(tmpName, c.path(entry.Provider)); err != nil {
		return fmt.Errorf("install listing cache: %w", err)
	}
	return nil
}

// saveQuietly is the call site used inside a probe: a cache write must never
// turn a successful refresh into a reported failure.
func (c *listingCache) saveQuietly(entry listingCacheEntry) {
	if err := c.save(entry); err != nil && c != nil && c.logf != nil {
		c.logf("listing cache %s: %v", entry.Provider, err)
	}
}

// listingCacheDir resolves the configured cache directory.
func listingCacheDir(config proxyConfig) string {
	if config.ModelListing != nil {
		if dir := strings.TrimSpace(config.ModelListing.CacheDir); dir != "" {
			return dir
		}
	}
	return listingCacheRoot
}

// handlerLogf adapts a nil-able logger into the plain function the cache wants,
// so a handler built without a logger still starts.
func handlerLogf(logger *logutil.Logger) func(string, ...any) {
	if logger == nil {
		return nil
	}
	return func(format string, args ...any) { logger.Printf(format, args...) }
}
