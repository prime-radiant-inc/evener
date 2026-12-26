package dst_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestRunsRepeat runs a few seeds with everything a plan can hold twice, the
// second time with the memory in other places. A seed that is worth keeping
// means the same on both. DST_BIN names the simulator to test, which takes
// minutes to build, and DST_CLIENTS the kinds of clients that take part.
func TestRunsRepeat(t *testing.T) {
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	type result struct {
		Events uint64 `json:"events"`
		Trace  string `json:"trace"`
		Sched  string `json:"sched"`
		Died   string `json:"died"`
		Plan   struct {
			Seed uint64 `json:"seed"`
		} `json:"plan"`
	}
	run := func(shift string) map[uint64]result {
		out := filepath.Join(t.TempDir(), "results")
		cmd := exec.Command(bin, "-clients", cmp.Or(os.Getenv("DST_CLIENTS"), "web"), "-seed", "1", "-n", "4", "-shift", shift, "-results", out, "-root", t.TempDir())
		cmd.Dir = ".."
		said, err := cmd.CombinedOutput()
		b, readErr := os.ReadFile(out)
		if readErr != nil { // the exit status also tells of problems of the product
			t.Fatalf("%v: %v\n%s", err, readErr, said)
		}
		all := map[uint64]result{}
		for line := range strings.Lines(string(b)) {
			var r result
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatal(err)
			}
			// A run that never began, or whose end nobody saw, repeats as well.
			if r.Died != "" || r.Events == 0 || r.Trace == "" || r.Sched == "" {
				t.Fatalf("seed %d did not come to its end: %+v\n%s", r.Plan.Seed, r, said)
			}
			all[r.Plan.Seed] = r
		}
		return all
	}
	here, there := run("0"), run("5000000")
	if len(here) != 4 || len(there) != 4 {
		t.Fatalf("%d and %d runs, want 4 each", len(here), len(there))
	}
	for seed, r := range here {
		if r != there[seed] {
			t.Errorf("seed %d gave %+v, and %+v with the memory in other places", seed, r, there[seed])
		}
	}
}

// TestRefusals gives the simulator what it cannot carry out as it is written. A
// run of it would seem to have shown something, so it must not begin.
func TestRefusals(t *testing.T) {
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	const start = `{"at":100,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"}`
	plan := func(id, rest string) string {
		return `{"seed":1,"clients":[{"id":"` + id + `","kind":"web"}],"steps":[` + start + rest + `]}`
	}
	good := plan("web-1", "")
	for name, x := range map[string]struct {
		plan string
		args []string
	}{
		"a client that is a path":                {plan: strings.ReplaceAll(good, "web-1", "../../web-1")},
		"a client with the name of another":      {plan: strings.ReplaceAll(good, "web-1", "hub")},
		"a field that nobody reads":              {plan: strings.Replace(good, `"seed"`, `"sed":2,"seed"`, 1)},
		"a step that does not exist":             {plan: plan("web-1", `,{"at":200,"do":"dance"}`)},
		"a mode that does not exist":             {plan: plan("web-1", `,{"at":200,"do":"cut","on":"web-1","mode":"silnt"}`)},
		"a step on somebody who is absent":       {plan: plan("web-1", `,{"at":200,"do":"cut","on":"web-2"}`)},
		"a step on somebody it cannot hit":       {plan: plan("web-1", `,{"at":200,"do":"kill","on":"provider"}`)},
		"a chat that nobody began":               {plan: plan("web-1", `,{"at":200,"do":"open","on":"web-1","chat":2}`)},
		"work that the model does not know":      {plan: strings.Replace(good, "[say]", "[rn 5]", 1)},
		"a moment that does not exist":           {plan: plan("web-1", `,{"at":200,"do":"hold","when":{"on":"daemon","from":"sayd"}}`)},
		"a chat that has begun already":          {plan: plan("web-1", `,{"at":200,"do":"start","on":"web-1","chat":1,"text":"m2 [say]"}`)},
		"a message that was sent already":        {plan: plan("web-1", `,{"at":200,"do":"send","on":"web-1","chat":1,"text":"m1 [say]"}`)},
		"a number that is none":                  {plan: strings.Replace(good, "[say]", "[run 3O00]", 1)},
		"a slow file without a time":             {plan: plan("web-1", `,{"at":200,"do":"slowfile","text":"log","mode":"read","for":100}`)},
		"a kind of file that is none":            {plan: plan("web-1", `,{"at":200,"do":"spoil","on":"daemon","chat":1,"text":"records","mode":"read"}`)},
		"a file that may not be lost":            {plan: plan("web-1", `,{"at":200,"do":"spoil","on":"daemon","chat":1,"text":"meta","mode":"gone"}`)},
		"a line of a crash":                      {plan: plan("web-1", `,{"at":200,"do":"crash","on":"daemon","chat":1,"n":1,"line":"x"}`)},
		"two modes at once":                      {plan: plan("web-1", `,{"at":200,"do":"cut","on":"web-1","mode":"reset silent"}`)},
		"a write of somebody without files":      {plan: plan("web-1", `,{"at":200,"do":"hold","when":{"on":"provider","op":1}}`)},
		"a message whose number is missing":      {plan: plan("web-1", `,{"at":200,"do":"hold","when":{"on":"web-1"}}`)},
		"a write that nothing waits for":         {plan: plan("web-1", `,{"at":200,"do":"hold","when":{"on":"daemon","from":"said","file":"x"}}`)},
		"a version that nobody knows":            {plan: plan("web-1", `,{"at":0,"do":"version","on":"hub","text":"outlnie"}`)},
		"a web page older than its hub":          {plan: plan("web-1", `,{"at":0,"do":"version","on":"web-1","text":"outline"}`)},
		"another machine that restarts":          {plan: plan("web-1", `,{"at":200,"do":"upgrade","on":"far","mode":"restart"}`)},
		"a machine for a step that goes nowhere": {plan: plan("web-1", `,{"at":200,"do":"badfile","host":"far","text":"log","mode":"read","for":100}`)},
		"a second version of the same program":   {plan: plan("web-1", `,{"at":0,"do":"version","on":"hub","text":"outline"},{"at":0,"do":"version","on":"hub"}`)},
		"a version that comes later":             {plan: plan("web-1", `,{"at":200,"do":"version","on":"hub","text":"outline"}`)},
		"a goal that the model does not know":    {plan: plan("web-1", `,{"at":200,"do":"goal","on":"web-1","chat":1,"text":"g1 [rn 5]"}`)},
		"a draft that the model does not know":   {plan: plan("web-1", `,{"at":200,"do":"draft","on":"web-1","chat":1,"text":"m2 [rn 5]"}`)},
		"a draft with a picture":                 {plan: plan("web-1", `,{"at":200,"do":"draft","on":"web-1","chat":1,"text":"m2 [image 9] [say]"}`)},
		"a copy with a picture":                  {plan: plan("web-1", `,{"at":200,"do":"fork","on":"web-1","chat":1,"n":2,"mode":"edit","text":"m2 [image 9] [say]"}`)},
		"storage that fails in no way":           {plan: plan("web-1", `,{"at":200,"do":"storage","on":"web-1","for":100}`)},
		"writes of a page":                       {plan: plan("web-1", `,{"at":200,"do":"arm","on":"web-1","n":1,"for":100}`)},
		"an old chat whose first message waits":  {plan: plan("web-1", `,{"at":0,"do":"found","chat":2,"text":"+m2 [say]"}`)},
		"an old chat that ran past what waits":   {plan: plan("web-1", `,{"at":0,"do":"found","chat":2,"text":"m2 [say] | +m3 [say] | m4 [say]"}`)},
		"an old chat of an unknown shape":        {plan: plan("web-1", `,{"at":0,"do":"found","chat":2,"text":"m2 [say]","n":9}`)},
		"an old chat with an unknown end":        {plan: plan("web-1", `,{"at":0,"do":"found","chat":2,"text":"m2 [say]","for":9}`)},
		"an old chat with too little to fold":    {plan: plan("web-1", `,{"at":0,"do":"found","chat":2,"text":"m2 [say]","mode":"fold"}`)},
		"a time that a crash does not read":      {plan: plan("web-1", `,{"at":200,"do":"crash","on":"daemon","chat":1,"n":1,"for":100}`)},
		"a number that nobody reads":             {plan: plan("web-1", `,{"at":200,"do":"rename","on":"web-1","chat":1,"n":2,"text":"x"}`)},
		"a chat that a cable does not know":      {plan: plan("web-1", `,{"at":200,"do":"cut","on":"ssh","chat":1,"mode":"reset","for":100}`)},
		"a message without a name":               {plan: strings.Replace(good, "m1 [say]", "[say]", 1)},
		"a bracket that is not closed":           {plan: strings.Replace(good, "[say]", "[run 30", 1)},
		"a bracket with a capital":               {plan: strings.Replace(good, "[say]", "[Run 300]", 1)},
		"work that is done no times":             {plan: strings.Replace(good, "[say]", "[x0 say]", 1)},
		"two spaces in a message":                {plan: strings.Replace(good, "m1 [say]", "m1  [say]", 1)},
		"a script that says nothing":             {plan: plan("web-1", `,{"at":200,"do":"script","chat":1,"text":"sing m2 [say]"}`)},
		"a time that is over a day":              {plan: plan("web-1", `,{"at":200,"do":"cut","on":"web-1","mode":"reset","for":86400001}`)},
		"a number that no machine can read":      {plan: strings.Replace(good, "[say]", "[run 99999999999999999999]", 1)},
		"moments that pass without one to count": {plan: plan("web-1", `,{"at":200,"do":"hold","when":{"on":"daemon","op":1,"skip":2}}`)},
		"any of no locks":                        {plan: plan("web-1", `,{"at":200,"do":"hold","when":{"on":"daemon","op":1,"any":true}}`)},
		"less of a run that differs":             {plan: good, args: []string{"-twice", "-shrink"}},
		"results that cannot be written":         {plan: good, args: []string{"-results", "/dev/full"}},
		"more seeds than there are":              {plan: good, args: []string{"-n", "9223372036854775807", "-limit", "1s", "-plan", "dst/plans"}},
		"a film of two runs":                     {plan: good, args: []string{"-n", "2", "-film", "/dev/null"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "plan.json")
			if err := os.WriteFile(file, []byte(x.plan), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bin, append([]string{"-plan", file, "-root", dir}, x.args...)...)
			cmd.Dir = ".."
			if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 2 {
				t.Errorf("%v, want the exit status 2\n%s", cmd.ProcessState, out)
			}
		})
	}
}

