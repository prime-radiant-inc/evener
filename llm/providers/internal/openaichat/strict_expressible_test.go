package openaichat

import (
	"encoding/json"
	"maps"
	"math"
	"slices"
	"testing"
)

// StrictExpressible decides whether a schema may be projected into OpenAI
// strict mode without making a documented-optional argument mandatory. Strict
// mode requires every property of every object to be present and listed in
// required, so only a schema that already does so is expressible.
func TestStrictExpressible(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   map[string]any
		want bool
	}{
		// An object that omits additionalProperties is open: it accepts any
		// keys. Closing it to the declared ones therefore removes calls the
		// advertised schema accepted, so the omission is not certifiable even
		// though the rewrite handles it as written.
		{
			name: "object omits additionalProperties",
			in: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"metadata": map[string]any{"type": "object"},
				},
				"required": []string{"metadata"},
			},
			want: false,
		},
		{
			name: "no properties and explicitly closed",
			in:   map[string]any{"type": "object", "additionalProperties": false},
			want: true,
		},
		// Without that keyword the object is open, so a caller may pass any
		// key and closing it would remove those calls.
		{
			name: "no properties and open",
			in:   map[string]any{"type": "object"},
			want: false,
		},
		{
			name: "every property required",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"a": map[string]any{"type": "string"}},
				"required":             []string{"a"},
			},
			want: true,
		},
		{
			name: "one property left optional",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"a": map[string]any{"type": "string"}, "b": map[string]any{"type": "string"}},
				"required":             []string{"a"},
			},
			want: false,
		},
		{
			name: "no required list at all",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"a": map[string]any{"type": "string"}},
			},
			want: false,
		},
		{
			name: "required as a decoded []any",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"a": map[string]any{"type": "string"}},
				"required":             []any{"a"},
			},
			want: true,
		},
		{
			name: "nested object leaves a property optional",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"inner": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties":           map[string]any{"x": map[string]any{"type": "string"}, "y": map[string]any{"type": "string"}},
						"required":             []string{"x"},
					},
				},
				"required": []string{"inner"},
			},
			want: false,
		},
		{
			name: "array items leave a property optional",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"rows": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"properties":           map[string]any{"id": map[string]any{"type": "integer"}, "note": map[string]any{"type": "string"}},
							"required":             []string{"id"},
						},
					},
				},
				"required": []string{"rows"},
			},
			want: false,
		},
		{
			name: "combinator branch leaves a property optional",
			in: map[string]any{
				"oneOf": []any{
					map[string]any{
						"type":       "object",
						"properties": map[string]any{"a": map[string]any{"type": "string"}, "b": map[string]any{"type": "string"}},
						"required":   []string{"a"},
					},
				},
			},
			want: false,
		},
		{
			name: "nil schema",
			in:   nil,
			want: true,
		},
		// A nullable object spelled as a type list is the shape the
		// rewrite cannot match, so an optional property behind it would
		// reach OpenAI intact while the tool was certified strict.
		{
			name: "nullable object type list leaves a property optional",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"filter": map[string]any{
						"type":                 []string{"object", "null"},
						"additionalProperties": false,
						"properties": map[string]any{
							"tool_name": map[string]any{"type": "string"},
							"status":    map[string]any{"type": "string"},
						},
						"required": []string{"tool_name"},
					},
				},
				"required": []string{"filter"},
			},
			want: false,
		},
		{
			name: "nullable object type list that is already strict-valid",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"filter": map[string]any{
						"type":                 []any{"object", "null"},
						"additionalProperties": false,
						"properties": map[string]any{
							"tool_name": map[string]any{"type": "string"},
						},
						"required": []string{"tool_name"},
					},
				},
				"required": []string{"filter"},
			},
			want: true,
		},
		{
			name: "nullable object type list without additionalProperties false",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"filter": map[string]any{
						"type":       []string{"object", "null"},
						"properties": map[string]any{"a": map[string]any{"type": "string"}},
						"required":   []string{"a"},
					},
				},
				"required": []string{"filter"},
			},
			want: false,
		},
		// Strict mode requires exactly the declared properties: a required name
		// the object never declares makes the projected schema unsatisfiable,
		// and it is illegal in strict mode whether or not the rewrite transforms
		// the node. A closed nullable object is the case that escaped, because
		// the rewrite matches only a literal type string.
		{
			name: "closed nullable object requires a key it does not declare",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"target": map[string]any{
						"type":                 []string{"object", "null"},
						"additionalProperties": false,
						"properties": map[string]any{
							"id": map[string]any{"type": "string"},
						},
						"required": []string{"id", "scope"},
					},
				},
				"required": []string{"target"},
			},
			want: false,
		},
		{
			name: "closed object requires a key it does not declare",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"id": map[string]any{"type": "string"},
				},
				"required": []string{"id", "scope"},
			},
			want: false,
		},
		// A schema that constrains nothing cannot be verified against strict
		// mode: an empty schema admits every JSON value, so an argument
		// declared that way constrains nothing the provider could check.
		{
			name: "closed object with a required unconstrained argument",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{},
				},
				"required": []string{"payload"},
			},
			want: false,
		},
		{
			name: "closed object with a required unconstrained array",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"tags": map[string]any{"type": "array"},
				},
				"required": []string{"tags"},
			},
			want: false,
		},
		// Annotation keywords describe a value without naming the set it
		// belongs to, so a parameter declared with only those accepts exactly
		// what the empty schema accepts. Strict mode rejects a node that states
		// no type and no value constraint, so certifying one loses the whole
		// request rather than one tool's strictness.
		{
			name: "closed object with a required annotation-only argument",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{"description": "Free-form payload"},
				},
				"required": []string{"payload"},
			},
			want: false,
		},
		{
			name: "annotation-only array items",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"tags": map[string]any{
						"type":  "array",
						"items": map[string]any{"description": "A tag"},
					},
				},
				"required": []string{"tags"},
			},
			want: false,
		},
		// A keyword is a constraint only if it can reject some value. Every
		// scalar bound is type-conditional and has an identity form that
		// rejects nothing at all, so its presence on an untyped node proves
		// nothing: {"minLength": 0} admits exactly what {} admits.
		{
			name: "closed object with a required identity-bound argument",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{"minLength": 0},
				},
				"required": []string{"payload"},
			},
			want: false,
		},
		{
			name: "closed object with a required identity minItems argument",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{"minItems": 0},
				},
				"required": []string{"payload"},
			},
			want: false,
		},
		{
			name: "closed object with a required identity uniqueItems argument",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{"uniqueItems": false},
				},
				"required": []string{"payload"},
			},
			want: false,
		},
		{
			name: "closed object with a required empty-pattern argument",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{"pattern": ""},
				},
				"required": []string{"payload"},
			},
			want: false,
		},
		// A closed value set does constrain an untyped node, so these are the
		// keywords that still qualify one.
		// A type list naming both object and array constrains the node two
		// ways, and strict mode needs both to be verifiable. An array side with
		// no items admits any element, so the node is not certifiable even when
		// the object side is fully specified.
		{
			name: "object and array type list without items",
			in: map[string]any{
				"type":                 []any{"object", "array"},
				"additionalProperties": false,
				"properties":           map[string]any{"a": map[string]any{"type": "string"}},
				"required":             []string{"a"},
			},
			want: false,
		},
		{
			name: "closed object with a required enumerated argument",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{"enum": []any{"a", "b"}},
				},
				"required": []string{"payload"},
			},
			want: true,
		},
		{
			name: "closed object with a required const argument",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{"const": "fixed"},
				},
				"required": []string{"payload"},
			},
			want: true,
		},
		{
			name: "nullable array type list leaves items optional",
			in: map[string]any{
				"type":  []string{"array", "null"},
				"items": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}},
			},
			want: false,
		},
		// A $ref into local $defs is never resolved by the rewrite, so the
		// referenced object's optional property survives certification.
		{
			name: "ref into local defs leaves a property optional",
			in: map[string]any{
				"type": "object",
				"$defs": map[string]any{
					"target": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"job":   map[string]any{"type": "string"},
							"limit": map[string]any{"type": "integer"},
						},
						"required": []string{"job"},
					},
				},
				"properties": map[string]any{
					"target": map[string]any{"$ref": "#/$defs/target"},
				},
				"required": []string{"target"},
			},
			want: false,
		},
		{
			name: "a bare ref is not certified",
			in:   map[string]any{"$ref": "#/$defs/row"},
			want: false,
		},
		// An object-shaped node without an object type keeps its own
		// required list, so it is refused rather than assumed.
		{
			name: "properties without an object type",
			in: map[string]any{
				"properties": map[string]any{"a": map[string]any{"type": "string"}, "b": map[string]any{"type": "string"}},
				"required":   []string{"a"},
			},
			want: false,
		},
		{
			name: "fully required node without an object type",
			in: map[string]any{
				"properties": map[string]any{"a": map[string]any{"type": "string"}},
				"required":   []string{"a"},
			},
			want: false,
		},
		// The rewrite stops at a nullable array's type list, so nothing
		// below it is rewritten either. An item object that requires every
		// property but omits additionalProperties: false still reaches the
		// provider as advertised, and strict mode rejects it.
		{
			name: "nullable array items omit additionalProperties false",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"rows": map[string]any{
						"type": []string{"array", "null"},
						"items": map[string]any{
							"type":       "object",
							"properties": map[string]any{"id": map[string]any{"type": "integer"}},
							"required":   []string{"id"},
						},
					},
				},
				"required": []string{"rows"},
			},
			want: false,
		},
		{
			name: "nullable array items are already strict-valid",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"rows": map[string]any{
						"type": []string{"array", "null"},
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"properties":           map[string]any{"id": map[string]any{"type": "integer"}},
							"required":             []string{"id"},
						},
					},
				},
				"required": []string{"rows"},
			},
			want: true,
		},
		// A descendant of a nullable object is equally unreachable.
		{
			name: "nullable object property descendant omits additionalProperties false",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"filter": map[string]any{
						"type":                 []string{"object", "null"},
						"additionalProperties": false,
						"properties": map[string]any{
							"nested": map[string]any{
								"type":       "object",
								"properties": map[string]any{"a": map[string]any{"type": "string"}},
								"required":   []string{"a"},
							},
						},
						"required": []string{"nested"},
					},
				},
				"required": []string{"filter"},
			},
			want: false,
		},
		{
			name: "nullable object property descendant that is already strict-valid",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"filter": map[string]any{
						"type":                 []string{"object", "null"},
						"additionalProperties": false,
						"properties": map[string]any{
							"nested": map[string]any{
								"type":                 "object",
								"additionalProperties": false,
								"properties":           map[string]any{"a": map[string]any{"type": "string"}},
								"required":             []string{"a"},
							},
						},
						"required": []string{"nested"},
					},
				},
				"required": []string{"filter"},
			},
			want: true,
		},
		{
			name: "combinator branch as a typed slice is unreadable",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"a": map[string]any{"type": "string"},
				},
				"required": []string{"a"},
				"oneOf": []map[string]any{
					{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
				},
			},
			want: false,
		},
		// The rewrite sets additionalProperties: false on every object it
		// transforms. An object that explicitly allows other keys — with
		// true, or with a schema for their values — would be narrowed to
		// accepting none of them.
		{
			name: "transformed object allows additional keys with true",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": true,
				"properties":           map[string]any{"a": map[string]any{"type": "string"}},
				"required":             []string{"a"},
			},
			want: false,
		},
		{
			name: "transformed object allows additional keys by value schema",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "string"},
				"properties":           map[string]any{"a": map[string]any{"type": "string"}},
				"required":             []string{"a"},
			},
			want: false,
		},
		{
			name: "nested transformed object allows additional keys by value schema",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"headers": map[string]any{
						"type":                 "object",
						"additionalProperties": map[string]any{"type": "string"},
					},
				},
				"required": []string{"headers"},
			},
			want: false,
		},
		// A property child the walk cannot read is not verified, and the
		// rewrite skips it too, so it must not be certified.
		{
			name: "property child is not a schema map",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"options": []byte(`{"type":"object"}`)},
				"required":             []string{"options"},
			},
			want: false,
		},
		// OpenAI strict mode forbids anyOf at the root parameter object even when
		// every branch is already closed and fully required.
		{
			name: "root-level anyOf is refused even when branches are closed and fully required",
			in: map[string]any{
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
						"properties":           map[string]any{"kind": map[string]any{"type": "string", "enum": []any{"a"}}},
						"required":             []string{"kind"},
					},
					map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties":           map[string]any{"kind": map[string]any{"type": "string", "enum": []any{"b"}}},
						"required":             []string{"kind"},
					},
				},
			},
			want: false,
		},
		// The same closed, fully-required union nested under a property is
		// supported by OpenAI strict mode and preserved identically by projection.
		{
			name: "property-nested anyOf branches already closed and fully required",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"choice": map[string]any{
						"anyOf": []any{
							map[string]any{
								"type":                 "object",
								"additionalProperties": false,
								"properties":           map[string]any{"kind": map[string]any{"type": "string", "enum": []any{"a"}}},
								"required":             []string{"kind"},
							},
							map[string]any{
								"type":                 "object",
								"additionalProperties": false,
								"properties":           map[string]any{"kind": map[string]any{"type": "string", "enum": []any{"b"}}},
								"required":             []string{"kind"},
							},
						},
					},
				},
				"required": []string{"choice"},
			},
			want: true,
		},
		// A type list naming both object and array has two shapes to satisfy,
		// and the node is not transformed, so the array side is never
		// rewritten either. An item object with an optional property still
		// reaches the provider, which strict mode rejects.
		{
			name: "mixed object and array type list leaves an item property optional",
			in: map[string]any{
				"type":                 []string{"object", "array"},
				"additionalProperties": false,
				"properties":           map[string]any{"split": map[string]any{"type": "string"}},
				"required":             []string{"split"},
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"row":  map[string]any{"type": "string"},
						"note": map[string]any{"type": "string"},
					},
					"required": []string{"row"},
				},
			},
			want: false,
		},
		{
			name: "mixed object and array type list whose item object is strict-valid",
			in: map[string]any{
				"type":                 []string{"object", "array"},
				"additionalProperties": false,
				"properties":           map[string]any{"split": map[string]any{"type": "string"}},
				"required":             []string{"split"},
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties":           map[string]any{"row": map[string]any{"type": "string"}},
					"required":             []string{"row"},
				},
			},
			want: true,
		},
		// The rewrite replaces required with exactly the declared property
		// names, so a requirement on a key the node never declares would be
		// dropped rather than projected.
		{
			name: "required names a key the node never declares",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"a": map[string]any{"type": "string"}},
				"required":             []string{"a", "b"},
			},
			want: false,
		},
		// Closing an object to additionalProperties: false leaves it admitting
		// exactly its declared keys, so a minimum above that count cannot be
		// met by any object the projection accepts.
		{
			name: "required labels object needs more keys than it declares",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"labels": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"minProperties":        1,
						"properties":           map[string]any{},
					},
				},
				"required": []string{"labels"},
			},
			want: false,
		},
		// allOf constrains the same object, so a key it requires must remain
		// reachable once the enclosing node is closed. The branch carries no
		// type and no properties, so nothing but this check sees it.
		{
			name: "allOf branch requires a key the closed parent never declares",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"id": map[string]any{"type": "string"}},
				"required":             []string{"id"},
				"allOf": []any{
					map[string]any{"required": []string{"scope"}},
				},
			},
			want: false,
		},
		// The rewrite descends into items only, so a tuple's prefixItems reach
		// the provider as advertised.
		{
			name: "array prefixItems hold an object with an optional property",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"pair": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
						"prefixItems": []any{
							map[string]any{
								"type": "object",
								"properties": map[string]any{
									"a": map[string]any{"type": "string"},
									"b": map[string]any{"type": "string"},
								},
								"required": []string{"a"},
							},
						},
					},
				},
				"required": []string{"pair"},
			},
			want: false,
		},
		// dependentRequired constrains a key the node never declares, so closing
		// the object forbids the very key the dependency requires.
		{
			name: "dependentRequired requires a key the closed object forbids",
			in: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"id": map[string]any{"type": "string"}},
				"required":             []string{"id"},
				"dependentRequired":    map[string]any{"id": []any{"scope"}},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := StrictExpressible(tc.in); got != tc.want {
				t.Fatalf("StrictExpressible(%#v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestReadableKeywordsRejectSomeValue checks the classification against the
// validator rather than against itself. The structural test above reads the
// same table the gate reads, so it would agree with a wrong classification;
// this one asks the schema validator two questions the classification answers.
//
// A keyword classified readableByWalk is claimed to name a value set the walk
// can read. The evidence is that a normal form of it rejects some JSON value:
// an enum of two strings rejects a number, and const rejects everything but its
// own value. Every other keyword can certify nothing, and the identity forms
// below are the evidence — each admits every value, which is exactly why a
// bound like minLength: 0 cannot stand in for a constraint.
func TestReadableKeywordsRejectSomeValue(t *testing.T) {
	t.Parallel()
	probes := []any{0.0, "", true, nil, map[string]any{}, []any{}}
	rejectsSomething := func(argument map[string]any) bool {
		compiled := compileSchema(t, argument)
		for _, probe := range probes {
			if compiled.Validate(probe) != nil {
				return true
			}
		}
		return false
	}

	// A normal form of every certifying keyword must reject a value.
	certifying := map[string]any{
		"enum":  []any{"a", "b"},
		"const": "fixed",
	}
	for keyword, value := range certifying {
		if modeledKeywords[keyword] != readableByWalk {
			t.Fatalf("keyword %q is no longer classified readableByWalk, so nothing should be certified on it alone", keyword)
		}
		if !rejectsSomething(map[string]any{keyword: value}) {
			t.Fatalf("keyword %q is classified readableByWalk but %v accepts every probe: a keyword that rejects nothing cannot certify a node", keyword, value)
		}
	}

	// The identity form of every non-certifying keyword must accept every
	// probe, which is the reason it cannot certify a typeless node.
	identityForm := map[string]any{
		"description": "d", "title": "t", "default": nil, "examples": []any{},
		"format": "unknown-format", "pattern": "", "uniqueItems": false,
		"minLength": 0, "minItems": 0,
	}
	for keyword, value := range identityForm {
		if modeledKeywords[keyword] == readableByWalk {
			t.Fatalf("keyword %q is classified readableByWalk but only an identity form is listed here", keyword)
		}
		if rejectsSomething(map[string]any{keyword: value}) {
			t.Fatalf("keyword %q with value %v rejects a probe, so the identity form is not what this table assumes", keyword, value)
		}
	}

	// A bound applies to one type and leaves every other type admissible, so a
	// probed value of the wrong type proves nothing. Each bound below must be
	// shown to reject a value of its own type, which is what makes it a
	// constraint, and to leave a value of another type admissible, which is why
	// it still cannot certify a typeless node.
	typeConditional := []struct {
		name    string
		schema  map[string]any
		rejects any
		allows  any
	}{
		{"minLength", map[string]any{"minLength": 1}, "", 0.0},
		{"maxLength", map[string]any{"maxLength": 0}, "a", 0.0},
		{"maxItems", map[string]any{"maxItems": 0}, []any{"x"}, ""},
		{"maximum", map[string]any{"maximum": 0.0}, 1.0, ""},
		{"minimum", map[string]any{"minimum": 0.0}, -1.0, ""},
	}
	for _, tc := range typeConditional {
		compiled := compileSchema(t, tc.schema)
		if compiled.Validate(tc.rejects) == nil {
			t.Fatalf("keyword %q accepts %v, but a bound that rejects no value of its own type is an annotation wearing a constraint's clothes", tc.name, tc.rejects)
		}
		if err := compiled.Validate(tc.allows); err != nil {
			t.Fatalf("keyword %q rejects %v, a value of another type: %v", tc.name, tc.allows, err)
		}
	}
}

// A keyword may certify a typeless node only when modeledKeywords classifies it
// readableByWalk. This is the property the predicate is built on, asserted
// through the predicate for every classified keyword, so a new entry in the
// table cannot quietly acquire the power to certify: the test reads the same
// table the gate reads and fails unless the two answers agree.
//
// It is also the regression test for minLength: 0. That keyword is covered —
// the rewrite neither reads nor rewrites it — and it used to certify, which
// sent a schema admitting every JSON value out with strict: true.
func TestOnlyReadableKeywordsCertifyATypelessNode(t *testing.T) {
	t.Parallel()
	// The envelope is closed and fully required, so the only thing deciding the
	// verdict is the argument's own keyword.
	envelope := func(argument map[string]any) map[string]any {
		return map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           map[string]any{"payload": argument},
			"required":             []string{"payload"},
		}
	}
	// Every keyword needs a value the validator can compile. The value does not
	// choose the answer: the classification does.
	probeValue := func(keyword string) any {
		switch keyword {
		case "enum":
			return []any{"a", "b"}
		case "const":
			return "fixed"
		case "properties", "patternProperties", "additionalProperties", "required":
			return map[string]any{}
		case "items", "prefixItems", "allOf", "anyOf", "oneOf":
			return []any{}
		case "type":
			return "string"
		case "uniqueItems":
			return false
		default:
			return 0
		}
	}
	keywords := make([]string, 0, len(modeledKeywords))
	for keyword := range modeledKeywords {
		keywords = append(keywords, keyword)
	}
	slices.Sort(keywords)
	for _, keyword := range keywords {
		// type is the other qualifying path, not a keyword that certifies a
		// typeless node: naming a type makes the node typed. That path is
		// asserted separately below.
		if keyword == "type" {
			continue
		}
		argument := map[string]any{keyword: probeValue(keyword)}
		if _, has := argument["description"]; !has && keyword != "description" {
			argument["description"] = "keeps the node compilable"
		}
		want := modeledKeywords[keyword] == readableByWalk
		if got := StrictExpressible(envelope(argument)); got != want {
			t.Fatalf("keyword %q (coverage %v): StrictExpressible = %v, want %v: only a keyword whose accepted set the walk can read may certify a typeless node",
				keyword, modeledKeywords[keyword], got, want)
		}
	}
	// The typed path still certifies: a supported type constrains the node, so
	// the refusal above is about typeless nodes rather than a blanket refusal.
	if !StrictExpressible(envelope(map[string]any{"type": "string"})) {
		t.Fatal("a node naming a supported type must remain certifiable")
	}
}

// A value set this package cannot name with one type is not certifiable: the
// projection would have to guess the type, and a guess is exactly what the gate
// withholds. Mixed scalars, container values, null and an empty set all take
// that path, and the tool goes out non-strict with the schema it advertised.
func TestMixedValueSetIsNotCertified(t *testing.T) {
	t.Parallel()
	refused := map[string]map[string]any{
		"mixed scalars": {"enum": []any{"a", 1.0}},
		"null member":   {"enum": []any{"a", nil}},
		"container":     {"const": map[string]any{"a": "b"}},
		"empty set":     {"enum": []any{}},
	}
	for name, argument := range refused {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			schema := map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"payload": argument},
				"required":             []string{"payload"},
			}
			if StrictExpressible(schema) {
				t.Fatalf("a value set with no single scalar type must not be certified: %#v", argument)
			}
		})
	}
}

