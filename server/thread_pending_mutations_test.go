package server

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// pendingInputsAnnounced is what a client that subscribed at cursor with held
// as its waiting inputs shows once it has applied every frame since.
func pendingInputsAnnounced(t *testing.T, s *Server, cursor uint64, held []appwire.PendingMutation) []appwire.PendingMutation {
	t.Helper()
	for _, notification := range s.appNotifier.ReplayAfter(cursor, "") {
		if notification.Notification.Method != appwire.NotifyPendingMutationsChanged {
			continue
		}
		frame := notificationParams[appwire.PendingMutationsChangedParams](t, notification)
		if frame.ThreadID != s.appThreadID || frame.Ref != s.appRef {
			t.Fatalf("frame is addressed to %q %q, want %q %q", frame.ThreadID, frame.Ref, s.appThreadID, s.appRef)
		}
		held = frame.PendingMutations
	}
	return held
}

// A client that is already open holds the same waiting inputs as one that
// reads the thread now, at every step: a steer accepted while a turn runs, the
// Stop that parks it, and an input that leaves again without running.
func TestOpenClientHoldsTheWaitingInputsAReadReturns(t *testing.T) {
	adapter := &gatedTurnServerAdapter{name: "openai", started: make(chan struct{})}
	sess := newMutationReplaySessionWithAdapter(t, adapter)
	s := NewServer(ServerConfig{})
	setAppIdentity(t, s, "local", sess.ID())
	publishSessionQueueEnvelope(s, sess)
	ref := "local:" + sess.ID()

	turnCtx, stopTurn := context.WithCancel(context.Background())
	defer stopTurn()
	turnDone := make(chan struct{})
	s.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Start:  sess.AcceptClientMutationStart,
		Steer:  sess.AcceptClientMutationSteer,
		Queue:  sess.AcceptClientMutationQueue,
		Cancel: sess.AcceptClientMutationCancelQueued,
		Interrupt: func(ctx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			return sess.InterruptClientMutation(ctx, params, func() {
				stopTurn()
				<-turnDone
			})
		},
	})
	conn := s.appServer.NewConnection("pending-inputs")
	initializeMutationRecoveryConnection(t, conn)
	call := func(method string, params any) {
		t.Helper()
		if response := conn.HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(2), method, params)); response.Kind() != appwire.MessageResponse {
			t.Fatalf("%s: %#v", method, response.Error)
		}
	}
	cursor := s.appNotifier.CurrentSequence()
	held := readThreadOverWire(t, s, ref).Evener.PendingMutations
	compare := func(step string, want ...string) {
		t.Helper()
		read := readThreadOverWire(t, s, ref).Evener.PendingMutations
		ids := make([]string, 0, len(read))
		for _, pending := range read {
			ids = append(ids, pending.ClientMutationID)
		}
		if !reflect.DeepEqual(ids, append([]string{}, want...)) {
			t.Fatalf("%s: a read returns waiting inputs %v, want %v", step, ids, want)
		}
		if told := pendingInputsAnnounced(t, s, cursor, held); !samePendingInputs(t, told, read) {
			t.Errorf("%s: an open client holds waiting inputs %+v, a read returns %+v", step, told, read)
		}
	}

	text := func(value string) []appwire.InputItem { return []appwire.InputItem{{Type: "text", Text: value}} }
	call(appwire.MethodTurnStart, appwire.TurnStartParams{Ref: ref, ClientMutationID: "start", ExpectedInstanceID: sess.ID(), Input: text("begin")})
	compare("start accepted", "start")
	go func() {
		defer close(turnDone)
		_, _, _ = sess.ProcessClientMutationStart(turnCtx, func(string, agent.ClientMutationStartPhase) {})
	}()
	select {
	case <-adapter.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn never reached its provider")
	}
	call(appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: ref, ClientMutationID: "steer", ExpectedInstanceID: sess.ID(), Input: text("also this")})
	compare("steer accepted", "steer")
	call(appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{Ref: ref, ClientMutationID: "stop", ExpectedInstanceID: sess.ID()})
	compare("steer parked by Stop", "steer")
	call(appwire.MethodTurnQueue, appwire.TurnQueueParams{Ref: ref, ClientMutationID: "queued", ExpectedInstanceID: sess.ID(), Input: text("later")})
	compare("input queued", "queued", "steer")
	entry := readThreadOverWire(t, s, ref).Evener.Queue.IDs[0]
	call(appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{Ref: ref, ClientMutationID: "cancel", ExpectedInstanceID: sess.ID(), Index: 0, ExpectedEntryID: entry})
	compare("queued input removed", "steer")
}

