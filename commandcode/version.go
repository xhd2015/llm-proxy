package commandcode

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// VersionSource resolves the X-Command-Code-Version sent upstream. An explicit
// config/flag value wins; otherwise the installed `cmd` CLI is probed and
// cached briefly, so `cmd update` is picked up without restarting the proxy.
type VersionSource struct {
	Explicit    string
	CommandPath string
	Now         func() time.Time
	Run         func(ctx context.Context, path string) (string, error)

	mu       sync.Mutex
	cached   string
	cachedAt time.Time
}

const versionCacheTTL = time.Minute

var semverPattern = regexp.MustCompile(`\b\d+\.\d+\.\d+\b`)

// NewVersionSource returns a resolver. An empty explicit value enables probing.
func NewVersionSource(explicit string) *VersionSource {
	return &VersionSource{Explicit: strings.TrimSpace(explicit), Now: time.Now}
}

// Version returns the version to send. It never blocks for more than the probe
// timeout; a missing or unreadable CLI falls back to DefaultVersion.
func (v *VersionSource) Version(ctx context.Context) string {
	if v == nil {
		return DefaultVersion
	}
	if explicit := strings.TrimSpace(v.Explicit); explicit != "" {
		return explicit
	}
	now := v.now()
	v.mu.Lock()
	if v.cached != "" && now.Sub(v.cachedAt) < versionCacheTTL {
		cached := v.cached
		v.mu.Unlock()
		return cached
	}
	v.mu.Unlock()

	version := v.detect(ctx)
	v.mu.Lock()
	v.cached = version
	v.cachedAt = now
	v.mu.Unlock()
	return version
}

// Invalidate drops the cached detection, used after an upgrade_required refusal.
func (v *VersionSource) Invalidate() {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.cached = ""
	v.cachedAt = time.Time{}
	v.mu.Unlock()
}

func (v *VersionSource) detect(ctx context.Context) string {
	path := strings.TrimSpace(v.CommandPath)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("COMMANDCODE_CLI_PATH"))
	}
	if path == "" {
		found, err := exec.LookPath("cmd")
		if err != nil {
			return DefaultVersion
		}
		path = found
	}
	if runtime.GOOS == "windows" && strings.EqualFold(filepath.Base(path), "cmd.exe") {
		// cmd.exe is the Windows shell, not the Command Code CLI.
		return DefaultVersion
	}
	if v.Run != nil {
		if version, err := v.Run(ctx, path); err == nil && strings.TrimSpace(version) != "" {
			return strings.TrimSpace(version)
		}
		return DefaultVersion
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, path, "--version").CombinedOutput()
	if err != nil {
		return DefaultVersion
	}
	return ParseCLIVersion(string(out))
}

// ParseCLIVersion extracts the first semver from `cmd --version` output.
func ParseCLIVersion(output string) string {
	match := semverPattern.FindString(strings.TrimSpace(output))
	if match == "" {
		return DefaultVersion
	}
	return match
}

// IsUpgradeRequired reports the upstream code that says the client version is
// too old.
func IsUpgradeRequired(body []byte) bool {
	text := strings.ToLower(string(body))
	return strings.Contains(text, "upgrade_required")
}

func (v *VersionSource) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *VersionSource) String() string {
	return fmt.Sprintf("commandcode version source (explicit=%q)", v.Explicit)
}
