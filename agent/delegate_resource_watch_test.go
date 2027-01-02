package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

const expectedDelegateWatchSourceKind watch.SourceKind = 3

func TestDelegateWatch_TypedSessionShellAndDelegateSources(t *testing.T) {
	t.Parallel()
	tests := []struct {
		source string
		kind   watch.SourceKind
	}{
		{source: "self", kind: watch.SelfSession},
		{source: "job_shell", kind: watch.ConcreteJob},
		{source: "dlg_source", kind: expectedDelegateWatchSourceKind},
	}
	for _, test := range tests {
		t.Run(test.source, func(t *testing.T) {
			a, err := watch.Parse(map[string]any{
				"operation": "create",
				"source":    test.source,
				"events":    []any{"communicate"},
			})
			if err != nil {
				t.Fatalf("decode typed source %q: %v", test.source, err)
			}
			got, err := watch.NormalizeSource(a.Source)
			if err != nil {
				t.Fatalf("normalize typed source %q: %v", test.source, err)
			}
			if got.Kind != test.kind || got.Public != test.source {
				t.Fatalf("typed source %q = %#v, want kind %d and public identity", test.source, got, test.kind)
			}
		})
	}
}

func TestDelegateWatch_DelegateReceiverIsImplicit(t *testing.T) {
	a := requireDelegateWatchArgs(t)
	if a.ReceiverSessionID != "" || a.ReceiverDelegateID != "" || a.Send != nil {
		t.Fatalf("public stable watch decoded receiver routing: %#v", a)
	}
	for _, forbidden := range []string{"send", "receiver_session_id", "receiver_delegate_id"} {
		args := map[string]any{
			"operation": "create",
			"source":    "dlg_source",
			"events":    []any{"communicate"},
		}
		args[forbidden] = map[string]any{"to": "dlg_other"}
		if forbidden != "send" {
			args[forbidden] = "dlg_other"
		}
		if _, err := watch.Parse(args); err == nil {
			t.Fatalf("public watch accepted explicit %s", forbidden)
		}
	}
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	if cfg.receiverSessionID != fixture.root.ID() || cfg.receiverDelegateID != "" || !cfg.stableReceiver {
		t.Fatalf("runtime-derived stable receiver = session:%q delegate:%q stable:%t", cfg.receiverSessionID, cfg.receiverDelegateID, cfg.stableReceiver)
	}
	if public := watchResultFromConfig(cfg, false); public.Send != nil {
		t.Fatalf("public stable watch exposed internal receiver routing: %#v", public.Send)
	}
}

func TestDelegateWatch_RunEndRegistration(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	cfg := f.onlyWatchConfig(t)
	if _, err := jobWatchToolWithContext(context.Background(), f.root, map[string]any{
		"operation": "create", "source": "dlg_source", "events": []any{"communicate"},
	}, 4096); err != nil {
		t.Fatal(err)
	}
	events, err := f.sourceJM.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != jobstore.EventWatchRegistered {
		t.Fatalf("journal after equal registration: %+v", events)
	}
	bound := jobstore.FoldWatches(events)[cfg.watchID]
	const persistedHash = "sha256:e58275bcfbfc7096d852d3b5cd68e66ecc3874569133c8abcd24aa44ef1e2603"
	if bound == nil || !bound.NotifyOnRunEnd || bound.Generation != cfg.generation || bound.ConfigHash != persistedHash {
		t.Fatalf("bound registration after equal install: %+v", bound)
	}
	events[0].Watch.NotifyOnRunEnd = false
	if jobstore.FoldWatches(events)[cfg.watchID].NotifyOnRunEnd {
		t.Fatal("replay inferred a promise from the source run")
	}

	parent, err := f.source.configureStableWatchOnSource("parent", delegateWatchSourceBinding{runtime: f.root}, requireDelegateWatchArgs(t))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := f.rootJM.store.LoadWatches()
	if err != nil {
		t.Fatal(err)
	}
	if w := rows[parent.WatchID]; w == nil || !w.StableReceiver || w.NotifyOnRunEnd {
		t.Fatalf("unbound parent registration: %+v", w)
	}
}

func (f *stableWatchRuntimeFixture) attachNestedReceiver(t *testing.T) *Session {
	t.Helper()
	c := f.controller
	seedDelegateControllerRunning(t, c, "dlg_receiver", "dlg_source")
	receiver := &Session{
		id:                    c.durable["dlg_receiver"].Descriptor.ChildSessionID,
		stateDir:              c.stateDir,
		delegateController:    c,
		delegateRootSessionID: f.root.ID(),
		owningDelegateID:      "dlg_receiver",
		state:                 SessionIdle,
	}
	writer, err := transcript.NewWriter(transcriptPath(c.stateDir, receiver.ID()), transcript.Header{SessionID: receiver.ID()})
	if err != nil {
		t.Fatalf("new receiver transcript: %v", err)
	}
	receiver.attachTranscript(writer, nil)
	c.mu.Lock()
	c.live["dlg_receiver"].bindFixtureRuntime(receiver)
	c.mu.Unlock()
	return receiver
}

func TestDelegateWatch_ParentNoticeDoesNotWaitForRootResult(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeBase(t, nil)
	c := f.controller
	receiver := f.attachNestedReceiver(t)
	t.Cleanup(func() { _ = receiver.closeAttachedTranscript() })
	lease := leaseForRun("dlg_source", 1)
	binding := delegateWatchSourceBinding{runtime: f.source, lease: &lease}
	if _, err := receiver.configureStableWatchOnSource("parent", binding, requireDelegateWatchArgs(t)); err != nil {
		t.Fatal(err)
	}
	plans, err := c.FinishGeneration(lease, delegateFinish{})
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("finish: %d packets, err = %v", len(plans.deliveries), err)
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	sends := storedWatchSendEvents(t, f.sourceJM, jobstore.EventWatchSendDelivered)
	if len(sends) != 1 || !sends[0].WatchSend.EndNotice || len(c.durable[lease.delegateID].PendingDeliveries) != 1 {
		t.Fatalf("deliveries before root acknowledgement: %+v", sends)
	}
	id := watch.StableAttentionID(*sends[0].WatchSend)
	if countAttentionEntries(t, transcriptPath(c.stateDir, receiver.ID()), id) != 1 || countAttentionEntries(t, f.rootTranscriptPath, id) != 0 {
		t.Fatal("notice did not reach just the nested receiver")
	}
}

func TestDelegateWatch_ParentRequiresLeaseEdgeAndPersistedGrant(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	runtime := delegateRuntime{owner: root}
	args := delegateArgs{Task: "persist parent watch grant", WatchParent: true}
	selection, err := root.selectSubagentModel(context.Background(), args.Model, args.AgentType)
	if err != nil {
		t.Fatalf("select model: %v", err)
	}
	toolNameCeiling, _ := root.delegateEffectiveToolNameCeiling(context.Background(), selection, args, "")
	descriptor, _, err := runtime.describe(context.Background(), args, args.Task, "", nil, selection, toolNameCeiling)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	reservation, err := root.delegateController.ReserveCreate(rootDelegateActor(root.ID()), descriptor)
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if binding, err := root.delegateController.ResolveParentWatchSource(delegateActor{lease: &started.lease}); err != nil || binding.runtime != root {
		t.Fatalf("resolve persisted parent watch grant = %#v, %v", binding, err)
	}
	raw, err := os.ReadFile(filepath.Join(jobsDir(root.stateDir, root.ID()), "delegates.jsonl"))
	if err != nil {
		t.Fatalf("read delegate store: %v", err)
	}
	if !strings.Contains(string(raw), `"parent_watch_granted":true`) {
		t.Fatalf("committed descriptor omitted parent watch grant: %s", raw)
	}
	if _, _, err := root.delegateController.FailCommittedStart(
		started.lease,
		delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"),
		"construction_failed",
		nil,
	); err != nil {
		t.Fatalf("finish descriptor-only start: %v", err)
	}
}

func TestDelegateWatch_ParentGrantIsNonTransitive(t *testing.T) {
	root, _, _ := newDelegateResourceBootstrapSession(t)
	runtime := delegateRuntime{owner: root}
	describe := func(watchParent bool) map[string]any {
		t.Helper()
		args := delegateArgs{Task: "grant scope", WatchParent: watchParent}
		selection, err := root.selectSubagentModel(context.Background(), args.Model, args.AgentType)
		if err != nil {
			t.Fatalf("select model: %v", err)
		}
		toolNameCeiling, _ := root.delegateEffectiveToolNameCeiling(context.Background(), selection, args, "")
		descriptor, _, err := runtime.describe(context.Background(), args, args.Task, "", nil, selection, toolNameCeiling)
		if err != nil {
			t.Fatalf("describe: %v", err)
		}
		raw, err := json.Marshal(descriptor)
		if err != nil {
			t.Fatalf("marshal descriptor: %v", err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("unmarshal descriptor: %v", err)
		}
		return fields
	}
	granted := describe(true)
	ungranted := describe(false)
	if granted["parent_watch_granted"] != true {
		t.Fatalf("explicit grant descriptor = %#v", granted)
	}
	if _, inherited := ungranted["parent_watch_granted"]; inherited {
		t.Fatalf("ungranted descendant inherited parent watch capability: %#v", ungranted)
	}
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
	parent := &Session{id: "child-dlg_parent"}
	c.mu.Lock()
	c.durable["dlg_parent"].Descriptor.ParentWatchGranted = true
	c.live["dlg_parent"].bindFixtureRuntime(parent)
	c.mu.Unlock()
	childLease := delegateLease{delegateID: "dlg_child", generation: 1}
	if _, err := c.ResolveParentWatchSource(delegateActor{lease: &childLease}); err == nil {
		t.Fatal("child inherited its parent's parent-watch grant")
	}
	c.mu.Lock()
	c.durable["dlg_child"].Descriptor.ParentWatchGranted = true
	c.mu.Unlock()
	if binding, err := c.ResolveParentWatchSource(delegateActor{lease: &childLease}); err != nil || binding.runtime != parent {
		t.Fatalf("exact child parent-watch edge = %#v, %v", binding, err)
	}
}

func TestDelegateWatch_PreservesFiltersEveryAndCoalescing(t *testing.T) {
	jm := newStableWatchTestJobManager(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Source: "dlg_source",
		Target: watch.Caller,
		Events: []string{"assistant.tool"},
		Every:  2,
		EventFilter: &watch.EventFilter{
			ToolName: "read_file",
			Status:   "ok",
		},
		Send: &watch.Send{To: "dlg_receiver"},
	})
	for range 4 {
		onSessionEventKD(jm, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "read_file", Output: "ok"})
	}
	deliveries := jm.pendingWatchSendDeliveries()
	if len(deliveries) != 1 {
		t.Fatalf("stable watch pending slots = %d, want one latest-frame slot", len(deliveries))
	}
	state := deliveries[0].state
	if state.UpdateSeq != 2 || state.CoalescedCount != 1 {
		t.Fatalf("stable watch coalescing = seq %d count %d, want 2/1", state.UpdateSeq, state.CoalescedCount)
	}
}

func TestDelegateWatch_PreservesListInspectAndClear(t *testing.T) {
	jm := newStableWatchTestJobManager(t)
	result, err := jm.configureWatch(watch.Request{
		Source:            "dlg_source",
		Target:            watch.Caller,
		Events:            []string{"communicate"},
		ReceiverSessionID: "receiver-session",
	})
	if err != nil {
		t.Fatalf("configure stable watch: %v", err)
	}
	listed := jm.watchListToolResultForReceiverShapes("receiver-session", "")
	if listed.Count != 1 || listed.Watches[0].WatchID != result.WatchID || listed.Watches[0].Source != "dlg_source" {
		t.Fatalf("stable watch list = %#v", listed)
	}
	inspected, found := jm.inspectReceiverWatchByID(result.WatchID, "receiver-session", "")
	if !found || inspected.Source != "dlg_source" {
		t.Fatalf("stable watch inspect = %#v found=%t", inspected, found)
	}
	cleared, err := jm.clearReceiverWatchByID(result.WatchID, "receiver-session", "")
	if err != nil || cleared.Watching {
		t.Fatalf("stable watch clear = %#v err=%v", cleared, err)
	}
	fixture := newStableWatchRuntimeBase(t, nil)
	seedDelegateControllerRunning(t, fixture.controller, "dlg_receiver", "")
	result, err = fixture.sourceJM.configureWatch(watch.Request{
		Source:               "dlg_source",
		Target:               watch.Caller,
		Events:               []string{"communicate"},
		ReceiverSessionID:    "receiver-session",
		ReceiverDelegateID:   "dlg_receiver",
		StableReceiver:       true,
		ReceiverSendInternal: true,
		SourceDelegateID:     "dlg_source",
		SourceGeneration:     1,
	})
	if err != nil {
		t.Fatalf("configure delegate-owned stable watch: %v", err)
	}
	watcher := &Session{
		id:                    "receiver-session",
		owningDelegateID:      "dlg_receiver",
		delegateController:    fixture.controller,
		delegateRootSessionID: fixture.root.ID(),
		jobManager:            fixture.rootJM,
	}
	listed = watcher.watchListToolResultWithDescendantReceivers(watch.ListResult{})
	if listed.Count != 1 || listed.Watches[0].WatchID != result.WatchID {
		t.Fatalf("delegate-owned stable watch list = %#v", listed)
	}
	if inspected, found = watcher.inspectDescendantReceiverWatchByID(result.WatchID); !found || inspected.Source != "dlg_source" {
		t.Fatalf("delegate-owned stable watch inspect = %#v found=%t", inspected, found)
	}
	if cleared, found, err := watcher.clearStableReceiverWatchByID(result.WatchID); err != nil || !found || cleared.Watching {
		t.Fatalf("delegate-owned stable watch clear = %#v found=%t err=%v", cleared, found, err)
	}
}

