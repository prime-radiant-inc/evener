package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"testing"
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
	for _, kind := range []string{"missed", "harness", "start", "spin"} {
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
