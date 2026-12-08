package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestPrefixCopy_ForkAsideAndDelegateForkContext(t *testing.T) {
	t.Parallel()

	t.Run("ForkSessionAtUserTurn, fork-of-fork at G1, and AsideSession survive parent deletion", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:     stateDir,
			CodeMode:     true,
			ToolMode:     "code_only",
			CodeLLMModel: "openai/gpt-mini",
			ForceRealIO:  true,
		}))

		// Turn 1: user input + assistant + code cell staging/promoting G1 with blob B1.
		parent.appendTurn(schema.TurnUserInput, llm.User("turn-1"))
		parent.appendTurn(schema.TurnAssistant, forkContextToolCall("c1", "run_code"))
		b1Payload := []byte("blob-g1-content")
		b1, _, err := parent.codeWorkspaceStore().PutBlobStream(bytes.NewReader(b1Payload), codemode.MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream b1: %v", err)
		}
		g1, err := parent.codeWorkspaceStore().StageGeneration([]byte(`{"turn":1}`), []string{b1})
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}
		if err := parent.appendToolResults(
			context.Background(),
			[]llm.ToolCallData{{ID: "c1", Name: "run_code", Type: "function"}},
			[]tool.ExecResult{{
				ToolName: "run_code",
				CallID:   "c1",
				Output:   "done-1",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "c1",
					ResultOrdinal:  0,
					WorkspaceGenID: g1,
					Status:         "ok",
				},
			}},
			[]llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "run_code", Content: "done-1"}}},
		); err != nil {
			t.Fatalf("appendToolResults turn 1: %v", err)
		}

		// Turn 2: user input + assistant + code cell staging/promoting G2 with blob B2.
		parent.appendTurn(schema.TurnUserInput, llm.User("turn-2"))
		parent.appendTurn(schema.TurnAssistant, forkContextToolCall("c2", "run_code"))
		b2Payload := []byte("blob-g2-content")
		b2, _, err := parent.codeWorkspaceStore().PutBlobStream(bytes.NewReader(b2Payload), codemode.MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream b2: %v", err)
		}
		g2, err := parent.codeWorkspaceStore().StageGeneration([]byte(`{"turn":2}`), []string{b2})
		if err != nil {
			t.Fatalf("StageGeneration g2: %v", err)
		}
		if err := parent.appendToolResults(
			context.Background(),
			[]llm.ToolCallData{{ID: "c2", Name: "run_code", Type: "function"}},
			[]tool.ExecResult{{
				ToolName: "run_code",
				CallID:   "c2",
				Output:   "done-2",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "c2",
					ResultOrdinal:  0,
					WorkspaceGenID: g2,
					Status:         "ok",
				},
			}},
			[]llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c2", Name: "run_code", Content: "done-2"}}},
		); err != nil {
			t.Fatalf("appendToolResults turn 2: %v", err)
		}
		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()

		// Locate the 1-based entry index of "turn-2" in parent's transcript.
		parentData, err := readTranscriptFull(context.Background(), transcriptPath(stateDir, parentID), "")
		if err != nil {
			t.Fatalf("readTranscriptFull(parent): %v", err)
		}
		turn2Pos := 0
		for i, entry := range parentData.Entries {
			if entry.Turn.Kind == schema.TurnUserInput && entry.Turn.Message.Text() == "turn-2" {
				turn2Pos = i + 1
				break
			}
		}
		if turn2Pos == 0 {
			t.Fatal("could not locate turn-2 USER_INPUT entry in parent transcript")
		}

		// 1a. ForkSession at turn-2 -> prefix has G1 only (not G2), appends edited USER_INPUT.
		forkChildID, err := ForkSession(stateDir, parentID, turn2Pos, "turn-2-edited", "branch-1")
		if err != nil {
			t.Fatalf("ForkSession: %v", err)
		}

		// 1b. ForkSessionAtUserTurn at turn-2 -> prefix has G1 only (not G2).
		forkAtChildID, origInput, err := ForkSessionAtUserTurn(stateDir, parentID, turn2Pos, "branch-at")
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn: %v", err)
		}
		if origInput != "turn-2" {
			t.Fatalf("ForkSessionAtUserTurn originalInput = %q, want turn-2", origInput)
		}

		// 2. AsideSession -> full tip has both G1 and G2, head at G2.
		asideID, err := AsideSession(stateDir, parentID)
		if err != nil {
			t.Fatalf("AsideSession: %v", err)
		}

		// Delete the parent session completely from disk!
		if err := RemoveSessionArtifacts(stateDir, parentID); err != nil {
			t.Fatalf("RemoveSessionArtifacts(parent): %v", err)
		}

		// Verify both ForkSession and ForkSessionAtUserTurn children have G1 + B1 (and NOT G2).
		for _, childID := range []string{forkChildID, forkAtChildID} {
			forkWS := codemode.NewWorkspaceStore(schema.SessionWorkDir(stateDir, childID))
			gotGen, gotSnap, err := forkWS.LoadHead()
			if err != nil || gotGen != g1 || string(gotSnap) != `{"turn":1}` {
				t.Fatalf("fork child %s LoadHead = (%q, %q, %v), want (%q, turn 1, nil)", childID, gotGen, gotSnap, err, g1)
			}
			gotB1, err := forkWS.ReadBlob(b1)
			if err != nil || !bytes.Equal(gotB1, b1Payload) {
				t.Fatalf("fork child %s ReadBlob(b1) = (%q, %v), want %q", childID, gotB1, err, b1Payload)
			}
			if _, err := forkWS.LoadGeneration(g2); !errors.Is(err, codemode.ErrGenerationNotFound) {
				t.Fatalf("fork child %s LoadGeneration(g2) err = %v, want ErrGenerationNotFound", childID, err)
			}
		}

		// Verify fork-of-fork at G1 works AFTER parent deletion!
		grandchildID, _, err := ForkSessionAtUserTurn(stateDir, forkChildID, turn2Pos, "turn-2-grandchild")
		if err != nil {
			t.Fatalf("fork-of-fork ForkSessionAtUserTurn: %v", err)
		}
		grandWS := codemode.NewWorkspaceStore(schema.SessionWorkDir(stateDir, grandchildID))
		gotGen, gotSnap, err := grandWS.LoadHead()
		if err != nil || gotGen != g1 || string(gotSnap) != `{"turn":1}` {
			t.Fatalf("grandchild LoadHead = (%q, %q, %v), want (%q, turn 1, nil)", gotGen, gotSnap, err, g1)
		}
		gotB1, err := grandWS.ReadBlob(b1)
		if err != nil || !bytes.Equal(gotB1, b1Payload) {
			t.Fatalf("grandchild ReadBlob(b1) = (%q, %v), want %q", gotB1, err, b1Payload)
		}

		// Verify aside has G1, G2, B1, B2 with head at G2 after parent deletion!
		asideWS := codemode.NewWorkspaceStore(schema.SessionWorkDir(stateDir, asideID))
		gotGen, gotSnap, err = asideWS.LoadHead()
		if err != nil || gotGen != g2 || string(gotSnap) != `{"turn":2}` {
			t.Fatalf("aside LoadHead = (%q, %q, %v), want (%q, turn 2, nil)", gotGen, gotSnap, err, g2)
		}
		if gotB1, err := asideWS.ReadBlob(b1); err != nil || !bytes.Equal(gotB1, b1Payload) {
			t.Fatalf("aside ReadBlob(b1) = (%q, %v), want %q", gotB1, err, b1Payload)
		}
		if gotB2, err := asideWS.ReadBlob(b2); err != nil || !bytes.Equal(gotB2, b2Payload) {
			t.Fatalf("aside ReadBlob(b2) = (%q, %v), want %q", gotB2, err, b2Payload)
		}

		// Verify pruning G1 from aside causes ForkSession to return typed ErrPrunedGeneration.
		if err := os.Remove(schema.SessionWorkDir(stateDir, asideID) + "/" + codemode.WorkspaceDirName + "/generations/" + g1 + ".json"); err != nil {
			t.Fatalf("prune g1 from aside: %v", err)
		}
		if _, _, err := ForkSessionAtUserTurn(stateDir, asideID, turn2Pos, "after-prune"); !errors.Is(err, codemode.ErrPrunedGeneration) {
			t.Fatalf("ForkSessionAtUserTurn after pruning G1 err = %v, want ErrPrunedGeneration", err)
		}
	})

	t.Run("delegate fork_context copies active generation when child has code workspace access", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		root.cfg.CodeMode = true
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		// Record completed code cell G1 with blob B1.
		root.appendTurn(schema.TurnUserInput, llm.User("seed-code-workspace"))
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("c1", "run_code"))
		b1Payload := []byte("delegate-inherited-blob")
		b1, _, err := root.codeWorkspaceStore().PutBlobStream(bytes.NewReader(b1Payload), codemode.MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream: %v", err)
		}
		g1, err := root.codeWorkspaceStore().StageGeneration([]byte(`{"shared":"yes"}`), []string{b1})
		if err != nil {
			t.Fatalf("StageGeneration: %v", err)
		}
		if err := root.appendToolResults(
			context.Background(),
			[]llm.ToolCallData{{ID: "c1", Name: "run_code", Type: "function"}},
			[]tool.ExecResult{{
				ToolName: "run_code",
				CallID:   "c1",
				Output:   "ok",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "c1",
					WorkspaceGenID: g1,
					Status:         "ok",
				},
			}},
			[]llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "run_code", Content: "ok"}}},
		); err != nil {
			t.Fatalf("appendToolResults: %v", err)
		}
		// Unfinished spawn tool round in progress.
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		args, err := decodeDelegateArgs(map[string]any{
			"prompt":               "child-with-workspace",
			"fork_context":         true,
			"delegation_allowance": float64(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := root.createDelegate(context.Background(), args)
		if result.Err != nil {
			t.Fatalf("createDelegate: %v", result.Err)
		}
		select {
		case <-adapter.entered:
		// TRIPWIRE: scripted in-process child enters adapter immediately; 10s only fires on a hang.
		case <-time.After(10 * time.Second):
			t.Fatal("child did not issue a request")
		}

		// Delete parent's code_workspace/ to prove child owns an independent copy.
		if err := os.RemoveAll(schema.SessionWorkDir(root.stateDir, root.id) + "/" + codemode.WorkspaceDirName); err != nil {
			t.Fatalf("remove parent code_workspace: %v", err)
		}

		childWS := codemode.NewWorkspaceStore(schema.SessionWorkDir(root.stateDir, result.ChildSessionID))
		gotGen, gotSnap, err := childWS.LoadHead()
		if err != nil || gotGen != g1 || string(gotSnap) != `{"shared":"yes"}` {
			t.Fatalf("forked delegate LoadHead = (%q, %q, %v), want (%q, shared=yes, nil)", gotGen, gotSnap, err, g1)
		}
		gotB1, err := childWS.ReadBlob(b1)
		if err != nil || !bytes.Equal(gotB1, b1Payload) {
			t.Fatalf("forked delegate ReadBlob = (%q, %v), want %q", gotB1, err, b1Payload)
		}
	})

	t.Run("delegate fork_context without code workspace access skips copy and emits boundary notice", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		// CodeMode is false on root (and no run_code tool registered), so child has no code workspace access.
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		root.appendTurn(schema.TurnUserInput, llm.User("seed-without-child-access"))
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("c1", "run_code"))
		g1, err := root.codeWorkspaceStore().StageGeneration([]byte(`{"private":1}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration: %v", err)
		}
		if err := root.appendToolResults(
			context.Background(),
			[]llm.ToolCallData{{ID: "c1", Name: "run_code", Type: "function"}},
			[]tool.ExecResult{{
				ToolName: "run_code",
				CallID:   "c1",
				Output:   "ok",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "c1",
					WorkspaceGenID: g1,
					Status:         "ok",
				},
			}},
			[]llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "run_code", Content: "ok"}}},
		); err != nil {
			t.Fatalf("appendToolResults: %v", err)
		}
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		args, err := decodeDelegateArgs(map[string]any{
			"prompt":               "child-no-workspace",
			"fork_context":         true,
			"delegation_allowance": float64(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := root.createDelegate(context.Background(), args)
		if result.Err != nil {
			t.Fatalf("createDelegate: %v", result.Err)
		}
		select {
		case <-adapter.entered:
		// TRIPWIRE: scripted in-process child enters adapter immediately; 10s only fires on a hang.
		case <-time.After(10 * time.Second):
			t.Fatal("child did not issue a request")
		}

		// Child must NOT have copied workspace generations.
		childWS := codemode.NewWorkspaceStore(schema.SessionWorkDir(root.stateDir, result.ChildSessionID))
		gotGen, gotSnap, err := childWS.LoadHead()
		if err != nil || gotGen != "" || gotSnap != nil {
			t.Fatalf("child without code access LoadHead = (%q, %q, %v), want empty", gotGen, gotSnap, err)
		}

		// Child transcript must carry an extra Steering boundary notice after the inherited context boundary.
		data, err := readTranscriptFull(context.Background(), transcriptPath(root.stateDir, result.ChildSessionID), "")
		if err != nil {
			t.Fatalf("readTranscriptFull(child): %v", err)
		}
		steeringCount := 0
		for _, entry := range data.Entries {
			if entry.Turn.Kind == schema.TurnSteering {
				steeringCount++
			}
		}
		if steeringCount < 2 {
			t.Fatalf("child TurnSteering count = %d, want >= 2 (inherited context boundary + workspace-empty boundary notice)", steeringCount)
		}
	})
}
