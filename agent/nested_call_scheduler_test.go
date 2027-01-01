package agent

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestNestedCallSchedulerFIFOAdmission(t *testing.T) {
	t.Parallel()

	t.Run("consecutive reads overlap and write waits for every active read", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var sched nestedCallScheduler
			read1 := sched.Enqueue(true)
			read2 := sched.Enqueue(true)
			if err := read1.Await(context.Background()); err != nil {
				t.Fatalf("first read Await: %v", err)
			}
			if err := read2.Await(context.Background()); err != nil {
				t.Fatalf("second read Await: %v", err)
			}

			write := sched.Enqueue(false)
			writeDone := make(chan error, 1)
			go func() { writeDone <- write.Await(context.Background()) }()
			synctest.Wait()
			select {
			case err := <-writeDone:
				t.Fatalf("write admitted while reads active: %v", err)
			default:
			}

			read1.Release()
			synctest.Wait()
			select {
			case err := <-writeDone:
				t.Fatalf("write admitted after one read released: %v", err)
			default:
			}

			read2.Release()
			if err := <-writeDone; err != nil {
				t.Fatalf("write Await: %v", err)
			}
			write.Release()
			write.Release()
		})
	})

	t.Run("queued read waits behind earlier write", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var sched nestedCallScheduler
			activeRead := sched.Enqueue(true)
			if err := activeRead.Await(context.Background()); err != nil {
				t.Fatalf("active read Await: %v", err)
			}

			write := sched.Enqueue(false)
			laterRead := sched.Enqueue(true)
			writeDone := make(chan error, 1)
			readDone := make(chan error, 1)
			go func() { writeDone <- write.Await(context.Background()) }()
			go func() { readDone <- laterRead.Await(context.Background()) }()
			synctest.Wait()
			select {
			case err := <-writeDone:
				t.Fatalf("write admitted while read active: %v", err)
			default:
			}
			select {
			case err := <-readDone:
				t.Fatalf("later read admitted ahead of queued write: %v", err)
			default:
			}

			activeRead.Release()
			synctest.Wait()
			if err := <-writeDone; err != nil {
				t.Fatalf("write Await: %v", err)
			}
			select {
			case err := <-readDone:
				t.Fatalf("later read admitted before write released: %v", err)
			default:
			}

			write.Release()
			if err := <-readDone; err != nil {
				t.Fatalf("later read Await: %v", err)
			}
			laterRead.Release()
		})
	})

	t.Run("releasing a queued ticket removes its waiter and dispatches the next read", func(t *testing.T) {
		t.Parallel()
		var sched nestedCallScheduler
		activeRead := sched.Enqueue(true)
		if err := activeRead.Await(context.Background()); err != nil {
			t.Fatalf("active read Await: %v", err)
		}
		write := sched.Enqueue(false)
		laterRead := sched.Enqueue(true)

		write.Release()
		if err := laterRead.Await(context.Background()); err != nil {
			t.Fatalf("later read Await after queued write release: %v", err)
		}
		write.Release()
		activeRead.Release()
		laterRead.Release()

		next := sched.Enqueue(false)
		if err := next.Await(context.Background()); err != nil {
			t.Fatalf("next write Await after all releases: %v", err)
		}
		next.Release()
	})
}

func TestNestedCallSchedulerCancellationAndRelease(t *testing.T) {
	t.Parallel()

	t.Run("canceling a queued write releases its slot and unblocks a later read", func(t *testing.T) {
		t.Parallel()
		var sched nestedCallScheduler
		activeRead := sched.Enqueue(true)
		if err := activeRead.Await(context.Background()); err != nil {
			t.Fatalf("active read Await: %v", err)
		}
		write := sched.Enqueue(false)
		laterRead := sched.Enqueue(true)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := write.Await(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("queued write Await error = %v, want context.Canceled", err)
		}
		if err := laterRead.Await(context.Background()); err != nil {
			t.Fatalf("later read Await after canceled write: %v", err)
		}
		activeRead.Release()
		laterRead.Release()
	})

	t.Run("canceling a granted ticket frees the active slot", func(t *testing.T) {
		t.Parallel()
		var sched nestedCallScheduler
		write := sched.Enqueue(false)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := write.Await(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("granted write Await error = %v, want context.Canceled", err)
		}

		release, err := sched.Admit(context.Background(), false)
		if err != nil {
			t.Fatalf("write Admit after canceled grant: %v", err)
		}
		release()
		release()
	})

	t.Run("canceled context refuses admission without enqueuing", func(t *testing.T) {
		t.Parallel()
		var sched nestedCallScheduler
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		release, err := sched.Admit(ctx, true)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Admit error = %v, want context.Canceled", err)
		}
		if release != nil {
			t.Fatal("Admit returned a release for a canceled admission")
		}
		next, err := sched.Admit(t.Context(), false)
		if err != nil {
			t.Fatalf("write Admit after canceled admission: %v", err)
		}
		next()
	})

	t.Run("nil ticket and nil context are safe", func(t *testing.T) {
		t.Parallel()
		var ticket *nestedCallTicket
		if err := ticket.Await(t.Context()); err != nil {
			t.Fatalf("nil ticket Await: %v", err)
		}
		ticket.Release()

		var sched nestedCallScheduler
		release, err := sched.Admit(nil, false) //nolint:staticcheck // Exercise Admit's explicit nil-context fallback.
		if err != nil {
			t.Fatalf("Admit(nil): %v", err)
		}
		release()
	})
}
