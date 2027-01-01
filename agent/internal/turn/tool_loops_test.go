package turn

import (
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/internal/shorthash"
	"primeradiant.com/evener/llm"
)

func TestLoopSignature_StripsIntentDescriptionAndCanonicalizesKeyOrder(t *testing.T) {
	t.Parallel()

	jittered := []string{
		`{"command":"ls -la","intent":"first try","description":"list"}`,
		`{"description":"second try","command":"ls -la","intent":"try again"}`,
		`{"intent":"only intent", "command": "ls -la"}`,
		`{"command":"ls -la"}`,
		`{ "description" : "fifth", "command" : "ls -la" }`,
	}
	var loops ToolLoops
	want := "shell:" + shorthash.Sum([]byte(`{"command":"ls -la"}`))
	for i, raw := range jittered {
		call := llm.ToolCallData{Name: "shell", Arguments: []byte(raw)}
		got := loops.Observe([]llm.ToolCallData{call}, nil, true, len(jittered))
		if got.Detected != (i == len(jittered)-1) || loops[i].signature != want {
			t.Fatalf("call %d: signature = %q, decision = %+v", i, loops[i].signature, got)
		}
	}

	// Semantic argument changes and nested description fields remain distinct.
	if loopToolSignature("shell", []byte(`{"command":"pwd","intent":"first try"}`)) == want {
		t.Fatalf("different command collapsed to %q", want)
	}
	nestedA := loopToolSignature("task_list", []byte(`{"add":[{"description":"first","prompt":"p"}]}`))
	nestedB := loopToolSignature("task_list", []byte(`{"add":[{"description":"second","prompt":"p"}]}`))
	if nestedA == nestedB {
		t.Fatalf("nested description collapsed: %q == %q", nestedA, nestedB)
	}
	if got := string(canonicalLoopArgs([]byte(`{"z":2, "a":{"z":1,"a":2}, "intent":"x"}`))); got != `{"a":{"z":1,"a":2},"z":2}` {
		t.Fatalf("canonical arguments = %q", got)
	}

	// Non-object, malformed and trailing JSON retain their original bytes.
	for _, raw := range []string{"", "null", "[]", `{"command":`, `{"command":"ls"}{"x":1}`} {
		if got := loopToolSignature("shell", []byte(raw)); got != "shell:"+shorthash.Sum([]byte(raw)) {
			t.Fatalf("signature = %q for %q", got, raw)
		}
	}
}

func TestDetectLoop_Patterns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		sigs   []string
		window int
		want   bool
	}{
		{"len1_match", []string{"A", "A", "A", "A"}, 4, true},
		{"len2_match", []string{"A", "B", "A", "B", "A", "B"}, 6, true},
		{"len3_match", []string{"A", "B", "C", "A", "B", "C"}, 6, true},
		{"no_pattern", []string{"A", "B", "C", "D", "E", "F"}, 6, false},
		{"too_short", []string{"A", "A"}, 4, false},
		{"len1_window4", []string{"X", "X", "A", "A", "A", "A"}, 4, true},
		{"len2_window6", []string{"X", "A", "B", "A", "B", "A", "B"}, 6, true},
		{"partial_period", []string{"A", "B", "A", "B", "A"}, 5, false},
		{"one_period", []string{"A", "B", "C"}, 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := make([]llm.ToolCallData, len(tt.sigs))
			for i, name := range tt.sigs {
				calls[i].Name = name
			}
			var loops ToolLoops
			if got := loops.Observe(calls, nil, true, tt.window); got.Detected != tt.want || got.Failure != nil {
				t.Fatalf("%v, window %d: decision = %+v, want detection %v", tt.sigs, tt.window, got, tt.want)
			}
		})
	}
	t.Run("disabled rounds count but empty rounds never trigger", func(t *testing.T) {
		var loops ToolLoops
		calls := []llm.ToolCallData{{Name: "A"}, {Name: "A"}}
		if loops.Observe(calls, nil, false, 2).Detected || loops.Observe(nil, nil, true, 2).Detected {
			t.Fatal("disabled or empty round triggered a warning")
		}
		if !loops.Observe(calls[:1], nil, true, 2).Detected {
			t.Fatal("lost the previous round when detection resumed")
		}
	})
}