// An object that omits additionalProperties accepts any key, so closing it to
// the declared ones removes calls the tool documents. The gate must refuse it
// and the caller must send the schema it advertised. This is the regression
// test for treating an absent keyword as a closed shape: restoring that
// reading makes the eligibility assertion fail.
func TestOmittedAdditionalPropertiesIsNotCertified(t *testing.T) {
	t.Parallel()
	// The root is explicitly closed and only the nested object omits the
	// keyword, so the refusal has to come from inspecting that child. Leaving
	// the root open would refuse the schema at the top before descending.
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"metadata": map[string]any{
				"type":       "object",
				"properties": map[string]any{"team": map[string]any{"type": "string"}},
				"required":   []string{"team"},
			},
		},
		"required": []string{"metadata"},
	}
	// The nested object declares team and stays open, so the call carries a key
	// it never declared. That is the call closing the object would remove, and
	// it is why the omission is refused rather than rewritten.
	args := map[string]any{"metadata": map[string]any{"team": "x", "slack": "y"}}

	if !schemaAccepts(t, schema, args) {
		t.Fatal("an open object must accept a key it does not declare")
	}
	if StrictExpressible(schema) {
		t.Fatal("a schema whose object omits additionalProperties must not be certified strict")
	}
	// And the projection, which is never built for it, would reject that call.
	// Asserting this keeps the refusal load-bearing rather than conservative.
	projected := StrictifyJSONSchema(schema)
	if schemaAccepts(t, projected, args) {
		t.Fatal("closing this object was expected to reject the key, so the refusal proves nothing")
	}
	// An explicitly closed object is still certifiable: with additionalProperties
	// false at both levels every key any object admits is declared.
	closed := copySchema(schema).(map[string]any)
	closed["additionalProperties"] = false
	closed["properties"].(map[string]any)["metadata"].(map[string]any)["additionalProperties"] = false
	if !StrictExpressible(closed) {
		t.Fatal("an explicitly closed object must remain certifiable")
	}
}

