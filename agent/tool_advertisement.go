package agent

import (
	"primeradiant.com/evener/llm"
)

// toolAdvertisement is one version of the tool surface a session advertises:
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
type toolAdvertisement struct {
	advertised   []llm.ToolDefinition
	deferredFull map[string]llm.ToolDefinition
	jsonBytes    int
	generation   int
}

// rebuilt returns the version that replaces this one with the given advertised
// list and deferred full schemas, measured and counted before anyone installs
// it. An identical list still yields a new generation: a rebuild ran, and a
// measurement taken before it describes an earlier request.
func (a toolAdvertisement) rebuilt(advertised []llm.ToolDefinition, deferredFull map[string]llm.ToolDefinition) toolAdvertisement {
	return toolAdvertisement{
		advertised:   advertised,
		deferredFull: deferredFull,
		jsonBytes:    llm.ToolsJSONBytes(advertised),
		generation:   a.generation + 1,
	}
}

// cleared returns the empty version that replaces this one.
func (a toolAdvertisement) cleared() toolAdvertisement {
	return a.rebuilt(nil, nil)
}

// definitions returns a copy of the advertised list for a caller that will use
// it outside Session.mu.
func (a toolAdvertisement) definitions() []llm.ToolDefinition {
	return append([]llm.ToolDefinition(nil), a.advertised...)
}

// deferredDefinition returns the full provider-facing schema advertised for a
// deferred tool, by canonical name.
func (a toolAdvertisement) deferredDefinition(canonical string) (llm.ToolDefinition, bool) {
	def, ok := a.deferredFull[canonical]
	return def, ok
}

// hasDeferredTools reports whether any advertised tool is deferred.
func (a toolAdvertisement) hasDeferredTools() bool {
	return len(a.deferredFull) > 0
}
