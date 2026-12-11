package hub

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestRosterWaitingKeepsFixedEventVocabulary: the roster watch's event
// vocabulary is fixed — new, needs_you, error, disappeared, and the initial
// snapshot's idle state — so a row that rests at level waiting rides the
// snapshot's idle kind with its level carrying waiting, and neither gaining
// nor spending the wake source raises a delta event.
func TestRosterWaitingKeepsFixedEventVocabulary(t *testing.T) {
	t.Parallel()
	b := &attentionBroker{}
	identity := func(id string) (rosterIdentity, bool) {
		return rosterIdentity{Ref: "local:" + id, InstanceID: id}, true
	}
	publish := func(level string) {
		b.Publish(map[string]appwire.AttentionEntry{"01WAIT": {ID: "01WAIT", Level: level}}, identity)
	}
	publish("waiting")
	sub, err := b.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	initial := <-sub.Updates
	if !initial.Initial || len(initial.Events) != 1 {
		t.Fatalf("initial snapshot = %+v, want one row", initial)
	}
	if event := initial.Events[0]; event.Level != "waiting" || event.Kind != "idle" {
		t.Fatalf("initial event = %+v, want level waiting under the idle kind", event)
	}
	for _, level := range []string{"idle", "waiting"} {
		publish(level)
		select {
		case update := <-sub.Updates:
			t.Fatalf("publishing %q raised a roster delta: %+v", level, update)
		default:
		}
	}
}
