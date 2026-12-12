//go:build unix

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/rendezvous"
)

// wantDelegationInputRefusalCode is the typed refusal a delegate_start argument
// violation answers: the same input-validation code the harness gate already
// uses, never the retryable-looking unavailable.
const wantDelegationInputRefusalCode = "invalid_arguments"

// delegationStartRequiredInputs is the argument set delegate_start's advertised
// schema must mark required: every field its dispatcher reads.
var delegationStartRequiredInputs = []string{"harness", "name", "brief", "request_id"}

// bootDelegationInputRoot boots a delegation-enabled root with one child peer
// and returns the launched helper beside its parent session. The caller defers
// the returned close, which interrupts the held turn and tears the root down
// while the fixture context is still live.
func bootDelegationInputRoot(t *testing.T) (*acpMCPFixture, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness("child-input", t.TempDir(), "end-turn") +
		"\n[mcp.fixture]\nchildren = [\"child-input\"]\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	held := f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)
	return f, entry, session, func() {
		f.cancelHeldTurn(client, entry, held.Turn)
		session.close()
		closeOwner()
	}
}

// TestServeACPDelegationStartAdvertisesRequiredInputs pins the advertised
// argument contract: delegate_start marks all four mandatory inputs required.
func TestServeACPDelegationStartAdvertisesRequiredInputs(t *testing.T) {
	_, _, session, closeRoot := bootDelegationInputRoot(t)
	defer closeRoot()

	raw, class, code := session.call(2, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q with code %d, want a result", class, code)
	}
	var listed struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Required []string `json:"required"`
			} `json:"inputSchema"` //nolint:tagliatelle // the MCP tools/list wire key is camelCase
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("tools/list is not a tool list: %v", err)
	}
	schema, found := struct {
		Required []string `json:"required"`
	}{}, false
	for _, tool := range listed.Tools {
		if tool.Name == "delegate_start" {
			schema, found = tool.InputSchema, true
		}
	}
	if !found {
		t.Fatalf("tools/list advertises no delegate_start input schema")
	}
	sortedGot := slices.Clone(schema.Required)
	sortedWant := slices.Clone(delegationStartRequiredInputs)
	slices.Sort(sortedGot)
	slices.Sort(sortedWant)
	if !slices.Equal(sortedGot, sortedWant) {
		t.Fatalf("delegate_start required inputs = %v, want exactly %v", schema.Required, delegationStartRequiredInputs)
	}
}

// TestServeACPDelegationStartRefusesInvalidInputs pins the input-validation
// refusal: a missing brief, a missing request_id and an oversized brief all
// answer the typed input code and journal nothing.
func TestServeACPDelegationStartRefusesInvalidInputs(t *testing.T) {
	f, entry, session, closeRoot := bootDelegationInputRoot(t)
	defer closeRoot()

	for i, tc := range []struct {
		name      string
		arguments map[string]any
	}{
		{"missing brief", map[string]any{
			"harness": "child-input", "name": "no-brief", "request_id": "req-input-1",
		}},
		{"missing request id", map[string]any{
			"harness": "child-input", "name": "no-request", "brief": "a brief",
		}},
		{"oversized brief", map[string]any{
			"harness": "child-input", "name": "huge-brief",
			"brief": strings.Repeat("b", 16<<10+1), "request_id": "req-input-3",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := delegationToolErrorCode(t, session, 10+i, "delegate_start", tc.arguments)
			if got != wantDelegationInputRefusalCode {
				t.Fatalf("delegate_start %s refusal code = %q, want the input-validation code %q",
					tc.name, got, wantDelegationInputRefusalCode)
			}
			assertDelegationJournalEmpty(t, f.state, entry.SessionID)
		})
	}
}
