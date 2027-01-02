package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestDelegateAttentionFencingNilGuards(t *testing.T) {
	t.Parallel()
	t.Run("take_owed_admission_false", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{owedAdmission: false}
		if c.takeOwedAttentionAdmission() {
			t.Fatalf("expected false when owedAdmission is false")
		}
	})
	t.Run("take_owed_admission_true_consumes", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{owedAdmission: true}
		if !c.takeOwedAttentionAdmission() {
			t.Fatalf("expected true when owedAdmission is true")
		}
		if c.owedAdmission {
			t.Fatalf("expected owedAdmission to be consumed (set to false)")
		}
	})
	t.Run("owed_starts_from_transcripts_nil", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if _, err := c.owedAttentionStartsFromTranscripts(); err == nil || err.Error() != "delegate controller is nil" {
			t.Fatalf("expected nil controller error, got %v", err)
		}
	})
	t.Run("repair_permanently_unreachable_nil", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if err := repairPermanentlyUnreachableDelegateAttention(c); err == nil || err.Error() != "delegate controller is nil" {
			t.Fatalf("expected nil controller error, got %v", err)
		}
	})
	t.Run("execute_cleanup_stabilize_nil_runtime", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{}
		if err := c.executeDelegateAttentionCleanup(delegateAttentionCleanupPlan{stabilize: true}); !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
			t.Fatalf("expected errDelegateDeliveryReceiverUnavailable, got %v", err)
		}
	})
}

// A daemon killed between creating a delegate's transcript and writing its
// header leaves a file without a complete first line. The root session must
// still start.
func TestDelegateAttentionRepairAcceptsTranscriptWithoutHeader(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "cut header": `{"type":"hea`} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			const childID = "child"
			path := transcriptPath(stateDir, childID)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			controller := &delegateTreeController{
				stateDir:      stateDir,
				rootSessionID: "root",
				now:           time.Now,
				durable: delegatestore.State{"dlg": {
					Phase:      delegatestore.PhaseClosed,
					Descriptor: delegatestore.Descriptor{ChildSessionID: childID, TranscriptRef: bucketref.RefFor("", childID)},
				}},
			}
			if err := repairPermanentlyUnreachableDelegateAttention(controller); err != nil {
				t.Fatalf("a delegate that recorded nothing stops its root session: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatalf("the delegate's transcript changed: %q", got)
			}
		})
	}
}

// The start reads the transcript of every delegate, closes the one that never
// recorded anything and repairs what the closing fences off. It succeeds, and
// so does every later one. The delegate beside it stays usable.
func TestSessionStartsBesideADelegateThatRecordedNothing(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"empty": "", "cut header": `{"type":"hea`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
			seedStableAttentionRepairDelegate(t, c, "dlg_blank", "", true)
			seedStableAttentionRepairDelegate(t, c, "dlg_sound", "", true)
			path := transcriptPath(c.stateDir, "child-dlg_blank")
			transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
			transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_sound"})
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			copyDelegateJournalForBootstrap(t, c, journalPath)

			for start := 1; start <= 2; start++ {
				root := newAttentionRepairRoot(c.stateDir, nil)
				if err := root.bootstrapDelegateResources(); err != nil {
					t.Fatalf("start %d: %v", start, err)
				}
				root.delegateController.mu.Lock()
				blank, sound := *root.delegateController.durable["dlg_blank"], *root.delegateController.durable["dlg_sound"]
				root.delegateController.mu.Unlock()
				if blank.Phase != delegatestore.PhaseClosed || blank.Resumable {
					t.Errorf("start %d: the delegate that recorded nothing is %q, resumable %t", start, blank.Phase, blank.Resumable)
				}
				if sound.Phase != delegatestore.PhaseIdle || !sound.Resumable {
					t.Errorf("start %d: the delegate beside it is %q, resumable %t", start, sound.Phase, sound.Resumable)
				}
				if err := root.closeOwnedDelegateStore(); err != nil {
					t.Fatal(err)
				}
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatalf("the delegate's transcript changed: %q", got)
			}
		})
	}
}

// A damaged first line with records behind it is another matter: what the
// delegate is owed is unknown, so the start fails.
func TestSessionDoesNotStartOverADelegateRecordItCannotRead(t *testing.T) {
	t.Parallel()
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg", "", true)
	path := transcriptPath(c.stateDir, "child-dlg")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg", "delegate:owed")
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, records, _ := strings.Cut(string(whole), "\n")
	if records == "" {
		t.Fatal("the transcript holds no record behind its header")
	}
	if err := os.WriteFile(path, []byte(`{"type":"hea`+"\n"+records), 0o600); err != nil {
		t.Fatal(err)
	}
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	root := newAttentionRepairRoot(c.stateDir, nil)
	if err := root.bootstrapDelegateResources(); err == nil {
		_ = root.closeOwnedDelegateStore()
		t.Fatal("the start took a damaged transcript for one that holds nothing")
	}
}

// TestCovAbortOwedDelegateBootstrap covers abortOwedDelegateBootstrap: the error-cleanup path that iterates
// restored candidates in reverse, calling prepareDeferredOwedStart for each
// not-done entry.
func TestCovAbortOwedDelegateBootstrap(t *testing.T) {
	controller, _ := newDelegateControllerTestHarness(t, 3, 1)
	root := &Session{
		id:                 "root-session",
		state:              SessionProcessing,
		delegateController: controller,
		subagents:          newSubagentManager(nil),
		stream:             newEventStream(4),
	}
	controller.rootRuntime = root

	newRestored := func(delegateID string) owedBootstrapRuntime {
		t.Helper()
		seedDelegateControllerRunning(t, controller, delegateID, "")
		child := &Session{
			id:        "child-" + delegateID,
			subagents: newSubagentManager(nil),
			stream:    newEventStream(1),
		}
		sub := &subagent{id: child.id, sess: child}
		root.subagents.track(sub)
		lease := delegateLease{delegateID: delegateID, generation: 1}
		controller.mu.Lock()
		controller.live[delegateID].bindFixtureRuntime(child)
		descriptor := controller.durable[delegateID].Descriptor
		controller.mu.Unlock()
		return owedBootstrapRuntime{
			owner: root,
			sub:   sub,
			started: delegateStartCommit{
				lease:      lease,
				descriptor: descriptor,
			},
		}
	}

	first := newRestored("dlg_first")
	second := newRestored("dlg_second")
	doneChild := &Session{id: "child-done", subagents: newSubagentManager(nil), stream: newEventStream(1)}
	doneSub := &subagent{id: doneChild.id, sess: doneChild}
	root.subagents.track(doneSub)
	gate := &owedBootstrapRestore{
		restored: []owedBootstrapRuntime{first, {sub: doneSub}, second},
		done:     map[*subagent]bool{doneSub: true},
	}
	if err := root.abortOwedDelegateBootstrap(gate, errors.New("test abort")); err != nil {
		t.Fatalf("abort owed bootstrap: %v", err)
	}

	root.delegateDeliveryMu.Lock()
	gotOrder := make([]string, 0, len(root.pendingDelegateDeliveries))
	for _, delivery := range root.pendingDelegateDeliveries {
		gotOrder = append(gotOrder, delivery.delegateID)
	}
	root.delegateDeliveryMu.Unlock()
	if want := []string{"dlg_second", "dlg_first"}; !reflect.DeepEqual(gotOrder, want) {
		t.Fatalf("cleanup delivery order = %v, want reverse restored order %v", gotOrder, want)
	}
	for _, restored := range []owedBootstrapRuntime{first, second} {
		if got := root.subagents.get(restored.sub.id); got != nil {
			t.Fatalf("unfinished restored subagent %q remained tracked", restored.sub.id)
		}
		restored.sub.sess.mu.Lock()
		state := restored.sub.sess.state
		restored.sub.sess.mu.Unlock()
		if state != SessionClosed {
			t.Fatalf("unfinished restored session %q state = %v, want closed", restored.sub.id, state)
		}
	}
	if got := root.subagents.get(doneSub.id); got != doneSub {
		t.Fatalf("done restored subagent = %p, want retained %p", got, doneSub)
	}
	doneChild.mu.Lock()
	doneState := doneChild.state
	doneChild.mu.Unlock()
	if doneState == SessionClosed {
		t.Fatal("done restored session was cleaned up")
	}
}

func TestAdmitOwedDelegateAttentionStarts_Guards(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		s       *Session
		wantErr bool
	}{
		{name: "nil_session", s: nil, wantErr: true},
		{name: "nil_controller", s: &Session{}, wantErr: true},
		{name: "empty_state_dir", s: &Session{delegateController: &delegateTreeController{}}, wantErr: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.s.admitOwedDelegateAttentionStarts()
			if (err != nil) != tc.wantErr {
				t.Fatalf("admitOwedDelegateAttentionStarts() err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestCovOwedBootstrapRestoreOpen covers owedBootstrapRestore.open.
func TestCovOwedBootstrapRestoreOpen(t *testing.T) {
	t.Parallel()
	gate := &owedBootstrapRestore{
		held:    true,
		pending: make(map[*Session]func()),
		done:    make(map[*subagent]bool),
	}
	// Add a pending callback.
	called := false
	sess := &Session{}
	gate.pending[sess] = func() { called = true }
	gate.open()
	if gate.held {
		t.Fatal("held should be false after open")
	}
	if !called {
		t.Fatal("pending callback should be called")
	}
	if len(gate.pending) != 0 {
		t.Fatal("pending should be cleared")
	}
	if gate.restored != nil {
		t.Fatal("restored should be cleared")
	}
	if gate.done != nil {
		t.Fatal("done should be cleared")
	}

	// Open with no pending — no panic.
	gate2 := &owedBootstrapRestore{held: true, pending: make(map[*Session]func()), done: make(map[*subagent]bool)}
	gate2.open()
	if gate2.held {
		t.Fatal("held should be false")
	}
}

// TestCovOwedBootstrapRestoreAdd_NilNotify covers owedBootstrapRestore.add: nil notify callback.
func TestCovOwedBootstrapRestoreAdd_NilNotify(t *testing.T) {
	t.Parallel()
	gate := &owedBootstrapRestore{held: true, pending: make(map[*Session]func()), done: make(map[*subagent]bool)}
	sub := &subagent{sess: &Session{}}
	// sess has nil notifyFunc — should return error.
	err := gate.add(&Session{}, sub, delegateStartCommit{})
	if err == nil {
		t.Fatal("nil notifyFunc should return error")
	}
	if !strings.Contains(err.Error(), "notify callback is unavailable") {
		t.Fatalf("error: %v", err)
	}
}

// While a finished generation is still finalizing, its delegate is not
// eligible for an attention wake either, so an attention successor can't
// start ahead of the result; the release makes it eligible again.
func TestDelegateControllerRefusesAnAttentionWakeWhileFinalizing(t *testing.T) {
	c, lease, runtime := finishedDelegateStillFinalizing(t)
	eligible := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.delegateAttentionWakeEligibleLocked("dlg_target")
	}
	if eligible() {
		t.Fatal("an attention wake was eligible while the finished generation finalized")
	}
	reportFinalizeTailDone(t, c, lease, runtime)
	if !eligible() {
		t.Fatal("an attention wake was still refused after the release")
	}
}

// The root's attention drive skips a delegate while its finished generation
// finalizes, so a release that leaves attention owed to it must wake the
// drive: nothing else will. The quiescence report is also how a send
// releases a generation whose run never launched, which has no tail to
// re-arm attention; a replaced or dropped resident runtime releases it with
// no tail involved at all.
func TestDelegateControllerWakesTheAttentionDriveWhenAFinalizationIsReleased(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release func(t *testing.T, c *delegateTreeController, lease delegateLease, runtime *Session)
	}{
		{"the finished runtime reports quiescence", reportFinalizeTailDone},
		{"another runtime becomes resident", func(_ *testing.T, c *delegateTreeController, _ delegateLease, _ *Session) {
			c.mu.Lock()
			c.setResidentRuntimeLocked(c.live["dlg_target"], &Session{})
			c.mu.Unlock()
		}},
		{"the resident runtime is dropped", func(_ *testing.T, c *delegateTreeController, _ delegateLease, _ *Session) {
			c.mu.Lock()
			c.setResidentRuntimeLocked(c.live["dlg_target"], nil)
			c.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, lease, runtime := finishedDelegateStillFinalizing(t)
			wakes := make(chan struct{}, 1)
			root := &Session{}
			root.notifyFunc = func() {
				select {
				case wakes <- struct{}{}:
				default:
				}
			}
			c.mu.Lock()
			c.rootRuntime = root
			_, _ = c.appendLocked(attentionQueuedEvent("dlg_target", "attention-owed", true))
			c.mu.Unlock()
			tc.release(t, c, lease, runtime)
			testwait.Receive(t, "the wake for the root's attention drive", wakes)
		})
	}
}

// Resolving a queued child attention forgets its cause. A resolution whose
// first journal append fails keeps it only until the retry lands: resolving or
// discarding an item must leave no cause behind for a later full-history turn
// to re-adopt after the item is spent.
func TestResolvingDelegateAttentionForgetsItsCause(t *testing.T) {
	t.Parallel()
	const (
		delegateID  = "dlg_cause"
		consumedID  = "delegate:dlg_cause/update/1"
		discardedID = "delegate:dlg_cause/update/2"
	)
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, delegateID, "")
	for _, attentionID := range []string{consumedID, discardedID} {
		if !c.noteDelegateAttentionForTest(delegateID, attentionID) {
			t.Fatalf("seed the queued attention row %q", attentionID)
		}
		c.attentionCauses.Remember(attentionID, provenance.WithMessage(nil, "child-session", attentionID))
	}

	appendErr := errors.New("test: resolution append failure")
	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.Kind == delegatestore.EventDelegateAttentionResolved {
				return appendErr
			}
		}
		return nil
	}
	c.mu.Unlock()
	if err := c.forgetDelegateAttention(delegateID, consumedID); !errors.Is(err, appendErr) {
		t.Fatalf("failed resolution append = %v, want %v", err, appendErr)
	}
	if got := c.attentionCauses.Union([]string{consumedID}); got == nil {
		t.Fatal("a resolution that never landed dropped the row's cause")
	}
	c.mu.Lock()
	c.appendFault = nil
	c.mu.Unlock()
	if err := c.forgetDelegateAttention(delegateID, consumedID); err != nil {
		t.Fatalf("retry the attention resolution: %v", err)
	}
	if got := c.attentionCauses.Union([]string{consumedID}); got != nil {
		t.Fatal("consumed attention kept its cause, so a later turn could re-adopt spent lineage")
	}

	c.mu.Lock()
	err := c.forgetDelegateAttentionLocked(delegateID, discardedID)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("discard the queued attention: %v", err)
	}
	if got := c.attentionCauses.Union([]string{discardedID}); got != nil {
		t.Fatal("discarded attention kept its cause")
	}
	for _, attentionID := range []string{consumedID, discardedID} {
		if _, resolved := c.durable[delegateID].ResolvedAttention[attentionID]; !resolved {
			t.Fatalf("attention %q is not recorded resolved in delegatestore", attentionID)
		}
	}
}

// A transferred attention keeps its cause for the root's receiving turn: the
// escalation resolves the source row but hands the same identity to the root,
// so only the root's own resolution may forget the cause.
func TestEscalatedDelegateAttentionKeepsItsCauseForTheRoot(t *testing.T) {
	t.Parallel()
	fenced := newFencedGrandchildAttention(t)
	root := fenced.root
	fenced.closeParent(t)
	// The grandchild's update remembered this cause when it was delivered; the
	// transfer must carry it to the root without the source resolution dropping
	// it first.
	root.delegateController.attentionCauses.Remember(fenced.attentionID, provenance.WithMessage(nil, "grandchild-session", fenced.attentionID))

	plans := root.delegateController.permanentlyFencedDelegateAttention()
	if len(plans) != 1 {
		t.Fatalf("fenced escalation plans = %d, want exactly one", len(plans))
	}
	if err := root.escalateOneUnreachableDelegateAttention(plans[0], attentionfold.Read); err != nil {
		t.Fatalf("escalate unreachable delegate attention: %v", err)
	}
	if got := root.delegateController.attentionCauses.Union([]string{fenced.attentionID}); got == nil {
		t.Fatal("the transfer resolved the source row before the root's receiving turn could adopt its cause")
	}
	if err := root.resolveAttentionDurably([]string{fenced.attentionID}, attentionfold.Consumed); err != nil {
		t.Fatalf("root resolves the transferred attention: %v", err)
	}
	if got := root.delegateController.attentionCauses.Union([]string{fenced.attentionID}); got != nil {
		t.Fatal("the root's own resolution kept the transferred cause")
	}
}

