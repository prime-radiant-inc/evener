//go:build unix

package main

import (
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/appwire"
)

// mcpDelegationToolNames is the exact delegation surface an ACP root admits
// when its harness profile declares a children allowlist. The names are the
// MCP tool contract the harness calls, not human copy.
var mcpDelegationToolNames = []string{
	"delegate_start",
	"delegate_send",
	"delegate_read",
	"delegate_stop",
}

// delegationToolSetMatches reports whether got names exactly the supplied set,
// independent of order.
func delegationToolSetMatches(got, want []string) bool {
	sortedGot := slices.Clone(got)
	slices.Sort(sortedGot)
	sortedWant := slices.Clone(want)
	slices.Sort(sortedWant)
	return slices.Equal(sortedGot, sortedWant)
}

// TestServeACPMCPDelegationOnlyRootSurface pins the tool surface of a root
// whose profile opts into the children allowlist but never the surface tools:
// the helper runs and lists exactly the four delegation tools, initialize
// reports no Tasks feature, notes/human/set is an unknown method, and every
// one of the ten D1 surface tools is refused as no admitted binding without
// executing.
func TestServeACPMCPDelegationOnlyRootSurface(t *testing.T) {
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			f := newACPMCPFixture(t)
			overlay := "\n[mcp." + harness + "]\nchildren = [\"opencode\"]\n"
			if harness == "pi" {
				f.installManagedPi("acp-wire-peer")
				f.writeHarnesses(overlay)
			} else {
				f.writeHarnesses(f.wireHarness("acp-wire-peer") + overlay)
			}
			client, entry, closeOwner := f.boot("--acp-harness", harness)
			defer closeOwner()

			// A delegation-only root serves no task surface: initialize must not
			// advertise the Tasks feature.
			if got := client.Features().Tasks; got {
				t.Errorf("initialize Tasks feature = true on a delegation-only root, want false")
			}

			f.completeTurn(client, entry, "mcp-delegation-only")

			// The one human verb of the D1 surface stays unregistered: the root has no
			// surface opt-in, so the method does not exist on the wire.
			if _, err := client.NotesHumanSet(f.ctx, appwire.NotesHumanSetParams{
				Ref:                entry.WorkspaceRef,
				ExpectedInstanceID: entry.SessionID,
				ClientMutationID:   "mcp-delegation-only-human",
				Note:               "must not land",
			}); err != nil {
				wire, ok := errors.AsType[appwire.WireError](err)
				if !ok || wire.Code != appwire.CodeMethodNotFound {
					t.Errorf("notes/human/set on a delegation-only root = %v (wire %+v, matched %t), want method-not-found %d",
						err, wire, ok, appwire.CodeMethodNotFound)
				}
			} else {
				t.Errorf("notes/human/set answered a result on a delegation-only root, want method-not-found %d", appwire.CodeMethodNotFound)
			}

			// The delegation grant alone must still run the helper: without one the
			// root has no tool surface at all.
			servers := f.recordedServers("session-new-mcp.json")
			if len(servers) != 1 {
				t.Fatalf("recorded MCP servers = %s, want exactly one evener helper on a delegation-only root",
					describeServers(servers))
			}
			stdio := requireEvenerStdio(t, servers)
			session := launchMCPHelperAfterBinding(t, stdio)
			defer session.close()
			initializeMCPHelper(t, session)

			listed := listMCPTools(t, session, 2)
			if !delegationToolSetMatches(listed, mcpDelegationToolNames) {
				t.Errorf("tools/list returned %d tool(s) %v, want exactly the four delegation tools %v",
					len(listed), listed, mcpDelegationToolNames)
			}

			// Every D1 surface tool is refused as no admitted binding. The note and
			// URL calls carry distinct values whose absence from the durable meta
			// proves the refusal happened before dispatch.
			const refusedNote = "Now: this note must never land on a delegation-only root."
			const refusedURL = "https://example.com/delegation-only-refused"
			for i, tool := range mcpHelperToolNames {
				arguments := map[string]any{}
				switch tool {
				case "notes_agent_set":
					arguments = map[string]any{"note": refusedNote}
				case "urls_add":
					arguments = map[string]any{"url": refusedURL}
				}
				_, class, code := session.call(10+i, "tools/call", map[string]any{
					"name":      tool,
					"arguments": arguments,
				}, mcpHelperCallWait)
				if class != mcpReplyError {
					t.Errorf("delegation-only tools/call %s outcome = %q with code %d, want the no-admitted-binding JSON-RPC error %d",
						tool, class, code, wantBindingRefusalCode)
					continue
				}
				if code != wantBindingRefusalCode {
					t.Errorf("delegation-only tools/call %s code = %d, want the no-admitted-binding refusal %d",
						tool, code, wantBindingRefusalCode)
				}
			}

			meta := loadSessionMeta(t, f.state, entry.SessionID)
			if meta.AgentNote != "" {
				t.Errorf("refused notes_agent_set changed the durable agent whiteboard to %q, want it unchanged", meta.AgentNote)
			}
			for _, entryURL := range meta.SessionURLs {
				if entryURL.URL == refusedURL {
					t.Errorf("refused urls_add added %q to the durable session URLs, want no effect", refusedURL)
				}
			}
		})
	}
}
