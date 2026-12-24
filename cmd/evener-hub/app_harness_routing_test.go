package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/testwait"
)

func TestHarnessAdminReceiverAndSelectedHost(t *testing.T) {
	const token = "receiver-test-capability"
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	stageManagedConnector(t, root, "codex", "codex-acp", "eb0823ed12856193624dd1aeaf293f4fe63d4d44ef82666a35a4567923986cce", []byte("#!/bin/sh\nexit 1\n"))
	stageOperatorPATH(t, "codex", "node")
	receiver := newTestWebServerWithConfig(t, hubcore.WebConfig{AuthToken: token, LocalHostName: "recipe-receiver"})
	handler := receiver.Handler()
	unauthenticated := httptest.NewRequest(http.MethodGet, "/rpc", nil)
	unauthenticated.Header.Set(bridgeOriginHeader, "1")
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, unauthenticated)
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("unguarded bridge handshake: HTTP %d", denied.Code)
	}
	wire := httptest.NewServer(handler)
	t.Cleanup(wire.Close)
	header := http.Header{"Authorization": {"Bearer " + token}}
	local := dialHubRPCWithHeaders(t, wire, header)
	t.Cleanup(func() { _ = local.Close() })
	mustInitializeHubClient(t, local)
	header.Set(bridgeOriginHeader, "1")
	bridge := dialHubRPCWithHeaders(t, wire, header)
	t.Cleanup(func() { _ = bridge.Close() })
	mustInitializeHubClient(t, bridge)
	sources, hosts := scriptedRemoteHost(t, bridge, true)
	controller := newHubAppServer(testWebConfig(t, hubcore.WebConfig{RemoteHostRegistry: hosts}), sources)
	controllerWire := httptest.NewServer(http.HandlerFunc(controller.ServeWebSocket))
	t.Cleanup(controllerWire.Close)
	selected := dialHubRPCInitialized(t, controllerWire)
	forward := func(method, raw string, out any) error {
		return selected.Request(t.Context(), appwire.MethodEvenerHostRequest, appwire.HostRequestParams{Host: "m4", Method: method, Params: json.RawMessage(raw)}, out)
	}
	var inventory appwire.HarnessInventoryResponse
	if err := forward(appwire.MethodEvenerHarnessList, "{}", &inventory); err != nil {
		t.Fatal(err)
	}
	if inventory.Host != "recipe-receiver" || inventory.Account == "" || len(inventory.Entries) == 0 {
		t.Fatalf("selected host inventory = %+v", inventory)
	}
	// Inspection runs before an enable, so wait for the first pass to settle
	// instead of racing it: the hub correctly refuses Enable while the row is
	// still being verified.
	testwait.Until(t, "initial inspection", func() bool {
		var scan appwire.HarnessInventoryResponse
		if err := forward(appwire.MethodEvenerHarnessList, "{}", &scan); err != nil {
			return false
		}
		for _, e := range scan.Entries {
			if e.ID == "codex" {
				return e.Installed && !e.Inspecting && !e.RepairRequired
			}
		}
		return false
	})
	var accepted appwire.HarnessActionResponse
	if err := forward(appwire.MethodEvenerHarnessAction, `{"id":"codex","action":"enable"}`, &accepted); err != nil || accepted.Operation.ID == "" {
		t.Fatalf("remote enable = %+v, %v", accepted, err)
	}
	testwait.Until(t, "receiver to record the forwarded enable", func() bool {
		var actual appwire.HarnessInventoryResponse
		if err := local.Request(t.Context(), appwire.MethodEvenerHarnessList, appwire.EmptyParams{}, &actual); err != nil {
			t.Fatal(err)
		}
		for _, e := range actual.Entries {
			if e.ID == "codex" && e.Operation != nil && e.Operation.ID == accepted.Operation.ID && e.Operation.Stage == "complete" && e.Registered {
				return true
			}
		}
		return false
	})

	// Forwarded evener/harness/setMode persists full mode on the selected remote host.
	var modeRes appwire.HarnessSetModeResponse
	if err := forward(appwire.MethodEvenerHarnessSetMode, `{"id":"claude","mode":"full"}`, &modeRes); err != nil || modeRes.ID != "claude" || modeRes.MCPMode != "full" {
		t.Fatalf("remote setMode = %+v, %v", modeRes, err)
	}
	var after appwire.HarnessInventoryResponse
	if err := local.Request(t.Context(), appwire.MethodEvenerHarnessList, appwire.EmptyParams{}, &after); err != nil {
		t.Fatal(err)
	}
	foundClaudeFull := false
	for _, e := range after.Entries {
		if e.ID == "claude" && e.MCPMode == "full" && e.FullModeSupported {
			foundClaudeFull = true
		}
	}
	if !foundClaudeFull {
		t.Fatalf("remote receiver did not persist forwarded setMode: %+v", after.Entries)
	}
}