// A delegate's update carries the lineage of the turn that produced it across
// the hop: the parent's turn that consumes the update adopts it, with an entry
// for the update itself, and the controller drops the cause once the update is
// consumed.
func TestDelegateUpdateCarriesItsCauseToTheParentTurn(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(false, "need the heading from you")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("summary written") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("noted") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmDelegateUnservedRoot(t, root, fixture)
	pending := rootPendingAttention(root)
	if len(pending) != 1 {
		t.Fatalf("root attention = %v, want the delegate's update alone", pending)
	}
	attentionID := pending[0]
	causes := &root.delegateController.attentionCauses
	if cause := causes.Union([]string{attentionID}); cause == nil {
		t.Fatalf("queued update %q registered no cause", attentionID)
	}

	if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
		t.Fatalf("root notification turn: %v", err)
	}
	if got := provenance.MessagesFrom(root.completedCausalProvenance(), fixture.childID); got != 1 {
		t.Fatalf("the parent turn's lineage holds %d messages from the delegate, want its update", got)
	}
	if cause := causes.Union([]string{attentionID}); cause != nil {
		t.Fatalf("consumed update %q kept its cause: %v", attentionID, cause)
	}
}

// Closing the controller drops every cause it holds.
func TestDelegateAttentionCausesClearOnClose(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(false, "need the heading from you")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("summary written") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	warmDelegateUnservedRoot(t, root, fixture)
	pending := rootPendingAttention(root)
	if len(pending) != 1 {
		t.Fatalf("root attention = %v, want the delegate's update alone", pending)
	}
	causes := &root.delegateController.attentionCauses
	for _, attentionID := range pending {
		if cause := causes.Union([]string{attentionID}); cause == nil {
			t.Fatalf("queued update %q registered no cause", attentionID)
		}
	}
	if err := root.delegateController.Close(tripwireCtx(t)); err != nil {
		t.Fatalf("close controller: %v", err)
	}
	for _, attentionID := range pending {
		if cause := causes.Union([]string{attentionID}); cause != nil {
			t.Fatalf("closed controller kept the cause of %q: %v", attentionID, cause)
		}
	}
}

// A delegate that watches its parent and answers each fire with an update
// ping-pongs with the parent. With the update's lineage carried to the parent,
// each fire after the first is marked as caused by the delegate's own message,
// with the number of exchanges so far, and the runaway guard stops the chain at
// its cap. The delegate's turns are modeled the way they run: its notification
// turn adopts the notification's lineage, and its update records that lineage
// as the cause the parent's consuming turn adopts.
func TestDelegateParentPingPongIsMarkedAndStoppedByTheRunawayGuard(t *testing.T) {
	t.Parallel()
	parent := newTestJM(t)
	const delegateSession = "child-session"
	var toDelegate []delivery.JobNotification
	res, err := parent.configureWatch(watch.Request{
		Target: "*", Events: []string{"communicate"}, ReceiverSessionID: delegateSession,
		ReceiverNotify: func(n delivery.JobNotification) { toDelegate = append(toDelegate, n) },
	})
	if err != nil {
		t.Fatal(err)
	}
	deliveries := func() int {
		parent.mu.Lock()
		defer parent.mu.Unlock()
		_, cfg, _ := parent.watchConfigByIDLocked(res.WatchID)
		return cfg.accounting.Deliveries()
	}
	var causes delivery.DelegateAttentionCauses
	var parentTurn *provenance.Causal
	var marks []int
	for exchange := range 4 * runawaySelfInfluenceDepth {
		before := deliveries()
		parent.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: parent.sessionID, Data: events.CommunicateData{Message: "parent reply"}, Provenance: parentTurn})
		if deliveries() == before {
			break
		}
		fire := toDelegate[len(toDelegate)-1]
		marks = append(marks, fire.OwnMessageHops)
		if fire.OwnMessageHops > 0 && !strings.Contains(delivery.FormatJobNotificationBlock(fire, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent), llm.SystemNotificationOpenTag) {
			t.Fatalf("exchange %d: a fire caused by the delegate's own message carries no system notification", exchange)
		}
		attentionID := delegateAttentionID(fmt.Sprintf("dlg_x/update/%d", exchange))
		causes.Remember(attentionID, provenance.WithMessage(fire.Provenance, delegateSession, attentionID))
		parentTurn = causes.Union([]string{attentionID})
		causes.Forget(attentionID)
	}
	want := make([]int, runawaySelfInfluenceDepth)
	for i := range want {
		want[i] = i
	}
	if !slices.Equal(marks, want) {
		t.Fatalf("own-message marks per delivered fire = %v, want %v and the chain stopped at the runaway cap", marks, want)
	}
}

// A watch whose receiver is another session never wakes it with that
// session's own event.
func TestCrossSessionWatchIgnoresItsReceiversOwnEvents(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const receiver = "receiver-session"
	var woke []delivery.JobNotification
	if _, err := jm.configureWatch(watch.Request{
		Target: "*", Events: []string{"communicate"}, ReceiverSessionID: receiver,
		ReceiverNotify: func(n delivery.JobNotification) { woke = append(woke, n) },
	}); err != nil {
		t.Fatal(err)
	}
	jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: receiver, Data: events.CommunicateData{Message: "own"}})
	if len(woke) != 0 {
		t.Fatalf("the receiver's own event woke it %d times, want never", len(woke))
	}
	jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.sessionID, Data: events.CommunicateData{Message: "source"}})
	if len(woke) != 1 {
		t.Fatalf("the source's event woke the receiver %d times, want once", len(woke))
	}
}

// A send watch's frame for an event caused by the watcher's own message
// carries the mark.
func TestSendWatchFrameMarksAnEventCausedByTheWatchersOwnMessage(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	cause := provenance.WithMessage(nil, jm.sessionID, "delegate:dlg_x/update/1")
	jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.sessionID, Data: events.CommunicateData{Message: "reply"}, Provenance: cause})
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || !strings.Contains(pending[0].state.Frame, llm.SystemNotificationOpenTag) {
		t.Fatalf("pending frames = %d, want one marked as caused by the watcher's own message", len(pending))
	}
}

// An attention item the running turn's settled request presents joins that
// turn's lineage when its coverage is promoted, however late in the turn it
// arrived.
func TestPresentedAttentionCauseJoinsTheRunningTurn(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	root := fixture.root
	const attentionID = "delegate:dlg_x/update/7"
	root.delegateController.attentionCauses.Remember(attentionID, provenance.WithMessage(nil, "child-session", attentionID))
	presentAttentionIDsForTest(root, attentionID)
	if got := provenance.MessagesFrom(root.activeCausalProvenance(), "child-session"); got != 1 {
		t.Fatalf("the running turn's lineage holds %d messages from the delegate, want the presented update", got)
	}
}

// The trigger of an accepted attention generation is resolved before the
// generation runs; its cause still reaches the generation when its request
// presents the trigger.
func TestAcceptedTriggerCauseReachesTheGenerationItLaunches(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	root := fixture.root
	const trigger = "watch:frame/1"
	causes := &root.delegateController.attentionCauses
	causes.Remember(trigger, provenance.WithMessage(nil, "child-session", trigger))

	root.holdAcceptedTrigger(trigger) // accept latches the trigger, then resolves it
	causes.Forget(trigger)            // resolution drops the controller's copy
	presentAttentionIDsForTest(root, trigger)

	if got := provenance.MessagesFrom(root.activeCausalProvenance(), "child-session"); got != 1 {
		t.Fatalf("the launched generation's lineage holds %d messages behind its trigger, want 1", got)
	}
}

// A presentation start whose commit's journal append failed retries the same
// accepted trigger. The first accept's resolution already dropped the
// controller's copy of the trigger's cause, so the retry's re-hold must keep
// the cause the first hold latched — the generation that finally runs still
// descends from what triggered it.
func TestAcceptedTriggerCauseSurvivesTheStickyCommitRetry(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	root := fixture.root
	causes := &root.delegateController.attentionCauses
	const trigger = "watch:frame/1"
	causes.Remember(trigger, provenance.WithMessage(nil, "child-session", trigger))

	root.holdAcceptedTrigger(trigger) // the accept latches the trigger
	causes.Forget(trigger)            // its resolution drops the controller's copy
	root.holdAcceptedTrigger(trigger) // the sticky retry re-holds the same trigger

	presentAttentionIDsForTest(root, trigger)
	if got := provenance.MessagesFrom(root.activeCausalProvenance(), "child-session"); got != 1 {
		t.Fatalf("the retried generation's lineage holds %d messages behind its trigger, want 1", got)
	}
}

// Two updates per exchange share one fire's ancestry, and a turn that
// presents both merges the shared entries twice. However the diagnostic chain
// truncates, the runaway accounting must retain every distinct fire, so the
// guard still stops an endless parent/delegate loop.
func TestParentDelegateExchangesWithTwoUpdatesKeepTheRunawayFuseVisible(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	root := fixture.root
	causes := &root.delegateController.attentionCauses
	const (
		watchID         = "watch_loop"
		watchGeneration = "wg_loop"
		delegateSession = "child-session"
	)
	// One exchange: the parent's reply fires the delegate's watch once, the
	// delegate answers with two updates whose causes share that lineage, and
	// the parent's next turn presents both updates.
	exchange := func(turn *provenance.Causal, n int) *provenance.Causal {
		fired := provenance.WithWatch(turn, watchID, watchGeneration, jobstore.NewWatchSendDeliveryID(), delegateSession, "")
		updates := []string{
			fmt.Sprintf("delegate:dlg_x/update/%d-a", n),
			fmt.Sprintf("delegate:dlg_x/update/%d-b", n),
		}
		for _, update := range updates {
			causes.Remember(update, provenance.WithMessage(fired, delegateSession, update))
		}
		root.replaceActiveProvenance(nil)
		root.resetAttentionCoverage()
		for _, update := range updates {
			presentAttentionIDsForTest(root, update)
		}
		causes.Forget(updates...)
		return root.activeCausalProvenance()
	}
	var turn *provenance.Causal
	for i := range runawaySelfInfluenceDepth {
		turn = exchange(turn, i)
	}
	depth := provenance.SelfInfluenceDepth(turn, watchID, "", func(string) bool { return true })
	if depth < runawaySelfInfluenceDepth {
		t.Fatalf("the parent turn's lineage exposes %d fires of the watch, want %d so the runaway guard trips", depth, runawaySelfInfluenceDepth)
	}
}

