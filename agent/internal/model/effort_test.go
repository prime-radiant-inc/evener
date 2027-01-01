package model

import "testing"

// ResolveRequestEffort is the one rule for what effort a request carries.
func TestResolveRequestEffort(t *testing.T) {
	t.Parallel()
	levels := []string{"low", "medium", "high"}
	withNone := []string{"none", "low", "high"}
	str := func(s string) *string { return &s }
	cases := []struct {
		name         string
		configured   string
		supports     bool
		levels       []string
		modelDefault string
		want         *string
	}{
		{"non-reasoning model gets nothing even when configured", "high", false, []string{}, "", nil},
		// The off is carried whatever the ladder holds; which models can be
		// told off on the wire, and how, is the adapters' call (spec §8.4).
		{"explicit none is carried when the model has no off level", "none", true, levels, "", str("none")},
		{"explicit none is carried when the model lists it", "none", true, withNone, "", str("none")},
		{"a mixed-case configured off is still an off", "None", true, levels, "", str("none")},
		{"a ladder-cased off level still carries the explicit off", "none", true, []string{"None", "low", "high"}, "", str("none")},
		{"a stored disable alias is still an off", "off", true, levels, "", str("none")},
		{"an off is never clamped into a thinking tier", "none", true, []string{"high", "max"}, "", str("none")},
		{"configured effort is clamped", "xhigh", true, levels, "", str("high")},
		{"configured low effort is kept", "low", true, levels, "", str("low")},
		{"configured medium effort is kept", "medium", true, levels, "", str("medium")},
		{"configured high effort is kept", "high", true, levels, "", str("high")},
		{"configured xhigh effort is kept when the model lists it", "xhigh", true, []string{"low", "medium", "high", "xhigh"}, "", str("xhigh")},
		{"configured low effort beats the model's stated default", "low", true, levels, "high", str("low")},
		{"configured low effort clamps up to the model's lowest level", "low", true, []string{"high", "max"}, "", str("high")},
		{"unset uses the model's stated default", "", true, levels, "high", str("high")},
		{"a model default of none is held to the same off rule", "", true, levels, "none", str("none")},
		{"a model default of none is carried when the model lists it", "", true, withNone, "none", str("none")},
		{"unset falls back to medium", "", true, levels, "", str("medium")},
		{"fallback medium is clamped to the model's levels", "", true, []string{"high", "max"}, "", str("high")},
		{"unset with unknown levels still sends medium", "", true, nil, "", str("medium")},
		// A provider-only level is this model's only when its ladder lists it;
		// one kept from another model runs at this model's default instead of
		// reaching a provider that never advertised it.
		{"a provider-only level the model lists is carried", "persistent", true, []string{"persistent", "low", "high"}, "", str("persistent")},
		{"a provider-only level kept from another model runs at the stated default", "persistent", true, levels, "high", str("high")},
		{"a provider-only level kept from another model runs at medium by default", "persistent", true, levels, "", str("medium")},
		{"a provider-only level kept from another model runs at the stated default on a row with no ladder", "persistent", true, nil, "high", str("high")},
		{"a provider-only level kept from another model runs at medium by default on a row with no ladder", "persistent", true, nil, "", str("medium")},
		{"a fixed tier on a row with no ladder still sizes from the requested level", "high", true, nil, "", str("high")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveRequestEffort(tc.configured, tc.supports, tc.levels, tc.modelDefault)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("got %q, want nil", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("got nil, want %q", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("got %q, want %q", *got, *tc.want)
			}
		})
	}
}
