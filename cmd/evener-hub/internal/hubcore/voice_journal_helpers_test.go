package hubcore

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

func reopenVoiceJournal(t *testing.T, journal *VoiceJournal, root string) *VoiceJournal {
	t.Helper()
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewVoiceJournal(root)
	if err != nil {
		t.Fatal(err)
	}
	return reopened
}

func voiceJournalFixture(t *testing.T) (*VoiceJournal, string, VoiceBinding) {
	t.Helper()
	root := t.TempDir()
	j, err := NewVoiceJournal(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	b := VoiceBinding{ID: "b", DeviceID: "d", Ref: "local:chief", InstanceID: "instance", Epoch: "epoch", ExpiresAt: time.Now().Add(time.Hour), Active: true}
	if err := j.CreateBinding(context.Background(), b, false); err != nil {
		t.Fatal(err)
	}
	return j, root, b
}

func voiceJournalPrepared(t *testing.T, j *VoiceJournal, b VoiceBinding, sequence int64) VoiceIntent {
	t.Helper()
	ctx := context.Background()
	turn, err := j.CreateTurn(ctx, b.ID, b.Epoch, sequence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.CommitTurnInput(ctx, turn.ID, "provider-"+turn.ID); err != nil {
		t.Fatal(err)
	}
	in, err := j.PrepareIntent(ctx, turn.ID, appwire.MethodTurnStart, " \t/opaque-"+turn.ID+"\n", "mutation-"+turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func voiceJournalDelivery(b VoiceBinding) SpeechDelivery {
	return SpeechDelivery{ID: "speech", BindingID: b.ID, Epoch: b.Epoch, InstanceID: b.InstanceID, CanonicalSourceItemID: "source-item", CanonicalText: "opaque-canonical-" + b.ID, OriginatingRequestID: "request", FrontierID: "frontier", RunGeneration: 7, PresentationGeneration: 9}
}
