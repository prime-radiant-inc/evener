//go:build !windows

package mergeq

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// dropStub is a Client whose QueueDrop answers with a fixed event and error,
// whatever the context says. cancel, when set, runs just before QueueDrop
// answers so a test can cancel the invocation while the read is in flight.
//
// It exists to state the exact shape the drain bound produces: a read that
// returns a complete, valid answer while the context it was given has already
// ended. orphanpipe lets a call do that -- the bytes arrived and only a
// descendant kept the pipe open -- so "the answer is good" and "the operator is
// still waiting" are separate facts, and this type makes them separately
// settable.
type dropStub struct {
	Client
	event  *DropEvent
	err    error
	cancel func()
}

func (s dropStub) QueueDrop(context.Context, string, string) (*DropEvent, error) {
	if s.cancel != nil {
		s.cancel()
	}
	return s.event, s.err
}

func (s dropStub) MergeGroupRuns(context.Context, string) ([]GroupRun, error) {
	return nil, nil
}

func (s dropStub) MergedCommit(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}

// TestQueueDropCancelledReadIsNotADrop pins that a cancelled wait cannot report
// a drop.
//
// The context is checked before the error, and on both paths. Checking it only
// when the read failed leaves the one shape this test covers: QueueDrop returns a
// valid event, so there is no error to branch on, and the call prints
// `MERGEQ dropped` with re-enqueue advice for a PR whose wait was cancelled --
// while the launcher reports 130 for the same invocation. Two exit statuses for
// one run, and the operator-facing one is the wrong of the two.
//
// The other direction is checked too: a read that genuinely fails with the
// context still live is still a drop with an unreadable reason, because the run
// it names is what the operator needs. Fixing the first must not swallow that.
func TestQueueDropCancelledReadIsNotADrop(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	fresh := &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"}
	opts := Options{Repo: "example.invalid/none", PR: "1"}
	st := Status{State: "OPEN"}

	t.Run("a valid answer during cancellation is not a drop", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		// Cancelled while QueueDrop is in flight, so the read can still hand back
		// the event it had already received: this is the state the drain leaves
		// behind, with the answer already in hand.
		out, exitErr := dropOutcome(ctx, opts, st, dropStub{event: fresh, cancel: cancel}, func() time.Time { return now })
		if exitErr == nil {
			t.Fatalf("a cancelled read that returned %+v was reported as a %v with %q: the operator cancelled, and a drop with re-enqueue advice for a PR nobody is asking about sends them to look for a queue problem that may not exist", out.DropClass, out.Kind, out.Reason)
		}
		if exitErr.Kind != Interrupted {
			t.Fatalf("kind = %v, want Interrupted: a cancelled wait exits %d, and any other kind reports a verdict the run did not reach", exitErr.Kind, InterruptedExit)
		}
	})
	t.Run("a failed read during cancellation is not a drop either", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		out, exitErr := dropOutcome(ctx, opts, st, dropStub{err: errors.New("context canceled"), cancel: cancel}, func() time.Time { return now })
		if exitErr == nil || exitErr.Kind != Interrupted {
			t.Fatalf("cancelled read with an error gave (%v, %v), want Interrupted: this is the case the original check covered, and it must keep working", out.Kind, exitErr)
		}
	})
	t.Run("a failed read with a live context is still a drop", func(t *testing.T) {
		t.Parallel()
		out, exitErr := dropOutcome(context.Background(), opts, st, dropStub{err: errors.New("boom")}, func() time.Time { return now })
		if exitErr != nil {
			t.Fatalf("a failed read under a live context returned %v, want a drop whose reason is unreadable: the run it names is what the operator needs", exitErr)
		}
		if out.Kind != Dropped {
			t.Fatalf("kind = %v, want Dropped", out.Kind)
		}
		if out.DropClass != DropReasonUnreadable {
			t.Fatalf("class = %v, want DropReasonUnreadable", out.DropClass)
		}
	})
}

