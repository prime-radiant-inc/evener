package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
)

type navigationRelaySource struct {
	*relayBroadcastSource
	current    appwire.Thread
	duringRead func()
}

func (s *navigationRelaySource) ReadThreadMetadata(_ context.Context, ref string) (appwire.ThreadReadResponse, error) {
	if ref != s.current.Evener.Ref {
		return appwire.ThreadReadResponse{}, appwire.InvalidParams(ref)
	}
	if s.duringRead != nil {
		s.duringRead()
	}
	return appwire.ThreadReadResponse{Thread: s.current}, nil
}

func TestRemoteStatusRefreshObeysListAndOwnerOrder(t *testing.T) {
	thread := appwire.Thread{ID: "root", Source: "west", Name: "catalog", Evener: appwire.EvenerThread{Ref: "west:root", InstanceID: "first", AskPending: true}}
	source := &navigationRelaySource{relayBroadcastSource: &relayBroadcastSource{id: thread.Source}, current: thread}
	sources := appsource.NewRegistry()
	sources.Add(source)
	cache := &hubcore.RemoteThreadCache{}
	cache.RegisterSource(thread.Source)
	cache.RegisterSource("east")
	rows := []appwire.Thread{thread}
	store := func(complete bool) {
		cache.Store(hubcore.RemoteThreadSnapshot{Threads: rows, Sources: map[string]hubcore.RemoteSourceSnapshot{
			thread.Source: {Threads: rows, Complete: complete},
			"east":        {Complete: !complete},
		}}, nil)
	}
	store(true)
	refresh := func() { cache.RefreshStatus(t.Context(), sources, source, thread.Evener.Ref, thread.ID) }
	source.current.Name = ""
	source.current.Evener.AskPending = false
	source.current.Status = appwire.ThreadStatus{Type: appwire.ThreadStatusActive, ActiveFlags: []string{appwire.ThreadActiveFlagWaitingOnApproval}}
	source.current.Evener.ActiveTurnID = "answer"
	source.duringRead = cache.BeginWalk
	refresh()
	source.duringRead = nil
	gen := cache.Generation()
	store(true) // The overlapping list was sampled before the answer.
	if !rows[0].Evener.AskPending {
		t.Fatal("publishing a list mutated the caller's rows")
	}
	cache.BeginWalk()
	refresh()
	store(true)
	if cache.Generation() != gen {
		t.Fatal("overlapping list or duplicate status republished the row")
	}
	cache.BeginWalk()
	store(false) // Retained list while the host is unavailable.
	snapshot := cache.Snapshot()
	for _, row := range []appwire.Thread{snapshot.Threads[0], snapshot.Sources[thread.Source].Threads[0]} {
		facts := hubcore.ProbeResultFromThread(row)
		if row.Name != thread.Name || facts.PendingAsk || !facts.PendingEscalation || facts.ActiveTurnID != "answer" {
			t.Fatalf("wrong attention or catalog facts after answer: %+v", row)
		}
	}
	cache.BeginWalk()
	store(true) // A new complete read reports another question.
	if !cache.Get()[0].Evener.AskPending {
		t.Fatal("a fresh question was masked by an earlier answer")
	}
	source.current.Evener.InstanceID = "other"
	refresh()
	if !cache.Get()[0].Evener.AskPending {
		t.Fatal("a different daemon instance cleared the question")
	}
	source.current.Evener.InstanceID = thread.Evener.InstanceID
	source.duringRead = func() {
		cache.BeginWalk()
		store(true)
	}
	refresh()
	if !cache.Get()[0].Evener.AskPending {
		t.Fatal("late answer overrode a newer complete list")
	}
	store(false)
	changes := 0
	cache.SetOnChange(func() { changes++ })
	source.duringRead = func() {
		cache.BeginWalk()
		store(false) // A failed walk only repeats the last good list.
	}
	refresh()
	if changes != 1 || cache.Get()[0].Evener.AskPending {
		t.Fatalf("answer lost to retained list: changes=%d pending=%t", changes, cache.Get()[0].Evener.AskPending)
	}
	source.duringRead = func() {
		cache.RemoveSource(thread.Source)
		cache.RegisterSource(thread.Source)
		store(true)
	}
	refresh()
	if !cache.Get()[0].Evener.AskPending {
		t.Fatal("late answer crossed host registration")
	}
	source.duringRead = nil
	refresh()
	cache.RegisterSource(thread.Source)
	store(false)
	if !cache.Get()[0].Evener.AskPending {
		t.Fatal("retained answer crossed replacement registration")
	}
}

