package registry

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// protocolDefaults are the endpoint paths a protocol uses when the
// transport sets none (spec §6.1).
var protocolDefaults = map[string]Transport{
	ProtocolOpenAIChat:      {Endpoint: "/chat/completions", StreamEndpoint: "/chat/completions", ModelsEndpoint: "/models", CountTokensEndpoint: EndpointUnsupported},
	ProtocolOpenAIResponses: {Endpoint: "/responses", StreamEndpoint: "/responses", ModelsEndpoint: "/models", CountTokensEndpoint: EndpointUnsupported},
	ProtocolAnthropic:       {Endpoint: "/messages", StreamEndpoint: "/messages", ModelsEndpoint: "/models", CountTokensEndpoint: "/messages/count_tokens"},
	ProtocolGoogle:          {Endpoint: "/interactions", StreamEndpoint: "/interactions", ModelsEndpoint: "/models", CountTokensEndpoint: EndpointUnsupported},
}

// nonChatPatterns identifies live listing ids that are not text models
// (spec §5); the one list every listing filter reads, via IsChatModelID.
var nonChatPatterns = []string{"embedding", "whisper", "tts", "dall-e", "moderation", "audio", "transcribe", "image", "realtime", "davinci", "babbage", "sora"}

// IsChatModelID reports whether a live listing id names a text model.
func IsChatModelID(id string) bool {
	lower := strings.ToLower(id)
	if lower == "" {
		return false
	}
	for _, p := range nonChatPatterns {
		if strings.Contains(lower, p) {
			return false
		}
	}
	return true
}

// vertexGlobalOnly names the model families Vertex serves only from the
// global and us/eu endpoints, each with the regional limitation its warning
// states. Anthropic's regional endpoints stop at Sonnet 4.6 (spec §9.4);
// Gemini 3 and later are global-only today.
var vertexGlobalOnly = []vertexGlobalOnlyFamily{
	{detail: "supports Claude Sonnet 4.6 and earlier", patterns: []string{
		"claude-opus-4-7", "claude-opus-4-8", "claude-opus-5", "claude-sonnet-5", "claude-fable-5", "claude-mythos",
	}},
	{detail: "does not serve Gemini 3 or later", patterns: []string{"gemini-3"}},
}

// vertexGlobalOnlyFamily is one such family: the id substrings it covers and
// the regional limitation the warning spells out.
type vertexGlobalOnlyFamily struct {
	detail   string
	patterns []string
}

// vertexGlobalOnlyDetail returns the regional limitation for wireID when it
// names a family Vertex serves only from the global and us/eu endpoints.
func vertexGlobalOnlyDetail(wireID string) (string, bool) {
	for _, family := range vertexGlobalOnly {
		if slices.ContainsFunc(family.patterns, func(p string) bool { return familyCovers(p, wireID) }) {
			return family.detail, true
		}
	}
	return "", false
}

// familyCovers reports whether an id belongs to the family a pattern names:
// the pattern appears at a boundary — followed by the end of the id or by a
// separator — so "gemini-3" covers gemini-3.8-flash and gemini-3-pro-preview
// while a longer number (gemini-30) is a different family.
func familyCovers(pattern, wireID string) bool {
	if pattern == "" {
		return false
	}
	for start := 0; start+len(pattern) <= len(wireID); start++ {
		if !strings.HasPrefix(wireID[start:], pattern) {
			continue
		}
		if rest := wireID[start+len(pattern):]; rest == "" || strings.ContainsRune(".-:@", rune(rest[0])) {
			return true
		}
	}
	return false
}

// IsVertexGlobalOnly reports whether wireID names a model Vertex serves only
// from its global and us/eu endpoints — the same knowledge resolve uses for
// its regional warning, exported for callers that must tell a regional
// "not served here" apart from a genuine access failure.
func IsVertexGlobalOnly(wireID string) bool {
	_, ok := vertexGlobalOnlyDetail(wireID)
	return ok
}

var vertexInteractionsUnsupportedGemini = map[string]bool{
	"gemini-3-flash-preview": true,
	"gemini-3-pro-preview":   true,
}

// VertexSupportsGeminiModel reports whether id is a Gemini model supported on
// Vertex AI's /interactions endpoint (Gemini 3.1+ and 4.x, excluding 1.x, 2.x,
// and Vertex generateContent-only 3.0 preview IDs).
func VertexSupportsGeminiModel(id string) bool {
	norm := strings.ToLower(strings.TrimSpace(id))
	if norm == "" {
		return true
	}
	if strings.HasPrefix(norm, "gemini-1.") || strings.HasPrefix(norm, "gemini-1-") || norm == "gemini-1" ||
		strings.HasPrefix(norm, "gemini-2.") || strings.HasPrefix(norm, "gemini-2-") || norm == "gemini-2" {
		return false
	}
	base := StripDatedSuffix(strings.TrimSuffix(norm, "@default"))
	return !vertexInteractionsUnsupportedGemini[base]
}

var datedSuffixRe = regexp.MustCompile(`(-\d{8}(-v\d+(:\d+)?)?|@\d{8})$`)

// StripDatedSuffix removes a provider's dated-snapshot suffix from a model id
// ("claude-sonnet-4-5-20250929" → "claude-sonnet-4-5"), covering the trailing
// "-YYYYMMDD", its Bedrock "-vN:N" variant, and Vertex's "@YYYYMMDD". It is
// the rule lookupRow's dated step applies, exported for callers that compare
// a requested id against a provider-reported snapshot. An id carrying no such
// suffix — or one that is nothing but a suffix — comes back unchanged.
func StripDatedSuffix(id string) string {
	if s := datedSuffixRe.ReplaceAllString(id, ""); s != "" {
		return s
	}
	return id
}

var modelVendorDotRe = regexp.MustCompile(`^(?:anthropic|openai|google|amazon|meta|mistral|cohere|ai21|deepseek|zai|qwen|minimax|moonshotai|xai)\.`)
var modelSuffixRe = regexp.MustCompile(`(?:\[1m\]|@[^@]+|:(?:thinking(?::[a-z0-9_-]+)?|free|nitro|beta|extended|online|exacto|floor|latest)|-\d{8}(?:-v\d+(?::\d+)?)?|-\d{4}-\d{2}-\d{2}|-\d{2}-20\d{2}|-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])|-v\d+(?::\d+)?|-00\d)+$`)

// deepseekSuffixRe strips the non-identity suffixes DeepSeek's Hugging Face
// weights names and LunaRoute pool ids carry: a month-day snapshot
// ("DeepSeek-V4.1-Flash-1214") and the background routing pool
// ("deepseek-4.1-flash-background").
var deepseekSuffixRe = regexp.MustCompile(`(?:-background|-(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01]))+$`)

func normalizeModelIdentity(id string) string {
	s := strings.ToLower(strings.TrimSpace(id))
	if i := strings.LastIndexByte(s, '/'); i >= 0 && i+1 < len(s) {
		s = s[i+1:]
	}
	s = modelVendorDotRe.ReplaceAllString(stripRegionPrefix(s), "")
	// DeepSeek's Hugging Face weights names carry a "v" before the version
	// ("DeepSeek-V4.1-Flash") where the short ids omit it
	// ("deepseek-4.1-flash"). Normalize it before the generic suffix rule
	// reads a bare "-v4" as a Bedrock-style version suffix.
	if rest, ok := strings.CutPrefix(s, "deepseek-v"); ok && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
		s = "deepseek-" + rest
	}
	if trimmed := modelSuffixRe.ReplaceAllString(s, ""); trimmed != "" {
		s = trimmed
	}
	if strings.HasPrefix(s, "deepseek-") {
		if trimmed := deepseekSuffixRe.ReplaceAllString(s, ""); trimmed != "" {
			s = trimmed
		}
	}
	return strings.ReplaceAll(s, ".", "-")
}

// ModelFamilyShifted reports whether served names a different model family/tier
// than requested, ignoring dated snapshots, prefixes, tags, and floating aliases.
func ModelFamilyShifted(requested, served string) bool {
	req, srv := normalizeModelIdentity(requested), normalizeModelIdentity(served)
	if req == "" || srv == "" || req == srv || req == "auto" {
		return false
	}
	base, latest := strings.CutSuffix(req, "-latest")
	return !latest || base == "" || (srv != base && !strings.HasPrefix(srv, base+"-"))
}

const provAlias = "alias"

// ErrModelDisabled marks a Resolve naming a model the config layer disabled:
// the reference names a real row, but nothing may use it. Callers match it
// with errors.Is to tell "disabled by the user" from "unknown" and "hidden".
var ErrModelDisabled = errors.New("model is disabled in providers.toml")

// ParseRef splits "instance/model" on the first slash (spec §7.1); a bare
// model id yields an empty Instance.
func ParseRef(ref string) Ref {
	ref = strings.TrimSpace(ref)
	if i := strings.Index(ref, "/"); i > 0 {
		return Ref{Instance: ref[:i], Model: ref[i+1:]}
	}
	return Ref{Model: ref}
}

// LiveListing is one instance's cached live listing. Authoritative says the
// account's own roster is the whole catalog for the instance: a Copilot
// subscription decides which models it serves, so no snapshot, cache, or
// curated row may stand in for one the roster omits. Other providers opt out
// and keep their static rows alongside the live ones.
type LiveListing struct {
	Rows          []Model
	Authoritative bool
}

type liveListing struct {
	rows          map[string]Model
	authoritative bool
}

// liveFacts keeps only what the live layer may supply (spec §5).
func liveFacts(m Model) Model {
	out := Model{ID: m.ID, WireID: m.ID, Caps: Caps{
		Tools: m.Caps.Tools, InputModalities: m.Caps.InputModalities, ContextWindow: m.Caps.ContextWindow,
		MaxInputTokens: m.Caps.MaxInputTokens, MaxOutputTokens: m.Caps.MaxOutputTokens, EffortValues: m.Caps.EffortValues, Cost: m.Caps.Cost, Reasoning: m.Caps.Reasoning,
		DefaultEffort: m.Caps.DefaultEffort, ReasoningControls: m.Caps.ReasoningControls,
		ThinkingFormat: m.Caps.ThinkingFormat, MaxTokensField: m.Caps.MaxTokensField,
		EffortParameterUnsupported: m.Caps.EffortParameterUnsupported,
	}}
	// Routing the account advertises belongs to the live row: the protocol,
	// transport endpoints, surface, and family are what make a Copilot id
	// dispatchable at all.
	out.Protocol, out.Surface, out.Family = m.Protocol, m.Surface, m.Family
	if m.Transport != nil {
		t := cloneTransport(*m.Transport)
		out.Transport = &t
	}
	if m.Caps.ThinkingAlwaysOn != nil && *m.Caps.ThinkingAlwaysOn {
		out.Caps.ThinkingAlwaysOn = new(true)
	}
	return out
}

// ApplyLive records an instance's live listing. Non-chat and hidden rows are
// dropped and only advertised facts are kept; the listing replaces any
// previous one and is non-authoritative, the behavior every provider that
// called this before authority existed keeps.
func (r *Registry) ApplyLive(instance string, rows []Model) {
	r.ApplyLiveListing(instance, LiveListing{Rows: rows})
}

// ApplyLiveListing records rows and their authority, replacing any previous
// listing for the instance.
func (r *Registry) ApplyLiveListing(instance string, listing LiveListing) {
	stored := liveListing{rows: map[string]Model{}, authoritative: listing.Authoritative}
	for _, m := range listing.Rows {
		if !IsChatModelID(m.ID) || m.Hidden {
			continue
		}
		stored.rows[m.ID] = liveFacts(m)
	}
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	if r.live == nil {
		r.live = map[string]liveListing{}
	}
	r.live[instance] = stored
}

// SnapshotLive returns the cached live listings by instance, for carriers
// like a registry reload that must preserve them across a fresh object.
// ApplyLiveListing restores each entry; the round trip keeps exactly the
// visible chat ids with their advertised facts and their authority.
func (r *Registry) SnapshotLive() map[string]LiveListing {
	r.liveMu.RLock()
	defer r.liveMu.RUnlock()
	out := make(map[string]LiveListing, len(r.live))
	for instance, listing := range r.live {
		out[instance] = LiveListing{Rows: sortedLiveRows(listing.rows), Authoritative: listing.authoritative}
	}
	return out
}

// LiveListingFor returns the cached live listing of an instance, its rows
// sorted by id.
func (r *Registry) LiveListingFor(instance string) (LiveListing, bool) {
	r.liveMu.RLock()
	defer r.liveMu.RUnlock()
	listing, ok := r.live[instance]
	if !ok {
		return LiveListing{}, false
	}
	return LiveListing{Rows: sortedLiveRows(listing.rows), Authoritative: listing.authoritative}, true
}

