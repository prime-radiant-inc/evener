package chatcompletions

import (
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/openaichat"
	"primeradiant.com/evener/llm/registry"
)

// toolSchema is the parameter schema one tool is sent with, and whether that
// tool rides the request under strict enforcement.
//
// This is the per-tool decision the builder makes, written once so the local
// estimate can reach the same answer. The rules, in the order they
// are applied:
//
//   - The per-tool opt-out is resolved first, because it is a statement about
//     this tool rather than about the route: an opted-out tool never rides
//     strict enforcement, so the closed empty object is never the schema it is
//     sent with.
//   - A tool prepared from a no-argument declaration already carries the open
//     empty object, because that is the schema every adapter sends and the
//     budget prices. That holds for an opted-out tool too: the opt-out decides
//     enforcement, not which schema the validator saw. A direct call keeps the
//     caller's nil: the key is omitted, which is the caller's own no-argument
//     declaration.
//   - A route that rejects anyOf in a tool schema gets every anyOf outside a
//     not subschema rewritten as oneOf before the enforcement decision, because
//     the endpoint rejects the keyword whether or not the tool is strict. A
//     pre-existing oneOf on the same node moves into an allOf so both
//     "exactly one" constraints still apply.
//   - Strict enforcement closes a parameterless tool's schema to the empty
//     argument set, and projects whatever schema the tool then carries.
//
// The boolean reports whether the tool is sent with strict enforcement, and
// untouched reports that params is the caller's own schema: the decision left
// the definition exactly as it arrived, so the bytes the catalog measures are
// the bytes to price. A branch that copies the schema — the anyOf rewrite or a
// strict projection — reports false even when the copy states nothing, because
// the copy is what ships. A schema that contains itself is the one copy this
// reports untouched: it has no wire form, so the builder refuses the request and
// the catalog's own count stands.
func toolSchema(t llm.ToolDefinition, strictCaps, anyOfAsOneOf bool) (params map[string]any, toolStrict, omit, untouched bool) {
	return toolSchemaChecked(t, strictCaps, anyOfAsOneOf, false)
}

func toolSchemaChecked(t llm.ToolDefinition, strictCaps, anyOfAsOneOf, acyclic bool) (params map[string]any, toolStrict, omit, untouched bool) {
	optedOut := strictCaps && t.Strict != nil && !*t.Strict
	params = t.Parameters
	cyclicChecked, isCyclic := acyclic, false
	if t.DeclaresNoParameters() {
		// Preparation put the open empty object here: the validator compiled the
		// definition against it and the budget priced it, so the wire carries it
		// whatever the enforcement decision is. Strict mode is the one case that
		// replaces it, with the closed empty object that admits exactly the empty
		// argument set.
		if strictCaps && !optedOut {
			params = map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{},
				"required":             []string{},
			}
			cyclicChecked, isCyclic = true, false
		}
	} else if params == nil {
		// A direct call never went through preparation, so its nil is the
		// caller's own declaration. Omitting the key is what every adapter did
		// before the fallback existed; synthesizing an open object would tell the
		// provider the tool accepts arbitrary keys. A strict route is different:
		// the closed empty object admits exactly {}, the same argument set "no
		// parameters" names.
		if !strictCaps || optedOut {
			return nil, false, true, false
		}
		params = map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           map[string]any{},
			"required":             []string{},
		}
		cyclicChecked, isCyclic = true, false
	}
	rewritten := false
	if anyOfAsOneOf {
		// The route rejects anyOf in a tool schema whatever strict enforcement
		// says, so the rewrite runs before the enforcement decision. A converted
		// schema is a copy that ships, so the caller's catalog count no longer
		// describes it.
		if !cyclicChecked {
			cyclicChecked, isCyclic = true, openaichat.CyclicSchema(params)
		}
		if !isCyclic {
			if converted, ok := openaichat.AnyOfAsOneOf(params); ok {
				params, rewritten = converted, true
			}
		}
	}
	if !strictCaps || optedOut {
		// Outside strict enforcement this route sends the caller's own schema,
		// or the anyOf rewrite when that capability alone changed it. Reporting
		// an unrewritten schema untouched keeps the deriver from walking a map
		// whose only remaining question is whether it differs from itself — a
		// walk a cyclic map makes unbounded.
		return params, false, false, !rewritten
	}
	if !cyclicChecked {
		cyclicChecked, isCyclic = true, openaichat.CyclicSchema(params)
	}
	if isCyclic {
		// The builder refuses this request before it emits anything, so nothing
		// dispatches and the catalog's own count is the only answer that
		// describes it.
		return params, false, false, true
	}
	if openaichat.StrictExpressibleAcyclic(params) {
		return openaichat.StrictifyJSONSchema(params), true, false, false
	}
	return openaichat.SupplyDerivedTypes(params), false, false, false
}

// EmitToolSchemas implements llm.ToolSchemaDeriver.
//
// The builder reaches its per-tool decision through toolSchema, and this maps
// the same list through the same function, so the local estimate prices the
// request the builder emits rather than the one it received. On this route the
// bytes the builder adds are the strict projection's, the anyOf-to-oneOf
// rewrite's, or the derived type's: a closed object and a stated required list
// that the advertised schema does not carry, a oneOf where the route rejects
// anyOf, or the type a refused closed value set implies.
//
// A tool the decision leaves alone — the caller's own map, or no parameters key
// at all — is reported unchanged, and a list with none of them returns nil and
// false: the count the request already holds describes those bytes. Any tool the
// decision rewrites makes the list a change, and the caller measures the emitted
// list with the encoder the wire uses.
func (*Protocol) EmitToolSchemas(baseline []llm.ToolDefinition, res registry.Resolved) ([]llm.ToolDefinition, bool) {
	strictCaps := registry.BoolValue(res.Caps.StrictTools)
	anyOfAsOneOf := registry.BoolValue(res.Caps.ToolSchemaAnyOfAsOneOf)
	return llm.ProjectToolSchemas(baseline, func(t llm.ToolDefinition) (map[string]any, bool) {
		params, _, omit, untouched := toolSchema(t, strictCaps, anyOfAsOneOf)
		return params, omit || untouched
	})
}
