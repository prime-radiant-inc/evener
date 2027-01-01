package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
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

		blobHash, _, err := s.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader([]byte("cell-1-blob")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream: %v", err)
		}
		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"val":42}`), []string{blobHash})
		if err != nil {
			t.Fatalf("StageGeneration: %v", err)
		}

		syncCalls := 0
		fs := attachEnvironmentFailureFS(t, s)
		fs.mu.Lock()
		fs.failure = errors.New("first sync fails")
		fs.rollbackFailure = errors.New("rollback fails")
		fs.onFailure = func() {
			syncCalls++
		}
		fs.mu.Unlock()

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
					OuterCallID:       "call-code",
					ResultOrdinal:     0,
					CellID:            "cell-1",
					WorkspaceGenID:    g1,
					WorkspaceManifest: "[workspace] val:number=42",
					Status:            "completed",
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

		gotGen, gotSnap, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || gotGen != g1 || string(gotSnap) != `{"val":42}` {
			t.Fatalf("LoadHead after DoorSynced commit = (%q, %q, %v), want (%q, val=42, nil)", gotGen, gotSnap, err, g1)
		}

		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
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
		foundCalls := found.CodeCalls.Slice()
		if len(foundCalls) != 1 || foundCalls[0].OuterCallID != "call-code" || foundCalls[0].ResultOrdinal != 0 || foundCalls[0].WorkspaceGenID != g1 {
			t.Fatalf("persisted CodeCalls = %+v, want outer_call_id=call-code ordinal=0 gen=%q", foundCalls, g1)
		}
		if found.SkillState == nil || len(found.SkillState.Obligations) != 1 {
			t.Fatalf("persisted SkillState = %+v, want 1 obligation preserved", found.SkillState)
		}

		meta := s.buildCompactionMeta()
		if meta.CodeWorkspaceGenID != g1 || meta.CodeWorkspaceManifest != "[workspace] val:number=42" {
			t.Fatalf("compaction meta = (%q, %q), want (%q, manifest)", meta.CodeWorkspaceGenID, meta.CodeWorkspaceManifest, g1)
		}
	})

	t.Run("absent DoorSynced failure does not promote head, clears staged head, and discards warm worker", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
		s := newSession(t, withConfig(SessionConfig{
			StateDir:       stateDir,
			ForceRealIO:    true,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		defer s.Close()

		// Warm a session worker that holds the unrecorded mutation in RAM.
		lease, err := pool.AcquireWithInit(context.Background(), s.id, nil)
		if err != nil {
			t.Fatalf("AcquireWithInit: %v", err)
		}
		lease.Release()

		g0, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"v":0}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g0: %v", err)
		}
		if err := s.codeMode.WorkspaceStore().PromoteHead(g0); err != nil {
			t.Fatalf("PromoteHead g0: %v", err)
		}

		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"v":1}`), nil)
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
				Status:         "completed",
			},
		}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-absent", Name: "run_code", Content: "ok"}}}

		if err := s.appendToolResults(context.Background(), calls, results, parts); err == nil {
			t.Fatal("appendToolResults succeeded on rolled-back DoorSynced failure, want error")
		}

		durGen, _, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || durGen != g0 {
			t.Fatalf("LoadHead after absent failure = (%q, %v), want %q", durGen, err, g0)
		}
		actGen, _, err := s.codeMode.WorkspaceStore().ActiveHead()
		if err != nil || actGen != g0 {
			t.Fatalf("ActiveHead after absent failure = (%q, %v), want %q (staged head cleared)", actGen, err, g0)
		}
		workers := getWorkers()
		if len(workers) != 1 || !workers[0].exited.Load() {
			t.Fatalf("warm session worker must be discarded on rolled-back round (workers=%d, exited=%v)", len(workers), len(workers) > 0 && workers[0].exited.Load())
		}
	})

	t.Run("retained-unsynced adopts turn without duplicating and defers head promotion", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
		s := newSession(t, withConfig(SessionConfig{
			StateDir:       stateDir,
			ForceRealIO:    true,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		defer s.Close()

		lease, err := pool.AcquireWithInit(context.Background(), s.id, nil)
		if err != nil {
			t.Fatalf("AcquireWithInit: %v", err)
		}
		lease.Release()

		g0, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"v":0}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g0: %v", err)
		}
		if err := s.codeMode.WorkspaceStore().PromoteHead(g0); err != nil {
			t.Fatalf("PromoteHead g0: %v", err)
		}

		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"v":1}`), nil)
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
				Status:         "completed",
			},
		}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-retained", Name: "run_code", Content: "ok"}}}

		if err := s.appendToolResults(context.Background(), calls, results, parts); err != nil {
			t.Fatalf("appendToolResults on retained-unsynced err = %v, want nil (adopted)", err)
		}

		durGen, _, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || durGen != g0 {
			t.Fatalf("LoadHead on retained-unsynced = (%q, %v), want %q (not promoted yet)", durGen, err, g0)
		}
		actGen, _, err := s.codeMode.WorkspaceStore().ActiveHead()
		if err != nil || actGen != g1 {
			t.Fatalf("ActiveHead on retained-unsynced = (%q, %v), want %q", actGen, err, g1)
		}
		if workers := getWorkers(); len(workers) != 1 || workers[0].exited.Load() {
			t.Fatalf("warm worker should remain alive when transcript entry was retained-unsynced")
		}

		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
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

		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"committed":true}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}

		s.queueDelegateDeliveryCommit("call-with-delivery", resolution.commit)
		if err := s.delegateController.store.Close(); err != nil {
			t.Fatalf("close delegate store to trigger post-commit error: %v", err)
		}

		calls := []llm.ToolCallData{{ID: "call-with-delivery", Name: "run_code", Type: "function"}}
		results := []tool.ExecResult{{
			ToolName: "run_code",
			CallID:   "call-with-delivery",
			Output:   "ok",
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:    "call-with-delivery",
				WorkspaceGenID: g1,
				Status:         "completed",
			},
		}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-with-delivery", Name: "run_code", Content: "ok"}}}

		err = s.appendToolResults(context.Background(), calls, results, parts)
		if err == nil {
			t.Fatal("appendToolResults succeeded after delegate store close, want post-commit delivery error")
		}

		durGen, gotSnap, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || durGen != g1 || string(gotSnap) != `{"committed":true}` {
			t.Fatalf("LoadHead after post-commit delivery error = (%q, %q, %v), want (%q, committed, nil)", durGen, gotSnap, err, g1)
		}
	})

	t.Run("multi-cell batch recovery and appendCanceledToolResults adopts completed generations", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		b1, _, err := s.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader([]byte("from-cell-1")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream b1: %v", err)
		}
		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"cell1":"ok"}`), []string{b1})
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}

		rehydratedGen, rehydratedSnap, err := s.codeMode.WorkspaceStore().ActiveHead()
		if err != nil || rehydratedGen != g1 || string(rehydratedSnap) != `{"cell1":"ok"}` {
			t.Fatalf("cell 3 rehydration ActiveHead = (%q, %q, %v), want (%q, cell1 ok, nil)", rehydratedGen, rehydratedSnap, err, g1)
		}

		b3, _, err := s.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader([]byte("from-cell-3")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream b3: %v", err)
		}
		g3, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"cell1":"ok","cell3":"ok"}`), []string{b1, b3})
		if err != nil {
			t.Fatalf("StageGeneration g3: %v", err)
		}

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
					Status:         "completed",
				},
			},
			{
				ToolName: "run_code",
				CallID:   "cell-2",
				Output:   "worker killed",
				IsError:  true,
			},
			{
				ToolName: "run_code",
				CallID:   "cell-3",
				Output:   "cell3-out",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "cell-3",
					ResultOrdinal:  2,
					WorkspaceGenID: g3,
					Status:         "completed",
				},
			},
		}

		s.appendCanceledToolResults(calls, results, context.Canceled)

		durGen, gotSnap, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || durGen != g3 || string(gotSnap) != `{"cell1":"ok","cell3":"ok"}` {
			t.Fatalf("LoadHead after canceled round = (%q, %q, %v), want (%q, cell1+cell3, nil)", durGen, gotSnap, err, g3)
		}

		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
		}
		var found *schema.Turn
		for i := range data.Entries {
			if data.Entries[i].Turn.Kind == schema.TurnToolResults {
				found = &data.Entries[i].Turn
			}
		}
		if found == nil || len(found.CodeCalls.Slice()) != 2 || found.CodeCalls.Slice()[1].WorkspaceGenID != g3 {
			t.Fatalf("canceled round persisted CodeCalls = %+v, want 2 records ending at %q", found, g3)
		}
	})

	t.Run("live and persisted TurnToolResults share exact Timestamp for compaction tail matching", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		calls := []llm.ToolCallData{{ID: "call-ts-1", Name: "read_file", Type: "function"}}
		results := []tool.ExecResult{{ToolName: "read_file", CallID: "call-ts-1", Output: "ok"}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-ts-1", Name: "read_file", Content: "ok"}}}
		if err := s.appendToolResults(context.Background(), calls, results, parts); err != nil {
			t.Fatalf("appendToolResults: %v", err)
		}

		// Also exercise appendCanceledToolResults.
		cancelCalls := []llm.ToolCallData{{ID: "call-ts-2", Name: "read_file", Type: "function"}}
		s.appendCanceledToolResults(cancelCalls, nil, context.Canceled)

		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
		}
		var persistedTurns []schema.Turn
		for _, e := range data.Entries {
			if e.Turn.Kind == schema.TurnToolResults {
				persistedTurns = append(persistedTurns, e.Turn)
			}
		}
		s.mu.Lock()
		var liveTurns []schema.Turn
		for _, h := range s.history {
			if h.Kind == schema.TurnToolResults {
				liveTurns = append(liveTurns, h)
			}
		}
		s.mu.Unlock()
		if len(liveTurns) != 2 || len(persistedTurns) != 2 {
			t.Fatalf("tool result turn counts live=%d persisted=%d, want 2/2", len(liveTurns), len(persistedTurns))
		}
		for i := range liveTurns {
			if !liveTurns[i].Timestamp.Equal(persistedTurns[i].Timestamp) {
				t.Fatalf("turn %d live Timestamp (%v) != persisted Timestamp (%v)", i, liveTurns[i].Timestamp, persistedTurns[i].Timestamp)
			}
		}
	})
}
