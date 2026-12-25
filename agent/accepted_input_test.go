package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

// runAcceptedInput runs every accepted start and queued message, as the serve
// loop does after a wake, and returns the refusal that stopped it, if any.
func runAcceptedInput(s *Session) error {
	for {
		_, ran, err := s.ProcessClientMutationStart(context.Background(), nil)
		if !ran && err == nil {
			_, ran, err = s.ProcessPendingUserInput(context.Background(), nil)
		}
		if err != nil || !ran {
			return err
		}
	}
}

func acceptStart(t *testing.T, s *Session, id string) {
	t.Helper()
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: id, ExpectedInstanceID: s.ID(),
		Input: []appwire.InputItem{{Type: "text", Text: id}},
	}); err != nil {
		t.Fatal(err)
	}
}
