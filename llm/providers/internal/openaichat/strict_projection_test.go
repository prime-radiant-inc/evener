package openaichat

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

// A Go caller can spell a JSON null in an enum as a typed nil map. Marshaling
// renders it as null, so the advertised schema accepts null, and the gate
// certifies the schema. The projection must preserve that member: copying a nil
// map into an empty one turns null into {}, and the emitted schema then rejects
// a value the advertised schema accepts.
//
// Both directions are asserted on the same schema: advertised and emitted each
// accept the null member, and each accept the ordinary string members.
func TestProjectionPreservesATypedNilMapInAnEnum(t *testing.T) {
	t.Parallel()
	// Both spellings of a typed nil that marshals as JSON null: the copy has a
	// separate arm for each, so one test per arm is what pins both.
	var nilMap map[string]any
	var nilSlice []any
	for name, nullMember := range map[string]any{"typed nil map": nilMap, "typed nil slice": nilSlice} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			schema := map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"format": map[string]any{
						"type": []any{"string", "null"},
						"enum": []any{"outline", "markdown", nullMember},
					},
				},
				"required": []string{"format"},
			}
			if !StrictExpressible(schema) {
				t.Fatal("a closed fully-required schema must be certifiable")
			}

			null := map[string]any{"format": nil}
			outline := map[string]any{"format": "outline"}
			markdown := map[string]any{"format": "markdown"}
			if !schemaAccepts(t, schema, null) {
				t.Fatal("the advertised schema must accept the null member it declares")
			}

			emitted := StrictifyJSONSchema(schema)
			if !schemaAccepts(t, emitted, null) {
				t.Fatal("the emitted schema rejects the null member the advertised one accepts: the projection changed what it certified")
			}
			for _, args := range []map[string]any{outline, markdown} {
				if !schemaAccepts(t, schema, args) {
					t.Fatalf("the advertised schema rejects %v, one of its own string members", args)
				}
				if !schemaAccepts(t, emitted, args) {
					t.Fatalf("the emitted schema rejects %v, which the advertised schema accepts", args)
				}
			}
		})
	}
}

// A provider enforcing the strict subset requires an explicit type on every
// node, and TestManagerProviderSchemasHaveExplicitTypes records that
// requirement from a live rejection. A closed value set whose members all share
// one scalar type supplies that type without changing the set, so the gate
// certifies it and the projection states it.
//
// The invariant is the accepted set, not the presence of the keyword: for each
// shape below the advertised schema and the emitted one must accept exactly the
// same values. A projection that widened, narrowed or dropped a member would
// fail here even though the type was supplied.
func TestProjectionStatesTheTypeAClosedValueSetImplies(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		closed map[string]any
		accept map[string]any
		reject map[string]any
		want   string
	}{
		{
			name:   "const in a required position",
			closed: map[string]any{"const": "fixed"},
			accept: map[string]any{"payload": "fixed"},
			reject: map[string]any{"payload": "other"},
			want:   "string",
		},
		{
			name:   "enum in a required position",
			closed: map[string]any{"enum": []any{"a", "b"}},
			accept: map[string]any{"payload": "b"},
			reject: map[string]any{"payload": "c"},
			want:   "string",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schema := map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"payload": tc.closed},
				"required":             []string{"payload"},
			}
			if !StrictExpressible(schema) {
				t.Fatal("a closed value set implying one scalar type must be certifiable")
			}
			if !schemaAccepts(t, schema, tc.accept) {
				t.Fatalf("the advertised schema rejects %v, one of its own values", tc.accept)
			}
			if schemaAccepts(t, schema, tc.reject) {
				t.Fatalf("the advertised schema accepts %v, which its value set excludes", tc.reject)
			}

			emitted := StrictifyJSONSchema(schema)
			payload := emitted["properties"].(map[string]any)["payload"].(map[string]any)
			if payload["type"] != tc.want {
				t.Fatalf("the emitted argument has type %#v, want %q: a strict-enforcing provider rejects a node with no explicit type, which fails the whole request", payload["type"], tc.want)
			}
			// Supplying the type must not change the accepted set.
			if !schemaAccepts(t, emitted, tc.accept) {
				t.Fatalf("the emitted schema rejects %v, which the advertised schema accepts", tc.accept)
			}
			if schemaAccepts(t, emitted, tc.reject) {
				t.Fatalf("the emitted schema accepts %v, which the advertised schema rejects", tc.reject)
			}
		})
	}
}

