package appsource

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

var errPeerTestDial = errors.New("peer test dial reached")

func peerTestEntry(endpoint string) rendezvous.Entry {
	return rendezvous.Entry{
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  endpoint,
		SourceID:  "local",
		ThreadID:  "thread-1",
		SessionID: "thread-1",
		HubToken:  "hub-token",
	}
}

func peerTestDial(dialed *bool, header *http.Header) appwireDialFunc {
	return func(_ context.Context, _ string, _ *http.Client, h http.Header) (appwire.Transport, error) {
		*dialed = true
		*header = h.Clone()
		return nil, errPeerTestDial
	}
}

func callPeerTestEntry(source *LocalDaemonSource, entry rendezvous.Entry) error {
	return source.withClientCallMapper(context.Background(), entry,
		func(context.Context, *appwire.Client) error { return nil },
		func(err error) error { return err })
}

// Tests in this package script daemon transports, so they must not depend on
// the host's process table. Identity-specific tests below opt back into the
// real daemonprocess.IdentifyDial classifier.
func useRealPeerIdentity(source *LocalDaemonSource) {
	source.identifyEntry = daemonprocess.IdentifyDial
}

func TestMain(m *testing.M) {
	code := m.Run()
	hubtest.StopPeerChild()
	os.Exit(code)
}

// withTestPeerIdentity gives a synthetic entry a real process identity: the
// test binary's helper child holds the entry's exact session livelock and the
// entry names that child, so the production dial verifier runs unchanged.
func withTestPeerIdentity(entry rendezvous.Entry) rendezvous.Entry {
	return hubtest.WithPeerIdentity(entry)
}

// withTestPeerIdentityForSession is withTestPeerIdentity for a fixture whose
// roster resolves a different session than the entry names: the child holds
// that resolved session's livelock while the entry keeps its own fields.
func withTestPeerIdentityForSession(entry rendezvous.Entry, sessionID string) rendezvous.Entry {
	entry = withTestPeerIdentity(entry)
	hubtest.PeerIdentity(entry.StateDir, sessionID)
	return entry
}

func TestLocalDaemonSourceRefusesNonLoopbackEndpointBeforeDial(t *testing.T) {
	entry := withTestPeerIdentity(peerTestEntry("ws://192.0.2.1:9999/rpc"))
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	source.identifyEntry = func(rendezvous.Entry) daemonprocess.Identity { return daemonprocess.IdentityOwner }
	var dialed bool
	var header http.Header
	source.dial = peerTestDial(&dialed, &header)

	err := callPeerTestEntry(source, entry)
	if err == nil {
		t.Fatal("non-loopback endpoint was accepted")
	}
	if dialed {
		t.Fatal("non-loopback endpoint was dialed, delivering the roster credential")
	}
	if _, ok := errors.AsType[DaemonInitializeError](err); !ok {
		t.Fatalf("error = %T (%v), want DaemonInitializeError", err, err)
	}
}

func TestLocalDaemonSourceRefusesPeerThatIsNotEntryProcess(t *testing.T) {
	entry := peerTestEntry("ws://127.0.0.1:1/rpc")
	// The test process is alive but is not the daemon this entry names.
	entry.PID = os.Getpid()
	entry.StartedAt = time.Now().Add(-time.Minute)
	entry.StateDir = t.TempDir()
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	useRealPeerIdentity(source)
	var dialed bool
	var header http.Header
	source.dial = peerTestDial(&dialed, &header)

	err := callPeerTestEntry(source, entry)
	if err == nil {
		t.Fatal("peer that is not the entry's process was accepted")
	}
	if dialed {
		t.Fatal("unverified peer was dialed, delivering the roster credential")
	}
	if _, ok := errors.AsType[DaemonInitializeError](err); !ok {
		t.Fatalf("error = %T (%v), want DaemonInitializeError", err, err)
	}
}

