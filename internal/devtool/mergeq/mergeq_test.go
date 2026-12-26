package mergeq

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fakeClock is the wait's clock with no wall time in it: Sleep advances Now,
// so a wait that must time out costs nothing and fires exactly.
type fakeClock struct {
	now time.Time
}

func (c *fakeClock) clock() Clock {
	return Clock{
		Now:   func() time.Time { return c.now },
		Sleep: func(_ context.Context, d time.Duration) bool { c.now = c.now.Add(d); return true },
	}
}

// fakeClient answers the queue's questions from supplied data. It is the data
// seam the decisions are tested through: the same values GitHub would answer
// with, with no `gh` anywhere.
type fakeClient struct {
	// statuses is the queue of status reads; the last one repeats once the
	// queue is down to one entry.
	statuses []Status
	// statusCalls counts the reads, so a client can tell the starting lookup
	// from the reconciliation read that follows the mutation.
	statusCalls int
	// statusErr, when set, is returned by every status read.
	statusErr error
	// mergedSHA and merged say what the PR's own state reports; mergedErr
	// makes the read fail.
	mergedSHA string
	merged    bool
	mergedErr error
	// mergedFromCall makes the merge visible only from the Nth merge lookup on
	// (1-based), so a test can place the merge after the last poll. mergedCalls
	// counts the lookups either way.
	mergedFromCall int
	mergedCalls    int
	// enqueueErr makes the enqueue call fail. enqueued records the pulls it
	// was asked to enqueue, in order.
	enqueueErr error
	// enqueueEntry is the queue entry the enqueue reply names, which is nil when
	// the reply names none.
	enqueueEntry *QueueEntry
	enqueued     []enqueuedPull
	// drop/ dropErr answer the removal-event read; drop nil means none.
	drop    *DropEvent
	dropErr error
	// runs and runsErr answer the merge-group run list.
	runs    []GroupRun
	runsErr error
	// runListCalls counts run-list reads, so a test can assert a lookup never
	// happened.
	runListCalls int
}

type enqueuedPull struct {
	prID string
	jump bool
}

func (f *fakeClient) Status(_ context.Context, _, _ string) (Status, error) {
	f.statusCalls++
	if f.statusErr != nil {
		return Status{}, f.statusErr
	}
	if len(f.statuses) == 0 {
		return Status{}, errors.New("fakeClient: no status supplied")
	}
	st := f.statuses[0]
	if len(f.statuses) > 1 {
		f.statuses = f.statuses[1:]
	}
	return st, nil
}

func (f *fakeClient) MergedCommit(context.Context, string, string) (string, bool, error) {
	f.mergedCalls++
	if f.mergedErr != nil {
		return "", false, f.mergedErr
	}
	if f.mergedFromCall > 0 {
		return f.mergedSHA, f.mergedCalls >= f.mergedFromCall, nil
	}
	return f.mergedSHA, f.merged, nil
}

func (f *fakeClient) Enqueue(_ context.Context, _ string, prID string, jump bool) (*QueueEntry, error) {
	if f.enqueueErr != nil {
		return nil, f.enqueueErr
	}
	f.enqueued = append(f.enqueued, enqueuedPull{prID: prID, jump: jump})
	return f.enqueueEntry, nil
}

// StatusCalls reports how many status reads have been served.
func (f *fakeClient) StatusCalls() int { return f.statusCalls }

func (f *fakeClient) QueueDrop(context.Context, string, string) (*DropEvent, error) {
	return f.drop, f.dropErr
}

func (f *fakeClient) MergeGroupRuns(context.Context, string) ([]GroupRun, error) {
	f.runListCalls++
	return f.runs, f.runsErr
}

// opts is the request every test makes unless it says otherwise.
func opts(wait time.Duration) Options {
	return Options{Repo: "prime-radiant-inc/evener", PR: "6499", Wait: wait}
}

// queueEntry is a queued PR's entry.
func queueEntry(position int64) *QueueEntry {
	return &QueueEntry{Position: position, State: "QUEUED"}
}

// TestDroppedBranchesNameThisPRsMergeGroupRun pins that every drop names the
// merge-group run the operator should read, resolved by the queue branch
// prefix because the branch carries the base tip, never the PR head. It is
// parametrized over the reason so one assertion covers every branch of the
// drop decision.
func TestDroppedBranchesNameThisPRsMergeGroupRun(t *testing.T) {
	t.Parallel()
	const (
		queueBranch = "gh-readonly-queue/main/pr-6499-114743f798cd16a42e0522a247157273e1203c28"
		runURL      = "https://github.com/prime-radiant-inc/evener/actions/runs/123456789"
	)
	buildTime := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name  string
		event *DropEvent
		err   error
		class DropClass
	}{
		{name: "failed_checks", event: &DropEvent{CreatedAt: buildTime.Add(-time.Minute), Reason: "failed_checks"}, class: DropChecksFailed},
		{name: "checks_timed_out", event: &DropEvent{CreatedAt: buildTime.Add(-time.Minute), Reason: "checks_timed_out"}, class: DropChecksTimedOut},
		{name: "unavailable reason", event: &DropEvent{CreatedAt: buildTime.Add(-time.Minute)}, class: DropReasonUnavailable},
		{name: "unknown reason", event: &DropEvent{CreatedAt: buildTime.Add(-time.Minute), Reason: "merge_conflict"}, class: DropReasonOther},
		{name: "stale event", event: &DropEvent{CreatedAt: buildTime.Add(-time.Hour), Reason: "failed_checks"}, class: DropEventStale},
		{name: "stale merge", event: &DropEvent{CreatedAt: buildTime.Add(-time.Hour), Reason: "merged"}, class: DropEventStale},
		{name: "unreadable event", err: errors.New("HTTP 500"), class: DropReasonUnreadable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := &fakeClock{now: buildTime}
			c := &fakeClient{
				statuses: []Status{
					{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(1)},
					{ID: "PR_6499", State: "OPEN", Base: "main"},
				},
				drop:    tc.event,
				dropErr: tc.err,
				runs:    []GroupRun{{DatabaseID: 123456789, URL: runURL, Conclusion: "failure", HeadBranch: queueBranch}},
			}
			out, exitErr := Execute(context.Background(), opts(time.Minute), c, clock.clock())
			if exitErr != nil {
				t.Fatalf("Execute: %v", exitErr)
			}
			if out.Kind != Dropped {
				t.Fatalf("Kind = %v, want Dropped", out.Kind)
			}
			if out.DropClass != tc.class {
				t.Fatalf("DropClass = %v, want %v", out.DropClass, tc.class)
			}
			// The run, found by prefix, is named. If the run is not resolved the
			// fallback names the prefix instead, so a resolved run here is the
			// strong claim.
			if out.Run.Group == nil {
				t.Fatalf("drop named no resolved run; fallback was %q", out.Run.String())
			}
			if out.Run.Group.DatabaseID != 123456789 || out.Run.Group.URL != runURL {
				t.Fatalf("drop named run %d (%s), want %d (%s)", out.Run.Group.DatabaseID, out.Run.Group.URL, 123456789, runURL)
			}
			// The operator reads Reason, not Run: Reason must name the run so a
			// drop line does not send them hunting through the Actions API.
			if !strings.Contains(out.Reason, runURL) {
				t.Fatalf("drop reason = %q, want it to name the run at %s", out.Reason, runURL)
			}
		})
	}
}

func TestUnconfirmedMergeRemoval(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "PR still open"},
		{name: "PR unreadable", err: errors.New("HTTP 500")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeClient{drop: &DropEvent{CreatedAt: now, Reason: "merged"}, mergedErr: tc.err}
			out, exitErr := dropOutcome(context.Background(), opts(time.Minute), Status{State: "OPEN"}, c, func() time.Time { return now })
			if exitErr == nil || exitErr.Kind != LookupFailed {
				t.Fatalf("unconfirmed merge = (%+v, %v), want LookupFailed", out, exitErr)
			}
		})
	}
}

// TestDropResolvesTheBaseTipRunAndNotThePRHead pins that the queue branch
// carries the base tip the queue tested on top of, not the PR head, so the run
// is reached by branch prefix alone. A run for another PR must not be picked
// just for being first in the list, and the lookup is given no commit SHA to
// match on: the head would be the wrong one, and a push to the queued PR
// between the drop and its detection would redirect the lookup to a head that
// never got a merge-group run.
func TestDropResolvesTheBaseTipRunAndNotThePRHead(t *testing.T) {
	t.Parallel()
	const (
		baseTipSHA = "114743f798cd16a42e0522a247157273e1203c28"
		wantID     = int64(123456789)
		otherID    = int64(987654321)
	)
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_6499", State: "OPEN", Base: "main"},
		},
		drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
		runs: []GroupRun{
			// Newest first, another PR: the prefix must select this PR's row.
			{DatabaseID: otherID, URL: "https://example.invalid/other", HeadBranch: "gh-readonly-queue/main/pr-6500-" + baseTipSHA},
			// This PR, the base tip the queue tested on top of. Nothing in the
			// lookup knows this SHA; it is found by prefix.
			{DatabaseID: wantID, URL: "https://example.invalid/want", HeadBranch: "gh-readonly-queue/main/pr-6499-" + baseTipSHA},
		},
	}
	// A drop is only reachable across a wait, so the request asks for one.
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Kind != Dropped {
		t.Fatalf("Kind = %v, want Dropped", out.Kind)
	}
	if out.Run.Group == nil || out.Run.Group.DatabaseID != wantID {
		t.Fatalf("drop named %q, want the base-tip run %d", out.Run.String(), wantID)
	}
	if out.Run.Group.DatabaseID == otherID {
		t.Fatalf("drop named another PR's run, which only happened to be first in the list")
	}
}

// TestDropWithoutABaseSkipsTheRunLookup pins the fallbacks: a status read that
// supplied no base has no prefix to filter by, so no run list is issued and the
// reason names the run generically.
func TestDropWithoutABaseSkipsTheRunLookup(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	for _, base := range []string{"", "-"} {
		t.Run("base="+base, func(t *testing.T) {
			t.Parallel()
			c := &fakeClient{
				statuses: []Status{
					{ID: "PR_6499", State: "OPEN", Base: base, Entry: queueEntry(1)},
					{ID: "PR_6499", State: "OPEN", Base: base},
				},
				drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
			}
			out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
			if exitErr != nil {
				t.Fatalf("Execute: %v", exitErr)
			}
			if out.Kind != Dropped {
				t.Fatalf("Kind = %v, want Dropped", out.Kind)
			}
			if c.runListCalls != 0 {
				t.Fatalf("run list was read %d time(s) with no base to filter by", c.runListCalls)
			}
			if out.Run.Prefix != "" {
				t.Fatalf("drop carries a queue branch prefix with no base: %q", out.Run.Prefix)
			}
			if out.Run.Group != nil {
				t.Fatalf("drop resolved a run with no base to filter by: %d", out.Run.Group.DatabaseID)
			}
		})
	}
}

