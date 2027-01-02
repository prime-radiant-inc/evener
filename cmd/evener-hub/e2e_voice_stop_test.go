package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// Stop comes from a second ordinary AppWire client, never the voice device.
// The manager is held at a real model request after committing two replies in
// the same execution. Recorded input remains required after cancellation.
func TestE2E_VoiceSessionStopRetiresPlayingExecution(t *testing.T) {
	for _, complete := range []bool{false, true} {
		t.Run(fmt.Sprintf("providerComplete=%t", complete), func(t *testing.T) {
			voiceStopPlayingExecution(t, complete)
		})
	}
}

func voiceStopPlayingExecution(t *testing.T, outputComplete bool) {
	t.Helper()
	f := newVoiceCorrectionStack(t)
	const alpha, reply, pending = "STOP-ALPHA-INPUT-211", "STOP-ALPHA-OUTPUT-211", "STOP-PENDING-OUTPUT-223"
	alphaID := f.admit(t, alpha, false)
	request := f.next(t)
	if !request.Contains(alpha) || !request.Contains("CORRECTION-OPENING-61") {
		t.Fatal("actual manager request lacks the admitted inputs")
	}
	voiceStopContinue(request, reply)
	held := f.next(t)
	peer, old := voiceStartSpeech(t, f, reply)
	const response, item = "stop-alpha-response", "stop-alpha-item"
	pcm := base64.StdEncoding.EncodeToString(make([]byte, 960))
	voiceCorrectionAudio(peer, old, response, item, pcm)
	audio := voiceJourneyEvent(t, f.device, "audio")
	if audio["deliveryId"] != old.ID || audio["pcm"] != pcm {
		t.Fatal("canonical speech was not actually queued for playback")
	}
	f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":240}`, old.ID, old.PresentationGeneration, item))
	f.waitDelivery(t, old.ID, func(d hubcore.SpeechDelivery) bool {
		return len(d.Items) == 1 && d.Items[0].PlayedSamples == 240 && d.Items[0].QueuedSamples == 480
	})
	if outputComplete {
		voiceCorrectionDone(peer, old, response, item)
		voiceJourneyEvent(t, f.device, "speech_end")
		voiceJourneyEvent(t, f.device, "delivery_end")
		if !f.delivery(t, old.ID).OutputComplete {
			t.Fatal("provider-complete scenario did not reach durable completion")
		}
	}
	voiceStopContinue(held, pending)
	held = f.next(t)
	running := f.read(t)
	source, queued := voiceCorrectionItem(running, reply), voiceCorrectionItem(running, pending)
	execution := running.Thread.Evener.ActiveTurnID
	if execution == "" || source.TurnID != execution || queued.TurnID != execution || source.ID != old.CanonicalSourceItemID || !held.Contains(alpha) {
		t.Fatalf("speech and pending source do not belong to held execution: active=%s source=%+v pending=%+v", execution, source, queued)
	}
	stopped := voiceStopExecution(t, f, held, execution)
	voiceStopRequiredInput(t, stopped, alphaID, source)
	t.Logf("remote Stop applied to execution=%s, canonical source=%s, pending=%s, played=240/480, held request cancelled, Alpha remains required", execution, source.ID, queued.ID)
	minimum := voiceStopFence(t, f, old)
	voiceStopProvider(t, peer, old, response, item, outputComplete)
	voiceCorrectionDelta(peer, response, item, "//8=")

	// A fresh execution and its terminal audio are positive transport barriers:
	// any queued old packet or pending source is encountered first and fails.
	const freshInput, freshReply = "STOP-FRESH-INPUT-227", "STOP-FRESH-OUTPUT-227"
	f.admit(t, freshInput, false)
	freshRequest := f.next(t)
	if !freshRequest.Contains(freshInput) || !freshRequest.Contains(alpha) {
		t.Fatal("Stop lost the original typed conversation")
	}
	freshRequest.RespondToolCall("communicate", communicateArgs(freshReply))
	freshStart := voiceJourneyEvent(t, f.device, "speech_start")
	fresh := f.speechRequest(t, peer, freshStart, freshReply)
	if fresh.PresentationGeneration < minimum || fresh.ID == old.ID {
		t.Fatal("fresh execution reused retired presentation identity")
	}
	voiceCorrectionAudio(peer, fresh, "stop-fresh-response", "stop-fresh-item", "AQACAA==")
	voiceCorrectionDelta(peer, response, item, "//8=")
	voiceCorrectionDone(peer, fresh, "stop-fresh-response", "stop-fresh-item")
	f.expectFinishedAudio(t, fresh, "AQACAA==")
	final := f.read(t)
	if voiceCorrectionItem(final, reply).ID != source.ID || voiceCorrectionItem(final, pending).ID != queued.ID || voiceCorrectionItem(final, freshReply).TurnID == execution {
		t.Fatal("Stop removed canonical text or fresh speech did not belong to a new execution")
	}
}

