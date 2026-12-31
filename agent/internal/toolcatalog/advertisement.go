// Package toolcatalog owns the advertised tool surface a session sends with
// its model requests: the immutable version of that surface, the canonical
// and provider-visible names it is keyed by, the direct-call admission a
// request snapshot grants, the provider-visible wire form of a tool schema,
// and the rules that decide which tools are preloaded in full, deferred, or
// partitioned into run_code, and the capability facts about its sandbox,
// PATH and toolchain that a session's workspace section states, and the
// registry seeded from a profile's tool definitions ahead of their real
// executors. The session supplies concrete facts to these rules; none of
// them reads a session.
package toolcatalog

import (
	"primeradiant.com/evener/llm"
)

// Advertisement is one version of the tool surface a session advertises:
// the provider-visible list sent as req.Tools (full schemas for preloaded tools
// and open-object stubs for deferred ones), the full provider-facing schemas
// behind those stubs by canonical name, the serialized length of exactly that
// list, and the number of versions installed before it.
//
// A version is immutable once installed. Session builds the next one in full
// and installs it with a single assignment under Session.mu; readers under that
// lock copy it by value, so a request, a measurement, or a tool_search cannot
// see a list from one rebuild beside a byte count or deferred schema from
// another. The generation travels with the content because a saved input
// count covers the list it was measured with, and settlement compares the two
// to notice a list that changed while a reply streamed.
type Advertisement struct {
	Advertised   []llm.ToolDefinition
	DeferredFull map[string]llm.ToolDefinition
	JSONBytes    int
	Generation   int
}

// Rebuilt returns the version that replaces this one with the given advertised
// list and deferred full schemas, measured and counted before anyone installs
// it. An identical list still yields a new generation: a rebuild ran, and a
// measurement taken before it describes an earlier request.
func (a Advertisement) Rebuilt(advertised []llm.ToolDefinition, deferredFull map[string]llm.ToolDefinition) Advertisement {
	return Advertisement{
		Advertised:   advertised,
		DeferredFull: deferredFull,
		JSONBytes:    llm.ToolsJSONBytes(advertised),
		Generation:   a.Generation + 1,
	}
}

// Cleared returns the empty version that replaces this one.
func (a Advertisement) Cleared() Advertisement {
	return a.Rebuilt(nil, nil)
}

// Definitions returns a copy of the advertised list for a caller that will use
// it outside Session.mu.
func (a Advertisement) Definitions() []llm.ToolDefinition {
	return append([]llm.ToolDefinition(nil), a.Advertised...)
}

// DeferredDefinition returns the full provider-facing schema advertised for a
// deferred tool, by canonical name.
func (a Advertisement) DeferredDefinition(canonical string) (llm.ToolDefinition, bool) {
	def, ok := a.DeferredFull[canonical]
	return def, ok
}

// HasDeferredTools reports whether any advertised tool is deferred.
func (a Advertisement) HasDeferredTools() bool {
	return len(a.DeferredFull) > 0
}

// PreloadedWireName reports the provider-visible wire name of an advertised
// preloaded tool. A deferred tool advertises only a stub, so it has none here.
func (a Advertisement) PreloadedWireName(canonical string, nameMap map[string]string) (string, bool) {
	if _, deferred := a.DeferredFull[canonical]; deferred {
		return "", false
	}
	for _, td := range a.Advertised {
		if CanonicalName(td.Name, nameMap) == canonical {
			return td.Name, true
		}
	}
	return "", false
}