// TestRunListFailureFallsBackToThePrefix pins the other fallback: a run lookup
// that fails does not fail the run, and the reason names the prefix so the
// operator can list the run themselves.
func TestRunListFailureFallsBackToThePrefix(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	const prefix = "gh-readonly-queue/main/pr-6499-"
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_6499", State: "OPEN", Base: "main"},
		},
		drop:    &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
		runsErr: errors.New("HTTP 500"),
	}
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Run.Group != nil {
		t.Fatalf("drop resolved run %d from a lookup that failed", out.Run.Group.DatabaseID)
	}
	if out.Run.Prefix != prefix {
		t.Fatalf("drop prefix = %q, want %q", out.Run.Prefix, prefix)
	}
	// The operator-facing reason must carry the prefix too, or the advice sends
	// them looking for a run it does not name. Asserted against Reason, the
	// renderer's own input, rather than through outcomeLine: the sentence's
	// wording is not the contract, the fact that the prefix reaches it is.
	if !strings.Contains(out.Reason, prefix) {
		t.Fatalf("drop reason = %q, want it to carry the queue branch prefix %q", out.Reason, prefix)
	}
}

// TestEmptyRunListFallsBackToThePrefix pins the same fallback for the other
// way a lookup can name nothing: it succeeded and returned no run for this
// base tip yet. The queue can drop a PR before its run is listed, and the
// operator still needs the prefix to find the run once it appears.
func TestEmptyRunListFallsBackToThePrefix(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	const prefix = "gh-readonly-queue/main/pr-6499-"
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_6499", State: "OPEN", Base: "main"},
		},
		drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
		// A run list that answered, with another PR's run in it: this PR's
		// base tip has none yet.
		runs: []GroupRun{{
			DatabaseID: 555,
			URL:        "https://example.invalid/other",
			Conclusion: "failure",
			HeadBranch: "gh-readonly-queue/main/pr-6500-deadbeef",
		}},
	}
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Run.Group != nil {
		t.Fatalf("drop resolved another PR's run: %d", out.Run.Group.DatabaseID)
	}
	if out.Run.Prefix != prefix {
		t.Fatalf("drop prefix = %q, want %q", out.Run.Prefix, prefix)
	}
	if !strings.Contains(out.Reason, prefix) {
		t.Fatalf("drop reason = %q, want it to carry the queue branch prefix %q", out.Reason, prefix)
	}
}

// TestSecondRunForThisPRIsTheOneNamed pins the most-recent rule: one PR can be
// queued more than once on different base tips, and the entry that dropped is
// the newer run's.
func TestSecondRunForThisPRIsTheOneNamed(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_6499", State: "OPEN", Base: "main"},
		},
		drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
		runs: []GroupRun{
			{DatabaseID: 111222333, URL: "https://example.invalid/new", Conclusion: "failure", HeadBranch: "gh-readonly-queue/main/pr-6499-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			{DatabaseID: 999888777, URL: "https://example.invalid/old", Conclusion: "success", HeadBranch: "gh-readonly-queue/main/pr-6499-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		},
	}
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Run.Group == nil || out.Run.Group.DatabaseID != 111222333 {
		t.Fatalf("drop named %q, want the most recent run 111222333", out.Run.String())
	}
	if out.Run.Group.DatabaseID == 999888777 {
		t.Fatalf("drop named the older run 999888777")
	}
}

// TestFailedChecksDropNamesTheFailedSiblingRun pins that when several
// workflows run on one merge-group branch, a failed_checks drop names the
// failed run rather than whichever workflow happened to answer first.
func TestFailedChecksDropNamesTheFailedSiblingRun(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	const (
		queueBranch = "gh-readonly-queue/main/pr-6499-114743f798cd16a42e0522a247157273e1203c28"
		siblingURL  = "https://github.com/prime-radiant-inc/evener/actions/runs/48879467349"
		failedURL   = "https://github.com/prime-radiant-inc/evener/actions/runs/48879467316"
	)
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_8736", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_8736", State: "OPEN", Base: "main"},
		},
		drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
		runs: []GroupRun{
			{DatabaseID: 48879467349, URL: siblingURL, Conclusion: "success", HeadBranch: queueBranch, HeadSHA: "cafebabe"},
			{DatabaseID: 48879467316, URL: failedURL, Conclusion: "failure", HeadBranch: queueBranch, HeadSHA: "cafebabe"},
		},
	}
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Run.Group == nil || out.Run.Group.DatabaseID != 48879467316 {
		t.Fatalf("drop named %q, want the failed sibling run 48879467316", out.Run.String())
	}
	if !strings.Contains(out.Reason, failedURL) || strings.Contains(out.Reason, siblingURL) {
		t.Fatalf("drop reason = %q, want the failed run %s and not the successful sibling %s", out.Reason, failedURL, siblingURL)
	}
}

// TestFailedChecksDropNamesTheCandidateChecksPageWhileSiblingsRun pins the
// case where the sibling workflow is still running, so `gh run list` reports
// no failure conclusion for any of them: the candidate's checks page names
// the failed check on the merge-group commit instead.
func TestFailedChecksDropNamesTheCandidateChecksPageWhileSiblingsRun(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	const (
		queueBranch = "gh-readonly-queue/main/pr-6499-e72c78bb483bd905a89155dfaecf0ee00ad1d33f"
		candidate   = "e72c78bb483bd905a89155dfaecf0ee00ad1d33f"
		siblingURL  = "https://github.com/prime-radiant-inc/evener/actions/runs/49155995458"
		checksPage  = "https://github.com/prime-radiant-inc/evener/commit/" + candidate + "/checks"
	)
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_8843", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_8843", State: "OPEN", Base: "main"},
		},
		drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
		runs: []GroupRun{
			{DatabaseID: 49155995458, URL: siblingURL, HeadBranch: queueBranch, HeadSHA: candidate},
			{DatabaseID: 49155995328, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/49155995328", HeadBranch: queueBranch, HeadSHA: candidate},
		},
	}
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Run.Group != nil {
		t.Fatalf("drop named sibling run %d (%s) while both workflows were running, want the candidate checks page %s", out.Run.Group.DatabaseID, out.Run.Group.URL, checksPage)
	}
	if !strings.Contains(out.Reason, checksPage) || strings.Contains(out.Reason, siblingURL) {
		t.Fatalf("drop reason = %q, want the candidate checks page %s and not the running sibling %s", out.Reason, checksPage, siblingURL)
	}
}

// TestFailedChecksDropIgnoresAStaleCandidateFailure pins a re-enqueue over an
// older merge-group candidate with a completed failure: the failure scan is
// limited to the newest candidate's full branch and head SHA, so the old
// candidate's failure cannot redirect the operator away from the new
// candidate's checks page.
func TestFailedChecksDropIgnoresAStaleCandidateFailure(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const (
		prefix     = "gh-readonly-queue/main/pr-6499-"
		newSHA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		oldSHA     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		oldFailed  = "https://github.com/prime-radiant-inc/evener/actions/runs/1001"
		runningURL = "https://github.com/prime-radiant-inc/evener/actions/runs/2001"
		checksPage = "https://github.com/prime-radiant-inc/evener/commit/" + newSHA + "/checks"
		oldBranch  = prefix + oldSHA
		newBranch  = prefix + newSHA
	)
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_6499", State: "OPEN", Base: "main"},
		},
		drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
		runs: []GroupRun{
			{DatabaseID: 2001, URL: runningURL, HeadBranch: newBranch, HeadSHA: newSHA},
			{DatabaseID: 2002, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/2002", HeadBranch: newBranch, HeadSHA: newSHA},
			{DatabaseID: 1001, URL: oldFailed, Conclusion: "failure", HeadBranch: oldBranch, HeadSHA: oldSHA},
		},
	}
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Run.Group != nil {
		t.Fatalf("drop named %q, want the newest candidate's checks page %s rather than a stale failure", out.Run.String(), checksPage)
	}
	if !strings.Contains(out.Reason, checksPage) {
		t.Fatalf("drop reason = %q, want the newest candidate's checks page %s", out.Reason, checksPage)
	}
	if strings.Contains(out.Reason, oldFailed) {
		t.Fatalf("drop reason = %q, want the stale candidate failure %s excluded", out.Reason, oldFailed)
	}
}

// TestRunWithoutAConclusionStillNamesItsIdentity pins the shape a run has while
// it is still going: `gh run list` reports no conclusion yet, so the drop names
// the run's id and URL with no verdict. A lookup that resolved must never fall
// back to the prefix just because the conclusion is empty.
func TestRunWithoutAConclusionStillNamesItsIdentity(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	const (
		runID  = int64(444555666)
		runURL = "https://example.invalid/runs/444555666"
	)
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_6499", State: "OPEN", Base: "main"},
		},
		drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
		runs: []GroupRun{{
			DatabaseID: runID,
			URL:        runURL,
			// Conclusion deliberately empty: the run is still in progress.
			HeadBranch: "gh-readonly-queue/main/pr-6499-deadbeef",
		}},
	}
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Run.Group == nil {
		t.Fatalf("drop named no run for a matched entry; fallback was %q", out.Run.String())
	}
	if out.Run.Group.DatabaseID != runID || out.Run.Group.URL != runURL {
		t.Fatalf("drop named run %d (%s), want %d (%s)", out.Run.Group.DatabaseID, out.Run.Group.URL, runID, runURL)
	}
	// The operator-facing reason must carry the same identity, since that is
	// what they actually read.
	if !strings.Contains(out.Reason, runURL) {
		t.Fatalf("drop reason = %q, want it to name %s", out.Reason, runURL)
	}
}

// TestDropWithoutAClassifiableReasonStillNamesTheRun pins that an unreadable or
// absent reason does not lose the run: the operator gets the run either way.
func TestDropWithoutAClassifiableReasonStillNamesTheRun(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	c := &fakeClient{
		statuses: []Status{
			{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(1)},
			{ID: "PR_6499", State: "OPEN", Base: "main"},
		},
		dropErr: errors.New("HTTP 500"),
		runs:    []GroupRun{{DatabaseID: 42, URL: "https://example.invalid/42", HeadBranch: "gh-readonly-queue/main/pr-6499-deadbeef"}},
	}
	out, _ := Execute(context.Background(), opts(time.Minute), c, (&fakeClock{now: now}).clock())
	if out.Run.Group == nil || out.Run.Group.DatabaseID != 42 {
		t.Fatalf("drop after an unreadable removal event named %q, want run 42", out.Run.String())
	}
	if out.DropClass != DropReasonUnreadable {
		t.Fatalf("DropClass = %v, want DropReasonUnreadable", out.DropClass)
	}
}

