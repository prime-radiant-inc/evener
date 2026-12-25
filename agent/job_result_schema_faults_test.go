package agent

import "testing"

// A result is never accepted against a schema that cannot be encoded, cannot be
// compiled, or that the value does not satisfy; one that it satisfies accepts it.
func TestJobResultSchemaRejectsUnusableOrUnmetSchemas(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		value  any
		schema any
	}{
		{name: "unencodable_schema", value: map[string]any{"x": 1}, schema: make(chan int)},
		{name: "unsupported_type", value: map[string]any{"x": 1}, schema: map[string]any{"type": "not-a-real-type"}},
		{name: "value_of_wrong_type", value: map[string]any{"x": 1}, schema: map[string]any{"type": "string"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := validateStructuredResult(tc.value, tc.schema); err == nil {
				t.Fatalf("validateStructuredResult accepted %#v against %#v", tc.value, tc.schema)
			}
		})
	}
	if err := validateStructuredResult(map[string]any{"x": 1}, map[string]any{"type": "object"}); err != nil {
		t.Fatalf("validateStructuredResult rejected a value its schema allows: %v", err)
	}
}
