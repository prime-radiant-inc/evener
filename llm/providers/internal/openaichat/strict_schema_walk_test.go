package openaichat

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// schemaPosition names one JSON Schema keyword that can hold a subschema, and
// the shape its value takes there.
//
// The walk tables are written down by keyword, and a table written that way is
// only as complete as the person who last edited it: twice now a sibling
// Every schema-bearing keyword and value shape across Draft 7 and Draft 2020-12
// is enumerated here so an unwalked sibling fails directly.
//
// A keyword's shape is named rather than guessed from the value, because
// several keywords admit more than one: items is a schema or a tuple list,
// additionalItems and additionalProperties are a schema or a boolean, and
// dependencies is a schema or a list of property names. The walk skips the
// shape that is not a subschema, and the nonSchema rows assert it survives
// untouched.
type schemaPosition struct {
	keyword string
	shape   positionShape
	value   any
}

type positionShape int

const (
	shapeSchema positionShape = iota
	shapeSchemaList
	shapeSchemaMap
	// shapeNotSchema is a value the keyword admits that is not a subschema.
	// The walk must leave it exactly as advertised.
	shapeNotSchema
)

// schemaBearingPositions covers every keyword that can hold a subschema, in
// every shape it admits. Absent because no draft lets them hold one:
// dependentRequired, required, enum, const, type, and the numeric and string
// bounds.
var schemaBearingPositions = []schemaPosition{
	{"not", shapeSchema, schemaWithEnum()},
	{"items", shapeSchema, schemaWithEnum()},
	{"items", shapeSchemaList, []any{schemaWithEnum()}},
	{"prefixItems", shapeSchemaList, []any{schemaWithEnum()}},
	{"additionalItems", shapeSchema, schemaWithEnum()},
	{"additionalItems", shapeNotSchema, true},
	{"contains", shapeSchema, schemaWithEnum()},
	{"propertyNames", shapeSchema, schemaWithEnum()},
	{"if", shapeSchema, schemaWithEnum()},
	{"then", shapeSchema, schemaWithEnum()},
	{"else", shapeSchema, schemaWithEnum()},
	{"additionalProperties", shapeSchema, schemaWithEnum()},
	{"additionalProperties", shapeNotSchema, true},
	{"unevaluatedProperties", shapeSchema, schemaWithEnum()},
	{"unevaluatedProperties", shapeNotSchema, true},
	{"unevaluatedItems", shapeSchema, schemaWithEnum()},
	{"unevaluatedItems", shapeNotSchema, true},
	{"allOf", shapeSchemaList, []any{schemaWithEnum()}},
	{"anyOf", shapeSchemaList, []any{schemaWithEnum()}},
	{"oneOf", shapeSchemaList, []any{schemaWithEnum()}},
	{"properties", shapeSchemaMap, map[string]any{"p": schemaWithEnum()}},
	{"patternProperties", shapeSchemaMap, map[string]any{"^x-": schemaWithEnum()}},
	{"dependentSchemas", shapeSchemaMap, map[string]any{"p": schemaWithEnum()}},
	{"dependencies", shapeSchemaMap, map[string]any{"p": schemaWithEnum()}},
	{"dependencies", shapeNotSchema, map[string]any{"p": []any{"q"}}},
	{"$defs", shapeSchemaMap, map[string]any{"D": schemaWithEnum()}},
	{"definitions", shapeSchemaMap, map[string]any{"D": schemaWithEnum()}},
}

// schemaWithEnum is the closed value set each position carries: two string
// members and no declared type, which is what the supply has to state.
func schemaWithEnum() map[string]any {
	return map[string]any{"enum": []any{"a", "b"}}
}

// schemaPositionArguments pins the accepted set for the positive keywords:
// stating the type must not narrow the values the keyword admits or widen
// them past the closed set.
var schemaPositionArguments = map[string]struct {
	accepts map[string]any
	rejects map[string]any
}{
	"additionalProperties": {
		accepts: map[string]any{"inner": map[string]any{"x-a": "a"}},
		rejects: map[string]any{"inner": map[string]any{"x-a": "c"}},
	},
	"patternProperties": {
		accepts: map[string]any{"inner": map[string]any{"x-a": "a"}},
		rejects: map[string]any{"inner": map[string]any{"x-a": "c"}},
	},
}

