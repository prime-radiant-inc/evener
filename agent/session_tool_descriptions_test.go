package agent

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// TestSessionRegisteredToolsDocumentParameters audits the registration seam:
// every tool a session actually registers must document every parameter,
// including tools defined outside the Def* constructors (compact_context
// today) and any future inline-schema tool. The constructor-level gate in
// agent/internal/tool cannot see these, so a tool registered here but
// omitted there would otherwise ship bare parameters with both gates green.
func TestSessionRegisteredToolsDocumentParameters(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	defs := s.reg.Definitions()
	if len(defs) < 20 {
		t.Fatalf("session registered only %d tools; the production path should register the full builtin set", len(defs))
	}
	for _, def := range defs {
		if missing := toolpkg.UndocumentedProperties(def); len(missing) > 0 {
			t.Errorf("%s parameters carry no description: %s", def.Name, strings.Join(missing, ", "))
		}
	}
}

// descriptionMentions asserts desc carries n at a word boundary, so a longer
// number containing the same digits (10000 vs 1000) cannot satisfy the pin.
func descriptionMentions(desc string, n int) bool {
	return regexp.MustCompile(`\b` + strconv.Itoa(n) + `\b`).MatchString(desc)
}

// The registry's map order used to leak into the advertised list, which is both the
// provider's tool list and the system prompt's "Currently callable tools", so a
// session rebuilt from the same configuration advertised the registry-only
// tools in a different order. Rebuilding the cache re-ranges the registry map,
// so an unsorted Definitions yields a different name order on the next build.
func TestSessionToolDefinitionsStayOrderedAcrossRebuilds(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	for _, name := range []string{"apricot_probe", "banana_probe", "walnut_probe", "zebra_probe"} {
		if err := s.reg.Register(toolpkg.RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        name,
				Description: "a registry-only tool",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return "ok", nil
			},
		}); err != nil {
			t.Fatalf("Register(%s): %v", name, err)
		}
	}
	s.rebuildToolDefsCache()
	first := toolNamesFromDefinitions(s.ToolDefinitions())
	// Each rebuild re-ranges the registry map, so five comparisons make an
	// accidental match between two random orders negligible.
	for i := range 5 {
		s.rebuildToolDefsCache()
		if got := toolNamesFromDefinitions(s.ToolDefinitions()); !slices.Equal(got, first) {
			t.Fatalf("rebuild %d advertised a different tool order:\nfirst = %v\n  got = %v", i, first, got)
		}
	}
}
