package hub

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// Voice input completing while a manager turn is still live must land as one
// steering item, never as a canonical user message: the bridge submits
// turn/steer whenever its pre-submit read shows a non-empty ActiveTurnID, and
// the transcript presents the steered text under the steering envelope with
// human attribution, user provenance and the admitted input's lineage. The
// sibling presentation test pins the idle half of this boundary (turn/start
// projecting a userMessage); this pins the live half.
func TestE2E_VoiceSteerPresentsSteeringEnvelope(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	const heldInput = "STEER-ENVELOPE-HELD-INPUT-211"
	const heldReply = "STEER-ENVELOPE-HELD-REPLY-213"
	const utterance = "STEER-ENVELOPE-SPOKEN-REFERENCE-223"
	f.admit(t, heldInput, false)
	held := f.next(t) // Hold the model response so the manager turn stays live.
	f.waitRead(t, "manager turn active before speech", func(read appwire.ThreadReadResponse) bool {
		return read.Thread.Evener.ActiveTurnID != ""
	})
	f.device.send(`{"type":"input_start","sequence":1}`)
	peer, started := voiceJourneyTalk(f.ctx, t, f.device.conn, f.peers)
	turnID, _ := started["turnId"].(string)
	voiceBargeInterpret(t, peer, f.device, turnID, utterance)
	voiceJourneyEvent(t, f.device, "intent")
	intent, err := f.journal.Intent(f.ctx, turnID)
	if err != nil || intent.State != hubcore.VoiceIntentAccepted || intent.Text != utterance {
		t.Fatalf("live-manager speech was not admitted: %+v %v", intent, err)
	}
	if intent.Method != appwire.MethodTurnSteer {
		t.Fatalf("bridge submitted live-manager speech as %s, want %s", intent.Method, appwire.MethodTurnSteer)
	}
	held.RespondToolCall("communicate", communicateArgs(heldReply))
	steered := f.next(t)
	if !steered.Contains(utterance) {
		t.Fatal("steered speech never reached the manager's model context")
	}
	read := f.waitRead(t, "steering item projected", func(read appwire.ThreadReadResponse) bool {
		for _, turn := range read.Thread.Turns {
			for _, item := range turn.Items {
				if item.ClientMutationID == intent.MutationID {
					return true
				}
			}
		}
		return false
	})
	var shapes []string
	var envelope appwire.ThreadItem
	for _, turn := range read.Thread.Turns {
		for _, item := range turn.Items {
			if item.ClientMutationID == intent.MutationID {
				shapes = append(shapes, item.Type)
				envelope = item
			}
		}
	}
	if len(shapes) != 1 || shapes[0] != "steering" {
		t.Fatalf("steered speech projected shapes %v, want exactly one steering item", shapes)
	}
	if envelope.Text != utterance || envelope.ID == "" || envelope.TurnID == "" || envelope.Status != appwire.TurnStatusCompleted {
		t.Fatalf("steering item lost its text, identity or completion: %+v", envelope)
	}
	if envelope.Actor == nil || envelope.Actor.Kind != "human" || envelope.Source != events.SteeringSourceUser || envelope.SteeringKind != "" {
		t.Fatalf("steering item lost its user attribution: %+v", envelope)
	}
	if want := []string{"client:" + intent.MutationID}; !slices.Equal(envelope.ConversationInputIDs, want) {
		t.Fatalf("steering item lost its admitted input lineage: got %v, want %v", envelope.ConversationInputIDs, want)
	}
	steered.RespondToolCall("communicate", communicateArgs("STEER-ENVELOPE-SETTLED-229"))
}
