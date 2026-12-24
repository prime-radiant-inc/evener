package gate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	// indexArtifact holds the index a run on main leaves for later runs.
	indexArtifact = "gate-index"
	// indexFormat is the version of index. A reader refuses any other.
	indexFormat = 1
	// failureLifetime is how long the index keeps a run that failed.
	failureLifetime = 30 * 24 * time.Hour
	// firstPeriod is how far back an index reaches that has none to go on
	// from. Every run in it costs a request.
	firstPeriod = 3 * time.Hour
)

// observed is a run as GitHub described it, with its jobs in every attempt.
type observed struct {
	Run  apiRun   `json:"run"`
	Jobs []apiJob `json:"jobs"`
	// Commit is what the run checked out, or empty when GitHub does not say.
	Commit string `json:"commit"`
}

// index holds what GitHub said about the runs that have ended, so that a job
// need ask about the few that are newer. It holds nothing a run said about
// itself, and any run could be asked about again.
type index struct {
	Format int `json:"format"`
	// From is since when the index knows of every run. It holds a run from
	// before that only if it failed.
	From time.Time  `json:"from"`
	To   time.Time  `json:"to"`
	Runs []observed `json:"runs"`
}

// readIndex reads an index strictly: a field this gate does not know may
// change what the others mean, and what is missing could be a failure.
func readIndex(data []byte) (index, error) {
	var x index
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&x); err != nil {
		return x, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return x, errors.New("more than one JSON value")
	}
	if x.Format != indexFormat || x.From.IsZero() || x.To.Before(x.From) {
		return x, fmt.Errorf("format %d, from %s to %s", x.Format, x.From, x.To)
	}
	seen := map[int64]bool{}
	for _, o := range x.Runs {
		if o.Run.ID <= 0 || seen[o.Run.ID] || o.Run.Status != "completed" || len(o.Jobs) == 0 {
			return x, fmt.Errorf("run %d is repeated or unfinished", o.Run.ID)
		}
		if o.Commit != "" && !objectID.MatchString(o.Commit) {
			return x, fmt.Errorf("run %d tested %q", o.Run.ID, o.Commit)
		}
		seen[o.Run.ID] = true
		for _, job := range o.Jobs {
			if job.RunID != o.Run.ID || job.RunAttempt <= 0 || job.RunAttempt > o.Run.RunAttempt {
				return x, fmt.Errorf("run %d has job %d of run %d, attempt %d", o.Run.ID, job.ID, job.RunID, job.RunAttempt)
			}
		}
	}
	return x, nil
}

// latestIndex reads the index of the last run on main that left one, and names
// the commit that run tested. GitHub says which runs were on main, and each
// artifact is asked for by its run, so no other run can offer one.
func (g github) latestIndex() (x index, commit string, err error) {
	var page struct {
		WorkflowRuns []apiRun `json:"workflow_runs"`
	}
	if err := g.read(&page, "actions/workflows/ci.yml/runs?branch=main&event=push&status=completed&per_page=5"); err != nil {
		return x, "", err
	}
	for _, run := range page.WorkflowRuns {
		if !run.isMains(g.repository) {
			continue
		}
		data, err := g.artifact(run.ID, indexArtifact)
		if err != nil {
			return x, "", err
		}
		if data != nil {
			x, err = readIndex(data)
			if err != nil {
				return index{}, "", refuse(indexDamaged, err)
			}
			return x, run.HeadSHA, nil
		}
	}
	return x, "", refuse(noIndex, errors.New("no recent run on main left an index"))
}

// observe asks for the jobs of each run the index does not describe as the
// list does. A run that has ended is asked about once: a later attempt is
// another description.
func (g github) observe(runs []apiRun, x index) ([]observed, error) {
	known := map[int64]observed{}
	for _, o := range x.Runs {
		known[o.Run.ID] = o
	}
	return inParallel(runs, func(run apiRun) (observed, error) {
		if o, ok := known[run.ID]; ok && o.Run.RunAttempt == run.RunAttempt && run.Status == "completed" {
			return o, nil
		}
		jobs, err := g.jobs(run)
		o := observed{Run: run, Jobs: jobs}
		if slices.Contains(provingEvents, run.Event) {
			o.Commit = run.HeadSHA
			if err == nil && !objectID.MatchString(o.Commit) {
				err = refuse(githubFailed, fmt.Errorf("run %d tested %q", run.ID, o.Commit))
			}
		}
		return o, err
	})
}

