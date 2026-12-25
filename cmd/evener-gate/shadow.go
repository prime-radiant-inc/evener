package gate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	// judgeJob and recordJob are the shadow gate's own jobs in ci.yml.
	judgeJob  = "gate-shadow-judge"
	recordJob = "gate-shadow-record"
	// linePrefix opens the line that holds a record for a program to read.
	linePrefix = "gate-shadow "
)

// shadowJob is one job of the shadow gate: the workflow run it belongs to, the
// checkout it reads, and the files it hands on.
type shadowJob struct {
	github  github
	runID   int64
	repo    string
	store   store
	verdict string
	index   string
	now     time.Time
}

// cost is what a job asked of GitHub, and what it had to do without.
type cost struct {
	Requests int64 `json:"requests"`
	Quota    quota `json:"quota"`
	// NoJobs counts the runs without a job: they were stopped before any
	// began, or have yet to begin one.
	NoJobs int `json:"no_jobs"`
	// Unread are the runs whose jobs GitHub did not list in full, and Gone the
	// commits that can no longer be fetched.
	Unread []int64  `json:"unread,omitempty"`
	Gone   []string `json:"gone,omitempty"`
	// IndexesUnread counts the indexes passed over for an earlier one.
	IndexesUnread int `json:"indexes_unread,omitempty"`
}

// ask reports whether the quota lets the job ask GitHub for more than its own
// run, and notes what it is.
func (job shadowJob) ask(c *cost) error {
	q, err := job.github.quota()
	c.Quota = q
	if err == nil && q.isLow() {
		err = refuse(quotaLow, fmt.Errorf("%d of %d requests left this hour", q.Remaining, q.Limit))
	}
	return err
}

// judgeCommand writes the verdict on the run's own tree. Whatever goes wrong,
// the verdict is that every check runs, and it says why.
func judgeCommand(job shadowJob, report io.Writer) error {
	v := verdict{At: job.now}
	if err := job.judge(&v); err != nil {
		v.Refused, v.Checks = reasonOf(err), nil
		if _, err := fmt.Fprintln(report, err); err != nil {
			return err
		}
	}
	v.Cost.Requests = job.github.requests.Load()
	if err := write(job.verdict, v); err != nil {
		return err
	}
	return v.writeReport(report)
}

func (job shadowJob) judge(v *verdict) error {
	a, err := analyze(job.repo, "HEAD")
	if err != nil {
		return err
	}
	if v.Commit, err = git(job.repo, "rev-parse", "HEAD"); err != nil {
		return err
	}
	v.Commit = strings.TrimSpace(v.Commit)
	if err := job.ask(&v.Cost); err != nil {
		return err
	}
	own, err := job.github.run(job.runID)
	if err != nil {
		return err
	}
	v.Attempt = own.RunAttempt
	if own.RunStartedAt.After(job.now.Add(clockTolerance)) {
		return refuse(clockDiffers, fmt.Errorf("this run began at %s, and it is %s", own.RunStartedAt, job.now))
	}
	x, trusted, err := job.github.latestIndex(&v.Cost)
	if err != nil {
		return err
	}
	if gone, err := job.store.fetch([]string{trusted}); err != nil {
		return err
	} else if gone != nil {
		return refuse(commitsMissing, fmt.Errorf("%s, which main tested, is gone", trusted))
	}
	differ, err := job.store.changes(v.Commit, []string{trusted})
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(differ[trusted], change.isMachinery); i >= 0 {
		return refuse(machineryDiffers, fmt.Errorf("%s is not as main has it", differ[trusted][i].path))
	}
	listed, err := job.github.runs(job.now.Add(-passLifetime), job.now)
	if err != nil {
		return err
	}
	others := slices.DeleteFunc(slices.Clone(listed), func(run apiRun) bool {
		return !run.proves(job.github.repository) || run.ID == job.runID
	})
	runs, err := job.github.observe(others, x, &v.Cost)
	if err != nil {
		return err
	}
	for _, o := range x.Runs {
		if o.Run.proves(job.github.repository) && o.Run.ID != job.runID && !slices.ContainsFunc(listed, func(run apiRun) bool { return run.ID == o.Run.ID }) {
			runs = append(runs, o)
		}
	}
	if own.RunAttempt > 1 {
		earlier, err := job.earlierFailures(own, v.Commit)
		if err != nil {
			return err
		}
		runs = append(runs, earlier)
	}
	holds, gone, err := job.store.holding(a, v.Commit, commitsOf(runs))
	if err != nil {
		return err
	}
	v.Cost.Gone = gone
	v.Checks = slices.DeleteFunc(a.judge(runs, holds, job.now), func(c checkVerdict) bool {
		name, _, _ := strings.Cut(c.Check, "/")
		return own.Event == "merge_group" && a.jobs[name]["if"] == outsideMergeGroups
	})
	return nil
}