// LiveModels returns the cached live listing of an instance, sorted by id.
func (r *Registry) LiveModels(instance string) []Model {
	r.liveMu.RLock()
	defer r.liveMu.RUnlock()
	listing, ok := r.live[instance]
	if !ok {
		return nil
	}
	return sortedLiveRows(listing.rows)
}

// sortedLiveRows renders one instance's cached rows as a fresh slice sorted by
// id, the shape every live-listing reader publishes.
func sortedLiveRows(rows map[string]Model) []Model {
	out := make([]Model, 0, len(rows))
	for _, id := range sortedKeys(rows) {
		out = append(out, rows[id])
	}
	return out
}

// ForgetLive drops one instance's cached live listing, so the next resolution
// fetches it under the credential the caller has just observed.
func (r *Registry) ForgetLive(instance string) {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	delete(r.live, instance)
}

func (r *Registry) liveRow(instance, id string) *Model {
	r.liveMu.RLock()
	defer r.liveMu.RUnlock()
	if m, ok := r.live[instance].rows[id]; ok {
		return &m
	}
	return nil
}

// LiveListingAuthoritative reports whether the instance's account owns its
// catalog: its live listing is the only source of model ids, and a static row
// the roster omits may not be launched or offered. Auth scheme decides it, so
// a new instance pointed at the same account inherits the rule.
func (r *Registry) LiveListingAuthoritative(instance string) bool {
	if r == nil {
		return false
	}
	rec, ok := r.recordFor(instance)
	if !ok {
		return false
	}
	// The roster's authority belongs to the transport that fetched it: a
	// Copilot account's listing always goes through the configured provider
	// transport (listsThroughConfiguredTransport), even when the instance's
	// default row routes generation through a separate gateway with its own
	// auth scheme.
	if listsThroughConfiguredTransport(rec) {
		return true
	}
	return r.listingTransport(rec).Auth == AuthOAuthGitHubCopilot
}

// liveRowFor resolves the live row a reference names: its own id first, then
// the row id the lookup matched through a wire id. Both the caps replay and
// the routing seed read it, so a row listed under its wire id routes the same
// way the facts merge.
func (r *Registry) liveRowFor(instance, model string, hit lookupHit) (*Model, bool) {
	if lr := r.liveRow(instance, model); lr != nil {
		return lr, false
	}
	if hit.wireID != model {
		if lr := r.liveRow(instance, hit.wireID); lr != nil {
			return lr, true
		}
	}
	return nil, false
}

func (r *Registry) liveRowMap(instance string) map[string]Model {
	r.liveMu.RLock()
	defer r.liveMu.RUnlock()
	return r.live[instance].rows
}

// liveListingState reports the instance's cached rows and whether the stored
// listing was authoritative. Authority hides static rows only when the
// recorded answer succeeded; a failed refresh stores non-authoritative empty
// rows that restore the bundled catalog.
func (r *Registry) liveListingState(instance string) (map[string]Model, bool) {
	r.liveMu.RLock()
	listing, ok := r.live[instance]
	rows, storedAuthoritative := listing.rows, listing.authoritative
	r.liveMu.RUnlock()
	if !ok {
		return nil, false
	}
	return rows, storedAuthoritative
}

type lookupHit struct {
	rowID       string
	wireID      string
	step        string
	synthesized bool
}

// altRowID is the alias-target row id a replay matches globs against: the
// looked-up row when it names a different id than the reference, else "".
func (h lookupHit) altRowID(refModel string) string {
	if h.rowID != "" && h.rowID != refModel {
		return h.rowID
	}
	return ""
}

// aliasAltID fills an empty altID from an alias's target row, so a
// provider-scoped glob written for the model the alias names matches the
// same way a glob for a resolved row does.
func aliasAltID(altID, targetID string) string {
	if altID == "" {
		return targetID
	}
	return altID
}

// lookupRow is spec §7.2: exact row, region prefix stripped, dated suffix
// removed, live listing, else synthesized. Steps 1–2 use the row's wire id;
// the rest send the reference verbatim.
func (r *Registry) lookupRow(rec *record, model string) lookupHit {
	return r.lookupRowMode(rec, model, true)
}

func (r *Registry) lookupRowMode(rec *record, model string, includeLive bool) lookupHit {
	var live map[string]Model
	if includeLive {
		live = r.liveRowMap(rec.name)
	}
	return lookupRowWithLive(rec, model, live)
}

func lookupRowWithLive(rec *record, model string, live map[string]Model) lookupHit {
	rows := rec.getRows()
	if m, ok := rows[model]; ok && !isGlob(model) {
		wire := m.WireID
		if wire == "" {
			wire = model
		}
		return lookupHit{rowID: model, wireID: wire, step: "row"}
	}
	if s := stripRegionPrefix(model); s != model {
		if _, ok := rows[s]; ok {
			return lookupHit{rowID: s, wireID: model, step: "region"}
		}
	}
	if s := StripDatedSuffix(model); s != model {
		if _, ok := rows[s]; ok {
			return lookupHit{rowID: s, wireID: model, step: "dated"}
		}
	}
	if _, ok := live[model]; ok {
		return lookupHit{wireID: model, step: "live"}
	}
	return lookupHit{wireID: model, step: "synthesized", synthesized: true}
}

