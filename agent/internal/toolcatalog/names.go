package toolcatalog

import (
	"slices"
	"strings"
)

// CanonicalName resolves a single tool name to its canonical form: a
// provider-visible name (a value in the session's per-profile nameMap) maps
// back to its canonical key; anything else (already canonical, or unknown)
// passes through trimmed. Empty input yields empty.
func CanonicalName(name string, nameMap map[string]string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	for canonical, provider := range nameMap {
		if provider == name {
			return canonical
		}
	}
	return name
}

// CanonicalizeNames maps each name to its canonical form via nameMap
// (canonical -> provider-visible), preserving first-seen order while dropping
// empties and duplicates.
func CanonicalizeNames(names []string, nameMap map[string]string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		canonical := CanonicalName(name, nameMap)
		if canonical == "" || seen[canonical] {
			continue
		}
		seen[canonical] = true
		out = append(out, canonical)
	}
	return out
}

// ProviderName resolves a single canonical name to the provider-visible
// name via nameMap, passing through trimmed when unmapped. Empty input yields
// empty.
func ProviderName(name string, nameMap map[string]string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if provider, ok := nameMap[name]; ok {
		return provider
	}
	return name
}

// ProviderVisibleNames maps each name to its provider-visible form via
// nameMap, dropping empties and duplicates, and returns them sorted.
func ProviderVisibleNames(names []string, nameMap map[string]string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		visible := ProviderName(name, nameMap)
		if visible == "" || seen[visible] {
			continue
		}
		seen[visible] = true
		out = append(out, visible)
	}
	slices.Sort(out)
	return out
}
