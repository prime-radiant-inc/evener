package provider

import (
	"maps"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/wirenames"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Profile is what the agent reads about the model it drives (spec §7.5):
// the registry's Resolved record plus the tool definitions, doc files, and
// per-session overrides that follow from its surface. Construct one with
// Resolve or FromResolved; the zero value is not usable.
type Profile struct {
	res      registry.Resolved
	registry *registry.Registry

	toolDefs    []llm.ToolDefinition
	toolNameMap map[string]string // canonical → provider-specific
	docFiles    []string
	cheapModel  string
	// communicateOutputBound records an explicit result schema or decision enum,
	// even when the bound schema has the default envelope's shape.
	communicateOutputBound bool
	// cheapProvider routes auxiliary "side calls" (naming, summarization,
	// web_fetch Q&A) to a different instance than the main model. Empty means
	// the main model's instance. Set via WithCheapModel("instance/model").
	cheapProvider string
	// rowFactsInherited marks a profile whose model id was applied without a
	// catalog row of its own (withModelID): the row facts describe the row the
	// profile was cloned from, not the named model, so they cannot vouch for
	// what that model sees.
	rowFactsInherited bool
	// externalToolResultImages marks a profile built for an external ACP harness
	// whose MCP client accepts inline image tool-result blocks.
	externalToolResultImages bool
}

// ExternalHarnessProfileOptions configures a synthetic Profile used when a
// ToolsOnly Session serves Evener's tool surface and system prompt to an
// external ACP harness.
type ExternalHarnessProfileOptions struct {
	HarnessID        string
	ToolNameMap      map[string]string
	DocFiles         []string
	ToolResultImages bool
}

// NewExternalHarnessProfile constructs a Profile for an external ACP harness
// without touching the embedded LLM registry. It exposes Evener's full exact-
// editing + directory-listing tool set and applies ToolNameMap to model-facing
// prompt and tool-wire names.
func NewExternalHarnessProfile(opts ExternalHarnessProfileOptions) *Profile {
	model := strings.TrimSpace(opts.HarnessID)
	if model == "" {
		model = "external"
	}
	modalities := []string{"text"}
	if opts.ToolResultImages {
		modalities = append(modalities, "image")
	}
	res := registry.Resolved{
		Instance: "acp",
		ModelID:  model,
		Model:    registry.Model{ID: model},
		Surface:  "external",
		Caps: registry.Caps{
			InputModalities: modalities,
		},
	}
	docs := cloneStringSlice(opts.DocFiles)
	if len(docs) == 0 {
		docs = []string{"AGENTS.md"}
	}
	var nameMap map[string]string
	if len(opts.ToolNameMap) > 0 {
		nameMap = maps.Clone(opts.ToolNameMap)
	}
	p := &Profile{
		res:                      res,
		registry:                 EmbeddedRegistry(),
		docFiles:                 docs,
		toolNameMap:              nameMap,
		externalToolResultImages: opts.ToolResultImages,
	}
	p.toolDefs = toolDefinitionsForCapabilities(geminiStyleCapabilities, nil)
	return p
}

// FromResolved wraps a resolved record. r re-resolves for WithModel and
// CrossProviderRef; nil means the embedded registry.
func FromResolved(res registry.Resolved, r *registry.Registry) *Profile {
	if r == nil {
		r = EmbeddedRegistry()
	}
	p := &Profile{res: res, registry: r}
	p.docFiles, p.toolNameMap = surfaceConventions(res.Surface)
	p.toolDefs = toolDefinitionsForCapabilities(p.capabilities(), p.ReasoningEffortLevels())
	return p
}

// NewOpenAIProfile is the openai/<model> profile on the embedded registry:
// the fixture every session test starts from and CoreToolNames' input. It
// panics only when the embedded registry itself fails to load.
func NewOpenAIProfile(model string) *Profile {
	p, err := Resolve(EmbeddedRegistry(), "openai/"+strings.TrimSpace(model))
	if err != nil {
		panic("provider: NewOpenAIProfile: " + err.Error())
	}
	return p
}

// surfaceConventions are the trained-for vendor conventions (spec §7.5):
// the project doc files and the tool names a surface expects.
func surfaceConventions(surface string) (docFiles []string, toolNameMap map[string]string) {
	switch surface {
	case registry.SurfaceOpenAI:
		return []string{"AGENTS.md", ".codex/instructions.md"}, wirenames.ForSurface(surface)
	case registry.SurfaceAnthropic:
		return []string{"CLAUDE.md", "AGENTS.md"}, nil
	case registry.SurfaceGoogle:
		return []string{"GEMINI.md", "AGENTS.md"}, wirenames.ForSurface(surface)
	default:
		return []string{"AGENTS.md"}, nil
	}
}

// capabilities is the surface's tool set.
func (p *Profile) capabilities() []toolCapability {
	switch p.res.Surface {
	case registry.SurfaceOpenAI:
		return openAICodexCapabilities
	case registry.SurfaceGoogle:
		return geminiStyleCapabilities
	default:
		return anthropicStyleCapabilities
	}
}

type toolCapability string

const (
	capabilityFiles            toolCapability = "files"
	capabilityCodexEditing     toolCapability = "codex_editing"
	capabilityExactEditing     toolCapability = "exact_editing"
	capabilityShellSearch      toolCapability = "shell_search"
	capabilityDirectoryListing toolCapability = "directory_listing"
	capabilityJobControl       toolCapability = "job_control"
	capabilityWorkflow         toolCapability = "workflow"
	capabilityWebFetch         toolCapability = "web_fetch"
)

// Keep in sync with agent.WatchEventKindNames / agent.modelEventKinds. The
// provider package cannot import agent, but provider-advertised job_watch must
// describe the same model-facing event vocabulary as the registered tool.
var jobWatchEventKindNames = []string{"assistant.tool", "communicate", "job.notification"}

var (
	openAICodexCapabilities = []toolCapability{
		capabilityFiles,
		capabilityCodexEditing,
		capabilityShellSearch,
		capabilityJobControl,
		capabilityWorkflow,
		capabilityWebFetch,
	}
	anthropicStyleCapabilities = []toolCapability{
		capabilityFiles,
		capabilityExactEditing,
		capabilityShellSearch,
		capabilityJobControl,
		capabilityWorkflow,
		capabilityWebFetch,
	}
	geminiStyleCapabilities = []toolCapability{
		capabilityFiles,
		capabilityExactEditing,
		capabilityShellSearch,
		capabilityDirectoryListing,
		capabilityJobControl,
		capabilityWorkflow,
		capabilityWebFetch,
	}
)

func cloneStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	return append([]string(nil), in...)
}