// A delegate that answers each of its parent's frames with a terminal report
// cannot restart the runaway count at zero: the report carries the producing
// generation's lineage to the parent turn that consumes it, so every
// exchange's fire counts toward the guard's depth and the loop stops at the
// cap.
func TestTerminalReportsCarryTheParentLoopToTheRunawayGuard(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	var causes *delivery.DelegateAttentionCauses
	const exchanges = 4 * runawaySelfInfluenceDepth
	steps := make([]func(llm.Request) llm.Response, 0, 2*exchanges+1)
	steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") })
	for k := range exchanges {
		steps = append(steps,
			func(llm.Request) llm.Response {
				return agenttest.CommunicateResponse(true, fmt.Sprintf("child report %d", k))
			},
			func(llm.Request) llm.Response {
				return agenttest.CommunicateResponse(true, fmt.Sprintf("root reply %d", k))
			},
		)
	}
	fixture.adapter.setSteps(steps)
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)

	type frameFire struct {
		notification delivery.JobNotification
		depth        int
	}
	var fires []frameFire
	var res watch.Result
	res, err := root.jobManager.configureWatch(watch.Request{
		Target:            "*",
		Events:            []string{"communicate"},
		ReceiverSessionID: fixture.childID,
		ReceiverNotify: func(n delivery.JobNotification) {
			fires = append(fires, frameFire{
				notification: n,
				depth:        provenance.SelfInfluenceDepth(n.Provenance, res.WatchID, "", func(string) bool { return true }),
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	frameID := func(k int) string { return fmt.Sprintf("attention:report-%d", k) }

	// Exchange 0 begins from outside the loop: the initial delegation. Each
	// later exchange's report answers the frame the previous reply fired.
	causes = &root.delegateController.attentionCauses
	armStableSupervisionAttention(t, sub, frameID(0), "begin the loop")
	root.drivePendingDelegateAttention()
	waitForStableSupervisionRun(t, root, fixture.childID)
	var depths []int
	for k := range exchanges {
		if len(fires) < k {
			break // the previous reply's fire was refused: the guard stopped the loop
		}
		testwait.Until(t, fmt.Sprintf("exchange %d's report to arm as root attention", k), func() bool {
			return len(rootPendingAttention(root)) == 1
		})
		if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("root turn %d: %v", k, err)
		}
		if len(fires) <= k {
			continue // this reply's fire was refused; the loop drains and ends
		}
		depths = append(depths, fires[k].depth)
		causes.Remember(frameID(k+1), fires[k].notification.Provenance)
		armStableSupervisionAttention(t, sub, frameID(k+1), "answer the frame")
		root.drivePendingDelegateAttention()
		waitForStableSupervisionRun(t, root, fixture.childID)
	}
	if got := len(fires); got != runawaySelfInfluenceDepth {
		t.Fatalf("the loop delivered %d fires, want it stopped at the runaway depth %d", got, runawaySelfInfluenceDepth)
	}
	// Each notification's lineage carries its own delivery, so a fire
	// counts itself: exchange k's fire reads depth k+1.
	want := make([]int, runawaySelfInfluenceDepth)
	for i := range want {
		want[i] = i + 1
	}
	if !slices.Equal(depths, want) {
		t.Fatalf("fire depths per exchange = %v, want %v with the chain stopped at the cap", depths, want)
	}
}

// A generation's report queues behind any delivery its parent has not taken,
// and the finish path makes no delivery plan for it then: the head is the
// earlier delivery. The report's cause must still be registered when it is
// queued, because the parent turn that later consumes it adopts that cause as
// its lineage. Registering only alongside a delivery plan loses the lineage
// exactly on the held path, and the parent's reply then restarts the runaway
// count at zero.
func TestHeldReportCarriesItsCauseWithoutADeliveryPlan(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(false, "PROGRESS: scanning") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("FINAL_REPORT") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	// The root is mid-turn, so the update stays queued and the report lands
	// behind it.
	root.mu.Lock()
	root.state = SessionProcessing
	root.mu.Unlock()
	// The frame is a watch fire: the generation it starts is watch-triggered,
	// and that fire is the lineage its report must carry onward.
	const watchID, watchGeneration = "watch_held_report", "wg_held_report"
	const frameID = "attention:frame-0"
	root.delegateController.attentionCauses.Remember(frameID, provenance.WithWatch(nil, watchID, watchGeneration, jobstore.NewWatchSendDeliveryID(), root.ID(), ""))
	armStableSupervisionAttention(t, sub, frameID, "begin")
	root.drivePendingDelegateAttention()
	waitForStableSupervisionRun(t, root, fixture.childID)

	pending := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID).PendingDeliveries
	if len(pending) != 2 {
		t.Fatalf("queued deliveries = %#v, want the update and the report behind it", pending)
	}
	if pending[1].Packet.Kind == delegatestore.PacketUpdate {
		t.Fatalf("the queued second delivery is an update, not the report: %#v", pending)
	}
	reportID := delegateAttentionID(pending[1].DeliveryID)
	cause := root.delegateController.attentionCauses.Union([]string{reportID})
	if cause == nil {
		t.Fatalf("queued report %q registered no cause", reportID)
	}
	if depth := provenance.SelfInfluenceDepth(cause, watchID, watchGeneration, func(string) bool { return true }); depth != 1 {
		t.Fatalf("queued report's cause exposes the watch fire at depth %d, want 1: %#v", depth, cause)
	}
}

// A parent/delegate exchange whose parent turn settles several requests keeps
// the runaway fuse visible: every exchange's fire still counts toward the
// depth, so the guard that stops an endless loop trips. Each settled request
// of a turn re-presents the update it handled, so the update's cause must
// join the turn's lineage once — merged per request it would fill the
// retained lineage head with copies and cap the fires the fuse can see.
func TestParentDelegateExchangesWithRepeatedSettledRequestsKeepTheFuseVisible(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	root := fixture.root
	causes := &root.delegateController.attentionCauses
	const (
		watchID         = "watch_loop"
		watchGeneration = "wg_loop"
		delegateSession = "child-session"
	)
	// One exchange: the parent's reply fires the delegate's watch, the
	// delegate answers with an update whose cause carries that lineage, and
	// the parent's next turn consumes the update through the settled
	// requests that present it.
	exchange := func(turn *provenance.Causal, n int) *provenance.Causal {
		fired := provenance.WithWatch(turn, watchID, watchGeneration, jobstore.NewWatchSendDeliveryID(), delegateSession, "")
		update := fmt.Sprintf("delegate:dlg_x/update/%d", n)
		causes.Remember(update, provenance.WithMessage(fired, delegateSession, update))
		root.replaceActiveProvenance(nil)
		root.resetAttentionCoverage()
		for range 4 {
			presentAttentionIDsForTest(root, update)
		}
		causes.Forget(update)
		return root.activeCausalProvenance()
	}
	var turn *provenance.Causal
	for i := range runawaySelfInfluenceDepth {
		turn = exchange(turn, i)
	}
	depth := provenance.SelfInfluenceDepth(turn, watchID, "", func(string) bool { return true })
	if depth < runawaySelfInfluenceDepth {
		t.Fatalf("the parent turn's lineage exposes %d fires of the watch, want %d so the runaway guard trips", depth, runawaySelfInfluenceDepth)
	}
}

// A cause that arrives later in the turn still joins it: merging each item's
// cause once skips only items an earlier settled request already presented,
// never the ones a later request presents for the first time.
func TestLaterArrivingUpdateCauseStillJoinsTheTurn(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	root := fixture.root
	causes := &root.delegateController.attentionCauses
	const first = "delegate:dlg_x/update/1"
	const late = "delegate:dlg_x/update/2"
	root.resetAttentionCoverage()
	causes.Remember(first, provenance.WithMessage(nil, "child-session", first))
	presentAttentionIDsForTest(root, first)

	// The second update arrives mid-turn; a later request presents both.
	causes.Remember(late, provenance.WithMessage(nil, "child-session", late))
	presentAttentionIDsForTest(root, first, late)

	if got := provenance.MessagesFrom(root.activeCausalProvenance(), "child-session"); got != 2 {
		t.Fatalf("the turn's lineage holds %d messages from the delegate, want both updates", got)
	}
}

// A settled round presents its items once. Re-presenting an item at a later
// request of the same turn must not merge its cause again: the chain keeps one
// entry per cause, so copies would spend the bounded head on one exchange and
// leave too few distinct watch fires for the runaway fuse to count.
//
// Two guards hold this: the merge-once set stops the second union, and Union
// collapses identical entries if one arrives. Neither alone is load-bearing,
// so this counts raw chain entries — a distinct-id count cannot see copies.
func TestRepresentingAnItemInTheSameTurnMergesItsCauseOnce(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	root := fixture.root
	causes := &root.delegateController.attentionCauses
	const update = "delegate:dlg_x/update/1"
	root.resetAttentionCoverage()
	causes.Remember(update, provenance.WithMessage(nil, "child-session", update))

	// Four settled requests of one turn present the same item, the way one
	// delegate update surfaces on more than one request.
	for range 4 {
		presentAttentionIDsForTest(root, update)
	}

	// Count the chain itself: MessagesFrom reports distinct delivery ids, so it
	// cannot see a cause merged more than once.
	entries := 0
	for _, entry := range root.activeCausalProvenance().Chain {
		if entry.Kind == provenance.EntryKindMessage && entry.SessionID == "child-session" {
			entries++
		}
	}
	if entries != 1 {
		t.Fatalf("the turn's lineage holds %d copies of one update, want 1: re-presenting an item must not merge its cause again", entries)
	}
}

// A held report a positive-wait delegate_send consumes inline spends its
// delivery in a tool-results turn, which carries no attention ID: the reply's
// earlier_results are the only trace of what the parent's request presented.
// The report's cause must still join the parent's turn — otherwise the reply
// that descends from a watch fire loses that lineage and restarts the runaway
// count — and its registry entry must go once incorporated, since no attention
// turn remains to resolve it.
func TestInlineHeldReportJoinsTheTurnAndRetiresItsCause(t *testing.T) {
	const (
		watchID         = "watch_inline"
		watchGeneration = "wg_inline"
	)
	// A positive-wait delegate_send is consumed inline: the controller hands its
	// caller a real delivery commit, and the caller's tool-results append is the
	// only record that the round presented it. Drive that append, not a
	// hand-built turn, so the test crosses the boundary the reviewer named.
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	plan := finishDelegateDeliveryGeneration(t, c, lease, "HELD_REPORT").deliveries[0]
	if _, err := deliverDelegatePacket(plan, nil); err != nil {
		t.Fatalf("deliver held report inline: %v", err)
	}
	resolution := <-waiter.resolution
	if resolution.commit == nil {
		t.Fatalf("inline delivery resolution carries no commit: %#v", resolution)
	}
	deliveryID := plan.deliveryID
	reportID := delegateAttentionID(deliveryID)
	c.attentionCauses.Remember(reportID, provenance.WithWatch(nil, watchID, watchGeneration, deliveryID, "child-session", ""))
	sess := newDelegateToolResultPersistenceSession(t, c, afero.NewMemMapFs())
	sess.queueDelegateDeliveryCommit("send", resolution.commit)
	if err := appendDelegateToolResultFixture(sess, "send"); err != nil {
		t.Fatalf("append inline result: %v", err)
	}

	// The next request presents the resident history, tool-results turn
	// included. A full-history round carries every staged turn; a responses
	// delta carries only the turns it names, so it must be told which of those
	// is the tool-results turn. Both carry it here, so both must adopt the
	// report's lineage and retire its cause.
	presented := currentHistory(t, sess)
	for _, settled := range []llm.Request{
		{HistoryMode: llm.HistoryModeFullHistory},
		{HistoryMode: llm.HistoryModeResponsesDelta},
	} {
		sess.replaceActiveProvenance(nil)
		c.attentionCauses.Remember(reportID, provenance.WithWatch(nil, watchID, watchGeneration, deliveryID, "child-session", ""))
		sess.resetAttentionCoverage()
		sess.stagePresentedAttentionCoverage(context.Background(), presented, presented)
		sess.promoteStagedAttentionCoverage(settled)

		turn := sess.activeCausalProvenance()
		if depth := provenance.SelfInfluenceDepth(turn, watchID, watchGeneration, func(string) bool { return true }); depth != 1 {
			t.Fatalf("%s: the turn that consumed the held report exposes its watch fire at depth %d, want 1: %#v", settled.HistoryMode, depth, turn)
		}
		if cause := c.attentionCauses.Union([]string{reportID}); cause != nil {
			t.Fatalf("%s: the consumed report's cause is still registered after incorporation: %#v", settled.HistoryMode, cause)
		}
	}
}

// A responses delta carries only the turns after its continuation anchor. An
// inline delivery staged from a tool-results turn BEFORE that anchor was not
// presented by this call, so a delta that settles must not adopt its cause:
// that would credit the model with seeing a result it never received AND
// forget the cause for good, since an inline result is spent on adoption.
func TestDeltaDoesNotAdoptInlineDeliveryItDidNotCarry(t *testing.T) {
	const (
		watchID         = "watch_delta_scope"
		watchGeneration = "wg_delta_scope"
	)
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	plan := finishDelegateDeliveryGeneration(t, c, lease, "HELD_REPORT").deliveries[0]
	if _, err := deliverDelegatePacket(plan, nil); err != nil {
		t.Fatalf("deliver held report inline: %v", err)
	}
	resolution := <-waiter.resolution
	if resolution.commit == nil {
		t.Fatalf("inline delivery resolution carries no commit: %#v", resolution)
	}
	deliveryID := plan.deliveryID
	reportID := delegateAttentionID(deliveryID)
	sess := newDelegateToolResultPersistenceSession(t, c, afero.NewMemMapFs())
	sess.queueDelegateDeliveryCommit("send", resolution.commit)
	if err := appendDelegateToolResultFixture(sess, "send"); err != nil {
		t.Fatalf("append inline result: %v", err)
	}

	// A later user message is the delta-eligible suffix: the continuation anchor
	// sits after the tool-results turn, so the delta does not carry it.
	sess.appendTurn(schema.TurnUserInput, llm.User("a later message past the anchor"))
	presented := currentHistory(t, sess)
	inlineAt := -1
	for i, turn := range presented {
		if len(turn.DelegateDeliveryCommits) != 0 {
			inlineAt = i
			break
		}
	}
	if inlineAt < 0 {
		t.Fatalf("no presented turn carries the inline delivery commit: %#v", presented)
	}
	deltaTurns := presented[inlineAt+1:]
	if len(deltaTurns) == 0 {
		t.Fatal("test has no turn past the inline one for the delta to carry")
	}

	sess.replaceActiveProvenance(nil)
	c.attentionCauses.Remember(reportID, provenance.WithWatch(nil, watchID, watchGeneration, deliveryID, "child-session", ""))
	sess.resetAttentionCoverage()
	sess.stagePresentedAttentionCoverage(context.Background(), presented, deltaTurns)
	sess.promoteStagedAttentionCoverage(llm.Request{HistoryMode: llm.HistoryModeResponsesDelta})

	if turn := sess.activeCausalProvenance(); turn != nil {
		if depth := provenance.SelfInfluenceDepth(turn, watchID, watchGeneration, func(string) bool { return true }); depth != 0 {
			t.Fatalf("the delta adopted the watch fire of an inline delivery it never carried (depth %d): %#v", depth, turn)
		}
	}
	if cause := c.attentionCauses.Union([]string{reportID}); cause == nil {
		t.Fatal("the delta spent an inline delivery it never carried: its cause is gone, so no later full-history round can present it")
	}

	// The full-history round that does carry it adopts and retires it, which is
	// the behavior the delta case above must not preempt.
	sess.replaceActiveProvenance(nil)
	sess.resetAttentionCoverage()
	sess.stagePresentedAttentionCoverage(context.Background(), presented, deltaTurns)
	sess.promoteStagedAttentionCoverage(llm.Request{HistoryMode: llm.HistoryModeFullHistory})
	if turn := sess.activeCausalProvenance(); turn == nil {
		t.Fatal("the full-history round that carried the inline delivery adopted nothing")
	} else if depth := provenance.SelfInfluenceDepth(turn, watchID, watchGeneration, func(string) bool { return true }); depth != 1 {
		t.Fatalf("the full-history round that carried the inline delivery exposes its watch fire at depth %d, want 1: %#v", depth, turn)
	}
	if cause := c.attentionCauses.Union([]string{reportID}); cause != nil {
		t.Fatalf("the full-history round left the consumed report's cause registered: %#v", cause)
	}
}

func closeDelegateControllerResumability(t *testing.T, c *delegateTreeController, id, reason string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.appendLocked(delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         id,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: reason},
	}); err != nil {
		t.Fatalf("close delegate %s resumability: %v", id, err)
	}
}

// TestDelegateAttentionWake_ClosedAncestorRefusesReserveAndNextIdle reproduces
// the confirmed probe: a permanently closed ancestor (turn-budget exhaustion)
// must fence attention wakes for every descendant, exactly as admitLeaseLocked
// fences running leases. Before the fix ReserveAttention admitted against the
// target's own aggregate only and committed a generation whose every model
// request would fail target_busy forever.
func TestDelegateAttentionWake_ClosedAncestorRefusesReserveAndNextIdle(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerIdle(t, c, "dlg_grandchild", "dlg_child")
	child := &Session{}
	grandchild := &Session{}
	c.mu.Lock()
	c.live["dlg_child"] = &delegateLiveState{runtime: child}
	c.live["dlg_grandchild"] = &delegateLiveState{runtime: grandchild}
	c.mu.Unlock()
	const childAttentionID = "delegate:fenced-child"
	const grandchildAttentionID = "delegate:fenced-grandchild"
	if !c.noteDelegateAttention("dlg_child", childAttentionID) {
		t.Fatal("note child attention")
	}
	if !c.noteDelegateAttention("dlg_grandchild", grandchildAttentionID) {
		t.Fatal("note grandchild attention")
	}

	closeDelegateControllerResumability(t, c, "dlg_parent", "turn_budget_exhausted")

	if _, err := c.ReserveAttention(child, childAttentionID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveAttention under closed parent = %v, want target_busy", err)
	}
	if _, err := c.ReserveAttention(grandchild, grandchildAttentionID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveAttention under closed grandparent = %v, want target_busy", err)
	}
	if delegateID, attentionID, pending := c.nextIdleDelegateAttention(); pending {
		t.Fatalf("nextIdleDelegateAttention offered %s/%s under a closed ancestor", delegateID, attentionID)
	}
	c.mu.Lock()
	childGeneration := c.durable["dlg_child"].Generation
	grandchildGeneration := c.durable["dlg_grandchild"].Generation
	c.mu.Unlock()
	if childGeneration != 0 || grandchildGeneration != 0 {
		t.Fatalf("generations under closed ancestor = child:%d grandchild:%d, want none committed", childGeneration, grandchildGeneration)
	}
}

// TestDelegateAttentionWake_CommitStartRechecksAncestorFence covers the
// accept/closure race: once transcript consumption is admitted, permanent
// ancestor closure waits for the exact attention start batch.
func TestDelegateAttentionWake_CommitStartRechecksAncestorFence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	child := &Session{}
	c.mu.Lock()
	c.live["dlg_child"] = &delegateLiveState{runtime: child}
	c.mu.Unlock()
	const attentionID = "delegate:raced-wake"
	if !c.noteDelegateAttention("dlg_child", attentionID) {
		t.Fatal("note child attention")
	}
	attachDelegateAttentionTranscriptForTest(t, c, child, "dlg_child", attentionID)

	reservation, err := c.ReserveAttention(child, attentionID)
	if err != nil {
		t.Fatalf("ReserveAttention with open ancestor: %v", err)
	}
	c.mu.Lock()
	closureStarted := make(chan struct{})
	closureDone := make(chan error, 1)
	go func() {
		close(closureStarted)
		_, closeErr := c.CloseResumability(rootDelegateActor("root-session"), "dlg_parent", "turn_budget_exhausted")
		closureDone <- closeErr
	}()
	<-closureStarted
	c.mu.Unlock()
	runtime.Gosched()

	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("accepted CommitStart lost to ancestor closure: %v", err)
	}
	if err := <-closureDone; err != nil {
		t.Fatalf("CloseResumability after accepted start: %v", err)
	}
	c.mu.Lock()
	generation := c.durable["dlg_child"].Generation
	reservations := len(c.reservations)
	trigger := c.runStarts[started.lease]
	parentResumable := c.durable["dlg_parent"].Resumable
	c.mu.Unlock()
	if generation != 1 || trigger != delegatestore.TriggerAttention {
		t.Fatalf("accepted generation = %d trigger %q, want exact 1/attention RunStarted", generation, trigger)
	}
	if reservations != 0 {
		t.Fatalf("reservations after accepted commit = %d, want released", reservations)
	}
	if parentResumable {
		t.Fatal("ancestor closure did not commit after accepted attention start")
	}
	c.mu.Lock()
	rows := append([]delegatestore.PendingAttention(nil), c.durable["dlg_child"].PendingAttention...)
	c.mu.Unlock()
	if len(rows) != 1 || rows[0].AttentionID != attentionID || rows[0].HeldThrough != 0 {
		t.Fatalf("accepted attention rows = %#v, want the committed row still durably queued and unheld until it is presented", rows)
	}
}

