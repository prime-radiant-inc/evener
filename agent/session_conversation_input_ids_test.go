package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func newConversationInputSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
}

func TestConversationInputIDsIsolation(t *testing.T) {
	t.Parallel()
	s := newConversationInputSession(t)
	if got := s.conversationInputIDs("missing"); got != nil {
		t.Fatalf("missing mutation returned IDs: %v", got)
	}
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "input-719", Input: []appwire.InputItem{{Type: "text", Text: "opaque-719"}},
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"client:input-719"}
	first := s.conversationInputIDs("input-719")
	second := s.conversationInputIDs("input-719")
	if !slices.Equal(first, want) || !slices.Equal(second, want) {
		t.Fatalf("admitted input IDs: %v, %v", first, second)
	}
	first[0] = "changed-831"
	if !slices.Equal(second, want) || !slices.Equal(s.conversationInputIDs("input-719"), want) || !slices.Equal(s.clientMutations.Snapshot().Journal["input-719"].ConversationInputIDs, want) {
		t.Fatal("caller mutation changed another read or the committed journal")
	}
	if got := s.conversationInputIDs("missing"); got != nil {
		t.Fatalf("missing journal record returned IDs: %v", got)
	}
}

func TestConversationInputIDsWithoutMutation(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if got := s.conversationInputIDs("missing"); got != nil {
		t.Fatalf("absent store returned IDs: %v", got)
	}
	first := s.conversationInputIDs("")
	second := s.conversationInputIDs("")
	if len(first) != 1 || len(second) != 1 || first[0] == "" || second[0] == "" || first[0] == second[0] {
		t.Fatalf("direct inputs lack distinct identities: %v, %v", first, second)
	}
}

func TestConversationProvenance_AdmissionAndQueueRetirementAreAuthoritative(t *testing.T) {
	t.Parallel()
	s := newConversationInputSession(t)
	sampler, ok := any(s).(interface {
		ConversationProvenance() *appwire.ConversationProvenanceState
	})
	if !ok {
		t.Fatal("runtime has no authoritative conversation provenance snapshot")
	}
	before := sampler.ConversationProvenance()
	response, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "waiting-input", Input: []appwire.InputItem{{Type: "text", Text: "held until selected"}}})
	if err != nil {
		t.Fatal(err)
	}
	admitted := sampler.ConversationProvenance()
	if !admitted.Authoritative || admitted.Version != 1 || admitted.Revision <= before.Revision || !slices.Contains(admitted.AdmittedInputs, "client:waiting-input") || admitted.ConsumedFrontierID != "" {
		t.Fatalf("admission confused with consumption: %+v", admitted)
	}
	_, err = s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "cancel-input", Index: 0, ExpectedEntryID: response.Receipt.QueueEntryIDs[0]})
	if err != nil {
		t.Fatal(err)
	}
	retired := sampler.ConversationProvenance()
	if retired.Revision <= admitted.Revision || !slices.Contains(retired.RetiredInputs, "client:waiting-input") || !slices.Contains(retired.AdmittedInputs, "client:waiting-input") {
		t.Fatalf("explicit removal lost identity or retained impossible fence: %+v", retired)
	}
}

func TestConversationProvenance_LegacyPendingIdentityIsUnknown(t *testing.T) {
	t.Parallel()
	s := newConversationInputSession(t)
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "old", Input: []appwire.InputItem{{Type: "text", Text: "old pending input"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		record := snapshot.Journal["old"]
		record.ConversationInputIDs = nil
		snapshot.Journal["old"] = record
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if state := s.ConversationProvenance(); state.Authoritative {
		t.Fatalf("historical accepted input without identity synthesized known-empty: %+v", state)
	}
}
