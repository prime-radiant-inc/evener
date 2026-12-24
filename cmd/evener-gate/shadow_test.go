package gate

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ghStub stands in for gh: "gh api [--paginate] PATH" prints the file the test
// keeps for PATH, logs PATH, and fails for one there is no file for.
const ghStub = `#!/bin/sh
for path; do :; done
echo "$path" >> "$GH_STUB_DIR/log"
cat "$GH_STUB_DIR/$(printf %s "$path" | tr '/?&=' '____')"
`

// githubStub is a GitHub that knows the runs, jobs and artifacts of a ledger.
type githubStub struct {
	*ledger
	dir       string
	artifacts map[string][]apiArtifact
}

func newGithubStub(t *testing.T, repo string) *githubStub {
	t.Helper()
	s := &githubStub{ledger: ledgerFor(t, repo), dir: t.TempDir(), artifacts: map[string][]apiArtifact{proofsArtifact: nil, historyArtifact: nil}}
	s.now = time.Now().UTC().Truncate(time.Second)
	if err := os.WriteFile(filepath.Join(s.dir, "gh"), []byte(ghStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", s.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_STUB_DIR", s.dir)
	t.Setenv("GITHUB_REPOSITORY", ownRepository)
	return s
}

func (s *githubStub) answer(path string, value any) {
	s.t.Helper()
	data, isBytes := value.([]byte)
	if !isBytes {
		var err error
		if data, err = json.Marshal(value); err != nil {
			s.t.Fatal(err)
		}
	}
	name := strings.NewReplacer("/", "_", "?", "_", "&", "_", "=", "_").Replace("repos/" + ownRepository + "/" + path)
	if err := os.WriteFile(filepath.Join(s.dir, name), data, 0o644); err != nil {
		s.t.Fatal(err)
	}
}

// asked counts the requests made for paths that contain part.
func (s *githubStub) asked(part string) int {
	s.t.Helper()
	log, err := os.ReadFile(filepath.Join(s.dir, "log"))
	if err != nil {
		s.t.Fatal(err)
	}
	return strings.Count(string(log), part)
}

// upload is an artifact of run holding one file.
func (s *githubStub) upload(run int64, name string, content []byte) {
	s.t.Helper()
	a := apiArtifact{ID: 1}
	for _, uploaded := range s.artifacts {
		a.ID += int64(len(uploaded))
	}
	a.WorkflowRun.ID, a.WorkflowRun.RepositoryID, a.WorkflowRun.HeadRepositoryID = run, 7, 7
	s.artifacts[name] = append(s.artifacts[name], a)
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	file, err := w.Create("content.json")
	if err == nil {
		_, err = file.Write(content)
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		s.t.Fatal(err)
	}
	s.answer(fmt.Sprintf("actions/artifacts/%d/zip", a.ID), archive.Bytes())
}

// command runs one job's command for a run whose jobs stand like this, and
// uploads what the workflow uploads.
func (s *githubStub) command(name string, run apiRun, jobs apiJobs, out string) (report string, code int) {
	s.t.Helper()
	s.t.Setenv("GITHUB_RUN_ID", strconv.FormatInt(run.ID, 10))
	for _, run := range s.runs {
		s.answer(fmt.Sprintf("actions/runs/%d", run.ID), run)
	}
	s.answer(fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100", run.ID), jobs)
	for name, count := range map[string]int{proofsArtifact: recentArtifacts, historyArtifact: 1} {
		newest := slices.Clone(s.artifacts[name])
		slices.Reverse(newest)
		s.answer(fmt.Sprintf("actions/artifacts?name=%s&per_page=%d", name, count), map[string]any{"artifacts": newest[:min(count, len(newest))]})
	}
	var stdout, stderr strings.Builder
	code = Run([]string{name, "--repo", s.repo, "--out", out}, &stdout, &stderr)
	if code != 0 {
		s.t.Logf("%s: %s", name, stderr.String())
		return stdout.String(), code
	}
	for artifact, file := range map[string]string{proofsArtifact: proofsFile, historyArtifact: historyFile} {
		if content, err := os.ReadFile(filepath.Join(out, file)); err == nil {
			s.upload(run.ID, artifact, content)
		}
	}
	return stdout.String(), code
}

// ci is a whole run of the shadow gate on HEAD, whose checks end as given.
func (s *githubStub) ci(run apiRun, jobs apiJobs) (shadow, string) {
	s.t.Helper()
	out := s.t.TempDir()
	if _, code := s.command("judge", run, started(jobs), out); code != 0 {
		s.t.Fatalf("judge: exit %d", code)
	}
	report, code := s.command("record", run, jobs, out)
	if code != 0 {
		s.t.Fatalf("record: exit %d", code)
	}
	data, err := os.ReadFile(filepath.Join(out, shadowFile))
	if err != nil {
		s.t.Fatal(err)
	}
	var result shadow
	if err := json.Unmarshal(data, &result); err != nil {
		s.t.Fatal(err)
	}
	return result, report
}

func (s shadow) checks(is func(shadowCheck) bool) []string {
	var ids []string
	for _, c := range s.Checks {
		if is(c) {
			ids = append(ids, c.Check)
		}
	}
	return ids
}

func isDecision(d decision) func(shadowCheck) bool {
	return func(c shadowCheck) bool { return c.Decision == d }
}

func isMissed(c shadowCheck) bool { return c.Missed }

// started are the jobs as they stand while they all run.
func started(jobs apiJobs) apiJobs {
	jobs.Jobs = slices.Clone(jobs.Jobs)
	for i := range jobs.Jobs {
		jobs.Jobs[i].Status, jobs.Jobs[i].Conclusion, jobs.Jobs[i].CompletedAt = "in_progress", "", time.Time{}
	}
	return jobs
}

func failing(jobs apiJobs, lane string) apiJobs {
	jobs.Jobs = slices.Clone(jobs.Jobs)
	jobs.Jobs[slices.IndexFunc(jobs.Jobs, func(job apiJob) bool { return job.Name == lane })].Conclusion = "failure"
	return jobs
}

// The first run finds no proofs, the second on the same tree finds all of
// them, and a check that then fails there is what the gate would have missed.
func TestTheShadowGateSetsEachDecisionBesideTheResult(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t, commitFixture(t))
	first := s.newRun(1)
	result, _ := s.ci(first, s.jobs(first))
	if got := result.checks(isDecision(mustRun)); !slices.Equal(got, allLaneIDs()) {
		t.Errorf("with no proofs, only %q would run", got)
	}

	second := s.newRun(1)
	result, _ = s.ci(second, s.jobs(second))
	if got := result.checks(isDecision(reused)); !slices.Equal(got, allLaneIDs()) {
		t.Errorf("only %q would be reused", got)
	}
	if missed := result.checks(isMissed); missed != nil {
		t.Errorf("missed %q, and every check passed", missed)
	}
	for _, c := range result.Checks {
		if c.Outcome != passed || c.Seconds != 60 || c.Proof == nil || c.Proof.Run != second.ID && c.Proof.Run != first.ID {
			t.Errorf("%+v", c)
		}
	}

	third := s.newRun(1)
	result, report := s.ci(third, failing(s.jobs(third), lane))
	if missed := result.checks(isMissed); !slices.Equal(missed, []string{lane}) {
		t.Errorf("missed %q, want %s", missed, lane)
	}
	if !strings.Contains(report, "\n::warning ") {
		t.Error("the run carries no warning")
	}

	fourth := s.newRun(1)
	result, _ = s.ci(fourth, failing(s.jobs(fourth), lane))
	if got := result.checks(isDecision(disputed)); !slices.Equal(got, []string{lane}) || result.checks(isMissed) != nil {
		t.Errorf("disputed %q, missed %q", got, result.checks(isMissed))
	}
}

// A run in flight is waited for. What it then proved says whether the gate
// would have let the check through.
func TestTheShadowGateFollowsTheRunItWouldWaitFor(t *testing.T) {
	const lane = "native"
	for name, ahead := range map[string]struct {
		fails  bool
		missed []string
	}{
		"which passes": {false, []string{lane}},
		"which fails":  {true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := newGithubStub(t, commitFixture(t))
			first, out := s.newRun(1), t.TempDir()
			s.runs[0].Status = "in_progress"
			if _, code := s.command("judge", s.runs[0], started(s.jobs(first)), out); code != 0 {
				t.Fatalf("exit %d", code)
			}

			second, behind := s.newRun(1), t.TempDir()
			if _, code := s.command("judge", second, s.jobs(second), behind); code != 0 {
				t.Fatalf("exit %d", code)
			}
			s.runs[0].Status = "completed"
			jobs := s.jobs(first)
			if ahead.fails {
				jobs = failing(jobs, lane)
			}
			if _, code := s.command("record", s.runs[0], jobs, out); code != 0 {
				t.Fatalf("exit %d", code)
			}
			if _, code := s.command("record", second, failing(s.jobs(second), lane), behind); code != 0 {
				t.Fatalf("exit %d", code)
			}
			data, err := os.ReadFile(filepath.Join(behind, shadowFile))
			if err != nil {
				t.Fatal(err)
			}
			var result shadow
			if err := json.Unmarshal(data, &result); err != nil {
				t.Fatal(err)
			}
			if got := result.checks(isDecision(waiting)); !slices.Equal(got, allLaneIDs()) {
				t.Errorf("only %q would wait", got)
			}
			if got := result.checks(isMissed); !slices.Equal(got, ahead.missed) {
				t.Errorf("missed %q, want %q", got, ahead.missed)
			}
		})
	}
}