func TestDelegateWatch_AdmissionRechecksResolvedSource(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"finish", "stop", "stale finish", "failed finish"} {
		t.Run(action, func(t *testing.T) {
			f := newStableWatchRuntimeBase(t, nil)
			c := f.controller
			actor := rootDelegateActor(f.root.ID())
			binding, err := c.ResolveStableWatchSource(actor, "dlg_source")
			if err != nil {
				t.Fatal(err)
			}
			lease := *binding.lease
			switch action {
			case "finish":
				_, err = c.FinishGeneration(lease, delegateFinish{})
			case "stop":
				_, _, _, err = c.StopSubtree(actor, "dlg_source")
			case "stale finish":
				lease.generation++
				_, err = c.FinishGeneration(lease, delegateFinish{})
			case "failed finish":
				_, err = c.FinishGeneration(lease, delegateFinish{disposition: delegatestore.DispositionCompletedNoAction})
				if !errors.Is(err, errDelegateTargetBusy) {
					t.Fatalf("unexpected finish result: %v", err)
				}
				err = nil
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.root.configureStableWatchOnSource("dlg_source", binding, requireDelegateWatchArgs(t))
			open := action == "stale finish" || action == "failed finish"
			rows, loadErr := f.sourceJM.store.LoadWatches()
			if loadErr != nil || (err == nil) != open || (len(rows) == 1) != open {
				t.Fatalf("open=%t: install err=%v, registrations=%d, load err=%v", open, err, len(rows), loadErr)
			}
		})
	}
}

func TestDelegateWatch_FinishWaitsForAdmittedJournalWork(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"replace", "clear", "durable clear", "final event"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newStableWatchRuntimeFixture(t, nil)
				c, jm := f.controller, f.sourceJM
				binding, err := c.ResolveStableWatchSource(rootDelegateActor(f.root.ID()), "dlg_source")
				if err != nil {
					t.Fatal(err)
				}
				cfg := f.onlyWatchConfig(t)
				args := requireDelegateWatchArgs(t)
				args.Every = 2
				if op == "durable clear" {
					jm.mu.Lock()
					key, _, _ := jm.watchConfigByIDLocked(cfg.watchID)
					jm.watches.Remove(key)
					jm.mu.Unlock()
				}
				gate := make(chan struct{})
				release := func() { close(gate) }
				if op == "final event" {
					release = jm.beginWatchPersistence()
				} else {
					appendEvents := jm.appendEvents
					jm.appendEvents = func(es []jobstore.Event) error {
						<-gate
						return appendEvents(es)
					}
				}
				written := make(chan error, 1)
				go func() {
					var err error
					switch op {
					case "replace":
						_, err = f.root.configureStableWatchOnSource("dlg_source", binding, args)
					case "clear":
						_, err = jm.clearReceiverWatchByID(cfg.watchID, f.root.ID(), "")
					case "durable clear":
						_, err = jm.clearWatchByID(cfg.watchID)
					case "final event":
						onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "final", EndTurn: true})
					}
					written <- err
				}()
				synctest.Wait()
				if len(written) != 0 {
					t.Fatalf("did not reach persistence barrier: %v", <-written)
				}
				finished := make(chan error, 1)
				go func() {
					_, err := c.FinishGeneration(*binding.lease, delegateFinish{})
					finished <- err
				}()
				synctest.Wait()
				c.mu.Lock()
				open := c.durable["dlg_source"].CurrentRunOpen
				c.mu.Unlock()
				if !open || len(finished) != 0 {
					t.Error("finish crossed an admitted source write")
				}
				cleared := make(chan error, 1)
				if op == "final event" {
					if _, err := f.root.configureStableWatchOnSource("dlg_source", binding, args); !errors.Is(err, errDelegateTargetBusy) {
						t.Errorf("registration during finish: %v", err)
					}
					go func() {
						_, err := jm.clearReceiverWatchByID(cfg.watchID, f.root.ID(), "")
						cleared <- err
					}()
					synctest.Wait()
					if len(cleared) != 0 {
						t.Error("late clear crossed the finish seal")
					}
				}
				release()
				if err := errors.Join(<-written, <-finished); err != nil {
					t.Fatal(err)
				}
				if op == "final event" {
					if err := <-cleared; err != nil {
						t.Fatal(err)
					}
					f.requireOnePending(t)
				}
			})
		})
	}
}

func TestDelegateWatch_EnqueueFsyncPrecedesCursorAdvance(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	originalAppend := fixture.sourceJM.appendEvent
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if event.Kind != jobstore.EventWatchSendPending {
			return originalAppend(event)
		}
		close(entered)
		<-release
		return originalAppend(event)
	}
	done := make(chan struct{})
	go func() {
		onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "durable frame"})
		close(done)
	}()
	<-entered
	pendingBeforeFsync := len(fixture.sourceJM.pendingWatchSendDeliveries())
	if pendingBeforeFsync != 0 {
		close(release)
		<-done
		t.Fatalf("watch cursor advanced before pending-frame fsync: pending=%d", pendingBeforeFsync)
	}
	fixture.controller.mu.Lock()
	enqueuesBeforeFsync := len(fixture.controller.watchEnqueues)
	deliveriesBeforeFsync := len(fixture.controller.watchDeliveries)
	fixture.controller.mu.Unlock()
	if enqueuesBeforeFsync != 1 || deliveriesBeforeFsync != 0 {
		close(release)
		<-done
		t.Fatalf("receipt phase before source fsync = enqueue:%d delivery:%d, want 1/0", enqueuesBeforeFsync, deliveriesBeforeFsync)
	}
	close(release)
	<-done
	if pending := fixture.sourceJM.pendingWatchSendDeliveries(); len(pending) != 1 {
		t.Fatalf("durable pending frames = %d, want 1", len(pending))
	} else if pending[0].state.SourceDelegateID != "dlg_source" || pending[0].state.SourceDelegateGeneration != 1 {
		t.Fatalf("durable stable source binding = %q/%d, want dlg_source/1", pending[0].state.SourceDelegateID, pending[0].state.SourceDelegateGeneration)
	}
	fixture.controller.mu.Lock()
	enqueuesAfterFsync := len(fixture.controller.watchEnqueues)
	deliveriesAfterFsync := len(fixture.controller.watchDeliveries)
	fixture.controller.mu.Unlock()
	if enqueuesAfterFsync != 0 || deliveriesAfterFsync != 1 {
		t.Fatalf("receipt phase after source fsync = enqueue:%d delivery:%d, want 0/1", enqueuesAfterFsync, deliveriesAfterFsync)
	}
}

func TestDelegateWatch_ControllerReceiptRunsAfterJobManagerUnlock(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	boundaries := 0
	fixture.sourceJM.watchReceiptBoundary = func() {
		boundaries++
		if !fixture.sourceJM.watchPersistMu.TryLock() {
			t.Fatal("stable watch entered the delegate controller while holding the job-manager persistence lock")
		}
		fixture.sourceJM.watchPersistMu.Unlock()
	}

	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "lock order"})
	if boundaries != 2 {
		t.Fatalf("controller receipt boundaries = %d, want enqueue admission and completion", boundaries)
	}
}

func TestDelegateWatch_ReceiverFsyncPrecedesDeliveredAck(t *testing.T) {
	fs := newAttentionSyncBarrierFS()
	fixture := newStableWatchRuntimeFixture(t, fs)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "receiver barrier"})
	pending := fixture.requireOnePending(t)
	fs.arm()
	done := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.drainWatchSends("")
		done <- err
	}()
	<-fs.syncEntered
	eventsBefore, err := fixture.sourceJM.store.LoadEvents()
	if err != nil {
		t.Fatalf("load watch journal: %v", err)
	}
	for _, event := range eventsBefore {
		if event.Kind == jobstore.EventWatchSendDelivered {
			fs.release()
			<-done
			t.Fatal("source acknowledgement preceded receiver durability barrier")
		}
	}
	if fold, err := attentionfold.Read(fixture.rootTranscriptPath, fixture.root.ID()); err != nil {
		fs.release()
		<-done
		t.Fatalf("fold receiver transcript at fsync barrier: %v", err)
	} else if _, ok := fold.Content[watch.StableAttentionID(pending.state)]; !ok {
		fs.release()
		<-done
		t.Fatal("receiver attention was not present at its durability barrier")
	}
	fs.release()
	if err := <-done; err != nil {
		t.Fatalf("deliver watch frame: %v", err)
	}
	if pending := fixture.sourceJM.pendingWatchSendDeliveries(); len(pending) != 0 {
		t.Fatalf("source cursor remained pending after receiver fsync: %#v", pending)
	}
}

func TestDelegateWatch_SourceAcknowledgementWaitsForRootWakeArm(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "ordered receiver wake"})
	ackEntered := make(chan struct{}, 1)
	releaseAck := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(releaseAck)
		}
	}()
	originalAppend := fixture.sourceJM.appendEvent
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if event.Kind == jobstore.EventWatchSendDelivered {
			ackEntered <- struct{}{}
			<-releaseAck
		}
		return originalAppend(event)
	}
	wakes := make(chan struct{}, 1)
	fixture.root.SetNotifyFunc(func() { wakes <- struct{}{} })
	done := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.drainWatchSends("")
		done <- err
	}()
	<-ackEntered
	select {
	case <-wakes:
	default:
		close(releaseAck)
		released = true
		<-done
		t.Fatal("source acknowledgement began before root attention was armed")
	}
	if receipt := fixture.sourceJM.stableWatchReceipt(fixture.requireOnePending(t).state.DeliveryID); receipt == nil {
		close(releaseAck)
		released = true
		<-done
		t.Fatal("source acknowledgement released its receipt before durable settlement")
	}
	close(releaseAck)
	released = true
	if err := <-done; err != nil {
		t.Fatalf("deliver watch frame: %v", err)
	}
}

func TestDelegateWatch_LaterCoalescedUpdateSurvivesEarlierAck(t *testing.T) {
	t.Parallel()
	key := jobstore.WatchSendKey{
		VisibleSessionID:        "source-session",
		WatchID:                 "watch-stable",
		WatchTarget:             "dlg_source",
		ResolvedWatchedIdentity: "dlg_source",
		ResolvedSendTo:          "dlg_receiver",
		WatchGeneration:         "wg_stable",
	}
	events := []jobstore.Event{
		{Kind: jobstore.EventWatchSendPending, Seq: 1, WatchSend: &jobstore.WatchSendState{Key: key, DeliveryID: "wd_old", UpdateSeq: 1, Frame: "old"}},
		{Kind: jobstore.EventWatchSendPending, Seq: 2, WatchSend: &jobstore.WatchSendState{Key: key, DeliveryID: "wd_new", UpdateSeq: 2, Frame: "new"}},
		{Kind: jobstore.EventWatchSendDelivered, Seq: 3, WatchSend: &jobstore.WatchSendState{Key: key, DeliveryID: "wd_old", UpdateSeq: 1}},
	}
	got := jobstore.FoldWatchSends(events).Pending[key]
	if got == nil || got.DeliveryID != "wd_new" || got.UpdateSeq != 2 || got.Frame != "new" {
		t.Fatalf("later coalesced update lost after earlier ack: %#v", got)
	}
}

func TestDelegateWatch_CoalescingRetainsInflightReceiverReceipt(t *testing.T) {
	fs := newAttentionSyncBarrierFS()
	fixture := newStableWatchRuntimeFixture(t, fs)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "old frame"})
	old := fixture.requireOnePending(t).state
	wakes := make(chan struct{}, 1)
	fixture.root.SetNotifyFunc(func() { wakes <- struct{}{} })
	fs.arm()
	done := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.drainWatchSends("")
		done <- err
	}()
	<-fs.syncEntered
	released := false
	defer func() {
		if !released {
			fs.release()
		}
	}()

	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "new frame"})
	newer := fixture.requireOnePending(t).state
	fixture.controller.mu.Lock()
	liveReceipts := len(fixture.controller.watchDeliveries)
	fixture.controller.mu.Unlock()
	if liveReceipts != 2 {
		t.Fatalf("controller delivery receipts during coalescing = %d, want old in-flight plus replacement", liveReceipts)
	}
	result, _, _, err := fixture.controller.StopSubtree(rootDelegateActor(fixture.root.ID()), "dlg_source")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	stop := fixture.controller.stopForResult(result)
	if got := len(stop.watchDeliveries); got != 2 {
		t.Fatalf("stop captured watch delivery receipts = %d, want 2", got)
	}

	fs.release()
	released = true
	if err := <-done; err != nil {
		t.Fatalf("release in-flight receiver append: %v", err)
	}
	select {
	case <-wakes:
	default:
		t.Fatal("durable coalesced receiver attention was stranded after receipt release")
	}
	eventsLog := loadJobStoreEvents(t, fixture.sourceJM)
	delivered := 0
	for _, event := range eventsLog {
		if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.DeliveryID == old.DeliveryID && event.WatchSend.UpdateSeq == old.UpdateSeq {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("old source acknowledgements before receiver wake = %d, want exactly 1", delivered)
	}
	pending, err := fixture.sourceJM.store.LoadWatchSends()
	if err != nil {
		t.Fatalf("load watch sends after old acknowledgement: %v", err)
	}
	current := pending.Pending[newer.Key]
	if current == nil || current.DeliveryID != newer.DeliveryID || current.UpdateSeq != newer.UpdateSeq {
		t.Fatalf("newer coalesced cursor after old acknowledgement = %#v, want delivery %q seq %d", current, newer.DeliveryID, newer.UpdateSeq)
	}
	fixture.root.attentionMu.Lock()
	_, armed := fixture.root.rootAttentionWakeIDs[watch.StableAttentionID(old)]
	fixture.root.attentionMu.Unlock()
	if !armed {
		t.Fatalf("coalesced receiver attention %q was not armed", watch.StableAttentionID(old))
	}
}