// TestADropIsReportedWhenItsDiagnosticReadsStall pins the other limit on the
// drop path: the reads made after the status read observed the queue entry gone
// must not be able to hold the run past their own limits.
//
// The merge-state probe that decides whether this is a drop at all runs first,
// and when it does not confirm a merge the two diagnostics -- the removal reason
// and which merge-group run to read -- follow it. All three share one allowance
// on the operator's signal-only context, where they would otherwise carry no
// deadline at all, so a stalled `gh run list`, removal-event query, or
// merge-state probe could keep the command running past `--wait` and past the
// final observation's allowance, and the operator would never be told about the
// drop the run had already observed.
//
// The assertion is on the allowance each read RECEIVES, not on waiting one out:
// a read that carries a deadline is bounded, and one carrying the run's
// signal-only context is the unbounded call this finding is about. Waiting for a
// 30-second allowance to expire would cost the suite what it is checking.
func TestADropIsReportedWhenItsDiagnosticReadsStall(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	c := &deadlineRecordingDiagnostics{}
	// A base on the status, because the run reference is built from it: without
	// one mergeGroupRef answers from the base alone and never makes the list call,
	// so only one of the two diagnostics would be exercised.
	out, exitErr := dropOutcome(context.Background(), Options{Repo: "example.invalid/none", PR: "1"}, Status{State: "OPEN", Base: "main"}, c, func() time.Time { return now })
	if exitErr != nil {
		t.Fatalf("dropOutcome returned %v, want the drop after the merge probe did not confirm a merge: the diagnostic reads explain a drop, they do not decide it", exitErr)
	}
	if out.Kind != Dropped {
		t.Fatalf("kind = %v, want Dropped: the queue entry was gone, and that is the outcome", out.Kind)
	}
	wantReads := []readRecord{
		{name: "merge probe", hadDeadline: true},
		{name: "removal reason", hadDeadline: true},
		{name: "run reference", hadDeadline: true},
	}
	if !slices.Equal(c.reads, wantReads) {
		t.Fatalf("drop-path reads = %+v, want %+v: the merge probe runs first on the shared allowance, and the removal reason and run reference follow it within that same allowance", c.reads, wantReads)
	}
	// The fallback when a diagnostic does not arrive: the reason is reported as
	// unavailable, which is the same answer an unreadable reason already gets.
	if out.DropClass != DropReasonUnavailable {
		t.Fatalf("class = %v, want DropReasonUnavailable: the removal reason read did not answer, and that is a drop whose reason is unavailable", out.DropClass)
	}
	if out.Reason == "" {
		t.Fatal("the drop was reported with no reason at all: an unavailable reason still names the run the operator should read")
	}
}

// readRecord is one drop-path read: its name and whether the context it was
// given carried a deadline.
type readRecord struct {
	name        string
	hadDeadline bool
}

// deadlineRecordingDiagnostics records the allowance each drop-path read is
// given and answers nothing, which is the shape of a read that has not come back
// when its allowance runs out.
type deadlineRecordingDiagnostics struct {
	Client
	reads []readRecord
}

func (c *deadlineRecordingDiagnostics) record(ctx context.Context, read string) {
	_, ok := ctx.Deadline()
	c.reads = append(c.reads, readRecord{name: read, hadDeadline: ok})
}

func (c *deadlineRecordingDiagnostics) QueueDrop(ctx context.Context, _, _ string) (*DropEvent, error) {
	c.record(ctx, "removal reason")
	return nil, ctx.Err()
}

func (c *deadlineRecordingDiagnostics) MergeGroupRuns(ctx context.Context, _ string) ([]GroupRun, error) {
	c.record(ctx, "run reference")
	return nil, ctx.Err()
}

func (c *deadlineRecordingDiagnostics) MergedCommit(ctx context.Context, _, _ string) (string, bool, error) {
	c.record(ctx, "merge probe")
	return "", false, ctx.Err()
}