// A run whose judge job is started again must not wait for its own checks.
func TestARunIsNotJudgedByItself(t *testing.T) {
	s := newGithubStub(t, commitFixture(t))
	run := s.newRun(1)
	s.runs[0].Status = "in_progress"
	var v verdict
	for range 2 {
		out := t.TempDir()
		if _, code := s.command("judge", s.runs[0], started(s.jobs(run)), out); code != 0 {
			t.Fatalf("exit %d", code)
		}
		data, err := os.ReadFile(filepath.Join(out, verdictFile))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatal(err)
		}
	}
	for _, check := range v.Checks {
		if check.Decision != mustRun {
			t.Errorf("%+v", check)
		}
	}
}

// The run's own event says which rules it is judged by.
func TestAPullRequestsRunIsJudgedAsAPullRequest(t *testing.T) {
	s := newGithubStub(t, commitFixture(t))
	merge := s.newRun(1)
	s.ci(merge, s.jobs(merge))
	run := s.newRun(1)
	run.Event = "pull_request"
	s.runs[1] = run
	result, _ := s.ci(run, s.jobs(run))
	if got := result.checks(isDecision(mustRun)); !slices.Equal(got, allLaneIDs()) {
		t.Errorf("only %q would run", got)
	}
}

// The jobs read the runs' documents through one history, so a verdict costs a
// few requests however many runs there have been.
func TestTheHistorySparesReadingEveryDocument(t *testing.T) {
	s := newGithubStub(t, commitFixture(t))
	for range 4 {
		run := s.newRun(1)
		s.ci(run, s.jobs(run))
	}
	before := s.asked("/zip")
	run := s.newRun(1)
	result, _ := s.ci(run, s.jobs(run))
	if got := result.checks(isDecision(reused)); !slices.Equal(got, allLaneIDs()) {
		t.Errorf("only %q would be reused", got)
	}
	// Each job reads the history and the last run's document, and record
	// reads its own run's first one too.
	if asked := s.asked("/zip") - before; asked > 5 {
		t.Errorf("read %d artifacts", asked)
	}

	// The history may be gone, as after a quiet day.
	s.artifacts[historyArtifact] = nil
	run = s.newRun(1)
	result, _ = s.ci(run, s.jobs(run))
	if got := result.checks(isDecision(reused)); !slices.Equal(got, allLaneIDs()) {
		t.Errorf("without a history only %q would be reused", got)
	}
}