func TestE2E_VoiceSessionStopClosesUnacknowledgedProvider(t *testing.T) {
	for _, phase := range []string{"session", "response"} {
		t.Run(phase, func(t *testing.T) {
			f := newVoiceCorrectionStack(t)
			const input, reply = "STOP-ACK-INPUT-229", "STOP-ACK-OUTPUT-229"
			alphaID := f.admit(t, input, false)
			request := f.next(t)
			if !request.Contains(input) {
				t.Fatal("actual model request did not incorporate the input")
			}
			voiceStopContinue(request, reply)
			held := f.next(t)
			start := voiceJourneyEvent(t, f.device, "speech_start")
			var peer realtimePeer
			if phase == "session" {
				select {
				case peer = <-f.peers:
				case <-f.ctx.Done():
					t.Fatal("speech provider did not connect")
				}
				if peer.read()["type"] != "session.update" {
					t.Fatal("provider did not reach its unacknowledged session setup")
				}
			} else {
				peer = f.openSpeaker(t)
				f.speechRequest(t, peer, start, reply)
			}
			old := f.delivery(t, start["deliveryId"].(string))
			running := f.read(t)
			source := voiceCorrectionItem(running, reply)
			if source.TurnID == "" || source.TurnID != running.Thread.Evener.ActiveTurnID {
				t.Fatal("unacknowledged delivery is not owned by the held execution")
			}
			stopped := voiceStopExecution(t, f, held, source.TurnID)
			voiceStopRequiredInput(t, stopped, alphaID, source)
			voiceStopFence(t, f, old)
			ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
			_, _, err := peer.conn.Read(ctx)
			timedOut := ctx.Err() != nil
			cancel()
			if err == nil || timedOut {
				t.Fatal("remote Stop still waits for the provider acknowledgement")
			}
			const freshReply = "STOP-ACK-FRESH-OUTPUT-233"
			f.admit(t, "STOP-ACK-FRESH-INPUT-233", false)
			f.next(t).RespondToolCall("communicate", communicateArgs(freshReply))
			freshPeer, fresh := voiceStartSpeech(t, f, freshReply)
			voiceCorrectionAudio(freshPeer, fresh, "stop-ack-response", "stop-ack-item", "AQACAA==")
			voiceCorrectionDone(freshPeer, fresh, "stop-ack-response", "stop-ack-item")
			f.expectFinishedAudio(t, fresh, "AQACAA==")
		})
	}
}

// Run the real selector synchronously over real daemon cuts. Its return is a
// positive processing barrier before ANY fresh input can fence the old outputs.
// Both the stopped read and a captured terminal notification must prevent an
// older in-flight read from selecting pending sources of the stopped execution.
func TestE2E_VoiceSessionStopSuppressesPendingAndStaleHistory(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	_ = f.device.conn.CloseNow()
	baseline := f.readLiveManager(t, "baseline after device close")
	observer := f.stack.dialRPC(f.ctx, t)
	if _, err := observer.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: f.ref, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	const input, first, second = "STOP-PENDING-INPUT-239", "STOP-PENDING-FIRST-239", "STOP-PENDING-SECOND-241"
	alphaID := f.admit(t, input, false)
	request := f.next(t)
	if !request.Contains(input) || !request.Contains("CORRECTION-OPENING-61") {
		t.Fatal("pending sources lack actual incorporated input")
	}
	voiceStopContinue(request, first)
	voiceStopContinue(f.next(t), second)
	held := f.next(t)
	running := f.read(t)
	source, pending := voiceCorrectionItem(running, first), voiceCorrectionItem(running, second)
	execution := running.Thread.Evener.ActiveTurnID
	if execution == "" || source.TurnID != execution || pending.TurnID != execution {
		t.Fatal("both pending sources must belong to the actual held execution")
	}
	stopped := voiceStopExecution(t, f, held, execution)
	voiceStopRequiredInput(t, stopped, alphaID, source)
	update := voiceStopNotification(t, f, observer, execution)
	for _, evidence := range []string{"read", "notification"} {
		t.Run(evidence, func(t *testing.T) {
			bridge, _, _ := voiceQuestionSelector(t, f, baseline)
			cursor := appwire.ClonePointer(bridge.speechCursor)
			generation, err := f.journal.MaxSpeechGeneration(f.ctx, f.armed.BindingID, f.armed.Epoch)
			if err != nil {
				t.Fatal(err)
			}
			if evidence == "notification" {
				// Reject messages that do not belong to the established read identity.
				for _, change := range []func(*appwire.HistoryUpdatedParams){
					func(p *appwire.HistoryUpdatedParams) { p.Ref += "-other" },
					func(p *appwire.HistoryUpdatedParams) { p.ThreadID += "-other" },
					func(p *appwire.HistoryUpdatedParams) { p.BootGeneration += "-other" },
					func(p *appwire.HistoryUpdatedParams) { p.Epoch++ },
					func(p *appwire.HistoryUpdatedParams) { p.Snapshot.Incarnation += "-other" },
				} {
					other := update
					change(&other)
					if err := bridge.applySpeechHistoryUpdate(other); err != nil || len(bridge.interruptedTurns) != 0 {
						t.Fatalf("unrelated history identity changed speech: %v", err)
					}
				}
				if err := bridge.applySpeechHistoryUpdate(update); err != nil {
					t.Fatal(err)
				}
			} else if err := bridge.selectSpeech(stopped); err != nil {
				t.Fatal(err)
			}
			for _, read := range []appwire.ThreadReadResponse{running, stopped} {
				if err := bridge.selectSpeech(read); err != nil {
					t.Fatal(err)
				}
				if bridge.delivery != nil || bridge.generation != 100 || !reflect.DeepEqual(cursor, bridge.speechCursor) {
					t.Fatalf("stopped execution selected before any fresh input: delivery=%+v cursor=%+v", bridge.delivery, bridge.speechCursor)
				}
			}
			after, err := f.journal.MaxSpeechGeneration(f.ctx, f.armed.BindingID, f.armed.Epoch)
			if err != nil || after != generation {
				t.Fatal("pending-source suppression created a durable delivery")
			}
		})
	}
	t.Logf("real interrupted execution=%s, pending sources=%s,%s, stopped and stale cuts processed without new input or delivery", execution, source.ID, pending.ID)
}

