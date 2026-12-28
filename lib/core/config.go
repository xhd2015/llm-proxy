package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xhd2015/dot-pkgs/go-pkgs/pathfmt"
	grokapi "github.com/xhd2015/dot-pkgs/go-pkgs/shell/grok/api"
	"github.com/xhd2015/llm-proxy/commandcode"
	logutil "github.com/xhd2015/llm-proxy/log"
	"github.com/xhd2015/llm-proxy/pkgs/anthropic2openai"
	"github.com/xhd2015/llm-proxy/pkgs/anthropicthinking"
	"github.com/xhd2015/llm-proxy/pkgs/modelcatalog"
	"github.com/xhd2015/llm-proxy/quota"
	"github.com/xhd2015/llm-proxy/sessions"
	"github.com/xhd2015/llm-proxy/stats"
)

type proxyConfig struct {
	Listen       string              `json:"listen"`
	Log          string              `json:"log,omitempty"`
	ModelListing *configModelListing `json:"modelListing,omitempty"`
	// Stats turns per-round token statistics on. A missing block means on: the
	// dashboard is the only consumer, and cost is one bounded queue.
	Stats *configStats `json:"stats,omitempty"`
	// Sessions dumps the conversation behind proxied requests. A missing block
	// means off: an audit trail is opt-in, unlike the dashboard.
	Sessions  *configSessions  `json:"sessions,omitempty"`
	Providers []configProvider `json:"providers"`
	Models    []configModel    `json:"models"`

	// disableListingCache turns off the persisted last-known-good listing
	// without changing the standalone default. The SDK sets it unless the
	// caller explicitly names ModelListing.CacheDir.
	disableListingCache bool
}

// configStats configures the stats jsonl sink.
type configStats struct {
	Enabled *bool  `json:"enabled,omitempty"`
	Dir     string `json:"dir,omitempty"`
	// Health is the budget the dashboard judges rounds against. Absent means
	// the package defaults; stating one threshold leaves the others defaulted.
	Health *configStatsHealth `json:"health,omitempty"`
}

// configStatsHealth tunes the dashboard's health yardstick.
//
// These live in the config rather than in the page because health is a claim
// about what "fast enough" means for this deployment, and a browser-only
// setting would let two readers of the same jsonl disagree about whether a day
// was healthy. Changing them rewrites the verdict for every past window, so
// the board echoes the thresholds it used beside the figure.
type configStatsHealth struct {
	// WaitMs is the first-token deadline in milliseconds.
	WaitMs int64 `json:"waitMs,omitempty"`
	// MinRate is the emit-window floor in tokens per second.
	MinRate float64 `json:"minRate,omitempty"`
	// MinCoverage is the percent of rounds that must be measurable before a
	// percentage is reported at all. Below it the board shows a dash.
	MinCoverage float64 `json:"minCoverage,omitempty"`
}

// configSessions configures the conversation dump.
type configSessions struct {
	Dump *configSessionsDump `json:"dump,omitempty"`
}

// configSessionsDump names who is dumped and where.
type configSessionsDump struct {
	// Dir is the dump root, one directory per user and session. Empty means
	// sessions.DefaultDir when a whitelist entry enables dumping.
	Dir string `json:"dir,omitempty"`
	// UsersWhitelist maps a user to whether that user's traffic is dumped. An
	// empty identity is filed under "default"; a "*" entry dumps everyone.
	UsersWhitelist map[string]bool `json:"usersWhitelist,omitempty"`
	// MaxMessageBytes caps one stored message; 0 keeps it whole.
	MaxMessageBytes int `json:"maxMessageBytes,omitempty"`
	// MaxSessionBytes caps one session's journal; 0 keeps it whole.
	MaxSessionBytes int64 `json:"maxSessionBytes,omitempty"`
	// TitleGenRecognition identifies a client's session-title requests so they
	// can be filed as a child session instead of polluting the conversation.
	// Absent means off: recognizing a request as something other than what the
	// protocol says is opt-in.
	TitleGenRecognition *configTitleGenRecognition `json:"titleGenRecognition,omitempty"`
}

// configTitleGenRecognition identifies session-title requests by request shape.
//
// A client sends its title request through the same endpoint as a turn, with no
// marker of its own, so the only evidence is the request itself: the prompt it
// carries, the tools it omits, the budget it asks for. The conditions combine
// with AND -- any one alone misfires, because a short turn can also omit tools
// and a conversation can also mention "title".
type configTitleGenRecognition struct {
	// Enabled turns recognition on. Without patterns and without a tools rule
	// there is nothing to match on, so validation rejects that combination.
	Enabled bool `json:"enabled"`
	// PromptMatch looks for the client's own wording (signal B).
	PromptMatch *configPromptMatch `json:"promptMatch,omitempty"`
	// ToolsMatch states whether a title request carries tools (signal A).
	ToolsMatch *configToolsMatch `json:"toolsMatch,omitempty"`
	// BudgetMatch bounds the output budget a title request asks for.
	BudgetMatch *configBudgetMatch `json:"budgetMatch,omitempty"`
	// ReasoningMatch states whether a title request asks for reasoning. It stays
	// "any" by default: clients turn reasoning on for ordinary turns too, so the
	// signal is weaker than the other three.
	ReasoningMatch *configReasoningMatch `json:"reasoningMatch,omitempty"`
	// Action decides how a recognised request is stored.
	Action *configTitleGenAction `json:"action,omitempty"`
}

// configPromptMatch is a substring match over the prompt a request carries.
//
// Substring, not regular expression: a title prompt is one sentence of natural
// language, so a regex buys nothing and can be wrong in ways an auditor cannot
// see. A future need for more power can add an explicit flag.
type configPromptMatch struct {
	// Mode is "any" (one pattern is enough) or "all". Default "any".
	Mode string `json:"mode,omitempty"`
	// Patterns are the substrings to look for.
	Patterns []string `json:"patterns,omitempty"`
	// MatchSystem searches the system prompt (instructions). Default true.
	MatchSystem *bool `json:"matchSystem,omitempty"`
	// MatchMessages searches the conversation's text. Default true.
	MatchMessages *bool `json:"matchMessages,omitempty"`
	// CaseSensitive makes the search case-sensitive. Default false.
	CaseSensitive bool `json:"caseSensitive,omitempty"`
}

// configToolsMatch states the tools a matching request must carry.
type configToolsMatch struct {
	// Expect is "absent" or "present". Default "absent".
	Expect string `json:"expect,omitempty"`
	// MaxCount bounds how many tools an "absent" request may still carry.
	// Default 0, meaning none at all.
	MaxCount *int `json:"maxCount,omitempty"`
	// Names lists tools a "present" request must include.
	Names []string `json:"names,omitempty"`
}

// configBudgetMatch bounds the output budget a matching request asks for.
type configBudgetMatch struct {
	// MaxTokens is the largest max_tokens/max_output_tokens accepted. 0 disables
	// the check.
	MaxTokens int `json:"maxTokens,omitempty"`
}

// configReasoningMatch states whether a matching request asks for reasoning.
type configReasoningMatch struct {
	// Expect is "any", "present", or "absent". Default "any".
	Expect string `json:"expect,omitempty"`
}

// configTitleGenAction decides where a recognised request is stored.
type configTitleGenAction struct {
	// Tag names the request kind recorded on the round. Default
	// "title-generation".
	Tag string `json:"tag,omitempty"`
	// SplitSession files the request under <session>/title-gen/ as a child
	// session. Default true: recognising a title request without separating it
	// leaves the conversation journal as it was, which is the problem the
	// recognition exists to solve.
	SplitSession *bool `json:"splitSession,omitempty"`
}

type configModelListing struct {
	Mode            string `json:"mode"`
	RefreshInterval string `json:"refreshInterval,omitempty"`
	ProbeTimeout    string `json:"probeTimeout,omitempty"`
	// MissingTTL is how long a route removed from a provider's listing stays
	// routable for sessions that already selected it. It is never advertised.
	MissingTTL string `json:"missingTtl,omitempty"`
	// CacheDir holds the last listing each provider confirmed. A probe that
	// fails, or answers with nothing, is served from here instead of emptying
	// the provider, and a restart reads it before the first probe so the picker
	// is populated immediately. Empty uses DefaultListingCacheDir.
	CacheDir string `json:"cacheDir,omitempty"`
}

