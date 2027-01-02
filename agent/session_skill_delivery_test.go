package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/bundled"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestSkillDelivery_CompleteBody drives the tool route against the real
// session and compares the decoded instruction bytes in the second provider
// request to the original long fixture, independent of the rendering logic.
// The fixture exceeds the removed 32,000-character default tail policy.
func TestSkillDelivery_CompleteBody(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	markGitRoot(t, root)
	body := strings.Repeat("BODY_7f2a complete delivery line\n", 2000)
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\n"+body)
	source := filepath.Join(root, "skills", "opaque", "SKILL.md")
	adapter := newSingleRoundSkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	if len(adapter.Requests()) != 2 {
		t.Fatalf("requests=%d", len(adapter.Requests()))
	}
	requireSingleEnvelope(t, adapter.Requests()[1], "opaque", body, source)
}

// TestSkillDelivery_ConfiguredOutputLimit proves an explicit configured
// use_skill output limit produces a complete-delivery failure — an error
// result, a typed output_limit outcome, and no partial-success state — rather
// than truncated instructions.
func TestSkillDelivery_ConfiguredOutputLimit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeOpaqueSkill(t, root)
	adapter := newSingleRoundSkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root,
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"use_skill": {MaxChars: 16, Strategy: schema.TruncTail},
			},
		}))
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if len(adapter.Requests()) != 2 {
		t.Fatalf("requests=%d", len(adapter.Requests()))
	}
	// The model received a failure result, not partial instructions.
	errorSeen := false
	for _, msg := range adapter.Requests()[1].Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == "skill-1" {
				content, _ := part.ToolResult.Content.(string)
				if part.ToolResult.IsError && !strings.Contains(content, "BODY_7f2a") {
					errorSeen = true
				}
			}
		}
	}
	if !errorSeen {
		t.Fatal("configured limit did not produce a complete-delivery failure result")
	}
	if names := skillActivatedEventNames(*evs); len(names) != 0 {
		t.Fatalf("failed delivery emitted success events: %v", names)
	}
	if got := lifecycleInventory(s); len(got) != 0 {
		t.Fatalf("failed output shaping left an inventory record: %+v", got)
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("failed output shaping left a pending obligation: %+v", got)
	}
	failedOutcome := false
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.ToolCallID == "skill-1" && outcome.Status == "failed" && outcome.ErrorCode == "output_limit" {
				failedOutcome = true
			}
		}
	}
	if !failedOutcome {
		t.Fatal("no typed output_limit failure outcome recorded")
	}
}

// TestSkillDelivery_MandatoryBudgetFailure proves a request whose mandatory
// content plus current activation cannot fit the model window fails dispatch
// visibly: no truncated protected body, no success event, no inventory record.
func TestSkillDelivery_MandatoryBudgetFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	body := strings.Repeat("BODY_7f2a complete delivery line\n", 2000)
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\n"+body)
	adapter := newSingleRoundSkillAdapter()
	// The window admits the first request but not the complete activation.
	profile := withContextWindow(newAnthropicProfile("claude-test"), 2000)
	s := newAnthropicSkillSession(t, adapter, root, withProfile(profile))
	evs, stop := captureEvents(s)
	_, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil)
	stop()
	if err == nil && !hasEventKind(*evs, events.EventError) {
		t.Fatal("over-budget dispatch did not fail visibly")
	}
	if names := skillActivatedEventNames(*evs); len(names) != 0 {
		t.Fatalf("budget failure emitted success events: %v", names)
	}
	if got := lifecycleInventory(s); len(got) != 0 {
		t.Fatalf("budget failure recorded inventory: %+v", got)
	}
	// No request ever carried a truncated protected body.
	for _, req := range adapter.Requests() {
		for _, env := range requestSkillEnvelopes(t, req) {
			if env.Doc.Instructions != body {
				t.Fatalf("dispatch carried a truncated body (%d of %d bytes)", len(env.Doc.Instructions), len(body))
			}
		}
	}
}

// TestSkillDelivery_FailedReinvocationPreservesInventory deletes the source
// after a successful activation: the failed reinvocation records a typed
// failure and the earlier successful inventory entry survives unchanged.
func TestSkillDelivery_FailedReinvocationPreservesInventory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	_, source := writeOpaqueSkill(t, root)
	adapter := newRepeatedSkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root)
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	before := lifecycleInventory(s)["opaque"]
	if before.Ordinary == nil {
		t.Fatal("first activation recorded no inventory")
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProcessInput(context.Background(), "REQUEST_again", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	after := lifecycleInventory(s)["opaque"]
	if after.Ordinary == nil || *after.Ordinary != *before.Ordinary {
		t.Fatalf("failed reinvocation changed the earlier record: before=%+v after=%+v", before.Ordinary, after.Ordinary)
	}
	failedOutcome := false
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.Status == "failed" && outcome.ErrorCode == "source_missing" {
				failedOutcome = true
			}
		}
	}
	if !failedOutcome {
		t.Fatal("failed reinvocation recorded no typed source_missing outcome")
	}
	if names := skillActivatedEventNames(*evs); len(names) != 1 {
		t.Fatalf("activation events = %v, want exactly the first delivery", names)
	}
}

// TestSkillDelivery_UserReinvocationRecordsAuthorization deletes nothing and
// keeps the body unchanged: a model-route activation records no user
// authorization, then an explicit user re-invocation of the SAME body reuses
// the retained content but must still record its source-scoped user
// authorization. That provenance is what keeps the compaction reload route
// open once the source disables model invocation.
func TestSkillDelivery_UserReinvocationRecordsAuthorization(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	adapter := newSingleRoundSkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root)
	evs, stop := captureEvents(s)
	// The model route activates without any user authorization.
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	if got := lifecycleInventory(s)["opaque"].Ordinary; got == nil || got.UserAuthorized {
		t.Fatalf("model activation recorded user authorization: %+v", got)
	}
	// The explicit user re-invocation names the same unchanged body.
	if _, err := s.ProcessInput(context.Background(), "/opaque REQUEST_again", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	ordinary := lifecycleInventory(s)["opaque"].Ordinary
	if ordinary == nil || !ordinary.UserAuthorized || ordinary.Route != "user_slash" {
		t.Fatalf("user re-invocation did not record its authorization: %+v", ordinary)
	}
	if len(adapter.Requests()) != 3 {
		t.Fatalf("requests=%d, want the activation round, its commit, and the user dispatch", len(adapter.Requests()))
	}
	// The unchanged body was not re-delivered: the user dispatch carries the
	// single retained carrier, and no new-body event fired for the reuse.
	requireSingleEnvelope(t, adapter.Requests()[2], "opaque", body, source)
	if names := skillActivatedEventNames(*evs); len(names) != 1 || names[0] != "opaque" {
		t.Fatalf("activation events = %v, want only the model activation's new-body event", names)
	}
	// The source now disables model invocation; only the recorded user
	// authorization keeps a compaction reload of the recorded source allowed.
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\ndisable-model-invocation: true\n---\n"+body)
	identity := ordinary.Identity
	if _, err := s.prepareSkillActivations(context.Background(), []skillstate.Invocation{{
		Name: "opaque", Source: &identity, Route: "compaction_reload",
	}}); err != nil {
		t.Fatalf("authorized compaction reload denied after the source disabled model invocation: %v", err)
	}
}

// TestSkillDelivery_PreDispatchCompaction proves a new activation's carrier
// survives a real pre-dispatch compaction that keeps it in the retained tail:
// the dispatch still carries exactly one complete current body.
func TestSkillDelivery_PreDispatchCompaction(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	adapter := newSingleRoundSkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root)
	seedNumberedSessionHistory(t, s, 12)
	// Fold after the activation's tool call executed, before the next dispatch.
	var folded atomic.Bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.execToolCheckpoint = func(name string) {
			if name == "after_execute" && !folded.Swap(true) {
				if err := s.Compact(context.Background()); err != nil {
					t.Errorf("pre-dispatch compaction: %v", err)
				}
			}
		}
	})
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if !folded.Load() {
		t.Fatal("the pre-dispatch compaction never ran")
	}
	if len(adapter.Requests()) != 2 {
		t.Fatalf("requests=%d", len(adapter.Requests()))
	}
	requireSingleEnvelope(t, adapter.Requests()[1], "opaque", body, source)
	if names := skillActivatedEventNames(*evs); len(names) != 1 || names[0] != "opaque" {
		t.Fatalf("activation events = %v, want [opaque]", names)
	}
}

// TestSkillDelivery_RevalidateAfterFold is the dedupe-revalidation contract:
// a first complete activation, a second use_skill with a provisional
// already-present result, then a real fold that removes the old carrier
// before the next dispatch. The next real provider request must carry exactly
// one complete current body through a typed causal notification, and the
// provisional outcome is corrected without a second new-body event.
func TestSkillDelivery_RevalidateAfterFold(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	s, adapter := newRevalidationSkillSession(t, root)
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	if got := lifecycleInventory(s)["opaque"].Ordinary; got == nil {
		t.Fatal("first activation did not commit")
	}
	// The second use_skill hits the provisional already-present path.
	var folded atomic.Bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.execToolCheckpoint = func(name string) {
			if name == "after_execute" && !folded.Swap(true) {
				if err := s.Compact(context.Background()); err != nil {
					t.Errorf("carrier-removing fold: %v", err)
				}
			}
		}
	})
	if _, err := s.ProcessInput(context.Background(), "REQUEST_again", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if !folded.Load() {
		t.Fatal("the carrier-removing fold never ran")
	}
	if len(adapter.Requests()) != 4 {
		t.Fatalf("requests=%d", len(adapter.Requests()))
	}
	// The provisional result carried a brief notice, not a second body copy.
	var provisional string
	for _, msg := range adapter.Requests()[3].Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == "skill-2" {
				provisional, _ = part.ToolResult.Content.(string)
			}
		}
	}
	if strings.Contains(provisional, "<skill-context>") {
		t.Fatal("provisional already-present result repeated the body")
	}
	// The fold removed the old carrier; the final dispatch re-admitted exactly
	// one complete current body.
	requireSingleEnvelope(t, adapter.Requests()[3], "opaque", body, source)
	// The corrected outcome links the original second invocation.
	var secondInvocation string
	for _, state := range skillTurnStates(s) {
		for _, obligation := range state.Obligations {
			if obligation.ToolCallID == "skill-2" {
				secondInvocation = obligation.InvocationID
			}
		}
	}
	if secondInvocation == "" {
		t.Fatal("provisional activation recorded no typed obligation")
	}
	corrected := false
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.InvocationID == secondInvocation && outcome.Status == "delivered" {
				corrected = true
			}
		}
	}
	if !corrected {
		t.Fatal("no causal corrected outcome for the revalidated delivery")
	}
	if names := skillActivatedEventNames(*evs); len(names) != 1 {
		t.Fatalf("activation events = %v, want exactly one new-body event", names)
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("obligations outstanding after admission: %+v", got)
	}
}

// TestSkillDelivery_ChangedSourceBeforeDispatch changes the source between the
// provisional result and the dispatch with the old carrier folded away: the
// revalidation delivers the complete CURRENT content with an explicit change
// notice, never a false already-present delivery of stale bytes.
func TestSkillDelivery_ChangedSourceBeforeDispatch(t *testing.T) {
	t.Parallel()
	root, _, source := newOpaqueSkillProject(t)
	newBody := strings.Repeat("BODY_9c1e changed\n", 64)
	s, adapter := newRevalidationSkillSession(t, root)
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	// Change the source and remove the old carrier between the provisional
	// result and the next dispatch.
	var swapped atomic.Bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.execToolCheckpoint = func(name string) {
			if name == "after_execute" && !swapped.Swap(true) {
				if err := os.WriteFile(source, []byte("---\nname: opaque\ndescription: fixture\n---\n"+newBody), 0o644); err != nil {
					t.Errorf("rewrite source: %v", err)
				}
				if err := s.Compact(context.Background()); err != nil {
					t.Errorf("carrier-removing fold: %v", err)
				}
			}
		}
	})
	if _, err := s.ProcessInput(context.Background(), "REQUEST_again", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if !swapped.Load() {
		t.Fatal("the source change never landed")
	}
	if len(adapter.Requests()) != 4 {
		t.Fatalf("requests=%d", len(adapter.Requests()))
	}
	// The final dispatch carries exactly one complete CURRENT body.
	delivered := requireSingleEnvelope(t, adapter.Requests()[3], "opaque", newBody, source)
	renderedHash := sha256.Sum256([]byte(delivered.Raw))
	// The corrected outcome records the changed identity (and its notice).
	corrected := false
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.Status == "delivered" && outcome.Identity.RenderedDigest == hex.EncodeToString(renderedHash[:]) {
				corrected = true
			}
		}
	}
	if !corrected {
		t.Fatal("no corrected outcome recorded the changed content")
	}
	ordinary := lifecycleInventory(s)["opaque"].Ordinary
	if ordinary == nil || ordinary.Identity.RenderedDigest != hex.EncodeToString(renderedHash[:]) {
		t.Fatalf("inventory did not advance to the changed content: %+v", ordinary)
	}
	if names := skillActivatedEventNames(*evs); len(names) != 2 {
		t.Fatalf("activation events = %v, want one per genuinely new body", names)
	}
}

