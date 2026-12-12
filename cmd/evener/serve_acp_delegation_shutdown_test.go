//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpclient"
)

// delegationRefusalInfo returns a wire refusal's typed evener code, or the
// empty string when the failure carries no typed evener error.
func delegationRefusalInfo(err error) string {
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Data == nil {
		return ""
	}
	raw, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil {
		return ""
	}
	var data appwire.ErrorData
	if json.Unmarshal(raw, &data) != nil {
		return ""
	}
	return string(data.EvenerErrorInfo)
}

// TestServeACPDelegationShutdownFencesAndClosesChildren pins the shutdown
// contract: once a shutdown starts, a concurrent turn/start answers the typed
// shutting_down refusal, and the drain durably closes every running and idle
// child before the process ends.
func TestServeACPDelegationShutdownFencesAndClosesChildren(t *testing.T) {
	const (
		runningHarness = "child-shutdown-running"
		idleHarness    = "child-shutdown-idle"
	)
	runningDir, idleDir := t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(runningHarness, runningDir, "block") +
		f.delegationChildHarness(idleHarness, idleDir, "resume-capable") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", runningHarness, idleHarness))
	// The idle child's close cannot confirm exit during the shutdown's first
	// pass. The drain's driver close confirms it, and the journal must record
	// that closure instead of leaving the child resumable.
	var idlePID atomic.Int64
	var failed atomic.Bool
	f.depsHook = func(deps serveDeps) serveDeps {
		deps.newDelegateDriver = func(stateDir, workingDir string) *acpDelegateDriver {
			driver := newACPDelegateDriver(stateDir, workingDir)
			driver.closeSession = func(session *acpclient.Session) error {
				pgid, _, ok := session.ProcessIdentity()
				if !ok {
					return errors.New("probe session has no process identity")
				}
				if int64(pgid) == idlePID.Load() && !failed.Swap(true) {
					return errors.New("probe harness has not exited yet")
				}
				return session.Close()
			}
			return driver
		}
		return deps
	}
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	_ = f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	running := startDelegation(t, session, 10, map[string]any{
		"harness": runningHarness, "name": "running",
		"brief": "stay inside the run", "request_id": "req-shutdown-1",
	})
	idle := startDelegation(t, session, 20, map[string]any{
		"harness": idleHarness, "name": "idle",
		"brief": "settle before the shutdown", "request_id": "req-shutdown-2",
	})
	if settled := waitDelegationSettled(t, session, 30, idle.Run); settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("idle child outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeCompleted)
	}
	waitDelegationChildRecord(t, runningDir, "prompt-seen.json")
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, idleDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("idle child peer pid: %v", err)
	}
	idlePID.Store(int64(pid))

	shutdownDone := make(chan error, 1)
	go func() {
		var response appwire.EmptyResponse
		shutdownDone <- client.Request(f.ctx, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{
			Ref: entry.WorkspaceRef,
		}, &response)
	}()

	fenced := false
	deadline := time.Now().Add(3 * time.Second)
	for !fenced && time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(f.ctx, 300*time.Millisecond)
		var response appwire.TurnStartResponse
		err := client.Request(ctx, appwire.MethodTurnStart, appwire.TurnStartParams{
			Ref:                entry.WorkspaceRef,
			ExpectedInstanceID: entry.SessionID,
			ClientMutationID:   "shutdown-racing-start",
			Input:              []appwire.InputItem{{Type: "text", Text: "race the shutdown"}},
		}, &response)
		cancel()
		if err == nil {
			continue
		}
		if delegationRefusalInfo(err) == "shutting_down" {
			fenced = true
		}
	}
	if !fenced {
		t.Fatal("no concurrent turn/start was refused with the typed shutting_down code")
	}

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("thread/shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("thread/shutdown did not answer")
	}

	// The shutdown answer lands after the drain, so the journal must already
	// record the closure the driver's own close confirmed.
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	for _, child := range []struct {
		receipt delegationStartResult
		label   string
	}{{running, "running"}, {idle, "idle"}} {
		if got := len(journalEventsOfKind(events, child.receipt.ChildID, "delegate_resumability_closed")); got != 1 {
			t.Fatalf("%s child has %d resumability closures after the shutdown, want 1", child.label, got)
		}
	}

	// The drain closes both children before the process ends.
	waitDelegationPeerExit(t, runningDir)
	waitDelegationPeerExit(t, idleDir)
}
