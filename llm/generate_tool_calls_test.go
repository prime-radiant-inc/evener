package llm

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// callInterval is when one tool call ran.
type callInterval struct{ start, end time.Time }

// executeToolCalls runs neighbouring read-only calls together and everything
// else alone, in the order the model asked for them. A call's name says what it
// is: "read..." is read-only, "write..." is not, and "unknown" is no tool.
//
// Each tool sleeps on the bubble's fake clock, which advances only once every
// goroutine is blocked. Calls launched together therefore cover the same
// interval, and serialized calls abut exactly.
func TestExecuteToolCallsRunsNeighbouringReadsTogetherAndTheRestAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// groups holds the calls in order; the calls of one group run together,
		// and a group starts only once the one before it is done.
		groups [][]string
	}{
		{name: "one read", groups: [][]string{{"read1"}}},
		{name: "all reads", groups: [][]string{{"read1", "read2", "read3"}}},
		{name: "reads then a write", groups: [][]string{{"read1", "read2"}, {"write1"}}},
		{name: "a write then reads", groups: [][]string{{"write1"}, {"read1", "read2"}}},
		{name: "reads and writes alternating", groups: [][]string{{"read1"}, {"write1"}, {"read2"}, {"write2"}, {"read3"}}},
		{name: "two writes", groups: [][]string{{"write1"}, {"write2"}}},
		{name: "an unknown tool splits the reads around it", groups: [][]string{{"read1"}, {"unknown"}, {"read2"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				ran := map[string]callInterval{}
				var tools []Tool
				var calls []ToolCallData
				for _, name := range slices.Concat(tc.groups...) {
					calls = append(calls, ToolCallData{ID: "call-" + name, Name: name, Arguments: json.RawMessage(`{}`), Type: "function"})
					if name == "unknown" {
						continue
					}
					tools = append(tools, Tool{
						Definition: ToolDefinition{Name: name, Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
						ReadOnly:   strings.HasPrefix(name, "read"),
						Execute: func(context.Context, any) (any, error) {
							start := time.Now()
							time.Sleep(25 * time.Millisecond)
							mu.Lock()
							defer mu.Unlock()
							ran[name] = callInterval{start, time.Now()}
							return name + "-result", nil
						},
					})
				}
				idx, _, err := prepareTools(tools)
				if err != nil {
					t.Fatalf("prepareTools: %v", err)
				}

				results := executeToolCalls(context.Background(), idx, calls, nil, nil)

				if len(results) != len(calls) || len(ran) != len(tools) {
					t.Fatalf("%d results and %d tools run, want %d and %d", len(results), len(ran), len(calls), len(tools))
				}
				for i, call := range calls {
					if results[i].ToolCallID != call.ID {
						t.Errorf("result %d answers %q, want %q", i, results[i].ToolCallID, call.ID)
					}
					if unknown := call.Name == "unknown"; results[i].IsError != unknown {
						t.Errorf("%s: IsError = %v, want %v (%v)", call.Name, results[i].IsError, unknown, results[i].Content)
					} else if !unknown && results[i].Content != call.Name+"-result" {
						t.Errorf("%s returned %v", call.Name, results[i].Content)
					}
				}
				var before callInterval
				for _, group := range tc.groups {
					if group[0] == "unknown" {
						continue
					}
					first := ran[group[0]]
					if first.start.Before(before.end) {
						t.Errorf("%s started before the calls ahead of it were done", group[0])
					}
					for _, name := range group[1:] {
						if ran[name] != first {
							t.Errorf("%s ran over %v and %s over %v, want the same interval", group[0], first, name, ran[name])
						}
					}
					before = first
				}
			})
		})
	}
}

// Preparation stores the open empty object schema for a parameterless tool and
// records the original parameterless declaration separately, so strict-capable
// adapters can still distinguish a parameterless tool (which closes to strict)
// from a tool that explicitly advertised an open empty object (which stays
// non-strict).
func TestPrepareToolsPreservesTheNoArgumentDefinition(t *testing.T) {
	t.Parallel()
	idx, defs, err := prepareTools([]Tool{
		{Definition: ToolDefinition{Name: "no_args"}},
		{Definition: ToolDefinition{Name: "open_args", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}},
	})
	if err != nil {
		t.Fatalf("prepareTools: %v", err)
	}
	if len(defs) != 2 {
		t.Fatalf("got %d definitions, want 2", len(defs))
	}
	// The catalog carries the open empty schema, because that is what every
	// adapter puts on the wire for a parameterless tool and the budget has to
	// price it. A nil here would have the stamp describe a list smaller than the
	// request, which is how admission came to accept requests the wire was over.
	if defs[0].Parameters == nil {
		t.Fatal("a tool that declared no parameters came out with nil: the budget and the wire would disagree about this request")
	}
	if typ, _ := defs[0].Parameters["type"].(string); typ != "object" {
		t.Fatalf("parameters = %#v, want the open empty object every adapter sends", defs[0].Parameters)
	}
	if props, ok := defs[0].Parameters["properties"].(map[string]any); !ok || len(props) != 0 {
		t.Fatalf("properties = %#v, want an empty object", defs[0].Parameters["properties"])
	}
	if _, has := defs[0].Parameters["additionalProperties"]; has {
		t.Fatalf("additionalProperties = %#v, want it absent: this is the open schema", defs[0].Parameters["additionalProperties"])
	}
	// The declaration is still recoverable, which is what strict projection
	// needs: an open object cannot be closed without narrowing what the caller
	// declared, and a no-argument tool can be sent strict.
	if !defs[0].DeclaresNoParameters() {
		t.Fatal("the no-argument declaration was lost: strict projection can no longer tell it from an explicitly open schema")
	}
	// A caller who supplied a schema is not marked, and keeps the schema as given.
	if defs[1].DeclaresNoParameters() {
		t.Fatal("an explicitly supplied open schema was recorded as a no-argument declaration")
	}
	if defs[1].Parameters == nil {
		t.Fatal("an explicitly supplied schema must be preserved as given")
	}
	// The compiled validator still accepts an empty argument object for the
	// no-argument tool, so preserving nil must not cost argument checking.
	if _, ok := idx["no_args"]; !ok {
		t.Fatal("the no-argument tool must still be callable")
	}
}

func TestPrepareToolsRejectsDefinitionsItCannotCompile(t *testing.T) {
	t.Parallel()
	cases := map[string]ToolDefinition{
		"name with a hyphen":      {Name: "bad-name", Parameters: map[string]any{"type": "object"}},
		"root is not an object":   {Name: "x", Parameters: map[string]any{"type": "array"}},
		"invalid pattern":         {Name: "x", Parameters: map[string]any{"type": "object", "patternProperties": map[string]any{"[": map[string]any{}}}},
		"schema is not JSON data": {Name: "x", Parameters: map[string]any{"type": "object", "default": make(chan int)}},
	}
	for name, def := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, _, err := prepareTools([]Tool{{Definition: def}}); err == nil {
				t.Fatal("prepareTools accepted the definition")
			}
		})
	}
}