// TestSkillDelivery_ChangedSourceRecordsPreviousProvenance pins the
// changed-content delivery outcome's provenance: the outcome that supersedes
// the earlier provisional activation records both the identity the model last
// saw and that record's controls, so the change's history is auditable from the
// outcome alone.
func TestSkillDelivery_ChangedSourceRecordsPreviousProvenance(t *testing.T) {
	t.Parallel()
	root, _, source := newOpaqueSkillProject(t)
	newBody := strings.Repeat("BODY_9c1e changed\n", 64)
	s, adapter := newRevalidationSkillSession(t, root)
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	before := lifecycleInventory(s)["opaque"].Ordinary
	if before == nil {
		t.Fatal("test setup: the first activation recorded no inventory")
	}
	// Change the source and remove the old carrier between the provisional
	// result and the next dispatch.
	var swapped atomic.Bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.execToolCheckpoint = func(name string) {
			if name == "after_execute" && !swapped.Swap(true) {
				if err := os.WriteFile(source, []byte("---\nname: opaque\ndescription: fixture\n---\n"+newBody), 0o644); err != nil {
					t.Errorf("rewrite source: %v", err)
				}
				if err := s.Compact(context.Background()); err != nil {
					t.Errorf("carrier-removing fold: %v", err)
				}
			}
		}
	})
	if _, err := s.ProcessInput(context.Background(), "REQUEST_again", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if !swapped.Load() {
		t.Fatal("the source change never landed")
	}
	if len(adapter.Requests()) != 4 {
		t.Fatalf("requests=%d", len(adapter.Requests()))
	}
	delivered := requireSingleEnvelope(t, adapter.Requests()[3], "opaque", newBody, source)
	renderedHash := sha256.Sum256([]byte(delivered.Raw))
	var corrected *schema.SkillActivationOutcome
	for _, state := range skillTurnStates(s) {
		for i := range state.Outcomes {
			outcome := state.Outcomes[i]
			if outcome.Status == "delivered" && outcome.Identity.RenderedDigest == hex.EncodeToString(renderedHash[:]) {
				copied := outcome
				corrected = &copied
			}
		}
	}
	if corrected == nil {
		t.Fatal("no corrected outcome recorded the changed content")
	}
	if corrected.PreviousIdentity == nil || *corrected.PreviousIdentity != before.Identity {
		t.Fatalf("outcome previous identity = %+v, want the pre-change identity %+v", corrected.PreviousIdentity, before.Identity)
	}
	if corrected.PreviousControls == nil || *corrected.PreviousControls != before.Controls {
		t.Fatalf("outcome previous controls = %+v, want the pre-change controls %+v", corrected.PreviousControls, before.Controls)
	}
	if names := skillActivatedEventNames(*evs); len(names) != 2 {
		t.Fatalf("activation events = %v, want one per genuinely new body", names)
	}
}

// TestSkillDelivery_DeletedSourceBeforeDispatch deletes the source between the
// provisional result and the dispatch with the old carrier folded away: the
// revalidation fails explicitly with a typed outcome — never a false delivery.
func TestSkillDelivery_DeletedSourceBeforeDispatch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	_, source := writeOpaqueSkill(t, root)
	s, adapter := newRevalidationSkillSession(t, root)
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	before := lifecycleInventory(s)["opaque"]
	var removed atomic.Bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.execToolCheckpoint = func(name string) {
			if name == "after_execute" && !removed.Swap(true) {
				if err := os.Remove(source); err != nil {
					t.Errorf("remove source: %v", err)
				}
				if err := s.Compact(context.Background()); err != nil {
					t.Errorf("carrier-removing fold: %v", err)
				}
			}
		}
	})
	if _, err := s.ProcessInput(context.Background(), "REQUEST_again", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if !removed.Load() {
		t.Fatal("the source removal never landed")
	}
	if len(adapter.Requests()) != 4 {
		t.Fatalf("requests=%d", len(adapter.Requests()))
	}
	// No false delivery: the final request carries no envelope for the deleted
	// source, and the typed failure supersedes the provisional outcome.
	if envs := requestSkillEnvelopes(t, adapter.Requests()[3]); len(envs) != 0 {
		t.Fatalf("deleted source delivered %d envelopes", len(envs))
	}
	failedOutcome := false
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.Status == "failed" && outcome.ErrorCode == "source_missing" {
				failedOutcome = true
			}
		}
	}
	if !failedOutcome {
		t.Fatal("no typed source_missing failure outcome for the deleted source")
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("failed delivery left obligations: %+v", got)
	}
	// The earlier successful record survives; no new success event fired.
	if after := lifecycleInventory(s)["opaque"]; after.Ordinary == nil || *after.Ordinary != *before.Ordinary {
		t.Fatalf("failed reload changed the earlier record: %+v", after.Ordinary)
	}
	if names := skillActivatedEventNames(*evs); len(names) != 1 {
		t.Fatalf("activation events = %v, want exactly the first delivery", names)
	}
}

// TestSkillDelivery_FailedReloadNotifiesNextDispatch is the restore-window
// failure path at the provider boundary: a delivery obligation is pending
// (the state a restart restores from metadata), its carrier is not in the
// retained history, and its recorded source no longer resolves. The dispatch
// seam records the typed failure and finalizes the obligation — and the very
// request that dispatch sends must carry the failure explanation, not some
// later continuation. With no compaction handoff pending, nothing else
// rebuilds the request after the notification is appended, so this asserts
// on the captured provider request, not on prose.
func TestSkillDelivery_FailedReloadNotifiesNextDispatch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	missing := filepath.Join(root, "skills", "opaque", "SKILL.md")
	adapter := newCommunicateOnlySkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root)
	// The restored-window state: an obligation whose carrier never joined the
	// retained history and whose source is gone. persistSkillToolObligations
	// is the same seam the tool route records obligations through.
	obligation := schema.SkillDeliveryObligation{
		InvocationID: "inv-restore-window",
		ToolCallID:   "skill-1",
		Identity: schema.SkillContentIdentity{
			Name:           "opaque",
			DeclaredName:   "opaque",
			Source:         missing,
			FileDigest:     "restored-file",
			RenderedDigest: "restored-render",
		},
		Route: "model_tool",
	}
	if err := s.persistSkillToolObligations(&schema.SkillTurnState{Obligations: []schema.SkillDeliveryObligation{obligation}}); err != nil {
		t.Fatalf("record restored obligation: %v", err)
	}
	if _, err := s.ProcessInput(context.Background(), "REQUEST_next", nil); err != nil {
		t.Fatal(err)
	}
	if len(adapter.Requests()) != 1 {
		t.Fatalf("requests=%d", len(adapter.Requests()))
	}
	explanationSeen := false
	for _, msg := range adapter.Requests()[0].Messages {
		for _, part := range msg.Content {
			// The explanation is machinery the session manufactured; its
			// part must carry the flag.
			if part.Kind == llm.ContentText && strings.Contains(part.Text, `Skill "opaque" is no longer available from `+missing) && part.Machinery {
				explanationSeen = true
			}
		}
	}
	if !explanationSeen {
		t.Fatal("the dispatch that finalized the failed reload never carried the failure explanation to the model")
	}
	// The failure still finalizes exactly as before: typed outcome, no pending
	// obligation, no false delivery, no success event.
	failedOutcome := false
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.InvocationID == "inv-restore-window" && outcome.Status == "failed" && outcome.ErrorCode == "source_missing" {
				failedOutcome = true
			}
		}
	}
	if !failedOutcome {
		t.Fatal("no typed source_missing failure outcome for the unrestorable source")
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("failed reload left obligations: %+v", got)
	}
	if got := lifecycleInventory(s); len(got) != 0 {
		t.Fatalf("failed reload recorded inventory: %+v", got)
	}
}

// TestSkillDelivery_RestoreRechecksAvailability proves a resume rechecks the
// session's current skill availability before accepting a retained
// gardening-memory activation. A session that lost the save tools records the
// typed policy_denied failure instead of a successful activation, while a
// capable session still finalizes the retained body without re-emitting it.
func TestSkillDelivery_RestoreRechecksAvailability(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		disable bool
		revoke  string
	}{
		{name: "disabled-denies", disable: true},
		{name: "revoked-save-tool-denies", revoke: "memory_write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			memoryRoot, history := t.TempDir(), t.TempDir()
			calls := 0
			adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
				calls++
				if calls == 1 {
					return agenttest.ToolCallResponse(useSkillCall("garden-1", "gardening-memory"))
				}
				return agenttest.FinalResponse("resumed")
			}}
			s := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
				MaxSubagentDepth:      1,
				StateDir:              history,
				MemoryStateRoot:       memoryRoot,
				MemoryProjectID:       "fixture-project",
				MaxToolRoundsPerInput: 1,
			}), withProfile(newAnthropicProfile("claude-test")))
			_, err := s.ProcessInput(context.Background(), "stage gardening activation", nil)
			requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 1, true)
			obligations := lifecycleObligations(s)
			if len(obligations) != 1 {
				t.Fatalf("staged obligations=%+v, want one", obligations)
			}
			staged := obligations[0]
			if got := lifecycleInventory(s); len(got) != 0 {
				t.Fatalf("staging recorded inventory: %+v", got)
			}
			retained := recordedSkillEnvelopes(t, s)
			if len(retained) != 1 {
				t.Fatalf("retained envelopes=%d, want one", len(retained))
			}
			saved, err := schema.LoadSessionMeta(history, s.ID())
			if err != nil {
				t.Fatal(err)
			}
			s.Close()

			restored, err := RestoreSessionFromMetaWithConfig(s.Client(), s.Profile(), execenv.NewLocalExecutionEnvironment(t.TempDir()), saved, RestoreSessionConfig{
				StateDir: history, MemoryStateRoot: memoryRoot, DisableMemory: tc.disable,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(restored.Close)
			if tc.revoke != "" {
				restored.reg.Remove(tc.revoke)
				refreshModelFacingCaches(restored)
			}
			evs, stop := captureEvents(restored)
			before := len(adapter.Requests())
			if _, err := restored.ProcessInput(context.Background(), "resume without save tools", nil); err != nil {
				stop()
				t.Fatal(err)
			}
			stop()
			if got := len(adapter.Requests()); got != before+1 {
				t.Fatalf("resumed dispatches=%d, want one", got-before)
			}
			if entry, ok := lifecycleInventory(restored)["gardening-memory"]; ok {
				t.Fatalf("%s resume recorded activation: %+v", tc.name, entry.Ordinary)
			}
			if names := skillActivatedEventNames(*evs); len(names) != 0 {
				t.Fatalf("%s resume emitted activation events: %v", tc.name, names)
			}
			if got := lifecycleObligations(restored); len(got) != 0 {
				t.Fatalf("resume left obligations: %+v", got)
			}
			denied := false
			for _, state := range skillTurnStates(restored) {
				for _, outcome := range state.Outcomes {
					if outcome.InvocationID == staged.InvocationID && outcome.Status == "failed" &&
						outcome.ErrorCode == "policy_denied" && outcome.Identity == staged.Identity {
						denied = true
					}
				}
			}
			if !denied {
				t.Fatalf("no typed policy_denied outcome for %s", staged.InvocationID)
			}
			last := adapter.Requests()[len(adapter.Requests())-1]
			requireSingleEnvelope(t, last, "gardening-memory", retained[0].Doc.Instructions, retained[0].Doc.Source)
			if !requestCarriesRecordedDenial(t, last, restored, staged.InvocationID) {
				t.Fatal("the dispatch that finalized the denial did not carry its recorded notification")
			}
		})
	}

	t.Run("capable-already-present", func(t *testing.T) {
		t.Parallel()
		memoryRoot, history := t.TempDir(), t.TempDir()
		calls := 0
		adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
			calls++
			switch calls {
			case 1:
				return agenttest.ToolCallResponse(useSkillCall("garden-1", "gardening-memory"))
			case 2:
				return agenttest.FinalResponse("first activation delivered")
			case 3:
				return agenttest.ToolCallResponse(useSkillCall("garden-2", "gardening-memory"))
			default:
				return agenttest.FinalResponse("resumed")
			}
		}}
		s := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			StateDir:         history,
			MemoryStateRoot:  memoryRoot,
			MemoryProjectID:  "fixture-project",
		}), withProfile(newAnthropicProfile("claude-test")))
		if _, err := s.ProcessInput(context.Background(), "first activation", nil); err != nil {
			t.Fatal(err)
		}
		first := lifecycleInventory(s)["gardening-memory"].Ordinary
		if first == nil || first.InvocationID == "" {
			t.Fatalf("first activation not committed: %+v", first)
		}
		firstRecord := *first
		// Stop the duplicate activation before its next dispatch, the staged
		// state a restart restores.
		s.cfg.MaxToolRoundsPerInput = 1
		_, err := s.ProcessInput(context.Background(), "stage duplicate activation", nil)
		requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 1, true)
		obligations := lifecycleObligations(s)
		if len(obligations) != 1 {
			t.Fatalf("staged obligations=%+v, want one", obligations)
		}
		staged := obligations[0]
		retained := recordedSkillEnvelopes(t, s)
		if len(retained) != 1 {
			t.Fatalf("retained envelopes=%d, want one", len(retained))
		}
		saved, err := schema.LoadSessionMeta(history, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		s.Close()

		restored, err := RestoreSessionFromMetaWithConfig(s.Client(), s.Profile(), execenv.NewLocalExecutionEnvironment(t.TempDir()), saved, RestoreSessionConfig{
			StateDir: history, MemoryStateRoot: memoryRoot,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(restored.Close)
		carriers := recordedSkillEnvelopes(t, restored)
		if len(carriers) != 1 {
			t.Fatalf("restored carrier envelopes=%d, want one", len(carriers))
		}
		prepared, err := restored.prepareModelRequestWithError(context.Background(), 0, &events.RoundTimings{})
		planReq := prepared.request
		if err != nil {
			t.Fatalf("prepare a capable dispatch: %v", err)
		}
		commit, err := restored.planSkillDeliveryCommit(planReq)
		if err != nil {
			t.Fatalf("plan retained delivery: %v", err)
		}
		status := ""
		for _, outcome := range commit.Outcomes {
			if outcome.InvocationID == staged.InvocationID {
				status = outcome.Status
			}
		}
		if status != "already_present" {
			t.Fatalf("capable resume plan status=%q, want already_present", status)
		}
		restored.mu.Lock()
		revisionBefore := restored.skills.Lifecycle().Revision
		restored.mu.Unlock()
		evs, stop := captureEvents(restored)
		before := len(adapter.Requests())
		if _, err := restored.ProcessInput(context.Background(), "resume capable", nil); err != nil {
			stop()
			t.Fatal(err)
		}
		stop()
		if got := len(adapter.Requests()); got != before+1 {
			t.Fatalf("resumed dispatches=%d, want one", got-before)
		}
		if got := lifecycleObligations(restored); len(got) != 0 {
			t.Fatalf("resume left obligations: %+v", got)
		}
		got := lifecycleInventory(restored)["gardening-memory"].Ordinary
		if got == nil || *got != firstRecord {
			t.Fatalf("capable resume rewrote inventory: %+v, want %+v", got, firstRecord)
		}
		if names := skillActivatedEventNames(*evs); len(names) != 0 {
			t.Fatalf("capable resume re-emitted activation events: %v", names)
		}
		if denial := recordedDenialMessage(restored, staged.InvocationID); denial != nil {
			t.Fatalf("capable resume recorded a denial: %q", denial.Text())
		}
		for _, state := range skillTurnStates(restored) {
			for _, outcome := range state.Outcomes {
				if outcome.InvocationID == staged.InvocationID && outcome.Status == "failed" {
					t.Fatalf("capable resume recorded a failed outcome: %+v", outcome)
				}
			}
		}
		restored.mu.Lock()
		revisionAfter := restored.skills.Lifecycle().Revision
		restored.mu.Unlock()
		if revisionAfter == revisionBefore {
			t.Fatal("capable resume did not commit the retained delivery")
		}
		last := adapter.Requests()[len(adapter.Requests())-1]
		requireSingleEnvelope(t, last, "gardening-memory", retained[0].Doc.Instructions, retained[0].Doc.Source)
	})
}