func TestDelegateWatch_SupersededAckFailureRetainsArmedAttentionBeforeCurrentCursor(t *testing.T) {
	fs := newAttentionSyncBarrierFS()
	fixture := newStableWatchRuntimeFixture(t, fs)
	wakes := make(chan struct{}, 2)
	fixture.root.SetNotifyFunc(func() { wakes <- struct{}{} })
	old, newer, originalAppend := seedSupersededStableWatchAckFailure(t, fixture, fs)

	select {
	case <-wakes:
	default:
		t.Fatal("failed old source acknowledgement did not retain already-armed receiver attention")
	}
	if receipt := fixture.sourceJM.stableWatchReceipt(old.DeliveryID); receipt == nil {
		t.Fatal("failed old source acknowledgement released its delivery receipt")
	}
	if !fixture.source.sessionWorkPending() {
		t.Fatal("failed old source acknowledgement disappeared from session work-pending")
	}

	newAckEntered := make(chan struct{}, 1)
	releaseNewAck := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(releaseNewAck)
		}
	}()
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, newer) {
			newAckEntered <- struct{}{}
			<-releaseNewAck
		}
		return originalAppend(event)
	}
	done := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.drainWatchSends("")
		done <- err
	}()
	<-newAckEntered

	eventsAtNewAck := loadJobStoreEvents(t, fixture.sourceJM)
	oldAcknowledgements := countExactWatchSendEvents(eventsAtNewAck, jobstore.EventWatchSendDelivered, old)
	oldReceipt := fixture.sourceJM.stableWatchReceipt(old.DeliveryID)
	newReceipt := fixture.sourceJM.stableWatchReceipt(newer.DeliveryID)
	folded, err := fixture.sourceJM.store.LoadWatchSends()
	if err != nil {
		close(releaseNewAck)
		released = true
		<-done
		t.Fatalf("load watch sends at newer acknowledgement: %v", err)
	}
	current := folded.Pending[newer.Key]
	fixture.root.attentionMu.Lock()
	_, oldArmed := fixture.root.rootAttentionWakeIDs[watch.StableAttentionID(old)]
	fixture.root.attentionMu.Unlock()
	close(releaseNewAck)
	released = true
	if err := <-done; err != nil {
		t.Fatalf("redrain stable watch sends: %v", err)
	}

	if oldAcknowledgements != 1 {
		t.Fatalf("old source acknowledgements before current cursor = %d, want exactly 1", oldAcknowledgements)
	}
	if oldReceipt != nil {
		t.Fatal("old delivery receipt remained held after exact acknowledgement retry")
	}
	if newReceipt == nil {
		t.Fatal("current delivery receipt released before its blocked acknowledgement")
	}
	if current == nil || current.DeliveryID != newer.DeliveryID || current.UpdateSeq != newer.UpdateSeq {
		t.Fatalf("newer cursor during old acknowledgement retry = %#v, want delivery %q seq %d", current, newer.DeliveryID, newer.UpdateSeq)
	}
	if !oldArmed {
		t.Fatalf("old attention %q was not armed after exact acknowledgement retry", watch.StableAttentionID(old))
	}
}

func TestDelegateWatch_ConcurrentRedrainsClaimSupersededAckOnce(t *testing.T) {
	fs := newAttentionSyncBarrierFS()
	fixture := newStableWatchRuntimeFixture(t, fs)
	old, newer, originalAppend := seedSupersededStableWatchAckFailure(t, fixture, fs)
	cfg := fixture.onlyWatchConfig(t)
	beforeSnapshot, _ := fixture.sourceJM.observeWatchByID(cfg.watchID)
	deliveriesBefore := beforeSnapshot.Accounting.Deliveries()

	oldAckEntered := make(chan struct{}, 2)
	releaseOldAck := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(releaseOldAck)
		}
		fixture.sourceJM.appendEvent = originalAppend
	}()
	stopAfterRetry := errors.New("stop after exact retry")
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, old) {
			oldAckEntered <- struct{}{}
			<-releaseOldAck
			return originalAppend(event)
		}
		if exactWatchSendEvent(event, jobstore.EventWatchSendPending, newer) {
			return stopAfterRetry
		}
		return originalAppend(event)
	}
	drain := func(done chan<- error) {
		_, err := fixture.sourceJM.drainWatchSends("")
		done <- err
	}
	firstDone := make(chan error, 1)
	go drain(firstDone)
	<-oldAckEntered
	secondDone := make(chan error, 1)
	go drain(secondDone)
	secondFinished := false
	var secondErr error
	select {
	case <-oldAckEntered:
	case secondErr = <-secondDone:
		secondFinished = true
	}
	close(releaseOldAck)
	released = true
	firstErr := <-firstDone
	if !secondFinished {
		secondErr = <-secondDone
	}
	if !errors.Is(firstErr, stopAfterRetry) || secondErr != nil {
		t.Fatalf("concurrent redrain errors = first:%v second:%v, want first current delivery stopped and second claimed", firstErr, secondErr)
	}

	eventsLog := loadJobStoreEvents(t, fixture.sourceJM)
	if got := countExactWatchSendEvents(eventsLog, jobstore.EventWatchSendDelivered, old); got != 1 {
		t.Fatalf("concurrent old source acknowledgements = %d, want exactly 1", got)
	}
	afterSnapshot, _ := fixture.sourceJM.observeWatchByID(cfg.watchID)
	deliveriesAfter := afterSnapshot.Accounting.Deliveries()
	if deliveriesAfter != deliveriesBefore+1 {
		t.Fatalf("concurrent old delivery budget = %d, want %d", deliveriesAfter, deliveriesBefore+1)
	}
	if receipt := fixture.sourceJM.stableWatchReceipt(old.DeliveryID); receipt != nil {
		t.Fatal("old delivery receipt remained held after claimed acknowledgement")
	}
	folded, err := fixture.sourceJM.store.LoadWatchSends()
	if err != nil {
		t.Fatalf("load newer cursor after concurrent retry: %v", err)
	}
	current := folded.Pending[newer.Key]
	if current == nil || current.DeliveryID != newer.DeliveryID || current.UpdateSeq != newer.UpdateSeq {
		t.Fatalf("newer cursor after concurrent retry = %#v, want delivery %q seq %d", current, newer.DeliveryID, newer.UpdateSeq)
	}
}

func TestDelegateWatch_RetryAddedDuringClaimSettlesBeforeCurrentCursor(t *testing.T) {
	fs := newAttentionSyncBarrierFS()
	fixture := newStableWatchRuntimeFixture(t, fs)
	retryA, staleB, originalAppend := seedSupersededStableWatchAckFailure(t, fixture, fs)
	cfg := fixture.onlyWatchConfig(t)

	retryAAckEntered := make(chan struct{}, 1)
	releaseRetryAAck := make(chan struct{})
	currentAckEntered := make(chan struct{}, 1)
	releaseCurrentAck := make(chan struct{})
	releasedRetryA := false
	releasedCurrent := false
	defer func() {
		if !releasedRetryA {
			close(releaseRetryAAck)
		}
		if !releasedCurrent {
			close(releaseCurrentAck)
		}
		fixture.sourceJM.appendEvent = originalAppend
	}()
	staleBAckFailure := errors.New("second stale source acknowledgement failed")
	var staleBAckFailed atomic.Bool
	var current jobstore.WatchSendState
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, retryA) {
			retryAAckEntered <- struct{}{}
			<-releaseRetryAAck
		}
		if exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, staleB) && staleBAckFailed.CompareAndSwap(false, true) {
			return staleBAckFailure
		}
		if exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, current) {
			currentAckEntered <- struct{}{}
			<-releaseCurrentAck
		}
		return originalAppend(event)
	}

	fs.rearm()
	staleBDone := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.deliverStableWatchSend(cfg, staleB, false)
		staleBDone <- err
	}()
	<-fs.syncEntered
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "current frame"})
	current = fixture.requireOnePending(t).state

	drainDone := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.drainWatchSends("")
		drainDone <- err
	}()
	<-retryAAckEntered
	fs.release()
	if err := <-staleBDone; !errors.Is(err, staleBAckFailure) {
		close(releaseRetryAAck)
		releasedRetryA = true
		<-drainDone
		t.Fatalf("second stale delivery error = %v, want %v", err, staleBAckFailure)
	}
	close(releaseRetryAAck)
	releasedRetryA = true
	<-currentAckEntered

	eventsAtCurrentAck := loadJobStoreEvents(t, fixture.sourceJM)
	staleBAcknowledgements := countExactWatchSendEvents(eventsAtCurrentAck, jobstore.EventWatchSendDelivered, staleB)
	staleBReceipt := fixture.sourceJM.stableWatchReceipt(staleB.DeliveryID)
	close(releaseCurrentAck)
	releasedCurrent = true
	if err := <-drainDone; err != nil {
		t.Fatalf("drain after retry added during claim: %v", err)
	}

	if staleBAcknowledgements != 1 {
		t.Fatalf("second stale source acknowledgements before current cursor = %d, want exactly 1", staleBAcknowledgements)
	}
	if staleBReceipt != nil {
		t.Fatal("second stale delivery receipt remained held at current cursor acknowledgement")
	}
}

func TestDelegateWatch_RestartRepairsReceiverDurableSourceUnacked(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "crash repair"})
	pending := fixture.requireOnePending(t)
	if !pending.state.StableReceiver || pending.state.ReceiverSessionID != fixture.root.ID() {
		t.Fatalf("stable pending identity = %#v", pending.state)
	}
	sourceAckFailure := errors.New("source delivered acknowledgement failed")
	originalAppend := fixture.sourceJM.appendEvent
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if event.Kind == jobstore.EventWatchSendDelivered {
			return sourceAckFailure
		}
		return originalAppend(event)
	}
	if _, err := fixture.sourceJM.drainWatchSends(""); !errors.Is(err, sourceAckFailure) {
		t.Fatalf("first delivery error = %v, want %v", err, sourceAckFailure)
	}
	if got := countAttentionEntries(t, fixture.rootTranscriptPath, watch.StableAttentionID(pending.state)); got != 1 {
		t.Fatalf("receiver attention count after failed source ack = %d, want 1", got)
	}
	fixture.sourceJM.releaseStableWatchReceipt(pending.state.DeliveryID)
	if err := fixture.sourceJM.closeStoreOnly(); err != nil {
		t.Fatalf("close source journal: %v", err)
	}
	fixture.sourceJM = nil
	if err := fixture.root.closeAttachedTranscript(); err != nil {
		t.Fatalf("close receiver transcript: %v", err)
	}
	if err := fixture.controller.store.Close(); err != nil {
		t.Fatalf("close delegate controller: %v", err)
	}
	seedBootstrapControllerJournal(t, fixture)
	fresh := &Session{
		id:       fixture.root.ID(),
		stateDir: fixture.controller.stateDir,
		cfg: SessionConfig{
			MaxConcurrentDelegateTurns: 2,
		},
		state: SessionIdle,
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap stable watch repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.delegateController.store.Close() })
	if got := countAttentionEntries(t, fixture.rootTranscriptPath, watch.StableAttentionID(pending.state)); got != 1 {
		t.Fatalf("receiver attention count after restart repair = %d, want 1", got)
	}
	restarted, err := jobstore.Open(filepath.Join(jobsDir(fixture.controller.stateDir, fixture.source.ID()), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open repaired source journal: %v", err)
	}
	defer restarted.Close()
	folded, err := restarted.LoadWatchSends()
	if err != nil {
		t.Fatalf("fold repaired source journal: %v", err)
	}
	if len(folded.Pending) != 0 {
		t.Fatalf("source pending after restart repair = %#v", folded.Pending)
	}

	t.Run("cold arm failure retains source", func(t *testing.T) {
		fixture := newStableWatchRuntimeBase(t, nil)
		seedDelegateControllerIdle(t, fixture.controller, "dlg_receiver", "dlg_source")
		receiverID := fixture.controller.durable["dlg_receiver"].Descriptor.ChildSessionID
		transcripttest.SeedTranscript(t, fixture.controller.stateDir, schema.SessionMeta{ID: receiverID})
		if _, err := fixture.sourceJM.configureWatch(watch.Request{
			Source:               "dlg_source",
			Target:               watch.Caller,
			Events:               []string{"communicate"},
			ReceiverSessionID:    receiverID,
			ReceiverDelegateID:   "dlg_receiver",
			StableReceiver:       true,
			ReceiverSendInternal: true,
			SourceDelegateID:     "dlg_source",
			SourceGeneration:     1,
		}); err != nil {
			t.Fatalf("configure cold receiver watch: %v", err)
		}
		onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "cold arm retry"})
		pending := fixture.requireOnePending(t)
		if err := fixture.controller.store.Close(); err != nil {
			t.Fatalf("close controller before cold arm: %v", err)
		}
		if _, err := fixture.sourceJM.drainWatchSends(""); err == nil {
			t.Fatal("cold watch arm unexpectedly succeeded with closed delegate journal")
		}
		if got := fixture.sourceJM.pendingWatchSendDeliveries(); len(got) != 1 || got[0].state.DeliveryID != pending.state.DeliveryID {
			t.Fatalf("failed cold watch arm source = %#v, want exact pending delivery", got)
		}
		if receipt := fixture.sourceJM.stableWatchReceipt(pending.state.DeliveryID); receipt == nil {
			t.Fatal("failed cold watch arm released its delivery receipt")
		}
		requireOnlyStableWatchReceipts(t, fixture, pending.state.DeliveryID)
		reopened, err := delegatestore.Open(fixture.controllerStorePath)
		if err != nil {
			t.Fatalf("reopen delegate journal: %v", err)
		}
		restarted, err := openDelegateTreeController(delegateTreeControllerConfig{
			store:         reopened,
			rootRuntime:   fixture.root,
			rootSessionID: fixture.root.ID(),
			stateDir:      fixture.controller.stateDir,
			turnLimit:     2,
			driveLimit:    1,
			now:           fixture.controller.now,
		})
		if err != nil {
			_ = reopened.Close()
			t.Fatalf("restart delegate controller: %v", err)
		}
		t.Cleanup(func() { _ = restarted.store.Close() })
		fixture.root.delegateController = restarted
		fixture.source.delegateController = restarted
		fixture.sourceJM.watchTree = restarted
		if _, err := fixture.sourceJM.drainWatchSends(""); err != nil {
			t.Fatalf("retry cold watch arm: %v", err)
		}
		if got := fixture.sourceJM.pendingWatchSendDeliveries(); len(got) != 0 {
			t.Fatalf("retried cold watch source remained pending: %#v", got)
		}
		requireOnlyStableWatchReceipts(t, fixture)
		if got := restarted.attentionCauses.Union([]string{watch.StableAttentionID(pending.state)}); got != nil {
			t.Fatalf("cold retry re-registered an accepted frame's cause: %+v", got)
		}
		restarted.mu.Lock()
		armed := restarted.durable["dlg_receiver"].NeedsAttention
		restarted.mu.Unlock()
		if !armed {
			t.Fatal("retried cold watch attention was not journaled")
		}
	})
}

