package gate

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// shadowJob is one job of the shadow gate: the workflow run it belongs to,
// the checkout it reads, and the directory it writes its files to.
type shadowJob struct {
	github github
	runID  int64
	repo   string
	out    string
	now    time.Time
}

// The files the jobs write, each uploaded as an artifact of its own.
const (
	verdictFile = "verdict.json"
	proofsFile  = "proofs.json"
	historyFile = "history.json"
	shadowFile  = "shadow.json"
)

// judgeCommand writes the verdict on the run's own tree and, so that a later
// run can wait for a check instead of starting it again, what this run is
// proving at this moment.
func judgeCommand(job shadowJob, report io.Writer) error {
	a, err := analyze(job.repo, "HEAD")
	if err != nil {
		return err
	}
	keys, err := a.keys()
	if err != nil {
		return err
	}
	run, document, err := job.document(a)
	if err != nil {
		return err
	}
	if err := job.write(proofsFile, document); err != nil {
		return err
	}
	archive, err := job.github.history(job.now)
	if err != nil {
		return err
	}
	documents, err := ownDocuments(archive)
	if err != nil {
		return err
	}
	e := evidence{repository: job.github.repository, forPullRequest: run.Event == "pull_request", now: job.now, runs: map[int64]apiRun{}}
	e.documents = slices.DeleteFunc(documents, func(d proofDocument) bool {
		return d.Run.ID == job.runID || !slices.ContainsFunc(d.Proofs, func(p proof) bool { return keys[p.Check] == p.Key })
	})
	runs, err := inParallel(witnesses(keys, e.documents), job.github.run)
	if err != nil {
		return err
	}
	for _, run := range runs {
		e.runs[run.ID] = run
	}
	v, err := judge(a.tree.id, keys, e)
	if err != nil {
		return err
	}
	if err := job.write(verdictFile, v); err != nil {
		return err
	}
	return v.writeReport(report)
}

// document is what the run has proved so far, with GitHub's record of it.
func (job shadowJob) document(a *analysis) (apiRun, proofDocument, error) {
	run, err := job.github.run(job.runID)
	if err != nil {
		return run, proofDocument{}, err
	}
	pages, err := job.github.jobs(job.runID)
	if err != nil {
		return run, proofDocument{}, err
	}
	document, err := recordProofs(a, run.proofRun(), pages)
	return run, document, err
}

func (job shadowJob) write(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(job.out, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(job.out, name), data, 0o644)
}

// ownDocuments are the archived documents this engine wrote. Another engine's
// keys never match this one's, so its documents say nothing here. One of this
// engine's own that cannot be read is an error, not a gap: it could hold a
// failure.
func ownDocuments(archive []archived) ([]proofDocument, error) {
	var documents []proofDocument
	for _, a := range archive {
		var written struct {
			Engine string `json:"engine"`
		}
		if err := json.Unmarshal(a.Document, &written); err != nil || written.Engine != engineVersion() {
			continue
		}
		document, err := readProofDocument(a.Document)
		if err != nil {
			return nil, fmt.Errorf("artifact %d: %w", a.Artifact, err)
		}
		documents = append(documents, document)
	}
	return documents, nil
}

// witnesses are the runs whose standing can decide a check with one of these
// keys: every run still proving it, and the last few that passed it. Asking
// GitHub about these is enough, because a run nobody asked about proves no
// pass and hides no failure.
func witnesses(keys map[string]string, documents []proofDocument) []int64 {
	const lastPasses = 3
	documents = slices.Clone(documents)
	slices.SortFunc(documents, func(a, b proofDocument) int { return cmp.Compare(b.Run.ID, a.Run.ID) })
	var runs []int64
	passes := map[string]int{}
	for _, d := range documents {
		for _, p := range d.Proofs {
			if keys[p.Check] != p.Key || p.Outcome == failed {
				continue
			}
			if p.Outcome == passed {
				if passes[p.Key]++; passes[p.Key] > lastPasses {
					continue
				}
			}
			if !slices.Contains(runs, d.Run.ID) {
				runs = append(runs, d.Run.ID)
			}
		}
	}
	return runs
}