// TestSkillDelivery_DenialFinalizedBeforeLoopContinues pins that a durable
// denial finalizes its obligation immediately. A later obligation's cancelled
// admission check must not leave the already-explained denial pending for a
// retry to append the same notification again.
func TestSkillDelivery_DenialFinalizedBeforeLoopContinues(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		StateDir:        t.TempDir(),
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fixture-project",
	}))
	s.reg.Remove("memory_write")
	refreshModelFacingCaches(s)
	denied := schema.SkillDeliveryObligation{
		InvocationID: "inv-denied",
		ToolCallID:   "garden-1",
		Identity: schema.SkillContentIdentity{
			Name:   gardeningMemorySkillName,
			Source: filepath.Join(t.TempDir(), "SKILL.md"),
		},
		Route: "model_tool",
	}
	later := schema.SkillDeliveryObligation{
		InvocationID: "inv-later",
		ToolCallID:   "later-1",
		Identity: schema.SkillContentIdentity{
			Name:   "opaque",
			Source: filepath.Join(t.TempDir(), "SKILL.md"),
		},
		Route: "model_tool",
	}
	if err := s.persistSkillToolObligations(&schema.SkillTurnState{
		Obligations: []schema.SkillDeliveryObligation{denied, later},
	}); err != nil {
		t.Fatalf("persist obligations: %v", err)
	}
	ctx := &agenttest.CountdownContext{Context: context.Background(), Allow: 1}
	if _, _, err := s.prepareSkillDelivery(ctx, nil, nil, llm.Request{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("prepare error = %v, want context.Canceled", err)
	}
	pending := lifecycleObligations(s)
	if len(pending) != 1 || pending[0].InvocationID != later.InvocationID {
		t.Fatalf("pending after the cancelled loop = %+v, want only %s", pending, later.InvocationID)
	}
	// A retry must not append a second denial for the finalized obligation.
	if _, _, err := s.prepareSkillDelivery(context.Background(), nil, nil, llm.Request{}); err != nil {
		t.Fatalf("retry prepare: %v", err)
	}
	denials := 0
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.InvocationID == denied.InvocationID && outcome.Status == "failed" &&
				outcome.ErrorCode == "policy_denied" {
				denials++
			}
		}
	}
	if denials != 1 {
		t.Fatalf("denial notifications for %s = %d, want one", denied.InvocationID, denials)
	}
}

// newRevalidationSkillSession starts the two-round provisional reinvocation
// fixture: an embedded retained tail long enough for a real fold and a
// scripted adapter that calls use_skill on each round.
func newRevalidationSkillSession(t *testing.T, root string) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	adapter := newRepeatedSkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root)
	seedNumberedSessionHistory(t, s, 12)
	s.contextMgr.PreserveRecentTurns = 2
	return s, adapter
}

// recordedSkillEnvelopes returns the complete skill envelopes carried by the
// session's recorded history.
func recordedSkillEnvelopes(t *testing.T, s *Session) []skillEnvelope {
	t.Helper()
	s.mu.Lock()
	turns := append([]schema.Turn(nil), s.history...)
	s.mu.Unlock()
	// A turn past the preserve tail carries a stub between turns, so the
	// envelope scan reads the history hydrated.
	turns = s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, turns)
	var envelopes []skillEnvelope
	for _, turn := range turns {
		envelopes = append(envelopes, messageSkillEnvelopes(t, turn.Message)...)
	}
	return envelopes
}

// recordedDenialMessage returns the failed policy_denied notification message
// recorded in the session's live history for invocationID, or nil.
func recordedDenialMessage(s *Session, invocationID string) *llm.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	var want *llm.Message
	for i := range s.history {
		state := s.history[i].SkillState
		if state == nil {
			continue
		}
		for _, outcome := range state.Outcomes {
			if outcome.InvocationID == invocationID && outcome.Status == "failed" && outcome.ErrorCode == "policy_denied" {
				message := s.history[i].Message
				want = &message
			}
		}
	}
	return want
}

// requestCarriesRecordedDenial reports whether req carries the failed
// policy_denied notification turn recorded in the session's live history. The
// comparison is runtime-to-runtime: it proves the newly recorded turn crossed
// into the rebuilt dispatch request, not that any particular wording appears.
func requestCarriesRecordedDenial(t *testing.T, req llm.Request, s *Session, invocationID string) bool {
	t.Helper()
	want := recordedDenialMessage(s, invocationID)
	if want == nil {
		t.Fatalf("no recorded policy_denied notification for %s", invocationID)
	}
	return requestHasExactUserMessage(req, want.Text())
}

// TestSkillDelivery_TransportRetry proves a transport retry after the final
// admission does not double-commit: the retried dispatch carries the same
// complete body and no duplicate success event fires.
func TestSkillDelivery_TransportRetry(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	var failed atomic.Bool
	dispatches := 0
	adapter := newSingleRoundSkillAdapter()
	adapter.FaultResponder = func(llm.Request) error {
		// FaultResponder runs before Responder for each dispatch; fail the
		// first dispatch of the second round (the delivery commit's
		// request), once.
		dispatches++
		if dispatches == 2 && !failed.Swap(true) {
			return llm.ErrorFromHTTPStatus("anthropic", 429, "rate limited", nil, nil)
		}
		return nil
	}
	policy := llm.RetryPolicy{MaxRetries: 3, BaseDelay: time.Millisecond}
	s := newAnthropicSkillSession(t, adapter, root,
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			LLMRetryPolicy:   &policy,
			LLMSleep:         func(context.Context, time.Duration) error { return nil },
		}))
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if !failed.Load() {
		t.Fatal("the transport failure never fired")
	}
	if len(adapter.Requests()) != 3 {
		t.Fatalf("requests=%d, want 2 rounds plus one retried dispatch", len(adapter.Requests()))
	}
	// Both dispatch attempts of round 2 carried the complete body.
	requireSingleEnvelope(t, adapter.Requests()[1], "opaque", body, source)
	requireSingleEnvelope(t, adapter.Requests()[2], "opaque", body, source)
	if names := skillActivatedEventNames(*evs); len(names) != 1 {
		t.Fatalf("activation events = %v, want exactly one despite the retry", names)
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("retry left obligations: %+v", got)
	}
}

// TestSkillDelivery_SaveRestore proves delivery receipts reconcile across a
// restart: the restored session retains the inventory and the complete
// content in its replayed history, and a further dispatch emits no duplicate
// success.
func TestSkillDelivery_SaveRestore(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	stateDir := skillFixtureRoot(t)
	adapter := newSingleRoundSkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root,
		withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: stateDir}))
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	saved, err := schema.LoadSessionMeta(stateDir, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	restored, err := RestoreSessionFromMeta(s.Client(), s.Profile(), execenv.NewLocalExecutionEnvironment(root), saved, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	entry := lifecycleInventory(restored)["opaque"]
	if entry.Ordinary == nil || entry.Ordinary.Route != "model_tool" || entry.Ordinary.UserAuthorized {
		t.Fatalf("restored inventory = %+v", entry.Ordinary)
	}
	if got := lifecycleObligations(restored); len(got) != 0 {
		t.Fatalf("restored obligations = %+v, want none after the committed delivery", got)
	}
	evs, stop := captureEvents(restored)
	if _, err := restored.ProcessInput(context.Background(), "REQUEST_again", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	// The replayed carrier still proves complete retained content on the
	// restored dispatch, and receipt reconciliation emits no duplicate success.
	last := adapter.Requests()[len(adapter.Requests())-1]
	requireSingleEnvelope(t, last, "opaque", body, source)
	if names := skillActivatedEventNames(*evs); len(names) != 0 {
		t.Fatalf("restored dispatch re-emitted success: %v", names)
	}
}

// TestSkillDelivery_FrozenPlusOrdinary proves a name holding both a frozen
// role preload and an ordinary activation keeps both provenances in its
// inventory entry: the preload record is not rewritten by the ordinary
// activation.
func TestSkillDelivery_FrozenPlusOrdinary(t *testing.T) {
	t.Parallel()
	root, _, source := newOpaqueSkillProject(t)
	adapter := newSingleRoundSkillAdapter()
	s := newAnthropicSkillSession(t, adapter, root, withStateDir(t.TempDir()))
	s.plugins.agents["preload-role"] = plugin.Agent{
		Name: "preload-role", PluginName: "test", AllTools: true,
		SystemPrompt: "preload role", Skills: []string{"opaque"},
	}
	spawned := spawnRuntimeAgent(t, s, delegateArgs{Task: "child task", AgentType: "preload-role"})
	sub := s.getSub(spawned)
	if sub == nil {
		t.Fatalf("subagent %q not tracked", spawned)
	}
	select {
	case <-sub.done:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for child")
	}
	child := sub.sess
	entry := lifecycleInventory(child)["opaque"]
	if entry.Preload == nil || entry.Ordinary == nil {
		t.Fatalf("same-name entry must hold both provenances: %+v", entry)
	}
	if entry.Preload.Source != source || entry.Preload.RenderedDigest == "" {
		t.Fatalf("preload provenance = %+v", entry.Preload)
	}
	if entry.Ordinary.Route != "model_tool" || entry.Ordinary.InvocationID == "" {
		t.Fatalf("ordinary provenance = %+v", entry.Ordinary)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	fileHash := sha256.Sum256(data)
	if entry.Preload.FileDigest != hex.EncodeToString(fileHash[:]) || entry.Ordinary.Identity.FileDigest != hex.EncodeToString(fileHash[:]) {
		t.Fatal("provenance digests diverge from the fixture bytes")
	}
}

// --- Dispatch-shape revalidation coverage ---

// TestSkillDelivery_ProjectionModelSwitch drives the projection shape: a
// pending activation's carrier is projected through a mid-turn cross-provider
// model switch (the N4 replay filter), and the final admission seam revalidates
// the switched request's actual shape before committing.
func TestSkillDelivery_ProjectionModelSwitch(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	primary := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(useSkillCall("skill-1", "opaque"))
	}}
	switched := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	// A cross-provider SetModel resolves through the session resolver; without
	// it the switch silently degrades to a same-instance WithModel and the
	// committing dispatch never leaves the primary adapter.
	s := newAnthropicSkillSession(t, primary, root,
		withAdapter(switched),
		withConfig(SessionConfig{
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				if prefix, model, ok := strings.Cut(ref, "/"); ok && prefix == "openai" {
					return NewOpenAIProfile(model), nil
				}
				return nil, nil
			},
		}))
	// Switch the model between the tool result and the committing dispatch, so
	// the request is projected for a different provider/protocol target.
	// applyModelSwitch, not SetModel: this checkpoint runs mid-turn, so the
	// folded SetModel would queue the switch for the boundary; this test
	// pins the mid-turn projection machinery, which needs the immediate swap.
	var switchedMidTurn atomic.Bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.execToolCheckpoint = func(name string) {
			if name == "after_execute" && !switchedMidTurn.Swap(true) {
				if err := s.applyModelSwitch(model.SwitchTarget{Model: "openai/gpt-5.2"}, "", nil, modelSwitchFence{}); err != nil {
					t.Errorf("applyModelSwitch: %v", err)
				}
			}
		}
	})
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if !switchedMidTurn.Load() {
		t.Fatal("the mid-turn model switch never happened")
	}
	if len(primary.Requests()) != 1 || len(switched.Requests()) != 1 {
		t.Fatalf("requests: primary=%d switched=%d, want 1 each", len(primary.Requests()), len(switched.Requests()))
	}
	// The committing dispatch went to the switched provider and carries exactly
	// one complete body through the projected shape.
	if got := switched.Requests()[0].Provider; got != "openai" {
		t.Fatalf("committing request provider = %q, want the switched provider", got)
	}
	requireSingleEnvelope(t, switched.Requests()[0], "opaque", body, source)
	if names := skillActivatedEventNames(*evs); len(names) != 1 || names[0] != "opaque" {
		t.Fatalf("activation events = %v, want [opaque]", names)
	}
	if got := lifecycleInventory(s)["opaque"].Ordinary; got == nil {
		t.Fatal("projection shape did not commit the delivery")
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("obligations outstanding after admission: %+v", got)
	}
}

// skillContinuationAdapter scripts Responses-protocol continuation answers at
// the in-process provider boundary: each response carries a ResponseID so the
// recorded assistant turn is an anchor candidate for the next request's delta
// planning. The plan reports the phase4d fixture fingerprints.
type skillContinuationAdapter struct {
	// The scripted steps live in the shared engine: the step is read under
	// its mutex and run outside it, so a blocked step never holds the script
	// and no fixture can assign the slice beside a drive.
	script agenttest.Script[func(req llm.Request) (llm.Response, error)]

	mu       sync.Mutex
	requests []llm.Request
}

func (a *skillContinuationAdapter) Name() string { return "openai" }

// setSteps scripts the adapter's response sequence; a concurrent drive reads
// the script through the engine's mutex, so scripting the next turn beside a
// running one cannot race.
func (a *skillContinuationAdapter) setSteps(steps []func(req llm.Request) (llm.Response, error)) {
	a.script.Replace(steps)
}

func (a *skillContinuationAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	i := len(a.requests) - 1
	a.mu.Unlock()
	step, ok := a.script.Next()
	if !ok {
		return agenttest.FinalResponse("done"), nil
	}
	resp, err := step(req)
	if err != nil {
		return resp, err
	}
	resp.Provider = "openai"
	if resp.Model == "" {
		resp.Model = req.Model
	}
	resp.ID = fmt.Sprintf("resp_skill_cont_%d", i)
	// Full continuation identity, mirroring the phase-4d fixture: the recorded
	// assistant turn is only an anchor candidate when ResponseID, the id hash,
	// and the endpoint all land on it (the planner anchors to the LAST
	// assistant turn and refuses planning when its metadata is missing).
	resp.Raw = map[string]any{
		"endpoint_url": "https://api.openai.com/v1/responses",
		"id_hash":      fmt.Sprintf("cont-handle-v1:response_id:skill_cont_%d", i),
	}
	return resp, nil
}

