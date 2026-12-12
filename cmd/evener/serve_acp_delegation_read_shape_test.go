//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestServeACPDelegationRunningReadOmitsUnsettledFields pins the running read's
// wire shape: outcome, reason, text, truncated and next_cursor are omitted
// until the run settles, so a running report never carries zero-valued fields.
func TestServeACPDelegationRunningReadOmitsUnsettledFields(t *testing.T) {
	const harnessID = "child-read-shape"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "read-shape",
		"brief": "stay inside the run", "request_id": "req-read-shape-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	raw := delegationToolCall(t, session, 20, "delegate_read", map[string]any{"run": child.Run})
	var result struct {
		StructuredContent map[string]json.RawMessage `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_read result does not decode: %v (raw %s)", err, raw)
	}
	for _, key := range []string{"outcome", "reason", "text", "truncated", "next_cursor"} {
		if _, present := result.StructuredContent[key]; present {
			t.Fatalf("running delegate_read answer carries the unsettled field %q (answer %s)", key, raw)
		}
	}
	var phase string
	if err := json.Unmarshal(result.StructuredContent["phase"], &phase); err != nil {
		t.Fatalf("running delegate_read answer has no phase: %v (raw %s)", err, raw)
	}
	if phase != string(appwire.DelegatePhaseRunning) {
		t.Fatalf("running delegate_read phase = %q, want %q", phase, appwire.DelegatePhaseRunning)
	}
}
