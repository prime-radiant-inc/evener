package schema

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Ask state recorded before the 2026-12-04 rename serializes options with
// the old `detail` key; decoding falls back to it so restored state keeps
// its option text, and the canonical `description` wins whenever it is a
// string — the same rule the argument-reading fallback sites apply.
func TestAskUserOptionUnmarshalLegacyDetailKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
		want AskUserOption
	}{
		{name: "canonical", raw: `{"label":"Yes","description":"Ready now","recommended":true}`, want: AskUserOption{Label: "Yes", Description: "Ready now", Recommended: true}},
		{name: "legacy_detail", raw: `{"label":"Yes","detail":"Ready now"}`, want: AskUserOption{Label: "Yes", Description: "Ready now"}},
		{name: "canonical_wins", raw: `{"label":"Yes","description":"new","detail":"old"}`, want: AskUserOption{Label: "Yes", Description: "new"}},
		{name: "blank_canonical_wins", raw: `{"label":"Yes","description":"","detail":"old"}`, want: AskUserOption{Label: "Yes"}},
		{name: "null_canonical_falls_back", raw: `{"label":"Yes","description":null,"detail":"old"}`, want: AskUserOption{Label: "Yes", Description: "old"}},
		{name: "both_absent", raw: `{"label":"Yes"}`, want: AskUserOption{Label: "Yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got AskUserOption
			if err := json.Unmarshal([]byte(tc.raw), &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A non-string key is a decode error, the strictness the plain struct tag
// had before the rename.
func TestAskUserOptionUnmarshalNonStringKeyErrors(t *testing.T) {
	t.Parallel()
	if err := json.Unmarshal([]byte(`{"label":"Yes","description":5}`), new(AskUserOption)); err == nil {
		t.Fatal("want an error for a non-string description")
	}
	if err := json.Unmarshal([]byte(`{"label":"Yes","detail":5}`), new(AskUserOption)); err == nil {
		t.Fatal("want an error for a non-string legacy detail")
	}
}