func TestE2E_VoiceSessionStopReadPreservesRenderedEvidence(t *testing.T) {
	for _, rendered := range []bool{false, true} {
		t.Run(fmt.Sprintf("rendered=%t", rendered), func(t *testing.T) {
			f := newVoiceCorrectionStack(t)
			_ = f.device.conn.CloseNow()
			bridge, device, peer := voiceQuestionSelector(t, f, f.readLiveManager(t, "baseline after device close"))
			const input, reply = "STOP-RENDER-INPUT-251", "STOP-RENDER-OUTPUT-251"
			alphaID := f.admit(t, input, false)
			request := f.next(t)
			if !request.Contains(input) {
				t.Fatal("actual request did not consume the recorded input")
			}
			voiceStopContinue(request, reply)
			held := f.next(t)
			running := f.read(t)
			source := voiceCorrectionItem(running, reply)
			if source.TurnID == "" || source.TurnID != running.Thread.Evener.ActiveTurnID {
				t.Fatal("source execution is not held at the model boundary")
			}
			if err := bridge.selectSpeech(running); err != nil {
				t.Fatal(err)
			}
			start := voiceJourneyEvent(t, device, "speech_start")
			old := f.speechRequest(t, peer, start, reply)
			voiceCorrectionAudio(peer, old, "stop-render-response", "stop-render-item", base64.StdEncoding.EncodeToString(make([]byte, 960)))
			voiceStopSelectorSetup(t, f, bridge)
			voiceCorrectionDone(peer, old, "stop-render-response", "stop-render-item")
			for !bridge.delivery.OutputComplete {
				select {
				case event := <-bridge.provider.Events():
					if err := bridge.providerEvent(event); err != nil {
						t.Fatal(err)
					}
				case <-f.ctx.Done():
					t.Fatal("provider never completed actual speech")
				}
			}
			for _, kind := range []string{"audio", "speech_end", "delivery_end"} {
				voiceJourneyEvent(t, device, kind)
			}
			played := int64(240)
			if rendered {
				played = 480
			}
			if err := bridge.recordPlayed(voiceControl{DeliveryID: old.ID, Generation: old.PresentationGeneration, ItemID: "stop-render-item", Samples: played, Complete: rendered}); err != nil {
				t.Fatal(err)
			}
			stopped := voiceStopExecution(t, f, held, source.TurnID)
			voiceStopRequiredInput(t, stopped, alphaID, source)
			if err := bridge.selectSpeech(stopped); err != nil {
				t.Fatal(err)
			}
			if err := bridge.selectSpeech(running); err != nil {
				t.Fatal(err)
			}
			stored := f.delivery(t, old.ID)
			if stored.Interrupted == rendered || !stored.OutputComplete || len(stored.Items) != 1 || stored.Items[0].PlayedSamples != played || stored.Items[0].PlaybackComplete != rendered {
				t.Fatalf("Stop changed completed/unfinished playback evidence: %+v", stored)
			}
			if !rendered {
				stop := voiceJourneyEvent(t, device, "stop")
				if stop["generation"].(float64) <= float64(old.PresentationGeneration) || bridge.delivery != nil {
					t.Fatal("refreshed interrupted read did not retire unfinished delivery")
				}
				return
			}
			if bridge.generation != old.PresentationGeneration || bridge.delivery == nil || bridge.delivery.ID != old.ID {
				t.Fatal("Stop retired or fenced already rendered completion")
			}
			// Fresh canonical speech is the ordered socket barrier proving there
			// was no Stop fence. Normal next-delivery retirement still truncates
			// the previous provider item at its fully played watermark.
			const freshReply = "STOP-RENDER-FRESH-OUTPUT-257"
			f.admit(t, "STOP-RENDER-FRESH-INPUT-257", false)
			f.next(t).RespondToolCall("communicate", communicateArgs(freshReply))
			freshRead := f.waitRead(t, "fresh canonical reply", func(read appwire.ThreadReadResponse) bool {
				return voiceCorrectionItem(read, freshReply).ID != "" && read.Thread.Evener.ActiveTurnID == ""
			})
			if err := bridge.selectSpeech(freshRead); err != nil {
				t.Fatal(err)
			}
			freshStart := voiceJourneyEvent(t, device, "speech_start")
			truncate := peer.read()
			if truncate["type"] != "conversation.item.truncate" || truncate["item_id"] != "stop-render-item" || truncate["audio_end_ms"] != float64(20) {
				t.Fatalf("normal next-delivery retirement lost rendered watermark: %v", truncate)
			}
			peer.send(`{"type":"conversation.item.truncated","item_id":"stop-render-item","content_index":0,"audio_end_ms":20}`)
			f.speechRequest(t, peer, freshStart, freshReply)
		})
	}
}