func cloneToolDefinition(td llm.ToolDefinition) llm.ToolDefinition {
	td.Parameters = tool.CloneSchemaMap(td.Parameters)
	return td
}

func toolDefinitionsForCapabilities(capabilities []toolCapability, efforts []string) []llm.ToolDefinition {
	enabled := make(map[toolCapability]bool, len(capabilities))
	for _, capability := range capabilities {
		enabled[capability] = true
	}

	var defs []llm.ToolDefinition
	add := func(td llm.ToolDefinition) {
		defs = append(defs, cloneToolDefinition(td))
	}

	if enabled[capabilityFiles] {
		add(tool.DefReadFile())
	}
	if enabled[capabilityCodexEditing] {
		add(tool.DefApplyPatch())
	}
	if enabled[capabilityFiles] {
		add(tool.DefWriteFile())
	}
	if enabled[capabilityExactEditing] {
		add(tool.DefEditFile())
	}
	if enabled[capabilityShellSearch] {
		add(tool.DefShell())
		add(tool.DefGrep())
		add(tool.DefGlob())
	}
	if enabled[capabilityDirectoryListing] {
		add(tool.DefListDir())
	}
	if enabled[capabilityJobControl] {
		add(tool.DefJobStatus())
		add(tool.DefJobList())
		add(tool.DefJobStop())
		add(tool.DefDelegate())
		add(tool.DefJobWatch(jobWatchEventKindNames))
		add(tool.DefDelegateSend())
	}
	if enabled[capabilityWorkflow] {
		add(tool.DefTaskList(efforts))
	}
	if enabled[capabilityWebFetch] {
		add(tool.DefWebFetch())
	}
	if enabled[capabilityWorkflow] {
		add(tool.DefCommunicate())
		add(tool.DefUseSkill())
	}
	return defs
}

// ID is the instance name; Model the requested model id.
func (p *Profile) ID() string { return p.res.Instance }

// Model is the model id the profile drives, as the caller asked for it.
func (p *Profile) Model() string { return p.res.ModelID }

// Resolved is the registry record the profile wraps.
func (p *Profile) Resolved() registry.Resolved { return p.res }