func (a *skillContinuationAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *skillContinuationAdapter) PlanResponsesContinuation(req llm.Request) (llm.ResponsesContinuationPlan, error) {
	return phase4DIContinuationPlan(req), nil
}

func (a *skillContinuationAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

// newContinuationSession builds a real session with Responses continuation
// planning enabled through the phase-4d enabled-support fixture.
func newContinuationSession(t *testing.T, adapter *skillContinuationAdapter, dir string) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.4")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:                    t.TempDir(),
		OpenAIResponsesContinuation: "auto",
		testOnly: testConfig{
			responsesContinuationSupportRegistry: map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
				llm.ResponsesEndpointFamilyOpenAIPublic: phase4DIEnabledSupport(),
			},
			// The auto planner only chooses a Responses delta when it can
			// estimate the token savings; without this hook the estimate is
			// unavailable and every request degrades to full_history.
			responsesContinuationShadowEstimateFunc: func(llm.Request) (int, bool) {
				return 1024, true
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

// TestSkillDelivery_ResponsesContinuationPlanning drives the Responses
// continuation shape: every pre-commit round plans a continuation DELTA, and
// a provisional reinvocation's obligation is revalidated against a delta that
// does not carry the old carrier, so the complete body is re-admitted through
// the typed causal notification and the rebuilt request commits through the
// same seam.
func TestSkillDelivery_ResponsesContinuationPlanning(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	adapter := &skillContinuationAdapter{}
	s := newContinuationSession(t, adapter, root)
	adapter.setSteps([]func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(useSkillCall("skill-1", "opaque")), nil
		},
		func(req llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(communicateCall("done-1", "ok")), nil
		},
		func(req llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(useSkillCall("skill-2", "opaque")), nil
		},
		func(req llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(communicateCall("done-2", "ok")), nil
		},
	})
	// Plant a prior anchor so every round (including the first) plans a
	// continuation delta instead of opening with full history.
	s.mu.Lock()
	s.history = append(s.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("prior user marker")),
		phase9MatchingAnchor("resp_skill_prior"),
	)
	s.mu.Unlock()
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	if got := lifecycleInventory(s)["opaque"].Ordinary; got == nil {
		t.Fatal("first activation did not commit")
	}
	if _, err := s.ProcessInput(context.Background(), "REQUEST_again", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("requests=%d", len(requests))
	}
	// Continuation planning is active: the three pre-commit rounds each
	// planned a delta against the previous response.
	for i, req := range requests[:3] {
		if req.HistoryMode != llm.HistoryModeResponsesDelta || req.PreviousResponseID == "" {
			t.Fatalf("request %d is not a continuation delta: mode=%q previous=%q", i, req.HistoryMode, req.PreviousResponseID)
		}
	}
	// The provisional result's committing dispatch: its planned delta cannot
	// carry the old carrier, so the seam reloaded the complete body through a
	// typed causal notification and rebuilt the request. Reload notification
	// turns are delta-ineligible by policy (responsesContinuationDeltaIneligibleReason
	// rejects TurnSystem deltas), so the rebuilt dispatch lands as full
	// history — pinned deliberately; a policy change that admits notification
	// turns into deltas should flip this assertion.
	last := requests[3]
	if last.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("rebuilt committing request mode=%q previous=%q, want full_history after the notification rebuild", last.HistoryMode, last.PreviousResponseID)
	}
	// The full-history rebuild replays the first activation's recorded carrier
	// alongside the reload notification: two envelopes of one identity is the
	// accepted shape here (unlike the single-carrier dispatches). Require at
	// least one, and require every envelope to deliver the complete current
	// body with canonical identity.
	envs := requestSkillEnvelopes(t, last)
	if len(envs) == 0 {
		t.Fatal("rebuilt committing request carries no skill envelope")
	}
	for _, env := range envs {
		if env.Doc.Name != "opaque" || env.Doc.Source != source || env.Doc.BaseDirectory != filepath.Dir(source) {
			t.Fatalf("envelope identity = (%q, %q, %q)", env.Doc.Name, env.Doc.Source, env.Doc.BaseDirectory)
		}
		if env.Doc.Instructions != body {
			t.Fatalf("envelope instructions are not the complete original body (%d bytes, want %d)", len(env.Doc.Instructions), len(body))
		}
	}
	if names := skillActivatedEventNames(*evs); len(names) != 1 {
		t.Fatalf("activation events = %v, want exactly one new-body event", names)
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("obligations outstanding after admission: %+v", got)
	}
}

// TestSkillDelivery_FullHistoryRecovery drives the full-history recovery
// shape: the continuation request's anchor is rejected by the endpoint, so the
// session rebuilds the request from full history; the seam revalidates and
// commits against that rebuilt shape.
func TestSkillDelivery_FullHistoryRecovery(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{
			"code":    "previous_response_not_found",
			"message": "Previous response not found",
			"type":    "invalid_request_error",
		},
	}, nil)
	adapter := &skillContinuationAdapter{}
	adapter.setSteps([]func(req llm.Request) (llm.Response, error){
		// Round 0: the model calls use_skill.
		func(req llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(useSkillCall("skill-1", "opaque")), nil
		},
		// Round 1: the committing dispatch's anchor is rejected...
		func(req llm.Request) (llm.Response, error) { return llm.Response{}, continuationErr },
		// ...and the full-history retry answers.
		func(req llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(communicateCall("done-1", "ok")), nil
		},
	})
	s := newContinuationSession(t, adapter, root)
	// Plant a prior anchor so round 0/1 plan continuation deltas.
	s.mu.Lock()
	s.history = append(s.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("prior user marker")),
		phase9MatchingAnchor("resp_skill_prior"),
	)
	s.mu.Unlock()
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	requests := adapter.Requests()
	if len(requests) != 3 {
		t.Fatalf("requests=%d, want 3 (delta, rejected delta, full-history retry)", len(requests))
	}
	if requests[1].HistoryMode != llm.HistoryModeResponsesDelta {
		t.Fatalf("request 1 mode = %q, want continuation delta", requests[1].HistoryMode)
	}
	retry := requests[2]
	if retry.HistoryMode != llm.HistoryModeFullHistoryFallback || retry.PreviousResponseID != "" {
		t.Fatalf("recovery request mode=%q previous=%q, want full-history fallback", retry.HistoryMode, retry.PreviousResponseID)
	}
	requireSingleEnvelope(t, retry, "opaque", body, source)
	if names := skillActivatedEventNames(*evs); len(names) != 1 || names[0] != "opaque" {
		t.Fatalf("activation events = %v, want [opaque]", names)
	}
	if got := lifecycleInventory(s)["opaque"].Ordinary; got == nil {
		t.Fatal("full-history recovery did not commit the delivery")
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("obligations outstanding after admission: %+v", got)
	}
}

// TestSkillDelivery_FallbackSmallerWindow drives the model-fallback shape: the
// primary model fails permanently, the chain walks to a fallback profile with
// a strictly smaller context window, and the rebuilt fallback request is
// revalidated and committed through the same seam.
func TestSkillDelivery_FallbackSmallerWindow(t *testing.T) {
	t.Parallel()
	root, body, source := newOpaqueSkillProject(t)
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	// Round 0 must succeed on the primary (the use_skill call); the fault only
	// strikes the committing dispatch, so the chain walks primary→fallback-b
	// exactly once, on the request whose shape this test revalidates.
	var primaryCalls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(req llm.Request) llm.Response {
			if req.Model == "primary" {
				return agenttest.ToolCallResponse(useSkillCall("skill-1", "opaque"))
			}
			return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
		},
		FaultResponder: func(req llm.Request) error {
			if req.Model == "primary" && primaryCalls.Add(1) > 1 {
				return permErr
			}
			return nil
		},
	}
	primaryProfile := withContextWindow(NewOpenAIProfile("primary"), 200_000)
	// The fallback ref carries a different instance prefix so it resolves
	// through the session resolver (a bare "fallback-b" would WithModel-project
	// onto the primary and inherit its window); the resolver stamps a strictly
	// smaller window on the same openai instance.
	fallbackProfile := withContextWindow(NewOpenAIProfile("fallback-b"), 64_000)
	if primaryProfile.ContextWindowSize() == 0 || fallbackProfile.ContextWindowSize() == 0 ||
		fallbackProfile.ContextWindowSize() >= primaryProfile.ContextWindowSize() {
		t.Fatalf("window fixture broken: primary=%d fallback=%d", primaryProfile.ContextWindowSize(), fallbackProfile.ContextWindowSize())
	}
	policy := llm.RetryPolicy{MaxRetries: 2, BaseDelay: time.Millisecond}
	s := newAnthropicSkillSession(t, adapter, root,
		withProfile(primaryProfile),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			LLMRetryPolicy:   &policy,
			LLMSleep:         func(context.Context, time.Duration) error { return nil },
			ModelFallbacks:   []string{"small/fallback-b"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				if prefix, model, ok := strings.Cut(ref, "/"); ok && prefix == "small" && model == "fallback-b" {
					return fallbackProfile, nil
				}
				return nil, nil
			},
		}))
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_93d2", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	// Shape proof: the use_skill round ran on the primary, the committing
	// dispatch's primary attempt failed permanently, and the fallback model
	// answered it.
	var models []string
	for _, req := range adapter.Requests() {
		models = append(models, req.Model)
	}
	if len(models) != 3 {
		t.Fatalf("requests=%d models=%v", len(models), models)
	}
	for i, want := range []string{"primary", "primary", "fallback-b"} {
		if models[i] != want {
			t.Fatalf("models=%v, want [primary primary fallback-b]", models)
		}
	}
	// The fallback's committing dispatch carried exactly one complete body.
	requireSingleEnvelope(t, adapter.Requests()[2], "opaque", body, source)
	if names := skillActivatedEventNames(*evs); len(names) != 1 || names[0] != "opaque" {
		t.Fatalf("activation events = %v, want [opaque]", names)
	}
	if got := lifecycleInventory(s)["opaque"].Ordinary; got == nil {
		t.Fatal("fallback shape did not commit the delivery")
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("obligations outstanding after admission: %+v", got)
	}
}

// TestSkillToolRound_CarrierNeverPrecedesItsDurableObligation pins the ordering
// admitSkillActivationBatch already documents for the selection route: an
// obligation must be durable BEFORE the carrier turn that announces it is
// recorded. A failed obligation save must therefore publish no carrier turn at
// all. The old order recorded the carrier first, so this exact save failure —
// and the crash window it stands in for — left a durable carrier whose
// obligation the snapshot had lost; a later fold then dropped the body with
// nothing left to reload it, and the model lost the skill's complete
// instructions for the rest of the session.
func TestSkillToolRound_CarrierNeverPrecedesItsDurableObligation(t *testing.T) {
	s, _ := newStateDirSkillSession(t)
	repair := breakSessionMetaPath(t, s)
	defer repair()

	const callID = "call-tool-round"
	obligation := schema.SkillDeliveryObligation{
		InvocationID: "inv-tool-round",
		ToolCallID:   callID,
		Identity: schema.SkillContentIdentity{
			Name:         "opaque",
			DeclaredName: "opaque",
			Source:       filepath.Join(t.TempDir(), "opaque", "SKILL.md"),
			FileDigest:   "opaque-file-digest",
		},
		Route: "model_tool",
	}
	toolState, err := json.Marshal(skillToolState{
		Outcome: schema.SkillActivationOutcome{
			SessionID:    s.id,
			InvocationID: obligation.InvocationID,
			ToolCallID:   callID,
			Identity:     obligation.Identity,
			Status:       "pending",
		},
		Obligation: &obligation,
	})
	if err != nil {
		t.Fatalf("marshal use_skill tool state: %v", err)
	}
	calls := []llm.ToolCallData{{ID: callID, Name: "use_skill", Type: "function"}}
	results := []tool.ExecResult{{CallID: callID, ToolName: "use_skill", Output: "use_skill opaque", ToolState: toolState}}
	parts := []llm.ContentPart{{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "use_skill", Content: "use_skill opaque"},
	}}

	if err := s.appendToolResults(context.Background(), calls, results, parts); err == nil {
		t.Fatal("a failed obligation save must surface an error")
	}
	for _, state := range skillTurnStates(s) {
		if len(state.Obligations) != 0 {
			t.Fatalf("a failed obligation save published a carrier turn carrying %+v", state.Obligations)
		}
	}
	// Nothing half-admits either: the failed save rolls the obligation back out
	// of the live snapshot, so memory and the durable snapshot agree.
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("a failed obligation save left live obligations: %+v", got)
	}
}

// TestSkillDelivery_CommitSaveFailureKeepsObligationsPending pins
// commitSkillDelivery's rollback: a failed metadata save must leave the live
// snapshot exactly as it was, still holding the pending obligation. Without the
// rollback the in-memory obligations were cleared while the durable snapshot
// kept them, so a same-process retry saw no pending delivery and skipped the
// revalidation the obligation exists to force.
func TestSkillDelivery_CommitSaveFailureKeepsObligationsPending(t *testing.T) {
	s, _ := newStateDirSkillSession(t)
	identity := schema.SkillContentIdentity{
		Name:         "opaque",
		DeclaredName: "opaque",
		Source:       filepath.Join(t.TempDir(), "opaque", "SKILL.md"),
		FileDigest:   "opaque-file-digest",
	}
	obligation := schema.SkillDeliveryObligation{
		InvocationID: "inv-commit-rollback",
		ToolCallID:   "call-commit-rollback",
		Identity:     identity,
		Route:        "model_tool",
	}
	s.mu.Lock()
	s.skills.Lifecycle().Obligations = append(s.skills.Lifecycle().Obligations, obligation)
	entry := s.skills.Lifecycle().Inventory[identity.Name]
	s.skills.Lifecycle().Inventory[identity.Name] = entry
	s.skills.Lifecycle().Revision++
	revision := s.skills.Lifecycle().Revision
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		t.Fatalf("seed the pending obligation: %v", err)
	}

	commit := skillstate.DeliveryCommit{Revision: revision}
	commit.PlanDelivery(s.id, obligation, nil)

	repair := breakSessionMetaPath(t, s)
	if _, err := s.commitSkillDelivery(context.Background(), commit); err == nil {
		t.Fatal("a failed metadata save must surface an error")
	}
	repair()

	if got := lifecycleObligations(s); len(got) != 1 {
		t.Fatalf("obligations after the failed save = %+v, want the pending obligation restored", got)
	}
	s.mu.Lock()
	delivered := s.skills.Lifecycle().Inventory[identity.Name].Ordinary
	after := s.skills.Lifecycle().Revision
	s.mu.Unlock()
	if delivered != nil {
		t.Fatalf("inventory kept an unpersisted delivery: %+v", delivered)
	}
	if after != revision {
		t.Fatalf("revision after the rollback = %d, want the pre-commit %d", after, revision)
	}
}

