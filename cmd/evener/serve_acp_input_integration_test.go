//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// inputPeer is one scripted ACP harness driven over the real owner AppWire
// connection. The peer holds prompts named hold:<token> until the test creates
// release-<token> in its working directory, so boundary ordering and Stop
// behavior can be observed against an in-flight vendor turn.
type inputPeer struct {
	*acpServeHarness
	client *appwire.Client
	entry  rendezvous.Entry
}

func newInputPeer(t *testing.T) *inputPeer {
	t.Helper()
	h := newACPServeHarness(t)
	writeHarnessConfig(t, h.root, h.exe, []string{"-test.run=^TestServeACPWirePeer$", "--", "acp-wire-queue-peer"})
	proc := h.start(t, []string{"--acp-harness", "fixture"}, nil)
	p := &inputPeer{acpServeHarness: h, entry: proc.daemon.entry}
	client, initialized := proc.connect(t, "input-test", false)
	if !initialized.Features.TurnSteer {
		t.Fatalf("owner lacks turn steering: %+v", initialized.Features)
	}
	p.client = client
	t.Cleanup(proc.closeOwner(nil))
	return p
}

func (p *inputPeer) call(method string, params, out any) error {
	p.t.Helper()
	return p.client.Request(p.ctx, method, params, out)
}

func (p *inputPeer) start(key, text string) (appwire.TurnStartResponse, error) {
	p.t.Helper()
	var out appwire.TurnStartResponse
	err := p.call(appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: p.entry.WorkspaceRef, ExpectedInstanceID: p.entry.SessionID,
		ClientMutationID: key, Input: []appwire.InputItem{{Type: "text", Text: text}},
	}, &out)
	return out, err
}

func (p *inputPeer) queue(key, text string) (appwire.TurnQueueResponse, error) {
	p.t.Helper()
	var out appwire.TurnQueueResponse
	err := p.call(appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref: p.entry.WorkspaceRef, ExpectedInstanceID: p.entry.SessionID,
		ClientMutationID: key, Input: []appwire.InputItem{{Type: "text", Text: text}},
	}, &out)
	return out, err
}

func (p *inputPeer) steer(key, text string) (appwire.TurnSteerResponse, error) {
	p.t.Helper()
	var out appwire.TurnSteerResponse
	err := p.call(appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref: p.entry.WorkspaceRef, ExpectedInstanceID: p.entry.SessionID,
		ClientMutationID: key, Input: []appwire.InputItem{{Type: "text", Text: text}},
	}, &out)
	return out, err
}

func (p *inputPeer) drain(key string, revision uint64) (appwire.TurnDrainAsSteerResponse, error) {
	p.t.Helper()
	var out appwire.TurnDrainAsSteerResponse
	err := p.call(appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{
		Ref: p.entry.WorkspaceRef, ExpectedInstanceID: p.entry.SessionID,
		ClientMutationID: key, ExpectedQueueRevision: revision,
	}, &out)
	return out, err
}

func (p *inputPeer) promote(key string, index int, entryID string) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	p.t.Helper()
	var out appwire.TurnPromoteQueuedAsSteerResponse
	err := p.call(appwire.MethodTurnPromoteQueuedAsSteer, appwire.TurnPromoteQueuedAsSteerParams{
		Ref: p.entry.WorkspaceRef, ExpectedInstanceID: p.entry.SessionID,
		ClientMutationID: key, Index: index, ExpectedEntryID: entryID,
	}, &out)
	return out, err
}

func (p *inputPeer) cancelQueued(key string, index int, entryID string) (appwire.TurnCancelQueuedResponse, error) {
	p.t.Helper()
	var out appwire.TurnCancelQueuedResponse
	err := p.call(appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{
		Ref: p.entry.WorkspaceRef, ExpectedInstanceID: p.entry.SessionID,
		ClientMutationID: key, Index: index, ExpectedEntryID: entryID,
	}, &out)
	return out, err
}

func (p *inputPeer) interrupt(key string) (appwire.TurnInterruptResponse, error) {
	p.t.Helper()
	var out appwire.TurnInterruptResponse
	err := p.call(appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref: p.entry.WorkspaceRef, ExpectedInstanceID: p.entry.SessionID,
		ClientMutationID: key,
	}, &out)
	return out, err
}

