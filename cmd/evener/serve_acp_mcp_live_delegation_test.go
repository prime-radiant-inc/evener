//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// writeLiveOpenCodeProvider points the fixture home's OpenCode at the included
// LunaRoute route. The key is written into the throwaway home and never logged.
func writeLiveOpenCodeProvider(t *testing.T, key string) {
	t.Helper()
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("create the fixture opencode config dir: %v", err)
	}
	providerConfig := `{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "lunaroute": {
      "npm": "@ai-sdk/openai-compatible",
      "options": { "baseURL": "https://gw.lunaroute.com/v1" },
      "models": { "deepseek-4.1-flash": { "name": "DeepSeek 4.1 Flash" } }
    }
  },
  "model": "lunaroute/deepseek-4.1-flash"
}`
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.json"), []byte(providerConfig), 0o600); err != nil {
		t.Fatalf("write the fixture opencode config: %v", err)
	}
	dataDir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "opencode")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create the fixture opencode data dir: %v", err)
	}
	auth, err := json.Marshal(map[string]any{
		"lunaroute": map[string]any{"type": "api", "key": key},
	})
	if err != nil {
		t.Fatalf("encode the fixture auth entry: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "auth.json"), auth, 0o600); err != nil {
		t.Fatalf("write the fixture auth entry: %v", err)
	}
}

// TestServeACPMCPLiveDelegatedTurn is the live delegated qualification: a real
// installed adapter runs a real model turn, delegates one child turn to the same
// installed adapter through the MCP tools, and reads the child's settled report.
// It is gated behind EVENER_LIVE_TESTS=1 and LUNAROUTE_API_KEY so no default run
// reaches a provider. Two inference turns are spent when it runs.
func TestServeACPMCPLiveDelegatedTurn(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 with LUNAROUTE_API_KEY to run the live delegated qualification")
	}
	key := os.Getenv("LUNAROUTE_API_KEY")
	if key == "" {
		t.Skip("LUNAROUTE_API_KEY is not set; the live qualification needs the included route")
	}
	command, err := exec.LookPath("opencode")
	if err != nil {
		t.Skipf("opencode is not installed on this host: %v", err)
	}

	f := newACPMCPFixture(t)
	// Nested live model turns (parent start -> child inference -> parent read ->
	// parent reply) routinely exceed testwait.Budget(t)'s 30s local budget under
	// remote provider latency, so give the live fixture its own 180s context.
	liveCtx, liveCancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer liveCancel()
	f.ctx = liveCtx
	f.writeHarnesses(fmt.Sprintf(`[[harness]]
id = "opencode"
command = %q
args = ["acp"]

[mcp.opencode]
tools = true
children = ["opencode"]
`, command))
	writeLiveOpenCodeProvider(t, key)

	client, entry, closeOwner := f.boot("--acp-harness", "opencode")
	defer closeOwner()

	prompt := "Use the evener delegate_start tool with harness \"opencode\", name \"live-child\", " +
		"brief \"reply with the single word pong\", and request_id \"live-delegation-1\". " +
		"Then call evener delegate_read with that run and wait_ms 5000 repeatedly until its outcome is not empty. " +
		"Once completed, reply with the child's report text."
	response, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "live-delegation-qualification",
		Input:              []appwire.InputItem{{Type: "text", Text: prompt}},
	})
	if err != nil {
		t.Fatalf("start the live delegating turn: %v", err)
	}

	var toolNames []string
	var lastReadErr error
	completed := false
	for liveCtx.Err() == nil {
		page, err := client.ThreadRead(liveCtx, appwire.ThreadReadParams{
			Ref:          entry.WorkspaceRef,
			IncludeTurns: true,
			ItemsView:    string(appwire.TurnItemsViewFull),
		})
		if err != nil {
			lastReadErr = err
		} else {
			lastReadErr = nil
			for _, turn := range page.Thread.Turns {
				if turn.ID != response.Turn.ID || turn.Status == "inProgress" {
					continue
				}
				toolNames = toolNames[:0]
				for _, item := range turn.Items {
					if item.ToolName != "" {
						toolNames = append(toolNames, item.ToolName)
					}
				}
				if turn.Status != "completed" {
					t.Fatalf("live delegating turn %s ended with status %q (tools: %q)", turn.ID, turn.Status, toolNames)
				}
				completed = true
				break
			}
		}
		if completed {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !completed {
		t.Fatalf("live delegating turn %s did not complete within 180s (last read err: %v)", response.Turn.ID, lastReadErr)
	}

	// The durable proof is the delegate journal: the parent's tool call
	// admitted a child and its run settled completed.
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	created := journalEventsOfKind(events, "", "delegate_created")
	if len(created) != 1 {
		t.Fatalf("the live turn journaled %d delegate creations, want exactly 1 (parent tools: %q)", len(created), toolNames)
	}
	childID := journalOptionalString(created[0], "delegate_id")
	finished := journalEventsOfKind(events, childID, "delegate_run_finished")
	if len(finished) != 1 {
		t.Fatalf("the live child %s has %d settlements, want exactly 1", childID, len(finished))
	}
	outcome := journalObject(t, journalObject(t, finished[0], "run_finished"), "outcome")
	if got := journalString(t, outcome, "status"); got != "completed" {
		t.Fatalf("live child %s outcome = %q, want completed", childID, got)
	}
	t.Logf("live delegated qualification: parent turn %s settled child %s with tools %q", response.Turn.ID, childID, toolNames)
}