type configProvider = modelcatalog.Provider

type configCredential = modelcatalog.Credential

type configInput struct {
	Type     string `json:"type"`
	Disabled bool   `json:"disabled,omitempty"`
}

type configReasoning struct {
	Disabled       bool               `json:"disabled,omitempty"`
	DefaultEffort  string             `json:"defaultEffort,omitempty"`
	EffortsMapping map[string]*string `json:"effortsMapping,omitempty"`
}

type configModel struct {
	Protocol          string            `json:"protocol"`
	Provider          string            `json:"provider"`
	ProviderModelName string            `json:"providerModelName"`
	ClientModelName   string            `json:"clientModelName,omitempty"`
	DisplayName       string            `json:"displayName,omitempty"`
	ProtocolAdapter   string            `json:"protocolAdapter,omitempty"`
	BaseInstructions  string            `json:"baseInstructions,omitempty"`
	Inputs            []configInput     `json:"inputs,omitempty"`
	ContextWindow     *int              `json:"contextWindow,omitempty"`
	MaxTokens         *int              `json:"maxTokens,omitempty"`
	Compat            map[string]bool   `json:"compat,omitempty"`
	Reasoning         *configReasoning  `json:"reasoning,omitempty"`
	NoImage           *bool             `json:"noImage,omitempty"`
	AdjustUsageForDSH *bool             `json:"adjustUsageForDSH,omitempty"`
	FeedToGrokCli     *bool             `json:"feedToGrokCli,omitempty"`
	EffortMapping     map[string]string `json:"effortMapping,omitempty"`
	Excluded          *bool             `json:"excluded,omitempty"`
	Variants          []configVariant   `json:"variants,omitempty"`
}

type configVariant struct {
	ClientModelName   string            `json:"clientModelName"`
	AgentRunners      []string          `json:"agentRunners,omitempty"`
	DisplayName       string            `json:"displayName,omitempty"`
	ProtocolAdapter   string            `json:"protocolAdapter,omitempty"`
	BaseInstructions  string            `json:"baseInstructions,omitempty"`
	Inputs            []configInput     `json:"inputs,omitempty"`
	ContextWindow     *int              `json:"contextWindow,omitempty"`
	MaxTokens         *int              `json:"maxTokens,omitempty"`
	Compat            map[string]bool   `json:"compat,omitempty"`
	Reasoning         *configReasoning  `json:"reasoning,omitempty"`
	NoImage           *bool             `json:"noImage,omitempty"`
	AdjustUsageForDSH *bool             `json:"adjustUsageForDSH,omitempty"`
	FeedToGrokCli     *bool             `json:"feedToGrokCli,omitempty"`
	EffortMapping     map[string]string `json:"effortMapping,omitempty"`
}

type effectiveRoute struct {
	protocol          string
	protocolAdapter   string
	baseInstructions  string
	clientModelName   string
	providerModelName string
	provider          configProvider
	noImage           bool
	adjustUsageForDSH bool
	feedToGrokCli     bool
	effortMapping     map[string]string
	displayName       string
	input             []string
	contextWindow     *int
	maxTokens         *int
	compat            map[string]bool
	reasoning         configReasoning
	modelIndex        int
	isVariant         bool
	agentRunners      []string
}

func loadProxyConfig(path string) (proxyConfig, []effectiveRoute, error) {
	config, routes, diagnostics := inspectProxyConfig(path)
	return config, routes, diagnosticErrors(diagnostics)
}

func inspectProxyConfig(path string) (proxyConfig, []effectiveRoute, []configDiagnostic) {
	expanded, err := logutil.ExpandPath(path)
	if err != nil {
		return proxyConfig{}, nil, []configDiagnostic{{"error", "$", err.Error()}}
	}
	data, err := os.ReadFile(expanded)
	if err != nil {
		return proxyConfig{}, nil, []configDiagnostic{{"error", "$", err.Error()}}
	}
	return inspectProxyConfigBytes(data)
}

// inspectProxyConfigBytes validates drafts without changing their serialized fields.
func inspectProxyConfigBytes(data []byte) (proxyConfig, []effectiveRoute, []configDiagnostic) {
	diagnostics := inspectConfigJSON(data)
	var config proxyConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return proxyConfig{}, nil, diagnostics
	}
	config = normalizeProxyConfig(config)
	routes, err := validateProxyConfig(config)
	if err != nil {
		for _, message := range strings.Split(err.Error(), "\n") {
			path, detail, found := strings.Cut(message, ": ")
			if !found {
				path, detail = "$", message
			}
			diagnostics = append(diagnostics, configDiagnostic{"error", path, detail})
		}
	}
	diagnostics = append(diagnostics, credentialSelectionWarnings(config)...)
	diagnostics = append(diagnostics, sessionsDumpWarnings(config.Sessions)...)
	sort.SliceStable(diagnostics, func(i, j int) bool {
		if diagnostics[i].path != diagnostics[j].path {
			return diagnostics[i].path < diagnostics[j].path
		}
		return diagnostics[i].message < diagnostics[j].message
	})
	return config, routes, diagnostics
}

func normalizeProxyConfig(config proxyConfig) proxyConfig {
	config.Log = pathfmt.Expand(config.Log)
	if config.Stats != nil {
		config.Stats.Dir = pathfmt.Expand(config.Stats.Dir)
	}
	if config.Sessions != nil && config.Sessions.Dump != nil {
		config.Sessions.Dump.Dir = pathfmt.Expand(config.Sessions.Dump.Dir)
	}
	for i := range config.Providers {
		config.Providers[i].Home = pathfmt.Expand(config.Providers[i].Home)
		config.Providers[i].AuthFile = pathfmt.Expand(config.Providers[i].AuthFile)
		config.Providers[i].TokenFile = pathfmt.Expand(config.Providers[i].TokenFile)
		for j := range config.Providers[i].Credentials {
			config.Providers[i].Credentials[j].Home = pathfmt.Expand(config.Providers[i].Credentials[j].Home)
			config.Providers[i].Credentials[j].AuthFile = pathfmt.Expand(config.Providers[i].Credentials[j].AuthFile)
			config.Providers[i].Credentials[j].TokenFile = pathfmt.Expand(config.Providers[i].Credentials[j].TokenFile)
		}
	}
	return config
}

