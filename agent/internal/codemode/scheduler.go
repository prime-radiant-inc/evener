package codemode

import (
	"context"
	"slices"
	"sync"
)

// NestedCallScheduler enforces arrival-ordered FIFO read/write barriers across
// concurrent nested tool calls within one code cell (and doubles as the
// session's environment-switch RW barrier for manage_worktree vs agents.*):
// consecutive readOnly admissions execute concurrently; any non-readOnly
// admission waits for all earlier admitted calls to settle, runs exclusively,
// and blocks later admissions until it completes.
type NestedCallScheduler struct {
	mu          sync.Mutex
	activeReads int
	activeWrite bool
	queue       []*nestedCallWaiter
}

type nestedCallWaiter struct {
	readOnly bool
	ready    chan struct{}
}

// NestedCallTicket holds a pre-enqueued FIFO slot in a NestedCallScheduler so
// frame arrival order is captured synchronously before spawning tool goroutines.
type NestedCallTicket struct {
	sched       *NestedCallScheduler
	readOnly    bool
	waiter      *nestedCallWaiter
	releaseOnce sync.Once
}

// Enqueue reserves a read (shared) or write (exclusive) position in strict FIFO
// arrival order without blocking. Callers must always pair Enqueue with Release
// (directly or via defer) even if Await is never reached.
func (s *NestedCallScheduler) Enqueue(readOnly bool) *NestedCallTicket {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 && !s.activeWrite && (readOnly || s.activeReads == 0) {
		if readOnly {
			s.activeReads++
		} else {
			s.activeWrite = true
		}
		return &NestedCallTicket{sched: s, readOnly: readOnly}
	}
	waiter := &nestedCallWaiter{
		readOnly: readOnly,
		ready:    make(chan struct{}),
	}
	s.queue = append(s.queue, waiter)
	return &NestedCallTicket{sched: s, readOnly: readOnly, waiter: waiter}
}

// Await blocks until the enqueued slot is granted or ctx cancels. On error it
// releases the ticket automatically.
func (t *NestedCallTicket) Await(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if t.waiter == nil {
		if err := ctx.Err(); err != nil {
			t.Release()
			return err
		}
		return nil
	}
	select {
	case <-t.waiter.ready:
		if err := ctx.Err(); err != nil {
			t.Release()
			return err
		}
		return nil
	case <-ctx.Done():
		t.Release()
		return ctx.Err()
	}
}

// Release frees the ticket's queue position or active slot and wakes eligible
// waiters. Idempotent.
func (t *NestedCallTicket) Release() {
	if t == nil || t.sched == nil {
		return
	}
	t.releaseOnce.Do(func() {
		s := t.sched
		s.mu.Lock()
		if t.waiter != nil {
			if idx := slices.Index(s.queue, t.waiter); idx >= 0 {
				s.queue = slices.Delete(s.queue, idx, idx+1)
				s.dispatchLocked()
				s.mu.Unlock()
				return
			}
		}
		if t.readOnly {
			s.activeReads--
		} else {
			s.activeWrite = false
		}
		s.dispatchLocked()
		s.mu.Unlock()
	})
}

// Admit acquires a read (shared) or write (exclusive) slot in strict FIFO
// arrival order. It returns an idempotent release function on success, or ctx's
// error if ctx cancels before the slot is granted.
func (s *NestedCallScheduler) Admit(ctx context.Context, readOnly bool) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t := s.Enqueue(readOnly)
	if err := t.Await(ctx); err != nil {
		return nil, err
	}
	return t.Release, nil
}

func (s *NestedCallScheduler) dispatchLocked() {
	for len(s.queue) > 0 {
		head := s.queue[0]
		if head.readOnly {
			if s.activeWrite {
				return
			}
			s.queue = s.queue[1:]
			s.activeReads++
			close(head.ready)
		} else {
			if s.activeWrite || s.activeReads > 0 {
				return
			}
			s.queue = s.queue[1:]
			s.activeWrite = true
			close(head.ready)
			return
		}
	}
}
