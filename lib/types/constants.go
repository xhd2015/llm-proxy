// Package types holds shared constants and path contracts for the public
// llm-proxy library.
package types

const (
	ProviderKindCommandCode = "commandcode"
	ProviderKindCodex       = "codex"
	ProviderKindGrok        = "grok"
	ProviderKindHTTPProxy   = "http-proxy"
)

const (
	ProtocolOpenAIResponses   = "openai-responses"
	ProtocolAnthropicMessages = "anthropic-messages"
)

const (
	PathModels    = "/v1/models"
	PathModelsV2  = "/v1/models-v2"
	PathResponses = "/v1/responses"
	PathMessages  = "/v1/messages"
	PathChat      = "/v1/chat/completions"
	PathAdmin     = "/_llmproxy"
	PathWeb       = "/web"
)

const (
	ModelListingModeStatic  = "static"
	ModelListingModeDynamic = "dynamic"
)
