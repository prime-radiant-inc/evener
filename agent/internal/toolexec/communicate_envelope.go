package toolexec

import (
	"reflect"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// canonicalDefaultCommunicateOutputSchema is constructed once because every
// communicate repair checks it, sometimes multiple times. It is private and
// only read by reflect.DeepEqual; callers never receive this mutable map.
var canonicalDefaultCommunicateOutputSchema = func() map[string]any {
	parameters := tool.DefCommunicateNamed("communicate").Parameters
	properties, _ := parameters["properties"].(map[string]any)
	output, _ := properties["output"].(map[string]any)
	return output
}()

// CommunicateEnvelopeFor reports whether t is the session's result tool with
// the exact canonical default output envelope, returning that envelope schema
// when it is.
// This is the single owner of the fill's gates (issues #627 and #831):
//   - identity: only the result tool gets the fill. A same-shaped schema on
//     any other registered tool (an MCP or plugin tool) must keep failing
//     loudly on keys the model was required to choose.
//   - no explicit binding: a caller can bind the exact default schema and
//     still require the model to supply its own output.
//   - exact schema: equality with DefCommunicateNamed's canonical output
//     schema. Same-key schemas can carry stricter types, enums, descriptions,
//     or other constraints, so key-name comparison is not sufficient.
//
// Returning the envelope it validated (rather than a bool the caller
// re-derives) is what keeps the check and the fill from diverging.
func CommunicateEnvelopeFor(t *tool.RegisteredTool, resultToolName string) (map[string]any, bool) {
	if t == nil || t.Definition.Name != resultToolName {
		return nil, false
	}
	return UnboundDefaultCommunicateEnvelope(t.Definition, t.CommunicateOutputBound)
}

func UnboundDefaultCommunicateEnvelope(def llm.ToolDefinition, bound bool) (map[string]any, bool) {
	if bound {
		return nil, false
	}
	envelope := communicateOutputSchema(def)
	return envelope, isCanonicalDefaultCommunicateOutputEnvelope(envelope)
}

func communicateOutputSchema(def llm.ToolDefinition) map[string]any {
	props, _ := def.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	return output
}

func isCanonicalDefaultCommunicateOutputEnvelope(output map[string]any) bool {
	return reflect.DeepEqual(output, canonicalDefaultCommunicateOutputSchema)
}