// The rewrite matches only a literal "object" type, so a nullable object is a
// node it never descends into: its properties keep exactly what they advertise.
// The gate still certifies such a node, so the projection has to state the
// derived type inside it — otherwise a strict-enforcing provider rejects the
// whole request over a node two levels below the root.
func TestProjectionStatesDerivedTypesUnderANullableObject(t *testing.T) {
	t.Parallel()
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"payload": map[string]any{
				"type": []any{"object", "null"},
				"properties": map[string]any{
					"mode": map[string]any{"const": "fixed"},
				},
				"required":             []string{"mode"},
				"additionalProperties": false,
			},
		},
		"required": []string{"payload"},
	}
	if !StrictExpressible(schema) {
		t.Fatal("a closed nullable object over a closed value set must be certifiable")
	}

	// The advertised schema accepts both a null payload and a valid nested
	// object, and excludes a mode its value set does not name.
	if !schemaAccepts(t, schema, map[string]any{"payload": nil}) {
		t.Fatal("the advertised schema must accept the null branch it declares")
	}
	nested := map[string]any{"payload": map[string]any{"mode": "fixed"}}
	if !schemaAccepts(t, schema, nested) {
		t.Fatal("the advertised schema rejects the valid nested object")
	}
	if schemaAccepts(t, schema, map[string]any{"payload": map[string]any{"mode": "other"}}) {
		t.Fatal("the advertised schema accepts a mode its value set excludes")
	}

	emitted := StrictifyJSONSchema(schema)
	payload := emitted["properties"].(map[string]any)["payload"].(map[string]any)
	mode := payload["properties"].(map[string]any)["mode"].(map[string]any)
	if mode["type"] != "string" {
		t.Fatalf("the emitted nested argument has type %#v, want \"string\": the rewrite never descends into a nullable object, so the type has to be stated here or the provider rejects the request", mode["type"])
	}
	// Stating the type must leave the nullable object's accepted set alone.
	if !schemaAccepts(t, emitted, map[string]any{"payload": nil}) {
		t.Fatal("the emitted schema rejects the null branch the advertised one accepts")
	}
	if !schemaAccepts(t, emitted, nested) {
		t.Fatal("the emitted schema rejects the valid nested object the advertised one accepts")
	}
	if schemaAccepts(t, emitted, map[string]any{"payload": map[string]any{"mode": "other"}}) {
		t.Fatal("the emitted schema accepts a mode the advertised schema rejects")
	}
}

// A schema StrictExpressible accepts must survive the projection with its
// declared required set intact, so the predicate and the rewrite agree.
func TestStrictExpressibleAgreesWithTheProjection(t *testing.T) {
	t.Parallel()
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"a": map[string]any{"type": "string"}},
		"required":             []string{"a"},
	}
	if !StrictExpressible(schema) {
		t.Fatal("a fully-required closed schema must be expressible")
	}
	projected := StrictifyJSONSchema(schema)
	required, _ := projected["required"].([]string)
	if len(required) != 1 || required[0] != "a" {
		t.Fatalf("projected required = %#v, want exactly the declared [a]", projected["required"])
	}
}

// closedSinglePropertySchema wraps argument as the sole required property of a
// closed, fully-required object: the envelope under which the derived-type
// tests ask what explicit type the schema code states for one argument.
func closedSinglePropertySchema(property string, argument any) map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{property: argument},
		"required":             []string{property},
	}
}

