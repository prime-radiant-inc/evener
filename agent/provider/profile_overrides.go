package provider

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/llm"
)

var (
	profileJSONMarshal   = json.Marshal
	profileJSONUnmarshal = json.Unmarshal
)

// WithCommunicateOutputSchema replaces the canonical communicate tool's
// output schema on a clone. Only content is required at the top level.
// An update or a quiet wait can omit output. The schema checks a supplied
// value, and the handler requires output on a final reply.
//
// Check the schema against draft 2020-12 before a provider can reject
// the child's first request. Validation and copy failures return errors.
// A nil or empty schema leaves the profile alone. A definition without
// a properties map stays unchanged.
//
// Apply this before WithAllowedDecisions. Each replacement discards
// all previous output fields, including any injected decision.
func WithCommunicateOutputSchema(p *Profile, outputSchema map[string]any) (*Profile, error) {
	if p == nil || len(outputSchema) == 0 {
		return p, nil
	}
	if err := llm.ValidateSchemaDocument(outputSchema); err != nil {
		return nil, fmt.Errorf("invalid output schema: %w", err)
	}

	clone := *p
	defs := append([]llm.ToolDefinition{}, p.toolDefs...)
	for i := range defs {
		if defs[i].Name == "communicate" {
			bound, applied, err := replaceCommunicateOutputSchema(defs[i], outputSchema)
			if err != nil {
				return nil, fmt.Errorf("bind output schema: %w", err)
			}
			defs[i] = bound
			clone.communicateOutputBound = clone.communicateOutputBound || applied
		}
	}
	clone.toolDefs = defs
	return &clone, nil
}

// WithAllowedDecisions adds a required string enum at output.decision
// on a cloned profile. A final reply must supply output. Updates and
// quiet waits can omit it. An empty list, a missing output properties
// map, or a parameter copy failure leaves the definition unchanged.
func WithAllowedDecisions(p *Profile, decisions []string) *Profile {
	if p == nil || len(decisions) == 0 {
		return p
	}

	clone := *p
	defs := append([]llm.ToolDefinition{}, p.toolDefs...)
	for i := range defs {
		if defs[i].Name == "communicate" {
			var applied bool
			defs[i], applied = addDecisionToSchema(defs[i], decisions)
			clone.communicateOutputBound = clone.communicateOutputBound || applied
		}
	}
	clone.toolDefs = defs
	return &clone
}

// WithCheapModel returns a cloned profile whose auxiliary side calls use the
// supplied cheap model. The ref is "instance/model" to route side calls to a
// different instance than the main model, or a bare "model" to keep the main
// instance. The split is on the first slash (so the model half may itself
// contain slashes, e.g. "openrouter/anthropic/claude"). Passing an empty ref
// returns p unchanged.
func WithCheapModel(p *Profile, ref string) *Profile {
	ref = strings.TrimSpace(ref)
	if p == nil || ref == "" {
		return p
	}

	clone := *p
	if cheapProvider, model, ok := strings.Cut(ref, "/"); ok && cheapProvider != "" && model != "" {
		clone.cheapProvider = cheapProvider
		clone.cheapModel = model
	} else {
		clone.cheapProvider = ""
		clone.cheapModel = ref
	}
	return &clone
}

// replaceCommunicateOutputSchema deep-copies td.Parameters and overwrites
// Parameters.properties.output with a deep copy of outputSchema. Parameters'
// top-level required list is untouched, so `output` stays optional.
//
// A tool definition with no parameters or no properties map is returned
// unchanged: there is nowhere to splice the schema, and that absence is the
// profile's own shape rather than a failure to bind.
func replaceCommunicateOutputSchema(td llm.ToolDefinition, outputSchema map[string]any) (llm.ToolDefinition, bool, error) {
	// Deep-copy Parameters via JSON round-trip to avoid mutating shared map state.
	if td.Parameters != nil {
		b, err := profileJSONMarshal(td.Parameters)
		if err != nil {
			return td, false, fmt.Errorf("marshal tool parameters: %w", err)
		}
		var params map[string]any
		if err := profileJSONUnmarshal(b, &params); err != nil {
			return td, false, fmt.Errorf("unmarshal tool parameters: %w", err)
		}
		td.Parameters = params
	}

	params := td.Parameters
	if params == nil {
		return td, false, nil
	}
	props, _ := params["properties"].(map[string]any)
	if props == nil {
		return td, false, nil
	}

	// Deep-copy outputSchema so later mutations by the caller do not leak in.
	copied, err := deepCopyJSONMap(outputSchema)
	if err != nil {
		return td, false, fmt.Errorf("copy output schema: %w", err)
	}
	props["output"] = copied

	return td, true, nil
}

// deepCopyJSONMap returns a deep copy of m via JSON round-trip. Returns an
// error on unmarshalable values.
func deepCopyJSONMap(m map[string]any) (map[string]any, error) {
	b, err := profileJSONMarshal(m)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := profileJSONUnmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func addDecisionToSchema(td llm.ToolDefinition, decisions []string) (llm.ToolDefinition, bool) {
	// IMPORTANT: deep-copy Parameters via JSON round-trip to avoid mutating
	// shared map state from the base profile. Go maps are reference types,
	// so the shallow struct copy in WithAllowedDecisions does NOT copy the
	// nested maps inside Parameters.
	if td.Parameters != nil {
		b, err := profileJSONMarshal(td.Parameters)
		if err != nil {
			return td, false
		}
		var params map[string]any
		if err := profileJSONUnmarshal(b, &params); err != nil {
			return td, false
		}
		td.Parameters = params
	}

	params := td.Parameters
	if params == nil {
		return td, false
	}
	props, _ := params["properties"].(map[string]any)
	if props == nil {
		return td, false
	}
	outputAny, ok := props["output"]
	if !ok {
		return td, false
	}
	outputSchema, _ := outputAny.(map[string]any)
	if outputSchema == nil {
		return td, false
	}
	outProps, _ := outputSchema["properties"].(map[string]any)
	if outProps == nil {
		return td, false
	}

	// Add decision field with enum constraint.
	outProps["decision"] = map[string]any{
		"type": "string",
		"enum": decisions,
	}

	// Add decision to output.required.
	// Note: after JSON round-trip, []string becomes []any, so handle both.
	outReq := toStringSlice(outputSchema["required"])
	if !slices.Contains(outReq, "decision") {
		outReq = append(outReq, "decision")
	}
	outputSchema["required"] = outReq

	// Update output description (remove "optional").
	outputSchema["description"] = "Structured output."

	return td, true
}

// toStringSlice converts an any (either []string or []any from JSON unmarshal)
// to []string.
func toStringSlice(v any) []string {
	switch val := v.(type) {
	case []string:
		return val
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
