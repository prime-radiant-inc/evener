package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

func TestManagerWatchRuntimeRebindAndCallerReplacement(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	snapshot := appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}}}, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}}
	for _, replaceCaller := range []bool{false, true} {
		name := "rebind"
		if replaceCaller {
			name = "caller replaced during outage"
		}
		t.Run(name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			first, second := make(chan appwire.SessionWatchUpdate, 2), make(chan appwire.SessionWatchUpdate, 2)
			first <- snapshot
			second <- snapshot
			client := &managerRecoverClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, streams: make(chan chan appwire.SessionWatchUpdate, 2), watches: make(chan struct{}, 2), offlineReads: make(chan struct{}, 1), ended: make(chan struct{}, 2)}
			client.streams <- first
			client.streams <- second
			root.SetHubClient(client)
			result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"communicate"}, "completion": true}})
			if err != nil {
				t.Fatal(err)
			}
			_ = result
			<-client.watches
			client.mu.Lock()
			client.offline = true
			client.mu.Unlock()
			close(first)
			select {
			case <-client.offlineReads: // The consumer suspended and checked State.
			case <-t.Context().Done():
				t.Fatal("consumer did not suspend on lost connection")
			}
			jm := root.jobManager
			if jm == nil {
				t.Fatal("missing journal owner")
			}
			var watchID string
			for _, hs := range jm.TestSnapshot().HubStates {
				if hs.Ref == ref {
					watchID = hs.WatchID
					if !hs.Suspended {
						t.Fatal("connection loss did not suspend existing watch")
					}
				}
			}
			if watchID == "" {
				t.Fatal("connection loss destroyed watch")
			}
			client.mu.Lock()
			client.offline = false
			if replaceCaller {
				client.view.InstanceID = "replacement-manager"
			}
			client.mu.Unlock()
			root.HubBindingChanged()
			if replaceCaller {
				select {
				case <-client.ended:
				case <-t.Context().Done():
					t.Fatal("caller replacement did not end old watch")
				}
				if managerWatchActive(jm, watchID) {
					t.Fatal("caller replacement rearmed old watch")
				}
				select {
				case <-client.watches:
					t.Fatal("changed caller resubscribed old watch")
				default:
				}
			} else {
				select {
				case <-client.watches:
				case <-t.Context().Done():
					t.Fatal("matching authority did not reissue watch")
				}
				if !managerWatchActive(jm, watchID) {
					t.Fatal("rebind replaced the original watch ID")
				}
				close(second)
				select {
				case <-client.ended:
				case <-t.Context().Done():
					t.Fatal("closed rebound subscription did not end watch")
				}
			}
			interruptions, ends := 0, 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.WatchSend == nil || event.WatchSend.Key.WatchID != watchID {
					continue
				}
				if event.WatchSend.TriggerIdentity == ref+"#interruption" && !event.WatchSend.EndNotice {
					interruptions++
				}
				if event.WatchSend.EndNotice {
					ends++
				}
			}
			// No episode delivers an interruption frame: the rebind episode
			// recovers inside the outage budget, and the closed rebound stream
			// ends through the durable re-register notice (job-control.md).
			if interruptions != 0 || ends != 1 {
				t.Fatalf("watch notices: interruptions=%d, want 0; ends=%d, want 1", interruptions, ends)
			}
		})
	}
}

func TestManagerWatchTargetReplacementAndUnsupportedObservation(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	for _, tc := range []struct {
		name   string
		update appwire.SessionWatchUpdate
	}{
		{"target replaced", appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: "8@worker", Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: "replacement"}}}, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: "replacement", GenerationID: "8@worker"}}},
		{"unsupported observation", appwire.SessionWatchUpdate{Event: "unsupported", Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "bad", CausalKnown: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			stream := make(chan appwire.SessionWatchUpdate, 2)
			stream <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}}}, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}}
			client := &managerRecoverClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, streams: make(chan chan appwire.SessionWatchUpdate, 1), watches: make(chan struct{}, 1), ended: make(chan struct{}, 1)}
			client.streams <- stream
			root.SetHubClient(client)
			if _, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"status"}}}); err != nil {
				t.Fatal(err)
			}
			<-client.watches
			stream <- tc.update
			select {
			case <-client.ended:
			case <-t.Context().Done():
				t.Fatal("replacement/unsupported observation left watch running")
			}
			for _, event := range loadJobStoreEvents(t, root.jobManager) {
				if event.WatchSend != nil && event.WatchSend.EndNotice {
					if managerWatchActive(root.jobManager, event.WatchSend.Key.WatchID) {
						t.Fatal("ended watch is still active")
					}
					return
				}
			}
			t.Fatal("missing durable end notice")
		})
	}
}

func TestManagerWatchUnrecoverableRebindEndsDurably(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	ctx := t.Context()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	stream := make(chan appwire.SessionWatchUpdate, 1)
	stream <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}}}, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}}
	base := &managerRecoverClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, streams: make(chan chan appwire.SessionWatchUpdate, 1), watches: make(chan struct{}, 1), offlineReads: make(chan struct{}, 1), ended: make(chan struct{}, 1)}
	base.streams <- stream
	client := &managerRejectedRebindClient{managerRecoverClient: base}
	root.SetHubClient(client)

	if _, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"status"}}}); err != nil {
		t.Fatal(err)
	}
	<-base.watches
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(stream)
	select {
	case <-base.offlineReads:
	case <-ctx.Done():
		t.Fatal("watch did not suspend")
	}
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	root.HubBindingChanged()
	select {
	case <-base.ended:
	case <-ctx.Done():
		t.Fatal("unrecoverable subscription refusal did not end watch")
	}
	if got := client.attempts.Load(); got != 2 {
		t.Fatalf("subscription attempts=%d, want 2", got)
	}
	for _, event := range loadJobStoreEvents(t, root.jobManager) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID != "" && event.WatchSend.TriggerIdentity == ref+"#ended" && event.WatchSend.EndNotice {
			return
		}
	}
	t.Fatal("unrecoverable subscription refusal did not queue a durable end notice")
}

func TestManagerWatchRuntimeToolRegistersAndObserves(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerWatchClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, updates: make(chan appwire.SessionWatchUpdate, 8), requests: make(chan appwire.SessionWatchRequest, 2)}
	client.updates <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:worker", InstanceID: "worker-instance"}}, BootGeneration: "7@worker"}, Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker"}}
	root.SetHubClient(client)

	result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "watch", Name: "job_watch", Arguments: json.RawMessage(`{"operation":"create","hub":{"ref":"local:worker","events":["communicate"],"completion":true},"intent":"Watching worker completion"}`)})
	if result.IsError {
		t.Fatalf("Manager job_watch rejected: %+v", result)
	}
	select {
	case got := <-client.requests:
		if got.Ref != "local:worker" || !got.Completion {
			t.Fatalf("request=%+v", got)
		}
	case <-t.Context().Done():
		t.Fatal("watch not subscribed")
	}
}

