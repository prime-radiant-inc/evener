package tasktool

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
)

func TestTaskIDValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   any
		want int
		ok   bool
	}{
		{float64(3), 3, true},
		{int64(3), 3, true},
		{json.Number("3"), 3, true},
		{float64(0), 0, false},
		{float64(-1), 0, false},
		{float64(1.5), 0, false},
		{float64(1e20), 0, false},
		{int64(0), 0, false},
		// One bound on every path: ids below 2^53. JSON 2^53+1 decodes to
		// float64 2^53, so accepting 2^53 would let dispatch take an id the
		// fingerprint's int64 view rejects.
		{float64(1<<53 - 1), 1<<53 - 1, true},
		{int64(1<<53 - 1), 1<<53 - 1, true},
		{json.Number("9007199254740991"), 1<<53 - 1, true},
		{float64(1 << 53), 0, false},
		{int64(1 << 53), 0, false},
		{float64(1<<53 + 2), 0, false},
		{int64(1<<53 + 1), 0, false},
		{int64(math.MaxInt64), 0, false},
		{json.Number("100000000000000000000"), 0, false},
		{json.Number("1.5"), 0, false},
		{"3", 0, false},
		{nil, 0, false},
	} {
		got, ok := taskIDValue(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("taskIDValue(%#v) = %d, %v; want %d, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestValidateTaskEffortNormalizesCanonicalValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, input, want string
	}{
		{name: "canonical", input: " HIGH ", want: "high"},
		{name: "inherit", input: " InHerIt ", want: ""},
		{name: "explicit off", input: " none ", want: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateEffort(tc.input)
			if err != nil {
				t.Fatalf("ValidateEffort(%q): %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("ValidateEffort(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// Decode applies the placeholder rule itself, so a direct caller gets the same
// reading as dispatch.
func TestDecodeTaskArgs_NormalizesPlaceholders(t *testing.T) {
	t.Parallel()
	_, updates, err := Decode(map[string]any{"update": []any{
		map[string]any{"id": float64(2), "status": "done", "depends_on": []any{}, "notes": "null"},
	}}, true)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(updates) != 1 || updates[0].DependsOn != nil || updates[0].Notes != "" {
		t.Fatalf("placeholders should be no change, got %+v", updates)
	}
}

// Every depends_on element is a task id within the same bound as an update
// id, so a fractional or out-of-range number is rejected, not truncated.
func TestDecodeTaskArgs_DependsOnElementsAreTaskIDs(t *testing.T) {
	t.Parallel()
	for _, bad := range []any{1.5, 1e20, -1.0, float64(1 << 53)} {
		for _, kind := range []string{"add", "update"} {
			t.Run(fmt.Sprintf("%s %v", kind, bad), func(t *testing.T) {
				t.Parallel()
				entry := map[string]any{"type": "fix", "description": "d", "prompt": "p", "depends_on": []any{bad}}
				if kind == "update" {
					entry = map[string]any{"id": float64(2), "depends_on": []any{bad}}
				}
				_, _, err := Decode(map[string]any{kind: []any{entry}}, true)
				if err == nil || !strings.Contains(err.Error(), "depends_on") {
					t.Fatalf("depends_on [%v] should be rejected, got %v", bad, err)
				}
			})
		}
	}
}

// When every update entry is dropped beside real adds, the update key goes
// too, so the call is the add-only call.
func TestNormalizeTaskListArgs_DropsEmptiedUpdateKey(t *testing.T) {
	t.Parallel()
	add := []any{map[string]any{"type": "verify", "description": "third", "prompt": "p3"}}
	normalized, err := NormalizeArgs(map[string]any{
		"add":    add,
		"update": []any{map[string]any{"id": float64(2), "depends_on": []any{}}},
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if _, has := normalized["update"]; has {
		t.Fatalf("emptied update should be removed: %#v", normalized)
	}
}

// The placeholder table covers every optional update field, so a field
// added to the update shape cannot miss it.
func TestUpdatePlaceholdersCoverEveryOptionalField(t *testing.T) {
	t.Parallel()
	optional := slices.DeleteFunc(slices.Clone(taskListUpdateFields), func(field string) bool { return field == "id" })
	slices.Sort(optional)
	if tabled := slices.Sorted(maps.Keys(updatePlaceholders)); !slices.Equal(optional, tabled) {
		t.Fatalf("update fields %v, placeholder table %v", optional, tabled)
	}
}
