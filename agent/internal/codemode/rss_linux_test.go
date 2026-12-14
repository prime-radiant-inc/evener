//go:build linux

package codemode

import (
	"os"
	"slices"
	"testing"
)

func TestProcChildIndexIncludesCurrentProcess(t *testing.T) {
	t.Parallel()

	parent, pid := os.Getppid(), os.Getpid()
	if children := readProcChildIndex()[parent]; !slices.Contains(children, pid) {
		t.Fatalf("process %d missing from children of %d: %v", pid, parent, children)
	}
}
