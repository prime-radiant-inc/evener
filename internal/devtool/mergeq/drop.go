package mergeq

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// DropClass is what a queue drop was classified as. The queue reports why it
// removed an entry, and that reason — not the wording of any check message —
// is what decides the class, so a green entry dropped by a batch rebuild is
// not read as a failed pull request.
type DropClass int8

const (
	// DropChecksFailed: a required check failed in the merge group.
	DropChecksFailed DropClass = iota
	// DropChecksTimedOut: the queue gave up waiting for checks.
	DropChecksTimedOut
	// DropReasonUnavailable: the queue reported no reason.
	DropReasonUnavailable
	// DropReasonOther: the queue reported a reason this tool has no advice
	// for; the reason itself is carried through.
	DropReasonOther
	// DropEventStale: the latest removal event predates this drop, so it
	// explains a prior one.
	DropEventStale
	// DropReasonUnreadable: the removal event could not be read at all.
	DropReasonUnreadable
)

// String names the class for a diagnostic.
func (c DropClass) String() string {
	switch c {
	case DropChecksFailed:
		return "failed_checks"
	case DropChecksTimedOut:
		return "checks_timed_out"
	case DropReasonUnavailable:
		return "reason_unavailable"
	case DropReasonOther:
		return "reason_other"
	case DropEventStale:
		return "event_stale"
	case DropReasonUnreadable:
		return "reason_unreadable"
	}
	return "unknown"
}

// RunRef names this pull request's merge-group run: the run itself when one
// resolves, otherwise the queue branch prefix the operator can list, otherwise
// the run generically (the status read supplied no base branch).
type RunRef struct {
	// Run is the resolved run, nil when none resolved.
	Group *GroupRun
	// Prefix is the queue branch prefix, empty when no base was read.
	Prefix string
	// ChecksURL is the merge-group candidate's checks page, used when a
	// failed_checks drop cannot name one failed run because sibling workflows
	// are still running.
	ChecksURL string
}

// String renders the reference inside a drop reason. Every drop branch names
// this pull request's merge-group run, so the operator can go straight to it
// instead of hunting through the Actions API.
func (r RunRef) String() string {
	if r.ChecksURL != "" {
		return "the merge-group candidate's checks page: " + r.ChecksURL
	}
	if r.Group != nil {
		conclusion := r.Group.Conclusion
		if conclusion == "" {
			conclusion = "unknown"
		}
		return fmt.Sprintf("merge-group run %d (%s): %s", r.Group.DatabaseID, conclusion, r.Group.URL)
	}
	if r.Prefix != "" {
		return "the merge-group run for queue branch prefix " + r.Prefix
	}
	return genericRun
}

// dropOutcome decides whether a PR whose queue entry is gone has merged, and
// otherwise the outcome line for a queue drop: the class of its removal reason,
// the reason as the operator should read it, and the merge-group run it names.
// A confirmed merge returns Merged instead of a drop. Every drop branch names
// the run, including the one where the removal event could not be read at all:
// the operator's next step is the same either way.
//
// The status read that found the entry gone can lag a merge and still say OPEN,
// and the queue removal evidence can be missing, unreadable, or lag too. The
// PR's own merge state is authoritative, so it is probed first; a confirmed
// merge returns Merged without reading the removal evidence, and a failed or
// negative probe leaves the existing drop diagnostics in place.
func dropOutcome(ctx context.Context, opts Options, st Status, c Client, now func() time.Time) (Outcome, *ExitError) {
	readCtx, stopReads := context.WithTimeout(ctx, dropDiagnosticAllowance)
	defer stopReads()
	out, merged, probeErr := mergedOutcome(readCtx, ctx, opts, c)
	if merged {
		return out, nil
	}
	// A probe that could not answer does not decide the drop: its allowance
	// running out leaves the diagnostics and their fallbacks to explain the drop.
	// Only the operator's cancellation ends the run, reported from the probe's
	// Interrupted error rather than reconstructed from ctx.
	if probeErr != nil && probeErr.Kind == Interrupted && ctx.Err() != nil {
		return Outcome{}, probeErr
	}
	// The probe did not confirm a merge, so the removal evidence explains the
	// drop within the same allowance.
	event, err := c.QueueDrop(readCtx, opts.Repo, opts.PR)
	reason := ""
	if event != nil {
		reason = event.Reason
	}
	ref := mergeGroupRef(readCtx, opts, st.Base, c, reason)
	// The context is checked whether or not the read returned an error, and it is
	// checked before the error is interpreted. A ctx whose deadline expired or
	// whose cancellation arrived while a descendant held the output pipe can still
	// hand back a complete, valid answer -- the drain bound lets the call return
	// the bytes it received. Deciding a drop from that answer prints
	// `MERGEQ dropped` with re-enqueue advice for a PR the operator cancelled, and
	// exits 1, while the launcher reports 130 for the same invocation. The
	// distinction between "the operator stopped asking" and "GitHub said this" is
	// the whole point of this branch, so it is asked first and on both paths.
	//
	// The run's OWN context is asked, not the reads': the allowance above bounds
	// the merge probe and diagnostics, and a spent allowance is an unread reason,
	// not an interrupt. Asking the read context here would report an operator
	// cancellation for a run nobody cancelled.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Outcome{}, &ExitError{Kind: Interrupted, Detail: ctxErr.Error()}
	}
	// The read is not an interrupt, so whatever it produced is a drop and the run
	// it names is the operator's next step either way. The three cases are decided
	// into values here and leave through the single return below.
	//
	// Every case that reaches this point discards the read's error on purpose: a
	// reason that could not be read is a drop whose class says so, not a failure
	// of the command, and returning the error instead would turn a queue outcome
	// the operator needs into a lookup failure that exits 2. Writing it as one
	// return rather than a nil error returned from inside `if err != nil` is what
	// makes that a stated design instead of a suppression: `nilerr` has no
	// nil-returning branch under a live error to object to, so nothing here needs
	// a //nolint and none is used.
	class := DropReasonUnavailable
	advice := "the queue removal reason was unavailable; see " + ref.String() + " before re-enqueueing"
	switch {
	case err != nil:
		class = DropReasonUnreadable
		advice = "could not read the queue removal reason; see " + ref.String() + " before re-enqueueing"
	case event != nil:
		class, advice = classifyDropReason(event.Reason, ref)
		if now().Sub(event.CreatedAt) > stalenessWindow {
			class = DropEventStale
			advice = "the latest queue removal event predates this drop; see " + ref.String() + " before re-enqueueing"
		}
	}
	return Outcome{
		Kind:      Dropped,
		PRState:   st.State,
		DropClass: class,
		Reason:    advice,
		Run:       ref,
	}, nil
}