func TestLoopbackDaemonEndpoint(t *testing.T) {
	cases := []struct {
		endpoint string
		want     bool
	}{
		{"ws://127.0.0.1:1234/rpc", true},
		{"ws://127.1.2.3:1234/rpc", true},
		{"ws://[::1]:1234/rpc", true},
		{"ws://localhost:1234/rpc", true},
		{"wss://LOCALHOST:1234/rpc", true},
		{"http://127.0.0.1:1234/rpc", true},
		{"ws://192.0.2.1:1234/rpc", false},
		{"ws://10.0.0.1:1234/rpc", false},
		{"ws://example.com:1234/rpc", false},
		{"", false},
		{"ws://0.0.0.0:1234/rpc", true},
		{"ws://[::]:1234/rpc", true},
		{"ws://0.0.0.0/rpc", false},
		{"ws://[::]/rpc", false},
	}
	for _, tc := range cases {
		if got := loopbackDaemonEndpoint(tc.endpoint); got != tc.want {
			t.Errorf("loopbackDaemonEndpoint(%q) = %v, want %v", tc.endpoint, got, tc.want)
		}
	}
}

func TestLocalDaemonSourceDialsLegacyWildcardEndpoint(t *testing.T) {
	hostSeen := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hostSeen <- r.Host
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.CloseNow()
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	authority := fmt.Sprintf("0.0.0.0:%d", port)
	entry := withTestPeerIdentity(peerTestEntry("ws://" + authority + "/rpc"))
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, server.Client())

	dialSeen := make(chan string, 1)
	trace := &httptrace.ClientTrace{
		ConnectStart: func(_, addr string) { dialSeen <- addr },
	}
	ctx := httptrace.WithClientTrace(t.Context(), trace)
	transport, err := source.dialDaemon(ctx, entry)
	if err != nil {
		t.Fatalf("legacy wildcard dial failed: %v", err)
	}
	defer transport.Close()

	select {
	case got := <-dialSeen:
		if want := fmt.Sprintf("127.0.0.1:%d", port); got != want {
			t.Fatalf("dialed %q, want numeric loopback %q", got, want)
		}
	default:
		t.Fatal("legacy wildcard endpoint was not dialed")
	}
	select {
	case got := <-hostSeen:
		if got != authority {
			t.Fatalf("Host = %q, want original wildcard authority %q", got, authority)
		}
	default:
		t.Fatal("legacy wildcard endpoint did not reach the listener")
	}
}

func TestLocalDaemonSourceDialsVerifiedOwner(t *testing.T) {
	entry := peerTestEntry("ws://127.0.0.1:1/rpc")
	entry.PID = 4242
	entry.StartedAt = time.Now().Add(-time.Minute)
	entry.StateDir = t.TempDir()
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	var calls []string
	source.identifyEntry = func(rendezvous.Entry) daemonprocess.Identity {
		calls = append(calls, "verify")
		return daemonprocess.IdentityOwner
	}
	var dialed bool
	var header http.Header
	dial := peerTestDial(&dialed, &header)
	source.dial = func(ctx context.Context, endpoint string, client *http.Client, h http.Header) (appwire.Transport, error) {
		calls = append(calls, "dial")
		return dial(ctx, endpoint, client, h)
	}

	err := callPeerTestEntry(source, entry)
	if !errors.Is(err, errPeerTestDial) {
		t.Fatalf("error = %T (%v), want the dial result", err, err)
	}
	if !dialed {
		t.Fatal("verified owner was not dialed")
	}
	if got := strings.Join(calls, ","); got != "verify,dial" {
		t.Fatalf("call order = %q, want verification before dial", got)
	}
	if got := header.Get("Authorization"); got != "Bearer hub-token" {
		t.Fatalf("Authorization = %q, want the roster credential", got)
	}
}

