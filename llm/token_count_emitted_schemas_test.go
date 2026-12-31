package llm

import (
	"context"
	"errors"
	"sync"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

// schemaLosingCatalog is a catalog whose advertised schema is larger than the
// schema the route puts on the wire: every tool carries fields its protocol
// strips before sending. The catalog's bytes are therefore an overcharge, which
// a cap between the two readings turns into a refusal of a request that fits.
func schemaLosingCatalog(n int, params func() map[string]any) []ToolDefinition {
	defs := make([]ToolDefinition, n)
	for i := range defs {
		defs[i] = ToolDefinition{
			Name:        "probe_" + string(rune('a'+i%26)) + string(rune('0'+i/26)),
			Description: "a tool that carries fields its protocol strips",
			Parameters:  params(),
		}
	}
	return defs
}

// jsonSchemaSuffix is the schema tail Google rejects: JSON Schema document
// metadata and additionalProperties have no field in its Schema proto, so
// sanitizeGeminiSchema drops them and the wire is smaller than the catalog.
func jsonSchemaSuffix() map[string]any {
	return map[string]any{
		"type":                 "object",
		"$schema":              "https://json-schema.org/draft/2020-12/schema",
		"additionalProperties": false,
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "the file to read",
				"$comment":    "documented for readers of the schema",
			},
		},
		"required": []string{"path"},
	}
}

// topLevelCombinatorSchema is the shape Anthropic rejects at the root of an
// input_schema: the builder strips anyOf/oneOf/allOf entirely, so the rest of
// the schema is what dispatches.
func topLevelCombinatorSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"anyOf": []any{
			map[string]any{"required": []string{"path"}},
			map[string]any{"required": []string{"url"}},
		},
		"properties": map[string]any{
			"path": map[string]any{"type": "string", "description": "the file to read"},
		},
	}
}

// A route that strips fields from a tool schema must be priced by the schema it
// emits, not by the one the caller advertised.
//
// Both builders rewrite the parameter schema before sending it: Google drops the
// JSON-Schema document metadata and additionalProperties its Schema proto has no
// field for, and Anthropic strips a top-level combinator its endpoint rejects.
// The catalog therefore measures more than the request that dispatches, and a
// cap between the two readings refuses a request that fits. The oracle is the
// wire body itself: the price has to be the length of the definitions the
// server received.
func TestThePriceIsTheSchemaTheProtocolEmits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		protocol  string
		schemaKey string
		params    func() map[string]any
	}{
		{
			name:      "google strips schema document metadata",
			protocol:  registry.ProtocolGoogle,
			schemaKey: "parameters",
			params:    jsonSchemaSuffix,
		},
		{
			name:      "anthropic strips a top-level combinator",
			protocol:  registry.ProtocolAnthropic,
			schemaKey: "input_schema",
			params:    topLevelCombinatorSchema,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			defs := schemaLosingCatalog(24, tc.params)
			req := Request{
				Provider:       "emitted-price",
				Model:          "model",
				Messages:       []Message{User("x")},
				Tools:          defs,
				ToolsJSONBytes: ToolsJSONBytes(defs),
			}

			// The emitted list, read from the wire, is what the request costs.
			ample, ampleRes, ampleBodies := emittedPriceRoute(t, 1_000_000, tc.protocol, false)
			if _, err := ample.Complete(context.Background(), req); err != nil {
				t.Fatalf("Complete under an ample cap: %v", err)
			}
			dispatched := ampleBodies()
			if len(dispatched) != 1 {
				t.Fatalf("requests on the wire = %d, want 1", len(dispatched))
			}
			wire := ToolsJSONBytes(wireToolDefs(t, dispatched[0], tc.schemaKey))
			advertised := ToolsJSONBytes(defs)
			if wire >= advertised {
				t.Fatalf("fixture does not distinguish the prices: wire %d bytes, catalog %d: the protocol "+
					"has to strip fields for this case to prove anything", wire, advertised)
			}

			if got := EffectiveToolsJSONBytes(req, ampleRes, false); got != wire {
				t.Fatalf("preflight price = %d bytes, want the wire list's %d (the catalog is %d): the "+
					"builder strips fields from this schema, so the catalog is not what dispatches",
					got, wire, advertised)
			}
			// The local reading a caller sizes the request with is the wire
			// reading.
			wireReq := req
			wireReq.ToolsJSONBytes = wire
			lower := EstimateInputTokensForResolved(ampleRes, wireReq).Tokens
			if got := EstimateInputTokensForRoute(ampleRes, req, false).Tokens; got != lower {
				t.Fatalf("preflight reading = %d input tokens, want the wire list's %d", got, lower)
			}

			// A cap between the catalog's reading and the emitted one: the
			// request fits, so admission must let it through.
			upper := EstimateInputTokensForResolved(ampleRes, req).Tokens
			if upper <= lower {
				t.Fatalf("fixture does not distinguish the readings: wire=%d catalog=%d", lower, upper)
			}
			limit := capBetweenPrices(t, lower, upper)
			c, _, bodies := emittedPriceRoute(t, limit, tc.protocol, false)
			if _, err := c.Complete(context.Background(), req); err != nil {
				if _, budget := errors.AsType[*ContextBudgetError](err); budget {
					t.Fatalf("Complete under a cap of %d refused a request that dispatches %d input tokens: the "+
						"catalog's reading %d prices a schema the wire never carries", limit, lower, upper)
				}
				t.Fatalf("Complete under a cap of %d: %v", limit, err)
			}
			if got := len(bodies()); got != 1 {
				t.Fatalf("requests on the wire = %d, want 1", got)
			}
		})
	}
}

