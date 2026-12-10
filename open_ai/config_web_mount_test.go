package openai

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newMountedTestHandler builds a proxy handler whose config file is a real temp file,
// plus the path to it. The routes are empty: /web does not depend on them.
func newMountedTestHandler(t *testing.T, listen string) (*configHandler, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"listen":"`+listen+`","providers":[],"models":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := newConfigHandler(proxyConfig{Listen: listen}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.configPath = path
	t.Cleanup(handler.closeStats)
	return handler, path
}

// getWeb issues a same-origin request against the mounted editor.
func getWeb(handler http.Handler, target, host string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.Host = host
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// The editor lives on the proxy's own port now, so /web must be the editor and
// the bare prefix must redirect: every relative asset in the page resolves
// against a directory URL.
func TestConfigWebMountedAtProxy(t *testing.T) {
	const listen = "127.0.0.1:8890"
	handler, path := newMountedTestHandler(t, listen)

	redirect := getWeb(handler, "/web", listen)
	if redirect.Code != http.StatusMovedPermanently || redirect.Header().Get("Location") != "/web/" {
		t.Fatalf("GET /web = %d %q, want 301 to /web/", redirect.Code, redirect.Header().Get("Location"))
	}

	page := getWeb(handler, "/web/", listen)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /web/ = %d, want 200", page.Code)
	}
	if got := page.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("content type = %q, want text/html", got)
	}
	body := page.Body.String()
	if !strings.Contains(body, `href="./style.css"`) {
		t.Fatalf("page does not load its stylesheet relatively; the mount point would break")
	}
	if strings.Contains(body, `data-mode="stats"`) {
		t.Fatalf("the editor document was served in stats mode")
	}

	// The store must open the config the proxy was started with, and the API the
	// page reads must report it. The page itself fills the path in from here.
	config := getWeb(handler, "/web/api/config", listen)
	if config.Code != http.StatusOK {
		t.Fatalf("GET /web/api/config = %d, want 200", config.Code)
	}
	if !strings.Contains(config.Body.String(), path) {
		t.Fatalf("/web/api/config does not name %s: %s", path, config.Body.String())
	}

	for _, asset := range []string{"/web/style.css", "/web/app.js", "/web/asset-base.mjs", "/web/stats-timeline.mjs", "/web/vs/editor/editor.main.js"} {
		response := getWeb(handler, asset, listen)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200; StripPrefix or the allowlist is wrong", asset, response.Code)
		}
	}
}

// /web/stats is the read-only board: the same document, marked so the editor
// shell stays out of it.
func TestConfigWebStatsDocument(t *testing.T) {
	const listen = "127.0.0.1:8890"
	handler, _ := newMountedTestHandler(t, listen)

	page := getWeb(handler, "/web/stats", listen)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /web/stats = %d, want 200", page.Code)
	}
	body := page.Body.String()
	if !strings.Contains(body, `data-mode="stats"`) {
		t.Fatalf("/web/stats was served without the stats marker: the editor shell would render")
	}
	// Relative references are what keep /web/stats, which has no trailing slash,
	// pointing at /web/.
	if !strings.Contains(body, `src="./app.js"`) {
		t.Fatalf("/web/stats does not load app.js relatively")
	}

	// A trailing slash makes every "./app.js" resolve under /web/stats/ and 404,
	// so the directory form must redirect to the document, query included.
	trailing := getWeb(handler, "/web/stats/?window=7d", listen)
	if trailing.Code != http.StatusMovedPermanently {
		t.Fatalf("GET /web/stats/ = %d, want 301", trailing.Code)
	}
	if got := trailing.Header().Get("Location"); got != "/web/stats?window=7d" {
		t.Fatalf("Location = %q, want the document URL with its query kept", got)
	}

	// A stats board is read-only by construction.
	post := httptest.NewRequest(http.MethodPost, "/web/stats", nil)
	post.Host = listen
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, post)
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /web/stats = %d, want 405", recorder.Code)
	}
}

// The editor writes config.json and runner files, so it must not be served on
// an address other machines can reach.
func TestConfigWebRefusedOffLoopback(t *testing.T) {
	for _, listen := range []string{"0.0.0.0:8890", "192.168.1.10:8890", ":8890", "[::]:8890"} {
		handler, _ := newMountedTestHandler(t, listen)
		for _, target := range []string{"/web", "/web/", "/web/stats", "/web/api/config"} {
			response := getWeb(handler, target, listen)
			if response.Code != http.StatusForbidden {
				t.Fatalf("listen %s: GET %s = %d, want 403", listen, target, response.Code)
			}
		}
	}
}

func TestListenIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8890": true,
		"127.0.0.1:0":    true,
		"localhost:8890": true,
		"[::1]:8890":     true,
		"0.0.0.0:8890":   false,
		"[::]:8890":      false,
		":8890":          false,
		"192.168.1.10:1": false,
		"":               false,
		"nonsense":       false,
	}
	for listen, want := range cases {
		if got := listenIsLoopback(listen); got != want {
			t.Fatalf("listenIsLoopback(%q) = %v, want %v", listen, got, want)
		}
	}
}

// Mounting must not weaken the editor's own guards: a traversal attempt and a
// cross-site API call are refused through the prefix exactly as they are at "/".
func TestConfigWebMountedKeepsItsGuards(t *testing.T) {
	const listen = "127.0.0.1:8890"
	handler, _ := newMountedTestHandler(t, listen)

	if response := getWeb(handler, "/web/vs/../app.js", listen); response.Code != http.StatusNotFound {
		t.Fatalf("escape = %d, want 404", response.Code)
	}
	if response := getWeb(handler, "/config.json", listen); response.Code != http.StatusNotFound {
		t.Fatalf("config.json outside /web = %d, want 404", response.Code)
	}

	// A Host that is not this server is refused before anything is served.
	if response := getWeb(handler, "/web/", "evil.example.com"); response.Code != http.StatusForbidden {
		t.Fatalf("foreign host = %d, want 403", response.Code)
	}

	// A cross-site write is refused by the editor's own Fetch Metadata check.
	request := httptest.NewRequest(http.MethodPost, "/web/api/save", strings.NewReader(`{"text":"{}","revision":""}`))
	request.Host = listen
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("cross-site save = %d, want 403", recorder.Code)
	}
}

// A proxy started without a config file has no editor to serve, and must say so
// rather than 500 or serve another file.
func TestConfigWebWithoutConfigPath(t *testing.T) {
	handler, err := newConfigHandler(proxyConfig{Listen: "127.0.0.1:8890"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(handler.closeStats)
	if response := getWeb(handler, "/web/", "127.0.0.1:8890"); response.Code != http.StatusNotFound {
		t.Fatalf("GET /web/ without a config = %d, want 404", response.Code)
	}
}

// The proxy's own surfaces must keep working with the editor mounted.
func TestConfigWebMountedLeavesProxyRoutesAlone(t *testing.T) {
	const listen = "127.0.0.1:8890"
	handler, _ := newMountedTestHandler(t, listen)

	if response := getWeb(handler, "/_llmproxy/status", listen); response.Code != http.StatusOK {
		t.Fatalf("GET /_llmproxy/status = %d, want 200", response.Code)
	}
	// An unconfigured model is a 404 from the proxy, not from the editor.
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"absent"}`))
	request.Host = listen
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("POST /v1/responses = %d, want 404", recorder.Code)
	}
	if strings.Contains(recorder.Body.String(), "web") {
		t.Fatalf("the proxy route answered from the editor: %s", recorder.Body.String())
	}
}