// TestSupplyDerivedTypesStatesTypeForEachValueSet folds the derived-type
// tests that wrap one argument in the same closed object and ask the same
// question: what explicit JSON type does the emitted node state, or does it
// decline when no single type names the value set, without changing what the
// schema accepts.
func TestSupplyDerivedTypesStatesTypeForEachValueSet(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check func(t *testing.T)
	}{
		{
			name: "concrete enum shapes",
			check: func(t *testing.T) {
				// A closed value set reaches this package in two concrete
				// shapes for the same JSON: a Go builder writes []string, and
				// a decoded provider schema yields []any. Both describe the
				// same enum, so the supplied type has to be the same one.
				schemas := map[string]map[string]any{
					"[]any":    {"enum": []any{"fast", "safe"}},
					"[]string": {"enum": []string{"fast", "safe"}},
				}
				for name, argument := range schemas {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", argument))
						mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if mode["type"] != "string" {
							t.Fatalf("emitted argument type = %#v, want \"string\": a provider enforcing the strict subset rejects a typeless node, and both shapes describe the same enum", mode["type"])
						}
						// Stating the type must leave the accepted set alone.
						if !schemaAccepts(t, emitted, map[string]any{"mode": "fast"}) {
							t.Fatal("the emitted schema rejects a member of the advertised set")
						}
						if schemaAccepts(t, emitted, map[string]any{"mode": "slow"}) {
							t.Fatal("the emitted schema accepts a value outside the advertised set")
						}
					})
				}
			},
		},
		{
			name: "every typed enum slice",
			check: func(t *testing.T) {
				// An enum written as a typed Go slice and the same enum
				// written as a decoded []any serialize identically, so they
				// must receive the same explicit type.
				schemas := map[string]map[string]any{
					"[]any":     {"enum": []any{0, 1}},
					"[]int":     {"enum": []int{0, 1}},
					"[]int64":   {"enum": []int64{0, 1}},
					"[]float64": {"enum": []float64{0, 1}},
					"strings":   {"enum": []string{"fast", "safe"}},
					"bools":     {"enum": []bool{true, false}},
				}
				for name, argument := range schemas {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						want := "number"
						if name == "strings" {
							want = "string"
						}
						if name == "bools" {
							want = "boolean"
						}
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", argument))
						mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if mode["type"] != want {
							t.Fatalf("emitted argument type = %#v, want %q: the same JSON enum must not depend on the Go type it was written with", mode["type"], want)
						}
						// The members are untouched.
						if _, has := mode["enum"]; !has {
							t.Fatal("the enum members were dropped")
						}
					})
				}
			},
		},
		{
			name: "typed enum slices decline what they cannot name",
			check: func(t *testing.T) {
				// A heterogeneous typed slice is still not nameable by one
				// type, and a typed slice of containers is not a scalar set.
				// Both must keep declining.
				for name, argument := range map[string]map[string]any{
					"mixed typed": {"enum": []any{"a", 1}},
					"containers":  {"enum": []any{map[string]any{"a": "b"}}},
				} {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", argument))
						mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if _, has := mode["type"]; has {
							t.Fatalf("type = %#v, want none: this set has no single scalar type", mode["type"])
						}
					})
				}
				// A set of nothing but null is different: it names one JSON
				// value, so the type is statable rather than a guess.
				t.Run("nil members name null", func(t *testing.T) {
					t.Parallel()
					emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", map[string]any{"enum": []any{nil}}))
					mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
					if mode["type"] != "null" {
						t.Fatalf("type = %#v, want \"null\": the set names exactly that value", mode["type"])
					}
					if !schemaAccepts(t, emitted, map[string]any{"mode": nil}) {
						t.Fatal("the emitted schema rejects the null member the advertised one accepts")
					}
					if schemaAccepts(t, emitted, map[string]any{"mode": "fast"}) {
						t.Fatal("the emitted schema accepts a value the advertised set excludes")
					}
				})
			},
		},
		{
			name: "JSON an enum encodes",
			check: func(t *testing.T) {
				// A value the encoder renders as JSON need not be a Go slice
				// of the members it renders. json.RawMessage is a []byte, so
				// reading its elements as numbers would state type "number"
				// beside a JSON array of strings and leave a schema accepting
				// nothing the advertised one accepted.
				cases := map[string]struct {
					enum any
					want string
					args string
				}{
					"json.RawMessage array of strings": {
						enum: json.RawMessage(`["fast","safe"]`),
						want: "string",
						args: `{"mode":"fast"}`,
					},
					"json.RawMessage array of numbers": {
						enum: json.RawMessage(`[1,2]`),
						want: "number",
						args: `{"mode":1}`,
					},
				}
				for name, tc := range cases {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", map[string]any{"enum": tc.enum}))
						mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if mode["type"] != tc.want {
							t.Fatalf("emitted argument type = %#v, want %q: the type must describe the JSON the encoder sends, not the Go element type", mode["type"], tc.want)
						}
						var args map[string]any
						if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
							t.Fatalf("build args: %v", err)
						}
						if !schemaAccepts(t, emitted, args) {
							t.Fatalf("the emitted schema rejects %s, a member the advertised enum lists", tc.args)
						}
					})
				}
			},
		},
		{
			name: "typed property maps",
			check: func(t *testing.T) {
				// properties reaches this package either as the decoded
				// map[string]any or as a Go builder's
				// map[string]map[string]any. The walk must reach the
				// children of both, or the same typeless enum is supplied a
				// type on one path and left typeless on the other.
				typed := map[string]map[string]any{
					"mode": {"enum": []string{"fast", "safe"}},
				}
				emitted := SupplyDerivedTypes(map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties":           typed,
					"required":             []string{"mode"},
				})
				props, ok := emitted["properties"].(map[string]any)
				if !ok {
					t.Fatalf("emitted properties = %T, want a map the walk can carry the supplied type in", emitted["properties"])
				}
				mode, ok := props["mode"].(map[string]any)
				if !ok {
					t.Fatalf("emitted argument = %T, want a copied schema", props["mode"])
				}
				if got := mode["type"]; got != "string" {
					t.Fatalf("emitted argument type = %#v, want \"string\": a typed properties map must be walked like a decoded one", got)
				}
				if _, mutated := typed["mode"]["type"]; mutated {
					t.Fatal("the supply wrote through the caller's map instead of copying the child first")
				}
				if !schemaAccepts(t, emitted, map[string]any{"mode": "fast"}) {
					t.Fatal("the emitted schema rejects a member of the advertised set")
				}
				if schemaAccepts(t, emitted, map[string]any{"mode": "slow"}) {
					t.Fatal("the emitted schema accepts a value outside the advertised set")
				}
			},
		},
		{
			name: "named type through its encoder",
			check: func(t *testing.T) {
				// A named integer type that encodes as a string is still a
				// string on the wire, and the type stated beside an enum or
				// const has to describe the members the encoder sends.
				t.Run("enum of a string-encoding named int", func(t *testing.T) {
					t.Parallel()
					emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", map[string]any{"enum": []stringlyInt{stringlyFast, stringlySafe}}))
					mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
					if mode["type"] != "string" {
						t.Fatalf("emitted type = %#v, want \"string\": the type must describe the JSON the encoder sends, not the Go kind", mode["type"])
					}
					if !schemaAccepts(t, emitted, map[string]any{"mode": "fast"}) {
						t.Fatal("the emitted schema rejects a member the advertised enum lists")
					}
					if !schemaAccepts(t, emitted, map[string]any{"mode": "safe"}) {
						t.Fatal("the emitted schema rejects a member the advertised enum lists")
					}
				})
				t.Run("const of a string-encoding named int", func(t *testing.T) {
					t.Parallel()
					emitted := SupplyDerivedTypes(closedSinglePropertySchema("payload", map[string]any{"const": stringlyFast}))
					payload := emitted["properties"].(map[string]any)["payload"].(map[string]any)
					if payload["type"] != "string" {
						t.Fatalf("emitted type = %#v, want \"string\": the same rule decides const and enum", payload["type"])
					}
					if !schemaAccepts(t, emitted, map[string]any{"payload": "fast"}) {
						t.Fatal("the emitted schema rejects the value the advertised const names")
					}
				})
			},
		},
		{
			name: "pointer-receiver encoder per element",
			check: func(t *testing.T) {
				// A named integer type with a pointer-receiver encoder is
				// encoded on the wire through that method when it appears as
				// a slice element. The control is the same set spelled
				// []pointerlyInt: if the type is read from the encoder, the
				// slice of values and the slice of pointers agree.
				for name, enum := range map[string]any{
					"slice of values":   []pointerlyInt{pointerlyFast, pointerlySafe},
					"slice of pointers": []*pointerlyInt{new(pointerlyFast), new(pointerlySafe)},
				} {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", map[string]any{"enum": enum}))
						mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if mode["type"] != "string" {
							t.Fatalf("emitted type = %#v, want \"string\": the encoder sends strings, and it is the encoder that decides", mode["type"])
						}
						// The members are the ones the encoder wrote, so both
						// survive.
						for _, want := range []string{"fast", "safe"} {
							if !schemaAccepts(t, emitted, map[string]any{"mode": want}) {
								t.Fatalf("the emitted schema rejects %q, a member the advertised enum lists", want)
							}
						}
					})
				}
			},
		},
		{
			name: "raw JSON subschema like a decoded one",
			check: func(t *testing.T) {
				// A caller may write a property schema as raw JSON. The walk
				// branches on map[string]any, so a raw child used to be
				// skipped entirely while the decoded spelling of the same
				// schema got the explicit type a provider requires.
				decoded := map[string]any{"enum": []any{"fast", "safe"}}
				for name, child := range map[string]any{
					"decoded":     decoded,
					"raw message": json.RawMessage(`{"enum":["fast","safe"]}`),
				} {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", child))
						mode, ok := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if !ok {
							t.Fatalf("emitted argument = %#v, want a schema: a raw subschema must be read, not passed through", emitted["properties"].(map[string]any)["mode"])
						}
						if mode["type"] != "string" {
							t.Fatalf("emitted type = %#v, want \"string\": the raw and decoded spellings describe the same schema", mode["type"])
						}
						if !schemaAccepts(t, emitted, map[string]any{"mode": "fast"}) {
							t.Fatal("the emitted schema rejects a member the advertised enum lists")
						}
					})
				}
			},
		},
		{
			name: "const by its encoding",
			check: func(t *testing.T) {
				// A const written as a plain string and the same const
				// written as a non-nil *string are the same value on the
				// wire, so both spellings state one type and accept the same
				// value.
				fast := "fast"
				cases := map[string]struct {
					constValue any
					want       string
				}{
					"plain string":        {constValue: "fast", want: "string"},
					"non-nil pointer":     {constValue: &fast, want: "string"},
					"boolean":             {constValue: true, want: "boolean"},
					"integer":             {constValue: 3, want: "number"},
					"string-encoding int": {constValue: stringlyFast, want: "string"},
				}
				for name, tc := range cases {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", map[string]any{"const": tc.constValue}))
						modeSchema := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if modeSchema["type"] != tc.want {
							t.Fatalf("emitted type = %#v, want %q: the type must describe the JSON the encoder sends, not the Go value behind it", modeSchema["type"], tc.want)
						}
						// The accepted set is the same for both spellings:
						// whatever the advertised const names still validates.
						if tc.want == "string" && !schemaAccepts(t, emitted, map[string]any{"mode": "fast"}) {
							t.Fatal("the emitted schema rejects the value the advertised const names")
						}
					})
				}
			},
		},
		{
			name: "const pointer and string",
			check: func(t *testing.T) {
				// The const's own accepted set must survive the encoding: a
				// pointer to a string and the string itself have to admit
				// exactly the same argument.
				fast := "fast"
				for name, constValue := range map[string]any{
					"plain string":    "fast",
					"non-nil pointer": &fast,
				} {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", map[string]any{"const": constValue}))
						if !schemaAccepts(t, emitted, map[string]any{"mode": "fast"}) {
							t.Fatal("the emitted schema rejects the value the advertised const names")
						}
						if schemaAccepts(t, emitted, map[string]any{"mode": "safe"}) {
							t.Fatal("the emitted schema accepts a value the advertised const excludes")
						}
					})
				}
			},
		},
		{
			name: "null-only value set",
			check: func(t *testing.T) {
				// A closed set of nothing but null names one JSON value, so
				// the node was typeless only because the check read the
				// keyword by its value rather than its presence.
				cases := map[string]map[string]any{
					"const null":   {"const": nil},
					"enum of null": {"enum": []any{nil}},
					"const null beside a nullable object": {
						"type":       []any{"object", "null"},
						"properties": map[string]any{},
					},
				}
				for name, argument := range cases {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", argument))
						mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if _, has := mode["type"]; !has {
							t.Fatal("the value set left the node typeless: a provider demanding an explicit type rejects the request")
						}
						if !schemaAccepts(t, emitted, map[string]any{"mode": nil}) {
							t.Fatal("the emitted schema rejects the null the advertised set names")
						}
					})
				}
			},
		},
		{
			name: "mixed null and scalar set",
			check: func(t *testing.T) {
				// A set mixing null with a scalar still names no single type,
				// so it must keep its refusal rather than acquiring one:
				// stating either would reject a member the advertised schema
				// accepts.
				for name, argument := range map[string]map[string]any{
					"enum":                     {"enum": []any{nil, "fast"}},
					"const beside a type list": {"const": nil, "type": []any{"string", "null"}},
				} {
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						emitted := SupplyDerivedTypes(closedSinglePropertySchema("mode", argument))
						mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
						if name == "enum" {
							if _, has := mode["type"]; has {
								t.Fatalf("type = %#v, want none: one type cannot name null and a string", mode["type"])
							}
						}
						// Either spelling must keep accepting the null the
						// caller listed.
						if !schemaAccepts(t, emitted, map[string]any{"mode": nil}) {
							t.Fatal("the emitted schema rejects the null the advertised set accepts")
						}
					})
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.check(t)
		})
	}
}

