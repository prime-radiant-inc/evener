package agent

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestScanWorkspace_BreadthFirstRoundRobin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create 10 early directories ("fat0".."fat9") with 25 files each (250 total > maxEntries=200).
	for d := range 10 {
		for f := range 25 {
			touchFile(t, filepath.Join(dir, fmt.Sprintf("fat%d", d), fmt.Sprintf("f%02d.go", f)), "package fat\n")
		}
	}

	// Late sibling directories and root files that depth-first traversal starves.
	touchFile(t, filepath.Join(dir, "cmd", "evener", "main.go"), "package main\n")
	touchFile(t, filepath.Join(dir, "llm", "client.go"), "package llm\n")
	touchFile(t, filepath.Join(dir, "server", "handler.go"), "package server\n")
	touchFile(t, filepath.Join(dir, "server", "routes.go"), "package server\n")
	touchFile(t, filepath.Join(dir, "Makefile"), "all:\n\t@echo ok\n")
	touchFile(t, filepath.Join(dir, "zz-top.go"), "package root\n")

	ws := ScanWorkspace(dir)

	// Every top-level directory, its early round-robin children, and root files survive.
	for _, want := range []string{
		"  cmd/",
		"    evener/",
		"  llm/",
		"    client.go",
		"  server/",
		"    handler.go, routes.go",
		"  Makefile, zz-top.go",
		"  fat9/",
		"f00.go",
	} {
		if !strings.Contains(ws.Tree, want) {
			t.Errorf("tree missing %q:\n%s", want, ws.Tree)
		}
	}

	// Fat directories hit the cap before reaching their last file.
	if strings.Contains(ws.Tree, "f24.go") {
		t.Errorf("tree should have truncated fat directory tail f24.go:\n%s", ws.Tree)
	}

	// Truncation footer names partially-expanded fat directories, not fully-expanded siblings.
	lines := strings.Split(ws.Tree, "\n")
	footer := lines[len(lines)-1]
	if !strings.Contains(footer, "truncated") {
		t.Fatalf("expected truncation footer, got %q", footer)
	}
	for d := range 10 {
		wantDir := fmt.Sprintf("fat%d/", d)
		if !strings.Contains(footer, wantDir) {
			t.Errorf("truncation footer missing partially-expanded %q: %q", wantDir, footer)
		}
	}
	for _, fullDir := range []string{"llm/", "server/"} {
		if strings.Contains(footer, fullDir) {
			t.Errorf("truncation footer should not name fully-expanded %q: %q", fullDir, footer)
		}
	}

	t.Run("nested fat early directory with 250 files across 10 subdirs", func(t *testing.T) {
		t.Parallel()
		nested := t.TempDir()
		for s := range 10 {
			for f := range 25 {
				touchFile(t, filepath.Join(nested, "agent", fmt.Sprintf("sub%d", s), fmt.Sprintf("f%02d.go", f)), "package agent\n")
			}
		}
		touchFile(t, filepath.Join(nested, "cmd", "main.go"), "package main\n")
		touchFile(t, filepath.Join(nested, "llm", "client.go"), "package llm\n")
		touchFile(t, filepath.Join(nested, "server", "srv.go"), "package server\n")
		touchFile(t, filepath.Join(nested, "Makefile"), "all:\n")

		got := ScanWorkspace(nested)
		for _, want := range []string{"  agent/", "  cmd/", "  llm/", "  server/", "  Makefile", "    main.go", "    client.go", "    srv.go"} {
			if !strings.Contains(got.Tree, want) {
				t.Errorf("tree missing %q:\n%s", want, got.Tree)
			}
		}
		lines := strings.Split(got.Tree, "\n")
		footer := lines[len(lines)-1]
		if !strings.Contains(footer, "agent/") || strings.Contains(footer, "server/") {
			t.Errorf("unexpected truncation footer %q", footer)
		}
	})

	t.Run("truncation footer caps named partial directories at 12", func(t *testing.T) {
		t.Parallel()
		many := t.TempDir()
		for d := range 14 {
			for f := range 20 {
				touchFile(t, filepath.Join(many, fmt.Sprintf("p%02d", d), fmt.Sprintf("f%02d.go", f)), "package p\n")
			}
		}
		got := ScanWorkspace(many)
		lines := strings.Split(got.Tree, "\n")
		footer := lines[len(lines)-1]
		if !strings.Contains(footer, "p11/") {
			t.Errorf("expected 12th partial dir p11/ in footer, got %q", footer)
		}
		if strings.Contains(footer, "p12/") || strings.Contains(footer, "p13/") {
			t.Errorf("expected partial dirs beyond 12 to be collapsed in footer, got %q", footer)
		}
	})
}