// TestDropOutcomes covers the drop class and merge-group reference a removal
// event produces. A drop's class follows the event's own removal reason or
// event error, and the run reference names the resolved run, the candidate
// checks page, the queue branch prefix, or the generic run depending on what
// the lookup found.
func TestDropOutcomes(t *testing.T) {
	const (
		queueBranch = "gh-readonly-queue/main/pr-6499-114743f798cd16a42e0522a247157273e1203c28"
		runURL      = "https://github.com/prime-radiant-inc/evener/actions/runs/123456789"
		prefix      = "gh-readonly-queue/main/pr-6499-"
	)
	queueRun := GroupRun{DatabaseID: 123456789, URL: runURL, Conclusion: "failure", HeadBranch: queueBranch}
	cases := []struct {
		name          string
		prID          string
		base          string
		now           time.Time
		age           time.Duration
		reason        string
		noEvent       bool
		dropErr       error
		runs          []GroupRun
		runsErr       error
		wantClass     DropClass
		wantGroupID   int64
		notGroupID    int64
		wantGroupURL  string
		wantPrefix    string
		wantChecksURL string
		wantReason    string
		notReason     string
		noRunLookup   bool
	}{
		{
			name:         "failed_checks names the run",
			base:         "main",
			reason:       "failed_checks",
			runs:         []GroupRun{queueRun},
			wantClass:    DropChecksFailed,
			wantGroupID:  123456789,
			wantGroupURL: runURL,
			wantReason:   runURL,
		},
		{
			name:         "checks_timed_out names the run",
			base:         "main",
			reason:       "checks_timed_out",
			runs:         []GroupRun{queueRun},
			wantClass:    DropChecksTimedOut,
			wantGroupID:  123456789,
			wantGroupURL: runURL,
			wantReason:   runURL,
		},
		{
			name:         "unavailable reason names the run",
			base:         "main",
			reason:       "",
			runs:         []GroupRun{queueRun},
			wantClass:    DropReasonUnavailable,
			wantGroupID:  123456789,
			wantGroupURL: runURL,
			wantReason:   runURL,
		},
		{
			name:         "unknown reason names the run",
			base:         "main",
			reason:       "merge_conflict",
			runs:         []GroupRun{queueRun},
			wantClass:    DropReasonOther,
			wantGroupID:  123456789,
			wantGroupURL: runURL,
			wantReason:   runURL,
		},
		{
			name:         "stale failed checks event names the run",
			base:         "main",
			age:          time.Hour,
			reason:       "failed_checks",
			runs:         []GroupRun{queueRun},
			wantClass:    DropEventStale,
			wantGroupID:  123456789,
			wantGroupURL: runURL,
			wantReason:   runURL,
		},
		{
			name:         "stale merged event names the run",
			base:         "main",
			age:          time.Hour,
			reason:       "merged",
			runs:         []GroupRun{queueRun},
			wantClass:    DropEventStale,
			wantGroupID:  123456789,
			wantGroupURL: runURL,
			wantReason:   runURL,
		},
		{
			name:         "unreadable event names the run",
			base:         "main",
			noEvent:      true,
			dropErr:      errors.New("HTTP 500"),
			runs:         []GroupRun{queueRun},
			wantClass:    DropReasonUnreadable,
			wantGroupID:  123456789,
			wantGroupURL: runURL,
			wantReason:   runURL,
		},
		{
			name:      "base tip run is chosen over another PR's run",
			base:      "main",
			reason:    "failed_checks",
			wantClass: DropChecksFailed,
			runs: []GroupRun{
				{DatabaseID: 987654321, URL: "https://example.invalid/other", HeadBranch: "gh-readonly-queue/main/pr-6500-114743f798cd16a42e0522a247157273e1203c28"},
				{DatabaseID: 123456789, URL: "https://example.invalid/want", HeadBranch: queueBranch},
			},
			wantGroupID:  123456789,
			notGroupID:   987654321,
			wantGroupURL: "https://example.invalid/want",
			wantReason:   "https://example.invalid/want",
		},
		{
			name:        "empty base skips the run lookup",
			base:        "",
			reason:      "failed_checks",
			wantClass:   DropChecksFailed,
			noRunLookup: true,
		},
		{
			name:        "absent base skips the run lookup",
			base:        "-",
			reason:      "failed_checks",
			wantClass:   DropChecksFailed,
			noRunLookup: true,
		},
		{
			name:       "run list failure names the prefix",
			base:       "main",
			reason:     "failed_checks",
			runsErr:    errors.New("HTTP 500"),
			wantClass:  DropChecksFailed,
			wantPrefix: prefix,
			wantReason: prefix,
		},
		{
			name:   "empty run list names the prefix",
			base:   "main",
			reason: "failed_checks",
			runs: []GroupRun{{
				DatabaseID: 555,
				URL:        "https://example.invalid/other",
				Conclusion: "failure",
				HeadBranch: "gh-readonly-queue/main/pr-6500-deadbeef",
			}},
			wantClass:  DropChecksFailed,
			wantPrefix: prefix,
			wantReason: prefix,
		},
		{
			name:   "newest run for this PR is named",
			base:   "main",
			reason: "failed_checks",
			runs: []GroupRun{
				{DatabaseID: 111222333, URL: "https://example.invalid/new", Conclusion: "failure", HeadBranch: "gh-readonly-queue/main/pr-6499-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				{DatabaseID: 999888777, URL: "https://example.invalid/old", Conclusion: "success", HeadBranch: "gh-readonly-queue/main/pr-6499-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			},
			wantClass:    DropChecksFailed,
			wantGroupID:  111222333,
			notGroupID:   999888777,
			wantGroupURL: "https://example.invalid/new",
			wantReason:   "https://example.invalid/new",
		},
		{
			name:      "failed_checks names the failed sibling run",
			prID:      "PR_8736",
			base:      "main",
			now:       time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
			reason:    "failed_checks",
			wantClass: DropChecksFailed,
			runs: []GroupRun{
				{DatabaseID: 48879467349, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/48879467349", Conclusion: "success", HeadBranch: queueBranch, HeadSHA: "cafebabe"},
				{DatabaseID: 48879467316, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/48879467316", Conclusion: "failure", HeadBranch: queueBranch, HeadSHA: "cafebabe"},
			},
			wantGroupID:  48879467316,
			wantGroupURL: "https://github.com/prime-radiant-inc/evener/actions/runs/48879467316",
			wantReason:   "https://github.com/prime-radiant-inc/evener/actions/runs/48879467316",
			notReason:    "https://github.com/prime-radiant-inc/evener/actions/runs/48879467349",
		},
		{
			name:      "failed_checks with running siblings names the candidate checks page",
			prID:      "PR_8843",
			base:      "main",
			now:       time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
			reason:    "failed_checks",
			wantClass: DropChecksFailed,
			runs: []GroupRun{
				{DatabaseID: 49155995458, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/49155995458", HeadBranch: prefix + "e72c78bb483bd905a89155dfaecf0ee00ad1d33f", HeadSHA: "e72c78bb483bd905a89155dfaecf0ee00ad1d33f"},
				{DatabaseID: 49155995328, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/49155995328", HeadBranch: prefix + "e72c78bb483bd905a89155dfaecf0ee00ad1d33f", HeadSHA: "e72c78bb483bd905a89155dfaecf0ee00ad1d33f"},
			},
			wantChecksURL: "https://github.com/prime-radiant-inc/evener/commit/e72c78bb483bd905a89155dfaecf0ee00ad1d33f/checks",
			wantReason:    "https://github.com/prime-radiant-inc/evener/commit/e72c78bb483bd905a89155dfaecf0ee00ad1d33f/checks",
			notReason:     "https://github.com/prime-radiant-inc/evener/actions/runs/49155995458",
		},
		{
			name:      "failed_checks ignores a stale candidate failure",
			base:      "main",
			now:       time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
			reason:    "failed_checks",
			wantClass: DropChecksFailed,
			runs: []GroupRun{
				{DatabaseID: 2001, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/2001", HeadBranch: prefix + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				{DatabaseID: 2002, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/2002", HeadBranch: prefix + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				{DatabaseID: 1001, URL: "https://github.com/prime-radiant-inc/evener/actions/runs/1001", Conclusion: "failure", HeadBranch: prefix + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			},
			wantChecksURL: "https://github.com/prime-radiant-inc/evener/commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/checks",
			wantReason:    "https://github.com/prime-radiant-inc/evener/commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/checks",
			notReason:     "https://github.com/prime-radiant-inc/evener/actions/runs/1001",
		},
		{
			name:   "run without a conclusion names its identity",
			base:   "main",
			reason: "failed_checks",
			runs: []GroupRun{{
				DatabaseID: 444555666,
				URL:        "https://example.invalid/runs/444555666",
				HeadBranch: "gh-readonly-queue/main/pr-6499-deadbeef",
			}},
			wantClass:    DropChecksFailed,
			wantGroupID:  444555666,
			wantGroupURL: "https://example.invalid/runs/444555666",
			wantReason:   "https://example.invalid/runs/444555666",
		},
		{
			name:         "unreadable reason still names the run",
			base:         "main",
			noEvent:      true,
			dropErr:      errors.New("HTTP 500"),
			runs:         []GroupRun{{DatabaseID: 42, URL: "https://example.invalid/42", HeadBranch: "gh-readonly-queue/main/pr-6499-deadbeef"}},
			wantClass:    DropReasonUnreadable,
			wantGroupID:  42,
			wantGroupURL: "https://example.invalid/42",
			wantReason:   "https://example.invalid/42",
		},
	}
	start := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.now
			if now.IsZero() {
				now = start
			}
			prID := tc.prID
			if prID == "" {
				prID = "PR_6499"
			}
			age := tc.age
			if age == 0 {
				age = time.Minute
			}
			var event *DropEvent
			if !tc.noEvent {
				event = &DropEvent{CreatedAt: now.Add(-age), Reason: tc.reason}
			}
			c := &scriptedClient{
				statusScript: []scriptedStatus{
					{status: Status{ID: prID, State: "OPEN", Base: tc.base, Entry: queueEntry(1)}},
					{status: Status{ID: prID, State: "OPEN", Base: tc.base}},
				},
				drop:    event,
				dropErr: tc.dropErr,
				runs:    tc.runs,
				runsErr: tc.runsErr,
			}
			clock := c.clock(&now)
			out, exitErr := Execute(context.Background(), opts(time.Minute), c, clock)
			if exitErr != nil {
				t.Fatalf("Execute: %v", exitErr)
			}
			if out.Kind != Dropped {
				t.Fatalf("Kind = %v, want Dropped", out.Kind)
			}
			if out.DropClass != tc.wantClass {
				t.Fatalf("DropClass = %v, want %v", out.DropClass, tc.wantClass)
			}
			if tc.wantGroupID == 0 {
				if out.Run.Group != nil {
					t.Fatalf("drop resolved run %q, want no resolved run", out.Run.String())
				}
			} else {
				if out.Run.Group == nil {
					t.Fatalf("drop named no resolved run; fallback was %q", out.Run.String())
				}
				if out.Run.Group.DatabaseID != tc.wantGroupID || out.Run.Group.URL != tc.wantGroupURL {
					t.Fatalf("drop named run %d (%s), want %d (%s)", out.Run.Group.DatabaseID, out.Run.Group.URL, tc.wantGroupID, tc.wantGroupURL)
				}
				if tc.notGroupID != 0 && out.Run.Group.DatabaseID == tc.notGroupID {
					t.Fatalf("drop named the other run %d, want %d", tc.notGroupID, tc.wantGroupID)
				}
			}
			if out.Run.Prefix != tc.wantPrefix {
				t.Fatalf("drop prefix = %q, want %q", out.Run.Prefix, tc.wantPrefix)
			}
			if out.Run.ChecksURL != tc.wantChecksURL {
				t.Fatalf("drop checks page = %q, want %q", out.Run.ChecksURL, tc.wantChecksURL)
			}
			if tc.wantReason != "" && !strings.Contains(out.Reason, tc.wantReason) {
				t.Fatalf("drop reason = %q, want it to name %s", out.Reason, tc.wantReason)
			}
			if tc.notReason != "" && strings.Contains(out.Reason, tc.notReason) {
				t.Fatalf("drop reason = %q, want it to exclude %s", out.Reason, tc.notReason)
			}
			wantRunCalls := 1
			if tc.noRunLookup {
				wantRunCalls = 0
			}
			if got := len(c.callsTo("MergeGroupRuns")); got != wantRunCalls {
				t.Fatalf("run list was read %d time(s), want %d", got, wantRunCalls)
			}
		})
	}
}

// TestLookupFailureIsRefused pins the class of a failed status read.
func TestLookupFailureIsRefused(t *testing.T) {
	t.Parallel()
	c := &fakeClient{statusErr: errors.New("HTTP 500")}
	_, exitErr := Execute(context.Background(), opts(0), c, SystemClock)
	if exitErr == nil || exitErr.Kind != LookupFailed {
		t.Fatalf("refusal = %+v, want LookupFailed", exitErr)
	}
}

// TestMergedStateEndsTheRunWithoutAnEnqueue pins that the PR's own state is
// what decides a merge: a MERGED pull request is reported, not enqueued.
func TestMergedStateEndsTheRunWithoutAnEnqueue(t *testing.T) {
	t.Parallel()
	sha := "abcdef0123456789abcdef0123456789abcdef01"
	c := &fakeClient{
		statuses: []Status{{ID: "PR_6499", State: "MERGED", MergeCommit: &sha}},
	}
	out, exitErr := Execute(context.Background(), opts(time.Minute), c, SystemClock)
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Kind != Merged || out.SHA != sha {
		t.Fatalf("outcome = %+v, want Merged with sha %s", out, sha)
	}
	if len(c.enqueued) != 0 {
		t.Fatalf("a merged PR was enqueued: %+v", c.enqueued)
	}
}

// TestMergedCommitWinsOverAStaleQueueSnapshot pins that the PR's own state
// decides a merge: the queue snapshot can lag a merge, so a verdict read from
// it alone reports a PR that already merged.
//
// The merge becomes visible only on the final observation, after the last
// scheduled poll: the status reads stay OPEN with a queue entry for the whole
// wait, and the merge lookup answers merged only once the deadline has passed.
// A merge visible up front would exit before polling, so the case depends on
// the final observation after the last poll.
func TestMergedCommitWinsOverAStaleQueueSnapshot(t *testing.T) {
	t.Parallel()
	const sha = "abcdef0123456789abcdef0123456789abcdef01"
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	c := &fakeClient{
		// Every read keeps the PR queued, so the run only ends by the merge
		// lookup: the queue snapshot never reports it.
		statuses: []Status{{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}},
		// A 90s wait makes one merge lookup before enqueueing, one after each
		// of three 30s polls, and one more on the deadline, so the fifth is the
		// final observation.
		mergedFromCall: 5,
		mergedSHA:      sha,
	}
	out, exitErr := Execute(context.Background(), opts(90*time.Second), c, (&fakeClock{now: now}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Kind != Merged || out.SHA != sha {
		t.Fatalf("outcome = %+v, want Merged with sha %s (a merge first visible after the last poll is not a timeout)", out, sha)
	}
	if c.mergedCalls != 5 {
		t.Fatalf("merge lookup ran %d time(s), want five (one up front, three polls, one final observation)", c.mergedCalls)
	}
}

// TestWaitingRunReportsTheQueuedPositionFirst pins the progress line a waiting
// run prints before it waits: the operator sees where the PR entered the queue,
// and the outcome line is still the last one.
func TestWaitingRunReportsTheQueuedPositionFirst(t *testing.T) {
	t.Parallel()
	var progress []Outcome
	req := opts(time.Minute)
	req.Progress = func(out Outcome) { progress = append(progress, out) }
	c := &fakeClient{statuses: []Status{{ID: "PR_6499", State: "OPEN", Entry: queueEntry(4)}}}
	out, exitErr := Execute(context.Background(), req, c, (&fakeClock{now: time.Now()}).clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if len(progress) != 1 || progress[0].Kind != Queued || progress[0].Position != 4 {
		t.Fatalf("progress = %+v, want one Queued outcome at position 4", progress)
	}
	if out.Kind != TimedOut {
		t.Fatalf("outcome = %+v, want TimedOut", out)
	}
}

// TestTimeoutReportsThePositionAndState pins the timeout verdict and the wait's
// bound: the clock advances by the requested wait and no further, and the
// outcome is a timeout, not a drop.
func TestTimeoutReportsThePositionAndState(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: now}
	c := &fakeClient{statuses: []Status{{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}}}
	out, exitErr := Execute(context.Background(), opts(90*time.Second), c, clock.clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if out.Kind != TimedOut || out.Position != 1 || out.QueueState != "QUEUED" {
		t.Fatalf("outcome = %+v, want TimedOut at position 1 in QUEUED", out)
	}
	if got := clock.now.Sub(now); got != 90*time.Second {
		t.Fatalf("wait ran %v, want exactly the requested 90s", got)
	}
	if c.runListCalls != 0 {
		t.Fatalf("run list was read %d time(s) on the timeout path", c.runListCalls)
	}
}

// TestCancelledWaitStopsPollingAndReportsAnInterrupt pins what a cancellation
// does to the wait's sleep: the wait wakes on the context, reports an
// interrupt, and never takes the timeout branch.
func TestCancelledWaitStopsPollingAndReportsAnInterrupt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var slept []time.Duration
	clock := Clock{
		// The fake ends the context when a poll would sleep, standing in for a
		// signal arriving while the helper waits.
		Sleep: func(_ context.Context, d time.Duration) bool {
			slept = append(slept, d)
			cancel()
			return false
		},
		Now: func() time.Time { return time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC) },
	}
	c := &fakeClient{statuses: []Status{{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}}}
	var stdout, stderr strings.Builder
	if code := Run(ctx, opts(time.Minute), c, clock, &stdout, &stderr); code != InterruptedExit {
		t.Fatalf("Run = exit %d, want %d (stdout %q, stderr %q)", code, InterruptedExit, stdout.String(), stderr.String())
	}
	if len(slept) != 1 {
		t.Fatalf("polls = %v, want the wait to stop at the first cancelled sleep", slept)
	}
	if strings.Contains(stdout.String(), "MERGEQ timeout") {
		t.Fatalf("an interrupted wait printed the timeout verdict: %q", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatal("an interrupted wait wrote no diagnostic")
	}
}

// TestWaitSleepsAtMostThePollInterval pins the poll's pacing: a long wait is
// bounded to one poll interval per sleep, so the last sleep is the remaining
// time rather than a full interval past the deadline.
func TestWaitSleepsAtMostThePollInterval(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	clock := Clock{
		Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			return true
		},
	}
	c := &fakeClient{statuses: []Status{{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}}}
	if _, exitErr := Execute(context.Background(), opts(75*time.Second), c, clock); exitErr != nil {
		t.Fatalf("Execute: %v", exitErr)
	}
	if len(sleeps) != 3 {
		t.Fatalf("sleeps = %v, want three (30s, 30s, 15s)", sleeps)
	}
	if sleeps[0] != 30*time.Second || sleeps[1] != 30*time.Second || sleeps[2] != 15*time.Second {
		t.Fatalf("sleeps = %v, want [30s 30s 15s]", sleeps)
	}
}

// TestReadStatusKeepsAnAnswerItsOwnAllowanceOutlived pins the distinction
// readStatus makes with its two contexts: the read context bounds how long
// the run waits, and the invocation context says whether the operator stopped
// it. An answer that arrived before the read's allowance expired stands while
// the invocation is live, and a cancelled invocation discards it.
func TestReadStatusKeepsAnAnswerItsOwnAllowanceOutlived(t *testing.T) {
	t.Parallel()
	// The read's allowance is already spent when the call returns: expired before
	// the read starts, which is the state an overrun leaves behind.
	spent, stopSpent := context.WithTimeout(context.Background(), -time.Second)
	defer stopSpent()
	c := &fakeClient{statuses: []Status{{ID: "PR_6499", State: "OPEN", Entry: queueEntry(6)}}}

	// The invocation is live, so the answer stands.
	st, exitErr := readStatus(spent, context.Background(), opts(0), c)
	if exitErr != nil {
		t.Fatalf("readStatus: %v, want the decoded status: the read's own allowance expired, the reply arrived before it did, and nobody stopped the invocation", exitErr)
	}
	if st.Entry == nil || st.Entry.Position != 6 {
		t.Fatalf("status = %+v, want position 6 from the reply the read returned", st)
	}

	// The invocation is stopped, so the answer does not stand: a live read
	// allowance never licenses ignoring a cancelled invocation.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, exitErr := readStatus(context.Background(), ctx, opts(0), c); exitErr == nil {
		t.Fatal("a cancelled invocation reported the decoded status as its outcome")
	} else if exitErr.Kind != Interrupted {
		t.Fatalf("kind = %v, want Interrupted: the operator stopped the invocation, and a stop outranks a reply that arrived behind it", exitErr.Kind)
	}
}

// TestAWrappedRefusalIsStillAnAnswer pins that a refusal is still an answer
// when it reaches the classifier wrapped, as Run's clients and the gh client
// wrap it: matching through wrapping keeps a wrapped refusal from being
// classified as an unknown outcome and reconciled against another operator's
// queue entry. The expired flag does not override the refusal.
func TestAWrappedRefusalIsStillAnAnswer(t *testing.T) {
	t.Parallel()
	refusal := &RefusalError{Detail: "the pull request is already in the merge queue, so --jump was refused"}
	if outcomeUnknown(refusal, false) {
		t.Fatal("a bare refusal was classified as an unknown outcome")
	}
	for _, wrapped := range []error{
		fmt.Errorf("enqueue: %w", refusal),
		fmt.Errorf("enqueue: %w: exit status 1", refusal),
		fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", refusal)),
	} {
		if outcomeUnknown(wrapped, false) {
			t.Fatalf("error = %v, classified as an unknown outcome: the refusal is wrapped, not absent, and reconciling it is what reports another operator's queue entry as this invocation's work", wrapped)
		}
		// And the expiry flag does not override it: the two are true at once when
		// a refusal arrives just before the allowance runs out.
		if outcomeUnknown(wrapped, true) {
			t.Fatalf("error = %v with an expired allowance, classified as an unknown outcome: the call answered no before its budget ran out, and the answer is an answer", wrapped)
		}
	}
	// The other direction still holds, so this test cannot be satisfied by a
	// classifier that calls everything an answer.
	if !outcomeUnknown(ErrOutcomeUnknown, false) {
		t.Fatal("ErrOutcomeUnknown was not classified as an unknown outcome")
	}
	if !outcomeUnknown(fmt.Errorf("enqueue: %w", ErrOutcomeUnknown), false) {
		t.Fatal("a wrapped ErrOutcomeUnknown was not classified as an unknown outcome")
	}
}

// TestAnInterruptedRecheckIsNotATimeout pins that the operator's stop outranks
// a position the run confirmed after the deadline: the recheck after the last
// poll is interrupted, and the run exits with the interrupt code instead of
// reporting a timeout that tells the caller to repeat a wait they cancelled.
// A recheck that fails or runs out while the invocation is live leaves the
// confirmed position as a timeout with that position.
func TestAnInterruptedRecheckIsNotATimeout(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &scriptedClient{statusScript: []scriptedStatus{
		{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(4)}},
		{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(4)}},
		{cancel: cancel, err: context.Canceled},
	}}
	clock := c.clock(&now)
	var stdout, stderr strings.Builder
	if code := Run(ctx, opts(time.Second), c, clock, &stdout, &stderr); code != InterruptedExit {
		t.Fatalf("Run = exit %d (stdout %q, stderr %q), want %d: the operator stopped the final recheck, and reporting a timeout at exit 1 tells the caller to repeat a wait they cancelled", code, stdout.String(), stderr.String(), InterruptedExit)
	}
	if strings.Contains(stdout.String(), "timeout") {
		t.Fatalf("stdout %q reports a timeout: the run did not time out, it was stopped, and the confirmed position must not be printed as one", stdout.String())
	}
}

// TestACompleteReplyAfterTheSignalIsNotAQueueVerdict pins the other half: a
// cancelled wait whose reply did arrive.
//
// gh writes its JSON and exits, and a descendant it left behind holds the output
// pipe open until the drain bound. The reply is complete and valid, so a run that
// interprets it reports the verdict it describes -- here, a merge -- for a wait
// the operator stopped, while the launcher reports 130 for the same invocation.
// The read is allowed to finish, and the answer to it is not used.
func TestACompleteReplyAfterTheSignalIsNotAQueueVerdict(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	c := &scriptedClient{statusScript: []scriptedStatus{
		{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}},
		{status: Status{ID: "PR_6499", State: mergedState, MergeCommit: new(string)}, cancel: cancel},
	}}
	clock := c.clock(&now)
	var stdout, stderr strings.Builder
	if code := Run(ctx, opts(30*time.Second), c, clock, &stdout, &stderr); code != InterruptedExit {
		t.Fatalf("Run = exit %d, want %d: the reply arrived after the operator cancelled, and reporting its verdict says a wait they stopped reached its own conclusion (stdout %q)", code, InterruptedExit, stdout.String())
	}
	// The run has to have REACHED the final observation. A client that cancels on
	// the initial status read never enters the wait, so at least one later read
	// must have been made.
	if c.statusCalls() <= 1 {
		t.Fatal("the run never made a read after the initial one, so no reply arrived late and the case proves nothing about the one it exists to reject")
	}
	// The wait reported where the PR entered the queue, which is not a terminal
	// verdict: it is the progress line the script always printed.
	if !strings.Contains(stdout.String(), "MERGEQ queued position=1") {
		t.Fatalf("the wait printed no queued progress line (stdout %q): the run did not reach the wait this case is about", stdout.String())
	}
	// And no terminal verdict: no MERGEQ line other than that progress line.
	for line := range strings.SplitSeq(strings.TrimSpace(stdout.String()), "\n") {
		if strings.HasPrefix(line, "MERGEQ ") && line != "MERGEQ queued position=1" {
			t.Fatalf("a cancelled wait printed the terminal verdict %q: the reply arrived after the operator cancelled, and reporting it says a wait they stopped reached its own conclusion", line)
		}
	}
}

// TestAPollWhoseStatusQueryExhaustsItsBudgetStillGetsTheFinalObservation pins
// the status query inside a poll: its own allowance can run out under a live
// invocation after `gh pr view` answered that the PR is not merged. The read
// then has no status, and the poll's exhausted allowance is not the end of the
// run because a final observation still follows. The poll keeps a sliver of the
// wait so its own budget runs out, and the merge is visible to the observation
// that follows.
func TestAPollWhoseStatusQueryExhaustsItsBudgetStillGetsTheFinalObservation(t *testing.T) {
	t.Parallel()
	sha := "abcdef0123456789abcdef0123456789abcdef01"
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	c := &scriptedClient{
		statusScript: []scriptedStatus{
			{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(3)}},
			{wait: true, advance: time.Second},
		},
		mergeScript: []scriptedMerge{{}, {}, {sha: sha, merged: true}},
	}
	c.now = &now
	clock := Clock{
		Now: func() time.Time { return now },
		// The sleep leaves a millisecond of the caller's wait, so the poll reads
		// on that instead of drawing the post-deadline allowance.
		Sleep: func(_ context.Context, d time.Duration) bool { now = now.Add(d - time.Millisecond); return true },
	}
	out, exitErr := Execute(context.Background(), opts(400*time.Millisecond), c, clock)
	if exitErr != nil {
		t.Fatalf("Execute: %v, want the merge the final observation read: a poll that spent its own allowance on a live invocation is not the end of the run", exitErr)
	}
	if out.Kind != Merged || out.SHA != sha {
		t.Fatalf("outcome = %+v, want Merged with sha %s: the final observation had its own allowance and read the merge", out, sha)
	}
	merges := 0
	pollProbe, pollStatus, finalProbe := -1, -1, -1
	for i, call := range c.requests {
		switch call.Method {
		case "MergedCommit":
			merges++
			if merges == 2 {
				pollProbe = i
			}
			if merges == 3 {
				finalProbe = i
			}
		case "Status":
			if merges == 2 {
				pollStatus = i
			}
		}
	}
	if pollProbe < 0 || pollStatus < pollProbe || finalProbe < pollStatus {
		t.Fatalf("requests = %+v, want the poll's merge probe, the status query that spends its allowance, and the final merge probe in that order", c.requests)
	}
}

// TestAMergeThatOutlivedItsReadAllowanceIsStillAMerge pins that a decoded
// MERGED answer outranks an expired read allowance at both merge read sites,
// and only an operator cancellation outranks the answer:
//
//   - mergedOutcome returns a complete MERGED reply even when the read's
//     allowance expired while the pipe drained.
//   - startupEnding returns no failure for a decoded starting status when the
//     starting allowance expired alongside it.
//
// The allowance is already spent when the call returns, which is the state an
// overrun leaves behind. Asserting that state directly keeps the case free of
// a real allowance wait.
func TestAMergeThatOutlivedItsReadAllowanceIsStillAMerge(t *testing.T) {
	t.Parallel()
	const sha = "abcdef0123456789abcdef0123456789abcdef01"
	c := &fakeClient{mergedSHA: sha, merged: true}
	spent, stopSpent := context.WithTimeout(context.Background(), -time.Second)
	defer stopSpent()

	// The merge probe: the invocation is live, so the decoded merge stands.
	out, merged, exitErr := mergedOutcome(spent, context.Background(), opts(0), c)
	if exitErr != nil {
		t.Fatalf("mergedOutcome: %v, want the decoded merge: the read's own allowance expired, the reply arrived before it did, and nobody stopped the invocation", exitErr)
	}
	if !merged || out.Kind != Merged || out.SHA != sha {
		t.Fatalf("mergedOutcome = %+v merged=%v, want Merged with sha %s", out, merged, sha)
	}

	// The same probe with the invocation cancelled: the stop outranks the answer.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, exitErr := mergedOutcome(spent, cancelled, opts(0), c); exitErr == nil || exitErr.Kind != Interrupted {
		t.Fatalf("mergedOutcome under a cancelled invocation = %+v, want Interrupted: the operator's stop outranks the answer", exitErr)
	}

	// The starting status: a read that answered is not a lookup failure just
	// because the starting allowance expired alongside it.
	if exitErr := startupEnding(context.Background(), nil); exitErr != nil {
		t.Fatalf("startupEnding = %+v, want no refusal: an answer outranks the expired starting allowance", exitErr)
	}
	// And an unanswered read is still the lookup failure, not a merge.
	if exitErr := startupEnding(context.Background(), startupNotRead()); exitErr == nil || exitErr.Kind != LookupFailed {
		t.Fatalf("startupEnding with no answer = %+v, want LookupFailed", exitErr)
	}
}

