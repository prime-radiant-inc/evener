package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestThreadClear_PreservesPredecessorWorkspaceAndCopiesCodeModeConfig(t *testing.T) {
	t.Parallel()

	deps, state, args := newClearServeDeps(t)

	origNewSession := deps.newSession
	var stateDir string
	const oldGenID = "gen_predecessor_clear_test"
	oldBlobPayload := []byte("predecessor-workspace-blob")
	oldBlobSum := sha256.Sum256(oldBlobPayload)
	oldBlobHash := hex.EncodeToString(oldBlobSum[:])

	deps.newSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		cfg.CodeMode = true
		cfg.ToolMode = "code_only"
		cfg.CodeLLMModel = "openai/gpt-mini"
		stateDir = cfg.StateDir
		sess, err := origNewSession(client, profile, env, cfg)
		if err != nil {
			return nil, err
		}

		// Populate the predecessor's code_workspace/ on disk.
		wsRoot := filepath.Join(schema.SessionWorkDir(stateDir, sess.ID()), "code_workspace")
		if err := os.MkdirAll(filepath.Join(wsRoot, "blobs"), 0o700); err != nil {
			t.Fatalf("mkdir blobs: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(wsRoot, "generations"), 0o700); err != nil {
			t.Fatalf("mkdir generations: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsRoot, "blobs", oldBlobHash), oldBlobPayload, 0o600); err != nil {
			t.Fatalf("write blob: %v", err)
		}
		genJSON, err := json.Marshal(map[string]any{
			"gen_id":      oldGenID,
			"blob_hashes": []string{oldBlobHash},
			"snapshot":    json.RawMessage(`{"predecessor":true}`),
		})
		if err != nil {
			t.Fatalf("marshal gen: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsRoot, "generations", oldGenID+".json"), genJSON, 0o600); err != nil {
			t.Fatalf("write gen: %v", err)
		}
		headJSON, err := json.Marshal(map[string]string{"gen_id": oldGenID})
		if err != nil {
			t.Fatalf("marshal head: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsRoot, "head.json"), headJSON, 0o600); err != nil {
			t.Fatalf("write head: %v", err)
		}
		return sess, nil
	}

	var newMeta schema.SessionMeta
	obs := runClearAttempt(t, deps, state, args, func(_ *clearObservation) {
		state.mu.Lock()
		newSess := state.sessions[len(state.sessions)-1]
		state.mu.Unlock()
		newMeta = newSess.Meta()
	})
	if obs.clearErr != nil {
		t.Fatalf("clear: %v", obs.clearErr)
	}
	if obs.oldSessionID == "" || obs.newSessionID == "" || obs.oldSessionID == obs.newSessionID {
		t.Fatalf("clear session IDs old=%q new=%q, want distinct non-empty IDs", obs.oldSessionID, obs.newSessionID)
	}

	// Replacement must inherit CodeMode, ToolMode, and CodeLLMModel from oldMeta.Config.
	if !newMeta.Config.CodeMode || newMeta.Config.ToolMode != "code_only" || newMeta.Config.CodeLLMModel != "openai/gpt-mini" {
		t.Fatalf("cleared session config = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (true, code_only, openai/gpt-mini)",
			newMeta.Config.CodeMode, newMeta.Config.ToolMode, newMeta.Config.CodeLLMModel)
	}

	// Replacement must start with an empty workspace (no head.json on disk).
	newHeadPath := filepath.Join(schema.SessionWorkDir(stateDir, obs.newSessionID), "code_workspace", "head.json")
	if _, err := os.Stat(newHeadPath); !os.IsNotExist(err) {
		t.Fatalf("cleared session unexpectedly has code_workspace/head.json (stat err=%v)", err)
	}

	// Predecessor's code_workspace/ must remain intact and reopenable on disk.
	oldWSRoot := filepath.Join(schema.SessionWorkDir(stateDir, obs.oldSessionID), "code_workspace")
	headBytes, err := os.ReadFile(filepath.Join(oldWSRoot, "head.json"))
	if err != nil {
		t.Fatalf("read predecessor head.json after clear: %v", err)
	}
	var head struct {
		GenID string `json:"gen_id"`
	}
	if err := json.Unmarshal(headBytes, &head); err != nil || head.GenID != oldGenID {
		t.Fatalf("predecessor head.json after clear = (%q, %v), want %q", head.GenID, err, oldGenID)
	}
	blobBytes, err := os.ReadFile(filepath.Join(oldWSRoot, "blobs", oldBlobHash))
	if err != nil || !bytes.Equal(blobBytes, oldBlobPayload) {
		t.Fatalf("predecessor blob after clear = (%q, %v), want %q", blobBytes, err, oldBlobPayload)
	}
	// Predecessor metadata must also remain reopenable with its code-mode config intact.
	oldMeta, err := schema.LoadSessionMeta(stateDir, obs.oldSessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(predecessor): %v", err)
	}
	if !oldMeta.Config.CodeMode || oldMeta.Config.ToolMode != "code_only" || oldMeta.Config.CodeLLMModel != "openai/gpt-mini" {
		t.Fatalf("predecessor persisted config altered: %+v", oldMeta.Config)
	}
}
