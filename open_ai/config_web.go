package openai

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/xhd2015/dot-pkgs/go-pkgs/shell/open"
	"github.com/xhd2015/less-gen/flags"
	"golang.org/x/term"
)

//go:embed config_web
var configWebAssets embed.FS

// configWebCSP is the policy both entry points send. Monaco lays lines out with
// inline styles, and its stylesheet uses data-URI fonts and images. Scripts stay
// on this origin, which is what keeps the editor's control endpoints reachable
// only from the page itself.
const configWebCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// configWebStatsDocument returns index.html rewritten for the read-only stats
// board: the same document with the editor shell switched off. Serving one
// document in two modes is what keeps the stats markup single-sourced.
func configWebStatsDocument() ([]byte, error) {
	document, err := configWebAssets.ReadFile("config_web/index.html")
	if err != nil {
		return nil, err
	}
	// The marker is a static attribute on <body>, so no template engine and no
	// escaping rules are involved: a missed replacement is impossible because
	// the build fails the test that asserts it.
	const anchor = "<body>"
	index := strings.Index(string(document), anchor)
	if index < 0 {
		return nil, fmt.Errorf("index.html has no %s tag", anchor)
	}
	swapped := string(document)[:index+len(anchor)-1] + ` data-mode="stats">` + string(document)[index+len(anchor):]
	return []byte(swapped), nil
}

const configWebHelp = `
Usage: llm-proxy web --config FILE
       llm-proxy --config FILE web

Edit the selected JSON config and preview DSH, Codex, and Grok exports in a local browser.
The server binds to 127.0.0.1 on an automatic port. Ctrl+C stops it.
No authentication is required; local processes can access the selected config.
A running proxy already serves this editor at /web and the stats board at
/web/stats, so this command is for a config whose proxy is stopped, running on
another machine, or running under another user.
Save validates, checks for external changes, and backs up the old file.
Runner settings change only when you edit the on-disk side of a preview diff and
press Save; each Save backs the runner file up first and leaves the rest of it
alone. A runner file that changed since the diff was loaded refuses the Save.
The Grok preview compares against ~/.grok/config.toml but never writes it: those
model tables are shared with other tools. The DSH preview warns when apiKeyEnv
refs are missing from ~/.dsh/.credentials.yaml; Add placeholders writes
PROXY_MANAGED for those refs only and never returns credential values.
The running proxy is not reloaded.

Options:
  --config FILE  configuration file to edit (must exist)
  -h, --help     show this help
`

