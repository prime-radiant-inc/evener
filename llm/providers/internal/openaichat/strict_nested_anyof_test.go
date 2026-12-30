package openaichat

import (
	"testing"
)

// A required string field whose alternatives are typed string enums is a
// supported shape: every branch names its own type, the projection leaves the
// branches' constraints intact, and the union keeps the accepted set it
// advertised. The gate refused every nested anyOf before reading it, which sent
// the tool non-strict and cost enforcement the schema could carry — the one
// direction this gate must not get wrong, because refusing a schema it can
// certify makes the fix cost more than the bug.
func TestNestedAnyOfOfTypedScalarBranchesIsCertified(t *testing.T) {
	t.Parallel()
	t.Run("string enum branches emit enclosing type", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"mode": map[string]any{
					"anyOf": []any{
						map[string]any{"enum": []any{"fast", "safe"}},
						map[string]any{"enum": []any{"careful"}},
					},
				},
			},
			"required": []string{"mode"},
		}
		if !StrictExpressible(schema) {
			t.Fatal("a union of typed string-enum branches was refused: its accepted set survives the projection")
		}
		projected := StrictifyJSONSchema(schema)
		projectedMode := projected["properties"].(map[string]any)["mode"].(map[string]any)
		if projectedMode["type"] != "string" {
			t.Fatalf("projected enclosing mode.type = %#v, want \"string\": every branch guarantees string", projectedMode["type"])
		}
		nonStrict := SupplyDerivedTypes(schema)
		nonStrictMode := nonStrict["properties"].(map[string]any)["mode"].(map[string]any)
		if nonStrictMode["type"] != "string" {
			t.Fatalf("non-strict enclosing mode.type = %#v, want \"string\": every branch guarantees string", nonStrictMode["type"])
		}
		// The accepted set is unchanged: a member of either branch still validates,
		// and a value neither branch lists does not.
		for _, accepted := range []string{"fast", "safe", "careful"} {
			if !schemaAccepts(t, projected, map[string]any{"mode": accepted}) {
				t.Fatalf("the projected schema rejects %q, a member its branches accept", accepted)
			}
			if !schemaAccepts(t, nonStrict, map[string]any{"mode": accepted}) {
				t.Fatalf("the non-strict schema rejects %q, a member its branches accept", accepted)
			}
		}
		if schemaAccepts(t, projected, map[string]any{"mode": "reckless"}) {
			t.Fatal("the projected schema accepts a value neither branch lists")
		}
	})

	t.Run("enclosing scalar type across union variants", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			schema   map[string]any
			wantType any // nil means type must stay absent
			accepts  []map[string]any
			rejects  []map[string]any
		}{
			{
				name: "oneOf of string enum and const",
				schema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"oneOf": []any{
								map[string]any{"enum": []any{"fast", "safe"}},
								map[string]any{"const": "careful"},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: "string",
				accepts:  []map[string]any{{"mode": "fast"}, {"mode": "careful"}},
				rejects:  []map[string]any{{"mode": "other"}, {"mode": 1}},
			},
			{
				name: "nested anyOf of string branches",
				schema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"anyOf": []any{
								map[string]any{
									"anyOf": []any{
										map[string]any{"const": "a"},
										map[string]any{"enum": []any{"b"}},
									},
								},
								map[string]any{"type": "string", "minLength": 2},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: "string",
				accepts:  []map[string]any{{"mode": "a"}, {"mode": "b"}, {"mode": "long"}},
				rejects:  []map[string]any{{"mode": "x"}, {"mode": 1}},
			},
			{
				name: "integer and number widen to number",
				schema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"anyOf": []any{
								map[string]any{"type": "integer", "minimum": 10},
								map[string]any{"enum": []any{0.5, 1.5}},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: "number",
				accepts:  []map[string]any{{"mode": 10}, {"mode": 0.5}},
				rejects:  []map[string]any{{"mode": "10"}},
			},
			{
				name: "mixed scalar types stay typeless",
				schema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"anyOf": []any{
								map[string]any{"enum": []any{"fast"}},
								map[string]any{"type": "null"},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: nil,
				accepts:  []map[string]any{{"mode": "fast"}, {"mode": nil}},
				rejects:  []map[string]any{{"mode": 1}},
			},
			{
				name: "all-array branches stay typeless on enclosing node",
				schema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"anyOf": []any{
								map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: nil,
				accepts:  []map[string]any{{"mode": []any{"a"}}, {"mode": []any{1}}},
				rejects:  []map[string]any{{"mode": "a"}},
			},
			{
				name: "draft-04 const branch prevents enclosing type",
				schema: map[string]any{
					"$schema":              "http://json-schema.org/draft-04/schema#",
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"anyOf": []any{
								map[string]any{"enum": []any{"fast"}},
								map[string]any{"const": "safe"},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: nil,
			},
			{
				name: "draft-07 ref branch with sibling type does not narrow enclosing union",
				schema: map[string]any{
					"$schema": "http://json-schema.org/draft-07/schema#",
					"definitions": map[string]any{
						"num": map[string]any{"type": "number"},
					},
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"anyOf": []any{
								map[string]any{"type": "integer"},
								map[string]any{"$ref": "#/definitions/num", "type": "integer"},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: nil,
				accepts:  []map[string]any{{"mode": 1}, {"mode": 1.5}},
				rejects:  []map[string]any{{"mode": "1.5"}},
			},
			{
				name: "draft-07 ref branch with sibling const does not type ref or enclosing union",
				schema: map[string]any{
					"$schema": "http://json-schema.org/draft-07/schema#",
					"definitions": map[string]any{
						"num": map[string]any{"type": "number"},
					},
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"anyOf": []any{
								map[string]any{"type": "integer"},
								map[string]any{"$ref": "#/definitions/num", "const": 1},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: nil,
				accepts:  []map[string]any{{"mode": 1}, {"mode": 1.5}},
				rejects:  []map[string]any{{"mode": "1.5"}},
			},
			{
				name: "standalone ref node with sibling const does not acquire derived type",
				schema: map[string]any{
					"$schema": "http://json-schema.org/draft-07/schema#",
					"definitions": map[string]any{
						"num": map[string]any{"type": "number"},
					},
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"$ref":  "#/definitions/num",
							"const": "ignored",
						},
					},
					"required": []string{"mode"},
				},
				wantType: nil,
				accepts:  []map[string]any{{"mode": 1.5}},
				rejects:  []map[string]any{{"mode": "ignored"}},
			},
			{
				name: "undeclared dialect ref branch with sibling type skips union inference",
				schema: map[string]any{
					"$defs": map[string]any{
						"num": map[string]any{"type": "number"},
					},
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"mode": map[string]any{
							"anyOf": []any{
								map[string]any{"type": "integer"},
								map[string]any{"$ref": "#/$defs/num", "type": "integer"},
							},
						},
					},
					"required": []string{"mode"},
				},
				wantType: nil,
				accepts:  []map[string]any{{"mode": 1}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				for _, a := range tc.accepts {
					if !schemaAccepts(t, tc.schema, a) {
						t.Fatalf("advertised schema rejected %#v", a)
					}
				}
				emitted := SupplyDerivedTypes(tc.schema)
				mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
				gotType, hasType := mode["type"]
				if tc.wantType == nil {
					if hasType {
						t.Fatalf("enclosing type = %#v, want absent", gotType)
					}
				} else if gotType != tc.wantType {
					t.Fatalf("enclosing type = %#v, want %#v", gotType, tc.wantType)
				}
				for _, a := range tc.accepts {
					if !schemaAccepts(t, emitted, a) {
						t.Fatalf("emitted schema rejected %#v", a)
					}
				}
				for _, r := range tc.rejects {
					if schemaAccepts(t, emitted, r) {
						t.Fatalf("emitted schema accepted %#v", r)
					}
				}
			})
		}
	})

	t.Run("nested anyOf with typed array alternative is certified", func(t *testing.T) {
		t.Parallel()
		unionWithArray := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"targets": map[string]any{
					"anyOf": []any{
						map[string]any{"type": "string"},
						map[string]any{
							"type":  "array",
							"items": map[string]any{"type": "string"},
						},
					},
				},
			},
			"required": []string{"targets"},
		}
		if !StrictExpressible(unionWithArray) {
			t.Fatal("nested anyOf with a fully typed array alternative was refused: projection preserves every branch")
		}
		projectedUnion := StrictifyJSONSchema(unionWithArray)
		if !schemaAccepts(t, projectedUnion, map[string]any{"targets": "main"}) {
			t.Fatal("projected schema rejected scalar branch")
		}
		if !schemaAccepts(t, projectedUnion, map[string]any{"targets": []any{"main", "backup"}}) {
			t.Fatal("projected schema rejected array branch")
		}
		if schemaAccepts(t, projectedUnion, map[string]any{"targets": []any{1, 2}}) {
			t.Fatal("projected schema accepted non-string array elements")
		}
		if schemaAccepts(t, projectedUnion, map[string]any{"targets": 123}) {
			t.Fatal("projected schema accepted integer outside both branches")
		}
	})

	t.Run("nested anyOf of closed object branches is certified", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			schema  map[string]any
			accepts []map[string]any
			rejects []map[string]any
		}{
			{
				name: "property object with closed anyOf enum branches",
				schema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"choice": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"properties": map[string]any{
								"kind": map[string]any{"type": "string"},
							},
							"required": []string{"kind"},
							"anyOf": []any{
								map[string]any{
									"type":                 "object",
									"additionalProperties": false,
									"properties": map[string]any{
										"kind": map[string]any{"type": "string", "enum": []any{"alpha"}},
									},
									"required": []string{"kind"},
								},
								map[string]any{
									"type":                 "object",
									"additionalProperties": false,
									"properties": map[string]any{
										"kind": map[string]any{"type": "string", "enum": []any{"beta"}},
									},
									"required": []string{"kind"},
								},
							},
						},
					},
					"required": []string{"choice"},
				},
				accepts: []map[string]any{
					{"choice": map[string]any{"kind": "alpha"}},
					{"choice": map[string]any{"kind": "beta"}},
				},
				rejects: []map[string]any{
					{"choice": map[string]any{"kind": "gamma"}},
					{"choice": map[string]any{"kind": "alpha", "extra": true}},
				},
			},
			{
				name: "property with closed discriminated-union object branches",
				schema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"action": map[string]any{
							"anyOf": []map[string]any{
								{
									"type":                 "object",
									"additionalProperties": false,
									"properties": map[string]any{
										"kind":     map[string]any{"const": "click"},
										"selector": map[string]any{"type": "string"},
									},
									"required": []string{"kind", "selector"},
								},
								{
									"type":                 "object",
									"additionalProperties": false,
									"properties": map[string]any{
										"kind": map[string]any{"const": "wait"},
										"ms":   map[string]any{"type": "integer"},
									},
									"required": []string{"kind", "ms"},
								},
							},
						},
					},
					"required": []string{"action"},
				},
				accepts: []map[string]any{
					{"action": map[string]any{"kind": "click", "selector": "#go"}},
					{"action": map[string]any{"kind": "wait", "ms": 100}},
				},
				rejects: []map[string]any{
					{"action": map[string]any{"kind": "click"}},
					{"action": map[string]any{"kind": "wait", "ms": 100, "extra": true}},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if !StrictExpressible(tc.schema) {
					t.Fatal("nested union of closed, fully-required object branches was refused")
				}
				projected := StrictifyJSONSchema(tc.schema)
				for _, valid := range tc.accepts {
					if !schemaAccepts(t, projected, valid) {
						t.Fatalf("projected schema rejected %#v", valid)
					}
				}
				for _, invalid := range tc.rejects {
					if schemaAccepts(t, projected, invalid) {
						t.Fatalf("projected schema accepted %#v", invalid)
					}
				}
			})
		}
	})
}