func (p *inputPeer) thread() appwire.Thread {
	p.t.Helper()
	page, err := p.client.ThreadRead(p.ctx, appwire.ThreadReadParams{Ref: p.entry.WorkspaceRef})
	if err != nil {
		p.t.Fatal(err)
	}
	return page.Thread
}

func (p *inputPeer) subscribe() {
	p.t.Helper()
	if _, err := p.client.ThreadRead(p.ctx, appwire.ThreadReadParams{Ref: p.entry.WorkspaceRef, Subscribe: true}); err != nil {
		p.t.Fatal(err)
	}
}

func (p *inputPeer) threadWithTurns() appwire.Thread {
	p.t.Helper()
	page, err := p.client.ThreadRead(p.ctx, appwire.ThreadReadParams{
		Ref: p.entry.WorkspaceRef, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull),
	})
	if err != nil {
		p.t.Fatal(err)
	}
	return page.Thread
}

func (p *inputPeer) promptTexts() []string {
	p.t.Helper()
	return readPromptTextsAt(p.t, p.wd)
}

func readPromptTextsAt(t *testing.T, wd string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(wd, "prompt-texts.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var text string
		if err := json.Unmarshal([]byte(line), &text); err != nil {
			t.Fatalf("prompt text line %q: %v", line, err)
		}
		texts = append(texts, text)
	}
	return texts
}

func (p *inputPeer) awaitIdle() {
	p.t.Helper()
	testwait.Until(p.t, "ACP thread idle", func() bool {
		return p.thread().Status.Type == appwire.ThreadStatusIdle
	})
}

func (p *inputPeer) awaitPrompts(want ...string) {
	p.t.Helper()
	testwait.Until(p.t, "vendor prompts "+strings.Join(want, " | "), func() bool {
		return reflect.DeepEqual(p.promptTexts(), want)
	})
}

func (p *inputPeer) release(token string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.wd, "release-"+token), []byte("1"), 0600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *inputPeer) awaitQueue(depth int, preview ...string) appwire.QueueState {
	p.t.Helper()
	var queue appwire.QueueState
	testwait.Until(p.t, "queue projection", func() bool {
		queue = p.thread().Evener.Queue
		return queue.Depth == depth && reflect.DeepEqual(queue.Preview, preview)
	})
	return queue
}

func (p *inputPeer) awaitQueueNotification(depth int, preview ...string) appwire.ThreadQueueChangedParams {
	p.t.Helper()
	deadline := time.After(testwait.Budget(p.t))
	for {
		select {
		case note := <-p.client.Notifications():
			if note.Method == "" {
				p.t.Fatal("notification stream closed")
			}
			if note.Method != appwire.NotifyThreadQueueChanged {
				continue
			}
			var changed appwire.ThreadQueueChangedParams
			if err := json.Unmarshal(note.Params, &changed); err != nil {
				p.t.Fatalf("queue notification: %v", err)
			}
			if changed.Queue.Depth == depth && reflect.DeepEqual(changed.Queue.Preview, preview) {
				return changed
			}
		case <-deadline:
			p.t.Fatalf("queue notification depth %d preview %v did not arrive", depth, preview)
		case <-p.ctx.Done():
			p.t.Fatal(p.ctx.Err())
		}
	}
}

func (p *inputPeer) awaitItem(itemType, source, text string) {
	p.t.Helper()
	testwait.Until(p.t, "transcript item "+text, func() bool {
		for _, turn := range p.threadWithTurns().Turns {
			for _, item := range turn.Items {
				if item.Type == itemType && item.Source == source && item.Text == text {
					return true
				}
			}
		}
		return false
	})
}