func validateProxyConfig(config proxyConfig) ([]effectiveRoute, error) {
	var failures []error
	if strings.TrimSpace(config.Listen) == "" {
		failures = append(failures, fmt.Errorf("listen: is required"))
	}
	if err := validateStatsHealth(config.Stats); err != nil {
		failures = append(failures, err)
	}
	providers := make(map[string]configProvider, len(config.Providers))
	invalidProviders := make(map[string]bool)
	for i, provider := range config.Providers {
		before := len(failures)
		where := fmt.Sprintf("providers[%d]", i)
		if provider.Name == "" || provider.Kind == "" {
			failures = append(failures, fmt.Errorf("%s: name and kind are required", where))
		}
		if _, exists := providers[provider.Name]; exists {
			failures = append(failures, fmt.Errorf("%s: duplicate provider name %q", where, provider.Name))
		}
		if provider.Kind != "commandcode" && provider.Kind != "codex" && provider.Kind != "grok" && provider.Kind != "http-proxy" {
			failures = append(failures, fmt.Errorf("%s: unsupported provider kind %q", where, provider.Kind))
		}
		if err := validateProviderListingProtocol(provider, where); err != nil {
			failures = append(failures, err)
		}
		quotaSource := providerQuotaSource(provider)
		if provider.Quota != nil {
			if provider.Kind != "http-proxy" {
				failures = append(failures, fmt.Errorf("%s: quota is only supported by http-proxy providers", where))
			}
			if quotaSource == "" {
				failures = append(failures, fmt.Errorf("%s: quota.source is required", where))
			} else if quotaSource != "opencode-go" && quotaSource != "commandcode" {
				failures = append(failures, fmt.Errorf("%s: unsupported quota source %q", where, quotaSource))
			}
			if provider.Quota.SessionTTL != "" {
				if interval, err := time.ParseDuration(provider.Quota.SessionTTL); err != nil || interval <= 0 {
					failures = append(failures, fmt.Errorf("%s: quota.sessionTtl must be a positive duration", where))
				}
			}
			if provider.Quota.LiveWindow != "" {
				if interval, err := time.ParseDuration(provider.Quota.LiveWindow); err != nil || interval <= 0 {
					failures = append(failures, fmt.Errorf("%s: quota.liveWindow must be a positive duration", where))
				}
			}
			if provider.Kind == "http-proxy" && quotaSource == "commandcode" {
				failures = append(failures, fmt.Errorf("%s: http-proxy cannot use quota.source %q", where, quotaSource))
			}
			if quotaSource == "opencode-go" {
				for j, cred := range provider.Credentials {
					if strings.TrimSpace(cred.TokenFile) == "" {
						failures = append(failures, fmt.Errorf("%s.credentials[%d]: opencode-go requires tokenFile", where, j))
					}
				}
			}
		}
		if provider.LoadBalance != nil && !providerIsQuotaBacked(provider) {
			failures = append(failures, fmt.Errorf("%s: loadBalance is only supported by quota-backed providers", where))
		}
		if provider.RefreshInterval != "" {
			if !providerIsQuotaBacked(provider) {
				failures = append(failures, fmt.Errorf("%s: refreshInterval is only supported by quota-backed providers", where))
			} else if interval, err := time.ParseDuration(provider.RefreshInterval); err != nil || interval <= 0 {
				failures = append(failures, fmt.Errorf("%s: refreshInterval must be a positive duration", where))
			}
		}
		if err := validateProviderModelListMode(provider, where); err != nil {
			failures = append(failures, err)
		}
		if len(provider.Credentials) > 0 {
			if legacy := providerLegacyAuthFields(provider); len(legacy) > 0 {
				failures = append(failures, fmt.Errorf("%s: set credentials or legacy %s, not both", where, strings.Join(legacy, ", ")))
			}
			for j, cred := range provider.Credentials {
				failures = append(failures, validateProviderCredential(provider, cred, fmt.Sprintf("%s.credentials[%d]", where, j))...)
			}
			applySelectedCredential(&provider)
		}
		authFields := httpProxyAuthFieldNames(provider)
		if provider.Kind != "http-proxy" {
			for _, name := range authFields {
				failures = append(failures, fmt.Errorf("%s: %s is only supported by http-proxy providers", where, name))
			}
			if provider.HostHeader != "" {
				failures = append(failures, fmt.Errorf("%s: hostHeader is only supported by http-proxy providers", where))
			}
		} else {
			if len(authFields) > 1 {
				failures = append(failures, fmt.Errorf("%s: token, tokenFile, and dummyToken are mutually exclusive; set only one", where))
			}
			for _, field := range []struct {
				name  string
				value string
			}{
				{"token", provider.Token},
				{"tokenFile", provider.TokenFile},
				{"dummyToken", provider.DummyToken},
			} {
				if field.value != "" && strings.TrimSpace(field.value) != field.value {
					failures = append(failures, fmt.Errorf("%s: %s must not have surrounding whitespace", where, field.name))
				}
			}
			if err := validateUpstreamHostHeader(provider.HostHeader); err != nil {
				failures = append(failures, fmt.Errorf("%s: invalid hostHeader: %w", where, err))
			}
		}
		if !provider.Subscription && provider.BaseURL == "" {
			failures = append(failures, fmt.Errorf("%s: baseUrl is required when subscription is false", where))
		}
		if provider.BaseURL != "" {
			if _, err := url.ParseRequestURI(provider.BaseURL); err != nil {
				failures = append(failures, fmt.Errorf("%s: invalid baseUrl: %w", where, err))
			}
		}
		providers[provider.Name] = provider
		if len(failures) > before {
			invalidProviders[provider.Name] = true
		}
	}
	if len(config.Providers) == 0 {
		failures = append(failures, fmt.Errorf("providers: must not be empty"))
	}
	if err := validateSessionsConfig(config.Sessions); err != nil {
		failures = append(failures, err)
	}
	dynamic, listingErr := validateModelListing(config)
	if listingErr != nil {
		failures = append(failures, listingErr)
	}
	if dynamic {
		for i, provider := range config.Providers {
			if provider.Kind != "http-proxy" {
				continue
			}
			if strings.TrimSpace(provider.Protocol) == "" {
				failures = append(failures, fmt.Errorf("providers[%d]: protocol is required for http-proxy when modelListing.mode is dynamic", i))
			}
		}
	}

	routes := make([]effectiveRoute, 0, len(config.Models))
	seenNames := make(map[string]string)
	for i, model := range config.Models {
		where := fmt.Sprintf("models[%d]", i)
		if model.excluded() && !dynamic {
			failures = append(failures, fmt.Errorf("%s: excluded is only valid when modelListing.mode is dynamic", where))
		}
		if model.Protocol != "anthropic-messages" && model.Protocol != "openai-responses" {
			failures = append(failures, fmt.Errorf("%s: unsupported protocol %q", where, model.Protocol))
		}
		provider, ok := providers[model.Provider]
		if !ok && !invalidProviders[model.Provider] {
			failures = append(failures, fmt.Errorf("%s: unknown provider %q", where, model.Provider))
		}
		if !invalidProviders[model.Provider] && provider.Kind == "commandcode" && model.Protocol == "openai-responses" {
			failures = append(failures, fmt.Errorf("%s: commandcode requires anthropic-messages", where))
		}
		if !invalidProviders[model.Provider] && (provider.Kind == "codex" || provider.Kind == "grok") && model.Protocol == "anthropic-messages" {
			failures = append(failures, fmt.Errorf("%s: %s requires openai-responses", where, provider.Kind))
		}
		if model.ProviderModelName == "" {
			failures = append(failures, fmt.Errorf("%s: providerModelName is required", where))
		}
		if err := validateProtocolAdapter(model.ProtocolAdapter, model.Protocol, where); err != nil {
			failures = append(failures, err)
		}
		if err := validateModelMetadata(model.DisplayName, model.Inputs, model.ContextWindow, model.MaxTokens, where); err != nil {
			failures = append(failures, err)
		}
		if err := validateReasoning(model.Reasoning, where, !dynamic); err != nil {
			failures = append(failures, err)
		}
		if model.excluded() {
			continue
		}
		baseName := model.ClientModelName
		if baseName == "" {
			baseName = model.ProviderModelName
		}
		var reasoning configReasoning
		if model.Reasoning != nil {
			reasoning = cloneReasoning(*model.Reasoning)
		} else {
			reasoning = configReasoning{Disabled: true}
		}
		base := effectiveRoute{protocol: model.Protocol, protocolAdapter: model.ProtocolAdapter, baseInstructions: model.BaseInstructions, clientModelName: baseName, providerModelName: model.ProviderModelName, provider: provider, displayName: model.DisplayName, input: resolveInputs(model.Inputs), contextWindow: model.ContextWindow, maxTokens: model.MaxTokens, compat: cloneBoolMap(model.Compat), reasoning: reasoning, noImage: boolValue(model.NoImage), adjustUsageForDSH: boolValue(model.AdjustUsageForDSH), feedToGrokCli: boolValue(model.FeedToGrokCli), effortMapping: model.EffortMapping, modelIndex: i}
		if err := addConfigRoute(&routes, seenNames, base, where); err != nil {
			failures = append(failures, err)
		}
		for j, variant := range model.Variants {
			variantWhere := fmt.Sprintf("%s.variants[%d]", where, j)
			if err := validateAgentRunners(variant.AgentRunners, variantWhere); err != nil {
				failures = append(failures, err)
			}
			if err := validateModelMetadata(variant.DisplayName, variant.Inputs, variant.ContextWindow, variant.MaxTokens, variantWhere); err != nil {
				failures = append(failures, err)
			}
			if err := validateReasoning(variant.Reasoning, variantWhere, false); err != nil {
				failures = append(failures, err)
			}
			if err := validateProtocolAdapter(variant.ProtocolAdapter, model.Protocol, variantWhere); err != nil {
				failures = append(failures, err)
			}
			route := base
			route.isVariant = true
			route.agentRunners = append([]string(nil), variant.AgentRunners...)
			if variant.ClientModelName != "" {
				route.clientModelName = variant.ClientModelName
			}
			if variant.ProtocolAdapter != "" {
				route.protocolAdapter = variant.ProtocolAdapter
			}
			if variant.BaseInstructions != "" {
				route.baseInstructions = variant.BaseInstructions
			}
			if variant.DisplayName != "" {
				route.displayName = variant.DisplayName
			}
			if variant.Inputs != nil {
				route.input = resolveInputs(variant.Inputs)
			}
			if variant.ContextWindow != nil {
				route.contextWindow = variant.ContextWindow
			}
			if variant.MaxTokens != nil {
				route.maxTokens = variant.MaxTokens
			}
			if variant.Compat != nil {
				route.compat = mergeBoolMaps(route.compat, variant.Compat)
			}
			if variant.Reasoning != nil {
				route.reasoning = cloneReasoning(*variant.Reasoning)
			}
			if variant.NoImage != nil {
				route.noImage = *variant.NoImage
			}
			if variant.AdjustUsageForDSH != nil {
				route.adjustUsageForDSH = *variant.AdjustUsageForDSH
			}
			if variant.FeedToGrokCli != nil {
				route.feedToGrokCli = *variant.FeedToGrokCli
			}
			if variant.EffortMapping != nil {
				route.effortMapping = variant.EffortMapping
			}
			if err := addConfigRoute(&routes, seenNames, route, variantWhere); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if len(config.Models) == 0 && !dynamic {
		failures = append(failures, fmt.Errorf("models: must not be empty"))
	}
	if len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return routes, nil
}

// validateStatsHealth refuses health thresholds that cannot mean anything.
//
// The point is not to protect the dashboard from odd numbers but to catch a
// unit mistake before it silently reclassifies a day: waitMs written as 30
// (seconds intended) would call every round unhealthy, and minCoverage of 200
// would hide every provider on the board.
func validateStatsHealth(statsConfig *configStats) error {
	if statsConfig == nil || statsConfig.Health == nil {
		return nil
	}
	health := statsConfig.Health
	if health.WaitMs < 0 {
		return fmt.Errorf("stats.health.waitMs: must not be negative")
	}
	// A wait budget of a few milliseconds is not a budget, it is a typo. One
	// second is the smallest threshold that could describe a served request.
	if health.WaitMs > 0 && health.WaitMs < 1000 {
		return fmt.Errorf("stats.health.waitMs: must be at least 1000 (milliseconds); got %d", health.WaitMs)
	}
	if health.MinRate < 0 {
		return fmt.Errorf("stats.health.minRate: must not be negative")
	}
	if health.MinCoverage < 0 || health.MinCoverage > 100 {
		return fmt.Errorf("stats.health.minCoverage: must be between 0 and 100; got %v", health.MinCoverage)
	}
	return nil
}

func addConfigRoute(routes *[]effectiveRoute, seen map[string]string, route effectiveRoute, where string) error {
	if previous, exists := seen[route.clientModelName]; exists {
		return fmt.Errorf("%s: duplicate clientModelName %q (already resolved by %s)", where, route.clientModelName, previous)
	}
	seen[route.clientModelName] = where
	*routes = append(*routes, route)
	return nil
}

func resolveInputs(inputs []configInput) []string {
	if len(inputs) == 0 {
		return []string{"text", "image"}
	}
	result := make([]string, 0, len(inputs))
	for _, input := range inputs {
		if !input.Disabled {
			result = append(result, input.Type)
		}
	}
	return result
}

func validateModelMetadata(displayName string, input []configInput, contextWindow, maxTokens *int, where string) error {
	var failures []error
	if displayName != "" && strings.TrimSpace(displayName) == "" {
		failures = append(failures, fmt.Errorf("%s: displayName must not be blank", where))
	}
	seen := make(map[string]bool)
	for _, entry := range input {
		modality := entry.Type
		if seen[modality] {
			failures = append(failures, fmt.Errorf("%s: duplicate input modality %q", where, modality))
		}
		seen[modality] = true
		if modality != "text" && modality != "image" {
			failures = append(failures, fmt.Errorf("%s: unsupported input modality %q", where, modality))
		}
	}
	if contextWindow != nil && *contextWindow <= 0 {
		failures = append(failures, fmt.Errorf("%s: contextWindow must be positive", where))
	}
	if maxTokens != nil && *maxTokens <= 0 {
		failures = append(failures, fmt.Errorf("%s: maxTokens must be positive", where))
	}
	return errors.Join(failures...)
}

func validReasoningEffort(effort string) bool {
	switch effort {
	case "low", "medium", "high", "xhigh", "max", "ultra":
		return true
	default:
		return false
	}
}

func validateReasoning(reasoning *configReasoning, where string, required bool) error {
	if reasoning == nil {
		if required {
			return fmt.Errorf("%s: reasoning is required", where)
		}
		return nil
	}
	if reasoning.Disabled {
		if reasoning.DefaultEffort != "" || len(reasoning.EffortsMapping) != 0 {
			return fmt.Errorf("%s: disabled reasoning must not set defaultEffort or effortsMapping", where)
		}
		return nil
	}
	if !validReasoningEffort(reasoning.DefaultEffort) {
		return fmt.Errorf("%s: defaultEffort must be a supported non-off effort", where)
	}
	if len(reasoning.EffortsMapping) == 0 {
		return fmt.Errorf("%s: enabled reasoning requires effortsMapping", where)
	}
	if _, exists := reasoning.EffortsMapping[reasoning.DefaultEffort]; !exists {
		return fmt.Errorf("%s: defaultEffort %q is not in effortsMapping", where, reasoning.DefaultEffort)
	}
	var failures []error
	for effort, mapped := range reasoning.EffortsMapping {
		if !validReasoningEffort(effort) {
			failures = append(failures, fmt.Errorf("%s: unsupported reasoning effort %q", where, effort))
		}
		if mapped != nil && !validReasoningEffort(*mapped) {
			failures = append(failures, fmt.Errorf("%s: unsupported reasoning effort value %q", where, *mapped))
		}
	}
	return errors.Join(failures...)
}

func cloneReasoning(reasoning configReasoning) configReasoning {
	return configReasoning{
		Disabled:       reasoning.Disabled,
		DefaultEffort:  reasoning.DefaultEffort,
		EffortsMapping: cloneStringPointerMap(reasoning.EffortsMapping),
	}
}

func routeDefaultEffort(route effectiveRoute) string {
	if route.reasoning.Disabled {
		return ""
	}
	effort := route.reasoning.DefaultEffort
	if mapped, ok := route.reasoning.EffortsMapping[effort]; ok && mapped != nil {
		return *mapped
	}
	return effort
}

func cloneBoolMap(values map[string]bool) map[string]bool {
	if values == nil {
		return nil
	}
	cloned := make(map[string]bool, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func mergeBoolMaps(base, override map[string]bool) map[string]bool {
	merged := cloneBoolMap(base)
	if merged == nil {
		merged = make(map[string]bool, len(override))
	}
	for key, value := range override {
		merged[key] = value
	}
	return merged
}

func cloneStringPointerMap(values map[string]*string) map[string]*string {
	if values == nil {
		return nil
	}
	cloned := make(map[string]*string, len(values))
	for key, value := range values {
		if value == nil {
			cloned[key] = nil
			continue
		}
		copy := *value
		cloned[key] = &copy
	}
	return cloned
}

func boolValue(value *bool) bool { return value != nil && *value }

func (model configModel) excluded() bool { return boolValue(model.Excluded) }

// supportedAgentRunners lists the client runners the variant vocabulary defines,
// in alphabetical order for diagnostics.
var supportedAgentRunners = []string{"codex", "dsh", "grok"}

func validateAgentRunners(runners []string, where string) error {
	var failures []error
	seen := make(map[string]bool, len(runners))
	for _, runner := range runners {
		if !containsString(supportedAgentRunners, runner) {
			failures = append(failures, fmt.Errorf("%s: unsupported agentRunner %q (want %s)", where, runner, strings.Join(supportedAgentRunners, ", ")))
		}
		if seen[runner] {
			failures = append(failures, fmt.Errorf("%s: duplicate agentRunner %q", where, runner))
		}
		seen[runner] = true
	}
	return errors.Join(failures...)
}

// routeModelBlock identifies one configured model together with the variants
// declared beside it. The provider participates in the key because a dynamic
// listing re-validates each provider independently, so modelIndex repeats across
// providers in the merged route table.
type routeModelBlock struct {
	provider   string
	modelIndex int
}

// routesForAgentRunner narrows a route table to the routes one client runner can
// use: a model that declares a variant for the runner contributes only those
// variants, while a model that declares none keeps its base route so clients
// that never configured a variant stay reachable. Blocks keep their input order.
func routesForAgentRunner(routes []effectiveRoute, runner string) []effectiveRoute {
	byModel := make(map[routeModelBlock][]effectiveRoute, len(routes))
	blocks := make([]routeModelBlock, 0, len(routes))
	for _, route := range routes {
		key := routeModelBlock{provider: route.provider.Name, modelIndex: route.modelIndex}
		if _, exists := byModel[key]; !exists {
			blocks = append(blocks, key)
		}
		byModel[key] = append(byModel[key], route)
	}
	selected := make([]effectiveRoute, 0, len(routes))
	for _, key := range blocks {
		var base *effectiveRoute
		var variants []effectiveRoute
		for _, route := range byModel[key] {
			if !route.isVariant {
				route := route
				base = &route
				continue
			}
			if len(route.agentRunners) == 0 || containsString(route.agentRunners, runner) {
				variants = append(variants, route)
			}
		}
		if len(variants) > 0 {
			selected = append(selected, variants...)
		} else if base != nil {
			selected = append(selected, *base)
		}
	}
	return selected
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func startConfigProxy(path string) error {
	config, routes, err := loadProxyConfig(path)
	if err != nil {
		return fmt.Errorf("load --config: %w", err)
	}
	logPath, _ := logutil.ResolveLogFile(config.Log)
	logger, closer, err := logutil.OpenAppend(logPath)
	if err != nil {
		return err
	}
	if closer != nil {
		defer closer.Close()
	}
	handler, err := newConfigHandler(config, routes, logger)
	if err != nil {
		return err
	}
	handler.configPath = path
	handler.logPath = logPath
	defer handler.closeStats()
	go handler.refreshModelListingLoop(context.Background())
	fmt.Printf("llm-proxy listening on http://%s\n", config.Listen)
	fmt.Printf("Routes: %d models across %d providers\n", len(routes), len(config.Providers))
	if logPath != "" {
		fmt.Printf("Log: %s\n", logPath)
	}
	if handler.stats != nil {
		fmt.Printf("Stats: %s\n", statsDirFor(config))
	}
	if handler.sessions != nil {
		fmt.Printf("Sessions dump: %s (users: %s)\n", sessionsDumpDir(config), strings.Join(sessionsDumpUsers(config), ", "))
	}
	// The editor is served by this process when the address is local, so print
	// the URLs once instead of making the reader guess them.
	if listenIsLoopback(config.Listen) {
		fmt.Printf("Web: %s\n", proxyWebURL(config.Listen, WebPrefix))
		fmt.Printf("Stats board: %s\n", proxyWebURL(config.Listen, WebStatsPath))
	} else {
		fmt.Fprintf(os.Stderr, "warning: /web is off because listen %s is not loopback; the editor writes %s.\n", config.Listen, path)
		fmt.Fprintln(os.Stderr, "         Bind 127.0.0.1, or run: llm-proxy web --config FILE")
	}
	return http.ListenAndServe(config.Listen, handler)
}

// proxyWebURL renders a browsable URL for a listen address. A wildcard bind is
// rewritten to loopback: the printed link has to be clickable, and only the
// loopback form can be reached from this machine's browser.
func proxyWebURL(listen, path string) string {
	return "http://" + dialableListen(listen) + path
}

// dialableListen turns a bind address into an address a browser can dial.
func dialableListen(listen string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return listen
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" || (net.ParseIP(host) != nil && net.ParseIP(host).IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

type configHandler struct {
	mu       sync.RWMutex
	routes   map[string]effectiveHandlerRoute
	models   []effectiveRoute
	endpoint string
	config   proxyConfig
	logger   *logutil.Logger
	status   map[string]providerListingStatus
	// warming is true until the first dynamic model-listing pass finishes.
	// A request that misses during that window joins the pass and retries;
	// only a pass that cannot finish makes the miss retryable.
	warming     bool
	listingDone chan struct{}
	listingRun  bool
	staleRoutes map[string]staleRoute
	// listingCache holds the last listing each provider confirmed, so a failed
	// probe and a restart both have something to serve instead of an empty
	// provider. Nil when persistence is disabled.
	listingCache *listingCache
	modelOwners  map[string]string
	providerRuns map[string]*providerRefreshCall
	lastDemand   map[string]time.Time

	// endpoint stays fixed for the lifetime of the handler: PublicBase in
	// embedded mode, or the listen address for the standalone binary.
	configPath string
	// logPath is the file this proxy appends its own messages to. The embedding
	// host supplies it; the standalone binary resolves it from the config.
	logPath    string
	startedAt  time.Time
	generation uint64
	wake       chan struct{}

	// applyMu serializes config mutations (reload, account switch) so two
	// concurrent switches cannot interleave their writes or route swaps.
	applyMu sync.Mutex

	// stats records one event per round. Nil when stats are disabled.
	stats *stats.Recorder

	// sessions dumps conversations for whitelisted users. Nil when dumping is
	// off, which is the default.
	sessions *sessions.Dumper

	// commandCodePools backs GET /v1/accounts; one shared pool per provider.
	commandCodePools []*commandcode.AccountPool
	// quotaPools backs the OpenCode Go accounts in GET /v1/accounts.
	quotaPools []*quota.Pool

	// web is the browser editor served under /web. It is built on first use so
	// a proxy still starts when its config cannot be read as an editor document.
	web webMount
}

type effectiveHandlerRoute struct {
	route   effectiveRoute
	handler http.Handler
}

func newConfigHandler(config proxyConfig, routes []effectiveRoute, logger *logutil.Logger) (*configHandler, error) {
	endpoint := "http://" + config.Listen + "/v1"
	dynamicListing, _ := modelListingDynamic(config)
	listingDone := make(chan struct{})
	if !dynamicListing {
		close(listingDone)
	}
	h := &configHandler{
		routes: make(map[string]effectiveHandlerRoute, len(routes)), models: routes, endpoint: endpoint,
		stats:    openStatsRecorder(statsOptionsFor(config)),
		sessions: openSessionsDumper(sessionsOptionsFor(config)),
		config:   config, logger: logger, status: seedListingStatus(config), warming: dynamicListing,
		listingDone: listingDone, staleRoutes: map[string]staleRoute{}, modelOwners: map[string]string{},
		providerRuns: map[string]*providerRefreshCall{}, lastDemand: map[string]time.Time{},
		startedAt: time.Now(), wake: make(chan struct{}, 1),
	}
	if dynamicListing && !config.disableListingCache {
		h.listingCache = newListingCache(listingCacheDir(config), handlerLogf(logger))
	}
	for _, route := range routes {
		handler, err := buildProviderHandler(route, endpoint, logger)
		if err != nil {
			return nil, fmt.Errorf("build route %q: %w", route.clientModelName, err)
		}
		h.routes[route.clientModelName] = effectiveHandlerRoute{route: route, handler: handler}
		h.modelOwners[route.clientModelName] = route.provider.Name
	}
	// Collect the pools after the routes exist: building a commandcode route is
	// what creates its provider's pool.
	seenPools := map[*commandcode.AccountPool]bool{}
	for _, provider := range config.Providers {
		if provider.Kind != "commandcode" {
			continue
		}
		commandCodePoolMu.Lock()
		pool := commandCodePools[commandCodePoolKey(provider)]
		commandCodePoolMu.Unlock()
		if pool != nil && !seenPools[pool] {
			seenPools[pool] = true
			h.commandCodePools = append(h.commandCodePools, pool)
		}
	}
	reconcileCommandCodePools(config)
	reconcileQuotaPools(config)
	h.quotaPools = quotaPoolsFor(config)
	// Install cached listings before the first probe is started: a restart would
	// otherwise serve an empty picker until the slowest provider answered, and a
	// provider whose seed declares none of its models would have nothing at all.
	if dynamicListing {
		h.seedFromCache()
	}
	return h, nil
}

func buildProviderHandler(route effectiveRoute, endpoint string, logger *logutil.Logger) (http.Handler, error) {
	handler, err := buildProviderProtocolHandler(route, endpoint, logger)
	if err != nil {
		return nil, err
	}
	if route.protocolAdapter != "" {
		// The model's protocol stays the upstream exchange; the adapter adds a
		// client surface for its target protocol (see protocolAdapters).
		handler = anthropic2openai.BridgeHandler(handler, anthropic2openai.BridgeOptions{
			DefaultMaxTokens: bridgeDefaultMaxTokens(route),
			EffortMode:       anthropic2openai.EffortOutputConfig,
		})
	}
	return handler, nil
}

// bridgeDefaultMaxTokens is the fallback max_tokens for bridged requests:
// the route's configured maxTokens, or the bridge's conservative default.
func bridgeDefaultMaxTokens(route effectiveRoute) int {
	if route.maxTokens != nil && *route.maxTokens > 0 {
		return *route.maxTokens
	}
	return 8192
}

func httpProxyAuthFieldNames(provider configProvider) []string {
	var names []string
	if provider.Token != "" {
		names = append(names, "token")
	}
	if provider.TokenFile != "" {
		names = append(names, "tokenFile")
	}
	if provider.DummyToken != "" {
		names = append(names, "dummyToken")
	}
	return names
}

func httpProxyStaticToken(provider configProvider) string {
	if provider.Token != "" {
		return provider.Token
	}
	return provider.DummyToken
}

func providerLegacyAuthFields(provider configProvider) []string {
	var names []string
	for _, field := range []struct {
		name  string
		value string
	}{
		{"home", provider.Home},
		{"authFile", provider.AuthFile},
		{"baseUrl", provider.BaseURL},
		{"token", provider.Token},
		{"tokenFile", provider.TokenFile},
		{"dummyToken", provider.DummyToken},
	} {
		if field.value != "" {
			names = append(names, field.name)
		}
	}
	return names
}

func applySelectedCredential(provider *configProvider) { provider.ApplySelected() }

// providerQuotaSource returns the allowance reader a provider opts into.
// Command Code is quota-backed by kind; an http-proxy provider opts in with
// quota.source. An empty value means the legacy single-credential path.
func providerQuotaSource(provider configProvider) string {
	if provider.Kind == "commandcode" {
		return "commandcode"
	}
	if provider.Quota != nil {
		return strings.TrimSpace(provider.Quota.Source)
	}
	return ""
}

func providerIsQuotaBacked(provider configProvider) bool {
	return providerQuotaSource(provider) != ""
}

// maxAccountInFlight bounds a per-credential concurrency cap. The UI cannot
// enter more, and a hand-written 10000 is a typo, not an intent.
const maxAccountInFlight = 64

func validateProviderCredential(provider configProvider, cred configCredential, where string) []error {
	var failures []error
	kind := provider.Kind
	quotaBacked := providerIsQuotaBacked(provider)
	if cred.MaxInFlight != nil {
		if !quotaBacked {
			failures = append(failures, fmt.Errorf("%s: maxInFlight is only supported by quota-backed providers", where))
		} else if *cred.MaxInFlight < 0 || *cred.MaxInFlight > maxAccountInFlight {
			failures = append(failures, fmt.Errorf("%s: maxInFlight must be between 0 and %d", where, maxAccountInFlight))
		}
	}
	if cred.Enabled != nil && !quotaBacked {
		failures = append(failures, fmt.Errorf("%s: enabled is only supported by quota-backed providers", where))
	}
	if cred.Home != "" && kind != "commandcode" && kind != "grok" {
		failures = append(failures, fmt.Errorf("%s: home is only supported by commandcode and grok providers", where))
	}
	if cred.AuthFile != "" && kind != "codex" {
		failures = append(failures, fmt.Errorf("%s: authFile is only supported by codex providers", where))
	}
	authFields := httpProxyAuthFieldNames(configProvider{Token: cred.Token, TokenFile: cred.TokenFile, DummyToken: cred.DummyToken})
	if kind != "http-proxy" {
		for _, name := range authFields {
			failures = append(failures, fmt.Errorf("%s: %s is only supported by http-proxy providers", where, name))
		}
	} else if len(authFields) > 1 {
		failures = append(failures, fmt.Errorf("%s: token, tokenFile, and dummyToken are mutually exclusive; set only one", where))
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"token", cred.Token},
		{"tokenFile", cred.TokenFile},
		{"dummyToken", cred.DummyToken},
	} {
		if field.value != "" && strings.TrimSpace(field.value) != field.value {
			failures = append(failures, fmt.Errorf("%s: %s must not have surrounding whitespace", where, field.name))
		}
	}
	if cred.BaseURL != "" {
		if _, err := url.ParseRequestURI(cred.BaseURL); err != nil {
			failures = append(failures, fmt.Errorf("%s: invalid baseUrl: %w", where, err))
		}
	}
	return failures
}

// validateUpstreamHostHeader checks the optional Host override without
// resolving DNS. It accepts a bare host or host:port so the override cannot
// smuggle whitespace, path, or credential components into the header.
func validateUpstreamHostHeader(value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("must not have surrounding whitespace")
	}
	if strings.ContainsAny(value, "/\\@?#\r\n\t ") {
		return fmt.Errorf("must be a host or host:port")
	}
	host := value
	if h, port, err := net.SplitHostPort(value); err == nil {
		host = h
		if n, convErr := strconv.Atoi(port); convErr != nil || n < 1 || n > 65535 {
			return fmt.Errorf("port must be 1-65535")
		}
	} else if strings.HasPrefix(value, "[") || strings.Count(value, ":") > 1 {
		return fmt.Errorf("must be a valid host or [ipv6]:port")
	} else if strings.Contains(value, ":") {
		return fmt.Errorf("must be a valid host:port")
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("host is required")
	}
	return nil
}

func credentialSelectionWarnings(config proxyConfig) []configDiagnostic {
	var warnings []configDiagnostic
	for i, provider := range config.Providers {
		var selected []int
		for j, cred := range provider.Credentials {
			if cred.Selected {
				selected = append(selected, j)
			}
		}
		if len(selected) > 1 {
			warnings = append(warnings, configDiagnostic{
				"warning",
				fmt.Sprintf("providers[%d].credentials[%d]", i, selected[0]),
				fmt.Sprintf("extra selected ignored; using credentials[%d]", selected[0]),
			})
		}
	}
	return warnings
}

// commandCodePools are shared per provider: a config with fifteen models must
// not poll quota fifteen times or count in-flight requests per model.
var (
	commandCodePoolMu sync.Mutex
	commandCodePools  = map[string]*commandcode.AccountPool{}
	// commandCodeUsageFetcher is a test seam: nil uses the real Command Code
	// usage client, tests replace it so no test touches the network.
	commandCodeUsageFetcher commandcode.UsageFetcher
)

// commandCodeAccounts maps a provider's credential list to the pool's account
// list, keeping the config order.
func commandCodeAccounts(provider modelcatalog.Provider) []commandcode.AccountConfig {
	accounts := make([]commandcode.AccountConfig, 0, len(provider.Credentials))
	for _, credential := range provider.Credentials {
		home := strings.TrimSpace(credential.Home)
		if home == "" {
			continue
		}
		name := strings.TrimSpace(credential.Name)
		if name == "" {
			name = home
		}
		maxInFlight := 0
		if credential.MaxInFlight != nil {
			maxInFlight = *credential.MaxInFlight
		}
		accounts = append(accounts, commandcode.AccountConfig{
			Name:        name,
			Home:        home,
			Disabled:    credential.Enabled != nil && !*credential.Enabled,
			MaxInFlight: maxInFlight,
			Selected:    credential.Selected,
		})
	}
	if len(accounts) == 0 && strings.TrimSpace(provider.Home) != "" {
		accounts = append(accounts, commandcode.AccountConfig{Name: "default", Home: provider.Home, Selected: true})
	}
	return accounts
}

// commandCodePoolSettings resolves the provider-level knobs: load balance
// defaults to on when there is more than one credential.
func commandCodePoolSettings(provider modelcatalog.Provider) commandcode.PoolSettings {
	settings := commandcode.PoolSettings{LoadBalance: len(provider.Credentials) > 1}
	if provider.LoadBalance != nil {
		settings.LoadBalance = *provider.LoadBalance
	}
	if index := provider.SelectedCredentialIndex(); index >= 0 && index < len(provider.Credentials) {
		credential := provider.Credentials[index]
		settings.Selected = strings.TrimSpace(credential.Name)
		if settings.Selected == "" {
			settings.Selected = strings.TrimSpace(credential.Home)
		}
	}
	if provider.RefreshInterval != "" {
		if interval, err := time.ParseDuration(provider.RefreshInterval); err == nil {
			settings.RefreshEvery = interval
		}
	}
	return settings
}

func commandCodePoolKey(provider modelcatalog.Provider) string {
	return provider.Name + "\x00" + provider.BaseURL + "\x00" + provider.Version
}

// reconcileCommandCodePools applies the current config to every commandcode
// pool and closes pools whose provider is gone. It runs after each route-table
// build, which is what makes a settings change take effect without a restart.
func reconcileCommandCodePools(config proxyConfig) {
	keep := make(map[string]bool, len(config.Providers))
	for _, provider := range config.Providers {
		if provider.Kind != "commandcode" {
			continue
		}
		key := commandCodePoolKey(provider)
		keep[key] = true
		commandCodePoolMu.Lock()
		pool := commandCodePools[key]
		commandCodePoolMu.Unlock()
		if pool != nil {
			pool.Configure(commandCodeAccounts(provider), commandCodePoolSettings(provider))
		}
	}
	commandCodePoolMu.Lock()
	defer commandCodePoolMu.Unlock()
	for key, pool := range commandCodePools {
		if keep[key] {
			continue
		}
		pool.Close()
		delete(commandCodePools, key)
	}
}

// commandCodePoolFor returns the provider's shared pool, building it on first
// use. An empty account list returns nil so the single-home path still works.
func commandCodePoolFor(provider modelcatalog.Provider) (*commandcode.AccountPool, error) {
	accounts := commandCodeAccounts(provider)
	if len(accounts) == 0 {
		return nil, nil
	}
	key := commandCodePoolKey(provider)
	commandCodePoolMu.Lock()
	defer commandCodePoolMu.Unlock()
	if pool := commandCodePools[key]; pool != nil {
		// A cached pool must still pick up settings changed in the config.
		pool.Configure(accounts, commandCodePoolSettings(provider))
		return pool, nil
	}
	pool, err := commandcode.NewAccountPool(accounts, commandcode.PoolOptions{
		BaseURL:       provider.BaseURL,
		Version:       provider.Version,
		VersionSource: commandcode.NewVersionSource(provider.Version),
		Settings:      commandCodePoolSettings(provider),
		Fetch:         commandCodeUsageFetcher,
	})
	if err != nil {
		return nil, err
	}
	commandCodePools[key] = pool
	return pool, nil
}

func buildProviderProtocolHandler(route effectiveRoute, endpoint string, logger *logutil.Logger) (http.Handler, error) {
	provider := route.provider
	switch provider.Kind {
	case "commandcode":
		pool, err := commandCodePoolFor(provider)
		if err != nil {
			return nil, err
		}
		opts := commandcode.Options{Home: provider.Home, Version: provider.Version, BaseURL: provider.BaseURL, Endpoint: endpoint, Logger: logger, Pool: pool, OnAccount: setAccount}
		if route.adjustUsageForDSH {
			opts.AdjustUsageForDSH = map[string]bool{route.providerModelName: true}
		}
		if len(route.effortMapping) > 0 {
			opts.EffortByModel = map[string]map[string]string{route.providerModelName: route.effortMapping}
		}
		return commandcode.NewHandler(opts)
	case "codex":
		baseURL := provider.BaseURL
		if baseURL == "" {
			baseURL = "https://chatgpt.com/backend-api/codex"
		}
		target, err := url.Parse(baseURL)
		if err != nil {
			return nil, err
		}
		proxy := newProxyWithOptions(target, map[string]string{route.clientModelName: route.providerModelName}, false, proxyOptions{stripPathPrefix: "/v1", disableWebSocketCompression: true, fullLogger: logger, logWebSocketMessages: true, codexTransform: true, feedToGrokCLI: route.feedToGrokCli, codexAuthFile: provider.AuthFile, providerName: provider.Name})
		return newCodexProxyHandler(proxy, route.feedToGrokCli, codexModelsCachePath(), endpoint), nil
	case "http-proxy":
		target, err := url.Parse(provider.BaseURL)
		if err != nil {
			return nil, err
		}
		if provider.Quota == nil {
			// Legacy http-proxy: one selected credential, no pool, no body pre-read.
			return newProxyWithOptions(target, map[string]string{route.clientModelName: route.providerModelName}, false, proxyOptions{stripPathPrefix: "/v1", fullLogger: logger, staticAuthorization: httpProxyStaticToken(provider), authorizationFile: provider.TokenFile, providerName: provider.Name, sessionHeader: provider.SessionHeader, sessionHeaderSources: append([]string(nil), provider.SessionHeaderSources...), hostHeader: provider.HostHeader}), nil
		}
		pool, err := quotaPoolFor(provider)
		if err != nil {
			return nil, err
		}
		runtime := quotaRuntimeFor(provider, pool)
		proxy := newProxyWithOptions(target, map[string]string{route.clientModelName: route.providerModelName}, false, proxyOptions{stripPathPrefix: "/v1", fullLogger: logger, providerName: provider.Name, sessionHeader: quotaSessionHeader(provider), sessionHeaderSources: append([]string(nil), provider.SessionHeaderSources...), hostHeader: provider.HostHeader, quota: runtime})
		return quotaProxyHandler(proxy), nil
	case "grok":
		return grokapi.NewHandler(grokapi.HandlerOpts{Home: provider.Home, BaseURL: provider.BaseURL, Endpoint: endpoint, Logf: logger.Printf})
	default:
		return nil, fmt.Errorf("unsupported provider kind %q", provider.Kind)
	}
}

func (h *configHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.serveAdmin(w, r) {
		return
	}
	if h.serveWeb(w, r) {
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		h.serveModels(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models-v2" {
		h.serveModelsV2(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/accounts" {
		h.serveAccounts(w, r)
		return
	}
	protocol := protocolForPath(r.URL.Path)
	if protocol == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// The instant the request reached the proxy, before the body is read and the
	// route resolved. First-token latency is measured from here, because that is
	// how long the client actually waited.
	arrival := time.Now()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read request: "+err.Error(), http.StatusBadRequest)
		return
	}
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		http.Error(w, "request must be JSON", http.StatusBadRequest)
		return
	}
	model, _ := request["model"].(string)
	entry, exists := h.lookupRoute(model)
	if !exists {
		loaded, ok, loadErr := h.resolveMissingRoute(r.Context(), model)
		if loadErr != nil {
			if h.logger != nil {
				h.logger.Printf("model %q lazy load: %v", model, loadErr)
			}
			w.Header().Set("Retry-After", "1")
			http.Error(w, "model listing is unavailable", http.StatusServiceUnavailable)
			return
		}
		if !ok {
			http.Error(w, "unknown model", http.StatusNotFound)
			return
		}
		entry = loaded
	}
	bridged := entry.route.protocolAdapter != "" &&
		protocol == "openai-responses" && entry.route.protocol == "anthropic-messages"
	if entry.route.protocol != protocol && !bridged {
		http.Error(w, "unknown model", http.StatusNotFound)
		return
	}
	// The dump starts before the request is rewritten below. body is still the
	// client's own bytes and request still holds the model and thinking the
	// caller sent; recording the rewritten body would attribute the proxy's
	// edits to the user. The deferred finish runs after the response is
	// complete, so the write stays off the client's critical path.
	dump := h.beginSessionsDump(r, entry.route, protocol, request, body, arrival)
	defer dump.finish()
	dump.noteRoute(entry.route, protocol)
	request["model"] = entry.route.providerModelName
	if protocol == "anthropic-messages" {
		forceAdaptive := entry.route.compat["forceAdaptiveThinking"] ||
			anthropicthinking.UsesAdaptiveThinking(entry.route.providerModelName) ||
			anthropicthinking.UsesAdaptiveThinking(entry.route.clientModelName)
		anthropicthinking.RewriteEnabledThinking(request, entry.route.providerModelName, forceAdaptive, routeDefaultEffort(entry.route))
	}
	body, err = json.Marshal(request)
	if err != nil {
		http.Error(w, "encode request: "+err.Error(), http.StatusInternalServerError)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", fmt.Sprint(len(body)))

	// One round per client request. The round travels in the request context so
	// a provider transport can still name the account while the body streams;
	// the response writer wrapper turns token events into timestamps.
	r, record := h.beginStats(r, entry.route, protocol, arrival)
	defer record.finish()
	// The sniffer must be finished before the round is recorded: a buffered JSON
	// body has no trailing newline, so only the finish step sees its usage.
	sniffed := stats.WrapResponseWriter(w, statsRound(record), statsForProtocol(protocol, r.URL.Path))
	defer stats.FinishResponse(sniffed)
	entry.handler.ServeHTTP(wrapSessionsWriter(sniffed, dump), r)
}

// statsRound exposes the record's round to the writer wrapper without letting
// the wrapper wrap a nil round.
func statsRound(record *statsRecord) *stats.Round {
	if record == nil {
		return nil
	}
	return record.round
}

// protocolAdapter names a bridge that lets clients speaking a different
// protocol consume the model: the model's `protocol` stays the upstream
// exchange protocol, and the adapter adds a client surface for its target
// protocol. Ported adapters live in pkgs/.
type protocolAdapterSpec struct {
	upstreamProtocol string
	clientProtocol   string
}

var protocolAdapters = map[string]protocolAdapterSpec{
	"anthropic2openai": {upstreamProtocol: "anthropic-messages", clientProtocol: "openai-responses"},
}

// validateProtocolAdapter checks an adapter value against the model's
// upstream protocol: the adapter's upstream side must match, so
// protocol=openai-responses with protocolAdapter=anthropic2openai is an error.
func validateProtocolAdapter(adapter, protocol, where string) error {
	if adapter == "" {
		return nil
	}
	spec, ok := protocolAdapters[adapter]
	if !ok {
		return fmt.Errorf("%s: unsupported protocolAdapter %q", where, adapter)
	}
	if spec.upstreamProtocol != protocol {
		return fmt.Errorf("%s: protocolAdapter %q is incompatible with protocol %q (requires %q)", where, adapter, protocol, spec.upstreamProtocol)
	}
	return nil
}

func protocolForPath(path string) string {
	switch path {
	case "/v1/messages":
		return "anthropic-messages"
	case "/v1/responses", "/v1/chat/completions":
		return "openai-responses"
	default:
		return ""
	}
}

func (h *configHandler) lookupRoute(model string) (effectiveHandlerRoute, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	entry, exists := h.routes[model]
	return entry, exists
}

func (h *configHandler) routeSnapshot() []effectiveRoute {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]effectiveRoute(nil), h.models...)
}

// listingRunnerParam carries the client runner a listing request is for. A
// request without it lists every route, variants included.
const listingRunnerParam = "agent-runner"

// parseListingRunner reads the optional runner from a listing request query. A
// missing or empty parameter means "list everything"; a value outside the
// variant vocabulary is a client misconfiguration rather than a request to skip
// filtering, and a repeated parameter names no single runner at all.
func parseListingRunner(r *http.Request) (string, error) {
	values := r.URL.Query()[listingRunnerParam]
	if len(values) > 1 {
		return "", fmt.Errorf("%s given %d times (want one)", listingRunnerParam, len(values))
	}
	runner := ""
	if len(values) == 1 {
		runner = strings.TrimSpace(values[0])
	}
	if runner == "" || containsString(supportedAgentRunners, runner) {
		return runner, nil
	}
	return "", fmt.Errorf("unsupported %s %q (want %s)", listingRunnerParam, runner, strings.Join(supportedAgentRunners, ", "))
}

// listedRoutes returns the route table one listing response describes: every
// route when the request names no runner, otherwise only the routes that runner
// can use, sorted by client model name.
func (h *configHandler) listedRoutes(r *http.Request) ([]effectiveRoute, error) {
	runner, err := parseListingRunner(r)
	if err != nil {
		return nil, err
	}
	routes := h.routeSnapshot()
	if runner != "" {
		routes = routesForAgentRunner(routes, runner)
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].clientModelName < routes[j].clientModelName })
	return routes, nil
}

func (h *configHandler) serveModelsV2(w http.ResponseWriter, r *http.Request) {
	routes, err := h.listedRoutes(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	data := make([]map[string]any, 0, len(routes))
	for _, route := range routes {
		backend := "responses"
		if route.protocol == "anthropic-messages" {
			backend = "messages"
		}
		entry := map[string]any{
			"id":          route.clientModelName,
			"model":       route.clientModelName,
			"name":        listingDisplayName(route),
			"base_url":    h.endpoint,
			"api_backend": backend,
		}
		if route.contextWindow != nil {
			entry["context_window"] = *route.contextWindow
		}
		data = append(data, entry)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (h *configHandler) serveModels(w http.ResponseWriter, r *http.Request) {
	routes, err := h.listedRoutes(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	data := make([]map[string]any, 0, len(routes))
	for _, route := range routes {
		data = append(data, openAIModelObject(route))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

func listingDisplayName(route effectiveRoute) string {
	if route.displayName != "" {
		return route.displayName
	}
	return route.clientModelName
}

func openAIModelObject(route effectiveRoute) map[string]any {
	object := map[string]any{
		"id":     route.clientModelName,
		"object": "model",
	}
	if route.provider.Name != "" {
		object["owned_by"] = route.provider.Name
	}
	if route.protocol != "" {
		object["protocol"] = route.protocol
	}
	if route.providerModelName != "" {
		object["provider_model"] = route.providerModelName
	}
	if route.displayName != "" {
		object["display_name"] = route.displayName
	}
	if route.contextWindow != nil {
		object["context_window"] = *route.contextWindow
	}
	if route.maxTokens != nil {
		object["max_tokens"] = *route.maxTokens
	}
	if len(route.input) > 0 {
		object["input_modalities"] = append([]string(nil), route.input...)
	}
	if route.reasoning.Disabled {
		object["reasoning"] = map[string]any{"disabled": true}
	} else if route.reasoning.DefaultEffort != "" {
		efforts := make([]string, 0, len(route.reasoning.EffortsMapping))
		for effort := range route.reasoning.EffortsMapping {
			efforts = append(efforts, effort)
		}
		sort.Strings(efforts)
		object["reasoning"] = map[string]any{
			"disabled":       false,
			"default_effort": route.reasoning.DefaultEffort,
			"efforts":        efforts,
		}
	}
	return object
}