// A union with one branch the projection would narrow, or that the walk cannot
// read, must stay refused. The union sits under a property of a closed root: a
// root anyOf is refused before its branches are read.
func TestNestedAnyOfWithAnObjectBranchIsStillRefused(t *testing.T) {
	t.Parallel()
	nested := func(choice map[string]any) map[string]any {
		return map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           map[string]any{"choice": choice},
			"required":             []string{"choice"},
		}
	}
	id := map[string]any{"id": map[string]any{"type": "string"}}
	closedBranch := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           id,
		"required":             []string{"id"},
	}
	if !StrictExpressible(nested(map[string]any{"anyOf": []any{closedBranch}})) {
		t.Fatal("a union of closed, fully required branches was refused")
	}

	cases := map[string]map[string]any{
		"open object branch": {"anyOf": []any{
			closedBranch,
			map[string]any{"type": "object", "properties": id, "required": []string{"id"}},
		}},
		"closed object branch with optional property": {"anyOf": []any{
			closedBranch,
			map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"id":   map[string]any{"type": "string"},
					"note": map[string]any{"type": "string"},
				},
				"required": []string{"id"},
			},
		}},
		"closed object branch requires a key it does not declare": {"anyOf": []any{
			closedBranch,
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"}},
		}},
		// The value set would certify the branch if it declared no properties.
		"branch with properties and no type": {"anyOf": []any{
			closedBranch,
			map[string]any{"enum": []any{"fast"}, "properties": id},
		}},
		"open object and array type list branch": {"anyOf": []any{
			closedBranch,
			map[string]any{"type": []string{"object", "array"}, "items": map[string]any{"type": "string"}, "properties": id, "required": []string{"id"}},
		}},
		"branch that is not a schema map": {"anyOf": []any{closedBranch, []byte(`{"type":"object"}`)}},
		"nil branch":                      {"anyOf": []any{closedBranch, nil}},
		"nil branch map":                  {"anyOf": []map[string]any{closedBranch, nil}},
		"oneOf is not read this way":      {"type": "string", "oneOf": []any{map[string]any{"type": "string", "enum": []any{"fast"}}}},
	}
	for name, choice := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if StrictExpressible(nested(choice)) {
				t.Fatal("a union with a branch the projection would narrow was certified")
			}
		})
	}
}
