package children

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Other joins also hold parent close open during a restore. Exercise the
// pending snapshot directly to show whether this join waits.
func TestSubagentManagerWaitForReconstructionsBlocksUntilPendingFinishes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var m Registry[*child]
		_, pending, leader, err := m.BeginReconstruction("child")
		if err != nil || !leader {
			t.Fatalf("beginReconstruction = leader:%v err:%v, want leader", leader, err)
		}

		m.DrainForClose()
		join := m.Pending()
		var returned atomic.Bool
		go func() {
			join.Wait()
			returned.Store(true)
		}()
		// Every goroutine in the bubble is blocked: the waiter can only be
		// parked on the pending reconstruction.
		synctest.Wait()
		if returned.Load() {
			t.Fatal("waitForReconstructions returned while a reconstruction was pending")
		}

		m.FinishReconstruction("child", pending, nil, nil)
		synctest.Wait()
		if !returned.Load() {
			t.Fatal("waitForReconstructions did not return after the reconstruction finished")
		}
	})
}

func TestSubagentManagerWaitForReconstructionsReturnsWhenNothingPending(t *testing.T) {
	t.Parallel()
	var m Registry[*child]
	m.Pending().Wait()

	_, pending, _, err := m.BeginReconstruction("child")
	if err != nil {
		t.Fatalf("beginReconstruction: %v", err)
	}
	m.FinishReconstruction("child", pending, nil, nil)
	m.Pending().Wait()
}