func TestTheHistoryKeepsWhatCanStillMatter(t *testing.T) {
	s := newGithubStub(t, commitFixture(t))
	document := func(change func(*proof)) []byte {
		data := s.record("HEAD", s.runs[0], s.jobs(s.runs[0]))
		var d proofDocument
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			t.Fatal(err)
		}
		for i := range d.Proofs {
			change(&d.Proofs[i])
		}
		out, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	aged := func(age time.Duration, outcome outcome) func(*proof) {
		return func(p *proof) {
			p.Outcome, p.StartedAt, p.CompletedAt = outcome, s.now.Add(-age-time.Minute), s.now.Add(-age)
		}
	}
	s.newRun(1)
	for run, content := range [][]byte{
		1: document(aged(time.Hour, passed)),
		2: document(aged(proofLifetime+time.Hour, passed)),
		3: document(aged(proofLifetime+time.Hour, failed)),
		4: document(aged(failureLifetime+time.Hour, failed)),
		5: []byte("not a document"),
		6: []byte(`{"engine":"another","proofs":[{"outcome":"fail","completed_at":"` + s.now.Format(time.RFC3339) + `"}],"new":1}`),
	} {
		if content != nil {
			s.upload(int64(run), proofsArtifact, content)
		}
	}
	s.artifacts[proofsArtifact] = append(s.artifacts[proofsArtifact], func() apiArtifact {
		fork := apiArtifact{ID: 99}
		fork.WorkflowRun.ID, fork.WorkflowRun.RepositoryID, fork.WorkflowRun.HeadRepositoryID = 9, 7, 8
		return fork
	}())
	s.answer(fmt.Sprintf("actions/artifacts?name=%s&per_page=%d", proofsArtifact, recentArtifacts), map[string]any{"artifacts": s.artifacts[proofsArtifact]})
	s.answer(fmt.Sprintf("actions/artifacts?name=%s&per_page=1", historyArtifact), map[string]any{"artifacts": nil})

	archive, err := github{repository: ownRepository}.history(s.now)
	if err != nil {
		t.Fatal(err)
	}
	var kept []int64
	for _, a := range archive {
		kept = append(kept, a.Run)
	}
	if !slices.Equal(kept, []int64{1, 3, 6}) {
		t.Errorf("kept the documents of runs %d", kept)
	}
	if documents, err := ownDocuments(archive); err != nil || len(documents) != 2 {
		t.Errorf("this engine reads %d of them, %v", len(documents), err)
	}

	// A failure could hide in a document of this engine that is damaged.
	damaged := archived{Artifact: 7, Run: 7, Document: json.RawMessage(`{"engine":"` + engineVersion() + `","format":2}`)}
	if documents, err := ownDocuments(append(archive, damaged)); err == nil {
		t.Errorf("read %d documents and not the damaged one", len(documents))
	}
}

