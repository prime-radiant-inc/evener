package llm

import (
	"slices"
	"testing"
)

func TestClampReasoningEffort(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		requested string
		levels    []string
		want      string
	}{
		{"xhigh clamps to high when model tops out at high",
			"xhigh", []string{"minimal", "low", "medium", "high"}, "high"},
		{"max clamps to high",
			"max", []string{"low", "medium", "high"}, "high"},
		{"supported level passes through",
			"minimal", []string{"minimal", "low", "medium", "high"}, "minimal"},
		{"below-minimum clamps up to lowest supported",
			"low", []string{"medium", "high"}, "medium"},
		{"empty request passes through (no reasoning)",
			"", []string{"low", "medium", "high"}, ""},
		{"none passes through (reasoning disabled)",
			"none", []string{"low", "medium", "high"}, "none"},
		{"no model levels means no clamping",
			"xhigh", nil, "xhigh"},
		{"xhigh allowed when model supports it",
			"xhigh", []string{"low", "medium", "high", "xhigh"}, "xhigh"},
		{"max clamps down to xhigh when model tops out at xhigh",
			"max", []string{"low", "high", "xhigh"}, "xhigh"},
		{"xhigh passes through when model also supports max",
			"xhigh", []string{"low", "high", "xhigh", "max"}, "xhigh"},
		{"max passes through when model supports it",
			"max", []string{"low", "high", "xhigh", "max"}, "max"},
		{"xhigh raises to max when max is the only level",
			"xhigh", []string{"max"}, "max"},
		{"gap between supported levels rounds up (Pi thinkingLevelMap parity)",
			"xhigh", []string{"high", "max"}, "max"},
		{"gap rounds up to the next supported level",
			"medium", []string{"low", "high"}, "high"},
		{"unknown level passes through",
			"turbo", []string{"low", "medium", "high"}, "turbo"},
		{"no recognized supported level leaves the request alone",
			"high", []string{"bogus", "none"}, "high"},
		{"case-insensitive match",
			"HIGH", []string{"low", "medium", "high"}, "high"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClampReasoningEffort(tc.requested, tc.levels); got != tc.want {
				t.Errorf("ClampReasoningEffort(%q, %v) = %q, want %q", tc.requested, tc.levels, got, tc.want)
			}
		})
	}
}

func TestReasoningEffortRank(t *testing.T) {
	t.Parallel()
	if ReasoningEffortRank("max") <= ReasoningEffortRank("xhigh") {
		t.Errorf("max should rank above xhigh: max=%d xhigh=%d", ReasoningEffortRank("max"), ReasoningEffortRank("xhigh"))
	}
	ladder := []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	for i := 1; i < len(ladder); i++ {
		if ReasoningEffortRank(ladder[i-1]) >= ReasoningEffortRank(ladder[i]) {
			t.Errorf("ranks should be strictly increasing: %s(%d) is not < %s(%d)",
				ladder[i-1], ReasoningEffortRank(ladder[i-1]), ladder[i], ReasoningEffortRank(ladder[i]))
		}
	}
	if ReasoningEffortRank("") != 0 || ReasoningEffortRank("bogus") != 0 {
		t.Error("unknown/empty effort should rank 0")
	}
	if ReasoningEffortRank("MAX") != ReasoningEffortRank("max") {
		t.Error("rank should be case-insensitive")
	}
}

// AcceptedReasoningEfforts is what a schema or flag should advertise. It must
// be exactly the vocabulary plus the off sentinel, and every member must
// validate, or an advertising surface would publish a level the handler
// rejects.
func TestAcceptedReasoningEfforts(t *testing.T) {
	t.Parallel()
	want := append(ReasoningEffortVocabulary(), ReasoningEffortNone)
	if got := AcceptedReasoningEfforts(); !slices.Equal(got, want) {
		t.Fatalf("AcceptedReasoningEfforts() = %v, want %v", got, want)
	}
	for _, level := range AcceptedReasoningEfforts() {
		if err := ValidateReasoningEffort(level); err != nil {
			t.Errorf("accepted level %q does not validate: %v", level, err)
		}
	}
}

// VouchedEffort is the gate for fields that spell the effort NAME. It is
// distinct from ClampReasoningEffort: an empty ladder or unrankable vocabulary
// yields "" (omit), because evener never writes an effort name the resolved
// row cannot vouch for. Budget-shaped rows do not use it.
func TestVouchedEffort(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		requested string
		levels    []string
		want      string
	}{
		{"empty ladder vouches for nothing", "high", nil, ""},
		{"empty ladder vouches for nothing even when unset", "", nil, ""},
		{"listed level is returned", "high", []string{"low", "high"}, "high"},
		{"unlisted level clamps into the ladder", "xhigh", []string{"low", "high"}, "high"},
		{"unrankable vocabulary is dropped", "turbo", []string{"low", "high"}, ""},
		{"case-insensitive match", "HIGH", []string{"low", "high"}, "high"},
		{"the off sentinel is not an effort name", "none", []string{"low", "high"}, ""},
		{"a padded advertised level resolves to its listed spelling", " persistent ", []string{"persistent", "low"}, "persistent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := VouchedEffort(tc.requested, tc.levels); got != tc.want {
				t.Errorf("VouchedEffort(%q, %v) = %q, want %q", tc.requested, tc.levels, got, tc.want)
			}
		})
	}
}

