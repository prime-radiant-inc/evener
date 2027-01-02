package hosts

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// BridgeOriginHeader is the cooperative marker `evener hub attach --stdio`
// presents on its loopback dial of the host hub's AppWire edge. The marker is
// client-asserted and carries no secret — any token holder can set or omit it —
// so it is not a boundary against a hostile peer: it terminates an honest
// A→B→A cycle, and the v1 trust assumption is that peer hubs are cooperative.
const BridgeOriginHeader = "X-Evener-Bridge"

// RoutingOriginBridge is the origin stamped on a request that arrived over the
// attach bridge. Any non-empty origin marks a request remote-originated.
const RoutingOriginBridge = "bridge"

// ErrProbeUnauthenticated is GuardAttachedProbeSession's refusal cause.
var ErrProbeUnauthenticated = errors.New("evener/host/running: unauthenticated probe")

// WithRoutingOrigin stamps origin onto ctx. It is applied once, at the hub's
// /rpc edge, from the bridge marker header; every handler context for that
// connection inherits it.
func WithRoutingOrigin(ctx context.Context, origin string) context.Context {
	return appsource.WithHostRoutingOrigin(ctx, origin)
}

// RoutingOrigin returns the request's routing origin, or "" for a
// local-originated request.
func RoutingOrigin(ctx context.Context) string {
	return appsource.HostRoutingOrigin(ctx)
}

// IsBridgeOriginRequest reports whether r carries the bridge marker, i.e. it
// arrived over `evener hub attach --stdio` rather than a local client.
func IsBridgeOriginRequest(r *http.Request) bool {
	return r.Header.Get(BridgeOriginHeader) != ""
}

// GuardRemoteHostDial refuses a remote-originated request before any
// Ensure-backed dial, with typed appwire.InvalidParams naming the origin.
func GuardRemoteHostDial(ctx context.Context) error {
	return RefuseRemoteOrigin(ctx, "attach a remote host")
}

// RefuseRemoteOrigin is the one refusal body the origin guards share: nil for
// a local-originated request, typed InvalidParams naming the origin and the
// action it may not take otherwise.
func RefuseRemoteOrigin(ctx context.Context, action string) error {
	origin := RoutingOrigin(ctx)
	if origin == "" {
		return nil
	}
	return appwire.InvalidParams(fmt.Sprintf("remote-originated request (origin %q) may not %s", origin, action))
}

// GuardControllerLocalHosts refuses a remote-originated host-management
// request (evener/host/add|list|status|remove|update).
func GuardControllerLocalHosts(ctx context.Context) error {
	return RefuseRemoteOrigin(ctx, "manage this hub's hosts")
}

// RequireBridgeOrigin reports whether ctx carries the attach bridge's marker
// and returns the origin it read.
func RequireBridgeOrigin(ctx context.Context) (string, bool) {
	origin := RoutingOrigin(ctx)
	return origin, origin == RoutingOriginBridge
}

// guardBridgeOnly admits a request only when it carries the attach bridge's
// origin and refuses every other caller through refuse.
func guardBridgeOnly(ctx context.Context, refuse func(reason string) error) error {
	origin, ok := RequireBridgeOrigin(ctx)
	if ok {
		return nil
	}
	if origin == "" {
		return refuse("this method is served only over an attached controller session, never to a browser or local request")
	}
	return refuse(fmt.Sprintf("a request with origin %q is not the attached controller session this method serves", origin))
}

// GuardAttachedProbeSession admits evener/host/running only over the attached
// controller session. The refusal wraps ErrProbeUnauthenticated with
// appwire.Unavailable so the controller's plan reports it as `probe-failed`
// rather than as a host that is down.
func GuardAttachedProbeSession(ctx context.Context) error {
	return guardBridgeOnly(ctx, func(reason string) error {
		return hubcore.WireRefusal(appwire.Unavailable, fmt.Errorf("%w: %s", ErrProbeUnauthenticated, reason))
	})
}

// GuardAttachedProvisionSession admits evener/host/provision/inspect and
// evener/host/provision/applyConfig only over the attached controller session.
func GuardAttachedProvisionSession(ctx context.Context, method string) error {
	return guardBridgeOnly(ctx, func(reason string) error {
		return appwire.InvalidParams(method + ": " + reason)
	})
}

// GuardRemoteSpawnSource refuses a remote-originated thread/start that would
// resolve to any source but local, with typed InvalidParams.
func GuardRemoteSpawnSource(ctx context.Context, sourceID string) error {
	if sourceID == "" || sourceID == "local" {
		return nil
	}
	return RefuseRemoteOrigin(ctx, "route a spawn to another host source")
}

// DialRemoteHost is the single Ensure-backed dialing seam for the hub's attach
// triggers.
func DialRemoteHost(ctx context.Context, cfg hubcore.WebConfig, host string) (*appwire.Client, error) {
	if err := GuardRemoteHostDial(ctx); err != nil {
		return nil, err
	}
	return cfg.RemoteHostClient(ctx, host)
}