// earlierFailures are the jobs that failed in the earlier attempts of the run
// itself. Whoever started it again asked for the checks to run, so its passes
// prove nothing, and its failures are not forgotten.
func (job shadowJob) earlierFailures(own apiRun, commit string) (observed, error) {
	jobs, err := job.github.jobs(own)
	return observed{Run: own, Commit: commit, Jobs: slices.DeleteFunc(jobs, func(j apiJob) bool {
		return j.RunAttempt >= own.RunAttempt || j.Conclusion == "success"
	})}, err
}

func write(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return os.WriteFile(name, data, 0o644)
}

// shadow sets what the gate would have done beside what happened.
type shadow struct {
	Run     int64  `json:"run"`
	Attempt int    `json:"attempt"`
	Event   string `json:"event"`
	Commit  string `json:"commit"`
	// Judged is false when the judge job left no verdict at all, and
	// VerdictAttempt is the attempt that did, which may be an earlier one.
	Judged         bool `json:"judged"`
	VerdictAttempt int  `json:"verdict_attempt"`
	// Refused is why every check would have run, if the judge says.
	Refused string        `json:"refused,omitempty"`
	Checks  []shadowCheck `json:"checks"`
	// PullRequestsTo is until when the failures of pull requests' runs are
	// known. It is zero when none are, and PullRequests says why.
	PullRequestsTo time.Time `json:"pull_requests_to"`
	PullRequests   string    `json:"pull_requests,omitempty"`
	Judge          cost      `json:"judge"`
	Record         cost      `json:"record"`
}