// TestASupplementalProbeThatTimesOutKeepsTheStatusItSuppressed pins that the
// `gh pr view` probe only upgrades a queue read into a merge, so its exhausted
// allowance cannot discard the position the status read supplied.
//
// The allowance is already spent when the probe returns, which is the state an
// overrun leaves behind. Driving startupProbeEnding with that ending asserts the
// deadline rule rather than waiting a real thirty-second allowance out.
func TestASupplementalProbeThatTimesOutKeepsTheStatusItSuppressed(t *testing.T) {
	t.Parallel()
	// refusalFor answered the probe's own read context: an inner spent allowance
	// arrives as Interrupted with the invocation still live.
	spent := &ExitError{Kind: Interrupted, Detail: context.DeadlineExceeded.Error()}
	if got := startupProbeEnding(context.Background(), spent); got != nil {
		t.Fatalf("startupProbeEnding = %+v, want no ending: the probe only supplements a status that already answered", got)
	}

	// The operator's stop is not the allowance, and it outranks the answer.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := startupProbeEnding(cancelled, spent); got == nil || got.Kind != Interrupted {
		t.Fatalf("startupProbeEnding under a cancelled invocation = %+v, want Interrupted: the operator's stop outranks the status the probe supplements", got)
	}

	// A real defect still passes through: this drops the allowance's ending, not
	// every failure the probe can report.
	defect := &ExitError{Kind: LookupFailed, Detail: "decode pr view"}
	if got := startupProbeEnding(context.Background(), defect); got != defect {
		t.Fatalf("startupProbeEnding = %+v, want the defect it was given", got)
	}

	// And a probe that answered leaves nothing behind.
	if got := startupProbeEnding(context.Background(), nil); got != nil {
		t.Fatalf("startupProbeEnding = %+v, want no ending", got)
	}
}