// classifyDropReason classifies the queue's own removal reason, and returns
// the advice that reason calls for. Anything the queue reports is read whole:
// a reason this tool does not recognize is passed through rather than being
// treated as its most familiar sibling. Every reason names the run, so the
// operator's next step is the same whichever branch they are in.
func classifyDropReason(reason string, ref RunRef) (DropClass, string) {
	switch reason {
	case "failed_checks":
		return DropChecksFailed, "a required check failed in the merge group; see " + ref.String() + " and re-enqueue when the failed lanes are unrelated to your change or look transient"
	case "checks_timed_out":
		return DropChecksTimedOut, "the queue timed out waiting for checks; confirm " + ref.String() + " completed green, then re-enqueue the same head"
	case "":
		return DropReasonUnavailable, "the queue removal reason was unavailable; see " + ref.String() + " before re-enqueueing"
	}
	return DropReasonOther, "queue removal reason: " + reason + " — see " + ref.String() + " before re-enqueueing"
}

// mergeGroupRef names how to reach this pull request's merge-group run.
//
// A merge-group run's headBranch is gh-readonly-queue/<base>/pr-<N>-<base tip>:
// GitHub puts the base tip the queue tested on top of, not the pull request
// head, so the exact branch cannot be built before the run exists and the
// suffix is matched on its prefix. Several workflows can run on one
// merge-group branch; a failed_checks drop prefers a failed run among those
// matches, and while they are still running falls back to the candidate's
// checks page rather than pointing at an arbitrary successful or in-progress
// sibling. It never fails the run: a lookup that errors or finds nothing falls
// back to the prefix, and a base the status read did not supply falls back to
// the generic run.
func mergeGroupRef(ctx context.Context, opts Options, base string, c Client, reason string) RunRef {
	if base == "" || base == absent || base == "null" {
		return RunRef{}
	}
	prefix := queuePrefix(base, opts.PR)
	runs, err := c.MergeGroupRuns(ctx, opts.Repo)
	if err != nil {
		return RunRef{Prefix: prefix}
	}
	newest := -1
	for i := range runs {
		if strings.HasPrefix(runs[i].HeadBranch, prefix) {
			newest = i
			break
		}
	}
	if newest < 0 {
		return RunRef{Prefix: prefix}
	}
	candidate := runs[newest]
	matches := make([]GroupRun, 0, len(runs))
	for i := range runs {
		if sameMergeGroupCandidate(runs[i], candidate) {
			matches = append(matches, runs[i])
		}
	}
	if reason == "failed_checks" {
		for i := range matches {
			if failedConclusion(matches[i].Conclusion) {
				return RunRef{Group: &matches[i]}
			}
		}
		if len(matches) > 1 {
			if sha := strings.TrimSpace(candidate.HeadSHA); sha != "" {
				if url := candidateChecksURL(opts.Repo, sha); url != "" {
					return RunRef{ChecksURL: url}
				}
			}
			return RunRef{Prefix: prefix}
		}
	}
	return RunRef{Group: &matches[0]}
}

// sameMergeGroupCandidate reports whether run belongs to the same merge-group
// candidate as newest: the full queue branch (including its base tip) and,
// when known, the head SHA. A branch-prefix match alone can include a stale
// attempt for the same PR whose base tip moved.
func sameMergeGroupCandidate(run, newest GroupRun) bool {
	if run.HeadBranch != newest.HeadBranch {
		return false
	}
	if sha := strings.TrimSpace(newest.HeadSHA); sha != "" {
		return strings.TrimSpace(run.HeadSHA) == sha
	}
	return true
}

// failedConclusion reports whether a workflow run's conclusion names a failed
// required check rather than a sibling that passed or was skipped.
func failedConclusion(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "failure", "timed_out", "startup_failure", "action_required":
		return true
	}
	return false
}

// candidateChecksURL is the commit's checks page, where the failed required
// check appears even while a sibling workflow's run list conclusion is unknown.
func candidateChecksURL(repo, sha string) string {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return ""
	}
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/%s/commit/%s/checks", owner, name, sha)
}
