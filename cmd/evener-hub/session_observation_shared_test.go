package hub

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func TestManagerWatchSharedRemoteSubscribersAndAliases(t *testing.T) {
	testManagerWatchSharedRemoteSubscribersAndAliases(t, nil)
}

func TestManagerWatchRejectsMalformedSharedEvidence(t *testing.T) {
	for _, event := range []string{"approval", "question", "history"} {
		for _, target := range []string{"wrong-ref", "null-ref", "untargeted"} {
			t.Run(event+"/"+target, func(t *testing.T) {
				params := map[string]any{"invalidEvidence": true}
				if target != "untargeted" {
					params["threadId"] = "child-thread"
					params["ref"] = nil
					if target == "wrong-ref" {
						params["ref"] = 1
					}
				}
				method := appwire.NotifyEvenerSandboxEscalationRequested
				switch event {
				case "approval":
					params["requestId"] = "child-request"
				case "question":
					method = appwire.NotifyThreadStatusChanged
					params["askPending"] = true
				case "history":
					method = appwire.NotifyHistoryUpdated
					accepted := true
					params["items"] = []appwire.ThreadItem{{ID: "invalid-evidence", Observation: &appwire.SessionObservationMetadata{TurnID: "turn", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}}}
				}
				raw, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				testManagerWatchSharedRemoteSubscribersAndAliases(t, &appwire.Notification{Method: method, Params: raw})
			})
		}
	}
}

func watchRemoteSource(ctx context.Context, t *testing.T, source *aliasRelaySource) *appsource.RemoteHubSource {
	t.Helper()
	remoteSources := appsource.NewRegistry()
	remoteSources.Add(source)
	// The remote peer is a current hub, so it carries a hub identity and
	// advertises session tools over Initialize.
	remoteServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"}), remoteSources)
	t.Cleanup(func() { _ = remoteServer.Shutdown(context.Background()) })
	remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteServer.ServeWebSocket))
	t.Cleanup(remoteHTTP.Close)
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	if _, err := remoteClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	return appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) { return remoteClient, nil })
}

func watchManagerBinding(owner *sessionOperations, id string, project bool) *boundSessionOperations {
	local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", SessionID: id, InstanceID: id, WorkspaceRef: "local:" + id}
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: id, Manager: true, ProjectManager: project}}
	}, nil)
	return &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: "local:" + id, InstanceID: id, BindingID: id}}
}

func TestProjectManagerWatchPausesAndRecoversOnCurrentRemoteSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	upstream := &aliasRelaySource{pool: &aliasRelayPool{}}
	sources := appsource.NewRegistry()
	sources.Add(watchRemoteSource(ctx, t, upstream))
	cfg := testWebConfig(t, hubcore.WebConfig{})
	server := newHubAppServer(cfg, sources)
	defer server.Shutdown(ctx)
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
	navigation := managerProjectFixture(t, owner)
	project := watchManagerBinding(owner, "manager", true)
	global := watchManagerBinding(owner, "global", false)
	req := appwire.SessionWatchRequest{Ref: "remote:shared", Events: []string{"question", "status"}}
	setWatchRepository(navigation, "")
	if _, err := project.Watch(ctx, req); err == nil || upstream.acquireCallCount() != 0 {
		t.Fatal("denied watch reached the remote worker")
	}
	setWatchRepository(navigation, "example.org/repo")
	watch := func(b *boundSessionOperations) <-chan appwire.SessionWatchUpdate {
		t.Helper()
		updates, err := b.Watch(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if u := testwait.Receive(t, "initial snapshot", updates); u.Snapshot == nil || u.Metadata.Ref != req.Ref {
			t.Fatalf("initial = %+v", u)
		}
		return updates
	}
	scoped, all := watch(project), watch(global)
	next := func(updates <-chan appwire.SessionWatchUpdate, event string) {
		t.Helper()
		for {
			u := testwait.Receive(t, event, updates)
			if u.Snapshot != nil || u.Notification != nil && u.Notification.Method == appwire.NotifyEvenerThreadResync {
				continue
			}
			if u.Event != event || u.Metadata.Ref != req.Ref {
				t.Fatalf("update = %+v, want %s", u, event)
			}
			return
		}
	}
	emit := func() {
		upstream.pool.emit(t, appwire.Notification{Method: appwire.NotifyThreadStatusChanged, Params: json.RawMessage(`{"ref":"local:shared","threadId":"shared","askPending":true}`)})
		next(all, "question")
		next(all, "status")
	}
	emit()
	// The same frame emits question then status. Leave the status pending.
	next(scoped, "question")
	setWatchRepository(navigation, "")
	owner.rosterBroker().Republish()
	testwait.Until(t, "only Global watching the target", func() bool { return server.SubscriberCount(req.Ref) == 1 })
	emit()
	setWatchRepository(navigation, "example.org/repo")
	owner.rosterBroker().Republish()
	if u := testwait.Receive(t, "current remote snapshot", scoped); u.Snapshot == nil || u.Metadata.Ref != req.Ref {
		t.Fatalf("first scoped update after recovery = %+v", u)
	}
	emit()
	next(scoped, "question")
	next(scoped, "status")

	// A target can disappear while its subscription is paused. The owner
	// confirms deletion when it comes back without the row.
	setWatchRepository(navigation, "")
	owner.rosterBroker().Republish()
	testwait.Until(t, "scoped watch paused", func() bool { return server.SubscriberCount(req.Ref) == 1 })
	sources.Add(&scriptedSource{id: "remote", onMetadataRead: func(_ context.Context, ref string) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{}, targetDeletedError(ref, "")
	}})
	navigation.mu.Lock()
	navigation.inputs.SessionProjects = maps.Clone(navigation.inputs.SessionProjects)
	delete(navigation.inputs.SessionProjects, req.Ref)
	navigation.revision++
	navigation.mu.Unlock()
	owner.rosterBroker().Republish()
	if _, open := <-scoped; open || ctx.Err() != nil {
		t.Fatalf("deleted target: stream open=%t context=%v", open, ctx.Err())
	}
}

