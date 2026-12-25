package gate

import (
	"fmt"
	"io"
	"slices"
	"time"
)

const (
	// passLifetime bounds how old a pass may be when it is reused: the runner
	// image, the network and the clock are not in the tree.
	passLifetime = 72 * time.Hour
	// clockTolerance allows for GitHub's clock running ahead of the runner's.
	// If the run itself began further in the future, the runner's clock is
	// wrong, and no age can be trusted.
	clockTolerance = 2 * time.Minute
)

type outcome string

const (
	passed  outcome = "pass"
	failed  outcome = "fail"
	running outcome = "running"
	// unread means the check could have failed: GitHub did not say how its
	// jobs ended, or says that one ended in the future.
	unread outcome = "unread"
)

// result is one outcome of one check in one run, and the job that decided it.
// A check has a result for every job of it that failed, and one more if the
// rest is good: all its jobs passed, or some still run and the others passed.
type result struct {
	run     *observed
	job     apiJob
	outcome outcome
}

// at is when the job ended or, if it is running, began.
func (r result) at() time.Time {
	if r.outcome == running {
		return r.job.StartedAt
	}
	return r.job.CompletedAt
}

// results reads a run's jobs as results of the lanes, by lane id. The names
// are this tree's: a run whose workflow names its jobs otherwise has a tree
// that differs where every lane reads.
func (a *analysis) results(o *observed) map[string][]result {
	found := map[string][]result{}
	if o.Unread != "" {
		for _, l := range catalog {
			found[l.ID()] = []result{{o, apiJob{CompletedAt: o.Run.CreatedAt}, unread}}
		}
		return found
	}
	latest := map[string]apiJob{}
	for _, job := range o.Jobs {
		id := a.lanes[job.Name]
		switch outcome := a.outcomeOf(job); {
		case id == "" || outcome == "":
		case outcome == failed:
			found[id] = append(found[id], result{o, job, failed})
		case job.RunAttempt >= latest[job.Name].RunAttempt:
			latest[job.Name] = job
		}
	}
	for _, l := range catalog {
		// The oldest of its jobs is how old the lane's pass is, and one still
		// running keeps the lane from having passed.
		var decisive *apiJob
		complete := true
		for name, id := range a.lanes {
			if id != l.ID() {
				continue
			}
			job, ok := latest[name]
			complete = complete && ok
			if decisive == nil || decisive.Status == "completed" && (job.Status != "completed" || job.CompletedAt.Before(decisive.CompletedAt)) {
				decisive = &job
			}
		}
		if complete && decisive != nil {
			found[l.ID()] = append(found[l.ID()], result{o, *decisive, a.outcomeOf(*decisive)})
		}
	}
	return found
}

// outcomeOf reports what a job says about its lane, or "" when it says
// nothing: a skipped job did not run, a job cancelled before its time limit
// was stopped from outside, as a newer push does, and a running job no runner
// has started has no start time yet. Any other end but success is a failure,
// and so is a job cancelled at its limit, give or take a minute, which hung, or
// one cancelled after a step had failed.
func (a *analysis) outcomeOf(job apiJob) outcome {
	switch {
	case job.Status != "completed" && job.StartedAt.IsZero():
		return ""
	case job.Status != "completed":
		return running
	case job.Conclusion == "skipped":
		return ""
	case job.Conclusion == "success":
		return passed
	case job.Conclusion == "cancelled" && !slices.ContainsFunc(job.Steps, apiStep.failed) &&
		job.CompletedAt.Sub(job.StartedAt) < a.timeLimit(job.Name)-time.Minute:
		return ""
	default:
		return failed
	}
}

// timeLimit is when GitHub stops a job of ci.yml, or no time at all when the
// job does not say in a way this reads: every cancelled job has then failed.
func (a *analysis) timeLimit(name string) time.Duration {
	for _, l := range catalog {
		if l.ID() == a.lanes[name] {
			minutes, _ := a.jobs[l.Job]["timeout-minutes"].(int)
			return time.Duration(minutes) * time.Minute
		}
	}
	return 0
}

type decision string

const (
	// reused means a pass stands in for running the check.
	reused decision = "reused"
	// waiting means a run still going has the check running on the same
	// files. Its job's end decides: a pass is as good as a finished one, and
	// after any other end, or when the caller will wait no longer, the check
	// runs.
	waiting decision = "wait"
	// mustRun means neither does.
	mustRun decision = "run"
	// disputed means the check has both passed and failed on the same files.
	// It runs, and it is unreliable.
	disputed decision = "disputed"
)