// ValidateReasoningEffortForLadder widens ValidateReasoningEffort with the
// levels the resolved row itself advertises: a provider can list an effort
// the fixed six-tier vocabulary does not know (gpt-6.3-astra's "persistent"),
// and an entry point that knows the session's model must accept what that
// model's ladder vouches for — the pickers offer the ladder verbatim, and a
// level the provider advertises is one the provider takes. Everything else
// keeps the strict typo guard.
func TestValidateReasoningEffortForLadder(t *testing.T) {
	t.Parallel()
	fullLadder := []string{"persistent", "low", "medium", "high", "xhigh", "max"}
	cases := []struct {
		name    string
		effort  string
		ladder  []string
		wantErr bool
	}{
		{"unset needs no ladder", "", fullLadder, false},
		{"off needs no ladder", "none", fullLadder, false},
		{"vocabulary level with no ladder", "high", nil, false},
		{"vocabulary level the ladder omits stays valid", "minimal", []string{"low", "high"}, false},
		{"a level the ladder advertises is accepted", "persistent", fullLadder, false},
		{"ladder acceptance is case-insensitive", "PERSISTENT", fullLadder, false},
		{"a ladder-only level without its ladder is rejected", "persistent", []string{"low", "medium", "high"}, true},
		{"garbage is rejected with a vouching ladder", "banana", []string{"low", "banana-adjacent"}, true},
		{"garbage is rejected with no ladder", "banana", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateReasoningEffortForLadder(tc.effort, tc.ladder)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateReasoningEffortForLadder(%q, %v) = %v, wantErr %v", tc.effort, tc.ladder, err, tc.wantErr)
			}
		})
	}
}

// The disable aliases normalize to the canonical "none", not to "" — an
// explicit off must stay distinguishable from "nothing configured" so the
// session's default effort never overrides a user who turned thinking off.
func TestNormalizeReasoningEffort(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"none": "none", "null": "none", "off": "none", "false": "none", "0": "none",
		"NONE": "none", "  none  ": "none",
		"minimal": "minimal", "HIGH": "high", "xhigh": "xhigh", "": "",
		"turbo": "turbo",
	}
	for in, want := range cases {
		if got := NormalizeReasoningEffort(in); got != want {
			t.Errorf("NormalizeReasoningEffort(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsOpenAICompatEncryptedReasoning(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{name: "compat array", in: `[{"type":"reasoning.encrypted","id":"rc_1","data":"D"}]`, want: true},
		{name: "multi item", in: `[{"type":"reasoning.encrypted","id":"a","data":"x"},{"type":"reasoning.encrypted","id":"b","data":"y"}]`, want: true},
		{name: "empty", in: "", want: false},
		{name: "openai opaque blob", in: "gAAAAABopaqueblob", want: false},
		// Signature-bearing reasoning.text items ride the same array
		// (OpenRouter Anthropic continuation signatures), so any
		// reasoning.*-typed item family is ours.
		{name: "signature text item", in: `[{"type":"reasoning.text","text":"t","signature":"S"}]`, want: true},
		{name: "text plus encrypted", in: `[{"type":"reasoning.text","signature":"S"},{"type":"reasoning.encrypted","id":"a","data":"x"}]`, want: true},
		{name: "non-reasoning type rejected", in: `[{"type":"reasoning.encrypted","id":"a","data":"x"},{"type":"other"}]`, want: false},
		{name: "empty array", in: `[]`, want: false},
		{name: "not json", in: "[broken", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsOpenAICompatEncryptedReasoning(tc.in); got != tc.want {
				t.Errorf("IsOpenAICompatEncryptedReasoning(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestReasoningBudget covers every recognized effort level and the default.
func TestReasoningBudget(t *testing.T) {
	t.Parallel()
	tests := map[string]int{
		"minimal": 1024, "low": 1024, "medium": 8192, "high": 32768,
		"xhigh": 131072, "max": 131072, "unknown": 0, "": 0,
	}
	for effort, want := range tests {
		if got := ReasoningBudget(effort); got != want {
			t.Fatalf("ReasoningBudget(%q) = %d, want %d", effort, got, want)
		}
	}
}