func TestServeACPInputQueueAndSteeringAtTurnBoundary(t *testing.T) {
	p := newInputPeer(t)
	p.subscribe()
	if _, err := p.start("start-a", "hold:a"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold:a")
	queued, err := p.queue("queue-1", "queued one")
	if err != nil || queued.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("queue: %+v %v", queued, err)
	}
	replayed, err := p.queue("queue-1", "queued one")
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replayed queue: %+v %v", replayed, err)
	}
	state := p.awaitQueue(1, "queued one")
	if !reflect.DeepEqual(state.IDs, queued.Receipt.QueueEntryIDs) {
		t.Fatalf("queue ids %v vs receipt %v", state.IDs, queued.Receipt.QueueEntryIDs)
	}
	changed := p.awaitQueueNotification(1, "queued one")
	if changed.ThreadID != p.entry.SessionID || !reflect.DeepEqual(changed.Queue.ClientMutationIDs, []string{"queue-1"}) {
		t.Fatalf("queue notification %+v", changed)
	}
	first, err := p.steer("steer-1", "steer one")
	if err != nil || first.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("steer one: %+v %v", first, err)
	}
	again, err := p.steer("steer-1", "steer one")
	if err != nil || again.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replayed steer: %+v %v", again, err)
	}
	if _, err := p.steer("steer-2", "steer two"); err != nil {
		t.Fatal(err)
	}
	p.release("a")
	p.awaitPrompts("hold:a", "queued one\n\nsteer one\n\nsteer two")
	p.awaitQueue(0)
	p.awaitQueueNotification(0)
	p.awaitItem("userMessage", "", "queued one")
	p.awaitItem("steering", "user", "steer one")
	p.awaitItem("steering", "user", "steer two")
}