func TestScanWorkspace_TreeOrderEmission(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	touchFile(t, filepath.Join(dir, "a", "sub", "deep.go"), "package sub\n")
	touchFile(t, filepath.Join(dir, "a", "a1.go"), "package a\n")
	touchFile(t, filepath.Join(dir, "a", "a2.go"), "package a\n")
	touchFile(t, filepath.Join(dir, "b", "b1.go"), "package b\n")
	touchFile(t, filepath.Join(dir, "b", "b2.go"), "package b\n")
	touchFile(t, filepath.Join(dir, "root.go"), "package root\n")

	ws := ScanWorkspace(dir)
	want := strings.Join([]string{
		dir + "/",
		"  a/",
		"    sub/",
		"      deep.go",
		"    a1.go, a2.go",
		"  b/",
		"    b1.go, b2.go",
		"  root.go",
	}, "\n")
	if ws.Tree != want {
		t.Fatalf("tree emission mismatch:\ngot:\n%s\n\nwant:\n%s", ws.Tree, want)
	}
}

// Not parallel: wraps package-level workspaceReadDir seam to verify depth-1 is not visited on depth-0 overflow.
func TestScanWorkspace_TopLevelOverflow(t *testing.T) {
	dir := t.TempDir()
	const extra = 17
	for i := range maxEntries + extra {
		touchFile(t, filepath.Join(dir, fmt.Sprintf("d%03d", i), "child.txt"), "x")
	}

	var readDirs []string
	origReadDir := workspaceReadDir
	t.Cleanup(func() { workspaceReadDir = origReadDir })
	workspaceReadDir = func(p string) ([]os.DirEntry, error) {
		readDirs = append(readDirs, p)
		return origReadDir(p)
	}

	entries, truncated := walkTree(dir, maxEntries)
	if !truncated {
		t.Fatalf("expected truncated=true on top-level overflow")
	}
	if len(entries) != maxEntries {
		t.Fatalf("len(entries) = %d, want %d", len(entries), maxEntries)
	}
	if len(readDirs) != 1 || readDirs[0] != dir {
		t.Fatalf("expected only root %q to be read on top-level overflow, got %v", dir, readDirs)
	}

	ws := ScanWorkspace(dir)
	if !strings.Contains(ws.Tree, "d000/") || !strings.Contains(ws.Tree, fmt.Sprintf("d%03d/", maxEntries-1)) {
		t.Errorf("missing expected top-level dirs within cap:\n%s", ws.Tree)
	}
	if strings.Contains(ws.Tree, fmt.Sprintf("d%03d/", maxEntries)) {
		t.Errorf("top-level dir beyond cap should not appear:\n%s", ws.Tree)
	}
	if !strings.Contains(ws.Tree, "truncated") {
		t.Errorf("missing truncation marker:\n%s", ws.Tree)
	}
	lines := strings.Split(ws.Tree, "\n")
	footer := lines[len(lines)-1]
	if !strings.Contains(footer, strconv.Itoa(extra)) {
		t.Errorf("truncation footer missing confirmed top-level omission count %d: %q", extra, footer)
	}
}