func exactRowIDs(rec *record) []string {
	var ids []string
	for id := range rec.getRows() {
		if !isGlob(id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// codexValidRowIDs is the roster the Codex refusal advertises: the exact
// catalog rows plus any ids this process's live listing supplied. A model that
// resolved through the live layer never reaches the gate, but a nearby id
// does, and the message should name what the backend serves rather than only
// the bundled catalog.
func (r *Registry) codexValidRowIDs(rec *record) []string {
	valid := make(map[string]bool)
	for _, id := range exactRowIDs(rec) {
		valid[id] = true
	}
	for _, m := range r.LiveModels(rec.name) {
		valid[m.ID] = true
	}
	return sortedKeys(valid)
}

// Resolve is the single lookup path (spec §7): reference → instance record →
// row → layered caps → transport, headers, credential → derived caps.
func (r *Registry) Resolve(ref string) (Resolved, error) {
	return r.resolveMode(ref, resolveFull, true, false)
}

// ResolveFallback resolves a model from the snapshot/cache, curated overlay,
// and user config without reading or changing the cached live listing.
func (r *Registry) ResolveFallback(ref string) (Resolved, error) {
	return r.resolveMode(ref, resolveFull, false, false)
}

// ResolveLiveCandidate resolves a model whose existence a fresh live listing
// supplied against the non-live layers. Unlike ResolveFallback it permits an
// otherwise unknown Codex id, so config globs can hide or disable that candidate
// before any live snapshot is published.
func (r *Registry) ResolveLiveCandidate(ref string) (Resolved, error) {
	return r.resolveMode(ref, resolveFull, false, true)
}

// ResolveListing resolves like Resolve at facts depth: the whole replay
// except the credential stage, so displaying a roster runs no command
// (spec §10.1).
func (r *Registry) ResolveListing(ref string) (Resolved, error) {
	return r.resolveMode(ref, resolveFacts, true, false)
}

// ResolveFallbackListing resolves like ResolveFallback at facts depth, so
// a fallback listing runs no credential command (spec §10.1).
func (r *Registry) ResolveFallbackListing(ref string) (Resolved, error) {
	return r.resolveMode(ref, resolveFacts, false, false)
}

// ResolveLiveCandidateListing resolves like ResolveLiveCandidate at facts
// depth, so judging a live listing's candidates runs no credential command.
// ErrModelDisabled also returns the facts needed to judge whether the row
// would be supported if the user enabled it.
func (r *Registry) ResolveLiveCandidateListing(ref string) (Resolved, error) {
	return r.resolveMode(ref, resolveFacts, false, true)
}

func (r *Registry) resolveMode(ref string, depth resolveDepth, includeLive, allowCodexCandidate bool) (Resolved, error) {
	pr := ParseRef(ref)
	if pr.Model == "" {
		return Resolved{}, fmt.Errorf("%q: %w", ref, ErrEmptyModelReference)
	}
	var warnings []string
	if pr.Instance == "" {
		name, w, err := r.DefaultInstance()
		if err != nil {
			return Resolved{}, err
		}
		pr.Instance = name
		warnings = append(warnings, w...)
	}
	rec, ok := r.recordFor(pr.Instance)
	if !ok {
		return Resolved{}, r.unknownInstance(pr.Instance)
	}
	return r.resolveOnMode(rec, pr, warnings, depth, includeLive, allowCodexCandidate)
}

// ErrUnknownInstance reports a name the registry has no instance for.
var ErrUnknownInstance = errors.New("unknown instance")

// unknownInstance reports a reference or ResolveInstance call naming an
// instance the registry does not have, listing the available ones.
func (r *Registry) unknownInstance(name string) error {
	if err := r.ProviderError(name); err != nil {
		return err
	}
	names := make([]string, 0, len(r.instances))
	for _, inst := range r.rankedInstances() {
		names = append(names, inst.name)
	}
	return fmt.Errorf("%w %q (available: %s)", ErrUnknownInstance, name, strings.Join(names, ", "))
}

// resetLayerFields clears caps.Fields and purges any "Fields.*" provenance
// entries already recorded, for a layer that changes the record's declared
// protocol mid-chain (fold's cross-protocol rule, load.go). Shared by
// resolveOn and ResolveInstance so neither leaves a stale Fields provenance
// entry attributing a value to a layer whose contribution was wiped.
func resetLayerFields(caps *Caps, prov map[string]string) {
	caps.Fields = nil
	for k := range prov {
		if strings.HasPrefix(k, "Fields.") {
			delete(prov, k)
		}
	}
}

// ResolveInstance resolves an instance without a model: what a model-less
// call (ListModels, a credential probe) needs — protocol, transport,
// headers, credential, and the provider-level caps — with no row
// (spec §8.1: ListModels takes a Resolved). ModelID and WireID stay
// empty. It materializes the credential: the agent path and the
// user-initiated probe may (spec §10.1); the hub's automatic views use
// ResolveInstancePresence instead.
func (r *Registry) ResolveInstance(name string) (Resolved, error) {
	return r.resolveInstanceMode(name, false)
}

// ResolveInstancePresence is ResolveInstance for the hub's automatic
// views (spec §10.1): the same instance shape — protocol, transport,
// headers, provider caps, warnings, the credential's source label, the
// shadowed env var — judged the way the listing judges it: a
// command-bearing slot counts as present and keeps its field's label,
// and executing it never happens here, where no session was launched.
// Environment and stored material may be read for the label the views
// show — the same reading the listing's judgment does. CredentialHeaders
// stays empty: those values exist to go on the wire, and a view that
// never builds a request never needs them.
func (r *Registry) ResolveInstancePresence(name string) (Resolved, error) {
	return r.resolveInstanceMode(name, true)
}

func (r *Registry) resolveInstanceMode(name string, presence bool) (Resolved, error) {
	rec, ok := r.recordFor(name)
	if !ok {
		return Resolved{}, r.unknownInstance(name)
	}
	caps := Caps{}
	prov := map[string]string{}
	for _, layer := range rec.providerLayers() {
		if layer.resetFields {
			resetLayerFields(&caps, prov)
		}
		mergeCaps(&caps, layer.provider, layer.tag+"/provider", prov)
	}
	seedFields(&caps, rec.head.Protocol)
	// A provider-level ladder leaves the instance views rank-ordered like a
	// row's leaves a model resolve; see rankEffortLadder.
	caps.EffortValues = rankEffortLadder(caps.EffortValues)
	transport, hostDerived, warnings := r.buildTransport(rec, Model{}, rec.head.Protocol)
	proto := rec.head.Protocol
	if presence && !listsThroughConfiguredTransport(rec) {
		// The launch a bare instance name makes signs through the
		// default row's merged transport (ResolveInstanceListing,
		// spec §8.1); the hub's automatic views must describe that
		// destination, so presence resolves the row's transport and
		// falls back to the provider's own shape when the row cannot
		// resolve — or the config disabled it, which the child's
		// Resolve refuses — the same stale-default judgment the listing
		// seam makes. The row's protocol and the row transport's own
		// diagnostics replace the provider's on success: the view
		// describes the row's destination, so the row's warnings and
		// host-rule flag are the ones that describe it. ResolveInstance,
		// the model-less probe, keeps the provider shape: it signs its
		// own request, not the launch's.
		var row Resolved
		var rowOK bool
		if rec.lazy != nil && !rec.lazy.validated.Load() && rec.head.DefaultModel != "" && !isGlob(rec.head.DefaultModel) {
			row, rowOK = r.resolveDefaultRowEphemeral(rec, resolveTransport)
		} else {
			row, rowOK = r.resolveDefaultRow(rec, resolveTransport)
		}
		if rowOK {
			transport, hostDerived, warnings = row.Transport, row.HostDerivedByRule, row.Warnings
			proto = row.Protocol
		}
	}
	// rowID/ref "" keep firstPartyEndpoint's canonical resolution row-less
	// and glob-less - correctly so: neither a ListModels probe nor a
	// hub view ever builds a body, so there is no WebSearch tool for a
	// row-level override to redirect. The transport compared is the
	// launch's where a default row resolved, so the gate still follows
	// the endpoint the bare launch signs with. The base_url and
	// endpoint-path comparison applies in full either way.
	if w := r.gateWebSearch(&caps, prov, rec, transport, proto, "", "", ""); w != "" {
		warnings = append(warnings, w)
	}
	var cred Credential
	var credHeaders map[string]string
	var cw []string
	var credHeaderNames []string
	if presence {
		cred, cw = r.credential(rec, transport)
		credHeaderNames = r.credentialHeaderNames(rec, transport)
	} else {
		cred, credHeaders, cw = r.resolveCredentials(rec, transport)
	}
	warnings = append(warnings, cw...)
	if rec.head.Hidden {
		warnings = append(warnings, "hidden: provider has no resolvable base URL or protocol")
	}
	warnings = append(warnings, rec.notes...)
	stripCopilotCost(&caps, nil, prov, transport.Auth)
	providerID := rec.providerID
	if providerID == "" {
		providerID = rec.name
	}
	return Resolved{
		Instance: rec.name, ProviderID: providerID, Protocol: proto, Surface: rec.head.Surface,
		Transport: transport, HostDerivedByRule: hostDerived, Caps: cloneCaps(caps), Headers: r.buildHeaders(rec.head.Headers, nil),
		Credential: cred, CredentialHeaders: credHeaders, CredentialHeaderNames: credHeaderNames,
		Provenance: prov, Warnings: warnings,
		ShadowedEnvVar: r.shadowedEnvVar(rec, transport, cred),
		DefaultModel:   rec.head.DefaultModel, CheapModel: rec.head.CheapModel,
	}, nil
}

// stripCopilotCost removes inherited monetary prices from a resolution on the
// Copilot subscription scheme: usage is not billed per token, and an absent
// Cost means no dollar estimate rather than zero. The strip runs after the
// merge, so it covers static catalog rows and live listings alike, and the
// provenance entry goes with the value it described.
func stripCopilotCost(caps *Caps, row *Model, prov map[string]string, auth string) {
	if auth != AuthOAuthGitHubCopilot {
		return
	}
	caps.Cost = nil
	if row != nil {
		row.Caps.Cost = nil
	}
	delete(prov, "Cost")
}

// recordMintsCommandCredential reports whether a resolve of
// this record would execute a command expression: api_key under a scheme
// that sends it, or any credential-header entry — each goes on the wire
// map whatever the scheme, and the auth header's expansion runs before
// the scheme branches (spec §10.1). An api_key an authored credential
// header overrides never evaluates — that header owns the transport's
// auth slot (spec §10, the credentialWithAuth precedence) — so it does
// not count.
func (r *Registry) recordMintsCommandCredential(rec *record) bool {
	for _, v := range rec.head.CredentialHeaders {
		if hasCommandMaterial(v) {
			return true
		}
	}
	if !hasCommandMaterial(rec.head.APIKey) {
		return false
	}
	// apiKeyEvaluates reports whether a launch through transport t would
	// evaluate the api_key's command. The scheme must send it, and the
	// transport's auth slot must not be supplied by an authored
	// credential header: every row is judged through the transport it
	// would actually launch — the listing's own, each known id's merged
	// row, and the provider head an unseen live id falls back to.
	apiKeyEvaluates := func(t Transport) bool {
		switch t.Auth {
		case AuthNone, AuthOAuthOpenAICodex, AuthGCPADC, AuthOAuthGitHubCopilot:
			return false
		}
		return !r.authorizationMode(rec, t, true).present
	}
	// A Copilot roster replays no row or glob: its rows' generation routing,
	// a gateway included, is the child launch's to run.
	if apiKeyEvaluates(r.connectionTransport(rec)) {
		return true
	}
	if listsThroughConfiguredTransport(rec) {
		return false
	}
	liveListing, _ := r.LiveListingFor(rec.name)
	for _, id := range modelIDs(rec, liveListing) {
		rowRes, err := r.resolveLayersMode(rec, Ref{Model: id}, nil, resolveTransport)
		if err != nil {
			continue
		}
		if apiKeyEvaluates(rowRes.Transport) {
			return true
		}
	}
	// The ids the scan can name are the ones the registry already
	// holds. A live listing can also return an id no layer has ever
	// seen, and with no row or glob naming it, that id resolves
	// through the provider's own transport — the same fallback
	// ResolveInstance falls back to (spec §8.1).
	if !r.globCoversEveryID(rec) && apiKeyEvaluates(rec.head.Transport) {
		return true
	}
	// A glob can pin that unseen row onto a scheme the api_key travels
	// with; an auth-bearing glob means the predicate cannot vouch for
	// the listing's rows, so the command key counts as mintable.
	if r.recordGlobPinsAuth(rec) {
		return true
	}
	return false
}

// recordGlobPinsAuth reports whether any glob this record can replay —
// top-level or provider-scoped — pins a transport auth the api_key
// travels with: the ids a scan can name are the ones the registry
// already holds, but a live listing may return an id no layer has ever
// seen, and that row resolves through the globs too. Globs pinning a
// never-send scheme (none, and the codex, adc, and Copilot schemes that read
// no api_key) shape rows that stay terminal, so they cannot make a row
// consume the credential and do not count.
func (r *Registry) recordGlobPinsAuth(rec *record) bool {
	for _, rows := range r.topGlobs {
		for pattern, m := range rows {
			if isGlob(pattern) && m.Transport != nil && m.Transport.Auth != "" {
				switch m.Transport.Auth {
				case AuthNone, AuthOAuthOpenAICodex, AuthGCPADC, AuthOAuthGitHubCopilot:
				default:
					return true
				}
			}
		}
	}
	for pattern, m := range rec.getRows() {
		if isGlob(pattern) && m.Transport != nil && m.Transport.Auth != "" {
			switch m.Transport.Auth {
			case AuthNone, AuthOAuthOpenAICodex, AuthGCPADC, AuthOAuthGitHubCopilot:
			default:
				return true
			}
		}
	}
	return false
}

// globCoversEveryID reports whether a glob pinning an auth-bearing transport
// names every id, top-level or provider-scoped. Such a glob decides the
// transport of an id the scan has never seen, so the provider head's transport
// is not that row's fallback and cannot make the api_key travel with it.
func (r *Registry) globCoversEveryID(rec *record) bool {
	pinsAuth := func(t *Transport) bool { return t != nil && t.Auth != "" }
	if pinsAuth(rec.getRows()["*"].Transport) {
		return true
	}
	for _, rows := range r.topGlobs {
		if pinsAuth(rows["*"].Transport) {
			return true
		}
	}
	return false
}

// LaunchMintsCredentialCommand is the hub's judgment of whether resolving
// this instance's credential would execute a command expression: the
// agent path may (the child alone runs credential commands, spec §10.1),
// but a hub-side fetch that materialized the credential would spend a
// one-time mint and prompt the user's password manager with no session
// launched — so the hub's live-model prefetch asks this first and skips
// instances it refuses (the last-known rows stay).
func (r *Registry) LaunchMintsCredentialCommand(instance string) bool {
	rec, ok := r.recordFor(instance)
	if !ok {
		return false
	}
	return r.recordMintsCommandCredential(rec)
}

// ResolveInstanceListing resolves the live listing's fetch the way the
// hub describes the instance (spec §8.1): the launch a bare instance
// name makes — the default model's row at full depth, exactly as the
// child resolves it — so the fetch, the listing row, and the instance
// identity all name one transport. A provider with no default model (or
// a glob one) keeps ResolveInstance's model-less shape: no single row
// names the launch, so the provider's own transport speaks for it. A
// default row the transport cannot serve — or one the config disabled,
// which the child's Resolve refuses — falls back to the same provider
// shape, the judgment listingTransport already makes, so a stale or
// disabled default does not break the listing. This is the caller's
// resolve: the agent and CLI paths it serves may mint a command
// credential (the child alone runs credential commands), so the hub's
// own prefetch refuses elsewhere, through
// LaunchMintsCredentialCommand (spec §10.1).
func (r *Registry) ResolveInstanceListing(name string) (Resolved, error) {
	rec, ok := r.recordFor(name)
	if !ok {
		return Resolved{}, r.unknownInstance(name)
	}
	if listsThroughConfiguredTransport(rec) {
		// The Copilot roster carries per-model generation routing, but the
		// listing endpoint itself is the configured provider transport; a
		// default row's Messages path is not the roster's /models URL.
		return r.ResolveInstance(name)
	}
	if rec.head.DefaultModel == "" || isGlob(rec.head.DefaultModel) {
		return r.ResolveInstance(name)
	}
	if res, ok := r.resolveDefaultRow(rec, resolveFull); ok {
		return res, nil
	}
	return r.ResolveInstance(name)
}

// ResolveInstanceTransport resolves an instance's bare-launch destination
// without any credential work: the transport and protocol whose change
// moves where a request goes (spec §8.1) — the same row-aware shape
// ResolveInstanceListing fetches through, with no credential stage at
// all, so a hub-side view that reads only the destination executes no
// command expression (spec §10.1). A provider with no default model (or
// a glob one) resolves the provider's own shape, like the listing seam;
// so does one whose default row the transport cannot serve, so a stale
// default does not break the endpoint fingerprint either.
func (r *Registry) ResolveInstanceTransport(name string) (Resolved, error) {
	rec, ok := r.recordFor(name)
	if !ok {
		return Resolved{}, r.unknownInstance(name)
	}
	if rec.head.DefaultModel == "" || isGlob(rec.head.DefaultModel) || listsThroughConfiguredTransport(rec) {
		// The model-less shape ResolveInstance builds, minus its
		// credential stage: buildTransport merges the protocol's default
		// endpoint paths, which the raw head transport does not carry.
		transport, _, _ := r.buildTransport(rec, Model{}, rec.head.Protocol)
		return Resolved{Instance: rec.name, Protocol: rec.head.Protocol, Transport: transport}, nil
	}
	if res, ok := r.resolveDefaultRow(rec, resolveTransport); ok {
		return res, nil
	}
	transport, _, _ := r.buildTransport(rec, Model{}, rec.head.Protocol)
	return Resolved{Instance: rec.name, Protocol: rec.head.Protocol, Transport: transport}, nil
}

// ResolveInstanceModelFacts resolves one model row's advertised facts —
// every fact, no credential materialized (spec §10.1) — the depth the
// hub's read-only views use. An empty instance names the default
// instance, the rule Resolve applies: a legacy session recorded without
// a profile still prices and lists through the default.
func (r *Registry) ResolveInstanceModelFacts(instance, model string) (Resolved, error) {
	var warnings []string
	if instance == "" {
		name, w, err := r.DefaultInstance()
		if err != nil {
			return Resolved{}, err
		}
		instance = name
		warnings = append(warnings, w...)
	}
	rec, ok := r.recordFor(instance)
	if !ok {
		return Resolved{}, r.unknownInstance(instance)
	}
	return r.resolveLayersMode(rec, Ref{Model: model}, warnings, resolveFacts)
}

// webSearchExplicit reports whether prov attributes Caps.WebSearch to a
// deliberate, individually considered choice in the record's own
// providers.toml entry: an instance-wide setting (tag "config/provider")
// or an exact single-model override (`[providers.X.models."id"]`, tag
// "config/row"). A glob-matched value (tag "config/glob:<pattern>",
// whether from a top-level `[models."<glob>"]` or a provider-scoped
// `[providers.X.models."<glob>"]` - the tag does not distinguish them) does
// not count, even though it also originates in the user's own config: a
// pattern match was never considered against this specific instance or
// model, so trusting it would let a broad rule silently re-enable a
// stripped capability on an endpoint its author never looked at.
func webSearchExplicit(prov map[string]string) bool {
	tag := prov["WebSearch"]
	return tag == LayerConfig+"/provider" || tag == LayerConfig+"/row"
}

// gateWebSearch enforces that WebSearch - a platform-side capability, not a
// wire-protocol fact (spec §4.2) - survives only on a record reaching its
// provider's first-party endpoint (firstPartyEndpoint), unless the
// record's own config set it explicitly (webSearchExplicit), in which case
// that value always wins.
//
// A rejected WebSearch becomes an explicit false, never nil: every protocol
// adapter's own gate treats caps.WebSearch == nil as permissive ("no
// catalog opinion either way, trust the caller's own request flag"), so
// nil'ing a capability this gate means to deny is fail-open for any caller
// that does not separately re-derive it through BoolValue.
//
// The same fail-open reasoning covers a WebSearch no layer ever set: off
// the first-party endpoint a nil is normalized to an explicit false too,
// silently - no layer's value was overturned, so the warning and the
// provenance repoint stay reserved for a stripped true.
//
// The rewrite - prov's entry repointed at the gate, a warning returned -
// happens only when the gate is the reason the value is false: caps.WebSearch
// was true before it ran. When an earlier, non-config layer already set
// false for its own reason (amazon-bedrock's *anthropic.* row glob: the
// Messages endpoint simply lacks the capability), the gate agrees with the
// outcome but is not why it holds, so it leaves Provenance naming the real
// reason and returns no warning.
//
// Returns the warning naming why WebSearch was stripped; empty when
// nothing fired, including when the value was already false or only ever
// nil (the normalization is silent).
func (r *Registry) gateWebSearch(caps *Caps, prov map[string]string, rec *record, transport Transport, proto, rowID, ref, altID string) string {
	return r.gateWebSearchEphemeral(caps, prov, rec, transport, proto, rowID, ref, altID, nil)
}

func (r *Registry) gateWebSearchEphemeral(caps *Caps, prov map[string]string, rec *record, transport Transport, proto, rowID, ref, altID string, ephemeral map[string]*record) string {
	if webSearchExplicit(prov) || r.firstPartyEndpointEphemeral(rec, transport, proto, rowID, ref, altID, ephemeral) {
		return ""
	}
	if caps.WebSearch == nil {
		caps.WebSearch = new(false)
		return ""
	}
	if !*caps.WebSearch {
		return ""
	}
	caps.WebSearch = new(false)
	prov["WebSearch"] = "gate/first-party"
	// A from-scratch record has no curated provider id; the warning names
	// the instance itself there.
	name := rec.providerID
	if name == "" {
		name = rec.name
	}
	return fmt.Sprintf("web_search disabled: this endpoint is not %s's first-party API (set web_search = true on the instance to opt back in)", name)
}

func (r *Registry) resolveOn(rec *record, ref Ref, warnings []string) (Resolved, error) {
	return r.resolveOnMode(rec, ref, warnings, resolveFull, true, false)
}

func (r *Registry) resolveOnMode(rec *record, ref Ref, warnings []string, depth resolveDepth, includeLive, allowCodexCandidate bool) (Resolved, error) {
	res, err := r.resolveLayersModeLive(rec, ref, warnings, depth, includeLive, allowCodexCandidate)
	if err != nil {
		return Resolved{}, err
	}
	if BoolValue(res.Model.Disabled) {
		err := fmt.Errorf("%s/%s: %w (set by %s)", rec.name, ref.Model, ErrModelDisabled, res.Provenance["Disabled"])
		if depth == resolveFacts && allowCodexCandidate {
			return res, err
		}
		return Resolved{}, err
	}
	return res, nil
}

// resolveDepth names how far a replay goes. resolveFull materializes the
// credential stage — the only depth that expands $(command) expressions, so
// the launch path alone runs it. resolveFacts runs the whole replay except
// that stage: the alias-target seam, where a row seeds from its target's
// facts and transport and the target's own credential commands are not the
// alias row's to run. resolveTransport stops right after the merged
// transport — the listing's seam. A listing runs for every instance on
// every pane refresh, and the hub fingerprints at load, before any session
// exists; neither may mint (or stall on) a command expression the launch
// alone reads.
type resolveDepth int

const (
	resolveFull resolveDepth = iota
	resolveFacts
	resolveTransport
)

// resolveLayersMode is resolveLayersModeLive with live facts and without the
// Codex candidate allowance, with one switch: how far the replay
// goes, per resolveDepth. The credential stage is the only part of the
// replay that expands command expressions, so the shallower depths keep
// the hub-side views — listings, fingerprints, alias seeding — free of
// the launches' mints.
func (r *Registry) resolveLayersMode(rec *record, ref Ref, warnings []string, depth resolveDepth) (Resolved, error) {
	return r.resolveLayersModeLive(rec, ref, warnings, depth, true, false)
}

// ErrCodexModelNotListed reports a model missing from the Codex transport's
// roster. The transport enforces the backend's allowlist rather than
// synthesizing a row, so the gate is a resolve error; a caller holding a live
// roster can establish membership the bundled catalog does not carry and
// resolve again.
var ErrCodexModelNotListed = errors.New("unknown model on the Codex transport")

// resolveLayers replays one reference on a record — layers, aliases, live
// facts, globs, derivation — without judging the row's Disabled flag. The
// gate lives with the callers: resolveOn turns the flag into an error for
// Resolve, while alias seeding needs the facts of a target a flag disables
// (a cross-provider alias resolves from a target whose own connection
// disabled it).
func (r *Registry) resolveDefaultRowEphemeral(rec *record, depth resolveDepth) (Resolved, bool) {
	ephemeral := map[string]*record{}
	tmp, err := rec.lazy.buildParsed(ephemeral)
	if err != nil {
		return Resolved{}, false
	}
	tmp.head = rec.head
	ephemeral[rec.name] = tmp
	res, err := r.resolveLayersModeLiveEphemeral(tmp, Ref{Model: tmp.head.DefaultModel}, nil, depth, false, false, ephemeral)
	if err != nil || BoolValue(res.Model.Disabled) {
		return Resolved{}, false
	}
	return res, true
}

func (r *Registry) resolveLayersModeLive(rec *record, ref Ref, warnings []string, depth resolveDepth, includeLive, allowCodexCandidate bool) (Resolved, error) {
	return r.resolveLayersModeLiveEphemeral(rec, ref, warnings, depth, includeLive, allowCodexCandidate, nil)
}

func (r *Registry) resolveLayersModeLiveEphemeral(rec *record, ref Ref, warnings []string, depth resolveDepth, includeLive, allowCodexCandidate bool, ephemeral map[string]*record) (Resolved, error) {
	hit := r.lookupRowMode(rec, ref.Model, includeLive)
	if hit.synthesized && rec.head.Transport.Auth == AuthOAuthOpenAICodex && !allowCodexCandidate {
		return Resolved{}, fmt.Errorf("%s/%s: %w (valid: %s)", rec.name, ref.Model, ErrCodexModelNotListed, strings.Join(r.codexValidRowIDs(rec), ", "))
	}
	recRows, recLayers := rec.modelState()
	prov := map[string]string{"model": hit.step}
	if hit.rowID != "" {
		prov["model"] = hit.step + ":" + hit.rowID
	}
	for _, layer := range recLayers {
		if layer.protocol != "" {
			prov["Protocol"] = layer.tag + "/provider"
		}
	}
	row := Model{ID: ref.Model, WireID: hit.wireID}
	if hit.rowID != "" {
		row = cloneRow(recRows[hit.rowID]).model()
		row.WireID = hit.wireID
	}
	// Surface, Family, and Headers are rebuilt by the replay so glob rows
	// interleave with row entries in layer order.
	row.Surface, row.Family, row.Headers = "", "", nil

	caps := Caps{}
	altID := hit.altRowID(ref.Model)
	// canonicalRowID names the row the endpoint gate (gateWebSearch,
	// firstPartyEndpoint) compares transport against. It starts as the
	// resolved row's own id, but a same-provider alias that imports its
	// target's transport below is judged against the target's row instead
	// (base.rows has no entry under the alias's own id - a
	// user-chosen name, not a curated one - so looking it up there would
	// find nothing and fall back to a row-less, and wrong, baseline).
	canonicalRowID := hit.rowID
	// Layer 0: alias seeding (spec §4.2).
	aliasLockstep := false
	var aliasDisabled *bool
	var aliasDefault *bool
	aliasTargetProtocol := ""
	aliasControlsRecorded := false
	if row.AliasOf != "" {
		target, same, err := r.resolveAliasTargetEphemeral(rec, row.AliasOf, includeLive, ephemeral)
		if err != nil {
			// A dangling alias stays a warning: the row resolves from what
			// it says itself.
			warnings = append(warnings, "dangling alias: "+err.Error())
		} else {
			aliasTargetProtocol = target.Protocol
			// The target's provenance says whether a real layer recorded the
			// effort control or derivation invented it. Any catalog or config
			// layer counts; "derived" does not.
			aliasControlsRecorded = target.Provenance["ReasoningControls"] != "" && target.Provenance["ReasoningControls"] != provDerived
			// The alias's effective protocol is its own override, else the
			// target's when the replay below will inherit it (same provider,
			// no transport override), else the provider default.
			aliasRow := recRows[hit.rowID]
			aliasProto := aliasRow.Protocol
			if aliasProto == "" && same && aliasRow.Transport == nil && target.Model.Protocol != "" {
				aliasProto = target.Model.Protocol
			}
			if aliasProto == "" {
				aliasProto = rec.head.Protocol
			}
			seedFromAlias(&caps, &row, target, aliasProto, prov)
			if same {
				// Lockstep: a same-provider alias follows its target's
				// Disabled verdict, so its own exact-row and glob flags
				// never apply — a target the user disabled cannot resolve
				// through the alias at all. Remember the verdict now; the
				// replay below is reverted to it.
				aliasLockstep = true
				aliasDisabled = clonePointer(target.Model.Disabled)
			} else {
				// A cross-provider alias carries its own flag on this
				// instance: the target's verdict is only the default, and
				// a flag the replay below finds overrides it, so this
				// connection can disable or re-enable the model alone.
				aliasDefault = clonePointer(target.Model.Disabled)
			}
			if same && recRows[hit.rowID].Protocol == "" && recRows[hit.rowID].Transport == nil {
				canonicalRowID = target.Model.ID
				row.Protocol = target.Model.Protocol
				if row.Protocol != "" {
					prov["Protocol"] = provAlias
				}
				if target.Model.Transport != nil {
					t := cloneTransport(*target.Model.Transport)
					row.Transport = &t
				}
				if row.Protocol != "" || row.Transport != nil {
					row.Hidden = false // spec §4.2: an alias import that supplies a transport un-hides the row
				}
			}
			altID = aliasAltID(altID, target.Model.ID)
		}
	}
	// Field flags are held until the replay settles the protocol that wins:
	// the live layer lands after the bundled layers and an authored row after
	// that, so a protocol seen mid-replay is not the one the row resolves
	// with.
	var contributions []fieldContribution
	collect := func(contribution fieldContribution) {
		if len(contribution.fields) > 0 {
			contributions = append(contributions, contribution)
		}
	}
	var liveReplay func()
	if includeLive {
		liveReplay = func() {
			r.applyLive(&caps, &row, rec, ref.Model, hit, prov)
		}
	}
	r.replayOrdered(rec, replayScope{ref: ref.Model, altID: altID, exact: hit.rowID}, replayHooks{
		live: liveReplay,
		provider: func(layer capLayer) {
			if layer.resetFields {
				resetLayerFields(&caps, prov)
				contributions = nil
			}
			pc := layer.provider
			fields := pc.Fields
			pc.Fields = nil
			mergeCaps(&caps, pc, layer.tag+"/provider", prov)
			collect(fieldContribution{tag: layer.tag + "/provider", fields: fields, provider: true})
		},
		visit: func(step replayStep) {
			for _, g := range step.globs {
				r.applyGlobRow(&caps, &row, step.rows[g], step.tag, g, prov, func(tag string, fields map[string]bool) {
					collect(fieldContribution{tag: tag, fields: fields, glob: true})
				})
			}
			if step.exact == "" {
				return
			}
			if lr, ok := step.rows[step.exact]; ok {
				lc := lr.Caps
				fields := lc.Fields
				lc.Fields = nil
				mergeCaps(&caps, lc, step.tag+"/row", prov)
				collect(fieldContribution{tag: step.tag + "/row", fields: fields})
				applyRowScalars(&row, lr, step.tag+"/row", prov)
			}
		},
	})
	// The replay may have moved the row's protocol: the live layer lands after
	// the bundled layers and an authored row after that. Everything below —
	// the protocol field table, the transport shape, the endpoint gate — reads
	// the protocol that actually won.
	rowProto := rec.head.Protocol
	if row.Protocol != "" {
		rowProto = row.Protocol
	}
	applyFieldContributions(&caps, prov, contributions, rec.head.Protocol, rowProto)
	seedFields(&caps, rowProto)
	if aliasLockstep {
		row.Disabled = aliasDisabled
		if aliasDisabled == nil {
			delete(prov, "Disabled")
		} else {
			prov["Disabled"] = provAlias
		}
	} else if aliasDefault != nil && row.Disabled == nil {
		// The cross-provider alias carries no flag of its own on this
		// instance, so the verdict it inherits from its target stands; a
		// flag the replay found already won.
		row.Disabled = aliasDefault
		prov["Disabled"] = provAlias
	}
	transport, hostDerived, tw := r.buildTransport(rec, row, rowProto)
	warnings = append(warnings, tw...)
	stripCopilotCost(&caps, &row, prov, transport.Auth)
	if depth == resolveTransport {
		// The transport depth keeps the diagnostics and the host-rule
		// flag the transport build produced: the hub's presence view
		// reads a default row through this depth, and what the row's
		// transport says — warnings included — must survive the early
		// return the deeper depths fold into their own Resolved. The
		// replayed row rides along for its Disabled verdict: the
		// default-row views ask it to refuse a row the child's Resolve
		// refuses, and reading the replay's own row (not a parallel
		// judgment) is what keeps that answer from drifting.
		return Resolved{Instance: rec.name, Protocol: rowProto, Transport: transport, HostDerivedByRule: hostDerived, Model: row, Warnings: warnings}, nil
	}
	if w := r.gateWebSearchEphemeral(&caps, prov, rec, transport, rowProto, canonicalRowID, ref.Model, altID, ephemeral); w != "" {
		warnings = append(warnings, w)
	}
	headers := r.buildHeaders(rec.head.Headers, row.Headers)
	var cred Credential
	var credHeaders map[string]string
	if depth == resolveFull {
		var cw []string
		cred, credHeaders, cw = r.resolveCredentials(rec, transport)
		warnings = append(warnings, cw...)
	}

	warnings = append(warnings, derive(&caps, &row, deriveInput{Protocol: rowProto, Synthesized: hit.synthesized, ProviderSurface: rec.head.Surface, ProviderFamily: rec.head.Family, TransportPreset: transport.Preset, Aliased: row.AliasOf != "", AliasTargetProtocol: aliasTargetProtocol, AliasControlsRecorded: aliasControlsRecorded}, prov)...)
	// In the caller because derive early-returns for non-anthropic
	// protocols; the ladder's membership is already settled here.
	// rankEffortLadder states the ordering contract.
	caps.EffortValues = rankEffortLadder(caps.EffortValues)

	if hit.synthesized {
		warnings = append(warnings, "model not in catalog")
	}
	if row.Hidden {
		warnings = append(warnings, "hidden: this provider does not serve this row")
	}
	if rec.head.Hidden {
		warnings = append(warnings, "hidden: provider has no resolvable base URL or protocol")
	}
	warnings = append(warnings, rec.notes...)
	// Only the endpoint the host rule derived from the location is regional
	// Vertex's to explain: a transport addressed to a route the config built is
	// somewhere else, and that location is not its problem.
	if loc, derived := VertexLocationDerived(transport, hostDerived); derived && loc != "global" && loc != "us" && loc != "eu" {
		if rowProto == ProtocolGoogle {
			warnings = append(warnings, fmt.Sprintf("regional Vertex location %q does not serve /interactions for Gemini models; use global, us, or eu for %s (switching changes geographic data residency)", loc, hit.wireID))
		} else if detail, known := vertexGlobalOnlyDetail(hit.wireID); known {
			warnings = append(warnings, fmt.Sprintf("regional Vertex location %q %s; use global, us, or eu for %s", loc, detail, hit.wireID))
		}
	}
	providerID := rec.providerID
	if providerID == "" {
		providerID = rec.name
	}
	return Resolved{
		Instance: rec.name, ProviderID: providerID, Protocol: rowProto, Surface: row.Surface, Transport: transport,
		HostDerivedByRule: hostDerived,
		ModelID:           ref.Model, WireID: hit.wireID, Model: row, Caps: cloneCaps(caps), Headers: headers,
		Credential: cred, CredentialHeaders: credHeaders, Provenance: prov, Warnings: warnings,
		DefaultModel: rec.head.DefaultModel, CheapModel: rec.head.CheapModel, Synthesized: hit.synthesized,
	}, nil
}

// aliasTargetRow applies the alias-target acceptance rules both resolve
// paths share: an exact non-alias row on the record, else a provider-id/id
// reference. A glob pattern never names a target, on either side of the
// slash.
func (r *Registry) aliasTargetRow(rec *record, aliasOf string) (*record, string, bool) {
	return r.aliasTargetRowEphemeral(rec, aliasOf, nil)
}

func (r *Registry) aliasTargetRowEphemeral(rec *record, aliasOf string, ephemeral map[string]*record) (*record, string, bool) {
	if m, ok := rec.getRows()[aliasOf]; ok && !isGlob(aliasOf) && m.AliasOf == "" {
		return rec, aliasOf, true
	}
	if i := strings.Index(aliasOf, "/"); i > 0 {
		id := aliasOf[i+1:]
		if isGlob(aliasOf[:i]) || isGlob(id) {
			return nil, "", false
		}
		targetID := aliasOf[:i]
		lookup := func(prov *record) (*record, bool) {
			if ephemeral == nil || prov.lazy == nil || prov.lazy.validated.Load() {
				return prov, true
			}
			if cached, ok := ephemeral[targetID]; ok {
				return cached, true
			}
			tmp, err := prov.lazy.buildParsed(ephemeral)
			if err != nil {
				return nil, false
			}
			tmp.head = prov.head
			ephemeral[targetID] = tmp
			return tmp, true
		}
		if target, ok := r.recordFor(targetID); ok {
			if target, ok = lookup(target); ok {
				if m, ok := target.getRows()[id]; ok && m.AliasOf == "" {
					return target, id, true
				}
			}
		}
		// No explicit or implicit instance by that name: fall back to
		// the curated record, the way load-time aliasTarget validates.
		// recordFor already covers implicit curated ids, so this is
		// only the non-implicit curated remainder.
		if prov, ok := r.curated[targetID]; ok {
			if prov, ok = lookup(prov); ok {
				if m, ok := prov.getRows()[id]; ok && m.AliasOf == "" {
					return prov, id, true
				}
			}
		}
	}
	return nil, "", false
}

// CheckAliasTarget validates whether aliasOf is a legal one-hop alias target
// for model on instance, matching load-time validateRecord and resolve-time
// aliasTargetRow rules.
func (r *Registry) CheckAliasTarget(instance, model, aliasOf string) error {
	rec, ok := r.recordFor(instance)
	if !ok {
		return r.unknownInstance(instance)
	}
	if model == "" || isGlob(model) {
		return fmt.Errorf("model %q cannot declare alias_of", model)
	}
	if aliasOf == "" || isGlob(aliasOf) {
		return fmt.Errorf("alias_of %q does not name an existing non-alias row", aliasOf)
	}
	if aliasOf == model {
		return fmt.Errorf("providers.%s.models.%q: alias_of %q cannot alias itself", rec.name, model, aliasOf)
	}
	targetModel, err := r.aliasTarget(rec, aliasOf)
	if err != nil {
		return fmt.Errorf("providers.%s.models.%q: %w", rec.name, model, err)
	}
	if targetModel.AliasOf != "" {
		return fmt.Errorf("providers.%s.models.%q: alias_of %q is itself an alias (aliases are one hop)", rec.name, model, aliasOf)
	}
	targetRec, targetID, ok := r.aliasTargetRow(rec, aliasOf)
	if !ok {
		return fmt.Errorf("providers.%s.models.%q: alias_of %q does not name an existing non-alias row", rec.name, model, aliasOf)
	}
	if targetRec == rec && targetID == model {
		return fmt.Errorf("providers.%s.models.%q: alias_of %q cannot alias itself", rec.name, model, aliasOf)
	}
	return nil
}

// resolveAliasTarget resolves an alias target through the same machinery
// at facts depth: the replay hands back the target's caps, surface,
// family, and transport — everything an alias row seeds from — without
// materializing the target's credentials, whose command expressions are
// not the alias row's to run: the launch sends the alias's own credential,
// and the hub-side contract executes command expressions only on the
// agent path (spec §10.1). A same-provider row on rec, else
// "provider-id/id" on the target's instance record when one exists (so
// user-layer flags like Disabled apply), else the curated record.
func (r *Registry) resolveAliasTargetEphemeral(rec *record, aliasOf string, includeLive bool, ephemeral map[string]*record) (Resolved, bool, error) {
	target, id, ok := r.aliasTargetRowEphemeral(rec, aliasOf, ephemeral)
	if !ok {
		return Resolved{}, false, fmt.Errorf("alias_of %q does not name an existing non-alias row", aliasOf)
	}
	// The replay hands back the target's facts even when the target's own
	// flag disables it: a cross-provider alias seeds from that target either
	// way, and the caller refuses a same-provider one.
	res, err := r.resolveLayersModeLiveEphemeral(target, Ref{Instance: target.name, Model: id}, nil, resolveFacts, includeLive, false, ephemeral)
	return res, target == rec, err
}

// seedFromAlias copies the target's facts, surface, and family in as the
// alias row's layer 0 (spec §4.2).
func seedFromAlias(c *Caps, row *Model, target Resolved, aliasProtocol string, prov map[string]string) {
	facts := Caps{
		ContextWindow: target.Caps.ContextWindow, MaxInputTokens: target.Caps.MaxInputTokens, CompactionThreshold: target.Caps.CompactionThreshold, MaxOutputTokens: target.Caps.MaxOutputTokens, Tools: target.Caps.Tools,
		StructuredOutput: target.Caps.StructuredOutput, Sampling: target.Caps.Sampling, Reasoning: target.Caps.Reasoning,
		ReasoningControls: target.Caps.ReasoningControls, EffortValues: target.Caps.EffortValues,
		EffortParameterUnsupported: target.Caps.EffortParameterUnsupported,
		DefaultEffort:              target.Caps.DefaultEffort,
		InputModalities:            target.Caps.InputModalities, KnowledgeCutoff: target.Caps.KnowledgeCutoff, Cost: target.Caps.Cost,
	}
	// A thinking shape is a verdict of the target's protocol: a same-protocol
	// alias inherits it settled, while a cross-protocol alias re-derives from
	// the controls its own replay leaves.
	if target.Protocol == aliasProtocol {
		facts.ThinkingShape = target.Caps.ThinkingShape
	}
	mergeCaps(c, facts, provAlias, prov)
	// A window the alias imports keeps the source of the target's figure, so
	// provenance never reports "alias" for a number the alias did not state.
	if facts.ContextWindow != nil && target.Provenance["ContextWindow"] != "" {
		prov["ContextWindow"] = target.Provenance["ContextWindow"]
	}
	if facts.CompactionThreshold != nil && target.Provenance["CompactionThreshold"] != "" {
		prov["CompactionThreshold"] = target.Provenance["CompactionThreshold"]
	}
	if target.Surface != "" {
		row.Surface = target.Surface
		prov["Surface"] = provAlias
	}
	if target.Model.Family != "" {
		row.Family = target.Model.Family
		prov["Family"] = provAlias
	}
}

// orderedGlobKeys returns matching glob keys (target first) in spec §4.1 order:
// shorter patterns first, each pattern at most once. Every replay that applies
// globs finds them through it, so the replays cannot disagree about order.
func orderedGlobKeys(rows map[string]Model, ref, altID string) []string {
	var globs []string
	for k := range rows {
		if isGlob(k) {
			globs = append(globs, k)
		}
	}
	globs = sortGlobs(globs)
	var out []string
	seen := map[string]bool{}
	for _, id := range []string{altID, ref} {
		if id == "" {
			continue
		}
		for _, g := range globs {
			if !seen[g] && matchGlob(g, id) {
				seen[g] = true
				out = append(out, g)
			}
		}
	}
	return out
}

// fieldContribution is one layer's Fields values, held until the replay knows
// the protocol that wins. Provider-layer fields describe the record's own
// protocol, glob-row fields describe the provider protocol, and exact-row
// fields are authored for the protocol the row states.
type fieldContribution struct {
	tag      string
	fields   map[string]bool
	provider bool
	glob     bool
}

// applyFieldContributions replays the held Fields in layer order against the
// protocol that finally won. Provider fields belong to the record's own
// protocol, so they apply only when that protocol wins; a cross-protocol glob
// row keeps only the keys the winning protocol knows. Exact-row fields state
// the row's protocol, which is the winning one.
func applyFieldContributions(caps *Caps, prov map[string]string, contributions []fieldContribution, headProtocol, finalProtocol string) {
	crossProto := finalProtocol != headProtocol
	for _, contribution := range contributions {
		fields := contribution.fields
		if crossProto {
			switch {
			case contribution.provider:
				continue
			case contribution.glob:
				table := prunable[finalProtocol]
				filtered := make(map[string]bool, len(fields))
				for k, v := range fields {
					if _, ok := table[k]; ok {
						filtered[k] = v
					}
				}
				fields = filtered
			}
		}
		if len(fields) == 0 {
			continue
		}
		mergeCaps(caps, Caps{Fields: fields}, contribution.tag, prov)
	}
}

// applyGlobs applies matching glob rows in spec §4.1 order: shorter
// patterns first, target-matching globs before reference-matching ones, each
// glob at most once. A glob row's Fields are handed to collect instead of
// merged, because the protocol that finally wins decides which apply.
func (r *Registry) applyGlobs(c *Caps, row *Model, rows map[string]Model, tag, ref, altID string, prov map[string]string, collect func(tag string, fields map[string]bool)) {
	for _, g := range orderedGlobKeys(rows, ref, altID) {
		r.applyGlobRow(c, row, rows[g], tag, g, prov, collect)
	}
}

// applyGlobRow applies one matching glob row, g, under tag.
func (r *Registry) applyGlobRow(c *Caps, row *Model, gr Model, tag, g string, prov map[string]string, collect func(tag string, fields map[string]bool)) {
	gc := gr.Caps
	fields := gc.Fields
	gc.Fields = nil
	if len(fields) > 0 && collect != nil {
		collect(tag+"/glob:"+g, fields)
	}
	mergeCaps(c, gc, tag+"/glob:"+g, prov)
	applyRowScalars(row, gr, tag+"/glob:"+g, prov)
}

// applyRowScalars overlays a layer row's or glob row's scalars onto the
// resolved row. Replay order per layer is globs then the exact row, so within
// a layer the exact row wins and across layers the later layer wins (spec
// §4.1). A glob row's transport (the Codex `gpt-5.6*` row's `body` constants,
// spec §6.2) merges field-wise onto the row transport; glob rows carry
// neither a protocol nor a preset (the parser rejects both), so nothing here
// needs preset expansion.
func applyRowScalars(row *Model, src Model, tag string, prov map[string]string) {
	if src.Protocol != "" {
		// An authored protocol retargets the wire: the previous protocol's
		// endpoints do not survive as the new protocol's path. Clear them
		// before this layer's transport merges, whether or not it states one:
		// a partial override supplies only the paths it names, and the new
		// protocol's defaults fill the rest.
		if src.Protocol != row.Protocol && row.Transport != nil {
			c := cloneTransport(*row.Transport)
			clearProtocolTransport(&c)
			row.Transport = &c
		}
		row.Protocol = src.Protocol
		prov["Protocol"] = tag
	}
	if src.WireID != "" {
		prov["WireID"] = tag
	}
	if src.AliasOf != "" {
		prov["AliasOf"] = tag
	}
	if src.Surface != "" {
		row.Surface = src.Surface
		prov["Surface"] = tag
	}
	if src.Family != "" {
		row.Family = src.Family
		prov["Family"] = tag
	}
	if len(src.Headers) > 0 {
		row.Headers = mergeStringMap(row.Headers, src.Headers)
	}
	if src.Disabled != nil {
		row.Disabled = clonePointer(src.Disabled)
		prov["Disabled"] = tag
	}
	if src.Transport != nil {
		if row.Transport == nil {
			row.Transport = &Transport{}
		} else {
			c := cloneTransport(*row.Transport)
			row.Transport = &c
		}
		mergeTransport(row.Transport, *src.Transport)
	}
}

// applyLive merges the instance's live facts for the reference (or the
// matched wire id) between the curated and user layers (spec §5).
func (r *Registry) applyLive(c *Caps, row *Model, rec *record, model string, hit lookupHit, prov map[string]string) {
	lr, byWireID := r.liveRowFor(rec.name, model, hit)
	if lr == nil {
		return
	}
	// The account's roster carries the wire protocol and its endpoint shapes.
	// The live layer replays after the bundled layers and before config, so
	// these outrank bundled routing while an authored row still overrides
	// them. A protocol change drops the previous protocol's endpoints first:
	// a Messages path must not survive as an openai-chat row's wire.
	if lr.Protocol != "" {
		if row.Protocol != "" && row.Protocol != lr.Protocol && row.Transport != nil {
			c := cloneTransport(*row.Transport)
			clearProtocolTransport(&c)
			row.Transport = &c
		}
		row.Protocol = lr.Protocol
		prov["Protocol"] = LayerLive
	}
	if lr.Transport != nil {
		if row.Transport == nil {
			row.Transport = &Transport{}
		} else {
			c := cloneTransport(*row.Transport)
			row.Transport = &c
		}
		mergeTransport(row.Transport, *lr.Transport)
	}
	caps := lr.Caps
	// A window the curated alias row declares describes that alias (a 1M
	// variant of a base model), while the wire id's live row describes the
	// base model. Only a live row listed under the alias's own id outranks it.
	if byWireID && r.overlayRowDeclaresWindow(rec, hit.rowID) {
		caps.ContextWindow = nil
	}
	mergeCaps(c, caps, LayerLive, prov)
	// Surface and family are the account's facts about the row. The live
	// layer replays after the bundled layers and before config, so setting
	// them unconditionally gives live precedence over the catalog while an
	// authored row or glob still overrides it.
	if lr.Surface != "" {
		row.Surface = lr.Surface
		prov["Surface"] = LayerLive
	}
	if lr.Family != "" {
		row.Family = lr.Family
		prov["Family"] = LayerLive
	}
}

// overlayRowDeclaresWindow reports whether the curated overlay's row rowID
// states a context window itself, as opposed to inheriting one from an alias
// target or a glob.
func (r *Registry) overlayRowDeclaresWindow(rec *record, rowID string) bool {
	for _, layer := range rec.getLayers() {
		if layer.tag != LayerOverlay {
			continue
		}
		if row, ok := layer.rows[rowID]; ok && row.Caps.ContextWindow != nil {
			return true
		}
	}
	return false
}

// transportShape assembles the unexpanded transport for rec resolving row on
// proto: the record's head transport under the cross-protocol rule, the row
// transport merged on top, and the protocol's default endpoints filled in.
// It is the shared front half of buildTransport and of the canonical
// first-party resolution (firstPartyEndpoint, instances.go), which expand
// it with different variable lookups.
func (r *Registry) transportShape(rec *record, row Model, proto string) Transport {
	t := cloneTransport(rec.head.Transport)
	if proto != rec.head.Protocol {
		clearProtocolTransport(&t)
	}
	if row.Transport != nil {
		mergeTransport(&t, *row.Transport)
	}
	d := protocolDefaults[proto]
	setIfEmpty := func(dst *string, def string) {
		if *dst == "" {
			*dst = def
		}
	}
	setIfEmpty(&t.Endpoint, d.Endpoint)
	setIfEmpty(&t.StreamEndpoint, d.StreamEndpoint)
	setIfEmpty(&t.ModelsEndpoint, d.ModelsEndpoint)
	setIfEmpty(&t.CountTokensEndpoint, d.CountTokensEndpoint)
	return t
}

// buildTransport applies the cross-protocol rule, the row transport, the
// protocol defaults, and variable substitution (spec §9.1). It also reports
// whether a host rule derived the base URL's authority (Resolved.HostDerivedByRule).
func (r *Registry) buildTransport(rec *record, row Model, proto string) (Transport, bool, []string) {
	t := r.transportShape(rec, row, proto)
	// The templates the URL is built from, captured before substitution, are
	// the authoritative list of variables Resolved may expose (URL parts such
	// as a region, resource, or project): the effective base URL template —
	// the row's own when it has one, else the provider's — and the endpoint
	// templates. Resolved is serialized by `evener models inspect`, so no
	// vars_env value that the URL does not use is ever exposed.
	baseURLTemplate := t.BaseURL
	templates := []string{baseURLTemplate, t.Endpoint, t.StreamEndpoint, t.ModelsEndpoint, t.CountTokensEndpoint}

	var warnings, varWarnings []string
	// One lookup serves the base URL, the endpoint templates, and the Vars
	// scan, so a user `vars` entry with an unset $ENV reference is reported
	// once however many templates read it (spec §10).
	lookup := r.varLookupWith(rec, t, func(w string) { varWarnings = append(varWarnings, w) })
	url, missing, hostWarnings := r.resolveBaseURLWith(rec, t, lookup)
	t.BaseURL = url
	warnings = append(warnings, hostWarnings...)
	for _, field := range []*string{&t.Endpoint, &t.StreamEndpoint, &t.ModelsEndpoint, &t.CountTokensEndpoint} {
		expanded, m := expandTemplate(*field, lookup)
		*field = expanded
		missing = append(missing, m...)
	}
	slices.Sort(missing)
	for _, name := range slices.Compact(missing) {
		varWarnings = append(varWarnings, "unresolved variable "+name)
	}
	slices.Sort(varWarnings)
	warnings = append(warnings, slices.Compact(varWarnings)...)
	resolved := map[string]string{}
	for _, tpl := range templates {
		for _, name := range templatePlaceholders(tpl) {
			if v, ok := lookup(name); ok {
				resolved[name] = v
			}
		}
	}
	// A host the vertex-location rule derived from the location used the
	// location as surely as a path placeholder would have, so it is exposed
	// too (and the regional warning reads it). A host supplied directly used
	// no location. Only a {GOOGLE_VERTEX_HOST} in the base URL's authority —
	// the part of the request URL that names the endpoint — makes the rule its
	// author, and only when the rule would accept the location: a location it
	// refuses leaves the placeholder unresolved and derives no endpoint.
	var hostDerived bool
	if t.HostRule == HostRuleVertexLocation && authorityVars(baseURLTemplate)["GOOGLE_VERTEX_HOST"] {
		_, supplied := lookup("GOOGLE_VERTEX_HOST")
		loc, located := lookup("GOOGLE_VERTEX_LOCATION")
		hostDerived = !supplied && located && validVertexLocation(loc)
		if hostDerived {
			resolved["GOOGLE_VERTEX_LOCATION"] = loc
		}
	}
	t.Vars = resolved
	return t, hostDerived, warnings
}

// templatePlaceholders names the {VARIABLE} placeholders a URL template reads.
func templatePlaceholders(tpl string) []string {
	matches := placeholderRe.FindAllStringSubmatch(tpl, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[1])
	}
	return out
}

// resolveCredentials expands a record's credential fields once per
// resolution: the auth header's expansion feeds both the credential and
// the header map, so a failing command runs once (a second run could
// also race the first and split the outcome between credential and header).
// A failing auth header is reported once, by the header loop that
// names it; the credential path's parallel reason is suppressed here and
// kept only on the listing path, which builds no header map.
func (r *Registry) resolveCredentials(rec *record, transport Transport) (Credential, map[string]string, []string) {
	auth := r.authorizationMode(rec, transport, false)
	cred, cw := r.credentialWithAuth(rec, auth, transport, true, false)
	credHeaders, hw := r.expandCredentialHeaders(rec.head.CredentialHeaders, auth)
	return cred, credHeaders, append(cw, hw...)
}

// expandCredentialHeaders builds the resolved credential-header map. The
// key authHeaderKey resolved — the Authorization header, whatever case its
// author wrote — arrives pre-expanded from resolveCredentials, so its
// command expressions run once per resolution; every other header expands
// here. A header with no credential material — an empty expansion, or one
// whose only authored material is a bare auth scheme word — is not
// present: it drops with a warning naming it. A raw-empty value is spec
// §10's removal of an inherited header and stays silent. The keys are
// walked sorted, so the same config warns in the same order every time.
func (r *Registry) expandCredentialHeaders(headers map[string]string, auth authExpansion) (map[string]string, []string) {
	credHeaders := map[string]string{}
	var warnings []string
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		v := headers[k]
		if v == "" {
			continue
		}
		if auth.present && k == auth.key {
			switch {
			case len(auth.unresolved) > 0:
				warnings = append(warnings, fmt.Sprintf("credential header %q: %s", k, missingReason(auth.unresolved)))
			case auth.expanded == "":
				warnings = append(warnings, fmt.Sprintf("credential header %q: expands to an empty value", k))
			case auth.noMaterial:
				warnings = append(warnings, fmt.Sprintf("credential header %q: expands to nothing but an auth scheme word", k))
			default:
				credHeaders[k] = auth.expanded
			}
			continue
		}
		if e, missing := expandEnv(v, r.env); len(missing) == 0 && e != "" && !r.schemeWordDefault(v) {
			credHeaders[k] = e
		} else if len(missing) > 0 {
			warnings = append(warnings, fmt.Sprintf("credential header %q: %s", k, missingReason(missing)))
		} else if e == "" {
			warnings = append(warnings, fmt.Sprintf("credential header %q: expands to an empty value", k))
		} else {
			warnings = append(warnings, fmt.Sprintf("credential header %q: expands to nothing but an auth scheme word", k))
		}
	}
	return credHeaders, warnings
}

// buildHeaders merges header layers and applies spec §10: an unset $VAR
// drops the header; an empty value removes an inherited header.
func (r *Registry) buildHeaders(layers ...map[string]string) map[string]string {
	merged := map[string]string{}
	for _, layer := range layers {
		maps.Copy(merged, layer)
	}
	out := map[string]string{}
	for k, v := range merged {
		if v == "" {
			continue
		}
		// A header whose reference or command resolves to nothing drops out
		// silently by design: display headers carry no credential, so there is
		// no auth failure to explain — unlike expandCredentialHeaders, which
		// warns for exactly that reason.
		expanded, missing := expandEnv(v, r.env)
		if len(missing) > 0 || expanded == "" {
			continue
		}
		out[k] = expanded
	}
	return out
}

// ServesModel reports whether one known instance has an enabled row for id.
// Hub availability is separate: explicit session routing may use a hub-off row.
func (r *Registry) ServesModel(instance, id string) bool {
	inst, ok := r.instances[instance]
	return ok && r.servesModel(inst, id)
}

func (r *Registry) servesModel(inst *instance, id string) bool {
	hit := r.lookupRow(inst.rec, id)
	if hit.synthesized {
		return false
	}
	ref := Ref{Instance: inst.name, Model: id}
	return !r.recordMayDisable(inst.rec) || !r.modelDisabled(inst.rec, ref, hit)
}

// FindModel lists the instances that serve a model id, in default ranking
// (spec §7.5). It never performs network I/O.
func (r *Registry) FindModel(id string) []Ref {
	var out []Ref
	for _, inst := range r.rankedInstances() {
		if !BoolValue(inst.rec.head.Disabled) && r.servesModel(inst, id) {
			out = append(out, Ref{Instance: inst.name, Model: id})
		}
	}
	return out
}

// replayStep is one position of a record's layer replay: a layer tag's
// top-level glob rows, or a present layer's own rows. globs lists the rows
// matching the reference in spec §4.1 order, and exact names the exact row
// the position holds for the reference, "" when it holds none. Every caller
// applies globs first and exact second, so within a position the exact row
// wins.
type replayStep struct {
	tag   string
	rows  map[string]Model
	globs []string
	exact string
}

// replayHooks names what a replay does at each position of the layer order.
// Nil hooks are skipped.
type replayHooks struct {
	// live applies the live roster facts. It runs once, after the snapshot and
	// overlay positions and before the config layer.
	live func()
	// provider applies one present layer's provider-level caps, after live and
	// before that layer's glob rows.
	provider func(layer capLayer)
	// visit applies one position's glob rows and exact row.
	visit func(step replayStep)
}

// replayScope names what the replay matches rows against: the reference, the
// alias-target row id whose globs apply too, and the exact row the reference
// looks up.
type replayScope struct {
	ref   string
	altID string
	exact string
}

// replayLayerOrder is the position of each layer tag in the replay.
var replayLayerOrder = map[string]int{LayerSnapshot: 0, LayerOverlay: 1, LayerConfig: 2}

// replayOrdered walks a record's layers in order, calling the hooks of h at
// each position. Top-level glob rows for a tag that has no layer on the record
// replay at that tag's true position, interleaved with the present layers:
// snapshot extras before the first layer, overlay extras before live and
// before config, config extras after live. An overlay extra never lands after
// config rows, so curated values cannot overwrite user config; a config extra
// still lands after live, so user config wins over live facts on implicit
// records too. A layer's own tag replays its extras after the layer's provider
// caps and before its rows. Resolve and modelDisabled both visit the positions
// here, so the cheap Disabled replay cannot drift from the full one.
func (r *Registry) replayOrdered(rec *record, scope replayScope, h replayHooks) {
	seenTag := map[string]bool{}
	liveApplied := false
	extrasFor := func(tag string) {
		if seenTag[tag] {
			return
		}
		seenTag[tag] = true
		if h.visit != nil && len(r.topGlobs[tag]) > 0 {
			h.visit(replayStep{tag: tag, rows: r.topGlobs[tag], globs: orderedGlobKeys(r.topGlobs[tag], scope.ref, scope.altID)})
		}
	}
	applyLive := func() {
		if h.live != nil && !liveApplied {
			h.live()
		}
		liveApplied = true
	}
	for _, layer := range rec.getLayers() {
		for _, tag := range []string{LayerSnapshot, LayerOverlay} {
			if replayLayerOrder[tag] < replayLayerOrder[layer.tag] {
				extrasFor(tag)
			}
		}
		if layer.tag == LayerConfig {
			applyLive()
		}
		if h.provider != nil {
			h.provider(layer)
		}
		extrasFor(layer.tag)
		if h.visit != nil {
			h.visit(replayStep{tag: layer.tag, rows: layer.rows, globs: orderedGlobKeys(layer.rows, scope.ref, scope.altID), exact: scope.exact})
		}
	}
	// Missing snapshot and overlay extras that sort after every present layer
	// replay before live; missing config extras replay after it.
	extrasFor(LayerSnapshot)
	extrasFor(LayerOverlay)
	applyLive()
	extrasFor(LayerConfig)
}

// modelDisabled replays just the Disabled flag for a reference at the same
// positions resolveOn's full replay visits: every matching glob in spec §4.1
// order then the exact row, later layers after earlier ones, so the last
// writer wins. Alias rows follow the same rules as there: a same-provider
// alias takes its target's verdict outright, and a cross-provider alias
// takes it as the default its own flag overrides. Cheap enough for browse
// paths like FindModel that must not pay for a full resolve per candidate.
func (r *Registry) modelDisabled(rec *record, ref Ref, hit lookupHit) bool {
	altID := hit.altRowID(ref.Model)
	// A cross-provider alias carries its own flag on this instance, so the
	// verdict it inherits from its target is only the default: it stands when
	// the alias's own rows set nothing in the replay below. Globs replay
	// against the reference and the target's row id the way resolveOn's
	// altID does, so a provider-scoped glob written for the model the alias
	// names applies here too and the two answers cannot drift.
	var inherited *bool
	if hit.rowID != "" {
		if aliasOf := rec.getRows()[hit.rowID].AliasOf; aliasOf != "" {
			if v, same, targetID, ok := r.aliasTargetVerdict(rec, aliasOf); ok {
				if same {
					return v
				}
				inherited = &v
				altID = aliasAltID(altID, targetID)
			}
		}
	}
	var disabled, set bool
	r.replayOrdered(rec, replayScope{ref: ref.Model, altID: altID, exact: hit.rowID}, replayHooks{visit: func(step replayStep) {
		for _, g := range step.globs {
			if d := step.rows[g].Disabled; d != nil {
				disabled, set = *d, true
			}
		}
		if step.exact == "" {
			return
		}
		if row, ok := step.rows[step.exact]; ok && row.Disabled != nil {
			disabled, set = *row.Disabled, true
		}
	}})
	if !set && inherited != nil {
		return *inherited
	}
	return disabled
}

// aliasTargetVerdict reports the Disabled verdict an alias inherits from its
// target — the target row's own effective replay — and whether that target
// lives on the same record. A same-provider alias follows the verdict
// outright; a cross-provider one treats it as the default its own flag
// overrides. targetID names the target row, which the caller needs to match
// the same globs the full replay does. It answers ok=false for a dangling
// alias, whose own replay then applies as before. Acceptance matches
// resolveAliasTarget (an exact non-alias row, same provider or
// provider-id/id) but without paying for a full resolve.
func (r *Registry) aliasTargetVerdict(rec *record, aliasOf string) (disabled, same bool, targetID string, ok bool) {
	target, id, ok := r.aliasTargetRow(rec, aliasOf)
	if !ok {
		return false, false, "", false
	}
	return r.modelDisabled(target, Ref{Instance: target.name, Model: id}, lookupHit{rowID: id, wireID: id, step: "row"}), target == rec, id, true
}

// AliasTarget resolves a model id to the row a toggle writes: the id
// itself, unless it names an alias — a same-provider alias's flag lives on
// its target, while a cross-provider alias carries its own row on this
// instance — or a region-prefixed / dated-suffix variant (then the canonical
// row the variant resolves to — one logical model, one toggleable row). A
// glob id, a dangling alias, an unknown model, and an unknown instance are
// errors.
func (r *Registry) AliasTarget(instance, model string) (Ref, error) {
	rec, ok := r.recordFor(instance)
	if !ok {
		return Ref{}, r.unknownInstance(instance)
	}
	if isGlob(model) {
		return Ref{}, fmt.Errorf("model %q is a glob: the sheet toggles exact rows only", model)
	}
	recRows := rec.getRows()
	if m, ok := recRows[model]; ok && m.AliasOf != "" {
		return r.aliasTargetRef(rec, model, m)
	}
	hit := r.lookupRow(rec, model)
	if hit.synthesized {
		return Ref{}, fmt.Errorf("model %q is not a known model of instance %q", model, instance)
	}
	// A region-prefixed or dated-suffix variant resolves to its canonical
	// row: the toggle writes that row, so one logical model keeps one
	// toggleable row instead of authoring a new exact row per variant.
	// When that canonical row is itself an alias, the write routes through
	// the same decision the exact-alias branch above makes: a same-provider
	// alias writes its target, while a cross-provider one writes its own
	// row here. Live-only ids carry no rowID; they fall through to the
	// verbatim reference the steps above already validated.
	if hit.rowID != "" {
		if m, ok := recRows[hit.rowID]; ok && m.AliasOf != "" {
			return r.aliasTargetRef(rec, hit.rowID, m)
		}
		return Ref{Instance: rec.name, Model: hit.rowID}, nil
	}
	return Ref{Instance: rec.name, Model: model}, nil
}

// aliasTargetRef resolves one alias row to the Ref a toggle writes. A
// same-provider alias writes its target row: one connection, one model, one
// flag (lockstep). A cross-provider alias writes the alias's own row on this
// instance instead — the config layer cannot author the target's record, and
// the read path lets that flag override the verdict inherited from the
// target — so each connection carries its own choice. rowID names the alias
// row itself, which a region-prefixed or dated-suffix spelling reaches
// without matching it.
func (r *Registry) aliasTargetRef(rec *record, rowID string, alias mergedRow) (Ref, error) {
	target, id, ok := r.aliasTargetRow(rec, alias.AliasOf)
	if !ok {
		return Ref{}, fmt.Errorf("alias_of %q does not name an existing non-alias row", alias.AliasOf)
	}
	if target != rec {
		return Ref{Instance: rec.name, Model: rowID}, nil
	}
	return Ref{Instance: rec.name, Model: id}, nil
}

// recordMayDisable reports whether any layer of rec or the top-level glob
// rows set Disabled at all — or any alias row names a cross-provider
// target that may itself be disabled. Browse paths check this once before
// replaying per row: with no flag anywhere every answer is false. The
// cross-provider walk follows aliasTargetRow's acceptance (an exact
// non-alias row) with a visited set, so a mutual alias cycle terminates
// instead of overflowing the stack.
func (r *Registry) recordMayDisable(rec *record) bool {
	return r.recordMayDisableSeen(rec, map[*record]bool{})
}

func (r *Registry) recordMayDisableSeen(rec *record, seen map[*record]bool) bool {
	if seen[rec] {
		return false
	}
	seen[rec] = true
	recRows, recLayers := rec.modelState()
	for _, layer := range recLayers {
		for _, m := range layer.rows {
			if m.Disabled != nil {
				return true
			}
		}
	}
	for _, rows := range r.topGlobs {
		for _, m := range rows {
			if m.Disabled != nil {
				return true
			}
		}
	}
	for _, m := range recRows {
		if m.AliasOf == "" {
			continue
		}
		if i := strings.Index(m.AliasOf, "/"); i > 0 {
			id := m.AliasOf[i+1:]
			if isGlob(m.AliasOf[:i]) || isGlob(id) {
				continue
			}
			target, ok := r.recordFor(m.AliasOf[:i])
			if !ok || target == rec || seen[target] {
				continue
			}
			row, ok := target.getRows()[id]
			if !ok || row.AliasOf != "" {
				continue
			}
			if r.recordMayDisableSeen(target, seen) {
				return true
			}
		}
	}
	return false
}

// InstanceModels lists an instance's known models with their effective
// disabled state, sorted by id, for the Providers pane's per-model toggles:
// the same live-authoritative or static-fallback set ModelIDs lists, with
// alias rows included.
//
// An alias row names a model the provider serves under another id (the Codex
// family aliases gpt-5.6-sol/terra/luna onto openai's rows), and the picker
// offers those names - so the list of what can be toggled has to carry them
// too. Every listed row is toggleable: AliasTarget names the row a toggle
// writes. A dangling alias — the target is gone, so load hides the row —
// stays out, because no row a toggle could write exists for it. A
// same-provider alias writes its target, so every spelling of one model on
// one connection shares one flag. A cross-provider alias writes its own row
// on this instance instead, so each connection carries its own choice; the
// row below reports what that choice comes to (modelDisabled): the target's
// verdict is the default, and a flag on the alias's own row overrides it.
//
// A toggle on a live-only id authors an exact config row, which precedes live
// lookup, so the exception takes effect.
func (r *Registry) InstanceModels(instance string) ([]InstanceModel, error) {
	rec, err := r.requireRecord(instance)
	if err != nil {
		return nil, err
	}
	live, authoritative := r.liveListingState(rec.name)
	ids := modelIDsFromMap(rec, live, authoritative)
	nonConfigVisible := nonConfigVisibleIDs(rec, live, authoritative)
	var authoredModels map[string]Model
	if r.userLayer != nil {
		if p, ok := r.userLayer.Providers[rec.name]; ok {
			authoredModels = p.Models
		}
	}
	out := make([]InstanceModel, 0, len(ids))
	recRows := rec.getRows()
	for _, id := range ids {
		hit := lookupRowWithLive(rec, id, live)
		if hit.rowID != "" {
			if aliasOf := recRows[hit.rowID].AliasOf; aliasOf != "" {
				if _, _, ok := r.aliasTargetRow(rec, aliasOf); !ok {
					// A dangling alias — load hides the row, with a warning —
					// names nothing a toggle could write: AliasTarget refuses
					// it, so listing it would render a switch that can only
					// fail. The row is not a model the provider serves, so it
					// stays out of the inventory.
					continue
				}
			}
		}
		summary := r.modelSummary(rec, Ref{Instance: rec.name, Model: id}, hit, live)
		var authoredOnly, customized bool
		if authoredRow, ok := authoredModels[id]; ok && !isGlob(id) {
			authoredOnly = !nonConfigVisible[id]
			customized = authoredOnly || modelHasAuthoredCustomizations(authoredRow)
		}
		out = append(out, InstanceModel{
			ID:                  id,
			Disabled:            summary.disabled,
			AuthoredOnly:        authoredOnly,
			Customized:          customized,
			ContextWindow:       summary.contextWindow,
			CompactionThreshold: summary.compactionThreshold,
		})
	}
	return out, nil
}

// IsAuthoredOnlyModel reports whether model on instance exists in the inventory
// solely because providers.toml authored an exact [providers.<instance>.models.<model>]
// entry for it (absent from the instance's non-config visible catalog/overlay/live rows).
func (r *Registry) IsAuthoredOnlyModel(instance, model string) bool {
	if r == nil || model == "" || isGlob(model) || r.userLayer == nil {
		return false
	}
	rec, ok := r.recordFor(instance)
	if !ok {
		return false
	}
	p, ok := r.userLayer.Providers[rec.name]
	if !ok {
		return false
	}
	if _, ok := p.Models[model]; !ok {
		return false
	}
	live, authoritative := r.liveListingState(rec.name)
	return !nonConfigVisibleIDs(rec, live, authoritative)[model]
}

func nonConfigVisibleIDs(rec *record, live map[string]Model, authoritative bool) map[string]bool {
	seen := map[string]bool{}
	for _, layer := range rec.getLayers() {
		if layer.tag == LayerConfig || authoritative || (len(live) > 0 && layer.tag != LayerOverlay) {
			continue
		}
		for id := range layer.rows {
			if !isGlob(id) {
				seen[id] = true
			}
		}
	}
	for id := range live {
		seen[id] = true
	}
	return seen
}

func modelHasAuthoredCustomizations(m Model) bool {
	m.ID = ""
	m.Disabled = nil
	if len(m.Headers) == 0 {
		m.Headers = nil
	}
	return !reflect.DeepEqual(m, Model{})
}

type modelSummaryResult struct {
	disabled            bool
	contextWindow       *int
	maxInputTokens      *int
	compactionThreshold *int
}

// modelSummary replays Disabled, ContextWindow, MaxInputTokens, and
// CompactionThreshold across the same ordered positions as resolveLayersModeLive
// without reflection, transport building, or URL parsing.
func (r *Registry) modelSummary(rec *record, ref Ref, hit lookupHit, live map[string]Model) modelSummaryResult {
	altID := hit.altRowID(ref.Model)
	var (
		aliasLockstep       bool
		aliasTargetDisabled bool
		inheritedDisabled   *bool
		contextWindow       *int
		maxInputTokens      *int
		compactionThreshold *int
	)
	if hit.rowID != "" {
		if aliasOf := rec.getRows()[hit.rowID].AliasOf; aliasOf != "" {
			if targetRec, targetID, ok := r.aliasTargetRow(rec, aliasOf); ok {
				targetLive := live
				if targetRec != rec {
					targetLive = r.liveRowMap(targetRec.name)
				}
				targetHit := lookupRowWithLive(targetRec, targetID, targetLive)
				targetSum := r.modelSummary(targetRec, Ref{Instance: targetRec.name, Model: targetID}, targetHit, targetLive)
				contextWindow = targetSum.contextWindow
				maxInputTokens = targetSum.maxInputTokens
				compactionThreshold = targetSum.compactionThreshold
				if targetRec == rec {
					aliasLockstep = true
					aliasTargetDisabled = targetSum.disabled
				} else {
					inheritedDisabled = &targetSum.disabled
				}
				altID = aliasAltID(altID, targetID)
			}
		}
	}
	var disabled, disabledSet bool
	applyCaps := func(c Caps) {
		if c.ContextWindow != nil {
			contextWindow = c.ContextWindow
		}
		if c.MaxInputTokens != nil {
			maxInputTokens = c.MaxInputTokens
		}
		if c.CompactionThreshold != nil {
			compactionThreshold = c.CompactionThreshold
		}
	}
	r.replayOrdered(rec, replayScope{ref: ref.Model, altID: altID, exact: hit.rowID}, replayHooks{
		live: func() {
			lr, ok := live[ref.Model]
			byWireID := false
			if !ok && hit.wireID != ref.Model {
				lr, ok = live[hit.wireID]
				byWireID = true
			}
			if !ok {
				return
			}
			lc := lr.Caps
			if byWireID && r.overlayRowDeclaresWindow(rec, hit.rowID) {
				lc.ContextWindow = nil
			}
			applyCaps(lc)
		},
		provider: func(layer capLayer) {
			applyCaps(layer.provider)
		},
		visit: func(step replayStep) {
			for _, g := range step.globs {
				gr := step.rows[g]
				applyCaps(gr.Caps)
				if gr.Disabled != nil {
					disabled, disabledSet = *gr.Disabled, true
				}
			}
			if step.exact == "" {
				return
			}
			if row, ok := step.rows[step.exact]; ok {
				applyCaps(row.Caps)
				if row.Disabled != nil {
					disabled, disabledSet = *row.Disabled, true
				}
			}
		},
	})
	if aliasLockstep {
		disabled = aliasTargetDisabled
	} else if !disabledSet && inheritedDisabled != nil {
		disabled = *inheritedDisabled
	}
	if compactionThreshold != nil {
		if ceiling := (Caps{ContextWindow: contextWindow, MaxInputTokens: maxInputTokens}).InputCeiling(); ceiling > 0 && *compactionThreshold >= ceiling {
			compactionThreshold = nil
		}
	}
	return modelSummaryResult{
		disabled:            disabled,
		contextWindow:       clonePointer(contextWindow),
		maxInputTokens:      clonePointer(maxInputTokens),
		compactionThreshold: clonePointer(compactionThreshold),
	}
}

// LiveSaysNoTools reports the §5 visibility rule: a row is hidden when the
// live layer is the one that set Tools = false.
func LiveSaysNoTools(row Resolved) bool {
	return row.Caps.Tools != nil && !*row.Caps.Tools && row.Provenance["Tools"] == LayerLive
}

// ModelVisible reports the §5 listing visibility rule for a resolved row:
// hidden rows and rows whose live layer says Tools = false are not offered.
func ModelVisible(row Resolved) bool {
	return !row.Model.Hidden && !LiveSaysNoTools(row)
}

// ListedModels lists an instance's visible models, sorted by id, applying the
// same §5 visibility rule as the model listing. A usable live listing hides
// snapshot/cache-only ids while curated overlay and user rows remain additive;
// an authoritative account roster is the whole catalog, so only its ids are
// visible. Without live rows, the exact catalog rows are the fallback.
func (r *Registry) ListedModels(instance string) ([]Resolved, error) {
	rec, err := r.requireRecord(instance)
	if err != nil {
		return nil, err
	}
	live, authoritative := r.liveListingState(rec.name)
	ids := modelIDsFromMap(rec, live, authoritative)
	out := make([]Resolved, 0, len(ids))
	for _, id := range ids {
		row, err := r.resolveOnMode(rec, Ref{Instance: rec.name, Model: id}, nil, resolveFacts, true, false)
		if err != nil || !ModelVisible(row) {
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

// ModelIDs lists an instance's visible model ids, sorted. It applies the same
// §5 visibility rule as ListedModels: hidden rows, disabled rows, and rows
// whose live layer says Tools = false are omitted.
func (r *Registry) ModelIDs(instance string) ([]string, error) {
	rows, err := r.ListedModels(instance)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ModelID
	}
	return ids, nil
}

// AllModelIDs lists every candidate model id for the instance, sorted,
// including hidden and disabled rows. Diagnostics such as `models list --all`
// use it to report those rows; callers offering selectable models use ModelIDs.
func (r *Registry) AllModelIDs(instance string) ([]string, error) {
	rec, err := r.requireRecord(instance)
	if err != nil {
		return nil, err
	}
	live, authoritative := r.liveListingState(rec.name)
	return modelIDsFromMap(rec, live, authoritative), nil
}

// FallbackModelIDs lists an instance's exact non-live rows, sorted. Callers use
// this when a live endpoint answered unusably but must retain that failure as a
// diagnostic instead of pretending the catalog itself was live.
func (r *Registry) FallbackModelIDs(instance string) ([]string, error) {
	rec, ok := r.recordFor(instance)
	if !ok {
		return nil, r.unknownInstance(instance)
	}
	return exactRowIDs(rec), nil
}

// CatalogModelIDs lists a curated provider's visible model ids, sorted. It
// needs no instance, so `evener models list` can show a provider nobody has
// configured (spec §11.1's --all).
func (r *Registry) CatalogModelIDs(id string) ([]string, error) {
	rec, ok := r.curated[id]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", id)
	}
	listing, _ := r.LiveListingFor(id)
	return modelIDs(rec, listing), nil
}

func modelIDs(rec *record, listing LiveListing) []string {
	live := listing.Rows
	liveMap := make(map[string]Model, len(live))
	for _, m := range live {
		liveMap[m.ID] = m
	}
	return modelIDsFromMap(rec, liveMap, listing.Authoritative)
}

func modelIDsFromMap(rec *record, live map[string]Model, authoritative bool) []string {
	seen := map[string]bool{}
	if authoritative {
		// The account roster is the whole catalog: every static row is
		// invisible, including the bundled snapshot and curated overlay.
	} else if len(live) == 0 {
		for _, id := range exactRowIDs(rec) {
			seen[id] = true
		}
	} else {
		for _, layer := range rec.getLayers() {
			if layer.tag != LayerOverlay && layer.tag != LayerConfig {
				continue
			}
			for id := range layer.rows {
				if !isGlob(id) {
					seen[id] = true
				}
			}
		}
	}
	for id := range live {
		seen[id] = true
	}
	return sortedKeys(seen)
}

// ResolveCatalog resolves a model against a curated provider record
// directly, for listings that browse the catalog rather than name an
// instance. An id that is not an instance still resolves, with a warning
// saying so; Resolve stays strict (spec §5.2).
func (r *Registry) ResolveCatalog(id, model string) (Resolved, error) {
	rec, ok := r.curated[id]
	if !ok {
		return Resolved{}, fmt.Errorf("unknown provider %q", id)
	}
	var warnings []string
	if _, ok := r.instances[id]; !ok {
		warnings = append(warnings, "not an instance: add a [providers."+id+"] entry or export its key")
	}
	return r.resolveOn(rec, Ref{Instance: id, Model: model}, warnings)
}

// ErrEmptyModelReference reports a model reference with no model half.
var ErrEmptyModelReference = errors.New("empty model reference")
