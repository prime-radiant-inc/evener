package agent

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestClientMutation_StartReceiptTurnIDIsOutsideTheEntryIndexNamespace (kata
// rk09) checks the same invariant through the public path a browser takes to
// answer a pending ask, so a reservation site that mints its own id instead
// of going through reserveClientMutationTurnID cannot reintroduce the
// collision unnoticed.
func TestClientMutation_StartReceiptTurnIDIsOutsideTheEntryIndexNamespace(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	sess.SetClientMutationStartWakeFunc(func() {})

	response, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "namespace-check",
		Input:            []appwire.InputItem{{Type: "text", Text: "answer"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if response.Receipt.TurnID == "" {
		t.Fatal("start receipt carried no turn id")
	}
	for entryIndex := 1; entryIndex <= 500; entryIndex++ {
		if response.Receipt.TurnID == fmt.Sprintf("turn_%d", entryIndex) {
			t.Fatalf("start receipt turn id %q is the id transcript entry %d carries", response.Receipt.TurnID, entryIndex)
		}
	}
}
