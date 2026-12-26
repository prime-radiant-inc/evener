package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// needs skips a test on a machine that lacks a tool.
func needs(t *testing.T, tool string) {
	t.Helper()
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("%s is not on PATH", tool)
	}
}

// TestUndoReachesEmbeddedFiles checks that a patch counts whatever it changes
// in the product: a program with the repair still in it would pass for one
// without.
func TestUndoReachesEmbeddedFiles(t *testing.T) {
	needs(t, "patch")
	root := t.TempDir()
	t.Chdir(root)
	write := func(name, text string) {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	change := func(name string) string {
		return fmt.Sprintf("--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1 @@\n-new\n+old\n", name)
	}
	write("agent/system.tmpl", "new\n")
	write("undo.patch", change("agent/system.tmpl"))
	overlay := map[string]string{}
	first, clients, err := undo(overlay, filepath.Join(root, "work"), "undo.patch", nil)
	if err != nil || clients {
		t.Fatalf("clients %v, %v", clients, err)
	}
	if text, _ := os.ReadFile(overlay[filepath.Join(root, "agent", "system.tmpl")]); string(text) != "old\n" {
		t.Errorf("the program gets %q", text)
	}
	write("agent/other.tmpl", "new\n")
	write("other.patch", change("agent/other.tmpl"))
	if second, _, err := undo(overlay, filepath.Join(root, "work"), "other.patch", nil); err != nil || second == first {
		t.Errorf("two patches have one name: %s, %v", second, err)
	}
	write("outside.patch", change("../outside"))
	if _, _, err := undo(overlay, filepath.Join(root, "work"), "outside.patch", nil); err == nil {
		t.Error("a patch reaches a file outside of the checkout")
	}
}
