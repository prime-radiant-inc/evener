package agent

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Launch: tool policy, ceilings and configuration.

// ---------------------------------------------------------------------------
// hasString
// ---------------------------------------------------------------------------

func TestHasString(t *testing.T) {
	t.Parallel()
	items := []string{"a", "b", "c"}
	if !hasString(items, "b") {
		t.Fatalf("expected true for existing item")
	}
	if hasString(items, "d") {
		t.Fatalf("expected false for non-existing item")
	}
	if hasString(nil, "a") {
		t.Fatalf("expected false for nil slice")
	}
}

// TestCovHasString2 covers hasString.
func TestCovHasString2(t *testing.T) {
	t.Parallel()
	if !hasString([]string{"a", "b", "c"}, "b") {
		t.Fatal("should find b")
	}
	if hasString([]string{"a", "b"}, "x") {
		t.Fatal("should not find x")
	}
	if hasString(nil, "x") {
		t.Fatal("nil should not find")
	}
}

// ---------------------------------------------------------------------------
// appendUniqueStrings
// ---------------------------------------------------------------------------

func TestAppendUniqueStrings(t *testing.T) {
	t.Parallel()
	t.Run("new items added", func(t *testing.T) {
		result := appendUniqueStrings([]string{"a"}, "b", "c")
		if want := []string{"a", "b", "c"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
	t.Run("duplicates skipped", func(t *testing.T) {
		result := appendUniqueStrings([]string{"a", "b"}, "b", "c")
		if want := []string{"a", "b", "c"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
	t.Run("empty and duplicate extras skipped", func(t *testing.T) {
		result := appendUniqueStrings([]string{"a"}, "", "a", "b", "")
		if want := []string{"a", "b"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
	t.Run("nil base", func(t *testing.T) {
		result := appendUniqueStrings(nil, "a", "b")
		if want := []string{"a", "b"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
	t.Run("no extras", func(t *testing.T) {
		result := appendUniqueStrings([]string{"a"})
		if want := []string{"a"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
}

// ---------------------------------------------------------------------------
// removeStrings
// ---------------------------------------------------------------------------

func TestRemoveStrings(t *testing.T) {
	t.Parallel()
	t.Run("items removed", func(t *testing.T) {
		result := removeStrings([]string{"a", "b", "c"}, []string{"b"})
		if len(result) != 2 || result[0] != "a" || result[1] != "c" {
			t.Fatalf("result = %v", result)
		}
	})
	t.Run("no removals returns copy", func(t *testing.T) {
		result := removeStrings([]string{"a", "b"}, nil)
		if len(result) != 2 {
			t.Fatalf("expected 2, got %d", len(result))
		}
		// Should be a copy, not the same slice
		result[0] = "modified"
	})
	t.Run("empty items", func(t *testing.T) {
		result := removeStrings(nil, []string{"a"})
		if len(result) != 0 {
			t.Fatalf("expected 0, got %d", len(result))
		}
	})
	t.Run("remove all", func(t *testing.T) {
		result := removeStrings([]string{"a", "b"}, []string{"a", "b"})
		if len(result) != 0 {
			t.Fatalf("expected 0, got %d", len(result))
		}
	})
}

// TestCovRemoveStrings2 covers removeStrings.
func TestCovRemoveStrings2(t *testing.T) {
	t.Parallel()
	// No removals — copy of input.
	original := []string{"a", "b"}
	got := removeStrings(original, nil)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("no removals: %+v", got)
	}
	got[0] = "mutated"
	if original[0] != "a" {
		t.Fatalf("no-removal result shares storage with input: input=%v", original)
	}
	// Remove some.
	got = removeStrings([]string{"a", "b", "c"}, []string{"b"})
	if len(got) != 2 || got[0] != "a" || got[1] != "c" {
		t.Fatalf("remove b: %+v", got)
	}
	// Remove nothing matching.
	got = removeStrings([]string{"a"}, []string{"x"})
	if len(got) != 1 || got[0] != "a" {
		t.Fatalf("no match: %+v", got)
	}
}

// ---------------------------------------------------------------------------
// ensureRecoveryReader
// ---------------------------------------------------------------------------

func TestEnsureRecoveryReaderNilRegistry(t *testing.T) {
	t.Parallel()
	names := []string{"read_file", "exec_command"}
	result := ensureRecoveryReader(names, nil)
	if len(result) != 2 {
		t.Fatalf("expected 2 (unchanged for nil registry), got %d", len(result))
	}
}

func TestEnsureRecoveryReaderNoRecoveryNeeded(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	names := []string{"read_file", "exec_command"}
	result := ensureRecoveryReader(names, reg)
	if len(result) != 2 {
		t.Fatalf("expected 2 (no recovery needed), got %d", len(result))
	}
}

// TestCovEnsureRecoveryReader covers ensureRecoveryReader.
func TestCovEnsureRecoveryReader(t *testing.T) {
	t.Parallel()
	// nil registry — returns names unchanged.
	got := ensureRecoveryReader([]string{"read_file", "exec_command"}, nil)
	if !slices.Equal(got, []string{"read_file", "exec_command"}) {
		t.Fatalf("nil registry tools = %v, want [read_file exec_command]", got)
	}

	// Non-nil registry without recovery requirement — unchanged.
	reg := tool.NewRegistry()
	got = ensureRecoveryReader([]string{"read_file"}, reg)
	if !slices.Equal(got, []string{"read_file"}) {
		t.Fatalf("no recovery needed: got %+v", got)
	}
}

// ---------------------------------------------------------------------------
// removeRootOnlySubagentTools
// ---------------------------------------------------------------------------

func TestRemoveRootOnlySubagentTools(t *testing.T) {
	t.Parallel()
	input := []string{"read_file", "delegate", "exec_command", "manage_worktree"}
	result := removeRootOnlySubagentTools(input)
	if want := []string{"read_file", "exec_command"}; !slices.Equal(result, want) {
		t.Fatalf("tools after root-only removal = %v, want %v", result, want)
	}
}

// TestCovRootOnlySubagentTools covers rootOnlySubagentTools.
func TestCovRootOnlySubagentTools(t *testing.T) {
	t.Parallel()
	tools := rootOnlySubagentTools()
	if want := []string{"delegate", "manage_worktree"}; !slices.Equal(tools, want) {
		t.Fatalf("root-only tools = %v, want exact ordered list %v", tools, want)
	}
}

// TestCovIsRootOnlySubagentTool covers isRootOnlySubagentTool.
func TestCovIsRootOnlySubagentTool(t *testing.T) {
	t.Parallel()
	if !isRootOnlySubagentTool("delegate") {
		t.Fatal("delegate should be root-only")
	}
	if !isRootOnlySubagentTool("manage_worktree") {
		t.Fatal("manage_worktree should be root-only")
	}
	if isRootOnlySubagentTool("read_file") {
		t.Fatal("read_file should not be root-only")
	}
}

// TestCovProtectedGrantTools covers protectedGrantTools and isProtectedGrantTool.
func TestCovProtectedGrantTools(t *testing.T) {
	t.Parallel()
	tools := protectedGrantTools()
	if want := []string{"ask_user", "urls_add", "urls_remove", startSessionToolName}; !slices.Equal(tools, want) {
		t.Fatalf("protected grant tools = %v, want exact ordered list %v", tools, want)
	}
	for _, name := range []string{"ask_user", "urls_add", "urls_remove", startSessionToolName} {
		if !isProtectedGrantTool(name) {
			t.Fatalf("%s should be protected", name)
		}
	}
	if isProtectedGrantTool("exec_command") {
		t.Fatal("exec_command should not be protected")
	}
}

// ---------------------------------------------------------------------------
// baseSubagentToolPolicy
// ---------------------------------------------------------------------------

func TestBaseSubagentToolPolicyAllTools(t *testing.T) {
	t.Parallel()
	agent := &plugin.Agent{AllTools: true}
	allTools, allowed, denied := baseSubagentToolPolicy(agent, false)
	if !allTools {
		t.Fatalf("expected allTools=true")
	}
	if allowed != nil || denied != nil {
		t.Fatalf("expected nil allowed and denied")
	}
}

func TestBaseSubagentToolPolicyWithTools(t *testing.T) {
	t.Parallel()
	agent := &plugin.Agent{Tools: []string{"read_file", "exec_command"}}
	allTools, allowed, denied := baseSubagentToolPolicy(agent, false)
	if allTools {
		t.Fatalf("expected allTools=false")
	}
	if denied != nil {
		t.Fatalf("expected nil denied")
	}
	if !hasString(allowed, "read_file") || !hasString(allowed, "exec_command") {
		t.Fatalf("expected tools to be in allowed: %v", allowed)
	}
	// task_list and compact_context should be added
	if !hasString(allowed, "task_list") {
		t.Fatalf("expected task_list to be added")
	}
	if !hasString(allowed, "compact_context") {
		t.Fatalf("expected compact_context to be added")
	}
}

func TestBaseSubagentToolPolicyCanDelegate(t *testing.T) {
	t.Parallel()
	allTools, allowed, denied := baseSubagentToolPolicy(nil, true)
	if allTools {
		t.Fatalf("expected allTools=false")
	}
	if allowed != nil {
		t.Fatalf("expected nil allowed for can-delegate untyped")
	}
	for _, kept := range []string{"delegate", "job_watch"} {
		if hasString(denied, kept) {
			t.Fatalf("%s must not be denied for can-delegate untyped (got %v)", kept, denied)
		}
	}
	for _, forbidden := range []string{"ask_user", "urls_add", "urls_remove"} {
		if !hasString(denied, forbidden) {
			t.Fatalf("%s must be denied for every subagent (got %v)", forbidden, denied)
		}
	}
}

func TestBaseSubagentToolPolicyNoDelegate(t *testing.T) {
	t.Parallel()
	allTools, _, denied := baseSubagentToolPolicy(nil, false)
	if allTools {
		t.Fatalf("expected allTools=false")
	}
	if denied == nil {
		t.Fatalf("expected non-nil denied for no-delegate untyped")
	}
}

// ---------------------------------------------------------------------------
// frozenSubagentToolNames
// ---------------------------------------------------------------------------

func TestFrozenSubagentToolNamesAllTools(t *testing.T) {
	t.Parallel()
	result := frozenSubagentToolNames(true, nil, nil)
	if len(result) != 1 || result[0] != "*" {
		t.Fatalf("expected ['*'], got %v", result)
	}
}

func TestFrozenSubagentToolNamesAllowed(t *testing.T) {
	t.Parallel()
	result := frozenSubagentToolNames(false, []string{"read_file"}, nil)
	if len(result) != 1 || result[0] != "read_file" {
		t.Fatalf("expected ['read_file'], got %v", result)
	}
}

func TestFrozenSubagentToolNamesDeniedOnly(t *testing.T) {
	t.Parallel()
	result := frozenSubagentToolNames(false, nil, []string{"delegate"})
	if result != nil {
		t.Fatalf("expected nil for denied-only, got %v", result)
	}
}

func TestFrozenSubagentToolNamesEmpty(t *testing.T) {
	t.Parallel()
	result := frozenSubagentToolNames(false, nil, nil)
	if result != nil {
		t.Fatalf("expected nil for all-empty, got %v", result)
	}
}

// TestCovFrozenSubagentToolNames covers frozenSubagentToolNames.
func TestCovFrozenSubagentToolNames(t *testing.T) {
	t.Parallel()
	// allTools=true.
	got := frozenSubagentToolNames(true, nil, nil)
	if len(got) != 1 || got[0] != "*" {
		t.Fatalf("allTools: %+v", got)
	}
	// Has allowed list.
	allowed := []string{"read_file", "exec_command"}
	got = frozenSubagentToolNames(false, allowed, nil)
	if !slices.Equal(got, []string{"read_file", "exec_command"}) {
		t.Fatalf("allowed frozen names = %v, want [read_file exec_command]", got)
	}
	got[0] = "mutated"
	if allowed[0] != "read_file" {
		t.Fatalf("frozen tool names share storage with allowed input: %v", allowed)
	}
	// Only denied (non-empty).
	got = frozenSubagentToolNames(false, nil, []string{"delegate"})
	if got != nil {
		t.Fatalf("denied only: should be nil, got %+v", got)
	}
	// All empty.
	got = frozenSubagentToolNames(false, nil, nil)
	if got != nil {
		t.Fatalf("empty: should be nil, got %+v", got)
	}
}

// ---------------------------------------------------------------------------
// frozenDelegateSandboxMatches
// ---------------------------------------------------------------------------

func TestFrozenDelegateSandboxMatchesNilNil(t *testing.T) {
	t.Parallel()
	if !frozenDelegateSandboxMatches(nil, nil) {
		t.Fatalf("expected true for nil nil")
	}
}

func TestFrozenDelegateSandboxMatchesNilWant(t *testing.T) {
	t.Parallel()
	if frozenDelegateSandboxMatches(nil, &delegatestore.SandboxSnapshot{}) {
		t.Fatalf("expected false for nil got, non-nil want")
	}
}

// ---------------------------------------------------------------------------
// localEnvPolicyName
// ---------------------------------------------------------------------------

func TestLocalEnvPolicyNameNonLocal(t *testing.T) {
	t.Parallel()
	if localEnvPolicyName(nil) != "" {
		t.Fatalf("expected empty for non-local env")
	}
}

// TestCovLocalEnvPolicyName2 covers localEnvPolicyName.
func TestCovLocalEnvPolicyName2(t *testing.T) {
	t.Parallel()
	// nil env (not a LocalExecutionEnvironment) — empty string.
	if got := localEnvPolicyName(nil); got != "" {
		t.Fatalf("nil env: got %q", got)
	}
}

// ---------------------------------------------------------------------------
// cloneMap
// ---------------------------------------------------------------------------

// TestCovCloneMap2 covers cloneMap.
func TestCovCloneMap2(t *testing.T) {
	t.Parallel()
	// Empty/nil — nil.
	if cloneMap(nil) != nil {
		t.Fatal("nil should return nil")
	}
	if cloneMap(map[string]any{}) != nil {
		t.Fatal("empty should return nil")
	}

	// Valid map.
	original := map[string]any{
		"key": "value",
		"num": 42.0,
		"nested": map[string]any{
			"items": []any{"first", "second"},
		},
	}
	cloned := cloneMap(original)
	if cloned["key"] != "value" || cloned["num"] != 42.0 {
		t.Fatalf("clone mismatch: %+v", cloned)
	}
	// Mutating both the outer and nested clone must not affect the source.
	cloned["key"] = "changed"
	clonedNested := cloned["nested"].(map[string]any)
	clonedNested["items"].([]any)[0] = "changed"
	originalNested := original["nested"].(map[string]any)
	if original["key"] != "value" || originalNested["items"].([]any)[0] != "first" {
		t.Fatalf("mutating deep clone changed source: %+v", original)
	}
}

// ---------------------------------------------------------------------------
// cloneShallowMap
// ---------------------------------------------------------------------------

// TestCovCloneShallowMap covers cloneShallowMap.
func TestCovCloneShallowMap(t *testing.T) {
	t.Parallel()
	// Empty/nil — nil.
	if cloneShallowMap(nil) != nil {
		t.Fatal("nil should return nil")
	}
	if cloneShallowMap(map[string]any{}) != nil {
		t.Fatal("empty should return nil")
	}

	// Valid map.
	original := map[string]any{"key": "value"}
	cloned := cloneShallowMap(original)
	if cloned["key"] != "value" {
		t.Fatalf("clone mismatch: %+v", cloned)
	}
	cloned["key"] = "changed"
	if original["key"] != "value" {
		t.Fatalf("mutating shallow clone changed source map: %+v", original)
	}
}

// ---------------------------------------------------------------------------
// sharedWorkspaceDelegateWarning
// ---------------------------------------------------------------------------

// TestCovSharedWorkspaceDelegateWarning_NilSession covers
// sharedWorkspaceDelegateWarning.
func TestCovSharedWorkspaceDelegateWarning_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.sharedWorkspaceDelegateWarning("") != "" {
		t.Fatal("nil session should return empty")
	}
}

// TestCovSharedWorkspaceDelegateWarning_NilSubagents covers with nil subagents.
func TestCovSharedWorkspaceDelegateWarning_NilSubagents(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.sharedWorkspaceDelegateWarning("") != "" {
		t.Fatal("nil subagents should return empty")
	}
	// With isolation set — should return empty (non-empty isolation skips).
	if s.sharedWorkspaceDelegateWarning("worktree") != "" {
		t.Fatal("non-empty isolation should return empty")
	}
}

// ---------------------------------------------------------------------------
// subagentNeedsCommunicateNudge
// ---------------------------------------------------------------------------

func TestSubagentNeedsCommunicateNudgeNilAgent(t *testing.T) {
	t.Parallel()
	if !subagentNeedsCommunicateNudge(nil) {
		t.Fatalf("expected true for nil agent")
	}
}

func TestSubagentNeedsCommunicateNudgeBuiltinSubagent(t *testing.T) {
	t.Parallel()
	agent := &plugin.Agent{PluginName: "builtin", Name: "subagent"}
	if !subagentNeedsCommunicateNudge(agent) {
		t.Fatalf("expected true for builtin/subagent")
	}
}

func TestSubagentNeedsCommunicateNudgeOtherAgent(t *testing.T) {
	t.Parallel()
	agent := &plugin.Agent{PluginName: "builtin", Name: "other"}
	if subagentNeedsCommunicateNudge(agent) {
		t.Fatalf("expected false for non-subagent agent")
	}
}

// TestCovSubagentNeedsCommunicateNudge covers subagentNeedsCommunicateNudge.
func TestCovSubagentNeedsCommunicateNudge(t *testing.T) {
	t.Parallel()
	// nil agent — true (default subagent).
	if !subagentNeedsCommunicateNudge(nil) {
		t.Fatal("nil agent should need nudge")
	}
}

// ---------------------------------------------------------------------------
// defaultSubagentInstructions constant
// ---------------------------------------------------------------------------

func TestDefaultSubagentInstructions(t *testing.T) {
	t.Parallel()
	if defaultSubagentInstructions == "" {
		t.Fatalf("expected non-empty constant")
	}
}

func TestDefaultDelegatingSubagentInstructions(t *testing.T) {
	t.Parallel()
	if defaultDelegatingSubagentInstructions == "" {
		t.Fatalf("expected non-empty constant")
	}
}

// ---------------------------------------------------------------------------
// rootOnlyJobPresenceTools / rootOnlyWorktreeTools
// ---------------------------------------------------------------------------

func TestRootOnlyJobPresenceTools(t *testing.T) {
	t.Parallel()
	if !hasString(rootOnlyJobPresenceTools, "delegate") {
		t.Fatalf("expected delegate in rootOnlyJobPresenceTools: %v", rootOnlyJobPresenceTools)
	}
}

func TestRootOnlyWorktreeTools(t *testing.T) {
	t.Parallel()
	if !hasString(rootOnlyWorktreeTools, "manage_worktree") {
		t.Fatalf("expected manage_worktree in rootOnlyWorktreeTools: %v", rootOnlyWorktreeTools)
	}
}

// ---------------------------------------------------------------------------
// Delegate tool grant with nil registry
// ---------------------------------------------------------------------------

func TestDelegateToolNameCeilingNilRegistry(t *testing.T) {
	t.Parallel()
	grant := newSubagentToolGrant(nil, false, "", nil, nil, "communicate")
	if grant.ceiling(nil, nil) != nil {
		t.Fatalf("expected nil for nil registry")
	}
}

// Control: disposal and delegate supervision guards.

// ---------------------------------------------------------------------------
// subagent dispose gate
// ---------------------------------------------------------------------------

// TestTrySetDisposeGate covers trySetDisposeGate:
// returns false when running or driving, true and sets gate when quiescent.
func TestTrySetDisposeGate(t *testing.T) {
	t.Parallel()
	sub := &subagent{id: "sub_1"}
	// Quiescent subagent -> gate set, returns true.
	if !sub.trySetDisposeGate() {
		t.Fatal("quiescent subagent should set gate")
	}
	if !sub.disposeGated {
		t.Fatal("disposeGated should be true after trySetDisposeGate")
	}
	// Running subagent -> gate refused.
	sub2 := &subagent{id: "sub_2", running: true}
	if sub2.trySetDisposeGate() {
		t.Fatal("running subagent should not set gate")
	}
	if sub2.disposeGated {
		t.Fatal("disposeGated should not be set on running subagent")
	}
	// Driving subagent -> gate refused.
	sub3 := &subagent{id: "sub_3", driving: true}
	if sub3.trySetDisposeGate() {
		t.Fatal("driving subagent should not set gate")
	}
}

// TestClearDisposeGate covers clearDisposeGate:
// reverses the dispose gate set by trySetDisposeGate.
func TestClearDisposeGate(t *testing.T) {
	t.Parallel()
	sub := &subagent{id: "sub_1", disposeGated: true}
	sub.clearDisposeGate()
	if sub.disposeGated {
		t.Fatal("disposeGated should be false after clearDisposeGate")
	}
	// Clearing an already-cleared gate is a no-op.
	sub.clearDisposeGate()
	if sub.disposeGated {
		t.Fatal("disposeGated should still be false")
	}
}

// ---------------------------------------------------------------------------
// preparedSubagentRun.disposeUnadopted
// ---------------------------------------------------------------------------

func TestPreparedSubagentRunDisposeUnadoptedNil(t *testing.T) {
	t.Parallel()
	var p *preparedSubagentRun
	p.disposeUnadopted() // should be a no-op for nil
}

func TestPreparedSubagentRunDisposeUnadoptedNilSub(t *testing.T) {
	t.Parallel()
	p := &preparedSubagentRun{sub: nil}
	p.disposeUnadopted() // should be a no-op for nil sub
}

// ---------------------------------------------------------------------------
// disposeUnadoptedSubagentSession
// ---------------------------------------------------------------------------

func TestDisposeUnadoptedSubagentSessionNil(t *testing.T) {
	t.Parallel()
	disposeUnadoptedSubagentSession(nil) // should be a no-op
}

// ---------------------------------------------------------------------------
// Session delegate supervision guards
// ---------------------------------------------------------------------------

// TestCovHasPendingDelegateAttentionArmRetry_NilSession covers
// hasPendingDelegateAttentionArmRetry.
func TestCovHasPendingDelegateAttentionArmRetry_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.hasPendingDelegateAttentionArmRetry() {
		t.Fatal("nil session should return false")
	}
}

// TestCovHasPendingDelegateAttentionArmRetry_NoArms covers with no arms.
func TestCovHasPendingDelegateAttentionArmRetry_NoArms(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.hasPendingDelegateAttentionArmRetry() {
		t.Fatal("no arms should return false")
	}
}

// TestCovPendingDelegateAttentionIDs_NilSession covers
// pendingDelegateAttentionIDs.
func TestCovPendingDelegateAttentionIDs_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	ids, err := s.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("nil session: %v", err)
	}
	if ids != nil {
		t.Fatal("nil session should return nil ids")
	}
}

// TestCovDelegateRowsForSession_NilSession covers
// delegateRowsForSession.
func TestCovDelegateRowsForSession_NilSession(t *testing.T) {
	t.Parallel()
	if got := delegateRowsForSession(nil, false); got != nil {
		t.Fatal("nil session should return nil")
	}
	// No controller.
	s := &Session{}
	if got := delegateRowsForSession(s, false); got != nil {
		t.Fatal("no controller should return nil")
	}
}

// Completion: salvage and follow-up projections.

// ---------------------------------------------------------------------------
// delegateSalvagedDraftNote constant
// ---------------------------------------------------------------------------

func TestDelegateSalvagedDraftNote(t *testing.T) {
	t.Parallel()
	if delegateSalvagedDraftNote == "" {
		t.Fatalf("expected non-empty constant")
	}
}

// ---------------------------------------------------------------------------
// followUpProvenance
// ---------------------------------------------------------------------------

// TestCovFollowUpProvenance covers followUpProvenance: nil subagent and nil session.
func TestCovFollowUpProvenance(t *testing.T) {
	t.Parallel()
	// nil subagent — returns clone of input.
	var a *subagent
	input := &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_original", WatchGeneration: "generation_original"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_original"}},
		ChainTruncated: true,
	}
	wantInput := &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_original", WatchGeneration: "generation_original"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_original"}},
		ChainTruncated: true,
	}
	got := a.followUpProvenance(input)
	if got == nil || !reflect.DeepEqual(got, wantInput) {
		t.Fatalf("nil-subagent provenance = %#v, want %#v", got, wantInput)
	}
	got.WatchKeys[0].WatchID = "watch_mutated"
	got.Chain[0].DeliveryID = "delivery_mutated"
	got.ChainTruncated = false
	if !reflect.DeepEqual(input, wantInput) {
		t.Fatalf("nil-subagent result shares storage with input: got %#v, want %#v", input, wantInput)
	}

	// Non-nil subagent with nil sess — returns clone of input.
	a = &subagent{}
	got = a.followUpProvenance(input)
	if got == nil || !reflect.DeepEqual(got, wantInput) {
		t.Fatalf("nil-session provenance = %#v, want %#v", got, wantInput)
	}
	got.WatchKeys[0].WatchGeneration = "generation_mutated"
	got.Chain[0].Kind = "mutated"
	got.ChainTruncated = false
	if !reflect.DeepEqual(input, wantInput) {
		t.Fatalf("nil-session result shares storage with input: got %#v, want %#v", input, wantInput)
	}

	// nil input — nil result (Clone(nil) is nil).
	got = a.followUpProvenance(nil)
	if got != nil {
		t.Fatal("nil input should return nil")
	}
}

// ---------------------------------------------------------------------------
// subagent time fields
// ---------------------------------------------------------------------------

func TestSubagentTimeFields(t *testing.T) {
	t.Parallel()
	now := time.Now()
	sub := &subagent{
		createdAt: now,
		startedAt: now,
	}
	if !sub.createdAt.Equal(now) || !sub.startedAt.Equal(now) {
		t.Fatalf("time fields wrong: %+v", sub)
	}
}

func TestS5Cov_LocalEnvPolicyName(t *testing.T) {
	t.Parallel()
	cases := map[execenv.EnvVarPolicy]string{
		execenv.EnvPolicyAll:      "all",
		execenv.EnvPolicyNone:     "none",
		execenv.EnvPolicyCoreOnly: "core_only",
		execenv.EnvPolicyDefault:  "default",
	}
	for policy, want := range cases {
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		env.EnvPolicy = policy
		if got := localEnvPolicyName(env); got != want {
			t.Errorf("localEnvPolicyName(%v) = %q, want %q", policy, got, want)
		}
	}
	// A non-local environment has no policy label.
	if got := localEnvPolicyName(nil); got != "" {
		t.Errorf("nil env policy name = %q, want empty", got)
	}
}

// uncomparableEnv is an execution environment Go cannot compare with `==`: a
// struct VALUE carrying a map. Nothing calls its methods; the embedded
// interface is there to satisfy the type.
type uncomparableEnv struct {
	execenv.ExecutionEnvironment
	roots map[string]string
}

// Environment ownership is decided by identity — a child settles the
// environment it holds unless that is the very object its live parent works in
// — so the comparison has to answer for any environment a session can run on,
// including a double whose dynamic type `==` refuses to compare.
func TestS5Cov_SameEnvironment(t *testing.T) {
	t.Parallel()
	first := execenv.NewLocalExecutionEnvironment(t.TempDir())
	second := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if !sameEnvironment(first, first) {
		t.Error("an environment is not the same as itself")
	}
	if sameEnvironment(first, second) {
		t.Error("two distinct environments compared equal")
	}
	if sameEnvironment(first, first.WithWorkingDirectory(t.TempDir())) {
		t.Error("a clone compared equal to the environment it was built from")
	}
	if !sameEnvironment(nil, nil) {
		t.Error("two absent environments are not the same")
	}
	if sameEnvironment(first, nil) || sameEnvironment(nil, first) {
		t.Error("an environment compared equal to none at all")
	}
	// `==` would panic on this pair rather than answer.
	one := uncomparableEnv{roots: map[string]string{"a": "b"}}
	if sameEnvironment(one, one) {
		t.Error("an environment nothing can alias compared equal")
	}
	if sameEnvironment(first, one) {
		t.Error("environments of different types compared equal")
	}
}

// w3init_stopHookSession builds a subagent whose session carries a SubagentStop
// command hook emitting the given JSON, so runSubagentStopHook can be exercised.
func w3init_stopHookSession(t *testing.T, hookJSON string) (*subagent, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("continued") })
	subSess := newSession(t, withAdapter(adapter))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "printf '%s' '" + hookJSON + "'",
		Timeout: 5,
	})
	subSess.hookRunner = runner
	return &subagent{id: subSess.id, sess: subSess, status: SubagentRunning}, adapter
}

