//go:build unix

package main

import (
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// rootObservedActivityToolCalls is one past the pending-call ceiling the root
// observer used to inherit from the delegated child bound.
const rootObservedActivityToolCalls = 130

// TestServeACPRootTurnSurvivesObservedActivityCap pins that the observed-activity
// ceiling belongs to delegated child runs alone: a root turn announcing more
// distinct tool calls than the child bound settles completed and leaves the root
// session usable for the next turn.
func TestServeACPRootTurnSurvivesObservedActivityCap(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer"))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	response, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "root-many-tool-calls",
		Input:              []appwire.InputItem{{Type: "text", Text: "many-tool-calls"}},
	})
	if err != nil {
		t.Fatalf("start the root turn: %v", err)
	}

	status := appwire.TurnStatusInProgress
	testwait.UntilSeen(t, "the root turn to settle", func() (bool, string) {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref:          entry.WorkspaceRef,
			IncludeTurns: true,
		})
		if err != nil {
			return false, err.Error()
		}
		for _, turn := range page.Thread.Turns {
			if turn.ID != response.Turn.ID {
				continue
			}
			status = turn.Status
			return status != appwire.TurnStatusInProgress, "status " + status
		}
		return false, "turn absent from the thread"
	})
	if status != appwire.TurnStatusCompleted {
		t.Fatalf("the root turn announcing %d distinct tool calls settled %q, want %q",
			rootObservedActivityToolCalls, status, appwire.TurnStatusCompleted)
	}

	// A bound that kills the vendor session also refuses the next prompt. An
	// ordinary follow-up turn proves the root session outlived the first one.
	f.completeTurn(client, entry, "after-many-tool-calls")
}
