//go:build unix

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// TestServeACPDelegationFinalizeFailureReportsFailedRun pins the settlement of
// a child whose transcript could not be finished: the durable save failure
// reaches delegate_read as a failed run, never as a completed one, and the
// report its prompt captured survives.
func TestServeACPDelegationFinalizeFailureReportsFailedRun(t *testing.T) {
	const childHarness = "child-finalize-failure"
	childDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(childHarness, childDir, "report-then-hold") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", childHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": childHarness, "name": "finalize-failure",
		"brief": "report then fail its finish", "request_id": "req-finalize-failure",
	})
	waitDelegationChildRecord(t, childDir, "report-streamed.json")

	// The child's journal is already written; a directory where its next
	// rename lands rejects the settlement write without disk growth.
	childSessionID := strings.TrimPrefix(child.ThreadRef, "local:")
	dir, err := schema.SessionDir(f.state, childSessionID)
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, "acp.json")
	if err := os.Rename(journal, journal+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childDir, "finish-release"), nil, 0o600); err != nil {
		t.Fatalf("release the child finish: %v", err)
	}

	settled := waitDelegationSettled(t, session, 20, child.Run)
	if settled.Outcome != "failed" || settled.Reason != "unavailable" {
		t.Fatalf("unconfirmed transcript settlement = %q/%q, want failed/unavailable", settled.Outcome, settled.Reason)
	}
	if settled.Text != delegationChildTrailingText {
		t.Fatalf("failed settlement text = %q, want the captured report %q", settled.Text, delegationChildTrailingText)
	}
}