// An accepted terminal winner, not status or request intent, completes a root
// watch. This drives the job manager's real durable watch journal and wake rail.
func TestManagerWatchCompletionAndRestart(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, generation = "local:worker", "7@worker"
	watch, err := configureHubWatch(jm, ref, "worker-instance", generation, "local:manager", []string{"question", "communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	done := true
	rejected := false
	observations := []struct {
		name      string
		metadata  appwire.SessionObservationMetadata
		completed bool
	}{
		{"question", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "question", CausalKnown: true}, false},
		{"wait", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "wait", CausalKnown: true, EndTurn: true, EndReason: "wait", TerminalAccepted: &done}, false},
		{"stale generation", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: "6@worker", EntryID: "stale", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &done}, false},
		{"rejected done", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "rejected", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &rejected}, false},
		{"accepted waiting", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "accepted-waiting", CausalKnown: true, EndTurn: true, EndReason: "wait", TerminalAccepted: &done}, false},
		{"accepted done", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "accepted-done", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &done}, true},
	}
	for _, tc := range observations {
		if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Metadata: tc.metadata}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		present := managerWatchActive(jm, watch.WatchID)
		if present == tc.completed {
			t.Fatalf("%s: watch present=%t, completed=%t", tc.name, present, tc.completed)
		}
	}
	events := loadJobStoreEvents(t, jm)
	completions := 0
	for _, event := range events {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/7@worker/accepted-done::completed" && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("completion deliveries=%d, want 1", completions)
	}
}

func TestManagerWatchCompletionAfterEarlierSameEntryObservation(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	first := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "result", CausalKnown: true}
	if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: first}); err != nil {
		t.Fatal(err)
	}
	if !managerWatchActive(jm, watch.WatchID) {
		t.Fatal("an unaccepted entry completed the watch")
	}
	accepted := true
	terminal := first
	terminal.EndTurn, terminal.EndReason, terminal.TerminalAccepted = true, "done", &accepted
	for range 2 {
		if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}); err != nil {
			t.Fatal(err)
		}
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("accepted terminal evidence for an earlier entry did not complete the watch")
	}
	completions := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == instance+"/"+generation+"/result:communicate:completed" && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("terminal evidence delivered %d completions, want exactly one", completions)
	}
}

// TestManagerWatchAwaitAnswerNotificationWakeSettlesCompletion reproduces the
// background-wake completion path: a worker pauses with send_and_await_answer,
// a first job wake yields quietly (watch stays open), a second job wake finishes
// the work with send_and_end_turn (watch settles exactly once via the recorded
// continuation link), and later unrelated work after the wait cleared does not
// link back to the paused execution.
// TestManagerWatchAwaitAnswerWakeSettlesCompletion verifies both background-wake
// paths (job notifications and delegate-attention-only wakes): a worker pauses
// with send_and_await_answer, a quiet wake keeps the watch open, a resolving
// wake settles the bound Manager completion watch exactly once via recorded
// continuation links, and later unrelated work after clearing carries no link.
func TestManagerWatchAwaitAnswerWakeSettlesCompletion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		deliver func(t *testing.T, worker *Session, label string)
	}{
		{
			name: "job notification",
			deliver: func(t *testing.T, worker *Session, label string) {
				t.Helper()
				enqueueCompletedJobNotification(t, worker, "job-"+label)
			},
		},
		{
			name: "delegate attention",
			deliver: func(t *testing.T, worker *Session, label string) {
				t.Helper()
				id := "delegate:dlg_" + label + "/report/1"
				body := fmt.Sprintf(`<delegate-notification delegate_id="dlg_%s" kind="report">%s</delegate-notification>`, label, label)
				if appended, err := worker.appendDelegateNotificationDurably(id, body); err != nil || !appended {
					t.Fatalf("appendDelegateNotificationDurably(%s): appended=%t err=%v", id, appended, err)
				}
				if err := worker.armDelegateAttention(id); err != nil {
					t.Fatalf("armDelegateAttention(%s): %v", id, err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workerAdapter := newFakeAdapter("openai",
				awaitAnswerCall("await"),
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet", `{"content":"still waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("finish", `{"content":"work finished and verified","next":"send_and_end_turn"}`))
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("later", `{"content":"unrelated follow-up","next":"send_and_end_turn"}`))
				},
			)
			worker := newSession(t, withAdapter(workerAdapter), withStateDir(t.TempDir()))
			ctx := tripwireCtx(t)

			// Execution A: pause with send_and_await_answer.
			if _, err := worker.ProcessInput(ctx, "start the work", nil); err != nil {
				t.Fatalf("initial ProcessInput: %v", err)
			}
			requireAwaiting(t, worker)

			// Execution B1: wake that yields quietly; wait stays set.
			tc.deliver(t, worker, "quiet")
			if _, err := worker.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
				t.Fatalf("quiet wake: %v", err)
			}
			requireAwaiting(t, worker)

			// Execution B2: wake that resolves with send_and_end_turn.
			tc.deliver(t, worker, "done")
			if _, err := worker.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
				t.Fatalf("resolving wake: %v", err)
			}
			if worker.AwaitingAnswer() || worker.State() != SessionIdle {
				t.Fatalf("after resolving wake: awaiting=%v state=%q, want cleared and idle", worker.AwaitingAnswer(), worker.State())
			}

			// Execution C: unrelated later wake after wait cleared.
			tc.deliver(t, worker, "unrelated")
			if _, err := worker.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
				t.Fatalf("unrelated later wake: %v", err)
			}

			var awaitTurnID, finishTurnID, laterTurnID string
			for _, turn := range transcriptTurnsOf(t, worker) {
				if turn.Kind != schema.TurnCommunicate || turn.Communicate == nil {
					continue
				}
				switch turn.Communicate.CallID {
				case "await":
					awaitTurnID = turn.TurnID
				case "finish":
					finishTurnID = turn.TurnID
				case "later":
					laterTurnID = turn.TurnID
				}
			}
			if awaitTurnID == "" || finishTurnID == "" || laterTurnID == "" {
				t.Fatalf("missing execution turn IDs: await=%q finish=%q later=%q", awaitTurnID, finishTurnID, laterTurnID)
			}

			path := worker.TranscriptPath()
			worker.Close()

			index, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
			if err != nil {
				t.Fatalf("transcriptindex.Open: %v", err)
			}
			defer index.Close()

			unrelatedMatch, _, err := index.AnswerContinuation(ctx, awaitTurnID, laterTurnID, nil)
			if err != nil {
				t.Fatalf("AnswerContinuation(unrelated): %v", err)
			}
			if unrelatedMatch {
				t.Fatalf("unrelated later turn %q falsely linked back to paused turn %q", laterTurnID, awaitTurnID)
			}

			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			jm := root.jobManager
			const ref, instance, generation = "local:worker", "instance", "7@worker"
			watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
			if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{
				BootGeneration: generation,
				Thread:         appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: awaitTurnID}},
			}}); err != nil {
				t.Fatal(err)
			}
			lookup := func(_, _, _, ancestor, candidate string) (bool, error) {
				matches, _, err := index.AnswerContinuation(ctx, ancestor, candidate, nil)
				return matches, err
			}
			window, err := index.Latest(40)
			if err != nil {
				t.Fatal(err)
			}
			sawAwait, sawFinish := false, false
			for _, candidate := range window.Candidates {
				obs := candidate.Item.Observation
				if obs == nil || obs.TerminalAccepted == nil || !*obs.TerminalAccepted || !obs.EndTurn {
					continue
				}
				metadata := *obs
				metadata.Ref, metadata.InstanceID, metadata.GenerationID, metadata.EntryID = ref, instance, generation, candidate.Item.TranscriptKey
				if err := jm.OnHubObservationLookup(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata}, false, lookup); err != nil {
					t.Fatal(err)
				}
				switch candidate.TurnID {
				case awaitTurnID:
					sawAwait = true
					if !managerWatchActive(jm, watch.WatchID) {
						t.Fatal("send_and_await_answer settled the completion watch instead of pausing it")
					}
				case finishTurnID:
					sawFinish = true
					if managerWatchActive(jm, watch.WatchID) {
						t.Fatal("resolving wake did not settle the Manager completion watch")
					}
				}
			}
			if !sawAwait || !sawFinish {
				t.Fatalf("projection saw await=%v finish=%v, want both", sawAwait, sawFinish)
			}
			completions := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && !event.WatchSend.EndNotice {
					completions++
				}
			}
			if completions != 1 {
				t.Fatalf("completions = %d, want 1", completions)
			}
		})
	}
}

