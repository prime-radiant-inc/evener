//go:build darwin

package codemode

import (
	"errors"
	"os"
	"testing"
)

func TestParseDarwinPSOutput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		out  string
		want int64
		err  error
	}{
		{"root alone", "  10     1   4\n", 4 << 10, nil},
		{"every generation of children", "10 1 4\n11 10 8\n12 11 16\n13 10 32\n", 60 << 10, nil},
		{"children listed before their parent", "12 11 16\n11 10 8\n10 1 4\n", 28 << 10, nil},
		{"unrelated processes and the parent", "1 0 1024\n10 1 4\n20 1 512\n21 20 256\n", 4 << 10, nil},
		{"unreadable lines", "PID PPID RSS\n10 1 4\n\n11 10\n12 10 many\n13 10 8\n", 12 << 10, nil},
		{"processes that name each other as parent", "10 11 4\n11 10 8\n", 12 << 10, nil},
		{"root missing", "11 10 8\n", 0, os.ErrProcessDone},
		{"no output", "", 0, os.ErrProcessDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseDarwinPSOutput([]byte(tc.out), 10)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("resident bytes = %d, %v, want %d, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestMeasureSubtreeRSSOfThisProcess(t *testing.T) {
	t.Parallel()
	// A running Go test binary is resident in more than a megabyte.
	if got, err := measureSubtreeRSS(os.Getpid()); err != nil || got < 1<<20 {
		t.Fatalf("resident bytes = %d, %v, want this process's memory", got, err)
	}
}