func TestDelegateWatch_RestartRepairsSupersededReceiverDurableSourceUnacked(t *testing.T) {
	fs := newAttentionSyncBarrierFS()
	fixture := newStableWatchRuntimeFixture(t, fs)
	old, newer, _ := seedSupersededStableWatchAckFailure(t, fixture, fs)
	if got := countAttentionEntries(t, fixture.rootTranscriptPath, watch.StableAttentionID(old)); got != 1 {
		t.Fatalf("old receiver attention count after failed source ack = %d, want 1", got)
	}
	if got := countExactWatchSendEvents(loadJobStoreEvents(t, fixture.sourceJM), jobstore.EventWatchSendDelivered, old); got != 0 {
		t.Fatalf("old source acknowledgements before restart = %d, want 0", got)
	}
	fixture.sourceJM.releaseStableWatchReceipt(old.DeliveryID)
	fixture.sourceJM.releaseStableWatchReceipt(newer.DeliveryID)
	if err := fixture.sourceJM.closeStoreOnly(); err != nil {
		t.Fatalf("close source journal: %v", err)
	}
	fixture.sourceJM = nil
	if err := fixture.root.closeAttachedTranscript(); err != nil {
		t.Fatalf("close receiver transcript: %v", err)
	}
	if err := fixture.controller.store.Close(); err != nil {
		t.Fatalf("close delegate controller: %v", err)
	}
	seedBootstrapControllerJournal(t, fixture)
	fresh := &Session{
		id:       fixture.root.ID(),
		stateDir: fixture.controller.stateDir,
		cfg: SessionConfig{
			MaxConcurrentDelegateTurns: 2,
		},
		state: SessionIdle,
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap superseded stable watch repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.delegateController.store.Close() })
	if got := countAttentionEntries(t, fixture.rootTranscriptPath, watch.StableAttentionID(old)); got != 1 {
		t.Fatalf("old receiver attention count after restart repair = %d, want 1", got)
	}
	if got := countAttentionEntries(t, fixture.rootTranscriptPath, watch.StableAttentionID(newer)); got != 1 {
		t.Fatalf("new receiver attention count after restart repair = %d, want 1", got)
	}
	restarted, err := jobstore.Open(filepath.Join(jobsDir(fixture.controller.stateDir, fixture.source.ID()), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open repaired source journal: %v", err)
	}
	defer restarted.Close()
	eventsLog, err := restarted.LoadEvents()
	if err != nil {
		t.Fatalf("load repaired source journal: %v", err)
	}
	if got := countExactWatchSendEvents(eventsLog, jobstore.EventWatchSendDelivered, old); got != 1 {
		t.Fatalf("old source acknowledgements after restart repair = %d, want exactly 1", got)
	}
	if got := countExactWatchSendEvents(eventsLog, jobstore.EventWatchSendDelivered, newer); got != 1 {
		t.Fatalf("new source acknowledgements after restart repair = %d, want exactly 1", got)
	}
}

func TestDelegateWatch_StopDiscardsQueuedRootParentFrame(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeBase(t, nil)
	c, jm := f.controller, f.rootJM
	path := transcriptPath(c.stateDir, f.source.ID())
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: f.source.ID()})
	if err != nil {
		t.Fatal(err)
	}
	f.source.attachTranscript(writer, nil)
	t.Cleanup(func() { _ = f.source.closeAttachedTranscript() })
	if _, err := f.source.configureStableWatchOnSource("parent", delegateWatchSourceBinding{runtime: f.root}, requireDelegateWatchArgs(t)); err != nil {
		t.Fatal(err)
	}
	match := func(message string) jobstore.WatchSendState {
		t.Helper()
		onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: message})
		pending := jm.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending root frames = %d", len(pending))
		}
		return pending[0].state
	}
	before := match("before stop")
	if _, _, _, err := c.StopSubtree(rootDelegateActor(f.root.ID()), "dlg_source"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.FinishGeneration(leaseForRun("dlg_source", 1), delegateFinish{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.drainStop(ctx, c.stop, f.root); err != nil {
		t.Fatal(err)
	}
	if got := countExactWatchSendEvents(loadJobStoreEvents(t, jm), jobstore.EventWatchSendDropped, before); got != 1 {
		t.Fatalf("pre-stop frame drops = %d, want 1", got)
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.durable["dlg_source"].NeedsAttention || countAttentionEntries(t, path, watch.StableAttentionID(before)) != 0 {
		t.Fatal("a pre-stop root frame woke the stopped child")
	}
	after := match("after stop")
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after.Key != before.Key || after.UpdateSeq <= before.UpdateSeq || countAttentionEntries(t, path, watch.StableAttentionID(after)) != 1 {
		t.Fatal("unbound parent watch did not deliver the next match")
	}
}

func TestDelegateWatch_StopBoundEndpoints(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		sourceOnly   bool
		receiverOnly bool
		publishing   bool
		restart      bool
	}{
		{name: "source only", sourceOnly: true},
		{name: "interrupted source only", sourceOnly: true, restart: true},
		{name: "receiver only", receiverOnly: true},
		{name: "interrupted receiver only", receiverOnly: true, restart: true},
		{name: "subtree with publisher", publishing: true},
		{name: "interrupted stop", restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStableWatchRuntimeBase(t, nil)
			c := f.controller
			receiverID, sessionID := "", f.root.ID()
			if !tc.sourceOnly {
				receiverID = "dlg_receiver"
				seedDelegateControllerRunning(t, c, receiverID, "dlg_source")
				sessionID = c.durable[receiverID].Descriptor.ChildSessionID
				transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: sessionID})
			}
			if _, err := f.sourceJM.configureWatch(watch.Request{
				Source: "dlg_source", Target: watch.Caller, Events: []string{"communicate"},
				ReceiverSessionID: sessionID, ReceiverDelegateID: receiverID, StableReceiver: true,
				ReceiverSendInternal: true, SourceDelegateID: "dlg_source", SourceGeneration: 1,
			}); err != nil {
				t.Fatal(err)
			}
			onSessionEventKD(f.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "before stop"})
			head := f.requireOnePending(t).state
			if tc.restart {
				// These old rows carry no run-end promise. Only the bound one
				// belongs to receiver cleanup, even when neither owes a frame.
				for _, id := range []string{"watch_bound", "watch_unbound"} {
					config := &jobstore.WatchConfigSnapshot{ReceiverDelegateID: receiverID, ReceiverSessionID: sessionID, StableReceiver: true}
					if id == "watch_bound" {
						config.SourceDelegateID, config.SourceDelegateGeneration = "dlg_source", 1
					}
					if err := f.sourceJM.store.Append(jobstore.Event{
						Kind: jobstore.EventWatchRegistered, WatchID: id, TS: c.now(),
						Watch: &jobstore.WatchEvent{Generation: "old", OwnerSessionID: f.source.ID(), VisibleSessionID: f.source.ID(), Target: "self", ConfigHash: id, Config: config},
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			var publisher watch.Receipt
			if tc.publishing {
				var err error
				publisher, err = c.AcquireWatch(head)
				if err != nil {
					t.Fatal(err)
				}
			}
			actor, target := rootDelegateActor(f.root.ID()), "dlg_source"
			if tc.receiverOnly {
				actor, target = delegateActor{lease: &delegateLease{delegateID: "dlg_source", generation: 1}}, receiverID
			}
			if _, _, _, err := c.StopSubtree(actor, target); err != nil {
				t.Fatal(err)
			}
			store := f.sourceJM.store
			if tc.restart {
				if err := f.sourceJM.closeStoreOnly(); err != nil {
					t.Fatal(err)
				}
				f.sourceJM = nil
				c = reopenDelegateController(t, c, f.controllerStorePath)
				if _, err := reconcileDelegateResourcesForBootstrap(c); err != nil {
					t.Fatal(err)
				}
			} else {
				for id := range c.stop.members {
					if _, err := c.FinishGeneration(delegateLease{delegateID: id, generation: 1}, delegateFinish{}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.publishing {
				if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
					t.Fatal(err)
				}
				if c.stop == nil || f.requireOnePending(t).state.DeliveryID != head.DeliveryID {
					t.Fatal("stop retired an active publisher")
				}
				if err := publisher.Complete(); err != nil {
					t.Fatal(err)
				}
			}
			// Allow all available progress, but no wait for a later consumer.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := c.drainStop(ctx, c.stop, nil); err != nil {
				t.Fatalf("stop blocked while draining idle watch heads: %v", err)
			}
			if tc.restart {
				var err error
				store, err = jobstore.Open(filepath.Join(jobsDir(c.stateDir, f.source.ID()), "jobs.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
			}
			registrations, err := store.LoadWatches()
			if err != nil {
				t.Fatal(err)
			}
			if reg := registrations[head.Key.WatchID]; reg == nil || reg.Active || reg.Generation != head.Key.WatchGeneration {
				t.Errorf("registration after stop = %+v", reg)
			}
			if tc.restart && (registrations["watch_bound"] == nil || registrations["watch_unbound"] == nil || registrations["watch_bound"].Active || !registrations["watch_unbound"].Active) {
				t.Errorf("legacy registrations: bound=%+v unbound=%+v", registrations["watch_bound"], registrations["watch_unbound"])
			}
			journal, err := store.LoadEvents()
			if err != nil {
				t.Fatal(err)
			}
			dropped := countExactWatchSendEvents(journal, jobstore.EventWatchSendDropped, head)
			sends := jobstore.FoldWatchSends(journal)
			if tc.sourceOnly {
				pending := sends.Pending[head.Key]
				preserved := pending != nil && pending.DeliveryID == head.DeliveryID && pending.UpdateSeq == head.UpdateSeq
				delivered := countExactWatchSendEvents(journal, jobstore.EventWatchSendDelivered, head) == 1
				if dropped != 0 || preserved == delivered {
					t.Fatal("source stop discarded the root's pending frame")
				}
				return
			}
			if len(sends.Pending) != 0 || dropped != 1 {
				t.Fatalf("dropped=%d pending=%+v", dropped, sends.Pending)
			}
			if f.sourceJM != nil && (len(f.sourceJM.pendingWatchSendDeliveries()) != 0 || f.sourceJM.watches.Len() != 0) {
				t.Fatal("stopped receiver still has a live watch or frame")
			}
			if f.sourceJM != nil && f.sourceJM.retirementObservation(false).WatchPending {
				t.Fatal("discarded frame still blocks source retirement")
			}
			if c.durable[receiverID].NeedsAttention || countAttentionEntries(t, transcriptPath(c.stateDir, sessionID), watch.StableAttentionID(head)) != 0 {
				t.Fatal("discard woke the stopped receiver")
			}
		})
	}
}

func TestDelegateWatch_StopFencesAndDrainsBothReceiptClasses(t *testing.T) {
	t.Run("live receipts", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		seedDelegateControllerRunning(t, c, "dlg_source", "")
		var tree watch.Tree = c
		state := jobstore.WatchSendState{SourceDelegateID: "dlg_source", SourceDelegateGeneration: 1, DeliveryID: "wd_stop", UpdateSeq: 1}
		enqueue, err := tree.ReserveWatch(state)
		if err != nil {
			t.Fatalf("reserve watch: %v", err)
		}
		result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_source")
		if err != nil {
			t.Fatalf("StopSubtree: %v", err)
		}
		state.DeliveryID = "wd_late"
		if _, err := tree.ReserveWatch(state); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("watch enqueue admitted after stop: %v", err)
		}
		delivery, err := enqueue.Promote()
		if err != nil {
			t.Fatalf("promote watch reservation: %v", err)
		}
		if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_source", generation: 1}, delegateFinish{}); err != nil {
			t.Fatalf("FinishGeneration: %v", err)
		}
		if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
			t.Fatalf("Reconcile with delivery receipt: %v", err)
		}
		select {
		case <-result.done:
			t.Fatal("stable source stop completed before delivery receipt drained")
		default:
		}
		if err := delivery.Complete(); err != nil {
			t.Fatalf("complete watch delivery: %v", err)
		}
		if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
			t.Fatalf("Reconcile after receipt drain: %v", err)
		}
		select {
		case <-result.done:
		default:
			t.Fatal("stable source stop remained pending after both receipt classes drained")
		}
	})

	t.Run("restart cleanup", func(t *testing.T) {
		fixture := newStableWatchRuntimeBase(t, nil)
		receiver := fixture.attachNestedReceiver(t)
		if _, err := fixture.sourceJM.configureWatch(watch.Request{
			Source:               "dlg_source",
			Target:               watch.Caller,
			Events:               []string{"communicate"},
			ReceiverSessionID:    receiver.ID(),
			ReceiverDelegateID:   "dlg_receiver",
			StableReceiver:       true,
			ReceiverSendInternal: true,
			SourceDelegateID:     "dlg_source",
			SourceGeneration:     1,
		}); err != nil {
			t.Fatalf("configure nested stable watch: %v", err)
		}
		onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "stop cleanup"})
		pending := fixture.requireOnePending(t)
		ackFailure := errors.New("stop cleanup source ack failed")
		originalAppend := fixture.sourceJM.appendEvent
		fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
			if event.Kind == jobstore.EventWatchSendDelivered {
				return ackFailure
			}
			return originalAppend(event)
		}
		if _, err := fixture.sourceJM.drainWatchSends(""); !errors.Is(err, ackFailure) {
			t.Fatalf("deliver before crash = %v, want %v", err, ackFailure)
		}
		if _, _, _, err := fixture.controller.StopSubtree(rootDelegateActor(fixture.root.ID()), "dlg_source"); err != nil {
			t.Fatalf("StopSubtree: %v", err)
		}
		attentionID := watch.StableAttentionID(pending.state)
		fixture.sourceJM.releaseStableWatchReceipt(pending.state.DeliveryID)
		if err := fixture.sourceJM.closeStoreOnly(); err != nil {
			t.Fatalf("close source journal: %v", err)
		}
		fixture.sourceJM = nil
		if err := receiver.closeAttachedTranscript(); err != nil {
			t.Fatalf("close receiver transcript: %v", err)
		}
		if err := fixture.root.closeAttachedTranscript(); err != nil {
			t.Fatalf("close root transcript: %v", err)
		}
		if err := fixture.controller.store.Close(); err != nil {
			t.Fatalf("close controller: %v", err)
		}
		seedBootstrapControllerJournal(t, fixture)
		fresh := &Session{
			id:       fixture.root.ID(),
			stateDir: fixture.controller.stateDir,
			cfg:      SessionConfig{MaxConcurrentDelegateTurns: 2},
			state:    SessionIdle,
		}
		if err := fresh.bootstrapDelegateResources(); err != nil {
			t.Fatalf("bootstrap stopped stable watch: %v", err)
		}
		t.Cleanup(func() { _ = fresh.delegateController.store.Close() })
		fresh.delegateController.mu.Lock()
		stopPending := fresh.delegateController.stop != nil
		fresh.delegateController.mu.Unlock()
		if stopPending {
			t.Fatal("restored stop remained pending after stable watch cleanup")
		}
		fresh.delegateController.mu.Lock()
		aggregate := fresh.delegateController.durable["dlg_receiver"]
		fresh.delegateController.mu.Unlock()
		if aggregate == nil {
			t.Fatal("restored stop dropped the receiver from the journal")
		}
		if _, resolved := aggregate.ResolvedAttention[attentionID]; !resolved {
			t.Fatalf("stopped receiver attention %q was not resolved in delegatestore", attentionID)
		}
		for _, row := range aggregate.PendingAttention {
			if row.AttentionID == attentionID {
				t.Fatalf("stopped receiver attention %q stayed pending in delegatestore", attentionID)
			}
		}
		if aggregate.NeedsAttention {
			t.Fatal("stopped receiver still needs attention")
		}
		repaired, err := jobstore.Open(filepath.Join(jobsDir(fixture.controller.stateDir, fixture.source.ID()), "jobs.jsonl"))
		if err != nil {
			t.Fatalf("open stopped source journal: %v", err)
		}
		defer repaired.Close()
		watchSends, err := repaired.LoadWatchSends()
		if err != nil {
			t.Fatalf("fold stopped source journal: %v", err)
		}
		if len(watchSends.Pending) != 0 {
			t.Fatalf("stopped source cursors remained pending: %#v", watchSends.Pending)
		}
	})
}

