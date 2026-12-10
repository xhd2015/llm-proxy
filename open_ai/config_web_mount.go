package openai

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
)

// The running proxy serves the config editor, so the editor no longer needs a
// second process and a second port. The same embedded assets back both entry
// points: a standalone `llm-proxy web` serves them at "/", and a proxy serves
// them under WebPrefix. Every asset reference inside is relative, which is what
// lets one copy of the files work at two mount points.
const (
	// WebPrefix is the proxy path that hosts the browser editor.
	WebPrefix = "/web"
	// WebStatsPath is the read-only stats board inside the editor.
	WebStatsPath = WebPrefix + "/stats"
)

// webMount carries the editor's lazily built handler.
//
// The store is created on first use, not at startup: a proxy that is serving
// models must not refuse to start because the config file it was given cannot
// be read as an editor document. The error is cached with the handler, so a
// broken config reports the same failure on every request instead of retrying
// the filesystem on each one.
type webMount struct {
	once    sync.Once
	handler http.Handler
	err     error
}

// webHandler builds the editor handler for this proxy, or reports why it
// cannot. A proxy without a config path has nothing to edit.
func (h *configHandler) webHandler() (http.Handler, error) {
	if strings.TrimSpace(h.configPath) == "" {
		return nil, errNoEditableConfig
	}
	h.web.once.Do(func() {
		store, err := newConfigWebStore(h.configPath)
		if err != nil {
			h.web.err = fmt.Errorf("open %s: %w", h.configPath, err)
			return
		}
		h.web.handler = newConfigWebHandler(store, h.config.Listen)
	})
	return h.web.handler, h.web.err
}

var errNoEditableConfig = fmt.Errorf("this proxy was not started with a config file to edit")

// serveWeb handles everything under WebPrefix and reports whether it did.
//
// The editor writes config.json and runner files, so it is served only when the
// proxy listens on loopback: the same proxy can be bound to 0.0.0.0 for a LAN,
// and handing that address a config writer would be a remote write primitive on
// an unauthenticated port.
func (h *configHandler) serveWeb(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	if path != WebPrefix && !strings.HasPrefix(path, WebPrefix+"/") {
		return false
	}
	if !listenIsLoopback(h.config.Listen) {
		http.Error(w, fmt.Sprintf("the web UI is disabled because listen %s is not loopback; bind 127.0.0.1 or run `llm-proxy web --config FILE`", h.config.Listen), http.StatusForbidden)
		return true
	}
	// "/web" is a directory, and every relative asset reference inside the page
	// depends on that trailing slash.
	if path == WebPrefix {
		http.Redirect(w, r, WebPrefix+"/", http.StatusMovedPermanently)
		return true
	}
	// The board's URL is a document, not a directory: its assets resolve
	// against /web/. A trailing slash would make every "./style.css" resolve
	// under /web/stats/ and 404, so normalise it away and keep the query.
	if path == WebStatsPath+"/" {
		target := WebStatsPath
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return true
	}
	if path == WebStatsPath {
		h.serveWebStatsDocument(w, r)
		return true
	}
	handler, err := h.webHandler()
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return true
	}
	http.StripPrefix(WebPrefix, handler).ServeHTTP(w, r)
	return true
}

// serveWebStatsDocument serves the editor page in read-only stats mode: the
// same document with the editor shell switched off, so the stats markup is
// defined once and cannot drift between the two screens.
func (h *configHandler) serveWebStatsDocument(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	document, err := configWebStatsDocument()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", configWebCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(document)
}

// listenIsLoopback reports whether an address is reachable only from this
// machine. An empty host ("":8890) and the wildcard addresses listen on every
// interface, so they are not loopback.
func listenIsLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return false
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