func testManagerWatchSharedRemoteSubscribersAndAliases(t *testing.T, malformed *appwire.Notification) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := &aliasRelayPool{}
	source := &aliasRelaySource{pool: pool, canonicalRefs: map[string]appwire.Ref{
		"root-thread":  {SourceID: "local", ThreadID: "root-thread"},
		"child-thread": {SourceID: "local", ThreadID: "root-thread"},
	}}
	remote := watchRemoteSource(ctx, t, source)
	local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		var entries []appsource.LocalDaemonEntry
		for _, id := range []string{"manager-one", "manager-two"} {
			entries = append(entries, appsource.LocalDaemonEntry{Entry: rendezvous.Entry{Protocol: appwire.ProtocolVersion, SourceID: "local", SessionID: id, InstanceID: id, WorkspaceRef: "local:" + id}, SessionID: id, Manager: true})
		}
		return entries
	}, nil)
	sources := appsource.NewRegistry()
	sources.Add(local)
	sources.Add(remote)
	prefix := "remote:"
	if malformed != nil {
		// Exercise raw malformed fanout at the shared relay, before a remote
		// source's wire decoder can drop or rewrite the invalid identity.
		sources.Add(source)
		prefix = "local:"
	}
	cfg := testWebConfig(t, hubcore.WebConfig{})
	server := newHubAppServer(cfg, sources)
	defer server.Shutdown(ctx)
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server}
	binding := func(id string) *boundSessionOperations {
		return &boundSessionOperations{owner: owner, local: local, binding: appwire.SessionBinding{Ref: "local:" + id, InstanceID: id, BindingID: id}}
	}
	hub := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer hub.Close()
	human := dialHubRPC(t, hub)
	defer human.Close()
	if _, err := human.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := human.ThreadRead(ctx, appwire.ThreadReadParams{Ref: prefix + "root-thread", Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	watch := func(c context.Context, manager, target string) <-chan appwire.SessionWatchUpdate {
		t.Helper()
		updates, err := binding(manager).Watch(c, appwire.SessionWatchRequest{Ref: prefix + target, Events: []string{"question", "approval", "communicate"}})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case first := <-updates:
			if first.Snapshot == nil {
				t.Fatalf("initial=%+v", first)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return updates
	}
	firstCtx, clearFirst := context.WithCancel(ctx)
	defer clearFirst()
	first := watch(firstCtx, "manager-one", "root-thread")
	second := watch(ctx, "manager-two", "root-thread")
	child := watch(ctx, "manager-two", "child-thread")
	if got := server.SubscriberCount(prefix + "root-thread"); got != 3 {
		t.Fatalf("root subscribers=%d, want human and two Managers", got)
	}
	if got := source.acquireCallCount(); got != 1 {
		t.Fatalf("canonical upstream acquisitions=%d", got)
	}
	entrySuffix := ""
	alias := "ref"
	emit := func(target, event string) {
		var method string
		var params any
		ref := "local:" + target
		switch event {
		case "question":
			pending := true
			method, params = appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{Ref: ref, ThreadID: target, AskPending: &pending}
		case "approval":
			method, params = appwire.NotifyEvenerSandboxEscalationRequested, map[string]any{"ref": ref, "threadId": target, "requestId": target}
		case "communicate":
			accepted := true
			method, params = appwire.NotifyHistoryUpdated, appwire.HistoryUpdatedParams{Ref: ref, ThreadID: target, Items: []appwire.ThreadItem{{ID: target + entrySuffix, Observation: &appwire.SessionObservationMetadata{EntryID: target + entrySuffix, TurnID: "turn", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}}}}
		}
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		switch alias {
		case "threadId":
			delete(fields, "ref")
		case "ref-precedence":
			fields["threadId"] = "child-thread"
			if target == "child-thread" {
				fields["threadId"] = "root-thread"
			}
		}
		raw, err = json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		pool.emit(t, appwire.Notification{Method: method, Params: raw})
	}
	next := func(ch <-chan appwire.SessionWatchUpdate, event, ref string) {
		t.Helper()
		for {
			select {
			case u, ok := <-ch:
				if !ok || u.Metadata.Ref != prefix+ref {
					t.Fatalf("event=%+v open=%t, want %s for %s", u, ok, event, ref)
				}
				if u.Snapshot != nil || u.Notification != nil && u.Notification.Method == appwire.NotifyEvenerThreadResync {
					continue
				}
				invalid := u.Metadata.EntryID == "invalid-evidence"
				if u.Notification != nil {
					var fields map[string]any
					if err := json.Unmarshal(u.Notification.Params, &fields); err != nil {
						t.Fatal(err)
					}
					invalid = invalid || fields["invalidEvidence"] == true
					if !invalid {
						if target, present := fields["ref"]; present {
							if target != prefix+ref {
								t.Fatalf("notification target=%v, want %s", target, prefix+ref)
							}
						} else if fields["threadId"] != ref {
							t.Fatalf("notification threadId=%v, want %s", fields["threadId"], ref)
						}
					}
				}
				if invalid {
					t.Fatalf("malformed frame acquired watched target identity: %+v", u)
				}
				if u.Event == "communicate" && u.Metadata.EntryID != ref+entrySuffix {
					t.Fatalf("recorded entry=%s, want %s", u.Metadata.EntryID, ref+entrySuffix)
				}
				if u.Event != event {
					t.Fatalf("event=%+v, want %s", u, event)
				}
				return
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	if malformed != nil {
		pool.emit(t, *malformed)
	}
	for _, alias = range []string{"ref", "threadId", "ref-precedence"} {
		entrySuffix = "-" + alias
		for _, event := range []string{"question", "approval", "communicate"} {
			emit("child-thread", event)
			emit("root-thread", event)
			next(child, event, "child-thread")
			next(first, event, "root-thread")
			next(second, event, "root-thread")
		}
	}
	// Stage one update, left unread on the first Manager's channel, so a real
	// update is in flight when the watch is cancelled below: the state the
	// original CI failure observed.
	//
	// The marker and the staged entry travel in ONE history notification, and
	// Watch turns a notification into one update per item, consecutively. So
	// once the marker has been consumed, the staged entry is the next send
	// this watch can make: it is inside its own item loop, and a refresh
	// snapshot is published only from the loop's readDone arm, which that loop
	// cannot reach until the items are done. That is what makes the wait below
	// load-bearing. A bare "buffer is nonempty" wait is satisfied by a delayed
	// snapshot from the remote relay's startup resync, and cancellation then
	// races a staged entry that was never produced, so the drain fails on a
	// watch that behaved correctly.
	const (
		stagedMarkerEntry = "root-thread-stage-marker"
		stagedEntry       = "root-thread-queued"
	)
	emitStaged := func() {
		accepted := true
		items := make([]appwire.ThreadItem, 0, 2)
		for _, entry := range []string{stagedMarkerEntry, stagedEntry} {
			items = append(items, appwire.ThreadItem{ID: entry, Observation: &appwire.SessionObservationMetadata{EntryID: entry, TurnID: "turn", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}})
		}
		raw, err := json.Marshal(appwire.HistoryUpdatedParams{Ref: "local:root-thread", ThreadID: "root-thread", Items: items})
		if err != nil {
			t.Fatal(err)
		}
		pool.emit(t, appwire.Notification{Method: appwire.NotifyHistoryUpdated, Params: raw})
	}
	// ordinary reports whether an update is a delivered observation rather
	// than a frame the watch re-sends on its own.
	ordinary := func(u appwire.SessionWatchUpdate) bool {
		return u.Snapshot == nil && (u.Notification == nil || u.Notification.Method != appwire.NotifyEvenerThreadResync)
	}
	// awaitStaged consumes updates until it has seen every wanted entry,
	// skipping the frames the watch re-sends on its own. An ordinary update
	// outside the wanted set fails: the staged notification is the only
	// observation either Manager should receive here, and an entry arriving
	// ahead of its marker breaks the ordering the wait below depends on.
	awaitStaged := func(ch <-chan appwire.SessionWatchUpdate, want ...string) {
		t.Helper()
		remaining := make(map[string]bool, len(want))
		for _, entry := range want {
			remaining[entry] = true
		}
		for len(remaining) != 0 {
			select {
			case u, open := <-ch:
				if !open {
					t.Fatalf("watch closed before the staged entries %v arrived", want)
				}
				if !ordinary(u) {
					continue
				}
				if !remaining[u.Metadata.EntryID] {
					t.Fatalf("staged notification delivered an unrequested update: entry=%s event=%s", u.Metadata.EntryID, u.Event)
				}
				delete(remaining, u.Metadata.EntryID)
			case <-ctx.Done():
				t.Fatalf("staged entries %v never arrived", want)
			}
		}
	}
	emitStaged()
	awaitStaged(second, stagedMarkerEntry, stagedEntry)
	// Consuming the marker is the completion the wait below awaits: only then
	// is the staged entry the next send, so a nonempty buffer holds it and not
	// something the watch re-sent.
	awaitStaged(first, stagedMarkerEntry)
	testwait.Until(t, "the first Manager's watch to buffer the staged update", func() bool {
		return len(first) >= 1
	})
	clearFirst()
	// What a cancelled subscriber is guaranteed not to receive: an update
	// produced AFTER the cancellation. Watch re-checks the watch context before
	// turning a notification into an update, so a notification that arrives
	// once the context is cancelled ends the stream instead of delivering.
	// What may still be in flight: an update produced before the clear. Watch's
	// update channel is buffered, and cancellation discards nothing already
	// sent to it, so such an update stays readable afterwards; the send that
	// hands one over races the context check and may win. So emit under a new
	// entry identity, drain to the close, and require every delivered update to
	// be the staged one: a stray ordinary update is a failure, not a pass.
	entrySuffix = "-after-clear"
	emit("root-thread", "communicate")
	next(second, "communicate", "root-thread")
	sawStaged := false
	for {
		var u appwire.SessionWatchUpdate
		var open bool
		select {
		case u, open = <-first:
		case <-ctx.Done():
			t.Fatal("cleared watch never closed")
		}
		if !open {
			break
		}
		if !ordinary(u) {
			continue
		}
		switch {
		case u.Metadata.EntryID == stagedEntry && u.Event == "communicate":
			sawStaged = true
		case u.Metadata.EntryID == "root-thread-after-clear":
			t.Fatalf("cleared watch delivered an update produced after cancellation: entry=%s event=%s", u.Metadata.EntryID, u.Event)
		default:
			t.Fatalf("cleared watch delivered an update outside the staged observation: entry=%s event=%s", u.Metadata.EntryID, u.Event)
		}
	}
	if !sawStaged {
		t.Fatal("cleared watch never delivered the update buffered before cancellation")
	}
	// The close is the await: Watch runs its cleanup before closing the
	// channel, so by here the cancelled watch's connection has withdrawn its
	// subscription. Sampling the count before the close races that teardown.
	if got := server.SubscriberCount(prefix + "root-thread"); got != 2 {
		t.Fatalf("after clear subscribers=%d, want human plus second Manager", got)
	}
	// The human's original connection remains subscribed throughout attachment
	// and clear. Require a newly emitted event, not an earlier buffered one.
	humanSawMalformed := false
	for {
		select {
		case n := <-human.Notifications():
			var fields map[string]any
			if err := json.Unmarshal(n.Params, &fields); err != nil {
				t.Fatal(err)
			}
			if fields["invalidEvidence"] == true {
				humanSawMalformed = true
				continue
			}
			if n.Method == appwire.NotifyHistoryUpdated {
				var history appwire.HistoryUpdatedParams
				if err := json.Unmarshal(n.Params, &history); err != nil {
					t.Fatal(err)
				}
				for _, item := range history.Items {
					if item.ID == "root-thread-after-clear" {
						if malformed != nil && !humanSawMalformed {
							t.Fatal("human relay lost unchanged malformed fanout")
						}
						return
					}
				}
			}
		case <-ctx.Done():
			t.Fatal("human lost its shared subscription")
		}
	}
}
