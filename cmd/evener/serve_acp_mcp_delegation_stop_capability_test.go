//go:build unix

package main

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// rootStopSubagentCapability reads the root's advertised subagent-stop bit
// through the wire thread read, the same projection the hub and the web read.
func rootStopSubagentCapability(t *testing.T, client *appwire.Client, ref string) bool {
	t.Helper()
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read of %q: %v", ref, err)
	}
	return read.Thread.Evener.Capabilities.StopSubagent
}

// TestServeACPDelegationStopCapabilityTracksAController pins that the subagent
// stop is advertised exactly when a delegate controller is actually bound: a
// live delegation root can stop a delegated child, while a history-only resumed
// root restores the persisted delegation opt-in without a harness session or
// controller, so it must not offer a control whose route can only answer
// unknown-delegate.
func TestServeACPDelegationStopCapabilityTracksAController(t *testing.T) {
	t.Run("live delegation root advertises the subagent stop", func(t *testing.T) {
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n")
		client, entry, closeOwner := f.boot("--acp-harness", "fixture")
		defer closeOwner()

		if !rootStopSubagentCapability(t, client, entry.WorkspaceRef) {
			t.Fatalf("live delegation root advertises StopSubagent=false, want the bound controller's stop")
		}
	})

	t.Run("history-only resumed root withholds the subagent stop", func(t *testing.T) {
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") + "\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n")
		client, entry, closeOwner := f.boot("--acp-harness", "fixture")
		f.completeTurn(client, entry, "resume-delegation-optin")
		// The post-turn settle rewrites the session meta; let it land before the
		// restart so the persisted delegation opt-in is the one the resume reads.
		testwait.Until(t, "the worker's post-turn session meta settle", func() bool {
			meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
			return err == nil && meta.TurnCount >= 1 && len(meta.MCPChildrenEnabled) > 0
		})
		closeOwner()

		// With no registered harness the resume cannot restore the harness
		// session or bind a controller; only the saved state is served.
		f.writeHarnesses("")
		resumed, resumedEntry, closeResumed := f.boot("--resume", entry.SessionID)
		defer closeResumed()
		read, err := resumed.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: resumedEntry.WorkspaceRef})
		if err != nil {
			t.Fatalf("thread/read of the history-only resumed root: %v", err)
		}
		if read.Thread.Evener.Failure == nil {
			t.Fatalf("resumed root reports no harness failure, want the history-only leg: %+v", read.Thread.Evener)
		}
		if rootStopSubagentCapability(t, resumed, resumedEntry.WorkspaceRef) {
			t.Fatalf("history-only resumed root advertises StopSubagent=true without a bound controller")
		}
	})
}