// played is what a run came to.
type played struct {
	Trace    string
	Problems []struct{ Kind, Detail string }
	Asides   []struct{ Detail string }
	Did      map[string]int
	Swept    bool
	Died     string // the simulator itself failed, so the rest says nothing
}

// play runs a plan with some options and returns the traces of the runs, and
// what the simulator printed.
func play(t *testing.T, plan string, args ...string) (traces []string, out []byte) {
	t.Helper()
	runs, out := replay(t, plan, args...)
	for _, r := range runs {
		traces = append(traces, r.Trace)
	}
	return traces, out
}

func replay(t *testing.T, plan string, args ...string) (runs []played, out []byte) {
	t.Helper()
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	dir := t.TempDir()
	file, results := filepath.Join(dir, "plan.json"), filepath.Join(dir, "results.jsonl")
	if err := os.WriteFile(file, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, append([]string{"-plan", file, "-root", dir, "-results", results}, args...)...)
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil && cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("%v\n%s", err, out)
	}
	b, err := os.ReadFile(results)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(b)) {
		var r played
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.Died != "" {
			t.Fatalf("the simulator failed: %s\n%s", r.Died, out)
		}
		runs = append(runs, r)
	}
	return runs, out
}

const twoMessages = `{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[
	{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"},
	{"at":3000,"do":"send","on":"web-1","chat":1,"text":"m2 [run 300] [run 300] [say]"}%s]}`

// The most that -lag takes has goroutines wait: the trace says how often.
func TestTheMostLagIsNotNone(t *testing.T) {
	_, out := play(t, fmt.Sprintf(twoMessages, ""), "-lag", "1000000", "-v")
	if m := regexp.MustCompile(`(?m) lag +(\d+)`).FindSubmatch(out); len(m) < 2 || string(m[1]) == "0" {
		t.Errorf("goroutines waited %q times", m)
	}
}

// TestSweepGoesOn checks that -sweep goes from one moment to the next with each
// kind of moment that a step can count.
func TestSweepGoesOn(t *testing.T) {
	stop := func(when string) string {
		return `,{"at":3100,"do":"stop","on":"web-1","chat":1,"when":{` + when + `,"op":1,"limit":2000}}`
	}
	for name, step := range map[string]string{
		"a message to a client":       stop(`"on":"web-1"`),
		"a write":                     stop(`"on":"daemon","file":".transcript"`),
		"a lock after a write":        stop(`"on":"daemon","file":".transcript","locks":5,"for":50`),
		"a write after a moment":      stop(`"on":"daemon","from":"called","for":50`),
		"a point in a process's life": `,{"at":3100,"do":"restart","on":"hub"}` + strings.Replace(stop(`"on":"hub","at":"listens"`), "3100", "3101", 1),
		"a crash":                     `,{"at":3100,"do":"crash","on":"daemon","chat":1,"n":1,"text":".transcript"}`,
		"a failure":                   `,{"at":3100,"do":"fail","on":"daemon","chat":1,"n":1,"text":".transcript","mode":"io"}`,
	} {
		t.Run(name, func(t *testing.T) {
			traces, _ := play(t, fmt.Sprintf(twoMessages, step), "-sweep", "-limit", "15s")
			if len(traces) < 2 || traces[0] == traces[1] {
				t.Errorf("the runs were %v", traces)
			}
		})
	}
}