// This isolates the Stop history event from a newer input's separate provenance
// fence. Stop B must not itself target A's presentation, even when A is older.
func TestE2E_VoiceSessionStopHistoryTargetsOnlyOwningExecution(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	_ = f.device.conn.CloseNow()
	bridge, device, peer := voiceQuestionSelector(t, f, f.readLiveManager(t, "baseline after device close"))
	observer := f.stack.dialRPC(f.ctx, t)
	if _, err := observer.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: f.ref, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	const reply = "STOP-OTHER-OUTPUT-263"
	f.admit(t, "STOP-OTHER-INPUT-263", false)
	f.next(t).RespondToolCall("communicate", communicateArgs(reply))
	completed := f.waitRead(t, "older execution completed", func(read appwire.ThreadReadResponse) bool {
		return read.Thread.Evener.ActiveTurnID == "" && voiceCorrectionItem(read, reply).ID != ""
	})
	source := voiceCorrectionItem(completed, reply)
	if err := bridge.selectSpeech(completed); err != nil {
		t.Fatal(err)
	}
	start := voiceJourneyEvent(t, device, "speech_start")
	old := f.speechRequest(t, peer, start, reply)
	voiceCorrectionAudio(peer, old, "stop-other-response", "stop-other-item", "AQACAA==")
	voiceStopSelectorSetup(t, f, bridge)
	select {
	case event := <-bridge.provider.Events():
		if err := bridge.providerEvent(event); err != nil {
			t.Fatal(err)
		}
	case <-f.ctx.Done():
		t.Fatal("older execution audio never arrived")
	}
	voiceJourneyEvent(t, device, "audio")
	f.admit(t, "STOP-OTHER-ACTIVE-269", false)
	held := f.next(t)
	execution := f.read(t).Thread.Evener.ActiveTurnID
	if execution == "" || execution == source.TurnID {
		t.Fatal("Stop target is not a distinct execution")
	}
	voiceStopExecution(t, f, held, execution)
	update := voiceStopNotification(t, f, observer, execution)
	if err := bridge.applySpeechHistoryUpdate(update); err != nil {
		t.Fatal(err)
	}
	if bridge.delivery == nil || bridge.delivery.ID != old.ID || bridge.generation != old.PresentationGeneration || f.delivery(t, old.ID).Interrupted {
		t.Fatal("Stop of another execution retired older speech")
	}
	// Ordered audio after the processed notification proves the unrelated
	// delivery was not fenced at either the device or provider boundary.
	voiceCorrectionDelta(peer, "stop-other-response", "stop-other-item", "AwAEAA==")
	select {
	case event := <-bridge.provider.Events():
		if err := bridge.providerEvent(event); err != nil {
			t.Fatal(err)
		}
	case <-f.ctx.Done():
		t.Fatal("other execution's speech was fenced")
	}
	audio := voiceJourneyEvent(t, device, "audio")
	if audio["deliveryId"] != old.ID || audio["pcm"] != "AwAEAA==" {
		t.Fatal("unrelated Stop changed the older delivery")
	}
}

func TestVoiceSpeechInterruptionRequiresInterruptedStatus(t *testing.T) {
	bridge := &voiceBridge{}
	if err := bridge.applyInterruptedTurns([]appwire.Turn{
		{ID: "completed", Status: appwire.TurnStatusCompleted},
		{ID: "failed", Status: appwire.TurnStatusFailed},
		{ID: "working", Status: appwire.TurnStatusInProgress},
		{ID: "stopped", Status: appwire.TurnStatusInterrupted},
	}); err != nil {
		t.Fatal(err)
	}
	if len(bridge.interruptedTurns) != 1 || !bridge.interruptedTurns["stopped"] {
		t.Fatalf("Stop suppression broadened beyond interrupted executions: %v", bridge.interruptedTurns)
	}
}

