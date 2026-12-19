package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMCPWorkingDirPreservesExactDirectoryName(t *testing.T) {
	parent := t.TempDir()
	const dirName = "project "
	if err := os.Mkdir(filepath.Join(parent, dirName), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.Mkdir(filepath.Join(parent, "  "), 0o755); err != nil {
		t.Fatalf("Mkdir whitespace: %v", err)
	}
	t.Chdir(parent)

	opts := mcpCommonOptions{dir: dirName}
	got, err := opts.workingDir()
	if err != nil {
		t.Fatalf("workingDir: %v", err)
	}
	want := filepath.Join(parent, dirName)
	if got != want {
		t.Fatalf("workingDir(%q) = %q, want %q", dirName, got, want)
	}
	if err := opts.validateExplicitDir(); err != nil {
		t.Fatalf("validateExplicitDir(%q): %v", dirName, err)
	}

	whitespace := mcpCommonOptions{dir: "  "}
	got, err = whitespace.workingDir()
	if err != nil {
		t.Fatalf("workingDir whitespace: %v", err)
	}
	if wantWS := filepath.Join(parent, "  "); got != wantWS {
		t.Fatalf("workingDir(whitespace) = %q, want %q", got, wantWS)
	}
}
