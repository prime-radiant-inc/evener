package hosts

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestHostAdminRequestRefusesRemoteOriginatedForwarding(t *testing.T) {
	controller, _, calls := scriptedHostAdmin(t, true, func(string, json.RawMessage) hostAdminReply {
		return okReply()
	})

	_, err := controller.Request(
		WithRoutingOrigin(context.Background(), RoutingOriginBridge),
		appwire.HostRequestParams{Host: "m4", Method: appwire.MethodEvenerInstanceList},
	)
	assertWireCode(t, err, appwire.CodeInvalidParams)
	if !strings.Contains(err.Error(), RoutingOriginBridge) {
		t.Fatalf("refusal %q does not name the origin %q", err, RoutingOriginBridge)
	}
	if got := calls(); len(got) != 1 {
		t.Fatalf("remote-originated proxy call was forwarded: remote calls = %+v, want only initialize", got)
	}

	out, err := controller.Request(context.Background(), appwire.HostRequestParams{
		Host:   "m4",
		Method: appwire.MethodEvenerInstanceList,
	})
	if err != nil {
		t.Fatalf("local-originated proxy call: %v", err)
	}
	if string(out) != `{"ok":true}` {
		t.Fatalf("local-originated result = %s, want the remote's own result", out)
	}
	if got := calls(); len(got) != 2 {
		t.Fatalf("local-originated call was not forwarded: remote calls = %+v", got)
	}
}

func TestGuardAttachedProvisionSessionRefusalFamilies(t *testing.T) {
	t.Parallel()
	nonBridge := []struct{ name, origin string }{
		{name: "no origin", origin: ""},
		{name: "another origin", origin: "https://other-hub.example"},
	}

	for _, tc := range nonBridge {
		ctx := WithRoutingOrigin(context.Background(), tc.origin)
		err := GuardAttachedProbeSession(ctx)
		assertWireCode(t, err, appwire.CodeUnavailable)
		if !errors.Is(err, ErrProbeUnauthenticated) {
			t.Errorf("%s: probe guard = %v, want it to wrap ErrProbeUnauthenticated", tc.name, err)
		}
	}
	if err := GuardAttachedProbeSession(WithRoutingOrigin(context.Background(), RoutingOriginBridge)); err != nil {
		t.Fatalf("probe guard refused the attach bridge: %v", err)
	}

	const method = appwire.MethodEvenerHostProvisionInspect
	for _, tc := range nonBridge {
		ctx := WithRoutingOrigin(context.Background(), tc.origin)
		err := GuardAttachedProvisionSession(ctx, method)
		assertWireCode(t, err, appwire.CodeInvalidParams)
		if errors.Is(err, ErrProbeUnauthenticated) {
			t.Errorf("%s: provision guard = %v, want no unauthenticated-probe cause", tc.name, err)
		}
		var wire appwire.WireError
		if errors.As(err, &wire) && !strings.Contains(wire.Message, method) {
			t.Errorf("%s: provision refusal %q does not name the refused method %q", tc.name, wire.Message, method)
		}
	}
	if err := GuardAttachedProvisionSession(WithRoutingOrigin(context.Background(), RoutingOriginBridge), method); err != nil {
		t.Fatalf("provision guard refused the attach bridge: %v", err)
	}
}