// const arrived in draft 6. A tool that declares an older dialect and writes
// {"const": "fixed"} accepts every value there, because the keyword asserts
// nothing; stating a type would make the emitted schema reject values the
// advertised schema accepted, which is the one thing the supply must never do.
func TestConstIsOnlyReadInADialectThatAssertsIt(t *testing.T) {
	t.Parallel()
	fixed := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"payload": map[string]any{"const": "fixed"}},
		"required":             []string{"payload"},
	}
	for _, tc := range []struct {
		name      string
		dialect   string
		wantTyped bool
	}{
		{"draft 4", "http://json-schema.org/draft-04/schema#", false},
		{"draft 7", "http://json-schema.org/draft-07/schema#", true},
		{"draft 2020-12", "https://json-schema.org/draft/2020-12/schema", true},
		{"undeclared", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schema := copySchema(fixed).(map[string]any)
			if tc.dialect != "" {
				schema["$schema"] = tc.dialect
			}
			emitted := SupplyDerivedTypes(schema)
			payload := emitted["properties"].(map[string]any)["payload"].(map[string]any)
			_, typed := payload["type"]
			if typed != tc.wantTyped {
				t.Fatalf("type present = %v, want %v under %q: const asserts nothing before draft 6, and stating a type there would reject values the advertised schema accepts", typed, tc.wantTyped, tc.dialect)
			}
			// The members are untouched either way.
			if payload["const"] != "fixed" {
				t.Fatalf("const = %#v, want the advertised value", payload["const"])
			}
			// And every value the advertised schema accepts is still accepted.
			if !schemaAccepts(t, emitted, map[string]any{"payload": "fixed"}) {
				t.Fatal("the emitted schema rejects the value the advertised schema accepts")
			}
		})
	}
}