// Surface is the agent-facing vendor family the model was trained for; it,
// Protocol, and ProviderID are the three registry keys the agent branches on
// (spec §7.5).
func (p *Profile) Surface() string { return p.res.Surface }

// Protocol is the wire protocol the profile's instance speaks.
func (p *Profile) Protocol() string { return p.res.Protocol }

// ProviderID is the registry provider id behind the instance.
func (p *Profile) ProviderID() string { return p.res.ProviderID }

// ToolDefinitions returns the profile's tool schemas by their canonical names.
// Provider-specific renaming (via ToolNameMap) and the shared intent parameter
// are applied by the agent when advertising tools to the model, not here.
func (p *Profile) ToolDefinitions() []llm.ToolDefinition {
	return append([]llm.ToolDefinition{}, p.toolDefs...)
}

// ToolNameMap returns the canonical→provider-specific tool name mapping.
// Returns nil for surfaces that use canonical names (e.g. Anthropic).
func (p *Profile) ToolNameMap() map[string]string {
	if len(p.toolNameMap) == 0 {
		return nil
	}
	m := make(map[string]string, len(p.toolNameMap))
	maps.Copy(m, p.toolNameMap)
	return m
}

// ProjectDocFiles returns the project-doc filenames this surface loads from
// the working directory (e.g. CLAUDE.md, AGENTS.md), in priority order.
func (p *Profile) ProjectDocFiles() []string {
	return append([]string{}, p.docFiles...)
}

// ContextWindowSize is the row's window, or 0 when unknown (spec §7.3). The
// context manager budgets an unknown window against a conservative assumed
// window instead of running without one (issue #4564); callers that need the
// fact itself still see 0 here.
func (p *Profile) ContextWindowSize() int {
	if p.res.Caps.ContextWindow != nil {
		return *p.res.Caps.ContextWindow
	}
	return 0
}

// ContextWindowSourceAssumed names the source of a window nothing supplied:
// the session budgets against the context manager's assumed window instead.
const ContextWindowSourceAssumed = "assumed"

// ContextWindowSource says where ContextWindowSize came from: "live",
// "overlay", "config" or "snapshot" (registry.ContextWindowSource),
// ContextWindowSourceAssumed when the window is unknown, or "" for a profile
// carrying a window without provenance.
func (p *Profile) ContextWindowSource() string {
	if p.ContextWindowSize() <= 0 {
		return ContextWindowSourceAssumed
	}
	return registry.ContextWindowSource(p.res.Provenance["ContextWindow"])
}

// CompactionThreshold is the row's auto-compaction trigger in input tokens, or
// 0 when the row sets none, the profile inherited another row's facts
// (withModelID), or the threshold reaches or exceeds the row's hard input
// ceiling.
func (p *Profile) CompactionThreshold() int {
	if p == nil || p.rowFactsInherited || p.res.Caps.CompactionThreshold == nil || *p.res.Caps.CompactionThreshold <= 0 {
		return 0
	}
	if ceiling := p.res.Caps.InputCeiling(); ceiling > 0 && *p.res.Caps.CompactionThreshold >= ceiling {
		return 0
	}
	return *p.res.Caps.CompactionThreshold
}

// CheapContextWindowSize is the configured cheap model's window, or 0 when no
// cheap model is configured or its row names no window.
func (p *Profile) CheapContextWindowSize() int {
	if caps, ok := p.cheapCaps(); ok && caps.ContextWindow != nil {
		return *caps.ContextWindow
	}
	return 0
}

// CheapMaxInputTokens is the configured cheap model's input cap, or 0 when no
// cheap model is configured or its row names no cap.
func (p *Profile) CheapMaxInputTokens() int {
	if caps, ok := p.cheapCaps(); ok && caps.MaxInputTokens != nil {
		return *caps.MaxInputTokens
	}
	return 0
}

// cheapCaps resolves the configured cheap model's row, false when no cheap
// model is configured or the registry does not know it.
func (p *Profile) cheapCaps() (registry.Caps, bool) {
	model := p.ConfiguredCheapModel()
	if model == "" || p.registry == nil {
		return registry.Caps{}, false
	}
	res, err := p.registry.ResolveInstanceModelFacts(p.CheapProvider(), model)
	if err != nil {
		return registry.Caps{}, false
	}
	return res.Caps, true
}

