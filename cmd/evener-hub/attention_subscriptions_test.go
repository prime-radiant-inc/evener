package hub

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func TestScopeWatchValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		request appwire.SessionWatchRequest
		valid   bool
	}{
		{appwire.SessionWatchRequest{Scope: "top_level"}, true},
		{appwire.SessionWatchRequest{Scope: "top_level", Ref: "local:target"}, false},
		{appwire.SessionWatchRequest{Scope: "top_level", Completion: true}, false},
		{appwire.SessionWatchRequest{Scope: "top_level", Events: []string{"status"}}, false},
		{appwire.SessionWatchRequest{Scope: "project"}, false},
		{appwire.SessionWatchRequest{Ref: "local:target", Events: []string{"status"}}, true},
	} {
		if got := validSessionWatch(tc.request) == nil; got != tc.valid {
			t.Errorf("validSessionWatch(%+v) = %t, want %t", tc.request, got, tc.valid)
		}
	}
}

func setWatchRepository(source *testNavigationSource, repo string) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.inputs.Tree.Projects = slices.Clone(source.inputs.Tree.Projects)
	source.inputs.Tree.Projects[0].Repository = repo
	source.revision++
}

func TestProjectManagerWatchTargets(t *testing.T) {
	owner, _, _, global := managerReadFixture(t)
	source := managerProjectFixture(t, owner)
	project := global
	project.ProjectManager = true
	r := appwire.SessionOperationRequest{WatchTargets: []string{"remote:shared", "local:shared", "local:manager", "local:unknown"}}
	check := func(view appwire.ManagerView, want ...string) {
		t.Helper()
		if got := managerInvoke(t, owner, view, r).WatchTargets; !slices.Equal(got, want) {
			t.Fatalf("allowed targets = %v, want %v", got, want)
		}
	}
	check(project, "remote:shared", "local:shared")
	setWatchRepository(source, "")
	check(project, "local:shared")
	source.mu.Lock()
	clone := source.inputs.SessionProjects["remote:shared"]
	source.inputs.SessionProjects["remote:shared"] = source.inputs.SessionProjects["shared"]
	source.inputs.Tree.Projects[1].Repository = ""
	source.revision++
	source.mu.Unlock()
	check(project, "local:shared")
	source.mu.Lock()
	source.inputs.SessionProjects["remote:shared"] = clone
	source.inputs.Tree.Projects[0].Repository, source.inputs.Tree.Projects[1].Repository = "example.org/repo", "example.org/repo"
	source.inputs.Tree.Projects[1].Archived[0].Manager = true
	source.revision++
	source.mu.Unlock()
	check(project, "local:shared")
	project.Ref = "local:unknown"
	check(project)
	check(global, r.WatchTargets...)
	global.Manager = false
	if _, err := owner.Invoke(t.Context(), global, r); err == nil {
		t.Fatal("non-Manager checked watch targets")
	}
}

func TestProjectManagerWatchTargetsReportsUnavailableSnapshot(t *testing.T) {
	owner, _, _, view := managerReadFixture(t)
	source := managerProjectFixture(t, owner)
	view.ProjectManager = true
	r := appwire.SessionOperationRequest{WatchTargets: []string{"remote:shared"}}
	unavailable := func(reason string) {
		t.Helper()
		if got, err := owner.Invoke(t.Context(), view, r); err == nil || len(got.WatchTargets) != 0 {
			t.Fatalf("%s: allowed=%v err=%v", reason, got.WatchTargets, err)
		}
	}
	source.mu.Lock()
	source.err = context.DeadlineExceeded
	source.revision++
	source.mu.Unlock()
	unavailable("unavailable snapshot")
	source.mu.Lock()
	source.err = nil
	source.inputs.Sources = []hubapi.Source{{ID: "remote", Kind: "remote", Label: "Remote", Online: false}}
	source.revision++
	source.mu.Unlock()
	unavailable("offline owner")
	roster := appwire.SessionOperationRequest{WatchTargets: []string{"remote:shared", "local:shared"}}
	if got := managerInvoke(t, owner, view, roster).WatchTargets; !slices.Equal(got, []string{"local:shared"}) {
		t.Fatalf("available roster targets = %v", got)
	}
	for _, id := range []string{"remote:shared", "manager"} {
		// An incomplete refresh retains the display row without project evidence.
		source.mu.Lock()
		source.inputs.Sources[0].Online = true
		project := source.inputs.SessionProjects[id]
		delete(source.inputs.SessionProjects, id)
		source.revision++
		source.mu.Unlock()
		unavailable(id)
		source.mu.Lock()
		source.inputs.SessionProjects[id] = project
		source.revision++
		source.mu.Unlock()
	}
	if got := managerInvoke(t, owner, view, r).WatchTargets; !slices.Equal(got, r.WatchTargets) {
		t.Fatalf("recovered snapshot: allowed=%v", got)
	}
	setWatchRepository(source, "")
	if got := managerInvoke(t, owner, view, r).WatchTargets; len(got) != 0 {
		t.Fatalf("different project: allowed=%v", got)
	}
}