// shadow sets what the gate would have done beside what happened.
type shadow struct {
	Run  proofRun `json:"run"`
	Tree string   `json:"tree"`
	// JudgedAt is zero when the judge job gave no verdict.
	JudgedAt time.Time     `json:"judged_at"`
	Checks   []shadowCheck `json:"checks"`
}

type shadowCheck struct {
	Check    string      `json:"check"`
	Decision decision    `json:"decision,omitempty"`
	Reason   string      `json:"reason,omitempty"`
	Proof    *provenance `json:"proof,omitempty"`
	// Outcome is how the check ended here, or empty when it did not run.
	Outcome outcome `json:"outcome,omitempty"`
	Seconds int64   `json:"seconds,omitempty"`
	// Missed is set when the gate would have let the check through and it
	// failed.
	Missed bool `json:"missed,omitempty"`
}

// recordCommand writes what the run proved, the documents of the recent runs,
// and the verdict beside the checks' real results.
func recordCommand(job shadowJob, report io.Writer) error {
	a, err := analyze(job.repo, "HEAD")
	if err != nil {
		return err
	}
	_, document, err := job.document(a)
	if err != nil {
		return err
	}
	if err := job.write(proofsFile, document); err != nil {
		return err
	}
	archive, err := job.github.history(job.now)
	if err != nil {
		return err
	}
	if err := job.write(historyFile, archive); err != nil {
		return err
	}
	documents, err := ownDocuments(archive)
	if err != nil {
		return err
	}
	var v verdict
	data, err := os.ReadFile(filepath.Join(job.out, verdictFile))
	if err == nil {
		err = json.Unmarshal(data, &v)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s := compare(document, v, documents)
	if err := job.write(shadowFile, s); err != nil {
		return err
	}
	return s.writeReport(report)
}

// compare sets each decision of the verdict beside the check's result in the
// run. documents say how the jobs ended that a check would have waited for.
func compare(document proofDocument, v verdict, documents []proofDocument) shadow {
	s := shadow{Run: document.Run, Tree: document.Tree, JudgedAt: v.At}
	decided := map[string]checkVerdict{}
	for _, check := range v.Checks {
		decided[check.Check] = check
	}
	for _, l := range catalog {
		check := decided[l.id()]
		c := shadowCheck{Check: l.id(), Decision: check.Decision, Reason: check.Reason, Proof: check.Proof}
		for _, p := range document.Proofs {
			if p.Check == c.Check && p.Outcome != running && c.Outcome != failed {
				c.Outcome, c.Seconds = p.Outcome, int64(p.CompletedAt.Sub(p.StartedAt).Seconds())
			}
		}
		letThrough := c.Decision == reused || c.Decision == waiting && slices.ContainsFunc(documents, func(d proofDocument) bool {
			return d.Run.ID == c.Proof.Run && slices.ContainsFunc(d.Proofs, func(p proof) bool { return p.Key == check.Key && p.Outcome == passed })
		})
		c.Missed = letThrough && c.Outcome == failed
		s.Checks = append(s.Checks, c)
	}
	return s
}

// writeReport lists each check with its decision and its result, then the
// failures the gate would have let through, as warnings on the run.
func (s shadow) writeReport(w io.Writer) error {
	var saved, rest int64
	counts := map[decision]int{}
	for _, c := range s.Checks {
		counts[c.Decision]++
		if c.Decision == reused {
			saved += c.Seconds
		} else {
			rest = max(rest, c.Seconds)
		}
		if _, err := fmt.Fprintf(w, "%-8s %-28s %-4s %5ds\n", c.Decision, c.Check, c.Outcome, c.Seconds); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "%d reused, %d waiting, %d run, %d disputed; %ds of checks reused, longest other check %ds\n",
		counts[reused], counts[waiting], counts[mustRun], counts[disputed], saved, rest); err != nil {
		return err
	}
	for _, c := range s.Checks {
		if !c.Missed {
			continue
		}
		if _, err := fmt.Fprintf(w, "::warning title=Shadow gate missed a failure::%s failed here, and the gate would have relied on run %d\n", c.Check, c.Proof.Run); err != nil {
			return err
		}
	}
	return nil
}
