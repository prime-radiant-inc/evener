package hostprovision

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"

	"primeradiant.com/evener/llm/registry"
)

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
// one authored provider. Controller and host hash the same entry the same way.
func ProviderDigest(name string, p registry.Provider) (string, error) {
	data, err := registry.MarshalConfig(&registry.Layer{
		Providers: map[string]registry.Provider{name: p},
	})
	if err != nil {
		return "", fmt.Errorf("digest provider %q: %w", name, err)
	}
	return sha256hex(data), nil
}

// TopGlobsDigest is the SHA-256 hex of the canonical providers.toml bytes for
// the top-level [models."<glob>"] rows.
func TopGlobsDigest(globs map[string]registry.Model) (string, error) {
	data, err := registry.MarshalConfig(&registry.Layer{TopGlobs: globs})
	if err != nil {
		return "", fmt.Errorf("digest top globs: %w", err)
	}
	return sha256hex(data), nil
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
	merged := cloneLayer(dst)
	src := incoming
	if src == nil {
		src = &registry.Layer{}
	}

	var outcomes []ProviderMergeOutcome
	names := make([]string, 0, len(src.Providers))
	for name := range src.Providers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		p := src.Providers[name]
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

	if src.Default != "" {
		outcome := ProviderMergeOutcome{Kind: "default"}
		switch {
		case merged.Default == src.Default:
			outcome.Action = actionUnchanged
		case merged.Default == "" || overwriteDefault:
			outcome.Action = actionUpdated
			if merged.Default == "" {
				outcome.Action = actionAdded
			}
			merged.Default = src.Default
		default:
			outcome.Action = actionSkipped
			outcome.Reason = "host already sets a different default provider"
		}
		outcomes = append(outcomes, outcome)
	}

	if len(src.TopGlobs) > 0 {
		outcome := ProviderMergeOutcome{Kind: "globs"}
		same, err := sameTopGlobs(merged.TopGlobs, src.TopGlobs)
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
			merged.TopGlobs = copyTopGlobs(src.TopGlobs)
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

func cloneLayer(src *registry.Layer) *registry.Layer {
	out := &registry.Layer{Transports: map[string]registry.Transport{}, Providers: map[string]registry.Provider{}, TopGlobs: map[string]registry.Model{}}
	if src == nil {
		return out
	}
	out.Tag = src.Tag
	out.Default = src.Default
	out.DefaultOrder = slices.Clone(src.DefaultOrder)
	out.Transports = make(map[string]registry.Transport, len(src.Transports))
	maps.Copy(out.Transports, src.Transports)
	out.TopGlobs = copyTopGlobs(src.TopGlobs)
	out.Providers = make(map[string]registry.Provider, len(src.Providers))
	maps.Copy(out.Providers, src.Providers)
	return out
}

func copyTopGlobs(src map[string]registry.Model) map[string]registry.Model {
	out := make(map[string]registry.Model, len(src))
	maps.Copy(out, src)
	return out
}

func sameProvider(name string, a, b registry.Provider) (bool, error) {
	ah, err := ProviderDigest(name, a)
	if err != nil {
		return false, err
	}
	bh, err := ProviderDigest(name, b)
	if err != nil {
		return false, err
	}
	return ah == bh, nil
}

func sameTopGlobs(a, b map[string]registry.Model) (bool, error) {
	ah, err := TopGlobsDigest(a)
	if err != nil {
		return false, err
	}
	bh, err := TopGlobsDigest(b)
	if err != nil {
		return false, err
	}
	return ah == bh, nil
}

func sha256hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
