package schemagen

import (
	"math"
	"reflect"
	"testing"

	"pgregory.net/rapid"
)

// Fixtures mirror the shapes evener's real tool schemas use (definitions.go):
// a closed object with required+optional scalars, an enum, a nullable union
// type written as []string, a nested closed object, and an open
// additionalProperties:true pass-through.
var fixtures = map[string]map[string]any{
	"read_file_like": {
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"file_path": map[string]any{"type": "string"},
			"offset":    map[string]any{"type": "integer"},
			"limit":     map[string]any{"type": "integer"},
		},
		"required": []string{"file_path"},
	},
	"enum_and_union": {
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"operation":            map[string]any{"type": "string", "enum": []string{"create", "clear"}},
			"progress_interval_ms": map[string]any{"type": []string{"integer", "null"}},
			"events":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
		"required": []string{"operation"},
	},
	"nested_closed": {
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"event_filter": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"tool_name": map[string]any{"type": "string"},
					"status":    map[string]any{"type": "string", "enum": []any{"ok", "error"}},
				},
			},
		},
	},
	"open_passthrough": {
		"type":                 "object",
		"additionalProperties": true,
		"properties": map[string]any{
			"task": map[string]any{"type": "string"},
		},
		"required": []string{"task"},
	},
	// Mirrors job_list.limit: an integer with a maximum bound (the constraint the
	// real validator caught when schemagen first ignored it).
	"bounded_int": {
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"limit": map[string]any{"type": "integer", "maximum": 100, "minimum": 1},
		},
	},
	// Mirrors ask_user.questions: a required array with both minItems and
	// maxItems (the constraint TestToolArgsSchemaFuzz caught when schemagen's
	// array generator first ignored bounds entirely, drawing a length in [0,4]
	// regardless of what the schema declared).
	"bounded_array": {
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"questions": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": 4,
				"items":    map[string]any{"type": "string"},
			},
		},
		"required": []string{"questions"},
	},
	// A generic bounded string: the constraint TestToolArgsSchemaFuzz caught
	// when schemagen's string generator first ignored minLength/maxLength
	// entirely. This is not a copy of the ask_user header schema.
	"bounded_string": {
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"header": map[string]any{"type": "string", "maxLength": 12},
		},
		"required": []string{"header"},
	},
}

// TestValidMode_Conforms is the central valid-mode contract: across many seeds,
// every value the Valid generator produces satisfies the schema (required keys
// present, declared types, enum membership, no extra keys when closed).
func TestValidMode_Conforms(t *testing.T) {
	for name, schema := range fixtures {
		g := Generator(schema, Valid)
		for seed := range 300 {
			v := g.Example(seed)
			if ok, why := conforms(v, schema); !ok {
				t.Fatalf("%s seed=%d: valid value does not conform: %s\nvalue=%#v", name, seed, why, v)
			}
		}
	}
}

// TestAdjacentMode_ProducesViolations proves Adjacent mode actually explores the
// boundary: for a closed schema with required fields and enums it yields a
// schema-violating value for a meaningful fraction of seeds.
func TestAdjacentMode_ProducesViolations(t *testing.T) {
	for _, name := range []string{"read_file_like", "enum_and_union", "nested_closed"} {
		schema := fixtures[name]
		g := Generator(schema, Adjacent)
		violations := 0
		const n = 300
		for seed := range n {
			if ok, _ := conforms(g.Example(seed), schema); !ok {
				violations++
			}
		}
		if violations == 0 {
			t.Fatalf("%s: Adjacent mode produced zero violations in %d draws", name, n)
		}
	}
}

// TestDeterminism proves a fixed seed yields a byte-identical value, for both
// modes and the mixed FromJSONSchema entry point — the property the promoter's
// flake-guard depends on.
func TestDeterminism(t *testing.T) {
	schema := fixtures["enum_and_union"]
	gens := map[string]interface{ Example(...int) any }{
		"valid":    Generator(schema, Valid),
		"adjacent": Generator(schema, Adjacent),
		"mixed":    FromJSONSchema(schema),
	}
	for label, g := range gens {
		for _, seed := range []int{0, 1, 7, 42, 99} {
			a := g.Example(seed)
			b := g.Example(seed)
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("%s seed=%d not deterministic:\n a=%#v\n b=%#v", label, seed, a, b)
			}
		}
	}
}