// TestManagerWatchFreshBindAfterQuietWakeUsesAwaitingTurn verifies that a
// completion watch registered after a waiting worker ran quiet background
// wakes binds to the paused send_and_await_answer execution rather than the
// latest quiet wake — both when the daemon reports AwaitingAnswerTurnID
// directly (even after >40 quiet wakes push the paused turn past the initial
// snapshot window) and when an older daemon omits AwaitingAnswerTurnID and the
// paused turn still sits inside the snapshot window.
func TestManagerWatchFreshBindAfterQuietWakeUsesAwaitingTurn(t *testing.T) {
	t.Parallel()
	accepted := true
	cases := []struct {
		name           string
		awaitingAnswer bool
		awaitingTurnID string
		snapshotTurns  []appwire.Turn
		wantSettled    bool
	}{
		{
			name:           "authoritative_turn_id_past_snapshot_window",
			awaitingAnswer: true,
			awaitingTurnID: "A",
			snapshotTurns:  nil, // Turn A fell off the initial 40-item window.
			wantSettled:    true,
		},
		{
			name:           "older_daemon_snapshot_window_fallback",
			awaitingAnswer: true,
			awaitingTurnID: "",
			snapshotTurns: []appwire.Turn{{
				ID: "A",
				Items: []appwire.ThreadItem{{
					Type: "agentMessage",
					Observation: &appwire.SessionObservationMetadata{
						TurnID:           "A",
						EndTurn:          true,
						EndReason:        "await_answer",
						TerminalAccepted: &accepted,
						CausalKnown:      true,
					},
				}},
			}},
			wantSettled: true,
		},
		{
			name:           "cleared_awaiting_ignores_stray_turn_id",
			awaitingAnswer: false,
			awaitingTurnID: "A",
			snapshotTurns:  nil,
			wantSettled:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			jm := root.jobManager
			const ref, instance, generation = "local:worker", "instance", "7@worker"
			watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "worker.jsonl")
			w, err := transcript.NewWriter(path, transcript.Header{SessionID: "worker"})
			if err != nil {
				t.Fatal(err)
			}
			appendEntry := func(e schema.Turn) {
				t.Helper()
				e.Format = schema.TurnFormatIdentity
				if _, err := w.Record(e, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
					t.Fatal(err)
				}
			}
			// A paused with send_and_await_answer; B was a quiet wake (not an
			// answer to A); C is the reply linking to A.
			appendEntry(schema.Turn{TurnID: "A", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCommunicate, CausalKnown: true,
				Communicate: &schema.CommunicateInfo{CallID: "await-a", Message: "Which db?", EndTurn: true, AwaitAnswer: true}})
			appendEntry(schema.Turn{TurnID: "A", Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "await-a", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}},
			}}})
			appendEntry(schema.Turn{TurnID: "B", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnSteering, SteeringKind: events.SteeringKindNotification, Message: llm.User("job tick")})
			appendEntry(schema.Turn{TurnID: "C", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("postgres"), AnswerToTurnIDs: []string{"A"}})
			appendEntry(schema.Turn{TurnID: "C", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCommunicate, CausalKnown: true,
				Communicate: &schema.CommunicateInfo{CallID: "done-c", Message: "done", EndTurn: true}})
			appendEntry(schema.Turn{TurnID: "C", Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "done-c", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}},
			}}})
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			index, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
			if err != nil {
				t.Fatal(err)
			}
			defer index.Close()

			scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
			if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{
				BootGeneration:        generation,
				LatestExecutionTurnID: "B",
				Thread: appwire.Thread{
					Evener: appwire.EvenerThread{
						Ref:                  ref,
						InstanceID:           instance,
						AwaitingAnswer:       tc.awaitingAnswer,
						AwaitingAnswerTurnID: tc.awaitingTurnID,
					},
					Turns: tc.snapshotTurns,
				},
			}}); err != nil {
				t.Fatal(err)
			}

			lookup := func(_, _, _, ancestor, candidate string) (bool, error) {
				matches, _, err := index.AnswerContinuation(context.Background(), ancestor, candidate, nil)
				return matches, err
			}
			doneMeta := appwire.SessionObservationMetadata{
				Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "entry-c",
				TurnID: "C", EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true,
			}
			if err := jm.OnHubObservationLookup(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: doneMeta}, false, lookup); err != nil {
				t.Fatal(err)
			}
			settled := !managerWatchActive(jm, watch.WatchID)
			if settled != tc.wantSettled {
				t.Fatalf("watch settled = %v, want %v", settled, tc.wantSettled)
			}
		})
	}
}