// MaxInputTokens is the row's input cap, or 0 when the row has none.
func (p *Profile) MaxInputTokens() int {
	if p.res.Caps.MaxInputTokens != nil {
		return *p.res.Caps.MaxInputTokens
	}
	return 0
}

// MaxOutputTokens is the row's output cap, or 0 when the row has none — the
// protocol's own default then governs.
func (p *Profile) MaxOutputTokens() int {
	if p.res.Caps.MaxOutputTokens != nil {
		return *p.res.Caps.MaxOutputTokens
	}
	return 0
}

// SupportsReasoning is false only for an explicit reasoning = false row.
func (p *Profile) SupportsReasoning() bool { return !p.res.Caps.ReasoningDisabled() }

// ReasoningEffortLevels is the row's effort ladder. An empty ladder vouches
// for no level: a builder that spells the effort name omits it, while
// budget-shaped thinking still sizes its budget from the requested effort
// (see llm.VouchedEffort).
func (p *Profile) ReasoningEffortLevels() []string {
	if p.res.Caps.ReasoningDisabled() {
		return nil
	}
	return cloneStringSlice(p.res.Caps.EffortValues)
}

// DefaultReasoningEffort is the effort the model states it runs at when the
// request carries none (spec §7.4), normalized to the canonical vocabulary so
// a hand-written "High" or "off" means what it says. Empty means no source
// states one and the caller applies its own fallback.
func (p *Profile) DefaultReasoningEffort() string {
	return llm.StatedDefaultEffort(p.res.Caps)
}

// SupportsWebSearch reports whether the row serves provider-native web search.
func (p *Profile) SupportsWebSearch() bool { return registry.BoolValue(p.res.Caps.WebSearch) }

// KnowledgeCutoff is the model's training knowledge-cutoff date (YYYY-MM-DD),
// or "" when the row carries none.
func (p *Profile) KnowledgeCutoff() string { return registry.StringValue(p.res.Caps.KnowledgeCutoff) }

// Cost is the row's price per million tokens, or nil when unpriced. The
// pointer aliases the resolved record's own Cost (registry.Resolved's
// alias-don't-mutate rule, llm/registry/types.go), so callers must treat it
// as read-only.
func (p *Profile) Cost() *registry.Cost { return p.res.Caps.Cost }

// InputModalities lists what the model accepts ("text", "image", "pdf", …).
func (p *Profile) InputModalities() []string { return cloneStringSlice(p.res.Caps.InputModalities) }

// AcceptsImageInput reports whether the model's own row declares image
// input. It says the model can be handed an image in a user message (the
// shape the vision side-channel uses); it says nothing about tool results. A
// profile renamed over another row (withModelID) inherits its source row's
// modalities, and inherited image input is not evidence the named model sees
// media, so it does not count.
func (p *Profile) AcceptsImageInput() bool {
	return !p.rowFactsInherited && p.res.Caps.AcceptsModality("image")
}

// AcceptsDocumentInput reports whether the model's own row declares document
// ("pdf") input and its adapter represents this user-message document on the
// wire. Unlike an image — the one user-message shape every protocol vouches
// for — a document needs the protocol check too: the Responses builder writes
// input_file, the Anthropic builder writes a document content block, Google
// writes inlineData/fileData, and the Chat builder writes a file part for
// inline bytes (llm.DeliversUserMessageDocuments). Renamed profiles do not
// count, for the same reason as AcceptsImageInput.
func (p *Profile) AcceptsDocumentInput(doc *llm.DocumentData) bool {
	return !p.rowFactsInherited && p.res.Caps.AcceptsModality("pdf") && llm.DeliversUserMessageDocuments(p.res, doc)
}

// SeesToolResultMedia reports whether the session model receives tool-result
// bytes of this media type inline on the wire: the row declares image input
// and its adapter delivers tool-result media of this type. This is the fact
// that makes inline bytes the vision support — when it holds, a describing
// side-channel would only duplicate what the model already sees. Raster image
// media qualifies on any delivering protocol; a document qualifies on a row
// that declares pdf input and a protocol whose tool-result shape carries one
// (llm.DeliversToolResultMedia: Anthropic only, #4465). A chat-protocol row
// that strips tool-result images, or a Google row without the
// multimodal-tool-results cap, never sees images natively even though it
// accepts image input. A profile whose model id was applied without a catalog
// row of its own inherits its source row's facts; inherited image input is not
// evidence the named model sees media, so the skip requires the model's own
// row.
func (p *Profile) SeesToolResultMedia(mediaType string) bool {
	if p.externalToolResultImages && strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "image/") {
		return true
	}
	return !p.rowFactsInherited && llm.RowSeesToolResultMedia(p.res, mediaType)
}

