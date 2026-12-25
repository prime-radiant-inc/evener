package hub

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// journaledClearSource stands for a daemon whose journal holds the receipt of a
// Clear it already carried out.
type journaledClearSource struct {
	*scriptedAppSource
	asked int
}

func (s *journaledClearSource) ClearThread(_ context.Context, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	s.asked++
	return appwire.ThreadClearResponse{Receipt: appwire.MutationReceipt{
		ClientMutationID: params.ClientMutationID, Disposition: appwire.MutationDispositionReplayed,
	}}, nil
}

// A client holds everything behind a mutation it cannot match an answer to, so
// a refusal of a named mutation has to carry its name and its outcome.
func TestUnavailableActionRefusesItsMutationByName(t *testing.T) {
	const id = "m1"
	for name, act := range map[string]func(*appsource.Registry) error{
		"clear": func(sources *appsource.Registry) error {
			_, err := clearThreadControl(t.Context(), hubcore.WebConfig{}, sources, appwire.ThreadClearParams{Ref: "far:t1", ClientMutationID: id, ExpectedInstanceID: "t1"})
			return err
		},
		"note": func(sources *appsource.Registry) error {
			_, err := setNotesHumanWithResume(t.Context(), hubcore.WebConfig{}, sources, appwire.NotesHumanSetParams{Ref: "far:t1", ClientMutationID: id, ExpectedInstanceID: "t1"})
			return err
		},
		"url": func(sources *appsource.Registry) error {
			_, err := removeURLWithResume(t.Context(), hubcore.WebConfig{}, sources, appwire.UrlsRemoveParams{Ref: "far:t1", ClientMutationID: id, ExpectedInstanceID: "t1"})
			return err
		},
		"fork": func(sources *appsource.Registry) error {
			_, err := forkRemoteThread(t.Context(), hubcore.WebConfig{}, sources, appwire.ThreadForkParams{Ref: "far:t1", ClientMutationID: id, SourceItemKey: "k1"})
			return err
		},
	} {
		for status, want := range map[string]appwire.RetryDisposition{
			appwire.ThreadStatusActive: appwire.RetryDispositionNone,
			// A closed session's daemon is on its way out, and the next offer
			// resumes the session.
			appwire.ThreadStatusClosed: appwire.RetryDispositionAutomatic,
		} {
			t.Run(name+" "+status, func(t *testing.T) {
				sources := appsource.NewRegistry()
				sources.Add(&scriptedAppSource{id: "far", thread: appwire.Thread{
					ID: "t1", Status: appwire.ThreadStatus{Type: status}, Evener: appwire.EvenerThread{InstanceID: "t1"},
				}})
				data, ok := typedWireErrorData(act(sources))
				if !ok || data.ClientMutationID != id || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.RetryDisposition != want {
					t.Fatalf("refusal data = %+v, want %s not accepted, retry %q", data, id, want)
				}
			})
		}
	}
}

func TestUnavailableActionWithoutMutationNamesNoOutcome(t *testing.T) {
	sources := appsource.NewRegistry()
	sources.Add(&scriptedAppSource{id: "far"})
	data, ok := typedWireErrorData(compactThreadWithResume(t.Context(), hubcore.WebConfig{}, sources, appwire.ThreadCompactStartParams{Ref: "far:t1"}))
	if !ok || data != (appwire.ErrorData{EvenerErrorInfo: appwire.ErrorActionUnavailable}) {
		t.Fatalf("refusal data = %+v, want the bare category", data)
	}
}

// A Clear offered again after its answer was lost meets the conversation that
// it started. That one may be busy, and it was cleared all the same.
func TestRepeatedClearReachesTheJournalOfABusyReplacement(t *testing.T) {
	source := &journaledClearSource{scriptedAppSource: &scriptedAppSource{id: "far", thread: appwire.Thread{
		ID: "t2", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}, Evener: appwire.EvenerThread{InstanceID: "t2"},
	}}}
	sources := appsource.NewRegistry()
	sources.Add(source)
	response, err := clearThreadControl(t.Context(), hubcore.WebConfig{}, sources, appwire.ThreadClearParams{Ref: "far:t1", ClientMutationID: "m1", ExpectedInstanceID: "t1"})
	if err != nil || source.asked != 1 || response.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("response = %+v, err = %v, asked = %d; want the journal's receipt", response.Receipt, err, source.asked)
	}
}