func TestStableWatchPendingRunReplay(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"live", "bootstrap"} {
		for _, tc := range []struct {
			name                           string
			ordinary, lost, accepted, busy bool
		}{
			{name: "old ordinary head", ordinary: true, lost: true},
			{name: "old restart notice", lost: true},
			{name: "accepted restart notice", lost: true, accepted: true},
			{name: "notice behind result", busy: true},
			{name: "notice beside later result"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := newStableWatchRuntimeFixture(t, nil)
				jm, c := f.sourceJM, f.controller
				cfg := f.onlyWatchConfig(t)
				d := jm.watchSendSnapshot(cfg, watch.Caller, "opaque", events.SessionEvent{SessionID: jm.sessionID, Kind: events.EventCommunicate, Data: events.CommunicateData{Message: "opaque"}})
				d.endNotice = !tc.ordinary
				if err := jm.recordWatchSendsAndKickErr([]watchSendDelivery{d}); err != nil {
					t.Fatal(err)
				}
				state := f.requireOnePending(t).state
				attentionID := watch.StableAttentionID(state)
				if tc.accepted {
					if _, err := f.root.appendDelegateNotificationDurably(attentionID, watch.NotificationContent(state.Frame)); err != nil {
						t.Fatal(err)
					}
				}
				clearReason := "auto_removed_terminal"
				if tc.lost {
					clearReason = "runtime_lost"
				}
				later := watchRegisteredEvent(jm, cfg)
				later.Watch.Generation = jobstore.NewWatchGeneration()
				if err := jm.store.AppendBatch([]jobstore.Event{watchClearedEvent(jm, cfg, clearReason, 0), later}); err != nil {
					t.Fatal(err)
				}
				lease := delegateLease{delegateID: state.SourceDelegateID, generation: state.SourceDelegateGeneration}
				deliveryID := delegateDeliveryID(lease.delegateID, lease.generation)
				appendController := func(rows ...delegatestore.Event) {
					t.Helper()
					c.mu.Lock()
					defer c.mu.Unlock()
					if _, err := c.appendLocked(rows...); err != nil {
						t.Fatal(err)
					}
				}
				appendController(delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: lease.delegateID,
					TerminalPrepared: &delegatestore.TerminalPrepared{Generation: lease.generation, Packet: delegateControllerReportedPacket("result")}},
					delegateRunFinishedEvent(lease, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", c.now(), deliveryID, nil))
				ack := delegatestore.Event{Kind: delegatestore.EventDelegateDeliveryAcknowledged, DelegateID: lease.delegateID,
					DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{DeliveryID: deliveryID}}
				if !tc.busy {
					appendController(ack)
					seedDelegateControllerDelivery(t, c, lease.delegateID)
				}
				if !tc.busy || mode == "bootstrap" {
					jm.releaseStableWatchReceipt(state.DeliveryID)
				}
				if mode == "bootstrap" {
					if err := errors.Join(jm.closeStoreOnly(), f.root.closeAttachedTranscript()); err != nil {
						t.Fatal(err)
					}
					c = reopenDelegateController(t, c, f.controllerStorePath)
				}
				drain := func() {
					t.Helper()
					var err error
					if mode == "bootstrap" {
						err = repairStableWatchDeliveriesForBootstrap(c)
					} else {
						_, err = jm.drainWatchSends("")
					}
					if err != nil {
						t.Fatal(err)
					}
					if receipts := stableWatchDeliveryReceiptIDs(c); len(receipts) > 0 {
						t.Fatalf("retained receipts: %v", receipts)
					}
				}
				drain()
				if tc.busy {
					if countAttentionEntries(t, f.rootTranscriptPath, attentionID) != 0 || len(jobstore.FoldWatchSends(loadJobStoreEvents(t, jm)).Pending) != 1 {
						t.Fatal("pending notice passed its unacknowledged result")
					}
					appendController(ack)
					drain()
				}
				wantKind, wantAttention := jobstore.EventWatchSendDelivered, 1
				if tc.lost && !tc.ordinary && !tc.accepted {
					wantKind, wantAttention = jobstore.EventWatchSendDropped, 0
				}
				log := loadJobStoreEvents(t, jm)
				if got := countExactWatchSendEvents(log, jobstore.EventWatchSendPending, state); got != 1 {
					t.Errorf("pending writes for %s:%d = %d, want 1", state.DeliveryID, state.UpdateSeq, got)
				}
				if got := countAttentionEntries(t, f.rootTranscriptPath, attentionID); got != wantAttention || countExactWatchSendEvents(log, wantKind, state) != 1 || len(jobstore.FoldWatchSends(log).Pending) != 0 {
					t.Fatalf("attention count = %d, want %d and one %s at %s:%d", got, wantAttention, wantKind, state.DeliveryID, state.UpdateSeq)
				}
			})
		}
	}
}

func TestStableWatchCachedDeliveryRechecksAuthority(t *testing.T) {
	t.Parallel()
	for _, stop := range []bool{true, false} {
		f := newStableWatchRuntimeFixture(t, nil)
		onSessionEventKD(f.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "opaque"})
		state := f.requireOnePending(t).state
		requireOnlyStableWatchReceipts(t, f, state.DeliveryID)
		if stop {
			if _, _, _, err := f.controller.StopSubtree(rootDelegateActor(f.root.ID()), state.SourceDelegateID); err != nil {
				t.Fatal(err)
			}
		} else {
			changed := state
			changed.ReceiverSessionID = "another-session"
			if err := f.sourceJM.store.Append(jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: f.sourceJM.now(), WatchSend: &changed}); err != nil {
				t.Fatal(err)
			}
		}
		_, err := f.sourceJM.drainWatchSends("")
		if (err != nil) == stop || countAttentionEntries(t, f.rootTranscriptPath, watch.StableAttentionID(state)) != 0 || len(jobstore.FoldWatchSends(loadJobStoreEvents(t, f.sourceJM)).Pending) != 1 {
			t.Errorf("cached delivery bypassed authority (stop=%v): %v", stop, err)
		}
		requireOnlyStableWatchReceipts(t, f)
	}
}

func TestDelegateWatch_TerminalFrameIsDurableAsPendingSend(t *testing.T) {
	jm := newStableWatchTestJobManager(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Source: "dlg_source",
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_receiver"},
	})
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "terminal frame", EndTurn: true})
	deliveries := jm.pendingWatchSendDeliveries()
	if len(deliveries) != 1 || !strings.Contains(deliveries[0].state.Frame, "terminal frame") {
		t.Fatalf("terminal watch frame = %#v", deliveries)
	}
	stored, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatalf("load watch events: %v", err)
	}
	if indexWatchEvent(stored, jobstore.EventWatchSendPending) < 0 {
		t.Fatal("terminal frame was not durable before watch teardown")
	}
}

func TestDelegateWatch_ManagerRestartDefersBoundWatchToController(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	cfg := f.onlyWatchConfig(t)
	if err := f.sourceJM.closeStoreOnly(); err != nil {
		t.Fatalf("close source job manager: %v", err)
	}
	restarted, err := newJobManagerNoSync(f.controller.stateDir, f.sourceJM.sessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("restart source job manager: %v", err)
	}
	t.Cleanup(func() { _ = restarted.closeStoreOnly() })
	restarted.watchTree = f.controller
	if err := restarted.noticeUnrestoredWatchEnds(); err != nil {
		t.Fatalf("notice unrestored watch end: %v", err)
	}
	record, err := restarted.store.LoadWatchSends()
	if err != nil {
		t.Fatalf("load restart end notice: %v", err)
	}
	if len(record.Pending) != 0 {
		t.Fatalf("restart end notices = %#v", record.Pending)
	}
	watches, err := restarted.store.LoadWatches()
	if err != nil {
		t.Fatal(err)
	}
	if w := watches[cfg.watchID]; w == nil || !w.Active || w.Generation != cfg.generation {
		t.Fatalf("manager ended an open run's watch: %+v", w)
	}
}

