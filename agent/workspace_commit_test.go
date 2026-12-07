package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestWorkspaceCommit_DoorSyncedAtomicAndMultiCellBatchRecovery(t *testing.T) {
	t.Parallel()

	t.Run("uses DoorSynced and never downgrades use_skill in same round", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		// Stage generation G1 in code_workspace (head.json must NOT be promoted yet).
		blobHash, _, err := s.codeWorkspaceStore().PutBlobStream(bytes.NewReader([]byte("cell-1-blob")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream: %v", err)
		}
		g1, err := s.codeWorkspaceStore().StageGeneration([]byte(`{"val":42}`), []string{blobHash})
		if err != nil {
			t.Fatalf("StageGeneration: %v", err)
		}

		// Attach a faultable transcript FS where Sync() fails once and Rollback fails,
		// then the recovery barrier Sync() succeeds. DoorSynced invokes Sync() twice
		// (append + recovery barrier); DoorDurable invokes Sync() only once.
		syncCalls := 0
		fs := attachEnvironmentFailureFS(t, s)
		fs.mu.Lock()
		fs.failure = errors.New("first sync fails")
		fs.rollbackFailure = errors.New("rollback fails")
		fs.onFailure = func() {
			syncCalls++
		}
		fs.mu.Unlock()

		// Include a terminal job result AND a use_skill result AND a code workspace commit
		// in the same round to verify DoorSynced is chosen and never downgraded.
		skillIdentity := schema.SkillContentIdentity{
			Name:         "code-skill",
			DeclaredName: "code-skill",
			Source:       filepath.Join(t.TempDir(), "code-skill", "SKILL.md"),
			FileDigest:   "digest-1",
		}
		obligation := schema.SkillDeliveryObligation{
			InvocationID: "inv-code-skill",
			ToolCallID:   "call-skill",
			Identity:     skillIdentity,
			Route:        "model_tool",
		}
		skillStateBytes, err := json.Marshal(skillToolState{
			Outcome: schema.SkillActivationOutcome{
				SessionID:    s.id,
				InvocationID: obligation.InvocationID,
				ToolCallID:   "call-skill",
				Identity:     skillIdentity,
				Status:       "pending",
			},
			Obligation: &obligation,
		})
		if err != nil {
			t.Fatalf("marshal skillToolState: %v", err)
		}

		calls := []llm.ToolCallData{
			{ID: "call-code", Name: "run_code", Type: "function"},
			{ID: "call-skill", Name: "use_skill", Type: "function"},
		}
		results := []tool.ExecResult{
			{
				ToolName: "run_code",
				CallID:   "call-code",
				Output:   "ok",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "call-code",
					ResultOrdinal:  0,
					CellID:         "cell-1",
					WorkspaceGenID: g1,
					Status:         "ok",
					LLMCalls: []schema.CodeLLMCallRecord{
						{
							QueryID:         "q-1",
							Intent:          "Summarizing log",
							Phase:           "summarize",
							RequestedRoute:  "openai/gpt-mini",
							ActualRoute:     "openai/gpt-mini",
							InputTokens:     100,
							OutputTokens:    40,
							CacheReadTokens: 25,
							Status:          "ok",
						},
					},
				},
			},
			{
				ToolName:  "use_skill",
				CallID:    "call-skill",
				Output:    "loaded",
				ToolState: skillStateBytes,
			},
		}
		parts := []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-code", Name: "run_code", Content: "ok"}},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-skill", Name: "use_skill", Content: "loaded", ToolState: skillStateBytes}},
		}

		if err := s.appendToolResults(context.Background(), calls, results, parts); err != nil {
			t.Fatalf("appendToolResults: %v", err)
		}
		if syncCalls == 0 {
			t.Fatal("expected DoorSynced sync fault to trigger")
		}

		// Durable head.json must be promoted to g1.
		gotGen, gotSnap, err := s.codeWorkspaceStore().LoadHead()
		if err != nil || gotGen != g1 || string(gotSnap) != `{"val":42}` {
			t.Fatalf("LoadHead after DoorSynced commit = (%q, %q, %v), want (%q, val=42, nil)", gotGen, gotSnap, err, g1)
		}

		// Verify transcript carries CodeCalls, summed sub-LM Usage, empty Model, and SkillState.
		data, err := readTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("readTranscriptFull: %v", err)
		}
		var found *schema.Turn
		for i := range data.Entries {
			if data.Entries[i].Turn.Kind == schema.TurnToolResults {
				found = &data.Entries[i].Turn
			}
		}
		if found == nil {
			t.Fatal("missing TurnToolResults in transcript")
		}
		if len(found.CodeCalls) != 1 || found.CodeCalls[0].OuterCallID != "call-code" || found.CodeCalls[0].ResultOrdinal != 0 || found.CodeCalls[0].WorkspaceGenID != g1 {
			t.Fatalf("persisted CodeCalls = %+v, want outer_call_id=call-code ordinal=0 gen=%q", found.CodeCalls, g1)
		}
		if found.Usage.InputTokens != 100 || found.Usage.OutputTokens != 40 || found.Usage.TotalTokens != 140 || found.Usage.CacheReadTokens == nil || *found.Usage.CacheReadTokens != 25 {
			t.Fatalf("persisted Usage = %+v, want input=100 output=40 total=140 cache_read=25", found.Usage)
		}
		if found.Model != "" {
			t.Fatalf("persisted TurnToolResults.Model = %q, want empty so sub-LM usage never clobbers model identity", found.Model)
		}
		if found.SkillState == nil || len(found.SkillState.Obligations) != 1 {
			t.Fatalf("persisted SkillState = %+v, want 1 obligation preserved", found.SkillState)
		}
	})

	t.Run("absent DoorSynced failure does not promote head and clears staged head", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		// Establish durable head G0 first.
		g0, err := s.codeWorkspaceStore().StageGeneration([]byte(`{"v":0}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g0: %v", err)
		}
		if err := s.codeWorkspaceStore().PromoteHead(g0); err != nil {
			t.Fatalf("PromoteHead g0: %v", err)
		}

		// Stage G1, then force an absent (rolled-back) DoorSynced write failure.
		g1, err := s.codeWorkspaceStore().StageGeneration([]byte(`{"v":1}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}
		attachEnvironmentRolledBackWrite(t, s, errors.New("sync failed"), errors.New("seek failed"))

		calls := []llm.ToolCallData{{ID: "call-absent", Name: "run_code", Type: "function"}}
		results := []tool.ExecResult{{
			ToolName: "run_code",
			CallID:   "call-absent",
			Output:   "ok",
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:    "call-absent",
				WorkspaceGenID: g1,
				Status:         "ok",
			},
		}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-absent", Name: "run_code", Content: "ok"}}}

		if err := s.appendToolResults(context.Background(), calls, results, parts); err == nil {
			t.Fatal("appendToolResults succeeded on rolled-back DoorSynced failure, want error")
		}

		// Durable head must stay at g0, AND staged head must be cleared so ActiveHead reverts to g0.
		durGen, _, err := s.codeWorkspaceStore().LoadHead()
		if err != nil || durGen != g0 {
			t.Fatalf("LoadHead after absent failure = (%q, %v), want %q", durGen, err, g0)
		}
		actGen, _, err := s.codeWorkspaceStore().ActiveHead()
		if err != nil || actGen != g0 {
			t.Fatalf("ActiveHead after absent failure = (%q, %v), want %q (staged head cleared)", actGen, err, g0)
		}
	})

	t.Run("retained-unsynced adopts turn without duplicating and defers head promotion", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		g0, err := s.codeWorkspaceStore().StageGeneration([]byte(`{"v":0}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g0: %v", err)
		}
		if err := s.codeWorkspaceStore().PromoteHead(g0); err != nil {
			t.Fatalf("PromoteHead g0: %v", err)
		}

		g1, err := s.codeWorkspaceStore().StageGeneration([]byte(`{"v":1}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}
		attachEnvironmentUnverifiableWrite(t, s, errors.New("sync fail"), errors.New("rollback fail"), errors.New("barrier fail"))

		calls := []llm.ToolCallData{{ID: "call-retained", Name: "run_code", Type: "function"}}
		results := []tool.ExecResult{{
			ToolName: "run_code",
			CallID:   "call-retained",
			Output:   "ok",
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:    "call-retained",
				WorkspaceGenID: g1,
				Status:         "ok",
			},
		}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-retained", Name: "run_code", Content: "ok"}}}

		// ErrRetainedUnsynced is adopted (returns nil), NOT re-appended/duplicated.
		if err := s.appendToolResults(context.Background(), calls, results, parts); err != nil {
			t.Fatalf("appendToolResults on retained-unsynced err = %v, want nil (adopted)", err)
		}

		// Durable head.json must NOT be promoted before sync is confirmed.
		durGen, _, err := s.codeWorkspaceStore().LoadHead()
		if err != nil || durGen != g0 {
			t.Fatalf("LoadHead on retained-unsynced = (%q, %v), want %q (not promoted yet)", durGen, err, g0)
		}
		// Staged head stays at g1 for in-process continuity until next confirmed sync.
		actGen, _, err := s.codeWorkspaceStore().ActiveHead()
		if err != nil || actGen != g1 {
			t.Fatalf("ActiveHead on retained-unsynced = (%q, %v), want %q", actGen, err, g1)
		}

		// Transcript has the retained TurnToolResults exactly once.
		data, err := readTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("readTranscriptFull: %v", err)
		}
		toolResultTurns := 0
		for _, entry := range data.Entries {
			if entry.Turn.Kind == schema.TurnToolResults {
				toolResultTurns++
			}
		}
		if toolResultTurns != 1 {
			t.Fatalf("transcript TurnToolResults count = %d, want 1", toolResultTurns)
		}
	})

	t.Run("head promoted when transcript succeeds even if post-commit delivery plan fails", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		// Seed a real inline delegate delivery commit on s.delegateController,
		// then close the controller's store so post-commit delivery completion
		// fails AFTER DoorSynced has already committed the transcript turn.
		seedDelegateControllerIdle(t, s.delegateController, "dlg_postcommit", "")
		lease, waiter := startDelegateDeliveryGeneration(t, s.delegateController, "dlg_postcommit", true)
		plan := finishDelegateDeliveryGeneration(t, s.delegateController, lease, "inline").deliveries[0]
		if _, err := deliverDelegatePacket(plan, nil); err != nil {
			t.Fatalf("handoff inline delivery: %v", err)
		}
		resolution := <-waiter.resolution
		if resolution.commit == nil {
			t.Fatal("inline handoff returned no delivery commit")
		}

		g1, err := s.codeWorkspaceStore().StageGeneration([]byte(`{"committed":true}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}

		s.queueDelegateDeliveryCommit("call-with-delivery", resolution.commit)
		if err := s.delegateController.store.Close(); err != nil {
			t.Fatalf("close delegate store to trigger post-commit error: %v", err)
		}

		calls := []llm.ToolCallData{
			{ID: "call-with-delivery", Name: "run_code", Type: "function"},
		}
		results := []tool.ExecResult{
			{
				ToolName: "run_code",
				CallID:   "call-with-delivery",
				Output:   "ok",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "call-with-delivery",
					WorkspaceGenID: g1,
					Status:         "ok",
				},
			},
		}
		parts := []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-with-delivery", Name: "run_code", Content: "ok"}},
		}

		err = s.appendToolResults(context.Background(), calls, results, parts)
		if err == nil {
			t.Fatal("appendToolResults succeeded after delegate store close, want post-commit delivery error")
		}

		// Head MUST STILL BE PROMOTED because the transcript commit succeeded before delivery completion!
		durGen, gotSnap, err := s.codeWorkspaceStore().LoadHead()
		if err != nil || durGen != g1 || string(gotSnap) != `{"committed":true}` {
			t.Fatalf("LoadHead after post-commit delivery error = (%q, %q, %v), want (%q, committed, nil)", durGen, gotSnap, err, g1)
		}
	})

	t.Run("multi-cell batch recovery and appendCanceledToolResults adopts completed generations", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		// Cell 1 succeeds -> stages G1 (head.json still empty).
		b1, _, err := s.codeWorkspaceStore().PutBlobStream(bytes.NewReader([]byte("from-cell-1")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream b1: %v", err)
		}
		g1, err := s.codeWorkspaceStore().StageGeneration([]byte(`{"cell1":"ok"}`), []string{b1})
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}

		// Cell 2 kills worker (no generation staged).
		// Cell 3 respawns worker and rehydrates from round-local staged head (ActiveHead() -> G1!).
		rehydratedGen, rehydratedSnap, err := s.codeWorkspaceStore().ActiveHead()
		if err != nil || rehydratedGen != g1 || string(rehydratedSnap) != `{"cell1":"ok"}` {
			t.Fatalf("cell 3 rehydration ActiveHead = (%q, %q, %v), want (%q, cell1 ok, nil)", rehydratedGen, rehydratedSnap, err, g1)
		}

		// Cell 3 reads cell 1's state and stages G3.
		b3, _, err := s.codeWorkspaceStore().PutBlobStream(bytes.NewReader([]byte("from-cell-3")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream b3: %v", err)
		}
		g3, err := s.codeWorkspaceStore().StageGeneration([]byte(`{"cell1":"ok","cell3":"ok"}`), []string{b1, b3})
		if err != nil {
			t.Fatalf("StageGeneration g3: %v", err)
		}

		// Cell 4 cancels mid-batch -> appendCanceledToolResults runs with results[0..2] populated and results[3] empty.
		calls := []llm.ToolCallData{
			{ID: "cell-1", Name: "run_code", Type: "function"},
			{ID: "cell-2", Name: "run_code", Type: "function"},
			{ID: "cell-3", Name: "run_code", Type: "function"},
			{ID: "cell-4", Name: "run_code", Type: "function"},
		}
		results := []tool.ExecResult{
			{
				ToolName: "run_code",
				CallID:   "cell-1",
				Output:   "cell1-out",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "cell-1",
					ResultOrdinal:  0,
					WorkspaceGenID: g1,
					Status:         "ok",
					LLMCalls: []schema.CodeLLMCallRecord{
						{QueryID: "q1", InputTokens: 50, OutputTokens: 10, Status: "ok"},
					},
				},
			},
			{
				ToolName: "run_code",
				CallID:   "cell-2",
				Output:   "worker killed",
				IsError:  true,
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:   "cell-2",
					ResultOrdinal: 1,
					Status:        "oom",
				},
			},
			{
				ToolName: "run_code",
				CallID:   "cell-3",
				Output:   "cell3-out",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "cell-3",
					ResultOrdinal:  2,
					WorkspaceGenID: g3,
					Status:         "ok",
					LLMCalls: []schema.CodeLLMCallRecord{
						{QueryID: "q3", InputTokens: 70, OutputTokens: 20, CacheReadTokens: 15, Status: "ok"},
					},
				},
			},
			{}, // cell-4 canceled before completion
		}

		s.appendCanceledToolResults(calls, results, context.Canceled)

		// Durable head.json must be promoted to G3!
		durGen, durSnap, err := s.codeWorkspaceStore().LoadHead()
		if err != nil || durGen != g3 || string(durSnap) != `{"cell1":"ok","cell3":"ok"}` {
			t.Fatalf("LoadHead after appendCanceledToolResults = (%q, %q, %v), want (%q, cell1+cell3, nil)", durGen, durSnap, err, g3)
		}

		// Transcript must record all 3 CodeCalls (with G1 and G3) and summed sub-LM Usage, with empty Model.
		data, err := readTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("readTranscriptFull: %v", err)
		}
		var found *schema.Turn
		for i := range data.Entries {
			if data.Entries[i].Turn.Kind == schema.TurnToolResults {
				found = &data.Entries[i].Turn
			}
		}
		if found == nil {
			t.Fatal("missing TurnToolResults after appendCanceledToolResults")
		}
		if len(found.CodeCalls) != 3 {
			t.Fatalf("CodeCalls count = %d, want 3", len(found.CodeCalls))
		}
		if found.CodeCalls[0].WorkspaceGenID != g1 || found.CodeCalls[1].WorkspaceGenID != "" || found.CodeCalls[2].WorkspaceGenID != g3 {
			t.Fatalf("CodeCalls gens = [%q, %q, %q], want [%q, \"\", %q]",
				found.CodeCalls[0].WorkspaceGenID, found.CodeCalls[1].WorkspaceGenID, found.CodeCalls[2].WorkspaceGenID, g1, g3)
		}
		if found.Usage.InputTokens != 120 || found.Usage.OutputTokens != 30 || found.Usage.TotalTokens != 150 || found.Usage.CacheReadTokens == nil || *found.Usage.CacheReadTokens != 15 {
			t.Fatalf("canceled round Usage = %+v, want input=120 output=30 total=150 cache_read=15", found.Usage)
		}
		if found.Model != "" {
			t.Fatalf("canceled round TurnToolResults.Model = %q, want empty", found.Model)
		}
	})
}