func TestServeACPInputIdleSteeringBecomesCarrierPrompt(t *testing.T) {
	p := newInputPeer(t)
	if _, err := p.start("start-idle", "first"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("first")
	testwait.Until(t, "first turn completed", func() bool {
		for _, turn := range p.threadWithTurns().Turns {
			if turn.Status == appwire.TurnStatusCompleted {
				return true
			}
		}
		return false
	})
	if _, err := p.steer("steer-idle", "steer while idle"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("first", "steer while idle")
	p.awaitItem("steering", "user", "steer while idle")
}

func TestServeACPInputDrainPromoteCancelQueued(t *testing.T) {
	p := newInputPeer(t)
	p.subscribe()
	if _, err := p.start("start-a", "hold:a"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold:a")
	if _, err := p.queue("queue-1", "q one"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.queue("queue-2", "q two"); err != nil {
		t.Fatal(err)
	}
	state := p.awaitQueue(2, "q one", "q two")
	drained, err := p.drain("drain-1", state.Revision)
	if err != nil || drained.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("drain: %+v %v", drained, err)
	}
	if !reflect.DeepEqual(drained.Receipt.ConsumedClientMutationIDs, []string{"queue-1", "queue-2"}) {
		t.Fatalf("drain consumed %v", drained.Receipt.ConsumedClientMutationIDs)
	}
	p.awaitQueue(0)
	changed := p.awaitQueueNotification(0)
	if !reflect.DeepEqual(changed.ConsumedClientMutationIDs, []string{"queue-1", "queue-2"}) {
		t.Fatalf("drain notification consumed %v", changed.ConsumedClientMutationIDs)
	}
	p.release("a")
	p.awaitPrompts("hold:a", "q one\n\nq two")
	p.awaitItem("steering", "user", "q one\n\nq two")
	p.awaitIdle()

	if _, err := p.start("start-b", "hold:b"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold:a", "q one\n\nq two", "hold:b")
	if _, err := p.queue("queue-3", "three"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.queue("queue-4", "four"); err != nil {
		t.Fatal(err)
	}
	state = p.awaitQueue(2, "three", "four")
	promoted, err := p.promote("promote-1", 1, state.IDs[1])
	if err != nil || promoted.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("promote: %+v %v", promoted, err)
	}
	p.awaitQueue(1, "three")
	p.release("b")
	p.awaitPrompts("hold:a", "q one\n\nq two", "hold:b", "three\n\nfour")
	p.awaitItem("steering", "user", "four")
	p.awaitIdle()

	if _, err := p.start("start-c", "hold:c"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold:a", "q one\n\nq two", "hold:b", "three\n\nfour", "hold:c")
	if _, err := p.queue("queue-5", "five"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.queue("queue-6", "six"); err != nil {
		t.Fatal(err)
	}
	state = p.awaitQueue(2, "five", "six")
	cancelled, err := p.cancelQueued("cancel-1", 0, state.IDs[0])
	if err != nil || cancelled.Receipt.Disposition != appwire.MutationDispositionApplied || cancelled.RemovedText != "five" {
		t.Fatalf("cancel queued: %+v %v", cancelled, err)
	}
	p.awaitQueue(1, "six")
	p.release("c")
	p.awaitPrompts("hold:a", "q one\n\nq two", "hold:b", "three\n\nfour", "hold:c", "six")
}

func TestServeACPInputStopParksQueueAndSteeringUntilFreshTurn(t *testing.T) {
	p := newInputPeer(t)
	if _, err := p.start("start-stop", "hold"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold")
	if _, err := p.queue("queue-parked", "parked queue"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.steer("steer-parked", "parked steer"); err != nil {
		t.Fatal(err)
	}
	p.awaitQueue(1, "parked queue")
	stopped, err := p.interrupt("stop-1")
	if err != nil || stopped.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("stop: %+v %v", stopped, err)
	}
	testwait.Until(t, "stopped turn settled with parked input", func() bool {
		row := p.thread()
		foundSteer := false
		for _, mutation := range row.Evener.PendingMutations {
			if mutation.Method == appwire.MethodTurnSteer && mutation.ClientMutationID == "steer-parked" {
				foundSteer = true
			}
		}
		return row.Evener.Queue.Depth == 1 && len(row.Evener.Queue.Preview) == 1 && row.Evener.Queue.Preview[0] == "parked queue" && foundSteer
	})
	// The next fresh turn releases both holds: its own text carries the parked
	// steering, and then the parked queue head opens the following turn.
	if _, err := p.start("start-after", "after stop"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold", "after stop\n\nparked steer", "parked queue")
	p.awaitQueue(0)
	p.awaitItem("steering", "user", "parked steer")
}

// A start behind a message a Stop parked waits with it. Cancelling that message
// leaves nothing ahead of the start, so it runs without another request.
func TestServeACPInputStartParkedByAStopRunsOnceNothingIsAhead(t *testing.T) {
	p := newInputPeer(t)
	if _, err := p.start("start-stop", "hold"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold")
	if _, err := p.queue("queue-parked", "parked queue"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.start("start-parked", "parked start"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.interrupt("stop-1"); err != nil {
		t.Fatal(err)
	}
	p.awaitIdle()
	p.awaitPrompts("hold")
	p.awaitPendingMutation("start-parked", true)

	if _, err := p.cancelQueued("cancel-1", 0, p.awaitQueue(1, "parked queue").IDs[0]); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold", "parked start")
}

// Removing a selected queued message after the harness exits needs only the
// shared journal: the chosen unsent entry leaves the queue, a sibling remains,
// an unmatched entry identity refuses, and new work still requires the harness.
func TestServeACPInputCancelQueuedAfterHarnessExit(t *testing.T) {
	p := newInputPeer(t)
	if _, err := p.start("start-a", "hold:a"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold:a")
	if _, err := p.queue("queue-1", "q one"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.queue("queue-2", "q two"); err != nil {
		t.Fatal(err)
	}
	state := p.awaitQueue(2, "q one", "q two")

	pid := readProcessIDFile(t, p.wd, "peer-pid")
	peer, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Release()
	if err := peer.Kill(); err != nil {
		t.Fatalf("end harness peer %d: %v", pid, err)
	}
	testwait.Until(t, "owner observes harness exit", func() bool {
		row := p.thread()
		return row.Status.Type == appwire.ThreadStatusSystemError && !row.Evener.Capabilities.Send
	})
	state = p.awaitQueue(2, "q one", "q two")

	cancelled, err := p.cancelQueued("cancel-after-exit", 0, state.IDs[0])
	if err != nil || cancelled.Receipt.Disposition != appwire.MutationDispositionApplied || cancelled.RemovedText != "q one" {
		t.Fatalf("cancel queued after harness exit: %+v %v", cancelled, err)
	}
	remaining := p.awaitQueue(1, "q two")
	if !reflect.DeepEqual(remaining.IDs, state.IDs[1:]) {
		t.Fatalf("remaining queue ids = %v, want %v", remaining.IDs, state.IDs[1:])
	}
	if _, err := p.cancelQueued("cancel-wrong", 0, state.IDs[0]); err == nil {
		t.Fatal("cancel with the removed entry's identity succeeded")
	} else if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeConflict {
		t.Fatalf("cancel with the removed entry's identity = %v, want CodeConflict", err)
	}
	unchanged := p.awaitQueue(1, "q two")
	if !reflect.DeepEqual(unchanged.IDs, state.IDs[1:]) {
		t.Fatalf("queue after refused cancel = %v, want %v", unchanged.IDs, state.IDs[1:])
	}

	if _, err := p.start("start-after-exit", "after"); err == nil {
		t.Fatal("start succeeded after harness exit")
	} else if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("start after harness exit = %v, want CodeUnavailable", err)
	}
	if _, err := p.queue("queue-after-exit", "after"); err == nil {
		t.Fatal("queue succeeded after harness exit")
	} else if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("queue after harness exit = %v, want CodeUnavailable", err)
	}
}

func (p *inputPeer) awaitPendingMutation(id string, want bool) {
	p.t.Helper()
	testwait.Until(p.t, "pending mutation "+id, func() bool {
		for _, mutation := range p.thread().Evener.PendingMutations {
			if mutation.ClientMutationID == id {
				return want
			}
		}
		return !want
	})
}

func TestServeACPInputQueueProjectionClearsWhenQueuedTurnStarts(t *testing.T) {
	p := newInputPeer(t)
	p.subscribe()
	if _, err := p.start("start-a", "hold:a"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold:a")
	if _, err := p.queue("queue-hold", "hold:q"); err != nil {
		t.Fatal(err)
	}
	p.awaitQueue(1, "hold:q")
	p.release("a")
	p.awaitPrompts("hold:a", "hold:q")
	p.awaitQueue(0)
	p.awaitQueueNotification(0)
	p.release("q")
}

func TestServeACPInputSteeringPendingMutationClearsWhenDelivered(t *testing.T) {
	p := newInputPeer(t)
	p.subscribe()
	if _, err := p.start("start-a", "hold:a"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold:a")
	if _, err := p.steer("steer-hold", "hold:steer"); err != nil {
		t.Fatal(err)
	}
	p.awaitPendingMutation("steer-hold", true)
	p.release("a")
	p.awaitPrompts("hold:a", "hold:steer")
	p.awaitPendingMutation("steer-hold", false)
	p.release("steer")
}

func TestServeACPMCPHumanNoteSteeringReachesHarness(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.bootWithShutdown("--acp-harness", "fixture")
	defer closeOwner()
	if _, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref: entry.WorkspaceRef, ExpectedInstanceID: entry.SessionID,
		ClientMutationID: "note-hold", Input: []appwire.InputItem{{Type: "text", Text: "hold:note"}},
	}); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "peer read held note prompt", func() bool {
		texts := readPromptTextsAt(t, f.wd)
		return len(texts) == 1 && texts[0] == "hold:note"
	})
	const marker = "changed-note-1750"
	response, err := client.NotesHumanSet(f.ctx, appwire.NotesHumanSetParams{
		Ref: entry.WorkspaceRef, ExpectedInstanceID: entry.SessionID,
		ClientMutationID: "note-1", Note: marker,
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied || response.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("note receipt = %+v", response.Receipt)
	}
	if err := os.WriteFile(filepath.Join(f.wd, "release-note"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "harness received human-note steering", func() bool {
		texts := readPromptTextsAt(t, f.wd)
		return len(texts) >= 2 && strings.Contains(texts[len(texts)-1], marker)
	})
	testwait.Until(t, "human-note steering transcript row", func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref: entry.WorkspaceRef, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull),
		})
		if err != nil {
			return false
		}
		for _, turn := range page.Thread.Turns {
			for _, item := range turn.Items {
				if item.Type == "steering" && item.Source == events.SteeringSourceUser &&
					item.SteeringKind == events.SteeringKindHumanNote && strings.Contains(item.Text, marker) {
					return true
				}
			}
		}
		return false
	})
}