// TestDelegateAttentionWake_StoppingAncestorParksAttentionForLaterDelivery pins
// the transient case: a pending subtree stop over the ancestor parks the
// attention -- no wake, no resolution, no escalation -- and once the stop
// completes with the ancestor still resumable the exact same attention is
// deliverable again.
func TestDelegateAttentionWake_StoppingAncestorParksAttentionForLaterDelivery(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	child := &Session{}
	c.mu.Lock()
	c.live["dlg_child"] = &delegateLiveState{runtime: child}
	c.mu.Unlock()
	const attentionID = "delegate:parked-wake"
	if !c.noteDelegateAttention("dlg_child", attentionID) {
		t.Fatal("note child attention")
	}

	c.mu.Lock()
	appended, err := c.appendLocked(delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
		DelegateID:           "dlg_parent",
		SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: "dlg_parent"},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append subtree stop request: %v", err)
	}
	requestSeq := appended[0].Seq

	if _, err := c.ReserveAttention(child, attentionID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveAttention during ancestor stop = %v, want target_busy", err)
	}
	if delegateID, _, pending := c.nextIdleDelegateAttention(); pending {
		t.Fatalf("nextIdleDelegateAttention offered %s during ancestor stop", delegateID)
	}
	c.mu.Lock()
	_, parked := attentionWakeIDsOf(c, "dlg_child")[attentionID]
	c.mu.Unlock()
	if !parked {
		t.Fatal("transient ancestor stop dropped the parked attention")
	}
	if plans := c.permanentlyFencedDelegateAttention(); len(plans) != 0 {
		t.Fatalf("transient ancestor stop offered escalations %#v, want none", plans)
	}

	c.mu.Lock()
	_, err = c.appendLocked(delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopCompleted,
		DelegateID:           "dlg_parent",
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{RequestSeq: requestSeq},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append subtree stop completion: %v", err)
	}

	delegateID, gotAttentionID, pending := c.nextIdleDelegateAttention()
	if !pending || delegateID != "dlg_child" || gotAttentionID != attentionID {
		t.Fatalf("post-stop attention = delegate:%q attention:%q pending:%t, want parked attention deliverable", delegateID, gotAttentionID, pending)
	}
	reservation, err := c.ReserveAttention(child, attentionID)
	if err != nil {
		t.Fatalf("ReserveAttention after ancestor resumed: %v", err)
	}
	attachDelegateAttentionTranscriptForTest(t, c, child, "dlg_child", attentionID)
	if _, err := c.CommitStart(reservation); err != nil {
		t.Fatalf("CommitStart after ancestor resumed: %v", err)
	}
	c.mu.Lock()
	generation := c.durable["dlg_child"].Generation
	trigger := c.durable["dlg_child"].Trigger
	c.mu.Unlock()
	if generation != 1 || trigger != delegatestore.TriggerAttention {
		t.Fatalf("post-stop wake generation = %d trigger %q, want 1/attention", generation, trigger)
	}
}

// fencedGrandchildAttention is a resident root supervising an idle grandchild
// delegate whose transcript holds one undelivered attention message, under
// the fixture's child delegate. Closing the child's resumability fences the
// attention off for good, which the root must then escalate.
type fencedGrandchildAttention struct {
	fixture              coldDelegateFixture
	root                 *Session
	grandchildDelegateID string
	grandchildSessionID  string
	attentionID          string
}

func newFencedGrandchildAttention(t *testing.T) fencedGrandchildAttention {
	t.Helper()
	fixture := newColdDelegateFixture(t, "")
	grandchildDelegateID := identifier.MustNewDelegateID()
	grandchildSessionID := identifier.MustNewSessionID()

	store, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("open fixture delegate store: %v", err)
	}
	events, err := store.Load()
	if err != nil {
		t.Fatalf("load fixture delegate events: %v", err)
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("fold fixture delegate events: %v", err)
	}
	descriptor := cloneDelegateStartDescriptor(state[fixture.delegateID].Descriptor)
	descriptor.ChildSessionID = grandchildSessionID
	descriptor.TranscriptRef = bucketref.RefFor("", grandchildSessionID)
	descriptor.ParentDelegateID = fixture.delegateID
	_, _, err = store.AppendBatch(state, []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			TS:         time.Unix(1_700_000_300, 0).UTC(),
			DelegateID: grandchildDelegateID,
			Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
		},
		{
			Kind:       delegatestore.EventDelegateAttentionChanged,
			TS:         time.Unix(1_700_000_301, 0).UTC(),
			DelegateID: grandchildDelegateID,
			AttentionChanged: &delegatestore.DelegateAttentionChanged{
				NeedsAttention: true,
			},
		},
	})
	if closeErr := store.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("append grandchild delegate: %v", err)
	}
	grandchildMeta := fixture.meta
	grandchildMeta.ID = grandchildSessionID
	grandchildMeta.ParentSessionID = fixture.childID
	grandchildMeta.IsSubagent = true
	if err := schema.SaveSessionMeta(fixture.stateDir, grandchildMeta); err != nil {
		t.Fatalf("save grandchild session meta: %v", err)
	}
	const attentionID = "delegate:undeliverable-under-closed-parent"
	writer, err := transcript.NewWriter(transcriptPath(fixture.stateDir, grandchildSessionID), transcript.Header{
		SessionID:       grandchildSessionID,
		ParentSessionID: fixture.childID,
		Task:            descriptor.Task,
		ProfileID:       descriptor.ResolvedProfileID,
		Model:           descriptor.ResolvedModel,
		WorkingDir:      fixture.workspace,
		Depth:           2,
	})
	if err != nil {
		t.Fatalf("create grandchild transcript: %v", err)
	}
	turn := schema.NewTurn(schema.TurnSteering, llm.User("undelivered grandchild message"))
	turn.AttentionID = attentionID
	if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append grandchild attention: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close grandchild transcript: %v", err)
	}

	root := restoreSupervisionRoot(t, fixture, nil)
	return fencedGrandchildAttention{
		fixture:              fixture,
		root:                 root,
		grandchildDelegateID: grandchildDelegateID,
		grandchildSessionID:  grandchildSessionID,
		attentionID:          attentionID,
	}
}

// closeParent closes the grandchild's parent delegate for good and publishes
// the closure, fencing the grandchild's attention off from any wake.
func (f fencedGrandchildAttention) closeParent(t *testing.T) {
	t.Helper()
	plans, err := f.root.delegateController.CloseResumability(rootDelegateActor(f.root.ID()), f.fixture.delegateID, "turn_budget_exhausted")
	if err != nil {
		t.Fatalf("close parent resumability: %v", err)
	}
	if err := f.root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("publish parent closure: %v", err)
	}
}

// owedAndParked reports whether the grandchild still owes its attention and
// whether the drive has parked it.
func (f fencedGrandchildAttention) owedAndParked() (owed, parked bool) {
	c := f.root.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	_, owed = attentionWakeIDsOf(c, f.grandchildDelegateID)[f.attentionID]
	parked = attentionParkedOf(c, f.grandchildDelegateID)
	return owed, parked
}

// TestDelegateAttentionWake_PermanentClosedAncestorEscalatesToRootOnce drives
// the hot path end to end: a resident root supervises an idle grandchild whose
// pending attention sits under a parent delegate that closed permanently. The
// wake must be refused and the exact original message transferred to the root
// under its original attention ID, with the source durably resolved -- replays
// append nothing new.
func TestDelegateAttentionWake_PermanentClosedAncestorEscalatesToRootOnce(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	fixture, root := fenced.fixture, fenced.root
	grandchildDelegateID, attentionID := fenced.grandchildDelegateID, fenced.attentionID
	root.delegateController.mu.Lock()
	childRevision := root.delegateController.durable[grandchildDelegateID].ProjectionRevision
	var published []delegateUpdatePlan
	root.delegateController.emitUpdate = func(plan delegateUpdatePlan) { published = append(published, plan) }
	root.delegateController.mu.Unlock()
	fenced.closeParent(t)
	root.delegateController.mu.Lock()
	childAggregate := root.delegateController.durable[grandchildDelegateID]
	root.delegateController.mu.Unlock()
	if childAggregate.NeedsAttention || childAggregate.ProjectionRevision != childRevision+1 {
		t.Fatalf("closed-ancestor child projection = attention:%t revision:%d, want false/%d", childAggregate.NeedsAttention, childAggregate.ProjectionRevision, childRevision+1)
	}
	childPublished := false
	for _, update := range published {
		for _, row := range update.rows {
			if row.id == grandchildDelegateID && !row.needsAttention && row.revision == childRevision+1 {
				childPublished = true
			}
		}
	}
	if !childPublished {
		t.Fatalf("closed-ancestor child update was not published: %#v", published)
	}

	root.drivePendingDelegateAttention()

	// The hand-over resolves the source row in delegatestore alone: the source
	// transcript keeps the rendered message and carries no resolution marker.
	root.delegateController.mu.Lock()
	_, sourceResolved := root.delegateController.durable[grandchildDelegateID].ResolvedAttention[attentionID]
	root.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("fenced grandchild attention %q was not resolved in the journal", attentionID)
	}
	rootFold, err := attentionfold.Read(transcriptPath(fixture.stateDir, fixture.meta.ID), fixture.meta.ID)
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	escalations := 0
	for _, id := range rootFold.Order {
		if id == attentionID {
			escalations++
		}
	}
	if escalations != 1 {
		t.Fatalf("root transferred attention entries = %d, want exactly one", escalations)
	}
	if got := rootFold.Content[attentionID].Text(); got != "undelivered grandchild message" {
		t.Fatalf("root transferred attention content = %q, want the original message", got)
	}
	if _, resolved := rootFold.Resolutions[attentionID]; resolved {
		t.Fatal("root transferred attention arrived pre-resolved")
	}
	if !root.hasPendingRootDelegateAttention() {
		t.Fatal("root escalation notification was not armed for the root model")
	}
	if delegateID, _, pending := root.delegateController.nextIdleDelegateAttention(); pending {
		t.Fatalf("nextIdleDelegateAttention still offers %s after escalation", delegateID)
	}
	root.delegateController.mu.Lock()
	generation := root.delegateController.durable[grandchildDelegateID].Generation
	root.delegateController.mu.Unlock()
	if generation != 0 {
		t.Fatalf("fenced grandchild committed generation %d, want none", generation)
	}

	// Replays are no-ops: the hot driver again and the cold restart repair both
	// find the attention already resolved.
	root.drivePendingDelegateAttention()
	if err := repairPermanentlyUnreachableDelegateAttention(root.delegateController); err != nil {
		t.Fatalf("replay cold repair: %v", err)
	}
	rootFold, err = attentionfold.Read(transcriptPath(fixture.stateDir, fixture.meta.ID), fixture.meta.ID)
	if err != nil {
		t.Fatalf("re-read root attention fold: %v", err)
	}
	escalations = 0
	for _, id := range rootFold.Order {
		if id == attentionID {
			escalations++
		}
	}
	if escalations != 1 {
		t.Fatalf("root transferred attention entries after replay = %d, want exactly one", escalations)
	}
}

// TestDelegateAttention_EscalationSurfacesAndRetriesSourceResolutionFailure
// pins the failure between the root transfer and the source row's removal: the
// source resolution append fails, escalation must report that error instead of
// success, and the retry must drop the row without copying the message to the
// root a second time.
func TestDelegateAttention_EscalationSurfacesAndRetriesSourceResolutionFailure(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root := fenced.root
	fenced.closeParent(t)

	plans := root.delegateController.permanentlyFencedDelegateAttention()
	if len(plans) != 1 {
		t.Fatalf("fenced escalation plans = %d, want exactly one", len(plans))
	}
	plan := plans[0]
	rootPath := transcriptPath(fenced.fixture.stateDir, fenced.fixture.meta.ID)
	rootCopies := func() int {
		t.Helper()
		fold, err := attentionfold.Read(rootPath, fenced.fixture.meta.ID)
		if err != nil {
			t.Fatalf("read root attention fold: %v", err)
		}
		count := 0
		for _, id := range fold.Order {
			if id == fenced.attentionID {
				count++
			}
		}
		return count
	}
	queuedRows := func() int {
		t.Helper()
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		return len(root.delegateController.durable[fenced.grandchildDelegateID].PendingAttention)
	}

	resolutionErr := errors.New("test: source resolution append failure")
	root.delegateController.mu.Lock()
	root.delegateController.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.Kind == delegatestore.EventDelegateAttentionResolved && event.DelegateID == fenced.grandchildDelegateID {
				return resolutionErr
			}
		}
		return nil
	}
	root.delegateController.mu.Unlock()

	if err := root.escalateOneUnreachableDelegateAttention(plan, attentionfold.Read); !errors.Is(err, resolutionErr) {
		t.Fatalf("escalation error = %v, want the source resolution append failure", err)
	}
	if got := queuedRows(); got != 1 {
		t.Fatalf("source queued rows after the failed resolution = %d, want 1", got)
	}
	if got := rootCopies(); got != 1 {
		t.Fatalf("root transferred copies after the failed resolution = %d, want 1", got)
	}

	root.delegateController.mu.Lock()
	root.delegateController.appendFault = nil
	root.delegateController.mu.Unlock()

	if err := root.escalateOneUnreachableDelegateAttention(plan, attentionfold.Read); err != nil {
		t.Fatalf("retry escalation: %v", err)
	}
	if got := queuedRows(); got != 0 {
		t.Fatalf("source queued rows after the retry = %d, want 0", got)
	}
	if got := rootCopies(); got != 1 {
		t.Fatalf("root transferred copies after the retry = %d, want exactly one", got)
	}
}

// TestDelegateAttention_ColdRestoreEscalatesFencedDescendantOnce covers
// the cold variant: restart with a permanently closed ancestor and an idle
// descendant holding pending attention. Bootstrap must transfer the original
// message to the root transcript under its original identity, resolve the
// source, arm no wake (no retry loop), and a second bootstrap over the same
// durable state must not duplicate anything.
func TestDelegateAttention_ColdRestoreEscalatesFencedDescendantOnce(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", true)
	closeDelegateControllerResumability(t, c, "dlg_parent", "turn_budget_exhausted")
	const attentionID = "delegate:cold-fenced-child"
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	countEscalations := func() (int, string) {
		t.Helper()
		rootFold, err := attentionfold.Read(transcriptPath(c.stateDir, "root-session"), "root-session")
		if err != nil {
			t.Fatalf("read root attention fold: %v", err)
		}
		count := 0
		content := ""
		for _, id := range rootFold.Order {
			if id == attentionID {
				count++
				content = rootFold.Content[id].Text()
			}
		}
		return count, content
	}

	fresh := newAttentionRepairRoot(c.stateDir, nil)
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap fenced descendant repair: %v", err)
	}
	fresh.delegateController.mu.Lock()
	_, sourceResolved := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionID]
	fresh.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("cold fenced child attention %q was not resolved in the journal", attentionID)
	}
	childFold, err := attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read fenced child attention: %v", err)
	}
	if _, resolved := childFold.Resolutions[attentionID]; resolved {
		t.Fatal("cold fenced child transcript carries a discard marker, want the journal resolution alone")
	}
	count, content := countEscalations()
	if count != 1 {
		t.Fatalf("cold root transfers = %d, want exactly one", count)
	}
	if content != "attention" {
		t.Fatalf("cold transferred content = %q, want the original message", content)
	}
	if delegateID, _, pending := fresh.delegateController.nextIdleDelegateAttention(); pending {
		t.Fatalf("cold restore armed fenced attention for %s", delegateID)
	}
	if fresh.delegateController.hasPendingDelegateAttention() {
		t.Fatal("cold restore left fenced attention pending, feeding an unbounded retry loop")
	}
	if err := fresh.closeOwnedDelegateStore(); err != nil {
		t.Fatalf("close first bootstrap store: %v", err)
	}

	replay := newAttentionRepairRoot(c.stateDir, nil)
	if err := replay.bootstrapDelegateResources(); err != nil {
		t.Fatalf("replay bootstrap: %v", err)
	}
	t.Cleanup(func() { _ = replay.closeOwnedDelegateStore() })
	count, _ = countEscalations()
	if count != 1 {
		t.Fatalf("root transfers after replay bootstrap = %d, want exactly one", count)
	}
	if replay.delegateController.hasPendingDelegateAttention() {
		t.Fatal("replay bootstrap re-armed resolved fenced attention")
	}
}

