package hub

import "primeradiant.com/evener/cmd/evener-hub/internal/hosts"

const (
	bridgeOriginHeader      = hosts.BridgeOriginHeader
	hostRoutingOriginBridge = hosts.RoutingOriginBridge
)

var (
	errProbeUnauthenticated       = hosts.ErrProbeUnauthenticated
	withHostRoutingOrigin         = hosts.WithRoutingOrigin
	hostRoutingOrigin             = hosts.RoutingOrigin
	isBridgeOriginRequest         = hosts.IsBridgeOriginRequest
	refuseRemoteOrigin            = hosts.RefuseRemoteOrigin
	guardControllerLocalHosts     = hosts.GuardControllerLocalHosts
	guardAttachedProbeSession     = hosts.GuardAttachedProbeSession
	guardAttachedProvisionSession = hosts.GuardAttachedProvisionSession
	guardRemoteSpawnSource        = hosts.GuardRemoteSpawnSource
	dialRemoteHost                = hosts.DialRemoteHost
)
