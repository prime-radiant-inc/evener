package gate

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
	"primeradiant.com/evener/gittest"
)

// ghStub stands in for gh: "gh api [--paginate] PATH" prints the file the test
// keeps for PATH and logs PATH. The runs created in a period it takes from a
// file of them all, no more than a thousand, as GitHub does. It fails for a
// PATH there is no file for, with the message the test gives it.
const ghStub = `#!/bin/sh
for path; do :; done
echo "$path" >> "$GH_STUB_DIR/log"
file="$GH_STUB_DIR/answers/$(printf %s "$path" | sed 's/created=[^&]*/created/' | tr '/?&=' '____')"
period=${path#*created=}
if [ "$period" != "$path" ] && [ ! -e "$file" ] && [ -e "$GH_STUB_DIR/answers/runs" ]; then
	period=${period%%&*}
	exec awk -F '\t' -v from="${period%..*}" -v to="${period#*..}" -v page="${path##*page=}" '
		$1 >= from && $1 <= to && ++n > (page - 1) * 100 && n <= page * 100 && n <= 1000 { runs = runs (runs == "" ? "" : ",") $2 }
		END { print "{\"total_count\":" n + 0 ",\"workflow_runs\":[" runs "]}" }
	' "$GH_STUB_DIR/answers/runs"
fi
[ -e "$file" ] || cat "$GH_STUB_DIR/failure" >&2
cat "$file"
`

// githubStub is a GitHub that hosts the ledger's repository and knows its runs.
type githubStub struct {
	*ledger
	dir string
	// overrides are answers a test gives in place of the true ones; nil is a
	// failure.
	overrides map[string]any
	// indexes hold the index each run left, by run.
	indexes map[int64][]byte
}