// TestSkillToolRound_CarrierWriteFailureIsVisible pins the durability door for
// the tool round's skill carrier. The use_skill result and its carrier are the
// model's copy of the skill's complete instructions, so a failed transcript
// write must fail the round instead of appending the turn to live history and
// reporting success.
func TestSkillToolRound_CarrierWriteFailureIsVisible(t *testing.T) {
	s, _ := newStateDirSkillSession(t)

	const callID = "call-tool-round-write-fail"
	obligation := schema.SkillDeliveryObligation{
		InvocationID: "inv-tool-round-write-fail",
		ToolCallID:   callID,
		Identity: schema.SkillContentIdentity{
			Name:         "opaque",
			DeclaredName: "opaque",
			Source:       filepath.Join(t.TempDir(), "opaque", "SKILL.md"),
			FileDigest:   "opaque-file-digest",
		},
		Route: "model_tool",
	}
	toolState, err := json.Marshal(skillToolState{
		Outcome: schema.SkillActivationOutcome{
			SessionID:    s.id,
			InvocationID: obligation.InvocationID,
			ToolCallID:   callID,
			Identity:     obligation.Identity,
			Status:       "pending",
		},
		Obligation: &obligation,
	})
	if err != nil {
		t.Fatalf("marshal use_skill tool state: %v", err)
	}
	calls := []llm.ToolCallData{{ID: callID, Name: "use_skill", Type: "function"}}
	results := []tool.ExecResult{{CallID: callID, ToolName: "use_skill", Output: "use_skill opaque", ToolState: toolState}}
	parts := []llm.ContentPart{{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "use_skill", Content: "use_skill opaque"},
	}}
	failSessionTranscript(t, s)

	if err := s.appendToolResults(context.Background(), calls, results, parts); err == nil {
		t.Fatal("a failed carrier write must surface an error, not report a recorded round")
	}
	for _, state := range skillTurnStates(s) {
		if len(state.Obligations) != 0 {
			t.Fatalf("a failed carrier write published a carrier turn carrying %+v", state.Obligations)
		}
	}
	// The obligation was persisted first, so the body is still recoverable from
	// its recorded source at the next dispatch seam.
	if got := lifecycleObligations(s); len(got) != 1 {
		t.Fatalf("obligations after the failed carrier write = %+v, want the durable pending obligation", got)
	}
}

// TestSkillDelivery_SaveFailureNotificationReconciledAtRestore pins the
// save-failure half of prepareSkillDelivery's notification transaction. The
// notification turn is durably recorded (the model's copy is kept) and the
// matching obligation is finalized or identity-corrected in the LIVE snapshot,
// but the metadata save that would persist that transition can fail. The
// durable turn is then the authority a restart must reconcile from: drop an
// obligation whose failure the turn already explains, adopt a corrected
// identity — never re-process the same obligation and append the same
// notification a second time.
func TestSkillDelivery_SaveFailureNotificationReconciledAtRestore(t *testing.T) {
	// reconcileSetup drives the shared path: one pending obligation for a real
	// fixture, then mutate the source, break the metadata path, run the REAL
	// prepareSkillDelivery (which durably records its notification and fails to
	// persist the transition), and return the session, the stale snapshot a
	// restart would load, and the transcript entries it would replay.
	reconcileSetup := func(t *testing.T, mutate func(root string)) (*Session, *schema.SkillLifecycleSnapshot, []transcript.Entry) {
		t.Helper()
		root := t.TempDir()
		markGitRoot(t, root)
		writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_reconcile_original\n")
		s, _, _ := newReloadSession(t, root, 0, func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("unused")}
		}, reloadSummaryResponder("SUMMARY_reconcile", nil))
		old := plantOrdinaryRecord(t, s, root, "opaque", false)
		s.mu.Lock()
		s.skills.Lifecycle().Obligations = append(s.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
			InvocationID: "inv-reconcile",
			Identity:     old,
			Route:        "model_tool",
		})
		s.skills.Lifecycle().Revision++
		s.mu.Unlock()
		if err := s.saveMeta(); err != nil {
			t.Fatalf("persist the seeded pending obligation: %v", err)
		}
		stale, err := schema.LoadSessionMeta(s.stateDir, s.Meta().ID)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		if stale.Skills == nil || len(stale.Skills.Obligations) != 1 {
			t.Fatalf("test setup: persisted skills = %+v, want the seeded pending obligation", stale.Skills)
		}
		mutate(root)
		repair := breakSessionMetaPath(t, s)
		if _, _, err := s.prepareSkillDelivery(context.Background(), nil, nil, llm.Request{}); err == nil {
			t.Fatal("a failed metadata save must surface an error")
		}
		repair()
		s.mu.Lock()
		entries := make([]transcript.Entry, 0, len(s.history))
		for _, turn := range s.history {
			entries = append(entries, transcript.Entry{Turn: turn})
		}
		s.mu.Unlock()
		return s, stale.Skills, entries
	}

	t.Run("failed reload finalizes", func(t *testing.T) {
		s, stale, entries := reconcileSetup(t, func(root string) {
			if err := os.Remove(filepath.Join(root, "skills", "opaque", "SKILL.md")); err != nil {
				t.Fatalf("remove the fixture source: %v", err)
			}
		})
		skillstate.Reconcile(slices.All(entries), stale, s.id)
		if len(stale.Obligations) != 0 {
			t.Fatalf("reconciled obligations = %+v, want none: the durable failure notification already finalized it", stale.Obligations)
		}
	})

	t.Run("changed identity corrected", func(t *testing.T) {
		s, stale, entries := reconcileSetup(t, func(root string) {
			writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_reconcile_changed\n")
		})
		before := stale.Obligations[0].Identity
		var delivered *schema.SkillActivationOutcome
		for _, entry := range entries {
			state := entry.Turn.SkillState
			if state == nil {
				continue
			}
			for i := range state.Outcomes {
				outcome := state.Outcomes[i]
				if outcome.InvocationID == "inv-reconcile" && outcome.Status == "delivered" {
					outcome := outcome
					delivered = &outcome
				}
			}
		}
		if delivered == nil {
			t.Fatal("test setup: the durable notification recorded no delivered outcome")
		}
		if delivered.Identity == before {
			t.Fatal("test setup: the source change did not produce a new identity")
		}
		skillstate.Reconcile(slices.All(entries), stale, s.id)
		if len(stale.Obligations) != 1 {
			t.Fatalf("reconciled obligations = %+v, want the one corrected obligation", stale.Obligations)
		}
		if got := stale.Obligations[0].Identity; got != delivered.Identity {
			t.Fatalf("reconciled identity = %+v, want the durable notification's corrected identity %+v", got, delivered.Identity)
		}
	})
}

const embeddedDoctoringSkill = "doctoring-evener"

// newUseSkillClient returns an anthropic client whose adapter makes one
// use_skill call for skillName and then communicates, handing that call's tool
// result to onResult when the second request carries it.
func newUseSkillClient(t *testing.T, callID, skillName, commID string, onResult func(*llm.ToolResultData)) *llm.Client {
	t.Helper()
	call := useSkillCall(callID, skillName)
	comm := communicateCall(commID, "done")
	c := llm.NewClient()
	c.Register(newFakeAdapter("anthropic",
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(call) },
		func(req llm.Request) llm.Response {
			if tr := findToolResult(req, callID); tr != nil && onResult != nil {
				onResult(tr)
			}
			return agenttest.ToolCallResponse(comm)
		},
	))
	return c
}

func TestBundledSkills_HasSkillDirectories(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(bundled.Skills(), ".")
	if err != nil {
		t.Fatalf("ReadDir bundled skills: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least one skill directory, got 0")
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := fs.Stat(bundled.Skills(), entry.Name()+"/SKILL.md"); err != nil {
			t.Fatalf("bundled skill directory %q has no SKILL.md: %v", entry.Name(), err)
		}
	}
}

func TestBundledSkills_IncludesDoctoringSkill(t *testing.T) {
	t.Parallel()
	catalog := skill.Discover(nil, skill.DiscoverOptions{HomeDir: t.TempDir()})
	descriptor, ok := catalog.Entries[embeddedDoctoringSkill]
	if !ok || !descriptor.Bundled {
		t.Fatalf("expected bundled %q skill, got %+v", embeddedDoctoringSkill, descriptor)
	}
	if !strings.Contains(strings.ToLower(descriptor.Meta.Description), "evener") {
		t.Fatalf("embedded %q description = %q, want evener-specific description", embeddedDoctoringSkill, descriptor.Meta.Description)
	}
	body, err := loadSkillBody(descriptor.Meta)
	if err != nil {
		t.Fatalf("loadSkillBody(%q): %v", embeddedDoctoringSkill, err)
	}
	if strings.TrimSpace(body) == "" {
		t.Fatalf("embedded %q has an empty body", embeddedDoctoringSkill)
	}
}

func TestDiscover_IncludesEmbeddedSkills(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	catalog := skill.Discover(execenv.NewLocalExecutionEnvironment(root), skill.DiscoverOptions{})
	if _, ok := catalog.Entries[embeddedDoctoringSkill]; !ok {
		t.Fatalf("expected embedded %q skill in the catalog", embeddedDoctoringSkill)
	}
}

func TestEmbeddedSkills_InSystemPrompt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	sess := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(newAnthropicProfile("claude-test")), withDir(root))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !data.HasUseSkill {
		t.Fatal("HasUseSkill = false, want true")
	}
	if !slices.ContainsFunc(data.Skills, func(s skillEntry) bool { return s.CatalogNameOrName() == "doctoring-evener" }) {
		t.Fatalf("prompt skills = %+v, want the embedded doctoring-evener skill", data.Skills)
	}
}

func TestEmbeddedSkills_ProjectShadowsEmbedded(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	// Project has a custom doctoring skill that should shadow the embedded one.
	writeSkillMD(t, root, embeddedDoctoringSkill,
		"---\nname: doctoring-evener\ndescription: \"Custom project doctoring\"\n---\nCustom doctoring body.\n")

	c := llm.NewClient()
	comm := communicateCall("c1", "done")

	var capturedSystem string
	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		if len(req.Messages) > 0 && req.Messages[0].Role == llm.RoleSystem {
			capturedSystem = req.Messages[0].Text()
		}
		return agenttest.ToolCallResponse(comm)
	})
	c.Register(f)

	// Anthropic profile renders skills in system prompt, so we can verify shadowing.
	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	_, _ = sess.ProcessInput(ctx, "hi", nil)
	sess.Close()

	if !strings.Contains(capturedSystem, "Custom project doctoring") {
		t.Error("system prompt should show project doctoring description, not embedded")
	}
}

func TestEmbeddedSkills_UseSkillWithProjectSkill(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	// Create a project skill to test use_skill with.
	writeSkillMD(t, root, "my-skill",
		"---\nname: my-skill\ndescription: \"Test skill\"\n---\nSkill body content.\n")

	var skillResultContent string
	c := newUseSkillClient(t, "s1", "my-skill", "c1", func(tr *llm.ToolResultData) {
		if content, ok := tr.Content.(string); ok && strings.Contains(content, "Skill body content") {
			skillResultContent = content
		}
	})

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "use my skill", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	if skillResultContent == "" {
		t.Fatal("use_skill('my-skill') did not return the skill body")
	}
}

func TestEmbeddedSkills_UseSkillUnknownReturnsError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	// Calling use_skill with a skill that doesn't exist should return an error.
	var skillResultIsError bool
	c := newUseSkillClient(t, "s1", "nonexistent-skill", "c1", func(tr *llm.ToolResultData) {
		skillResultIsError = tr.IsError
	})

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "check my work", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	if !skillResultIsError {
		t.Error("use_skill with unknown skill should return an error result")
	}
}

func TestEmbeddedSkills_AllSkillsLoadable(t *testing.T) {
	t.Parallel()
	// Verify every bundled skill can be discovered and its body loaded from the
	// embedded bundle.
	catalog := skill.Discover(nil, skill.DiscoverOptions{HomeDir: t.TempDir()})
	loadedCount := 0
	for name, descriptor := range catalog.Entries {
		if !descriptor.Bundled {
			continue
		}
		loadedCount++
		loaded, diagnostics, err := skill.Load(descriptor)
		if err != nil {
			t.Fatalf("Load(%s): %v, diagnostics = %+v", name, err, diagnostics)
		}
		if strings.TrimSpace(loaded.Body) == "" {
			t.Fatalf("bundled skill %q has empty body", name)
		}
	}
	if loadedCount == 0 {
		t.Fatal("expected at least one embedded skill")
	}
}

func TestBundledGuideSkills_LoadedAndUserHidden(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	catalog := skill.Discover(execenv.NewLocalExecutionEnvironment(root), skill.DiscoverOptions{})
	wantSkills := []string{
		skill.RunningJobsSkillName,
		skill.UsingWorktreesSkillName,
		skill.ReadingTranscriptsSkillName,
	}
	for _, name := range wantSkills {
		desc, ok := catalog.Entries[name]
		if !ok {
			t.Fatalf("missing bundled guide skill %q in catalog", name)
		}
		if desc.Unavailable {
			t.Fatalf("bundled guide skill %q is marked unavailable", name)
		}
		if desc.Controls.DisableModelInvocation {
			t.Fatalf("bundled guide skill %q must allow model invocation", name)
		}
		if desc.Controls.UserInvocable {
			t.Fatalf("bundled guide skill %q must set user-invocable: false", name)
		}
		body, err := loadSkillBody(desc.Meta)
		if err != nil {
			t.Fatalf("loadSkillBody(%q): %v", name, err)
		}
		if strings.TrimSpace(body) == "" {
			t.Fatalf("bundled guide skill %q has empty body", name)
		}
	}
}

