// Package models defines the public configuration and report DTOs for llm-proxy.
// It is the config shape accepted by the lib/sdk and lib/http entry points.
package models

import "github.com/xhd2015/llm-proxy/pkgs/modelcatalog"

// Provider and Credential retain the existing modelcatalog JSON shape while
// becoming available through the lib public surface.
type Provider = modelcatalog.Provider
type Credential = modelcatalog.Credential

// Config is the public llm-proxy configuration. JSON tags match the legacy
// standalone config file so existing configs remain interchangeable.
type Config struct {
	Listen       string              `json:"listen,omitempty"`
	Log          string              `json:"log,omitempty"`
	ModelListing *ModelListingConfig `json:"modelListing,omitempty"`
	Stats        *StatsConfig        `json:"stats,omitempty"`
	Sessions     *SessionsConfig     `json:"sessions,omitempty"`
	Providers    []Provider          `json:"providers"`
	Models       []Model             `json:"models"`
}

// ModelListingConfig controls model discovery.
type ModelListingConfig struct {
	Mode            string `json:"mode"`
	RefreshInterval string `json:"refreshInterval,omitempty"`
	ProbeTimeout    string `json:"probeTimeout,omitempty"`
	MissingTTL      string `json:"missingTtl,omitempty"`
	CacheDir        string `json:"cacheDir,omitempty"`
}

// StatsConfig configures the stats sink.
type StatsConfig struct {
	Enabled *bool        `json:"enabled,omitempty"`
	Dir     string       `json:"dir,omitempty"`
	Health  *StatsHealth `json:"health,omitempty"`
}

// StatsHealth configures the dashboard health thresholds.
type StatsHealth struct {
	WaitMs      int64   `json:"waitMs,omitempty"`
	MinRate     float64 `json:"minRate,omitempty"`
	MinCoverage float64 `json:"minCoverage,omitempty"`
}

// SessionsConfig configures conversation dumps.
type SessionsConfig struct {
	Dump *SessionsDump `json:"dump,omitempty"`
}

// SessionsDump identifies who is dumped and where.
type SessionsDump struct {
	Dir                 string               `json:"dir,omitempty"`
	UsersWhitelist      map[string]bool      `json:"usersWhitelist,omitempty"`
	MaxMessageBytes     int                  `json:"maxMessageBytes,omitempty"`
	MaxSessionBytes     int64                `json:"maxSessionBytes,omitempty"`
	TitleGenRecognition *TitleGenRecognition `json:"titleGenRecognition,omitempty"`
}

// TitleGenRecognition identifies session-title requests.
type TitleGenRecognition struct {
	Enabled        bool            `json:"enabled"`
	PromptMatch    *PromptMatch    `json:"promptMatch,omitempty"`
	ToolsMatch     *ToolsMatch     `json:"toolsMatch,omitempty"`
	BudgetMatch    *BudgetMatch    `json:"budgetMatch,omitempty"`
	ReasoningMatch *ReasoningMatch `json:"reasoningMatch,omitempty"`
	Action         *TitleGenAction `json:"action,omitempty"`
}

// PromptMatch matches prompt substrings.
type PromptMatch struct {
	Mode          string   `json:"mode,omitempty"`
	Patterns      []string `json:"patterns,omitempty"`
	MatchSystem   *bool    `json:"matchSystem,omitempty"`
	MatchMessages *bool    `json:"matchMessages,omitempty"`
	CaseSensitive bool     `json:"caseSensitive,omitempty"`
}

// ToolsMatch states the tools a matching request must carry.
type ToolsMatch struct {
	Expect   string   `json:"expect,omitempty"`
	MaxCount *int     `json:"maxCount,omitempty"`
	Names    []string `json:"names,omitempty"`
}

// BudgetMatch bounds the output budget a matching request asks for.
type BudgetMatch struct {
	MaxTokens int `json:"maxTokens,omitempty"`
}

// ReasoningMatch states whether a matching request asks for reasoning.
type ReasoningMatch struct {
	Expect string `json:"expect,omitempty"`
}

// TitleGenAction decides where a recognised title request is stored.
type TitleGenAction struct {
	Tag          string `json:"tag,omitempty"`
	SplitSession *bool  `json:"splitSession,omitempty"`
}

// Input describes one model input modality entry in the legacy config.
type Input struct {
	Type     string `json:"type"`
	Disabled bool   `json:"disabled,omitempty"`
}

// Reasoning configures model reasoning effort selection.
type Reasoning struct {
	Disabled       bool               `json:"disabled,omitempty"`
	DefaultEffort  string             `json:"defaultEffort,omitempty"`
	EffortsMapping map[string]*string `json:"effortsMapping,omitempty"`
}

// Model describes one configured model route.
type Model struct {
	Protocol          string            `json:"protocol"`
	Provider          string            `json:"provider"`
	ProviderModelName string            `json:"providerModelName"`
	ClientModelName   string            `json:"clientModelName,omitempty"`
	DisplayName       string            `json:"displayName,omitempty"`
	ProtocolAdapter   string            `json:"protocolAdapter,omitempty"`
	BaseInstructions  string            `json:"baseInstructions,omitempty"`
	Inputs            []Input           `json:"inputs,omitempty"`
	ContextWindow     *int              `json:"contextWindow,omitempty"`
	MaxTokens         *int              `json:"maxTokens,omitempty"`
	Compat            map[string]bool   `json:"compat,omitempty"`
	Reasoning         *Reasoning        `json:"reasoning,omitempty"`
	NoImage           *bool             `json:"noImage,omitempty"`
	AdjustUsageForDSH *bool             `json:"adjustUsageForDSH,omitempty"`
	FeedToGrokCli     *bool             `json:"feedToGrokCli,omitempty"`
	EffortMapping     map[string]string `json:"effortMapping,omitempty"`
	Excluded          *bool             `json:"excluded,omitempty"`
	Variants          []Variant         `json:"variants,omitempty"`
}

// Variant describes one model variant in the legacy config.
type Variant struct {
	ClientModelName   string            `json:"clientModelName"`
	AgentRunners      []string          `json:"agentRunners,omitempty"`
	DisplayName       string            `json:"displayName,omitempty"`
	ProtocolAdapter   string            `json:"protocolAdapter,omitempty"`
	BaseInstructions  string            `json:"baseInstructions,omitempty"`
	Inputs            []Input           `json:"inputs,omitempty"`
	ContextWindow     *int              `json:"contextWindow,omitempty"`
	MaxTokens         *int              `json:"maxTokens,omitempty"`
	Compat            map[string]bool   `json:"compat,omitempty"`
	Reasoning         *Reasoning        `json:"reasoning,omitempty"`
	NoImage           *bool             `json:"noImage,omitempty"`
	AdjustUsageForDSH *bool             `json:"adjustUsageForDSH,omitempty"`
	FeedToGrokCli     *bool             `json:"feedToGrokCli,omitempty"`
	EffortMapping     map[string]string `json:"effortMapping,omitempty"`
}
