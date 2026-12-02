package hostprovision

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
)

// SubsetProvidersTOML renders the providers.toml a host needs for the named
// providers plus, when asked, the default provider and the top-level model
// globs. The source layer is deep-cloned first, so the caller's own maps are
// never shared with the returned bytes. Naming a provider the layer does not
// hold is an error: a subset that silently omits one would apply a file the
// plan never described.
func SubsetProvidersTOML(src *registry.Layer, providers []string, includeDefault, includeGlobs bool) (string, error) {
	if src == nil {
		return "", errors.New("providers.toml is not loaded")
	}
	cloned := registry.CloneLayer(src)
	subset := &registry.Layer{}
	if len(providers) > 0 {
		subset.Providers = make(map[string]registry.Provider, len(providers))
		for _, name := range providers {
			if strings.TrimSpace(name) == "" {
				return "", errors.New("provider subset names an empty provider")
			}
			provider, ok := cloned.Providers[name]
			if !ok {
				return "", fmt.Errorf("provider %q is not in providers.toml", name)
			}
			subset.Providers[name] = provider
		}
	}
	if includeDefault {
		subset.Default = cloned.Default
	}
	if includeGlobs && len(cloned.TopGlobs) > 0 {
		subset.TopGlobs = cloned.TopGlobs
	}
	data, err := registry.MarshalConfig(subset)
	if err != nil {
		return "", fmt.Errorf("render providers.toml subset: %w", err)
	}
	return string(data), nil
}

// Merge action values. They match the wire's ProvisionResultAction vocabulary
// so a caller can map one to the other without a translation table.
const (
	actionAdded     = "added"
	actionUpdated   = "updated"
	actionUnchanged = "unchanged"
	actionSkipped   = "skipped"
	actionFailed    = "failed"
)

// ProviderMergeOutcome records what MergeProvidersLayer did with one authored
// entry. Name is empty for the default and glob rows, where Kind says which
// row the outcome describes.
type ProviderMergeOutcome struct {
	Name   string
	Kind   string
	Action string
	Reason string
}

// ProviderDigest is the SHA-256 hex of the canonical providers.toml bytes for
// one authored provider with credential values and secret URL parts replaced,
// so the wire digest cannot serve as an offline dictionary oracle.
func ProviderDigest(name string, p registry.Provider) (string, error) {
	data, err := marshalSingleProvider(name, scrubProviderForDigest(p))
	if err != nil {
		return "", err
	}
	return SHA256Hex(data), nil
}

// fullProviderDigest is the unscrubbed digest the local merge compares.
func fullProviderDigest(name string, p registry.Provider) (string, error) {
	data, err := marshalSingleProvider(name, p)
	if err != nil {
		return "", err
	}
	return SHA256Hex(data), nil
}

// ProviderDigestRedacted reports whether ProviderDigest scrubbed a credential
// value or secret URL part, so a matching wire digest cannot prove the
// authored entry equals the host's.
func ProviderDigestRedacted(name string, p registry.Provider) (bool, error) {
	scrubbed, err := ProviderDigest(name, p)
	if err != nil {
		return false, err
	}
	full, err := fullProviderDigest(name, p)
	if err != nil {
		return false, err
	}
	return scrubbed != full, nil
}

func marshalSingleProvider(name string, p registry.Provider) ([]byte, error) {
	data, err := registry.MarshalConfig(&registry.Layer{
		Providers: map[string]registry.Provider{name: p},
	})
	if err != nil {
		return nil, fmt.Errorf("digest provider %q: %w", name, err)
	}
	return data, nil
}

// scrubProviderForDigest replaces credential values and secret URL parts with a
// placeholder, cloning through CloneLayer so the caller's own maps are untouched.
func scrubProviderForDigest(p registry.Provider) registry.Provider {
	layer := registry.CloneLayer(&registry.Layer{
		Providers: map[string]registry.Provider{"provider": p},
	})
	out := layer.Providers["provider"]
	if out.APIKey != "" {
		out.APIKey = "[redacted]"
	}
	for key, value := range out.CredentialHeaders {
		if value != "" {
			out.CredentialHeaders[key] = "[redacted]"
		}
	}
	scrubHeaderValues(out.Headers)
	out.Transport = scrubTransportForDigest(out.Transport)
	for name, model := range out.Models {
		scrubHeaderValues(model.Headers)
		if model.Transport != nil {
			transport := scrubTransportForDigest(*model.Transport)
			model.Transport = &transport
		}
		out.Models[name] = model
	}
	return out
}