func TestProjectManagerRosterRefreshesOnRegrouping(t *testing.T) {
	owner, _, _, global := managerReadFixture(t)
	source := managerProjectFixture(t, owner)
	broker := owner.rosterBroker()
	entries := map[string]appwire.AttentionEntry{
		"remote:shared": {ID: "shared", Level: "working"},
		"local:unknown": {ID: "unknown", Level: "idle"},
	}
	publish := func() {
		broker.Publish(entries, func(id string) (rosterIdentity, bool) { return rosterIdentity{Ref: id}, true })
	}
	publish()
	all, err := broker.Subscribe(global)
	if err != nil {
		t.Fatal(err)
	}
	defer all.Cancel()
	if got := testwait.Receive(t, "global initial", all.Updates); len(got.Events) != 2 {
		t.Fatalf("global initial = %+v", got)
	}
	updates, err := watchManagerBinding(owner, "manager", true).Watch(t.Context(), appwire.SessionWatchRequest{Scope: "top_level"})
	if err != nil {
		t.Fatal(err)
	}
	check := func(initial bool, kind string) {
		t.Helper()
		r := testwait.Receive(t, "project roster", updates).Roster
		if r == nil || r.Initial != initial || r.Resync {
			t.Fatalf("scoped roster = %+v, want initial=%v", r, initial)
		}
		if kind == "" {
			if len(r.Events) != 0 {
				t.Fatalf("want empty scoped roster, got %+v", r.Events)
			}
		} else if len(r.Events) != 1 || r.Events[0].Ref != "remote:shared" || r.Events[0].Kind != kind {
			t.Fatalf("scoped roster events = %+v, want remote:shared kind=%q", r.Events, kind)
		}
	}
	check(true, "idle")
	entries["remote:shared"] = appwire.AttentionEntry{ID: "shared", Level: "needs_you", AskPending: true}
	publish()
	check(false, "needs_you")
	setWatchRepository(source, "")
	broker.Republish()
	check(true, "")
	entries["remote:shared"] = appwire.AttentionEntry{ID: "shared", Level: "error"}
	if got := testwait.Receive(t, "global question", all.Updates); len(got.Events) != 1 || got.Events[0].Kind != "needs_you" {
		t.Fatalf("global question = %+v", got)
	}
	publish()
	if got := testwait.Receive(t, "global error", all.Updates); len(got.Events) != 1 || got.Events[0].Kind != "error" {
		t.Fatalf("global error = %+v", got)
	}
	setWatchRepository(source, "example.org/repo")
	broker.Republish()
	check(true, "error")
}