// A property-less branch must not start accepting objects its siblings reject.
// Closing it against the enclosing object's properties would do exactly that:
// the union would widen from "one of the alternatives" to "anything the parent
// allows", and the registry still validates against the original schema, so
// the widened calls would be refused after the model made them.
func TestRefusedBranchKeepsItsExclusion(t *testing.T) {
	t.Parallel()
	// The safe branch admits {mode: "safe", note: "n"}. The second branch
	// declares no properties and closes itself, so it admits only {}, which the
	// parent rejects: the union is the safe branch alone. Giving that branch
	// the parent's properties would make it admit {mode: "fast", note: "n"}.
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"mode": map[string]any{"type": "string"},
			"note": map[string]any{"type": "string"},
		},
		"required": []string{"mode", "note"},
		"anyOf": []any{
			map[string]any{
				"type":       "object",
				"properties": map[string]any{"mode": map[string]any{"const": "safe"}},
				"required":   []string{"mode"},
			},
			map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}},
		},
	}
	if StrictExpressible(schema) {
		t.Fatal("a parent with a property-less branch must not be certified")
	}
	safe := map[string]any{"mode": "safe", "note": "n"}
	fast := map[string]any{"mode": "fast", "note": "n"}
	if !schemaAccepts(t, schema, safe) {
		t.Fatal("the advertised schema rejects the alternative it documents")
	}
	if schemaAccepts(t, schema, fast) {
		t.Fatal("the advertised schema has stopped excluding the undocumented alternative")
	}
}

