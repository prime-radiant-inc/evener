package appserver

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

func TestSessionToolsIdentifiedPeerRefusesRuntimeBindings(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	server := NewServer(ServerConfig{})
	var installs atomic.Int32
	server.InstallSessionTools(func(context.Context, appwire.SessionBinding, appwire.SessionHubClient) error {
		installs.Add(1)
		return nil
	})
	HandleTyped(server.Router(), appwire.MethodHubSessionToolsIdentify, func(ctx context.Context, params appwire.SessionToolsPeerParams) (appwire.SessionToolsPeerResponse, error) {
		return appwire.SessionToolsPeerResponse{HubID: "hub-server"}, IdentifySessionToolsPeer(ctx, params.HubID, params.HubName)
	})
	endpoint := serveWebSocketHTTP(t, server)
	for range 2 { // Reconnect must repeat identification without inheriting a binding.
		client := appwire.NewClient(dialRawAppWire(t, endpoint))
		t.Cleanup(func() { _ = client.Close() })
		client.Start(ctx)
		if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		conn := registeredConnection(t, server)
		peerCtx := context.WithValue(ctx, connectionContextKey{}, conn)
		if got := SessionToolsPeerID(peerCtx); got != "" {
			t.Fatalf("new connection inherited peer identity %q", got)
		}
		for range 2 { // Identifying as the same peer is idempotent.
			response, err := client.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: "hub-peer"})
			if err != nil || response.HubID != "hub-server" {
				t.Fatalf("identify response = %+v, error = %v", response, err)
			}
		}
		_, err := client.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: "another-hub"})
		wire, ok := errors.AsType[appwire.WireError](err)
		if !ok || wire.Code != appwire.CodeConflict {
			t.Fatalf("changing peer identity = %v, want conflict", err)
		}
		for _, hubID := range []string{"hub-peer", "another-hub"} {
			binding := appwire.SessionBinding{BindingID: "binding", Ref: "local:workspace", InstanceID: "instance", HubID: hubID}
			err := client.Request(ctx, appwire.MethodRuntimeSessionBind, binding, nil)
			wire, ok := errors.AsType[appwire.WireError](err)
			if !ok || wire.Code != appwire.CodeConflict {
				t.Fatalf("identified peer runtime bind for %q = %v, installs = %d, want conflict without installation", hubID, err, installs.Load())
			}
		}
		if installs.Load() != 0 {
			t.Fatalf("identified bridge installed %d runtime bindings", installs.Load())
		}
		if got := SessionToolsPeerID(peerCtx); got != "hub-peer" {
			t.Fatalf("refused binds changed peer identity to %q", got)
		}
		if err := client.Close(); err != nil {
			t.Fatal(err)
		}
		waitUnregistered(t, server)
	}
}

// The daemon's local binding and an identified hub peer are different
// authorities. The same physical connection cannot become both, in either
// order.
func TestSessionToolsRemoteBindingAuthorityOrdering(t *testing.T) {
	newConnection := func() (*Connection, context.Context) {
		t.Helper()
		server := NewServer(ServerConfig{})
		server.InstallSessionTools(func(context.Context, appwire.SessionBinding, appwire.SessionHubClient) error { return nil })
		conn := server.NewConnection("binding-order")
		conn.sessionLifetime = context.Background()
		conn.setInitialized()
		t.Cleanup(conn.closeSessionTools)
		return conn, context.WithValue(context.Background(), connectionContextKey{}, conn)
	}
	bind := func(conn *Connection, ctx context.Context, id, ref, hubID string) appwire.Message {
		t.Helper()
		request := appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodRuntimeSessionBind, appwire.SessionBinding{
			BindingID: id, Ref: ref, InstanceID: ref, HubID: hubID,
		})
		return conn.bindSessionTools(ctx, *request.Request)
	}
	assertConflict := func(t *testing.T, err appwire.WireError) {
		t.Helper()
		if err.Code != appwire.CodeConflict {
			t.Fatalf("authority conflict = %+v", err)
		}
	}
	t.Run("local then identify", func(t *testing.T) {
		conn, ctx := newConnection()
		if result := bind(conn, ctx, "local-one", "local:one", "hub-b"); result.Error != nil {
			t.Fatalf("local binding: %+v", result.Error)
		}
		if err := IdentifySessionToolsPeer(ctx, "hub-a", ""); err == nil {
			t.Fatal("identified peer after local binding")
		} else if wire, ok := errors.AsType[appwire.WireError](err); !ok {
			t.Fatalf("identify error = %T: %v", err, err)
		} else {
			assertConflict(t, wire)
		}
	})
	t.Run("identify then local", func(t *testing.T) {
		conn, ctx := newConnection()
		if err := IdentifySessionToolsPeer(ctx, "hub-a", ""); err != nil {
			t.Fatal(err)
		}
		result := bind(conn, ctx, "local-one", "local:one", "hub-b")
		if result.Error == nil {
			t.Fatal("local binding replaced identified peer authority")
		}
		assertConflict(t, result.Error.Error)
	})
}

type answeringPeerOwner struct{ blockedSessionInvokeOwner }

func (*answeringPeerOwner) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{Peers: &appwire.SessionPeersResponse{Peers: []appwire.SessionPeer{{Ref: "local:" + request.Peers.Search}}}}, nil
}