// The run after the last moment is how a sweep finds its end: nothing is wrong
// then. A step whose moment never comes has swept nothing.
func TestTheEndOfASweepIsNoProblem(t *testing.T) {
	const wait = `,{"at":3100,"do":"restart","on":"hub"},{"at":3101,"do":"hold","when":{"on":"%s","at":"listens","op":1,"limit":2000,"for":50}}`
	const late = `,{"at":9000,"do":"remove","on":"web-1","chat":1}`
	for name, x := range map[string]struct {
		steps string
		runs  int // at least
		left  int // steps that came to nothing, in the last run
	}{
		"everything was swept":     {fmt.Sprintf(wait, "hub"), 2, 0},
		"another step is too late": {fmt.Sprintf(wait, "hub") + late, 2, 1},
		"there is no such moment":  {fmt.Sprintf(wait, "daemon"), 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			runs, out := replay(t, fmt.Sprintf(twoMessages, x.steps), "-sweep")
			last := runs[len(runs)-1]
			if len(runs) < x.runs || last.Swept {
				t.Fatalf("this sweep did not come to its end in %d runs:\n%s", len(runs), out)
			}
			if len(last.Problems) != x.left {
				t.Errorf("the last run has the problems %+v, want %d", last.Problems, x.left)
			}
			said := regexp.MustCompile(`(?m)^\d+ runs, (\d+) with problems`).FindSubmatch(out)
			if len(said) != 2 || (string(said[1]) != "0") != (x.left > 0) {
				t.Errorf("%d steps came to nothing, but the sweep says:\n%s", x.left, out)
			}
		})
	}
}

// A tally goes on only with the client code that it began with: the hosts read
// it from the checkout when they start, whatever the simulator was built from.
func TestSumStopsWhenTheClientCodeChanges(t *testing.T) {
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	dir := t.TempDir()
	sum := func(seeds, change string) int {
		host := fmt.Sprintf("sh dst/clients/web/run.sh | sed -u 's/\"code\":\"/&%s/'\n", change)
		if err := os.MkdirAll(filepath.Join(dir, "web"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "web", "run.sh"), []byte(host), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "-clients", "web", "-hosts", dir, "-root", dir, "-seeds", seeds, "-sum", filepath.Join(dir, "sum.json"))
		cmd.Dir = ".."
		out, err := cmd.CombinedOutput()
		t.Logf("%v\n%s", err, out)
		return cmd.ProcessState.ExitCode()
	}
	if sum("5", "") == 2 {
		t.Skip("-sum takes only a simulator that was built from a clean checkout")
	}
	if code := sum("5-6", ""); code == 2 {
		t.Error("the same client code was refused")
	}
	if code := sum("5-8", "x"); code != 2 {
		t.Errorf("other client code went on, with exit status %d", code)
	}
}

// TestNoStepIsSilent gives each step a target that is away, busy or gone. The
// run must say that the step came to nothing: without that it would seem to have
// shown that the product bears it.
func TestNoStepIsSilent(t *testing.T) {
	const page = `"on":"web-1","chat":1`
	for do, steps := range map[string]string{
		"crash":         `{"at":3100,"do":"kill","on":"hub","for":9000},{"at":4000,"do":"crash","on":"hub","n":1,"for":100}`,
		"kill":          `{"at":3100,"do":"kill","on":"hub","for":9000},{"at":4000,"do":"kill","on":"hub","for":100}`,
		"term":          `{"at":3100,"do":"kill","on":"hub","for":9000},{"at":4000,"do":"term","on":"hub","for":100}`,
		"restart":       `{"at":3100,"do":"kill","on":"hub","for":9000},{"at":4000,"do":"restart","on":"hub"}`,
		"fail":          `{"at":3100,"do":"kill","on":"daemon","chat":1},{"at":3200,"do":"fail","on":"daemon","chat":1,"n":1,"mode":"io"}`,
		"dismiss":       `{"at":3100,"do":"kill","on":"daemon","chat":1},{"at":3200,"do":"dismiss","on":"daemon","chat":1,"for":100}`,
		"full":          `{"at":3100,"do":"full","n":900000000,"for":100}`,
		"slowdisk":      `{"at":9000,"do":"slowdisk","n":100,"for":1}`,
		"outage":        `{"at":9000,"do":"outage","on":"provider","for":1}`,
		"cut":           `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"cut","on":"web-1","for":100}`,
		"vanish":        `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"vanish","on":"web-1"}`,
		"stall":         `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"stall","on":"web-1","for":100}`,
		"reload":        `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"reload","on":"web-1","mode":"close","for":100}`,
		"hide":          `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"hide","on":"web-1","mode":"hidden","for":100}`,
		"power":         `{"at":3100,"do":"power","for":9000},{"at":4000,"do":"power","for":100}`,
		"start":         `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"start","on":"web-1","chat":2,"text":"m3 [say]"}`,
		"send":          `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"send",` + page + `,"text":"m3 [say]"}`,
		"open":          `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"open",` + page + `}`,
		"leave":         `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"leave","on":"web-1"}`,
		"rename":        `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"rename",` + page + `,"text":"other"}`,
		"archive":       `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"archive",` + page + `}`,
		"stop":          `{"at":9000,"do":"stop",` + page + `}`,
		"answer":        `{"at":9000,"do":"answer",` + page + `}`,
		"edit":          `{"at":9000,"do":"edit",` + page + `,"text":"m3 [say]"}`,
		"remove":        `{"at":9000,"do":"remove",` + page + `}`,
		"stop-in-list":  `{"at":9000,"do":"stop-in-list",` + page + `}`,
		"stop-job":      `{"at":9000,"do":"stop-job",` + page + `}`,
		"stop-helper":   `{"at":9000,"do":"stop-helper",` + page + `}`,
		"retry-turn":    `{"at":9000,"do":"retry-turn",` + page + `}`,
		"retry-pending": `{"at":9000,"do":"retry-pending",` + page + `}`,
		"steer-pending": `{"at":9000,"do":"steer-pending",` + page + `}`,
		"promote":       `{"at":9000,"do":"promote",` + page + `}`,
		"drain":         `{"at":9000,"do":"drain",` + page + `}`,
		"approve":       `{"at":9000,"do":"approve",` + page + `}`,
		"press":         `{"at":9000,"do":"press","on":"web-1"}`,
		"fork":          `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"fork",` + page + `,"mode":"defer 0","n":2}`,
		"compact":       `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"compact",` + page + `}`,
		"end":           `{"at":3100,"do":"reload","on":"web-1","mode":"close","for":9000},{"at":4000,"do":"end",` + page + `}`,
		"badfile":       `{"at":9000,"do":"badfile","text":"no such file","mode":"read","for":100}`,
		"spoil":         `{"at":3200,"do":"spoil","on":"daemon","chat":1,"text":"helper meta/none.json","mode":"gone"}`,
	} {
		t.Run(do, func(t *testing.T) {
			plan := fmt.Sprintf(`{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[
				{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"},%s]}`, steps)
			runs, _ := replay(t, plan)
			for _, r := range runs {
				said := regexp.MustCompile(`"do":"` + do + `"`)
				for _, x := range r.Problems {
					if x.Kind == "missed" && said.MatchString(x.Detail) {
						return
					}
				}
				t.Errorf("the step is silent: %+v", r.Problems)
			}
		})
	}
}