// A $schema declaration selects the same dialect however the caller spelled it.
//
// The URI reaches this package as a plain string, a json.RawMessage, a *string
// or a named string type, and every one of those encodes to the same JSON
// string. Reading only the plain spelling left the pointer and the named type
// looking undeclared, which selects the modern dialect, and a typeless string
// const then acquired `type: "string"` under a Draft 4 declaration that says
// const asserts nothing. The emitted schema then rejects the number the
// advertised one accepted, so the assertion below is permissive-of-numbers
// rather than a comparison of the declaration.
func TestADialectDeclarationSelectsByItsValueNotItsSpelling(t *testing.T) {
	t.Parallel()
	const draft4 = "http://json-schema.org/draft-04/schema#"
	fixed := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"payload": map[string]any{"const": "fixed"}},
		"required":             []string{"payload"},
	}
	for _, tc := range []struct {
		name string
		decl any
	}{
		{"plain string", draft4},
		{"pointer", new(draft4)},
		{"named string", namedDialect(draft4)},
		{"raw message", json.RawMessage(`"` + draft4 + `"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schema := copySchema(fixed).(map[string]any)
			schema["$schema"] = tc.decl
			emitted := SupplyDerivedTypes(schema)
			payload := emitted["properties"].(map[string]any)["payload"].(map[string]any)
			if _, typed := payload["type"]; typed {
				t.Fatalf("emitted %v under the %s declaration: const asserts nothing before draft 6, so stating "+
					"a type narrows a node the advertised schema leaves open to every value",
					payload["type"], tc.name)
			}
			// The advertised schema accepts a number here because `const` is an
			// annotation under this dialect and the node states no type. The
			// emitted schema has to keep accepting it.
			if !schemaAccepts(t, emitted, map[string]any{"payload": 7}) {
				t.Fatalf("the emitted schema rejects the number the advertised Draft 4 schema accepts under the "+
					"%s declaration", tc.name)
			}
			if !schemaAccepts(t, emitted, map[string]any{"payload": "fixed"}) {
				t.Fatalf("the emitted schema rejects the declared value under the %s declaration", tc.name)
			}
		})
	}
}

// namedDialect is a string type with its own name, which is how a caller can
// carry a declaration without it being a Go string of the plain kind.
type namedDialect string

// enum asserts in every dialect, so it is read regardless of the declaration.
// This is the control for the const test: the dialect question is about the
// keyword, not about the schema.
func TestEnumIsReadInEveryDialect(t *testing.T) {
	t.Parallel()
	for _, dialect := range []string{"", "http://json-schema.org/draft-04/schema#"} {
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           map[string]any{"payload": map[string]any{"enum": []any{"a", "b"}}},
			"required":             []string{"payload"},
		}
		if dialect != "" {
			schema["$schema"] = dialect
		}
		emitted := SupplyDerivedTypes(schema)
		payload := emitted["properties"].(map[string]any)["payload"].(map[string]any)
		if payload["type"] != "string" {
			t.Fatalf("enum under %q has type %#v, want \"string\": enum is an assertion in every dialect", dialect, payload["type"])
		}
	}
}

// $schema may be declared again at an embedded schema resource, and it governs
// the keywords below that node. A const under a draft-4 resource asserts
// nothing: it accepts every value there, so the outer dialect must not state a
// type for it.
func TestSupplyDerivedTypesReadsAnEmbeddedDialect(t *testing.T) {
	t.Parallel()
	const draft4 = "http://json-schema.org/draft-04/schema#"
	// The declaration reaches this package either as a Go string or as the raw
	// JSON a caller wrote. Both spellings are the same URI, so they must select
	// the same dialect: const asserts nothing under draft 4, and stating a type
	// there would reject the numbers and objects the advertised schema accepts.
	for _, tc := range []struct {
		name     string
		embedded any
	}{
		{name: "Go string", embedded: draft4},
		{name: "raw JSON string", embedded: json.RawMessage(`"` + draft4 + `"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			emitted := SupplyDerivedTypes(map[string]any{
				"$schema":              "https://json-schema.org/draft/2020-12/schema",
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"payload": map[string]any{
						"$schema": tc.embedded,
						"const":   "fixed",
					},
				},
				"required": []string{"payload"},
			})
			payload := emitted["properties"].(map[string]any)["payload"].(map[string]any)
			if _, has := payload["type"]; has {
				t.Fatalf("emitted argument type = %#v, want none: const asserts nothing under draft 4, "+
					"so stating a type would reject values the advertised schema accepts", payload["type"])
			}
			if payload["const"] != "fixed" {
				t.Fatalf("emitted const = %#v, want it preserved", payload["const"])
			}
			// The declaration itself is emitted as written, which is what makes
			// the two spellings differ on the wire while agreeing on meaning.
			if !reflect.DeepEqual(payload["$schema"], tc.embedded) {
				t.Fatalf("emitted $schema = %#v, want the advertised value", payload["$schema"])
			}
		})
	}
}