// An identified hub can be asked for its sessions over the connection it
// opened, and only for as long as that connection lasts.
func TestIdentifiedPeerAnswersRequestsOverItsOwnConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	server := NewServer(ServerConfig{Features: appwire.FeatureSet{SessionTools: true}})
	type identified struct {
		client   appwire.SessionHubClient
		lifetime context.Context
	}
	peers := make(chan identified, 1)
	HandleTyped(server.Router(), appwire.MethodHubSessionToolsIdentify, func(ctx context.Context, params appwire.SessionToolsPeerParams) (appwire.SessionToolsPeerResponse, error) {
		if err := IdentifySessionToolsPeer(ctx, params.HubID, params.HubName); err != nil {
			return appwire.SessionToolsPeerResponse{}, err
		}
		client, lifetime := SessionToolsPeerClient(ctx)
		peers <- identified{client, lifetime}
		return appwire.SessionToolsPeerResponse{HubID: "hub-server"}, nil
	})
	endpoint := serveWebSocketHTTP(t, server)
	dial := func(owner appwire.SessionHubClient) (*appwire.Client, identified) {
		client := appwire.NewClient(dialRawAppWire(t, endpoint))
		t.Cleanup(func() { _ = client.Close() })
		if owner != nil {
			client.SetSessionTools(appwire.SessionBinding{HubID: "hub-peer", BindingID: "hub-peer"}, owner)
		}
		client.Start(ctx)
		if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: "hub-peer"}); err != nil {
			t.Fatal(err)
		}
		return client, <-peers
	}
	request := appwire.SessionOperationRequest{Peers: &appwire.SessionPeersRequest{Search: "wombat"}}

	client, peer := dial(&answeringPeerOwner{})
	response, err := peer.client.Invoke(ctx, request)
	if err != nil || response.Peers == nil || len(response.Peers.Peers) != 1 || response.Peers.Peers[0].Ref != "local:wombat" {
		t.Fatalf("reverse request = %+v, %v", response, err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-peer.lifetime.Done():
	case <-ctx.Done():
		t.Fatal("a closed connection left its peer client alive")
	}
	if _, err := peer.client.Invoke(ctx, request); err == nil {
		t.Fatal("a closed connection still answered")
	}

	_, silent := dial(nil)
	if _, err := silent.client.Invoke(ctx, request); err == nil || ctx.Err() != nil {
		t.Fatalf("a hub that serves no reverse requests returned %v", err)
	}
}

// signingPeerOwner stands in for a dialing hub in the signed peer exchange.
// The signatures are fixed strings: the exchange's cryptography belongs to the
// hub, and what matters here is which requests the client sends.
type signingPeerOwner struct{ answeringPeerOwner }

func (signingPeerOwner) PeerPublicKey() string { return "dialing-key" }
func (signingPeerOwner) SignPeerChallenge(challenge, peerHubID, peerPublicKey, selfHubID string) string {
	return "dialing-proof"
}
func (signingPeerOwner) VerifyPeerProof(challenge, selfHubID, selfPublicKey, peerHubID, peerPublicKey, proof string) bool {
	return proof == "host-proof"
}

// A dialing hub names itself in identify, and the hub it dialed keeps that
// name on the connection, cleaned and bounded the way a dialing hub bounds
// the name it sends: the signed confirmation carries the name too, and a
// later identify from the same hub that omits it changes nothing.
func TestIdentifyStoresDialerHubName(t *testing.T) {
	for _, tc := range []struct {
		name, sent, stored string
	}{
		{"a name is kept as sent", "magic-kingdom", "magic-kingdom"},
		{"an oversized name is cut to the hub name bound", strings.Repeat("é", 200), strings.Repeat("é", appwire.HubNameRunes)},
		{"control characters are dropped", " At\x1b\ntic\x00 ", "Attic"},
		{"a name of only control characters records none", "\x01\x02", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			server := NewServer(ServerConfig{Features: appwire.FeatureSet{SessionTools: true}})
			var identifies []appwire.SessionToolsPeerParams
			HandleTyped(server.Router(), appwire.MethodHubSessionToolsIdentify, func(ctx context.Context, params appwire.SessionToolsPeerParams) (appwire.SessionToolsPeerResponse, error) {
				identifies = append(identifies, params)
				return appwire.SessionToolsPeerResponse{HubID: "hub-server", PeerKey: "host-key", Challenge: "host-challenge", Proof: "host-proof"}, IdentifySessionToolsPeer(ctx, params.HubID, params.HubName)
			})
			client := appwire.NewClient(dialRawAppWire(t, serveWebSocketHTTP(t, server)))
			t.Cleanup(func() { _ = client.Close() })
			client.SetSessionTools(appwire.SessionBinding{HubID: "hub-peer", BindingID: "hub-peer"}, &signingPeerOwner{})
			client.Start(ctx)
			if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
				t.Fatal(err)
			}
			if _, err := client.IdentifySessionToolsPeer(ctx, appwire.SessionToolsPeerParams{HubID: "hub-peer", HubName: tc.sent}); err != nil {
				t.Fatal(err)
			}
			peerCtx := context.WithValue(ctx, connectionContextKey{}, registeredConnection(t, server))
			if got := SessionToolsPeerName(peerCtx); got != tc.stored {
				t.Fatalf("after the signed exchange the peer name is %q, want %q", got, tc.stored)
			}
			if len(identifies) != 2 || identifies[1].Proof == "" || identifies[1].HubName != tc.sent {
				t.Fatalf("identify requests = %+v, want a signed confirmation that carries the name", identifies)
			}
			var confirmed appwire.SessionToolsPeerResponse
			if err := client.Request(ctx, appwire.MethodHubSessionToolsIdentify, appwire.SessionToolsPeerParams{HubID: "hub-peer"}, &confirmed); err != nil {
				t.Fatal(err)
			}
			if got := SessionToolsPeerName(peerCtx); got != tc.stored {
				t.Fatalf("an identify without a name changed the peer name to %q", got)
			}
		})
	}
}
