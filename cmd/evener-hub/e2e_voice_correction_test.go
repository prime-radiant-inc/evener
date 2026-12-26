package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// The manager, mutations, transcript projection, notifications and journal are
// real. Only external model replies and the provider/device sockets are scripted.
func TestE2E_VoiceTypedCorrectionRetiresPlayingReply(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	const alpha = "CORRECTION-ALPHA-INPUT-79"
	const alphaReply = "CORRECTION-ALPHA-OUTPUT-79"
	const beta = "CORRECTION-BETA-INPUT-83"
	const betaReply = "CORRECTION-BETA-OUTPUT-83"
	f.admit(t, alpha, false)
	requestAlpha := f.next(t)
	if !requestAlpha.Contains(alpha) || requestAlpha.Contains(beta) {
		t.Fatal("Alpha model request has the wrong input")
	}
	requestAlpha.RespondToolCall("communicate", communicateArgs(alphaReply))
	f.waitRead(t, "Alpha committed and manager idle", func(read appwire.ThreadReadResponse) bool {
		return read.Thread.Evener.ActiveTurnID == "" && voiceCorrectionItem(read, alphaReply).ID != ""
	})
	start := voiceJourneyEvent(t, f.device, "speech_start")
	peer := f.openSpeaker(t)
	old := f.speechRequest(t, peer, start, alphaReply)
	const oldResponse, oldItem = "correction-response-alpha", "correction-item-alpha"
	oldPCM := base64.StdEncoding.EncodeToString(make([]byte, 960))
	voiceCorrectionAudio(peer, old, oldResponse, oldItem, oldPCM)
	audio := voiceJourneyEvent(t, f.device, "audio")
	if audio["pcm"] != oldPCM || audio["deliveryId"] != old.ID || audio["generation"] != float64(old.PresentationGeneration) {
		t.Fatal("old canonical delivery was not actually playing on the device")
	}
	// Simulated device rendering, not received/generated samples: play half.
	f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":240}`, old.ID, old.PresentationGeneration, oldItem))
	f.waitDelivery(t, old.ID, func(d hubcore.SpeechDelivery) bool {
		return len(d.Items) == 1 && d.Items[0].PlayedSamples == 240
	})
	betaID := f.admit(t, beta, false)
	requestBeta := f.next(t) // Hold the actual newer model response throughout the fence.
	if !requestBeta.Contains(beta) || !requestBeta.Contains(alpha) {
		t.Fatal("typed correction lost input or original manager context")
	}
	running := f.read(t)
	if running.Thread.Evener.ActiveTurnID == "" || !slices.Contains(running.Thread.Evener.ConversationProvenance.AdmittedInputs, "client:"+betaID) {
		t.Fatal("typed Beta was not admitted into the active original manager")
	}
	t.Logf("PLAYING reached: committed source=%s delivery=%s generation=%d, PCM received, played=240/480, Beta admission=%s, newer model reply held", old.CanonicalSourceItemID, old.ID, old.PresentationGeneration, betaID)

	// A timeout is a failing tripwire, never evidence of successful suppression.
	stopCtx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	_, raw, err := f.device.conn.Read(stopCtx)
	if err != nil {
		d := f.delivery(t, old.ID)
		after := f.read(t)
		t.Fatalf("typed-admission stop boundary: no device stop before newer output; interrupted=%t managerActive=%t sameInstance=%t: %v; cancel/truncate, late PCM and fresh speech assertions not reached", d.Interrupted, after.Thread.Evener.ActiveTurnID != "", after.Thread.Evener.InstanceID == f.instance, err)
	}
	var stop map[string]any
	if err := json.Unmarshal(raw, &stop); err != nil {
		t.Fatal(err)
	}
	minimum, _ := stop["generation"].(float64)
	if stop["type"] != "stop" || minimum <= float64(old.PresentationGeneration) {
		t.Fatalf("typed admission did not advance device minimum generation: %v", stop)
	}
	f.waitDelivery(t, old.ID, func(d hubcore.SpeechDelivery) bool { return d.Interrupted })
	after := f.read(t)
	if after.Thread.Evener.ActiveTurnID != running.Thread.Evener.ActiveTurnID {
		t.Fatal("speech interruption stopped or replaced manager work")
	}
	select {
	case <-requestBeta.Cancelled():
		t.Fatal("speech interruption cancelled the held manager model request")
	default:
	}

	cancelRequest := peer.read()
	if cancelRequest["type"] != "response.cancel" || cancelRequest["response_id"] != oldResponse {
		t.Fatalf("playing provider response was not cancelled: %v", cancelRequest)
	}
	peer.send(fmt.Sprintf(`{"type":"response.done","response":{"id":%q,"status":"cancelled","metadata":{"delivery_id":%q,"generation":%q},"output":[]}}`, oldResponse, old.ID, strconv.FormatUint(old.PresentationGeneration, 10)))
	truncate := peer.read()
	if truncate["type"] != "conversation.item.truncate" || truncate["item_id"] != oldItem || truncate["audio_end_ms"] != float64(10) || truncate["content_index"] != float64(0) {
		t.Fatalf("truncate did not use actual played watermark: %v", truncate)
	}
	peer.send(`{"type":"conversation.item.truncated","item_id":"` + oldItem + `","content_index":0,"audio_end_ms":10}`)
	// The fresh response and its terminal device event are ordered positive
	// barriers after this stale packet, not a timed assertion of silence.
	voiceCorrectionDelta(peer, oldResponse, oldItem, "//8=")
	requestBeta.RespondToolCall("communicate", communicateArgs(betaReply))
	freshStart := voiceJourneyEvent(t, f.device, "speech_start")
	fresh := f.speechRequest(t, peer, freshStart, betaReply)
	if fresh.PresentationGeneration < uint64(minimum) || fresh.ID == old.ID {
		t.Fatal("fresh speech reused a retired generation")
	}
	voiceCorrectionAudio(peer, fresh, "correction-response-beta", "correction-item-beta", "AQACAA==")
	voiceCorrectionDelta(peer, oldResponse, oldItem, "//8=")
	voiceCorrectionDone(peer, fresh, "correction-response-beta", "correction-item-beta")
	f.expectFinishedAudio(t, fresh, "AQACAA==")
	final := f.waitRead(t, "Beta committed and original manager idle", func(read appwire.ThreadReadResponse) bool {
		return read.Thread.Evener.ActiveTurnID == "" && voiceCorrectionItem(read, betaReply).ID != ""
	})
	if voiceCorrectionItem(final, alphaReply).ID != old.CanonicalSourceItemID {
		t.Fatal("interrupt deleted or replaced the old canonical text")
	}
	t.Log("typed correction stopped old playback without cancelling work; acknowledged cancel/truncate used played samples; late old PCM excluded through fresh delivery completion")
}