// A block starts one follow-up turn whose input is the hook's reason, or a
// default when it gave none, with the hook's model context beside it. The run's
// result is that turn's reply.
func TestW3Init_RunSubagentStopHook_BlockedContinues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, hookJSON string
		wantInput      []string
	}{
		{
			name:      "reason and context",
			hookJSON:  `{"decision":"block","reason":"address the feedback","hookSpecificOutput":{"additionalContext":"model context note"},"systemMessage":"user visible note"}`,
			wantInput: []string{"address the feedback", "model context note"},
		},
		{name: "no reason", hookJSON: `{"decision":"block"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sub, adapter := w3init_stopHookSession(t, tc.hookJSON)
			out, err := sub.runSubagentStopHook(context.Background(), "done", nil, nil)
			if err != nil || out != "continued" {
				t.Fatalf("runSubagentStopHook = (%q, %v), want the follow-up turn's reply", out, err)
			}
			requests := adapter.Requests()
			if len(requests) != 1 {
				t.Fatalf("follow-up requests = %d, want 1", len(requests))
			}
			var input strings.Builder
			for _, msg := range requests[0].Messages {
				if msg.Role == llm.RoleUser {
					input.WriteString(msg.Text())
				}
			}
			for _, want := range tc.wantInput {
				if !strings.Contains(input.String(), want) {
					t.Errorf("follow-up input %q lacks %q", input.String(), want)
				}
			}
			sub.sess.mu.Lock()
			turns := slices.Clone(sub.sess.history)
			sub.sess.mu.Unlock()
			i := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.Kind == schema.TurnUserInput })
			if i < 0 || strings.TrimSpace(turns[i].Message.Text()) == "" {
				t.Error("follow-up turn has no input")
			}
		})
	}
}

// TestCovFatalRunGatedSnapshot covers fatalRunGatedSnapshot.
func TestCovFatalRunGatedSnapshot(t *testing.T) {
	t.Parallel()
	// Nil subagent.
	var a *subagent
	if a.fatalRunGatedSnapshot() {
		t.Fatal("nil subagent should return false")
	}

	// Non-nil with flag false.
	a = &subagent{}
	if a.fatalRunGatedSnapshot() {
		t.Fatal("false flag should return false")
	}

	// Non-nil with flag true.
	a = &subagent{fatalRunGated: true}
	if !a.fatalRunGatedSnapshot() {
		t.Fatal("true flag should return true")
	}
}

// TestCovChildFatalRunGated covers childFatalRunGated.
func TestCovChildFatalRunGated(t *testing.T) {
	t.Parallel()
	// Nil session.
	var s *Session
	if s.childFatalRunGated("child1") {
		t.Fatal("nil session should return false")
	}

	// Empty child session ID.
	s = &Session{}
	if s.childFatalRunGated("") {
		t.Fatal("empty child should return false")
	}

	s.subagents = newSubagentManager(nil)
	child := &subagent{id: "child1", fatalRunGated: true}
	s.subagents.track(child)
	if !s.childFatalRunGated("child1") {
		t.Fatal("tracked fatal-gated child should return true")
	}
	if s.childFatalRunGated("other") {
		t.Fatal("unknown child should return false")
	}
}