// Every schema the gate certifies must accept, after projection, the calls its
// original form accepted. The keywords the rewrite does not model are what
// break that, so a schema carrying one is refused and sent as it was
// advertised. The shapes that break it are those where a keyword constrains
// keys the projected object would forbid: a wrapper or a dependency.
func TestRefusedKeywordSchemasKeepTheirAcceptedCalls(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		schema map[string]any
		args   map[string]any
	}{
		{
			name: "untyped wrapper over anyOf",
			schema: map[string]any{
				"required": []string{"scope"},
				"anyOf": []any{
					map[string]any{
						"type":       "object",
						"properties": map[string]any{"id": map[string]any{"type": "string"}},
						"required":   []string{"id"},
					},
					map[string]any{
						"type":       "object",
						"properties": map[string]any{"name": map[string]any{"type": "string"}},
						"required":   []string{"name"},
					},
				},
			},
			args: map[string]any{"scope": "s", "id": "i"},
		},
		{
			name: "dependentRequired",
			schema: map[string]any{
				"type":              "object",
				"properties":        map[string]any{"id": map[string]any{"type": "string"}},
				"required":          []string{"id"},
				"dependentRequired": map[string]any{"id": []any{"scope"}},
			},
			args: map[string]any{"id": "i", "scope": "s"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !schemaAccepts(t, tc.schema, tc.args) {
				t.Fatalf("the advertised schema rejects the call it documents: %v", tc.args)
			}
			if StrictExpressible(tc.schema) {
				t.Fatal("a schema with an unmodeled keyword must not be certified strict")
			}
			// And the projection, which is never built for it, would have
			// rejected that call. Asserting this keeps the reason honest: the
			// refusal is load-bearing, not merely conservative.
			if schemaAccepts(t, StrictifyJSONSchema(tc.schema), tc.args) {
				t.Fatal("the projection was expected to narrow this schema, so the refusal proves nothing")
			}
		})
	}
}