func TestScanWorkspace_CapBoundaryTruncationAccuracy(t *testing.T) {
	t.Parallel()

	t.Run("exact fit at depth 0 with no eligible children is not truncated", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "empty_dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		touchFile(t, filepath.Join(dir, "a.go"), "x")
		touchFile(t, filepath.Join(dir, "b.go"), "x")

		entries, truncated := walkTree(dir, 3)
		if len(entries) != 3 || truncated {
			t.Fatalf("got len=%d truncated=%v, want len=3 truncated=false", len(entries), truncated)
		}
	})

	t.Run("exact fit at depth 0 with eligible child marks truncated", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		touchFile(t, filepath.Join(dir, "has_child", "nested.go"), "x")
		touchFile(t, filepath.Join(dir, "a.go"), "x")
		touchFile(t, filepath.Join(dir, "b.go"), "x")

		entries, truncated := walkTree(dir, 3)
		if len(entries) != 3 || !truncated {
			t.Fatalf("got len=%d truncated=%v, want len=3 truncated=true", len(entries), truncated)
		}
	})

	t.Run("leaf dir at cap boundary only counts eligible children", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		// Walk depths: l1=0, l2=1, l3=2, deep.txt=3 (>maxFileDepth).
		touchFile(t, filepath.Join(dir, "l1", "l2", "l3", "deep.txt"), "x")

		entries, truncated := walkTree(dir, 3)
		if len(entries) != 3 || truncated {
			t.Fatalf("got len=%d truncated=%v, want len=3 truncated=false", len(entries), truncated)
		}

		// Adding a depth-3 directory (<=maxDirDepth) makes it an eligible unseen child.
		if err := os.Mkdir(filepath.Join(dir, "l1", "l2", "l3", "l4"), 0o755); err != nil {
			t.Fatal(err)
		}
		entries, truncated = walkTree(dir, 3)
		if len(entries) != 3 || !truncated {
			t.Fatalf("with depth-3 dir: got len=%d truncated=%v, want len=3 truncated=true", len(entries), truncated)
		}
	})
}

// Not parallel: overrides package-level workspaceReadDir seam to inject EACCES on one subdir.
func TestScanWorkspace_UnreadableSubdir(t *testing.T) {
	dir := t.TempDir()
	touchFile(t, filepath.Join(dir, "alpha", "a.go"), "package alpha\n")
	touchFile(t, filepath.Join(dir, "blocked", "secret.go"), "package blocked\n")
	touchFile(t, filepath.Join(dir, "omega", "z.go"), "package omega\n")

	blockedPath := filepath.Join(dir, "blocked")
	origReadDir := workspaceReadDir
	t.Cleanup(func() { workspaceReadDir = origReadDir })
	workspaceReadDir = func(p string) ([]os.DirEntry, error) {
		if p == blockedPath {
			return nil, &fs.PathError{Op: "open", Path: p, Err: syscall.EACCES}
		}
		return origReadDir(p)
	}

	ws := ScanWorkspace(dir)
	for _, want := range []string{"alpha/", "a.go", "blocked/", "omega/", "z.go"} {
		if !strings.Contains(ws.Tree, want) {
			t.Errorf("tree missing %q:\n%s", want, ws.Tree)
		}
	}
	if strings.Contains(ws.Tree, "secret.go") {
		t.Errorf("unreadable subdir contents leaked into tree:\n%s", ws.Tree)
	}
	if strings.Contains(ws.Tree, "truncated") {
		t.Errorf("unreadable subdir should not mark tree truncated:\n%s", ws.Tree)
	}
}

func TestScanWorkspace_Deterministic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for d := range 8 {
		for f := range 35 {
			touchFile(t, filepath.Join(dir, fmt.Sprintf("pkg%d", d), fmt.Sprintf("file_%02d.go", f)), "package p\n")
		}
	}
	touchFile(t, filepath.Join(dir, "server", "main.go"), "package main\n")
	touchFile(t, filepath.Join(dir, "go.mod"), "module example.com/det\n")

	first := ScanWorkspace(dir)
	for i := range 10 {
		got := ScanWorkspace(dir)
		if got != first {
			t.Fatalf("iteration %d differed from first scan:\ngot:\n%s\n\nwant:\n%s", i, got.Tree, first.Tree)
		}
	}
}