func TestRosterGlobalInitialAndDeltas(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	entries := make(map[string]appwire.AttentionEntry)
	for i := range 300 {
		id := fmt.Sprintf("worker-%03d", i)
		entries[id] = appwire.AttentionEntry{ID: id, Level: "working"}
	}
	entries["self"] = appwire.AttentionEntry{ID: "self", Level: "needs_you"}
	identity := func(id string) (rosterIdentity, bool) {
		if id == "self" {
			return rosterIdentity{Ref: "local:stable"}, true
		}
		return rosterIdentity{Ref: "remote:" + id}, true
	}
	b.Publish(entries, identity)
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:stable", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	initial := <-sub.Updates
	if !initial.Initial || len(initial.Events) != 300 {
		t.Fatalf("full initial population = %+v", initial)
	}
	for _, event := range initial.Events {
		if event.Ref != "remote:"+event.ID || event.Kind != "idle" {
			t.Fatalf("initial event = %+v", event)
		}
	}
	entries["worker-000"] = appwire.AttentionEntry{ID: "worker-000", Level: "needs_you", NeedsResponse: true}
	b.Publish(entries, identity)
	delta := <-sub.Updates
	if len(delta.Events) != 1 || delta.Events[0].Kind != "needs_you" || !delta.Events[0].NeedsResponse {
		t.Fatalf("delta = %+v", delta)
	}
	entries["worker-000"] = appwire.AttentionEntry{ID: "worker-000", Level: "needs_you", AskPending: true}
	b.Publish(entries, identity)
	delta = <-sub.Updates
	if len(delta.Events) != 1 || delta.Events[0].Kind != "needs_you" || !delta.Events[0].AskPending {
		t.Fatalf("same-level flag delta = %+v", delta)
	}
	// The row settles off the ask and onto the awaited answer without the level
	// moving; the broker must publish that flip too.
	entries["worker-000"] = appwire.AttentionEntry{ID: "worker-000", Level: "needs_you", NeedsResponse: true}
	b.Publish(entries, identity)
	delta = <-sub.Updates
	if len(delta.Events) != 1 || delta.Events[0].Kind != "needs_you" || !delta.Events[0].NeedsResponse {
		t.Fatalf("needsResponse delta = %+v", delta)
	}
	entries["worker-000"] = appwire.AttentionEntry{ID: "worker-000", Level: "needs_you", NeedsResponse: true, AwaitingAnswer: true}
	b.Publish(entries, identity)
	delta = testwait.Receive(t, "the awaitingAnswer-only delta", sub.Updates)
	if len(delta.Events) != 1 || delta.Events[0].Kind != "needs_you" || !delta.Events[0].AwaitingAnswer {
		t.Fatalf("awaitingAnswer delta = %+v", delta)
	}
}

func TestRosterSelfAfterClear(t *testing.T) {
	t.Parallel()
	snapshot := navigationSnapshot{live: []hubcore.LiveEntry{{WorkspaceRef: "local:stable", SessionID: "changed-session"}}}
	b := &attentionBroker{}
	b.Publish(map[string]appwire.AttentionEntry{"changed-session": {ID: "changed-session", Level: "needs_you"}}, rosterIdentities(snapshot))
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:stable", InstanceID: "changed-session", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	if update := <-sub.Updates; len(update.Events) != 0 {
		t.Fatalf("own cleared session reached roster: %+v", update.Events)
	}
}

func TestRosterIdentitiesUseWorkspaceRef(t *testing.T) {
	t.Parallel()
	snapshot := navigationSnapshot{live: []hubcore.LiveEntry{
		{Entry: rendezvous.Entry{WorkspaceRef: "local:saved", SessionID: "cleared", ThreadID: "saved"}, SessionID: "cleared"},
		{SourceID: "remote", ThreadID: "thread", SessionID: "remote:thread"},
	}}
	identity := rosterIdentities(snapshot)
	if got, ok := identity("cleared"); !ok || got.Ref != "local:saved" {
		t.Fatalf("cleared workspace = %+v, %t", got, ok)
	}
	if got, ok := identity("remote:thread"); !ok || got.Ref != "remote:thread" {
		t.Fatalf("remote workspace = %+v, %t", got, ok)
	}
}

