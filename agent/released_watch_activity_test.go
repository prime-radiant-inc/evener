package agent

import (
	"slices"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

// Nothing proves a watch armed once the runtime that holds it is released, so
// an open list of watches must be told to read again.
func TestReleaseOfARuntimeInvalidatesItsWatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := make(chan events.SessionEvent, 16)
		released := &Session{id: "helper", events: stream}
		released.jobManager = &jobManager{sessionID: "helper", retirementOwner: released, watches: map[watchKey]*watchConfig{
			{}: {watchID: "watch"},
		}}
		released.jobManager.publishReleasedWatches()
		synctest.Wait()
		for len(stream) > 0 {
			change, ok := (<-stream).Data.(events.SessionActivityChangedData)
			if ok && change.SessionID == "helper" && slices.Contains(change.Resources, appwire.SessionActivityResourceWatches) {
				return
			}
		}
		t.Fatal("the release of an armed watch went unsaid")
	})
}