// TestASupplementalProbeKeepsThePositionEndToEnd drives the supplemental probe
// through Execute: the status answers, the probe returns the allowance's
// ending, and `--wait 0` reports the position rather than exit 2. A decoded
// merge still wins over the status it supplements.
func TestASupplementalProbeKeepsThePositionEndToEnd(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: now}
	c := &scriptedClient{
		statusScript: []scriptedStatus{{status: Status{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(4)}}},
		mergeScript:  []scriptedMerge{{err: context.DeadlineExceeded}},
	}
	out, exitErr := Execute(context.Background(), opts(0), c, clock.clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v, want the position the status read reported: the probe that supplements it could not be read", exitErr)
	}
	if out.Kind != Queued || out.Position != 4 {
		t.Fatalf("outcome = %+v, want Queued at position 4", out)
	}

	// A decoded merge still wins over the status it supplements.
	const sha = "abcdef0123456789abcdef0123456789abcdef01"
	merged := &scriptedClient{
		statusScript: []scriptedStatus{{status: Status{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(4)}}},
		mergeScript:  []scriptedMerge{{sha: sha, merged: true}},
	}
	out, exitErr = Execute(context.Background(), opts(0), merged, clock.clock())
	if exitErr != nil {
		t.Fatalf("Execute: %v, want the merge the probe read", exitErr)
	}
	if out.Kind != Merged || out.SHA != sha {
		t.Fatalf("outcome = %+v, want Merged with sha %s", out, sha)
	}
}