// stringlyInt is a named integer type whose encoder emits a JSON string, the
// shape a builder reaches for when it wants a readable name on the wire. Its Go
// kind says number and its encoder says string, so a classification by kind
// states "number" beside a set of string members and no advertised member
// survives the projection.
type stringlyInt int

const (
	stringlyFast stringlyInt = iota
	stringlySafe
)

func (s stringlyInt) MarshalJSON() ([]byte, error) {
	if s == stringlyFast {
		return []byte(`"fast"`), nil
	}
	return []byte(`"safe"`), nil
}

// A typed nil pointer to a value-receiver encoder is what the request carries
// as JSON null. (*json.RawMessage)(nil) is the shape: the pointer's method set
// includes RawMessage's value-receiver MarshalJSON, so calling the method
// dereferences a nil receiver and panics while building the request. The
// encoder emits null for that same value without calling the method at all.
//
// Both halves are asserted, because either one alone is satisfiable by the
// wrong change: the type must be inferred from the encoded null rather than
// from the pointer, and a set whose only member is null still names no scalar,
// so the supply has to decline it instead of panicking or stating a type.
func TestTypedNilPointerEncoderDoesNotPanicInInference(t *testing.T) {
	t.Parallel()
	var nilRaw *json.RawMessage
	var nilTime *time.Time

	// The panic itself: every entry point that reads a value reaches
	// scalarJSONType, so both are driven here.
	for name, member := range map[string]any{
		"*json.RawMessage": nilRaw,
		"*time.Time":       nilTime,
	} {
		t.Run(name+" declines without panicking", func(t *testing.T) {
			t.Parallel()
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("inference panicked on a typed nil pointer: %v", r)
				}
			}()
			emitted := SupplyDerivedTypes(map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"mode": map[string]any{"enum": []any{member}}},
				"required":             []string{"mode"},
			})
			// A set whose every member is null names exactly that value, so the
			// type is statable: the accepted set is unchanged and the node is no
			// longer typeless for a provider that demands one.
			mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
			if mode["type"] != "null" {
				t.Fatalf("emitted type = %#v for an all-null set, want \"null\"", mode["type"])
			}
			if !schemaAccepts(t, emitted, map[string]any{"mode": nil}) {
				t.Fatal("the emitted schema rejects the null member the advertised one accepts")
			}
		})
	}

	t.Run("a null beside a string leaves the set unnameable", func(t *testing.T) {
		t.Parallel()
		emitted := SupplyDerivedTypes(map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"mode": map[string]any{"enum": []any{"fast", nilRaw}},
			},
			"required": []string{"mode"},
		})
		mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
		if _, has := mode["type"]; has {
			t.Fatalf("emitted type = %#v for a set containing null: one type cannot name null and a string", mode["type"])
		}
	})

	// const reaches scalarJSONType without passing through the enum reader,
	// which is the shape the panic was reported on: a typeless const whose
	// value is a typed nil pointer to a value-receiver encoder.
	//
	// Do not rewrite this as an enum test. enumMembers decodes the whole enum
	// through the request encoder before scalarJSONType sees any member, so a
	// nil pointer arrives there already normalised to null and the test would
	// pass against a scalarJSONType that panics. This subtest is the only one
	// that reaches the bug, and it is separate for that reason.
	for name, member := range map[string]any{
		"*json.RawMessage": nilRaw,
		"*time.Time":       nilTime,
	} {
		t.Run("const of "+name+" declines without panicking", func(t *testing.T) {
			t.Parallel()
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("inference panicked on a typed nil const: %v", r)
				}
			}()
			emitted := SupplyDerivedTypes(map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"mode": map[string]any{"const": member}},
				"required":             []string{"mode"},
			})
			mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
			if mode["type"] != "null" {
				t.Fatalf("emitted type = %#v for a null const, want \"null\"", mode["type"])
			}
			if !schemaAccepts(t, emitted, map[string]any{"mode": nil}) {
				t.Fatal("the emitted schema rejects the null const the advertised one names")
			}
		})
	}
}

// A named integer type with a pointer-receiver encoder is encoded on the wire
// through that method when it appears as a slice element: a slice element is
// addressable, so the encoder reaches *T's method set even though the slice
// holds T values. Reading each element out into an interface and classifying it
// drops the method, states "number" beside a set of strings, and leaves a
// schema that accepts none of its own members.
//
// The control is the same set spelled []pointerlyInt: if the type is read from
// the encoder, the slice of values and the slice of pointers agree.
type pointerlyInt int

const (
	pointerlyFast pointerlyInt = iota
	pointerlySafe
)

func (p *pointerlyInt) MarshalJSON() ([]byte, error) {
	if *p == pointerlyFast {
		return []byte(`"fast"`), nil
	}
	return []byte(`"safe"`), nil
}
