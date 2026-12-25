package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// meteredSession answers the daemon's samples of a session whose context use
// the test moves. The samples no event of the test asks for stay unanswered.
type meteredSession struct {
	daemonserver.ThreadEnvelopeSource
	used int
}

func (s *meteredSession) ContextStatus() (daemonserver.ContextMetrics, float64) {
	return daemonserver.ContextMetrics{Used: s.used, Window: 1000}, float64(s.used) / 1000
}

func (*meteredSession) WorkMetrics() (int64, *appwire.EvenerUsage, int64) { return 0, nil, 0 }

func (*meteredSession) SessionMeta() schema.SessionMeta { return schema.SessionMeta{} }

// A watcher of a session's status hears its transitions. The daemon's repeat of
// a resting status, which carries figures that moved with no turn running, is
// not one.
func TestStatusWatchIgnoresARestingStatusRepeatedForItsFigures(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const ref, instance = "local:manager-workspace", "manager-instance"
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	defer daemon.Close()
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instance, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("7@manager"), nil)
	session := &meteredSession{used: 100}
	daemon.SetThreadEnvelopeSource(session)
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: instance, SessionID: instance, WorkspaceRef: ref, InstanceID: instance, HubToken: "test-token"}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: instance, Manager: true}}
	}, upstream.Client())
	configureObservationTargetSessionTools(daemon, source)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, owner.Read)
	binding := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: ref, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
	updates, err := binding.Watch(ctx, appwire.SessionWatchRequest{Ref: ref, Events: []string{"status"}})
	if err != nil {
		t.Fatal(err)
	}
	next := func() appwire.SessionWatchUpdate {
		t.Helper()
		select {
		case update, open := <-updates:
			if !open {
				t.Fatal("the watch ended")
			}
			return update
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return appwire.SessionWatchUpdate{}
	}
	if initial := next(); initial.Snapshot == nil {
		t.Fatalf("initial = %+v, want a snapshot", initial)
	}

	daemon.SetProcessingTurn("t_one")
	session.used = 200
	daemon.SetProcessing(false)
	session.used = 50
	daemonserver.BridgeEvent(daemon, events.SessionEvent{Kind: events.EventContextCompaction, SessionID: instance, Data: events.ContextCompactionData{}}, nil)
	daemon.SetProcessingTurn("t_two")

	for _, want := range []string{appwire.ThreadStatusActive, appwire.ThreadStatusIdle, appwire.ThreadStatusActive} {
		update := next()
		var status appwire.ThreadStatusChangedParams
		if update.Event != "status" || update.Notification == nil {
			t.Fatalf("update = %+v, want a status", update)
		}
		if err := json.Unmarshal(update.Notification.Params, &status); err != nil {
			t.Fatal(err)
		}
		if status.Status.Type != want {
			t.Fatalf("the watcher heard %q, want %q", status.Status.Type, want)
		}
	}
}
