package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// The provider controls only tool choices and awaitable progress. Delegate
// creation, watch ownership, journals and notifications use the real session.
type activityRelayAdapter struct {
	root                                 *agent.Session
	mu                                   sync.Mutex
	steps                                map[string]int
	rootReady, childReady, grandReady    chan struct{}
	childSend, grandSend, clearRootWatch chan struct{}
	rootCleared                          chan struct{}
}

func (*activityRelayAdapter) Name() string { return "openai" }
func (*activityRelayAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func activityRelayTool(name string, args any) llm.Response {
	raw, _ := json.Marshal(args)
	call := llm.ToolCallData{ID: "activity-" + name, Name: name, Type: "function", Arguments: raw}
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}
}
func (a *activityRelayAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	role := "root"
	if req.SessionID != a.root.ID() {
		resolved, err := a.root.ActivitySummary(ctx, appwire.SessionActivityReadParams{Ref: "local:" + req.SessionID})
		if err != nil {
			return llm.Response{}, err
		}
		if len(resolved.Context.Ancestors) == 1 {
			role = "child"
		} else {
			role = "grand"
		}
	}
	a.mu.Lock()
	step := a.steps[role]
	a.steps[role] = step + 1
	a.mu.Unlock()
	if (role == "root" || role == "child") && step == 0 {
		task, allowance := "activity-child-task", 1
		if role == "child" {
			task, allowance = "activity-grand-task", 0
		}
		return activityRelayTool("delegate", map[string]any{"prompt": task, "delegation_allowance": allowance}), nil
	}
	if (role == "root" || role == "child") && step == 1 {
		page, err := a.root.ListActivityDelegates(ctx, appwire.SessionActivityListParams{Ref: "local:" + req.SessionID})
		if err != nil {
			return llm.Response{}, err
		}
		if len(page.Delegates) != 1 {
			return llm.Response{}, fmt.Errorf("script expected one owned child, got %d", len(page.Delegates))
		}
		return activityRelayTool("job_watch", map[string]any{"operation": "create", "source": page.Delegates[0].DelegateID, "events": []string{"communicate"}}), nil
	}
	if role == "root" && step == 2 {
		close(a.rootReady)
		select {
		case <-a.clearRootWatch:
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
		page, err := a.root.ListActivityWatches(ctx, appwire.SessionActivityListParams{Ref: "local:" + req.SessionID})
		if err != nil {
			return llm.Response{}, err
		}
		if len(page.Watches) != 1 {
			return llm.Response{}, fmt.Errorf("script expected root watch, got %d", len(page.Watches))
		}
		return activityRelayTool("job_watch", map[string]any{"operation": "clear", "watch_id": page.Watches[0].Watch.ID}), nil
	}
	if role == "root" && step == 3 {
		close(a.rootCleared)
	}
	if role == "grand" && step == 1 {
		return activityRelayTool("exec_command", map[string]any{"command": "printf activity-job", "description": "activity fixture", "mode": "background"}), nil
	}
	if (role == "child" && step == 2) || (role == "grand" && step == 0) {
		ready, send := a.childReady, a.childSend
		if role == "grand" {
			ready, send = a.grandReady, a.grandSend
		}
		close(ready)
		select {
		case <-send:
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
		return activityRelayTool("communicate", map[string]any{"content": "activity producer delivery", "next": "send_and_continue"}), nil
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func awaitActivityRelaySignal(ctx context.Context, t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	timer := time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("%s: %v", name, ctx.Err())
	case <-timer.C:
		t.Fatalf("%s: timed out", name)
	}
}
func awaitActivityRelayNotice(ctx context.Context, t *testing.T, client *appwire.Client, target, owner string, resource appwire.SessionActivityResource) appwire.SessionActivityChangedParams {
	t.Helper()
	timer := time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	for {
		select {
		case note, ok := <-client.Notifications():
			if !ok {
				t.Fatal("notification connection closed")
			}
			if note.Method != appwire.NotifyEvenerThreadActivityChanged {
				continue
			}
			var params appwire.SessionActivityChangedParams
			if err := json.Unmarshal(note.Params, &params); err != nil {
				t.Fatal(err)
			}
			if params.ThreadID == target && params.SessionID == owner && slices.Contains(params.Resources, resource) {
				return params
			}
		case <-ctx.Done():
			t.Fatalf("no %s notice target=%s owner=%s: %v", resource, target, owner, ctx.Err())
		case <-timer.C:
			t.Fatalf("no %s notice target=%s owner=%s: timed out", resource, target, owner)
		}
	}
}

func TestSessionActivityLiveProducerRelayAndIndependentSubscribers(t *testing.T) {
	t.Parallel()
	testSessionActivityRelay(t, nil)
}

type activityRelayFixture struct {
	t                      *testing.T
	ctx                    context.Context
	cfg                    hubcore.WebConfig
	stateDir               string
	refs                   []string
	open                   func() *appwire.Client
	activity, child, grand *appwire.Client
	transcript             *appwire.Client
	adapter                *activityRelayAdapter
	subscriberCount        func(string) int
	stop                   func()
	rootID, rootRef        string
	childID, grandID       string
	physical               <-chan events.SessionEvent
	daemon                 *daemonserver.Server
	web                    *WebServer
	additive               *appwire.Client
}

func activityRelayRequestContext(ctx context.Context, t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(ctx, testwait.Budget(t))
}

func (f activityRelayFixture) requestContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return activityRelayRequestContext(f.ctx, t)
}

// call invokes invoke with a request context bounded like every relay RPC and
// fails the test when invoke returns an error.
func (f activityRelayFixture) call(invoke func(context.Context) error) {
	f.t.Helper()
	callCtx, cancelCall := f.requestContext(f.t)
	err := invoke(callCtx)
	cancelCall()
	if err != nil {
		f.t.Fatal(err)
	}
}

func testSessionActivityRelay(t *testing.T, checkpoint func(activityRelayFixture)) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	adapter := &activityRelayAdapter{steps: map[string]int{}, rootReady: make(chan struct{}), childReady: make(chan struct{}), grandReady: make(chan struct{}), childSend: make(chan struct{}), grandSend: make(chan struct{}), clearRootWatch: make(chan struct{}), rootCleared: make(chan struct{})}
	llmClient := llm.NewClient()
	llmClient.Register(adapter)
	stateDir := filepath.Join(t.TempDir(), "project-relay-0000000000")
	workDir := t.TempDir()
	sess, err := agent.NewSession(llmClient, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: stateDir, MaxSubagentDepth: 2, Sandbox: "off"})
	if err != nil {
		t.Fatal(err)
	}
	adapter.root = sess
	t.Cleanup(func() { cancel(); sess.Close() })
	rootID := sess.ID()
	rootRef := "local:" + rootID
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{})
	// Its thread histories project into each transcript's index directory
	// until closed; cleanups run last-registered first, so this runs after
	// the scripted session's stop and before the state directory is removed.
	t.Cleanup(daemon.Close)
	prepared, err := daemonserver.PrepareAppIdentityForRef("local", rootID, rootRef, sess.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(prepared, nil)
	seedDaemonStatus(daemon, daemonserver.StatusInfo{SessionID: rootID, State: "idle", WorkingDir: workDir})
	daemon.WireTranscriptHistory(sess)
	daemon.SetDescendantTranscriptPathFunc(func(id string) string { return filepath.Join(stateDir, "sessions", id+".transcript.jsonl") })
	daemon.SetThreadActivityReadFunc(sess.ActivitySummary)
	daemon.SetThreadDelegatesListFunc(sess.ListActivityDelegates)
	daemon.SetThreadJobsListFunc(sess.ListActivityJobs)
	daemon.SetThreadWatchesListFunc(sess.ListActivityWatches)
	physical := make(chan events.SessionEvent, 128)
	sess.SetDescendantEventFunc(func(event events.SessionEvent) {
		if event.Kind == events.EventSessionActivityChanged {
			physical <- event
		}
		daemon.RecordDescendantAppEvent(rootID, event)
	})
	sess.ConsumeEventsLossless(func(event events.SessionEvent) { daemonserver.BridgeEvent(daemon, event, nil) }, func() {})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: daemonHTTP.URL, SourceID: "local", ThreadID: rootID, SessionID: rootID, WorkspaceRef: rootRef, WorkingDir: workDir, StateDir: stateDir}
	var inventoryMu sync.Mutex
	inventory := []appsource.LocalDaemonEntry{{Entry: entry, SessionID: rootID}}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		inventoryMu.Lock()
		defer inventoryMu.Unlock()
		return slices.Clone(inventory)
	}, daemonHTTP.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{Roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{Entry: entry, SessionID: rootID, Status: "active"})})
	cfg.Archive = closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(cfg.HubStateRoot, "index.db")))
	cfg.Past = closeOnCleanup(t, hubcore.NewPastIndex(stateDir))
	web := NewWebServer(cfg)
	hubServer := newHubAppServerWithNavigation(cfg, sources, web.navigation, web.resolveTopLevelSessionRef)
	hubHTTP := httptest.NewServer(http.HandlerFunc(hubServer.ServeWebSocket))
	t.Cleanup(hubHTTP.Close)
	f := activityRelayFixture{
		t: t, ctx: ctx, cfg: cfg, stateDir: stateDir, adapter: adapter,
		daemon: daemon, web: web, physical: physical,
		rootID: rootID, rootRef: rootRef, subscriberCount: hubServer.SubscriberCount,
	}
	open := func() *appwire.Client {
		c := dialHubRPC(t, hubHTTP)
		t.Cleanup(func() { _ = c.Close() })
		f.call(func(callCtx context.Context) error {
			_, err := c.Initialize(callCtx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion})
			return err
		})
		return c
	}
	f.open = open
	f.activity, f.transcript = open(), open()
	f.call(func(callCtx context.Context) error {
		_, err := f.activity.ThreadRead(callCtx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true})
		return err
	})
	f.call(func(callCtx context.Context) error {
		_, err := f.transcript.ThreadRead(callCtx, appwire.ThreadReadParams{Ref: rootRef, Subscribe: true, IncludeTurns: true, ItemLimit: 40})
		return err
	})
	done := make(chan error, 1)
	go func() { _, err := sess.ProcessInput(ctx, "activity-root-task", nil); done <- err }()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			timer := time.NewTimer(testwait.Budget(t))
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				t.Error("scripted root did not stop")
			}
			sess.Close()
			inventoryMu.Lock()
			inventory = nil
			inventoryMu.Unlock()
		})
	}
	t.Cleanup(stop)
	f.stop = stop
	awaitActivityRelayReady(t, &f)
	inventoryMu.Lock()
	for _, id := range []string{f.childID, f.grandID} {
		inventory = append(inventory, appsource.LocalDaemonEntry{Entry: entry, SessionID: id, OwnerSessionID: rootID, ReadOnlyAlias: true})
	}
	inventoryMu.Unlock()
	openActivityRelayDescendants(t, &f)
	if checkpoint != nil {
		checkpoint(f)
		return
	}
	relayOpenAdditiveViews(t, &f)
	relayProjectNavigation(t, &f)
	relayDeliverGrandchildNotice(t, &f)
	relayObserveGrandchildJob(t, &f)
	relayRetireRootWatch(t, &f)
}