// TestByteSourceDeterminism is the byte-backed equivalent of TestDeterminism:
// the same byte stream must always produce a byte-identical value (the property
// a coverage-guided testing.F target's regression seeds depend on).
func TestByteSourceDeterminism(t *testing.T) {
	streams := [][]byte{
		{},
		{0x00},
		{0xff, 0x01, 0x80, 0x42, 0x13, 0x37},
		[]byte("the quick brown fox jumps over 0123456789"),
	}
	for name, schema := range fixtures {
		for _, mode := range []Mode{Valid, Adjacent} {
			for _, data := range streams {
				a := Value(NewByteSource(data), schema, mode)
				b := Value(NewByteSource(data), schema, mode)
				if !reflect.DeepEqual(a, b) {
					t.Fatalf("%s mode=%v data=%x not deterministic:\n a=%#v\n b=%#v",
						name, mode, data, a, b)
				}
			}
		}
	}
}

// TestByteSourceValidConforms proves the byte-backed Source drives the SAME
// generation rules as the rapid backend: every Valid value it produces, across
// many byte streams, conforms to the schema.
func TestByteSourceValidConforms(t *testing.T) {
	for name, schema := range fixtures {
		for seed := range 300 {
			data := pseudoBytes(seed, 64)
			v := Value(NewByteSource(data), schema, Valid)
			if ok, why := conforms(v, schema); !ok {
				t.Fatalf("%s data=%x: byte-source valid value does not conform: %s\nvalue=%#v",
					name, data, why, v)
			}
		}
	}
}

// TestByteSourceExhaustionTerminates proves an empty stream still yields a
// well-formed value for every fixture (the exhaustion-default path) rather than
// looping or panicking.
func TestByteSourceExhaustionTerminates(t *testing.T) {
	for name, schema := range fixtures {
		v := Value(NewByteSource(nil), schema, Valid)
		if ok, why := conforms(v, schema); !ok {
			t.Fatalf("%s: exhausted byte source produced non-conforming value: %s\nvalue=%#v",
				name, why, v)
		}
	}
}

func TestArrayMinItemsAboveDefaultWindow(t *testing.T) {
	schema := map[string]any{"type": "array", "minItems": 10}
	v := Value(NewByteSource(nil), schema, Valid)
	if ok, why := conforms(v, schema); !ok {
		t.Fatalf("minItems-only schema produced non-conforming value: %s\nvalue=%#v", why, v)
	}
}

// pseudoBytes derives a deterministic byte stream from seed (a tiny LCG) so
// byte-source tests sweep many distinct streams without a rapid dependency.
func pseudoBytes(seed, n int) []byte {
	x := uint64(seed)*2862933555777941757 + 3037000493
	out := make([]byte, n)
	for i := range out {
		x = x*6364136223846793005 + 1442695040888963407
		out[i] = byte(x >> 33)
	}
	return out
}

// TestEnum_ValidIsMember confirms enum-typed Valid values are always members.
func TestEnum_ValidIsMember(t *testing.T) {
	schema := map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}}
	g := Generator(schema, Valid)
	want := map[string]bool{"low": true, "medium": true, "high": true}
	for seed := range 100 {
		v := g.Example(seed)
		s, ok := v.(string)
		if !ok || !want[s] {
			t.Fatalf("seed=%d: enum value %#v not a declared member", seed, v)
		}
	}
}

// TestRequired_AlwaysPresent confirms Valid objects never omit a required key.
func TestRequired_AlwaysPresent(t *testing.T) {
	schema := fixtures["read_file_like"]
	g := Generator(schema, Valid)
	for seed := range 200 {
		m, ok := g.Example(seed).(map[string]any)
		if !ok {
			t.Fatalf("seed=%d: object schema produced non-object %#v", seed, g.Example(seed))
		}
		if _, has := m["file_path"]; !has {
			t.Fatalf("seed=%d: required key file_path missing from %#v", seed, m)
		}
	}
}

// --- independent structural conformance checker (the generator's oracle) ---
//
// This is deliberately written as a checker (consume + verify), not by reusing
// the generator's code, so a shared bug cannot make both agree. The
// authoritative cross-check against evener's real jsonschema compiler lives in the
// agent module's schema-aware tool fuzz target.