// A stable frame that carries the hourly backstop notice renders content its
// durable pending state does not hold. The exact delivered content must be
// durable before the receiver sees it, so a restart between the transcript
// append and the delivered marker replays the same content instead of
// rejecting it as conflicting.
func TestDelegateWatch_RestartReplaysANoticeBearingFrameUnchanged(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	// Deliveries inside the window push the watch past its hourly threshold,
	// so the frame this test delivers carries the notice.
	fixture.sourceJM.mu.Lock()
	seeded := time.Now().UTC()
	for i := range 60 {
		at := seeded.Add(-time.Duration(i+1) * time.Second)
		cfg.accounting.Notify(at, at)
	}
	fixture.sourceJM.mu.Unlock()

	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "notice repair"})
	pending := fixture.requireOnePending(t)
	attentionID := watch.StableAttentionID(pending.state)

	sourceAckFailure := errors.New("source delivered acknowledgement failed")
	originalAppend := fixture.sourceJM.appendEvent
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if event.Kind == jobstore.EventWatchSendDelivered {
			return sourceAckFailure
		}
		return originalAppend(event)
	}
	if _, err := fixture.sourceJM.drainWatchSends(""); !errors.Is(err, sourceAckFailure) {
		t.Fatalf("notice-bearing delivery error = %v, want %v", err, sourceAckFailure)
	}
	fold, err := attentionfold.Read(fixture.rootTranscriptPath, fixture.root.ID())
	if err != nil {
		t.Fatalf("read receiver fold: %v", err)
	}
	row, reached := fold.Content[attentionID]
	if !reached {
		t.Fatal("the notice-bearing frame never reached the receiver transcript")
	}
	if row.Text() == watch.NotificationContent(pending.state.Frame) {
		t.Fatal("the delivered row carries no notice, so the restart replay cannot conflict")
	}
	// The frame is still pending — only its acknowledgement failed — so the
	// next drain delivers it again, and this time its notice append fails.
	// The retry must persist and deliver the frame it already rendered: a
	// retry that rewrites the durable pending state with the original text
	// and only then re-renders the notice leaves the original text durable
	// in that window, conflicting with the row the receiver already holds.
	noticeAppendFailure := errors.New("notice append failed on the retry")
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil &&
			event.WatchSend.DeliveryID == pending.state.DeliveryID && event.WatchSend.Frame != pending.state.Frame {
			return noticeAppendFailure
		}
		return originalAppend(event)
	}
	if _, err := fixture.sourceJM.drainWatchSends(""); !errors.Is(err, noticeAppendFailure) {
		t.Fatalf("retried notice-bearing delivery error = %v, want %v", err, noticeAppendFailure)
	}
	fixture.sourceJM.appendEvent = originalAppend

	fixture.sourceJM.releaseStableWatchReceipt(pending.state.DeliveryID)
	if err := fixture.sourceJM.closeStoreOnly(); err != nil {
		t.Fatalf("close source journal: %v", err)
	}
	fixture.sourceJM = nil
	if err := fixture.root.closeAttachedTranscript(); err != nil {
		t.Fatalf("close receiver transcript: %v", err)
	}
	if err := fixture.controller.store.Close(); err != nil {
		t.Fatalf("close delegate controller: %v", err)
	}
	seedBootstrapControllerJournal(t, fixture)
	fresh := &Session{
		id:       fixture.root.ID(),
		stateDir: fixture.controller.stateDir,
		cfg: SessionConfig{
			MaxConcurrentDelegateTurns: 2,
		},
		state: SessionIdle,
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap stable watch repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.delegateController.store.Close() })
	if got := countAttentionEntries(t, fixture.rootTranscriptPath, attentionID); got != 1 {
		t.Fatalf("receiver attention count after restart repair = %d, want 1", got)
	}
	restarted, err := jobstore.Open(filepath.Join(jobsDir(fixture.controller.stateDir, fixture.source.ID()), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open repaired source journal: %v", err)
	}
	defer restarted.Close()
	folded, err := restarted.LoadWatchSends()
	if err != nil {
		t.Fatalf("fold repaired source journal: %v", err)
	}
	if len(folded.Pending) != 0 {
		t.Fatalf("source pending after restart repair = %#v", folded.Pending)
	}
}

func requireDelegateWatchArgs(t *testing.T) watch.Request {
	t.Helper()
	a, err := watch.Parse(map[string]any{
		"operation": "create",
		"source":    "dlg_source",
		"events":    []any{"communicate"},
	})
	if err != nil {
		t.Fatalf("stable delegate watch source rejected: %v", err)
	}
	return a
}

func newStableWatchTestJobManager(t *testing.T) *jobManager {
	t.Helper()
	jm, err := newJobManager(t.TempDir(), "source-session", func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	t.Cleanup(func() { _ = jm.closeStoreOnly() })
	return jm
}

func indexWatchEvent(events []jobstore.Event, kind jobstore.EventKind) int {
	for i, event := range events {
		if event.Kind == kind {
			return i
		}
	}
	return -1
}

type stableWatchRuntimeFixture struct {
	controller          *delegateTreeController
	root                *Session
	source              *Session
	rootJM              *jobManager
	sourceJM            *jobManager
	rootTranscriptPath  string
	controllerStorePath string
}

func newStableWatchRuntimeFixture(t *testing.T, rootFS afero.Fs) *stableWatchRuntimeFixture {
	t.Helper()
	fixture := newStableWatchRuntimeBase(t, rootFS)
	if _, err := jobWatchToolWithContext(context.Background(), fixture.root, map[string]any{
		"operation": "create",
		"source":    "dlg_source",
		"events":    []any{"communicate"},
	}, 4096); err != nil {
		t.Fatalf("create stable delegate watch: %v", err)
	}
	return fixture
}

func newStableWatchRuntimeBase(t *testing.T, rootFS afero.Fs) *stableWatchRuntimeFixture {
	t.Helper()
	controller, controllerStorePath := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerRunning(t, controller, "dlg_source", "")
	return bindStableWatchRuntime(t, rootFS, controller, controllerStorePath)
}

func bindStableWatchRuntime(t *testing.T, rootFS afero.Fs, controller *delegateTreeController, controllerStorePath string) *stableWatchRuntimeFixture {
	t.Helper()
	rootID := "root-session"
	controller.mu.Lock()
	sourceID := controller.durable["dlg_source"].Descriptor.ChildSessionID
	controller.mu.Unlock()
	rootJM, err := newJobManager(controller.stateDir, rootID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new root job manager: %v", err)
	}
	sourceJM, err := newJobManager(controller.stateDir, sourceID, func(delivery.JobNotification) {})
	if err != nil {
		_ = rootJM.closeStoreOnly()
		t.Fatalf("new source job manager: %v", err)
	}
	root := &Session{
		id:                    rootID,
		stateDir:              controller.stateDir,
		delegateController:    controller,
		delegateRootSessionID: rootID,
		jobManager:            rootJM,
		state:                 SessionIdle,
	}
	source := &Session{
		id:                    sourceID,
		stateDir:              controller.stateDir,
		delegateController:    controller,
		delegateRootSessionID: rootID,
		owningDelegateID:      "dlg_source",
		jobManager:            sourceJM,
		state:                 SessionIdle,
	}
	rootJM.watchTree = controller
	sourceJM.watchTree = controller
	path := transcriptPath(controller.stateDir, rootID)
	var writer *transcript.Writer
	if rootFS == nil {
		writer, err = transcript.NewWriter(path, transcript.Header{SessionID: rootID})
	} else {
		writer, err = transcript.NewWriterWithFS(rootFS, path, transcript.Header{SessionID: rootID})
	}
	if err != nil {
		_ = sourceJM.closeStoreOnly()
		_ = rootJM.closeStoreOnly()
		t.Fatalf("new root transcript: %v", err)
	}
	root.attachTranscript(writer, nil)
	controller.mu.Lock()
	controller.rootRuntime = root
	controller.live["dlg_source"].bindFixtureRuntime(source)
	controller.mu.Unlock()
	fixture := &stableWatchRuntimeFixture{
		controller: controller, root: root, source: source,
		rootJM: rootJM, sourceJM: sourceJM, rootTranscriptPath: path,
		controllerStorePath: controllerStorePath,
	}
	t.Cleanup(func() {
		requireNoRunningStopDriver(t, controller)
		if fixture.sourceJM != nil {
			_ = fixture.sourceJM.closeStoreOnly()
		}
		_ = fixture.rootJM.closeStoreOnly()
		_ = fixture.root.closeAttachedTranscript()
	})
	return fixture
}

// requireNoRunningStopDriver fails the test when a stop reconcile driver
// (started by StopSubtreeAndDrive) is still running at test end. The driver
// drains on its own cancellable context, so it exits either when its stop
// completes or when a bounded close join gives up and abandons it (cancelling
// that context); a test that leaves such a stop pending without either outcome
// leaks a goroutine into every later test of the binary (#1394). A completed
// stop's driver is joined so it cannot outlive the test either.
func requireNoRunningStopDriver(t *testing.T, controller *delegateTreeController) {
	t.Helper()
	controller.mu.Lock()
	pending := controller.stop
	controller.mu.Unlock()
	if pending != nil && pending.driver != nil {
		select {
		case <-pending.driver.done:
		default:
			t.Errorf("stop reconcile driver for %q still running at test end; settle the pending stop before returning", pending.targetID)
			return
		}
	}
	if _, err := controller.joinStopReconcileDriver(context.Background()); err != nil {
		t.Errorf("stop reconcile driver: %v", err)
	}
}

func seedBootstrapControllerJournal(t *testing.T, fixture *stableWatchRuntimeFixture) {
	t.Helper()
	controllerBytes, err := os.ReadFile(fixture.controllerStorePath)
	if err != nil {
		t.Fatalf("read delegate controller journal: %v", err)
	}
	path := filepath.Join(jobsDir(fixture.controller.stateDir, fixture.root.ID()), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create bootstrap controller directory: %v", err)
	}
	if err := os.WriteFile(path, controllerBytes, 0o644); err != nil {
		t.Fatalf("seed bootstrap controller journal: %v", err)
	}
}

func (f *stableWatchRuntimeFixture) onlyWatchConfig(t *testing.T) *watchConfig {
	t.Helper()
	for cfg := range f.sourceJM.watches.Values() {
		return cfg
	}
	t.Fatal("stable watch config missing")
	return nil
}

func (f *stableWatchRuntimeFixture) requireOnePending(t *testing.T) pendingWatchSendDelivery {
	t.Helper()
	pending := f.sourceJM.pendingWatchSendDeliveries()
	if len(pending) != 1 {
		t.Fatalf("stable watch pending deliveries = %d, want 1", len(pending))
	}
	return pending[0]
}

func seedSupersededStableWatchAckFailure(t *testing.T, fixture *stableWatchRuntimeFixture, fs *attentionSyncBarrierFS) (jobstore.WatchSendState, jobstore.WatchSendState, func(jobstore.Event) error) {
	t.Helper()
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "old frame"})
	old := fixture.requireOnePending(t).state
	sourceAckFailure := errors.New("old source delivered acknowledgement failed")
	originalAppend := fixture.sourceJM.appendEvent
	failed := false
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if !failed && exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, old) {
			failed = true
			return sourceAckFailure
		}
		return originalAppend(event)
	}
	fs.arm()
	done := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.drainWatchSends("")
		done <- err
	}()
	<-fs.syncEntered
	released := false
	defer func() {
		if !released {
			fs.release()
		}
	}()
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "new frame"})
	newer := fixture.requireOnePending(t).state
	fs.release()
	released = true
	if err := <-done; !errors.Is(err, sourceAckFailure) {
		t.Fatalf("superseded delivery error = %v, want %v", err, sourceAckFailure)
	}
	fixture.sourceJM.appendEvent = originalAppend
	return old, newer, originalAppend
}

func exactWatchSendEvent(event jobstore.Event, kind jobstore.EventKind, state jobstore.WatchSendState) bool {
	return event.Kind == kind && event.WatchSend != nil && event.WatchSend.DeliveryID == state.DeliveryID && event.WatchSend.UpdateSeq == state.UpdateSeq
}

func countExactWatchSendEvents(events []jobstore.Event, kind jobstore.EventKind, state jobstore.WatchSendState) int {
	count := 0
	for _, event := range events {
		if exactWatchSendEvent(event, kind, state) {
			count++
		}
	}
	return count
}

func countAttentionEntries(t *testing.T, path, attentionID string) int {
	t.Helper()
	count := 0
	for _, entry := range readAttentionTranscriptEntries(t, path) {
		if entry.Turn.AttentionID == attentionID {
			count++
		}
	}
	return count
}

// TestStableWatchBoundarySettleWakesOwnerForEnvelopeRefresh pins the freshness
// chain that keeps a watch-only session from serving a stale watch row after a
// post-turn settlement.
//
// watch deliveries settle at loop-owned boundaries. The caller-frame rail
// settles inside the notification turn (acceptNotificationInput, before that
// turn's TURN_ENDED), but the stable-delegate rail settles in the processing
// boundary drain, which finishProcessingAtBoundary runs AFTER it emits
// TURN_ENDED (agent/session_state.go). The envelope's only refresh trigger is a
// session event, so if that boundary settle left the owner asleep the row would
// stay stale until some later event - indefinitely on an idle session.
//
// It does not: every stable settle is paired with armStableWatchAttention,
// which arms and notifies the receiver. The receiver is exactly the session
// whose envelope row shows the config (watchConfigVisibleToSession /
// liveWatchStatusesReporter), so its next EntryNotification turn emits
// TURN_ENDED and the envelope's facetAll re-samples the row. This test exercises
// the boundary drain directly and requires both halves of that pairing: the
// delivery counter moves AND the owner is left with pending attention.
func TestStableWatchBoundarySettleWakesOwnerForEnvelopeRefresh(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "boundary frame"})
	cfg := fixture.onlyWatchConfig(t)

	beforeSnapshot, _ := fixture.sourceJM.observeWatchByID(cfg.watchID)
	before := beforeSnapshot.Accounting.Deliveries()

	if _, err := fixture.sourceJM.drainWatchSends(""); err != nil {
		t.Fatalf("drain stable watch send: %v", err)
	}

	afterSnapshot, _ := fixture.sourceJM.observeWatchByID(cfg.watchID)
	after := afterSnapshot.Accounting.Deliveries()
	if after != before+1 {
		t.Fatalf("watch deliveries = %d, want %d after the boundary drain settled the frame", after, before+1)
	}
	if !fixture.root.hasPendingRootDelegateAttention() {
		t.Fatal("a settled stable watch delivery left the owner unwoken; its envelope watch row would stay stale")
	}
}

func TestDelegateResourceStop_StableStopIsAlwaysRecursive(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerRunning(t, c, "dlg_grandchild", "dlg_child")
	var order []string
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		c.live[id].binding.cancel = func() { order = append(order, id) }
	}

	result, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	if got, want := order, []string{"dlg_grandchild", "dlg_child", "dlg_parent"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("recursive stop cancellation order = %v, want leaf-first %v", got, want)
	}
	c.mu.Lock()
	members := len(c.stop.members)
	requestSeq := c.stop.requestSeq
	c.mu.Unlock()
	if members != 3 || requestSeq != result.requestSeq {
		t.Fatalf("recursive stop members=%d request=%d, want three members on request %d", members, requestSeq, result.requestSeq)
	}
}