func TestRelayedStatusRefreshSkipsStreamingAllocations(t *testing.T) {
	r := &hubRelay{}
	handle := &hubRelayHandle{ctx: t.Context()}
	thread := appwire.Thread{ID: "root", Evener: appwire.EvenerThread{Ref: "local:root"}}
	delta := appwire.Notification{Method: appwire.NotifyOverlayDelta}
	if n := testing.AllocsPerRun(100, func() { r.wakeNavigation(handle, thread, nil, delta) }); n != 0 {
		t.Fatalf("navigation allocated %v times per streaming delta", n)
	}
}

func TestRelayedStatusRefreshOnlyWakesForItsOwnRoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		thread := appwire.Thread{ID: "root", Source: "west", Evener: appwire.EvenerThread{Ref: "west:root", AskPending: true}}
		source := &navigationRelaySource{relayBroadcastSource: &relayBroadcastSource{id: thread.Source}, current: thread}
		cache := &hubcore.RemoteThreadCache{}
		cache.RegisterSource(thread.Source)
		list := func(row appwire.Thread) {
			rows := []appwire.Thread{row}
			cache.BeginWalk()
			cache.Store(hubcore.RemoteThreadSnapshot{Threads: rows, Sources: map[string]hubcore.RemoteSourceSnapshot{thread.Source: {Threads: rows, Complete: true}}}, nil)
		}
		list(thread)
		r := &hubRelay{cfg: hubcore.WebConfig{RemoteThreadCache: cache}, sources: appsource.NewRegistry()}
		r.sources.Add(source)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		handle := &hubRelayHandle{ctx: ctx}
		reads := 0
		release := make(chan struct{})
		source.duringRead = func() { reads++; <-release }
		wake := func(method, id, ref string) {
			status := appwire.ThreadStatusChangedParams{ThreadID: id, Ref: ref, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}}
			r.wakeNavigation(handle, thread, source, *appwire.NotificationMessage(method, status).Notification)
		}
		wake(appwire.NotifyThreadStatusChanged, "child", thread.Evener.Ref)
		wake(appwire.NotifyThreadStatusChanged, thread.ID, "elsewhere:root")
		wake(appwire.NotifyHistoryUpdated, thread.ID, thread.Evener.Ref)
		synctest.Wait()
		if reads != 0 {
			t.Fatal("unrelated packet caused a status read")
		}
		wake(appwire.NotifyThreadStatusChanged, thread.ID, thread.Evener.Ref)
		synctest.Wait()
		for range 10 {
			wake(appwire.NotifyThreadStatusChanged, thread.ID, thread.Evener.Ref)
		}
		close(release)
		synctest.Wait()
		if reads != 2 || !cache.Get()[0].Evener.AskPending {
			t.Fatalf("reads=%d, pending=%t", reads, cache.Get()[0].Evener.AskPending)
		}

		// Clear keeps the workspace subscription. A queued wake for the old
		// session must not crowd out the replacement's answer.
		release = make(chan struct{})
		wake(appwire.NotifyThreadStatusChanged, thread.ID, thread.Evener.Ref)
		synctest.Wait()
		wake(appwire.NotifyThreadStatusChanged, thread.ID, thread.Evener.Ref)
		source.current.ID, source.current.Evener.InstanceID = "next", "second"
		list(source.current)
		source.current.Evener.AskPending = false
		wake(appwire.NotifyThreadStatusChanged, source.current.ID, thread.Evener.Ref)
		close(release)
		synctest.Wait()
		if row := cache.Get()[0]; row.ID != "next" || row.Evener.AskPending {
			t.Fatalf("after Clear: thread=%s pending=%t", row.ID, row.Evener.AskPending)
		}
	})
}