// The page comes back while its link holds everything, so its connection waits.
// The cut is over by then: it broke nothing and refused nobody.
func TestAHeldConnectionIsNotCut(t *testing.T) {
	runs, out := replay(t, `{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"},{"at":3100,"do":"reload","on":"web-1","mode":"close","for":1000},
		{"at":3500,"do":"stall","on":"web-1","for":3000},{"at":3600,"do":"cut","on":"web-1","for":1500}]}`)
	if did := runs[0].Did; did["stall web"] != 1 || did["cut web"] != 0 {
		t.Errorf("the plan carried out %v\n%s", did, out)
	}
}

// The write that the pause waits for never comes. The pause begins all the same
// when its time is over, but not at the moment that the plan is for.
func TestAStepWithoutItsMomentIsNotCarriedOut(t *testing.T) {
	const steps = `,{"at":3100,"do":"pause","when":{"on":"hub","op":%d,"limit":1000}},{"at":5000,"do":"send","on":"web-1","chat":1,"text":"m3 [say]"}`
	for op, want := range map[int]int{1: 1, 1000000: 0} {
		runs, out := replay(t, fmt.Sprintf(twoMessages, fmt.Sprintf(steps, op)))
		if did := runs[0].Did; did["pause"] != want {
			t.Errorf("with write %d the plan carried out %v, want %d pauses\n%s", op, did, want, out)
		}
	}
}

// The network of dst/real as well tells what a link broke and refused from what
// it held back: a step hears only of the effect that it is there for.
func TestARealLinkTellsItsEffectsApart(t *testing.T) {
	if os.Getenv("DST_BIN") == "" {
		t.Skip("DST_BIN names no simulator")
	}
	cmd := exec.Command("node", "--input-type=module", "-e", `
		import { once } from "node:events";
		import { connect, createServer } from "node:net";
		import { Link, Proxy } from "./real/net.mjs";
		const hub = createServer((s) => s.on("error", () => {}).on("data", (b) => s.write(b))).listen(0, "127.0.0.1");
		await once(hub, "listening");
		const proxy = await new Proxy(hub.address().port).listen();
		const link = new Link("web-1");
		proxy.links.push(link);
		const page = () => connect(proxy.port, "127.0.0.1").on("error", () => {});
		const say = [];
		const closed = (s) => new Promise((ok) => s.once("close", ok)); // once() ends at a reset
		const listen = (during) => ["refused", "held"].map((effect) => link.onStrike(effect, () => say.push(during + " " + effect)));
		const first = page();
		first.write("dst/web-1");
		await once(first, "data");
		const over = listen("break");
		link.down = link.refuse = true;
		const gone = closed(first);
		say.push("broken " + link.reset(false), "broken " + link.reset(false));
		await gone;
		const second = page();
		second.write("dst/web-1");
		await closed(second);
		for (const end of over) end();
		link.down = link.refuse = false;
		const third = page();
		third.write("dst/web-1");
		await once(third, "data");
		link.down = true;
		listen("hold");
		const comes = once(third, "data");
		third.write("more");
		setTimeout(() => link.heal(), 100);
		await comes;
		console.log(JSON.stringify(say));
		process.exit();`)
	out, err := cmd.CombinedOutput()
	if want := `["broken 1","broken 0","break refused","hold held"]`; err != nil || strings.TrimSpace(string(out)) != want {
		t.Errorf("%v, the links said %s, want %s", err, out, want)
	}
}

// TestADrawnPlanSaysTheSameFromItsFile plays plans of seeds that somebody has
// saved. Steps that find nobody are no news there: whoever replays what a search
// has found must see that, as the search did.
func TestADrawnPlanSaysTheSameFromItsFile(t *testing.T) {
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	asides := 0
	for seed := 1; seed <= 6; seed++ {
		dir := t.TempDir()
		file := filepath.Join(dir, "results.jsonl")
		cmd := exec.Command(bin, "-seed", strconv.Itoa(seed), "-root", dir, "-results", file)
		cmd.Dir = ".."
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var searched struct {
			played
			Plan json.RawMessage
		}
		if err := json.Unmarshal(b, &searched); err != nil {
			t.Fatal(err)
		}
		runs, _ := replay(t, string(searched.Plan))
		if len(runs) != 1 || runs[0].Trace != searched.Trace || len(runs[0].Problems) > 0 || !slices.Equal(runs[0].Asides, searched.Asides) {
			t.Errorf("seed %d gave %s, and its file %+v", seed, searched.Trace, runs)
		}
		asides += len(runs[0].Asides)
	}
	if asides == 0 {
		t.Error("no step of these seeds finds nobody, so this shows nothing")
	}
}

// Only a fault that struck counts in the tally of what a search has covered.
func TestAStepThatFindsNobodyIsNotCounted(t *testing.T) {
	for want, plan := range map[int]string{
		1: `{"at":100,"do":"crash","on":"daemon","chat":1,"n":1}`,
		0: `{"at":100,"do":"crash","on":"daemon","chat":1,"n":999999}`,
	} {
		runs, _ := replay(t, fmt.Sprintf(`{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[
			{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [run 2500]"},%s]}`, strings.Replace(plan, "100", "3100", 1)))
		if n, tried := runs[0].Did["crash daemon"]; !tried || n != want {
			t.Errorf("%s was counted so: %v", plan, runs[0].Did)
		}
	}
}

// A tab that another one has woken runs at once, however long its own timer
// still takes: the other tab may have told it of a message.
func TestATabWakesTheOther(t *testing.T) {
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	dir := t.TempDir()
	cmd := exec.Command(bin, "-plan", "dst/plans/web-message-sent-from-another-tab-out-of-sight.json", "-root", dir, "-keep")
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	type asked struct {
		Op   string
		Now  float64
		Text string
	}
	requests := func(client string) (list []asked) {
		b, err := os.ReadFile(filepath.Join(dir, "kept", "log", client+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(b)) {
			var x asked
			if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &x) == nil {
				x.Text = line
				list = append(list, x)
			}
		}
		return list
	}
	i := slices.IndexFunc(requests("web-2"), func(x asked) bool { return strings.Contains(x.Text, "m2 [") })
	if i < 0 {
		t.Fatal("web-2 never sent m2")
	}
	sent := requests("web-2")[i].Now
	if !slices.ContainsFunc(requests("web-1"), func(x asked) bool { return x.Op == "advance" && x.Now-sent >= 0 && x.Now-sent < 5 }) {
		t.Error("web-1 did not run when web-2 saved a message")
	}
}

