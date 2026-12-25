package gate

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
	"primeradiant.com/evener/gittest"
)

const goneCommit = "1111111111111111111111111111111111111111"

// noJobs has the run end before any job of it began, as one does whose
// workflow GitHub cannot start or that a newer run replaces while it waits.
func noJobs(o *observed) { o.Jobs, o.Run.Conclusion = nil, "startup_failure" }

func (g *ledger) index(run *observed, indexes map[int64][]byte) index {
	g.t.Helper()
	x, err := readIndex(indexes[run.Run.ID])
	if err != nil {
		g.t.Fatal(err)
	}
	return x
}

func (x index) of(run *observed) *observed {
	for i := range x.Runs {
		if x.Runs[i].Run.ID == run.Run.ID {
			return &x.Runs[i]
		}
	}
	return nil
}

func TestARunWithoutJobsSaysNothing(t *testing.T) {
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	stopped := s.prove("HEAD", 1, noJobs)
	s.prove("HEAD", 1, func(o *observed) { o.Run.Status, o.Run.Conclusion, o.Jobs = "pending", "", nil })
	// Its second attempt has no job yet.
	s.prove("HEAD", 1, func(o *observed) { o.Run.Status, o.Run.Conclusion, o.Run.RunAttempt = "queued", "", 2 })
	for range 2 {
		main := s.prove("HEAD", 1)
		result := s.ci(main)
		if got := result.decided(reused); !slices.Equal(got, reusable()) || result.Refused != "" {
			t.Fatalf("refused %q, reused %q", result.Refused, got)
		}
		if result.Judge.NoJobs != 2 || result.Record.NoJobs != 1 || result.Judge.Unread != nil || result.Record.Unread != nil {
			t.Errorf("the judge did without %+v and the record without %+v", result.Judge, result.Record)
		}
		if s.index(main, s.indexes).of(stopped) != nil {
			t.Error("the index holds the run")
		}
	}
}

// What GitHub does not say of one run could be a failure on that run's files,
// and says nothing of any other files. Main's index goes on, says as much, and
// asks again.
func TestWhatIsUnknownOfARunStaysWithItsFiles(t *testing.T) {
	const failing = "static-build"
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	s.prove("HEAD", 1)
	gittest.Run(t, s.repo, "checkout", "-q", "-b", "other")
	s.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
	other := s.prove("other", 1, startedBy("merge_group"), failedJob(failing))
	gittest.Run(t, s.repo, "checkout", "-q", "main")
	run := s.prove("HEAD", 1)
	jobs := s.session(run)
	var same, differ []string
	for lane, holds := range s.analyze("HEAD").holds([]reach.Change{{Path: "mobile-native/src/app.tsx"}}) {
		if id := catalog[lane].ID(); holds && !isNeverReused(id) {
			same = append(same, id)
		} else if !holds && !isNeverReused(id) {
			differ = append(differ, id)
		}
	}
	if len(same) == 0 || !slices.Contains(differ, failing) {
		t.Fatalf("the files are the same for %q and not for %q", same, differ)
	}
	unread := func(o *observed) {
		s.overrides[jobsOf(o)] = map[string]any{"total_count": len(o.Jobs) + 1, "jobs": o.Jobs}
	}
	for name, tc := range map[string]struct {
		spoil        func(o *observed)
		want         map[decision][]string
		unread, gone bool
	}{
		"nothing": {func(*observed) {}, map[decision][]string{reused: reusable()}, false, false},
		"its jobs": {func(o *observed) { s.overrides[jobsOf(o)] = nil },
			map[decision][]string{mustRun: same, reused: differ}, true, false},
		"some of its jobs": {unread, map[decision][]string{mustRun: same, reused: differ}, true, false},
		"its first attempt": {func(o *observed) {
			o.Run.RunAttempt = 2
			for i := range o.Jobs {
				o.Jobs[i].RunAttempt = 2
			}
		}, map[decision][]string{mustRun: same, reused: differ}, true, false},
		"whose jobs they are": {func(o *observed) { o.Jobs[0].RunID++ },
			map[decision][]string{mustRun: same, reused: differ}, true, false},
		"its files": {func(o *observed) { o.Run.HeadSHA = goneCommit },
			map[decision][]string{disputed: {failing}, reused: reusable(failing)}, false, true},
		"its files and its jobs": {func(o *observed) { o.Run.HeadSHA = goneCommit; unread(o) },
			map[decision][]string{mustRun: reusable()}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			before := *other
			other.Jobs = slices.Clone(other.Jobs)
			defer func() { *other, s.overrides = before, map[string]any{} }()
			tc.spoil(other)
			v := jobs.judge()
			for _, d := range []decision{reused, waiting, mustRun, disputed} {
				if got := slices.DeleteFunc(v.decided(d), isNeverReused); !slices.Equal(got, tc.want[d]) {
					t.Errorf("refused %q, %s = %q\nwant %q", v.Refused, d, got, tc.want[d])
				}
			}
			var unread []int64
			var gone []string
			if tc.unread {
				unread = []int64{other.Run.ID}
			}
			if tc.gone {
				gone = []string{goneCommit}
			}
			if !slices.Equal(v.Cost.Unread, unread) || !slices.Equal(v.Cost.Gone, gone) {
				t.Errorf("the judge did without %+v", v.Cost)
			}
			for _, check := range v.Checks {
				if check.Decision == mustRun && check.Cites != nil && (check.Reason != "unread" || check.Cites.Run != other.Run.ID) {
					t.Errorf("%+v", check)
				}
			}

			result, _ := jobs.record()
			known := s.index(run, s.indexes).of(other)
			if known == nil || (known.Unread != "") != tc.unread || !slices.Equal(result.Record.Unread, unread) {
				t.Fatalf("the index holds %+v and the record did without %+v", known, result.Record)
			}
			// The index of this run is now main's latest. GitHub has recovered.
			*other, s.overrides = before, map[string]any{}
			next := s.prove("HEAD", 1)
			defer func() { s.runs = s.runs[:len(s.runs)-1] }()
			s.session(next).record()
			if known := s.index(next, s.indexes).of(other); known == nil || known.Unread != "" || len(known.Jobs) != len(other.Jobs) {
				t.Errorf("the next index holds %+v", known)
			}
			delete(s.indexes, next.Run.ID)
			delete(s.indexes, run.Run.ID)
		})
	}
}