// What GitHub will not say, no verdict guesses.
func TestAMissingAnswerStopsTheJob(t *testing.T) {
	s := newGithubStub(t, commitFixture(t))
	run := s.newRun(1)
	s.ci(run, s.jobs(run))
	s.upload(run.ID, proofsArtifact, nil)
	if err := os.Remove(filepath.Join(s.dir, strings.ReplaceAll(fmt.Sprintf("repos/%s/actions/artifacts/%d/zip", ownRepository, s.artifacts[proofsArtifact][2].ID), "/", "_"))); err != nil {
		t.Fatal(err)
	}
	second, out := s.newRun(1), t.TempDir()
	if report, code := s.command("judge", second, s.jobs(second), out); code == 0 || report != "" {
		t.Errorf("exit %d, report %q", code, report)
	}
	if _, err := os.Stat(filepath.Join(out, verdictFile)); err == nil {
		t.Error("a verdict was written")
	}
}

func TestRunRequiresACommandAndADirectory(t *testing.T) {
	for _, args := range [][]string{nil, {"--out", "x"}, {"guess", "--out", "x"}, {"judge"}, {"judge", "--out", "x", "more"}} {
		var stdout, stderr strings.Builder
		if code := Run(args, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Errorf("%q: exit %d, output %q", args, code, stdout.String())
		}
	}
}