// What -shrink leaves of a plan that guards against something still shows that.
func TestShrinkKeepsWhatThePlanGuards(t *testing.T) {
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	// The client always throws one thing, and a second one when it shows m2.
	dir := altered(t, `-e '/m2 \[/s/"uncaught":\[\]/"uncaught":["second"]/' -e 's/"uncaught":\[\]/"uncaught":["first"]/'`)
	plan := strings.Replace(fmt.Sprintf(twoMessages, ""), "{", `{"guards":"threw second",`, 1)
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-plan", filepath.Join(dir, "plan.json"), "-hosts", dir, "-root", dir, "-shrink")
	cmd.Dir = ".."
	out, _ := cmd.CombinedOutput()
	_, left, ok := strings.Cut(string(out), "\nplan ")
	if !ok || !strings.Contains(left, "m1") || !strings.Contains(left, "m2") {
		t.Errorf("the message that the plan is about is gone:\n%s", out)
	}
}

// What a step that came to nothing says holds the step, and so whatever somebody
// may look for.
func TestShrinkWantsNoStepThatCameToNothing(t *testing.T) {
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	dir := altered(t, `'/m2 \[/s/"uncaught":\[\]/"uncaught":["second"]/'`)
	plan := fmt.Sprintf(twoMessages, `,{"at":9000,"do":"remove","on":"web-1","chat":1}`)
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-plan", filepath.Join(dir, "plan.json"), "-hosts", dir, "-root", dir, "-shrink", "-want", "web-1")
	cmd.Dir = ".."
	out, _ := cmd.CombinedOutput()
	_, left, ok := strings.Cut(string(out), "\nplan ")
	if !ok || !strings.Contains(left, "m2") || strings.Contains(left, `"remove"`) {
		t.Errorf("the plan was cut down to a step that comes to nothing:\n%s", out)
	}
}

// What a step does to a file of a session on the second machine happens to the
// disk of that machine.
func TestAFileFailsWhereItIs(t *testing.T) {
	const later = `,{"at":9500,"do":"send","on":"web-1","chat":1,"text":"m2 [say]"}`
	for do, step := range map[string]string{
		"spoil":   `{"at":9000,"do":"spoil","on":"daemon","chat":1,"text":"meta","mode":"read","for":3000}` + later,
		"rot":     `{"at":9000,"do":"rot","on":"daemon","chat":1,"text":"record","mode":"read","for":3000},{"at":9100,"do":"kill","on":"daemon","chat":1}` + later,
		"badfile": `{"at":9000,"do":"badfile","chat":1,"text":"transcript.jsonl$","mode":"write","for":3000}` + later,
	} {
		for where, host := range map[string]string{"first": "", "second": `"host":"far",`} {
			t.Run(do+" on the "+where, func(t *testing.T) {
				runs, out := replay(t, `{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[
					{"at":0,"do":"start","on":"web-1","chat":1,`+host+`"text":"m1 [say]"},`+step+`]}`)
				for _, x := range runs[0].Problems {
					if x.Kind == "missed" {
						t.Errorf("nobody came upon the file: %+v\n%s", x, out)
					}
				}
			})
		}
	}
}

// The writes before the one that is to fail succeed, on a phone as on a page.
func TestAFailureOfStorageWaitsForItsWrite(t *testing.T) {
	const plan = `{"seed":1,"clients":[{"id":"ios-1","kind":"ios"}],"steps":[
		{"at":0,"do":"start","on":"ios-1","chat":1,"text":"m1 [say]"},
		{"at":9000,"do":"storage","on":"ios-1","mode":"quota","n":%d,"for":3000},
		{"at":9100,"do":"send","on":"ios-1","chat":1,"text":"m2 [say]"}]}`
	for writes, sent := range map[int]int{0: 0, 100: 1} {
		runs, out := replay(t, fmt.Sprintf(plan, writes))
		if did := runs[0].Did; did["send ios"] != sent {
			t.Errorf("after %d writes the plan carried out %v\n%s", writes, did, out)
		}
	}
}

// A program that dies after the disk took only a part of its write has met the
// full disk.
func TestAShortWriteIsAFullDisk(t *testing.T) {
	runs, out := replay(t, `{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [run 100] [say]"},{"at":3100,"do":"full","n":100,"for":60},
		{"at":3101,"do":"crash","on":"daemon","chat":1,"mode":"before","n":3},{"at":3110,"do":"send","on":"web-1","chat":1,"text":"m2 [say]"}]}`, "-v")
	if full, err := regexp.Match(`(?m) disk +full$`, out); !full || strings.Contains(string(out), "disk     no space") {
		t.Fatal("this plan has to cut one write short and refuse none", err)
	}
	for _, x := range runs[0].Problems {
		if x.Kind == "missed" {
			t.Errorf("%+v", x)
		}
	}
}

