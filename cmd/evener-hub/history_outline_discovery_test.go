package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

// A subscribed outline read that only the roster refresh can route is answered
// by the live owner it discovered: that owner's refusal reaches the client, and
// saved history answers only when there is no owner to reach. A read without a
// subscription takes saved history over the owner's transient error.
func TestDiscoveredOwnerRefusalIsNotAnsweredFromSavedHistory(t *testing.T) {
	// Not parallel: replaces the shared roster refresh.
	outline := appwire.FeatureSet{HistoryOutlineV1: true}
	for _, test := range []struct {
		name     string
		features appwire.FeatureSet
		answer   error
		// absent: the refresh finds no daemon for the session.
		absent bool
		// detached: the read asks for no subscription.
		detached bool
		// want is the refusal the client must receive; empty means saved history.
		want appwire.ErrorInfo
	}{
		{name: "owner lacks the outline view", want: appwire.ErrorOutlineUnsupported},
		{name: "owner is rebuilding its index", features: outline, answer: appwire.TranscriptIndexRebuilding(), want: appwire.ErrorTranscriptIndexRebuilding},
		{name: "owner no longer serves the session", features: outline, answer: appwire.SessionUnavailable("fixture")},
		{name: "there is no owner", absent: true},
		{name: "detached read, owner lacks the outline view", detached: true, want: appwire.ErrorOutlineUnsupported},
		{name: "detached read, owner is rebuilding its index", features: outline, answer: appwire.TranscriptIndexRebuilding(), detached: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, saved, _ := seedIndexedPastSession(t,
				execution("turn", schema.NewTurn(schema.TurnUserInput, llm.User("saved"))),
				completedExecution("turn"),
			)
			id := saved.Row().ID
			ref := "local:" + id
			daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local", Features: test.features})
			appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				return appwire.ThreadReadResponse{}, test.answer
			})
			upstream := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
			t.Cleanup(upstream.Close)
			entry := rendezvous.Entry{
				SourceID: "local", ThreadID: id, SessionID: id, WorkspaceRef: ref,
				Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion,
			}
			var discovered atomic.Bool
			sources := appsource.NewRegistry()
			sources.Add(appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
				if !discovered.Load() {
					return nil
				}
				return []appsource.LocalDaemonEntry{{Entry: entry}}
			}, http.DefaultClient))
			cfg.Roster = hubcore.NewRosterWithEntries()
			wantAttempts := int32(1)
			if !test.absent {
				cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{Entry: entry, SessionID: id})
				wantAttempts = 2
			}
			var attempts atomic.Int32
			cfg.RelayHooks.BeforeReadThread = func() { attempts.Add(1) }
			previous := hubRosterRefresh
			hubRosterRefresh = func(context.Context, *hubcore.Roster) error {
				// Only recovery from the failed first read discovers the owner.
				if !test.absent && attempts.Load() > 0 {
					discovered.Store(true)
				}
				return nil
			}
			t.Cleanup(func() { hubRosterRefresh = previous })
			client := dialHubClientForConfig(t, cfg, sources)

			response, err := client.ThreadHistoryRead(t.Context(), appwire.ThreadReadParams{
				Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline, Subscribe: !test.detached,
			})
			if got := attempts.Load(); got != wantAttempts {
				t.Fatalf("live read attempts = %d, want %d: the unrouted read, and a retry once an owner is found", got, wantAttempts)
			}
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if response.ServedFrom != "saved-index" || len(response.Thread.Turns) == 0 {
					t.Fatalf("unreachable owner answered from %q with %d turns, want saved history", response.ServedFrom, len(response.Thread.Turns))
				}
				return
			}
			wire, ok := wireErrorFromError(err)
			if !ok || !wireErrorInfoIs(wire.Data, test.want) {
				t.Fatalf("read answered from %q with error %v, want %s", response.ServedFrom, err, test.want)
			}
		})
	}
}