func awaitActivityRelayReady(t *testing.T, f *activityRelayFixture) {
	t.Helper()
	for _, ready := range []struct {
		signal chan struct{}
		name   string
	}{{f.adapter.rootReady, "root watch"}, {f.adapter.childReady, "child watch"}, {f.adapter.grandReady, "grandchild"}} {
		awaitActivityRelaySignal(f.ctx, t, ready.signal, ready.name)
	}
	f.call(func(callCtx context.Context) error {
		initialWatches, err := f.activity.ThreadWatchesList(callCtx, appwire.SessionActivityListParams{Ref: f.rootRef})
		if err != nil || len(initialWatches.Watches) != 1 {
			t.Fatalf("real initial root watch=%+v err=%v", initialWatches, err)
		}
		return nil
	})
	for _, subscriber := range []*appwire.Client{f.activity, f.transcript} {
		_ = awaitActivityRelayNotice(f.ctx, t, subscriber, f.rootID, f.rootID, appwire.SessionActivityResourceWatches)
	}
	if got := f.subscriberCount(f.rootRef); got != 2 {
		t.Fatalf("root owners=%d, want 2", got)
	}
	var subtree appwire.SessionDelegatesResponse
	var err error
	f.call(func(callCtx context.Context) error {
		subtree, err = f.activity.ThreadDelegatesList(callCtx, appwire.SessionActivityListParams{Ref: f.rootRef, Scope: appwire.SessionActivityScopeSubtree})
		return err
	})
	if len(subtree.Delegates) != 2 {
		t.Fatalf("live subtree=%+v", subtree)
	}
	for _, row := range subtree.Delegates {
		if row.ParentDelegateID == "" {
			f.childID = strings.TrimPrefix(row.ChildRef, "local:")
		} else {
			f.grandID = strings.TrimPrefix(row.ChildRef, "local:")
		}
	}
	if f.childID == "" || f.grandID == "" {
		t.Fatal("missing real descendant identities")
	}
}

