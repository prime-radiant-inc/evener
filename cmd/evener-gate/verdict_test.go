package gate

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

const ownRepository = "owner/repo"

// ledger is a repository and what GitHub says of the runs that tested it.
type ledger struct {
	t    *testing.T
	repo string
	now  time.Time
	runs []*observed
	// analyses holds each commit's.
	analyses map[string]*analysis
}

func newLedger(t *testing.T) *ledger {
	t.Helper()
	return ledgerFor(t, commitFixture(t))
}

func ledgerFor(t *testing.T, repo string) *ledger {
	t.Helper()
	return &ledger{t: t, repo: repo, analyses: map[string]*analysis{}, now: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
}

func (g *ledger) resolve(rev string) string {
	g.t.Helper()
	return strings.TrimSpace(gittest.Run(g.t, g.repo, "rev-parse", rev))
}

func (g *ledger) analyze(rev string) *analysis {
	g.t.Helper()
	id := g.resolve(rev)
	if g.analyses[id] == nil {
		a, err := analyze(g.repo, rev)
		if err != nil {
			g.t.Fatal(err)
		}
		g.analyses[id] = a
	}
	return g.analyses[id]
}

// commit changes files in the repository and returns the new commit. A nil
// content removes the file.
func (g *ledger) commit(edits map[string]*string) string {
	g.t.Helper()
	for name, content := range edits {
		full := filepath.Join(g.repo, filepath.FromSlash(name))
		if content == nil {
			if err := os.Remove(full); err != nil {
				g.t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(*content), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	gittest.Run(g.t, g.repo, "add", "-A")
	gittest.Run(g.t, g.repo, "commit", "-q", "-m", "change")
	return g.resolve("HEAD")
}

// prove adds a run of this repository's CI on rev. Every job of it succeeded an
// hour ago, in its last attempt, but for the changes.
func (g *ledger) prove(rev string, attempt int, changes ...func(*observed)) *observed {
	g.t.Helper()
	id := int64(len(g.runs) + 1)
	own := apiRepository{ID: 7, FullName: ownRepository}
	done := g.now.Add(-time.Hour)
	o := &observed{Commit: g.resolve(rev), Run: apiRun{
		ID: id, RunAttempt: attempt, Status: "completed", Conclusion: "success", Path: workflowFile, Event: "push", HeadBranch: "main",
		HeadSHA: g.resolve(rev), CreatedAt: done.Add(-2 * time.Minute), Repository: own, HeadRepository: own,
	}}
	for _, name := range slices.Sorted(maps.Keys(g.analyze(rev).lanes)) {
		o.Jobs = append(o.Jobs, apiJob{
			ID: id*1000 + int64(len(o.Jobs)), RunID: id, RunAttempt: attempt, Name: name,
			Status: "completed", Conclusion: "success", StartedAt: done.Add(-time.Minute), CompletedAt: done,
		})
	}
	for _, change := range changes {
		change(o)
	}
	g.runs = append(g.runs, o)
	return o
}

// job is the run's last job of this name.
func (o *observed) job(name string) *apiJob {
	for i := len(o.Jobs) - 1; i >= 0; i-- {
		if o.Jobs[i].Name == name {
			return &o.Jobs[i]
		}
	}
	panic("no job " + name)
}

// begun leaves the job unfinished.
func begun(name string) func(*observed) {
	return func(o *observed) {
		job := o.job(name)
		job.Status, job.Conclusion, job.CompletedAt = "in_progress", "", time.Time{}
		o.Run.Status, o.Run.Conclusion = "in_progress", ""
	}
}

// failedJob makes the job a failure.
func failedJob(name string) func(*observed) {
	return func(o *observed) { o.job(name).Conclusion, o.Run.Conclusion = "failure", "failure" }
}

// cancelledAfter ends the job from outside just after a step that ended so.
func cancelledAfter(name, conclusion string) func(*observed) {
	return func(o *observed) {
		job := o.job(name)
		job.Conclusion, job.StartedAt = "cancelled", job.CompletedAt.Add(-time.Second)
		job.Steps = []apiStep{{"success"}, {conclusion}, {"skipped"}}
	}
}

// failedAtFirst gives the job a failure in the first attempt.
func failedAtFirst(name string) func(*observed) {
	return func(o *observed) {
		first := *o.job(name)
		first.ID, first.RunAttempt, first.Conclusion = first.ID+500, 1, "failure"
		o.Jobs = append([]apiJob{first}, o.Jobs...)
	}
}

func startedBy(event string) func(*observed) {
	return func(o *observed) { o.Run.Event = event }
}

func (g *ledger) verdict(rev string) verdict {
	g.t.Helper()
	var runs []observed
	for _, o := range g.runs {
		runs = append(runs, *o)
	}
	a, tip, commits := g.analyze(rev), g.resolve(rev), commitsOf(runs)
	differ, err := store{g.repo}.changes(tip, commits)
	if err != nil {
		g.t.Fatal(err)
	}
	holds := map[string][]bool{}
	for commit, changes := range differ {
		holds[commit] = a.holds(changes)
	}
	return verdict{Commit: tip, Checks: a.judge(runs, holds, g.now)}
}

// decided are the checks a verdict decided a given way.
func (v verdict) decided(d decision) []string {
	var ids []string
	for _, check := range v.Checks {
		if check.Decision == d {
			ids = append(ids, check.Check)
		}
	}
	return ids
}

// requireDecisions checks how the lanes are decided that some run can prove.
func (g *ledger) requireDecisions(rev string, want map[decision][]string) verdict {
	g.t.Helper()
	v := g.verdict(rev)
	for _, d := range []decision{reused, waiting, mustRun, disputed} {
		if got := slices.DeleteFunc(v.decided(d), isNeverReused); !slices.Equal(got, want[d]) {
			g.t.Errorf("%s = %q\nwant %q", d, got, want[d])
		}
	}
	return v
}

func isNeverReused(id string) bool {
	return slices.ContainsFunc(catalog, func(l lane) bool { return l.id() == id && l.provedBy == noRun })
}

// reusable are the lanes that some run can prove, but for these.
func reusable(drop ...string) []string {
	return slices.DeleteFunc(allLaneIDs(), func(id string) bool { return isNeverReused(id) || slices.Contains(drop, id) })
}

func TestATreeThatPassedRunsNothing(t *testing.T) {
	g := newLedger(t)
	run := g.prove("HEAD", 1).Run

	v := g.requireDecisions("HEAD", map[decision][]string{reused: reusable()})
	for _, check := range v.Checks {
		if check.Decision == reused && (check.Cites == nil || check.Cites.Run != run.ID || check.Cites.AgeSeconds != 3600) {
			t.Errorf("%s cites %+v, want run %d an hour ago", check.Check, check.Cites, run.ID)
		}
	}
}

func TestAChangeRunsTheChecksItReaches(t *testing.T) {
	g := newLedger(t)
	g.prove("HEAD", 1)
	g.commit(map[string]*string{"docs/developing-evener/testing.md": new("changed\n"), "README.md": new("new\n")})
	g.prove("HEAD", 1)
	g.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})

	// No Go package names this file of the native app.
	runs := []string{"web-unit", "web-browser", "native", "api-package", "static-build", "lint-repository"}
	g.requireDecisions("HEAD", map[decision][]string{mustRun: runs, reused: reusable(runs...)})
}

// A check that failed and then passed on the same files is not proved by the
// pass: it runs, and it is reported apart from the checks that merely lack one.
func TestAFailureIsNotHiddenByALaterPass(t *testing.T) {
	const flaky, name = "race-root-parts/hub", "race-root-parts / hub"
	want := map[decision][]string{disputed: {flaky}, reused: reusable(flaky)}

	t.Run("in a later attempt", func(t *testing.T) {
		g := newLedger(t)
		g.prove("HEAD", 2, failedAtFirst(name))
		g.requireDecisions("HEAD", want)
	})
	t.Run("in another run, long ago", func(t *testing.T) {
		g := newLedger(t)
		g.prove("HEAD", 1, failedJob(name), func(o *observed) {
			for i := range o.Jobs {
				o.Jobs[i].StartedAt = o.Jobs[i].StartedAt.AddDate(0, 0, -29)
				o.Jobs[i].CompletedAt = o.Jobs[i].CompletedAt.AddDate(0, 0, -29)
			}
		})
		g.prove("HEAD", 1)
		g.requireDecisions("HEAD", want)
	})
}

// A job that never ran to a success proves nothing; one that was skipped or
// that no runner has taken is not evidence at all.
func TestOnlySuccessProves(t *testing.T) {
	repo := commitFixture(t)
	for conclusion, status := range map[string]string{
		"failure": "completed", "timed_out": "completed", "action_required": "completed",
		"skipped": "completed", "": "queued",
	} {
		t.Run(status+" "+conclusion, func(t *testing.T) {
			g := ledgerFor(t, repo)
			g.prove("HEAD", 1, func(o *observed) {
				job := o.job("native")
				job.Conclusion, job.Status = conclusion, status
				if status != "completed" {
					job.StartedAt, job.CompletedAt = time.Time{}, time.Time{}
				}
			})
			g.requireDecisions("HEAD", map[decision][]string{mustRun: {"native"}, reused: reusable("native")})
		})
	}
}

// A newer push cancels a pull request's run, which says nothing about its
// checks unless a step had failed by then. GitHub also cancels a job that
// reaches its time limit, and that one hung.
func TestACancelledJobFailedOnlyAtItsLimitOrInAStep(t *testing.T) {
	const lane, limit = "native", 30 * time.Minute
	g := newLedger(t)
	for ran, want := range map[time.Duration]map[decision][]string{
		limit / 2:           {reused: reusable()},
		limit:               {disputed: {lane}, reused: reusable(lane)},
		limit + time.Second: {disputed: {lane}, reused: reusable(lane)},
	} {
		g.runs = nil
		g.prove("HEAD", 1)
		g.prove("HEAD", 1, func(o *observed) {
			job := o.job(lane)
			job.Conclusion, job.StartedAt = "cancelled", job.CompletedAt.Add(-ran)
		})
		g.requireDecisions("HEAD", want)
	}
	for step, want := range map[string]map[decision][]string{
		"cancelled": {reused: reusable()},
		"failure":   {disputed: {lane}, reused: reusable(lane)},
		"timed_out": {disputed: {lane}, reused: reusable(lane)},
	} {
		g.runs = nil
		g.prove("HEAD", 1)
		g.prove("HEAD", 1, cancelledAfter(lane, step))
		g.requireDecisions("HEAD", want)
	}
}

// The result of go-dependency-review depends on the pull request's base, its
// label or approval and the event, none of which is in the tree. A pass on this
// very tree says nothing about the next run of it.
func TestAResultDecidedOutsideTheTreeIsNeverReused(t *testing.T) {
	const lane = "go-dependency-review"
	for _, event := range provingEvents {
		g := newLedger(t)
		g.prove("HEAD", 1, startedBy(event))
		for _, check := range g.verdict("HEAD").Checks {
			if check.Check == lane && (check.Decision != mustRun || check.Reason != "never-reused") {
				t.Errorf("after a %s run passed it: %+v", event, check)
			}
		}
	}
}

// A merge group only warns about a time budget that every other run enforces,
// so its pass of a lane that has one is no pass. Its failure is a failure.
func TestAMergeGroupsPassCountsWhereItChecksAsMuch(t *testing.T) {
	budgeted := []string{"web-unit", "tests-parts/root", "tests-parts/nonroot"}
	g := newLedger(t)
	g.prove("HEAD", 1, startedBy("merge_group"))
	g.requireDecisions("HEAD", map[decision][]string{mustRun: budgeted, reused: reusable(budgeted...)})

	g.prove("HEAD", 1)
	g.requireDecisions("HEAD", map[decision][]string{reused: reusable()})
	g.prove("HEAD", 1, startedBy("merge_group"), failedJob("web-unit"))
	g.requireDecisions("HEAD", map[decision][]string{disputed: {"web-unit"}, reused: reusable("web-unit")})
}

// Two candidates whose check reads the same files need it run once: the second
// waits for the first's job.
func TestACheckAnotherRunIsAtWaitsForIt(t *testing.T) {
	const lane = "native"
	wait := map[decision][]string{waiting: {lane}, reused: reusable(lane)}
	repo := commitFixture(t)

	t.Run("and says which", func(t *testing.T) {
		g := ledgerFor(t, repo)
		run := g.prove("HEAD", 1, begun(lane)).Run
		v := g.requireDecisions("HEAD", wait)
		i := slices.IndexFunc(v.Checks, func(c checkVerdict) bool { return c.Check == lane })
		if got := v.Checks[i].Cites; got == nil || got.Run != run.ID || got.AgeSeconds != 3660 {
			t.Errorf("waits for %+v, want run %d, begun 61 minutes ago", got, run.ID)
		}
	})
	t.Run("unless it has passed elsewhere", func(t *testing.T) {
		g := ledgerFor(t, repo)
		g.prove("HEAD", 1)
		g.prove("HEAD", 1, begun(lane))
		g.requireDecisions("HEAD", map[decision][]string{reused: reusable()})
	})
	t.Run("and a job run again has not yet passed", func(t *testing.T) {
		g := ledgerFor(t, repo)
		g.prove("HEAD", 2, func(o *observed) {
			first := *o.job(lane)
			first.ID, first.RunAttempt = first.ID+500, 1
			o.Jobs = append([]apiJob{first}, o.Jobs...)
		}, begun(lane))
		g.requireDecisions("HEAD", wait)
	})
	t.Run("but not once it has failed", func(t *testing.T) {
		g := ledgerFor(t, repo)
		g.prove("HEAD", 1, failedJob(lane))
		g.prove("HEAD", 1, begun(lane))
		g.requireDecisions("HEAD", map[decision][]string{mustRun: {lane}, reused: reusable(lane)})
	})
	t.Run("nor for changed files", func(t *testing.T) {
		g := newLedger(t)
		g.prove("HEAD", 1, begun(lane))
		g.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
		if slices.Contains(g.verdict("HEAD").decided(waiting), lane) {
			t.Error("waits for a run on other files")
		}
	})
}

func TestAPassExpires(t *testing.T) {
	g := newLedger(t)
	g.prove("HEAD", 1)
	ended := g.now.Add(-time.Hour)
	g.now = ended.Add(passLifetime - time.Second)
	g.requireDecisions("HEAD", map[decision][]string{reused: reusable()})
	g.now = ended.Add(passLifetime)
	g.requireDecisions("HEAD", map[decision][]string{mustRun: reusable()})
}

// A job that ended in the future ended nobody knows when, so its lane runs.
func TestAPassFromTheFutureIsNoPass(t *testing.T) {
	const lane = "native"
	g := newLedger(t)
	g.prove("HEAD", 1, begun(lane))
	pass := g.prove("HEAD", 1).job(lane)
	pass.CompletedAt = g.now.Add(clockTolerance)
	g.requireDecisions("HEAD", map[decision][]string{reused: reusable()})
	pass.CompletedAt = g.now.Add(clockTolerance + time.Second)
	g.requireDecisions("HEAD", map[decision][]string{mustRun: {lane}, reused: reusable(lane)})
	pass.Conclusion = "failure"
	g.prove("HEAD", 1)
	g.requireDecisions("HEAD", map[decision][]string{disputed: {lane}, reused: reusable(lane)})
}

// A lane whose job splits its work over a matrix the catalog does not list is
// proved by all of the parts or not at all.
func TestALaneSplitIntoPartsNeedsEveryPart(t *testing.T) {
	const lane = "native"
	split := strings.Replace(fixtureWorkflow(), "  native:\n",
		"  native:\n    name: native / ${{ matrix.part }}\n    strategy: {matrix: {part: [checks, tests-1, tests-2]}}\n", 1)
	for name, tc := range map[string]struct {
		conclusions map[string]string
		// expired is a part that passed longer ago than a pass lasts.
		expired string
		want    decision
	}{
		"one is still running":               {map[string]string{"checks": "success", "tests-1": "", "tests-2": "success"}, "", waiting},
		"one is running and one failed":      {map[string]string{"checks": "success", "tests-1": "", "tests-2": "failure"}, "", mustRun},
		"one is running and one was skipped": {map[string]string{"checks": "skipped", "tests-1": "", "tests-2": "success"}, "", mustRun},
		"every part passed":                  {map[string]string{"checks": "success", "tests-1": "success", "tests-2": "success"}, "", reused},
		"one passed too long ago":            {map[string]string{"checks": "success", "tests-1": "success", "tests-2": "success"}, "tests-1", mustRun},
		"one was skipped":                    {map[string]string{"checks": "success", "tests-1": "skipped", "tests-2": "success"}, "", mustRun},
		"one never ran":                      {map[string]string{"checks": "success", "tests-1": "success"}, "", mustRun},
		"one failed":                         {map[string]string{"checks": "success", "tests-1": "failure", "tests-2": "success"}, "", mustRun},
	} {
		t.Run(name, func(t *testing.T) {
			g := newLedger(t)
			g.commit(map[string]*string{workflowFile: &split})
			g.prove("HEAD", 1, func(o *observed) {
				for _, part := range []string{"checks", "tests-1", "tests-2"} {
					conclusion, ran := tc.conclusions[part]
					job := o.job(lane + " / " + part)
					job.Conclusion = conclusion
					switch {
					case !ran:
						id := job.ID
						o.Jobs = slices.DeleteFunc(o.Jobs, func(j apiJob) bool { return j.ID == id })
					case conclusion == "":
						begun(job.Name)(o)
					case part == tc.expired:
						job.StartedAt, job.CompletedAt = job.StartedAt.Add(-passLifetime), job.CompletedAt.Add(-passLifetime)
					}
				}
			})
			want := map[decision][]string{reused: reusable()}
			if tc.want != reused {
				want = map[decision][]string{reused: reusable(lane), tc.want: {lane}}
			}
			g.requireDecisions("HEAD", want)
		})
	}
}

// GitHub reports a job by its name alone, so a result could be credited to a
// lane that did not earn it.
func TestAWorkflowWhereTwoJobsShareALanesNameIsNotJudged(t *testing.T) {
	g := newLedger(t)
	impostor := fixtureWorkflow() + "  impostor:\n    name: race-root-parts / hub\n"
	g.commit(map[string]*string{workflowFile: &impostor})
	if _, err := analyze(g.repo, "HEAD"); err == nil {
		t.Error("the tree was analyzed")
	}
}