// scrubHeaderValues redacts credential-bearing header values in place.
func scrubHeaderValues(headers map[string]string) {
	for name, value := range headers {
		if value == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "authorization", "proxy-authorization", "x-api-key", "api-key":
			headers[name] = "[redacted]"
		default:
			if launchconfig.IsCredentialEnvKey(name) {
				headers[name] = "[redacted]"
			}
		}
	}
}

// scrubTransportForDigest redacts secret URL parts and credential-valued vars.
func scrubTransportForDigest(t registry.Transport) registry.Transport {
	t.BaseURL = ScrubURL(t.BaseURL)
	t.Endpoint = ScrubURL(t.Endpoint)
	t.StreamEndpoint = ScrubURL(t.StreamEndpoint)
	t.ModelsEndpoint = ScrubURL(t.ModelsEndpoint)
	t.CountTokensEndpoint = ScrubURL(t.CountTokensEndpoint)
	for key, value := range t.Vars {
		if value != "" && launchconfig.IsCredentialEnvKey(key) {
			t.Vars[key] = "[redacted]"
		}
	}
	return t
}

// ScrubURL strips URL userinfo, query, and fragment, so an embedded credential
// never reaches a wire digest or an inventory. A URL the standard parser rejects
// (a {VAR} template in the host, say) is scrubbed textually instead.
func ScrubURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return scrubURLFallback(raw)
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}

func scrubURLFallback(raw string) string {
	if scheme := strings.Index(raw, "://"); scheme >= 0 {
		rest := raw[scheme+3:]
		if at := strings.Index(rest, "@"); at >= 0 {
			if end := strings.IndexAny(rest, "/?#"); end < 0 || at < end {
				raw = raw[:scheme+3] + rest[at+1:]
			}
		}
	}
	if cut := strings.IndexAny(raw, "?#"); cut >= 0 {
		raw = raw[:cut]
	}
	return raw
}

// TopGlobsDigest is the SHA-256 hex of the canonical providers.toml bytes for
// the top-level [models."<glob>"] rows with credential values and secret URL
// parts replaced, so it cannot serve as an offline dictionary oracle.
func TopGlobsDigest(globs map[string]registry.Model) (string, error) {
	return topGlobsDigest(scrubTopGlobsForDigest(globs))
}

// fullTopGlobsDigest is the unscrubbed digest the local merge compares.
func fullTopGlobsDigest(globs map[string]registry.Model) (string, error) {
	return topGlobsDigest(globs)
}

// TopGlobsDigestRedacted reports whether TopGlobsDigest scrubbed a credential
// value or secret URL part, so a matching wire digest cannot prove the
// authored globs equal the host's.
func TopGlobsDigestRedacted(globs map[string]registry.Model) (bool, error) {
	scrubbed, err := TopGlobsDigest(globs)
	if err != nil {
		return false, err
	}
	full, err := fullTopGlobsDigest(globs)
	if err != nil {
		return false, err
	}
	return scrubbed != full, nil
}

func topGlobsDigest(globs map[string]registry.Model) (string, error) {
	data, err := registry.MarshalConfig(&registry.Layer{TopGlobs: globs})
	if err != nil {
		return "", fmt.Errorf("digest top globs: %w", err)
	}
	return SHA256Hex(data), nil
}

// scrubTopGlobsForDigest replaces credential values and secret URL parts in every
// glob's model row, cloning through CloneLayer so the caller's maps stay untouched.
func scrubTopGlobsForDigest(globs map[string]registry.Model) map[string]registry.Model {
	out := registry.CloneLayer(&registry.Layer{TopGlobs: globs}).TopGlobs
	for id, model := range out {
		scrubHeaderValues(model.Headers)
		if model.Transport != nil {
			transport := scrubTransportForDigest(*model.Transport)
			model.Transport = &transport
		}
		out[id] = model
	}
	return out
}

// HasAuthoredCredential reports whether a provider entry names its own
// credential source. The value itself never leaves the host.
func HasAuthoredCredential(p registry.Provider) bool {
	return strings.TrimSpace(p.APIKey) != "" || len(p.APIKeyEnv) > 0 || len(p.CredentialHeaders) > 0
}

// Changed reports whether the outcome wrote the merged file: added and
// updated rows only.
func (o ProviderMergeOutcome) Changed() bool {
	return o.Action == actionAdded || o.Action == actionUpdated
}

