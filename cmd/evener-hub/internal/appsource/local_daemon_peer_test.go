package appsource

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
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

func TestLocalDaemonSourceRefusesNonLoopbackEndpointBeforeDial(t *testing.T) {
	entry := peerTestEntry("ws://192.0.2.1:9999/rpc")
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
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
	var initErr DaemonInitializeError
	if !errors.As(err, &initErr) {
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
	var initErr DaemonInitializeError
	if !errors.As(err, &initErr) {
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
	}
	for _, tc := range cases {
		if got := loopbackDaemonEndpoint(tc.endpoint); got != tc.want {
			t.Errorf("loopbackDaemonEndpoint(%q) = %v, want %v", tc.endpoint, got, tc.want)
		}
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
	source.identifyEntry = func(rendezvous.Entry) daemonprocess.Identity {
		return daemonprocess.IdentityOwner
	}
	var dialed bool
	var header http.Header
	source.dial = peerTestDial(&dialed, &header)

	err := callPeerTestEntry(source, entry)
	if !errors.Is(err, errPeerTestDial) {
		t.Fatalf("error = %T (%v), want the dial result", err, err)
	}
	if !dialed {
		t.Fatal("verified owner was not dialed")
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
	var initErr DaemonInitializeError
	if !errors.As(err, &initErr) {
		t.Fatalf("error = %T (%v), want DaemonInitializeError", err, err)
	}
}

func TestLocalDaemonSourceDialsLoopbackEntryWithCredential(t *testing.T) {
	// A legacy entry without process identity fields keeps the roster's
	// liveness-only route; the loopback credential path must still work.
	entry := peerTestEntry("ws://127.0.0.1:1/rpc")
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	var dialed bool
	var header http.Header
	source.dial = peerTestDial(&dialed, &header)

	err := callPeerTestEntry(source, entry)
	if !errors.Is(err, errPeerTestDial) {
		t.Fatalf("error = %T (%v), want the dial result", err, err)
	}
	if !dialed {
		t.Fatal("loopback entry was not dialed")
	}
	if got := header.Get("Authorization"); got != "Bearer hub-token" {
		t.Fatalf("Authorization = %q, want the roster credential", got)
	}
}
