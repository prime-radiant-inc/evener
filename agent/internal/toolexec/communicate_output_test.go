package toolexec

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeNodeOutput(t *testing.T) {
	t.Parallel()

	t.Run("nil yields empty envelope", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput(nil)
		if out.Message != "" || out.Data == nil || out.Artifacts == nil {
			t.Fatalf("unexpected: %+v", out)
		}
	})

	t.Run("typed passthrough fills nils", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput(nodeOutput{Decision: "go"})
		if out.Decision != "go" || out.Data == nil || out.Artifacts == nil {
			t.Fatalf("unexpected: %+v", out)
		}
	})

	t.Run("map with all fields", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput(map[string]any{
			"decision":  "approve",
			"message":   "looks good",
			"data":      map[string]any{"k": "v"},
			"artifacts": []any{"a.txt", 42},
		})
		if out.Decision != "approve" || out.Message != "looks good" {
			t.Fatalf("decision/message wrong: %+v", out)
		}
		if len(out.Data) != 1 || len(out.Artifacts) != 2 || out.Artifacts[1] != "42" {
			t.Fatalf("data/artifacts wrong: %+v", out)
		}
	})

	t.Run("message non-string coerced", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput(map[string]any{"message": 99, "artifacts": []string{"x"}})
		if out.Message != "99" || len(out.Artifacts) != 1 {
			t.Fatalf("unexpected: %+v", out)
		}
	})

	t.Run("non-map non-typed yields default", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput("plain string")
		if out.Message != "" || len(out.Data) != 0 {
			t.Fatalf("unexpected: %+v", out)
		}
	})
}

func TestHasMeaningfulNodeOutput(t *testing.T) {
	t.Parallel()
	if hasMeaningfulNodeOutput(nodeOutput{}) {
		t.Fatal("empty output should not be meaningful")
	}
	if !hasMeaningfulNodeOutput(nodeOutput{Message: "hi"}) {
		t.Fatal("message should be meaningful")
	}
	if !hasMeaningfulNodeOutput(normalizeNodeOutput(map[string]any{"decision": "go"})) {
		t.Fatal("decision should be meaningful")
	}
	if hasMeaningfulNodeOutput(normalizeNodeOutput(map[string]any{"message": "  "})) {
		t.Fatal("blank message should not be meaningful")
	}
	if !hasMeaningfulNodeOutput(nodeOutput{Data: map[string]any{"k": 1}}) {
		t.Fatal("data should be meaningful")
	}
}

func TestHasMeaningfulRawOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  any
		want bool
	}{
		{"nil", nil, false},
		{"non-map is meaningful", "hello", true},
		{"empty map", map[string]any{}, false},
		{"decision set", map[string]any{"decision": "go"}, true},
		{"blank message ignored", map[string]any{"message": "   "}, false},
		{"empty data ignored", map[string]any{"data": map[string]any{}}, false},
		{"non-empty data", map[string]any{"data": map[string]any{"k": 1}}, true},
		{"empty artifacts ignored", map[string]any{"artifacts": []any{}}, false},
		{"non-empty artifacts", map[string]any{"artifacts": []string{"x"}}, true},
		{"unknown key", map[string]any{"weird": 1}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := hasMeaningfulRawOutput(tc.raw); got != tc.want {
				t.Fatalf("hasMeaningfulRawOutput(%v) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestCanonicalNodeOutputText(t *testing.T) {
	t.Parallel()
	got := canonicalNodeOutputText(map[string]any{"message": "hi"})
	if !strings.Contains(got, `"message":"hi"`) {
		t.Fatalf("canonical text = %q", got)
	}
	// nil normalizes to the empty envelope, still valid JSON.
	if got := canonicalNodeOutputText(nil); !strings.HasPrefix(got, "{") {
		t.Fatalf("nil canonical text = %q", got)
	}
	t.Run("exact signed output and ordinary arguments", func(t *testing.T) {
		var args map[string]any
		if err := UnmarshalCommunicateArguments([]byte(`{"content":"ok","other":1,"output":{"data":{"id":-9007199254740993}}}`), &args); err != nil {
			t.Fatal(err)
		}
		call, err := ParseCommunicate(args, true, false)
		if err != nil {
			t.Fatal(err)
		}
		id := call.CapturedOutput.(map[string]any)["data"].(map[string]any)["id"]
		if id != json.Number("-9007199254740993") || args["other"] != float64(1) || call.Reply != `{"message":"ok","data":{"id":-9007199254740993},"artifacts":[]}` {
			t.Fatalf("args=%#v call=%+v", args, call)
		}
		if err := UnmarshalCommunicateArguments([]byte(`{"output":`), &args); err == nil {
			t.Fatal("accepted incomplete output")
		}
	})
}

// TestCommunicate_EndTurnWarningGuidanceTracksManagedJobs pins that a
// delegate-only warning does not change with the shell-job lifecycle mode: the
// shell-job completion guidance belongs only to warnings that list a managed
// job. A managed-job warning still reflects whether the session outlives the
// turn.
func TestCommunicate_EndTurnWarningGuidanceTracksManagedJobs(t *testing.T) {
	t.Parallel()
	delegateOnly := []string{"delegate dlg_child"}
	if oneShot, serve := runningJobsEndTurnWarning(delegateOnly, true), runningJobsEndTurnWarning(delegateOnly, false); oneShot != serve {
		t.Fatalf("delegate-only warning changes with turnEndsProcess: one-shot %q, serve %q", oneShot, serve)
	}
	managedJob := []string{"job_1"}
	if oneShot, serve := runningJobsEndTurnWarning(managedJob, true), runningJobsEndTurnWarning(managedJob, false); oneShot == serve {
		t.Fatalf("managed-job warning = %q, want one-shot and serve guidance to differ", oneShot)
	}
}