// TestRunExitCodes pins the contract the launcher's callers depend on: 0 for
// queued and merged, 1 for drop and timeout, 2 for every refusal.
func TestRunExitCodes(t *testing.T) {
	t.Parallel()
	sha := "abcdef0123456789abcdef0123456789abcdef01"
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		c    Client
		wait time.Duration
		code int
		// marker is the documented outcome marker this ending prints, and
		// fields are the machine-readable values that must appear on the same
		// line. They are the contract a caller parses; the prose around them is
		// not asserted.
		marker string
		fields []string
	}{
		{
			name: "queued",
			c: &fakeClient{statuses: []Status{
				{ID: "PR_6499", State: "OPEN"},
				{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)},
			}},
			code:   0,
			marker: "MERGEQ queued",
			fields: []string{"position=1"},
		},
		{
			name:   "merged",
			c:      &fakeClient{statuses: []Status{{ID: "PR_6499", State: "MERGED", MergeCommit: &sha}}},
			code:   0,
			marker: "MERGEQ merged",
			fields: []string{"sha=" + sha},
		},
		{
			name: "merge first visible after queue removal",
			c: &fakeClient{
				statuses: []Status{
					{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)},
					{ID: "PR_6499", State: "OPEN", Base: "main"},
				},
				drop:           &DropEvent{CreatedAt: now, Reason: "merged"},
				mergedFromCall: 3, // Startup and the poll both precede the removal event.
				mergedSHA:      sha,
			},
			wait:   time.Minute,
			code:   0,
			marker: "MERGEQ merged",
			fields: []string{"sha=" + sha},
		},
		{
			name: "dropped",
			c: &fakeClient{
				statuses: []Status{
					{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)},
					{ID: "PR_6499", State: "OPEN", Base: "main"},
				},
				drop: &DropEvent{CreatedAt: now.Add(-time.Minute), Reason: "failed_checks"},
				runs: []GroupRun{{
					DatabaseID: 987654321,
					URL:        "https://example.invalid/runs/987654321",
					Conclusion: "failure",
					HeadBranch: "gh-readonly-queue/main/pr-6499-deadbeef",
				}},
			},
			wait:   time.Minute,
			code:   1,
			marker: "MERGEQ dropped",
			fields: []string{"state=OPEN", "987654321", "https://example.invalid/runs/987654321"},
		},
		{
			name:   "timed out",
			c:      &fakeClient{statuses: []Status{{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}}},
			wait:   time.Minute,
			code:   1,
			marker: "MERGEQ timeout",
			fields: []string{"position=1", "state=QUEUED"},
		},
		{
			name: "refused",
			c:    &fakeClient{statusErr: errors.New("HTTP 500")},
			code: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr strings.Builder
			code := Run(context.Background(), opts(tc.wait), tc.c, (&fakeClock{now: now}).clock(), &stdout, &stderr)
			if code != tc.code {
				t.Fatalf("Run = exit %d, want %d (stdout %q, stderr %q)", code, tc.code, stdout.String(), stderr.String())
			}
			if code == 2 {
				if stdout.Len() != 0 || stderr.Len() == 0 {
					t.Fatalf("a refusal belongs on stderr only: stdout %q, stderr %q", stdout.String(), stderr.String())
				}
				return
			}
			if stderr.Len() != 0 {
				t.Fatalf("an outcome run wrote stderr %q", stderr.String())
			}
			// The last line is always the outcome, and it carries this ending's
			// own marker and fields: a waiting run prints the queued position
			// first, and a caller reads the verdict from the final line. A
			// renderer that printed the wrong marker, or dropped a field, must
			// fail here even when the exit code is right.
			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			last := lines[len(lines)-1]
			if !strings.HasPrefix(last, tc.marker) {
				t.Fatalf("last line = %q, want the %q outcome line", last, tc.marker)
			}
			for _, field := range tc.fields {
				if !strings.Contains(last, field) {
					t.Fatalf("last line = %q, want it to carry %q", last, field)
				}
			}
		})
	}
}

// TestAPostDeadlineAnswerIsThisInstantsQueue covers the reads that answer
// after the deadline from each place a run makes them: the recheck after the
// loop, the confirmation after an enqueue, and the wait's own poll. Each
// answer arrives after the deadline, so it is this instant's queue and the
// timeout verdict is exit 1 with the position it confirmed.
func TestAPostDeadlineAnswerIsThisInstantsQueue(t *testing.T) {
	cases := []struct {
		name         string
		wait         time.Duration
		client       *scriptedClient
		wantExit     int
		wantPosition int64
	}{
		{
			name: "stalled recheck after a post-deadline poll",
			wait: time.Second,
			client: &scriptedClient{statusScript: []scriptedStatus{
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(4)}},
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(4)}, advance: finalObservationAllowance - time.Millisecond},
				{wait: true},
			}},
			wantExit:     1,
			wantPosition: 4,
		},
		{
			name: "failed recheck after a post-deadline poll",
			wait: time.Second,
			client: &scriptedClient{statusScript: []scriptedStatus{
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(4)}},
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(4)}},
				{err: errors.New("read tcp: connection reset by peer")},
			}},
			wantExit:     1,
			wantPosition: 4,
		},
		{
			name: "post-deadline confirmation with a stalled recheck",
			wait: 2 * time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{spend: 2 * time.Second}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(7)}, advance: finalObservationAllowance - time.Millisecond},
					{wait: true},
				},
			},
			wantExit:     1,
			wantPosition: 7,
		},
		{
			name: "confirmation answering after the deadline",
			wait: time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(5)}, advance: 2 * finalObservationAllowance},
				},
			},
			wantExit:     1,
			wantPosition: 5,
		},
		{
			name: "poll answering after the deadline",
			wait: time.Second,
			client: &scriptedClient{statusScript: []scriptedStatus{
				{status: Status{ID: "PR_6499", State: "OPEN"}},
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(9)}},
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(9)}, advance: time.Millisecond},
				{err: context.DeadlineExceeded},
			}},
			wantExit:     1,
			wantPosition: 9,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
			c := tc.client
			clock := c.clock(&now)
			var stdout, stderr strings.Builder
			code := Run(context.Background(), opts(tc.wait), c, clock, &stdout, &stderr)
			if code != tc.wantExit {
				t.Fatalf("Run = exit %d (stdout %q, stderr %q), want %d", code, stdout.String(), stderr.String(), tc.wantExit)
			}
			if !strings.Contains(stdout.String(), fmt.Sprintf("position=%d", tc.wantPosition)) {
				t.Fatalf("stdout %q does not name position=%d: the post-deadline answer was discarded", stdout.String(), tc.wantPosition)
			}
		})
	}
}

// TestTheConfirmationDrawsOnThePostDeadlineAllowance covers the confirmation
// read after an enqueue: a spent wait leaves a post-deadline allowance, a
// read that starts before the deadline is given the shared allowance rather
// than the fraction of the wait left, and a run with no wait starts that
// allowance when the confirmation starts.
func TestTheConfirmationDrawsOnThePostDeadlineAllowance(t *testing.T) {
	cases := []struct {
		name   string
		wait   time.Duration
		client *scriptedClient
		check  func(t *testing.T, out Outcome, exitErr *ExitError, c *scriptedClient)
	}{
		{
			name: "confirmation after the wait spent",
			wait: time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{spend: time.Second}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(2)}, refuseExpired: true},
				},
			},
			check: func(t *testing.T, out Outcome, exitErr *ExitError, _ *scriptedClient) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the confirmation to draw on the post-deadline allowance and report where the accepted enqueue landed", exitErr)
				}
				if out.Kind != TimedOut || out.Position != 2 {
					t.Fatalf("outcome = %+v, want TimedOut at position 2: the enqueue was accepted, the confirmation read confirmed it, and only the wait had run out", out)
				}
			},
		},
		{
			name: "confirmation starts before the deadline",
			wait: 2 * time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{spend: 2*time.Second - time.Millisecond}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(6)}},
				},
			},
			check: func(t *testing.T, out Outcome, exitErr *ExitError, c *scriptedClient) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the confirmation to answer", exitErr)
				}
				var confirmation *scriptedCall
				for _, call := range c.requests {
					if call.Method == "Status" && call.AfterEnqueue {
						confirmation = &call
						break
					}
				}
				if confirmation == nil {
					t.Fatal("no status read followed the enqueue, so the confirmation was not made")
				}
				if !confirmation.HadDeadline || confirmation.Budget <= time.Second {
					t.Fatalf("the confirmation was handed budget %v (deadline %v), want the shared post-deadline allowance: a mutation accepted just before expiry leaves it a sliver of the wait", confirmation.Budget, confirmation.HadDeadline)
				}
			},
		},
		{
			name: "no wait with a lost reply",
			wait: 0,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{spend: 2 * finalObservationAllowance, err: fmt.Errorf("gh: %w", ErrIncompleteReply)}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}, refuseExpired: true},
				},
			},
			check: func(t *testing.T, out Outcome, exitErr *ExitError, _ *scriptedClient) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the confirmation read to happen and report where the enqueue landed", exitErr)
				}
				if out.Kind != Queued || out.Position != 1 {
					t.Fatalf("outcome = %+v, want Queued at position 1: the mutation's ending was unknown, the read that followed found the entry", out)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
			c := tc.client
			clock := c.clock(&now)
			out, exitErr := Execute(context.Background(), opts(tc.wait), c, clock)
			tc.check(t, out, exitErr, c)
		})
	}
}

