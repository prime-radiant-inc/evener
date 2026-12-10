//go:build unix

package main

import (
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestServeACPDelegationStopVerbsRequireDelegation pins the MCP delegation
// gate on the human stop verbs: a root started without a children allowlist
// hosts no delegated children, so both evener/jobs/stop and
// evener/delegate/stop must answer as unregistered methods instead of serving
// a delegation surface the root never opted into.
func TestServeACPDelegationStopVerbsRequireDelegation(t *testing.T) {
	roots := []struct {
		name    string
		harness string
	}{
		{name: "plain", harness: ""},
		{name: "surface-only", harness: "\n[mcp.fixture]\ntools = true\n"},
	}
	for _, root := range roots {
		t.Run(root.name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			f.writeHarnesses(f.wireHarness("acp-wire-peer") + root.harness)
			client, entry, _ := f.boot("--acp-harness", "fixture")

			requests := []struct {
				method  string
				request appwire.SessionStopRequest
			}{
				{
					method: appwire.MethodEvenerJobsStop,
					request: appwire.SessionStopRequest{
						Mode:          "owned_delegate",
						OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{Ref: entry.SessionID, DelegateID: "dlg_absent"},
					},
				},
				{
					method: appwire.MethodEvenerDelegateStop,
					request: appwire.SessionStopRequest{
						Mode:     "delegate",
						Delegate: &appwire.DelegateStopParams{ThreadID: entry.SessionID, DelegateID: "dlg_absent"},
					},
				},
			}
			for _, tc := range requests {
				var response appwire.SessionStopResponse
				err := client.Request(f.ctx, tc.method, tc.request, &response)
				var wire appwire.WireError
				if !errors.As(err, &wire) || wire.Code != appwire.CodeMethodNotFound {
					t.Fatalf("%s on a non-delegation root = %v, want method not found", tc.method, err)
				}
			}
		})
	}
}
