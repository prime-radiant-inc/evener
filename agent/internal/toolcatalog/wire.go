package toolcatalog

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// WireToolDef renders a canonical tool definition in its provider-visible wire
// form: it renames the tool to the provider-specific name (nameMap is
// canonical→provider) and adds the shared "intent" parameter to work tools.
// communicate/result tools omit intent because their user-facing message and
// strict output envelope already carry the result intent.
func WireToolDef(td llm.ToolDefinition, nameMap map[string]string, resultToolName string) llm.ToolDefinition {
	canonicalName := td.Name
	if mapped, ok := nameMap[td.Name]; ok {
		td.Name = mapped
	}
	if IsResultToolDefinition(canonicalName, td.Name, resultToolName) {
		return tool.WithoutIntentParameter(td)
	}
	// Work tools advertise intent as REQUIRED: the wire schema carries the
	// mandate. The registry's own validation schema keeps the property-only
	// form (WithIntentParameter at Register), so a call that omits the
	// rationale still validates at dispatch.
	return tool.WithIntentParameterRequired(td)
}

// IsResultToolDefinition reports whether a tool is the session's result tool:
// the canonical communicate tool under any name, or whatever tool carries the
// session's configured result tool name. An empty result tool name means the
// default, communicate.
func IsResultToolDefinition(canonicalName, wireName, resultToolName string) bool {
	if resultToolName == "" {
		resultToolName = tool.DefaultResultToolName
	}
	return canonicalName == "communicate" || wireName == resultToolName
}

// DeferredStub returns the minimal static open-object stub advertised for a
// deferred tool. Its full schema is discoverable through tool_search and
// reactive disclosure.
func DeferredStub(canonicalName string, nameMap map[string]string) llm.ToolDefinition {
	// The stub accepts any arguments because the model has not seen the real
	// schema yet; strict validation would turn every deferred call into a
	// prevalidation failure.
	strictFalse := false
	return llm.ToolDefinition{
		Name:        ProviderName(canonicalName, nameMap),
		Description: "",
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": true,
		},
	}
}

// WireDeferredToolDef renders a deferred tool's full schema in its
// provider-visible wire form with the required intent parameter, matching
// preloaded work tools.
func WireDeferredToolDef(td llm.ToolDefinition, nameMap map[string]string) llm.ToolDefinition {
	wired := tool.WithIntentParameterRequired(td)
	wired.Name = ProviderName(wired.Name, nameMap)
	return wired
}

// NormalizeRegistryToolDefinition keeps directly registered tools acceptable
// to providers even when a caller supplied only a partial parameter schema.
func NormalizeRegistryToolDefinition(td llm.ToolDefinition) llm.ToolDefinition {
	if td.Parameters != nil && td.Parameters["type"] == nil {
		td.Parameters = map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	return td
}

// liveToolSchema is the shape a disclosed schema is rendered in.
type liveToolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// EncodeLiveToolSchema renders a tool definition as the compact JSON item a
// schema disclosure or tool_search result carries, or "" when it cannot be
// encoded.
func EncodeLiveToolSchema(td llm.ToolDefinition) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(liveToolSchema{Name: td.Name, Description: td.Description, Parameters: td.Parameters}); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

// WithoutDelegateAllowance hides the delegation_allowance property when no
// legal grant lets the child delegate, so the model is not offered a parameter
// it cannot meaningfully set.
//
// It returns a definition whose property map is its own. The definition it is
// handed can be a copy of a published registration — Manager composition's is —
// and Registry.Get hands out the tool struct by value while Parameters is the
// registered map. A delete through that copy would edit the schema every other
// reader sees, including argument repair on the request being prepared.
func WithoutDelegateAllowance(td llm.ToolDefinition) llm.ToolDefinition {
	properties, ok := td.Parameters["properties"].(map[string]any)
	if !ok {
		return td
	}
	if _, present := properties["delegation_allowance"]; !present {
		return td
	}
	clonedProperties := maps.Clone(properties)
	clonedParameters := maps.Clone(td.Parameters)
	if clonedProperties == nil || clonedParameters == nil {
		return td
	}
	delete(clonedProperties, "delegation_allowance")
	clonedParameters["properties"] = clonedProperties
	td.Parameters = clonedParameters
	return td
}

// ApplyDelegateCapabilityRoster writes the current role capabilities into a
// delegate tool definition's agent_type description.
//
// It is the single writer of that description, called from both places that
// build a delegate schema: the ordinary definition, and the Manager-composed
// one the hub branch serves. Two writers is how the schema and the prompt
// roster came to disagree.
//
// It replaces the maps it writes rather than mutating them, because the
// definition it is handed can be a copy of a published registration:
// Registry.Get returns the tool struct by value while Parameters is the
// registered map. Writing through to agent_type there would edit the schema
// every other reader sees — including argument repair on the same request —
// so the write stays on the caller's own definition.
func ApplyDelegateCapabilityRoster(definition *llm.ToolDefinition, roster string) {
	if definition == nil || roster == "" {
		return
	}
	definition.Description += " Current per-role capabilities are listed in the agent_type schema, which is authoritative."
	properties, ok := definition.Parameters["properties"].(map[string]any)
	if !ok {
		return
	}
	agentType, ok := properties["agent_type"].(map[string]any)
	if !ok {
		return
	}
	updated := maps.Clone(agentType)
	clonedProperties := maps.Clone(properties)
	clonedParameters := maps.Clone(definition.Parameters)
	if updated == nil || clonedProperties == nil || clonedParameters == nil {
		return
	}
	// The capability list is stated here, and only here, because this schema is
	// built fresh on every request. The launch system prompt is immutable, so a
	// list rendered into it states what a role could call at launch — not now.
	// A session restored from such a prompt carries the older list, which is
	// why the precedence is spelled out rather than implied.
	updated["description"] = "Role for the delegate. Choose from the enum; effective capabilities by role: " + roster +
		". This capability list is authoritative. It supersedes any per-role tool list in an <available_agents> block in your system prompt, including one restored from an earlier launch. " +
		tool.DelegateRoleWriteNote
	clonedProperties["agent_type"] = updated
	clonedParameters["properties"] = clonedProperties
	definition.Parameters = clonedParameters
}
