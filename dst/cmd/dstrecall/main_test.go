package main

import (
	"math"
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