func voiceStopSelectorSetup(t *testing.T, f *voiceCorrectionStack, bridge *voiceBridge) {
	t.Helper()
	select {
	case result := <-bridge.work:
		if result.err != nil {
			t.Fatal(result.err)
		}
		bridge.workCancel()
		bridge.workCancel, bridge.workKind = nil, ""
	case <-f.ctx.Done():
		t.Fatal("selected speech did not complete provider setup")
	}
}

func voiceStopNotification(t *testing.T, f *voiceCorrectionStack, client *appwire.Client, execution string) appwire.HistoryUpdatedParams {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	for {
		select {
		case notification, ok := <-client.Notifications():
			if !ok {
				t.Fatal("history subscription closed before terminal notification")
			}
			if notification.Method != appwire.NotifyHistoryUpdated {
				continue
			}
			var update appwire.HistoryUpdatedParams
			if err := json.Unmarshal(notification.Params, &update); err != nil {
				t.Fatal(err)
			}
			for _, turn := range update.Turns {
				if update.Ref == f.ref && turn.ID == execution && turn.Status == appwire.TurnStatusInterrupted {
					return update
				}
			}
		case <-ctx.Done():
			t.Fatal("accepted Stop did not publish interrupted execution metadata")
		}
	}
}

// playReply admits input, answers the model's first request with a
// send_and_continue reply, and returns the held execution call still active.
func playReply(t *testing.T, f *voiceCorrectionStack, input, reply string) *fakellm.Call {
	t.Helper()
	f.admit(t, input, false)
	voiceStopContinue(f.next(t), reply)
	return f.next(t)
}

func TestE2E_VoiceSessionStopRecoversRelayGap(t *testing.T) {
	for _, phase := range []string{"playing", "session", "response"} {
		t.Run(phase, func(t *testing.T) { voiceStopRelayGap(t, phase) })
	}
}

func TestE2E_VoiceSessionStopRecoversRelayGapWithSavedHistory(t *testing.T) {
	voiceStopRelayGapOn(t, "playing", true)
}

// A renewal read that meets a retryable outage must not be answered from saved
// history: that daemonless response fails authority validation and closes the
// bridge, interrupting unfinished speech. The hook forces the exact read
// failure the relay produces, with saved history present.
func TestE2E_VoiceSessionStopRenewSurvivesRelayGapWithSavedHistory(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	var armed, failed atomic.Bool
	gap, _ := voiceStopRecoveryHub(t, f, nil, true, func(context.Context, appwire.ThreadReadParams) error {
		if armed.Load() {
			failed.Store(true)
			return appwire.RetryableSessionUnavailable("relay connection ended before route publication")
		}
		return nil
	})
	_ = gap
	const reply = "STOP-RENEW-LIVE-285"
	_ = playReply(t, f, "STOP-RENEW-LIVE-INPUT-285", reply) // The held execution stays active.
	peer, old := voiceStartSpeech(t, f, reply)
	voiceCorrectionAudio(peer, old, "renew-saved-response", "renew-saved-item", base64.StdEncoding.EncodeToString(make([]byte, 960)))
	voiceJourneyEvent(t, f.device, "audio")

	armed.Store(true)
	f.device.send(`{"type":"renew"}`)
	deadline := time.Now().Add(5 * time.Second)
	for !failed.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !failed.Load() {
		t.Fatal("renewal read did not reach the outage hook")
	}
	deadline = time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if f.delivery(t, old.ID).Interrupted {
			t.Fatal("a renewal read during an outage was served saved history and interrupted speech")
		}
		time.Sleep(10 * time.Millisecond)
	}
	armed.Store(false)
	f.device.send(`{"type":"renew"}`)
	if event := f.device.read(); event["type"] != "renewed" {
		t.Fatalf("next renewal did not complete after the outage: %v", event)
	}
}

// A renewal read that loses its relay and then blocks through the hub's retry
// budget must keep the retryable outage; the budget's DeadlineExceeded would
// close the bridge and interrupt unfinished speech.
func TestE2E_VoiceSessionStopRenewSurvivesRetryBudgetExpiry(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	var armed atomic.Bool
	entered := make(chan struct{}, 1)
	gap, _ := voiceStopRecoveryHub(t, f, nil, true, func(ctx context.Context, _ appwire.ThreadReadParams) error {
		if !armed.Load() {
			return nil
		}
		if _, budgeted := ctx.Deadline(); !budgeted {
			// The first attempt carries the bridge's unbudgeted context. It must
			// report the outage instead of blocking here: any armed read may
			// reach this hook, and blocking the run loop's own context would
			// hang the test instead of exercising the retry budget.
			return appwire.RetryableSessionUnavailable("relay connection ended before route publication")
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	})
	_ = gap
	const reply = "STOP-RENEW-BUDGET-286"
	_ = playReply(t, f, "STOP-RENEW-BUDGET-INPUT-286", reply) // The held execution stays active.
	peer, old := voiceStartSpeech(t, f, reply)
	voiceCorrectionAudio(peer, old, "renew-budget-response", "renew-budget-item", base64.StdEncoding.EncodeToString(make([]byte, 960)))
	voiceJourneyEvent(t, f.device, "audio")

	armed.Store(true)
	f.device.send(`{"type":"renew"}`)
	testwait.Receive(t, "the renewal retry to reach the held reconnection", entered)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if f.delivery(t, old.ID).Interrupted {
			t.Fatal("retry-budget expiry replaced the retryable outage and interrupted speech")
		}
		time.Sleep(10 * time.Millisecond)
	}
	armed.Store(false)
	f.device.send(`{"type":"renew"}`)
	if event := f.device.read(); event["type"] != "renewed" {
		t.Fatalf("next renewal did not complete after the budget expiry: %v", event)
	}
}