// Registry is the registry this profile resolved on — the catalog the round
// runner's fallback resolution reads and the same one a session's client
// dispatches on in every production wiring. Sessions compare it against the
// client's to know whether the profile's facts can speak for what the client
// would serve.
func (p *Profile) Registry() *registry.Registry { return p.registry }

// Warnings are the registry's notices for this reference (an uncatalogued
// model, an unresolved variable, a hidden provider).
func (p *Profile) Warnings() []string { return cloneStringSlice(p.res.Warnings) }

// ProviderOptions are the protocol extras the agent adds (spec §7.5):
// parallel tool calls on Responses and the safety settings on Gemini.
// Everything else a request needs is a capability the registry already
// carries, so the other protocols get nothing.
func (p *Profile) ProviderOptions() map[string]any {
	switch p.res.Protocol {
	case registry.ProtocolOpenAIResponses:
		return map[string]any{registry.ProtocolOpenAIResponses: map[string]any{"parallel_tool_calls": true}}
	case registry.ProtocolGoogle:
		return map[string]any{registry.ProtocolGoogle: map[string]any{"safety_settings": []map[string]any{
			{"type": "harassment", "threshold": "block_only_high"},
			{"type": "hate_speech", "threshold": "block_only_high"},
			{"type": "sexually_explicit", "threshold": "block_only_high"},
			{"type": "dangerous_content", "threshold": "block_only_high"},
		}}}
	}
	return nil
}

// CheapModel is the configured cheap model, else the instance's curated or
// configured cheap_model, else the model itself. An authoritative account
// roster that omits the curated cheap model uses the session model instead:
// the subscription, not the bundled catalog, says which ids it serves. An
// explicit cheap override is the user's, so it is never substituted.
func (p *Profile) CheapModel() string {
	if m := strings.TrimSpace(p.cheapModel); m != "" {
		return m
	}
	if p.res.CheapModel != "" && !p.curatedCheapModelAbsent() {
		return p.res.CheapModel
	}
	return p.Model()
}

// curatedCheapModelAbsent reports that the instance's authoritative live
// roster has answered and does not list the curated cheap model.
func (p *Profile) curatedCheapModelAbsent() bool {
	if p == nil || p.registry == nil || p.res.CheapModel == "" {
		return false
	}
	listing, ok := p.registry.LiveListingFor(p.ID())
	if !ok || !listing.Authoritative {
		return false
	}
	for _, row := range listing.Rows {
		if strings.EqualFold(strings.TrimSpace(row.ID), strings.TrimSpace(p.res.CheapModel)) {
			return false
		}
	}
	return true
}

// ConfiguredCheapModel returns the auxiliary model explicitly set via
// WithCheapModel, or "" if none was configured. Unlike CheapModel it does not
// fall back to the instance's cheap_model, so callers can detect whether a
// cheap model was configured at all (e.g. to decide whether to run session
// naming).
func (p *Profile) ConfiguredCheapModel() string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(p.cheapModel)
}

// CheapProvider returns the instance name that auxiliary side calls should
// route to: the explicitly configured cross-instance cheap provider, or the
// main profile's own instance when none is set (the default).
func (p *Profile) CheapProvider() string {
	if p == nil {
		return ""
	}
	if cp := strings.TrimSpace(p.cheapProvider); cp != "" {
		return cp
	}
	return p.ID()
}

// CheapModelRef returns the (instance, model) pair for auxiliary side calls,
// resolving the instance via CheapProvider and the model via CheapModel. Sites
// that issue a cheap completion route on this pair so the cheap model can live
// on a different instance than the main model.
func (p *Profile) CheapModelRef() (provider, model string) {
	return p.CheapProvider(), p.CheapModel()
}

// CheapModelRefString returns the configured cheap model as a WithCheapModel ref
// ("instance/model" when cross-instance, else the bare model), or "" when no
// cheap model is configured. It is the persistable form: feeding the result back
// to WithCheapModel reproduces the routing, so it survives evener resume. Unlike
// CheapModelRef it does NOT fall back to the instance's cheap_model — an empty
// result means "not configured", matching ConfiguredCheapModel.
func (p *Profile) CheapModelRefString() string {
	if p == nil {
		return ""
	}
	model := strings.TrimSpace(p.cheapModel)
	if model == "" {
		return ""
	}
	if cp := strings.TrimSpace(p.cheapProvider); cp != "" {
		return cp + "/" + model
	}
	return model
}

