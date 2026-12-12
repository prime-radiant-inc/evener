package requestutil

import "primeradiant.com/evener/llm/registry"

// ModelListCapabilities is the capability object of a /models row: the
// gateway shape (lunaroute's vision/reasoning/tools verdicts) plus the
// account-roster shape (family, limits, supports) the Copilot subscription
// publishes.
type ModelListCapabilities struct {
	GatewayCapabilities
	Family string `json:"family"`
	Limits struct {
		MaxPromptTokens int `json:"max_prompt_tokens"`
		MaxOutputTokens int `json:"max_output_tokens"`
	} `json:"limits"`
	Supports struct {
		ToolCalls *bool `json:"tool_calls"`
		Vision    *bool `json:"vision"`
		Reasoning *bool `json:"reasoning"`
	} `json:"supports"`
}

// ModelListEntry is one /v1/models row as every route decodes it: the union
// of the limit and fact spellings the chatcompletions and responses readers
// have met. OpenRouter's shape carries context_length, the top-level
// limit spellings and the top_provider object; the Codex backend spells the
// window and token caps max_context_window and input_token_limit /
// output_token_limit; the Copilot subscription roster carries its account
// limits under capabilities.limits; a local server may cap output under a
// limits object and state the reasoning fact as a plain boolean. Each field
// is absent, and therefore advertises nothing, wherever a server does not
// state it. A route that decoded only its own spellings dropped the rest on
// arrival; the union row keeps a gateway's facts from depending on which
// route listed it.
type ModelListEntry struct {
	ID      string `json:"id"`
	Slug    string `json:"slug"`
	Model   string `json:"model"`
	OwnedBy string `json:"owned_by"`

	ContextLength    int `json:"context_length"`
	ContextWindow    int `json:"context_window"`
	MaxContextWindow int `json:"max_context_window"`

	MaxInputTokens  int `json:"max_input_tokens"`
	InputTokenLimit int `json:"input_token_limit"`

	MaxCompletionTokens int `json:"max_completion_tokens"`
	MaxOutputTokens     int `json:"max_output_tokens"`
	OutputTokenLimit    int `json:"output_token_limit"`

	SupportedParameters []string              `json:"supported_parameters"`
	SupportedEndpoints  *[]string             `json:"supported_endpoints"`
	ModelPickerEnabled  *bool                 `json:"model_picker_enabled"`
	Architecture        GatewayArchitecture   `json:"architecture"`
	Capabilities        ModelListCapabilities `json:"capabilities"`
	Policy              struct {
		State string `json:"state"`
	} `json:"policy"`
	Reasoning                ListedReasoning       `json:"reasoning"`
	SupportedReasoningLevels ListedReasoningLevels `json:"supported_reasoning_levels"`
	DefaultReasoningLevel    string                `json:"default_reasoning_level"`
	Limits                   ListedLimits          `json:"limits"`
	ClientCompat             GatewayClientCompat   `json:"client_compat"`
	InputModalities          []string              `json:"input_modalities"`
	Pricing                  struct {
		Prompt     string `json:"prompt"`
		Completion string `json:"completion"`
	} `json:"pricing"`
	TopProvider struct {
		MaxCompletionTokens *int `json:"max_completion_tokens"`
	} `json:"top_provider"`
}

// ApplyLimitCaps fills the three limit caps from the row's spellings, each
// taking the first positive value in one precedence chain shared by every
// route. The chains keep the orders both routes' tests pinned —
// context_length before context_window (the chat reader's), context_window
// before max_context_window (the responses reader's) — and append the other
// route's spellings behind them, so a chain never drops a cap a route
// previously read; a row carrying spellings from both orders resolves by
// the chat reader's, which the union made canonical. The account's prompt
// limit fills both the window and the input cap: it is the account's own
// statement of each, and on the roster it outranks the row's input
// spellings the way the chat reader always let it.
func (m ModelListEntry) ApplyLimitCaps(caps *registry.Caps) {
	if w := FirstPositiveInt(m.ContextLength, m.ContextWindow, m.MaxContextWindow, m.Capabilities.Limits.MaxPromptTokens); w > 0 {
		caps.ContextWindow = new(w)
	}
	if i := FirstPositiveInt(m.Capabilities.Limits.MaxPromptTokens, m.MaxInputTokens, m.InputTokenLimit); i > 0 {
		caps.MaxInputTokens = new(i)
	}
	if o := FirstPositiveInt(PositivePointerInt(m.TopProvider.MaxCompletionTokens), m.MaxCompletionTokens, m.MaxOutputTokens, m.OutputTokenLimit, m.Capabilities.Limits.MaxOutputTokens, m.Limits.MaxOutputTokens); o > 0 {
		caps.MaxOutputTokens = new(o)
	}
}