func TestRosterWorkerClear(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	publish := func(sessionID string) {
		snapshot := navigationSnapshot{live: []hubcore.LiveEntry{{
			Entry: rendezvous.Entry{WorkspaceRef: "local:worker", SessionID: sessionID}, SessionID: sessionID,
		}}}
		b.Publish(map[string]appwire.AttentionEntry{sessionID: {ID: sessionID, Level: "idle"}}, rosterIdentities(snapshot))
	}
	publish("before-clear")
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	initial := <-sub.Updates
	if !initial.Initial || len(initial.Events) != 1 || initial.Events[0].ID != "before-clear" {
		t.Fatalf("before Clear snapshot=%+v", initial)
	}
	// Draining the initial before the synchronous Publish is the barrier:
	// the replacement must be a delta, not an overwritten initial snapshot.
	publish("after-clear")
	select {
	case update := <-sub.Updates:
		if update.Initial || update.Resync || len(update.Events) != 1 || update.Events[0].Ref != "local:worker" || update.Events[0].ID != "after-clear" || update.Events[0].Kind != "new" {
			t.Fatalf("worker Clear delta=%+v, want one live replacement", update)
		}
	default:
		t.Fatal("worker Clear replacement was not published")
	}
}

func TestRosterDisappearanceConfirmation(t *testing.T) {
	t.Parallel()
	for _, returns := range []bool{true, false} {
		t.Run(fmt.Sprintf("replacement=%t", returns), func(t *testing.T) {
			b := &attentionBroker{}
			identity := func(string) (rosterIdentity, bool) { return rosterIdentity{Ref: "local:worker"}, true }
			b.Publish(map[string]appwire.AttentionEntry{"before-clear": {ID: "before-clear", Level: "idle"}}, identity)
			sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Cancel()
			<-sub.Updates
			// Each synchronous Publish is a completed tick, so the assertions
			// cannot race the broker or depend on a guessed quiet interval.
			b.Publish(nil, identity)
			requireNoRosterUpdate(t, sub, "first missing tick delivered %+v")
			if len(sub.baseline) != 1 || sub.baseline["before-clear"].Ref != "local:worker" {
				t.Fatalf("first missing tick lost baseline: %+v", sub.baseline)
			}
			var next map[string]appwire.AttentionEntry
			wantKind := "disappeared"
			if returns {
				next = map[string]appwire.AttentionEntry{"after-clear": {ID: "after-clear", Level: "idle"}}
				wantKind = "new"
			}
			b.Publish(next, identity)
			select {
			case update := <-sub.Updates:
				if update.Revision != 3 || len(update.Events) != 1 || update.Events[0].Ref != "local:worker" || update.Events[0].Kind != wantKind {
					t.Fatalf("confirmation tick=%+v, want one %s", update, wantKind)
				}
			default:
				t.Fatal("confirmation tick was not delivered")
			}
			if returns && (len(sub.baseline) != 1 || sub.baseline["after-clear"].Ref != "local:worker") || !returns && len(sub.baseline) != 0 {
				t.Fatalf("confirmation baseline=%+v", sub.baseline)
			}
			b.Publish(next, identity)
			requireNoRosterUpdate(t, sub, "settled confirmation repeated %+v")
		})
	}
}

func TestRosterWatchContextRemovesSubscriber(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	ctx, cancel := context.WithCancel(t.Context())
	updates, err := watchRoster(ctx, b, appwire.ManagerView{Ref: "local:caller", Manager: true})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	b.mu.Lock()
	registered := len(b.subscribers)
	b.mu.Unlock()
	if registered != 1 {
		cancel()
		t.Fatalf("registered subscriptions = %d", registered)
	}
	cancel()
	deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	for {
		select {
		case _, open := <-updates:
			if !open {
				b.mu.Lock()
				remaining := len(b.subscribers)
				b.mu.Unlock()
				if remaining != 0 {
					t.Fatalf("subscriptions after cancel = %d", remaining)
				}
				return
			}
		case <-deadline.Done():
			t.Fatal("roster watch did not close after cancel")
		}
	}
}

