package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/rendezvous"
)

// listingProber answers every probe with the children that the daemon serves.
type listingProber struct {
	session string
	serves  atomic.Pointer[[]string]
	fenced  atomic.Bool
	probes  atomic.Int32
}

func (p *listingProber) Probe(rendezvous.Entry) hubcore.ProbeResult {
	p.probes.Add(1)
	status := appwire.ThreadStatusActive
	if p.fenced.Load() {
		status = appwire.ThreadStatusRestartRequired
	}
	return hubcore.ProbeResult{OK: true, SessionID: p.session, Status: status, RunningSubagentIDs: *p.serves.Load(), SubagentsListed: true}
}

// A resumed daemon loads a resting delegate only when there is work for it. A
// client that has the delegate open reads saved history until then, so it is
// told to read again when the daemon serves the delegate, not before, and once.
func TestReadersOfADelegateHearThatADaemonServesIt(t *testing.T) {
	const (
		session  = "0324xDAOrBlzzevXqwIzP1"
		helper   = "0324xDB9q0bfRL3ndarAo3"
		nested   = "0324xDB5wKYMd0d2CTYrSN"
		stranger = "0324xDeZsy6RQa00lTmWPm"
		unread   = "0324xDISRLt1ZN8vd6X3qG"
	)
	server := appserver.NewServer(appserver.ServerConfig{})
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	const open = "test/open"
	appserver.HandleTyped(server.Router(), open, func(ctx context.Context, ref string) (struct{}, error) {
		return struct{}{}, appserver.SubscribeWithAdmission(ctx, ref, false)
	})
	web := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(web.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	transport, err := appwire.DialWebSocket(ctx, "ws"+strings.TrimPrefix(web.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(ctx)
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{helper, nested, stranger} {
		if err := client.Request(ctx, open, localAppRef(id), nil); err != nil {
			t.Fatal(err)
		}
	}
	const last = "test/last"
	told := func() []string {
		t.Helper()
		server.BroadcastAll(last, struct{}{})
		var ids []string
		for {
			select {
			case <-ctx.Done():
				t.Fatal("the connection delivered nothing more")
			case n := <-client.Notifications():
				if n.Method == last {
					slices.Sort(ids)
					return ids
				}
				if n.Method != appwire.NotifyEvenerThreadResync {
					continue
				}
				var params appwire.ThreadResyncParams
				if err := json.Unmarshal(n.Params, &params); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, params.ThreadID)
			}
		}
	}

	prober := &listingProber{session: session}
	prober.serves.Store(&[]string{})
	roster := hubcore.NewRoster(t.TempDir(), prober)
	relay := newHubRelay(server, hubcore.WebConfig{Roster: roster}, nil)
	served := make(chan struct{}, 8)
	roster.SetOnSubagentsServed(func(childIDs []string) {
		relay.resyncDelegates(childIDs)
		served <- struct{}{}
	})
	entry := rendezvous.Entry{PID: 4711, SessionID: session, ThreadID: session, Endpoint: "ws://127.0.0.1:1", Protocol: appwire.ProtocolVersion}
	root := appwire.Thread{ID: session, SessionID: session, Evener: appwire.EvenerThread{Ref: localAppRef(session)}}

	spawned := root
	spawned.Evener.Diagnostics = &appwire.EvenerDiagnostics{Delegates: []appwire.EvenerDelegateInfo{{ChildSessionID: helper, Lifecycle: string(appwire.DelegatePhaseIdle)}}}
	if _, err := roster.ReadSpawnedThread(ctx, entry, func(context.Context) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: spawned}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if ids := told(); len(ids) != 0 {
		t.Fatalf("told to read %v again while the daemon served none of them", ids)
	}

	// The parent announces that the delegate works.
	prober.serves.Store(&[]string{nested, helper})
	handle := &hubRelayHandle{ctx: ctx}
	announce := func(childID string) {
		t.Helper()
		params, err := json.Marshal(appwire.EvenerDelegateParams{ThreadID: session, Ref: localAppRef(session), Delegate: appwire.EvenerDelegateInfo{ChildSessionID: childID, Lifecycle: string(appwire.DelegatePhaseRunning)}})
		if err != nil {
			t.Fatal(err)
		}
		relay.wakeNavigation(handle, root, nil, appwire.Notification{Method: appwire.NotifyEvenerDelegateUpdated, Params: params})
	}
	announce(unread)
	if handle.navigationWake != nil {
		t.Fatal("a delegate that nobody has open caused a probe")
	}
	announce(helper)
	select {
	case <-served:
	case <-ctx.Done():
		t.Fatal("nobody asked the daemon which delegates it serves")
	}
	want := []string{helper, nested}
	slices.Sort(want)
	if ids := told(); !slices.Equal(ids, want) {
		t.Fatalf("told to read again: %v, want %v", ids, want)
	}

	// From here on the daemon's own frames reach the readers.
	probes := prober.probes.Load()
	announce(helper)
	if n := len(handle.navigationWake); n != 0 || prober.probes.Load() != probes {
		t.Fatal("a delegate that is served already caused another probe")
	}
	if err := roster.RefreshEntry(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if ids := told(); len(ids) != 0 {
		t.Fatalf("told to read %v again a second time", ids)
	}
}

// A client can ask for a delegate just before a daemon lists it, and subscribe
// just after. It then hears of the listing with its answer, and a daemon that it
// knew of already makes no read ask for another.
func TestAReaderThatSubscribesBehindTheListingHearsOfIt(t *testing.T) {
	const (
		session = "0324xDAOrBlzzevXqwIzP1"
		helper  = "0324xDB9q0bfRL3ndarAo3"
	)
	projects := t.TempDir()
	stateDir := filepath.Join(projects, "project-0123456789")
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: helper, ParentSessionID: session, CreatedAt: time.Unix(1, 0), UpdatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(schema.SessionsDir(stateDir), helper+schema.SessionTranscriptSuffix)
	saved, err := transcript.NewWriterNoSync(path, transcript.Header{SessionID: helper, CreatedAt: time.Unix(1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if err := saved.Close(); err != nil {
		t.Fatal(err)
	}
	index, err := transcriptindex.Open(path, transcriptindex.DirFor(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	past := hubcore.NewPastIndex(filepath.Join(projects, "*"))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	run := t.TempDir()
	entry := rendezvous.Entry{PID: os.Getpid(), SessionID: session, ThreadID: session, StateDir: stateDir, Endpoint: "ws://127.0.0.1:1", Protocol: appwire.ProtocolVersion}
	if _, err := rendezvous.Write(run, entry); err != nil {
		t.Fatal(err)
	}
	prober := &listingProber{session: session}
	prober.serves.Store(&[]string{})
	roster := hubcore.NewRoster(run, prober)
	// A resumed daemon names its resting delegates before it serves them.
	resumed := appwire.Thread{ID: session, SessionID: session, Evener: appwire.EvenerThread{Ref: localAppRef(session)}}
	resumed.Evener.Diagnostics = &appwire.EvenerDiagnostics{Delegates: []appwire.EvenerDelegateInfo{{ChildSessionID: helper, Lifecycle: string(appwire.DelegatePhaseIdle)}}}
	if _, err := roster.ReadSpawnedThread(context.Background(), entry, func(context.Context) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: resumed}, nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{Roster: roster, Past: past}
	server := newHubAppServer(cfg, newHubSourceRegistry(cfg))
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	server.SetBeforeSubscriptionGate(func() {
		prober.serves.Store(&[]string{helper})
		roster.Refresh()
	})
	web := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(web.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	transport, err := appwire.DialWebSocket(ctx, "ws"+strings.TrimPrefix(web.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(ctx)
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	const last = "test/last"
	toldBy := func(read func() error) int {
		t.Helper()
		if err := read(); err != nil {
			t.Fatal(err)
		}
		server.BroadcastAll(last, struct{}{})
		told := 0
		for {
			select {
			case <-ctx.Done():
				t.Fatal("the connection delivered nothing more")
			case n := <-client.Notifications():
				switch n.Method {
				case last:
					return told
				case appwire.NotifyEvenerThreadResync:
					told++
				}
			}
		}
	}
	read := func() error {
		var answer appwire.ThreadReadResponse
		return client.Request(ctx, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: localAppRef(helper), IncludeTurns: true, Subscribe: true}, &answer)
	}
	if told := toldBy(read); told != 1 {
		t.Fatalf("told to read again %d times, want once", told)
	}
	// A daemon that needs a restart leaves its delegates to saved history.
	prober.fenced.Store(true)
	roster.Refresh()
	if told := toldBy(read); told != 0 {
		t.Fatalf("told to read again %d times by a daemon that was known", told)
	}
}