// TestTheWaitBoundsItsReads covers the deadlines reads receive after the
// wait begins and after the enqueue: a wait's reads carry deadlines within
// the wait, the post-deadline allowance is spent once rather than per read,
// and every confirmation read after an enqueue carries a deadline.
func TestTheWaitBoundsItsReads(t *testing.T) {
	cases := []struct {
		name       string
		wait       time.Duration
		client     *scriptedClient
		useExecute bool
		check      func(t *testing.T, c *scriptedClient, start, now time.Time, stdout string)
	}{
		{
			name:   "a wait whose sleeps spend its budget",
			wait:   60 * time.Second,
			client: &scriptedClient{statusScript: []scriptedStatus{{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}}}},
			check: func(t *testing.T, c *scriptedClient, _, _ time.Time, stdout string) {
				reads := c.readsAfterWait()
				if len(reads) == 0 {
					t.Fatalf("no read was made during the wait, so this case did not reach the path it exists to test (reads %d, stdout %q)", len(c.reads()), stdout)
				}
				if expired := c.expiredAfterWait(); expired != 0 {
					t.Fatalf("%d read(s) were issued on a context that was already over, so those gh calls could never have started", expired)
				}
				for i, call := range reads {
					if !call.HadDeadline {
						t.Fatalf("poll read %d of %d was issued with a context carrying no deadline: the wait's budget bounds only the sleeps", i+1, len(reads))
					}
					if call.Budget > 2*pollInterval {
						t.Fatal("a read was given a budget reaching past the end of the wait, so the limit the caller set is not the limit the reads obey")
					}
				}
			},
		},
		{
			name: "a wait whose reads spend the post-deadline allowance",
			wait: time.Second,
			client: &scriptedClient{statusScript: []scriptedStatus{
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}},
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}, advance: finalObservationAllowance},
			}},
			check: func(t *testing.T, c *scriptedClient, start, now time.Time, stdout string) {
				if len(c.readsAfterWait()) == 0 {
					t.Fatalf("no read was made during the wait, so this case did not reach the path it exists to test (reads %d, stdout %q)", len(c.reads()), stdout)
				}
				if limit := time.Second + finalObservationAllowance; now.Sub(start) > limit {
					t.Fatalf("the run went on for %v against a --wait of %v, want at most %v: each post-deadline read starting its own allowance is how --wait 1 spent about a minute reading", now.Sub(start), time.Second, limit)
				}
			},
		},
		{
			name:       "confirmation read with no wait is bounded",
			wait:       0,
			client:     &scriptedClient{statusScript: []scriptedStatus{{status: Status{ID: "PR_6499", State: "OPEN"}}, {status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}}}},
			useExecute: true,
			check:      checkFirstConfirmationBounded,
		},
		{
			name:       "confirmation read with a wait is bounded",
			wait:       60 * time.Second,
			client:     &scriptedClient{statusScript: []scriptedStatus{{status: Status{ID: "PR_6499", State: "OPEN"}}, {status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}}}},
			useExecute: true,
			check:      checkFirstConfirmationBounded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
			start := now
			c := tc.client
			clock := c.clock(&now)
			var stdout, stderr strings.Builder
			if tc.useExecute {
				_, _ = Execute(context.Background(), opts(tc.wait), c, clock)
			} else {
				_ = Run(context.Background(), opts(tc.wait), c, clock, &stdout, &stderr)
			}
			tc.check(t, c, start, now, stdout.String())
		})
	}
}

func checkFirstConfirmationBounded(t *testing.T, c *scriptedClient, _, _ time.Time, _ string) {
	var after []scriptedCall
	for _, call := range c.callsTo("Status") {
		if call.AfterEnqueue {
			after = append(after, call)
		}
	}
	if len(after) == 0 {
		t.Fatalf("no status read followed the enqueue, so this case did not reach the read it exists to bound (reads %d)", c.statusCalls())
	}
	if !after[0].HadDeadline {
		t.Fatal("the status read that decides whether the enqueue landed was issued on a context carrying no deadline: a stalled gh call there holds the command past the limit the caller set")
	}
}

// TestStartingReadBoundedAndInterrupt covers the starting lookup: its read
// carries a finite allowance, and a signal during it is the interrupt rather
// than a lookup failure.
func TestStartingReadBoundedAndInterrupt(t *testing.T) {
	cases := []struct {
		name         string
		statuses     []scriptedStatus
		injectCancel bool
		cancelStep   int
		check        func(t *testing.T, code int, stdout, stderr string, c *scriptedClient)
	}{
		{
			name:     "a stalled starting lookup carries a deadline",
			statuses: []scriptedStatus{{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}}},
			check: func(t *testing.T, _ int, _, _ string, c *scriptedClient) {
				reads := c.callsTo("Status")
				if len(reads) == 0 || !reads[0].HadDeadline {
					t.Fatal("the first status read was issued on a context carrying no deadline: a stalled gh pr view holds the whole invocation before the wait it was asked for even starts")
				}
			},
		},
		{
			name:         "a signal during the starting lookup is an interrupt",
			statuses:     []scriptedStatus{{err: errors.New("gh: signal: killed"), wait: true}},
			injectCancel: true,
			cancelStep:   0,
			check: func(t *testing.T, code int, _, stderr string, _ *scriptedClient) {
				if code != InterruptedExit {
					t.Fatalf("Run = exit %d, want %d: a starting read ended by the operator's signal is not a lookup failure", code, InterruptedExit)
				}
				if stderr == "" {
					t.Fatal("an interrupted run wrote no diagnostic")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
			c := &scriptedClient{statusScript: tc.statuses}
			clock := c.clock(&now)
			ctx := context.Background()
			if tc.injectCancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				t.Cleanup(cancel)
				c.statusScript[tc.cancelStep].cancel = cancel
			}
			var stdout, stderr strings.Builder
			code := Run(ctx, opts(time.Hour), c, clock, &stdout, &stderr)
			tc.check(t, code, stdout.String(), stderr.String(), c)
		})
	}
}

// TestEnqueueRequest covers the enqueue call itself: the request carries this
// repository and pull request, a queued PR gets no enqueue call, and --jump
// rides on the call. The requests are the arguments production code passed,
// compared with the expected values in each row.
func TestEnqueueRequest(t *testing.T) {
	cases := []struct {
		name         string
		jump         bool
		client       *scriptedClient
		wantRepo     string
		wantPRID     string
		wantJump     bool
		wantEnqueues int
		wantRunCalls int
		check        func(t *testing.T, out Outcome, exitErr *ExitError)
	}{
		{
			name: "a queued no-jump enqueue",
			client: &scriptedClient{statusScript: []scriptedStatus{
				{status: Status{ID: "PR_6499", State: "OPEN"}},
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}},
			}},
			wantRepo:     "prime-radiant-inc/evener",
			wantPRID:     "PR_6499",
			wantJump:     false,
			wantEnqueues: 1,
			wantRunCalls: 0,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v", exitErr)
				}
				if out.Kind != Queued || out.Position != 1 {
					t.Fatalf("outcome = %+v, want Queued at position 1", out)
				}
			},
		},
		{
			name: "jump rides on the enqueue call",
			jump: true,
			client: &scriptedClient{statusScript: []scriptedStatus{
				{status: Status{ID: "PR_6499", State: "OPEN"}},
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(1)}},
			}},
			wantRepo:     "prime-radiant-inc/evener",
			wantPRID:     "PR_6499",
			wantJump:     true,
			wantEnqueues: 1,
			wantRunCalls: -1,
			check: func(t *testing.T, _ Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v", exitErr)
				}
			},
		},
		{
			name: "jump on a queued PR is refused",
			jump: true,
			client: &scriptedClient{statusScript: []scriptedStatus{
				{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(3)}},
			}},
			wantEnqueues: 0,
			wantRunCalls: -1,
			check: func(t *testing.T, _ Outcome, exitErr *ExitError) {
				if exitErr == nil {
					t.Fatal("--jump on a queued PR must be refused")
				}
				if exitErr.Kind != JumpRefused || exitErr.Position != 3 {
					t.Fatalf("refusal = %+v, want JumpRefused at position 3", exitErr)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
			c := tc.client
			clock := c.clock(&now)
			req := opts(0)
			req.Jump = tc.jump
			out, exitErr := Execute(context.Background(), req, c, clock)
			tc.check(t, out, exitErr)
			enqueues := c.callsTo("Enqueue")
			if len(enqueues) != tc.wantEnqueues {
				t.Fatalf("enqueue calls = %d, want %d", len(enqueues), tc.wantEnqueues)
			}
			for _, call := range enqueues {
				if call.Repo != tc.wantRepo || call.PR != tc.wantPRID || call.Jump != tc.wantJump {
					t.Fatalf("enqueue request = repo %q pr %q jump %v, want repo %q pr %q jump %v", call.Repo, call.PR, call.Jump, tc.wantRepo, tc.wantPRID, tc.wantJump)
				}
			}
			if tc.wantRunCalls >= 0 {
				if got := len(c.callsTo("MergeGroupRuns")); got != tc.wantRunCalls {
					t.Fatalf("run list was read %d time(s) on the enqueue path, want %d", got, tc.wantRunCalls)
				}
			}
		})
	}
}