// A route that strips nothing must keep the price it already had.
//
// A schema every field of which survives emission emits the bytes the catalog
// measures, so the price is the catalog's own count. A price that moved for
// every request would show here.
func TestAnUnstrippedSchemaKeepsTheCatalogPrice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		protocol string
	}{
		{"google", registry.ProtocolGoogle},
		{"anthropic", registry.ProtocolAnthropic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			defs := []ToolDefinition{{
				Name:        "read_file",
				Description: "read a file",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string", "description": "the file to read"},
					},
					"required": []string{"path"},
				},
			}}
			advertised := ToolsJSONBytes(defs)
			req := Request{Tools: defs, ToolsJSONBytes: advertised}
			res := registry.Resolved{Instance: "emitted-price", ModelID: "model", WireID: "model"}
			res.Protocol = tc.protocol

			if got := EffectiveToolsJSONBytes(req, res, false); got != advertised {
				t.Fatalf("priced count = %d, want the catalog's %d: this schema survives emission byte for "+
					"byte, so the catalog's count describes the wire", got, advertised)
			}
		})
	}
}

// Pricing a relaxed route must not walk a caller's parameters it does not
// rewrite.
//
// A relaxed Chat or Responses route sends the schema it was handed, so there is
// nothing to compare and nothing to marshal. A walk that follows the map anyway
// takes the process down on a schema that contains itself, and the encoder
// reports a cycle as an error rather than unbounded recursion.
//
// A stack overflow is unrecoverable, so this test cannot catch it: the run dies.
// That is the failure it is written to show, and the fix is what lets the call
// return.
func TestPricingARelaxedRouteDoesNotWalkACyclicCatalog(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		res  registry.Resolved
	}{
		{"chat without strict tools", chatRowOn(false)},
		{"chat with a tool that opts out", chatRowOn(true)},
		{"responses without strict tools", responsesRowOn(false)},
		{"responses with a tool that opts out", responsesRowOn(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tool := ToolDefinition{Name: "cyclic", Strict: new(false)}
			tool.Parameters = selfReferentialSchema()
			req := Request{Tools: []ToolDefinition{tool}}

			// The route leaves this schema alone, so the answer is the catalog's
			// own count: the encoder rejects it, which bills nothing, and no walk
			// of the schema happened to find that out.
			if got := EffectiveToolsJSONBytes(req, tc.res, false); got != 0 {
				t.Fatalf("priced a catalog this route sends unchanged and the encoder rejects at %d bytes, want 0", got)
			}
		})
	}
}

// selfReferentialSchema is a schema whose properties map contains the schema
// itself: legal Go, rejected by the encoder, and unbounded to a walk that does
// not track the containers it has entered.
func selfReferentialSchema() map[string]any {
	schema := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"self"}}
	props := map[string]any{}
	schema["properties"] = props
	props["self"] = schema
	return schema
}

// selfReferentialSliceSchema closes a cycle through a slice rather than a map:
// the element list contains itself. A guard that tracked only maps would still
// follow this one forever.
func selfReferentialSliceSchema() map[string]any {
	items := make([]any, 1)
	items[0] = items
	return map[string]any{"type": "object", "properties": map[string]any{"items": items}}
}

