package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFindingKeepsEveryBitOfItsSeed(t *testing.T) {
	f, err := readFinding([]byte(`{"plan":{"seed":18446744073709551615}}`))
	if err != nil || f.seed != math.MaxUint64 {
		t.Fatalf("seed %d, %v", f.seed, err)
	}
	for _, line := range []string{`{"plan":{}}`, `{"plan":{"seed":18446744073709551616}}`, `{"plan":{"seed":-1}}`} {
		if f, err := readFinding([]byte(line)); err == nil {
			t.Errorf("%s has seed %d", line, f.seed)
		}
	}
}

// A run that ended before its checks says nothing about the repair.
func TestARunWithoutItsChecksIsNotSilence(t *testing.T) {
	for _, kind := range []string{"missed", "start", "spin"} {
		f, err := readFinding([]byte(`{"plan":{"seed":1},"hits":{"0":1},"problems":[{"kind":"` + kind + `"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if became := f.became(regexp.MustCompile("^lost"), true); became != notDone {
			t.Errorf("%s: %s", kind, became)
		}
	}
}

// A loop that never rests ends the run at once. For the plan that is kept for
// it that is the report.
func TestALoopIsTheReportOfThePlanThatGuardsAgainstIt(t *testing.T) {
	f, err := readFinding([]byte(`{"plan":{"seed":1},"problems":[{"kind":"spin"},{"kind":"missed"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for guards, want := range map[string]string{"^(spin|stuck)": reports, "^stuck": notDone, "": notDone} {
		if became := f.became(regexp.MustCompile(guards), true); became != want {
			t.Errorf("%q: %s", guards, became)
		}
	}
}

// A defect that shows in a run without one of its steps is not known to be the
// one that the plan is kept for.
func TestAReportWithoutAStepOfThePlanIsNone(t *testing.T) {
	for problems, want := range map[string]string{
		`{"kind":"lost"}`:                   reports,
		`{"kind":"lost"},{"kind":"missed"}`: notDone,
		`{"kind":"missed"},{"kind":"lost"}`: notDone,
		`{"kind":"lost"},{"kind":"spin"}`:   notDone,
	} {
		f, err := readFinding([]byte(`{"plan":{"seed":1},"hits":{"0":1},"problems":[` + problems + `]}`))
		if err != nil {
			t.Fatal(err)
		}
		if became := f.became(regexp.MustCompile("^lost"), true); became != want {
			t.Errorf("%s: %s", problems, became)
		}
	}
}

// What the simulator itself broke off shows nothing, whatever it had reported
// until then: its lack may have brought that about.
func TestARunThatTheSimulatorCutOffIsNoReport(t *testing.T) {
	for _, line := range []string{
		`{"plan":{"seed":1},"hits":{"0":1},"problems":[{"kind":"lost"},{"kind":"harness"}]}`,
		`{"plan":{"seed":1},"hits":{"0":1},"problems":[{"kind":"spin"},{"kind":"harness"}]}`,
		`{"plan":{"seed":1},"hits":{"0":1},"problems":[{"kind":"lost"}],"died":"no result"}`,
		`{"plan":{"seed":1},"hits":{"0":1},"died":"no result"}`,
	} {
		f, err := readFinding([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		if became := f.became(regexp.MustCompile("^(lost|spin|harness)"), true); !strings.HasPrefix(became, cutOff) {
			t.Errorf("%s: %s", line, became)
		}
	}
}

// simulator writes a program that stands in for the simulator: it answers every
// plan of a directory, or every seed, with what is given here.
func simulator(t *testing.T, outcomes ...string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "dst")
	script := `#!/bin/sh
n=8 seed=1
while [ $# -gt 0 ]; do
	case $1 in -results) file=$2 ;; -n) n=$2 ;; -seed) seed=$2 ;; esac
	shift
done
i=0
while [ $i -lt $n ]; do
	case $((i % ` + strconv.Itoa(len(outcomes)) + `)) in
`
	var cases strings.Builder
	for i, x := range outcomes {
		fmt.Fprintf(&cases, "\t%d) what='%s' ;;\n", i, x)
	}
	script += cases.String() + `	esac
	echo "{\"plan\":{\"seed\":$((seed + i))}$what}" >>"$file"
	i=$((i + 1))
done
exit 1
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestASearchCountsNoRunThatTheSimulatorCutOff(t *testing.T) {
	const (
		fine   = ``
		lost   = `,"problems":[{"kind":"lost"}]`
		loop   = `,"problems":[{"kind":"spin"}]`
		full   = `,"problems":[{"kind":"lost"},{"kind":"harness"}]`
		failed = `,"died":"no result"`
	)
	for name, x := range map[string]struct {
		undone, clean       []string
		hits, off, doubtful int
	}{
		"a problem":                              {[]string{lost, fine}, []string{fine}, 2, 0, 0},
		"an endless loop":                        {[]string{loop, fine}, []string{fine}, 2, 0, 0},
		"cut off":                                {[]string{full, failed}, []string{fine}, 0, 4, 0},
		"cut off beside a problem":               {[]string{full, lost}, []string{fine}, 2, 2, 0},
		"both programs":                          {[]string{lost, fine}, []string{fine, lost}, 0, 0, 2},
		"the clean program is cut off":           {[]string{lost, fine}, []string{fine, full}, 0, 2, 0},
		"the clean program ends":                 {[]string{lost, fine}, []string{failed}, 0, 2, 0},
		"the clean program is cut off and fails": {[]string{lost, fine}, []string{failed, lost}, 0, 0, 2},
	} {
		o := options{clean: simulator(t, x.clean...), out: t.TempDir(), n: 4, jobs: 1, seed: 1, limit: time.Hour, count: true}
		v := o.search(program{name: "case", dir: t.TempDir(), bin: simulator(t, x.undone...), env: os.Environ()})
		if v.BuildErr != "" || v.Seeds != 4 || v.Hits != x.hits || v.Found != (x.hits > 0) || v.CutOff != x.off || v.Doubtful != x.doubtful || len(v.AlsoNow) != x.doubtful {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

// A case that is searched without its marks, or with a part of its fix still in,
// is measured for less than it seems to be.
func TestAProgramSaysWhatItLacks(t *testing.T) {
	dir := t.TempDir()
	builder := `#!/bin/sh
marks=
while [ $# -gt 0 ]; do
	case $1 in -marks) marks=1 ;; -work) work=$2 ;; esac
	shift
done
mkdir -p "$work/src"
[ -z "$marks" ] || [ -n "$MARKABLE" ] || exit 1
echo '["a.go:1"]' >"$work/marks.json"
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(builder), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	change := "--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1 @@\n-new\n+old\n"
	program, phone := fmt.Sprintf(change, "hub/server.go"), fmt.Sprintf(change, "ios/A.swift")
	for _, x := range []struct {
		patch, markable string
		notes           int
	}{{program, "1", 0}, {program, "", 1}, {program + phone, "1", 1}, {program + phone, "", 2}} {
		t.Setenv("MARKABLE", x.markable)
		patch := filepath.Join(t.TempDir(), "undo.patch")
		if err := os.WriteFile(patch, []byte(x.patch), 0o600); err != nil {
			t.Fatal(err)
		}
		o := options{clean: simulator(t, ""), out: t.TempDir(), clients: "web", n: 1, jobs: 1, limit: time.Hour}
		p := o.build("case", patch)
		if p.err != "" || len(p.notes) != x.notes {
			t.Errorf("%q, markable %q: %d notes %q, %s", x.patch, x.markable, len(p.notes), p.notes, p.err)
		}
		p.bin = o.clean
		if v := o.search(p); len(v.Notes) != x.notes {
			t.Errorf("the verdict has the notes %q", v.Notes)
		}
	}
}

func TestOnlyNamesWhatIsThere(t *testing.T) {
	o := options{only: "b,c"}
	if names, err := o.chosen([]string{"a", "b"}); err == nil {
		t.Errorf("%v, though there is no c", names)
	}
	o.only = "b"
	if names, err := o.chosen([]string{"a", "b"}); err != nil || len(names) != 1 || names[0] != "b" {
		t.Errorf("%v, %v", names, err)
	}
}

// A file that Go embeds is as much a part of the program as its source: with the
// clean program the repair would still be in.
func TestAPatchOfAnEmbeddedFileNeedsItsOwnProgram(t *testing.T) {
	for name, want := range map[string][3]bool{
		"hub/server.go":                          {true, false, false},
		"agent/prompts/system.md.tmpl":           {true, false, false},
		"cmd/evener-hub/frontend/embed.go":       {true, false, false},
		"cmd/evener-hub/frontend/src/main.tsx":   {false, false, true},
		"appwire-client/typescript/client.ts":    {false, false, true},
		"ios/Packages/EvenerKit/Sources/A.swift": {false, true, false},
	} {
		patch := fmt.Sprintf("--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1 @@\n-new\n+old\n", name)
		var got [3]bool
		if got[0], got[1], got[2] = touches([]byte(patch)); got != want {
			t.Errorf("%s: program, iPhone, other clients: %v, want %v", name, got, want)
		}
	}
}

// A step that finds nobody fails a plan that is kept. In one that a seed has
// drawn it is only mentioned, so that mark must not come along into dst/plans.
func TestNoKeptPlanIsStillDrawn(t *testing.T) {
	files, err := filepath.Glob("../../plans/*.json")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var p struct{ Drawn bool }
		if err := json.Unmarshal(b, &p); err != nil || p.Drawn {
			t.Errorf("%s: drawn %v, %v", file, p.Drawn, err)
		}
	}
}
