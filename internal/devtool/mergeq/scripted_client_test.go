package mergeq

import (
	"context"
	"errors"
	"time"
)

// scriptedCall is one request the run passed to the scripted client. The
// fields are the arguments production code supplied: repo, pull request, jump,
// and the budget the call's context carried.
type scriptedCall struct {
	Method       string
	Repo         string
	PR           string
	Jump         bool
	HadDeadline  bool
	Budget       time.Duration
	Expired      bool
	AfterWait    bool
	AfterEnqueue bool
}

// scriptedStatus is one answer from Status. wait holds the call until its
// context ends; cancel ends the run's context before the answer; advance moves
// the run's clock after the answer; refuseExpired fails an already-ended
// context instead of answering.
type scriptedStatus struct {
	status        Status
	err           error
	wait          bool
	cancel        context.CancelFunc
	advance       time.Duration
	refuseExpired bool
}

// scriptedEnqueue is one answer from Enqueue. spend moves the run's clock
// before the call answers or waits; finish moves it after; wait holds the call
// until its context ends and then returns err or the context error.
type scriptedEnqueue struct {
	entry  *QueueEntry
	err    error
	wait   bool
	spend  time.Duration
	finish time.Duration
}

// scriptedMerge is one answer from MergedCommit.
type scriptedMerge struct {
	sha    string
	merged bool
	err    error
}

// scriptedClient plays back scripted answers and records every request the
// run made. The last script entry repeats once the script runs down to one.
type scriptedClient struct {
	statusScript  []scriptedStatus
	statusIndex   int
	enqueueScript []scriptedEnqueue
	enqueueIndex  int
	mergeScript   []scriptedMerge
	mergeIndex    int
	drop          *DropEvent
	dropErr       error
	runs          []GroupRun
	runsErr       error

	// now is the run's clock when scripted calls advance it.
	now *time.Time
	// waiting is set by clock's Sleep so later requests know the wait began.
	waiting bool
	// enqueueCalled says the mutation has run, so later reads are after it.
	enqueueCalled bool
	requests      []scriptedCall
}

func (c *scriptedClient) record(ctx context.Context, method, repo, pr string, jump bool) {
	call := scriptedCall{
		Method:       method,
		Repo:         repo,
		PR:           pr,
		Jump:         jump,
		Expired:      ctx.Err() != nil,
		AfterWait:    c.waiting,
		AfterEnqueue: c.enqueueCalled,
	}
	if deadline, ok := ctx.Deadline(); ok {
		call.HadDeadline = true
		call.Budget = time.Until(deadline)
	}
	c.requests = append(c.requests, call)
}

func (c *scriptedClient) advance(d time.Duration) {
	if c.now != nil && d > 0 {
		*c.now = c.now.Add(d)
	}
}

// clock returns a Clock whose Now and Sleep share now with the scripted
// client's advances, so scripted timings move the run's own clock.
func (c *scriptedClient) clock(now *time.Time) Clock {
	c.now = now
	return Clock{
		Now: func() time.Time { return *now },
		Sleep: func(_ context.Context, d time.Duration) bool {
			c.waiting = true
			*now = now.Add(d)
			return true
		},
	}
}

func (c *scriptedClient) Status(ctx context.Context, repo, pr string) (Status, error) {
	c.record(ctx, "Status", repo, pr, false)
	if len(c.statusScript) == 0 {
		return Status{}, errors.New("scriptedClient: no status supplied")
	}
	step := c.statusScript[c.statusIndex]
	if step.refuseExpired && ctx.Err() != nil {
		return Status{}, ctx.Err()
	}
	if c.statusIndex < len(c.statusScript)-1 {
		c.statusIndex++
	}
	if step.cancel != nil {
		step.cancel()
	}
	if step.wait {
		<-ctx.Done()
		err := step.err
		if err == nil {
			err = ctx.Err()
		}
		c.advance(step.advance)
		return Status{}, err
	}
	c.advance(step.advance)
	return step.status, step.err
}

func (c *scriptedClient) MergedCommit(ctx context.Context, repo, pr string) (string, bool, error) {
	c.record(ctx, "MergedCommit", repo, pr, false)
	if len(c.mergeScript) == 0 {
		return "", false, nil
	}
	step := c.mergeScript[c.mergeIndex]
	if c.mergeIndex < len(c.mergeScript)-1 {
		c.mergeIndex++
	}
	return step.sha, step.merged, step.err
}

func (c *scriptedClient) Enqueue(ctx context.Context, repo, prID string, jump bool) (*QueueEntry, error) {
	c.record(ctx, "Enqueue", repo, prID, jump)
	c.enqueueCalled = true
	var step scriptedEnqueue
	if len(c.enqueueScript) > 0 {
		step = c.enqueueScript[c.enqueueIndex]
		if c.enqueueIndex < len(c.enqueueScript)-1 {
			c.enqueueIndex++
		}
	}
	c.advance(step.spend)
	if step.wait {
		<-ctx.Done()
		err := step.err
		if err == nil {
			err = ctx.Err()
		}
		c.advance(step.finish)
		return nil, err
	}
	c.advance(step.finish)
	return step.entry, step.err
}

func (c *scriptedClient) QueueDrop(ctx context.Context, repo, pr string) (*DropEvent, error) {
	c.record(ctx, "QueueDrop", repo, pr, false)
	return c.drop, c.dropErr
}

func (c *scriptedClient) MergeGroupRuns(ctx context.Context, repo string) ([]GroupRun, error) {
	c.record(ctx, "MergeGroupRuns", repo, "", false)
	return c.runs, c.runsErr
}

func (c *scriptedClient) callsTo(method string) []scriptedCall {
	var calls []scriptedCall
	for _, call := range c.requests {
		if call.Method == method {
			calls = append(calls, call)
		}
	}
	return calls
}

func (c *scriptedClient) statusCalls() int { return len(c.callsTo("Status")) }

func (c *scriptedClient) reads() []scriptedCall {
	var reads []scriptedCall
	for _, call := range c.requests {
		if call.Method == "Status" || call.Method == "MergedCommit" {
			reads = append(reads, call)
		}
	}
	return reads
}

// readsAfterWait returns the reads that began after the wait started while
// their context was still live.
func (c *scriptedClient) readsAfterWait() []scriptedCall {
	var reads []scriptedCall
	for _, call := range c.reads() {
		if call.AfterWait && !call.Expired {
			reads = append(reads, call)
		}
	}
	return reads
}

// expiredAfterWait counts reads handed a context that was already over after
// the wait started.
func (c *scriptedClient) expiredAfterWait() int {
	count := 0
	for _, call := range c.reads() {
		if call.AfterWait && call.Expired {
			count++
		}
	}
	return count
}
