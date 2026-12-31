package registry

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/auth/githubcopilot"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/valueexpr"
)

// instance is a usable named provider (spec §5.1).
type instance struct {
	name     string
	rec      *record
	implicit bool
	rank     int
	// autoSelectable is false for a Copilot instance whose record exists but
	// cannot launch: it stays listed, while DefaultInstance's automatic
	// ranking skips it. Every other scheme keeps the listing's policy.
	autoSelectable bool
}

// Instance is the listing view of an instance (spec §5.1, §11.2).
type Instance struct {
	Name             string            `json:"name"`
	ProviderID       string            `json:"provider_id,omitempty"`
	Base             string            `json:"base,omitempty"`
	Protocol         string            `json:"protocol"`
	Surface          string            `json:"surface,omitempty"`
	Auth             string            `json:"auth"`
	BaseURL          string            `json:"base_url,omitempty"`
	Vars             map[string]string `json:"vars,omitempty"`
	DefaultModel     string            `json:"default_model,omitempty"`
	Implicit         bool              `json:"implicit"`
	Disabled         bool              `json:"disabled,omitempty"`
	BaseURLIsDefault bool              `json:"base_url_is_default,omitempty"`
	Hidden           bool              `json:"hidden,omitempty"`
	Default          bool              `json:"default,omitempty"`
	CredentialSource string            `json:"credential_source"`
	// ShadowedEnvVar names an environment variable that is set but loses to
	// a higher-precedence credential (api_key, credential_headers, or
	// store, spec §10); empty when no such variable is set, including when
	// an env source is itself what resolves.
	ShadowedEnvVar string   `json:"shadowed_env_var,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

// envVarName is the spec §6.2 rule: the id uppercased with `-` → `_`.
func envVarName(id string) string {
	return strings.ToUpper(strings.ReplaceAll(id, "-", "_"))
}

// InstanceKeyEnvVar is the environment variable a custom-named instance
// falls back to for its key: the name uppercased with `-` → `_`, plus
// _API_KEY (spec §10). Resolution consults it last, and only for a name
// that is not itself a registry provider id; `evener providers add` names
// it when it has to say which variable to set.
func InstanceKeyEnvVar(name string) string {
	return envVarName(name) + "_API_KEY"
}

// oauthRecordPath is where the Codex transport keeps an instance's OAuth
// record (spec §9.5): auth/<instance>.json under the state root.
func oauthRecordPath(stateRoot, instance string) string {
	return filepath.Join(stateRoot, userdirs.OAuthRecordsDirName, instance+".json")
}

// copilotRecordState classifies the record the Copilot auth scheme reads.
type copilotRecordState int

const (
	copilotRecordMissing copilotRecordState = iota
	copilotRecordUnusable
	copilotRecordReady
)

// copilotAuthState reads the instance's Copilot record and reports whether
// it can authenticate a launch without a fresh login. Corrupt,
// scheme-mismatched, refresh-rejected, refresh-expired, and otherwise
// login-required records are unusable; an expired access token with a usable
// refresh token is ready.
func (r *Registry) copilotAuthState(name string) copilotRecordState {
	if r.stateRoot == "" {
		return copilotRecordMissing
	}
	rec, err := githubcopilot.LoadAuth(r.stateRoot, name)
	switch {
	case errors.Is(err, githubcopilot.ErrAuthNotFound):
		return copilotRecordMissing
	case err != nil:
		return copilotRecordUnusable
	case rec.NeedsLogin(time.Now()):
		return copilotRecordUnusable
	}
	return copilotRecordReady
}

// authReadyToLaunch reports whether automatic instance and default selection
// may use the instance without an explicit `default`. Every scheme but
// Copilot keeps the presence policy the listing already applied; Copilot
// requires a record that can actually launch.
func (r *Registry) authReadyToLaunch(name string, t Transport) bool {
	return t.Auth != AuthOAuthGitHubCopilot || r.copilotAuthState(name) == copilotRecordReady
}

// implicitCredentialReady applies the same no-network credential gate to a
// derived provider and its sparse availability shadow.
func (r *Registry) implicitCredentialReady(rec *record, t Transport) bool {
	if t.Auth == AuthNone || t.Auth == AuthOptionalBearer {
		return true
	}
	cred, _ := r.credential(rec, t)
	return cred.Source != "none"
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// adcAvailable reports whether application-default credentials can be found
// without the network: the GOOGLE_APPLICATION_CREDENTIALS file or the
// well-known gcloud file. The metadata server is never probed (spec §5.1).
func adcAvailable(env func(string) (string, bool)) bool {
	if p, ok := env("GOOGLE_APPLICATION_CREDENTIALS"); ok && p != "" {
		return fileExists(p)
	}
	home, _ := env("HOME")
	if home == "" {
		return false
	}
	return fileExists(filepath.Join(home, ".config", "gcloud", "application_default_credentials.json"))
}

// ProviderRenameLeavesInstance reports whether a rename that frees the curated
// provider id would leave an instance resolving under that id. A rename moves
// the user's own layers - the authored providers.toml entry, the stored
// credential and the OAuth record - away from the old name; what it cannot
// move is the curated definition and the host environment. So the id re-derives
// an instance exactly when the curated provider actually derives one - the
// same condition computeInstances uses: it is marked implicit and not hidden -
// and needs no credential the rename moves: a keyless scheme (auth none or
// optional-bearer), a set api_key_env variable, or the ADC file under gcp-adc.
// The vocabulary is the ownership predicate's (environmentBacked): only
// env:<VAR> and adc count as the environment's, so an inline api_key or
// credential_headers expression is never a re-derivation here. No curated
// record carries either (the catalog conversion sets only api_key_env), and a
// present higher-priority expression is terminal in credential() anyway, so it
// never falls through to the candidates below. A non-implicit or hidden
// curated provider resolves no instance of its own, and the OAuth schemes'
// only credential is the record the rename moves, so all answer false. False
// for an id that is not curated.
//
// This is the rule the hub's instance listing computes once (renameLeavesRow)
// so the rename note does not have to infer it from InstanceEntry, which
// cannot see ADC availability or the curated set.
func (r *Registry) ProviderRenameLeavesInstance(id string) bool {
	rec, ok := r.curated[id]
	if !ok || rec.head.Hidden {
		return false
	}
	// computeInstances derives a row only for a curated record marked
	// implicit; a non-implicit provider id resolves no instance on its own, so
	// freeing the name leaves nothing to re-derive.
	if rec.head.Implicit == nil || !*rec.head.Implicit {
		return false
	}
	// The scheme the listing derives the instance with — the same
	// connectionTransport computeInstances reads — decides the verdict, so a
	// default row or glob that overrides the head's auth scheme moves the
	// rename verdict with the instance the listing shows. A Copilot account's
	// connection identity is its head's transport, whatever the row
	// generates. The header-key check below resolves it once here, with the
	// switch, rather than re-deriving the default row and globs.
	transport := r.connectionTransport(rec)
	switch transport.Auth {
	case AuthNone, AuthOptionalBearer:
		return true
	case AuthOAuthOpenAICodex, AuthOAuthGitHubCopilot:
		// The record is the only credential these schemes read, and the rename
		// moves it.
		return false
	case AuthGCPADC:
		return adcAvailable(r.env)
	}
	// A present inline credential expression is terminal in credential():
	// whether it resolves or its variables are unset, it is the row's
	// credential and never the environment's (the ownership predicate allow-lists
	// only env:<VAR> and adc), so it is not a rename re-derivation and it does
	// not fall through to the api_key_env candidates below. A present
	// expression whose variables are unset means the row resolves nothing at
	// all, which is also false.
	if rec.head.APIKey != "" || authHeaderKey(rec.head.CredentialHeaders, authHeaderName(transport)) != "" {
		return false
	}
	for _, name := range r.effectiveAPIKeyEnv(rec) {
		if v, ok := r.env(name); ok && v != "" {
			return true
		}
	}
	return false
}

// effectiveAPIKeyEnv applies the endpoint stop (spec §10): an explicit
// instance whose literal base_url names a different endpoint from its base
// does not inherit the base's api_key_env; its own api_key_env always
// counts. "Different" is judged against the base's URL both as resolved in
// this environment and with the curated defaults alone, so copying the
// default URL verbatim is not different even when an env override is set.
func (r *Registry) effectiveAPIKeyEnv(rec *record) []string {
	if rec.curated || rec.providerID == "" || rec.ownBaseURL == "" {
		return rec.head.APIKeyEnv
	}
	base := r.curated[rec.providerID]
	own, _, _ := r.resolveBaseURL(rec, rec.head.Transport)
	live, _, _ := r.resolveBaseURL(base, base.head.Transport)
	defaults, _, _ := r.resolveBaseURLWith(base, base.head.Transport, r.defaultVarLookup(base, base.head.Transport))
	if own == live || own == defaults {
		return rec.head.APIKeyEnv
	}
	return rec.ownAPIKeyEnv
}

// firstPartyEndpoint reports whether the endpoint a specific resolution
// actually reaches - transport, the fully resolved Transport buildTransport
// produced, with config layers, glob rows, environment overrides, host
// rules, and alias imports all folded in - is its provider's own
// first-party endpoint: a vendor's hosted tools run on the vendor's own
// infrastructure, so a resolution reaching anywhere else does not get to
// carry them (WebSearch's gate, resolve.go's gateWebSearch, applies this;
// spec §10's credential endpoint stop is the analogous rule for the API
// key).
//
// The judgment is first-party by construction, not by override-detection:
// config is compositional, so the channels that can redirect a request are
// combinatorial and enumerating them cannot converge. Instead the
// provider's curated layers alone (r.curated[rec.providerID]: the
// snapshot/cache and overlay data, never the user's config or environment)
// are resolved through the same transport machinery into the canonical
// transport for (proto, rowID), and the actual transport must equal it:
// base_url componentwise (sameEndpointURL) and each request-carrying
// endpoint path exactly (Endpoint, StreamEndpoint, CountTokensEndpoint;
// ModelsEndpoint is excluded because ListModels is a bodyless GET that can
// never carry WebSearch). Any difference means the request lands somewhere
// the vendor's own data does not describe. An override that reproduces the
// canonical endpoint verbatim compares equal, so spec §10's "copying the
// default is not different" needs no special case; neither does trusting a
// curated record, whose actual resolution is the canonical one unless the
// environment redirects it - which must strip, and does, by comparing
// unequal. A record with no curated provider at all (a from-scratch
// [providers.X] with its own base_url) has no vendor data to prove
// anything against, so it is gated the same way rather than trusted:
// nothing non-explicit survives - gateWebSearch normalizes its nil to a
// silent false and strips a glob-granted true - and the instance's own
// explicit web_search remains the grant.
//
// The canonical resolution admits values from the actual resolution's own
// variable lookup only where they cannot move the request off the vendor's
// infrastructure (canonicalVarLookup): path-position vars pass through
// verbatim; authority-affecting vars - template-authority placeholders and
// the inputs the host rule derives the authority from - resolve only from
// curated defaults, the rule's own derivation, or a rule input whose
// validated shape proves it harmless (a label-shaped Vertex location), and
// otherwise stay unexpanded, failing the comparison against any
// actually-resolved URL - fail closed.
//
// ref and altID feed the canonical glob replay (canonicalRow) so curated
// glob rows match the same ids they matched in the actual resolution;
// rowID names the resolved row - the alias target's row when an alias
// imported its transport (resolveOn's canonicalRowID). All three empty is
// ResolveInstance's model-less path, judged row-less on both sides.
// TestResolve_WebSearchEndpointGate and TestResolve_WebSearchCanonicalGate
// pin the case catalog this has to get right.
func (r *Registry) firstPartyEndpointEphemeral(rec *record, transport Transport, proto, rowID, ref, altID string, ephemeral map[string]*record) bool {
	base, ok := r.curated[rec.providerID]
	if !ok {
		return false
	}
	if ephemeral != nil && base.lazy != nil && !base.lazy.validated.Load() {
		if cached, found := ephemeral[rec.providerID]; found {
			base = cached
		} else {
			tmp, err := base.lazy.buildParsed(ephemeral)
			if err != nil {
				return false
			}
			tmp.head = base.head
			ephemeral[rec.providerID] = tmp
			base = tmp
		}
	}
	var row Model
	if rowID != "" || ref != "" {
		row = r.canonicalRow(base, ref, altID, rowID)
	}
	canonical := r.transportShape(base, row, proto)
	lookup := r.canonicalVarLookup(rec, base, canonical)
	noEnv := func(string) (string, bool) { return "", false }
	baseURL, _, _ := r.resolveBaseURLVia(canonical, lookup, noEnv)
	canonical.BaseURL = baseURL
	for _, field := range []*string{&canonical.Endpoint, &canonical.StreamEndpoint, &canonical.CountTokensEndpoint} {
		expanded, _ := expandTemplate(*field, lookup)
		*field = expanded
	}
	return sameEndpointURL(transport.BaseURL, canonical.BaseURL) &&
		transport.Endpoint == canonical.Endpoint &&
		transport.StreamEndpoint == canonical.StreamEndpoint &&
		transport.CountTokensEndpoint == canonical.CountTokensEndpoint
}

// canonicalRow replays the provider's curated layers alone into the row the
// canonical resolution resolves: the merged curated exact row, plus every
// curated glob row applied in the order resolveOn applies them (top-level
// globs once per layer tag, the layer's own globs, then the exact row),
// matching against the same reference and alias-target ids the actual
// resolution matched. base's layers are curated by construction, so no
// LayerConfig contribution - the channel the gate exists to judge - can
// reach the result.
func (r *Registry) canonicalRow(base *record, ref, altID, rowID string) Model {
	baseRows, baseLayers := base.modelState()
	var row Model
	if rowID != "" {
		if m, ok := baseRows[rowID]; ok {
			row = cloneRow(m).model()
		}
	}
	// The caps and provenance sinks are discarded: only the transport
	// fields applyGlobs and applyRowScalars merge matter here. The glob
	// field collector is nil for the same reason.
	caps := Caps{}
	prov := map[string]string{}
	seenTag := map[string]bool{}
	for _, layer := range baseLayers {
		if !seenTag[layer.tag] {
			seenTag[layer.tag] = true
			r.applyGlobs(&caps, &row, r.topGlobs[layer.tag], layer.tag, ref, altID, prov, nil)
		}
		r.applyGlobs(&caps, &row, layer.rows, layer.tag, ref, altID, prov, nil)
		if rowID != "" {
			if lr, ok := layer.rows[rowID]; ok {
				applyRowScalars(&row, lr, layer.tag, prov)
			}
		}
	}
	return row
}

// canonicalVarLookup supplies variable values for the canonical resolution
// of the transport shape's base_url template. Path-position vars take the
// actual resolution's own value (rec's full lookup: user vars, environment,
// curated defaults) - both sides then expand identically, and a path value
// can never rewrite the authority the template terminated before the var
// began. Authority-affecting vars - a placeholder inside the template's
// authority region (authorityVars), or any input the shape's host RULE
// consumes to derive the authority (hostRuleAuthorityVars; template
// position cannot see those, and a poisoned derivation input rewrites the
// host on both sides identically, comparing equal) - never take a raw user
// or environment value. They resolve from the provider's curated default,
// or from the actual value only when the rule's own input validation
// proves it cannot move the derivation off the vendor's domain
// (hostRuleInputAdmissible: a label-shaped Vertex location). Anything else
// stays unexpanded, so the canonical URL cannot equal any actually-resolved
// one: fail closed.
func (r *Registry) canonicalVarLookup(rec, base *record, shape Transport) func(string) (string, bool) {
	authority := authorityVars(shape.BaseURL)
	for _, name := range hostRuleAuthorityVars(shape.HostRule) {
		authority[name] = true
	}
	actual := r.varLookup(rec, shape)
	defaults := r.defaultVarLookup(base, shape)
	return func(name string) (string, bool) {
		if authority[name] {
			if v, ok := actual(name); ok && hostRuleInputAdmissible(shape.HostRule, name, v) {
				return v, true
			}
			return defaults(name)
		}
		return actual(name)
	}
}

// hostRuleAuthorityVars names the variables a host rule consumes to
// produce the authority. The rule's derivation runs on these values, so
// they are authority-affecting wherever they appear: GOOGLE_VERTEX_LOCATION
// sits in path position in the Vertex template, yet vertexHost builds the
// host from it. OLLAMA_BASE_URL is deliberately absent - the ollama-host
// rule reads it from the environment, which the canonical resolution
// already severs (resolveBaseURLVia's env parameter).
func hostRuleAuthorityVars(rule string) []string {
	switch rule {
	case HostRuleVertexLocation:
		return []string{"GOOGLE_VERTEX_HOST", "GOOGLE_VERTEX_LOCATION"}
	case HostRuleOllamaHost:
		return []string{"OLLAMA_HOST"}
	}
	return nil
}

// hostRuleInputAdmissible reports whether a host rule's derivation input
// may take the user's own value on the canonical side: only when its
// shape proves the derivation cannot leave the vendor's domain. A Vertex
// location that is a single hostname label (validVertexLocation) composes
// into *.googleapis.com and nothing else. No other rule input qualifies -
// GOOGLE_VERTEX_HOST and OLLAMA_HOST are the authority itself, and only a
// curated default or the derivation may supply those.
func hostRuleInputAdmissible(rule, name, value string) bool {
	return rule == HostRuleVertexLocation && name == "GOOGLE_VERTEX_LOCATION" && validVertexLocation(value)
}

// authorityVars names the {VAR} placeholders in tpl's authority region -
// at or before the end of scheme://host[:port], where an expanded value
// could supply or alter the scheme, host, or port. A template that does
// not begin with a literal scheme starts with a placeholder that expands
// to one ({BASE_URL}, {GOOGLE_VERTEX_HOST}, {OLLAMA_HOST}), so its
// authority begins at position 0. A placeholder at or past the first
// path, query, or fragment delimiter cannot escape into the authority -
// the template already terminated it - and is not listed.
func authorityVars(tpl string) map[string]bool {
	out := map[string]bool{}
	start := 0
	if i := strings.Index(tpl, "://"); i >= 0 {
		start = i + 3
	}
	end := len(tpl)
	for _, d := range "/?#" {
		if i := strings.IndexRune(tpl[start:], d); i >= 0 && start+i < end {
			end = start + i
		}
	}
	for _, m := range placeholderRe.FindAllStringSubmatchIndex(tpl, -1) {
		if m[0] < end {
			out[tpl[m[2]:m[3]]] = true
		}
	}
	return out
}

// sameEndpointURL reports whether two resolved base URLs name the same
// endpoint. Trailing slashes are trimmed first, mirroring the HTTP
// builder's own strings.TrimRight(BaseURL, "/") (protocolhttp.URL) rather
// than inventing a broader canonicalization.
//
// Any "?" or "#" anywhere in either RAW string rejects outright, before
// any equality: the builder concatenates the endpoint path onto the raw
// base, so either delimiter sends the endpoint into the query or fragment
// instead of the path - and the parsed forms cannot be trusted to see
// that (url.URL has no ForceFragment: "https://h" and "https://h#" parse
// identically while building different requests). No curated base
// resolves to a URL containing either delimiter
// (TestCuratedBaseURLsCarryNoQueryOrFragment pins that, embedded catalog
// and fixture both), so the reject can never misjudge vendor data.
//
// Past that, equal strings are the same endpoint - an unresolved template
// equals only the identically unresolved template - and anything else
// must parse on both sides and match on scheme, userinfo, host, and the
// escaped path, which preserves percent-encoding rather than comparing
// decoded forms.
func sameEndpointURL(a, b string) bool {
	a, b = strings.TrimRight(a, "/"), strings.TrimRight(b, "/")
	if strings.ContainsAny(a, "?#") || strings.ContainsAny(b, "?#") {
		return false
	}
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return ua.Scheme == ub.Scheme && ua.Opaque == ub.Opaque &&
		ua.User.String() == ub.User.String() && ua.Host == ub.Host &&
		ua.EscapedPath() == ub.EscapedPath()
}

// envCandidates lists, in the order credential resolution tries them, every
// environment variable name that could supply rec's key: its effective
// api_key_env, then (only for a name that is not itself a registry id, spec
// §10) the name derived from the instance name. It never reads the
// environment; it only says which variables would matter if they were set,
// so both credential (which stops at the first hit) and shadowedEnvVar
// (which wants to know about one even when something else already won) can
// share the one list.
func (r *Registry) envCandidates(rec *record) []string {
	var out []string
	out = append(out, r.effectiveAPIKeyEnv(rec)...)
	if _, isRegistryID := r.curated[rec.name]; !isRegistryID {
		out = append(out, InstanceKeyEnvVar(rec.name))
	}
	return out
}

// consumedEnvVars names the environment variable(s) a winning api_key or
// credential_headers expression itself expanded (a "$VAR" reference), so
// shadowedEnvVar can tell "this is what resolved the credential" apart from
// "this lost." Empty for a literal value (no "$") and for every other
// source, which consumes no expression.
func consumedEnvVars(rec *record, t Transport, source string) []string {
	switch source {
	case "api_key":
		refs, _, _ := ScanConfigValue(rec.head.APIKey)
		return refs
	case "credential_headers":
		refs, _, _ := ScanConfigValue(rec.head.CredentialHeaders[authHeaderKey(rec.head.CredentialHeaders, authHeaderName(t))])
		return refs
	default:
		return nil
	}
}

// shadowedEnvVar names an environment variable that is set but loses to
// cred, the credential that actually resolved (spec §10: api_key >
// credential_headers > store > env). Only those three sources can shadow
// anything, and only outside the gcp-adc scheme: oauth-openai-codex and
// gcp-adc are terminal branches in credential that never consult
// api_key_env at all - gcp-adc's own store lookup is keyed by instance
// name, not by any api_key_env/InstanceKeyEnvVar candidate - so naming a
// candidate against either of them, for any of their sources ("oauth",
// "adc", "store", or "none"), would blame a variable that was never
// actually in contention.
// Empty when nothing shadows it: no remaining candidate is set, or an env
// source is itself what won.
func (r *Registry) shadowedEnvVar(rec *record, t Transport, cred Credential) string {
	if t.Auth == AuthGCPADC {
		return ""
	}
	switch cred.Source {
	case "api_key", "credential_headers", "store":
	default:
		return ""
	}
	consumed := consumedEnvVars(rec, t, cred.Source)
	for _, name := range r.envCandidates(rec) {
		if slices.Contains(consumed, name) {
			continue
		}
		if v, ok := r.env(name); ok && v != "" {
			return name
		}
	}
	return ""
}

// credential resolves an instance's credential in spec §10's order under
// the transport a hub-side view reads — the listing passes the default
// row's, the spawn gate the named model's — and returns the "no
// credential" warnings (none for the none/optional-bearer schemes). It is
// the hub's judgment, not the agent's: it performs no I/O beyond a
// file-existence check and never executes a $(command) expression —
// command-bearing material counts as present, and its outcome belongs to
// the child's first request (spec §10.1: commands expand at resolve time,
// per request, on the agent path). The listing runs this for every
// instance on every pane refresh, and the hub fingerprints at load, before
// any session exists; an executed command there would prompt the user's
// password manager with no session launched and spend one-time mints the
// spec says the hub must not spend. The auth mode is judged before any
// value is touched, at presence depth: an authored header supplying the
// transport's auth slot outranks a derived api_key (spec §10), so the
// wrapper below passes the header's presence judgment even when the
// record also authors an api_key — the winner is named before the loser
// could expand. The oauth and adc schemes return before the header
// branch; a header's command counts as present without running, and the
// resolution path passes the one expansion it already made through
// credentialWithAuth (resolveCredentials), so there the header runs once
// per resolution.
func (r *Registry) credential(rec *record, t Transport) (Credential, []string) {
	if t.Auth == AuthOAuthOpenAICodex || t.Auth == AuthGCPADC || t.Auth == AuthOAuthGitHubCopilot {
		return r.credentialWithAuth(rec, authExpansion{}, t, false, true)
	}
	return r.credentialWithAuth(rec, r.authorizationMode(rec, t, true), t, false, true)
}

// AuthFingerprint is the hub's mint-free digest of the credential
// material its views of one instance carry: the connection transport and
// slots the listing and its cached roster read, hashed so a rotation of
// stable material (a literal, an environment value, a stored key) changes
// the digest while command-bearing material contributes its authored text —
// the minted value rotates with the cache TTL, and an identity that
// followed it would prune the cached live rows on every rollover and
// force a re-fetch. It expands environment references only and never
// executes a command; only the hex digest leaves this method, never the
// material. The digest reads the provider-level slots, plus the default
// row's own headers when that row is what the listing fetch resolves
// through — it sends them with the request, so they shape what the cached
// live rows came through. A Copilot roster resolves through the configured
// transport instead, so only its provider-level headers hash. Other rows'
// headers stay display material: they never build a request.
func (r *Registry) AuthFingerprint(instance string) (string, bool) {
	name := strings.ToLower(strings.TrimSpace(instance))
	rec, ok := r.recordFor(name)
	if !ok {
		return "", false
	}
	h := rec.head
	t := r.connectionTransport(rec)
	sum := sha256.New()
	_, _ = fmt.Fprintf(sum, "%s\x01%s\x01", t.Auth, t.AuthHeader)
	hashSlot := func(raw string) {
		pieces, err := valueexpr.Pieces(raw)
		if err != nil {
			// A malformed value owns no rotation signal the scanner can
			// read; the expansion paths report it. The authored text
			// still hashes, so edits stay visible.
			_, _ = fmt.Fprintf(sum, "raw\x01%s\x01", raw)
			return
		}
		var b strings.Builder
		b.WriteString("cmd\x01")
		for _, p := range pieces {
			switch p.Kind {
			case valueexpr.PieceLit:
				b.WriteString(p.Lit)
			case valueexpr.PieceRef:
				// The expanded value hashes: literals and environment
				// references are mint-free, and a rotation of this half
				// changes the effective credential. A set-but-empty value
				// is the `:-` case — the default is the effective
				// credential, mirroring Expand, so hash that: the empty
				// string never reaches the wire.
				if v, ok := r.env(p.Ref.Name); ok && v != "" {
					b.WriteString(v)
					continue
				}
				if p.Ref.HasDefault {
					b.WriteString(p.Ref.Default)
				}
			case valueexpr.PieceCommand:
				// The mint rotates with the cache TTL and must not churn
				// the identity; the authored text is the material's
				// stable identity.
				b.WriteString("\x02cmd\x02" + p.Command + "\x03")
			}
		}
		_, _ = fmt.Fprintf(sum, "%s\x01", b.String())
	}
	switch t.Auth {
	case AuthOAuthOpenAICodex:
		// Terminal scheme with no inline material here: the record's
		// account claims are the hub's separate fingerprint, and the
		// source label already distinguishes "no record" from "record".
	case AuthOAuthGitHubCopilot:
		// The record's account and login health select whose live roster
		// this instance fetched; a rotated token keeps the same roster.
		_, _ = fmt.Fprintf(sum, "copilot\x01%s\x01", copilotRecordSignature(r.stateRoot, rec.name, time.Now()))
	case AuthGCPADC:
		// A stored credential JSON outranks the ADC file (spec §4.2) and
		// is the material that can rotate; the ADC file itself is the
		// hub's separate fingerprint.
		if r.creds != nil {
			if v, ok := r.creds.Lookup(rec.name); ok && v != "" && CheckCredentialJSON([]byte(v)) == nil {
				_, _ = fmt.Fprintf(sum, "store\x01%s\x01", v)
			}
		}
	case AuthNone:
		// The none scheme derives no credential from any slot, so no
		// winner material exists. The credential-header loop below
		// still covers the headers the launch transmits whatever the
		// scheme.
	default:
		// The winner is judged with the same precedence
		// credentialWithAuth applies (spec §10): an authored header
		// supplying the transport's auth slot owns it — the api_key it
		// overrides never reaches a request — and a slot that expands to
		// nothing is terminal without a value. Only effective,
		// transmitted material hashes; inert material must not rotate
		// the identity and prune the cached live rows. An authored but
		// inert slot still marks its presence: adding or removing it
		// changes which layer is terminal, so it rotates the digest —
		// its value edits do not.
		auth := r.authorizationMode(rec, t, true)
		switch {
		case auth.present:
			_, _ = fmt.Fprintf(sum, "%s\x01", auth.key)
			raw := h.CredentialHeaders[auth.key]
			if !auth.commandBorne {
				if v, missing := expandEnv(raw, r.env); len(missing) == 0 && (v == "" || auth.noMaterial) {
					_, _ = fmt.Fprintf(sum, "inert\x01")
					break
				}
			}
			hashSlot(raw)
		case h.APIKey != "":
			if !hasCommandMaterial(h.APIKey) {
				if v, missing := expandEnv(h.APIKey, r.env); len(missing) == 0 && (v == "" || r.schemeWordDefault(h.APIKey)) {
					_, _ = fmt.Fprintf(sum, "api-key-inert\x01")
					break
				}
			}
			hashSlot(h.APIKey)
		default:
			// The store is terminal only on a hit, mirroring the
			// resolution order: the hub always wires one, so a miss that
			// stayed terminal would hide every env-sourced credential
			// from the fingerprint and let their rotations slide.
			hashed := false
			if r.creds != nil {
				if v, ok := r.creds.Lookup(rec.name); ok && v != "" {
					_, _ = fmt.Fprintf(sum, "store\x01%s\x01", v)
					hashed = true
				}
			}
			if !hashed {
				for _, envName := range r.envCandidates(rec) {
					if v, ok := r.env(envName); ok && v != "" {
						_, _ = fmt.Fprintf(sum, "env\x01%s\x01%s\x01", envName, v)
						break
					}
				}
			}
		}
	}
	// The transmitted credential headers hash under the same drop rules
	// expandCredentialHeaders applies (the credentialHeaderNames
	// judgment): a raw-empty entry is the authored removal, and an entry
	// whose expansion is empty, missing, or nothing but a scheme word
	// never reaches the wire, so none of them rotate the identity.
	for _, k := range slices.Sorted(maps.Keys(h.CredentialHeaders)) {
		v := h.CredentialHeaders[k]
		if v == "" {
			continue
		}
		if !hasCommandMaterial(v) {
			if e, missing := expandEnv(v, r.env); len(missing) != 0 || e == "" || r.schemeWordDefault(v) {
				continue
			}
		}
		_, _ = fmt.Fprintf(sum, "%s\x01", k)
		hashSlot(v)
	}
	// Both paths hash the headers sent on the wire with the same framing.
	// buildHeaders drops removals and empty expansions, so hiding the
	// default model preserves the listing when the request is unchanged.
	var headers map[string]string
	if res, ok := r.resolveDefaultRow(rec, resolveFacts); ok && !listsThroughConfiguredTransport(rec) {
		// The listing fetch resolves through the default row and sends
		// the merged headers with the request — provider, exact row,
		// and every matching glob row, which merge at resolve time and
		// never appear on the folded head's own row. The fingerprint
		// hashes what the request actually carries, resolved at facts
		// depth so no credential stage ever runs.
		headers = res.Headers
	} else {
		// No default row names the launch — or it cannot resolve, or the
		// config disabled it: the listing falls back to the provider's
		// own transport, whose request carries the provider-level
		// headers alone. A Copilot roster takes this branch too: its
		// configured listing transport never resolves through the
		// default generation row.
		headers = r.buildHeaders(h.Headers)
	}
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		// The resolved value hashes verbatim: it is wire material, not
		// authored text, and re-parsing a value that itself contains '$'
		// would shred it — an embedded unset ref contributes nothing, so
		// two different wire values would hash alike and a header
		// rotation would keep publishing stale rows under the old
		// identity.
		_, _ = fmt.Fprintf(sum, "row\x01%s\x01%s\x01", k, headers[k])
	}
	return hex.EncodeToString(sum.Sum(nil)), true
}

// ResolveGateCredential is the spawn gate's judgment of one launch: the
// transport the launch resolves — the named model's, the default model's
// for a bare instance name — with the same structural credential
// judgment the listing makes. Command expressions are presence, never
// execution: the hub's preflight must not mint a token the child alone
// uses (the evaluation contract: commands expand at resolve time, per
// request, on the agent path), so a command-bearing credential slot
// counts as present and its outcome belongs to the child's first request.
// A provider-qualified model is accepted and stripped of this instance's
// own prefix. A named model the child would refuse — one the config
// disabled, or one that does not resolve — is the gate's own refusal,
// before the spawn. The credential value is never materialized.
//
// A Codex id the bundled roster rejects is not this gate's refusal: the child
// applies the instance's live roster before resolving the model, so the
// judgment replays the model's matching rows and globs at transport depth with
// the candidate allowed (a matching glob's auth override is honored, still
// executing no credential command) and leaves the model verdict to the child.
func (r *Registry) ResolveGateCredential(instance, model string) (Resolved, error) {
	res, err := r.resolveGateCredential(instance, model, false)
	if err != nil && model != "" && errors.Is(err, ErrCodexModelNotListed) {
		return r.resolveGateCredential(instance, model, true)
	}
	return res, err
}

func (r *Registry) resolveGateCredential(instance, model string, allowCodexCandidate bool) (Resolved, error) {
	name := strings.ToLower(strings.TrimSpace(instance))
	rec, err := r.requireRecord(name)
	if err != nil {
		return Resolved{}, err
	}
	if ref := ParseRef(strings.TrimSpace(model)); strings.EqualFold(ref.Instance, name) {
		model = ref.Model
	}
	t := r.listingTransport(rec)
	if model != "" {
		// The named model's transport decides the judgment, and the
		// launch it describes is the one the child makes: a model that
		// does not resolve, or one the config disabled, is a launch the
		// child refuses (resolveOn), so the gate refuses it here,
		// before the spawn. Falling back to the listing transport
		// would pass a launch that always fails after spawning — and,
		// judged at this shallower depth, the disabled verdict is the
		// gate's own to read off the resolved row.
		res, err := r.resolveLayersModeLive(rec, Ref{Model: model}, nil, resolveTransport, true, allowCodexCandidate)
		if err != nil {
			return Resolved{}, err
		}
		if BoolValue(res.Model.Disabled) {
			return Resolved{}, fmt.Errorf("%s/%s: %w", rec.name, model, ErrModelDisabled)
		}
		t = res.Transport
	}
	cred, warnings := r.credential(rec, t)
	return Resolved{Instance: rec.name, Transport: t, Credential: cred, Warnings: warnings}, nil
}

// authHeaderName is the header the auth scheme of the transport a launch
// resolves writes the credential to: the author's auth_header for header
// auth, Authorization for every other scheme — the same choice the
// transport layer makes for the wire, so the credential-carrying entry is
// the entry the scheme sends.
func authHeaderName(t Transport) string {
	if t.Auth == AuthHeader && t.AuthHeader != "" {
		return t.AuthHeader
	}
	return "Authorization"
}

// resolveDefaultRow resolves the default model's row at depth and
// reports whether the launch can use it: the child's Resolve refuses a
// row the config disabled (resolveOn, ErrModelDisabled), so a disabled
// default is not the launch any hub view describes — the caller falls
// back to the provider's own shape, exactly like a default that cannot
// resolve.
func (r *Registry) resolveDefaultRow(rec *record, depth resolveDepth) (Resolved, bool) {
	if rec.head.DefaultModel == "" || isGlob(rec.head.DefaultModel) {
		return Resolved{}, false
	}
	res, err := r.resolveLayersMode(rec, Ref{Model: rec.head.DefaultModel}, nil, depth)
	if err != nil || BoolValue(res.Model.Disabled) {
		return Resolved{}, false
	}
	return res, true
}

// listingTransport is the transport a bare launch of the instance would
// use: the default model resolved exactly as the child resolves it — every
// layer's glob rows, the top-level model globs, and same-provider alias
// targets applied in the replay's order — or the provider's own when there
// is no default model, the default names a glob, or it does not resolve (a
// default that will not resolve is the child's refusal to give, not the
// listing's to describe). Rows are per model and the listing is per
// instance, so this is the launch shape the spawn gate's refusal judges.
func (r *Registry) listingTransport(rec *record) Transport {
	if res, ok := r.resolveDefaultRow(rec, resolveTransport); ok {
		return res.Transport
	}
	return rec.head.Transport
}

// listsThroughConfiguredTransport reports whether the instance's model listing
// must resolve the provider's configured shape rather than its default row's
// generation transport. The Copilot account roster assigns each id its own
// generation protocol (Claude rows speak Messages), so a Claude default would
// otherwise send the /models fetch down /v1/messages and parse the answer with
// the Anthropic listing parser, losing every advertised route and the
// picker/policy filter. The configured transport is the one destination the
// account's listing and every credential probe actually serve.
func listsThroughConfiguredTransport(rec *record) bool {
	return rec.head.Transport.Auth == AuthOAuthGitHubCopilot
}

// connectionTransport is the transport an instance's connection identity
// reads: the account's configured Copilot transport for a Copilot instance,
// whose default row may route generation through a separate gateway with its
// own auth scheme, and the bare launch's row-merged transport otherwise. The
// roster fetch, the connection fields it publishes, and the credential
// fingerprint the cached roster is keyed by all read this one transport.
func (r *Registry) connectionTransport(rec *record) Transport {
	if listsThroughConfiguredTransport(rec) {
		return rec.head.Transport
	}
	return r.listingTransport(rec)
}

// connectionTransportEphemeral matches connectionTransport without
// materializing lazy model catalogs on unvalidated curated records.
func (r *Registry) connectionTransportEphemeral(rec *record) Transport {
	if listsThroughConfiguredTransport(rec) {
		return rec.head.Transport
	}
	if rec.lazy != nil && !rec.lazy.validated.Load() && rec.head.DefaultModel != "" && !isGlob(rec.head.DefaultModel) {
		if res, ok := r.resolveDefaultRowEphemeral(rec, resolveTransport); ok {
			return res.Transport
		}
		return rec.head.Transport
	}
	return r.listingTransport(rec)
}

// connectionProtocol is the protocol an instance's connection identity reads:
// the account's configured head protocol for a Copilot instance (matching
// connectionTransport and ResolveInstancePresence, which compute its endpoint
// fingerprint and revision over the configured head), and the bare launch's
// default-row protocol otherwise.
func (r *Registry) connectionProtocol(rec *record) string {
	if listsThroughConfiguredTransport(rec) {
		return rec.head.Protocol
	}
	if res, ok := r.resolveDefaultRow(rec, resolveTransport); ok {
		return res.Protocol
	}
	return rec.head.Protocol
}

// authHeaderKey resolves which credential-header key carries the named
// auth header's value: header names are case-insensitive on the wire, so
// an author may write any case. The exact-case key wins — a present-but-
// empty one is spec §10's removal and resolves as absence — and among case
// variants the lexicographically first, so the choice is deterministic and
// authorization, expandCredentialHeaders, and consumedEnvVars all read the
// same entry.
func authHeaderKey(headers map[string]string, name string) string {
	if v, ok := headers[name]; ok {
		if v == "" {
			return ""
		}
		return name
	}
	first := ""
	for k, v := range headers {
		if v == "" || !strings.EqualFold(k, name) {
			continue
		}
		if first == "" || k < first {
			first = k
		}
	}
	return first
}

// authExpansion is the one expansion of the record's Authorization
// credential header: the header key it read (authHeaderKey), the expanded
// value, the pieces that never resolved, and whether the value's only
// possible material is a bare auth scheme word.
type authExpansion struct {
	key        string
	expanded   string
	present    bool
	unresolved []valueexpr.Unresolved
	noMaterial bool
	// commandBorne marks a presence judgment on command material: the raw
	// value carries a command expression and was never expanded.
	commandBorne bool
}

// authorizationMode expands the record's auth credential header once,
// shared by the hub's credential() and the resolution path so its command
// expressions run once per resolution, and reports which header key it
// expanded so the header map and the credential always read the same
// entry. The transport a launch resolves names the header: the resolve
// paths pass their row-merged transport, the hub-side views the default
// row's or the named model's. presence is the hub-side switch: it counts
// a command-bearing credential header as present without expanding it —
// the hub's views execute no command expression, so the value and its
// failures belong to the launch the child makes.
func (r *Registry) authorizationMode(rec *record, t Transport, presence bool) authExpansion {
	key := authHeaderKey(rec.head.CredentialHeaders, authHeaderName(t))
	if key == "" {
		return authExpansion{}
	}
	raw := rec.head.CredentialHeaders[key]
	if presence && hasCommandMaterial(raw) {
		return authExpansion{key: key, present: true, commandBorne: true}
	}
	expanded, unresolved := expandEnv(raw, r.env)
	return authExpansion{key: key, expanded: expanded, present: true, unresolved: unresolved, noMaterial: r.schemeWordDefault(raw)}
}

// hasCommandMaterial reports whether raw's expression pieces include a
// command — presence without execution. A scan error is not command
// material: the expansion paths own malformed values and their warnings.
func hasCommandMaterial(raw string) bool {
	pieces, err := valueexpr.Pieces(raw)
	if err != nil {
		return false
	}
	for _, p := range pieces {
		if p.Kind == valueexpr.PieceCommand {
			return true
		}
	}
	return false
}

// schemeWordDefault reports whether a raw credential field's — the
// Authorization credential header's, or api_key's — only possible material
// is auth scheme words, and only when a reference's default supplied it.
// Minted and environment-supplied bytes are data — a command's all-letters
// output is a token, not a scheme word — and a pure literal is the author's
// own key material, trusted exactly like any hand-typed secret; the judged
// cases are authored defaults that assemble to nothing but scheme words —
// "${KEY:-Bearer}", or "Bearer ${KEY:-Basic}" with KEY missing — where
// authored default text stands in for a credential and carries none.
func (r *Registry) schemeWordDefault(raw string) bool {
	pieces, err := valueexpr.Pieces(raw)
	if err != nil {
		return false
	}
	var material strings.Builder
	filledByDefault := false
	for _, p := range pieces {
		switch p.Kind {
		case valueexpr.PieceLit:
			material.WriteString(p.Lit)
		case valueexpr.PieceRef:
			if v, ok := r.env(p.Ref.Name); ok && v != "" {
				return false
			}
			if p.Ref.HasDefault {
				filledByDefault = true
				material.WriteString(p.Ref.Default)
			}
		case valueexpr.PieceCommand:
			return false
		}
	}
	assembled := strings.TrimSpace(material.String())
	if !filledByDefault || assembled == "" {
		return false
	}
	for token := range strings.FieldsSeq(assembled) {
		if !isAuthSchemeWord(token) {
			return false
		}
	}
	return true
}

// credentialWithAuth is credential with the auth header's expansion
// supplied, so the resolution path that also builds the credential header
// map never runs the header's command expressions twice. The transport a
// launch resolves governs the scheme branches — oauth and adc are terminal,
// none and optional-bearer need no auth-slot credential, though the none
// branch still names effective credential headers — under the same
// transport that names the header. suppressAuthReason drops the
// no-credential reason from a failing auth header: the resolution path
// passes it because its header loop reports the same failure naming the
// header — one condition, one warning — while the listing path builds no
// header map and passes false to keep the reason.
func (r *Registry) credentialWithAuth(rec *record, auth authExpansion, t Transport, suppressAuthReason bool, presence bool) (Credential, []string) {
	h := rec.head
	optional := t.Auth == AuthNone || t.Auth == AuthOptionalBearer
	none := func(reason string) (Credential, []string) {
		if optional {
			return Credential{Source: "none"}, nil
		}
		return Credential{Source: "none", MissingReason: reason}, []string{reason}
	}
	switch t.Auth {
	case AuthOAuthOpenAICodex:
		if r.stateRoot != "" && fileExists(oauthRecordPath(r.stateRoot, rec.name)) {
			return Credential{Source: "oauth"}, nil
		}
		return none(fmt.Sprintf("no credential (run `evener openai login --instance %s`)", rec.name))
	case AuthOAuthGitHubCopilot:
		switch r.copilotAuthState(rec.name) {
		case copilotRecordReady:
			return Credential{Source: "oauth"}, nil
		case copilotRecordUnusable:
			return none(fmt.Sprintf("no credential (the GitHub Copilot sign-in record for %q cannot be used; run `evener github-copilot login --instance %s`)", rec.name, rec.name))
		default:
			return none(fmt.Sprintf("no credential (run `evener github-copilot login --instance %s`)", rec.name))
		}
	case AuthGCPADC:
		// A credential JSON stored under the instance name (a service-account
		// key or an authorized_user file the hub accepted) outranks the ADC
		// file, so a hub host needs neither gcloud nor variables (spec §4.2).
		// A store entry that is not a JSON object — a stale API key left
		// over from before this instance used gcp-adc, say — is not a
		// credential this scheme can use; it must not shadow a working ADC
		// file, so it falls through with a warning instead of being
		// returned (roborev F2).
		var warn []string
		if r.creds != nil {
			if v, ok := r.creds.Lookup(rec.name); ok && v != "" {
				err := CheckCredentialJSON([]byte(v))
				if err == nil {
					return Credential{Value: v, Source: "store"}, nil
				}
				warn = append(warn, fmt.Sprintf("credentials-store entry for %q is not a credential JSON evener can use (%v); it is ignored for gcp-adc: clear it (evener/auth/apiKey/clear) or replace it with a service-account or authorized_user JSON", rec.name, err))
			}
		}
		if adcAvailable(r.env) {
			return Credential{Source: "adc"}, warn
		}
		cred, reasons := none("no credential (no application-default credentials; run `gcloud auth application-default login` or set GOOGLE_APPLICATION_CREDENTIALS, or store a credential JSON for the instance)")
		return cred, append(warn, reasons...)
	}
	if t.Auth == AuthNone {
		// The none scheme never fills the auth slot, so no slot needs
		// materializing: expanding api_key here would run a command the
		// wire never carries. Credential headers still go out — the
		// resolution path builds the header map under every scheme — so
		// the source names the layer the request really sends, judged
		// by the same presence rules the wire map applies, without
		// running any command to say so.
		if len(r.credentialHeaderNames(rec, t)) > 0 {
			return Credential{Source: "credential_headers"}, nil
		}
		return Credential{Source: "none"}, nil
	}
	if auth.present {
		// The header wins before anything below expands: an authored
		// credential header supplying the transport's auth slot owns the
		// wire slot a derived key would fill (spec §10), so an api_key
		// the same record authors is never the credential and is never
		// evaluated — expanding it would run a one-shot command whose
		// result no request ever carries.
		if auth.commandBorne {
			return Credential{Source: "credential_headers"}, nil
		}
		noneAuth := none
		if suppressAuthReason {
			noneAuth = func(reason string) (Credential, []string) {
				cred, _ := none(reason)
				return cred, nil
			}
		}
		if len(auth.unresolved) > 0 {
			cred, warns := noneAuth(fmt.Sprintf("no credential (%s)", missingReason(auth.unresolved)))
			cred.AuthoredLayer = "credential_headers"
			return cred, warns
		}
		if auth.expanded == "" {
			cred, warns := noneAuth(fmt.Sprintf("no credential (the %s credential header expands to an empty value)", auth.key))
			cred.AuthoredLayer = "credential_headers"
			return cred, warns
		}
		if auth.noMaterial {
			cred, warns := noneAuth(fmt.Sprintf("no credential (the %s credential header expands to nothing but an auth scheme word)", auth.key))
			cred.AuthoredLayer = "credential_headers"
			return cred, warns
		}
		return Credential{Value: auth.expanded, Source: "credential_headers"}, nil
	}
	if h.APIKey != "" {
		if presence && hasCommandMaterial(h.APIKey) {
			// The gate's judgment: a well-formed command is credential
			// material. Whether it succeeds is the child's first request
			// to answer, not the preflight's.
			return Credential{Source: "api_key"}, nil
		}
		v, missing := expandEnv(h.APIKey, r.env)
		if len(missing) > 0 {
			// The authored layer is present and terminal, and its variable is
			// unset: say so, because "none" alone reads as "nothing is
			// configured here" to every caller that decides whether a stored key
			// would ever be sent.
			cred, warns := none(fmt.Sprintf("no credential (%s)", missingReason(missing)))
			cred.AuthoredLayer = "api_key"
			return cred, warns
		}
		if v == "" {
			// An empty ${VAR:-} default resolved to nothing: an empty
			// credential never resolves as a present one. The layer is
			// still authored and terminal — it returns here without
			// consulting the store or the environment, so a stored key
			// is one nothing sends, and the authored marker says so.
			cred, warns := none("no credential (api_key expands to an empty value)")
			cred.AuthoredLayer = "api_key"
			return cred, warns
		}
		if r.schemeWordDefault(h.APIKey) {
			// A default that fills in a bare scheme word is authored
			// placeholder text, not key material — the same rule the
			// Authorization header applies — so it resolves as no
			// credential with a warning, never as a present one whose
			// value would reach the wire as the word alone. Authored
			// and terminal exactly like the empty expansion above.
			cred, warns := none("no credential (api_key expands to nothing but an auth scheme word)")
			cred.AuthoredLayer = "api_key"
			return cred, warns
		}
		return Credential{Value: v, Source: "api_key"}, nil
	}
	if r.creds != nil {
		if v, ok := r.creds.Lookup(rec.name); ok && v != "" {
			return Credential{Value: v, Source: "store"}, nil
		}
	}
	for _, name := range r.envCandidates(rec) {
		if v, ok := r.env(name); ok && v != "" {
			return Credential{Value: v, Source: "env:" + name}, nil
		}
	}
	return none("no credential")
}

// computeInstances derives the instance set (spec §5.1): every explicit
// entry, plus every curated implicit provider that is not shadowed, not
// hidden, and whose credential resolves without the network. The
// credential judgment counts command expressions as present and never
// executes one, so no row runs one here; explicit rows are listed
// whatever their credential resolves to.
func (r *Registry) computeInstances() {
	rank := map[string]int{}
	for i, id := range r.defaultOrder {
		rank[id] = i
	}
	custom := len(r.defaultOrder)
	r.instances = map[string]*instance{}
	for name, rec := range r.explicit {
		pos, ok := rank[name]
		if !ok {
			pos = custom
		}
		t := r.connectionTransport(rec)
		autoSelectable := r.authReadyToLaunch(name, t)
		if rec.implicitShadow && t.Auth != AuthOAuthGitHubCopilot && !r.implicitCredentialReady(rec, t) {
			autoSelectable = false
		}
		r.instances[name] = &instance{name: name, rec: rec, implicit: rec.implicitShadow, rank: pos, autoSelectable: autoSelectable}
	}
	topGlobsAuth := r.topGlobsOverrideAuth()
	for id, rec := range r.curated {
		if rec.head.Implicit == nil || !*rec.head.Implicit || rec.head.Hidden {
			continue
		}
		if _, shadowed := r.explicit[id]; shadowed {
			continue
		}
		if _, broken := r.broken[id]; broken {
			continue
		}
		// Skip providers whose head transport has no credential without
		// materializing their lazy model catalogs, unless a top-level glob
		// can override transport auth or preset for the default row.
		// GitHub Copilot keeps its configured-default sign-in listing rule
		// below rather than using the generic credential check.
		if rec.lazy != nil && !topGlobsAuth && rec.head.Transport.Auth != AuthOAuthGitHubCopilot && !r.implicitCredentialReady(rec, rec.head.Transport) {
			continue
		}
		t := r.connectionTransportEphemeral(rec)
		autoSelectable := true
		if t.Auth == AuthOAuthGitHubCopilot {
			// No record means the user never signed in. The row is listed
			// only when `default` names it, so the explicit default reports
			// the sign-in state instead of falling through to another
			// provider; automatic selection skips it either way. A record
			// that cannot launch stays listed for Settings to show and
			// diagnose. The one record read answers both questions.
			state := r.copilotAuthState(id)
			if state == copilotRecordMissing && r.userDefault != id {
				continue
			}
			autoSelectable = state == copilotRecordReady
		} else if !r.implicitCredentialReady(rec, t) {
			continue
		}
		pos, ok := rank[id]
		if !ok {
			pos = custom // pseudo-providers: after every default_order entry
		}
		r.instances[id] = &instance{name: id, rec: rec, implicit: true, rank: pos, autoSelectable: autoSelectable}
	}
}

func (r *Registry) topGlobsOverrideAuth() bool {
	for _, rows := range r.topGlobs {
		for _, m := range rows {
			if m.Transport != nil && (m.Transport.Auth != "" || m.Transport.Preset != "") {
				return true
			}
		}
	}
	return false
}

// rankedInstances orders instances by spec §5.1: default_order position
// (a shadowing explicit entry keeps its id's rank), then every other
// instance by name.
func (r *Registry) rankedInstances() []*instance {
	out := make([]*instance, 0, len(r.instances))
	for _, inst := range r.instances {
		out = append(out, inst)
	}
	slices.SortFunc(out, func(a, b *instance) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), strings.Compare(a.name, b.name))
	})
	return out
}

// recordFor finds what a reference's instance half names: an explicit
// instance, an implicit instance, or any curated implicit provider id
// (resolvable without a credential, spec §5.2).
func (r *Registry) recordFor(name string) (*record, bool) {
	if _, broken := r.broken[name]; broken {
		return nil, false
	}
	if inst, ok := r.instances[name]; ok {
		return inst.rec, true
	}
	if rec, ok := r.curated[name]; ok && rec.head.Implicit != nil && *rec.head.Implicit {
		return rec, true
	}
	return nil, false
}

// requireRecord resolves name through recordFor and distinguishes an isolated
// broken user provider (ProviderLoadError) from an unknown instance.
func (r *Registry) requireRecord(name string) (*record, error) {
	if rec, ok := r.recordFor(name); ok {
		return rec, nil
	}
	if err := r.ProviderError(name); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w %q", ErrUnknownInstance, name)
}

// validateDefault enforces spec §5.1 at load: `default` must name an
// explicit instance or a curated implicit id. A default naming an isolated
// broken user provider degrades to a warning so unrelated providers still load.
func (r *Registry) validateDefault() error {
	if r.userDefault == "" {
		return nil
	}
	if _, ok := r.explicit[r.userDefault]; ok {
		return nil
	}
	if _, broken := r.broken[r.userDefault]; broken {
		r.warnings = append(r.warnings, fmt.Sprintf("default = %q: provider failed to load; falling back to automatic default", r.userDefault))
		return nil
	}
	if rec, ok := r.curated[r.userDefault]; ok && rec.head.Implicit != nil && *rec.head.Implicit {
		return nil
	}
	return fmt.Errorf("default = %q names neither an explicit instance nor an implicit provider (add a [providers.%s] entry)", r.userDefault, r.userDefault)
}

// errNoDefaultInstance reports a registry with no instance to default to.
var errNoDefaultInstance = errors.New("no default instance: set `default` in providers.toml or export a provider key")

// DefaultInstance picks the default instance (spec §5.1): `default` when it
// is an instance here; else the first ranked instance with a default model
// whose auth scheme reports a launchable credential. A `default` that is a
// broken user provider or a credential-less or hidden implicit id warns and
// falls through.
func (r *Registry) DefaultInstance() (string, []string, error) {
	var warnings []string
	if r.userDefault != "" {
		if inst, ok := r.instances[r.userDefault]; ok {
			t := r.connectionTransport(inst.rec)
			switch {
			case BoolValue(inst.rec.head.Disabled):
				warnings = append(warnings, fmt.Sprintf("default = %q: instance is disabled; falling through", r.userDefault))
			case inst.rec.implicitShadow && t.Auth != AuthOAuthGitHubCopilot && !r.implicitCredentialReady(inst.rec, t):
				warnings = append(warnings, fmt.Sprintf("default = %q: no credential in this environment; falling through", r.userDefault))
			default:
				return r.userDefault, nil, nil
			}
		} else {
			rec := r.curated[r.userDefault]
			switch {
			case r.broken[r.userDefault] != nil:
				warnings = append(warnings, fmt.Sprintf("default = %q: %v; falling through", r.userDefault, r.broken[r.userDefault]))
			case rec == nil:
				return "", nil, fmt.Errorf("default = %q is not an instance", r.userDefault)
			case rec.head.Hidden:
				warnings = append(warnings, fmt.Sprintf("default = %q: provider is hidden (base URL variable unset); falling through", r.userDefault))
			default:
				warnings = append(warnings, fmt.Sprintf("default = %q: no credential in this environment; falling through", r.userDefault))
			}
		}
	}
	ranked := slices.DeleteFunc(r.rankedInstances(), func(inst *instance) bool {
		return BoolValue(inst.rec.head.Disabled)
	})
	if len(ranked) == 0 {
		return "", warnings, errNoDefaultInstance
	}
	var without []string
	for _, inst := range ranked {
		if inst.rec.head.DefaultModel == "" {
			without = append(without, inst.name)
			continue
		}
		if inst.autoSelectable {
			return inst.name, warnings, nil
		}
	}
	if len(without) == len(ranked) {
		first := ranked[0].name
		return "", warnings, fmt.Errorf("%s has no default model; pass `%s/<model>` or set `default` (instances without one: %s)", first, first, strings.Join(without, ", "))
	}
	return "", warnings, fmt.Errorf("%w: every instance with a default model has no usable credential", errNoDefaultInstance)
}

// Instances lists every instance in default ranking with its credential
// source and warnings (spec §11.2). The auth scheme and credential are the
// connection's: a Copilot instance reports its account's configured
// transport, whose roster fetch never resolves through the default generation
// row, while every other scheme follows the bare launch's row-merged
// transport, so a default row overriding auth moves the listing's scheme with
// it.
func (r *Registry) Instances() []Instance {
	def, _, _ := r.DefaultInstance()
	var out []Instance
	for _, inst := range r.rankedInstances() {
		out = append(out, r.instanceView(inst, def))
	}
	return out
}

// Instance returns one instance's listing view: the same row Instances would
// carry for it, built for this instance alone. Callers that ask for one row
// (the hub's status and listing paths ask per curated id, hundreds of times a
// tick) must not pay for every other row's credential resolution and base URL.
func (r *Registry) Instance(name string) (Instance, bool) {
	inst, ok := r.instances[name]
	if !ok {
		return Instance{}, false
	}
	def, _, _ := r.DefaultInstance()
	return r.instanceView(inst, def), true
}

// instanceView is one instance's listing row. Instances and Instance share it
// so the single-row answer and the listing's row cannot drift.
func (r *Registry) instanceView(inst *instance, def string) Instance {
	t := r.connectionTransport(inst.rec)
	cred, warns := r.credential(inst.rec, t)
	h := inst.rec.head
	base := ""
	if !inst.rec.curated && inst.rec.providerID != inst.name {
		base = inst.rec.providerID
	}
	baseURL := ""
	if !h.Hidden {
		baseURL, _, _ = r.resolveBaseURL(inst.rec, t)
	}
	baseURLIsDefault := false
	if curated := r.curated[inst.rec.providerID]; curated != nil && baseURL != "" {
		defaultURL, _, _ := r.resolveBaseURLVia(
			curated.head.Transport,
			r.defaultVarLookup(curated, curated.head.Transport),
			func(string) (string, bool) { return "", false },
		)
		baseURLIsDefault = sameEndpointURL(baseURL, defaultURL)
	}
	return Instance{
		Name: inst.name, ProviderID: inst.rec.providerID, Base: base, Protocol: r.connectionProtocol(inst.rec), Surface: h.Surface,
		Auth: t.Auth, BaseURL: baseURL, Vars: maps.Clone(inst.rec.userVars), DefaultModel: h.DefaultModel,
		Implicit: inst.implicit, Disabled: BoolValue(h.Disabled), BaseURLIsDefault: baseURLIsDefault, Hidden: h.Hidden, Default: inst.name == def,
		CredentialSource: cred.Source, Warnings: warns,
		ShadowedEnvVar: r.shadowedEnvVar(inst.rec, t, cred),
	}
}

// HasInstance reports whether the listing would carry the named instance,
// without computing one: the spawn gate needs the set alone, and Instance
// resolves the named instance's credential — work the gate must not trigger,
// since the listing's judgment may expand command expressions the gate counts
// as presence.
func (r *Registry) HasInstance(name string) bool {
	_, ok := r.instances[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// InstanceDisabled reads current availability without resolving credentials.
func (r *Registry) InstanceDisabled(name string) (disabled bool, ok bool) {
	if r == nil {
		return false, false
	}
	inst, ok := r.instances[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return false, false
	}
	return BoolValue(inst.rec.head.Disabled), true
}

// StateRoot is the state root the registry was loaded with: OAuth records
// and the catalog cache live under it, and the Codex authenticator must
// read the same directory (spec §9.5). It is empty for a registry loaded
// without any, which has neither.
func (r *Registry) StateRoot() string { return r.stateRoot }

// CopilotSignature is the hub's view of one Copilot record value: the scheme
// and instance that filed it, the stable GitHub account, and login health.
// Token values, obtained-at, and expiry rotate under an unchanged account and
// roster, so they never enter it.
func CopilotSignature(record githubcopilot.AuthRecord, now time.Time) string {
	health := "ready"
	if record.NeedsLogin(now) {
		health = "login-required"
	}
	return fmt.Sprintf("record\x01%s\x01%s\x01%s\x01%s", record.Instance, record.Scheme, record.AccountID, health)
}

// CopilotRawSignature is CopilotSignature for a record's raw bytes as the
// record filed under instance: "corrupt" when the bytes do not parse or fail
// that instance's validation. A caller that has just written the bytes under
// the record lock can adopt exactly the record it wrote, rather than whatever
// another writer lands after the lock is released.
func CopilotRawSignature(instance string, raw []byte, now time.Time) string {
	var record githubcopilot.AuthRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return "corrupt"
	}
	if err := record.Validate(); err != nil || record.Instance != instance {
		return "corrupt"
	}
	return CopilotSignature(record, now)
}

// copilotRecordSignature is the on-disk view of one Copilot record: existence,
// corruption, or the record's mint-free signature.
func copilotRecordSignature(stateRoot, name string, now time.Time) string {
	if stateRoot == "" {
		return "missing"
	}
	raw, err := os.ReadFile(githubcopilot.AuthFilePath(stateRoot, name))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "missing"
	case err != nil:
		return "corrupt"
	}
	return CopilotRawSignature(name, raw, now)
}

// CopilotAuthSignature reports each Copilot record under the state root by
// instance name and mint-free signature. A sweep compares it with the previous
// observation: an external login, logout, account switch, or corruption
// changes an entry, while a token refresh the CLI saved in place does not.
func (r *Registry) CopilotAuthSignature() map[string]string {
	if r.stateRoot == "" {
		return nil
	}
	dir := filepath.Join(r.stateRoot, userdirs.OAuthRecordsDirName, "github-copilot")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	now := time.Now()
	out := map[string]string{}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() {
			continue
		}
		out[name] = copilotRecordSignature(r.stateRoot, name, now)
	}
	return out
}

// StrayOAuthRecords lists OAuth records under the state root whose name is not
// an instance on the scheme that filed it (spec §9.5, §14.1): Codex records
// live in auth/, Copilot records in auth/github-copilot/. Nothing reads such a
// record, so each notice says how to remove it.
func (r *Registry) StrayOAuthRecords() []string {
	if r.stateRoot == "" {
		return nil
	}
	var out []string
	collect := func(dir, scheme, title, transport, logout string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || e.IsDir() {
				continue
			}
			if _, broken := r.broken[name]; broken {
				continue
			}
			if rec, found := r.recordFor(name); found && rec.head.Transport.Auth == scheme {
				continue
			}
			out = append(out, fmt.Sprintf("%s %s: %q is not an instance on the %s transport; remove it with `evener %s logout --instance %s`", title, filepath.Join(dir, e.Name()), name, transport, logout, name))
		}
	}
	collect(filepath.Join(r.stateRoot, userdirs.OAuthRecordsDirName), AuthOAuthOpenAICodex, "stray OAuth record", "Codex", "openai")
	collect(filepath.Join(r.stateRoot, userdirs.OAuthRecordsDirName, "github-copilot"), AuthOAuthGitHubCopilot, "stray Copilot OAuth record", "Copilot", "github-copilot")
	slices.Sort(out)
	return out
}