func conforms(v any, schema map[string]any) (bool, string) {
	if enum := enumValues(schema); len(enum) > 0 {
		if !containsAny(enum, v) {
			return false, "value not in enum"
		}
		return true, ""
	}
	types := schemaTypes(schema)
	if len(types) > 0 && !kindAllowed(v, types) {
		return false, "type mismatch: " + jsonKind(v)
	}
	if f, ok := toFloat(v); ok {
		if lo, has := numBound(schema, "minimum"); has && f < lo {
			return false, "below minimum"
		}
		if hi, has := numBound(schema, "maximum"); has && f > hi {
			return false, "above maximum"
		}
	}
	if str, ok := v.(string); ok {
		n := float64(len([]rune(str)))
		if lo, has := numBound(schema, "minLength"); has && n < lo {
			return false, "below minLength"
		}
		if hi, has := numBound(schema, "maxLength"); has && n > hi {
			return false, "above maxLength"
		}
	}
	switch val := v.(type) {
	case map[string]any:
		return objectConforms(val, schema)
	case []any:
		if lo, has := numBound(schema, "minItems"); has && float64(len(val)) < lo {
			return false, "below minItems"
		}
		if hi, has := numBound(schema, "maxItems"); has && float64(len(val)) > hi {
			return false, "above maxItems"
		}
		items := asSchemaMap(schema["items"])
		if len(items) == 0 {
			return true, ""
		}
		for i, e := range val {
			if ok, why := conforms(e, items); !ok {
				return false, "item " + itoa(i) + ": " + why
			}
		}
	}
	return true, ""
}

func objectConforms(m map[string]any, schema map[string]any) (bool, string) {
	props := asSchemaMap(schema["properties"])
	for _, req := range stringList(schema["required"]) {
		if _, has := m[req]; !has {
			return false, "missing required " + req
		}
	}
	if !additionalPropsAllowed(schema) {
		for k := range m {
			if _, declared := props[k]; !declared {
				return false, "unexpected key " + k
			}
		}
	}
	for k, val := range m {
		if sub, declared := props[k]; declared {
			if ok, why := conforms(val, asSchemaMap(sub)); !ok {
				return false, k + ": " + why
			}
		}
	}
	return true, ""
}

// kindAllowed reports whether v's JSON kind is permitted by the type set. A
// whole-valued float counts as an integer (matching JSON Schema's numeric rule).
func kindAllowed(v any, types []string) bool {
	k := jsonKind(v)
	for _, want := range types {
		if want == k {
			return true
		}
		if want == "number" && k == "integer" {
			return true
		}
		if want == "integer" && k == "number" && isWholeFloat(v) {
			return true
		}
	}
	return false
}

func jsonKind(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case int:
		return "integer"
	case float64:
		if isWholeFloat(x) {
			return "integer"
		}
		return "number"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		return "unknown"
	}
}