// A schema the gate refuses is sent non-strict with the schema it advertised,
// so every argument it documented still reaches the model unchanged. This is
// what keeps a refused combinator schema usable: the tool loses strict mode,
// not the arguments its branches select between.
func TestRefusedBranchSchemaKeepsItsAdvertisedArguments(t *testing.T) {
	t.Parallel()
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"id":   map[string]any{"type": "string"},
			"name": map[string]any{"type": "string"},
		},
		"required": []string{"id", "name"},
		"anyOf": []any{
			map[string]any{"type": "object", "required": []string{"id"}},
			map[string]any{"type": "object", "required": []string{"name"}},
		},
	}
	if StrictExpressible(schema) {
		t.Fatal("a parent whose property-less branches would collapse or be widened must not be certified")
	}
	// The caller keeps the advertised schema, which still accepts the object
	// its required list demands and still enforces the branch selection.
	args := map[string]any{"id": "a", "name": "b"}
	if !schemaAccepts(t, schema, args) {
		t.Fatal("the advertised schema rejects the object its own required list demands")
	}
}

// items is legal on a node of any type, and a strict-enforcing provider rejects
// a typeless node wherever it sits. A closed, fully required object that also
// carries an items subschema must not be certified unless that subschema is
// itself verifiable; an unverifiable one sends the tool non-strict with its
// advertised schema instead of certifying a node nobody checked.
func TestItemsOnAnObjectNodeIsChecked(t *testing.T) {
	t.Parallel()
	// An items that names a readable type is strict-valid on its own terms, so
	// the object stays certifiable and nothing is lost.
	verifiable := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"a": map[string]any{"type": "string"}},
		"required":             []string{"a"},
		"items":                map[string]any{"type": "string"},
	}
	if !StrictExpressible(verifiable) {
		t.Fatal("an items naming a readable type must not refuse the schema: it is strict-valid where it sits")
	}
	// An empty items constrains nothing, so it cannot be certified.
	emptyItems := copySchema(verifiable).(map[string]any)
	emptyItems["items"] = map[string]any{}
	if StrictExpressible(emptyItems) {
		t.Fatal("an object carrying an empty items subschema must not be certified: the node is typeless and the rewrite never visits it")
	}
	// Neither can one whose subschema is a typeless node.
	typelessItems := copySchema(verifiable).(map[string]any)
	typelessItems["items"] = map[string]any{"description": "free-form"}
	if StrictExpressible(typelessItems) {
		t.Fatal("an object carrying an annotation-only items subschema must not be certified")
	}
}

