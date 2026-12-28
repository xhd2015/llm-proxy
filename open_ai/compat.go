// Package openai is the legacy import path. The implementation now lives in
// lib/core and this package is a thin compatibility façade for existing
// callers such as eluc.
package openai

import (
	"time"

	"github.com/xhd2015/llm-proxy/lib/cli"
	core "github.com/xhd2015/llm-proxy/lib/core"
)

type ModelCapability = core.ModelCapability
type ColorMode = core.ColorMode
type AdminError = core.AdminError
type ReloadReport = core.ReloadReport
type SelectReport = core.SelectReport
type CredentialReport = core.CredentialReport
type ListingReport = core.ListingReport
type ProviderReport = core.ProviderReport
type StatusReport = core.StatusReport
type ModelListingReport = core.ModelListingReport
type SessionProxyOptions = core.SessionProxyOptions
type SessionProxy = core.SessionProxy
type StatsOptions = core.StatsOptions
type EmbedOptions = core.EmbedOptions
type EmbeddedServer = core.EmbeddedServer
type Client = core.Client
type ConfigWebSyncDiffResult = core.ConfigWebSyncDiffResult
type ConfigWebSaveResult = core.ConfigWebSaveResult
type ConfigWebGrokDiffResult = core.ConfigWebGrokDiffResult

const (
	AdminPrefix            = core.AdminPrefix
	DefaultListingCacheDir = core.DefaultListingCacheDir
	DefaultClientTimeout   = core.DefaultClientTimeout
	ColorAuto              = core.ColorAuto
	ColorAlways            = core.ColorAlways
	ColorNever             = core.ColorNever
)

var CapNoImage = core.CapNoImage

func Handle(args []string) error       { return cli.Handle(args) }
func HandleUsages(args []string) error { return core.HandleUsages(args) }
func StartAPIProxy(baseUrl string, modelMappings []string, port string, verbose bool, logFile string, modelCaps map[string]ModelCapability, colorEnabled bool) error {
	return core.StartAPIProxy(baseUrl, modelMappings, port, verbose, logFile, modelCaps, colorEnabled)
}
func StartCodexProxy(baseUrl string, modelMappings []string, port string, verbose bool, logFile string, modelCaps map[string]ModelCapability, colorEnabled bool) error {
	return core.StartCodexProxy(baseUrl, modelMappings, port, verbose, logFile, modelCaps, colorEnabled)
}
func StartSessionProxy(opts SessionProxyOptions) (*SessionProxy, error) {
	return core.StartSessionProxy(opts)
}
func StartEmbedded(opts EmbedOptions) (*EmbeddedServer, error) {
	return core.StartEmbedded(opts)
}
func IsAdminError(err error) (*AdminError, bool)      { return core.IsAdminError(err) }
func DefaultConfigPath() (string, error)              { return core.DefaultConfigPath() }
func InspectConfig(path string) (StatusReport, error) { return core.InspectConfig(path) }
func NewClient(baseURL string) *Client                { return core.NewClient(baseURL) }

func PatchCodexSSEOutput(body []byte) []byte { return core.PatchCodexSSEOutput(body) }
func TransformCodexRequest(data map[string]interface{}, logf func(format string, args ...any)) {
	core.TransformCodexRequest(data, logf)
}
func ReadCodexAuth(path string) (accessToken string, accountID string, err error) {
	return core.ReadCodexAuth(path)
}
func ParseModelCapabilities(entries []string) (map[string]ModelCapability, error) {
	return core.ParseModelCapabilities(entries)
}
func ApplyModelCapabilities(data map[string]interface{}, caps map[string]ModelCapability, logf func(format string, args ...any)) int {
	return core.ApplyModelCapabilities(data, caps, logf)
}
func ConfigWebSyncDiff(path, key, preview string) ConfigWebSyncDiffResult {
	return core.ConfigWebSyncDiff(path, key, preview)
}
func ConfigWebSaveRegion(path, key, preview, hash, region string, dryRun bool) (ConfigWebSaveResult, error) {
	return core.ConfigWebSaveRegion(path, key, preview, hash, region, dryRun)
}
func ConfigWebGrokDiff(path, preview string) ConfigWebGrokDiffResult {
	return core.ConfigWebGrokDiff(path, preview)
}

// Keep time referenced for callers that used DefaultClientTimeout as a duration.
var _ time.Duration = DefaultClientTimeout