func TestBundledGuideSkills_CapabilityGatedInPromptAndUseSkill(t *testing.T) {
	t.Parallel()
	hasPromptSkill := func(s *Session, name string) bool {
		data, _ := s.buildPromptData(s.currentEnv())
		return slices.ContainsFunc(data.Skills, func(e skillEntry) bool { return e.CatalogNameOrName() == name })
	}
	for _, tc := range []struct {
		skillName      string
		revokeTool     []string
		wantBodyMarker string
	}{
		{skill.RunningJobsSkillName, []string{"delegate", "job_watch", "job_list"}, "# Running jobs and delegates"},
		{skill.UsingWorktreesSkillName, []string{"manage_worktree"}, "# Using worktrees"},
		{skill.ReadingTranscriptsSkillName, []string{"read_transcript", "find_session_transcripts"}, "# Reading transcripts"},
	} {
		t.Run(tc.skillName, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			markGitRoot(t, root)
			var capableSawError bool
			var capableBody string
			capableClient := newUseSkillClient(t, "cap-s1", tc.skillName, "cap-c1", func(tr *llm.ToolResultData) {
				capableSawError = tr.IsError
				if s, ok := tr.Content.(string); ok {
					capableBody = s
				}
			})
			capableSess := newSession(t, withClient(capableClient), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				StateDir:         t.TempDir(),
			}))
			if hasPromptSkill(capableSess, tc.skillName) {
				t.Fatalf("capable root session still advertises auto-disclosed %q in <skill-catalog>", tc.skillName)
			}
			if _, err := capableSess.ProcessInput(tripwireCtx(t), "activate", nil); err != nil {
				t.Fatalf("capable ProcessInput: %v", err)
			}
			if capableSawError || !strings.Contains(capableBody, tc.wantBodyMarker) {
				t.Fatalf("capable use_skill(%q) err=%v body=%q, want marker %q", tc.skillName, capableSawError, capableBody, tc.wantBodyMarker)
			}

			var sawError bool
			c := newUseSkillClient(t, "s1", tc.skillName, "c1", func(tr *llm.ToolResultData) {
				sawError = tr.IsError
			})
			sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				StateDir:         t.TempDir(),
			}))
			for _, toolName := range tc.revokeTool {
				sess.reg.Remove(toolName)
			}
			refreshModelFacingCaches(sess)
			if hasPromptSkill(sess, tc.skillName) {
				t.Fatalf("session lacking %v still advertises %q in <skill-catalog>", tc.revokeTool, tc.skillName)
			}
			if _, err := sess.ProcessInput(tripwireCtx(t), "test", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if !sawError {
				t.Fatalf("use_skill(%q) succeeded despite lacking %v", tc.skillName, tc.revokeTool)
			}
		})
	}
}

// Read_file-only sessions are told to load a bundled skill by reading its
// advertised bundled:// SKILL.md path. That path has no filesystem location, so
// read_file must serve the embedded file with ordinary read_file semantics.
func TestReadFileServesAdvertisedBundledSkill(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	s.reg.Remove("use_skill")
	if s.reg.Get("use_skill") != nil {
		t.Fatal("use_skill is still registered")
	}

	const source = "bundled://building-js-workbenches/SKILL.md"
	wantBytes, err := fs.ReadFile(bundled.Skills(), "building-js-workbenches/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded skill: %v", err)
	}
	res := s3cov_exec(t, s, "read_file", `{"file_path":"`+source+`"}`)
	if res.IsError {
		t.Fatalf("read_file(%s): %s", source, res.Output)
	}
	if want, _, err := execenv.RenderTextReadRich(source, wantBytes, nil, nil); err != nil {
		t.Fatalf("rendering embedded skill: %v", err)
	} else if res.Output != want {
		t.Fatalf("read_file(%s) output = %q, want %q", source, res.Output, want)
	}

	offset, limit := 1, 5
	window := s3cov_exec(t, s, "read_file", fmt.Sprintf(`{"file_path":%q,"offset":%d,"limit":%d}`, source, offset, limit))
	if window.IsError {
		t.Fatalf("read_file(%s, offset=%d, limit=%d): %s", source, offset, limit, window.Output)
	}
	wantWindow, wantMeta, err := execenv.RenderTextReadRich(source, wantBytes, &offset, &limit)
	if err != nil {
		t.Fatalf("rendering embedded skill window: %v", err)
	}
	if window.Output != wantWindow {
		t.Fatalf("read_file(%s, offset=%d, limit=%d) output = %q, want %q", source, offset, limit, window.Output, wantWindow)
	}
	if window.ReadStartLine != 1 || window.ReadEndLine != 5 {
		t.Fatalf("read_file(%s) lines = %d-%d, want 1-5", source, window.ReadStartLine, window.ReadEndLine)
	}
	if window.ReadStartLine != wantMeta.StartLine || window.ReadEndLine != wantMeta.EndLine {
		t.Fatalf("read_file(%s) lines = %d-%d, renderer lines = %d-%d", source, window.ReadStartLine, window.ReadEndLine, wantMeta.StartLine, wantMeta.EndLine)
	}
	sv, ok := window.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("read_file(%s) StructuredValue = %T, want map[string]any", source, window.StructuredValue)
	}
	if sv["start_line"] != 1 || sv["end_line"] != 5 {
		t.Fatalf("read_file(%s) structured lines = %v-%v, want 1-5", source, sv["start_line"], sv["end_line"])
	}

	// The launch prompt omits auto-disclosed guide skills, so their paths are
	// not advertised and stay outside read_file's bundled source access.
	guide := s3cov_exec(t, s, "read_file", `{"file_path":"bundled://using-code-mode/SKILL.md"}`)
	if !guide.IsError {
		t.Fatalf("read_file served an unadvertised bundled guide: %q", guide.Output)
	}
}

// A bundled skill's advertised directory also covers its companion docs. A
// read_file-only session cannot call use_skill, so the same fallback serves
// those embedded files and still rejects paths outside the skill directory.
func TestReadFileServesAdvertisedBundledCompanionDoc(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	s.reg.Remove("use_skill")

	const source = "bundled://doctoring-evener/references/data-model.md"
	wantBytes, err := fs.ReadFile(bundled.Skills(), "doctoring-evener/references/data-model.md")
	if err != nil {
		t.Fatalf("reading embedded companion doc: %v", err)
	}
	res := s3cov_exec(t, s, "read_file", `{"file_path":"`+source+`"}`)
	if res.IsError {
		t.Fatalf("read_file(%s): %s", source, res.Output)
	}
	if want, _, err := execenv.RenderTextReadRich(source, wantBytes, nil, nil); err != nil {
		t.Fatalf("rendering embedded companion doc: %v", err)
	} else if res.Output != want {
		t.Fatalf("read_file(%s) output = %q, want %q", source, res.Output, want)
	}

	for _, bad := range []string{
		"bundled://doctoring-evener/../using-code-mode/SKILL.md",
		"bundled://doctoring-evener/references/../../using-code-mode/SKILL.md",
		"bundled://doctoring-evener/references",
		"bundled://doctoring-evener/references/missing.md",
	} {
		res := s3cov_exec(t, s, "read_file", fmt.Sprintf(`{"file_path":%q}`, bad))
		if !res.IsError {
			t.Fatalf("read_file(%s) served a rejected path: %q", bad, res.Output)
		}
	}
}

func TestBundledGuideSkills_DisposeOnlyWorktreeExcludesUsingWorktrees(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	var sawError bool
	c := newUseSkillClient(t, "s1", skill.UsingWorktreesSkillName, "c1", func(tr *llm.ToolResultData) {
		sawError = tr.IsError
	})
	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{
		MaxSubagentDepth: 3,
		StateDir:         t.TempDir(),
		spawn: spawnConfig{
			parentSessionID:     "parent-session",
			depth:               1,
			delegationAllowance: 1,
			isolation:           "worktree",
		},
	}))
	if !sess.worktreeDisposeOnlySurface() || sess.reg.Get("manage_worktree") == nil {
		t.Fatalf("expected dispose-only manage_worktree surface on isolated coordinator")
	}
	data, _ := sess.buildPromptData(sess.currentEnv())
	if !data.WorktreeDisposeOnly {
		t.Fatal("expected WorktreeDisposeOnly prompt input to be true")
	}
	if slices.ContainsFunc(data.Skills, func(e skillEntry) bool { return e.CatalogNameOrName() == skill.UsingWorktreesSkillName }) {
		t.Fatalf("dispose-only coordinator still advertises %q in <skill-catalog>", skill.UsingWorktreesSkillName)
	}
	prompt, warning, _ := sess.renderSystemPrompt(sess.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt: %s", warning)
	}
	if strings.Contains(prompt, skill.UsingWorktreesSkillName) {
		t.Fatalf("dispose-only coordinator prompt still points to %q", skill.UsingWorktreesSkillName)
	}
	if _, err := sess.ProcessInput(tripwireCtx(t), "test", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !sawError {
		t.Fatalf("use_skill(%q) succeeded on dispose-only coordinator", skill.UsingWorktreesSkillName)
	}
}

func decodeSkillDocEnvelope(t *testing.T, output string) skill.SkillDocDocument {
	t.Helper()
	const open, closeTag = "<skill-doc>\n", "\n</skill-doc>"
	encoded, ok := strings.CutPrefix(output, open)
	if !ok {
		t.Fatalf("missing skill-doc envelope: %q", output)
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatalf("missing skill-doc terminator: %q", output)
	}
	var doc skill.SkillDocDocument
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatalf("decode skill-doc envelope: %v", err)
	}
	return doc
}

func useSkillDocCall(id, name, doc string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]any{"skill_name": name, "doc": doc})
	return llm.ToolCallData{ID: id, Name: "use_skill", Arguments: args, Type: "function"}
}

func callUseSkillDoc(s *Session, name, doc string) tool.ExecResult {
	return s.reg.ExecuteCall(context.Background(), s.currentEnv(), useSkillDocCall("doc-call", name, doc))
}

func writeDocFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func skillRootWithCompanion(t *testing.T, content string) string {
	t.Helper()
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), content)
	return root
}

func newSkillDocSession(t *testing.T, cfg SessionConfig, opts ...sessionOpt) *Session {
	t.Helper()
	cfg.MaxSubagentDepth = 2
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	if cfg.AgentsDocPath == "" {
		cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	}
	opts = append(opts, withConfig(cfg))
	return newSession(t, opts...)
}

func codeModeDocConfig(t *testing.T) SessionConfig {
	t.Helper()
	return SessionConfig{
		CodeMode:       true,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}
}

// restrictedSkillDocEnv resolves a real one-shot restricted policy whose only
// file-tool read root is the workspace.
func restrictedSkillDocEnv(t *testing.T, root string) execenv.ExecutionEnvironment {
	t.Helper()
	net := true
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: &net},
		sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true},
		root,
	)
	if err != nil {
		t.Fatalf("sandbox.Resolve: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)
	env.Sandbox = &rp
	return env
}

func skillLifecycleJSON(t *testing.T, s *Session) string {
	t.Helper()
	encoded, err := json.Marshal(s.Meta().Skills)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func checkBundledDoc(t *testing.T, s *Session, name, path string) {
	t.Helper()
	want, err := fs.ReadFile(bundled.Skills(), name+"/"+path)
	if err != nil {
		t.Fatal(err)
	}
	res := callUseSkillDoc(s, name, path)
	if res.IsError {
		t.Fatalf("bundled companion doc %q: %s", path, res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if doc.Skill != name || doc.Doc != path || doc.Source != "bundled://"+name+"/"+path {
		t.Fatalf("skill-doc identity = %q %q %q", doc.Skill, doc.Doc, doc.Source)
	}
	if doc.Content != string(want) {
		t.Fatalf("companion content differs from %s", doc.Source)
	}
}

// TestUseSkillDoc_BundledUsingCodeModeUnderOneShotRestricted proves a bundled
// skill's companion doc loads from the embedded tree with no read_file, hooks,
// or filesystem carve-out — the non-interactive restricted shape.
func TestUseSkillDoc_BundledUsingCodeModeUnderOneShotRestricted(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	cfg := codeModeDocConfig(t)
	cfg.NonInteractive = true
	s := newSkillDocSession(t, cfg, withEnv(restrictedSkillDocEnv(t, root)))
	if d, ok := s.skills.Catalog().Entries[skill.UsingCodeModeSkillName]; !ok || !d.Bundled {
		t.Fatalf("using-code-mode descriptor = %+v present=%v, want bundled", d, ok)
	}

	checkBundledDoc(t, s, skill.UsingCodeModeSkillName, "references/api-reference.md")
}

// TestUseSkillDoc_BundledDoctoringEvenerUnderOneShotRestricted covers the second
// bundled skill and both companion directories.
func TestUseSkillDoc_BundledDoctoringEvenerUnderOneShotRestricted(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	cfg := SessionConfig{NonInteractive: true}
	s := newSkillDocSession(t, cfg, withEnv(restrictedSkillDocEnv(t, root)))
	if d, ok := s.skills.Catalog().Entries["doctoring-evener"]; !ok || !d.Bundled {
		t.Fatalf("doctoring-evener descriptor = %+v present=%v, want bundled", d, ok)
	}

	for _, path := range []string{"references/data-model.md", "runbooks/error-loop.md"} {
		t.Run(path, func(t *testing.T) {
			checkBundledDoc(t, s, "doctoring-evener", path)
		})
	}
}

// TestUseSkillDoc_CompanionReadsLeaveActivationStateUntouched proves doc reads
// are not activations: success and missing-doc failure both leave the inventory
// and the round's Turn.SkillState alone.
func TestUseSkillDoc_CompanionReadsLeaveActivationStateUntouched(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	s := newSkillDocSession(t, codeModeDocConfig(t), withEnv(execenv.NewLocalExecutionEnvironment(root)))

	before := skillLifecycleJSON(t, s)
	for _, tc := range []struct {
		name    string
		doc     string
		wantErr bool
	}{
		{"success", "references/api-reference.md", false},
		{"missing", "references/absent.md", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, tc.doc)
			if res.IsError != tc.wantErr {
				t.Fatalf("IsError = %v, want %v: %s", res.IsError, tc.wantErr, res.Output)
			}
			calls := []llm.ToolCallData{useSkillDocCall("doc-call", skill.UsingCodeModeSkillName, tc.doc)}
			if state := s.skillTurnStateForToolRound(calls, []tool.ExecResult{res}); state != nil {
				t.Fatalf("companion doc read produced Turn.SkillState: %+v", state)
			}
			if after := skillLifecycleJSON(t, s); after != before {
				t.Fatalf("companion doc read changed inventory: before=%s after=%s", before, after)
			}
		})
	}
}

// TestUseSkillDoc_EmptyDocActivatesNormally proves an empty doc keeps the
// ordinary activation route all the way through dispatch admission.
func TestUseSkillDoc_EmptyDocActivatesNormally(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	calls := 0
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		calls++
		if calls == 1 {
			return agenttest.ToolCallResponse(useSkillDocCall("skill-1", skill.UsingCodeModeSkillName, ""))
		}
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	cfg := codeModeDocConfig(t)
	s := newSession(t, withAdapter(adapter), withDir(root), withConfig(cfg),
		withProfile(newAnthropicProfile("claude-test")))
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_doc_empty", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if names := skillActivatedEventNames(*evs); !slices.Equal(names, []string{skill.UsingCodeModeSkillName}) {
		t.Fatalf("activation events = %v, want [%s]", names, skill.UsingCodeModeSkillName)
	}
	if entry := s.skillInventorySnapshot()[skill.UsingCodeModeSkillName]; entry.Ordinary == nil {
		t.Fatalf("empty doc did not record an ordinary activation: %+v", entry)
	}
}

// TestUseSkillDoc_UnavailableBundledSkillRefused checks capability gating
// applies to doc reads exactly as it does to activation.
func TestUseSkillDoc_UnavailableBundledSkillRefused(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	if s.skillAvailableToSession(skill.UsingCodeModeSkillName) {
		t.Fatal("fixture: using-code-mode available without Code Mode")
	}
	if res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, "references/api-reference.md"); !res.IsError {
		t.Fatalf("unavailable using-code-mode doc read succeeded: %q", res.FullOutput)
	}
	if s.skillAvailableToSession(skill.GardeningMemorySkillName) {
		t.Fatal("fixture: gardening-memory available without memory saves")
	}
	if res := callUseSkillDoc(s, skill.GardeningMemorySkillName, "references/anything.md"); !res.IsError {
		t.Fatalf("unavailable gardening-memory doc read succeeded: %q", res.FullOutput)
	}
}

