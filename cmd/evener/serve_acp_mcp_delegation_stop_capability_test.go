//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// killHarnessProcess ends the fixture wire peer abruptly: the unexpected
// parent harness exit whose still-bound delegate controller the root keeps.
func killHarnessProcess(t *testing.T, wd string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(wd, "peer-pid"))
	if err != nil {
		t.Fatalf("read the harness pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse the harness pid: %v", err)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find the harness process %d: %v", pid, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill the harness process %d: %v", pid, err)
	}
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

	t.Run("harness exit keeps the subagent stop but withholds input", func(t *testing.T) {
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n")
		client, entry, closeOwner := f.boot("--acp-harness", "fixture")
		defer closeOwner()

		killHarnessProcess(t, f.wd)
		// The worker observes the exit asynchronously; wait for the failure
		// before reading the capabilities projected beside it.
		testwait.Until(t, "the parent harness exit to be reported", func() bool {
			read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
			return err == nil && read.Thread.Evener.Failure != nil
		})
		read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
		if err != nil {
			t.Fatalf("thread/read after the parent harness exit: %v", err)
		}
		caps := read.Thread.Evener.Capabilities
		// The failed harness can accept no further input, but its delegate
		// controller stayed bound and can still cancel the child.
		if !caps.StopSubagent {
			t.Fatalf("harness-failed delegation root advertises StopSubagent=false, want the still-bound controller's stop")
		}
		if caps.Send || caps.Interrupt {
			t.Fatalf("harness-failed delegation root advertises input controls: %+v", caps)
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
