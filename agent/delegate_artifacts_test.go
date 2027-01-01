package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
)

func TestAdvertiseArtifactsDir_OnlyWhenPresent(t *testing.T) {
	t.Parallel()
	if got := advertiseArtifactsDir(""); got != "" {
		t.Fatalf("advertiseArtifactsDir(\"\") = %q, want empty", got)
	}
	if got := advertiseArtifactsDir(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Fatalf("advertiseArtifactsDir(missing) = %q, want empty", got)
	}
	dir := t.TempDir()
	if got := advertiseArtifactsDir(dir); got != dir {
		t.Fatalf("advertiseArtifactsDir(existing) = %q, want %q", got, dir)
	}
	file := filepath.Join(t.TempDir(), "regular")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if got := advertiseArtifactsDir(file); got != "" {
		t.Fatalf("advertiseArtifactsDir(regular file) = %q, want empty", got)
	}
}

// TestCreateDelegate_CreationResultNamesArtifactsDir pins the issue's core
// contract: every delegation gets its own durable artifacts directory at
// creation, the delegate tool's creation result names it, a report written
// there is readable, and the existing session-artifact disposal removes it.
func TestCreateDelegate_CreationResultNamesArtifactsDir(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)

	out, err := delegateCreateTool(context.Background(), root, map[string]any{
		"prompt":               "write your report into your artifacts directory",
		"delegation_allowance": 0,
	}, 30000)
	if err != nil {
		t.Fatalf("delegateCreateTool: %v", err)
	}
	var result delegateCreateResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("unmarshal create result: %v\n%s", err, out)
	}
	if result.ChildSessionID == "" {
		t.Fatalf("create result has no child session id: %s", out)
	}
	want, err := delegatestore.ArtifactsDir(root.stateDir, result.ChildSessionID)
	if err != nil {
		t.Fatalf("delegatestore.ArtifactsDir: %v", err)
	}
	if result.ArtifactsDir != want {
		t.Fatalf("creation result artifacts_dir = %q, want %q", result.ArtifactsDir, want)
	}
	// It must sit under the delegation's own state, not a shared scratch base.
	if !strings.HasPrefix(result.ArtifactsDir, filepath.Join(root.stateDir, schema.SessionsSubdir, result.ChildSessionID)+string(filepath.Separator)) {
		t.Fatalf("artifacts dir %q is not under the delegation's session state", result.ArtifactsDir)
	}
	if info, err := os.Stat(result.ArtifactsDir); err != nil || !info.IsDir() {
		t.Fatalf("artifacts dir was not created: err=%v", err)
	}

	// A report the delegate writes into its own dir is readable by the
	// controller, then absent after the delegation's state is disposed.
	report := filepath.Join(result.ArtifactsDir, "report.md")
	if err := os.WriteFile(report, []byte("findings"), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	if got, err := os.ReadFile(report); err != nil || string(got) != "findings" {
		t.Fatalf("read report = %q err=%v, want findings", got, err)
	}

	root.Close()
	if err := delegatestore.RemoveArtifactsDir(root.stateDir, result.ChildSessionID); err != nil {
		t.Fatalf("delegatestore.RemoveArtifactsDir: %v", err)
	}
	if _, err := os.Stat(result.ArtifactsDir); !os.IsNotExist(err) {
		t.Fatalf("artifacts dir survived session-artifact disposal: err=%v", err)
	}
}

// TestDisposeUnadoptedSubagentSession_RemovesArtifactsDir pins that a delegate
// disposed before adoption takes its artifacts with it, via the existing
// unadopted-child disposal path.
func TestDisposeUnadoptedSubagentSession_RemovesArtifactsDir(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	_, _, _, prepared := prepareCommittedUnadoptedDelegate(t, root, "disposed before adoption")

	childID := prepared.sub.sess.id
	dir, err := delegatestore.EnsureArtifactsDir(root.stateDir, childID)
	if err != nil {
		t.Fatalf("delegatestore.EnsureArtifactsDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte("findings"), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}

	disposeUnadoptedSubagentSession(prepared.sub.sess)

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("artifacts dir survived unadopted-child disposal: err=%v", err)
	}
}

// TestMarshalDelegateCreateResult_KeepsArtifactsDirWithinBound pins the
// bounded-result contract: artifacts_dir is the delegation's routing path, so
// the marshaler drops every supplementary field before it and keeps the path
// whenever the core can still fit.
func TestMarshalDelegateCreateResult_KeepsArtifactsDirWithinBound(t *testing.T) {
	t.Parallel()
	in := delegateCreateResult{
		DelegateID:     "dlg_bounded",
		ChildSessionID: "sess_child",
		Type:           "delegate",
		Status:         "failed",
		TranscriptRef:  "local:sess_child",
		ArtifactsDir:   "/state/sessions/sess_child/artifacts",
		StartError:     strings.Repeat("oversized post-commit diagnostic ", 200),
		Warnings:       []string{strings.Repeat("w", 600)},
		Model:          "openai/gpt-5.2",
	}
	out, err := marshalDelegateCreateResult(in, jobToolResultMinJSONChars)
	if err != nil {
		t.Fatalf("marshalDelegateCreateResult: %v", err)
	}
	if got := utf8.RuneCount([]byte(out)); got > jobToolResultMinJSONChars {
		t.Fatalf("bounded result length = %d, want <= %d", got, jobToolResultMinJSONChars)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &fields); err != nil {
		t.Fatalf("decode bounded result %q: %v", out, err)
	}
	if _, ok := fields["artifacts_dir"]; !ok {
		t.Fatalf("bounded result dropped artifacts_dir: %s", out)
	}
	if _, ok := fields["error"]; ok {
		t.Fatalf("bounded result retained oversized error diagnostic: %s", out)
	}
}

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

// TestCreateDelegate_ConstructFailureRemovesArtifactsDir pins the leak fix: a
// start that dies during construction (before a child run exists to dispose)
// must take the just-created artifacts directory with it.
func TestCreateDelegate_ConstructFailureRemovesArtifactsDir(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			return errors.New("injected construct failure")
		}
		return nil
	}
	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "fail during construction",
		DelegationAllowance: new(0),
	})
	if result.Err == nil {
		t.Fatalf("createDelegate err = nil, want construct failure")
	}
	if result.ChildSessionID == "" {
		t.Fatalf("construct failure returned no child session id: %#v", result)
	}
	if result.ArtifactsDir != "" {
		t.Fatalf("construct failure advertised a removed artifacts dir: %q", result.ArtifactsDir)
	}
	dir, err := delegatestore.ArtifactsDir(root.stateDir, result.ChildSessionID)
	if err != nil {
		t.Fatalf("delegatestore.ArtifactsDir: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("artifacts dir leaked after construct failure: err=%v", err)
	}
	sessionDir, err := schema.SessionDir(root.stateDir, result.ChildSessionID)
	if err != nil {
		t.Fatalf("schema.SessionDir: %v", err)
	}
	if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
		t.Fatalf("empty session dir residue after construct failure: err=%v", err)
	}
}
