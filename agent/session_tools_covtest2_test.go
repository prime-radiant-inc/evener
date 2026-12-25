package agent

import (
	"strings"
	"testing"
)

// TestMarshalDelegateCreateResult_DropsOptionalFieldsInOrder pins the order a
// result too long for its bound sheds optional fields: diagnostics first, the
// delegate's identity never. Each bound fits the result exactly once the first
// n fields are gone, so dropping another field, or dropping them in another
// order, returns a different result.
func TestMarshalDelegateCreateResult_DropsOptionalFieldsInOrder(t *testing.T) {
	t.Parallel()
	out := delegateCreateResult{
		DelegateID:     "dlg_123",
		ChildSessionID: "sess_123",
		Type:           "general",
		Status:         "created",
		Model:          strings.Repeat("m", 100),
		Sandbox:        &delegateSandboxReport{Mode: strings.Repeat("s", 100)},
		Worktree:       &delegateWorktreeReport{Branch: strings.Repeat("w", 100)},
		Warnings:       []string{strings.Repeat("z", 100)},
		StartError:     strings.Repeat("e", 100),
		ArtifactsDir:   strings.Repeat("a", 100),
	}
	const unbounded = 10000
	remaining := out
	for _, step := range []struct {
		name string
		drop func(*delegateCreateResult)
	}{
		{"nothing", func(*delegateCreateResult) {}},
		{"start error", func(r *delegateCreateResult) { r.StartError = "" }},
		{"warnings", func(r *delegateCreateResult) { r.Warnings = nil }},
		{"worktree", func(r *delegateCreateResult) { r.Worktree = nil }},
		{"artifacts dir", func(r *delegateCreateResult) { r.ArtifactsDir = "" }},
		{"model", func(r *delegateCreateResult) { r.Model = "" }},
		{"sandbox", func(r *delegateCreateResult) { r.Sandbox = nil }},
	} {
		step.drop(&remaining)
		want, err := marshalDelegateCreateResult(remaining, unbounded)
		if err != nil {
			t.Fatalf("%s: marshal expected result: %v", step.name, err)
		}
		got, err := marshalDelegateCreateResult(out, len(want))
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got != want {
			t.Fatalf("bound %d, after dropping %s:\n got %s\nwant %s", len(want), step.name, got, want)
		}
	}
}

// TestResultToolName covers the resultToolName helper.
func TestResultToolName(t *testing.T) {
	t.Parallel()
	t.Run("default", func(t *testing.T) {
		s := &Session{}
		if got := s.resultToolName(); got != "communicate" {
			t.Fatalf("expected 'communicate', got %q", got)
		}
	})
	t.Run("custom", func(t *testing.T) {
		s := &Session{cfg: SessionConfig{ResultToolName: "custom_tool"}}
		if got := s.resultToolName(); got != "custom_tool" {
			t.Fatalf("expected 'custom_tool', got %q", got)
		}
	})
}