// A closed ancestor's pending report must transfer even when the source
// transcript is read-only: the source is resolved in the journal, never
// written. Replay keeps one ancestor copy.
func TestDelegateAttention_ColdTransferLeavesAReadOnlySourceUnwritten(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", true)
	closeDelegateControllerResumability(t, c, "dlg_parent", "turn_budget_exhausted")
	const attentionID = "delegate:cold-readonly-child"
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)
	if err := os.Chmod(childPath, 0o444); err != nil {
		t.Fatalf("make the fenced child transcript read-only: %v", err)
	}

	countRootCopies := func() int {
		t.Helper()
		rootFold, err := attentionfold.Read(transcriptPath(c.stateDir, "root-session"), "root-session")
		if err != nil {
			t.Fatalf("read root attention fold: %v", err)
		}
		count := 0
		for _, id := range rootFold.Order {
			if id == attentionID {
				count++
			}
		}
		return count
	}

	fresh := newAttentionRepairRoot(c.stateDir, nil)
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap with a read-only source transcript: %v", err)
	}
	if got := countRootCopies(); got != 1 {
		t.Fatalf("cold root transfers from a read-only source = %d, want exactly one", got)
	}
	fresh.delegateController.mu.Lock()
	_, sourceResolved := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionID]
	fresh.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("read-only source attention %q was not resolved in the journal", attentionID)
	}
	if err := fresh.closeOwnedDelegateStore(); err != nil {
		t.Fatalf("close first bootstrap store: %v", err)
	}

	replay := newAttentionRepairRoot(c.stateDir, nil)
	if err := replay.bootstrapDelegateResources(); err != nil {
		t.Fatalf("replay bootstrap with a read-only source transcript: %v", err)
	}
	t.Cleanup(func() { _ = replay.closeOwnedDelegateStore() })
	if got := countRootCopies(); got != 1 {
		t.Fatalf("root transfers after replay = %d, want exactly one", got)
	}
}

// TestDelegateAttention_EscalationCrashWindowSurvivesCascadeAndGrowth
// pins the crash window BETWEEN the root transfer and the source resolution:
// the transfer for attention A is durable in the root transcript, the source
// is still pending, a further ancestor closes (the causally-linked cascade
// that moved the nearest fenced ancestor), and a second attention B arrives at
// the fenced child. Replay bootstrap must complete -- the per-attention
// identity and content are immutable, so A replays as a no-op and B gets its
// own transfer -- with exactly one root copy of each and both sources
// resolved. The batch-hash design failed this permanently.
func TestDelegateAttention_EscalationCrashWindowSurvivesCascadeAndGrowth(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 4, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_grand", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "dlg_grand", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", true)
	const attentionA = "delegate:crash-window-a"
	const attentionB = "delegate:crash-window-b"
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	rootPath := transcriptPath(c.stateDir, "root-session")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionA)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_grand"})
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})

	// The grandparent closes; escalation of A transfers to the root and then
	// crashes before the source resolution becomes durable.
	closeDelegateControllerResumability(t, c, "dlg_grand", "turn_budget_exhausted")
	childFold, err := attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read child attention before partial transfer: %v", err)
	}
	if _, err := delivery.AppendColdAttentionMessage(rootPath, "root-session", attentionA, childFold.Content[attentionA], time.Unix(200, 0).UTC(), transcript.OpenWriterForSession); err != nil {
		t.Fatalf("simulate partially completed transfer: %v", err)
	}
	// Before the restart, the cascade continues (the parent under the closed
	// grandparent closes too) and a second attention reaches the fenced child.
	closeDelegateControllerResumability(t, c, "dlg_parent", "turn_budget_exhausted")
	appendDelegateAttentionTurn(t, childPath, "child-dlg_child", attentionB)
	copyDelegateJournalForBootstrap(t, c, journalPath)

	fresh := newAttentionRepairRoot(c.stateDir, nil)
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("replay bootstrap across the crash window: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	rootFold, err := attentionfold.Read(rootPath, "root-session")
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	counts := map[string]int{}
	for _, id := range rootFold.Order {
		counts[id]++
	}
	if counts[attentionA] != 1 || counts[attentionB] != 1 {
		t.Fatalf("root transfers after crash-window replay = %v, want exactly one of each", counts)
	}
	fresh.delegateController.mu.Lock()
	_, resolvedA := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionA]
	_, resolvedB := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionB]
	fresh.delegateController.mu.Unlock()
	if !resolvedA || !resolvedB {
		t.Fatalf("crash-window journal resolutions = %t/%t, want both sources resolved", resolvedA, resolvedB)
	}
	childFold, err = attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read child attention after replay: %v", err)
	}
	if _, resolved := childFold.Resolutions[attentionA]; resolved {
		t.Fatalf("crash-window attention %s left a transcript marker, want the journal resolution alone", attentionA)
	}
	if _, resolved := childFold.Resolutions[attentionB]; resolved {
		t.Fatalf("late attention %s left a transcript marker, want the journal resolution alone", attentionB)
	}
	if fresh.delegateController.hasPendingDelegateAttention() {
		t.Fatal("crash-window replay left fenced attention pending")
	}
}

// TestDelegateAttentionWake_AncestorStopFenceParksUncoveredChild reaches the
// ancestor fence's transient branch itself: the fold accepts a delegate
// created under a parent whose subtree stop is already pending (this
// controller's API refuses that ordering, so the state arrives only through a
// restored journal), leaving a child whose own PendingStopSeq is clear under a
// stopping ancestor. The fence must park the wake -- and must NOT classify the
// stop as permanent, so no escalation fires -- and the attention delivers
// normally once the stop completes.
func TestDelegateAttentionWake_AncestorStopFenceParksUncoveredChild(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	c.mu.Lock()
	appended, err := c.appendLocked(delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
		DelegateID:           "dlg_parent",
		SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: "dlg_parent"},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append subtree stop request: %v", err)
	}
	requestSeq := appended[0].Seq
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	child := &Session{}
	c.mu.Lock()
	c.live["dlg_child"] = &delegateLiveState{runtime: child}
	childPendingStop := c.durable["dlg_child"].PendingStopSeq
	c.mu.Unlock()
	if childPendingStop != 0 {
		t.Fatalf("child pending stop seq = %d, want 0 so only the ancestor fence can park it", childPendingStop)
	}
	const attentionID = "delegate:uncovered-child-wake"
	if !c.noteDelegateAttention("dlg_child", attentionID) {
		t.Fatal("note child attention")
	}

	if _, err := c.ReserveAttention(child, attentionID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveAttention under stopping ancestor = %v, want target_busy", err)
	}
	if delegateID, _, pending := c.nextIdleDelegateAttention(); pending {
		t.Fatalf("nextIdleDelegateAttention offered %s under a stopping ancestor", delegateID)
	}
	if plans := c.permanentlyFencedDelegateAttention(); len(plans) != 0 {
		t.Fatalf("stopping ancestor classified as permanent: %#v", plans)
	}

	c.mu.Lock()
	_, err = c.appendLocked(delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopCompleted,
		DelegateID:           "dlg_parent",
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{RequestSeq: requestSeq},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append subtree stop completion: %v", err)
	}
	delegateID, gotAttentionID, pending := c.nextIdleDelegateAttention()
	if !pending || delegateID != "dlg_child" || gotAttentionID != attentionID {
		t.Fatalf("post-stop attention = delegate:%q attention:%q pending:%t, want the parked wake deliverable", delegateID, gotAttentionID, pending)
	}
	reservation, err := c.ReserveAttention(child, attentionID)
	if err != nil {
		t.Fatalf("ReserveAttention after ancestor stop completed: %v", err)
	}
	attachDelegateAttentionTranscriptForTest(t, c, child, "dlg_child", attentionID)
	if _, err := c.CommitStart(reservation); err != nil {
		t.Fatalf("CommitStart after ancestor stop completed: %v", err)
	}
}

// A start or restore that fails for a transient reason (the target was busy,
// retirement closed admission) is retried as it stands; any other failure is
// permanent for the purposes of giving up. The attention give-up is its one
// caller today.
func TestIsTransientStartFailure(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		errDelegateTargetBusy,
		ErrRetirementUnavailable,
		errDelegateLaneHeld,
		fmt.Errorf("restore: %w", errDelegateTargetBusy),
		fmt.Errorf("restore: %w", errDelegateLaneHeld),
	} {
		if !isTransientStartFailure(err) {
			t.Errorf("isTransientStartFailure(%v) = false, want true", err)
		}
	}
	for _, err := range []error{nil, errors.New("load committed delegate session metadata: no such file"), errDelegateNotControllable} {
		if isTransientStartFailure(err) {
			t.Errorf("isTransientStartFailure(%v) = true, want false", err)
		}
	}
}

// An unfenced grandchild owes attention, but its cold restore can never
// succeed: its session metadata is gone. After the give-up limit of counted
// failures the drive stops retrying it and hands the attention to the root,
// the way fenced attention is escalated: the root holds the original message
// under its original identity, and the source is resolved.
func TestUnrestorableDelegateAttentionIsHandedToTheRoot(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 3
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID)); err != nil {
		t.Fatalf("remove grandchild session meta: %v", err)
	}

	for range 3 {
		root.drivePendingDelegateAttention()
	}

	rootFold, err := attentionfold.Read(transcriptPath(fixture.stateDir, fixture.meta.ID), fixture.meta.ID)
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := rootFold.Content[fenced.attentionID].Text(); got != "undelivered grandchild message" {
		t.Fatalf("root attention content = %q, want the grandchild's original message handed over", got)
	}
	// The hand-over resolves the source row in delegatestore alone; the
	// grandchild transcript keeps the rendered message and no marker.
	root.delegateController.mu.Lock()
	_, sourceResolved := root.delegateController.durable[fenced.grandchildDelegateID].ResolvedAttention[fenced.attentionID]
	root.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("grandchild attention %q was not resolved in the journal", fenced.attentionID)
	}
}

// Before the limit, a counted failure keeps retrying: nothing is handed over.
func TestDelegateAttentionIsNotHandedOverBeforeTheGiveUpLimit(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 3
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID)); err != nil {
		t.Fatalf("remove grandchild session meta: %v", err)
	}

	for range 2 {
		root.drivePendingDelegateAttention()
	}

	rootFold, err := attentionfold.Read(transcriptPath(fixture.stateDir, fixture.meta.ID), fixture.meta.ID)
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if _, handed := rootFold.Content[fenced.attentionID]; handed {
		t.Fatal("attention handed to the root before the give-up limit")
	}
}

// When the hand-over fails too (here the grandchild's transcript can't be
// read), the delegate is parked: it says so once, at every level, the loop
// stops retrying it, and new attention for it unparks it.
func TestUndeliverableDelegateAttentionParksUntilNewAttention(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 2
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID)); err != nil {
		t.Fatalf("remove grandchild session meta: %v", err)
	}
	path := transcriptPath(fixture.stateDir, fenced.grandchildSessionID)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove grandchild transcript: %v", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("replace grandchild transcript with a directory: %v", err)
	}
	eventsDone := captureSessionEvents(root)

	for range 4 {
		root.drivePendingDelegateAttention()
	}
	controller := root.delegateController
	if controller.hasPendingDelegateAttention() {
		t.Fatal("a parked delegate still reads as pending attention, so the retry keeps spinning")
	}
	if delegateID, _, pending := controller.nextIdleDelegateAttention(); pending {
		t.Fatalf("the drive still selects parked delegate %s", delegateID)
	}

	if _, err := controller.openDelegateAttention(fenced.grandchildDelegateID, "delegate:fresh-attention"); err != nil {
		t.Fatalf("open fresh attention: %v", err)
	}
	if delegateID, _, pending := controller.nextIdleDelegateAttention(); !pending || delegateID != fenced.grandchildDelegateID {
		t.Fatalf("after fresh attention: selected %q pending=%t, want the unparked grandchild", delegateID, pending)
	}
	root.Close()

	var parked []events.WarningData
	for _, warning := range warningEvents(<-eventsDone) {
		if warning.Code == events.WarningCodeDelegateAttentionUndeliverable {
			parked = append(parked, warning)
		}
	}
	if len(parked) != 1 {
		t.Fatalf("undeliverable warnings = %+v, want exactly one", parked)
	}
	// With several subagents stuck, each warning must say which one.
	if parked[0].DelegateID != fenced.grandchildDelegateID {
		t.Fatalf("undeliverable warning names delegate %q, want %q", parked[0].DelegateID, fenced.grandchildDelegateID)
	}
}

// A transient failure (the target was busy, retirement closed admission)
// clears on its own and never counts toward giving up.
func TestTransientRestoreFailuresDoNotCountTowardGivingUp(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root := fenced.root
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 2
	for range 5 {
		root.countDelegateAttentionRestoreFailure(fenced.grandchildDelegateID, errDelegateTargetBusy)
		root.countDelegateAttentionRestoreFailure(fenced.grandchildDelegateID, ErrRetirementUnavailable)
	}
	c := root.delegateController
	c.mu.Lock()
	count := attentionRestoreFailuresOf(c, fenced.grandchildDelegateID)
	parked := attentionParkedOf(c, fenced.grandchildDelegateID)
	c.mu.Unlock()
	if count != 0 || parked {
		t.Fatalf("after ten transient failures: count=%d parked=%t, want nothing counted", count, parked)
	}
}

// A successful restore ends the run of counted failures.
func TestASuccessfulRestoreResetsTheFailureCount(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root := fenced.root
	c := root.delegateController
	c.recordDelegateAttentionRestoreFailure(fenced.grandchildDelegateID)
	c.recordDelegateAttentionRestoreFailure(fenced.grandchildDelegateID)

	root.drivePendingDelegateAttention()

	c.mu.Lock()
	count := attentionRestoreFailuresOf(c, fenced.grandchildDelegateID)
	c.mu.Unlock()
	if count != 0 {
		t.Fatalf("after a successful restore the failure count is still %d, want it cleared", count)
	}
}

// A delegate that stops owing attention, whether its attention is forgotten
// or replaced wholesale from a transcript fold, leaves no parked state or
// failure count behind to shadow attention owed later.
func TestLeavingThePendingSetClearsParkedAndCountedState(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	for _, id := range []string{"dlg_forgotten", "dlg_replaced"} {
		seedDelegateControllerIdle(t, c, id, "")
		if !c.noteDelegateAttention(id, "delegate:"+id) {
			t.Fatalf("note %s attention", id)
		}
		c.recordDelegateAttentionRestoreFailure(id)
		c.parkDelegateAttention(id)
		c.recordDelegateAttentionRestoreFailure(id)
	}
	c.forgetDelegateAttention("dlg_forgotten", "delegate:dlg_forgotten")
	c.forgetDelegateAttention("dlg_replaced", "delegate:dlg_replaced")
	for _, id := range []string{"dlg_forgotten", "dlg_replaced"} {
		if attentionParkedOf(c, id) {
			t.Errorf("%s still parked after leaving the pending set", id)
		}
		if count := attentionRestoreFailuresOf(c, id); count != 0 {
			t.Errorf("%s still counts %d failures after leaving the pending set", id, count)
		}
	}
}

// A delegate whose transcript is gone has nothing to hand over: the
// attention must not be forgotten as though it had been delivered. Giving up
// parks it and says so.
func TestGivingUpOnAMissingTranscriptParksInsteadOfDropping(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 2
	for _, path := range []string{
		schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID),
		transcriptPath(fixture.stateDir, fenced.grandchildSessionID),
	} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}
	eventsDone := captureSessionEvents(root)

	for range 2 {
		root.drivePendingDelegateAttention()
	}
	stillOwed, parked := fenced.owedAndParked()
	root.Close()
	if !parked || !stillOwed {
		t.Fatalf("after giving up on a missing transcript: parked=%t owed=%t, want the attention kept and the delegate parked", parked, stillOwed)
	}
	undeliverable := 0
	for _, warning := range warningEvents(<-eventsDone) {
		if warning.Code == events.WarningCodeDelegateAttentionUndeliverable {
			undeliverable++
		}
	}
	if undeliverable != 1 {
		t.Fatalf("undeliverable warnings = %d, want one", undeliverable)
	}
}

// Overlapping passes that both give up on the same delegate park it once and
// say so once.
func TestParkingTwiceWarnsOnce(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	path := transcriptPath(fixture.stateDir, fenced.grandchildSessionID)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove grandchild transcript: %v", err)
	}
	eventsDone := captureSessionEvents(root)
	busy := errors.New("load committed delegate session metadata: gone")
	root.giveUpDelegateAttention(fenced.grandchildDelegateID, busy)
	root.giveUpDelegateAttention(fenced.grandchildDelegateID, busy)
	root.Close()
	undeliverable := 0
	for _, warning := range warningEvents(<-eventsDone) {
		if warning.Code == events.WarningCodeDelegateAttentionUndeliverable {
			undeliverable++
		}
	}
	if undeliverable != 1 {
		t.Fatalf("undeliverable warnings = %d, want one for the one park", undeliverable)
	}
}