type shadowCheck struct {
	Check    string    `json:"check"`
	Decision decision  `json:"decision,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	Cites    *citation `json:"cites,omitempty"`
	// Outcome is how the check ended here, or empty when it did not run.
	Outcome outcome `json:"outcome,omitempty"`
	// Seconds is how long its jobs took together.
	Seconds int64 `json:"seconds,omitempty"`
	// Missed is set when the check failed and the gate would have let it
	// through. Unresolved is set when it failed and the job it would have
	// waited for has not ended, or GitHub does not say how.
	Missed     bool `json:"missed,omitempty"`
	Unresolved bool `json:"unresolved,omitempty"`
	// Contradicted are the pull requests' runs that failed the check on the
	// same files before it would have been reused. Unknown are those that
	// failed it on files nobody can tell any more, and those that could have
	// failed it, because GitHub did not list their jobs.
	Contradicted []int64 `json:"contradicted,omitempty"`
	Unknown      []int64 `json:"unknown,omitempty"`
}

// recordCommand sets the verdict beside the checks' real results and, on main,
// writes the next index, whether or not it can do the first.
func recordCommand(job shadowJob, report io.Writer) error {
	own, err := job.github.run(job.runID)
	if err != nil {
		return err
	}
	s := shadow{Run: own.ID, Attempt: own.RunAttempt, Event: own.Event}
	a, v, failure := job.compare(&s, own)
	if err := job.consult(&s, own, a, v); err != nil {
		if _, err := fmt.Fprintln(report, err); err != nil {
			return err
		}
	}
	if failure != nil {
		return failure
	}
	s.Record.Requests = job.github.requests.Load()
	return s.writeReport(report)
}

// consult reads the index for the next one, on main, and for what the record
// can say of pull requests' runs. An index that cannot be read is replaced; one
// that GitHub does not hand over now is left for the next run on main.
func (job shadowJob) consult(s *shadow, own apiRun, a *analysis, v verdict) error {
	var x index
	err := job.ask(&s.Record)
	if err == nil {
		x, _, err = job.github.latestIndex(&s.Record)
	}
	var failure error
	if own.isMains(job.github.repository) && job.index != "" && (err == nil || slices.Contains([]string{noIndex, indexDamaged}, reasonOf(err))) {
		var next index
		if next, failure = job.nextIndex(x, &s.Record); next.Format != 0 {
			failure = errors.Join(failure, write(job.index, next))
		}
	}
	if err == nil {
		err = job.contradict(s, a, x, v)
	}
	if err != nil {
		s.PullRequests = reasonOf(err)
	}
	return errors.Join(err, failure)
}

// compare sets each decision of the verdict beside the check's result in the
// run, and asks how the jobs ended that a check would have waited for.
func (job shadowJob) compare(s *shadow, own apiRun) (a *analysis, v verdict, err error) {
	if a, err = analyze(job.repo, "HEAD"); err != nil {
		return a, v, err
	}
	data, err := os.ReadFile(job.verdict)
	if err == nil && len(data) > 0 {
		err = json.Unmarshal(data, &v)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return a, v, err
	}
	jobs, err := job.github.jobs(own)
	if err != nil {
		return a, v, err
	}
	s.Commit, s.Judged, s.VerdictAttempt, s.Refused, s.Judge = v.Commit, !v.At.IsZero(), v.Attempt, v.Refused, v.Cost
	// The verdict of an earlier attempt covers what that attempt ran.
	jobs = slices.DeleteFunc(jobs, func(j apiJob) bool { return j.RunAttempt < v.Attempt })
	results := a.results(&observed{Run: own, Jobs: jobs})
	decided := map[string]checkVerdict{}
	awaited := map[int64]map[string][]result{}
	for _, check := range v.Checks {
		decided[check.Check] = check
		if check.Decision != waiting || awaited[check.Cites.Run] != nil {
			continue
		}
		var ahead observed
		if ahead.Run, err = job.github.run(check.Cites.Run); err == nil {
			ahead.Jobs, err = job.github.jobs(ahead.Run)
		}
		if err != nil {
			ahead.Unread = reasonOf(err)
		}
		awaited[check.Cites.Run] = a.results(&ahead)
	}
	for _, l := range catalog {
		check := decided[l.id()]
		c := shadowCheck{Check: l.id(), Decision: check.Decision, Reason: check.Reason, Cites: check.Cites}
		for _, r := range results[c.Check] {
			if r.outcome != running && c.Outcome != failed {
				c.Outcome = r.outcome
			}
		}
		for _, j := range jobs {
			if a.lanes[j.Name] == c.Check && c.Outcome != "" && j.Status == "completed" {
				c.Seconds += int64(j.CompletedAt.Sub(j.StartedAt).Seconds())
			}
		}
		letThrough := c.Decision == reused
		if c.Decision == waiting {
			ended := awaited[c.Cites.Run][c.Check]
			has := func(o outcome) bool { return slices.ContainsFunc(ended, func(r result) bool { return r.outcome == o }) }
			letThrough = has(passed) && !has(failed)
			c.Unresolved = c.Outcome == failed && (has(running) || has(unread)) && !has(failed)
		}
		c.Missed = c.Outcome == failed && letThrough
		s.Checks = append(s.Checks, c)
	}
	return a, v, nil
}

// contradict notes the failures of pull requests' runs that the judge passed
// over because such a run proves nothing.
func (job shadowJob) contradict(s *shadow, a *analysis, x index, v verdict) error {
	s.PullRequestsTo = x.To
	if !slices.ContainsFunc(s.Checks, func(c shadowCheck) bool { return c.Decision == reused }) {
		return nil
	}
	runs := slices.DeleteFunc(slices.Clone(x.Runs), func(o observed) bool {
		return o.Run.proves(job.github.repository) || o.Run.ID == s.Run
	})
	holds, gone, err := job.store.holding(a, v.Commit, commitsOf(runs))
	if err != nil {
		return err
	}
	s.Record.Gone = gone
	for i := range runs {
		o := &runs[i]
		lanes, known := holds[o.Commit]
		results := a.results(o)
		for lane := range s.Checks {
			c := &s.Checks[lane]
			had := func(is outcome) bool {
				return slices.ContainsFunc(results[c.Check], func(r result) bool { return r.outcome == is && r.at().Before(v.At) })
			}
			switch {
			case c.Decision != reused || known && !lanes[lane]:
			case known && had(failed):
				c.Contradicted = append(c.Contradicted, o.Run.ID)
			case had(failed) || had(unread):
				c.Unknown = append(c.Unknown, o.Run.ID)
			}
		}
	}
	return nil
}

// writeReport lists each check with its decision and its result, the failures
// the gate would have let through, as warnings on the run, and the whole record
// on one line for a program to read.
func (s shadow) writeReport(w io.Writer) error {
	for _, c := range s.Checks {
		if _, err := fmt.Fprintf(w, "%-8s %-28s %-4s %5ds\n", c.Decision, c.Check, c.Outcome, c.Seconds); err != nil {
			return err
		}
		if c.Missed {
			if _, err := fmt.Fprintf(w, "::warning title=Shadow gate missed a failure::%s failed here, and the gate would have relied on run %d\n", c.Check, c.Cites.Run); err != nil {
				return err
			}
		}
	}
	line, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s%s\n", linePrefix, line)
	return err
}