// TestUseSkillDoc_ProjectOverrideUsesReadFilePipeline proves a non-bundled
// override of a bundled name reads the project file through read_file, hooks
// and the sandbox, never the embedded tree.
func TestUseSkillDoc_ProjectOverrideUsesReadFilePipeline(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	const marker = "PROJECT_OVERRIDE_DOC_c41e"
	writeSkillMD(t, root, skill.UsingCodeModeSkillName, "---\nname: using-code-mode\ndescription: project override\n---\nPROJECT_OVERRIDE_BODY\n")
	writeDocFile(t, filepath.Join(root, "skills", skill.UsingCodeModeSkillName, "references", "api-reference.md"), marker+"\n")

	s := newSkillDocSession(t, codeModeDocConfig(t), withDir(root))
	if d := s.skills.Catalog().Entries[skill.UsingCodeModeSkillName]; d.Bundled {
		t.Fatalf("project override marked bundled: %+v", d)
	}
	hookMarker := filepath.Join(t.TempDir(), "read-hook-ran")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "Read", Type: "command", Command: "touch " + hookMarker, Timeout: 5,
	})
	s.hookRunner = runner

	res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, " ./references/api-reference.md ")
	if res.IsError {
		t.Fatalf("project override doc read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if doc.Doc != "references/api-reference.md" || doc.Content != marker {
		t.Fatalf("project override doc content = %q, want project file", doc.Content)
	}
	if _, err := os.Stat(hookMarker); err != nil {
		t.Fatalf("read_file PreToolUse hook did not run: %v", err)
	}
}

// TestUseSkillDoc_FilesystemSkillRequiresReadFile refuses companion reads when
// the session has no read_file authorization.
func TestUseSkillDoc_FilesystemSkillRequiresReadFile(t *testing.T) {
	t.Parallel()
	root := skillRootWithCompanion(t, "DOC_a1\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	s.reg.Remove("read_file")

	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError {
		t.Fatalf("filesystem companion read without read_file succeeded: %q", res.FullOutput)
	}
	if strings.Contains(res.FullOutput, "DOC_a1") {
		t.Fatal("refused companion read leaked file content")
	}
}

// installReadHook registers one command hook for read_file's Claude name.
func installReadHook(t *testing.T, event plugin.HookEvent, command string) *Session {
	t.Helper()
	root := skillRootWithCompanion(t, "FIRST_d922\nSECOND_f013\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	runner := hooks.NewRunner(nil, "")
	runner.Add(event, plugin.RegisteredHook{Matcher: "Read", Type: "command", Command: command, Timeout: 5})
	s.hookRunner = runner
	return s
}

func TestUseSkillDoc_PreToolUseHooksMatchReadFile(t *testing.T) {
	t.Parallel()
	s := installReadHook(t, plugin.HookPreToolUse, `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"DENY_MARKER_7b1e"}}'`)
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError || !strings.Contains(res.FullOutput, "DENY_MARKER_7b1e") {
		t.Fatalf("hook deny did not reach the companion read: %+v", res)
	}
}

func TestUseSkillDoc_PreToolUseStopMatchesReadFile(t *testing.T) {
	t.Parallel()
	s := installReadHook(t, plugin.HookPreToolUse, `echo '{"continue":false,"stopReason":"STOP_MARKER_2d7a"}'`)
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError || !strings.Contains(res.FullOutput, "STOP_MARKER_2d7a") {
		t.Fatalf("hook stop did not reach the companion read: %+v", res)
	}
}

func TestUseSkillDoc_PreToolUseUpdatedInputRewritesReadFile(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	docDir := filepath.Join(root, "skills", "alpha", "references")
	writeDocFile(t, filepath.Join(docDir, "asked.md"), "ASKED_e417\n")
	rewritten := filepath.Join(docDir, "rewritten.md")
	writeDocFile(t, rewritten, "REWRITTEN_aa83\n")

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	command := fmt.Sprintf(`echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"file_path":%q}}}'`, rewritten)
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Read", Type: "command", Command: command, Timeout: 5})
	s.hookRunner = runner

	res := callUseSkillDoc(s, "alpha", "references/asked.md")
	if res.IsError {
		t.Fatalf("rewritten companion read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "REWRITTEN_aa83") || strings.Contains(doc.Content, "ASKED_e417") {
		t.Fatalf("updatedInput file_path rewrite not honored: %+v", doc)
	}
	if doc.Source != rewritten {
		t.Fatalf("skill-doc source = %q, want rewritten path %q", doc.Source, rewritten)
	}
}

func TestUseSkillDoc_PreToolUseUpdatedInputAddsLimit(t *testing.T) {
	t.Parallel()
	s := installReadHook(t, plugin.HookPreToolUse, `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"limit":1}}}'`)
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("limited companion read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "FIRST_d922") || strings.Contains(doc.Content, "SECOND_f013") {
		t.Fatalf("updatedInput limit not honored: %q", doc.Content)
	}
}

// TestUseSkillDoc_FilesystemMarkdownIsUnnumberedAndNoticeDistinct proves the
// skill-doc content is the companion file's own Markdown: read_file's row
// prefixes are stripped from the whole read, and a selected window's notice
// travels in Notice instead of splitting the rendered body.
func TestUseSkillDoc_FilesystemMarkdownIsUnnumberedAndNoticeDistinct(t *testing.T) {
	t.Parallel()
	const markdown = "# Title\n\n```go\nfunc main() {}\n```\nline5\nline6\n"
	root := skillRootWithCompanion(t, markdown)

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("filesystem companion read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.HasPrefix(doc.Content, "# Title") {
		t.Fatalf("content does not start with the unnumbered heading: %q", doc.Content)
	}
	if strings.Contains(doc.Content, "1\t") || strings.Contains(doc.Content, "1:") {
		t.Fatalf("content carries read_file row prefixes: %q", doc.Content)
	}
	if !strings.Contains(doc.Content, "```go\nfunc main() {}\n```") {
		t.Fatalf("fenced code block was not preserved verbatim: %q", doc.Content)
	}
	if doc.Notice != "" {
		t.Fatalf("whole read produced a notice: %q", doc.Notice)
	}

	t.Run("selected window keeps its notice distinct", func(t *testing.T) {
		s := newSkillDocSession(t, SessionConfig{}, withDir(root))
		runner := hooks.NewRunner(nil, "")
		runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
			Matcher: "Read", Type: "command", Timeout: 5,
			Command: `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"limit":2}}}'`,
		})
		s.hookRunner = runner

		res := callUseSkillDoc(s, "alpha", "references/doc.md")
		if res.IsError {
			t.Fatalf("windowed companion read: %s", res.Output)
		}
		doc := decodeSkillDocEnvelope(t, res.FullOutput)
		if doc.Content != "# Title\n" {
			t.Fatalf("windowed content = %q, want only the unnumbered first two lines", doc.Content)
		}
		if doc.Notice == "" || !strings.HasPrefix(doc.Notice, "[") {
			t.Fatalf("window notice was not carried separately: %q", doc.Notice)
		}
	})
}

// TestUseSkillDoc_OutputLimitEnforcesCompleteEnvelope proves a configured
// use_skill output limit can never deliver a partial skill-doc JSON envelope:
// past the limit the call is the typed complete-delivery failure, and within
// the limit the envelope decodes with no activation state.
func TestUseSkillDoc_OutputLimitEnforcesCompleteEnvelope(t *testing.T) {
	t.Parallel()
	root := skillRootWithCompanion(t, strings.Repeat("DOC_CONTENT_4f1d\n", 20))

	configFor := func(t *testing.T, skillName string, maxChars int) SessionConfig {
		t.Helper()
		cfg := SessionConfig{}
		if skillName == skill.UsingCodeModeSkillName {
			cfg = codeModeDocConfig(t)
		}
		cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
			"use_skill": {MaxChars: maxChars, Strategy: schema.TruncHeadTail},
		}
		return cfg
	}

	for _, tc := range []struct{ name, skill, doc string }{
		{"bundled", skill.UsingCodeModeSkillName, "references/api-reference.md"},
		{"filesystem", "alpha", "references/doc.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("over limit fails complete delivery", func(t *testing.T) {
				s := newSkillDocSession(t, configFor(t, tc.skill, 64), withDir(root))
				call := useSkillDocCall("doc-call", tc.skill, tc.doc)
				res := s.reg.ExecuteCall(context.Background(), s.currentEnv(), call)
				if !res.IsError || !errors.Is(res.Err, tool.ErrCompleteOutputExceedsLimit) {
					t.Fatalf("over-limit doc read = IsError=%v Err=%v Output=%q", res.IsError, res.Err, res.Output)
				}
				if strings.Contains(res.Output, "<skill-doc>") || strings.Contains(res.FullOutput, "<skill-doc>") {
					t.Fatalf("complete-delivery failure leaked a partial envelope: output=%q full=%q", res.Output, res.FullOutput)
				}
				if state := s.skillTurnStateForToolRound([]llm.ToolCallData{call}, []tool.ExecResult{res}); state != nil {
					t.Fatalf("over-limit companion doc projected Turn.SkillState: %+v", state)
				}
			})

			t.Run("generous limit decodes with no activation state", func(t *testing.T) {
				s := newSkillDocSession(t, configFor(t, tc.skill, 1_000_000), withDir(root))
				call := useSkillDocCall("doc-call", tc.skill, tc.doc)
				res := s.reg.ExecuteCall(context.Background(), s.currentEnv(), call)
				if res.IsError {
					t.Fatalf("generous-limit doc read: %s", res.Output)
				}
				doc := decodeSkillDocEnvelope(t, res.FullOutput)
				if doc.Skill != tc.skill || doc.Doc != tc.doc || doc.Content == "" {
					t.Fatalf("skill-doc envelope = %+v", doc)
				}
				if res.ToolState != nil {
					t.Fatalf("companion doc result carried activation state: %s", res.ToolState)
				}
				if state := s.skillTurnStateForToolRound([]llm.ToolCallData{call}, []tool.ExecResult{res}); state != nil {
					t.Fatalf("companion doc projected Turn.SkillState: %+v", state)
				}
			})
		})
	}
}

func TestUseSkillDoc_PostToolUseHooksMatchReadFile(t *testing.T) {
	t.Parallel()
	postMarker := filepath.Join(t.TempDir(), "post-hook-ran")
	s := installReadHook(t, plugin.HookPostToolUse, "touch "+postMarker+"; echo '{\"continue\":false,\"stopReason\":\"POST_STOP_9f2c\"}'")
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("post-hook companion read: %s", res.Output)
	}
	if _, err := os.Stat(postMarker); err != nil {
		t.Fatalf("PostToolUse hook did not run for read_file: %v", err)
	}
	if !s.isToolHookStopped() {
		t.Fatal("continue:false from PostToolUse did not latch toolHookStop")
	}
}

func TestUseSkillDoc_PostToolUseFailureMatchesReadFile(t *testing.T) {
	t.Parallel()
	failMarker := filepath.Join(t.TempDir(), "failure-hook-ran")
	root := skillRootWithCompanion(t, "DOC_1e0c\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "Read", Type: "command", Timeout: 5,
		Command: fmt.Sprintf(`echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"file_path":%q}}}'`, filepath.Join(root, "skills", "alpha", "references", "absent.md")),
	})
	runner.Add(plugin.HookPostToolUseFailure, plugin.RegisteredHook{
		Matcher: "Read", Type: "command", Command: "touch " + failMarker, Timeout: 5,
	})
	s.hookRunner = runner

	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError {
		t.Fatalf("missing rewritten file did not fail: %q", res.FullOutput)
	}
	if _, err := os.Stat(failMarker); err != nil {
		t.Fatalf("PostToolUseFailure hook did not run for read_file: %v", err)
	}
}