// A nil error is no failure: it neither counts nor gives up.
func TestANilRestoreErrorIsNotCounted(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root := fenced.root
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 1
	root.countDelegateAttentionRestoreFailure(fenced.grandchildDelegateID, nil)
	c := root.delegateController
	c.mu.Lock()
	count := attentionRestoreFailuresOf(c, fenced.grandchildDelegateID)
	parked := attentionParkedOf(c, fenced.grandchildDelegateID)
	c.mu.Unlock()
	if count != 0 || parked {
		t.Fatalf("after a nil error: count=%d parked=%t, want nothing recorded", count, parked)
	}
}

// A park stops the drive's cold restores; it does not strand attention a
// closed ancestor has fenced off for good. The fenced scan escalates a parked
// delegate too, and reads its transcript strictly: present, the message goes
// to the root and the park ends with the attention; gone, nothing is
// forgotten as never durable, and the delegate stays parked and owed.
func TestAParkedDelegateIsEscalatedStrictlyWhenItsAncestorCloses(t *testing.T) {
	parkedUnderClosedParent := func(t *testing.T) fencedGrandchildAttention {
		t.Helper()
		fenced := newFencedGrandchildAttention(t)
		fenced.root.delegateController.parkDelegateAttention(fenced.grandchildDelegateID)
		fenced.closeParent(t)
		return fenced
	}
	// stableRetry reads the root's stable attention retry: the delay it will
	// wait next and whether it is armed.
	stableRetry := func(fenced fencedGrandchildAttention) (time.Duration, bool) {
		fenced.root.attentionMu.Lock()
		defer fenced.root.attentionMu.Unlock()
		return fenced.root.stableAttentionRetry.Delay(), fenced.root.stableAttentionRetry.Active()
	}
	// makeGrandchildTranscriptUnreadable sets the grandchild transcript aside
	// and puts a directory in its place, which stats fine and fails the read.
	// The returned func puts the transcript back.
	makeGrandchildTranscriptUnreadable := func(t *testing.T, fenced fencedGrandchildAttention) (restore func()) {
		t.Helper()
		grandchildTranscript := transcriptPath(fenced.fixture.stateDir, fenced.grandchildSessionID)
		setAside := grandchildTranscript + ".aside"
		if err := os.Rename(grandchildTranscript, setAside); err != nil {
			t.Fatalf("set the grandchild transcript aside: %v", err)
		}
		if err := os.Mkdir(grandchildTranscript, 0o755); err != nil {
			t.Fatalf("put a directory in place of the grandchild transcript: %v", err)
		}
		return func() {
			t.Helper()
			if err := os.Remove(grandchildTranscript); err != nil {
				t.Fatalf("remove the directory in the transcript's place: %v", err)
			}
			if err := os.Rename(setAside, grandchildTranscript); err != nil {
				t.Fatalf("restore the grandchild transcript: %v", err)
			}
		}
	}

	t.Run("transcript present: handed to the root", func(t *testing.T) {
		fenced := parkedUnderClosedParent(t)

		fenced.root.drivePendingDelegateAttention()

		rootFold, err := attentionfold.Read(transcriptPath(fenced.fixture.stateDir, fenced.fixture.meta.ID), fenced.fixture.meta.ID)
		if err != nil {
			t.Fatalf("read root attention fold: %v", err)
		}
		if got := rootFold.Content[fenced.attentionID].Text(); got != "undelivered grandchild message" {
			t.Fatalf("root attention content = %q, want the parked delegate's message escalated", got)
		}
		if owed, parked := fenced.owedAndParked(); owed || parked {
			t.Fatalf("after escalation: owed=%t parked=%t, want neither", owed, parked)
		}
	})

	// Not parallel: it swaps the default slog handler to capture the
	// escalation's warning, which names the missing transcript.
	t.Run("transcript gone: stays parked and owed, and the retry stands down", func(t *testing.T) {
		var logged bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
		t.Cleanup(func() { slog.SetDefault(previous) })
		fenced := parkedUnderClosedParent(t)
		if err := os.Remove(transcriptPath(fenced.fixture.stateDir, fenced.grandchildSessionID)); err != nil {
			t.Fatalf("remove grandchild transcript: %v", err)
		}

		fenced.root.drivePendingDelegateAttention()

		if owed, parked := fenced.owedAndParked(); !owed || !parked {
			t.Fatalf("after a failed strict escalation: owed=%t parked=%t, want the attention kept and parked", owed, parked)
		}
		// The delegate already said it is undeliverable; its failed
		// escalation must not re-arm the retry, or the drive re-runs it
		// every backoff tick forever.
		if _, retryArmed := stableRetry(fenced); retryArmed {
			t.Fatal("a parked delegate's failed escalation armed the stable attention retry")
		}
		if got := logged.String(); !strings.Contains(got, "delegate attention failed") || !strings.Contains(got, "no such file or directory") {
			t.Fatalf("daemon log = %q, want the escalation's failure naming the missing transcript", got)
		}
	})

	// A failure the retry may outlast keeps the retry, and each failed pass
	// backs it off further, so a persistent failure does not re-run the
	// escalation at the initial delay forever.
	t.Run("transcript unreadable: the retry backs off", func(t *testing.T) {
		t.Parallel()
		fenced := parkedUnderClosedParent(t)
		clk := agenttest.NewFakeClock()
		fenced.root.clock = clk
		makeGrandchildTranscriptUnreadable(t, fenced)

		fenced.root.drivePendingDelegateAttention()
		if _, active := stableRetry(fenced); !active {
			t.Fatal("a parked delegate's escalation failing on an unreadable transcript did not arm the retry")
		}
		clk.Advance(backoff.InitialDelay)
		clk.Drain()
		if delay, _ := stableRetry(fenced); delay != 2*backoff.InitialDelay {
			t.Fatalf("retry delay after one failed pass = %v, want it backed off to %v", delay, 2*backoff.InitialDelay)
		}
	})

	// Once the failing escalation succeeds, its backoff is over: the next,
	// unrelated failure starts again from the initial delay.
	t.Run("transcript readable again: the backoff resets", func(t *testing.T) {
		t.Parallel()
		fenced := parkedUnderClosedParent(t)
		clk := agenttest.NewFakeClock()
		fenced.root.clock = clk
		restoreTranscript := makeGrandchildTranscriptUnreadable(t, fenced)
		fenced.root.drivePendingDelegateAttention()
		clk.Advance(backoff.InitialDelay)
		clk.Drain()
		if backedOff, _ := stableRetry(fenced); backedOff != 2*backoff.InitialDelay {
			t.Fatalf("this test is not in the state it means to be: retry delay after one failed pass = %v, want %v", backedOff, 2*backoff.InitialDelay)
		}
		restoreTranscript()

		fenced.root.drivePendingDelegateAttention()

		if owed, parked := fenced.owedAndParked(); owed || parked {
			t.Fatalf("after escalation: owed=%t parked=%t, want neither", owed, parked)
		}
		if delay, _ := stableRetry(fenced); delay != backoff.InitialDelay {
			t.Fatalf("retry delay after the escalation succeeded = %v, want it reset to %v", delay, backoff.InitialDelay)
		}
	})
}

// A park stops the drive's cold restores of a delegate whose runtime could
// not be restored or handed over. Once the delegate has a live runtime again
// (the user steered it, say), nothing about that failure stands in the way:
// its own runtime can take the owed attention, so the park must not refuse
// the reservation.
func TestAParkedDelegateWithALiveRuntimeCanReserveItsAttention(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parked", "")
	const attentionID = "delegate:owed-before-the-park"
	if !c.noteDelegateAttention("dlg_parked", attentionID) {
		t.Fatal("note attention")
	}
	c.parkDelegateAttention("dlg_parked")
	runtime := &Session{}
	c.mu.Lock()
	c.live["dlg_parked"] = &delegateLiveState{runtime: runtime}
	c.mu.Unlock()

	if _, err := c.ReserveAttention(runtime, attentionID); err != nil {
		t.Fatalf("ReserveAttention for a parked delegate that is resident again = %v, want the reservation", err)
	}
}

// A parked delegate that nothing fences is not the cold-restore drive's
// work, so it neither reads as runnable nor wakes the drive.
func TestAParkedUnfencedDelegateIsNotRunnable(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parked", "")
	if !c.noteDelegateAttention("dlg_parked", "delegate:dlg_parked") {
		t.Fatal("note attention")
	}
	if !c.hasRunnableDelegateAttention() {
		t.Fatal("this test is not in the state it means to be: the unparked delegate is not runnable")
	}
	c.parkDelegateAttention("dlg_parked")
	if c.hasRunnableDelegateAttention() {
		t.Fatal("a parked, unfenced delegate reads as runnable")
	}
}

// Only a missing transcript lets a parked delegate's failed escalation stand
// down: nothing can bring that transcript back. Any other failure (appending
// the hand-over to the root, resolving the source) may clear, so it keeps
// the retry.
func TestOnlyAMissingTranscriptStandsAParkedEscalationDown(t *testing.T) {
	t.Parallel()
	missing := fmt.Errorf("%w: %w", errDelegateAttentionSourceMissing, os.ErrNotExist)
	if !parkedEscalationStandsDown(missing) {
		t.Errorf("a missing transcript (%v) kept the retry", missing)
	}
	for _, err := range []error{
		errors.New("append delegate attention to root: disk full"),
		// Only the source transcript's absence stands down: a missing file
		// anywhere else in the hand-over is not the delegate's transcript.
		fmt.Errorf("append delegate attention to root: %w", os.ErrNotExist),
		fmt.Errorf("resolve delegate attention: %w", errDelegateTargetBusy),
	} {
		if parkedEscalationStandsDown(err) {
			t.Errorf("a transient hand-over failure (%v) stood the retry down", err)
		}
	}
}

// A successful escalation ends its backoff even while a retry for other work
// is armed. The reset leaves that retry armed, and the retry's fire backs off
// from the reset delay, not from the delay it was armed with.
func TestABackoffResetHoldsAcrossAnArmedRetry(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root, controller := quietHubTestSession(t, clk)
	seedDelegateControllerIdle(t, controller, "dlg_pending", "")
	if !controller.noteDelegateAttention("dlg_pending", "delegate:dlg_pending") {
		t.Fatal("note attention")
	}
	if !controller.hasPendingDelegateAttention() {
		t.Fatal("this test is not in the state it means to be: no attention is pending")
	}
	const staleDelay = 2 * time.Second
	root.scheduleDelegateAttentionRetry()
	root.attentionMu.Lock()
	delay := root.stableAttentionRetry.Delay()
	root.attentionMu.Unlock()
	// Firings that keep finding the attention pending back the rail off to
	// staleDelay and leave the retry armed at it.
	for delay < staleDelay {
		clk.Advance(delay)
		clk.Drain()
		root.attentionMu.Lock()
		delay = root.stableAttentionRetry.Delay()
		root.attentionMu.Unlock()
	}

	root.resetDelegateAttentionRetryDelay()

	root.attentionMu.Lock()
	active := root.stableAttentionRetry.Active()
	root.attentionMu.Unlock()
	if !active {
		t.Fatal("after the reset: the retry armed before it must stay armed")
	}
	clk.Advance(staleDelay)
	clk.Drain()
	root.attentionMu.Lock()
	delay = root.stableAttentionRetry.Delay()
	root.attentionMu.Unlock()
	if delay != 2*backoff.InitialDelay {
		t.Fatalf("retry delay after the armed retry fired = %v, want %v backed off from the reset delay", delay, 2*backoff.InitialDelay)
	}
}

// Attention a helper owes waits for the person who stopped the session: its
// retry does not wake the session as long as the hold stands, and does again
// once it is gone.
func TestAStoppedSessionIsNotWokenForAHelpersAttention(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root, controller := quietHubTestSession(t, clk)
	seedDelegateControllerIdle(t, controller, "dlg_pending", "")
	if !controller.noteDelegateAttention("dlg_pending", "delegate:dlg_pending") {
		t.Fatal("note attention")
	}
	store, err := newClientMutationStore(root.stateDir, root.id)
	if err != nil {
		t.Fatal(err)
	}
	root.clientMutations = store
	var wakes atomic.Int64
	root.SetNotifyFunc(func() { wakes.Add(1) })
	hold := func(held bool) {
		t.Helper()
		if err := root.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			snapshot.QueueHeld = held
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	wakesWithinAMinute := func() int64 {
		before := wakes.Load()
		for range 60 {
			clk.Advance(time.Second)
			clk.Drain()
		}
		return wakes.Load() - before
	}

	root.scheduleDelegateAttentionRetry()
	if wakesWithinAMinute() == 0 {
		t.Fatal("this test is not in the state it means to be: the retry wakes nobody")
	}
	hold(true)
	if got := wakesWithinAMinute(); got != 0 {
		t.Errorf("the stopped session was woken %d times in a minute", got)
	}
	hold(false)
	if wakesWithinAMinute() == 0 {
		t.Error("the released session is not woken for the attention it still owes")
	}
}

// A generation started for attention whose launch fails while the journal
// refuses its end is settled once the journal takes writes again. The attention
// it was started for is still queued and gets the next generation.
func TestDelegateAttentionLaunchFailureSettlesOnceTheJournalTakesIt(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	clk := agenttest.NewFakeClock()
	root := restoreSupervisionRoot(t, fixture, clk)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	c := root.delegateController

	// The delegate's lane is gone once its generation is committed, so the
	// launch does not revalidate it.
	setLane := func(isolation, dir string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		descriptor := &c.durable[fixture.delegateID].Descriptor
		descriptor.Isolation, descriptor.WorkingDir = isolation, dir
	}
	missing := filepath.Join(t.TempDir(), "gone")
	var laneGone atomic.Bool
	laneGone.Store(true)
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) {
			if laneGone.Load() {
				setLane("worktree", missing)
			}
		}
	})
	finishes := func() []delegatestore.RunFinished {
		t.Helper()
		events, err := delegatestore.ReadEvents(delegateResourceStorePath(root.stateDir, root.id))
		if err != nil {
			t.Fatalf("read delegate journal: %v", err)
		}
		var finishes []delegatestore.RunFinished
		for _, event := range events {
			if event.RunFinished != nil {
				finishes = append(finishes, *event.RunFinished)
			}
		}
		return finishes
	}
	before := len(finishes())
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateRunFinished)

	armStableSupervisionAttention(t, sub, "attention:launch", "inspect once launched")
	testwait.Until(t, "the refused end of the failed launch", func() bool {
		return c.finalizationRecoveryHolds(fixture.delegateID)
	})
	open := delegateAggregateSnapshot(t, c, fixture.delegateID)
	for range 3 {
		clk.Advance(backoff.MaxDelay)
		clk.Drain()
	}
	if got := finishes(); len(got) != before {
		t.Fatalf("finishes while the journal refuses = %#v, want none for the failed launch", got[before:])
	}

	laneGone.Store(false)
	setLane("", fixture.workspace)
	heal()
	testwait.Until(t, "the finishes of the failed launch and of the attention", func() bool {
		if !delegateAggregateSnapshot(t, c, fixture.delegateID).CurrentRunOpen || c.finalizationRecoveryHolds(fixture.delegateID) {
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
		}
		return len(finishes()) >= before+2
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	got := finishes()[before:]
	if len(got) != 2 || got[0].Generation != open.Generation || got[0].Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("finishes = %#v, want generation %d failed once, then the attention's own", got, open.Generation)
	}
	if got[1].Generation != open.Generation+1 || got[1].Disposition != delegatestore.DispositionCompletedNoAction {
		t.Fatalf("attention finish = %#v, want the next generation's private no-action", got[1])
	}
	if pending, err := sub.sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending attention = %v, %v; want it presented", pending, err)
	}
}

