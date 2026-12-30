package schemagen

import (
	"encoding/json"
	"reflect"
	"testing"
)

// FuzzSchemaGeneration exercises the complete portable schema generator through
// deterministic byte streams. The seed corpus deliberately includes JSON wire
// schemas and native Go schema shapes because callers use both forms.
func FuzzSchemaGeneration(f *testing.F) {
	seeds := []struct {
		schema []byte
		data   []byte
		mode   byte
	}{
		{[]byte(`null`), nil, 0},
		{[]byte(`{"type":"object","additionalProperties":false,"properties":{"id":{"type":"integer","minimum":5,"maximum":2}},"required":["id"]}`), []byte{1, 0, 1, 0, 0}, 1},
		{[]byte(`{"type":"array","minItems":2,"maxItems":1}`), []byte{0xff, 1, 2, 3, 4}, 1},
		{[]byte(`{"type":"string","minLength":3,"maxLength":1}`), []byte{0, 0}, 1},
		{[]byte(`{"type":"number","minimum":4,"maximum":-4}`), []byte{1, 0xff, 0, 1}, 1},
		{[]byte(`{"type":["object","array","string","integer","number","boolean","null"]}`), []byte{1, 6}, 1},
		{[]byte(`{"enum":["__not_in_enum__","",0,-1,true,false,null,{},[]]}`), []byte{0}, 1},
		{[]byte(`{"type":"mystery"}`), []byte{0}, 1},
	}
	for _, seed := range seeds {
		f.Add(seed.schema, seed.data, seed.mode)
	}

	f.Fuzz(func(t *testing.T, schemaJSON, data []byte, modeByte byte) {
		var schema map[string]any
		if err := json.Unmarshal(schemaJSON, &schema); err != nil {
			schema = map[string]any{}
		}
		mode := Valid
		if modeByte&1 != 0 {
			mode = Adjacent
		}

		got := Value(NewByteSource(data), schema, mode)
		again := Value(NewByteSource(data), schema, mode)
		if !reflect.DeepEqual(got, again) {
			t.Fatalf("generation is not deterministic: %#v != %#v", got, again)
		}
		wire, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("generated value is not JSON encodable: %v", err)
		}
		var roundTrip any
		if err := json.Unmarshal(wire, &roundTrip); err != nil {
			t.Fatalf("generated JSON does not round trip: %v", err)
		}
		if mode == Valid && supportedSchema(schema) {
			if ok, why := conforms(got, schema); !ok {
				t.Fatalf("valid generation does not conform: %s; value=%#v", why, got)
			}
		}

		exerciseNativeSchemas(t, data)
	})
}

func supportedSchema(schema map[string]any) bool {
	if schema == nil {
		return true
	}
	allowed := map[string]bool{
		"object": true, "array": true, "string": true, "integer": true,
		"number": true, "boolean": true, "null": true,
	}
	for _, typ := range schemaTypes(schema) {
		if !allowed[typ] {
			return false
		}
	}
	for _, pair := range [][2]string{{"minimum", "maximum"}, {"minItems", "maxItems"}, {"minLength", "maxLength"}} {
		lo, hasLo := numBound(schema, pair[0])
		hi, hasHi := numBound(schema, pair[1])
		if (schema[pair[0]] != nil && !hasLo) || (schema[pair[1]] != nil && !hasHi) ||
			(hasLo && hasHi && lo > hi) {
			return false
		}
	}
	propsValue, hasProps := schema["properties"]
	props, propsOK := propsValue.(map[string]any)
	if hasProps && !propsOK {
		return false
	}
	for _, name := range stringList(schema["required"]) {
		if _, ok := props[name]; !ok {
			return false
		}
	}
	for _, sub := range props {
		m, ok := sub.(map[string]any)
		if !ok || !supportedSchema(m) {
			return false
		}
	}
	if items, ok := schema["items"]; ok {
		m, mapOK := items.(map[string]any)
		if !mapOK || !supportedSchema(m) {
			return false
		}
	}
	return true
}

func exerciseNativeSchemas(t *testing.T, data []byte) {
	t.Helper()
	schemas := []map[string]any{
		nil,
		{"type": []string{"integer", "null"}, "minimum": int64(-2), "maximum": float32(2)},
		{"type": []any{"string", 7}, "minLength": json.Number("2"), "maxLength": json.Number("4")},
		{"type": 7, "enum": []int{1, 2, 3}},
		{"type": "object", "properties": 7, "required": []any{"x", 9}, "additionalProperties": map[string]any{}},
		{"type": "array", "items": 7, "minItems": 2, "maxItems": 1},
		{"type": "number", "minimum": 3.0, "maximum": -3.0},
	}
	for _, schema := range schemas {
		for _, mode := range []Mode{Valid, Adjacent} {
			value := Value(NewByteSource(data), schema, mode)
			if _, err := json.Marshal(value); err != nil {
				t.Fatalf("native schema generated non-JSON value: %v", err)
			}
		}
	}

	// Exercise every wrong-type alternative against a progressively wider union.
	for _, allowed := range [][]string{
		{"string"},
		{"boolean"},
		{"boolean", "string"},
		{"boolean", "string", "array"},
		{"boolean", "string", "array", "object"},
		{"boolean", "string", "array", "object", "null"},
	} {
		_ = genWrongType(NewByteSource(data), allowed)
	}
}