func openActivityRelayDescendants(t *testing.T, f *activityRelayFixture) {
	t.Helper()
	f.child, f.grand = f.open(), f.open()
	for _, subscriber := range []struct {
		client *appwire.Client
		id     string
	}{{f.child, f.childID}, {f.grand, f.grandID}} {
		f.call(func(callCtx context.Context) error {
			_, err := subscriber.client.ThreadRead(callCtx, appwire.ThreadReadParams{Ref: "local:" + subscriber.id, Subscribe: true})
			return err
		})
	}
	f.refs = []string{f.rootRef, "local:" + f.childID, "local:" + f.grandID}
}

// relayOpenAdditiveViews sets up the additive views.
//
// One connection owns a rich root view and an additive lean child view.
// The lease explicitly keeps existing membership on both reads.
func relayOpenAdditiveViews(t *testing.T, f *activityRelayFixture) {
	t.Helper()
	f.additive = f.open()
	f.call(func(callCtx context.Context) error {
		_, err := f.additive.ThreadRead(callCtx, appwire.ThreadReadParams{Ref: f.rootRef, Subscribe: true, IncludeTurns: true, ItemLimit: 40, ReplaceSubscription: false})
		return err
	})
	f.call(func(callCtx context.Context) error {
		_, err := f.additive.ThreadRead(callCtx, appwire.ThreadReadParams{Ref: "local:" + f.childID, Subscribe: true, ReplaceSubscription: false})
		return err
	})
	for _, selected := range []struct {
		id, parent      string
		direct, subtree int
	}{{f.rootID, "", 1, 2}, {f.childID, f.rootID, 1, 1}, {f.grandID, f.childID, 0, 0}} {
		for _, scope := range []appwire.SessionActivityScope{appwire.SessionActivityScopeSession, appwire.SessionActivityScopeSubtree} {
			var page appwire.SessionDelegatesResponse
			var summary appwire.SessionActivitySummary
			var jobs appwire.SessionJobsResponse
			var watches appwire.SessionWatchesResponse
			var err error
			f.call(func(callCtx context.Context) error {
				page, err = f.activity.ThreadDelegatesList(callCtx, appwire.SessionActivityListParams{Ref: "local:" + selected.id, Scope: scope})
				return err
			})
			want := selected.direct
			if scope == appwire.SessionActivityScopeSubtree {
				want = selected.subtree
			}
			if len(page.Delegates) != want || !page.Context.AncestryKnown || page.Context.SessionID != selected.id || page.Context.RootRef != f.rootRef {
				t.Fatalf("live %s/%s: %+v", selected.id, scope, page)
			}
			parent := ""
			if selected.parent != "" {
				parent = "local:" + selected.parent
			}
			if page.Context.ParentRef != parent {
				t.Fatalf("live parent=%+v", page.Context)
			}
			f.call(func(callCtx context.Context) error {
				summary, err = f.activity.ThreadActivityRead(callCtx, appwire.SessionActivityReadParams{Ref: "local:" + selected.id, Scope: scope})
				return err
			})
			f.call(func(callCtx context.Context) error {
				jobs, err = f.activity.ThreadJobsList(callCtx, appwire.SessionActivityListParams{Ref: "local:" + selected.id, Scope: scope})
				return err
			})
			f.call(func(callCtx context.Context) error {
				watches, err = f.activity.ThreadWatchesList(callCtx, appwire.SessionActivityListParams{Ref: "local:" + selected.id, Scope: scope})
				return err
			})
			for _, context := range []appwire.SessionActivityContext{summary.Context, jobs.Context, watches.Context} {
				if context.SessionID != selected.id || context.Ref != "local:"+selected.id || context.RootRef != f.rootRef || context.ParentRef != parent || !context.AncestryKnown {
					t.Fatalf("live resource substituted owner: %+v", context)
				}
			}
		}
	}
}

