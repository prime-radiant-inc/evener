package dst_test

import (
	"cmp"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
		"a client that is a path":           {plan: strings.ReplaceAll(good, "web-1", "../../web-1")},
		"a client with the name of another": {plan: strings.ReplaceAll(good, "web-1", "hub")},
		"a field that nobody reads":         {plan: strings.Replace(good, `"seed"`, `"sed":2,"seed"`, 1)},
		"a step that does not exist":        {plan: plan("web-1", `,{"at":200,"do":"dance"}`)},
		"a mode that does not exist":        {plan: plan("web-1", `,{"at":200,"do":"cut","on":"web-1","mode":"silnt"}`)},
		"a step on somebody who is absent":  {plan: plan("web-1", `,{"at":200,"do":"cut","on":"web-2"}`)},
		"a step on somebody it cannot hit":  {plan: plan("web-1", `,{"at":200,"do":"kill","on":"provider"}`)},
		"a chat that nobody began":          {plan: plan("web-1", `,{"at":200,"do":"open","on":"web-1","chat":2}`)},
		"work that the model does not know": {plan: strings.Replace(good, "[say]", "[rn 5]", 1)},
		"a moment that does not exist":      {plan: plan("web-1", `,{"at":200,"do":"hold","when":{"on":"daemon","from":"sayd"}}`)},
		"results that cannot be written":    {plan: good, args: []string{"-results", "/dev/full"}},
		"a film of two runs":                {plan: good, args: []string{"-n", "2", "-film", "/dev/null"}},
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