func TestAllFailed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		failed []bool
		window int
		want   bool
	}{
		{"all failures in window", []bool{true, true, true, true}, 4, true},
		{"one success in window", []bool{true, true, false, true}, 4, false},
		{"success outside window is ignored", []bool{false, true, true, true}, 3, true},
		{"slice shorter than window", []bool{true, true}, 3, false},
		{"empty slice", nil, 3, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := make([]llm.ToolCallData, len(tc.failed))
			results := make([]tool.ExecResult, len(calls))
			for i, failed := range tc.failed {
				calls[i].Name = "read_file"
				results[i].IsError = failed
			}
			var loops ToolLoops
			got := loops.Observe(calls, results, true, tc.window)
			if got.Detected != (len(calls) >= tc.window) || (got.Failure != nil) != tc.want {
				t.Fatalf("%v, window %d: decision = %+v, want failure %v", tc.failed, tc.window, got, tc.want)
			}
			if got.Failure != nil && got.Failure.Window != tc.window {
				t.Fatalf("failure window = %d, want %d", got.Failure.Window, tc.window)
			}
		})
	}
	t.Run("only aligned batches contribute failures", func(t *testing.T) {
		var loops ToolLoops
		calls := []llm.ToolCallData{{Name: "read_file"}, {Name: "read_file"}}
		failed := []tool.ExecResult{{IsError: true}, {IsError: true}}
		loops.Observe(calls[:1], failed, true, 2)
		if got := loops.Observe(calls[:1], failed[:1], true, 2); !got.Detected || got.Failure != nil {
			t.Fatalf("mismatched batch: decision = %+v", got)
		}
	})
	t.Run("distinct names and last failure in window order", func(t *testing.T) {
		var loops ToolLoops
		loops.Observe([]llm.ToolCallData{{Name: "outside"}}, nil, true, 4)
		calls := []llm.ToolCallData{{Name: "z:read"}, {Name: "a"}}
		failed := []tool.ExecResult{{IsError: true}, {IsError: true}}
		loops.Observe(calls, failed, true, 4)
		want := strings.Repeat("界", 500)
		failed[1].Output = want + "x"
		got := loops.Observe(calls, failed, true, 4)
		if !got.Detected || got.Failure == nil || !slices.Equal(got.Failure.Tools, []string{"z:read", "a"}) || got.Failure.Excerpt != want {
			t.Fatalf("failure window = %+v", got.Failure)
		}
	})
}

func TestStuckEscalation_DistinctTiers(t *testing.T) {
	t.Parallel()
	tiers := []string{StuckEscalation(1), StuckEscalation(2), StuckEscalation(3), StuckEscalation(4)}
	for i, message := range tiers {
		if strings.TrimSpace(message) == "" {
			t.Fatalf("tier %d returned empty steering", i+1)
		}
	}
	if tiers[0] == tiers[1] || tiers[1] == tiers[2] || tiers[0] == tiers[2] {
		t.Fatalf("escalation tiers not distinct: %q", tiers)
	}
	if tiers[3] != tiers[2] {
		t.Fatalf("StuckEscalation(4) = %q, want the sustained tier %q", tiers[3], tiers[2])
	}
}

func TestFailureLoopIntervention_CarriesFailureDetails(t *testing.T) {
	t.Parallel()
	failure := FailureLoop{
		Window:  4321,
		Tools:   []string{"sentinel_first", "sentinel_second"},
		Excerpt: "sentinel_excerpt_text",
	}
	got := FailureLoopIntervention(failure)
	for _, value := range []string{"4321", "sentinel_first", "sentinel_second", "sentinel_excerpt_text"} {
		if !strings.Contains(got, value) {
			t.Fatalf("intervention %q missing failure value %q", got, value)
		}
	}
	if strings.Index(got, "sentinel_first") > strings.Index(got, "sentinel_second") {
		t.Fatalf("intervention %q reversed tool order", got)
	}
}
