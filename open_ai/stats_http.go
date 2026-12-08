package openai

import (
	"net/http"
	"strings"

	"github.com/xhd2015/llm-proxy/stats"
)

// statsWindowParam, statsGroupParam, and statsRunnerParam name the dashboard's
// three query controls. Unknown values are refused rather than silently
// defaulted, so a typo in a deep link is visible.
const (
	statsWindowParam = "window"
	statsGroupParam  = "groupBy"
	statsRunnerParam = "runner"
)

// serveStats answers GET /_llmproxy/stats: the dashboard payload aggregated
// from the jsonl files. It is read-only, so it needs no mutation guard; it is
// still loopback-only by virtue of the proxy's listen address, and a browser on
// another site cannot read the response because the JSON has no CORS headers.
func (h *configHandler) serveStats(w http.ResponseWriter, r *http.Request) {
	if !adminMethod(w, r, http.MethodGet) {
		return
	}
	board, err := h.statsBoard(r.URL.Query().Get(statsWindowParam), r.URL.Query().Get(statsGroupParam), r.URL.Query().Get(statsRunnerParam))
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAdminJSON(w, http.StatusOK, board)
}

// statsBoard aggregates the dashboard payload with validated parameters.
func (h *configHandler) statsBoard(window, groupBy, runner string) (stats.Board, error) {
	parsedWindow, err := stats.ParseWindow(window)
	if err != nil {
		return stats.Board{}, err
	}
	parsedGroup, err := stats.ParseGroupBy(groupBy)
	if err != nil {
		return stats.Board{}, err
	}
	return stats.Aggregate(stats.AggregateOptions{
		Dir:     h.statsDir(),
		Window:  parsedWindow,
		GroupBy: parsedGroup,
		Runner:  strings.TrimSpace(runner),
	})
}

// statsDir reports the directory this proxy reads and writes.
func (h *configHandler) statsDir() string { return statsDirFor(h.config) }

// statsDirFor resolves the stats directory from a config. It ignores
// stats.enabled: a viewer opened next to a proxy that has stats switched off
// should still be able to read what an earlier run wrote.
func statsDirFor(config proxyConfig) string {
	if config.Stats != nil {
		if dir := strings.TrimSpace(config.Stats.Dir); dir != "" {
			return dir
		}
	}
	return stats.DefaultDir
}

// handleConfigWebStats answers the editor's POST /api/stats.
//
// The editor is a separate process from the proxy, so it derives the stats
// directory from the on-disk config rather than from the draft: a dashboard
// describes the running proxy, not an unsaved edit.
func handleConfigWebStats(w http.ResponseWriter, r *http.Request, store *configWebStore, window, groupBy, runner string) bool {
	if r.URL.Path != "/api/stats" {
		return false
	}
	text, _, err := store.read()
	if err != nil {
		writeConfigWebJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return true
	}
	config, _, _ := inspectProxyConfigBytes([]byte(text))
	parsedWindow, err := stats.ParseWindow(window)
	if err != nil {
		writeConfigWebJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return true
	}
	parsedGroup, err := stats.ParseGroupBy(groupBy)
	if err != nil {
		writeConfigWebJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return true
	}
	board, err := stats.Aggregate(stats.AggregateOptions{
		Dir:     statsDirFor(config),
		Window:  parsedWindow,
		GroupBy: parsedGroup,
		Runner:  strings.TrimSpace(runner),
	})
	if err != nil {
		writeConfigWebJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return true
	}
	writeConfigWebJSON(w, http.StatusOK, board)
	return true
}

// Close releases the stats sink, so a stopped proxy flushes its last events.
func (h *configHandler) closeStats() {
	_ = h.Close()
}