// No periodic refreshers run. A subscribed root's transition must reach the
// same source and change hook that feed the navigation snapshot.
func TestRelayedStatusRefreshesNavigation(t *testing.T) {
	for _, host := range []string{appwire.LocalSourceID, "west"} {
		for _, tc := range []struct {
			name string
			ask  bool
			next string
		}{
			{"answered", true, appwire.ThreadStatusActive},
			{"settled", false, appwire.ThreadStatusIdle},
		} {
			t.Run(host+"/"+tc.name, func(t *testing.T) {
				thread := appwire.Thread{
					ID: "root", SessionID: "root", Source: host,
					Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
					Evener: appwire.EvenerThread{Ref: host + ":root", AskPending: tc.ask},
				}
				if host != appwire.LocalSourceID && tc.ask {
					thread.Evener.Ref = host + ":workspace"
				}
				current := thread
				current.Status.Type = tc.next
				current.Evener.AskPending = false
				notice := *appwire.NotificationMessage(appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
					ThreadID: thread.ID, Ref: thread.Evener.Ref, Status: current.Status, AskPending: &current.Evener.AskPending,
				}).Notification
				changed := make(chan struct{}, 1)
				onChange := func() { changed <- struct{}{} }
				var client *appwire.Client
				var read func() (string, bool)
				if host == appwire.LocalSourceID {
					roster := hubcore.NewRoster(t.TempDir(), fakeProber{sessionID: thread.SessionID, status: tc.next})
					entry := rendezvous.Entry{PID: 42, Protocol: appwire.ProtocolVersion, Endpoint: "ws://daemon/rpc", ThreadID: thread.ID, SessionID: thread.SessionID}
					if _, err := roster.ReadSpawnedThread(t.Context(), entry, func(context.Context) (appwire.ThreadReadResponse, error) {
						return appwire.ThreadReadResponse{Thread: thread}, nil
					}); err != nil {
						t.Fatal(err)
					}
					deliveries := make(chan appsource.RelayDelivery, 1)
					handoff := &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})}
					client = relayedNotificationClient(t, thread, deliveries, handoff, func(cfg *hubcore.WebConfig) { cfg.Roster = roster })
					read = func() (string, bool) {
						row, _ := roster.Find(thread.SessionID)
						return row.Status, row.PendingAsk
					}
					roster.SetOnChange(onChange)
					deliveries <- appsource.RelayDelivery{Notification: notice}
				} else {
					cache := &hubcore.RemoteThreadCache{}
					cache.RegisterSource(host)
					rows := []appwire.Thread{thread}
					if tc.next == appwire.ThreadStatusIdle {
						rows[0].Evener.LastTurnEndedAt = 1000
						rows[0].Evener.LastMessage = "reply-1"
						rows[0].Evener.Failure = &appwire.ThreadFailure{ResumesAt: 1500}
						current.Evener.LastTurnEndedAt = 2000
						current.Evener.LastMessage = "reply-2"
					}
					cache.Store(hubcore.RemoteThreadSnapshot{Threads: rows, Complete: true, Sources: map[string]hubcore.RemoteSourceSnapshot{
						host: {Threads: rows, Complete: true},
					}}, nil)
					source := &navigationRelaySource{relayBroadcastSource: &relayBroadcastSource{id: host, thread: thread, notifications: make(chan appwire.Notification, 1)}, current: current}
					sources := appsource.NewRegistry()
					sources.Add(source)
					app := newHubAppServer(testWebConfig(t, hubcore.WebConfig{RemoteThreadCache: cache}), sources)
					srv := httptest.NewServer(http.HandlerFunc(app.ServeWebSocket))
					t.Cleanup(srv.Close)
					client = dialHubRPCInitialized(t, srv)
					if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: thread.Evener.Ref, Subscribe: true}); err != nil {
						t.Fatal(err)
					}
					read = func() (string, bool) {
						row := cache.Get()[0]
						e := row.Evener
						if tc.next == appwire.ThreadStatusIdle && (e.LastTurnEndedAt != 2000 || e.Failure != nil || e.LastMessage != current.Evener.LastMessage) {
							t.Errorf("idle row: ended=%d failure=%+v reply=%q", e.LastTurnEndedAt, e.Failure, e.LastMessage)
						}
						return row.Status.Type, e.AskPending
					}
					cache.SetOnChange(onChange)
					source.notifications <- notice
				}
				select {
				case n := <-client.Notifications():
					if n.Method != notice.Method {
						t.Fatalf("relayed %q, want %q", n.Method, notice.Method)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("no subscriber delivery")
				}
				select {
				case <-changed:
				case <-time.After(2 * time.Second):
					status, ask := read()
					t.Fatalf("subscriber received status but navigation not invalidated: status=%s ask=%t", status, ask)
				}
				if status, ask := read(); status != tc.next || ask {
					t.Fatalf("navigation status=%s ask=%t, want status=%s ask=false", status, ask, tc.next)
				}
			})
		}
	}
}
