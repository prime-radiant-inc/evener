//go:build unix

package main

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
)

// delegationChildTranscriptRows decodes a child's transcript as its raw entry
// lines, so a case can bound the observation a run left behind.
func delegationChildTranscriptRows(t *testing.T, stateDir, childSessionID string) []struct {
	Turn schema.Turn
	Line string
} {
	t.Helper()
	f, err := os.Open(schema.SessionTranscriptPath(stateDir, childSessionID))
	if err != nil {
		t.Fatalf("open the child transcript: %v", err)
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64*1024)
	if _, err := transcript.ReadHeader(t.Context(), reader, transcript.DefaultMaxLineBytes); err != nil {
		t.Fatalf("read the child transcript header: %v", err)
	}
	rows := []struct {
		Turn schema.Turn
		Line string
	}{}
	for {
		line, complete, _, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if err != nil {
			t.Fatalf("read a child transcript row: %v", err)
		}
		if !complete {
			return rows
		}
		line = []byte(strings.TrimSpace(string(line)))
		if len(line) == 0 {
			continue
		}
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			t.Fatalf("decode a child transcript row: %v", err)
		}
		rows = append(rows, struct {
			Turn schema.Turn
			Line string
		}{Turn: entry.Turn, Line: string(line)})
	}
}

// TestServeACPDelegationPermissionRequestsAreAutoCancelled pins the delegated
// child's permission contract: a child that asks its parent's worker for
// permission is cancelled at once, never surfacing a card on the root, and the
// refusal leaves one bounded observation in the child's transcript.
func TestServeACPDelegationPermissionRequestsAreAutoCancelled(t *testing.T) {
	const harnessID = "child-permission"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "permission") +
		"\n[mcp.fixture]\nchildren = [\"" + harnessID + "\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "permission",
		"brief": "ask for permission", "request_id": "req-permission-1",
	})

	raw := waitDelegationChildRecord(t, recordDir, "permission-response.json")
	var answered struct {
		Result struct {
			Outcome struct {
				Outcome string `json:"outcome"`
			} `json:"outcome"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &answered); err != nil {
		t.Fatalf("the recorded permission answer does not decode: %v (raw %s)", err, raw)
	}
	if got := answered.Result.Outcome.Outcome; got != "cancelled" {
		t.Fatalf("the child's permission answer outcome = %q, want %q", got, "cancelled")
	}
	// Nothing about the child's request reaches the root's permission surface.
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("read the root thread: %v", err)
	}
	if pending := read.Thread.Evener.PendingACPPermissions; len(pending) != 0 {
		t.Fatalf("the root holds %d pending ACP permission card(s), want none: %+v", len(pending), pending)
	}

	settled := waitDelegationSettled(t, session, 20, receipt.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("the auto-cancelled run outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeCompleted)
	}

	rows := delegationChildTranscriptRows(t, f.state, delegationChildSessionID(t, receipt))
	observations := 0
	for _, row := range rows {
		if row.Turn.Kind != schema.TurnSystem {
			continue
		}
		observations++
		if len(row.Line) > 16<<10 {
			t.Fatalf("the child's permission observation is %d bytes, want a bounded row", len(row.Line))
		}
	}
	if observations != 1 {
		t.Fatalf("the child transcript carries %d system observation(s), want exactly one auto-cancel record", observations)
	}
}