// Every keyword that can hold a subschema is reached by the supply walk, in
// every shape it admits, and every schema inside one gets the type its closed
// value set implies. Iterating the enumeration directly ensures every listed
// keyword is walked.
func TestSupplyDerivedTypesWalksEverySchemaBearingKeyword(t *testing.T) {
	t.Parallel()
	for i, pos := range schemaBearingPositions {
		name := fmt.Sprintf("%s/%d", pos.keyword, i)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			advertised := map[string]any{pos.keyword: pos.value}
			emitted := SupplyDerivedTypes(map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"inner": advertised},
				"required":             []string{"inner"},
			})
			inner := emitted["properties"].(map[string]any)["inner"].(map[string]any)
			switch pos.shape {
			case shapeSchema:
				assertTypedSubschema(t, pos.keyword, inner[pos.keyword])
			case shapeSchemaList:
				list, ok := inner[pos.keyword].([]any)
				if !ok {
					t.Fatalf("%s = %#v, want the advertised list: a refusal keeps the schema shape", pos.keyword, inner[pos.keyword])
				}
				fixtureList, ok := pos.value.([]any)
				if !ok {
					t.Fatalf("fixture %s is not a list: %#v", pos.keyword, pos.value)
				}
				if len(list) != len(fixtureList) {
					t.Fatalf("%s has %d subschemas, want %d: the walk must not drop a position", pos.keyword, len(list), len(fixtureList))
				}
				for j, item := range list {
					assertTypedSubschema(t, fmt.Sprintf("%s[%d]", pos.keyword, j), item)
				}
			case shapeSchemaMap:
				named, ok := inner[pos.keyword].(map[string]any)
				if !ok {
					t.Fatalf("%s = %#v, want the advertised name map", pos.keyword, inner[pos.keyword])
				}
				fixture, ok := pos.value.(map[string]any)
				if !ok {
					t.Fatalf("fixture %s is not a name map: %#v", pos.keyword, pos.value)
				}
				for name := range fixture {
					sub, has := named[name]
					if !has {
						t.Fatalf("%s is missing the advertised key %q: %#v", pos.keyword, name, named)
					}
					if pos.keyword == "dependencies" {
						// The name map carries one schema here and the
						// non-schema row carries the property list, so a
						// []any member is that list rather than a subschema.
						if _, isList := sub.([]any); isList {
							if !reflect.DeepEqual(sub, []any{"q"}) {
								t.Fatalf("dependencies property list = %#v, want the advertised [\"q\"]", sub)
							}
							continue
						}
					}
					assertTypedSubschema(t, fmt.Sprintf("%s[%s]", pos.keyword, name), sub)
				}
			case shapeNotSchema:
				if !reflect.DeepEqual(inner[pos.keyword], pos.value) {
					t.Fatalf("%s = %#v, want the advertised %#v: a value that is not a subschema must reach the provider untouched",
						pos.keyword, inner[pos.keyword], pos.value)
				}
			}
			if args, checked := schemaPositionArguments[pos.keyword]; checked && pos.shape != shapeNotSchema {
				// Stating the type must not change what the keyword accepts.
				if !schemaAccepts(t, emitted, args.accepts) {
					t.Fatalf("the emitted schema rejects an argument set the advertised one accepts: %#v", args.accepts)
				}
				if schemaAccepts(t, emitted, args.rejects) {
					t.Fatalf("the emitted schema accepts an argument set the advertised one rejects: %#v", args.rejects)
				}
			}
		})
	}
}

// assertTypedSubschema fails unless v is a schema carrying the explicit type
// its closed value set implies.
func assertTypedSubschema(t *testing.T, where string, v any) {
	t.Helper()
	sub, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s is not a schema: %#v", where, v)
	}
	if sub["type"] != "string" {
		t.Fatalf("%s holds a typeless closed value set: type = %#v, want \"string\". A provider requiring an explicit type rejects the whole request, and the tool is already sent non-strict", where, sub["type"])
	}
}

// The walk tables and the enumeration are checked against each other in both
// directions. A keyword the enumeration names that no table visits is a
// position the walk never reaches. A keyword a table visits that the
// enumeration does not name is a position nothing checks, which is how the
// last two siblings went missing.
func TestSchemaBearingKeywordsMatchTheWalkTables(t *testing.T) {
	t.Parallel()
	inTable := map[string]bool{}
	for _, list := range [][]string{singleSubschemaKeywords, listSubschemaKeywords, mapSubschemaKeywords} {
		for _, keyword := range list {
			inTable[keyword] = true
		}
	}
	enumerated := map[string]bool{}
	for _, pos := range schemaBearingPositions {
		enumerated[pos.keyword] = true
	}
	for keyword := range enumerated {
		if !inTable[keyword] {
			t.Errorf("%q can hold a subschema but no walk table visits it: a typeless node inside one reaches the provider and costs the request", keyword)
		}
	}
	for keyword := range inTable {
		if !enumerated[keyword] {
			t.Errorf("%q is walked but absent from the enumeration, so nothing checks that its position is still reachable", keyword)
		}
	}
}