func TestDelegateResourceStop_IncludeChildrenFalseIsIgnoredForDelegate(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	root := &Session{id: "root-session", delegateRootSessionID: "root-session", delegateController: c}
	c.rootRuntime = root
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")

	value, err := jobStopTool(context.Background(), root, map[string]any{
		"job_id":           "dlg_parent",
		"include_children": false,
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("job_stop stable delegate: %v", err)
	}
	assertStableStopPending(t, stableJobStopInvocation{value: value}, "dlg_parent")
	c.mu.Lock()
	stop := c.stop
	_, childCovered := stop.members["dlg_child"]
	c.mu.Unlock()
	if !childCovered {
		t.Fatal("include_children=false excluded a stable delegate descendant")
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_child", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("finish child: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_parent", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("finish parent: %v", err)
	}
	<-stop.done
}

func TestDelegateResourceStop_RequestFsyncPrecedesExternalCancellation(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	fsyncedBeforeCancel := false
	c.live["dlg_target"].binding.cancel = func() {
		events, err := c.store.Load()
		if err != nil {
			return
		}
		fsyncedBeforeCancel = len(events) != 0 && events[len(events)-1].SubtreeStopRequested != nil
	}
	_, plan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(plan)
	if !fsyncedBeforeCancel {
		t.Fatal("external cancellation ran before the durable stop request was readable")
	}
}

// TestDelegateResourceStop_ExternalCancellationPreservesRunEvidence proves kata
// tpb0's premise: FinishGeneration's PhaseStopping branch previously discarded
// whatever the run loop had already captured (task, worktree, scratch path) and
// replaced it with the synthetic "stopped by parent" packet, which carries none
// of that evidence. An externally cancelled delegate must retain that partial evidence so a
// later job_status/delegate_send read can show it, instead of only "cancelled".
func TestDelegateResourceStop_ExternalCancellationPreservesRunEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	cancelDelegateWithRunEvidence(t, c, "dlg_target")

	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	c.mu.Unlock()
	if aggregate == nil || aggregate.LatestPacket == nil {
		t.Fatal("externally cancelled delegate has no latest terminal packet")
	}
	got := decodeDelegatePacketMetadata(t, *aggregate.LatestPacket)
	if got["task"] != "rebuild the search index" {
		t.Fatalf("externally cancelled delegate lost its task evidence: %#v", got)
	}
	if got["scratch_path"] != "/abs/scratch/dlg_target" {
		t.Fatalf("externally cancelled delegate lost its scratch path evidence: %#v", got)
	}
	worktree, _ := got["worktree"].(map[string]any)
	if worktree == nil || worktree["path"] != "/abs/worktree/dlg_target" {
		t.Fatalf("externally cancelled delegate lost its worktree evidence: %#v", got)
	}
}

// cancelDelegateWithRunEvidence stops a running delegate and finishes its
// generation the way an externally cancelled run loop does: with a terminal
// packet that already carries the task, scratch path, and worktree it gathered
// before the cancellation landed.
func cancelDelegateWithRunEvidence(t *testing.T, c *delegateTreeController, delegateID string) {
	t.Helper()
	rawMetadata, err := json.Marshal(delegateTerminalPacketMetadata{
		Task:        "rebuild the search index",
		ScratchPath: "/abs/scratch/" + delegateID,
		Worktree:    &delegateTerminalWorktreeReport{Path: "/abs/worktree/" + delegateID, Branch: "work", HeadSHA: "deadbeef"},
	})
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	rawMessage, err := json.Marshal("partial output gathered before cancellation")
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), delegateID); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: delegateID, generation: 1}, delegateFinish{
		outcome:     delegatestore.OutcomeCancelled,
		disposition: delegatestore.DispositionTerminalError,
		reason:      "cancelled",
		packet: &delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketTerminalError,
			Message:  rawMessage,
			Metadata: rawMetadata,
		},
	}); err != nil {
		t.Fatalf("FinishGeneration for externally cancelled delegate: %v", err)
	}
}

// completedDelegateStopResult builds the jobStopResult stopDelegate
// hands to the evidence projection once a delegate stop has completed.
func completedDelegateStopResult(delegateID string, actor delegateActor) jobStopResult {
	reason := "stopped_by_parent"
	return jobStopResult{
		ID:             delegateID,
		JobID:          delegateID,
		Type:           "delegate",
		Status:         string(delegateLifecycleIdle),
		Reason:         &reason,
		PreviousStatus: string(delegateLifecycleRunning),
		Outcome:        "cancelled_by_request",
		RequestedBy:    actor.describe(),
	}
}

// TestDelegateResourceStop_JobStopProjectsPreservedEvidence closes the second
// half of kata tpb0: retaining the packet is worth nothing unless job_stop's own
// result carries that evidence and its footer renders it, so this drives the
// exact projection and renderer the tool uses over real controller state.
func TestDelegateResourceStop_JobStopProjectsPreservedEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: "root-session", delegateRootSessionID: "root-session", delegateController: c}
	c.rootRuntime = root
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	cancelDelegateWithRunEvidence(t, c, "dlg_target")

	stop := completedDelegateStopResult("dlg_target", rootDelegateActor("root-session"))
	populateDelegateStopEvidence(&stop, root, "dlg_target")
	if stop.ScratchPath != "/abs/scratch/dlg_target" {
		t.Fatalf("job_stop scratch_path = %q, want the cancelled run's scratch dir", stop.ScratchPath)
	}
	if stop.Worktree == nil || stop.Worktree.Path != "/abs/worktree/dlg_target" ||
		stop.Worktree.Branch != "work" || stop.Worktree.HeadSHA != "deadbeef" {
		t.Fatalf("job_stop worktree = %#v, want the cancelled run's worktree", stop.Worktree)
	}
	if stop.Resumable == nil || !*stop.Resumable {
		t.Fatalf("job_stop resumable = %#v, want true for a still-resumable delegate", stop.Resumable)
	}

	output := formatJobStop(stop)
	for _, want := range []string{
		"was running",
		"requested by: root session root-session",
		"resumable: yes",
		"scratch: /abs/scratch/dlg_target",
		"worktree: path=/abs/worktree/dlg_target, branch=work, head=deadbeef, 0 commits ahead, dirty=false",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("job_stop footer %q omits %q", output, want)
		}
	}
}

// TestDelegateResourceStop_JobStopReportsClosedResumability covers the other
// resumable classification kata tpb0 promises: a delegate whose resumability is
// already closed must say so, with the recorded reason, rather than leaving the
// parent to guess whether retrying is even possible.
func TestDelegateResourceStop_JobStopReportsClosedResumability(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: "root-session", delegateRootSessionID: "root-session", delegateController: c}
	c.rootRuntime = root
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	cancelDelegateWithRunEvidence(t, c, "dlg_target")
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         "dlg_target",
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "turn_budget_exhausted"},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("close delegate resumability: %v", err)
	}

	stop := completedDelegateStopResult("dlg_target", rootDelegateActor("root-session"))
	populateDelegateStopEvidence(&stop, root, "dlg_target")
	if stop.Resumable == nil || *stop.Resumable {
		t.Fatalf("job_stop resumable = %#v, want false for a closed delegate", stop.Resumable)
	}
	if stop.NotResumableReason != "turn_budget_exhausted" {
		t.Fatalf("job_stop not_resumable_reason = %q, want the recorded close reason", stop.NotResumableReason)
	}
	if output := formatJobStop(stop); !strings.Contains(output, "resumable: no (turn_budget_exhausted)") {
		t.Fatalf("job_stop footer %q omits the closed-resumability reason", output)
	}
}

// TestDelegateResourceStop_ShellStopFooterCarriesNoDelegateProvenance holds the
// line the delegate footer must not cross: a shell job_stop renders exactly the
// one-line job-family footer, with no cancellation provenance appended.
func TestDelegateResourceStop_ShellStopFooterCarriesNoDelegateProvenance(t *testing.T) {
	t.Parallel()
	reason := "stopped_by_parent"
	shell := jobStopResult{
		ID:             "job_1",
		JobID:          "job_1",
		Type:           string(jobstore.JobShell),
		Status:         string(jobstore.StatusCancelled),
		Reason:         &reason,
		PreviousStatus: string(jobstore.StatusRunning),
		Outcome:        "cancelled_by_request",
	}
	want := "[shell job_1 · cancelled · cancelled_by_request · stopped_by_parent]"
	if got := formatJobStop(shell); got != want {
		t.Fatalf("shell job_stop footer = %q, want %q", got, want)
	}
}

// TestDelegateResourceStop_CancellingActorIsNamed pins the provenance string
// job_stop reports for each actor authorizeMutationLocked admits: the tree's
// root session, or the exact parent delegate.
func TestDelegateResourceStop_CancellingActorIsNamed(t *testing.T) {
	t.Parallel()
	if got, want := rootDelegateActor("root-session").describe(), "root session root-session"; got != want {
		t.Fatalf("root actor describe() = %q, want %q", got, want)
	}
	parent := delegateActor{lease: &delegateLease{delegateID: "dlg_parent", generation: 2}}
	if got, want := parent.describe(), "delegate dlg_parent"; got != want {
		t.Fatalf("parent delegate actor describe() = %q, want %q", got, want)
	}
	if got := (delegateActor{}).describe(); got != "" {
		t.Fatalf("unadmitted actor describe() = %q, want an empty description", got)
	}
}

func TestDelegateResourceStop_DrainsRuntimeShellWatchAttentionAndDeliveryReceipts(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	rootRuntime := &Session{}
	c.rootRuntime = rootRuntime
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	c.live["dlg_target"].bindFixtureRuntime(rootRuntime)
	seedDelegateControllerIdle(t, c, "dlg_delivery", "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}

	work, err := c.BeginShellWork(lease)
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	if cancelNow, err := c.CommitShellWork(work, "job_shell", func() {}); err != nil || cancelNow {
		t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
	}
	seedDelegateControllerDelivery(t, c, "dlg_delivery")
	deliveryPlans := c.ReplayDeliveries()
	if len(deliveryPlans) != 1 {
		t.Fatalf("delivery plans = %d, want one", len(deliveryPlans))
	}
	delivery, admitted, err := c.BeginDelivery(deliveryPlans[0])
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	watch, err := c.BeginWatchEnqueue("dlg_target", 1, "dlg_delivery", "watch-delivery", 1, false)
	if err != nil {
		t.Fatalf("BeginWatchEnqueue: %v", err)
	}
	c.mu.Lock()
	c.nextToken++
	quiet := &delegateQuietAttentionClaim{token: c.nextToken, lease: lease, receiver: rootRuntime, done: make(chan struct{})}
	c.quietClaims[quiet.token] = quiet
	c.live["dlg_target"].quietClaim = quiet
	c.mu.Unlock()

	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile with receipts: %v", err)
	}
	select {
	case <-result.done:
		t.Fatal("stop completed with runtime or process receipts still admitted")
	default:
	}
	if _, err := c.ReportShellFinished(work, "job_shell"); err != nil {
		t.Fatalf("ReportShellFinished: %v", err)
	}
	if _, err := c.CompleteDelivery(delivery, false); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}
	if err := c.CompleteQuietAttention(quiet, false); err != nil {
		t.Fatalf("CompleteQuietAttention: %v", err)
	}
	c.AbortWatchEnqueue(watch)
	if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile after receipt drain: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after exact runtime and receipt drain")
	}
}

func TestDelegateResourceStop_SameTargetRetryJoinsDifferentTargetIsBusy(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerRunning(t, c, "dlg_first", "")
	seedDelegateControllerIdle(t, c, "dlg_second", "")
	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_first")
	if err != nil {
		t.Fatalf("first StopSubtree: %v", err)
	}
	retry, _, plans, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_first")
	if err != nil || retry.requestSeq != first.requestSeq || retry.done != first.done || len(plans.updates) != 0 {
		t.Fatalf("same-target retry = %#v plans=%#v err=%v, want exact join", retry, plans, err)
	}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_second"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("different-target stop error = %v, want target busy", err)
	}
}

func TestDelegateResourceStop_PositiveWaitCannotOwnOrCancelDriver(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	waitCtx := newDelegateStopWaitBarrierContext()
	result := make(chan stableJobStopInvocation, 1)
	go func() {
		value, err := jobStopTool(waitCtx, harness.root, map[string]any{
			"job_id":      harness.fixture.delegateID,
			"max_wait_ms": 60_000,
		}, jobToolResultDefaultMaxChar)
		result <- stableJobStopInvocation{value: value, err: err}
	}()
	<-waitCtx.entered
	stop := currentDelegateStop(t, harness.root.delegateController)
	harness.root.delegateController.mu.Lock()
	driver := stop.driver
	harness.root.delegateController.mu.Unlock()
	waitCtx.cancel()
	assertStableStopPending(t, <-result, harness.fixture.delegateID)
	select {
	case <-driver.done:
		t.Fatal("canceling one positive wait canceled or completed the reconcile driver")
	default:
	}
	harness.release()
	waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
	<-stop.done
	harness.root.delegateController.mu.Lock()
	gotDriver := stop.driver
	harness.root.delegateController.mu.Unlock()
	if gotDriver != driver {
		t.Fatal("positive wait replaced the controller-owned reconcile driver")
	}
}

