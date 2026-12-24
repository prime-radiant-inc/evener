package gate

import (
	"archive/zip"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

const (
	// proofsArtifact holds one run's proof document. Its judge job uploads
	// one while the run's checks are still going, and its record job replaces
	// that with the outcome.
	proofsArtifact = "gate-proofs"
	// historyArtifact holds the documents of every recent run, so a job reads
	// one artifact and the few that are newer instead of hundreds.
	historyArtifact = "gate-history"
	// recentArtifacts is how many documents newer than the history a job
	// looks for: a page of GitHub's list, and about half a day of runs.
	recentArtifacts = 100
	// failureLifetime is how long a run that failed stays in the history.
	failureLifetime = 30 * 24 * time.Hour
)

// github reads GitHub's API for one repository through the gh command, which
// takes its token from the environment.
type github struct{ repository string }

func (g github) get(path string, flags ...string) ([]byte, error) {
	return output("", "gh", append(append([]string{"api"}, flags...), "repos/"+g.repository+"/"+path)...)
}

func (g github) run(id int64) (apiRun, error) {
	var run apiRun
	data, err := g.get(fmt.Sprintf("actions/runs/%d", id))
	if err == nil {
		err = json.Unmarshal(data, &run)
	}
	return run, err
}

// jobs lists a run's jobs in every attempt, a page at a time.
func (g github) jobs(runID int64) ([]apiJobs, error) {
	data, err := g.get(fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100", runID), "--paginate")
	if err != nil {
		return nil, err
	}
	// Paginated output is one JSON value a page.
	var pages []apiJobs
	for decoder := json.NewDecoder(bytes.NewReader(data)); ; {
		var page apiJobs
		switch err := decoder.Decode(&page); {
		case errors.Is(err, io.EOF):
			return pages, nil
		case err != nil:
			return nil, err
		}
		pages = append(pages, page)
	}
}

type apiArtifact struct {
	ID          int64 `json:"id"`
	Expired     bool  `json:"expired"`
	WorkflowRun struct {
		ID               int64 `json:"id"`
		RepositoryID     int64 `json:"repository_id"`
		HeadRepositoryID int64 `json:"head_repository_id"`
	} `json:"workflow_run"`
}

// artifacts lists the newest unexpired artifacts with this name that the
// repository's own branches uploaded, newest first.
func (g github) artifacts(name string, count int) ([]apiArtifact, error) {
	data, err := g.get(fmt.Sprintf("actions/artifacts?name=%s&per_page=%d", name, count))
	if err != nil {
		return nil, err
	}
	var page struct {
		Artifacts []apiArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		return nil, err
	}
	found := slices.DeleteFunc(page.Artifacts, func(a apiArtifact) bool {
		return a.Expired || a.WorkflowRun.HeadRepositoryID != a.WorkflowRun.RepositoryID
	})
	slices.SortFunc(found, func(a, b apiArtifact) int { return cmp.Compare(b.ID, a.ID) })
	return found, nil
}

// content returns the one file an artifact holds.
func (g github) content(artifact int64) ([]byte, error) {
	data, err := g.get(fmt.Sprintf("actions/artifacts/%d/zip", artifact))
	if err != nil {
		return nil, err
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("artifact %d: %w", artifact, err)
	}
	if len(archive.File) != 1 {
		return nil, fmt.Errorf("artifact %d holds %d files, not one", artifact, len(archive.File))
	}
	file, err := archive.File[0].Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
}

// archived is a proof document as a run uploaded it. Every engine keeps the
// documents of the others, and reads only its own.
type archived struct {
	Artifact int64           `json:"artifact"`
	Run      int64           `json:"run"`
	Document json.RawMessage `json:"document"`
}

// history returns the latest document of each recent run: the newest history
// artifact, brought up to date from the documents uploaded since.
func (g github) history(now time.Time) ([]archived, error) {
	byRun := map[int64]archived{}
	keep := func(a archived) {
		if a.Artifact > byRun[a.Run].Artifact {
			byRun[a.Run] = a
		}
	}
	histories, err := g.artifacts(historyArtifact, 1)
	if err != nil {
		return nil, err
	}
	for _, artifact := range histories {
		data, err := g.content(artifact.ID)
		if err != nil {
			return nil, err
		}
		var documents []archived
		if err := json.Unmarshal(data, &documents); err != nil {
			return nil, fmt.Errorf("artifact %d: %w", artifact.ID, err)
		}
		for _, a := range documents {
			keep(a)
		}
	}
	recent, err := g.artifacts(proofsArtifact, recentArtifacts)
	if err != nil {
		return nil, err
	}
	recent = slices.DeleteFunc(recent, func(a apiArtifact) bool { return a.ID <= byRun[a.WorkflowRun.ID].Artifact })
	documents, err := inParallel(recent, func(a apiArtifact) (archived, error) {
		data, err := g.content(a.ID)
		return archived{Artifact: a.ID, Run: a.WorkflowRun.ID, Document: data}, err
	})
	if err != nil {
		return nil, err
	}
	for _, a := range documents {
		keep(a)
	}
	latest := []archived{}
	for _, a := range byRun {
		if a.isRecent(now) {
			latest = append(latest, a)
		}
	}
	slices.SortFunc(latest, func(a, b archived) int { return cmp.Compare(a.Run, b.Run) })
	return latest, nil
}

// isRecent reports whether the document can still matter to a verdict. One
// that is not a document at all cannot.
func (a archived) isRecent(now time.Time) bool {
	var document struct {
		Proofs []proof `json:"proofs"`
	}
	if err := json.Unmarshal(a.Document, &document); err != nil {
		return false
	}
	return slices.ContainsFunc(document.Proofs, func(p proof) bool {
		age := now.Sub(p.at())
		return age < proofLifetime || p.Outcome == failed && age < failureLifetime
	})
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
