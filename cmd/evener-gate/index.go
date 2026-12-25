package gate

import (
	"bytes"
	"cmp"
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
)

// observed is a run as GitHub described it, with its jobs in every attempt.
type observed struct {
	Run  apiRun   `json:"run"`
	Jobs []apiJob `json:"jobs"`
	// Commit is what the run checked out, or empty when GitHub does not say.
	Commit string `json:"commit"`
	// Unread is why GitHub's list of the jobs is not here, or empty.
	Unread string `json:"unread,omitempty"`
}

// check reports what is wrong with a description of a run.
func (o *observed) check() error {
	if o.Commit != "" && !objectID.MatchString(o.Commit) {
		return fmt.Errorf("run %d tested %q", o.Run.ID, o.Commit)
	}
	for _, job := range o.Jobs {
		if job.RunID != o.Run.ID || job.RunAttempt <= 0 || job.RunAttempt > o.Run.RunAttempt {
			return fmt.Errorf("run %d has job %d of run %d, attempt %d", o.Run.ID, job.ID, job.RunID, job.RunAttempt)
		}
	}
	return nil
}

// index holds what GitHub said, until To, about the runs that had ended, so
// that a job need ask about the few that are newer. It holds nothing a run
// said about itself, and any run could be asked about again. Of the runs older
// than a pass lasts it holds those that failed or could have.
type index struct {
	Format int        `json:"format"`
	To     time.Time  `json:"to"`
	Runs   []observed `json:"runs"`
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
	if x.Format != indexFormat || x.To.IsZero() {
		return x, fmt.Errorf("format %d, until %s", x.Format, x.To)
	}
	seen := map[int64]bool{}
	for _, o := range x.Runs {
		if o.Run.ID <= 0 || seen[o.Run.ID] || o.Run.Status != "completed" || (len(o.Jobs) == 0) != (o.Unread != "") {
			return x, fmt.Errorf("run %d is repeated or unfinished", o.Run.ID)
		}
		if err := o.check(); err != nil {
			return x, err
		}
		seen[o.Run.ID] = true
	}
	return x, nil
}

// latestIndex reads the last index that main left and that can be read, and
// names the commit of the last run that left any. GitHub says which runs were
// on main, and each artifact is asked for by its run, so no other run can
// offer one.
func (g github) latestIndex(c *cost) (x index, commit string, err error) {
	var page struct {
		WorkflowRuns []apiRun `json:"workflow_runs"`
	}
	if err := g.read(&page, "actions/workflows/ci.yml/runs?branch=main&event=push&status=completed&per_page=20"); err != nil {
		return x, "", err
	}
	failure := refuse(noIndex, errors.New("no recent run on main left an index"))
	for _, run := range page.WorkflowRuns {
		if !run.isMains(g.repository) {
			continue
		}
		data, err := g.artifact(run.ID, indexArtifact)
		if err == nil && data == nil {
			continue
		}
		if isOnMain, err := g.isOnMain(run.HeadSHA); err != nil {
			return index{}, "", err
		} else if !isOnMain {
			continue
		}
		commit = cmp.Or(commit, run.HeadSHA)
		if err == nil {
			x, err = readIndex(data)
			err = refuse(indexDamaged, err)
		}
		if err == nil {
			return x, commit, nil
		}
		if c.IndexesUnread++; c.IndexesUnread == 1 || reasonOf(err) != indexDamaged {
			failure = err
		}
	}
	return index{}, "", failure
}

// observe asks for the jobs of each run the index does not describe as the
// list does. A run that has ended is asked about once: a later attempt is
// another description. A run without a job says nothing and is left out. What
// GitHub does not say in full of one run is unknown of that run alone, unless
// GitHub answers no more questions.
func (g github) observe(runs []apiRun, x index, c *cost) ([]observed, error) {
	known := map[int64]observed{}
	for _, o := range x.Runs {
		known[o.Run.ID] = o
	}
	found, err := inParallel(runs, func(run apiRun) (observed, error) {
		if o, ok := known[run.ID]; ok && o.Unread == "" && o.Run.RunAttempt == run.RunAttempt && run.Status == "completed" {
			return o, nil
		}
		o := observed{Run: run}
		if slices.Contains(provingEvents, run.Event) {
			o.Commit = run.HeadSHA
		}
		jobs, err := g.jobs(run)
		o.Jobs = jobs
		if err == nil {
			err = refuse(githubFailed, o.check())
		}
		if err != nil && reasonOf(err) != rateLimited {
			o.Jobs, o.Unread, err = nil, reasonOf(err), nil
		}
		return o, err
	})
	found = slices.DeleteFunc(found, func(o observed) bool {
		if o.Unread != "" {
			c.Unread = append(c.Unread, o.Run.ID)
			return false
		}
		if len(o.Jobs) == 0 {
			c.NoJobs++
		}
		return len(o.Jobs) == 0
	})
	return found, err
}

// nextIndex describes every run of the repository's own that has ended, going
// on from an earlier index if there is one. The index is good, if it has a
// format, even when some of the commits that pull requests' runs tested could
// not be told.
func (job shadowJob) nextIndex(last index, c *cost) (index, error) {
	runs, err := job.github.runs(job.now.Add(-passLifetime), job.now)
	if err != nil {
		return index{}, err
	}
	runs = slices.DeleteFunc(runs, func(run apiRun) bool {
		// A pull request's run matters only for what failed in it.
		return !run.isOwn(job.github.repository) || run.Status != "completed" ||
			!run.proves(job.github.repository) && run.Conclusion == "success" && run.RunAttempt == 1
	})
	next := index{Format: indexFormat, To: job.now}
	if next.Runs, err = job.github.observe(runs, last, c); err != nil {
		return index{}, err
	}
	err = job.findMergeCommits(next.Runs)
	// A failed run started again may still be at it when it is too old to be
	// listed, so what was known of it stays until it ends.
	for _, o := range last.Runs {
		if !slices.ContainsFunc(runs, func(run apiRun) bool { return run.ID == o.Run.ID }) && o.failedSince(job.now.Add(-failureLifetime)) {
			next.Runs = append(next.Runs, o)
		}
	}
	return next, err
}

// failedSince reports whether a job of the run failed after that, or could
// have.
func (o *observed) failedSince(then time.Time) bool {
	return o.Unread != "" && o.Run.CreatedAt.After(then) || slices.ContainsFunc(o.Jobs, func(j apiJob) bool {
		return j.Conclusion != "success" && j.Conclusion != "skipped" && j.CompletedAt.After(then)
	})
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
	if _, err := job.store.fetch(slices.Collect(maps.Values(commits))); err != nil {
		return err
	}
	for i := range runs {
		o := &runs[i]
		commit := commits[refs[o.Run.ID]]
		if o.Commit != "" || commit == "" {
			continue
		}
		described, err := git(job.store.dir, "cat-file", "commit", commit)
		if head, made := mergedHead(described); err == nil && head == o.Run.HeadSHA && !made.After(o.Run.CreatedAt) {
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