// MergeProvidersLayer overlays incoming authored entries onto dst and reports
// what happened to each one. Remote-only instances always survive. An absent
// provider whose name is already active on the host through an implicit
// resolution (activeImplicit[name] non-empty) is a conflict and stays skipped
// unless overwrite[name] asks to shadow it. The returned layer is validated
// through the registry's own reader so a merge that cannot load back is an
// error rather than a file the host could not read.
func MergeProvidersLayer(
	dst, incoming *registry.Layer,
	overwrite map[string]bool,
	overwriteDefault, overwriteGlobs bool,
	activeImplicit map[string]string,
) (*registry.Layer, []ProviderMergeOutcome, error) {
	merged := registry.CloneLayer(dst)
	if merged == nil {
		merged = &registry.Layer{
			Transports: map[string]registry.Transport{},
			TopGlobs:   map[string]registry.Model{},
			Providers:  map[string]registry.Provider{},
		}
	}

	var outcomes []ProviderMergeOutcome
	names := make([]string, 0, len(incoming.Providers))
	for name := range incoming.Providers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		p := incoming.Providers[name]
		outcome := ProviderMergeOutcome{Name: name, Kind: "provider"}
		existing, ok := merged.Providers[name]
		if ok {
			same, err := sameProvider(name, existing, p)
			if err != nil {
				return nil, nil, err
			}
			switch {
			case same:
				outcome.Action = actionUnchanged
			case !overwrite[name]:
				outcome.Action = actionSkipped
				outcome.Reason = "host already defines a different entry for this provider"
			default:
				merged.Providers[name] = p
				outcome.Action = actionUpdated
			}
		} else if activeImplicit[name] != "" && !overwrite[name] {
			outcome.Action = actionSkipped
			outcome.Reason = "host already resolves this instance from an active implicit source"
		} else {
			merged.Providers[name] = p
			outcome.Action = actionAdded
		}
		outcomes = append(outcomes, outcome)
	}

	if incoming.Default != "" {
		outcome := ProviderMergeOutcome{Kind: "default"}
		switch {
		case merged.Default == incoming.Default:
			outcome.Action = actionUnchanged
		case merged.Default == "" || overwriteDefault:
			outcome.Action = actionUpdated
			if merged.Default == "" {
				outcome.Action = actionAdded
			}
			merged.Default = incoming.Default
		default:
			outcome.Action = actionSkipped
			outcome.Reason = "host already sets a different default provider"
		}
		outcomes = append(outcomes, outcome)
	}

	if len(incoming.TopGlobs) > 0 {
		outcome := ProviderMergeOutcome{Kind: "globs"}
		same, err := sameTopGlobs(merged.TopGlobs, incoming.TopGlobs)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case same:
			outcome.Action = actionUnchanged
		case len(merged.TopGlobs) == 0 || overwriteGlobs:
			outcome.Action = actionUpdated
			if len(merged.TopGlobs) == 0 {
				outcome.Action = actionAdded
			}
			merged.TopGlobs = make(map[string]registry.Model, len(incoming.TopGlobs))
			maps.Copy(merged.TopGlobs, incoming.TopGlobs)
		default:
			outcome.Action = actionSkipped
			outcome.Reason = "host already defines different top-level model globs"
		}
		outcomes = append(outcomes, outcome)
	}

	data, err := registry.MarshalConfig(merged)
	if err != nil {
		return nil, nil, fmt.Errorf("validate merged providers: %w", err)
	}
	if _, err := registry.ParseConfig(data); err != nil {
		return nil, nil, fmt.Errorf("validate merged providers: %w", err)
	}
	return merged, outcomes, nil
}

func sameProvider(name string, a, b registry.Provider) (bool, error) {
	ah, err := fullProviderDigest(name, a)
	if err != nil {
		return false, err
	}
	bh, err := fullProviderDigest(name, b)
	if err != nil {
		return false, err
	}
	return ah == bh, nil
}

func sameTopGlobs(a, b map[string]registry.Model) (bool, error) {
	ah, err := fullTopGlobsDigest(a)
	if err != nil {
		return false, err
	}
	bh, err := fullTopGlobsDigest(b)
	if err != nil {
		return false, err
	}
	return ah == bh, nil
}

// SHA256Hex is the lower-case hex SHA-256 of data, the digest form every
// provisioning report uses.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