// nextIndex describes every run of the repository's own that has ended, going
// on from an earlier index if there is one.
func (job shadowJob) nextIndex(last index) (index, error) {
	next := index{Format: indexFormat, From: job.now.Add(-firstPeriod), To: job.now}
	if last.Format != 0 {
		next.From = last.From
	}
	if oldest := job.now.Add(-passLifetime); next.From.Before(oldest) {
		next.From = oldest
	}
	runs, err := job.github.runs(next.From, job.now)
	if err != nil {
		return next, err
	}
	runs = slices.DeleteFunc(runs, func(run apiRun) bool {
		// A pull request's run matters only for what failed in it.
		return !run.isOwn(job.github.repository) || run.Status != "completed" ||
			!run.proves(job.github.repository) && run.Conclusion == "success" && run.RunAttempt == 1
	})
	if next.Runs, err = job.github.observe(runs, last); err != nil {
		return next, err
	}
	if err := job.findMergeCommits(next.Runs); err != nil {
		return next, err
	}
	described := map[int64]bool{}
	for _, o := range next.Runs {
		described[o.Run.ID] = true
	}
	// A failed run started again may still be at it when it is too old to be
	// listed, so what was known of it stays until it ends.
	for _, o := range last.Runs {
		if !described[o.Run.ID] && slices.ContainsFunc(o.Jobs, func(j apiJob) bool {
			return j.Conclusion != "success" && j.Conclusion != "skipped" && job.now.Sub(j.CompletedAt) < failureLifetime
		}) {
			next.Runs = append(next.Runs, o)
		}
	}
	return next, nil
}

// findMergeCommits fills in the commits that pull requests' runs tested, where
// they can still be told: the request's merge ref leads to a merge of the
// run's head that is no younger than the run. The others stay unknown.
func (job shadowJob) findMergeCommits(runs []observed) error {
	refs := map[int64]string{}
	for _, o := range runs {
		if o.Commit == "" && len(o.Run.PullRequests) == 1 {
			refs[o.Run.ID] = fmt.Sprintf("refs/pull/%d/merge", o.Run.PullRequests[0].Number)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	listed, err := git(job.store.dir, append([]string{"ls-remote", "origin"}, slices.Compact(slices.Sorted(maps.Values(refs)))...)...)
	if err != nil {
		return refuse(githubFailed, err)
	}
	commits := map[string]string{}
	for line := range strings.Lines(listed) {
		if commit, ref, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok {
			commits[ref] = commit
		}
	}
	if err := job.store.fetch(slices.Collect(maps.Values(commits))); err != nil {
		return err
	}
	for i := range runs {
		o := &runs[i]
		commit := commits[refs[o.Run.ID]]
		if o.Commit != "" || commit == "" {
			continue
		}
		described, err := git(job.store.dir, "cat-file", "commit", commit)
		if err != nil {
			return err
		}
		if head, made := mergedHead(described); head == o.Run.HeadSHA && !made.After(o.Run.CreatedAt) {
			o.Commit = commit
		}
	}
	return nil
}

// mergedHead reads a commit object: its second parent, and when it was made.
func mergedHead(described string) (head string, made time.Time) {
	var parents []string
	for line := range strings.Lines(described) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			break
		}
		switch fields[0] {
		case "parent":
			parents = append(parents, fields[1])
		case "committer":
			var seconds int64
			if _, err := fmt.Sscan(fields[len(fields)-2], &seconds); err == nil {
				made = time.Unix(seconds, 0)
			}
		}
	}
	if len(parents) == 2 {
		head = parents[1]
	}
	return head, made
}