func TestDelegateResourceStop_RestartCompletesPendingStopProviderFree(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close original store: %v", err)
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen delegate store: %v", err)
	}
	restarted, err := openDelegateTreeController(delegateTreeControllerConfig{store: reopened, rootSessionID: "root-session", stateDir: c.stateDir, now: c.now})
	if err != nil {
		t.Fatalf("open restarted controller: %v", err)
	}
	if _, err := reconcileDelegateResourcesForBootstrap(restarted); err != nil {
		t.Fatalf("provider-free bootstrap reconciliation: %v", err)
	}
	restarted.mu.Lock()
	stop := restarted.stop
	aggregate := restarted.durable["dlg_target"]
	restarted.mu.Unlock()
	if stop != nil || aggregate.PendingStopSeq != 0 {
		t.Fatalf("restart stop state = stop:%#v aggregate:%#v", stop, aggregate)
	}
	events, err := restarted.store.Load()
	if err != nil {
		t.Fatalf("load restarted stop events: %v", err)
	}
	if len(events) == 0 || events[len(events)-1].SubtreeStopCompleted == nil {
		t.Fatalf("restart did not durably complete pending stop: %#v", events)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close restarted store: %v", err)
	}
}

func TestDelegateResourceStop_CompletionAppendFailureKeepsAdmissionClosed(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err == nil {
		t.Fatal("stop completion append unexpectedly succeeded on a closed store")
	}
	select {
	case <-result.done:
		t.Fatal("failed completion released the stop fence")
	default:
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart after failed stop completion = %v, want busy", err)
	}
}

func TestDelegateResourceStop_RootCloseJoinsStopAndTeardownPostorder(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	root := harness.root
	fixture := harness.fixture
	child := root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil {
		t.Fatal("blocking stable delegate has no resident child Session")
	}
	type observation struct {
		source  string
		fsynced bool
	}
	observed := make(chan observation, 2)
	observe := func(source string) {
		root.delegateController.mu.Lock()
		aggregate := root.delegateController.durable[fixture.delegateID]
		fsynced := aggregate != nil && aggregate.PendingStopSeq != 0
		root.delegateController.mu.Unlock()
		select {
		case observed <- observation{source: source, fsynced: fsynced}:
		default:
		}
		harness.release()
	}

	root.delegateController.mu.Lock()
	originalBindingCancel := root.delegateController.live[fixture.delegateID].binding.cancel
	root.delegateController.live[fixture.delegateID].binding.cancel = func() {
		observe("controller_stop")
		originalBindingCancel()
	}
	root.delegateController.mu.Unlock()
	originalSessionCancel := child.sess.cancelFunc
	child.sess.cancelFunc = func() {
		observe("session_teardown")
		originalSessionCancel()
	}

	closed := make(chan struct{})
	go func() {
		root.Close()
		close(closed)
	}()
	first := <-observed
	<-closed
	if first.source != "controller_stop" || !first.fsynced {
		t.Fatalf("first child shutdown boundary = %+v, want durable controller stop before Session teardown", first)
	}
	root.delegateController.mu.Lock()
	aggregate := root.delegateController.durable[fixture.delegateID]
	stop := root.delegateController.stop
	root.delegateController.mu.Unlock()
	if stop != nil || aggregate == nil || aggregate.PendingStopSeq != 0 || aggregate.CurrentRunOpen {
		t.Fatalf("root close returned before stable stop join: stop=%#v aggregate=%#v", stop, aggregate)
	}
}

func TestDelegateResourceStop_RootCloseAbortsUnpersistedInlineDeliveryCommit(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.MaxToolRoundsPerInput = 1
	})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(false, "continue") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "exhaust", 60_000)
	if outcome.result.Err != nil || outcome.result.Status != jobstore.StatusExhausted || outcome.commit == nil {
		t.Fatalf("exhausted stable delegate = %#v", outcome.result)
	}
	root.queueDelegateDeliveryCommit("delegate-send", outcome.commit)

	c := root.delegateController
	// Run the close with its normal, live budget. An already-cancelled budget
	// makes every bounded join in close give up at once, so the child's run
	// finalization and its session namer can still be writing under the state
	// dir after close returns; their write then races t.TempDir's RemoveAll and
	// fails the cleanup with "directory not empty". The abort this test asserts
	// does not depend on the budget: close releases the queued inline commit
	// synchronously, and joins the writers here.
	root.Close()
	c.mu.Lock()
	stop := c.stop
	aggregate := c.durable[fixture.delegateID]
	deliveries := len(c.deliveries)
	c.mu.Unlock()
	if stop != nil || aggregate == nil || aggregate.PendingStopSeq != 0 || deliveries != 0 {
		t.Fatalf("close with unpersisted inline result = stop:%#v aggregate:%#v deliveries:%d", stop, aggregate, deliveries)
	}
}

func TestDelegateResourceStop_ForegroundShellTimeoutAbortsUncommittedReceipt(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	failAppendN(jm, jobstore.EventJobStarted, 1)
	executor := newDelayedSuccessStreamingExecutor()
	t.Cleanup(func() {
		select {
		case <-executor.release:
		default:
			close(executor.release)
		}
	})
	beforeToken := c.nextToken
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "timeout before commit", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.Advance(clock.awaitBlockTimer(t))
	got := <-result
	if got.Reason != "start_failed" {
		t.Fatalf("foreground timeout commit failure = %+v, want start_failed", got)
	}
	c.mu.Lock()
	workCount := len(c.work)
	afterToken := c.nextToken
	c.mu.Unlock()
	if afterToken != beforeToken+1 || workCount != 0 {
		t.Fatalf("uncommitted timeout receipt token %d→%d work=%d, want one Begin followed by exact Abort", beforeToken, afterToken, workCount)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "test complete"}); err != nil {
		t.Fatalf("finish stable owner: %v", err)
	}
}

func TestDelegateResourceStop_ForegroundShellTimeoutReportsCommittedShellOnce(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	// The decoy is a sentry: it is a parked waiter of the class that stole the
	// old count-based advance (#6003). The duration wait below cannot consume
	// it; a revert to BlockUntil(1) can. See shellReceiptClock.
	decoy := clock.AfterFunc(time.Hour, func() {})
	defer decoy.Stop()
	executor := newDelayedSuccessStreamingExecutor()
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "promote then finish", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.Advance(clock.awaitBlockTimer(t))
	var got shelltool.Result
	select {
	case got = <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after the block timer advanced")
	}
	if got.JobID == "" || got.Reason != "foreground_timeout" {
		t.Fatalf("foreground timeout = %+v, want promoted shell", got)
	}
	c.mu.Lock()
	var token delegateWorkToken
	for _, work := range c.work {
		if work.committed && work.jobID == got.JobID {
			token = work.token
		}
	}
	c.mu.Unlock()
	if token == (delegateWorkToken{}) {
		t.Fatalf("promoted shell %q has no committed controller receipt", got.JobID)
	}
	// Rebinding the resident child affects new starts only. The promoted
	// shell still belongs to the run that admitted it.
	finishDelegateDeliveryGeneration(t, c, lease, "first")
	next := startDelegateSuccessorGeneration(t, c, lease.delegateID, &Session{jobManager: jm})
	defer finishDelegateDeliveryGeneration(t, c, next, "second")
	jm.bindDelegateParent(c, next.delegateID, c.shellAdmission(next), nil, nil)
	c.mu.Lock()
	work := c.work[token.processID]
	pinned := work != nil && work.owner == lease
	c.mu.Unlock()
	close(executor.release)
	waitForShellDone(t, jm, got.JobID)
	if !pinned {
		t.Fatal("rebind lost the original generation's shell reservation")
	}
	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("finished promoted shell retained %d controller receipts", workCount)
	}
	if _, err := c.ReportShellFinished(token, got.JobID); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("second ReportShellFinished = %v, want exact-once stale receipt", err)
	}
}

// A finalizing shell leaves jm.runs before it resolves its stable-delegate
// receipt, so a wait that reads only the run registry reports a shell finished
// while the controller still holds its process receipt. The wait must outlive
// the running-map entry and settle on the receipt.
func TestDelegateResourceStop_FinishedShellWaitOutlivesRunningMapRemoval(t *testing.T) {
	c, jm, _, _ := newStableShellReceiptHarness(t)
	const jobID = "job_finalizing"
	_, _, begin := jm.currentJobParent()
	receipt, err := begin(jobID)
	if err != nil {
		t.Fatalf("begin stable shell receipt: %v", err)
	}
	if err := receipt.Commit(func() {}); err != nil {
		t.Fatalf("commit stable shell receipt: %v", err)
	}

	// jm.runs deliberately holds no entry for jobID: this is the exact
	// finalization window, after the removal and before the receipt is dropped.
	// The receipt is released on the wait's own look at it, so only a wait that
	// looks past the run registry at all can settle here.
	setShellReceiptPollHook(t, func(polled string) {
		if polled == jobID {
			receipt.Finish()
		}
	})

	waitForShellDone(t, jm, jobID)

	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("wait settled with %d controller receipts still held", workCount)
	}
}

func TestDelegateResourceStop_ShellAdmissionSurvivesWatchDetachAndClose(t *testing.T) {
	c, jm, _, _ := newStableShellReceiptHarness(t)
	// Shell admission belongs to the bound generation, independent of the
	// controller used for watches.
	jm.mu.Lock()
	jm.watchTree = nil
	jm.mu.Unlock()
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	if run.DelegateShell == nil {
		jm.discardDelayedShell(run)
		t.Fatal("shell started without a reservation")
	}
	// A close can abandon the running entry as the start commits. Either
	// ordering must settle the original reservation exactly once.
	go jm.abandonRunningJobs()
	if err := run.DelegateShell.Commit(run.Signal); err != nil {
		t.Error(err)
	}
	select {
	case <-run.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("close did not resolve the shell")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.work) != 0 {
		t.Fatalf("close left %d shell reservations", len(c.work))
	}
}

func TestDelegateResourceStop_TimeoutRaceCannotLeakStopMembership(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	executor := newSignalCompletesStreamingExecutor()
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "timeout races stop", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.awaitBlockTimer(t)
	// Capture the exact completion before cancellation. Finalization removes the
	// job from jm.runs before it resolves the stable-delegate receipt and
	// closes done, so a lookup after the race can mistake "removed" for "done".
	jm.mu.Lock()
	runningJobs := jm.runs.Len()
	var shellDone <-chan struct{}
	for _, run := range jm.runs.All() {
		shellDone = run.Done()
	}
	jm.mu.Unlock()
	if runningJobs != 1 || shellDone == nil {
		t.Fatalf("running shells before stop = %d, want one completion signal", runningJobs)
	}
	stopResult, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	c.mu.Lock()
	workMembership := len(c.stop.work)
	c.mu.Unlock()
	if workMembership != 1 {
		t.Fatalf("stop captured %d foreground shell receipts, want one uncommitted receipt", workMembership)
	}
	executeDelegateCancelPlan(cancelPlan)
	clock.Advance(shellReceiptBlockTimeout)
	got := <-result
	if got.Settle != nil {
		got.JobID = got.Settle(true)
	}
	select {
	case <-shellDone:
	case <-time.After(30 * time.Second):
		t.Fatal("timeout-race shell did not finish")
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration after shell race: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile after timeout race: %v", err)
	}
	select {
	case <-stopResult.done:
	default:
		t.Fatal("timeout race leaked stop membership")
	}
	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("timeout race retained %d controller shell receipts", workCount)
	}
}

// shellReceiptClock signals every timer runShell arms. BlockUntil(n) accepts
// any parked waiter — a reminder AfterFunc, a finalize backoff sleep — so a
// test that advances the clock after it can fire before runShell arms its
// block timer, leaving runShell parked in its select forever (#6003). These
// fixtures wait on the block timer's own creation instead.
type shellReceiptClock struct {
	*agenttest.FakeClock
	timers chan time.Duration
}

// shellReceiptBlockTimeoutMS is the foreground block request these fixtures
// pass to runShell. The request is rounded up to job.MinBlockTimeoutMS, and
// that floor is the duration runShell arms.
const shellReceiptBlockTimeoutMS = 1

const shellReceiptBlockTimeout = time.Duration(job.MinBlockTimeoutMS) * time.Millisecond

func newShellReceiptClock() *shellReceiptClock {
	return &shellReceiptClock{FakeClock: agenttest.NewFakeClock(), timers: make(chan time.Duration, 1)}
}

func (c *shellReceiptClock) NewTimer(d time.Duration) clock.Timer {
	timer := c.FakeClock.NewTimer(d)
	select {
	case c.timers <- d:
	default:
		// One slot holds the only timer these fixtures arm. A dropped signal
		// fails awaitBlockTimer loudly instead of parking runShell here.
	}
	return timer
}

// awaitBlockTimer waits until runShell arms its foreground block timer. These
// fixtures pass MaxRuntimeMS zero, so runShell creates no other timer before
// the block timeout; a different timer being armed first is reported rather
// than silently advanced past.
func (c *shellReceiptClock) awaitBlockTimer(t *testing.T) time.Duration {
	t.Helper()
	select {
	case armed := <-c.timers:
		if armed != shellReceiptBlockTimeout {
			t.Fatalf("shell armed timer %s, want the %s block timeout", armed, shellReceiptBlockTimeout)
		}
		return armed
	case <-time.After(30 * time.Second):
		t.Fatalf("runShell never armed its %s block timeout", shellReceiptBlockTimeout)
		return 0
	}
}

func newStableShellReceiptHarness(t *testing.T) (*delegateTreeController, *jobManager, delegateLease, *shellReceiptClock) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	jm := newTestJM(t)
	clock := newShellReceiptClock()
	jm.clock = clock
	jm.bindDelegateParent(c, lease.delegateID, c.shellAdmission(lease), nil, nil)
	return c, jm, lease, clock
}