func TestRosterQuietChurnAndDeltaCap(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	identity := func(id string) (rosterIdentity, bool) { return rosterIdentity{Ref: "remote:" + id}, true }
	b.Publish(map[string]appwire.AttentionEntry{"one": {ID: "one", Level: "working"}}, identity)
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:caller"})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	<-sub.Updates
	b.Publish(map[string]appwire.AttentionEntry{"one": {ID: "one", Level: "idle"}}, identity)
	requireNoRosterUpdate(t, sub, "working/idle churn emitted %+v")
	entries := map[string]appwire.AttentionEntry{"one": {ID: "one", Level: "idle"}}
	for i := range 300 {
		id := fmt.Sprintf("worker-%03d", i)
		entries[id] = appwire.AttentionEntry{ID: id, Level: "working"}
	}
	b.Publish(entries, identity)
	update := <-sub.Updates
	if !update.Resync || len(update.Events) != 0 {
		t.Fatalf("over-limit delta = %+v", update)
	}
	b.Publish(entries, identity)
	requireNoRosterUpdate(t, sub, "resync baseline repeated: %+v")
}

func TestRosterNewErrorAndDisappeared(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	identity := func(string) (rosterIdentity, bool) { return rosterIdentity{Ref: "local:worker"}, true }
	// Establish the published empty view before subscribing: an unpublished
	// broker has no authoritative snapshot to offer.
	b.Publish(nil, identity)
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:caller"})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	if initial := <-sub.Updates; !initial.Initial || initial.Revision != 1 || len(initial.Events) != 0 {
		t.Fatalf("published empty snapshot = %+v, want an authoritative empty initial", initial)
	}
	entry := appwire.AttentionEntry{ID: "worker", Level: "working"}
	b.Publish(map[string]appwire.AttentionEntry{"worker": entry}, identity)
	if update := <-sub.Updates; len(update.Events) != 1 || update.Events[0].Kind != "new" {
		t.Fatalf("new delta = %+v", update)
	}
	entry.Level = "error"
	b.Publish(map[string]appwire.AttentionEntry{"worker": entry}, identity)
	if update := <-sub.Updates; len(update.Events) != 1 || update.Events[0].Kind != "error" {
		t.Fatalf("error delta = %+v", update)
	}
	b.Publish(nil, identity)
	requireNoRosterUpdate(t, sub, "unconfirmed disappearance = %+v")
	b.Publish(nil, identity)
	if update := <-sub.Updates; len(update.Events) != 1 || update.Events[0].Kind != "disappeared" || update.Events[0].Ref != "local:worker" {
		t.Fatalf("disappeared delta = %+v", update)
	}
}

// An unpublished broker has no view to declare empty. Its first publication,
// populated or empty, is the authoritative initial snapshot, so a subscriber
// that reconnects before it keeps comparing against its prior baseline instead
// of seeing a premature empty roster.
func TestRosterUnpublishedSubscriptionAwaitsFirstPublication(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	identity := func(id string) (rosterIdentity, bool) {
		return rosterIdentity{Ref: "local:" + id, InstanceID: "instance-" + id}, true
	}
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	requireNoRosterUpdate(t, sub, "unpublished subscription delivered %+v")
	entries := map[string]appwire.AttentionEntry{
		"stable": {ID: "stable", Level: "working", PublishedAt: 100},
		"asking": {ID: "asking", Level: "needs_you", AskPending: true, AskRevision: 5, PublishedAt: 100},
	}
	b.Publish(entries, identity)
	update := testwait.Receive(t, "the first published roster snapshot", sub.Updates)
	if !update.Initial || update.Revision != 1 || len(update.Events) != 2 {
		t.Fatalf("first published snapshot = %+v, want initial revision 1 with two rows", update)
	}
	events := map[string]appwire.RosterEvent{}
	for _, event := range update.Events {
		events[event.Ref] = event
	}
	if got := events["local:stable"]; got.Kind != "idle" || got.Level != "working" {
		t.Fatalf("first published stable row = %+v, want idle working snapshot", got)
	}
	if got := events["local:asking"]; got.Kind != "needs_you" || !got.AskPending || got.AskRevision != 5 {
		t.Fatalf("first published asking row = %+v, want its current pending ask", got)
	}
	entries["stable"] = appwire.AttentionEntry{ID: "stable", Level: "working", PublishedAt: 200}
	entries["asking"] = appwire.AttentionEntry{ID: "asking", Level: "needs_you", AskPending: true, AskRevision: 5, PublishedAt: 200}
	b.Publish(entries, identity)
	requireNoRosterUpdate(t, sub, "unchanged publication after the first snapshot delivered %+v")

	empty := &attentionBroker{}
	emptySub, err := empty.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer emptySub.Cancel()
	requireNoRosterUpdate(t, emptySub, "unpublished empty subscription delivered %+v")
	empty.Publish(nil, identity)
	snapshot := testwait.Receive(t, "the first published empty roster snapshot", emptySub.Updates)
	if !snapshot.Initial || snapshot.Revision != 1 || len(snapshot.Events) != 0 {
		t.Fatalf("first published empty snapshot = %+v, want authoritative empty initial", snapshot)
	}
}