// properties constrains object instances only, and the rewrite closes only a
// node whose type is the literal "object". On an array node the keyword reaches
// the provider as advertised with its children unwalked, so a child that states
// no type would be sent into a strict-enforcing provider — the same explicit-
// type rejection this gate exists to prevent, reached through the shape it did
// not check.
func TestPropertiesOnANonObjectNodeDeclinesStrict(t *testing.T) {
	t.Parallel()
	arrays := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"tags": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
				// Legal on an array node: it constrains the object instances
				// among the array's elements, not the elements themselves.
				"properties": map[string]any{"label": map[string]any{"description": "untyped"}},
			},
		},
		"required": []string{"tags"},
	}
	if StrictExpressible(arrays) {
		t.Fatal("an array node carrying an unchecked, typeless properties child must not be certified strict")
	}
	// The control: the same array without the stray keyword still certifies,
	// so the refusal is about the unchecked child rather than about arrays.
	clean := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
		"required": []string{"tags"},
	}
	if !StrictExpressible(clean) {
		t.Fatal("an array whose items are typed must still be certifiable")
	}
}

// additionalProperties may hold a schema rather than a boolean, and it is legal
// on a node of any type. The rewrite reads the keyword only to write false on an
// object it closes, so a schema value reaches the provider as advertised: a
// nested object with an optional property behind it is validated by strict
// enforcement and can reject the whole request, while the gate never looked.
//
// This is the same shape as properties on a non-object node one level deeper, so
// it is refused on the same rule: the walk does not skip a schema-bearing
// keyword because the node's declared type suggests it will not be there.
func TestSchemaValuedAdditionalPropertiesIsWalkedOnEveryNode(t *testing.T) {
	t.Parallel()
	// A scalar argument whose additionalProperties holds an object that leaves
	// its own property optional. Nothing about the root is unusual, so only the
	// nested keyword can decide the answer.
	unchecked := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"payload": map[string]any{
				"type": "string",
				"additionalProperties": map[string]any{
					"type":       "object",
					"properties": map[string]any{"label": map[string]any{"type": "string"}},
				},
			},
		},
		"required": []string{"payload"},
	}
	if StrictExpressible(unchecked) {
		t.Fatal("a schema-valued additionalProperties holding an object with an optional property must not be certified strict")
	}

	// The control: the same node with a boolean additionalProperties certifies,
	// so the refusal is about the unchecked subschema and not about the keyword.
	checked := copySchema(unchecked).(map[string]any)
	checked["properties"].(map[string]any)["payload"].(map[string]any)["additionalProperties"] = false
	if !StrictExpressible(checked) {
		t.Fatal("a boolean additionalProperties must still be certifiable")
	}

	// And a schema value that is fully specified certifies too, because the walk
	// read it rather than refusing the keyword outright.
	closed := copySchema(unchecked).(map[string]any)
	closed["properties"].(map[string]any)["payload"].(map[string]any)["additionalProperties"] = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"label": map[string]any{"type": "string"}},
		"required":             []string{"label"},
	}
	if !StrictExpressible(closed) {
		t.Fatal("a schema-valued additionalProperties that is fully specified must be certifiable")
	}
}