// send_and_await_answer ends its execution without being the reply the
// Manager's completion watch is waiting for. The recorded observation says
// await_answer, which keeps the watch live; the later reply's execution links
// back through AnswerToTurnIDs and its accepted send settles the watch exactly
// once.
func TestManagerWatchAwaitAnswerPausesCompletion(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, instance, generation = "local:worker", "instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
	if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{
		BootGeneration: generation,
		Thread:         appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "A"}},
	}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "worker.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	appendEntry := func(e schema.Turn) {
		t.Helper()
		e.Format = schema.TurnFormatIdentity
		if _, err := w.Record(e, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	appendAccepted := func(id string, awaitAnswer bool) {
		appendEntry(schema.Turn{TurnID: id, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCommunicate, CausalKnown: true,
			Communicate: &schema.CommunicateInfo{CallID: id, Message: id, EndTurn: true, AwaitAnswer: awaitAnswer}})
		appendEntry(schema.Turn{TurnID: id, Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}},
		}}})
	}
	appendAccepted("A", true)
	appendEntry(schema.Turn{TurnID: "B", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("B"), AnswerToTurnIDs: []string{"A"}})
	appendEntry(schema.Turn{TurnID: "C", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("C"), AnswerToTurnIDs: []string{"B"}})
	appendAccepted("C", false)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	index, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	lookup := func(_, _, _, ancestor, candidate string) (bool, error) {
		matches, _, err := index.AnswerContinuation(context.Background(), ancestor, candidate, nil)
		return matches, err
	}
	window, err := index.Latest(40)
	if err != nil {
		t.Fatal(err)
	}
	delivered := map[string]bool{}
	for _, candidate := range window.Candidates {
		obs := candidate.Item.Observation
		if obs == nil || obs.TerminalAccepted == nil || !*obs.TerminalAccepted || !obs.EndTurn {
			continue
		}
		metadata := *obs
		metadata.Ref, metadata.InstanceID, metadata.GenerationID, metadata.EntryID = ref, instance, generation, candidate.Item.TranscriptKey
		if err := jm.OnHubObservationLookup(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata}, false, lookup); err != nil {
			t.Fatal(err)
		}
		switch candidate.TurnID {
		case "A":
			delivered["A"] = true
			if !managerWatchActive(jm, watch.WatchID) {
				t.Fatal("send_and_await_answer settled the completion watch instead of pausing it")
			}
		case "C":
			delivered["C"] = true
			if managerWatchActive(jm, watch.WatchID) {
				t.Fatal("the later reply's terminal evidence did not settle the watch")
			}
		}
	}
	if !delivered["A"] || !delivered["C"] {
		t.Fatalf("projection delivered turns %v, want both the wait and the reply", delivered)
	}
	completions := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("completion deliveries=%d, want exactly one", completions)
	}
}

func TestManagerWatchUnknownCausalityReplay(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, generation = "local:worker", "7@worker"
	watch, err := configureHubWatch(jm, ref, "worker-instance", generation, "local:manager", []string{"communicate"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id    string
		event string
		known bool
	}{{"old-unstamped", "status", false}, {"current-stamped", "communicate", true}} {
		if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Event: tc.event, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: tc.id, CausalKnown: tc.known}}); err != nil {
			t.Fatal(err)
		}
	}
	events := loadJobStoreEvents(t, jm)
	qualified, gaps := 0, 0
	for _, event := range events {
		if event.WatchSend == nil {
			continue
		}
		if event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/7@worker/old-unstamped:status" && !event.WatchSend.EndNotice {
			gaps++
		}
		if event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/7@worker/current-stamped:communicate" && !event.WatchSend.EndNotice {
			qualified++
		}
	}
	if gaps != 1 || qualified != 1 {
		t.Fatalf("unknown replay or later delivery mishandled: gaps=%d qualified=%d", gaps, qualified)
	}
}

func TestManagerWatchRebindAndDisable(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	watch, err := configureHubWatch(jm, "local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, false)
	if err != nil {
		t.Fatal(err)
	}
	jm.SuspendHubWatch(watch.WatchID)
	present := managerWatchActive(jm, watch.WatchID)
	if !present {
		t.Fatal("transport loss destroyed watch")
	}
	if err := endHubWatches(jm, "manager disabled"); err != nil {
		t.Fatal(err)
	}
	present = managerWatchActive(jm, watch.WatchID)
	if present {
		t.Fatal("disabled watch remains active")
	}
	events := loadJobStoreEvents(t, jm)
	ended := 0
	for _, event := range events {
		if event.WatchSend != nil && event.WatchSend.EndNotice {
			ended++
		}
	}
	if ended != 1 {
		t.Fatalf("ended notices=%d, want 1", ended)
	}
	// A later enabled setting cannot recreate a watch that left the journal.
	if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", CausalKnown: true, EntryID: "later"}}); err != nil {
		t.Fatal(err)
	}
	present = managerWatchActive(jm, watch.WatchID)
	if present {
		t.Fatal("off/on resurrected old watch")
	}
}

func TestManagerWatchSnapshotLiveRaceAndPendingIdentity(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	accepted := true
	metadata := appwire.SessionObservationMetadata{EntryID: "terminal-1", EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true}
	initial := appwire.SessionWatchUpdate{
		Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
		Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{
			Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance},
			Turns:  []appwire.Turn{{Items: []appwire.ThreadItem{{ID: "terminal-1", Observation: &metadata}}}},
		}},
	}
	if err := onHubObservation(jm, watch.WatchID, initial); err != nil {
		t.Fatal(err)
	}
	live := appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata}
	live.Metadata.Ref, live.Metadata.InstanceID, live.Metadata.GenerationID = ref, instance, generation
	if err := onHubObservation(jm, watch.WatchID, live); err != nil {
		t.Fatal(err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("completed watch remained active at wake")
	}
	completions := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/7@worker/terminal-1:communicate:completed" && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("snapshot/live completion deliveries=%d, want one", completions)
	}
}

