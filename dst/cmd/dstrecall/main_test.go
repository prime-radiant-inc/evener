package main

import (
	"math"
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