// A schema that contains itself has no wire form: the encoder refuses it with a
// cycle error. Eligibility is decided over the caller's own tree, before the
// copy that knows how to cut a looping edge, so following one here exhausts the
// stack and takes the process rather than the request. The gate must answer
// false instead of descending.
//
// The control is the shared-subtree case: the same schema value reachable from
// two properties without a loop is legal Go and must still certify, which is
// why the walk tracks the ancestor path rather than everything it has seen.
func TestCyclicSchemasAreRefusedRatherThanFollowed(t *testing.T) {
	t.Parallel()
	cyclicMap := func() map[string]any {
		root := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           map[string]any{"child": nil},
			"required":             []string{"child"},
		}
		root["properties"].(map[string]any)["child"] = root
		return root
	}
	cyclicSlice := func() map[string]any {
		// A self-referential slice inside a typed properties map: the shape that
		// used to reach encoding/json, which answered with a cycle error.
		branches := []any{nil}
		root := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]map[string]any{
				"child": {
					"anyOf": branches,
				},
			},
			"required": []string{"child"},
		}
		branches[0] = root
		return root
	}
	for _, tc := range []struct {
		name   string
		schema map[string]any
	}{
		{"self-referential map", cyclicMap()},
		{"self-referential slice", cyclicSlice()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Called directly rather than through the request builder, because
			// this is the exported entry point a caller can reach on its own.
			if StrictExpressible(tc.schema) {
				t.Fatal("a schema that contains itself must not be certified strict")
			}
			if !CyclicSchema(tc.schema) {
				t.Fatal("the schema contains itself and must be reported as cyclic")
			}
		})
	}

	// Control: two properties pointing at one acyclic schema. Shared, not
	// cyclic, and refusing it would drop a subtree the caller wrote.
	shared := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"label": map[string]any{"type": "string"}},
		"required":             []string{"label"},
	}
	root := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"a": shared, "b": shared},
		"required":             []string{"a", "b"},
	}
	if CyclicSchema(root) {
		t.Fatal("a schema value reachable twice without a loop is shared, not cyclic")
	}
	if !StrictExpressible(root) {
		t.Fatal("a shared acyclic subtree must still be certifiable")
	}
}

// A slice header is not an identity. A caller can hand a later branch a shorter
// prefix of the same backing array that an earlier branch used in full: same
// start address, fewer elements, so the prefix does not contain the branch that
// points back at it and the schema is acyclic. Keying cycles by address alone
// reported one anyway, and both adapters then rejected the whole request even
// with strict mode off. The key carries the slice length for this reason.
//
// The second half is the one that matters more: a detector that stops detecting
// is worse than a false positive, so the same test pins that a genuine
// self-reference is still refused.
func TestASlicePrefixIsNotACycle(t *testing.T) {
	t.Parallel()
	// One backing array, two views, and both reachable: the root holds the wide
	// list, whose third branch holds the shorter prefix of that same array. The
	// prefix covers branches one and two only, so following it never arrives
	// back at branch three — the graph is acyclic even though wide[0] and
	// prefix[0] are the same address.
	wide := make([]any, 3)
	prefix := wide[:2]
	wide[0] = map[string]any{"type": "string"}
	wide[1] = map[string]any{"type": "integer"}
	wide[2] = map[string]any{"anyOf": prefix}

	root := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]map[string]any{
			"payload": {"anyOf": wide},
		},
		"required": []string{"payload"},
	}
	if CyclicSchema(root) {
		t.Fatal("a prefix view of a wider slice is a shorter container, not a cycle")
	}
	// The copy has to complete with the branches intact: a false cycle would
	// have replaced the prefix with the empty schema.
	copied, ok := copySchema(root).(map[string]any)
	if !ok {
		t.Fatalf("copy = %#v, want the schema copied", copySchema(root))
	}
	payload := copied["properties"].(map[string]any)["payload"].(map[string]any)
	branches, ok := payload["anyOf"].([]any)
	if !ok || len(branches) != 3 {
		t.Fatalf("anyOf = %#v, want all three branches preserved", payload["anyOf"])
	}
	nested, ok := branches[2].(map[string]any)["anyOf"].([]any)
	if !ok || len(nested) != 2 {
		t.Fatalf("nested anyOf = %#v, want the two-element prefix preserved rather than cut as a cycle",
			branches[2].(map[string]any)["anyOf"])
	}

	// The true positive: a slice that really does contain itself through its
	// own element.
	loop := make([]any, 1)
	loop[0] = map[string]any{"anyOf": loop}
	cyclic := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"payload": map[string]any{"anyOf": loop}},
		"required":             []string{"payload"},
	}
	if !CyclicSchema(cyclic) {
		t.Fatal("a slice whose element points back at it is a cycle and must still be detected")
	}
}

// A node whose type is a representation this file cannot read must not be
// certified. The container checks only see an object or an array when the type
// is spelled the way schemaTypeFlags reads it, so a json.RawMessage encoding
// "object" slipped past both: the shape checks found no object, the presence of
// the type key alone satisfied the constraint check, and the tool reached the
// provider as an open object under strict enforcement.
//
// The fixture is a node that carries nothing but its type. That is the shape the
// defect needs: a node with a properties map would be refused by the check that
// keeps properties off a non-object node, and the test would then pass without
// this rule doing any work.
func TestATypeTheWalkCannotReadIsNotCertified(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		child         map[string]any
		wantCertified bool
	}{
		{
			name:          "raw JSON object type",
			child:         map[string]any{"type": json.RawMessage(`"object"`)},
			wantCertified: false,
		},
		{
			name:          "raw JSON type list",
			child:         map[string]any{"type": json.RawMessage(`["object","null"]`)},
			wantCertified: false,
		},
		{name: "a number", child: map[string]any{"type": 42}, wantCertified: false},
		{
			name:          "a list with a non-string member",
			child:         map[string]any{"type": []any{"object", 7}},
			wantCertified: false,
		},
		// The control: the same node with a type the walk does read. It has to
		// be closed to be certifiable, so this one carries the object keywords —
		// the refusal above is about the unreadable type, not about a node that
		// constrains nothing.
		{
			name: "a decoded object type",
			child: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{},
			},
			wantCertified: true,
		},
		{
			name: "a string type list",
			child: map[string]any{
				"type":                 []string{"object"},
				"additionalProperties": false,
				"required":             []string{},
			},
			wantCertified: true,
		},
		{
			name: "a decoded type list",
			child: map[string]any{
				"type":                 []any{"object"},
				"additionalProperties": false,
				"required":             []string{},
			},
			wantCertified: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The child carries a type and nothing else where the type is
			// unreadable, which is the shape the defect needs: a child that also
			// carried a properties map would be refused by the rule keeping
			// properties off a non-object node, and this test would then pass
			// without the readability rule doing any work.
			if got := StrictExpressible(tc.child); got != tc.wantCertified {
				t.Fatalf("StrictExpressible(%#v) = %v, want %v", tc.child, got, tc.wantCertified)
			}
			root := map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"payload": tc.child},
				"required":             []string{"payload"},
			}
			if got := StrictExpressible(root); got != tc.wantCertified {
				t.Fatalf("StrictExpressible(root holding %#v) = %v, want %v", tc.child, got, tc.wantCertified)
			}
		})
	}
}