// verdict is what the gate owes one tree.
type verdict struct {
	Commit string `json:"commit"`
	// Attempt is the attempt of the run that asked.
	Attempt int       `json:"attempt"`
	At      time.Time `json:"at"`
	// Refused is why nothing was judged, and every check runs, or empty.
	Refused string         `json:"refused,omitempty"`
	Checks  []checkVerdict `json:"checks"`
	Cost    cost           `json:"cost"`
}

type checkVerdict struct {
	Check    string   `json:"check"`
	Decision decision `json:"decision"`
	// Reason says why the check runs: no-pass, failed, disputed, unread,
	// expired, or never-reused.
	Reason string `json:"reason,omitempty"`
	// Cites is the pass that is reused, the running job to wait for or, when
	// the check runs despite having some result, the newest that decided so.
	Cites *citation `json:"cites,omitempty"`
}

// citation names the job behind a decision.
type citation struct {
	Run     int64  `json:"run"`
	Attempt int    `json:"attempt"`
	Job     int64  `json:"job"`
	Event   string `json:"event"`
	Commit  string `json:"commit"`
	// AgeSeconds is how long ago the job ended or, if it is running, began.
	AgeSeconds int64 `json:"age_seconds"`
}

// judge decides each check of the tree by the runs of other trees. holds says
// for each commit, lane by lane, whether a result on it holds here. A check is
// reused only when such a run passed it, no longer ago than passLifetime, and
// none failed it or could have. A failure counts however old it is. A check
// with neither waits when such a run is still at it. Of a run whose commit is
// gone nobody can tell the files, so its failures hold and its passes do not.
func (a *analysis) judge(runs []observed, holds map[string][]bool, now time.Time) []checkVerdict {
	byCheck := map[string][]result{}
	for i := range runs {
		o := &runs[i]
		lanes, known := holds[o.Commit]
		results := a.results(o)
		for lane, l := range catalog {
			if known && !lanes[lane] {
				continue
			}
			for _, r := range results[l.ID()] {
				if r.outcome != failed && r.at().After(now.Add(clockTolerance)) {
					r.outcome = unread
				}
				if r.outcome == failed || r.outcome == unread || known && !slices.Contains(neverReused, l.Job) {
					byCheck[l.ID()] = append(byCheck[l.ID()], r)
				}
			}
		}
	}
	var checks []checkVerdict
	for _, l := range catalog {
		check := checkVerdict{Check: l.ID(), Decision: mustRun}
		results := byCheck[l.ID()]
		slices.SortStableFunc(results, func(a, b result) int { return b.at().Compare(a.at()) })
		first := func(is func(result) bool) *citation {
			i := slices.IndexFunc(results, is)
			if i < 0 {
				return nil
			}
			r := results[i]
			return &citation{
				Run: r.run.Run.ID, Attempt: r.job.RunAttempt, Job: r.job.ID, Event: r.run.Run.Event, Commit: r.run.Commit,
				AgeSeconds: max(0, int64(now.Sub(r.at()).Seconds())),
			}
		}
		failure := first(func(r result) bool { return r.outcome == failed })
		pass := first(func(r result) bool { return r.outcome == passed })
		started := first(func(r result) bool { return r.outcome == running })
		unknown := first(func(r result) bool { return r.outcome == unread })
		switch {
		case slices.Contains(neverReused, l.Job):
			check.Reason = "never-reused"
		case failure != nil && pass != nil:
			check.Decision, check.Reason, check.Cites = disputed, "disputed", failure
		case failure != nil:
			check.Reason, check.Cites = "failed", failure
		case unknown != nil:
			check.Reason, check.Cites = "unread", unknown
		case pass != nil && pass.AgeSeconds < int64(passLifetime.Seconds()):
			check.Decision, check.Cites = reused, pass
		case started != nil:
			check.Decision, check.Cites = waiting, started
		case pass != nil:
			check.Reason, check.Cites = "expired", pass
		default:
			check.Reason = "no-pass"
		}
		checks = append(checks, check)
	}
	return checks
}

// writeReport lists each check with its decision and what decided it.
func (v verdict) writeReport(w io.Writer) error {
	if v.Refused != "" {
		_, err := fmt.Fprintf(w, "every check runs: %s\n", v.Refused)
		return err
	}
	for _, check := range v.Checks {
		detail := check.Reason
		if check.Cites != nil {
			detail = fmt.Sprintf("%s run %d, %s ago", check.Reason, check.Cites.Run, time.Duration(check.Cites.AgeSeconds)*time.Second)
		}
		if _, err := fmt.Fprintf(w, "%-8s %-28s %s\n", check.Decision, check.Check, detail); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "set aside: %d runs without jobs, %d not read, %d commits gone, %d indexes not read\n",
		v.Cost.NoJobs, len(v.Cost.Unread), len(v.Cost.Gone), v.Cost.IndexesUnread)
	return err
}