// A property named after a keyword must not be read as that keyword. properties
// is a map of names to schemas, so a property called "enum" says nothing about
// its parent's values. Walking the name map as if it were a schema would read
// that name as a keyword and change what the parent accepts.
func TestSupplyDerivedTypesDoesNotReadAPropertyNameAsAKeyword(t *testing.T) {
	t.Parallel()
	emitted := SupplyDerivedTypes(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"enum":   map[string]any{"type": "string"},
			"not":    map[string]any{"type": "string"},
			"items":  map[string]any{"type": "string"},
			"$defs":  map[string]any{"type": "string"},
			"then":   map[string]any{"type": "string"},
			"prefix": map[string]any{"type": "string"},
		},
		"required": []string{"enum", "not", "items", "$defs", "then", "prefix"},
	})
	// The root carries no value set, so no type is invented for it.
	if _, has := emitted["type"]; !has {
		t.Fatal("the root lost its declared type")
	}
	for _, name := range []string{"enum", "not", "items", "$defs", "then", "prefix"} {
		sub, ok := emitted["properties"].(map[string]any)[name].(map[string]any)
		if !ok {
			t.Fatalf("property %q is gone", name)
		}
		if sub["type"] != "string" {
			t.Fatalf("property %q has type %#v, want the declared string", name, sub["type"])
		}
	}
	args := map[string]any{"enum": "e", "not": "n", "items": "i", "$defs": "d", "then": "t", "prefix": "p"}
	if !schemaAccepts(t, emitted, args) {
		t.Fatal("the emitted schema rejects the argument set the advertised one accepts")
	}
}

// A Go builder writes a subschema list as []map[string]any, and the walk only
// accepted []any, so every branch of such a list was skipped: a typeless const
// inside it reached the provider unchanged and cost the whole request.
func TestSupplyDerivedTypesWalksTypedSubschemaLists(t *testing.T) {
	t.Parallel()
	typed := []map[string]any{
		{"const": "fast"},
		{"const": "safe"},
	}
	emitted := SupplyDerivedTypes(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"mode": map[string]any{"anyOf": typed}},
		"required":             []string{"mode"},
	})
	mode := emitted["properties"].(map[string]any)["mode"].(map[string]any)
	branches, ok := mode["anyOf"].([]any)
	if !ok {
		t.Fatalf("emitted anyOf = %T, want the branches preserved as a walkable list", mode["anyOf"])
	}
	if len(branches) != 2 {
		t.Fatalf("emitted anyOf has %d branches, want 2: the walk must not drop a branch", len(branches))
	}
	for i, want := range []string{"fast", "safe"} {
		branch := branches[i].(map[string]any)
		if branch["type"] != "string" {
			t.Fatalf("branch %d type = %#v, want \"string\": a typed subschema list must be walked like a decoded one", i, branch["type"])
		}
		if branch["const"] != want {
			t.Fatalf("branch %d const = %#v, want %q: the accepted values must be preserved", i, branch["const"], want)
		}
	}
	if _, mutated := typed[0]["type"]; mutated {
		t.Fatal("the supply wrote through the caller's slice instead of copying the branch first")
	}
	if !schemaAccepts(t, emitted, map[string]any{"mode": "fast"}) {
		t.Fatal("the emitted schema rejects a branch value the advertised schema accepts")
	}
}