// A closed, fully-required schema must get the same strict decision whichever
// Go spelling its caller chose for properties. map[string]map[string]any and
// map[string]any serialize identically, and the projection normalizes the
// typed one, so certifying only the second would make the wire depend on the
// caller's Go type rather than on the schema.
func TestFullyRequiredSchemaIsCertifiedInEitherPropertyMapSpelling(t *testing.T) {
	t.Parallel()
	declared := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"file_path"},
	}
	decoded := map[string]any{"file_path": map[string]any{"type": "string"}}
	typed := map[string]map[string]any{"file_path": {"type": "string"}}

	for _, tc := range []struct {
		name  string
		props any
	}{
		{"decoded", decoded},
		{"typed", typed},
	} {
		name, props := tc.name, tc.props
		schema := make(map[string]any, len(declared)+1)
		maps.Copy(schema, declared)
		schema["properties"] = props
		if !StrictExpressible(schema) {
			t.Fatalf("%s spelling: StrictExpressible = false, want true: every property is declared and required, so the projection is lossless", name)
		}
		// The projection must agree, or certification would promise something
		// the wire does not deliver.
		projected := StrictifyJSONSchema(schema)
		gotRequired, _ := projected["required"].([]string)
		if len(gotRequired) != 1 || gotRequired[0] != "file_path" {
			t.Fatalf("%s spelling: projected required = %#v, want [file_path]", name, projected["required"])
		}
		if projected["additionalProperties"] != false {
			t.Fatalf("%s spelling: projected additionalProperties = %#v, want false", name, projected["additionalProperties"])
		}
	}
}

func TestCyclicSchemaDeepPromotionAndDerivedScalarFastPaths(t *testing.T) {
	t.Parallel()

	// Build a chain deeper than the stack-slice ancestor bound to exercise map promotion.
	buildDeepChain := func(depth int) (root, leaf map[string]any) {
		root = map[string]any{"type": "object", "properties": map[string]any{}}
		cur := root
		for range depth {
			next := map[string]any{"type": "object", "properties": map[string]any{}}
			cur["properties"] = map[string]any{"child": next}
			cur = next
		}
		return root, cur
	}
	acyclicRoot, _ := buildDeepChain(24)
	if CyclicSchema(acyclicRoot) {
		t.Fatal("deep acyclic chain misreported as cyclic")
	}
	cyclicRoot, cyclicLeaf := buildDeepChain(24)
	cyclicLeaf["properties"] = map[string]any{"back": cyclicRoot}
	if !CyclicSchema(cyclicRoot) {
		t.Fatal("deep cyclic chain missed")
	}

	// Fast enum/const paths must agree with the JSON-encoding fallback.
	for _, tc := range []struct {
		name     string
		schema   map[string]any
		wantType string
		wantOK   bool
	}{
		{"null only enum", map[string]any{"enum": []any{nil}}, "null", true},
		{"null then string enum", map[string]any{"enum": []any{nil, "a"}}, "", false},
		{"string then null enum", map[string]any{"enum": []any{"a", nil}}, "", false},
		{"string enum", map[string]any{"enum": []any{"a", "b"}}, "string", true},
		{"typed string enum", map[string]any{"enum": []string{"a", "b"}}, "string", true},
		{"mixed number enum", map[string]any{"enum": []any{1, 2.5}}, "number", true},
		{"string and number enum", map[string]any{"enum": []any{"a", 1}}, "", false},
		{"empty enum", map[string]any{"enum": []any{}}, "", false},
		{"float64 enum with NaN", map[string]any{"enum": []float64{1, math.NaN()}}, "", false},
		{"const null", map[string]any{"const": nil}, "null", true},
		{"const string", map[string]any{"const": "fixed"}, "string", true},
		{"const int", map[string]any{"const": 42}, "number", true},
		{"const bool", map[string]any{"const": true}, "boolean", true},
		{"const NaN", map[string]any{"const": math.NaN()}, "", false},
		{"const bad json.Number", map[string]any{"const": json.Number("not-a-number")}, "", false},
		{"const NaN json.Number", map[string]any{"const": json.Number("NaN")}, "", false},
		{"const Inf json.Number", map[string]any{"const": json.Number("Inf")}, "", false},
		{"const plus json.Number", map[string]any{"const": json.Number("+1")}, "", false},
		{"const underscore json.Number", map[string]any{"const": json.Number("1_000")}, "", false},
		{"enum bad json.Number", map[string]any{"enum": []any{json.Number("bad")}}, "", false},
		{"enum NaN json.Number", map[string]any{"enum": []any{json.Number("NaN")}}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := derivedScalarType(tc.schema, dialectConst)
			if ok != tc.wantOK || got != tc.wantType {
				t.Fatalf("derivedScalarType(%#v) = (%q, %v), want (%q, %v)", tc.schema, got, ok, tc.wantType, tc.wantOK)
			}
		})
	}
}