// A renewal read held by a reconnecting relay must not block the run loop:
// playback receipts sent every 200ms fill the eight-entry control queue, and
// readControls cancels the bridge, interrupting speech before the outage
// handler can preserve it.
func TestE2E_VoiceSessionStopRenewSurvivesReceiptBacklog(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	var armed atomic.Bool
	var renewCalls, inFlight, maxInFlight atomic.Int32
	gap, _ := voiceStopRecoveryHub(t, f, nil, true, func(_ context.Context, params appwire.ThreadReadParams) error {
		if !armed.Load() {
			return nil
		}
		// Only renewal reads take part in renewal single-flight; a history,
		// reconciliation, or subscription read may run beside one.
		if params.IncludeTurns || params.Subscribe {
			return nil
		}
		active := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			peak := maxInFlight.Load()
			if active <= peak || maxInFlight.CompareAndSwap(peak, active) {
				break
			}
		}
		// Hold the first renewal like a reconnecting relay while receipts
		// arrive; a renewal coalesced behind it runs at once.
		if renewCalls.Add(1) == 1 {
			time.Sleep(3 * time.Second)
		}
		return nil
	})
	_ = gap
	const reply = "STOP-RENEW-BACKLOG-287"
	_ = playReply(t, f, "STOP-RENEW-BACKLOG-INPUT-287", reply) // The held execution stays active.
	peer, old := voiceStartSpeech(t, f, reply)
	const response, item = "renew-backlog-response", "renew-backlog-item"
	voiceCorrectionAudio(peer, old, response, item, base64.StdEncoding.EncodeToString(make([]byte, 960)))
	voiceJourneyEvent(t, f.device, "audio")

	armed.Store(true)
	f.device.send(`{"type":"renew"}`)
	const receipts = 9 // the ninth overflows the eight-entry control queue
	for i := int64(1); i <= receipts; i++ {
		if i == 5 {
			// The device resends renew on its own cadence; it must run after
			// the held read, never beside it.
			f.device.send(`{"type":"renew"}`)
		}
		f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":%d}`, old.ID, old.PresentationGeneration, item, 200+i))
		time.Sleep(200 * time.Millisecond)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if f.delivery(t, old.ID).Interrupted {
			t.Fatal("a playback-receipt backlog cancelled the bridge during a held renewal")
		}
		time.Sleep(10 * time.Millisecond)
	}
	armed.Store(false)
	for i := range 2 {
		if event := f.device.read(); event["type"] != "renewed" {
			t.Fatalf("renewal %d did not complete after the receipt backlog: %v", i+1, event)
		}
	}
	// A relay retry or a later renewal may add reads, so the count is a lower
	// bound: the held read and its coalesced successor must both have run.
	// Single-flight, asserted next, is the coalescing guarantee.
	if got := renewCalls.Load(); got < 2 {
		t.Fatalf("renewal reads = %d, want at least the held read and its coalesced successor", got)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("renewal reads in flight = %d, want 1", got)
	}
	f.waitDelivery(t, old.ID, func(d hubcore.SpeechDelivery) bool {
		for _, received := range d.Items {
			if received.ItemID == item {
				return received.PlayedSamples == 200+receipts
			}
		}
		return false
	})
	if f.delivery(t, old.ID).Interrupted {
		t.Fatal("speech was interrupted after a held renewal")
	}
}