func relayProjectNavigation(t *testing.T, f *activityRelayFixture) {
	t.Helper()
	var navigation navigationSourceSnapshot
	var err error
	f.call(func(callCtx context.Context) error {
		navigation, err = (webNavigationSource{web: f.web}).Capture(callCtx, "activity-generation", time.Unix(1700000000, 0))
		return err
	})
	projection, err := buildNavigationProjection(t.Context(), navigation.Inputs)
	if err != nil {
		t.Fatal(err)
	}
	rootFound := false
	for _, project := range navigation.Inputs.Tree.Projects {
		for _, tier := range []string{"current", "recent", "archived"} {
			page, err := projection.ProjectPage("", project.Key, tier, 0, 0, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range page.Sessions {
				if row.SessionID == f.childID || row.SessionID == f.grandID {
					t.Fatal("live descendants leaked into navigation")
				}
				rootFound = rootFound || row.SessionID == f.rootID
			}
		}
	}
	if !rootFound {
		t.Fatal("navigation fixture did not project its live root")
	}
}

func relayDeliverGrandchildNotice(t *testing.T, f *activityRelayFixture) {
	t.Helper()
	var watchCut uint64
	for _, record := range f.daemon.AppNotificationsAfter(0, f.rootID) {
		watchCut = max(watchCut, record.Seq)
	}
	close(f.adapter.grandSend)
	for _, subscriber := range []struct {
		client *appwire.Client
		target string
	}{{f.activity, f.rootID}, {f.transcript, f.rootID}, {f.child, f.childID}} {
		notice := awaitActivityRelayNotice(f.ctx, t, subscriber.client, subscriber.target, f.childID, appwire.SessionActivityResourceWatches)
		if notice.Ref != "local:"+subscriber.target {
			t.Fatalf("routing ref=%+v", notice)
		}
	}
	// Ancestor and exact-child notices may arrive in either order.
	additiveTargets := map[string]bool{f.rootID: false, f.childID: false}
	waitTimer := time.NewTimer(testwait.Budget(t))
	defer waitTimer.Stop()
	for remaining := 2; remaining > 0; {
		select {
		case note, ok := <-f.additive.Notifications():
			if !ok {
				t.Fatal("additive notification channel closed")
			}
			if note.Method != appwire.NotifyEvenerThreadActivityChanged {
				continue
			}
			var change appwire.SessionActivityChangedParams
			if err := json.Unmarshal(note.Params, &change); err != nil {
				t.Fatal(err)
			}
			seen, wanted := additiveTargets[change.ThreadID]
			if wanted && !seen && change.SessionID == f.childID && slices.Contains(change.Resources, appwire.SessionActivityResourceWatches) {
				if change.Ref != "local:"+change.ThreadID {
					t.Fatalf("additive routing ref=%+v", change)
				}
				additiveTargets[change.ThreadID] = true
				remaining--
			}
		case <-f.ctx.Done():
			t.Fatalf("additive memberships=%v: %v", additiveTargets, f.ctx.Err())
		case <-waitTimer.C:
			t.Fatalf("missing additive activity notices: %v", additiveTargets)
		}
	}
	waitTimer.Stop()
	if rootOwners, childOwners := f.subscriberCount(f.rootRef), f.subscriberCount("local:"+f.childID); rootOwners != 3 || childOwners != 2 {
		t.Fatalf("additive root=%d child=%d", rootOwners, childOwners)
	}
	f.call(func(callCtx context.Context) error {
		_, err := f.additive.ThreadUnsubscribe(callCtx, appwire.ThreadUnsubscribeParams{Ref: "local:" + f.childID})
		return err
	})
	if rootOwners, childOwners := f.subscriberCount(f.rootRef), f.subscriberCount("local:"+f.childID); rootOwners != 3 || childOwners != 1 {
		t.Fatalf("child release root=%d child=%d", rootOwners, childOwners)
	}
	watchChanges := 0
	for _, record := range f.daemon.AppNotificationsAfter(watchCut, f.rootID) {
		if record.Notification.Method != appwire.NotifyEvenerThreadActivityChanged {
			continue
		}
		var change appwire.SessionActivityChangedParams
		if err := json.Unmarshal(record.Notification.Params, &change); err != nil {
			t.Fatal(err)
		}
		if change.SessionID == f.childID && slices.Contains(change.Resources, appwire.SessionActivityResourceWatches) {
			watchChanges++
		}
	}
	if watchChanges != 1 {
		t.Fatalf("receiver/ancestor watch notices=%d, want one", watchChanges)
	}
	_ = awaitActivityRelayNotice(f.ctx, t, f.grand, f.grandID, f.grandID, appwire.SessionActivityResourceJobs)
}

func relayObserveGrandchildJob(t *testing.T, f *activityRelayFixture) {
	t.Helper()
	var grandJobs appwire.SessionJobsResponse
	var err error
	f.call(func(callCtx context.Context) error {
		grandJobs, err = f.activity.ThreadJobsList(callCtx, appwire.SessionActivityListParams{Ref: "local:" + f.grandID})
		return err
	})
	if len(grandJobs.Jobs) != 1 || grandJobs.Jobs[0].OwnerSessionID != f.grandID {
		t.Fatalf("real grandchild jobs=%+v", grandJobs)
	}
	waitTimer := time.NewTimer(testwait.Budget(t))
	defer waitTimer.Stop()
	for {
		select {
		case event, ok := <-f.physical:
			if !ok {
				t.Fatal("physical event channel closed")
			}
			data := event.Data.(events.SessionActivityChangedData)
			if data.SessionID == f.childID && slices.Contains(data.Resources, appwire.SessionActivityResourceWatches) {
				if event.SessionID != f.grandID {
					t.Fatalf("physical=%s logical=%s", event.SessionID, data.SessionID)
				}
				goto physicalConfirmed
			}
		case <-f.ctx.Done():
			t.Fatal("missing physical grandchild watch invalidation")
		case <-waitTimer.C:
			t.Fatal("missing physical grandchild watch invalidation")
		}
	}
physicalConfirmed:
	waitTimer.Stop()
}

func relayRetireRootWatch(t *testing.T, f *activityRelayFixture) {
	t.Helper()
	close(f.adapter.childSend)
	_ = awaitActivityRelayNotice(f.ctx, t, f.activity, f.rootID, f.rootID, appwire.SessionActivityResourceWatches)
	_ = awaitActivityRelayNotice(f.ctx, t, f.additive, f.rootID, f.rootID, appwire.SessionActivityResourceWatches)
	var watches appwire.SessionWatchesResponse
	var childWatches appwire.SessionWatchesResponse
	var ended appwire.SessionWatchesResponse
	var err error
	f.call(func(callCtx context.Context) error {
		watches, err = f.activity.ThreadWatchesList(callCtx, appwire.SessionActivityListParams{Ref: f.rootRef})
		return err
	})
	if len(watches.Watches) != 1 || watches.Watches[0].ReceiverRef != f.rootRef || watches.Watches[0].Watch.Deliveries != 1 {
		t.Fatalf("root receiver watches=%+v", watches)
	}
	f.call(func(callCtx context.Context) error {
		childWatches, err = f.activity.ThreadWatchesList(callCtx, appwire.SessionActivityListParams{Ref: "local:" + f.childID})
		return err
	})
	if len(childWatches.Watches) != 1 || childWatches.Watches[0].Watch.Deliveries != 1 {
		t.Fatalf("child receiver watches=%+v", childWatches)
	}
	f.call(func(callCtx context.Context) error {
		_, err = f.activity.ThreadUnsubscribe(callCtx, appwire.ThreadUnsubscribeParams{Ref: f.rootRef})
		return err
	})
	if got := f.subscriberCount(f.rootRef); got != 2 {
		t.Fatalf("disposing activity removed transcript owner: %d", got)
	}
	close(f.adapter.clearRootWatch)
	awaitActivityRelaySignal(f.ctx, t, f.adapter.rootCleared, "root watch clear")
	_ = awaitActivityRelayNotice(f.ctx, t, f.transcript, f.rootID, f.rootID, appwire.SessionActivityResourceWatches)
	_ = awaitActivityRelayNotice(f.ctx, t, f.additive, f.rootID, f.rootID, appwire.SessionActivityResourceWatches)
	f.call(func(callCtx context.Context) error {
		ended, err = f.transcript.ThreadWatchesList(callCtx, appwire.SessionActivityListParams{Ref: f.rootRef})
		return err
	})
	if len(ended.Watches) != 1 || ended.Watches[0].State != appwire.SessionWatchStateEnded || ended.Watches[0].Watch.Deliveries != 1 {
		t.Fatalf("ended receiver watch=%+v", ended)
	}
}

func TestSessionActivityNestedReconnect(t *testing.T) {
	t.Parallel()
	testSessionActivityRelay(t, func(f activityRelayFixture) {
		shared := f.open()
		admit := func(client *appwire.Client) {
			for index, ref := range f.refs {
				f.call(func(callCtx context.Context) error {
					_, err := client.ThreadRead(callCtx, appwire.ThreadReadParams{Ref: ref, Subscribe: true, IncludeTurns: index != 1, ItemLimit: 40, ReplaceSubscription: false})
					return err
				})
			}
		}
		counts := func(root, child, grand int) bool {
			return f.subscriberCount(f.refs[0]) == root && f.subscriberCount(f.refs[1]) == child && f.subscriberCount(f.refs[2]) == grand
		}
		admit(shared)
		peek := f.open()
		f.call(func(callCtx context.Context) error {
			_, err := peek.ThreadRead(callCtx, appwire.ThreadReadParams{Ref: f.refs[1], Subscribe: true, ReplaceSubscription: false})
			return err
		})
		if !counts(3, 3, 2) {
			t.Fatal("rich columns and lean sidebar/peek replaced another membership")
		}
		params := appwire.SessionActivityListParams{Ref: f.refs[0], Scope: appwire.SessionActivityScopeSubtree, Limit: 1}
		var first appwire.SessionDelegatesResponse
		var err error
		f.call(func(callCtx context.Context) error {
			first, err = shared.ThreadDelegatesList(callCtx, params)
			return err
		})
		if len(first.Delegates) != 1 || first.Page.NextCursor == "" {
			t.Fatalf("first actual page: %+v, %v", first, err)
		}
		params.Cursor = first.Page.NextCursor
		var second appwire.SessionDelegatesResponse
		f.call(func(callCtx context.Context) error {
			second, err = shared.ThreadDelegatesList(callCtx, params)
			return err
		})
		if len(second.Delegates) != 1 || !second.Page.Complete {
			t.Fatalf("second actual page: %+v, %v", second, err)
		}
		retained := []appwire.SessionDelegate{first.Delegates[0], second.Delegates[0]}
		if retained[0].DelegateID == retained[1].DelegateID {
			t.Fatal("observed extent contains duplicate real edges")
		}
		if err := shared.Close(); err != nil {
			t.Fatal(err)
		}
		awaitActivityRelayCondition(f.ctx, t, func() bool { return counts(2, 2, 1) }, "closed socket releases only its three memberships")
		reconnected := f.open()
		admit(reconnected)
		if !counts(3, 3, 2) {
			t.Fatal("reconnection did not restore additive membership")
		}
		params.Cursor = ""
		params.Limit = len(retained)
		var recovered appwire.SessionDelegatesResponse
		f.call(func(callCtx context.Context) error {
			recovered, err = reconnected.ThreadDelegatesList(callCtx, params)
			return err
		})
		if len(recovered.Delegates) != len(retained) || !recovered.Page.Complete {
			t.Fatalf("observed page extent did not recover: %+v, %v", recovered, err)
		}
		for index, row := range recovered.Delegates {
			if row.DelegateID != retained[index].DelegateID || row.ChildRef != retained[index].ChildRef {
				t.Fatalf("reconnect substituted actual edge: %+v", row)
			}
		}
		f.call(func(callCtx context.Context) error {
			_, err = peek.ThreadUnsubscribe(callCtx, appwire.ThreadUnsubscribeParams{Ref: f.refs[1]})
			return err
		})
		if !counts(3, 2, 2) {
			t.Fatal("closing peek released a column or sidebar membership")
		}
		assertRealNestedActivity(f.ctx, t, reconnected, f.refs, "live")
		close(f.adapter.grandSend)
		childID := strings.TrimPrefix(f.refs[1], "local:")
		grandID := strings.TrimPrefix(f.refs[2], "local:")
		pending := map[string]appwire.SessionActivityResource{
			strings.TrimPrefix(f.refs[0], "local:"): appwire.SessionActivityResourceWatches,
			childID:                                 appwire.SessionActivityResourceWatches,
			grandID:                                 appwire.SessionActivityResourceJobs,
		}
		waitTimer := time.NewTimer(testwait.Budget(t))
		defer waitTimer.Stop()
		for len(pending) > 0 {
			select {
			case notice, ok := <-reconnected.Notifications():
				if !ok {
					t.Fatal("reconnected notification channel closed")
				}
				if notice.Method != appwire.NotifyEvenerThreadActivityChanged {
					continue
				}
				var change appwire.SessionActivityChangedParams
				if err := json.Unmarshal(notice.Params, &change); err != nil {
					t.Fatal(err)
				}
				resource, wanted := pending[change.ThreadID]
				owner := childID
				if resource == appwire.SessionActivityResourceJobs {
					owner = grandID
				}
				if wanted && change.SessionID == owner && slices.Contains(change.Resources, resource) {
					if change.Ref != "local:"+change.ThreadID {
						t.Fatalf("reconnected notice substituted ref: %+v", change)
					}
					delete(pending, change.ThreadID)
				}
			case <-f.ctx.Done():
				t.Fatalf("missing actual reconnected deliveries %v: %v", pending, f.ctx.Err())
			case <-waitTimer.C:
				t.Fatalf("missing actual reconnected deliveries %v", pending)
			}
		}
		var jobs appwire.SessionJobsResponse
		f.call(func(callCtx context.Context) error {
			jobs, err = reconnected.ThreadJobsList(callCtx, appwire.SessionActivityListParams{Ref: f.refs[2]})
			return err
		})
		if len(jobs.Jobs) != 1 || jobs.Jobs[0].OwnerRef != f.refs[2] {
			t.Fatalf("real producer delivery after reconnect: %+v, %v", jobs, err)
		}
	})
}

func awaitActivityRelayCondition(ctx context.Context, t *testing.T, condition func() bool, name string) {
	t.Helper()
	// Subscriber cleanup has no public acknowledgement after a socket closes.
	// Poll that server condition, with the test context and shared wait budget
	// as tripwires.
	testwait.UntilSeen(t, name, func() (bool, string) {
		if condition() {
			return true, ""
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return false, ""
	})
}
