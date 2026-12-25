package gate

import (
	"archive/zip"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// apiRun is the part of GitHub's workflow run object the gate reads.
type apiRun struct {
	ID         int64     `json:"id"`
	RunAttempt int       `json:"run_attempt"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Path       string    `json:"path"`
	Event      string    `json:"event"`
	HeadBranch string    `json:"head_branch"`
	HeadSHA    string    `json:"head_sha"`
	CreatedAt  time.Time `json:"created_at"`
	// RunStartedAt is when the last attempt began.
	RunStartedAt   time.Time        `json:"run_started_at"`
	Repository     apiRepository    `json:"repository"`
	HeadRepository apiRepository    `json:"head_repository"`
	PullRequests   []apiPullRequest `json:"pull_requests"`
}

type apiRepository struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
}

type apiPullRequest struct {
	Number int `json:"number"`
}

// isOwn reports whether the run is of ci.yml and of the repository's own code,
// not a fork's, whose branches may have any name.
func (r apiRun) isOwn(repository string) bool {
	return r.Path == workflowFile && r.Repository.FullName == repository &&
		r.Repository.ID != 0 && r.HeadRepository.ID == r.Repository.ID
}

// provingEvents start the runs whose results count for other runs. GitHub
// names the commit each of them tested. A pull request's run tests a merge
// commit that GitHub does not name, so it proves nothing.
var provingEvents = []string{"push", "merge_group", "workflow_dispatch"}

func (r apiRun) proves(repository string) bool {
	return r.isOwn(repository) && slices.Contains(provingEvents, r.Event)
}

// isMains reports whether the run says it tested the main branch, and so may
// keep the index if its commit isOnMain.
func (r apiRun) isMains(repository string) bool {
	return r.isOwn(repository) && r.Event == "push" && r.HeadBranch == "main"
}

type apiJob struct {
	ID          int64     `json:"id"`
	RunID       int64     `json:"run_id"`
	RunAttempt  int       `json:"run_attempt"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	// Steps are the job's steps when GitHub describes it, and in an index
	// those of them that failed.
	Steps []apiStep `json:"steps,omitzero"`
}

type apiStep struct {
	Conclusion string `json:"conclusion"`
}

func (s apiStep) failed() bool {
	return !slices.Contains([]string{"", "success", "skipped", "neutral", "cancelled"}, s.Conclusion)
}

// refusal is an error that says, in a word a program can read, why the gate
// has nothing to go by. Every check runs then.
type refusal struct {
	reason string
	err    error
}

func (r refusal) Error() string { return r.reason + ": " + r.err.Error() }
func (r refusal) Unwrap() error { return r.err }

const (
	noIndex          = "no-index"
	indexDamaged     = "index-damaged"
	listShort        = "list-short"
	rateLimited      = "rate-limited"
	quotaLow         = "quota-low"
	githubFailed     = "github-failed"
	commitsMissing   = "commits-missing"
	machineryDiffers = "machinery-differs"
	clockDiffers     = "clock-differs"
	// gateFailed is for whatever else went wrong, such as a tree the rules
	// cannot read.
	gateFailed = "gate-failed"
)

func refuse(reason string, err error) error {
	if err == nil {
		return nil
	}
	return refusal{reason, err}
}

func reasonOf(err error) string {
	if r, ok := errors.AsType[refusal](err); ok {
		return r.reason
	}
	return gateFailed
}

// quota is what GitHub lets the run's token ask for in an hour.
type quota struct {
	Limit     int `json:"limit"`
	Remaining int `json:"remaining"`
}

// github reads GitHub's API for one repository through the gh command, which
// takes its token from the environment.
type github struct {
	repository string
	// requests counts what the quota pays for.
	requests *atomic.Int64
}

func (g github) get(endpoint string, flags ...string) ([]byte, error) {
	g.requests.Add(1)
	data, err := output("", "gh", append(append([]string{"api"}, flags...), "repos/"+g.repository+"/"+endpoint)...)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "rate limit") {
		return nil, refuse(rateLimited, err)
	}
	return data, refuse(githubFailed, err)
}

func (g github) read(into any, endpoint string) error {
	data, err := g.get(endpoint)
	if err != nil {
		return err
	}
	return refuse(githubFailed, json.Unmarshal(data, into))
}

// isOnMain reports whether main holds the commit. A run started by a push of a
// tag gives the tag's name for its branch, and that may be main as well.
func (g github) isOnMain(commit string) (bool, error) {
	var comparison struct {
		// Status says how main stands to the commit.
		Status string `json:"status"`
	}
	if err := g.read(&comparison, "compare/"+commit+"...refs/heads/main?per_page=1"); err != nil {
		return false, err
	}
	switch comparison.Status {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	}
	return false, refuse(githubFailed, fmt.Errorf("main is %q of %s", comparison.Status, commit))
}

// quota asks how much may still be asked, which itself is free.
func (g github) quota() (quota, error) {
	data, err := output("", "gh", "api", "rate_limit")
	if err != nil {
		return quota{}, refuse(githubFailed, err)
	}
	var answer struct {
		Resources struct {
			Core quota `json:"core"`
		} `json:"resources"`
	}
	err = json.Unmarshal(data, &answer)
	if err == nil && answer.Resources.Core.Limit == 0 {
		err = errors.New("GitHub did not say what the quota is")
	}
	return answer.Resources.Core, refuse(githubFailed, err)
}

// isLow reports whether less than a fifth is left, which is for the checks
// that share the token.
func (q quota) isLow() bool { return q.Remaining*5 < q.Limit }