func newGithubStub(t *testing.T) *githubStub {
	t.Helper()
	s := &githubStub{ledger: newLedger(t), dir: t.TempDir(), overrides: map[string]any{}, indexes: map[int64][]byte{}}
	s.now = time.Now().UTC().Truncate(time.Second)
	for _, setting := range []string{"uploadpack.allowAnySHA1InWant", "uploadpack.allowFilter"} {
		gittest.Run(t, s.repo, "config", setting, "true")
	}
	s.failWith(notFound)
	if err := os.WriteFile(filepath.Join(s.dir, "gh"), []byte(ghStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", s.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_STUB_DIR", s.dir)
	t.Setenv("GITHUB_REPOSITORY", ownRepository)
	return s
}

func (s *githubStub) failWith(message string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, "failure"), []byte(message+"\n"), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

// zipped is an archive that holds each of the contents in a file of its own.
func zipped(t *testing.T, contents ...[]byte) []byte {
	t.Helper()
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	for i, content := range contents {
		file, err := w.Create(fmt.Sprintf("%d.json", i))
		if err == nil {
			_, err = file.Write(content)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

const (
	notFound      = "HTTP 404: Not Found"
	latestOnMain  = "actions/workflows/ci.yml/runs?branch=main&event=push&status=completed&per_page=20"
	firstRunsPage = "actions/workflows/ci.yml/runs?created&per_page=100&page=1"
	rateLimit     = "rate_limit"
)

func comparedToMain(o *observed) string {
	return "compare/" + o.Run.HeadSHA + "...refs/heads/main?per_page=1"
}

func jobsOf(o *observed) string {
	return fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100", o.Run.ID)
}

// answers says what GitHub answers now. Its lists begin with the newest run.
func (s *githubStub) answers() {
	s.t.Helper()
	answers := map[string]any{rateLimit: map[string]any{"resources": map[string]any{"core": quota{Limit: 15000, Remaining: 14000}}}}
	var runs, onMain []apiRun
	for _, o := range slices.Backward(s.runs) {
		runs = append(runs, o.Run)
		if o.Run.HeadBranch == "main" && o.Run.Status == "completed" && len(onMain) < 20 {
			onMain = append(onMain, o.Run)
		}
		answers[fmt.Sprintf("actions/runs/%d", o.Run.ID)] = o.Run
		answers[comparedToMain(o)] = map[string]string{"status": "ahead"}
		answers[jobsOf(o)] = map[string]any{"total_count": len(o.Jobs), "jobs": o.Jobs}
		artifacts := []map[string]any{}
		if index, ok := s.indexes[o.Run.ID]; ok {
			artifacts = append(artifacts, map[string]any{"id": o.Run.ID, "expired": false})
			answers[fmt.Sprintf("actions/artifacts/%d/zip", o.Run.ID)] = zipped(s.t, index)
		}
		answers[fmt.Sprintf("actions/runs/%d/artifacts?name=%s", o.Run.ID, indexArtifact)] = map[string]any{"artifacts": artifacts}
	}
	answers[latestOnMain] = map[string]any{"workflow_runs": onMain}
	var listed bytes.Buffer
	for _, run := range runs {
		line, err := json.Marshal(run)
		if err != nil {
			s.t.Fatal(err)
		}
		fmt.Fprintf(&listed, "%s\t%s\n", run.CreatedAt.Format(time.RFC3339), line)
	}
	files := map[string][]byte{"runs": listed.Bytes()}
	maps.Copy(answers, s.overrides)
	for path, value := range answers {
		if value == nil {
			continue
		}
		data, isBytes := value.([]byte)
		if !isBytes {
			var err error
			if data, err = json.Marshal(value); err != nil {
				s.t.Fatal(err)
			}
		}
		if path != rateLimit {
			path = "repos/" + ownRepository + "/" + path
		}
		files[strings.NewReplacer("/", "_", "?", "_", "&", "_", "=", "_").Replace(path)] = data
	}
	if spoiled, ok := s.overrides[firstRunsPage]; ok && spoiled == nil {
		delete(files, "runs")
	}
	dir := filepath.Join(s.dir, "answers")
	if err := errors.Join(os.RemoveAll(dir), os.Mkdir(dir, 0o755)); err != nil {
		s.t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			s.t.Fatal(err)
		}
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

// session is one run's jobs of the shadow gate: a checkout as actions/checkout
// makes it, with nothing but the run's commit and a branch that leads to it, and
// what judge hands on.
type session struct {
	*githubStub
	run      *observed
	checkout string
	files    string
}

func (s *githubStub) session(run *observed) session {
	s.t.Helper()
	checkout := s.t.TempDir()
	gittest.Run(s.t, checkout, "init", "-q")
	gittest.Run(s.t, checkout, "remote", "add", "origin", "file://"+s.repo)
	gittest.Run(s.t, checkout, "fetch", "-q", "--no-tags", "--depth=1", "origin", "+"+run.Commit+":refs/remotes/origin/main")
	gittest.Run(s.t, checkout, "checkout", "-q", "-B", "main", "refs/remotes/origin/main")
	return session{s, run, checkout, s.t.TempDir()}
}

func (s session) command(name string) string {
	s.t.Helper()
	code, stdout, stderr := s.try(name)
	if code != 0 {
		s.t.Fatalf("%s: exit %d\n%s", name, code, stderr)
	}
	return stdout
}

// try runs a command that may fail.
func (s session) try(name string) (code int, stdout, stderr string) {
	s.t.Helper()
	s.answers()
	s.t.Setenv("GITHUB_RUN_ID", strconv.FormatInt(s.run.Run.ID, 10))
	var out, problem strings.Builder
	code = Run([]string{name, "--repo", s.checkout, "--verdict", filepath.Join(s.files, "verdict"), "--index", filepath.Join(s.files, "index")}, &out, &problem)
	return code, out.String(), problem.String()
}

// judge runs the judge job while the run's other jobs run.
func (s session) judge() verdict {
	s.t.Helper()
	ends := *s.run
	s.run.Run.Status, s.run.Run.Conclusion = "in_progress", ""
	s.run.Jobs = slices.Clone(s.run.Jobs)
	for i := range s.run.Jobs {
		if s.run.Jobs[i].RunAttempt == s.run.Run.RunAttempt {
			s.run.Jobs[i].Status, s.run.Jobs[i].Conclusion, s.run.Jobs[i].CompletedAt = "in_progress", "", time.Time{}
		}
	}
	s.command("judge")
	*s.run = ends
	data, err := os.ReadFile(filepath.Join(s.files, "verdict"))
	if err != nil {
		s.t.Fatal(err)
	}
	var v verdict
	if err := json.Unmarshal(data, &v); err != nil {
		s.t.Fatal(err)
	}
	return v
}

// record runs the record job after the others, and keeps the index it leaves.
func (s session) record() (shadow, string) {
	s.t.Helper()
	ends := s.run.Run
	s.run.Run.Status, s.run.Run.Conclusion = "in_progress", ""
	report := s.command("record")
	s.run.Run = ends
	if data, err := os.ReadFile(filepath.Join(s.files, "index")); err == nil {
		s.indexes[s.run.Run.ID] = data
	}
	_, line, found := strings.Cut(report, "\n"+linePrefix)
	if !found {
		s.t.Fatalf("no record in %q", report)
	}
	var result shadow
	if err := json.Unmarshal([]byte(line), &result); err != nil {
		s.t.Fatal(err)
	}
	return result, report
}

// ci is a whole run of the shadow gate.
func (s *githubStub) ci(run *observed) shadow {
	s.t.Helper()
	jobs := s.session(run)
	jobs.judge()
	result, _ := jobs.record()
	return result
}

func (s shadow) checks(is func(shadowCheck) bool) []string {
	var ids []string
	for _, c := range s.Checks {
		if is(c) && !isNeverReused(c.Check) {
			ids = append(ids, c.Check)
		}
	}
	return ids
}

func (s shadow) decided(d decision) []string {
	return s.checks(func(c shadowCheck) bool { return c.Decision == d })
}

func (s shadow) missed() []string { return s.checks(func(c shadowCheck) bool { return c.Missed }) }

func onBranch(branch string) func(*observed) {
	return func(o *observed) { o.Run.HeadBranch = branch }
}

// A check that several jobs share took as long as all of them.
func TestTheRecordCountsTheSecondsOfEveryPart(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	split := strings.Replace(fixtureWorkflow(), "  native:\n",
		"  native:\n    name: native / ${{ matrix.part }}\n    strategy: {matrix: {part: [checks, tests-1, tests-2]}}\n", 1)
	s.commit(map[string]*string{workflowFile: &split})
	result := s.ci(s.prove("HEAD", 1))
	for _, c := range result.Checks {
		if want := map[bool]int64{true: 180, false: 60}[c.Check == lane]; c.Seconds != want {
			t.Errorf("%s took %d s, want %d", c.Check, c.Seconds, want)
		}
	}
}

// The first run on main leaves an index, a run on the same tree finds every
// check passed there, and one that then fails is what the gate would have
// missed.
func TestTheShadowGateSetsEachDecisionBesideTheResult(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	first := s.prove("HEAD", 1)
	if result := s.ci(first); result.Refused != noIndex || !result.Judged || len(result.missed()) != 0 {
		t.Errorf("the first run's record is %+v", result)
	}

	second := s.prove("HEAD", 1)
	result := s.ci(second)
	if got := result.decided(reused); !slices.Equal(got, reusable()) || result.Refused != "" || result.missed() != nil {
		t.Errorf("refused %q, reused %q, missed %q", result.Refused, got, result.missed())
	}
	for _, c := range result.Checks {
		if !isNeverReused(c.Check) && (c.Outcome != passed || c.Seconds != 60 || c.Cites == nil || c.Cites.Run != first.Run.ID) {
			t.Errorf("%+v", c)
		}
	}

	jobs := s.session(s.prove("HEAD", 1, startedBy("merge_group"), failedJob(lane)))
	jobs.judge()
	result, report := jobs.record()
	if got := result.missed(); !slices.Equal(got, []string{lane}) {
		t.Errorf("missed %q, want %s", got, lane)
	}
	if !strings.Contains(report, "\n::warning ") {
		t.Error("the run carries no warning")
	}

	result = s.ci(s.prove("HEAD", 1))
	if got := result.decided(disputed); !slices.Equal(got, []string{lane}) || result.missed() != nil {
		t.Errorf("disputed %q, missed %q", got, result.missed())
	}
	if result.Judge.Requests == 0 || result.Judge.Quota.Limit != 15000 || result.Record.Requests == 0 {
		t.Errorf("the jobs cost %+v and %+v", result.Judge, result.Record)
	}
}

// What GitHub will not say no verdict guesses: every check runs, and the
// record says why.
func TestWithoutEveryAnswerEveryCheckRuns(t *testing.T) {
	const more = `{"total_count":101,"workflow_runs":[]}`
	s := newGithubStub(t)
	main := s.prove("HEAD", 1)
	s.ci(main)
	proof := s.prove("HEAD", 1, onBranch("other"))
	own := s.prove("HEAD", 1)
	run, indexes := s.session(own), s.indexes
	for name, tc := range map[string]struct {
		spoil func(s *githubStub, main, proof, own *observed)
		want  string
	}{
		"main left no index":    {func(s *githubStub, main, _, _ *observed) { delete(s.indexes, main.Run.ID) }, noIndex},
		"the index is not JSON": {func(s *githubStub, main, _, _ *observed) { s.indexes[main.Run.ID] = []byte("{") }, indexDamaged},
		"the index is of another version": {func(s *githubStub, main, _, _ *observed) {
			s.indexes[main.Run.ID] = bytes.Replace(s.indexes[main.Run.ID], []byte(`"format":1`), []byte(`"format":2`), 1)
		}, indexDamaged},
		"the index is no archive": {func(s *githubStub, main, _, _ *observed) {
			s.overrides[fmt.Sprintf("actions/artifacts/%d/zip", main.Run.ID)] = []byte("PK")
		}, indexDamaged},
		"the index is two files": {func(s *githubStub, main, _, _ *observed) {
			s.overrides[fmt.Sprintf("actions/artifacts/%d/zip", main.Run.ID)] = zipped(s.t, s.indexes[main.Run.ID], nil)
		}, indexDamaged},
		"the runs cannot be read":      {func(s *githubStub, _, _, _ *observed) { s.overrides[firstRunsPage] = nil }, githubFailed},
		"the answer is no JSON":        {func(s *githubStub, _, _, _ *observed) { s.overrides[firstRunsPage] = []byte("<html>") }, githubFailed},
		"GitHub does not say the rate": {func(s *githubStub, _, _, _ *observed) { s.overrides[rateLimit] = []byte("{}") }, githubFailed},
		"GitHub limits the rate": {func(s *githubStub, _, proof, _ *observed) {
			s.failWith("gh: API rate limit exceeded for installation ID 1. (HTTP 403)")
			s.overrides[jobsOf(proof)] = nil
		}, rateLimited},
		"little is left to ask": {func(s *githubStub, _, _, _ *observed) {
			s.overrides[rateLimit] = map[string]any{"resources": map[string]any{"core": quota{Limit: 15000, Remaining: 2999}}}
		}, quotaLow},
		"the list of runs is short": {func(s *githubStub, _, _, _ *observed) {
			s.overrides[firstRunsPage] = []byte(more)
			s.overrides[strings.TrimSuffix(firstRunsPage, "1")+"2"] = []byte(more)
		}, listShort},
		"main's commit is gone": {func(_ *githubStub, main, _, _ *observed) { main.Run.HeadSHA = goneCommit }, commitsMissing},
		"the clock is behind": {func(s *githubStub, _, _, own *observed) {
			own.Run.RunStartedAt = s.now.Add(time.Hour)
		}, clockDiffers},
	} {
		t.Run(name, func(t *testing.T) {
			before := []observed{*main, *proof, *own}
			s.indexes = maps.Clone(indexes)
			tc.spoil(s, main, proof, own)
			if v := run.judge(); v.Refused != tc.want || v.Checks != nil {
				t.Errorf("refused %q, want %q; checks %+v", v.Refused, tc.want, v.Checks)
			}
			*main, *proof, *own, s.indexes, s.overrides = before[0], before[1], before[2], indexes, map[string]any{}
			s.failWith(notFound)
		})
	}
	if v := run.judge(); !slices.Equal(v.decided(reused), reusable()) {
		t.Errorf("with every answer, only %q would be reused", v.decided(reused))
	}
}

// An index nobody can read is no use to keep, so main writes one afresh. One
// that GitHub does not hand over now may hold failures that nothing else does.
func TestMainReplacesAnIndexOnlyWhenItIsDamaged(t *testing.T) {
	s := newGithubStub(t)
	main := s.prove("HEAD", 1)
	s.ci(main)
	run := s.prove("HEAD", 1)
	jobs := s.session(run)
	s.overrides[fmt.Sprintf("actions/artifacts/%d/zip", main.Run.ID)] = nil
	if result, _ := jobs.record(); result.PullRequests != githubFailed || result.Judged || s.indexes[run.Run.ID] != nil {
		t.Errorf("wrote %q after %q", s.indexes[run.Run.ID], result.PullRequests)
	}
	s.overrides[fmt.Sprintf("actions/artifacts/%d/zip", main.Run.ID)] = []byte("PK")
	if result, _ := jobs.record(); result.PullRequests != indexDamaged || s.indexes[run.Run.ID] == nil {
		t.Errorf("wrote %q after %q", s.indexes[run.Run.ID], result.PullRequests)
	}

	// The last index is damaged, and the one before it may still be handed over.
	s.indexes[run.Run.ID] = []byte("{")
	s.overrides[fmt.Sprintf("actions/artifacts/%d/zip", main.Run.ID)] = nil
	next := s.prove("HEAD", 1)
	if result, _ := s.session(next).record(); result.PullRequests != githubFailed || s.indexes[next.Run.ID] != nil {
		t.Errorf("wrote %q after %q", s.indexes[next.Run.ID], result.PullRequests)
	}
}

// Whatever decides which checks run, and how, could make any of them pass. A
// tree that has it otherwise than main has reuses nothing, not even a pass on
// that very tree.
func TestATreeWithItsOwnMachineryReusesNothing(t *testing.T) {
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	for _, edit := range []map[string]*string{{"scripts/gate/new.sh": new("true\n")}, {"scripts/gate/run.sh": nil}} {
		s.commit(edit)
		s.prove("HEAD", 1, onBranch("other"))
		if v := s.session(s.prove("HEAD", 1, onBranch("other"))).judge(); v.Refused != machineryDiffers {
			t.Errorf("refused %q", v.Refused)
		}
	}
	// Once main has it, it is like any other tree.
	s.ci(s.prove("HEAD", 1))
	if got := s.session(s.prove("HEAD", 1)).judge().decided(reused); !slices.Equal(got, reusable()) {
		t.Errorf("reused %q", got)
	}
	for file, want := range map[string]bool{
		workflowFile: true, ".github/workflows/new.yml": true, ".github/actions/setup/action.yml": true, "Makefile": true, "make/testing.mk": true,
		"scripts/gate/run.sh": true, "cmd/evener-gate/lanes.go": true, "cmd/evener-cilanes/lanes.go": true,
		"go.mod": false, "cmd/evener-dev/bin/main.go": false, "cmd/evener-gateway/main.go": false, "docs/scripts/run.sh": false,
	} {
		if isMachinery(reach.Change{Path: file}) != want {
			t.Errorf("%s decides which checks run: want %t", file, want)
		}
	}
}

// strangers are runs whose word counts for nothing. A fork's run has whatever
// branch and code the fork gives it.
var strangers = map[string]func(*observed){
	"of a fork's main":  func(o *observed) { o.Run.HeadRepository.ID = 8 },
	"of a deleted fork": func(o *observed) { o.Run.HeadRepository = apiRepository{} },
	"of another repository": func(o *observed) {
		o.Run.Repository = apiRepository{ID: 9, FullName: "owner/other"}
		o.Run.HeadRepository = o.Run.Repository
	},
	"of another workflow":  func(o *observed) { o.Run.Path = ".github/workflows/other.yml" },
	"of a pull request":    startedBy("pull_request"),
	"of the fork's action": startedBy("pull_request_target"),
	"of a schedule":        startedBy("schedule"),
}

func TestOnlyMainsOwnRunLeavesAnIndex(t *testing.T) {
	kinds := maps.Clone(strangers)
	kinds["of a merge group"] = startedBy("merge_group")
	kinds["started by hand"] = startedBy("workflow_dispatch")
	s := newGithubStub(t)
	main := s.prove("HEAD", 1)
	s.ci(main)
	run := s.session(s.prove("HEAD", 1))
	own := *main
	for name, stranger := range kinds {
		stranger(main)
		if v := run.judge(); v.Refused != noIndex {
			t.Errorf("the index of a run %s: refused %q, reused %q", name, v.Refused, v.decided(reused))
		}
		*main = own
	}

	// GitHub calls a run by a tag's name as it does by a branch's.
	for status, want := range map[string]string{"identical": "", "ahead": "", "behind": noIndex, "diverged": noIndex, "": githubFailed} {
		s.overrides[comparedToMain(main)] = map[string]string{"status": status}
		if v := run.judge(); v.Refused != want {
			t.Errorf("main is %s of the commit of a push to a branch or tag called main: refused %q, want %q", status, v.Refused, want)
		}
	}
	s.overrides[comparedToMain(main)] = nil
	if v := run.judge(); v.Refused != githubFailed {
		t.Errorf("GitHub does not say whether the commit is on main: refused %q", v.Refused)
	}
}

func TestOnlyTheRepositorysOwnRunsProve(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	s.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
	proof := s.prove("HEAD", 1)
	run := s.session(s.prove("HEAD", 1))
	own := *proof
	for name, stranger := range strangers {
		stranger(proof)
		if v := run.judge(); v.Refused != "" || !slices.Contains(v.decided(mustRun), lane) {
			t.Errorf("a run %s: refused %q, would run only %q", name, v.Refused, v.decided(mustRun))
		}
		*proof = own
	}
	if v := run.judge(); !slices.Contains(v.decided(reused), lane) {
		t.Errorf("only %q would be reused", v.decided(reused))
	}
}

// A newer push cancels a pull request's run, and a merge group's run goes when
// the group does. What had failed by then is known all the same, from the run
// itself and, later, from the index.
func TestAFailureInACancelledRunIsNotForgotten(t *testing.T) {
	const lane = "native"
	for name, fails := range map[string]func(*observed){
		"with its job":                          failedJob(lane),
		"in a step, and then its job was ended": cancelledAfter(lane, "failure"),
	} {
		t.Run(name, func(t *testing.T) {
			s := newGithubStub(t)
			s.ci(s.prove("HEAD", 1))
			cancelled := s.prove("HEAD", 1, startedBy("merge_group"), fails, func(o *observed) {
				o.Run.Conclusion = "cancelled"
			})
			for range 2 {
				result := s.ci(s.prove("HEAD", 1))
				if got := result.decided(disputed); !slices.Equal(got, []string{lane}) || result.Checks[2].Cites.Run != cancelled.Run.ID {
					t.Errorf("disputed %q", got)
				}
			}
			if asked := s.asked(fmt.Sprintf("/runs/%d/jobs", cancelled.Run.ID)); asked != 2 {
				t.Errorf("asked for its jobs %d times: a judge and the next index need them once each", asked)
			}
		})
	}
}

// Running every job again leaves the first attempt's failure in the run, and
// the second attempt's judge has to see it. The first failure is not a miss of
// the second verdict.
func TestRunningEveryJobAgainDoesNotHideTheFailure(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	run := s.prove("HEAD", 2, failedAtFirst(lane))
	result := s.ci(run)
	if got := result.decided(disputed); !slices.Equal(got, []string{lane}) || result.VerdictAttempt != 2 {
		t.Errorf("disputed %q by the verdict of attempt %d", got, result.VerdictAttempt)
	}
	if failures := result.checks(func(c shadowCheck) bool { return c.Outcome != passed }); failures != nil || result.missed() != nil {
		t.Errorf("in the second attempt %q did not pass, and the gate missed %q", failures, result.missed())
	}
	// Nor do the passes of its own first attempt spare it anything.
	if slices.ContainsFunc(result.Checks, func(c shadowCheck) bool { return c.Cites != nil && c.Cites.Run == run.Run.ID && c.Check != lane }) {
		t.Errorf("the run is judged by itself: %+v", result.Checks)
	}
}

// A run may be started again when it is too old to be listed and the index
// holds its first attempt.
func TestARunTheIndexHoldsIsNotJudgedByItself(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	run := s.prove("HEAD", 2, failedAtFirst(lane), func(o *observed) { o.Run.CreatedAt = s.now.Add(-passLifetime - time.Hour) })
	first := *run
	first.Run.RunAttempt, first.Jobs = 1, slices.Clone(run.Jobs[1:])
	for i := range first.Jobs {
		first.Jobs[i].RunAttempt = 1
	}
	first.job(lane).Conclusion = "failure"
	main := s.prove("HEAD", 1, noJobs)
	s.leave(main, &first)
	if v := s.session(run).judge(); v.Refused != "" || v.decided(reused) != nil || v.decided(disputed) != nil {
		t.Errorf("refused %q, reused %q, disputed %q", v.Refused, v.decided(reused), v.decided(disputed))
	}
}

// Running the failed jobs again runs record again and judge not, so the
// verdict stands beside both attempts.
func TestAFailureStaysMissedWhenItsJobPassesAgain(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	run := s.prove("HEAD", 1, failedJob(lane))
	jobs := s.session(run)
	jobs.judge()
	first, _ := jobs.record()
	again := *run.job(lane)
	again.ID, again.RunAttempt, again.Conclusion = again.ID+500, 2, "success"
	run.Jobs, run.Run.RunAttempt = append(run.Jobs, again), 2
	second, _ := jobs.record()
	for _, result := range []shadow{first, second} {
		if got := result.missed(); !slices.Equal(got, []string{lane}) || result.VerdictAttempt != 1 {
			t.Errorf("missed %q by the verdict of attempt %d", got, result.VerdictAttempt)
		}
	}
}

// A run in flight is waited for. How its job ends says whether the gate would
// have let the check through, and until it has, nobody can say.
func TestTheShadowGateFollowsTheJobItWouldWaitFor(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	s.ci(s.prove("HEAD", 1))
	s.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
	ahead := s.prove("HEAD", 1, begun(lane))
	jobs := s.session(s.prove("HEAD", 1, failedJob(lane)))
	if got := jobs.judge().decided(waiting); !slices.Equal(got, []string{lane}) {
		t.Fatalf("waits for %q", got)
	}
	for ends, want := range map[string]struct{ missed, unresolved []string }{
		"":          {nil, []string{lane}},
		"success":   {[]string{lane}, nil},
		"failure":   {nil, nil},
		"cancelled": {nil, nil},
		"unread":    {nil, []string{lane}},
	} {
		if job := ahead.job(lane); ends == "unread" {
			s.overrides[jobsOf(ahead)] = nil
		} else if ends != "" {
			job.Status, job.Conclusion, job.CompletedAt = "completed", ends, job.StartedAt.Add(time.Minute)
			ahead.Run.Status, ahead.Run.Conclusion = "completed", ends
		} else {
			begun(lane)(ahead)
		}
		result, _ := jobs.record()
		unresolved := result.checks(func(c shadowCheck) bool { return c.Unresolved })
		if got := result.missed(); !slices.Equal(got, want.missed) || !slices.Equal(unresolved, want.unresolved) {
			t.Errorf("after %q: missed %q, want %q; unresolved %q, want %q", ends, got, want.missed, unresolved, want.unresolved)
		}
		s.overrides = map[string]any{}
	}
}

// pull adds a pull request's run on the merge into main of a commit with the
// files of another. mergeRef says where the request's merge ref leads now, given
// that merge and a way to commit the same files on other parents.
func (s *githubStub) pull(number int, files string, mergeRef func(merge, head string, commit func(at time.Time, parents ...string) string) string, changes ...func(*observed)) *observed {
	s.t.Helper()
	commit := func(at time.Time, parents ...string) string {
		s.t.Setenv("GIT_COMMITTER_DATE", at.Format(time.RFC3339))
		args := []string{"commit-tree", "-m", fmt.Sprintf("request %d", number), files + "^{tree}"}
		for _, parent := range parents {
			args = append(args, "-p", parent)
		}
		return strings.TrimSpace(gittest.Run(s.t, s.repo, args...))
	}
	before := s.now.Add(-2 * time.Hour)
	head := commit(before, "main")
	merge := commit(before, "main", head)
	o := s.prove(merge, 1, append([]func(*observed){startedBy("pull_request"), onBranch("topic")}, changes...)...)
	o.Run.HeadSHA = head
	o.Run.PullRequests = []apiPullRequest{{Number: number}}
	gittest.Run(s.t, s.repo, "update-ref", fmt.Sprintf("refs/pull/%d/merge", number), mergeRef(merge, head, commit))
	return o
}

// A pull request's run tested a merge that GitHub does not name, so it proves
// nothing. A check that failed there on files it would be reused for is noted
// all the same, and so is one that failed on files nobody can tell.
func TestAPullRequestsFailureThatContradictsAReuseIsNoted(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	gittest.Run(t, s.repo, "branch", "-M", "main")
	s.ci(s.prove("HEAD", 1))
	type commits = func(at time.Time, parents ...string) string
	still := func(merge, _ string, _ commits) string { return merge }
	// main moved on, and GitHub merged the request into it anew.
	mergedAnew := func(_, head string, commit commits) string { return commit(s.now, "main", head) }
	pushedTo := func(_, head string, commit commits) string {
		return commit(s.now.Add(-2*time.Hour), "main", commit(s.now.Add(-2*time.Hour), head))
	}
	same := s.pull(1, "main", still, failedJob(lane))
	unknown := s.pull(2, "main", mergedAnew, failedJob(lane))
	unknownToo := s.pull(3, "main", pushedTo, failedJob(lane))
	s.pull(4, "main", still)
	gittest.Run(t, s.repo, "checkout", "-q", "-b", "other")
	s.commit(map[string]*string{"mobile-native/src/app.tsx": new("export const a = 1;\n")})
	s.pull(5, "other", still, failedJob(lane))
	gittest.Run(t, s.repo, "checkout", "-q", "main")
	s.ci(s.prove("HEAD", 1))

	result := s.ci(s.prove("HEAD", 1))
	if got := result.decided(reused); !slices.Equal(got, reusable()) {
		t.Fatalf("reused %q", got)
	}
	for _, c := range result.Checks {
		var contradicted, unknowns []int64
		if c.Check == lane {
			contradicted, unknowns = []int64{same.Run.ID}, []int64{unknownToo.Run.ID, unknown.Run.ID}
		}
		if !slices.Equal(c.Contradicted, contradicted) || !slices.Equal(c.Unknown, unknowns) {
			t.Errorf("%s is contradicted by %d, want %d; unknown %d, want %d", c.Check, c.Contradicted, contradicted, c.Unknown, unknowns)
		}
	}
	if result.PullRequestsTo.IsZero() || result.PullRequests != "" {
		t.Errorf("known until %s, %q", result.PullRequestsTo, result.PullRequests)
	}
}

// aged puts the run and its jobs that long ago.
func (s *githubStub) aged(age time.Duration) func(*observed) {
	return func(o *observed) {
		o.Run.CreatedAt = s.now.Add(-age - time.Hour)
		for i := range o.Jobs {
			o.Jobs[i].StartedAt, o.Jobs[i].CompletedAt = s.now.Add(-age-time.Minute), s.now.Add(-age)
		}
	}
}

// leave puts an index of these runs into the artifacts of a run.
func (s *githubStub) leave(run *observed, runs ...*observed) {
	s.t.Helper()
	x := index{Format: indexFormat, To: s.now.Add(-time.Hour)}
	for _, o := range runs {
		x.Runs = append(x.Runs, *o)
	}
	data, err := json.Marshal(x)
	if err != nil {
		s.t.Fatal(err)
	}
	s.indexes[run.Run.ID] = data
}

func TestAFailureThatOnlyTheIndexKnowsStillCounts(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	old := s.prove("HEAD", 1, s.aged(passLifetime+time.Hour), failedJob(lane))
	main := s.prove("HEAD", 1)
	s.leave(main, old)
	run := s.session(s.prove("HEAD", 1))
	if v := run.judge(); !slices.Equal(v.decided(disputed), []string{lane}) || !slices.Equal(v.decided(reused), reusable(lane)) {
		t.Errorf("refused %q, disputed %q, reused %q", v.Refused, v.decided(disputed), v.decided(reused))
	}
}

// The index holds what GitHub no longer lists as long as it can matter: a
// failure for a month, a pass until it expires.
func TestTheIndexKeepsWhatCanStillMatter(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	const old = passLifetime + time.Hour
	oldPass := s.prove("HEAD", 1, s.aged(old))
	oldFailure := s.prove("HEAD", 1, s.aged(old), failedJob(lane))
	forgotten := s.prove("HEAD", 1, s.aged(failureLifetime+time.Hour), failedJob(lane))
	again := s.prove("HEAD", 1, s.aged(old), failedJob(lane))
	pass := s.prove("HEAD", 1)
	main := s.prove("HEAD", 1)
	missing := func(age time.Duration) *observed {
		o := s.prove("HEAD", 1, s.aged(age))
		return &observed{Run: o.Run, Commit: o.Commit, Unread: listShort}
	}
	unread, forgottenToo := missing(old), missing(failureLifetime+time.Hour)
	s.leave(main, oldPass, oldFailure, forgotten, again, pass, unread, forgottenToo)
	// Its failed job was started again, and nobody has seen how that ended.
	begun(lane)(again)
	again.Run.RunAttempt = 2
	// These it need not keep, or cannot yet.
	s.prove("HEAD", 1, startedBy("pull_request"))
	s.prove("HEAD", 1, strangers["of a fork's main"], failedJob(lane))
	s.prove("HEAD", 1, begun(lane))
	run := s.prove("HEAD", 1)
	s.session(run).record()

	next, err := readIndex(s.indexes[run.Run.ID])
	if err != nil {
		t.Fatal(err)
	}
	var kept []int64
	for _, o := range next.Runs {
		kept = append(kept, o.Run.ID)
	}
	slices.Sort(kept)
	if want := []int64{oldFailure.Run.ID, again.Run.ID, pass.Run.ID, main.Run.ID, unread.Run.ID}; !slices.Equal(kept, want) {
		t.Errorf("kept runs %d, want %d, without %d, %d and %d", kept, want, oldPass.Run.ID, forgotten.Run.ID, forgottenToo.Run.ID)
	}
	if next.To.Before(s.now) {
		t.Errorf("it knows of every run until %s", next.To)
	}
}

func TestAnIndexIsReadWholeOrNotAtAll(t *testing.T) {
	g := newLedger(t)
	whole := index{Format: indexFormat, To: g.now, Runs: []observed{*g.prove("HEAD", 1, func(o *observed) {
		// GitHub ends a skipped job a second before it begins.
		skipped := o.job("native")
		skipped.Conclusion, skipped.CompletedAt = "skipped", skipped.StartedAt.Add(-time.Second)
	})}}
	for name, spoil := range map[string]func(*index){
		"":                            func(*index) {},
		"another format":              func(x *index) { x.Format++ },
		"no end":                      func(x *index) { x.To = time.Time{} },
		"a run without a number":      func(x *index) { x.Runs[0].Run.ID = 0 },
		"a run twice":                 func(x *index) { x.Runs = append(x.Runs, x.Runs[0]) },
		"a run that has not ended":    func(x *index) { x.Runs[0].Run.Status = "in_progress" },
		"a run without jobs":          func(x *index) { x.Runs[0].Jobs = nil },
		"jobs it says are missing":    func(x *index) { x.Runs[0].Unread = listShort },
		"a commit that is no commit":  func(x *index) { x.Runs[0].Commit = "main" },
		"another run's job":           func(x *index) { x.Runs[0].Jobs[0].RunID++ },
		"a job of an attempt to come": func(x *index) { x.Runs[0].Jobs[0].RunAttempt++ },
		"a job of no attempt":         func(x *index) { x.Runs[0].Jobs[0].RunAttempt = 0 },
	} {
		x := whole
		o := x.Runs[0]
		o.Jobs = slices.Clone(o.Jobs)
		x.Runs = []observed{o}
		spoil(&x)
		data, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := readIndex(data); (err == nil) != (name == "") {
			t.Errorf("with %q: %v", name, err)
		}
	}
	data, err := json.Marshal(whole)
	if err != nil {
		t.Fatal(err)
	}
	for name, spoiled := range map[string][]byte{
		"a field it does not know": bytes.Replace(data, []byte(`"format"`), []byte(`"more":1,"format"`), 1),
		"something after it":       append(slices.Clone(data), "{}"...),
		"half of it":               data[:len(data)/2],
	} {
		if _, err := readIndex(spoiled); err == nil {
			t.Errorf("read an index with %s", name)
		}
	}
}

// The counts come from the logs of the record jobs alone, so whoever can read
// a log can check them.
func TestTheTallyCountsWhatBecameOfTheShadowGate(t *testing.T) {
	const lane = "native"
	s := newGithubStub(t)
	record := func(run *observed, judged bool) {
		jobs := s.session(run)
		if judged {
			jobs.judge()
		}
		_, report := jobs.record()
		id := run.Run.ID*1000 + 900
		for i, name := range []string{judgeJob, recordJob} {
			run.Jobs = append(run.Jobs, apiJob{ID: id + int64(i), RunID: run.Run.ID, RunAttempt: 1, Name: name, Status: "completed", Conclusion: "success"})
		}
		var log strings.Builder
		for line := range strings.Lines(report) {
			log.WriteString("2026-10-20T12:00:00.0000000Z " + line)
		}
		s.overrides[fmt.Sprintf("actions/jobs/%d/logs", id+1)] = []byte(log.String())
	}
	record(s.prove("HEAD", 1), true)
	record(s.prove("HEAD", 1, startedBy("merge_group"), failedJob(lane)), true)
	record(s.prove("HEAD", 1, startedBy("merge_group")), true)
	record(s.prove("HEAD", 1, startedBy("merge_group")), false)
	s.prove("HEAD", 1, startedBy("merge_group"), func(o *observed) {
		o.Run.Conclusion = "cancelled"
		o.Jobs = append(o.Jobs, apiJob{ID: 1, RunID: o.Run.ID, RunAttempt: 1, Name: judgeJob, Status: "completed", Conclusion: "cancelled"})
	})
	// These had no shadow gate, or have not ended.
	s.prove("HEAD", 1, startedBy("merge_group"))
	s.prove("HEAD", 1, startedBy("merge_group"), begun(lane))
	// Of these nobody can say.
	s.prove("HEAD", 1, startedBy("workflow_dispatch"), noJobs)
	s.overrides[jobsOf(s.prove("HEAD", 1, startedBy("workflow_dispatch")))] = nil
	s.prove("HEAD", 1, startedBy("workflow_dispatch"), func(o *observed) {
		o.Jobs = append(o.Jobs, apiJob{ID: 2, RunID: o.Run.ID, RunAttempt: 1, Name: recordJob, Status: "completed", Conclusion: "success"})
	})
	s.answers()

	var stdout, stderr strings.Builder
	if code := Run([]string{"tally", "--since", "30h"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr.String())
	}
	var got map[string]tally
	if err := json.Unmarshal([]byte(stdout.String()), &got); err != nil {
		t.Fatal(err)
	}
	all := len(catalog)
	push, group := got["push"], got["merge_group"]
	if push.Runs != 1 || push.Refused[noIndex] != 1 || push.Checks != 0 || push.Unrecorded != 0 {
		t.Errorf("push: %+v", push)
	}
	if group.Runs != 4 || group.Unrecorded != 1 || group.Cancelled != 1 || group.Refused["no-verdict"] != 1 || group.Checks != 2*all {
		t.Errorf("merge groups: %+v", group)
	}
	if want := 2*len(reusable()) - 1; group.Reused != want || group.SecondsSaved != int64(60*want) || group.Seconds != int64(60*2*all) {
		t.Errorf("merge groups: %+v, want %d reused", group, want)
	}
	if group.Missed != 1 || group.Disputed != 1 || group.Waited != 0 || group.Unresolved != 0 || group.MostRequests == 0 {
		t.Errorf("merge groups: %+v", group)
	}
	if hand := got["workflow_dispatch"]; hand.NoJobs != 1 || hand.Unread != 2 || hand.Runs != 0 {
		t.Errorf("runs started by hand: %+v", hand)
	}
	if len(got) != 3 {
		t.Errorf("counted %q", slices.Sorted(maps.Keys(got)))
	}
}

func TestRunRequiresACommandAndWhatItNeeds(t *testing.T) {
	for _, args := range [][]string{
		nil, {"--verdict", "x"}, {"guess", "--verdict", "x"}, {"judge"}, {"judge", "--verdict", "x", "more"}, {"tally"}, {"tally", "--since", "-1h"},
	} {
		var stdout, stderr strings.Builder
		if code := Run(args, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Errorf("%q: exit %d, output %q", args, code, stdout.String())
		}
	}
}