func handleConfigWeb(path string, args []string) error {
	args, err := flags.String("--config", &path).Help("-h,--help", configWebHelp).Parse(args)
	if err != nil {
		return err
	}
	if len(args) != 0 {
		return fmt.Errorf("unrecognized extra args: %s", strings.Join(args, " "))
	}
	if path == "" {
		return fmt.Errorf("web requires --config FILE")
	}
	store, err := newConfigWebStore(path)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	origin := "http://" + listener.Addr().String()
	server := &http.Server{Handler: newConfigWebHandler(store, listener.Addr().String()), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer server.Close()
	url := origin + "/"
	label := "Editor:"
	if term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("NO_COLOR") == "" {
		label = "\033[32mEditor:\033[0m"
	}
	fmt.Fprintf(os.Stdout, "%s %s\nConfig: %s\nPress Ctrl+C to stop.\n", label, url, store.path)
	// Browser launch is independent of serving and shutdown; a desktop opener may block.
	go func() {
		if _, err := open.URL(url); err != nil {
			label := "warning:"
			if stderrColorEnabled(ColorAuto) {
				label = "\033[33mwarning:\033[0m"
			}
			fmt.Fprintf(os.Stderr, "%s could not open browser; open the printed URL manually.\n", label)
		}
	}()
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

type configWebDiagnostic struct {
	Severity string `json:"severity"`
	Path     string `json:"path"`
	Message  string `json:"message"`
}

type configWebReport struct {
	Valid       bool                        `json:"valid"`
	Diagnostics []configWebDiagnostic       `json:"diagnostics"`
	Previews    map[string]configWebPreview `json:"previews"`
}

type configWebFile struct {
	Name          string `json:"name"`
	Format        string `json:"format"`
	Content       string `json:"content"`
	TargetPath    string `json:"targetPath,omitempty"`
	TargetKind    string `json:"targetKind,omitempty"`
	TargetKey     string `json:"targetKey,omitempty"`
	TargetState   string `json:"targetState,omitempty"`
	TargetContent string `json:"targetContent,omitempty"`
	// TargetPreview is the generated export reduced to the same region as
	// TargetContent, so both diff panes compare like with like.
	TargetPreview string `json:"targetPreview,omitempty"`
	TargetHash    string `json:"targetHash,omitempty"`
	TargetChanges int    `json:"targetChanges,omitempty"`
	// TargetEditable reports whether Save may write this target. A compare-only
	// target (Grok) carries a path and content but is never written.
	TargetEditable bool   `json:"targetEditable,omitempty"`
	Note           string `json:"note,omitempty"`
}

type configWebPreview struct {
	Content     string                    `json:"content"`
	Format      string                    `json:"format"`
	Error       string                    `json:"error,omitempty"`
	Files       []configWebFile           `json:"files,omitempty"`
	Warnings    []configWebPreviewWarning `json:"warnings,omitempty"`
	Credentials *configWebDSHCredentials  `json:"credentials,omitempty"`
}

type configWebPreviewWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func inspectConfigWebDraft(text string, options configModelsOptions) configWebReport {
	config, routes, diagnostics := inspectProxyConfigBytes([]byte(text))
	report := configWebReport{Valid: diagnosticErrors(diagnostics) == nil, Diagnostics: []configWebDiagnostic{}, Previews: map[string]configWebPreview{}}
	if report.Valid {
		for _, runner := range []string{"dsh", "codex", "grok"} {
			preview := configWebPreview{Format: "toml"}
			if runner == "dsh" {
				preview.Format = "yaml"
			}
			if runner == "codex" {
				preview.Warnings = inspectCodexUserConfig(config.Listen)
				export, err := generateCodexExport(config.Listen, routes, options)
				if err != nil {
					preview.Error = err.Error()
					diagnostics = append(diagnostics, configDiagnostic{"warning", "models", runner + " export: " + err.Error()})
				} else {
					preview.Content = export.toml
					preview.Files = []configWebFile{{Name: "llm-proxy-codex.toml", Format: preview.Format, Content: export.toml}}
					if export.catalog != "" {
						catalogFile := configWebFile{Name: configModelsCatalogFileName, Format: "json", Content: export.catalog}
						if export.info.merged {
							captured := "the installed Codex CLI"
							if export.info.version != "" {
								captured = export.info.version
							}
							catalogFile.Note = fmt.Sprintf("Includes %d native models from the %s bundled catalog.", export.info.nativeCount, captured)
						} else if export.info.degraded != "" {
							catalogFile.Note = "Native models unavailable: " + export.info.degraded
							diagnostics = append(diagnostics, configDiagnostic{"warning", "models", "codex export: " + export.info.degraded})
						}
						if targetPath := codexCatalogTargetPathFn(); targetPath != "" {
							catalogFile.TargetPath = targetPath
							state, content, readNote := codexCatalogTarget(targetPath, export.catalog)
							catalogFile.TargetState = state
							catalogFile.TargetContent = content
							if readNote != "" {
								if catalogFile.Note != "" {
									catalogFile.Note += " " + readNote
								} else {
									catalogFile.Note = readNote
								}
							}
						}
						preview.Files = append(preview.Files, catalogFile)
					}
				}
				report.Previews[runner] = preview
				continue
			}
			content, err := generateConfigModelsWithOptions(config.Listen, routes, runner, options)
			if err != nil {
				preview.Error = err.Error()
				diagnostics = append(diagnostics, configDiagnostic{"warning", "models", runner + " export: " + err.Error()})
			} else {
				preview.Content = content
				preview.Files = []configWebFile{{Name: "llm-proxy-" + runner + "." + preview.Format, Format: preview.Format, Content: content}}
				if runner == "dsh" {
					preview.Credentials = inspectDSHCredentials(dshAPIKeyEnvs(routesForAgentRunner(routes, "dsh")))
					if len(preview.Credentials.Missing) > 0 {
						preview.Warnings = append(preview.Warnings, dshCredentialsWarning(preview.Credentials))
					} else if preview.Credentials.Note != "" {
						preview.Warnings = append(preview.Warnings, configWebPreviewWarning{Code: "dsh-credentials", Message: preview.Credentials.Note})
					}
				}
				// These exports are regions of a runner file, not files, so the
				// editor needs to know where the region lands and what it holds
				// there before it can offer a diff. The DSH target is editable;
				// the Grok one is compare-only because its [model.*] tables are
				// shared with other tools.
				if target, ok := previewSyncTargetFor(runner, preview.Files[0].Name); ok {
					file := &preview.Files[0]
					state, region, hash, note, changes := syncTargetPreviewUpdate(target, content)
					file.TargetKind = configWebTargetFragment
					file.TargetPath = target.Path
					file.TargetKey = target.Key
					file.TargetState = state
					file.TargetContent = region
					file.TargetPreview = target.previewRegion(content)
					file.TargetHash = hash
					file.TargetChanges = changes
					file.TargetEditable = target.Editable
					file.Note = note
				}
			}
			report.Previews[runner] = preview
		}
	}
	for _, d := range diagnostics {
		report.Diagnostics = append(report.Diagnostics, configWebDiagnostic{d.severity, d.path, d.message})
	}
	return report
}

func newConfigWebHandler(store *configWebStore, host string) http.Handler {
	return newConfigWebHandlerWithNative(store, host, newNativeCatalogLoader())
}

// newConfigWebHandlerWithNative lets tests inject the native catalog loader
// (a dead or fake codex binary) for deterministic previews.
func newConfigWebHandlerWithNative(store *configWebStore, host string, native *nativeCatalogLoader) http.Handler {
	assets, _ := fs.Sub(configWebAssets, "config_web")
	static := http.FileServer(http.FS(assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", configWebCSP)
		if r.Host != host || (r.Header.Get("Origin") != "" && r.Header.Get("Origin") != "http://"+host) {
			http.Error(w, "forbidden origin or host", http.StatusForbidden)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "method not allowed", 405)
				return
			}
			if !configWebAssetAllowed(r.URL.Path) {
				http.NotFound(w, r)
				return
			}
			static.ServeHTTP(w, r)
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			http.Error(w, "cross-origin API access is forbidden", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/api/config" && r.Method == http.MethodGet {
			text, revision, err := store.read()
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			options := configModelsOptions{codexMergeNative: queryMergeNative(r.URL.Query().Get("mergeNative")), nativeLoader: native}
			writeConfigWebJSON(w, 200, map[string]any{"text": text, "revision": revision, "path": store.path, "report": inspectConfigWebDraft(text, options)})
			return
		}
		switch r.URL.Path {
		case "/api/validate", "/api/save", "/api/catalog", "/api/diff", "/api/sync", "/api/credentials", "/api/catalog-summary", "/api/catalog-compare", "/api/catalog-refresh", "/api/catalog-probe", "/api/stats":
		default:
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "expected application/json", 415)
			return
		}
		var draft struct {
			Text        string `json:"text"`
			Revision    string `json:"revision"`
			MergeNative *bool  `json:"mergeNative"`
			Runner      string `json:"runner"`
			Provider    string `json:"provider"`
			Protocol    string `json:"protocol"`
			File        string `json:"file"`
			Hash        string `json:"hash"`
			Region      string `json:"region"`
			DryRun      bool   `json:"dryRun"`
			Window      string `json:"window"`
			GroupBy     string `json:"groupBy"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, configWebMaxBytes*2))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&draft); err != nil {
			http.Error(w, "invalid editor request", 400)
			return
		}
		if decoder.Decode(new(any)) != io.EOF || len(draft.Text) > configWebMaxBytes {
			http.Error(w, "invalid or oversized editor request", 400)
			return
		}
		if handleConfigWebStats(w, r, store, draft.Window, draft.GroupBy, draft.Runner) {
			return
		}
		if handleConfigWebCatalog(w, r, draft.Text, draft.Runner, draft.Provider, draft.Protocol) {
			return
		}
		options := configModelsOptions{codexMergeNative: draft.MergeNative == nil || *draft.MergeNative, nativeLoader: native}
		report := inspectConfigWebDraft(draft.Text, options)
		if r.URL.Path == "/api/validate" {
			writeConfigWebJSON(w, 200, report)
			return
		}
		if !report.Valid {
			writeConfigWebJSON(w, 422, report)
			return
		}
		if r.URL.Path == "/api/credentials" {
			_, routes, _ := inspectProxyConfigBytes([]byte(draft.Text))
			needed := dshAPIKeyEnvs(routesForAgentRunner(routes, "dsh"))
			added, path, backup, result, err := addDSHCredentialPlaceholders(needed)
			if err != nil {
				status := 500
				if errors.Is(err, errConfigWebNoRunnerHome) {
					status = 409
				}
				http.Error(w, err.Error(), status)
				return
			}
			writeConfigWebJSON(w, 200, map[string]any{"path": path, "added": added, "backup": backup, "result": result, "report": inspectConfigWebDraft(draft.Text, options)})
			return
		}
		if r.URL.Path == "/api/catalog" {
			catalogContent := ""
			targetPath := ""
			for _, file := range report.Previews["codex"].Files {
				if file.Name == configModelsCatalogFileName {
					catalogContent = file.Content
					targetPath = file.TargetPath
				}
			}
			if catalogContent == "" {
				http.Error(w, "no Codex model catalog is generated for this draft", http.StatusConflict)
				return
			}
			result, err := writeCodexCatalogFile(catalogContent)
			if err != nil {
				http.Error(w, "write catalog: "+err.Error(), 500)
				return
			}
			writeConfigWebJSON(w, 200, map[string]any{"path": targetPath, "result": result})
			return
		}
		if r.URL.Path == "/api/diff" || r.URL.Path == "/api/sync" {
			runner := draft.Runner
			if runner == "" {
				runner = "dsh"
			}
			file, found := previewReportFile(report, runner, draft.File)
			if !found || file.TargetKind != configWebTargetFragment || file.TargetPath == "" {
				http.Error(w, "no editable sync target for "+draft.File, http.StatusNotFound)
				return
			}
			target, ok := previewSyncTargetFor(runner, draft.File)
			if !ok || !target.Editable {
				http.Error(w, "no editable sync target for "+draft.File, http.StatusNotFound)
				return
			}
			preview := target.previewRegion(report.Previews[runner].Content)
			if r.URL.Path == "/api/diff" {
				// The left pane is the preview and the right pane is the file, so
				// the reader edits the side that Save writes back.
				writeConfigWebJSON(w, 200, map[string]any{"file": draft.File, "target": file, "preview": preview, "disk": file.TargetContent})
				return
			}
			if draft.Hash != file.TargetHash {
				http.Error(w, errConfigWebChanged.Error(), http.StatusConflict)
				return
			}
			result, backup, content, err := saveConfigWebFragment(target, preview, draft.Hash, draft.Region, draft.DryRun)
			if err != nil {
				status := 500
				switch {
				case errors.Is(err, errConfigWebChanged), errors.Is(err, errConfigWebLocked), errors.Is(err, errConfigWebNoRunnerHome):
					status = 409
				case errors.Is(err, errConfigWebUnparsable), errors.Is(err, errConfigWebEmptyRegion):
					status = 422
				}
				http.Error(w, err.Error(), status)
				return
			}
			ignoredOutside := strings.TrimSpace(draft.Region) != strings.TrimSpace(target.previewRegion(draft.Region))
			response := map[string]any{"path": target.Path, "result": result, "backup": backup, "ignoredOutside": ignoredOutside}
			if draft.DryRun {
				response["content"] = content
			}
			writeConfigWebJSON(w, 200, response)
			return
		}
		revision, backup, err := store.save(draft.Text, draft.Revision)
		if err != nil {
			status := 500
			if errors.Is(err, errConfigWebChanged) {
				status = 409
			}
			http.Error(w, err.Error(), status)
			return
		}
		writeConfigWebJSON(w, 200, map[string]any{"revision": revision, "backup": backup, "report": report})
	})
}

func writeConfigWebJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// previewReportFile finds the named file of a runner preview; a named file is
// the only way to select which export a diff or sync applies to.
func previewReportFile(report configWebReport, runner, name string) (configWebFile, bool) {
	for _, file := range report.Previews[runner].Files {
		if file.Name == name {
			return file, true
		}
	}
	return configWebFile{}, false
}

// queryMergeNative parses the GET /api/config merge flag; absent or
// unrecognized values keep the default (merged).
func queryMergeNative(value string) bool {
	return value != "false"
}

// codexCatalogTargetPathFn resolves where the generated Codex model catalog
// is installed; a package variable so tests can redirect the target.
var codexCatalogTargetPathFn = codexCatalogTargetPath

// codexCatalogTargetPath returns $CODEX_HOME/llm-proxy-codex.json when
// CODEX_HOME is set, else ~/.codex/llm-proxy-codex.json; "" when even the
// home directory cannot be resolved.
func codexCatalogTargetPath() string {
	if dir := strings.TrimSpace(os.Getenv("CODEX_HOME")); dir != "" {
		return filepath.Join(dir, configModelsCatalogFileName)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".codex", configModelsCatalogFileName)
}

// codexCatalogTarget classifies the installed catalog against the generated
// content. state is "missing", "differ", or "same". content is the installed
// text when it was readable and differs. note is set when the target cannot
// be read as text, so the editor does not treat a failed read as an empty file.
func codexCatalogTarget(targetPath, generated string) (state, content, note string) {
	data, err := os.ReadFile(targetPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing", "", ""
		}
		return "differ", "", fmt.Sprintf("Could not read %s.", targetPath)
	}
	if !utf8.Valid(data) {
		return "differ", "", fmt.Sprintf("Could not read %s.", targetPath)
	}
	text := string(data)
	if text == generated {
		return "same", "", ""
	}
	return "differ", text, ""
}

func configWebAssetAllowed(path string) bool {
	switch path {
	case "/", "/app.js", "/tree.mjs", "/url-state.mjs", "/model-run.mjs", "/editor-controls.mjs", "/confirm-modal.mjs", "/stats-view.mjs", "/stats-panel.mjs", "/stats-timeline.mjs", "/stats-health.mjs", "/asset-base.mjs", "/style.css", "/model.schema.json":
		return true
	}
	if !strings.HasPrefix(path, "/vs/") || strings.HasSuffix(path, "/") || strings.Contains(path, "..") || strings.Contains(path, `\`) {
		return false
	}
	return true
}

// writeCodexCatalogFile installs the generated catalog atomically (temp file
// plus rename, so Codex never observes a partial file). Writing is skipped
// when the target already holds identical content.
func writeCodexCatalogFile(content string) (string, error) {
	targetPath := codexCatalogTargetPathFn()
	if targetPath == "" {
		return "", fmt.Errorf("cannot resolve the Codex catalog target path")
	}
	if existing, err := os.ReadFile(targetPath); err == nil && string(existing) == content {
		return "unchanged", nil
	}
	existed := false
	if _, err := os.Stat(targetPath); err == nil {
		existed = true
	}
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	temp, err := os.CreateTemp(dir, ".llm-proxy-codex-*.json")
	if err != nil {
		return "", err
	}
	tempName := temp.Name()
	if _, err := temp.WriteString(content); err != nil {
		temp.Close()
		os.Remove(tempName)
		return "", err
	}
	if err := temp.Close(); err != nil {
		os.Remove(tempName)
		return "", err
	}
	if err := os.Chmod(tempName, 0o644); err != nil {
		os.Remove(tempName)
		return "", err
	}
	if err := os.Rename(tempName, targetPath); err != nil {
		os.Remove(tempName)
		return "", err
	}
	if existed {
		return "updated", nil
	}
	return "created", nil
}

// codexUserConfigPathFn resolves the on-disk Codex config.toml; tests redirect it.
var codexUserConfigPathFn = codexUserConfigPath

func codexUserConfigPath() string {
	if dir := strings.TrimSpace(os.Getenv("CODEX_HOME")); dir != "" {
		return filepath.Join(dir, "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".codex", "config.toml")
}

func catalogPathMatches(got, want string) bool {
	if got == "" || want == "" {
		return false
	}
	gotPath := filepath.Clean(expandUserPath(got))
	wantPath := filepath.Clean(expandUserPath(want))
	return gotPath == wantPath
}

func expandUserPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return path
		}
		if path == "~" {
			return home
		}
		return filepath.Join(home, path[2:])
	}
	return path
}

func displayHomePath(path string) string {
	if path == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	prefix := home + string(os.PathSeparator)
	if strings.HasPrefix(path, prefix) {
		return "~/" + filepath.ToSlash(path[len(prefix):])
	}
	return path
}