// A recursive schema graph is something a Go caller can build by linking a child
// back to an ancestor through a typed properties map. Before the typed copy arms
// existed that map reached encoding/json, which returned a cycle error. Copying
// it recursively instead would recurse until the stack is gone, which takes the
// process rather than the request.
//
// The cut is asserted three ways, because a guard that is too broad is as wrong
// as none: the call must return, the looping edge must become the empty schema,
// and the sibling subtree that shares a node with a different ancestor must keep
// both of its copies. Only a node containing itself may be cut.
func TestRecursiveSchemaIsCopiedWithoutUnboundedRecursion(t *testing.T) {
	t.Parallel()
	t.Run("self-referential properties", func(t *testing.T) {
		t.Parallel()
		child := map[string]any{"type": "string"}
		props := map[string]any{}
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           props,
			"required":             []string{"self"},
		}
		props["self"] = schema
		child["description"] = "unrelated"
		done := make(chan map[string]any, 1)
		go func() {
			out := SupplyDerivedTypes(schema)
			done <- out
		}()
		select {
		case out := <-done:
			self, ok := out["properties"].(map[string]any)["self"].(map[string]any)
			if !ok {
				t.Fatalf("properties.self = %#v, want a schema", out["properties"].(map[string]any)["self"])
			}
			if len(self) != 0 {
				t.Fatalf("the looping edge = %#v, want the empty schema: the cut must not keep a partially copied cycle", self)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("copying a self-referential schema did not return: the recursion is unbounded")
		}
	})

	t.Run("a shared acyclic subtree keeps both copies", func(t *testing.T) {
		t.Parallel()
		shared := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}, "required": []string{}}
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"left":  shared,
				"right": shared,
			},
			"required": []string{"left", "right"},
		}
		out := SupplyDerivedTypes(schema)
		props := out["properties"].(map[string]any)
		for _, name := range []string{"left", "right"} {
			node, ok := props[name].(map[string]any)
			if !ok || node["type"] != "object" {
				t.Fatalf("properties.%s = %#v, want the shared schema: a node with two parents is not a cycle", name, props[name])
			}
		}
	})
}

// A raw subschema is decoded so the walk can read it, and decoding reads one
// value and stops. A schema object followed by trailing bytes therefore decodes
// cleanly, and normalising it would let the request carry a valid prefix where
// the encoder rejects the tool. The whole value has to be valid JSON before it
// is read; anything else is passed through for the encoder to reject.
func TestMalformedRawSubschemaIsLeftToTheEncoder(t *testing.T) {
	t.Parallel()
	const malformed = `{"enum":["fast","safe"]} trailing`
	child := json.RawMessage(malformed)
	emitted := SupplyDerivedTypes(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"mode": child},
		"required":             []string{"mode"},
	})
	got, ok := emitted["properties"].(map[string]any)["mode"].(json.RawMessage)
	if !ok {
		t.Fatalf("emitted argument = %#v, want the raw value untouched: a malformed subschema must reach the "+
			"encoder as it was advertised so the request is rejected rather than truncated",
			emitted["properties"].(map[string]any)["mode"])
	}
	if string(got) != malformed {
		t.Fatalf("emitted raw value = %q, want %q: the invalid suffix must not be dropped", got, malformed)
	}
}

// A combinator list supplied as json.RawMessage was opaque to the copy, so the
// type walk skipped every branch: a typeless scalar enum inside one reached the
// provider without the explicit type its decoded twin is given, and the request
// failed even with strict disabled. The branches must be decoded and supplied
// like any other, with their values left as advertised.
func TestRawSubschemaListsAreWalkedForDerivedTypes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		anyOf  any
		assert func(t *testing.T, branches []any)
	}{
		{
			name:  "raw anyOf list",
			anyOf: json.RawMessage(`[{"enum":["a","b"]},{"type":"integer"}]`),
			assert: func(t *testing.T, branches []any) {
				t.Helper()
				first, ok := branches[0].(map[string]any)
				if !ok {
					t.Fatalf("branch = %#v, want an object", branches[0])
				}
				if first["type"] != "string" {
					t.Fatalf("branch type = %#v, want string: a raw branch must be walked like a decoded one", first["type"])
				}
				if got := first["enum"]; !reflect.DeepEqual(got, []any{"a", "b"}) {
					t.Fatalf("enum = %#v, want the advertised members", got)
				}
				second, ok := branches[1].(map[string]any)
				if !ok {
					t.Fatalf("branch = %#v, want an object", branches[1])
				}
				if second["type"] != "integer" {
					t.Fatalf("branch type = %#v, want integer: an already-typed branch keeps its type", second["type"])
				}
			},
		},
		{
			name:  "decoded anyOf list",
			anyOf: []any{map[string]any{"enum": []any{"a", "b"}}, map[string]any{"type": "integer"}},
			assert: func(t *testing.T, branches []any) {
				t.Helper()
				first, ok := branches[0].(map[string]any)
				if !ok {
					t.Fatalf("branch = %#v, want an object", branches[0])
				}
				if first["type"] != "string" {
					t.Fatalf("branch type = %#v, want string", first["type"])
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schema := map[string]any{
				"anyOf": tc.anyOf,
			}
			out := SupplyDerivedTypes(schema)
			branches, ok := out["anyOf"].([]any)
			if !ok {
				t.Fatalf("anyOf = %#v, want a walkable list", out["anyOf"])
			}
			tc.assert(t, branches)
		})
	}
}
