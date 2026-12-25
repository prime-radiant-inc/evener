package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// A watch that is mid-teardown (its final frames still flushing) is still a
// watch the owner can look up and clear by id, but only for the sessions it is
// visible to.
func TestHasWatchIDSeesAWatchWhoseFinalFramesAreStillFlushing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		receiver string
		want     bool
	}{
		{"watch with no receiver session", "", true},
		{"watch received by this session", testOwnerSessionID, true},
		{"watch received by another session", "other-session", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			cfg := &watchConfig{
				watchID:           "watch-flushing",
				sourcePublic:      "self",
				target:            "job_history",
				receiverSessionID: tc.receiver,
				createdAt:         frozenTestTime,
			}
			jm.mu.Lock()
			jm.terminalFlush = map[*watchConfig]bool{cfg: true}
			jm.mu.Unlock()

			got, err := jm.hasWatchID(cfg.watchID)
			if err != nil || got != tc.want {
				t.Fatalf("hasWatchID = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
		})
	}
}

// Clearing a watch that is not live reads the durable record. When the store
// cannot be read the clear fails with the store's error and nothing is cleared.
func TestClearWatchByIDReportsAStoreThatCannotBeRead(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	_, err := jm.clearWatchByID("watch-missing-from-runtime")
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("clearWatchByID error = %v, want ErrStoreClosed", err)
	}
}