func TestLocalDaemonSourceVerifiesAliasAgainstOwnerInstance(t *testing.T) {
	entry := peerTestEntry("ws://127.0.0.1:1/rpc")
	entry.InstanceID = "root-session"
	entry.SessionID = "child-session"
	entry.ThreadID = "child-session"
	entry.PID = 4242
	entry.StartedAt = time.Now().Add(-time.Minute)
	entry.StateDir = t.TempDir()
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	var verified rendezvous.Entry
	source.identifyEntry = func(entry rendezvous.Entry) daemonprocess.Identity {
		verified = entry
		return daemonprocess.IdentityOwner
	}
	var dialed bool
	var header http.Header
	source.dial = peerTestDial(&dialed, &header)

	if err := callPeerTestEntry(source, entry); !errors.Is(err, errPeerTestDial) {
		t.Fatalf("error = %T (%v), want the dial result", err, err)
	}
	if !dialed {
		t.Fatal("verified alias was not dialed")
	}
	if verified.SessionID != "root-session" || verified.ThreadID != "root-session" {
		t.Fatalf("verified identity = %q/%q, want the root instance", verified.SessionID, verified.ThreadID)
	}
}

func TestLocalDaemonRendezvousEntryAliasFallsBackToOwnerInstance(t *testing.T) {
	item := LocalDaemonEntry{
		Entry:          rendezvous.Entry{SessionID: "root-session"},
		SessionID:      "child-session",
		OwnerSessionID: "root-session",
		ReadOnlyAlias:  true,
	}
	if got := localDaemonRendezvousEntry(item).InstanceID; got != "root-session" {
		t.Fatalf("alias InstanceID = %q, want the owner session", got)
	}
}

func TestLocalDaemonSourceRefusesUnverifiableProcessIdentity(t *testing.T) {
	entry := peerTestEntry("ws://127.0.0.1:1/rpc")
	entry.PID = 4242
	entry.StartedAt = time.Now().Add(-time.Minute)
	entry.StateDir = t.TempDir()
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	source.identifyEntry = func(rendezvous.Entry) daemonprocess.Identity {
		return daemonprocess.IdentityUnknown
	}
	var dialed bool
	var header http.Header
	source.dial = peerTestDial(&dialed, &header)

	err := callPeerTestEntry(source, entry)
	if err == nil {
		t.Fatal("unverifiable process identity was accepted")
	}
	if dialed {
		t.Fatal("unverifiable peer was dialed, delivering the roster credential")
	}
	if _, ok := errors.AsType[DaemonInitializeError](err); !ok {
		t.Fatalf("error = %T (%v), want DaemonInitializeError", err, err)
	}
}

func TestLocalDaemonSourceRefusesMissingIdentityMetadata(t *testing.T) {
	// An entry without process identity metadata cannot be verified, so it
	// must be refused before the credential leaves the hub.
	entry := peerTestEntry("ws://127.0.0.1:1/rpc")
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	useRealPeerIdentity(source)
	var dialed bool
	var header http.Header
	source.dial = peerTestDial(&dialed, &header)

	err := callPeerTestEntry(source, entry)
	if err == nil {
		t.Fatal("entry without identity metadata was accepted")
	}
	if dialed {
		t.Fatal("unverifiable entry was dialed, delivering the roster credential")
	}
	if _, ok := errors.AsType[DaemonInitializeError](err); !ok {
		t.Fatalf("error = %T (%v), want DaemonInitializeError", err, err)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T (%v), want appwire.WireError", err, err)
	}
	if data, ok := wire.Data.(appwire.ErrorData); ok && data.RetryDisposition == appwire.RetryDispositionAutomatic {
		t.Fatal("missing identity metadata must not be retried automatically")
	}
}

func TestLocalDaemonSourceRefusesMissingMetadataBeforeVerifier(t *testing.T) {
	entry := peerTestEntry("ws://127.0.0.1:1/rpc")
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	verifierCalled := false
	source.identifyEntry = func(rendezvous.Entry) daemonprocess.Identity {
		verifierCalled = true
		return daemonprocess.IdentityOwner
	}
	var dialed bool
	var header http.Header
	source.dial = peerTestDial(&dialed, &header)

	err := callPeerTestEntry(source, entry)
	if err == nil {
		t.Fatal("entry without identity metadata was accepted")
	}
	if dialed {
		t.Fatal("unverifiable entry was dialed, delivering the roster credential")
	}
	if verifierCalled {
		t.Fatal("identity verifier was consulted before the metadata refusal")
	}
}