// A delivery committed to a non-root receiver wakes the receiver in its own
// right AND arms the root's paced attention retry (#6330): the receiver's own
// wake cannot start its consumption generation — that drive is gated to the
// root — so the delivery must leave a durable root-side retry obligation, not
// just the one-shot poke. The receiver here cannot arm (its controller
// identity is incomplete, as after a partial restore), which is exactly the
// case whose one-shot wake used to strand a parked lane whenever the root's
// single pass was refused.
func TestDelegateAttentionDeliveryArmsTheRootRetryForANonRootReceiver(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	client := llm.NewClient()
	root, err := NewSession(client, testOpenAICompatProfile("delivery-retry-root", "root-model", 0), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	root.delegateController = c
	c.mu.Lock()
	c.rootRuntime = root
	c.mu.Unlock()
	t.Cleanup(func() {
		root.resetDelegateAttentionRetry()
		root.Close()
	})
	// A receiver with no controller identity: the arm refuses, and the
	// committed delivery's own wake must still reach it exactly once.
	var notifies atomic.Int32
	receiver := &Session{id: "lane-receiver", delegateController: c, notifyFunc: func() { notifies.Add(1) }}
	t.Cleanup(func() {
		// The refused arm left its paced re-arm behind on a receiver with no
		// runtime; retire the episode so the retry stops with the test.
		receiver.attentionMu.Lock()
		receiver.delegateAttentionArmIDs = nil
		receiver.resetDelegateAttentionArmRetryLocked()
		receiver.attentionMu.Unlock()
	})
	attentionID := delegateAttentionID(delegatetree.DeliveryID("dlg_lane", 1))
	if err := c.wakeDeliveryReceiverAt(receiver, []string{attentionID}); err != nil {
		t.Fatalf("wake the non-root receiver: %v", err)
	}
	if got := notifies.Load(); got != 1 {
		t.Fatalf("receiver wake count = %d, want 1: the committed delivery wakes the receiver in its own right", got)
	}
	root.attentionMu.Lock()
	armed := root.stableAttentionRetry.Active()
	root.attentionMu.Unlock()
	if !armed {
		t.Fatal("the delivery left the root's attention retry unarmed: a refused or lost wake now strands the lane with no durable retry")
	}
}

// The attention drive and a delegate send both refuse to start a generation on
// a child that is not quiescent. delegate_send asks subagent.startBlockedLocked
// (subagents.go); driveDelegateAttention used to list the same four flags
// inline, so the two busy lists could drift and one path would let a run start
// on a state the other refused. The drive also has attention-only extras
// (closed, fatalRunGated, the committed-send claim) layered on top, and it used
// to copy the drive-guard release that delegate_send already owns as
// releaseDriveGuard.
//
// This is a structural invariant, like the emit-lock guards in
// session_emit_lock_guard_test.go: no behavioral test distinguishes the shared
// predicate from an inline copy that happens to match today, so the drift
// prevention has to be pinned in the source.
func TestDriveDelegateAttentionSharesBusyPredicateAndRelease(t *testing.T) {
	t.Parallel()
	files := agentSourceFiles(t)
	attention := methodDecl(t, files, "Session", "driveDelegateAttention")

	blocked := assignedExpr(attention, "blocked")
	if blocked == nil {
		t.Fatal("driveDelegateAttention no longer assigns a `blocked` guard expression: the busy predicate can no longer be checked")
	}
	used := selectorNames(blocked)
	if !used["startBlockedLocked"] {
		t.Error("driveDelegateAttention's busy guard no longer routes through subagent.startBlockedLocked: " +
			"the attention and send busy lists can drift again")
	}
	for _, flag := range []string{"running", "driving", "finalizing", "disposeGated"} {
		if used[flag] {
			t.Errorf("driveDelegateAttention's busy guard inlines the shared flag %q instead of deferring to startBlockedLocked", flag)
		}
	}
	for _, extra := range []string{"closed", "fatalRunGated", "childCommittedSendStart"} {
		if !used[extra] {
			t.Errorf("driveDelegateAttention's busy guard no longer layers the attention-only %q on top of startBlockedLocked", extra)
		}
	}
	if !callsIdent(attention, "releaseDriveGuard") {
		t.Error("driveDelegateAttention no longer releases its drive guard through releaseDriveGuard: " +
			"the two release copies can drift")
	}
}

// assignedExpr returns the single-expression RHS of the top-level `name := expr`
// assignment in fn, or nil when there is none.
func assignedExpr(fn *ast.FuncDecl, name string) ast.Expr {
	var found ast.Expr
	ast.Inspect(fn, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		ident, ok := assign.Lhs[0].(*ast.Ident)
		if !ok || ident.Name != name {
			return true
		}
		found = assign.Rhs[0]
		return false
	})
	return found
}

// selectorNames returns every selector field name appearing in expr, e.g.
// `sub.closed` contributes "closed".
func selectorNames(expr ast.Expr) map[string]bool {
	names := make(map[string]bool)
	ast.Inspect(expr, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			names[sel.Sel.Name] = true
		}
		return true
	})
	return names
}

// callsIdent reports whether fn calls the named package-level function, i.e. a
// call whose callee is the bare identifier `name` rather than a method selector.
func callsIdent(fn *ast.FuncDecl, name string) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == name {
			found = true
			return false
		}
		return true
	})
	return found
}

func delegateAttentionWarningMessages(t *testing.T, captured []events.SessionEvent) []string {
	t.Helper()
	var messages []string
	for _, warning := range warningEvents(captured) {
		if warning.Code == events.WarningCodeDelegateAttentionRestore {
			messages = append(messages, warning.Message)
		}
	}
	return messages
}

// A cold delegate whose attention can't be restored is retried with backoff
// (up to every 5s) for as long as the attention is owed. One warning per
// attempt flooded the transcript with the same bare "restore delegate
// attention" line, and the line never said why. The session now warns once
// per failure episode, with the error in the message and its own code (so
// clients show it only at Full): again when the error changes, and again
// when the restore fails after having succeeded. Each warning also goes to
// the daemon log with the delegate and the full error, so the cause is
// recoverable where the transcript hides it.
//
// Not parallel: it swaps the process's default slog handler to read the log.
func TestDelegateAttentionRestoreWarnsOncePerFailureEpisode(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	client := llm.NewClient()
	profile := testOpenAICompatProfile("restore-warning", "warning-model", 0)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	busy := errors.New("delegate runtime is busy")
	gone := errors.New("delegate transcript is missing")
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", busy)
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", busy)
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d2", busy)
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", gone)
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", gone)
	sess.delegateAttentionWarningResolved(delegateAttentionRestoreLabel, "d1")
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", gone)
	sess.Close()

	messages := delegateAttentionWarningMessages(t, <-eventsDone)
	want := []string{
		"restore delegate attention: delegate runtime is busy",
		"restore delegate attention: delegate runtime is busy",
		"restore delegate attention: delegate transcript is missing",
		"restore delegate attention: delegate transcript is missing",
	}
	if !slices.Equal(messages, want) {
		t.Fatalf("warned %q, want %q: once per delegate's failure episode, again when its error changes or it fails after a restore", messages, want)
	}

	var logLines []string
	for line := range strings.SplitSeq(logged.String(), "\n") {
		if strings.Contains(line, "delegate attention failed") {
			logLines = append(logLines, line)
		}
	}
	wantLogged := []string{"delegate=d1 error=\"delegate runtime is busy\"", "delegate=d2 error=\"delegate runtime is busy\"", "delegate=d1 error=\"delegate transcript is missing\"", "delegate=d1 error=\"delegate transcript is missing\""}
	if len(logLines) != len(wantLogged) {
		t.Fatalf("daemon log lines = %q, want one per warning: %q", logLines, wantLogged)
	}
	for i, want := range wantLogged {
		if !strings.Contains(logLines[i], want) || !strings.Contains(logLines[i], "level=WARN") || !strings.Contains(logLines[i], "action=\"restore delegate attention\"") {
			t.Fatalf("daemon log line %d = %q, want a restore WARN naming %s", i, logLines[i], want)
		}
	}
}

// The message carries the error's first line, at most 512 bytes of it, so
// one pathological error can't fill the transcript; the daemon log keeps the
// whole error. Not parallel: it swaps the default slog handler.
func TestDelegateAttentionWarningBoundsItsErrorText(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	sess, err := NewSession(llm.NewClient(), testOpenAICompatProfile("bound-warning", "warning-model", 0),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	long := strings.Repeat("é", 400) // 800 bytes, two per rune
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", errors.New(long+"\nsecond line"))
	sess.Close()

	messages := delegateAttentionWarningMessages(t, <-eventsDone)
	if len(messages) != 1 {
		t.Fatalf("warnings = %q, want one", messages)
	}
	cause, _ := strings.CutPrefix(messages[0], "restore delegate attention: ")
	if cause != strings.Repeat("é", 256) {
		t.Fatalf("message cause = %d bytes %q..., want the first line cut to 512 bytes on a rune boundary", len(cause), cause[:min(len(cause), 20)])
	}
	if !strings.Contains(logged.String(), "second line") {
		t.Fatalf("daemon log = %q, want the whole error", logged.String())
	}
}

// A delegate's episode ends when its attention leaves the pending set
// (delivered, retired, escalated or fenced), not only on a successful
// restore: attention owed again later with the same error is news again.
func TestDelegateAttentionWarningEpisodeEndsWhenTheAttentionIsNoLongerOwed(t *testing.T) {
	t.Parallel()
	sess, err := NewSession(llm.NewClient(), testOpenAICompatProfile("episode-warning", "warning-model", 0),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, controller, "d1", "")
	controller.seedAttentionRowForTest("d1", "a1", true)
	sess.delegateController = controller
	busy := errors.New("delegate runtime is busy")

	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", busy)
	sess.forgetSettledDelegateAttentionWarnings()
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", busy) // still owed: same episode
	controller.forgetDelegateAttention("d1", "a1")
	sess.forgetSettledDelegateAttentionWarnings()
	controller.forgetDelegateAttention("d1", "a1")
	controller.seedAttentionRowForTest("d1", "a2", true)
	sess.warnDelegateAttentionFailed(delegateAttentionRestoreLabel, "d1", busy) // owed again: a new episode
	sess.delegateController = nil
	sess.Close()

	want := []string{"restore delegate attention: delegate runtime is busy", "restore delegate attention: delegate runtime is busy"}
	if messages := delegateAttentionWarningMessages(t, <-eventsDone); !slices.Equal(messages, want) {
		t.Fatalf("warned %q, want %q: once, then again once the attention was owed anew", messages, want)
	}
}

// Escalating fenced attention to the root runs from the same retry loop, so
// a failing escalation flooded the same way: it warns once per delegate's
// episode too, with its cause and the same code.
func TestFailedEscalationOfFencedAttentionWarnsOncePerEpisode(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	fenced.closeParent(t)
	// The grandchild's transcript turns into a directory, so every
	// escalation attempt fails to read the attention it owes.
	path := transcriptPath(fixture.stateDir, fenced.grandchildSessionID)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove grandchild transcript: %v", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("replace grandchild transcript with a directory: %v", err)
	}
	eventsDone := captureSessionEvents(root)

	root.drivePendingDelegateAttention()
	root.drivePendingDelegateAttention()
	root.drivePendingDelegateAttention()
	root.Close()

	messages := delegateAttentionWarningMessages(t, <-eventsDone)
	if len(messages) != 1 || !strings.HasPrefix(messages[0], "escalate unreachable delegate attention: ") {
		t.Fatalf("escalation warnings = %q, want one naming its cause", messages)
	}
}