// The commits are fetched together, and one that is gone fails them all.
func TestACommitThatIsGoneKeepsNoOtherBack(t *testing.T) {
	const gone, goneToo = goneCommit, "ffffffffffffffffffffffffffffffffffffffff"
	s := newGithubStub(t)
	commits := []string{gone, goneToo, s.resolve("HEAD")}
	for i := range 4 {
		commits = append(commits, s.commit(map[string]*string{"mobile-native/src/app.tsx": new(fmt.Sprintf("export const a = %d;\n", i))}))
	}
	slices.Sort(commits)
	tip := s.resolve("HEAD")
	fetched, err := openStore(s.session(s.prove("HEAD", 1)).checkout, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	holds, missing, err := fetched.holding(s.analyze("HEAD"), tip, commits)
	if err != nil || len(holds) != 5 || holds[tip] == nil || !slices.Equal(missing, []string{gone, goneToo}) {
		t.Errorf("knows %q, gone %q, %v", slices.Sorted(maps.Keys(holds)), missing, err)
	}
}

// Only GitHub can say that a commit is gone. When it does not answer, or sends
// something else than what was asked for, nothing is known of any.
func TestACommitThatCannotBeFetchedIsNotGone(t *testing.T) {
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	s.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
	jobs := s.session(s.prove("HEAD", 1))
	gittest.Run(t, jobs.checkout, "remote", "set-url", "origin", "file://"+t.TempDir())
	if v := jobs.judge(); v.Refused != githubFailed || v.Cost.Gone != nil {
		t.Errorf("refused %q, gone %q", v.Refused, v.Cost.Gone)
	}
}

// A merge group skips the time budget. That says nothing of the budget, and
// takes nothing from what the run's other jobs say.
func TestAMergeGroupWithoutItsTimeBudgetProvesTheRest(t *testing.T) {
	g := newLedger(t)
	group := g.prove("HEAD", 1, startedBy("merge_group"), func(o *observed) { o.job("timing-budget").Conclusion = "skipped" })
	if said := g.analyze("HEAD").results(group)["timing-budget"]; len(said) != 0 {
		t.Errorf("the skipped job says %+v", said)
	}
	v := g.requireDecisions("HEAD", map[decision][]string{reused: reusable()})
	if i := slices.IndexFunc(v.Checks, func(c checkVerdict) bool { return c.Check == "timing-budget" }); v.Checks[i].Cites != nil {
		t.Errorf("the time budget cites %+v", v.Checks[i].Cites)
	}
}

// A check that the workflow leaves out of merge groups keeps none waiting.
func TestTheVerdictHasNoCheckThatTheRunSkips(t *testing.T) {
	s := newGithubStub(t)
	s.commit(map[string]*string{workflowFile: new(strings.Replace(fixtureWorkflow(), "  timing-budget:\n", "  timing-budget:\n    if: "+outsideMergeGroups+"\n", 1))})
	s.ci(s.prove("HEAD", 1))
	for event, want := range map[string]bool{"push": true, "merge_group": false} {
		v := s.session(s.prove("HEAD", 1, startedBy(event))).judge()
		if got := slices.Contains(v.decided(mustRun), "timing-budget"); v.Refused != "" || got != want {
			t.Errorf("in a run started by %s the time budget must run: %t; refused %q", event, got, v.Refused)
		}
	}
}

func TestAPassOnFilesNobodyCanTellIsNoPass(t *testing.T) {
	g := newLedger(t)
	runs := []observed{*g.prove("HEAD", 1), *g.prove("HEAD", 1, begun("native"))}
	v := verdict{Checks: g.analyze("HEAD").judge(runs, nil, g.now)}
	if len(v.decided(mustRun)) != len(catalog) {
		t.Errorf("reused %q, waits for %q", v.decided(reused), v.decided(waiting))
	}
}

// A run can be started again after GitHub listed it and before it lists the
// jobs. The index then holds the attempt that had ended.
func TestTheIndexHoldsTheAttemptThatHadEnded(t *testing.T) {
	s := newGithubStub(t)
	proof := s.prove("HEAD", 1)
	again := *proof.job("native")
	again.ID, again.RunAttempt, again.Status, again.Conclusion = again.ID+500, 2, "in_progress", ""
	s.overrides[jobsOf(proof)] = map[string]any{"total_count": len(proof.Jobs) + 1, "jobs": append(slices.Clone(proof.Jobs), again)}
	run := s.prove("HEAD", 1)
	s.session(run).record()
	if known := s.index(run, s.indexes).of(proof); known == nil || len(known.Jobs) != len(proof.Jobs) {
		t.Errorf("the index holds %+v", known)
	}
}

// An index holds nothing that GitHub would not say again, so an earlier one
// does as well. What main's tree looks like is still told by the later run.
func TestAnIndexThatCannotBeReadIsPassedOverForAnEarlierOne(t *testing.T) {
	s := newGithubStub(t)
	first := s.prove("HEAD", 1)
	s.ci(first)
	last := s.prove("HEAD", 1)
	s.ci(last)
	archive := fmt.Sprintf("actions/artifacts/%d/zip", last.Run.ID)
	jobs, indexes := s.session(s.prove("HEAD", 1)), maps.Clone(s.indexes)
	for name, spoil := range map[string]func(){
		"not JSON": func() { s.indexes[last.Run.ID] = []byte("{") },
		"of another version": func() {
			s.indexes[last.Run.ID] = bytes.Replace(s.indexes[last.Run.ID], []byte(`"format":1`), []byte(`"format":2`), 1)
		},
		"no archive":      func() { s.overrides[archive] = []byte("PK") },
		"two files":       func() { s.overrides[archive] = zipped(t, s.indexes[last.Run.ID], nil) },
		"not handed over": func() { s.overrides[archive] = nil },
		"not listed": func() {
			s.overrides[fmt.Sprintf("actions/runs/%d/artifacts?name=%s", last.Run.ID, indexArtifact)] = nil
		},
	} {
		spoil()
		if v := jobs.judge(); !slices.Equal(v.decided(reused), reusable()) || v.Cost.IndexesUnread != 1 {
			t.Errorf("when the index is %s: refused %q, reused %q, passed over %d", name, v.Refused, v.decided(reused), v.Cost.IndexesUnread)
		}
		s.indexes, s.overrides = maps.Clone(indexes), map[string]any{}
	}

	old := s.session(s.prove("HEAD", 1))
	s.commit(map[string]*string{"scripts/gate/new.sh": new("true\n")})
	changed := s.prove("HEAD", 1)
	s.indexes[changed.Run.ID] = []byte("{")
	if v := old.judge(); v.Refused != machineryDiffers {
		t.Errorf("a tree with the scripts main had before: refused %q, reused %q", v.Refused, v.decided(reused))
	}
}

// Whatever keeps main's run from setting its own verdict beside its results,
// the runs after it still need the index.
func TestMainLeavesAnIndexWhateverBecomesOfItsRecord(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	gittest.Run(t, s.repo, "branch", "-M", "main")
	proof := s.prove("HEAD", 1)
	pull := s.pull(1, "main", func(merge, _ string, _ func(time.Time, ...string) string) string { return merge }, failedJob(lane))
	unreadable := strings.Replace(fixtureWorkflow(), "  native:\n", "  native:\n    name: api-package\n", 1)
	for name, spoil := range map[string]func(jobs session){
		"the verdict is cut short": func(jobs session) {
			if err := os.WriteFile(filepath.Join(jobs.files, "verdict"), []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"its jobs are not listed": func(jobs session) { s.overrides[jobsOf(jobs.run)] = nil },
		"its tree breaks the rules": func(jobs session) {
			if err := os.WriteFile(filepath.Join(jobs.checkout, filepath.FromSlash(workflowFile)), []byte(unreadable), 0o644); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, jobs.checkout, "commit", "-q", "-a", "-m", "break")
		},
		"the merge refs cannot be read": func(jobs session) {
			gittest.Run(t, jobs.checkout, "remote", "set-url", "origin", "file://"+t.TempDir())
		},
	} {
		run := s.prove("HEAD", 1)
		jobs := s.session(run)
		spoil(jobs)
		jobs.try("record")
		s.overrides = map[string]any{}
		data, err := os.ReadFile(filepath.Join(jobs.files, "index"))
		if err != nil {
			t.Errorf("when %s: %v", name, err)
			continue
		}
		if x, err := readIndex(data); err != nil || x.of(proof) == nil || x.of(pull) == nil {
			t.Errorf("when %s: %v, the index holds %+v", name, err, x)
		}
	}
}

// GitHub lists no more than a thousand runs for one question, however many it
// counts.
func TestABusyWeekIsListedWhole(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	oldest := s.prove("HEAD", 1, startedBy("merge_group"), failedJob(lane), func(o *observed) {
		o.Run.CreatedAt = s.now.Add(-passLifetime + time.Hour)
	})
	jobs := s.session(s.prove("HEAD", 1))
	for i := range 1100 {
		fork := *oldest
		fork.Jobs, fork.Run.ID, fork.Run.HeadBranch, fork.Run.HeadRepository.ID = nil, int64(1000+i), "topic", 8
		fork.Run.CreatedAt = s.now.Add(-time.Duration(i) * passLifetime / 1100)
		s.runs = append(s.runs, &fork)
	}
	v := jobs.judge()
	if got := v.decided(disputed); !slices.Equal(got, []string{lane}) {
		t.Errorf("refused %q, disputed %q for run %d", v.Refused, got, oldest.Run.ID)
	}
}

// A pull request's run that failed on files that are gone, or whose jobs GitHub
// does not list, may contradict a reuse.
func TestAPullRequestsRunNobodyCanReadIsListedAsUnknown(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	gittest.Run(t, s.repo, "branch", "-M", "main")
	still := func(merge, _ string, _ func(time.Time, ...string) string) string { return merge }
	gone := s.pull(1, "main", still, failedJob(lane))
	known := s.pull(2, "main", still, failedJob(lane))
	unread := s.pull(3, "main", still, failedJob(lane))
	s.overrides[jobsOf(unread)] = nil
	main := s.prove("HEAD", 1)
	s.ci(main)
	s.indexes[main.Run.ID] = bytes.ReplaceAll(s.indexes[main.Run.ID], []byte(gone.Commit), []byte(goneCommit))

	result := s.ci(s.prove("HEAD", 1))
	if got := result.decided(reused); !slices.Equal(got, reusable()) || result.PullRequests != "" {
		t.Fatalf("reused %q, pull requests %q", got, result.PullRequests)
	}
	for _, c := range result.Checks {
		if c.Decision != reused {
			continue
		}
		contradicted, unknown := []int64(nil), []int64{unread.Run.ID}
		if c.Check == lane {
			contradicted, unknown = []int64{known.Run.ID}, []int64{unread.Run.ID, gone.Run.ID}
		}
		if !slices.Equal(c.Contradicted, contradicted) || !slices.Equal(c.Unknown, unknown) {
			t.Errorf("%s is contradicted by %d, want %d; unknown %d, want %d", c.Check, c.Contradicted, contradicted, c.Unknown, unknown)
		}
	}
	if got := result.Record.Gone; !slices.Equal(got, []string{goneCommit}) {
		t.Errorf("gone %q", got)
	}
}
