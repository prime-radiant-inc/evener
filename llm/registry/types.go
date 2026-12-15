// Package registry is the data-driven provider registry: it turns models.dev,
// a curated overlay, and providers.toml into one fully materialized Resolved
// record per instance/model reference. It imports nothing from llm; llm
// imports it. Design: docs/superpowers/specs/2026-08-28-provider-registry-design.md.
package registry

// Protocol identifiers (spec §3). Exactly one Go package implements each.
const (
	ProtocolOpenAIChat      = "openai-chat"
	ProtocolOpenAIResponses = "openai-responses"
	ProtocolAnthropic       = "anthropic"
	ProtocolGoogle          = "google"
)

// Auth schemes (spec §4).
const (
	AuthBearer             = "bearer"
	AuthOptionalBearer     = "optional-bearer"
	AuthHeader             = "header"
	AuthNone               = "none"
	AuthGCPADC             = "gcp-adc"
	AuthOAuthOpenAICodex   = "oauth-openai-codex"
	AuthOAuthGitHubCopilot = "oauth-github-copilot"
)

// Surfaces (spec §3): the agent-facing vendor family a model was trained for.
const (
	SurfaceOpenAI    = "openai"
	SurfaceAnthropic = "anthropic"
	SurfaceGoogle    = "google"
	SurfaceGeneric   = "generic"
)

// EndpointUnsupported is the Transport endpoint value meaning "this endpoint
// does not exist on this transport" (spec §4, §9.1).
const EndpointUnsupported = "-"

// Provider is a named endpoint definition (spec §4). The same struct is used
// for registry records and for user instances.
type Provider struct {
	ID                    string            `json:"id,omitempty"`
	Base                  string            `json:"base,omitempty"`
	InheritModels         *bool             `json:"inherit_models,omitempty"`
	InheritModelsMatching []string          `json:"inherit_models_matching,omitempty"`
	Implicit              *bool             `json:"implicit,omitempty"`
	Name                  string            `json:"name,omitempty"`
	Doc                   string            `json:"doc,omitempty"`
	Protocol              string            `json:"protocol,omitempty"`
	Surface               string            `json:"surface,omitempty"`
	Family                string            `json:"family,omitempty"`
	Transport             Transport         `json:"transport"`
	APIKeyEnv             []string          `json:"api_key_env,omitempty"`
	APIKey                string            `json:"api_key,omitempty"`
	Headers               map[string]string `json:"headers,omitempty"`
	CredentialHeaders     map[string]string `json:"credential_headers,omitempty"`
	Caps                  Caps              `json:"caps"`
	Models                map[string]Model  `json:"models,omitempty"`
	DefaultModel          string            `json:"default_model,omitempty"`
	CheapModel            string            `json:"cheap_model,omitempty"`
	Disabled              *bool             `json:"disabled,omitempty"`
	Hidden                bool              `json:"hidden,omitempty"`

	// notes are converter warnings that ride through to Resolved.Warnings
	// ("protocol unverified"). Unexported: not part of the data schema.
	notes []string
}