// The refusal warning is durable and names the predicate that held the wake
// (#6330): a seeded lane — its generation finished durably while the live
// binding stayed latched, a report delivery owed — is refused by the binding
// guard, and the root's attention drive pass must say so on the warning's
// structured field, not silently. Before the fix no warning existed at all:
// the drive skipped what it could not start and a stranded lane was
// indistinguishable from a quiet one. Seeding the state directly, rather than
// racing a live drain for the hold window, keeps the pinned shape
// deterministic. "binding" is the wire token the predicate field carries
// (events.WarningData.RefusedPredicate), so it is asserted as a literal.
func TestDelegateAttentionDriveRefusalNamesTheHoldingPredicate(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	seedDelegateControllerRunning(t, c, "dlg_lane", "")
	// Finish the generation durably but leave the live binding latched: the
	// strand shape — the lane owes a delivery, nothing may start for it, and
	// no runtime is presenting the row.
	c.mu.Lock()
	_, err := c.appendLocked(delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: "dlg_lane", generation: 1}),
		delegatestore.OutcomeCancelled, delegatestore.DispositionTerminalError, "seeded finish",
		time.Unix(20, 0).UTC(), delegatetree.DeliveryID("dlg_lane", 1),
		&delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"seeded terminal error"`)},
	))
	if err == nil {
		c.noteDelegateAttentionLockedForTest("dlg_lane", delegateAttentionID(delegatetree.DeliveryID("dlg_lane", 2)))
	}
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed the lane's finished generation: %v", err)
	}
	client := llm.NewClient()
	root, err := NewSession(client, testOpenAICompatProfile("refusal-drive-root", "root-model", 0), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	root.delegateController = c
	c.mu.Lock()
	c.rootRuntime = root
	c.mu.Unlock()
	t.Cleanup(root.Close)
	eventsDone := captureSessionEvents(root)
	// Two passes sample the same refused lane: the episode warns exactly once.
	root.drivePendingDelegateAttention()
	root.drivePendingDelegateAttention()
	// The latched binding is the stranded state under test; release it before
	// the root closes so the tree's shutdown drain does not wait out a zombie
	// generation the test deliberately left behind.
	c.mu.Lock()
	delete(c.live, "dlg_lane")
	c.mu.Unlock()
	root.Close()
	var refusals []events.WarningData
	for _, warning := range warningEvents(<-eventsDone) {
		if warning.Code == events.WarningCodeDelegateAttentionDriveRefused {
			refusals = append(refusals, warning)
		}
	}
	if len(refusals) != 1 {
		t.Fatalf("refusal warnings = %d, want exactly one across two drive passes: %+v", len(refusals), refusals)
	}
	if refusals[0].DelegateID != "dlg_lane" {
		t.Fatalf("refusal warning named delegate %q, want dlg_lane", refusals[0].DelegateID)
	}
	if refusals[0].RefusedPredicate != "binding" {
		t.Fatalf("refusal predicate = %q, want the binding token", refusals[0].RefusedPredicate)
	}
}

// TestResolvingAttentionUpdatesQueueAndProjectionAtomically pins the Slice 1
// invariant that removes the Round-5/Round-6 split-state Catch-22: the durable
// queue row and the NeedsAttention projection move in the same Apply, so no
// later clear pass can observe a resolved row whose wake eligibility still
// stands, or a cleared flag whose row still owes a wake.
func TestResolvingAttentionUpdatesQueueAndProjectionAtomically(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_atomic")
	c.seedAttentionRowForTest("dlg_atomic", "att_atomic", true)

	c.mu.Lock()
	before := c.durable["dlg_atomic"]
	if len(before.PendingAttention) != 1 || !before.NeedsAttention {
		c.mu.Unlock()
		t.Fatalf("seeded state = rows %v needs %v, want one owed row raising attention", before.PendingAttention, before.NeedsAttention)
	}
	c.mu.Unlock()

	// The resolution is one journaled event, applied by the store's single
	// Apply boundary. Nothing between the two reads can run a separate clear.
	if err := c.appendAttentionResolvedLocked("dlg_atomic", map[string]struct{}{"att_atomic": {}}, false); err != nil {
		t.Fatalf("resolve attention: %v", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	after := c.durable["dlg_atomic"]
	if len(after.PendingAttention) != 0 {
		t.Fatalf("resolved row still queued: %v", after.PendingAttention)
	}
	if after.NeedsAttention {
		t.Fatal("resolved row still raises NeedsAttention: a separate clear pass would be needed")
	}
	if len(c.delegateAttentionWakeIDsLocked("dlg_atomic")) != 0 {
		t.Fatal("resolved row still reports a wake: the Catch-22 window is reachable")
	}
	// Replaying the same journal must reach the same single-authority state.
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("load journal: %v", err)
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("fold journal: %v", err)
	}
	replayed := state["dlg_atomic"]
	if replayed == nil {
		t.Fatal("replayed state lost the delegate")
	}
	if len(replayed.PendingAttention) != 0 || replayed.NeedsAttention {
		t.Fatalf("replayed state = rows %v needs %v, want resolved in one fold", replayed.PendingAttention, replayed.NeedsAttention)
	}
}

// TestDeliveryAckClearsParkedOwnerRetryState pins the ack half of the queue's
// retry bookkeeping: a newly delivered report is new evidence, so the owner's
// parked flag and counted cold-restore failures must not outlive it. Without
// the reset, a cold receiver acknowledged after an earlier park would keep
// skipping its own fresh row.
func TestDeliveryAckClearsParkedOwnerRetryState(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_owner")
	seedDelegateControllerIdle(t, c, "dlg_target", "dlg_owner")
	seedDelegateControllerDelivery(t, c, "dlg_target")

	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	if aggregate == nil || len(aggregate.PendingDeliveries) == 0 {
		c.mu.Unlock()
		t.Fatal("fixture seeded no pending delivery for dlg_target")
	}
	deliveryID := aggregate.PendingDeliveries[0].DeliveryID
	c.nextToken++
	token := delegateDeliveryToken{processID: c.nextToken, deliveryID: deliveryID}
	c.deliveries[token.processID] = &delegateDeliveryAdmission{
		token:      token,
		delegateID: "dlg_target",
		ownerID:    "dlg_owner",
		claim:      delegateDeliveryClaimToken{processID: token.processID, deliveryID: deliveryID},
	}
	state := c.attentionStateLocked("dlg_owner")
	state.parked = true
	state.restoreFailures = 3
	c.mu.Unlock()

	if _, err := c.CompleteDelivery(token, true); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	state = c.attention["dlg_owner"]
	if state == nil {
		t.Fatal("delivery ack dropped the owner's attention bookkeeping instead of resetting it")
	}
	if state.parked || state.restoreFailures != 0 {
		t.Fatalf("owner attention state after ack = parked:%t failures:%d, want false/0", state.parked, state.restoreFailures)
	}
	owner := c.durable["dlg_owner"]
	if owner == nil || !owner.NeedsAttention || len(owner.PendingAttention) != 1 || !owner.PendingAttention[0].Committed {
		t.Fatalf("owner projection after ack = %+v, want one committed row raising attention", owner)
	}
	if owner.PendingAttention[0].AttentionID != delegateAttentionID(token.deliveryID) {
		t.Fatalf("queued attention id = %q, want the acknowledged delivery's", owner.PendingAttention[0].AttentionID)
	}
	if got := c.durable["dlg_target"]; got == nil || len(got.PendingDeliveries) != 0 {
		t.Fatalf("target pending deliveries after ack = %+v, want none", got)
	}
	if got := c.durable["dlg_owner"]; got == nil || got.Phase != delegatestore.PhaseIdle {
		t.Fatalf("owner phase after ack = %+v, want idle", got)
	}
}

// reconcileDelegateAttentionFromTranscriptsPreserving is the bootstrap boundary that
// rebuilds owed attention from transcripts. A delegate that no longer owes
// attention must leave the drive's line entirely: its per-delegate attention
// state — wake IDs, restore failures, park and drive turn — goes with it, so a
// reconcile cannot strand a turn, a park or a failure count for a delegate that
// owes nothing.
func TestReconcileDelegateAttentionDropsStateForDelegatesThatOweNothing(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.mu.Lock()
	c.attention = map[string]*delegateAttentionState{
		"dlg_stale": {driveTurn: 7, parked: true, restoreFailures: 3},
	}
	c.mu.Unlock()
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if state := c.attention["dlg_stale"]; state != nil {
		t.Fatalf("a delegate that owes no attention kept attention state: rows=%v failures=%d parked=%v turn=%d",
			c.durable["dlg_stale"].PendingAttention, state.restoreFailures, state.parked, state.driveTurn)
	}
}

// A delegate that still owes attention keeps its other per-delegate state
// across the reconcile rebuild: the drive's turn survives, so a repeated
// reconcile does not reset every delegate to equal priority.
func TestReconcileDelegateAttentionPreservesStateForDelegatesThatStillOwe(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_owed")
	const attentionID = "delegate:still-owed"
	turn := schema.NewTurn(schema.TurnSteering, llm.User("still owed"))
	turn.AttentionID = attentionID
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_owed"}, turn)
	c.mu.Lock()
	c.attentionStateLocked("dlg_owed").driveTurn = 7
	c.mu.Unlock()
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.attention["dlg_owed"]
	if state == nil {
		t.Fatalf("reconcile dropped a delegate that still owes attention")
	}
	if state.driveTurn != 7 {
		t.Fatalf("reconcile reset the drive turn of a still-owed delegate: got %d, want 7", state.driveTurn)
	}
	if got := c.delegateAttentionWakeIDsLocked("dlg_owed"); len(got) == 0 {
		t.Fatalf("reconcile did not rebuild the owed attention id: %v", got)
	} else if _, owed := got[attentionID]; !owed {
		t.Fatalf("reconcile did not rebuild the owed attention id: %v", got)
	}
}

// The bootstrap rebuilds a pre-queue journal from the transcript, and a child
// delegate's transcript keeps a presented report's message after the journal
// resolved it. Backfilling that id would present a settled report a second time
// on every restart, so only an id the journal never resolved is a pre-upgrade
// row.
func TestReconcileDelegateAttentionBackfillsOnlyUnjournaledRows(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_owed")
	const (
		presentedID = "delegate:presented"
		legacyID    = "delegate:legacy-pending"
	)
	var turns []schema.Turn
	for _, attentionID := range []string{presentedID, legacyID} {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(attentionID))
		turn.AttentionID = attentionID
		turns = append(turns, turn)
	}
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_owed"}, turns...)
	// The journal knows the presented row and that it settled; the legacy row was
	// never journaled at all (a pre-queue journal).
	c.mu.Lock()
	if _, err := c.appendLocked(
		attentionQueuedEvent("dlg_owed", presentedID, true),
		attentionResolvedEvent("dlg_owed", presentedID),
	); err != nil {
		c.mu.Unlock()
		t.Fatalf("seed journal: %v", err)
	}
	c.mu.Unlock()

	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable["dlg_owed"]
	if _, ok := aggregate.ResolvedAttention[presentedID]; !ok {
		t.Fatalf("resolved set = %v, want the presented id to stay resolved", aggregate.ResolvedAttention)
	}
	got := make(map[string]struct{}, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		got[row.AttentionID] = struct{}{}
	}
	if _, requeued := got[presentedID]; requeued {
		t.Fatalf("bootstrap requeued a journal-resolved row: %v", aggregate.PendingAttention)
	}
	if _, ok := got[legacyID]; !ok {
		t.Fatalf("bootstrap dropped a genuinely unjournaled legacy row: %v", aggregate.PendingAttention)
	}
	if !aggregate.NeedsAttention {
		t.Fatal("the backfilled legacy row raised no NeedsAttention")
	}
}

// Closing a delegate tree collects evidence once per reconcile step, and a
// settled child's transcript does not change between steps, so it is decoded
// once. A transcript that does change is read again, and a receiver whose
// transcript does not exist owes nothing.
func TestReconcileEvidenceDecodesAnUnchangedChildTranscriptOnce(t *testing.T) {
	stateDir := t.TempDir()
	const childID = "child-evidence"
	path := transcriptPath(stateDir, childID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: childID, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	owe := func(id string) {
		t.Helper()
		turn := schema.NewTurn(schema.TurnSteering, llm.User("owed "+id))
		turn.AttentionID = id
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatal(err)
		}
	}
	owe("attention_1")

	compute, reads := attentionReader, 0
	attentionReader = func(history transcript.History, path, sessionID string) (attentionfold.Fold, int64, error) {
		reads++
		return compute(history, path, sessionID)
	}
	t.Cleanup(func() { attentionReader = compute })
	collect := func() map[string][]string {
		t.Helper()
		evidence, err := collectDelegateReconcileEvidence(stateDir, delegateReconcileRequirements{AttentionTranscripts: map[string]string{
			"dlg_child":   bucketref.RefFor("", childID),
			"dlg_missing": bucketref.RefFor("", "child-missing"),
		}})
		if err != nil {
			t.Fatal(err)
		}
		return evidence.Attention
	}

	for range 3 {
		if got := collect(); !slices.Equal(got["dlg_child"], []string{"attention_1"}) || len(got["dlg_missing"]) != 0 {
			t.Fatalf("attention evidence = %v", got)
		}
	}
	if reads != 1 {
		t.Errorf("three passes over an unchanged transcript decoded it %d times, want 1", reads)
	}
	owe("attention_2")
	if got := collect(); !slices.Equal(got["dlg_child"], []string{"attention_1", "attention_2"}) {
		t.Errorf("attention evidence after an append = %v", got)
	}
}

func TestArmDelegateAttention_IncompleteIdentity(t *testing.T) {
	t.Parallel()
	for name, s := range map[string]*Session{"nil_session": nil, "empty_id": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := s.armDelegateAttention(""); err == nil || err.Error() != "delegate attention wake identity is incomplete" {
				t.Fatalf("%s: %v", name, err)
			}
		})
	}
}

// TestCovIsRootDelegateAttentionReceiver_RootRuntime covers the root path.
func TestCovIsRootDelegateAttentionReceiver_RootRuntime(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.delegateController = &delegateTreeController{rootRuntime: s}
	if !s.isRootDelegateAttentionReceiver() {
		t.Fatal("root runtime should return true")
	}
}

func TestDelegateControllerSteerPersistsBeforeAcknowledgement(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	fs := &delegateSteerBarrierFS{Fs: afero.NewMemMapFs()}
	runtime := attachDelegateSteerRuntime(t, c, "dlg_target", fs)
	fs.controller = c
	fs.syncEntered = make(chan struct{})
	fs.allowSync = make(chan struct{})
	fs.blockSync = true

	result := make(chan error, 1)
	go func() {
		_, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "persist me")
		result <- err
	}()
	select {
	case <-fs.syncEntered:
	case err := <-result:
		t.Fatalf("Steer returned without reaching transcript fsync: %v", err)
	}
	select {
	case err := <-result:
		t.Fatalf("Steer returned before transcript fsync: %v", err)
	default:
	}
	close(fs.allowSync)
	if err := <-result; err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if !fs.controllerWasUnlocked {
		t.Fatal("controller mutex was held at the transcript durability boundary")
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if len(runtime.history) != 1 || runtime.history[0].Message.Text() != parentMessageAttribution+"persist me" || runtime.history[0].StableTurnID == "" {
		t.Fatalf("durable steering history = %#v", runtime.history)
	}
}

func TestDelegateControllerSteerAppendFailureIsNotAccepted(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	runtime := attachDelegateSteerRuntime(t, c, "dlg_target", fs)
	fs.fail = true

	plans, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "must fail")
	if !errors.Is(err, errInjectedTranscriptWrite) {
		t.Fatalf("Steer error = %v, want injected transcript failure", err)
	}
	if len(plans.updates) != 0 || len(plans.deliveries) != 0 {
		t.Fatalf("failed Steer published plans: %#v", plans)
	}
	c.mu.Lock()
	if got := c.live["dlg_target"].pendingSteers; len(got) != 0 {
		c.mu.Unlock()
		t.Fatalf("failed Steer was accepted: %#v", got)
	}
	c.mu.Unlock()
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if len(runtime.history) != 0 {
		t.Fatalf("failed Steer entered history: %#v", runtime.history)
	}
}

func TestDelegateControllerSteerUpdatesActivityWithoutStateRevision(t *testing.T) {
	c, runtime := newControllerWithSteerRuntime(t)
	before := c.Snapshot().rows[0]

	plans, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "activity")
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if len(plans.updates) != 1 {
		t.Fatalf("Steer update count = %d, want 1", len(plans.updates))
	}
	after := plans.updates[0].rows[0]
	runtime.mu.Lock()
	entryAt := runtime.history[0].Timestamp
	runtime.mu.Unlock()
	if after.revision != before.revision {
		t.Fatalf("Steer revision = %d, want unchanged %d", after.revision, before.revision)
	}
	if !after.latestActivityAt.Equal(entryAt) || !after.latestActivityAt.After(before.latestActivityAt) {
		t.Fatalf("Steer activity = %s, entry=%s before=%s", after.latestActivityAt, entryAt, before.latestActivityAt)
	}
}

// TestLiveGenerationOwesSteering covers liveGenerationOwesSteering: returns true when any pending steer
// does not carry across generation.
func TestLiveGenerationOwesSteering(t *testing.T) {
	t.Parallel()
	// No pending steers -> false.
	live := &delegateLiveState{}
	if liveGenerationOwesSteering(live) {
		t.Fatal("no pending steers should return false")
	}
	// All steers carry across generation -> false.
	live.pendingSteers = []delegateSteeringAdmission{
		{entryID: "e1", carriesAcrossGeneration: true},
		{entryID: "e2", carriesAcrossGeneration: true},
	}
	if liveGenerationOwesSteering(live) {
		t.Fatal("all carriesAcrossGeneration should return false")
	}
	// At least one steer does NOT carry across generation -> true.
	live.pendingSteers = []delegateSteeringAdmission{
		{entryID: "e1", carriesAcrossGeneration: true},
		{entryID: "e2", carriesAcrossGeneration: false},
	}
	if !liveGenerationOwesSteering(live) {
		t.Fatal("one non-carrying steer should return true")
	}
	// Single non-carrying steer -> true.
	live.pendingSteers = []delegateSteeringAdmission{
		{entryID: "e1", carriesAcrossGeneration: false},
	}
	if !liveGenerationOwesSteering(live) {
		t.Fatal("single non-carrying steer should return true")
	}
}

// TestProjectDelegatePendingSteers covers projectDelegatePendingSteers for the main cases: pending steers found
// in history, pending steers not found, excluded steers skipped.
func TestProjectDelegatePendingSteers(t *testing.T) {
	t.Parallel()
	// Empty history and no pending -> empty projected, empty bound.
	projected, bound, _ := projectDelegatePendingSteers(nil, nil, nil)
	if len(projected) != 0 || len(bound) != 0 {
		t.Fatalf("empty: projected=%d bound=%d", len(projected), len(bound))
	}

	// History with turns, no pending steers -> all turns projected.
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("hi")),
	}
	projected, _, _ = projectDelegatePendingSteers(history, nil, nil)
	if len(projected) != 2 {
		t.Fatalf("no pending: projected=%d, want 2", len(projected))
	}

	// Pending steer found in history -> appended after other turns, bound.
	steerTurn := schema.NewTurn(schema.TurnSteering, llm.User("steer"))
	steerTurn.StableTurnID = "turn_steer_1"
	history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		steerTurn,
	}
	pending := []delegateSteeringAdmission{{entryID: "turn_steer_1"}}
	projected, bound, removedAt := projectDelegatePendingSteers(history, pending, nil)
	// The steer should be removed from its position and appended at the end.
	if len(projected) != 2 {
		t.Fatalf("found: projected=%d, want 2", len(projected))
	}
	if projected[0].Kind != schema.TurnUserInput {
		t.Fatal("first should be user input")
	}
	if projected[1].Kind != schema.TurnSteering {
		t.Fatal("second should be the steering turn")
	}
	if _, ok := bound["turn_steer_1"]; !ok {
		t.Fatal("bound should contain turn_steer_1")
	}
	if len(removedAt) != 1 || removedAt[0] != 1 {
		t.Fatalf("found: removedAt=%v, want [1]: lifting the steer shifts the turns after it", removedAt)
	}

	// Pending steer NOT found in history -> not projected, not bound.
	history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
	}
	pending = []delegateSteeringAdmission{{entryID: "turn_missing"}}
	projected, bound, _ = projectDelegatePendingSteers(history, pending, nil)
	if len(projected) != 1 {
		t.Fatalf("not found: projected=%d, want 1", len(projected))
	}
	if len(bound) != 0 {
		t.Fatalf("not found: bound=%d, want 0", len(bound))
	}

	// Excluded steering turn -> skipped from history.
	excludedSteer := schema.NewTurn(schema.TurnSteering, llm.User("excluded"))
	excludedSteer.StableTurnID = "turn_excluded"
	history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		excludedSteer,
	}
	projected, _, droppedAt := projectDelegatePendingSteers(history, nil, map[string]struct{}{"turn_excluded": {}})
	if len(projected) != 1 {
		t.Fatalf("excluded: projected=%d, want 1", len(projected))
	}
	if projected[0].Kind != schema.TurnUserInput {
		t.Fatal("excluded steer should be removed from projection")
	}
	if len(droppedAt) != 1 || droppedAt[0] != 1 {
		t.Fatalf("excluded: droppedAt=%v, want [1]", droppedAt)
	}
}
