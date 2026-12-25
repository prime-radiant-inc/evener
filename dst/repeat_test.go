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