// A renewal queued behind a held read must start only after that read's result
// is applied, never beside it. The forced ordering releases the held read
// explicitly and observes the successor's read start.
func TestE2E_VoiceSessionStopRenewQueuedReadStaysSingleFlight(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	var armed atomic.Bool
	var inFlight, maxInFlight, reads atomic.Int32
	entered := make(chan struct{}, 1)
	second := make(chan struct{}, 1)
	release := make(chan struct{})
	gap, _ := voiceStopRecoveryHub(t, f, nil, true, func(_ context.Context, params appwire.ThreadReadParams) error {
		if !armed.Load() || params.IncludeTurns || params.Subscribe {
			return nil
		}
		active := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			peak := maxInFlight.Load()
			if active <= peak || maxInFlight.CompareAndSwap(peak, active) {
				break
			}
		}
		if reads.Add(1) == 1 {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return nil
		}
		select {
		case second <- struct{}{}:
		default:
		}
		return nil
	})
	_ = gap
	const reply = "STOP-RENEW-QUEUE-288"
	_ = playReply(t, f, "STOP-RENEW-QUEUE-INPUT-288", reply) // The held execution stays active.
	peer, old := voiceStartSpeech(t, f, reply)
	const response, item = "renew-queue-response", "renew-queue-item"
	voiceCorrectionAudio(peer, old, response, item, base64.StdEncoding.EncodeToString(make([]byte, 960)))
	voiceJourneyEvent(t, f.device, "audio")

	armed.Store(true)
	f.device.send(`{"type":"renew"}`)
	testwait.Receive(t, "the first renewal read to start", entered)
	// Let the run loop process the second renew while the first read is held.
	f.device.send(`{"type":"renew"}`)
	// Controls are processed in order. Once this receipt's durable update is
	// visible, the run loop has already processed the renew sent before it and
	// queued it behind the held read.
	f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":%d}`, old.ID, old.PresentationGeneration, item, 120))
	f.waitDelivery(t, old.ID, func(d hubcore.SpeechDelivery) bool {
		for _, received := range d.Items {
			if received.ItemID == item {
				return received.PlayedSamples == 120
			}
		}
		return false
	})
	close(release)
	testwait.Receive(t, "the queued renewal read to start after the held read finished", second)
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("renewal reads in flight = %d, want 1 through the queued read", got)
	}
	for i := range 2 {
		if event := f.device.read(); event["type"] != "renewed" {
			t.Fatalf("renewal %d did not complete: %v", i+1, event)
		}
	}
	armed.Store(false)
	if f.delivery(t, old.ID).Interrupted {
		t.Fatal("speech was interrupted during the queued renewal")
	}
}

func voiceStopRelayGap(t *testing.T, phase string) {
	t.Helper()
	voiceStopRelayGapOn(t, phase, false)
}

func voiceStopRelayGapOn(t *testing.T, phase string, savedHistory bool) {
	t.Helper()
	f := newVoiceCorrectionStack(t)
	gap, observer := voiceStopRecoveryHub(t, f, nil, savedHistory, nil)
	const reply = "STOP-RELAY-OUTPUT-281"
	held := playReply(t, f, "STOP-RELAY-INPUT-281", reply)
	start := voiceJourneyEvent(t, f.device, "speech_start")
	var peer realtimePeer
	if phase == "session" {
		select {
		case peer = <-f.peers:
		case <-f.ctx.Done():
			t.Fatal("provider did not connect")
		}
		if peer.read()["type"] != "session.update" {
			t.Fatal("provider setup not reached")
		}
	} else {
		peer = f.openSpeaker(t)
		f.speechRequest(t, peer, start, reply)
	}
	old := f.delivery(t, start["deliveryId"].(string))
	const response, item = "stop-relay-response", "stop-relay-item"
	if phase == "playing" {
		voiceCorrectionAudio(peer, old, response, item, base64.StdEncoding.EncodeToString(make([]byte, 960)))
		voiceJourneyEvent(t, f.device, "audio")
		f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":240}`, old.ID, old.PresentationGeneration, item))
		f.waitDelivery(t, old.ID, func(d hubcore.SpeechDelivery) bool { return len(d.Items) == 1 && d.Items[0].PlayedSamples == 240 })
	}
	running := f.read(t)
	source := voiceCorrectionItem(running, reply)
	if source.TurnID == "" || source.TurnID != running.Thread.Evener.ActiveTurnID {
		t.Fatal("playing speech is not owned by held execution")
	}
	gap.drop(t)
	select {
	case <-gap.redial:
	case <-f.ctx.Done():
		t.Fatal("real relay did not try to recover its closed daemon connection")
	}
	voiceStopExecution(t, f, held, source.TurnID)
	if f.delivery(t, old.ID).Interrupted {
		t.Fatal("Stop reached voice before relay recovery, gap scenario not established")
	}
	gap.resume()
	voiceStopWaitResync(t, f, observer, running.Thread.ID)
	t.Logf("real daemon connection dropped and redial held through accepted Stop of %s, relay resync observed, provider phase=%s with no completion or acknowledgement release", source.TurnID, phase)
	if phase == "playing" {
		voiceStopFence(t, f, old)
		voiceStopProvider(t, peer, old, response, item, false)
		return
	}
	// This combined retirement/close budget is below the provider timeout.
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	limited := *f
	limited.ctx = ctx
	voiceStopFence(t, &limited, old)
	_, _, err := peer.conn.Read(ctx)
	if err == nil || ctx.Err() != nil {
		t.Fatal("recovery still waits for provider acknowledgement")
	}
}