func (g github) run(id int64) (apiRun, error) {
	var run apiRun
	err := g.read(&run, fmt.Sprintf("actions/runs/%d", id))
	return run, err
}

// runs lists the runs of ci.yml created in a period that has ended, newest
// first. GitHub lists no more than a thousand for one question, so each covers
// a day.
func (g github) runs(from, to time.Time) ([]apiRun, error) {
	const day = 24 * time.Hour
	var days []time.Time
	for ; from.Before(to); from = from.Add(day) {
		days = append(days, from)
	}
	listed, err := inParallel(days, func(from time.Time) ([]apiRun, error) {
		return g.runsWithin(from, slices.MinFunc([]time.Time{from.Add(day), to}, time.Time.Compare))
	})
	runs := slices.Concat(listed...)
	slices.SortFunc(runs, func(a, b apiRun) int { return cmp.Compare(b.ID, a.ID) })
	// A run created as one day ends and the next begins is in both.
	return slices.CompactFunc(runs, func(a, b apiRun) bool { return a.ID == b.ID }), err
}

func (g github) runsWithin(from, to time.Time) ([]apiRun, error) {
	type page struct {
		TotalCount   int      `json:"total_count"`
		WorkflowRuns []apiRun `json:"workflow_runs"`
	}
	const size = 100
	get := func(number int) (page, error) {
		var p page
		err := g.read(&p, fmt.Sprintf("actions/workflows/%s/runs?created=%s..%s&per_page=%d&page=%d",
			path.Base(workflowFile), from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), size, number))
		return p, err
	}
	first, err := get(1)
	if err != nil {
		return nil, err
	}
	var numbers []int
	for number := 2; (number-1)*size < first.TotalCount; number++ {
		numbers = append(numbers, number)
	}
	rest, err := inParallel(numbers, get)
	if err != nil {
		return nil, err
	}
	byID := map[int64]apiRun{}
	for _, p := range append(rest, first) {
		for _, run := range p.WorkflowRuns {
			byID[run.ID] = run
		}
	}
	if len(byID) < first.TotalCount {
		return nil, refuse(listShort, fmt.Errorf("GitHub counts %d runs and listed %d", first.TotalCount, len(byID)))
	}
	return slices.Collect(maps.Values(byID)), nil
}

// jobs lists a run's jobs in every attempt so far, or none for a run that was
// stopped before any began or has yet to begin one. A list that lacks one is
// an error: it could be the failure a later attempt hid.
func (g github) jobs(run apiRun) ([]apiJob, error) {
	data, err := g.get(fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100", run.ID), "--paginate")
	if err != nil {
		return nil, err
	}
	total, byID := 0, map[int64]apiJob{}
	// Paginated output is one JSON value a page.
	for decoder := json.NewDecoder(bytes.NewReader(data)); ; {
		var page struct {
			TotalCount int      `json:"total_count"`
			Jobs       []apiJob `json:"jobs"`
		}
		err := decoder.Decode(&page)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, refuse(githubFailed, err)
		}
		total = max(total, page.TotalCount)
		for _, job := range page.Jobs {
			job.Steps = slices.DeleteFunc(job.Steps, func(s apiStep) bool { return !s.failed() })
			byID[job.ID] = job
		}
	}
	jobs := slices.SortedFunc(maps.Values(byID), func(a, b apiJob) int { return int(a.ID - b.ID) })
	if len(jobs) < total {
		return nil, refuse(listShort, fmt.Errorf("run %d has %d jobs and the list %d", run.ID, total, len(jobs)))
	}
	// What has begun since the run was listed belongs to its next description.
	jobs = slices.DeleteFunc(jobs, func(job apiJob) bool { return job.RunAttempt > run.RunAttempt })
	for attempt := 1; total > 0 && attempt <= run.RunAttempt; attempt++ {
		begins := attempt == run.RunAttempt && run.Status != "completed"
		if !begins && !slices.ContainsFunc(jobs, func(job apiJob) bool { return job.RunAttempt == attempt }) {
			return nil, refuse(listShort, fmt.Errorf("run %d is on attempt %d and the list has no job of attempt %d", run.ID, run.RunAttempt, attempt))
		}
	}
	return jobs, nil
}

// artifact returns the one file of a run's artifact, or nil when the run has
// none by that name.
func (g github) artifact(runID int64, name string) ([]byte, error) {
	var page struct {
		Artifacts []struct {
			ID      int64 `json:"id"`
			Expired bool  `json:"expired"`
		} `json:"artifacts"`
	}
	if err := g.read(&page, fmt.Sprintf("actions/runs/%d/artifacts?name=%s", runID, name)); err != nil {
		return nil, err
	}
	for _, a := range page.Artifacts {
		if a.Expired {
			continue
		}
		data, err := g.get(fmt.Sprintf("actions/artifacts/%d/zip", a.ID))
		if err != nil {
			return nil, err
		}
		content, err := onlyFile(data)
		return content, refuse(indexDamaged, err)
	}
	return nil, nil
}

// onlyFile unpacks an archive of one file.
func onlyFile(data []byte) ([]byte, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	if len(archive.File) != 1 {
		return nil, fmt.Errorf("an archive of %d files", len(archive.File))
	}
	file, err := archive.File[0].Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
}

// inParallel calls do on each value, a few at a time, and returns the results
// in order, or every error.
func inParallel[T, R any](values []T, do func(T) (R, error)) ([]R, error) {
	results, errs := make([]R, len(values)), make([]error, len(values))
	slots := make(chan struct{}, 8)
	var calls sync.WaitGroup
	for i, value := range values {
		calls.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i], errs[i] = do(value)
		})
	}
	calls.Wait()
	return results, errors.Join(errs...)
}
