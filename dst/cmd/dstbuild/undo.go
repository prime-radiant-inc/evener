package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var patched = regexp.MustCompile(`(?m)^(?:\+\+\+ b|--- a)/(\S+)`)

// clientTrees hold the product code that the client hosts bundle.
var clientTrees = []string{"cmd/evener-hub/frontend", "appwire-client/typescript", "mobile-native", "ios"}

// undo applies a patch without touching the checkout: Go files are replaced
// through the overlay, client sources in a copy of their trees under
// work/src, which the client hosts bundle when EVENER_SRC names it.
func undo(overlay map[string]string, work, patch string) error {
	text, err := os.ReadFile(patch)
	if err != nil {
		return err
	}
	dir := filepath.Join(work, "undo")
	src := filepath.Join(work, "src")
	for _, d := range []string{dir, src} {
		if err := os.RemoveAll(d); err != nil {
			return err
		}
	}
	clients := false
	seen := map[string]bool{}
	for _, m := range patched.FindAllStringSubmatch(string(text), -1) {
		name := m[1]
		if seen[name] {
			continue
		}
		seen[name] = true
		for _, t := range clientTrees {
			clients = clients || strings.HasPrefix(name, t+"/")
		}
		abs, err := filepath.Abs(name)
		if err != nil {
			return err
		}
		from := abs
		if o, ok := overlay[abs]; ok {
			from = o
		}
		b, err := os.ReadFile(from)
		if os.IsNotExist(err) {
			continue // the patch brings it back
		}
		if err != nil {
			return err
		}
		to := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			return err
		}
	}
	if err := apply(dir, patch); err != nil {
		return err
	}
	for name := range seen {
		abs, _ := filepath.Abs(name)
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		overlay[abs] = filepath.Join(dir, name)
		if _, err := os.Stat(overlay[abs]); os.IsNotExist(err) {
			overlay[abs] = "" // the patch removes it
		}
	}
	if !clients {
		return nil
	}
	for _, t := range clientTrees {
		if err := linkTree(t, filepath.Join(src, t)); err != nil {
			return err
		}
	}
	for name := range seen {
		to := filepath.Join(src, name)
		if err := os.Remove(to); err != nil && !os.IsNotExist(err) {
			return err
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func apply(dir, patch string) error {
	patch, err := filepath.Abs(patch)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(context.Background(), "patch", "-p1", "--no-backup-if-mismatch", "-s", "-E", "-i", patch)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("undo: %w: %s", err, out)
	}
	return nil
}

// linkTree copies a source tree with hard links. Installed packages and build
// results are shared through symbolic links.
func linkTree(from, to string) error {
	from, err := filepath.Abs(from)
	if err != nil {
		return err
	}
	return filepath.WalkDir(from, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(to, rel)
		if d.Name() == "node_modules" || d.Name() == ".build" {
			if err := os.Symlink(path, dest); err != nil {
				return err
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return os.MkdirAll(dest, 0o755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(target, dest)
		}
		return os.Link(path, dest)
	})
}