// Model is one row under a provider (spec §4).
type Model struct {
	ID        string            `json:"id,omitempty"`
	WireID    string            `json:"wire_id,omitempty"`
	AliasOf   string            `json:"alias_of,omitempty"`
	Family    string            `json:"family,omitempty"`
	Protocol  string            `json:"protocol,omitempty"`
	Transport *Transport        `json:"transport,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Surface   string            `json:"surface,omitempty"`
	Caps      Caps              `json:"caps"`
	Status    string            `json:"status,omitempty"`
	Hidden    bool              `json:"hidden,omitempty"`
	// Disabled is a user opt-out: a row the config layer disabled is hidden
	// from every listing and fails Resolve. Nil means no layer set it; the
	// last layer to set one wins. On a merged head this carries only the
	// exact row's own fold input — the effective state comes from the
	// layer replay (resolveOn, modelDisabled), which also honors globs.
	Disabled *bool `json:"disabled,omitempty"`
}

// Transport says how to reach an endpoint (spec §4).
type Transport struct {
	Preset              string            `json:"preset,omitempty"`
	Auth                string            `json:"auth,omitempty"`
	AuthHeader          string            `json:"auth_header,omitempty"`
	BaseURL             string            `json:"base_url,omitempty"`
	HostRule            string            `json:"host_rule,omitempty"`
	Endpoint            string            `json:"endpoint,omitempty"`
	StreamEndpoint      string            `json:"stream_endpoint,omitempty"`
	ModelsEndpoint      string            `json:"models_endpoint,omitempty"`
	CodexClientVersion  string            `json:"codex_client_version,omitempty"`
	CountTokensEndpoint string            `json:"count_tokens_endpoint,omitempty"`
	Vars                map[string]string `json:"vars,omitempty"`
	VarsEnv             map[string]string `json:"vars_env,omitempty"`
	Body                map[string]any    `json:"body,omitempty"`
}

// Caps is the flat capability record shared by every protocol (spec §4.1).
// Pointer fields distinguish "unset" from false/0 at every layer.
type Caps struct {
	// Model facts. This block plus Surface and Family is what an alias row
	// inherits (spec §4.2).
	ContextWindow       *int     `toml:"context_window" json:"context_window,omitempty"`
	MaxInputTokens      *int     `toml:"max_input_tokens" json:"max_input_tokens,omitempty"`
	CompactionThreshold *int     `toml:"compaction_threshold" json:"compaction_threshold,omitempty"`
	MaxOutputTokens     *int     `toml:"max_output_tokens" json:"max_output_tokens,omitempty"`
	Tools               *bool    `toml:"tools" json:"tools,omitempty"`
	StructuredOutput    *bool    `toml:"structured_output" json:"structured_output,omitempty"`
	Sampling            *bool    `toml:"sampling" json:"sampling,omitempty"`
	Reasoning           *bool    `toml:"reasoning" json:"reasoning,omitempty"`
	ReasoningControls   []string `toml:"reasoning_controls" json:"reasoning_controls,omitempty"`
	EffortValues        []string `toml:"effort_values" json:"effort_values,omitempty"`
	// EffortParameterUnsupported records a gateway's explicit statement that
	// the model takes no effort parameter at all. It is distinct from
	// toggle-only ReasoningControls, which the catalog also uses for models
	// whose gateway translates a level into a budget: only this flag says the
	// level itself would be rejected.
	EffortParameterUnsupported *bool `toml:"effort_parameter_unsupported" json:"effort_parameter_unsupported,omitempty"`
	// DefaultEffort is the effort the model runs at when nothing configured
	// one — the model's own stated default, not a policy (spec §7.4). Unset
	// means no source states one and the caller applies its own fallback.
	DefaultEffort   *string  `toml:"default_effort" json:"default_effort,omitempty"`
	InputModalities []string `toml:"input_modalities" json:"input_modalities,omitempty"`
	KnowledgeCutoff *string  `toml:"knowledge_cutoff" json:"knowledge_cutoff,omitempty"`
	Cost            *Cost    `toml:"cost" json:"cost,omitempty"`

	// Optional wire fields: JSON path → send (spec §8.2). Key-wise merge.
	Fields map[string]bool `toml:"fields" json:"fields,omitempty"`

	// Structural request shaping.
	MaxTokensField     *string           `toml:"max_tokens_field" json:"max_tokens_field,omitempty"`
	ThinkingFormat     *string           `toml:"thinking_format" json:"thinking_format,omitempty"`
	ThinkingShape      *string           `toml:"thinking_shape" json:"thinking_shape,omitempty"`
	ThinkingDisplay    *string           `toml:"thinking_display" json:"thinking_display,omitempty"`
	ThinkingAlwaysOn   *bool             `toml:"thinking_always_on" json:"thinking_always_on,omitempty"`
	ReasoningField     *string           `toml:"reasoning_field" json:"reasoning_field,omitempty"`
	ReasoningSummary   *string           `toml:"reasoning_summary" json:"reasoning_summary,omitempty"`
	ChatTemplateKwargs map[string]any    `toml:"chat_template_kwargs" json:"chat_template_kwargs,omitempty"`
	FinishReasonMap    map[string]string `toml:"finish_reason_map" json:"finish_reason_map,omitempty"`
	CacheControl       *string           `toml:"cache_control" json:"cache_control,omitempty"`
	CacheTTL           *string           `toml:"cache_ttl" json:"cache_ttl,omitempty"`
	StrictTools        *bool             `toml:"strict_tools" json:"strict_tools,omitempty"`
	ToolChoiceForcing  *bool             `toml:"tool_choice_forcing" json:"tool_choice_forcing,omitempty"`
	// ToolSchemaAnyOfAsOneOf states that the route rejects anyOf in a tool
	// schema and accepts oneOf, so the Chat Completions builder sends each
	// anyOf as a oneOf. It is a wire-shape correction, not a model fact.
	ToolSchemaAnyOfAsOneOf *bool   `toml:"tool_schema_anyof_as_one_of" json:"tool_schema_anyof_as_one_of,omitempty"`
	MaxStopSequences       *int    `toml:"max_stop_sequences" json:"max_stop_sequences,omitempty"`
	ImageDetail            *string `toml:"image_detail" json:"image_detail,omitempty"`
	ResponsesLite          *bool   `toml:"responses_lite" json:"responses_lite,omitempty"`

	// Message transforms (openai-chat).
	AssistantAfterToolResult *bool `toml:"assistant_after_tool_result" json:"assistant_after_tool_result,omitempty"`
	ThinkingAsText           *bool `toml:"thinking_as_text" json:"thinking_as_text,omitempty"`
	EmptyReasoningContent    *bool `toml:"empty_reasoning_content" json:"empty_reasoning_content,omitempty"`
	StripEmptyContent        *bool `toml:"strip_empty_content" json:"strip_empty_content,omitempty"`
	ToolResultName           *bool `toml:"tool_result_name" json:"tool_result_name,omitempty"`
	ToolStream               *bool `toml:"tool_stream" json:"tool_stream,omitempty"`
	SessionAffinityHeaders   *bool `toml:"session_affinity_headers" json:"session_affinity_headers,omitempty"`

	// Protocol features.
	MultimodalToolResults *bool `toml:"multimodal_tool_results" json:"multimodal_tool_results,omitempty"`
	WebSearch             *bool `toml:"web_search" json:"web_search,omitempty"`
	// CombinedSearchAndFunctions says the model family accepts a grounded
	// search tool and function tools in one request. It is registry data
	// rather than a hardcoded id prefix so the family judgement lives with
	// the model rows that state it.
	CombinedSearchAndFunctions *bool `toml:"combined_search_and_functions" json:"combined_search_and_functions,omitempty"`
}

// Cost is $ per million tokens (spec §4.1).
type Cost struct {
	Input      float64    `toml:"input" json:"input,omitempty"`
	Output     float64    `toml:"output" json:"output,omitempty"`
	CacheRead  float64    `toml:"cache_read" json:"cache_read,omitempty"`
	CacheWrite float64    `toml:"cache_write" json:"cache_write,omitempty"`
	Tiers      []CostTier `toml:"tiers" json:"tiers,omitempty"`
}

// CostTier is a context-size pricing tier (spec §4.1).
type CostTier struct {
	InputTokensAbove int     `toml:"input_tokens_above" json:"input_tokens_above,omitempty"`
	Input            float64 `toml:"input" json:"input,omitempty"`
	Output           float64 `toml:"output" json:"output,omitempty"`
	CacheRead        float64 `toml:"cache_read" json:"cache_read,omitempty"`
	CacheWrite       float64 `toml:"cache_write" json:"cache_write,omitempty"`
}

// Credential is what resolution found for an instance (spec §4, §10). Value
// never serializes and is never logged; the continuation scope HMACs it
// (§7.6). Source is safe to print and to store.
type Credential struct {
	Value  string `json:"-"`
	Source string `json:"source,omitempty"` // api_key | credential_headers | store | env:<VAR> | oauth | adc | none
	// AuthoredLayer names the layer providers.toml authors whose variables are
	// unset - "api_key" or "credential_headers" - and is empty otherwise. Such a
	// layer is terminal (spec §10): resolution returns "none" at it without
	// consulting the file store or the environment at all, so a stored key under
	// that name is one nothing reads. It carries no secret (the layer's name, not
	// the variable or its value) and never serializes; the hub's credential
	// writers are its callers, and they skip the name rather than describing a
	// stored key that is dead.
	AuthoredLayer string `json:"-"`
	// MissingReason is the human diagnosis of why a scheme that needs a
	// credential resolved to none, and is empty otherwise. It is display
	// text: callers decide whether a credential is missing from Value and
	// Source, and carry this string only to say why.
	MissingReason string `json:"-"`
}

// Resolved is the fully materialized record adapters consume (spec §4.4).
// Its pointer, slice, and map fields alias registry-internal layer data:
// read them, never mutate them, and copy before changing anything.
// Model.Caps is empty because a row's capabilities live in Resolved.Caps,
// merged across every layer. A prunable field absent from Provenance was
// never set by a layer; it came from the protocol baseline (spec §8.2).
type Resolved struct {
	Instance   string    `json:"instance,omitempty"`
	ProviderID string    `json:"provider_id,omitempty"`
	Protocol   string    `json:"protocol,omitempty"`
	Surface    string    `json:"surface,omitempty"`
	Transport  Transport `json:"transport"`
	// HostDerivedByRule is true when the transport's host rule produced the
	// base URL's authority from its input — today only the vertex-location rule
	// turning GOOGLE_VERTEX_LOCATION into the endpoint host (spec §9.4) — rather
	// than the config naming that host, literally or through a supplied
	// variable. Hidden from JSON: it is resolve's own note to the code that
	// reads the transport afterwards, never part of a wire shape.
	HostDerivedByRule bool              `json:"-"`
	ModelID           string            `json:"model_id,omitempty"`
	WireID            string            `json:"wire_id,omitempty"`
	Model             Model             `json:"model"`
	Caps              Caps              `json:"caps"`
	Headers           map[string]string `json:"headers,omitempty"`
	Credential        Credential        `json:"-"`
	CredentialHeaders map[string]string `json:"-"`
	// CredentialHeaderNames lists the credential headers the launch would
	// actually send, names only: a presence-mode resolution exposes the
	// names — which headers exist decides whether a stored key is sent at
	// all — without expanding the values, whose wire material may be
	// command-bearing and must not run on the hub's read paths (spec
	// §10.1). Sorted; nil outside presence mode, where CredentialHeaders
	// carries the expanded map instead.
	CredentialHeaderNames []string `json:"-"`
	// ShadowedEnvVar names an environment variable that is set but loses to
	// Credential (spec §10); empty when nothing shadows it. Hidden from
	// JSON alongside Credential - a caller that needs it re-exposes it on
	// its own output type, as instanceStatus does for the hub.
	ShadowedEnvVar string            `json:"-"`
	Provenance     map[string]string `json:"provenance,omitempty"`
	Warnings       []string          `json:"warnings,omitempty"`
	// DefaultModel and CheapModel are the instance's curated or configured
	// default_model / cheap_model (spec §6.2, §7.5); the agent's profile reads
	// them instead of a per-provider switch.
	DefaultModel string `json:"default_model,omitempty"`
	CheapModel   string `json:"cheap_model,omitempty"`
	// Synthesized is true when the reference matched no catalog row and no
	// live id (spec §7.3): the row was made up from provider-level caps.
	Synthesized bool `json:"synthesized,omitempty"`
}

// InstanceModel is one row of an instance's model inventory: the catalog id,
// whether the config layer disabled it, whether it exists only in user config
// or carries user customizations, and its effective context window and
// compaction threshold.
type InstanceModel struct {
	ID                  string `json:"id"`
	Disabled            bool   `json:"disabled"`
	AuthoredOnly        bool   `json:"authored_only,omitempty"`
	Customized          bool   `json:"customized,omitempty"`
	ContextWindow       *int   `json:"context_window,omitempty"`
	CompactionThreshold *int   `json:"compaction_threshold,omitempty"`
}

// Ref names an instance/model pair (spec §7).
type Ref struct {
	Instance string `json:"instance,omitempty"`
	Model    string `json:"model,omitempty"`
}

// String renders the reference in instance/model form.
func (r Ref) String() string { return r.Instance + "/" + r.Model }

// BoolValue reads an optional bool cap: nil and false both read as false.
func BoolValue(p *bool) bool { return p != nil && *p }

// StringValue reads an optional string cap: nil reads as "".
func StringValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ReasoningDisabled reports an explicit reasoning = false (spec §7.4): the
// row must send no reasoning control at all. nil means "unknown", which is
// not disabled.
func (c Caps) ReasoningDisabled() bool { return c.Reasoning != nil && !*c.Reasoning }

// InputCeiling returns the smaller positive input token limit from
// MaxInputTokens and ContextWindow, or 0 when neither is positive.
func (c Caps) InputCeiling() int {
	ceiling := 0
	if c.MaxInputTokens != nil && *c.MaxInputTokens > 0 {
		ceiling = *c.MaxInputTokens
	}
	if c.ContextWindow != nil && *c.ContextWindow > 0 && (ceiling == 0 || *c.ContextWindow < ceiling) {
		ceiling = *c.ContextWindow
	}
	return ceiling
}
