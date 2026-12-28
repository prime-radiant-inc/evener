package agent

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Parent close joins in-flight child reconstructions through
// waitForReconstructions. Other joins in the close path also hold Close open for
// as long as a restore runs, so only a direct call shows whether this one waits.
func TestSubagentManagerWaitForReconstructionsBlocksUntilPendingFinishes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newSubagentManager(0, nil)
		_, pending, leader, err := m.beginReconstruction("child")
		if err != nil || !leader {
			t.Fatalf("beginReconstruction = leader:%v err:%v, want leader", leader, err)
		}

		var returned atomic.Bool
		go func() {
			m.waitForReconstructions()
			returned.Store(true)
		}()
		// Every goroutine in the bubble is blocked: the waiter can only be
		// parked on the pending reconstruction.
		synctest.Wait()
		if returned.Load() {
			t.Fatal("waitForReconstructions returned while a reconstruction was pending")
		}

		m.finishReconstruction("child", pending, nil, nil)
		synctest.Wait()
		if !returned.Load() {
			t.Fatal("waitForReconstructions did not return after the reconstruction finished")
		}
	})
}

func TestSubagentManagerWaitForReconstructionsReturnsWhenNothingPending(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(0, nil)
	m.waitForReconstructions()

	_, pending, _, err := m.beginReconstruction("child")
	if err != nil {
		t.Fatalf("beginReconstruction: %v", err)
	}
	m.finishReconstruction("child", pending, nil, nil)
	m.waitForReconstructions()
}
