package openai

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigWebAssetAllowlistCoversEveryModule is the guard for a failure that
// is otherwise silent in the browser.
//
// The page's modules are imported as ES modules, so a missing one does not
// degrade the page gracefully: the import fails, app.js never runs, and the
// document sits on "Connecting…" with an empty editor. Nothing in the server
// logs it either, because the request that fails is an ordinary 404 for an
// asset the page asked for after the HTML arrived.
//
// Reading the directory means a new module is covered the moment it is added,
// rather than when someone remembers to extend a list in two places.
func TestConfigWebAssetAllowlistCoversEveryModule(t *testing.T) {
	entries, err := os.ReadDir("config_web")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".mjs") {
			continue
		}
		checked++
		path := "/" + name
		if !configWebAssetAllowed(path) {
			t.Errorf("config_web/%s is served to the page but configWebAssetAllowed(%q) = false; "+
				"the module would 404 and every import that reaches it would fail silently", name, path)
		}
	}
	if checked == 0 {
		t.Fatal("no .mjs files found beside config_web.go; the guard would pass without checking anything")
	}
}

// TestConfigWebStatsHealthModuleIsServed proves the health module reaches the
// browser through the real HTTP surface, not only through the predicate.
func TestConfigWebStatsHealthModuleIsServed(t *testing.T) {
	const listen = "127.0.0.1:8890"
	handler, _ := newMountedTestHandler(t, listen)

	response := getWeb(handler, "/web/stats-health.mjs", listen)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /web/stats-health.mjs = %d, want 200; the health strip would not load", response.Code)
	}
	body := response.Body.String()
	// The export the panel imports; if it is renamed the import fails at
	// runtime, which no Go test would otherwise notice.
	if !strings.Contains(body, "export function renderHealthStrip") {
		t.Fatalf("/web/stats-health.mjs does not export renderHealthStrip")
	}
	if !strings.Contains(body, "export function sparklineSegments") {
		t.Fatalf("/web/stats-health.mjs does not export sparklineSegments")
	}
}

// TestConfigWebStatsDocumentCarriesTheHealthCard checks the markup the panel
// fills. A missing container would leave the strip unrendered while every unit
// test still passed, because those tests never touch the document.
func TestConfigWebStatsDocumentCarriesTheHealthCard(t *testing.T) {
	const listen = "127.0.0.1:8890"
	handler, _ := newMountedTestHandler(t, listen)

	page := getWeb(handler, "/web/stats", listen)
	body := page.Body.String()
	for _, id := range []string{"stats-health-card", "stats-health-rows", "stats-health-summary"} {
		if !strings.Contains(body, `id="`+id+`"`) {
			t.Fatalf("/web/stats has no #%s container; the health strip would have nowhere to render", id)
		}
	}
	// The card starts hidden: a board written before the field existed carries
	// no providerHealth, and an empty frame would read as "all providers fine".
	if !strings.Contains(body, `id="stats-health-card" hidden`) {
		t.Fatalf("#stats-health-card does not start hidden")
	}
}

// TestConfigWebHealthModuleIsEmbedded proves the file is in the binary, not
// merely on disk. The embed directive covers config_web, but a build tag or a
// moved file could leave it out and the 404 would look identical.
func TestConfigWebHealthModuleIsEmbedded(t *testing.T) {
	data, err := configWebAssets.ReadFile(filepath.Join("config_web", "stats-health.mjs"))
	if err != nil {
		t.Fatalf("stats-health.mjs is not embedded: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("stats-health.mjs embedded but empty")
	}
}