func isWholeFloat(v any) bool {
	f, ok := v.(float64)
	if !ok {
		return false
	}
	return !math.IsInf(f, 0) && !math.IsNaN(f) && f == math.Trunc(f)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

type fixedSource struct {
	bools []bool
	ints  []int
	str   string
}

func (s *fixedSource) Bool(string) bool {
	if len(s.bools) == 0 {
		return false
	}
	v := s.bools[0]
	s.bools = s.bools[1:]
	return v
}

func (s *fixedSource) Intn(n int, _ string) int {
	if n <= 0 || len(s.ints) == 0 {
		return 0
	}
	v := s.ints[0]
	s.ints = s.ints[1:]
	if v < 0 {
		v = -v
	}
	return v % n
}

func (s *fixedSource) IntRange(lo, hi int, label string) int {
	if lo >= hi {
		return lo
	}
	return lo + s.Intn(hi-lo+1, label)
}

func (s *fixedSource) Float64Range(lo, hi float64, _ string) float64 {
	if !(lo < hi) {
		return lo
	}
	return lo/2 + hi/2
}

func (s *fixedSource) String(string) string { return s.str }

func TestGeneratorBranches(t *testing.T) {
	if additionalPropsAllowed(map[string]any{}) != true ||
		additionalPropsAllowed(map[string]any{"additionalProperties": false}) != false ||
		additionalPropsAllowed(map[string]any{"additionalProperties": 1}) != true {
		t.Fatal("additionalProperties normalization failed")
	}
	if len(asSchemaMap(map[string]any{"x": 1})) != 1 || len(asSchemaMap(1)) != 0 {
		t.Fatal("subschema normalization failed")
	}
	if got := stringList([]string{"a"}); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("[]string normalization: %#v", got)
	}
	if stringList(1) != nil || anyList(1) != nil {
		t.Fatal("non-list normalized as list")
	}
	if got := anyList([]string{"a"}); !reflect.DeepEqual(got, []any{"a"}) {
		t.Fatalf("typed enum normalization: %#v", got)
	}
	if !reflect.DeepEqual(sortedKeys(map[string]any{"b": 1, "a": 2}), []string{"a", "b"}) {
		t.Fatal("map keys not sorted")
	}
	if !contains([]string{"a"}, "a") || contains([]string{"a"}, "b") {
		t.Fatal("string membership failed")
	}
	if !typeCovers(nil, "object") || !typeCovers([]string{"number"}, "integer") ||
		typeCovers([]string{"string"}, "integer") {
		t.Fatal("type coverage failed")
	}
	if lo, hi := intBounds(map[string]any{"minimum": 2}); lo != 2 || hi != defaultIntHi {
		t.Fatalf("minimum-only integer bounds = %d,%d", lo, hi)
	}
	if lo, hi := intBounds(map[string]any{"minimum": 5, "maximum": 2}); lo != 2 || hi != 2 {
		t.Fatalf("inverted integer bounds = %d,%d", lo, hi)
	}

	closed := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"required": map[string]any{"type": "string"},
			"optional": map[string]any{"type": "integer"},
		},
		"required": []string{"required"},
	}
	// Adjacent: wrong-type off, drop required on.
	_ = Value(&fixedSource{bools: []bool{false, true}}, closed, Adjacent)
	// Adjacent: drop off, add unknown on.
	_ = Value(&fixedSource{bools: []bool{false, false, true}, ints: []int{0, 0}}, closed, Adjacent)
	// Adjacent: corrupt a property and include the optional property.
	_ = Value(&fixedSource{bools: []bool{false, false, false, true}, ints: []int{1}}, closed, Adjacent)
	// Valid: omit then include optional, and add an extra key to an open object.
	_ = Value(&fixedSource{bools: []bool{false}}, closed, Valid)
	_ = Value(&fixedSource{bools: []bool{true}}, closed, Valid)
	open := map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}}
	_ = Value(&fixedSource{bools: []bool{true, true, false}, ints: []int{0, 0}}, open, Valid)

	// Items absent and present, with non-empty arrays.
	_ = genArray(&fixedSource{ints: []int{1, 0}}, map[string]any{"minItems": 1, "maxItems": 1}, Valid, 0)
	_ = genArray(&fixedSource{ints: []int{1}}, map[string]any{"items": map[string]any{"type": "null"}, "minItems": 1}, Valid, 0)

	if got := clampStringLen("abcd", map[string]any{"maxLength": 2}); got != "ab" {
		t.Fatalf("string truncation = %q", got)
	}
	_ = genInteger(&fixedSource{bools: []bool{true}, ints: []int{0}}, nil, Adjacent)
	_ = genInteger(&fixedSource{bools: []bool{true}, ints: []int{0}}, nil, Valid)

	// Select each arbitrary JSON kind; object and array receive length one.
	for kind := range 7 {
		_ = genArbitraryJSON(&fixedSource{ints: []int{kind, 1, 0, 4}, bools: []bool{false}}, 0)
	}

	_ = FromJSONSchema(map[string]any{"type": "string"}).Example(0)
	_ = Generator(map[string]any{"type": "string"}, Valid).Example(0)
}

func TestSourceContracts(t *testing.T) {
	bs := NewByteSource([]byte{0xff, 0x80, 0x01, 0, 2, 3, 4, 5, 6, 7})
	if got := bs.Intn(0, "zero"); got != 0 {
		t.Fatalf("Intn(0)=%d", got)
	}
	if got := bs.IntRange(3, 2, "inverted"); got != 3 {
		t.Fatalf("inverted IntRange=%d", got)
	}
	if got := bs.Float64Range(2, 2, "collapsed"); got != 2 {
		t.Fatalf("collapsed Float64Range=%v", got)
	}
	_ = bs.Intn(257, "wide")
	_ = bs.IntRange(-4, 4, "range")
	_ = bs.Float64Range(-1, 1, "float")
	_ = NewByteSource([]byte{2, 'a', 'b'}).String("string")

	g := rapid.Custom(func(rt *rapid.T) int {
		rs := rapidSource{rt}
		if draw[int](rs, nil, "empty") != 0 {
			t.Fatal("empty draw was nonzero")
		}
		_ = rs.Intn(0, "zero")
		_ = rs.Intn(2, "intn")
		_ = rs.IntRange(2, 2, "collapsed")
		_ = rs.IntRange(-2, 2, "range")
		_ = rs.Float64Range(math.Inf(1), math.Inf(1), "collapsed_float")
		_ = rs.Float64Range(-1, 1, "float")
		_ = rs.Bool("bool")
		_ = rs.String("string")
		return 0
	})
	_ = g.Example(0)
}
