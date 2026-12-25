package hub

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// A session whose daemon speaks another protocol takes no message until that
// daemon is gone. However it goes, everyone who has the session or one of its
// delegates open is told to read again, and the read no longer reports the
// fence.
func TestReadersOfAFencedSessionAreToldWhenItsDaemonIsGone(t *testing.T) {
	const pid = 1001
	forceStop := func(t *testing.T, hub *httptest.Server, _ string, _ rendezvous.Entry, _ *atomic.Bool) {
		if err := dialHubRPCInitialized(t, hub).Request(t.Context(), appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: localAppRef(coldPreClearThreadID)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for name, end := range map[string]func(t *testing.T, hub *httptest.Server, runDir string, entry rendezvous.Entry, alive *atomic.Bool){
		"another client forces it to stop": forceStop,
		"its process dies": func(_ *testing.T, _ *httptest.Server, _ string, _ rendezvous.Entry, alive *atomic.Bool) {
			alive.Store(false)
		},
		"it exits": func(t *testing.T, _ *httptest.Server, runDir string, _ rendezvous.Entry, _ *atomic.Bool) {
			if err := rendezvous.Remove(runDir, pid); err != nil {
				t.Fatal(err)
			}
		},
		"a daemon of this version replaces it": func(t *testing.T, _ *httptest.Server, runDir string, entry rendezvous.Entry, _ *atomic.Bool) {
			if err := rendezvous.Remove(runDir, pid); err != nil {
				t.Fatal(err)
			}
			entry.PID, entry.Protocol = pid+1, appwire.ProtocolVersion
			writeRendezvous(t, runDir, entry)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, stateDir := clearedConversationFixture(t)
			delegate := buildUpgradeDelegate(t, stateDir, coldReplacementThreadID)
			if _, err := cfg.Past.Rebuild(); err != nil {
				t.Fatal(err)
			}
			conversation := localAppRef(coldPreClearThreadID)
			entry := rendezvous.Entry{
				PID: pid, SourceID: appwire.LocalSourceID, SessionID: coldReplacementThreadID, ThreadID: coldReplacementThreadID,
				WorkspaceRef: conversation, StateDir: stateDir, Protocol: "evener-appwire-v3", Endpoint: "ws://127.0.0.1:1/rpc", StartedAt: time.Now(),
			}
			cfg.RunDir = filepath.Join(t.TempDir(), "run")
			writeRendezvous(t, cfg.RunDir, entry)
			alive := &atomic.Bool{}
			alive.Store(true)
			cfg.Roster = hubcore.NewRoster(cfg.RunDir, forceStopProberFunc(func(e rendezvous.Entry) hubcore.ProbeResult {
				if e.Protocol != appwire.ProtocolVersion {
					return hubcore.ProbeResult{OK: true, SessionID: e.SessionID, Status: appwire.ThreadStatusRestartRequired, ProtocolMismatch: true}
				}
				return hubcore.ProbeResult{OK: true, SessionID: e.SessionID, Status: appwire.ThreadStatusIdle}
			})).SetProcessAlive(func(int) bool { return alive.Load() })
			cfg.ResumeLocks = hubcore.NewResumeLocks()
			var events []string
			cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				alive.Store(false)
				return &forceStopProcess{events: &events}, nil
			})
			cfg = testWebConfig(t, cfg)
			hub := httptest.NewServer(http.HandlerFunc(newHubAppServer(cfg, newHubSourceRegistry(cfg)).ServeWebSocket))
			t.Cleanup(hub.Close)
			cfg.Roster.Refresh()

			readers := map[string]struct {
				address       appwire.ThreadReadParams
				threadID, ref string
			}{
				"the conversation": {appwire.ThreadReadParams{Ref: conversation}, coldReplacementThreadID, conversation},
				"the session":      {appwire.ThreadReadParams{ThreadID: coldReplacementThreadID}, coldReplacementThreadID, localAppRef(coldReplacementThreadID)},
				"a delegate":       {appwire.ThreadReadParams{Ref: localAppRef(delegate)}, delegate, localAppRef(delegate)},
			}
			clients := map[string]*appwire.Client{}
			for reader, open := range readers {
				clients[reader] = dialHubRPCInitialized(t, hub)
				open.address.Subscribe = true
				read, err := clients[reader].ThreadRead(t.Context(), open.address)
				if err != nil {
					t.Fatalf("%s: %v", reader, err)
				}
				if read.Thread.Status.Type != appwire.ThreadStatusRestartRequired {
					t.Fatalf("%s: status = %q before the daemon is gone", reader, read.Thread.Status.Type)
				}
			}

			end(t, hub, cfg.RunDir, entry, alive)
			cfg.Roster.Refresh()
			for reader, open := range readers {
				awaitRelayResync(t, clients[reader].Notifications(), open.threadID, open.ref, 5*time.Second)
				// The fixture has no daemon to answer a live read.
				if name == "a daemon of this version replaces it" {
					continue
				}
				read, err := clients[reader].ThreadRead(t.Context(), open.address)
				if err != nil {
					t.Fatalf("%s: read after the resync: %v", reader, err)
				}
				if read.Thread.Status.Type == appwire.ThreadStatusRestartRequired {
					t.Errorf("%s: still fenced after the resync", reader)
				}
			}
		})
	}
}