func TestHubCompletionFromRecordedRootReplies(t *testing.T) {
	for _, tc := range []struct {
		name           string
		steps          []func(llm.Request) llm.Response
		legacyReason   string
		stopResult     string
		wantTerminal   string
		delegates, job bool
		wantMessages   int
		wantCompletion bool
	}{
		{name: "quiet with three running delegates", delegates: true, steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet", `{"content":"waiting on delegates","next":"log_quietly_and_end_turn"}`)
			},
		}},
		{name: "explicit reply with running job", job: true, wantMessages: 1, wantCompletion: true, wantTerminal: "Server up", steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: json.RawMessage(`{"command":"serve","mode":"background"}`)})
			},
			func(llm.Request) llm.Response { return quietYieldResponse("reply", `{"content":"Server up"}`) },
		}},
		{name: "bare-text reply", wantMessages: 1, wantCompletion: true, wantTerminal: "Server up", steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return bareTextResponse("Server up", llm.FinishReasonStop) },
			func(llm.Request) llm.Response { return agenttest.FinalResponse("Unexpected retry") },
		}},
		{name: "bare-text Stop replacement", wantMessages: 2, wantCompletion: true, wantTerminal: "Replacement", stopResult: `{"continue":false,"stopReason":"Replacement"}`, steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return bareTextResponse("Vetoed draft", llm.FinishReasonStop) },
		}},
		{name: "historical waiting_on_work", legacyReason: "waiting_on_work", wantMessages: 1},
		{name: "historical needs_response", legacyReason: "needs_response", wantMessages: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newHeldJobEnvironment(t.TempDir())
			watched := newSession(t, withEnv(env), withSteps(tc.steps...), withStateDir(t.TempDir()))
			t.Cleanup(env.releaseJob)
			if tc.delegates {
				for i := range 3 {
					child := newSession(t)
					id := fmt.Sprintf("child-%d", i)
					watched.subagents.track(&subagent{id: id, sess: child, running: true})
					t.Cleanup(func() { watched.subagents.remove(id) })
				}
			}
			open := func() *transcriptindex.Index {
				t.Helper()
				idx, err := transcriptindex.Open(watched.TranscriptPath(), t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := idx.Close(); err != nil {
						t.Error(err)
					}
				})
				return idx
			}
			live := open()
			if tc.stopResult != "" {
				installCommunicateStopHook(watched, func() string { return tc.stopResult })
			}
			if tc.legacyReason != "" {
				if err := watched.deliverCommunicate(events.CommunicateData{CallID: "legacy", EndTurn: true, Message: "Historical reply", EndReason: tc.legacyReason}); err != nil {
					t.Fatal(err)
				}
				state := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true}`)
				watched.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "legacy", Name: "communicate", ToolState: state}}}})
			} else {
				reply, err := watched.ProcessInput(tripwireCtx(t), "Question", nil)
				if err != nil {
					t.Fatal(err)
				}
				if tc.delegates && (!watched.quietlyYielded() || reply != "") {
					t.Fatalf("quiet reply=%q, yielded=%v", reply, watched.quietlyYielded())
				}
				if tc.job && len(sessionRunningJobIDs(watched)) != 1 {
					t.Fatal("background job not running when reply was delivered")
				}
			}
			const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
			for _, read := range []struct {
				idx    *transcriptindex.Index
				replay bool
			}{{live, false}, {open(), true}} {
				jm := newHubWatchManager(t)
				watch, err := configureHubWatch(jm, ref, instance, generation, "local:manager", []string{"communicate"}, true)
				if err != nil {
					t.Fatal(err)
				}
				var window transcriptindex.Window
				if err := read.idx.ReadObserved(time.Now, func(s *transcriptindex.Snapshot, _ time.Time) error { window, err = s.Latest(40); return err }); err != nil {
					t.Fatal(err)
				}
				var turns []appwire.Turn
				var accepted []string
				for _, candidate := range window.Candidates {
					item := candidate.Item
					if item.Type != "agentMessage" {
						continue
					}
					if obs := item.Observation; obs != nil && obs.TerminalAccepted != nil && *obs.TerminalAccepted {
						accepted = append(accepted, item.Text)
						if tc.legacyReason != "" && obs.EndReason != tc.legacyReason {
							t.Errorf("replay=%t: end reason=%q, want %q", read.replay, obs.EndReason, tc.legacyReason)
						}
					}
					turn := candidate.Turn
					turn.Items = []appwire.ThreadItem{item}
					turns = append(turns, turn)
					if !read.replay && item.Observation != nil {
						obs := *item.Observation
						obs.Ref, obs.InstanceID, obs.GenerationID, obs.EntryID = ref, instance, generation, item.ID
						if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Metadata: obs, Event: "communicate"}); err != nil {
							t.Fatal(err)
						}
					}
				}
				if len(turns) != tc.wantMessages {
					t.Errorf("replay=%t: agent messages=%d, want %d", read.replay, len(turns), tc.wantMessages)
				}
				wantTerminal := tc.wantTerminal
				if tc.legacyReason != "" {
					wantTerminal = "Historical reply"
				}
				if wantTerminal != "" && (len(accepted) != 1 || accepted[0] != wantTerminal) || wantTerminal == "" && len(accepted) != 0 {
					t.Errorf("replay=%t: accepted=%q, want %q", read.replay, accepted, wantTerminal)
				}
				if read.replay {
					snapshot := &appwire.ThreadReadResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}, Turns: turns}, BootGeneration: generation, LatestExecutionTurnID: window.LatestExecutionTurnID}
					if err := onHubObservation(jm, watch.WatchID, appwire.SessionWatchUpdate{Snapshot: snapshot}); err != nil {
						t.Fatal(err)
					}
				}
				if active := managerWatchActive(jm, watch.WatchID); active == tc.wantCompletion {
					t.Errorf("replay=%t: active=%t, want completion=%t", read.replay, active, tc.wantCompletion)
				}
			}
		})
	}
}

func TestHubCompletionWaitsForExplicitReplyStopHook(t *testing.T) {
	var readMidTurn func()
	watched := newSession(t, withSteps(
		func(llm.Request) llm.Response { return quietYieldResponse("first", `{"content":"First winner"}`) },
		func(llm.Request) llm.Response {
			readMidTurn()
			return quietYieldResponse("second", `{"content":"Second call"}`)
		},
	), withStateDir(t.TempDir()))
	idx, err := transcriptindex.Open(watched.TranscriptPath(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	}()
	check := func(want bool) {
		t.Helper()
		if err := idx.ReadObserved(time.Now, func(s *transcriptindex.Snapshot, _ time.Time) error {
			window, err := s.Latest(40)
			if err != nil {
				return err
			}
			for _, candidate := range window.Candidates {
				if candidate.Item.CallID != "first" || candidate.Item.Type != "agentMessage" {
					continue
				}
				obs := candidate.Item.Observation
				if got := obs != nil && obs.TerminalAccepted != nil && *obs.TerminalAccepted; got != want {
					t.Errorf("first call terminal acceptance=%t, want %t", got, want)
				}
				return nil
			}
			return errors.New("first communicate card not found")
		}); err != nil {
			t.Error(err)
		}
	}
	var sawBlock bool
	readMidTurn = func() { sawBlock = true; check(false) }
	stops := 0
	installCommunicateStopHook(watched, func() string {
		stops++
		if stops == 1 {
			return `{"decision":"block","reason":"Continue"}`
		}
		return `{}`
	})
	got, err := watched.ProcessInput(tripwireCtx(t), "Question", nil)
	if err != nil || !sawBlock || got != "First winner" {
		t.Fatalf("reply=%q continued=%t err=%v", got, sawBlock, err)
	}
	check(true)
}

// hubWatchAffordancesRoot wires a Manager session to a stub hub client whose
// first update is preloaded, so a hub watch create settles synchronously.
func hubWatchAffordancesRoot(t *testing.T, first appwire.SessionWatchUpdate) (*Session, *managerWatchClient) {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerWatchClient{
		view:     appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		updates:  make(chan appwire.SessionWatchUpdate, 8),
		requests: make(chan appwire.SessionWatchRequest, 2),
	}
	client.updates <- first
	root.SetHubClient(client)
	return root, client
}

// The acceptance centerpiece: note must work end to end on hub watches —
// accepted at create, reported by the create result, stored on the durable
// watch record, shown by job_watch list and inspect, and delivered with every
// fire of the watch, exactly like an ordinary watch.
func TestHubWatchNoteRidesCreateListInspectAndDelivery(t *testing.T) {
	t.Parallel()
	const note = "annotating this watch per the fleet checklist"
	root, _ := hubWatchAffordancesRoot(t, hubWorkerSnapshot())

	result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
		"operation": "create",
		"hub":       map[string]any{"ref": "local:worker", "events": []string{"communicate"}},
		"note":      note,
	})
	if err != nil {
		t.Fatalf("hub watch create with note rejected: %v", err)
	}
	state := hubCreateResultState(t, result)
	if state.Note != note {
		t.Fatalf("create result note=%q, want %q", state.Note, note)
	}
	jm := root.jobManager

	registered := false
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchRegistered && event.Watch != nil && event.Watch.Config != nil && event.WatchID == state.WatchID {
			registered = true
			if event.Watch.Config.Note != note {
				t.Fatalf("registered watch note=%q, want %q", event.Watch.Config.Note, note)
			}
		}
	}
	if !registered {
		t.Fatal("hub watch registration record not found")
	}

	var listed watch.InspectResult
	for _, row := range jm.WatchListToolResult().Watches {
		if row.WatchID == state.WatchID {
			listed = row
		}
	}
	if listed.WatchID == "" {
		t.Fatal("hub watch missing from job_watch list")
	}
	if listed.Note != note {
		t.Fatalf("list row note=%q, want %q", listed.Note, note)
	}
	if inspect := jm.InspectWatchByID(state.WatchID); inspect.Note != note {
		t.Fatalf("inspect note=%q, want %q", inspect.Note, note)
	}

	if err := hubWorkerObserve(jm, state.WatchID, "result", false); err != nil {
		t.Fatal(err)
	}
	sends := hubWatchPendingSends(t, jm, state.WatchID)
	if len(sends) != 1 {
		t.Fatalf("observation deliveries=%d, want 1", len(sends))
	}
	if !strings.Contains(sends[0].Frame, note) {
		t.Fatalf("delivered frame does not carry the note:\n%s", sends[0].Frame)
	}
}

// The roster watch is also a watch the Manager annotates: its note rides the
// initial snapshot frame like any other watch payload.
func TestHubRosterWatchNoteRidesTheRosterFrame(t *testing.T) {
	t.Parallel()
	const note = "fleet roster annotated for the morning sweep"
	root, _ := hubWatchAffordancesRoot(t, rosterUpdate(1, true, rosterEntry("local:worker", "new")))

	result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
		"operation": "create",
		"hub":       map[string]any{"scope": "top_level"},
		"note":      note,
	})
	if err != nil {
		t.Fatalf("roster watch create with note rejected: %v", err)
	}
	state := hubCreateResultState(t, result)
	if state.Note != note {
		t.Fatalf("create result note=%q, want %q", state.Note, note)
	}
	sends := hubWatchPendingSends(t, root.jobManager, state.WatchID)
	if len(sends) != 1 {
		t.Fatalf("roster deliveries=%d, want the initial snapshot", len(sends))
	}
	if !strings.Contains(sends[0].Frame, note) {
		t.Fatalf("roster frame does not carry the note:\n%s", sends[0].Frame)
	}
}

// every maps onto the hub event vocabulary: with one selected kind, each Nth
// matching observation delivers. A replay of a suppressed entry is not a new
// occurrence — it must not advance the throttle count.
func TestHubWatchEveryThrottlesObservationFires(t *testing.T) {
	t.Parallel()
	root, _ := hubWatchAffordancesRoot(t, hubWorkerSnapshot())
	result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
		"operation": "create",
		"hub":       map[string]any{"ref": "local:worker", "events": []string{"communicate"}},
		"every":     float64(2),
	})
	if err != nil {
		t.Fatalf("hub watch create with every rejected: %v", err)
	}
	state := hubCreateResultState(t, result)
	jm := root.jobManager

	observe := func(entry string) error {
		return hubWorkerObserve(jm, state.WatchID, entry, false)
	}
	for _, entry := range []string{"first", "second", "third"} {
		if err := observe(entry); err != nil {
			t.Fatal(err)
		}
	}
	// The first entry was suppressed by the throttle, so its replay dedups
	// rather than counting again and delivering the third observation.
	if err := observe("first"); err != nil {
		t.Fatal(err)
	}

	sends := hubWatchPendingSends(t, jm, state.WatchID)
	wantIdentity := "worker-instance/7@worker/second:communicate"
	if len(sends) != 1 || sends[0].TriggerIdentity != wantIdentity {
		t.Fatalf("delivered observation identities=%v, want exactly [%s]", hubWatchSentIdentities(sends), wantIdentity)
	}
}

// every:1 is the unset default, like the ordinary path: every matching
// observation delivers.
func TestHubWatchEveryOneDeliversEveryObservation(t *testing.T) {
	t.Parallel()
	root, _ := hubWatchAffordancesRoot(t, hubWorkerSnapshot())
	result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
		"operation": "create",
		"hub":       map[string]any{"ref": "local:worker", "events": []string{"communicate"}},
		"every":     float64(1),
	})
	if err != nil {
		t.Fatalf("hub watch create with every=1 rejected: %v", err)
	}
	state := hubCreateResultState(t, result)
	jm := root.jobManager

	for _, entry := range []string{"first", "second"} {
		if err := hubWorkerObserve(jm, state.WatchID, entry, false); err != nil {
			t.Fatal(err)
		}
	}
	sends := hubWatchPendingSends(t, jm, state.WatchID)
	if len(sends) != 2 {
		t.Fatalf("delivered observation identities=%v, want both observations delivered", hubWatchSentIdentities(sends))
	}
}

// Completion is the watch's terminal condition: it delivers and ends the
// watch even when the throttle would have suppressed an ordinary observation.
func TestHubWatchCompletionDeliversDespiteEveryThrottle(t *testing.T) {
	t.Parallel()
	root, _ := hubWatchAffordancesRoot(t, hubWorkerSnapshot())
	result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
		"operation": "create",
		"hub":       map[string]any{"ref": "local:worker", "events": []string{"communicate"}, "completion": true},
		"every":     float64(2),
	})
	if err != nil {
		t.Fatalf("hub watch create with every and completion rejected: %v", err)
	}
	state := hubCreateResultState(t, result)
	jm := root.jobManager

	if err := hubWorkerObserve(jm, state.WatchID, "suppressed", false); err != nil {
		t.Fatal(err)
	}
	if err := hubWorkerObserve(jm, state.WatchID, "done-entry", true); err != nil {
		t.Fatal(err)
	}
	if managerWatchActive(jm, state.WatchID) {
		t.Fatal("accepted terminal done did not complete the throttled watch")
	}
	completions := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == state.WatchID &&
			event.WatchSend.TriggerIdentity == "worker-instance/7@worker/done-entry:communicate:completed" && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("completion deliveries=%d, want 1", completions)
	}
	if sends := hubWatchPendingSends(t, jm, state.WatchID); len(sends) != 1 {
		t.Fatalf("non-completion deliveries=%v, want the suppressed observation silent", hubWatchSentIdentities(sends))
	}
}

// every follows the ordinary path's shape rule: it counts one selected event
// kind, and the roster's fixed events are not selectable.
func TestHubWatchEveryRequiresOneSelectedKind(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		hub  map[string]any
	}{
		{"no selected kind", map[string]any{"ref": "local:worker", "completion": true}},
		{"no selected kind or completion", map[string]any{"ref": "local:worker"}},
		{"several selected kinds", map[string]any{"ref": "local:worker", "events": []string{"communicate", "question"}}},
		{"roster scope", map[string]any{"scope": "top_level"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := map[string]any{"operation": "create", "hub": tc.hub, "every": float64(2)}
			_, err := (&Session{}).configureHubWatchRuntime(context.Background(), args)
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("every on %v: got %v, want typed invalid params", tc.hub, err)
			}
			if !strings.Contains(err.Error(), "every") {
				t.Fatalf("error does not name the refused argument every: %v", err)
			}
		})
	}
}

// Structurally inapplicable ordinary arguments are refused each with an error
// naming that argument and why, before any client contact — the refusal says
// which of the two vocabularies the call reached for.
func TestHubWatchRefusesInapplicableOrdinaryArgumentsSeparately(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		argument string
		args     map[string]any
	}{
		{"output_match", "output_match", map[string]any{"output_match": "READY"}},
		{"progress_interval_ms", "progress_interval_ms", map[string]any{"progress_interval_ms": float64(60000)}},
		{"after_seconds", "after_seconds", map[string]any{"after_seconds": float64(600)}},
		{"repeat_seconds", "repeat_seconds", map[string]any{"repeat_seconds": float64(300)}},
		{"event_filter", "event_filter", map[string]any{"event_filter": map[string]any{"tool_name": "read_file"}}},
		{"top-level events", "events", map[string]any{"events": []any{"communicate"}}},
		{"events not an array", "events", map[string]any{"events": "communicate"}},
		{"source", "source", map[string]any{"source": "self"}},
		{"watch_id", "watch_id", map[string]any{"watch_id": "watch_abc"}},
		{"target", "target", map[string]any{"target": "job_1"}},
		{"send", "send", map[string]any{"send": map[string]any{"to": "main", "content": "hi"}}},
		{"receiver_session_id", "receiver_session_id", map[string]any{"receiver_session_id": "local:other"}},
		{"receiver_delegate_id", "receiver_delegate_id", map[string]any{"receiver_delegate_id": "dlg_abc"}},
		{"unknown argument", "deadline", map[string]any{"deadline": float64(600)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := map[string]any{"operation": "create", "hub": map[string]any{"ref": "local:worker", "events": []string{"status"}}}
			maps.Copy(args, tc.args)
			// The session has no hub client, so an argument-level refusal is
			// the only way this call can fail before client contact: an error
			// typed invalid params names the argument, and any later failure
			// would carry the unavailable-client code instead.
			_, err := (&Session{}).configureHubWatchRuntime(context.Background(), args)
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("got %v, want typed invalid params", err)
			}
			// The argument name is the wire contract, not prose: the refusal
			// must say which argument cannot apply.
			if !strings.Contains(err.Error(), tc.argument) {
				t.Fatalf("error does not name the refused argument %q: %v", tc.argument, err)
			}
		})
	}
}

// Providers materialize optional properties; present-but-neutral values of the
// ordinary vocabulary read as omitted, exactly as on the ordinary path, and
// must not refuse a hub watch create.
func TestHubWatchToleratesProviderMaterializedNeutralArguments(t *testing.T) {
	t.Parallel()
	root, _ := hubWatchAffordancesRoot(t, hubWorkerSnapshot())
	result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
		"operation":            "create",
		"hub":                  map[string]any{"ref": "local:worker", "events": []string{"status"}},
		"intent":               "checking the fleet",
		"note":                 "",
		"every":                float64(0),
		"events":               []any{},
		"output_match":         "",
		"progress_interval_ms": float64(0),
		"after_seconds":        float64(0),
		"repeat_seconds":       float64(0),
		"event_filter":         nil,
		"source":               "",
		"watch_id":             "",
		"target":               "",
		"send":                 nil,
		"receiver_session_id":  "",
		"receiver_delegate_id": "",
	})
	if err != nil {
		t.Fatalf("hub watch create with neutral ordinary arguments rejected: %v", err)
	}
	state := hubCreateResultState(t, result)
	if !managerWatchActive(root.jobManager, state.WatchID) {
		t.Fatal("hub watch not registered after create")
	}
}

type managerWatchClient struct {
	view     appwire.ManagerView
	updates  chan appwire.SessionWatchUpdate
	requests chan appwire.SessionWatchRequest
}

type managerRecoverClient struct {
	mu           sync.Mutex
	view         appwire.ManagerView
	offline      bool
	streams      chan chan appwire.SessionWatchUpdate
	watches      chan struct{}
	offlineReads chan struct{}
	ended        chan struct{}
}

type managerRejectedRebindClient struct {
	*managerRecoverClient
	attempts atomic.Int32
}

func (c *managerRejectedRebindClient) Watch(ctx context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if c.attempts.Add(1) > 1 {
		return nil, appwire.InvalidParams("observation is no longer supported")
	}
	return c.managerRecoverClient.Watch(ctx, request)
}

func (c *managerRecoverClient) State(context.Context) (appwire.ManagerView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.offline {
		select {
		case c.offlineReads <- struct{}{}:
		default:
		}
		return appwire.ManagerView{}, errors.New("binding disconnected")
	}
	return c.view, nil
}

func (c *managerRecoverClient) Watch(ctx context.Context, _ appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	stream := <-c.streams
	c.watches <- struct{}{}
	go func() { <-ctx.Done(); c.ended <- struct{}{} }()
	return stream, nil
}

func (c *managerWatchClient) State(context.Context) (appwire.ManagerView, error) {
	return c.view, nil
}

func (c *managerWatchClient) Watch(_ context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	c.requests <- request
	return c.updates, nil
}

func endHubWatches(jm *jobmgr.Manager, reason string) error {
	var ids []string
	for _, hs := range jm.TestSnapshot().HubStates {
		ids = append(ids, hs.WatchID)
	}
	for _, id := range ids {
		if err := jm.EndHubWatch(id, reason, nil); err != nil {
			return err
		}
	}
	return nil
}

func managerWatchActive(jm *jobmgr.Manager, id string) bool {
	observed, _ := jm.ObserveWatchByID(id)
	return observed != nil
}

// Terminal delivery retries need an advancing clock.
func newHubWatchManager(t *testing.T) *jobmgr.Manager {
	t.Helper()
	jm, err := jobmgr.NewNoSync(t.TempDir(), jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jm.Close() })
	return jm
}

func hubWorkerSnapshot() appwire.SessionWatchUpdate {
	return managerWatchSnapshot("local:worker", "worker-instance", "7@worker")
}

// hubWorkerObserve feeds one communicate observation of local:worker to the
// watch, or — with terminal — an accepted terminal-done entry that satisfies a
// completion watch.
func hubWorkerObserve(jm *jobmgr.Manager, watchID, entry string, terminal bool) error {
	metadata := appwire.SessionObservationMetadata{
		Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker",
		EntryID: entry, CausalKnown: true,
	}
	if terminal {
		accepted := true
		metadata.EndTurn, metadata.EndReason, metadata.TerminalAccepted = true, "done", &accepted
	}
	return onHubObservation(jm, watchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata})
}

func hubCreateResultState(t *testing.T, result any) watch.ToolResult {
	t.Helper()
	stateResult, ok := result.(tool.StateResult)
	if !ok {
		t.Fatalf("hub watch create result %T is not a state result", result)
	}
	state, ok := stateResult.State.(watch.ToolResult)
	if !ok {
		t.Fatalf("hub watch create state %T is not a job_watch result", stateResult.State)
	}
	return state
}

func hubWatchPendingSends(t *testing.T, jm *jobmgr.Manager, watchID string) []jobstore.WatchSendState {
	t.Helper()
	var sends []jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watchID {
			sends = append(sends, *event.WatchSend)
		}
	}
	return sends
}

func hubWatchSentIdentities(sends []jobstore.WatchSendState) []string {
	identities := make([]string, 0, len(sends))
	for _, send := range sends {
		identities = append(identities, send.TriggerIdentity)
	}
	return identities
}

func TestReadOutputRefusesAClosedFileThatGrewPastItsRecord(t *testing.T) {
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.Close() })
	const jobID = "job_grown_output"
	outputPath := writeFinishedJobWithOutput(t, jm, jobID, jobstore.JobShell, "done\n")
	f, err := os.OpenFile(outputPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("later\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if content, _, _, err := jm.ReadOutput(jobID, 1024); err == nil {
		t.Fatalf("readOutput of a grown closed file = %q, nil; want an error", content)
	}
	if content, _, _, err := jm.ReadOutputFromHead(jobID, 1024); err == nil {
		t.Fatalf("readOutputFromHead of a grown closed file = %q, nil; want an error", content)
	}
}

// TestReadOutputFromHeadLiveAndStorePaths covers readOutputFromHead
// for both the live-running path and the store-only fallback path.

func TestHubRosterWatchConcurrentFailedReplacement(t *testing.T) {
	t.Parallel()
	testHubRosterConcurrentReplacement(t, true)
}

func TestHubRosterWatchConcurrentReplacementRevisionOwnership(t *testing.T) {
	t.Parallel()
	testHubRosterConcurrentReplacement(t, false)
}

func (c *supersededContext) Err() error {
	if c.canceled.Load() {
		return context.Canceled
	}
	return c.Context.Err()
}

func newRosterRebindWatch(t *testing.T) rosterRebindWatch {
	t.Helper()
	root, _, id := newRosterWatchRoot(t, nil)
	return rosterRebindWatch{root: root, id: id}
}

func testHubRosterWatchRebindClearSameRef(t *testing.T, before, after appwire.RosterEvent) {
	t.Helper()
	watch := newRosterRebindWatch(t)
	initial := watch.deliver(t, rosterUpdate(10, true, before))
	watch.settleAndReset(t, initial)
	encoded, err := json.Marshal(rosterUpdate(1, true, after))
	if err != nil {
		t.Fatal(err)
	}
	var reconnect appwire.SessionWatchUpdate
	if err := json.Unmarshal(encoded, &reconnect); err != nil {
		t.Fatal(err)
	}
	frame := watch.deliver(t, reconnect).Notification.WatchSendFrame
	entries := rosterFrameEntries(t, frame)
	if len(entries) != 1 || entries[0].Ref != after.Ref || entries[0].Level != "idle" || entries[0].Kind != "new" {
		t.Errorf("rebind Clear entries=%+v, want only the replacement as new", entries)
	}
	if rosterFrameField(frame, "roster_initial: ") != "" {
		t.Error("ordinary rebind delta carried authoritative initial marker")
	}
	if !watch.retains(after) {
		t.Error("rebind baseline did not retain the replacement session identity")
	}
}

func TestHubRosterWatchRebindClearSameRef(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"local", "remote"} {
		t.Run(source, func(t *testing.T) {
			before := appwire.RosterEvent{Ref: source + ":a", ID: "before-clear", Level: "idle", Kind: "idle"}
			after := before
			after.ID = "after-clear"
			if source == "remote" {
				before.ID, after.ID = before.Ref, after.Ref
				before.RosterInstanceID, after.RosterInstanceID = "before-clear", "after-clear"
			}
			testHubRosterWatchRebindClearSameRef(t, before, after)
		})
	}
}

// --- moved from job_watch_hub_handoff_test.go ---

func (*overflowRecoveryPeer) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unused")
}

func (*managerSetupCancelClient) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}

// The outage budget's other half: a binding outage that outlasts the budget
// ends the watch durably with re-registration guidance, never an inferred
// verdict. The durable end notice is the one notice the loss delivers
// (job-control.md): the interruption frame stays silent, because recovery
// never succeeded.

func TestManagerWatchOutagePastBudgetEndsDurably(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 50 * time.Millisecond,
		capacity:     1,
	})
	base, jm, watchID := fx.base, fx.jm, fx.watchID

	// The binding goes offline for the rest of the test; the outage outlasts
	// the 50ms budget, so connection recovery is exhausted.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	awaitWithin(t, hubWatchTestHangGuard, "durable end after the outage outlasted the budget", func() { <-base.ended })
	if jm.HubWatchPresent(watchID) {
		t.Fatal("outage past the budget left the watch armed")
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices for the exhausted episode=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

func (*managerRecoverClient) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}

func TestManagerWatchSubscriptionFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{"invalid parameters", appwire.InvalidParams("unsupported selector"), true},
		{"invalid request", appwire.InvalidRequest("watch not supported"), true},
		{"unknown method", appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "watch missing"}, true},
		{"temporarily unavailable", appwire.Unavailable("binding changed"), false},
		{"transport failure with invalid params code", appwire.TransportFailureError{WireError: appwire.InvalidParams("transport closed")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := permanentHubWatchError(tc.err); got != tc.permanent {
				t.Fatalf("permanentHubWatchError(%v)=%t, want %t", tc.err, got, tc.permanent)
			}
		})
	}
}

func (c *managerWatchClient) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}

func TestHubWatchSchemaAdvertisesOrdinaryArguments(t *testing.T) {
	t.Parallel()
	_, wire := managerProviderSchemas(t)
	encoded, err := json.Marshal(wire["job_watch"])
	if err != nil {
		t.Fatal(err)
	}
	schema, err := jsonschema.CompileString("https://manager.test/hub-watch-affordances.json", string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		args  map[string]any
		valid bool
	}{
		{"note and every beside hub", map[string]any{
			"operation": "create",
			"hub":       map[string]any{"ref": "local:worker", "events": []any{"communicate"}},
			"intent":    "watching the worker",
			"note":      "why I armed it",
			"every":     2,
		}, true},
		{"note beside roster scope", map[string]any{
			"operation": "create",
			"hub":       map[string]any{"scope": "top_level"},
			"intent":    "watching the roster",
			"note":      "why I armed it",
		}, true},
		{"note inside the hub object", map[string]any{
			"operation": "create",
			"hub":       map[string]any{"ref": "local:worker", "events": []any{"communicate"}, "note": "misplaced"},
			"intent":    "watching the worker",
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := schema.Validate(tc.args); (err == nil) != tc.valid {
				t.Errorf("valid=%v want %v: %v", err == nil, tc.valid, err)
			}
		})
	}
}