func TestE2E_VoiceSessionStopResyncAlonePreservesSpeech(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	var hold atomic.Bool
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	releaseRead := func() { once.Do(func() { close(release) }) }
	defer releaseRead()
	gap, observer := voiceStopRecoveryHub(t, f, func() {
		if hold.Load() {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
	}, false, nil)
	const reply = "STOP-RESYNC-ONLY-OUTPUT-283"
	_ = playReply(t, f, "STOP-RESYNC-ONLY-INPUT-283", reply) // The actual execution stays active throughout recovery.
	start := voiceJourneyEvent(t, f.device, "speech_start")
	var peer realtimePeer
	select {
	case peer = <-f.peers:
	case <-f.ctx.Done():
		t.Fatal("provider did not connect")
	}
	if peer.read()["type"] != "session.update" {
		t.Fatal("provider setup not reached")
	}
	running := f.read(t)
	hold.Store(true)
	gap.drop(t)
	select {
	case <-gap.redial:
	case <-f.ctx.Done():
		t.Fatal("relay never redialed")
	}
	gap.resume()
	voiceStopWaitResync(t, f, observer, running.Thread.ID)
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("resync did not start an authoritative read while provider setup was pending")
	}
	peer.ctx = ctx
	peer.send(`{"type":"session.updated","session":{"type":"realtime","audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":null},"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"marin"}},"tools":[],"output_modalities":["text"]}}`)
	old := f.speechRequest(t, peer, start, reply)
	voiceCorrectionAudio(peer, old, "resync-only-response", "resync-only-item", "AQACAA==")
	device := f.device
	device.ctx = ctx
	audio := voiceJourneyEvent(t, device, "audio")
	if audio["deliveryId"] != old.ID || audio["generation"] != float64(old.PresentationGeneration) || f.delivery(t, old.ID).Interrupted {
		t.Fatal("resync alone silenced speech or blocked it behind the held history read")
	}
	t.Log("provider setup and device audio progressed while the recovery read was held, without any Stop")
	releaseRead()
	voiceCorrectionDone(peer, old, "resync-only-response", "resync-only-item")
	voiceJourneyEvent(t, device, "speech_end")
	voiceJourneyEvent(t, device, "delivery_end")
}

func TestVoiceSpeechRecoveryHintsRequireAuthoritativeRead(t *testing.T) {
	for _, kind := range []string{"ref-only", "matching", "other-ref", "other-thread", "epoch", "incarnation", "boot"} {
		t.Run(kind, func(t *testing.T) {
			delivery := &hubcore.SpeechDelivery{ID: "speaking", PresentationGeneration: 7}
			b := &voiceBridge{binding: hubcore.VoiceBinding{Ref: "local:manager"}, historyThreadID: "manager", historyBoot: "boot", historyEpoch: 3, history: appwire.SnapshotIdentity{Incarnation: "history"}, delivery: delivery, deliveryTurnID: "execution", generation: 7}
			wantRead := true
			switch kind {
			case "ref-only", "matching", "other-ref", "other-thread":
				params := appwire.ThreadResyncParams{Ref: b.binding.Ref, ThreadID: b.historyThreadID}
				switch kind {
				case "ref-only":
					params.ThreadID = ""
				case "other-ref":
					params.Ref += "-other"
					wantRead = false
				case "other-thread":
					params.ThreadID += "-other"
					wantRead = false
				}
				b.applySpeechResync(params)
			default:
				params := appwire.HistoryUpdatedParams{Ref: b.binding.Ref, ThreadID: b.historyThreadID, BootGeneration: b.historyBoot, Epoch: b.historyEpoch, Snapshot: b.history, Turns: []appwire.Turn{{ID: "execution", Status: appwire.TurnStatusInterrupted}}}
				switch kind {
				case "epoch":
					params.Epoch++
				case "incarnation":
					params.Snapshot.Incarnation += "-new"
				case "boot":
					params.BootGeneration += "-new"
				}
				if err := b.applySpeechHistoryUpdate(params); err != nil {
					t.Fatal(err)
				}
			}
			if b.reconcile != wantRead || b.delivery != delivery || b.generation != 7 || b.retiring != nil || len(b.interruptedTurns) != 0 {
				t.Fatal("recovery hint changed speech authority or requested the wrong refresh")
			}
		})
	}
}

func voiceStopWaitResync(t *testing.T, f *voiceCorrectionStack, observer *appwire.Client, threadID string) {
	t.Helper()
	for {
		select {
		case notification := <-observer.Notifications():
			if notification.Method != appwire.NotifyEvenerThreadResync {
				continue
			}
			var params appwire.ThreadResyncParams
			if err := json.Unmarshal(notification.Params, &params); err != nil {
				t.Fatal(err)
			}
			if params.Ref != f.ref || (params.ThreadID != "" && params.ThreadID != threadID) {
				t.Fatalf("recovery resync did not name bound manager: got=%+v ref=%q thread=%q", params, f.ref, threadID)
			}
			return
		case <-f.ctx.Done():
			t.Fatal("real relay did not broadcast resync")
		}
	}
}