// WithResolved returns a copy carrying a fresh record for the same instance
// (after a live listing was applied); the communicate schema and the
// cheap-model routing stay. Rebuilding from the record is what
// resyncs the task_list effort enum to the new ladder.
func (p *Profile) WithResolved(res registry.Resolved) *Profile {
	if p == nil {
		return nil
	}
	next := FromResolved(res, p.registry)
	return next.WithCommunicateOverridesFrom(p).withCheapModelFrom(p)
}

// CrossProviderRef reports whether ref ("<prefix>/<model>") names another
// instance: the prefix differs from this instance and this instance does not
// serve the whole ref as a model id — a namespaced id the instance serves
// (OpenRouter's "anthropic/claude-opus-5") stays on the instance. Such a ref
// is the session resolver's job, not WithModel's.
func (p *Profile) CrossProviderRef(ref string) bool {
	ref = strings.TrimSpace(ref)
	prefix, _, ok := strings.Cut(ref, "/")
	if !ok || strings.EqualFold(prefix, p.ID()) {
		return false
	}
	res, err := p.registry.Resolve(p.ID() + "/" + ref)
	return err != nil || res.Synthesized
}

// WithModel returns the profile for another model on the same instance,
// re-resolved so every cap follows the model; a redundant self-prefix is
// stripped, a cross-instance ref is kept verbatim for the session resolver,
// and an unresolvable id (the Codex allowlist) is kept verbatim so the
// membership check reports it.
func (p *Profile) WithModel(model string) *Profile {
	model = strings.TrimSpace(model)
	if model == "" {
		model = p.Model()
	}
	if prefix, rest, ok := strings.Cut(model, "/"); ok {
		switch {
		case strings.EqualFold(prefix, p.ID()):
			model = rest
		case p.CrossProviderRef(model):
			return p.withModelID(model)
		}
	}
	res, err := p.registry.Resolve(p.ID() + "/" + model)
	if err != nil {
		return p.withModelID(model)
	}
	next := FromResolved(res, p.registry)
	return next.WithCommunicateOverridesFrom(p).withCheapModelFrom(p)
}

// withModelID renames the model on a shallow clone, for a reference the
// registry cannot resolve on this instance: the caller that asked for it owns
// reporting why.
func (p *Profile) withModelID(model string) *Profile {
	clone := *p
	clone.res.ModelID, clone.res.WireID = model, model
	clone.rowFactsInherited = true
	return &clone
}

// withCheapModelFrom carries the cheap-model routing (set via WithCheapModel)
// from original onto p. A re-resolve starts from the record alone, so it must
// restore them or side calls (naming, summarization, web-fetch) lose their
// configured cheap model.
func (p *Profile) withCheapModelFrom(original *Profile) *Profile {
	if p == nil || original == nil {
		return p
	}
	p.cheapModel = original.cheapModel
	p.cheapProvider = original.cheapProvider
	return p
}

// HasCommunicateOutputOverride reports whether the profile explicitly bound
// a result schema or allowed decisions for communicate.
func (p *Profile) HasCommunicateOutputOverride() bool {
	return p != nil && p.communicateOutputBound
}

// WithCommunicateOverridesFrom returns a copy of p whose communicate tool
// definition is replaced by original's, when original defines one.
func (p *Profile) WithCommunicateOverridesFrom(original *Profile) *Profile {
	if p == nil || original == nil {
		return p
	}

	var origCommunicate *llm.ToolDefinition
	for i := range original.toolDefs {
		if original.toolDefs[i].Name == "communicate" {
			origCommunicate = &original.toolDefs[i]
			break
		}
	}
	if origCommunicate == nil {
		return p
	}

	defs := append([]llm.ToolDefinition(nil), p.toolDefs...)
	replaced := false
	for i := range defs {
		if defs[i].Name == "communicate" {
			defs[i] = *origCommunicate
			replaced = true
			break
		}
	}
	if !replaced {
		// A surface whose defaults don't include communicate (unusual for
		// Evener profiles but possible for custom callers); append it.
		defs = append(defs, *origCommunicate)
	}
	p.toolDefs = defs
	p.communicateOutputBound = original.communicateOutputBound
	return p
}