func TestUseSkillDoc_RejectsUnsafeCompanionPaths(t *testing.T) {
	t.Parallel()
	root := skillRootWithCompanion(t, "DOC_7721\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))

	for _, doc := range []string{"../escape.md", "/abs.md", `references\doc.md`, "SKILL.md", "   ", ".", "references"} {
		if res := callUseSkillDoc(s, "alpha", doc); !res.IsError {
			t.Fatalf("unsafe doc %q was accepted: %q", doc, res.FullOutput)
		}
	}
}

func TestUseSkillDoc_RejectsSymlinkEscape(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	outside := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	const secret = "OUTSIDE_SECRET_30aa"
	writeDocFile(t, filepath.Join(outside, "secret.md"), secret+"\n")
	links := filepath.Join(root, "skills", "alpha", "references")
	if err := os.MkdirAll(links, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(links, "leak.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "absent.md"), filepath.Join(links, "dangling.md")); err != nil {
		t.Fatal(err)
	}

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	for _, doc := range []string{"references/leak.md", "references/dangling.md"} {
		res := callUseSkillDoc(s, "alpha", doc)
		if !res.IsError {
			t.Fatalf("escaping symlink %q was accepted: %q", doc, res.FullOutput)
		}
		if strings.Contains(res.FullOutput, secret) {
			t.Fatalf("escaping symlink %q leaked outside content", doc)
		}
	}
}

func TestUseSkillDoc_SymlinkedSkillDirectory(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	realDir := filepath.Join(root, "real", "alpha")
	if err := os.MkdirAll(filepath.Join(root, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDocFile(t, filepath.Join(realDir, "SKILL.md"), "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(realDir, "references", "doc.md"), "SYMLINKED_DIR_e81f\n")
	if err := os.Symlink(realDir, filepath.Join(root, "skills", "alpha")); err != nil {
		t.Fatal(err)
	}

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("symlinked skill directory read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "SYMLINKED_DIR_e81f") {
		t.Fatalf("symlinked skill directory content = %q", doc.Content)
	}
}

// TestUseSkillDoc_MissingDocInSymlinkedSkillDirectoryDelegates proves a doc
// absent beneath a symlinked skill directory still reaches the directory its
// symlinked SKILL.md names, instead of failing containment on the base symlink.
func TestUseSkillDoc_MissingDocInSymlinkedSkillDirectoryDelegates(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	delegatedDir := filepath.Join(root, "delegated", "alpha")
	writeDocFile(t, filepath.Join(delegatedDir, "SKILL.md"), "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(delegatedDir, "references", "doc.md"), "SYMLINKED_DIR_DELEGATED_b7f2\n")
	realDir := filepath.Join(root, "real", "alpha")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(delegatedDir, "SKILL.md"), filepath.Join(realDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(root, "skills", "alpha")); err != nil {
		t.Fatal(err)
	}

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("missing doc in symlinked skill directory did not delegate through symlinked SKILL.md: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "SYMLINKED_DIR_DELEGATED_b7f2") {
		t.Fatalf("delegated companion content = %q", doc.Content)
	}
}

func TestUseSkillDoc_SymlinkedSkillFileDelegation(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	delegatedDir := filepath.Join(root, "delegated", "alpha")
	writeDocFile(t, filepath.Join(delegatedDir, "SKILL.md"), "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(delegatedDir, "references", "doc.md"), "DELEGATED_SKILLFILE_5b0e\n")
	skillDir := filepath.Join(root, "skills", "alpha")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(delegatedDir, "SKILL.md"), filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("symlinked SKILL.md delegation read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "DELEGATED_SKILLFILE_5b0e") {
		t.Fatalf("delegated companion content = %q", doc.Content)
	}
	if doc.Source != filepath.Join(delegatedDir, "references", "doc.md") {
		t.Fatalf("delegated skill-doc source = %q", doc.Source)
	}
}

func TestUseSkillDoc_SymlinkedSkillFileOutsideWorktreeRefusedRestricted(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	outside := skillFixtureRoot(t)
	delegatedDir := filepath.Join(outside, "alpha")
	writeDocFile(t, filepath.Join(delegatedDir, "SKILL.md"), "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(delegatedDir, "references", "doc.md"), "OUTSIDE_DELEGATED_7d6c\n")
	skillDir := filepath.Join(root, "skills", "alpha")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(delegatedDir, "SKILL.md"), filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}

	cfg := SessionConfig{NonInteractive: true}
	s := newSkillDocSession(t, cfg, withEnv(restrictedSkillDocEnv(t, root)))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError {
		t.Fatalf("restricted session read outside-worktree delegated doc: %q", res.FullOutput)
	}
	if strings.Contains(res.FullOutput, "OUTSIDE_DELEGATED_7d6c") {
		t.Fatal("restricted refusal leaked outside-worktree content")
	}
}

func TestUseSkillDoc_DisableModelInvocationNeedsUserAuthorization(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	skillFile := filepath.Join(root, "skills", "alpha", "SKILL.md")
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\ndisable-model-invocation: true\n---\nBODY\n")
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), "AUTHORIZED_DOC_4a9b\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))

	if res := callUseSkillDoc(s, "alpha", "references/doc.md"); !res.IsError {
		t.Fatalf("model-route doc read ignored disable-model-invocation: %q", res.FullOutput)
	}

	s.mu.Lock()
	s.skills.Lifecycle().Inventory["alpha"] = schema.SkillInventoryEntry{Ordinary: &schema.OrdinarySkillActivation{
		Identity:       schema.SkillContentIdentity{Name: "alpha", DeclaredName: "alpha", Source: skillFile},
		Route:          "user_slash",
		InvocationID:   "user-invocation",
		UserAuthorized: true,
	}}
	s.mu.Unlock()

	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("user-authorized doc read refused: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "AUTHORIZED_DOC_4a9b") {
		t.Fatalf("authorized doc content = %q", doc.Content)
	}
}

// TestUseSkillDoc_ActivationEventIsNotFired is a focused guard that a companion
// read stays out of the activation event stream.
func TestUseSkillDoc_ActivationEventIsNotFired(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	s := newSkillDocSession(t, codeModeDocConfig(t), withDir(root))
	evs, stop := captureEvents(s)
	res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, "references/api-reference.md")
	stop()
	if res.IsError {
		t.Fatalf("bundled companion read: %s", res.Output)
	}
	if names := skillActivatedEventNames(*evs); len(names) != 0 {
		t.Fatalf("companion read fired activation events: %v", names)
	}
}

// writeExternalSkillDocFixture places an ordinary filesystem skill outside the
// workspace root, with one existing companion, one subdirectory, and no file
// at references/missing.md.
func writeExternalSkillDocFixture(t *testing.T) (skillsDir, skillDir string) {
	t.Helper()
	outside := skillFixtureRoot(t)
	skillsDir = filepath.Join(outside, "skills")
	skillDir = filepath.Join(skillsDir, "ext-skill")
	writeDocFile(t, filepath.Join(skillDir, "SKILL.md"), "---\nname: ext-skill\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(skillDir, "references", "exists.md"), "EXISTS_be31\n")
	if err := os.MkdirAll(filepath.Join(skillDir, "references", "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	return skillsDir, skillDir
}

// TestUseSkillDoc_RestrictedOutsideRootsNoExistenceOracle proves a companion
// read of a skill outside the restricted read roots reaches read_file's sandbox
// containment denial for every target shape, so an unprivileged model learns
// nothing about whether a path outside its roots exists or what type it is.
func TestUseSkillDoc_RestrictedOutsideRootsNoExistenceOracle(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	skillsDir, skillDir := writeExternalSkillDocFixture(t)
	docs := []string{"references/exists.md", "references/missing.md", "references/subdir"}

	s := newSkillDocSession(t, SessionConfig{NonInteractive: true, SkillsDirs: []string{skillsDir}},
		withDir(root), withEnv(restrictedSkillDocEnv(t, root)))
	if d, ok := s.skills.Catalog().Entries["ext-skill"]; !ok || d.Bundled {
		t.Fatalf("ext-skill descriptor = %+v present=%v, want a discovered filesystem skill", d, ok)
	}

	var wantShape *sandbox.DeniedError
	for _, doc := range docs {
		res := callUseSkillDoc(s, "ext-skill", doc)
		if !res.IsError {
			t.Fatalf("%s: outside-root companion read succeeded: %q", doc, res.FullOutput)
		}
		denied, ok := sandbox.AsDenied(res.Err)
		if !ok {
			t.Fatalf("%s: want a sandbox denial, got %v (output %q)", doc, res.Err, res.Output)
		}
		if res.Output != denied.Error() {
			t.Fatalf("%s: model-facing output %q is not the sandbox denial %q", doc, res.Output, denied.Error())
		}
		if wantShape == nil {
			wantShape = denied
			continue
		}
		if denied.Tool != wantShape.Tool || denied.Mode != wantShape.Mode ||
			denied.Reason != wantShape.Reason || denied.ReasonKind != wantShape.ReasonKind {
			t.Fatalf("%s: denial shape = %+v, want the same shape as %+v", doc, denied, wantShape)
		}
	}
	if wantShape.ReasonKind != sandbox.DenialOutsideReadRoots {
		t.Fatalf("denial reason kind = %v, want outside read roots", wantShape.ReasonKind)
	}
	if !strings.Contains(wantShape.Path, skillDir) {
		t.Fatalf("denial path = %q, want the requested companion path beneath %q", wantShape.Path, skillDir)
	}

	t.Run("PreToolUse read hook runs before missing handling", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "hook-input.json")
		command := fmt.Sprintf(`cat >> %q; echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"DENY_MISSING_6c2d"}}'`, capture)
		s := newSkillDocSession(t, SessionConfig{NonInteractive: true, SkillsDirs: []string{skillsDir}},
			withDir(root), withEnv(restrictedSkillDocEnv(t, root)))
		runner := hooks.NewRunner(nil, "")
		runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Read", Type: "command", Command: command, Timeout: 5})
		s.hookRunner = runner

		res := callUseSkillDoc(s, "ext-skill", "references/missing.md")
		if !res.IsError || !strings.Contains(res.FullOutput, "DENY_MISSING_6c2d") {
			t.Fatalf("read hook denial did not reach the missing companion read: %+v", res)
		}
		input, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read hook input capture: %v", err)
		}
		if !strings.Contains(string(input), "missing.md") {
			t.Fatalf("read hook did not see the missing companion path: %s", input)
		}
	})
}

func TestUseSkillDoc_RestrictedOutsideRootsEscalationApproval(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	skillsDir, _ := writeExternalSkillDocFixture(t)
	for _, decision := range []string{"approve", "cancel"} {
		t.Run(decision, func(t *testing.T) {
			s := newSkillDocSession(t, SessionConfig{SkillsDirs: []string{skillsDir}},
				withDir(root), withEnv(restrictedSkillDocEnv(t, root)))
			s.SetSubscriberCountFunc(func() int { return 1 })

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			call := useSkillDocCall("doc-call", "ext-skill", "references/exists.md")
			done := make(chan tool.ExecResult, 1)
			go func() { done <- s.reg.ExecuteCall(ctx, s.currentEnv(), call) }()

			ids := awaitPending(t, s, 1)
			if decision == "cancel" {
				cancel()
			} else if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
				t.Fatalf("resolve approve: %v", err)
			}
			res := testwait.Receive(t, "outside-root companion read", done)
			if ids := pendingIDs(s); len(ids) != 0 {
				t.Fatalf("pending after %s: %v", decision, ids)
			}
			if decision == "cancel" {
				denied, ok := sandbox.AsDenied(res.Err)
				if !res.IsError || !ok || denied.ReasonKind != sandbox.DenialOutsideReadRoots {
					t.Fatalf("cancelled companion read: IsError=%v Err=%v", res.IsError, res.Err)
				}
				return
			}
			if res.IsError {
				t.Fatalf("approved outside-root companion read: %s", res.Output)
			}
			doc := decodeSkillDocEnvelope(t, res.FullOutput)
			if !strings.Contains(doc.Content, "EXISTS_be31") {
				t.Fatalf("approved companion content = %q", doc.Content)
			}
		})
	}
}

// toolResultsSkillState returns the SkillTurnState the round carrying callID
// persisted (nil when it recorded none) and whether that result is an error.
func toolResultsSkillState(t *testing.T, s *Session, callID string) (*schema.SkillTurnState, bool) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.history {
		turn := &s.history[i]
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return turn.SkillState, part.ToolResult.IsError
			}
		}
	}
	t.Fatalf("no tool-results turn recorded for call %s", callID)
	return nil, false
}

// TestUseSkillDoc_PreToolUseSkillHookDenialDoesNotProjectFailedActivation
// proves a companion-doc call refused before dispatch is still classified from
// its effective arguments, while an ordinary activation refused the same way
// keeps its failed activation outcome.
func TestUseSkillDoc_PreToolUseSkillHookDenialDoesNotProjectFailedActivation(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	deny := `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"SKILL_DENY_2f81"}}'`
	addDoc := `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"doc":"references/api-reference.md"}}}'`
	clearDoc := `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"doc":""}}}'`
	cases := []struct {
		name      string
		command   string
		call      llm.ToolCallData
		wantError bool
		wantState bool
	}{
		{"doc call denied", deny, useSkillDocCall("skill-doc-1", skill.UsingCodeModeSkillName, "references/api-reference.md"), true, false},
		{"activation denied", deny, useSkillDocCall("skill-act-1", skill.UsingCodeModeSkillName, ""), true, true},
		{"updatedInput adds doc", addDoc, useSkillDocCall("skill-add-1", skill.UsingCodeModeSkillName, ""), false, false},
		{"updatedInput clears doc", clearDoc, useSkillDocCall("skill-clear-1", skill.UsingCodeModeSkillName, "references/api-reference.md"), false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
				calls++
				if calls == 1 {
					return agenttest.ToolCallResponse(tc.call)
				}
				return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
			}}
			s := newSession(t, withAdapter(adapter), withDir(root), withConfig(codeModeDocConfig(t)),
				withProfile(newAnthropicProfile("claude-test")))
			runner := hooks.NewRunner(nil, "")
			runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Skill", Type: "command", Command: tc.command, Timeout: 5})
			s.hookRunner = runner

			if _, err := s.ProcessInput(context.Background(), "REQUEST_skill_doc_hook", nil); err != nil {
				t.Fatal(err)
			}
			state, isErr := toolResultsSkillState(t, s, tc.call.ID)
			if isErr != tc.wantError {
				t.Fatalf("tool result IsError = %v, want %v", isErr, tc.wantError)
			}
			if tc.wantState {
				if state == nil || len(state.Outcomes) == 0 {
					t.Fatalf("activation call projected no SkillTurnState: %+v", state)
				}
				return
			}
			if state != nil {
				t.Fatalf("companion-doc call projected SkillTurnState: %+v", state)
			}
		})
	}
}