func TestE2E_VoiceLateReplyKeepsOriginatingRequestFrontier(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	const alpha = "LATE-ALPHA-INPUT-91"
	const beta = "LATE-BETA-INPUT-97"
	const alphaReply = "LATE-ALPHA-OUTPUT-91"
	const betaReply = "LATE-BETA-OUTPUT-97"
	alphaID := f.admit(t, alpha, false)
	requestAlpha := f.next(t)
	if !requestAlpha.Contains(alpha) || requestAlpha.Contains(beta) {
		t.Fatal("held actual Alpha request did not exclude Beta")
	}
	before := f.read(t)
	// Held-request frontiers are published only with the model response. The
	// independent expected set is opening + Alpha, both observed in its request.
	oldInputs := make(map[string]bool)
	for _, id := range before.Thread.Evener.ConversationProvenance.AdmittedInputs {
		oldInputs[id] = true
	}
	if len(oldInputs) != 2 || !oldInputs["client:"+alphaID] || !requestAlpha.Contains("CORRECTION-OPENING-61") {
		t.Fatal("held Alpha request lacks its observed admission identity")
	}
	betaID := f.admit(t, beta, true)
	admitted := f.waitRead(t, "Beta admitted while Alpha response held", func(read appwire.ThreadReadResponse) bool {
		return slices.Contains(read.Thread.Evener.ConversationProvenance.AdmittedInputs, "client:"+betaID)
	})
	if admitted.Thread.Evener.ActiveTurnID != before.Thread.Evener.ActiveTurnID {
		t.Fatal("Beta steer replaced Alpha's active manager turn")
	}
	args := communicateArgs(alphaReply)
	args["next"] = "send_and_continue"
	requestAlpha.RespondToolCall("communicate", args)
	requestBeta := f.next(t)
	if !requestBeta.Contains(beta) || !requestBeta.Contains(alpha) || requestBeta.PreviousToolCallID() != requestAlpha.ToolCallID() {
		t.Fatal("actual next request did not consume Beta after Alpha communicate")
	}
	incorporated := f.waitRead(t, "late Alpha canonical and Beta incorporated", func(read appwire.ThreadReadResponse) bool {
		return voiceCorrectionItem(read, alphaReply).ID != ""
	})
	alphaItem := voiceCorrectionItem(incorporated, alphaReply)
	p := alphaItem.ConversationProvenance
	if p == nil || p.RequestID == "" || p.FrontierID == "" || p.SourceItemID != alphaItem.ID || !maps.Equal(voiceCorrectionFrontier(t, incorporated.Thread.Evener.ConversationProvenance, p.FrontierID), oldInputs) {
		t.Fatalf("late Alpha output was relabelled with newer state: source=%s provenance=%+v expectedInputs=%v", alphaItem.ID, p, oldInputs)
	}
	newInputs := maps.Clone(oldInputs)
	newInputs["client:"+betaID] = true
	t.Logf("late-request boundary reached: Alpha committed=%s oldRequest=%s oldFrontier=%s, Beta admission=%s observed in actual next request", alphaItem.ID, p.RequestID, p.FrontierID, betaID)
	requestBeta.RespondToolCall("communicate", communicateArgs(betaReply))
	final := f.waitRead(t, "Beta canonical committed", func(read appwire.ThreadReadResponse) bool { return voiceCorrectionItem(read, betaReply).ID != "" })
	betaItem := voiceCorrectionItem(final, betaReply)
	q := betaItem.ConversationProvenance
	if q == nil || q.RequestID == p.RequestID || q.RequestID == "" || q.FrontierID == p.FrontierID || q.SourceItemID != betaItem.ID || !maps.Equal(voiceCorrectionFrontier(t, final.Thread.Evener.ConversationProvenance, q.FrontierID), newInputs) {
		t.Fatalf("Beta output lost its actual distinct request frontier: %+v", q)
	}
	t.Logf("Beta canonical committed=%s request=%s frontier=%s, exact input set includes Beta and old output excludes it", betaItem.ID, q.RequestID, q.FrontierID)
	// Any queued Alpha speech_start is read first and fails. Naturally absent
	// Alpha output is allowed, but its real durable text was proven above.
	start := voiceJourneyEvent(t, f.device, "speech_start")
	if start["canonicalText"] != betaReply {
		t.Fatalf("first speech source after typed Beta is obsolete: source=%v", start["sourceItemId"])
	}
	peer := f.openSpeaker(t)
	delivery := f.speechRequest(t, peer, start, betaReply)
	if delivery.CanonicalSourceItemID != betaItem.ID || delivery.OriginatingRequestID != q.RequestID || delivery.FrontierID != q.FrontierID || delivery.RunGeneration != q.RunGeneration {
		t.Fatalf("speech journal selected provenance other than actual projected Beta source: %+v", delivery)
	}
	voiceCorrectionAudio(peer, delivery, "late-response-beta", "late-item-beta", "AwAEAA==")
	voiceCorrectionDone(peer, delivery, "late-response-beta", "late-item-beta")
	f.expectFinishedAudio(t, delivery, "AwAEAA==")
	if voiceCorrectionItem(final, alphaReply).ID != alphaItem.ID {
		t.Fatal("suppression removed old canonical output")
	}
	t.Log("late Alpha stayed canonical with its original request frontier; only the actual Beta-consuming request became generated speech")
}