// altered is a directory with a web client whose answers sed has changed.
func altered(t *testing.T, sed string) string {
	t.Helper()
	dir := t.TempDir()
	host := "sh dst/clients/web/run.sh | sed -u " + sed + "\n"
	if err := errors.Join(os.Mkdir(filepath.Join(dir, "web"), 0o700), os.WriteFile(filepath.Join(dir, "web", "run.sh"), []byte(host), 0o600)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// brokenIn counts what the first run says of programs that failed by themselves.
func brokenIn(runs []played) (n int) {
	for _, p := range runs[0].Problems {
		if p.Kind == "broken" {
			n++
		}
	}
	return n
}

// A plan is data. One that somebody sent may not bring a command, a setting that
// runs one, or a way out of the private home: it is refused before a program
// starts.
func TestAPlanRunsNoCommandOfItsOwn(t *testing.T) {
	if os.Getenv("DST_BIN") == "" {
		t.Skip("DST_BIN names no simulator")
	}
	const start = `{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"}`
	with := func(settings string) string {
		b, _ := json.Marshal(settings)
		return `{"seed":1,"settings":` + string(b) + `,"clients":[{"id":"web-1","kind":"web"}],"steps":[` + start + `]}`
	}
	then := func(step string) string {
		return `{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[` + start + `,` + step + `]}`
	}
	plain, refused := []string{
		with("sandbox = \"workspace-write\"\ncontext_strategy = \"ooda\"\n"),
		with("max_retained_terminal = 3"),
		then(`{"at":9,"do":"press","on":"web-1","text":"[data-testid=composer-form] [role=textbox]"}`),
	}, []string{
		with("[mcp_servers.x]\ncommand = \"touch\""),
		with("mcp_servers = [{name = \"x\", command = \"touch\"}]"),
		with("sandbox = \"danger-full-access\""),
		with("sandbox = \"workspace-write\" # \r\nshell = \"/bin/x\""),
		with("context_strategy = \"\"\"\nooda\"\"\""),
		with("context_strategy = \"/etc/passwd\""),
		`{"seed":1,"settings":["a"],"clients":[{"id":"web-1","kind":"web"}],"steps":[` + start + `]}`,
	}
	steps := []string{
		`{"at":9,"do":"send","on":"web-1","chat":1,"text":"/goal m2 [say]"}`,
		`{"at":9,"do":"send","on":"web-1","chat":1,"text":"m2 [say]\n!touch x"}`,
		`{"at":9,"do":"send","on":"web-1","chat":1,"text":"m2 [run 1;touch]"}`,
		`{"at":9,"do":"send","on":"web-1","chat":1,"text":"m2[say]"}`, // everything finds a message by the word before the space
		`{"at":9,"do":"rename","on":"web-1","chat":1,"text":"$(touch x)"}`,
		`{"at":9,"do":"press","on":"web-1","text":"xpath=//button"}`,
		`{"at":9,"do":"press","on":"web-1","text":"[role=button] >> .."}`,
		`{"at":9,"do":"look","text":"../../x"}`,
		`{"at":9,"do":"look","text":["x"]}`,
		`{"at":9,"do":"full","n":"4096"}`,
		`{"at":9,"do":"slowdisk","n":1e999}`,
		`{"at":9,"do":"constructor","on":"web-1"}`,
		`{"at":9,"do":"spoil","on":"daemon","chat":1,"text":"record/../../x"}`,
	}
	bin, ran := filepath.Join(t.TempDir(), "evener"), filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	starts := func(plan string) (bool, string) {
		_ = os.Remove(ran)
		file := filepath.Join(t.TempDir(), "plan.json")
		if err := os.WriteFile(file, []byte(plan), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("node", "real/run.mjs", "--bin", bin, "--plan", file, "--out", t.TempDir())
		cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
		out, _ := cmd.CombinedOutput()
		_, err := os.Stat(ran)
		return err == nil, string(out)
	}
	for _, plan := range plain {
		if ok, out := starts(plan); !ok {
			t.Errorf("a plain plan is refused: %s\n%s", plan, out)
		}
	}
	for _, step := range steps {
		if ok, out := starts(then(step)); ok {
			t.Errorf("a program starts with this step: %s\n%s", step, out)
		}
	}
	for _, plan := range refused {
		if ok, out := starts(plan); ok {
			t.Errorf("a program starts with these settings: %s\n%s", plan, out)
		}
		file := filepath.Join(t.TempDir(), "plan.json")
		if err := os.WriteFile(file, []byte(plan), 0o600); err != nil {
			t.Fatal(err)
		}
		sim := exec.Command(os.Getenv("DST_BIN"), "-clients", "web", "-plan", file, "-root", t.TempDir())
		sim.Dir = ".."
		if out, err := sim.CombinedOutput(); err == nil || strings.Contains(string(out), "simulated") {
			t.Errorf("the simulator takes these settings: %s\n%s", plan, out)
		}
	}
}

// strace stands behind a crash, a full disk and a slow disk on a real machine,
// and follows a process only alone. Who starts the run hears that before it.
func TestTwoFaultsThatNeedOneTracerAreRefused(t *testing.T) {
	if os.Getenv("DST_BIN") == "" {
		t.Skip("DST_BIN names no simulator")
	}
	if _, err := exec.LookPath("strace"); err != nil {
		t.Skip("without strace none of these faults can be played")
	}
	dir := t.TempDir()
	bin, ran := filepath.Join(dir, "evener"), filepath.Join(dir, "ran")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	slow, full := `{"at":9000,"do":"slowdisk","n":100,"for":1500}`, `{"at":%d,"do":"full","for":1500}`
	hub, daemon := `{"at":%d,"do":"crash","on":"hub","n":1,"mode":"after","for":300}`, `{"at":%d,"do":"crash","on":"daemon","chat":%d,"once":"work/.ran:m1"}`
	for _, x := range []struct {
		steps string
		args  []string
		plays bool
	}{
		{slow + "," + fmt.Sprintf(full, 10000), nil, false},
		{slow + "," + `{"at":10000,"do":"slowdisk","n":50,"for":10}`, nil, false},
		{slow + "," + fmt.Sprintf(hub, 10000), nil, false},
		{slow + "," + fmt.Sprintf(daemon, 10000, 1), nil, false},
		{fmt.Sprintf(hub, 8500) + "," + slow, nil, false},
		{fmt.Sprintf(hub, 8500) + "," + fmt.Sprintf(hub, 8600), nil, false},
		{slow + "," + `{"at":12000,"do":"slowdisk","n":50,"for":10}`, []string{"--gap", "1000"}, false},
		{`{"at":600,"do":"slowdisk","n":50,"for":10}`, []string{"--crash-when", "work/.ran:m1"}, false},
		{slow + "," + `{"at":12000,"do":"slowdisk","n":50,"for":10}`, nil, true},
		{slow + "," + fmt.Sprintf(hub, 12000) + `,{"at":15000,"do":"slowdisk","n":50,"for":10}`, nil, true},
		{fmt.Sprintf(daemon, 9000, 1) + "," + fmt.Sprintf(daemon, 9000, 2), nil, true},
	} {
		_ = os.Remove(ran)
		file := filepath.Join(dir, "plan.json")
		plan := `{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"},{"at":500,"do":"start","on":"web-1","chat":2,"text":"m2 [say]"},` + x.steps + `]}`
		if err := os.WriteFile(file, []byte(plan), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("node", append([]string{"real/run.mjs", "--bin", bin, "--plan", file, "--out", filepath.Join(dir, "out")}, x.args...)...)
		cmd.Env = append(os.Environ(), "TMPDIR="+dir)
		out, _ := cmd.CombinedOutput()
		if _, err := os.Stat(ran); (err == nil) != x.plays {
			t.Errorf("started: %v, want %v: %s %v\n%s", err == nil, x.plays, x.steps, x.args, out)
		}
	}
}

// A fault of the storage counts when it has refused or delayed something, not
// when it was set up.
func TestAFaultOfStorageThatStrikesNobodyIsMissed(t *testing.T) {
	const plan = `{"seed":1,"clients":[{"id":"c-1","kind":%q}],"steps":[
		{"at":0,"do":"start","on":"c-1","chat":1,"text":"m1 [say]"},
		{"at":20000,"do":"storage","on":"c-1","mode":%q,"n":%d,"for":3000}%s]}`
	const send = `,{"at":20100,"do":"send","on":"c-1","chat":1,"text":"m2 [say]"}`
	const reopen = `,{"at":20100,"do":"reload","on":"c-1","mode":"close","for":100}`
	for _, x := range []struct {
		kind, mode string
		n, strikes int
		then       string
	}{
		{"web", "quota", 0, 1, send}, {"web", "quota", 500, 0, send}, {"web", "quota", 0, 0, ""},
		{"web", "abort-next-tx", 0, 1, send}, {"web", "slow", 500, 1, send}, {"web", "open", 0, 1, reopen}, {"web", "open", 0, 0, ""},
		{"ios", "quota", 0, 1, send}, {"ios", "abort-next-tx", 0, 1, send}, {"ios", "quota", 500, 0, send}, {"ios", "quota", 0, 0, ""},
	} {
		runs, out := replay(t, fmt.Sprintf(plan, x.kind, x.mode, x.n, x.then))
		if did := runs[0].Did["storage c"]; did != x.strikes {
			t.Errorf("%+v: %d faults count\n%s", x, did, out)
		}
	}
}

// An armed crash that did not come is given up after a while. One that was armed
// since goes on.
func TestALaterArmedCrashIsNotGivenUp(t *testing.T) {
	runs, out := replay(t, `{"seed":77,"clients":[{"id":"ios-1","kind":"ios"}],"steps":[{"at":100,"do":"start","on":"ios-1","chat":1,"text":"m1 [say]"},
		{"at":7000,"do":"arm","on":"ios-1","n":100000,"for":500},{"at":8500,"do":"arm","on":"ios-1","n":1,"for":500},{"at":9500,"do":"send","on":"ios-1","chat":1,"text":"m2 [say]"}]}`, "-v")
	if crashes := regexp.MustCompile(`(?m) ios-1 +end `).FindAll(out, -1); len(crashes) < 2 { // and at the end of the run
		t.Errorf("the app did not crash: %v\n%s", runs[0].Problems, out)
	}
}

// A file that is damaged as it was before suffers nothing.
func TestDamageThatChangesNothingIsMissed(t *testing.T) {
	const plan = `{"seed":77,"clients":[{"id":"web-1","kind":"web"}],"steps":[{"at":100,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"},
		{"at":12000,"do":"spoil","on":"daemon","chat":1,"mode":"empty","text":"log"}%s]}`
	for again, want := range map[string]int{"": 0, `,{"at":12001,"do":"spoil","on":"daemon","chat":1,"mode":"empty","text":"log"}`: 1} {
		runs, out := replay(t, fmt.Sprintf(plan, again))
		missed := 0
		for _, x := range runs[0].Problems {
			if x.Kind == "missed" {
				missed++
			}
		}
		if missed != want {
			t.Errorf("%d steps are missed, want %d\n%s", missed, want, out)
		}
	}
}

// The iPhone has no Stop in its list. A plan that is drawn for one stops the
// conversation where it is open.
func TestAPhoneIsNotAskedForWhatItLacks(t *testing.T) {
	bin := os.Getenv("DST_BIN")
	if bin == "" {
		t.Skip("DST_BIN names no simulator")
	}
	out, err := exec.Command(bin, "-clients", "ios,web", "-features", "list,storage", "-draw", "-seed", "1", "-n", "300").Output()
	if err != nil {
		t.Fatal(err)
	}
	listed := 0
	for d := json.NewDecoder(bytes.NewReader(out)); d.More(); {
		var p struct {
			Clients []struct{ ID, Kind string }
			Steps   []struct{ Do, On string }
		}
		if err := d.Decode(&p); err != nil {
			t.Fatal(err)
		}
		for _, s := range p.Steps {
			for _, c := range p.Clients {
				if s.Do == "stop-in-list" && c.ID == s.On {
					if listed++; c.Kind != "web" {
						t.Fatalf("%s is to stop a conversation in its list", s.On)
					}
				}
			}
		}
	}
	if listed == 0 {
		t.Error("nobody stops a conversation in the list")
	}
}

// Nobody disturbs the session, and its program cannot start with these settings.
func TestAProgramThatGivesUpIsAProblem(t *testing.T) {
	runs, out := replay(t, `{"seed":1,"settings":"reasoning_effort = \"none such\"","clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"}]}`)
	if brokenIn(runs) == 0 {
		t.Errorf("nobody says that the daemon ended with an error:\n%s", out)
	}
}

// A timer goes off while the clients are compared, and they are compared once
// more. The new client threw something before that, and does it only once.
func TestWhatHappensDuringTheLastLookIsKept(t *testing.T) {
	hosts := altered(t, `-e 's/"uncaught":\[\]/"uncaught":["first"]/'`)
	runs, out := replay(t, `{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [timer 67] [say] [timer 60] [say]"},
		{"at":2000,"do":"start","on":"web-1","chat":2,"text":"m2 [timer 102] [say]"}]}`, "-hosts", hosts)
	if n := brokenIn(runs); n != 2 {
		t.Errorf("%d of 2 clients are said to have thrown something:\n%s", n, out)
	}
}

// A page that never finishes loading is what the program did wrong, and no lack
// of the simulator: the run goes on, and the other checks have their say.
func TestAPageThatNeverFinishesLoadingIsStuck(t *testing.T) {
	const filter = `import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
const host = spawn("sh", ["dst/clients/web/run.sh"], { stdio: ["pipe", "pipe", "inherit"] });
const surveys = new Set();
let asked = "";
createInterface({ input: process.stdin }).on("line", (line) => host.stdin.write((asked = line) + "\n")).on("close", () => host.stdin.end());
createInterface({ input: host.stdout }).on("line", (line) => {
	const r = JSON.parse(line);
	const key = (id) => JSON.parse(asked).client + " " + id;
	if (asked.includes('"do":"survey"')) surveys.add(key(r.result?.act));
	for (const a of r.acts ?? []) if (surveys.has(key(a.act))) Object.assign(a, { taken: false, reason: "still loading: the end of the world" });
	process.stdout.write((r.acts?.length > 0 ? JSON.stringify(r) : line) + "\n");
});
`
	dir := t.TempDir()
	web := filepath.Join(dir, "web")
	if err := errors.Join(os.Mkdir(web, 0o700), os.WriteFile(filepath.Join(web, "filter.mjs"), []byte(filter), 0o600),
		os.WriteFile(filepath.Join(web, "run.sh"), []byte("exec node "+web+"/filter.mjs\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	runs, out := replay(t, `{"seed":1,"clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"},{"at":3000,"do":"start","on":"web-1","chat":2,"text":"m2 [say]"}]}`, "-hosts", dir)
	kinds := map[string]int{}
	for _, p := range runs[0].Problems {
		kinds[p.Kind]++
	}
	if len(kinds) != 1 || kinds["stuck"] != 4 { // two clients on two conversations
		t.Errorf("%v:\n%s", kinds, out)
	}
}

// Each of these faults strikes only if the simulated machine does what a real
// one does.
func TestAFaultMeetsWhatARealOneWould(t *testing.T) {
	for name, steps := range map[string]string{
		"an outage that began before another one, which is over": `{"at":3000,"do":"outage","on":"provider","for":20000},
			{"at":3100,"do":"send","on":"web-1","chat":1,"text":"m2 [say]"},{"at":3500,"do":"outage","on":"provider","for":1000},
			{"at":3600,"do":"send","on":"web-1","chat":1,"text":"m3 [say]"},{"at":9000,"do":"send","on":"web-1","chat":1,"text":"m4 [say]"}`,
		"a file that is open already": `{"at":3000,"do":"badfile","text":"index.db","mode":"read","for":20000},
			{"at":4000,"do":"rename","on":"web-1","chat":1,"text":"other"},{"at":9000,"do":"reload","on":"web-1","for":100}`,
		"a file that is open already and slow": `{"at":3000,"do":"slowfile","text":"index.db","mode":"read","n":300,"for":5000},
			{"at":4000,"do":"rename","on":"web-1","chat":1,"text":"other"}`,
		"a network behind which nobody listens": `{"at":3000,"do":"kill","on":"hub","for":8000},{"at":3100,"do":"stall","on":"web-1","for":6000}`,
	} {
		t.Run(name, func(t *testing.T) {
			runs, out := replay(t, `{"seed":11,"uses":["disk"],"clients":[{"id":"web-1","kind":"web"}],"steps":[
				{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"},`+steps+`]}`)
			for _, x := range runs[0].Problems {
				if x.Kind == "missed" || x.Kind == "harness" {
					t.Errorf("a step struck nobody:\n%s", out)
				}
			}
		})
	}
}

// A power cut tells nobody: the program on the other machine that served the
// first one goes on for a while, as if it were only quiet there.
func TestAPowerCutIsNotHeardElsewhere(t *testing.T) {
	_, out := replay(t, `{"seed":11,"uses":["machine","power"],"clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":0,"do":"start","on":"web-1","chat":1,"host":"far","text":"m1 [say]"},{"at":6000,"do":"power","for":30000},{"at":20000,"do":"leave","on":"web-1"}]}`, "-v")
	cut := regexp.MustCompile(`(?m)^ *([\d.]+)ms ssh\[\d+\] +end +power off`).FindSubmatch(out)
	if cut == nil {
		t.Fatalf("no ssh was cut off:\n%s", out)
	}
	off, _ := strconv.ParseFloat(string(cut[1]), 64)
	for _, end := range regexp.MustCompile(`(?m)^ *([\d.]+)ms far:\S+ +end `).FindAllSubmatch(out, -1) {
		if at, err := strconv.ParseFloat(string(end[1]), 64); err != nil || at >= off && at < off+10000 {
			t.Errorf("the power went at %v ms, and a program of the other machine ended at %s ms", off, end[1])
		}
	}
}

// Where the sync of a file does not bring other changes of names to the disk,
// a power cut takes back many more of them.
func TestALazyDiskForgetsNamesThatOnlyAFileSyncFollowed(t *testing.T) {
	most := map[string]int{}
	for _, mode := range []string{"", "lazy"} {
		for _, seed := range []int{3, 6} {
			_, out := replay(t, fmt.Sprintf(`{"seed":%d,"uses":["power"],"clients":[{"id":"web-1","kind":"web"}],"steps":[
				{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [write] [say]"},{"at":4500,"do":"send","on":"web-1","chat":1,"text":"m2 [write] [say]"},
				{"at":5000,"do":"power","mode":%q,"for":3000}]}`, seed, mode), "-v")
			lost := regexp.MustCompile(`(\d+) changes of names`).FindSubmatch(out)
			if lost == nil {
				t.Fatalf("no power cut:\n%s", out)
			}
			n, _ := strconv.Atoi(string(lost[1]))
			most[mode] = max(most[mode], n)
		}
	}
	if most["lazy"] < 3*max(most[""], 1) {
		t.Errorf("at most %d names are lost, and %d on a lazy disk", most[""], most["lazy"])
	}
}

// Nothing answers for a machine that has no power: whoever is connected to it
// waits until his own patience ends.
func TestAMachineWithoutPowerIsSilent(t *testing.T) {
	_, out := replay(t, `{"seed":11,"uses":["machine"],"clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":0,"do":"start","on":"web-1","chat":1,"host":"far","text":"m1 [say]"},{"at":5000,"do":"stall","on":"ssh","for":3000},
		{"at":5500,"do":"send","on":"web-1","chat":1,"text":"m2 [say]"},{"at":6000,"do":"reboot","for":90000},
		{"at":120000,"do":"leave","on":"web-1"}]}`, "-v")
	ends := regexp.MustCompile(`(?m)^ *([\d.]+)ms ssh\[\d+\] +end `).FindAllSubmatch(out, -1)
	for _, end := range ends {
		if at, err := strconv.ParseFloat(string(end[1]), 64); err != nil || at > 6000 && at < 20000 {
			t.Errorf("an ssh ended at %s ms (%v)", end[1], err)
		}
	}
	if len(ends) == 0 {
		t.Error("no ssh ended at all")
	}
}

// A failure of a write without a time is that of one call, also where the
// program goes on at the same instant.
func TestOneWriteFails(t *testing.T) {
	_, out := replay(t, `{"seed":3,"clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":0,"do":"start","on":"web-1","chat":1,"text":"m1 [say]"},{"at":4500,"do":"fail","on":"daemon","chat":1,"n":3,"text":"transcript.jsonl$"},
		{"at":4600,"do":"send","on":"web-1","chat":1,"text":"m2 [write] [say]"}]}`, "-v")
	if n := len(regexp.MustCompile(`(?m) disk +\S+ fails for `).FindAll(out, -1)); n != 1 {
		t.Errorf("%d calls failed, want 1\n%s", n, out)
	}
}

// A turn that the model refused is over: nobody has to take it up again when
// the daemon dies before it has noted the end.
func TestARefusedTurnIsNotCutOff(t *testing.T) {
	runs, out := replay(t, `{"seed":3,"clients":[{"id":"ios-1","kind":"ios"}],"steps":[
		{"at":191,"do":"start","on":"ios-1","chat":1,"text":"m1 [many 3 133]"},{"at":4144,"do":"open","on":"ios-1","chat":1},
		{"at":19653,"do":"send","on":"ios-1","chat":1,"text":"m10 [fail 254]"},
		{"at":19830,"do":"send","on":"ios-1","chat":1,"text":"m12 [say]","when":{"on":"daemon","op":5,"from":"said","for":879,"locks":24,"limit":5000}},
		{"at":20057,"do":"kill","on":"daemon","chat":1}],"uses":["pocket"],"drawn":true}`)
	if len(runs) != 1 || len(runs[0].Problems) > 0 {
		t.Errorf("%+v\n%s", runs, out)
	}
}

// A message waits rightly while the turn before it asks the model again, also
// for a while after the model is back.
func TestAMessageMayWaitForARepeatedRequest(t *testing.T) {
	runs, out := replay(t, `{"seed":7105027,"clients":[{"id":"web-1","kind":"web"}],"steps":[
		{"at":5251,"do":"start","on":"web-1","chat":1,"text":"m3 [say]"},{"at":40578,"do":"outage","on":"provider","for":58842},
		{"at":41816,"do":"send","on":"web-1","chat":1,"text":"m9 [wait 2545]"},{"at":74315,"do":"send","on":"web-1","chat":1,"text":"m10 [wait 1275]"}]}`)
	if len(runs) != 1 || len(runs[0].Problems) > 0 {
		t.Errorf("%+v\n%s", runs, out)
	}
}
