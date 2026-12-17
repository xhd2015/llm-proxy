package openai

import (
	"fmt"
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
	budget, err := statsBudgetFor(h.config)
	if err != nil {
		return stats.Board{}, err
	}
	return stats.Aggregate(stats.AggregateOptions{
		Dir:     h.statsDir(),
		Window:  parsedWindow,
		GroupBy: parsedGroup,
		Runner:  strings.TrimSpace(runner),
		Budget:  budget,
	})
}

// statsBudgetFor reads the health yardstick from a config.
//
// The config layer already refuses a nonsensical threshold, so an error here
// only means the value reached this process through a path that skipped
// validation. Returning it rather than falling back keeps a bad threshold
// visible instead of quietly judging the day against something else.
func statsBudgetFor(config proxyConfig) (stats.Budget, error) {
	if config.Stats == nil || config.Stats.Health == nil {
		return stats.Budget{}, nil
	}
	health := config.Stats.Health
	if health.WaitMs > 0 && health.WaitMs < 1000 {
		return stats.Budget{}, fmt.Errorf("stats.health.waitMs: must be at least 1000 (milliseconds); got %d", health.WaitMs)
	}
	if health.MinCoverage < 0 || health.MinCoverage > 100 {
		return stats.Budget{}, fmt.Errorf("stats.health.minCoverage: must be between 0 and 100; got %v", health.MinCoverage)
	}
	if health.MinRate < 0 || health.WaitMs < 0 {
		return stats.Budget{}, fmt.Errorf("stats.health: thresholds must not be negative")
	}
	return stats.Budget{
		WaitMs:      health.WaitMs,
		MinRate:     health.MinRate,
		MinCoverage: health.MinCoverage,
	}, nil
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
	budget, err := statsBudgetFor(config)
	if err != nil {
		writeConfigWebJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return true
	}
	board, err := stats.Aggregate(stats.AggregateOptions{
		Dir:     statsDirFor(config),
		Window:  parsedWindow,
		GroupBy: parsedGroup,
		Runner:  strings.TrimSpace(runner),
		Budget:  budget,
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