// TestEnqueueOutcomes covers what the run reports after an enqueue: a reply
// that named an entry keeps its position, a waiting run keeps waiting for the
// outcome, a fresh status outranks the reply, a gone entry is a drop when the
// reply named one and a failure when it did not, and a lost or expired reply
// is reconciled against the queue.
func TestEnqueueOutcomes(t *testing.T) {
	const sha = "abcdef0123456789abcdef0123456789abcdef01"
	start := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name             string
		wait             time.Duration
		client           *scriptedClient
		cancelStatusStep int
		check            func(t *testing.T, out Outcome, exitErr *ExitError)
	}{
		{
			name: "confirmed entry, refresh fails, no wait",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: &QueueEntry{Position: 5}, err: fmt.Errorf("gh: %w", ErrIncompleteReply)}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{err: errors.New("read tcp: connection reset by peer")},
				},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the position the mutation's reply named", exitErr)
				}
				if out.Kind != Queued || out.Position != 5 {
					t.Fatalf("outcome = %+v, want Queued at position 5: that is the entry the mutation returned", out)
				}
			},
		},
		{
			name: "unconfirmed mutation, refresh fails",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{err: fmt.Errorf("gh: %w", ErrIncompleteReply)}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{err: errors.New("read tcp: connection reset by peer")},
				},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, _ Outcome, exitErr *ExitError) {
				if exitErr == nil || exitErr.Kind != LookupFailed {
					t.Fatalf("refusal = %+v, want LookupFailed: no reply named an entry, so nothing established the enqueue", exitErr)
				}
			},
		},
		{
			name: "confirmed entry, every read fails while waiting",
			wait: 30 * time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: &QueueEntry{Position: 5}, err: fmt.Errorf("gh: %w", ErrIncompleteReply)}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{err: errors.New("read tcp: connection reset by peer")},
				},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, waited Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the timeout verdict at the confirmed position", exitErr)
				}
				if waited.Kind != TimedOut || waited.Position != 5 || waited.QueueState != absent {
					t.Fatalf("outcome = %+v, want TimedOut at position 5 and the state %q", waited, absent)
				}
			},
		},
		{
			name: "operator cancels during confirmation without a wait",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: &QueueEntry{Position: 5, State: "QUEUED"}}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{cancel: func() {}, wait: true},
				},
			},
			cancelStatusStep: 1,
			check: func(t *testing.T, _ Outcome, exitErr *ExitError) {
				if exitErr == nil || exitErr.Kind != Interrupted {
					t.Fatalf("refusal = %+v, want Interrupted: the operator's stop outranks the confirmed position", exitErr)
				}
			},
		},
		{
			name: "operator cancels during confirmation with a wait",
			wait: 30 * time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: &QueueEntry{Position: 5, State: "QUEUED"}}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{cancel: func() {}, wait: true},
				},
			},
			cancelStatusStep: 1,
			check: func(t *testing.T, _ Outcome, exitErr *ExitError) {
				if exitErr == nil || exitErr.Kind != Interrupted {
					t.Fatalf("refusal = %+v, want Interrupted: a stop during the confirmation outranks the confirmed position even when a wait was asked for", exitErr)
				}
			},
		},
		{
			name: "confirmed entry, refresh fails, then the queue merges",
			wait: 90 * time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: &QueueEntry{Position: 5}, err: fmt.Errorf("gh: %w", ErrIncompleteReply)}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{err: errors.New("read tcp: connection reset by peer")},
				},
				mergeScript: []scriptedMerge{{}, {sha: sha, merged: true}},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v", exitErr)
				}
				if out.Kind != Merged || out.SHA != sha {
					t.Fatalf("outcome = %+v, want Merged with sha %s: the wait had 90 seconds left and the queue merged the pull request inside it", out, sha)
				}
			},
		},
		{
			name: "confirmed entry, mutation reported no failure, then the queue merges",
			wait: 90 * time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: &QueueEntry{Position: 5}}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{err: errors.New("read tcp: connection reset by peer")},
				},
				mergeScript: []scriptedMerge{{}, {sha: sha, merged: true}},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v", exitErr)
				}
				if out.Kind != Merged || out.SHA != sha {
					t.Fatalf("outcome = %+v, want Merged with sha %s: the mutation named the entry, only the confirmation failed, and the wait had 90 seconds left", out, sha)
				}
			},
		},
		{
			name: "confirmed entry, refresh fails, then the queue drops it",
			wait: 90 * time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: &QueueEntry{Position: 5}, err: fmt.Errorf("gh: %w", ErrIncompleteReply)}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{err: errors.New("read tcp: connection reset by peer")},
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
				},
				drop: &DropEvent{CreatedAt: start.Add(-time.Minute), Reason: "failed_checks"},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the drop the poll observed", exitErr)
				}
				if out.Kind != Dropped || out.PRState != "OPEN" {
					t.Fatalf("outcome = %+v, want Dropped: the poll after the confirmation read the entry gone", out)
				}
			},
		},
		{
			name: "fresh status outranks the confirmed entry",
			wait: 90 * time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: &QueueEntry{Position: 5}, err: fmt.Errorf("gh: %w", ErrIncompleteReply)}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{err: errors.New("read tcp: connection reset by peer")},
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main", Entry: queueEntry(2)}},
				},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v", exitErr)
				}
				if out.Kind != TimedOut || out.Position != 2 || out.QueueState != "QUEUED" {
					t.Fatalf("outcome = %+v, want TimedOut at position 2 in QUEUED: that is the read the poll made, and it is newer than the mutation's reply", out)
				}
			},
		},
		{
			name: "confirmed entry, confirmation finds it gone",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{entry: queueEntry(2)}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
				},
				drop: &DropEvent{CreatedAt: start.Add(-time.Minute), Reason: "failed_checks"},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the drop reported", exitErr)
				}
				if out.Kind != Dropped {
					t.Fatalf("outcome = %+v, want Dropped", out)
				}
				if out.DropClass != DropChecksFailed {
					t.Fatalf("DropClass = %v, want %v: the queue's own removal reason was available and explains the drop", out.DropClass, DropChecksFailed)
				}
			},
		},
		{
			name: "no reply named an entry and no read found one",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Base: "main"}},
				},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, _ Outcome, exitErr *ExitError) {
				if exitErr == nil {
					t.Fatal("an enqueue that was never confirmed and left no entry was reported as success")
				}
				if exitErr.Kind != EnqueueLeftNoEntry {
					t.Fatalf("kind = %v, want EnqueueLeftNoEntry: no reply named an entry and no read found one", exitErr.Kind)
				}
				if exitErr.PRState != "OPEN" {
					t.Fatalf("refusal PRState = %q, want OPEN", exitErr.PRState)
				}
			},
		},
		{
			name: "reply lost, read-back finds the queue entry",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{err: ErrIncompleteReply}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(2)}},
				},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the queue entry the read found after a lost reply", exitErr)
				}
				if out.Kind != Queued || out.Position != 2 {
					t.Fatalf("outcome = %+v, want Queued at position 2", out)
				}
			},
		},
		{
			name: "reply lost, read-back finds no entry",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{err: ErrIncompleteReply}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN"}},
				},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, _ Outcome, exitErr *ExitError) {
				if exitErr == nil || exitErr.Kind != EnqueueFailed {
					t.Fatalf("refusal = %+v, want EnqueueFailed after a lost reply and a read that found no entry", exitErr)
				}
			},
		},
		{
			name: "expired mutation is read back",
			wait: time.Millisecond,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{wait: true, finish: time.Hour}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: mergedState}},
				},
			},
			cancelStatusStep: -1,
			check: func(t *testing.T, out Outcome, exitErr *ExitError) {
				if exitErr != nil {
					t.Fatalf("Execute: %v, want the queue read back and reported", exitErr)
				}
				if out.Kind != Merged {
					t.Fatalf("outcome = %+v, want Merged: the enqueue expired and the read that followed found the pull request merged", out)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			c := tc.client
			clock := c.clock(&now)
			ctx := context.Background()
			if tc.cancelStatusStep >= 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				t.Cleanup(cancel)
				c.statusScript[tc.cancelStatusStep].cancel = cancel
			}
			out, exitErr := Execute(ctx, opts(tc.wait), c, clock)
			tc.check(t, out, exitErr)
		})
	}
}

// TestEnqueueRefusalIsAnAnswer covers the enqueue failures that are answers:
// an explicit refusal is not reconciled even when the deadline passed while
// it returned, and a failed enqueue keeps gh's own text in the diagnostic.
func TestEnqueueRefusalIsAnAnswer(t *testing.T) {
	cases := []struct {
		name   string
		wait   time.Duration
		client *scriptedClient
		check  func(t *testing.T, exitErr *ExitError, c *scriptedClient)
	}{
		{
			name: "an explicit refusal with time left",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{err: errors.New("gh: the pull request is already in the merge queue and --jump was refused")}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(3)}},
				},
			},
			check: func(t *testing.T, exitErr *ExitError, _ *scriptedClient) {
				if exitErr == nil {
					t.Fatal("an enqueue GitHub refused was reported as success, from another operator's queue entry")
				}
				if exitErr.Kind != EnqueueFailed {
					t.Fatalf("kind = %v, want EnqueueFailed: the call reported a refusal, which is an answer and not something to reconcile", exitErr.Kind)
				}
			},
		},
		{
			name: "a refusal arriving across the deadline",
			wait: time.Second,
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{
					spend: time.Second - time.Millisecond,
					wait:  true,
					err:   &RefusalError{Detail: "the pull request is already in the merge queue, so --jump was refused"},
				}},
				statusScript: []scriptedStatus{
					{status: Status{ID: "PR_6499", State: "OPEN"}},
					{status: Status{ID: "PR_6499", State: "OPEN", Entry: queueEntry(3)}},
				},
			},
			check: func(t *testing.T, exitErr *ExitError, c *scriptedClient) {
				if exitErr == nil {
					t.Fatal("a refused --jump was reported as success because another operator had queued the PR")
				}
				if exitErr.Kind != EnqueueFailed {
					t.Fatalf("kind = %v, want EnqueueFailed: the call returned a refusal, which is an answer even when the allowance expired while its output drained", exitErr.Kind)
				}
				if got := c.statusCalls(); got != 1 {
					t.Fatalf("%d status read(s) followed the refusal, want none: a refusal is an answer, and reconciling it is what let another operator's queue entry be reported as this invocation's success", got-1)
				}
			},
		},
		{
			name: "a failed enqueue keeps gh's output",
			client: &scriptedClient{
				enqueueScript: []scriptedEnqueue{{err: errors.New("HTTP 422: Pull request is not mergeable")}},
				statusScript:  []scriptedStatus{{status: Status{ID: "PR_6499", State: "OPEN"}}},
			},
			check: func(t *testing.T, exitErr *ExitError, _ *scriptedClient) {
				if exitErr == nil || exitErr.Kind != EnqueueFailed {
					t.Fatalf("refusal = %+v, want EnqueueFailed", exitErr)
				}
				if exitErr.Detail != "HTTP 422: Pull request is not mergeable" {
					t.Fatalf("refusal Detail = %q, want gh's own text %q", exitErr.Detail, "HTTP 422: Pull request is not mergeable")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
			c := tc.client
			clock := c.clock(&now)
			_, exitErr := Execute(context.Background(), opts(tc.wait), c, clock)
			tc.check(t, exitErr, c)
		})
	}
}
