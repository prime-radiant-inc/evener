package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// observationDaemonStackConfig holds the inputs to newObservationDaemonStack
// that differ between tests. The optional callbacks let a test supply its own
// daemon setup, entry list, or source wrapper around the shared stack.
type observationDaemonStackConfig struct {
	daemonConfig   daemonserver.ServerConfig
	ref            string
	instance       string
	transcriptPath string
	bootGeneration string
	recordedLength int64

	beforeIdentity func(*daemonserver.Server)
	entries        func(rendezvous.Entry) []appsource.LocalDaemonEntry
	wrapSource     func(*daemonserver.Server, *appsource.LocalDaemonSource) appsource.Source
}

// observationDaemonStack is the real daemon half of an observation test: the
// daemon, the upstream WebSocket server that serves it, its rendezvous entry,
// the local daemon source that lists the manager entry, the registry holding
// that source, and the hub web configuration.
type observationDaemonStack struct {
	daemon   *daemonserver.Server
	upstream *httptest.Server
	entry    rendezvous.Entry
	source   *appsource.LocalDaemonSource
	sources  *appsource.Registry
	cfg      hubcore.WebConfig
}

// newObservationDaemonStack builds the daemon side of an observation test. It
// starts a daemon with cfg.daemonConfig, prepares and replaces its app identity
// for cfg.ref and cfg.instance with cfg.bootGeneration and cfg.recordedLength,
// serves the daemon over a fresh WebSocket server, and registers a local daemon
// source listing its manager entry in a new registry. The daemon and its
// upstream server close when the test ends.
func newObservationDaemonStack(t *testing.T, cfg observationDaemonStackConfig) *observationDaemonStack {
	t.Helper()
	daemon := daemonserver.NewServer(cfg.daemonConfig)
	t.Cleanup(daemon.Close)
	if cfg.beforeIdentity != nil {
		cfg.beforeIdentity(daemon)
	}
	identity, err := daemonserver.PrepareAppIdentityForRef("local", cfg.instance, cfg.ref, cfg.transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration(cfg.bootGeneration).WithRecordedLength(cfg.recordedLength), nil)
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: cfg.instance, SessionID: cfg.instance, WorkspaceRef: cfg.ref, InstanceID: cfg.instance, HubToken: "test-token"}
	listEntries := cfg.entries
	if listEntries == nil {
		listEntries = func(rendezvous.Entry) []appsource.LocalDaemonEntry {
			return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: cfg.instance, Manager: true}}
		}
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return listEntries(entry)
	}, upstream.Client())
	var registered appsource.Source = source
	if cfg.wrapSource != nil {
		registered = cfg.wrapSource(daemon, source)
	}
	sources := appsource.NewRegistry()
	sources.Add(registered)
	webConfig := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	return &observationDaemonStack{
		daemon:   daemon,
		upstream: upstream,
		entry:    entry,
		source:   source,
		sources:  sources,
		cfg:      webConfig,
	}
}
