package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestForkRetryWorkspace(t *testing.T) {
	// Recovery yields to any concurrent writer on the same metadata stripe.
	for _, cut := range []string{"copied", "pruned", "before blob", "before manifest", "before promotion", "other head", "other head without body", "missing blob", "wrong blob", "wrong body", "wrong manifest"} {
		t.Run(cut, func(t *testing.T) {
			state := t.TempDir()
			parent := newSession(t, withConfig(SessionConfig{StateDir: state, CodeMode: true, ToolMode: ToolModeCodeModeOnly, ForceRealIO: true}))
			payload := []byte("blob-g1-content")
			gen, hash := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, payload)
			if err := parent.saveMeta(); err != nil {
				t.Fatal(err)
			}
			id := parent.ID()
			parent.Close()
			generation := filepath.Join(schema.SessionWorkDir(state, id), codemode.WorkspaceDirName, "generations", gen+".json")
			if cut == "pruned" {
				if err := os.Remove(generation); err != nil {
					t.Fatal(err)
				}
			}
			child, err := AsideSession(state, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(schema.SessionMetaPath(state, child)); err != nil {
				t.Fatal(err)
			}
			path := schema.SessionTranscriptPath(state, child)
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			dst := schema.SessionWorkDir(state, child)
			if cut == "other head" || cut == "other head without body" {
				store := codemode.NewWorkspaceStore(dst)
				other, err := store.StageGeneration([]byte(`{"other":1}`), nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.PromoteHead(other); err != nil {
					t.Fatal(err)
				}
				if cut == "other head without body" {
					err = os.Remove(path)
				} else {
					err = os.Truncate(path, int64(bytes.IndexByte(body, '\n')+1))
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := AsideSession(state, id, WithForkChildID(child)); err == nil {
					t.Error("claimed a workspace with another head")
				}
				if _, err := os.Lstat(schema.SessionMetaPath(state, child)); !os.IsNotExist(err) {
					t.Errorf("published metadata despite conflicting workspace: %v", err)
				}
				if got, _, err := store.LoadHead(); err != nil || got != other {
					t.Fatalf("workspace = %s, %v; want retained %s", got, err, other)
				}
				return
			}
			workspace := filepath.Join(dst, codemode.WorkspaceDirName)
			head := filepath.Join(workspace, "head.json")
			blob := filepath.Join(workspace, "blobs", hash)
			manifest := filepath.Join(workspace, "generations", gen+".json")
			partial := cut == "before blob" || cut == "before manifest" || cut == "wrong blob"
			if partial || cut == "before promotion" || cut == "wrong body" || cut == "wrong manifest" {
				if err := os.Remove(head); err != nil {
					t.Fatal(err)
				}
			}
			if partial {
				if err := os.Remove(manifest); err != nil {
					t.Fatal(err)
				}
			}
			var existing os.FileInfo
			var changed []byte
			switch cut {
			case "before manifest":
				existing, err = os.Stat(blob)
			case "before blob", "missing blob":
				err = os.Remove(blob)
			case "wrong blob":
				err = os.WriteFile(blob, []byte("unrelated"), 0o600)
			case "wrong body":
				err = os.WriteFile(path, append(body, 'x'), 0o600)
			case "wrong manifest":
				raw, readErr := os.ReadFile(manifest)
				if readErr != nil || !bytes.Contains(raw, []byte(`{"turn":1}`)) {
					t.Fatalf("original manifest: %s, %v", raw, readErr)
				}
				changed = bytes.Replace(raw, []byte(`{"turn":1}`), []byte(`{"turn":2}`), 1)
				err = os.WriteFile(manifest, changed, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if cut == "missing blob" || cut == "wrong blob" || cut == "wrong body" || cut == "wrong manifest" {
				if _, err := AsideSession(state, id, WithForkChildID(child)); err == nil {
					t.Error("accepted inconsistent child")
				}
				if _, err := os.Lstat(schema.SessionMetaPath(state, child)); !os.IsNotExist(err) {
					t.Errorf("published inconsistent child: %v", err)
				}
				if cut == "wrong blob" {
					if got, err := os.ReadFile(blob); err != nil || string(got) != "unrelated" {
						t.Fatalf("overwrote conflicting blob: %q, %v", got, err)
					}
				}
				if cut == "wrong manifest" {
					if got, err := os.ReadFile(manifest); err != nil || !bytes.Equal(got, changed) {
						t.Fatalf("overwrote conflicting generation: %v", err)
					}
				}
				if _, err := os.Lstat(head); cut != "missing blob" && !os.IsNotExist(err) {
					t.Fatalf("published head despite mismatched child: %v", err)
				}
				return
			}
			if cut == "copied" || cut == "before promotion" {
				// A copied workspace may be the last copy by the time the hub retries.
				if err := os.Remove(generation); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := AsideSession(state, id, WithForkChildID(child)); err != nil || got != child {
				t.Fatalf("retry = %s, %v; want %s", got, err, child)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
				t.Fatalf("transcript changed: %v", err)
			}
			if existing != nil {
				if got, err := os.Stat(blob); err != nil || !os.SameFile(existing, got) {
					t.Fatalf("replaced the copied blob: %v", err)
				}
			}
			if cut != "pruned" {
				assertWorkspaceGen(t, state, child, gen, `{"turn":1}`, hash, payload)
			} else if got := steeringTurnCount(t, state, child); got != 1 {
				t.Fatalf("got %d workspace notices", got)
			}
		})
	}
}

func TestWorkspacePrefixCopy(t *testing.T) {
	t.Parallel()

	// A real two-cell session: promoting the second cell's generation reclaims
	// the first cell's generation and blobs, so only the surviving generation
	// can travel into an aside or a tip fork.
	t.Run("asides and tip forks copy the surviving generation after pruning", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:    stateDir,
			CodeMode:    true,
			ToolMode:    ToolModeCodeModeOnly,
			ForceRealIO: true,
		}))

		b1Payload := []byte("blob-g1-content")
		g1, b1 := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, b1Payload)
		b2Payload := []byte("blob-g2-content")
		g2, b2 := appendCodeCell(t, parent, "c2", "turn-2", `{"turn":2}`, b2Payload)
		assertGenerationFileAbsent(t, stateDir, parent.ID(), g1)
		assertBlobFileAbsent(t, stateDir, parent.ID(), b1)

		// A third user turn gives the tip fork a boundary after both cells.
		parent.appendTurn(schema.TurnUserInput, llm.User("turn-3"))
		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()
		turn3Pos := userTurnPosition(t, stateDir, parentID, "turn-3")

		asideID, err := AsideSession(stateDir, parentID)
		if err != nil {
			t.Fatalf("AsideSession: %v", err)
		}
		tipForkID, _, err := ForkSessionAtUserTurn(stateDir, parentID, turn3Pos, "tip-fork")
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn at tip: %v", err)
		}

		for _, suffix := range schema.SessionArtifactSuffixes {
			if err := os.Remove(filepath.Join(schema.SessionsDir(stateDir), parentID+suffix)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		if err := os.RemoveAll(schema.SessionWorkDir(stateDir, parentID)); err != nil {
			t.Fatal(err)
		}

		for _, childID := range []string{asideID, tipForkID} {
			assertWorkspaceGen(t, stateDir, childID, g2, `{"turn":2}`, b2, b2Payload)
			assertGenerationFileAbsent(t, stateDir, childID, g1)
			assertBlobFileAbsent(t, stateDir, childID, b1)
		}

		// A fork of the aside copies the same surviving generation without the
		// original parent present.
		grandchildID, _, err := ForkSessionAtUserTurn(stateDir, asideID, turn3Pos, "grandchild")
		if err != nil {
			t.Fatalf("fork-of-fork ForkSessionAtUserTurn: %v", err)
		}
		assertWorkspaceGen(t, stateDir, grandchildID, g2, `{"turn":2}`, b2, b2Payload)
		assertGenerationFileAbsent(t, stateDir, grandchildID, g1)
		assertBlobFileAbsent(t, stateDir, grandchildID, b1)
	})

	// A historical fork whose prefix generation was already reclaimed still
	// succeeds: the child starts with an empty workspace and carries a steering
	// boundary notice instead of inheriting unresolved variables.
	t.Run("historical fork past a pruned prefix generation records a steering boundary", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:    stateDir,
			CodeMode:    true,
			ToolMode:    ToolModeCodeModeOnly,
			ForceRealIO: true,
		}))

		g1, _ := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, []byte("blob-g1-content"))
		g2, b2 := appendCodeCell(t, parent, "c2", "turn-2", `{"turn":2}`, []byte("blob-g2-content"))
		assertGenerationFileAbsent(t, stateDir, parent.ID(), g1)

		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()
		turn2Pos := userTurnPosition(t, stateDir, parentID, "turn-2")

		childID, originalInput, err := ForkSessionAtUserTurn(stateDir, parentID, turn2Pos, "historical")
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn past pruned generation: %v", err)
		}
		if originalInput != "turn-2" {
			t.Fatalf("originalInput = %q, want turn-2", originalInput)
		}
		if _, err := schema.LoadSessionMetaWithFS(afero.NewOsFs(), stateDir, childID); err != nil {
			t.Fatalf("forked session meta: %v", err)
		}
		assertNoCodeWorkspaceDir(t, stateDir, childID)
		assertGenerationFileAbsent(t, stateDir, childID, g2)
		assertBlobFileAbsent(t, stateDir, childID, b2)
		if got := steeringTurnCount(t, stateDir, childID); got == 0 {
			t.Fatal("forked session has no steering boundary notice for the pruned prefix workspace")
		}
	})

	// When the prefix generation still exists, the fork carries exactly that
	// generation and leaves a later staged generation behind.
	t.Run("fork at a retained prefix generation excludes a later staged generation", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:    stateDir,
			CodeMode:    true,
			ToolMode:    ToolModeCodeModeOnly,
			ForceRealIO: true,
		}))

		b1Payload := []byte("blob-g1-content")
		g1, b1 := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, b1Payload)
		b2Payload := []byte("blob-g2-content")
		b2, _, err := parent.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader(b2Payload), codemode.MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream b2: %v", err)
		}
		g2, err := parent.codeMode.WorkspaceStore().StageGeneration([]byte(`{"turn":2}`), []string{b2})
		if err != nil {
			t.Fatalf("StageGeneration g2: %v", err)
		}
		parent.appendTurn(schema.TurnUserInput, llm.User("turn-2"))

		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()
		turn2Pos := userTurnPosition(t, stateDir, parentID, "turn-2")

		childID, _, err := ForkSessionAtUserTurn(stateDir, parentID, turn2Pos, "retained-prefix")
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn: %v", err)
		}
		assertWorkspaceGen(t, stateDir, childID, g1, `{"turn":1}`, b1, b1Payload)
		assertGenerationFileAbsent(t, stateDir, childID, g2)
		assertBlobFileAbsent(t, stateDir, childID, b2)

		// The post-fork generation remains staged on the parent.
		parentGenPath := filepath.Join(schema.SessionWorkDir(stateDir, parentID), codemode.WorkspaceDirName, "generations", g2+".json")
		if _, err := os.Stat(parentGenPath); err != nil {
			t.Fatalf("parent staged generation missing: %v", err)
		}
	})

	t.Run("delegate fork_context copies the completed generation when child has code workspace access", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		enableRunCodeOnRoot(t, root)
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		b1Payload := []byte("delegate-inherited-blob")
		g1, b1 := appendCodeCell(t, root, "c1", "seed-code-workspace", `{"shared":"yes"}`, b1Payload)
		// Unfinished spawn tool round in progress.
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		// A later generation staged in the in-flight round must never leak.
		g2, err := root.codeMode.WorkspaceStore().StageGeneration([]byte(`{"inflight":true}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration inflight: %v", err)
		}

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
		awaitChildRequest(t, adapter)

		// Delete parent's code_workspace/ to prove child owns an independent copy.
		if err := os.RemoveAll(filepath.Join(schema.SessionWorkDir(root.stateDir, root.id), codemode.WorkspaceDirName)); err != nil {
			t.Fatalf("remove parent code_workspace: %v", err)
		}

		assertWorkspaceGen(t, root.stateDir, result.ChildSessionID, g1, `{"shared":"yes"}`, b1, b1Payload)
		assertGenerationFileAbsent(t, root.stateDir, result.ChildSessionID, g2)
	})

	// An in-flight round can promote a newer generation and reclaim the one the
	// completed transcript still names. The delegate must still be created, with
	// an empty workspace and a boundary notice, and the in-flight generation must
	// never leak.
	t.Run("delegate fork_context degrades when the completed generation was reclaimed", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		enableRunCodeOnRoot(t, root)
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		g1, _ := appendCodeCell(t, root, "c1", "seed-before-inflight", `{"turn":1}`, []byte("blob-pruned"))
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		// The in-flight round promotes its generation on disk without recording
		// it in the transcript, reclaiming the completed round's generation.
		g2, err := root.codeMode.WorkspaceStore().StageGeneration([]byte(`{"inflight":true}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration inflight: %v", err)
		}
		if err := root.codeMode.WorkspaceStore().PromoteHead(g2); err != nil {
			t.Fatalf("PromoteHead inflight: %v", err)
		}
		assertGenerationFileAbsent(t, root.stateDir, root.id, g1)

		args, err := decodeDelegateArgs(map[string]any{
			"prompt":               "child-after-inflight-prune",
			"fork_context":         true,
			"delegation_allowance": float64(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := root.createDelegate(context.Background(), args)
		if result.Err != nil {
			t.Fatalf("createDelegate after in-flight prune: %v", result.Err)
		}
		awaitChildRequest(t, adapter)

		assertNoCodeWorkspaceDir(t, root.stateDir, result.ChildSessionID)
		assertWorkspaceFileAbsent(t, root.stateDir, result.ChildSessionID, "generations", g2+".json")
		if got := steeringTurnCount(t, root.stateDir, result.ChildSessionID); got == 0 {
			t.Fatal("child has no steering boundary notice for the reclaimed workspace generation")
		}
	})

	t.Run("delegate fork_context without code workspace access skips copy and emits boundary notice", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		// CodeMode is false on root (and no run_code tool registered), so child has no code workspace access.
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		g1, _ := appendCodeCell(t, root, "c1", "seed-without-child-access", `{"private":1}`, []byte("blob-private"))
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
		awaitChildRequest(t, adapter)

		// Child must NOT have copied workspace generations.
		assertNoCodeWorkspaceDir(t, root.stateDir, result.ChildSessionID)
		assertGenerationFileAbsent(t, root.stateDir, result.ChildSessionID, g1)

		// Child transcript must carry an extra Steering boundary notice after the inherited context boundary.
		if got := steeringTurnCount(t, root.stateDir, result.ChildSessionID); got < 2 {
			t.Fatalf("child TurnSteering count = %d, want >= 2 (inherited context boundary + workspace-empty boundary notice)", got)
		}
	})

	// Production can request CodeMode with no worker spawn capability
	// configured. The child cannot run code then, so it must not inherit a
	// workspace it cannot use; it gets the boundary notice instead.
	t.Run("delegate fork_context with CodeMode but no worker spawn capability skips copy and emits boundary notice", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		// CodeMode alone does not make run_code usable: the bootstrap root's
		// pool has no spawn function, so neither parent nor child registers it.
		root.cfg.CodeMode = true
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		g1, _ := appendCodeCell(t, root, "c1", "seed-without-spawn-capability", `{"private":1}`, []byte("blob-unusable"))
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		args, err := decodeDelegateArgs(map[string]any{
			"prompt":               "child-without-spawn-capability",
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
		awaitChildRequest(t, adapter)

		// An unusable workspace must not be copied, and the boundary notice
		// must stand in for it.
		assertNoCodeWorkspaceDir(t, root.stateDir, result.ChildSessionID)
		assertGenerationFileAbsent(t, root.stateDir, result.ChildSessionID, g1)
		if got := steeringTurnCount(t, root.stateDir, result.ChildSessionID); got < 2 {
			t.Fatalf("child TurnSteering count = %d, want >= 2 (inherited context boundary + workspace-empty boundary notice)", got)
		}
	})

	// Blob corruption is not a pruning condition: it fails the fork closed and
	// leaves no child transcript or workspace behind.
	t.Run("corrupt parent blob fails the fork closed and cleans up the child", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:    stateDir,
			CodeMode:    true,
			ToolMode:    ToolModeCodeModeOnly,
			ForceRealIO: true,
		}))

		_, b1 := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, []byte("blob-that-will-be-corrupted"))
		parent.appendTurn(schema.TurnUserInput, llm.User("turn-2"))
		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()
		turn2Pos := userTurnPosition(t, stateDir, parentID, "turn-2")

		blobPath := filepath.Join(schema.SessionWorkDir(stateDir, parentID), codemode.WorkspaceDirName, "blobs", b1)
		corrupted, err := os.ReadFile(blobPath)
		if err != nil {
			t.Fatalf("read parent blob: %v", err)
		}
		corrupted[0] ^= 0xff
		if err := os.WriteFile(blobPath, corrupted, 0o600); err != nil {
			t.Fatalf("corrupt parent blob: %v", err)
		}

		childID, _ := transcripttest.NewIDWithForkLocks(t, stateDir)
		filesBefore := sessionFlatFiles(t, stateDir)
		workspacesBefore := codeWorkspaceDirs(t, stateDir)

		if _, _, err := ForkSessionAtUserTurn(stateDir, parentID, turn2Pos, "corrupt", WithForkChildID(childID)); !errors.Is(err, codemode.ErrBlobDigestMismatch) {
			t.Fatalf("fork with corrupt parent blob err = %v, want ErrBlobDigestMismatch", err)
		}

		if filesAfter := sessionFlatFiles(t, stateDir); !slices.Equal(filesAfter, filesBefore) {
			t.Fatalf("session files after failed fork = %v, want %v (no child transcript)", filesAfter, filesBefore)
		}
		if workspacesAfter := codeWorkspaceDirs(t, stateDir); !slices.Equal(workspacesAfter, workspacesBefore) {
			t.Fatalf("code workspace dirs after failed fork = %v, want %v (no child workspace)", workspacesAfter, workspacesBefore)
		}
	})

	t.Run("delegate fork_context snapshot does not fall back to an unrecorded durable head", func(t *testing.T) {
		t.Parallel()
		root, _, _ := newDelegateResourceBootstrapSession(t)

		// A durable head that no completed transcript round names must not be
		// treated as the delegate's inherited workspace: only completed rounds'
		// recorded generations are eligible.
		ws := root.codeMode.WorkspaceStore()
		g1, err := ws.StageGeneration([]byte(`{"bindings":{"dataset":"two-level-ok"}}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration: %v", err)
		}
		if err := ws.PromoteHead(g1); err != nil {
			t.Fatalf("PromoteHead: %v", err)
		}
		root.appendTurn(schema.TurnUserInput, llm.User("analyze dataset"))
		root.appendTurn(schema.TurnAssistant, llm.Assistant("ready to fork again"))

		snap, err := root.snapshotDelegateContextWithWorkspace()
		if err != nil {
			t.Fatalf("snapshotDelegateContextWithWorkspace: %v", err)
		}
		if snap.activeWorkspaceGen != "" {
			t.Fatalf("activeWorkspaceGen = %q, want empty (durable head must not leak)", snap.activeWorkspaceGen)
		}
	})
}

// appendCodeCell records one completed run_code round: a user turn, an
// assistant tool call, a staged and promoted generation holding payload, and
// the tool result that records the generation as the completed round's
// workspace evidence.
func appendCodeCell(t *testing.T, sess *Session, callID, userText, snapshot string, payload []byte) (genID, blobHash string) {
	t.Helper()
	sess.appendTurn(schema.TurnUserInput, llm.User(userText))
	sess.appendTurn(schema.TurnAssistant, forkContextToolCall(callID, "run_code"))
	blobHash, _, err := sess.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader(payload), codemode.MaxBlobBytes)
	if err != nil {
		t.Fatalf("PutBlobStream %s: %v", callID, err)
	}
	genID, err = sess.codeMode.WorkspaceStore().StageGeneration([]byte(snapshot), []string{blobHash})
	if err != nil {
		t.Fatalf("StageGeneration %s: %v", callID, err)
	}
	if err := sess.appendToolResults(
		context.Background(),
		[]llm.ToolCallData{{ID: callID, Name: "run_code", Type: "function"}},
		[]tool.ExecResult{{
			ToolName: "run_code",
			CallID:   callID,
			Output:   "done-" + callID,
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:    callID,
				ResultOrdinal:  0,
				WorkspaceGenID: genID,
				Status:         "ok",
			},
		}},
		[]llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "run_code", Content: "done-" + callID}}},
	); err != nil {
		t.Fatalf("appendToolResults %s: %v", callID, err)
	}
	return genID, blobHash
}

func assertWorkspaceGen(t *testing.T, stateDir, sessionID, wantGen, wantSnapshot, wantBlobHash string, wantBlob []byte) {
	t.Helper()
	ws := codemode.NewWorkspaceStore(schema.SessionWorkDir(stateDir, sessionID))
	gotGen, gotSnap, err := ws.LoadHead()
	if err != nil || gotGen != wantGen || string(gotSnap) != wantSnapshot {
		t.Fatalf("session %s LoadHead = (%q, %q, %v), want (%q, %q, nil)", sessionID, gotGen, gotSnap, err, wantGen, wantSnapshot)
	}
	gotBlob, err := ws.ReadBlob(wantBlobHash)
	if err != nil || !bytes.Equal(gotBlob, wantBlob) {
		t.Fatalf("session %s ReadBlob(%s) = (%q, %v), want %q", sessionID, wantBlobHash, gotBlob, err, wantBlob)
	}
}

func assertNoCodeWorkspaceDir(t *testing.T, stateDir, sessionID string) {
	t.Helper()
	dir := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), codemode.WorkspaceDirName)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("code workspace dir %s present (err=%v), want absent", dir, err)
	}
}

func userTurnPosition(t *testing.T, stateDir, sessionID, text string) int {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, sessionID), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull(%s): %v", sessionID, err)
	}
	for i, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnUserInput && entry.Turn.Message.Text() == text {
			return i + 1
		}
	}
	t.Fatalf("user turn %q not found in session %s", text, sessionID)
	return 0
}

func steeringTurnCount(t *testing.T, stateDir, sessionID string) int {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, sessionID), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull(%s): %v", sessionID, err)
	}
	count := 0
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnSteering {
			count++
		}
	}
	return count
}

func sessionFlatFiles(t *testing.T, stateDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(schema.SessionsDir(stateDir))
	if err != nil {
		t.Fatalf("ReadDir sessions: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	return names
}

func codeWorkspaceDirs(t *testing.T, stateDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(schema.SessionsDir(stateDir))
	if err != nil {
		t.Fatalf("ReadDir sessions: %v", err)
	}
	var found []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(schema.SessionsDir(stateDir), entry.Name(), codemode.WorkspaceDirName)
		if _, err := os.Stat(dir); err == nil {
			found = append(found, dir)
		}
	}
	return found
}

func awaitChildRequest(t *testing.T, adapter *task6FrozenDescriptorAdapter) {
	t.Helper()
	select {
	case <-adapter.entered:
	case <-tripwireCtx(t).Done():
		t.Fatal("child did not issue a request")
	}
}

// enableRunCodeOnRoot gives a bootstrap root a spawnable code worker pool and
// registers run_code the way NewSession does when CodeMode is configured, so a
// forked delegate inherits real run_code availability rather than a bare
// CodeMode flag.
func enableRunCodeOnRoot(t *testing.T, root *Session) {
	t.Helper()
	root.cfg.CodeMode = true
	root.codeMode.Pool().Close()
	root.codeMode = newCodeModeRuntime(root, newTestCodeWorkerPoolStub(t, nil), true)
	if err := root.codeMode.RegisterTools(root.reg, root.execRunCode); err != nil {
		t.Fatalf("register run_code on root: %v", err)
	}
}

func assertGenerationFileAbsent(t *testing.T, stateDir, sessionID, genID string) {
	t.Helper()
	if genID != "" {
		assertWorkspaceFileAbsent(t, stateDir, sessionID, "generations", genID+".json")
	}
}

func assertBlobFileAbsent(t *testing.T, stateDir, sessionID, hash string) {
	t.Helper()
	if hash != "" {
		assertWorkspaceFileAbsent(t, stateDir, sessionID, "blobs", hash)
	}
}

func assertWorkspaceFileAbsent(t *testing.T, stateDir, sessionID, subdir, name string) {
	t.Helper()
	if name == "" {
		return
	}
	path := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), codemode.WorkspaceDirName, subdir, name)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s file %s present (err=%v), want absent", subdir, path, err)
	}
}
