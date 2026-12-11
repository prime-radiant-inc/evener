//go:build unix

package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// TestServeACPMCPLiveHarnessToolCall is the live real-harness qualification
// of the MCP tool surface: a real OpenCode session on a real model turn that
// discovers the session-supplied Evener MCP server, calls task_list, and
// lands the mutation in the durable task store. It is the only test in the
// package that spends inference: it is gated behind EVENER_LIVE_TESTS=1 and
// LUNAROUTE_API_KEY, so no default run ever reaches a provider.
//
// The LunaRoute key is written into the fixture home's OpenCode auth file and
// never logged. The provider route is the flat-rate included inference
// (deepseek-4.1-flash), so the turn carries no metered spend.
func TestServeACPMCPLiveHarnessToolCall(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 with LUNAROUTE_API_KEY to run the live harness qualification")
	}
	key := os.Getenv("LUNAROUTE_API_KEY")
	if key == "" {
		t.Skip("LUNAROUTE_API_KEY is not set; the live qualification needs the included route")
	}

	f := newACPMCPFixture(t)
	f.writeHarnesses(fmt.Sprintf(`[[harness]]
id = "opencode"
command = %q
args = ["acp"]

[mcp.opencode]
tools = true
`, "/home/jesse/.local/bin/opencode"))

	// OpenCode reads its config from the fixture's redirected XDG dirs, so
	// the provider and its credential live only in the throwaway home.
	writeLiveOpenCodeProvider(t, key)

	client, entry, closeOwner := f.boot("--acp-harness", "opencode")
	defer closeOwner()

	marker := "live-qualification-" + time.Now().UTC().Format("20060102T150405Z")
	prompt := "Use the evener task_list tool to add exactly one task whose description is exactly: " + marker +
		". Once the tool call has answered, reply with just the word: done."
	response, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "live-tool-qualification",
		Input:              []appwire.InputItem{{Type: "text", Text: prompt}},
	})
	if err != nil {
		t.Fatalf("start the live model turn: %v", err)
	}

	var toolNames []string
	var completed bool
	testwait.Until(f.t, "the live harness turn to complete", func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref:          entry.WorkspaceRef,
			IncludeTurns: true,
			ItemsView:    string(appwire.TurnItemsViewFull),
		})
		if err != nil {
			return false
		}
		for _, turn := range page.Thread.Turns {
			if turn.ID != response.Turn.ID || turn.Status != "completed" {
				continue
			}
			completed = true
			for _, item := range turn.Items {
				// A tool call is the only item that carries a tool name.
				if item.ToolName != "" {
					toolNames = append(toolNames, item.ToolName)
				}
			}
		}
		return completed
	})
	if !completed {
		t.Fatal("the live harness turn never completed")
	}
	t.Logf("live qualification: session %s turn %s completed with tool items %q", entry.SessionID, response.Turn.ID, toolNames)

	// The end-to-end proof is the durable store: the model's call reached the
	// surface, the surface answered, and a fresh store load sees the task.
	store := task.NewTaskStore(f.state, entry.SessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load the durable task store: %v", err)
	}
	var found bool
	for _, stored := range store.View() {
		if strings.Contains(stored.Description, marker) {
			found = true
			t.Logf("live qualification: durable task %d holds the marker", stored.ID)
		}
	}
	if !found {
		t.Fatalf("the live turn completed but the durable task store holds no task with marker %q; tools called: %q", marker, toolNames)
	}
}