func TestRosterSlowSubscriberKeepsLatest(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	identity := func(string) (rosterIdentity, bool) { return rosterIdentity{Ref: "remote:worker"}, true }
	b.Publish(map[string]appwire.AttentionEntry{"worker": {ID: "worker", Level: "idle"}}, identity)
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:caller"})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	for i := range 4 {
		b.Publish(map[string]appwire.AttentionEntry{"worker": {ID: "worker", Level: "needs_you", Title: strconv.Itoa(i), AskPending: i%2 == 0}}, identity)
	}
	update := <-sub.Updates
	if !update.Initial || len(update.Events) != 1 || update.Events[0].Title != "3" || update.Events[0].AskPending {
		t.Fatalf("slow subscriber's initial snapshot = %+v", update)
	}
	select {
	case extra := <-sub.Updates:
		t.Fatalf("old update remained queued: %+v", extra)
	default:
	}
	b.Publish(map[string]appwire.AttentionEntry{"worker": {ID: "worker", Level: "error"}}, identity)
	update = <-sub.Updates
	if update.Resync || len(update.Events) != 1 || update.Events[0].Kind != "error" {
		t.Fatalf("delta after refreshed baseline = %+v", update)
	}
}

func TestRosterConcurrentDrain(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:caller"})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	stop, drained := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(drained)
		for {
			select {
			case <-stop:
				return
			case <-sub.Updates:
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		identity := func(string) (rosterIdentity, bool) { return rosterIdentity{Ref: "local:worker"}, true }
		for i := range 100000 {
			level := "needs_you"
			if i%2 == 0 {
				level = "error"
			}
			b.Publish(map[string]appwire.AttentionEntry{"worker": {ID: "worker", Level: level, Title: strconv.Itoa(i)}}, identity)
		}
	}()
	select {
	case <-done:
		close(stop)
		<-drained
	case <-time.After(5 * time.Second):
		close(stop)
		stack := make([]byte, 65536)
		n := runtime.Stack(stack, true)
		t.Fatalf("Publish blocked while subscriber drained channel: %s", stack[:n])
	}
}

func TestRosterPendingSetPairChangesDeliverOnce(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	ident := func(string) (rosterIdentity, bool) {
		return rosterIdentity{Ref: "local:worker", InstanceID: "instance-token"}, true
	}
	entry := appwire.AttentionEntry{ID: "worker", Level: "needs_you", AskPending: true, AskBootGeneration: "boot-one", AskRevision: 1, PendingQuestion: &appwire.PendingQuestion{Question: "q-token", Count: 1}}
	b.Publish(map[string]appwire.AttentionEntry{"worker": entry}, ident)
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:manager"})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	<-sub.Updates
	for _, change := range []struct {
		boot     string
		revision uint64
		count    int
	}{{"boot-one", 2, 2}, {"boot-two", 2, 2}} {
		entry.AskBootGeneration, entry.AskRevision = change.boot, change.revision
		entry.PendingQuestion = &appwire.PendingQuestion{Question: "q-token", Count: change.count}
		b.Publish(map[string]appwire.AttentionEntry{"worker": entry}, ident)
		select {
		case got := <-sub.Updates:
			if len(got.Events) != 1 || got.Events[0].Kind != "needs_you" || got.Events[0].AskRevision != change.revision || got.Events[0].AskBootGeneration != change.boot || got.Events[0].PendingQuestion.Count != change.count {
				t.Fatalf("pair transition=%+v", got)
			}
		default:
			t.Fatalf("pair change (%s,%d) did not deliver", change.boot, change.revision)
		}
		entry.PublishedAt++
		b.Publish(map[string]appwire.AttentionEntry{"worker": entry}, ident)
		requireNoRosterUpdate(t, sub, "stable set repeated: %+v")
	}
}

// TestRosterWaitingKeepsFixedEventVocabulary: the roster watch's event
// vocabulary is fixed — new, needs_you, error, disappeared, and the initial
// snapshot's idle state — so a row that rests at level waiting rides the
// snapshot's idle kind with its level carrying waiting, and neither gaining
// nor spending the wake source raises a delta event.
func TestRosterWaitingKeepsFixedEventVocabulary(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	identity := func(id string) (rosterIdentity, bool) {
		return rosterIdentity{Ref: "local:" + id, InstanceID: id}, true
	}
	publish := func(level string) {
		b.Publish(map[string]appwire.AttentionEntry{"01WAIT": {ID: "01WAIT", Level: level}}, identity)
	}
	publish("waiting")
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	initial := <-sub.Updates
	if !initial.Initial || len(initial.Events) != 1 {
		t.Fatalf("initial snapshot = %+v, want one row", initial)
	}
	if event := initial.Events[0]; event.Level != "waiting" || event.Kind != "idle" {
		t.Fatalf("initial event = %+v, want level waiting under the idle kind", event)
	}
	for _, level := range []string{"idle", "waiting"} {
		publish(level)
		requireNoRosterUpdate(t, sub, "publishing %q raised a roster delta: %+v", level)
	}
}

func TestRosterRemoteClearSameRef(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	publish := func(instance string) {
		thread := appwire.Thread{
			ID: "worker", SessionID: instance, Source: "remote", Name: "worker",
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener: appwire.EvenerThread{Ref: "remote:worker", InstanceID: instance},
		}
		meta, live, ok := appThreadTreeEntries(thread)
		if !ok {
			t.Fatal("remote thread was not captured")
		}
		snapshot := navigationSnapshot{metas: []schema.SessionMeta{meta}, live: []hubcore.LiveEntry{live}}
		entries, _ := hubcore.DeriveAttention(snapshot.metas, snapshot.live, nil)
		b.Publish(entries, rosterIdentities(snapshot))
	}
	publish("before-clear")
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	initial := <-sub.Updates
	if !initial.Initial || len(initial.Events) != 1 || initial.Events[0].Ref != "remote:worker" || initial.Events[0].ID != "remote:worker" || initial.Events[0].Level != "idle" {
		t.Fatalf("remote initial snapshot=%+v", initial)
	}
	if initial.Events[0].RosterInstanceID != "before-clear" {
		t.Fatalf("remote initial instance=%q", initial.Events[0].RosterInstanceID)
	}
	// The initial is consumed before the next synchronous publication, with
	// no missing tick between the old instance and its replacement.
	publish("after-clear")
	select {
	case update := <-sub.Updates:
		if update.Initial || update.Resync || len(update.Events) != 1 || update.Events[0].Ref != "remote:worker" || update.Events[0].ID != initial.Events[0].ID || update.Events[0].Level != "idle" || update.Events[0].Kind != "new" {
			t.Fatalf("remote Clear delta=%+v, want only a new idle replacement under the stable ref", update)
		}
		if update.Events[0].RosterInstanceID != "after-clear" {
			t.Fatalf("remote replacement instance=%q", update.Events[0].RosterInstanceID)
		}
	default:
		t.Fatal("remote Clear replacement was not published")
	}
	publish("after-clear")
	requireNoRosterUpdate(t, sub, "unchanged replacement repeated an event: %+v")
}

// requireNoRosterUpdate fails when the next non-blocking read of sub finds a
// roster update, reporting it with the call site's message.
func requireNoRosterUpdate(t *testing.T, sub *rosterSubscription, format string, args ...any) {
	t.Helper()
	select {
	case update := <-sub.Updates:
		t.Fatalf(format, append(args, update)...)
	default:
	}
}