// The bytes of a waiting image travel in a read alone. A frame still names the
// image, and leaving its bytes out of one takes them from no later read.
func TestWaitingImageBytesTravelOnlyInReads(t *testing.T) {
	sess := newMutationReplaySessionWithAdapter(t, &gatedTurnServerAdapter{name: "openai", started: make(chan struct{})})
	s := NewServer(ServerConfig{})
	setAppIdentity(t, s, "local", sess.ID())
	publishSessionQueueEnvelope(s, sess)
	s.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{Start: sess.AcceptClientMutationStart, Queue: sess.AcceptClientMutationQueue})
	ref := "local:" + sess.ID()
	photo := appwire.InputItem{Type: "image", MediaType: "image/png", Data: []byte("png bytes"), Name: "shot.png"}
	cursor := s.appNotifier.CurrentSequence()
	if _, err := s.handleAppTurnStart(context.Background(), appwire.TurnStartParams{
		Ref: ref, ClientMutationID: "photo", ExpectedInstanceID: sess.ID(), Input: []appwire.InputItem{{Type: "text", Text: "look"}, photo},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.handleAppTurnQueue(context.Background(), appwire.TurnQueueParams{
		Ref: ref, ClientMutationID: "later", ExpectedInstanceID: sess.ID(), Input: []appwire.InputItem{{Type: "text", Text: "later"}},
	}); err != nil {
		t.Fatal(err)
	}

	image := func(pending []appwire.PendingMutation) appwire.InputItem {
		t.Helper()
		for _, mutation := range pending {
			for _, item := range mutation.Input {
				if mutation.ClientMutationID == "photo" && item.Type == "image" {
					return item
				}
			}
		}
		t.Fatalf("no waiting image in %+v", pending)
		return appwire.InputItem{}
	}
	frames := 0
	for _, notification := range s.appNotifier.ReplayAfter(cursor, "") {
		if notification.Notification.Method != appwire.NotifyPendingMutationsChanged {
			continue
		}
		frames++
		pushed := image(notificationParams[appwire.PendingMutationsChangedParams](t, notification).PendingMutations)
		if len(pushed.Data) != 0 || pushed.Name != photo.Name || pushed.MediaType != photo.MediaType {
			t.Errorf("frame %d carries the waiting image as %+v, want it named, without its bytes", frames, pushed)
		}
	}
	if frames != 2 {
		t.Errorf("%d frames for two accepted inputs, want 2", frames)
	}
	if read := image(readThreadOverWire(t, s, ref).Evener.PendingMutations); !bytes.Equal(read.Data, photo.Data) {
		t.Errorf("a read answers the waiting image with bytes %q, want %q", read.Data, photo.Data)
	}
}

// An input a turn took is on an open client's screen the whole way: it leaves
// the waiting inputs only once the recorded history shows it.
func TestTakenInputIsRecordedBeforeItStopsWaiting(t *testing.T) {
	sess, script, _, stateDir := newScriptedSession(t)
	ps := bridgeParitySession(t, sess, stateDir)
	t.Cleanup(func() { ps.close(t) })
	s := ps.srv
	publishSessionQueueEnvelope(s, sess)
	sess.SetClientMutationStartWakeFunc(func() {})
	s.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{Start: sess.AcceptClientMutationStart, Steer: sess.AcceptClientMutationSteer})
	ref := "local:" + sess.ID()
	text := func(value string) []appwire.InputItem { return []appwire.InputItem{{Type: "text", Text: value}} }
	asked, steered := make(chan struct{}), make(chan struct{})
	answer := sync.OnceFunc(func() { close(steered) })
	defer answer()
	script.script(
		func(llm.Request) (llm.Response, error) {
			close(asked)
			<-steered
			return parityCommunicate("first", "Looking.", false), nil
		},
		step(parityCommunicate("second", "Done with both.", true)),
	)
	cursor := s.appNotifier.CurrentSequence()
	if _, err := s.handleAppTurnStart(context.Background(), appwire.TurnStartParams{Ref: ref, ClientMutationID: "start", ExpectedInstanceID: sess.ID(), Input: text("begin")}); err != nil {
		t.Fatal(err)
	}
	ran := make(chan error, 1)
	go func() {
		_, _, err := sess.ProcessClientMutationStart(context.Background(), func(string, agent.ClientMutationStartPhase) {})
		ran <- err
	}()
	<-asked
	if _, err := s.handleAppTurnSteer(context.Background(), appwire.TurnSteerParams{Ref: ref, ClientMutationID: "steer", ExpectedInstanceID: sess.ID(), Input: text("also this")}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	// An input accepted and taken within one announcement never waits on a
	// client's screen, so the turn goes on once clients have heard of this one.
	testwait.Until(t, "the steer is announced as waiting", func() bool {
		return slices.ContainsFunc(pendingInputsAnnounced(t, s, cursor, nil), func(pending appwire.PendingMutation) bool {
			return pending.ClientMutationID == "steer"
		})
	})
	answer()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	ps.await(t, events.EventSessionEnd, nil)
	ps.liveTurns(t)

	requireTakenInputsShown(t, s, cursor, "start", "steer")
}

// requireTakenInputsShown checks what the frames since cursor told a client that
// was open all along: exactly the inputs ids waited and were taken, each one
// only once the recorded history showed it, and none waits any more.
func requireTakenInputsShown(t *testing.T, s *Server, cursor uint64, ids ...string) {
	t.Helper()
	waiting, recorded, taken := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, notification := range s.appNotifier.ReplayAfter(cursor, "") {
		switch notification.Notification.Method {
		case appwire.NotifyHistoryUpdated:
			for _, item := range notificationParams[appwire.HistoryUpdatedParams](t, notification).Items {
				recorded[item.ClientMutationID] = true
			}
		case appwire.NotifyPendingMutationsChanged:
			next := map[string]bool{}
			for _, pending := range notificationParams[appwire.PendingMutationsChangedParams](t, notification).PendingMutations {
				next[pending.ClientMutationID] = true
			}
			for id := range waiting {
				if !next[id] {
					taken[id] = true
					if !recorded[id] {
						t.Errorf("%s stopped waiting before the history showed it", id)
					}
				}
			}
			waiting = next
		}
	}
	if got := slices.Sorted(maps.Keys(taken)); !slices.Equal(got, slices.Sorted(slices.Values(ids))) || len(waiting) != 0 {
		t.Fatalf("taken = %v, still waiting = %v; want %v taken and none waiting", got, waiting, ids)
	}
}

func samePendingInputs(t *testing.T, a, b []appwire.PendingMutation) bool {
	t.Helper()
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	left, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	right, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Equal(left, right)
}

// Two inputs taken one right after the other each stay on an open client's
// screen until history shows them: the frame that waits for the first one's
// entry does not take the second one away early.
func TestAnInputTakenSoonAfterAnotherStaysUntilHistoryShowsIt(t *testing.T) {
	served := newServedTranscript(t, NewServer(ServerConfig{}), "root")
	s := served.srv
	var waiting []appwire.PendingMutation
	s.SetClientMutationProjectionFunc(func() (appwire.QueueState, []appwire.PendingMutation, uint64) {
		return appwire.QueueState{}, waiting, 0
	})
	wait := func(ids ...string) {
		waiting = nil
		for _, id := range ids {
			waiting = append(waiting, appwire.PendingMutation{ClientMutationID: id})
		}
		s.refreshFacets(facetQueue)
	}
	take := func(id string, left ...string) {
		t.Helper()
		served.record(t, schema.Turn{Kind: schema.TurnUserInput, ClientMutationID: id, Message: llm.User(id)})
		wait(left...)
	}
	cursor := s.appNotifier.CurrentSequence()
	wait("first", "second")
	park := parkPublish(t, 1, nil)
	take("first", "second")
	awaitClosed(t, park.parked, "the first input's publish to park")
	take("second")
	park.release()
	served.settle(t)

	requireTakenInputsShown(t, s, cursor, "first", "second")
}