// A Google route rebuilds every tool schema before measuring it, so a catalog
// it cannot encode has to answer with the catalog's own count rather than being
// followed.
//
// The rebuild is the sanitizer that strips the fields Gemini's Schema proto has
// no room for, and it descends into every map and slice it reaches. A schema
// that contains itself therefore has no leaf, and the process dies on a stack
// overflow: unrecoverable, so this test cannot catch it and the run dies
// instead. That is the failure it is written to show, and the cycle check is
// what lets the call return.
func TestPricingAGoogleRouteDoesNotWalkACyclicCatalog(t *testing.T) {
	t.Parallel()
	row := registry.Resolved{Instance: "cyclic-google", ModelID: "model", WireID: "model"}
	row.Protocol = registry.ProtocolGoogle
	for _, tc := range []struct {
		name   string
		schema map[string]any
	}{
		{"map cycle", selfReferentialSchema()},
		{"slice cycle", selfReferentialSliceSchema()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := Request{Tools: []ToolDefinition{{Name: "cyclic", Parameters: tc.schema}}}
			// No wire form to price: the encoder rejects this catalog, so the
			// route's own count is the catalog's, which bills nothing.
			if got := EffectiveToolsJSONBytes(req, row, false); got != 0 {
				t.Fatalf("priced a catalog this route cannot encode at %d bytes, want 0", got)
			}
		})
	}
}

func TestEffectiveToolsJSONBytesCacheSemantics(t *testing.T) {
	t.Parallel()
	defs := schemaLosingCatalog(8, jsonSchemaSuffix)
	catalogBytes := ToolsJSONBytes(defs)

	googleRes := registry.Resolved{Protocol: registry.ProtocolGoogle}
	chatStrict := chatRowOn(true)
	chatRelaxed := chatRowOn(false)
	respStrict := responsesRowOn(true)
	respLite := responsesRowOn(true)
	respLite.Caps.ResponsesLite = new(true)

	stamped := Request{Tools: defs, ToolsJSONBytes: catalogBytes}
	unstamped := Request{Tools: defs}

	wantGoogle := EffectiveToolsJSONBytes(unstamped, googleRes, false)
	wantChatStrict := EffectiveToolsJSONBytes(unstamped, chatStrict, false)
	wantChatRelaxed := EffectiveToolsJSONBytes(unstamped, chatRelaxed, false)
	wantRespStrict := EffectiveToolsJSONBytes(unstamped, respStrict, false)
	wantRespLite := EffectiveToolsJSONBytes(unstamped, respLite, false)

	// Populate and re-read across distinct capability combinations.
	for _, tc := range []struct {
		name string
		res  registry.Resolved
		want int
	}{
		{"google", googleRes, wantGoogle},
		{"chat strict", chatStrict, wantChatStrict},
		{"chat relaxed", chatRelaxed, wantChatRelaxed},
		{"responses strict", respStrict, wantRespStrict},
		{"responses lite", respLite, wantRespLite},
	} {
		if got := EffectiveToolsJSONBytes(stamped, tc.res, false); got != tc.want {
			t.Fatalf("%s first stamped = %d, want %d", tc.name, got, tc.want)
		}
		if got := EffectiveToolsJSONBytes(stamped, tc.res, false); got != tc.want {
			t.Fatalf("%s cached stamped = %d, want %d", tc.name, got, tc.want)
		}
	}

	// Overrides bypass cached emitted counts and bill the catalog directly.
	if got := EffectiveToolsJSONBytes(stamped, googleRes, true); got != catalogBytes {
		t.Fatalf("override = %d, want catalog %d", got, catalogBytes)
	}

	// Tool replacements bypass cached emitted counts.
	replacement := []ToolDefinition{{Name: "only"}}
	replacedReq := stamped
	replacedReq.ProviderOptions = map[string]any{
		registry.ProtocolGoogle: map[string]any{"tools": replacement},
	}
	if got, want := EffectiveToolsJSONBytes(replacedReq, googleRes, false), ToolsJSONBytes(replacement); got != want {
		t.Fatalf("replacement = %d, want %d", got, want)
	}

	// Concurrent lookups and stores over the same stamped catalog remain consistent.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				if got := EffectiveToolsJSONBytes(stamped, googleRes, false); got != wantGoogle {
					t.Errorf("concurrent google = %d, want %d", got, wantGoogle)
				}
				if got := EffectiveToolsJSONBytes(stamped, respStrict, false); got != wantRespStrict {
					t.Errorf("concurrent responses = %d, want %d", got, wantRespStrict)
				}
			}
		})
	}
	wg.Wait()

	// Unstamped calls do not consult the cache, so an in-place mutation is seen immediately.
	mutable := schemaLosingCatalog(1, jsonSchemaSuffix)
	before := EffectiveToolsJSONBytes(Request{Tools: mutable}, googleRes, false)
	mutable[0].Description = "a substantially longer tool description that changes the serialized wire size"
	after := EffectiveToolsJSONBytes(Request{Tools: mutable}, googleRes, false)
	if after <= before {
		t.Fatalf("unstamped mutation not observed: before=%d after=%d", before, after)
	}
}
