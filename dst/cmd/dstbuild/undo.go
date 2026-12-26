package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

var patched = regexp.MustCompile(`(?m)^(?:\+\+\+ b|--- a)/(\S+)`)

// clientTrees hold the product code that the client hosts bundle.
var clientTrees = []string{"cmd/evener-hub/frontend", "appwire-client/typescript", "ios"}

// undo applies a patch without touching the checkout: Go files, and what they
// embed, are replaced through the overlay, client sources in a copy of their trees under
// work/src, which the client hosts bundle when EVENER_SRC names it. A patch that
// changes client sources is named in the file src/undone, by the hash that undo
// returns, so that the program built with it finds them. With m,
// what the patch changes in a Go file counts how often it runs.
func undo(overlay map[string]string, work, patch string, m *marks) (id string, clients bool, err error) {
	text, err := os.ReadFile(patch)
	if err != nil {
		return "", false, err
	}
	id = fmt.Sprintf("%x", sha256.Sum256(text))
	dir := filepath.Join(work, "undo")
	src := filepath.Join(work, "src")
	for _, d := range []string{dir, src} {
		if err := os.RemoveAll(d); err != nil {
			return "", false, err
		}
	}
	seen := map[string]bool{}
	before := map[string]string{}
	for _, m := range patched.FindAllStringSubmatch(string(text), -1) {
		name := m[1]
		if seen[name] {
			continue
		}
		seen[name] = true
		if !filepath.IsLocal(name) {
			return "", false, fmt.Errorf("the patch changes %s, which is not below the checkout", name)
		}
		clients = clients || inClients(name)
		abs, err := filepath.Abs(name)
		if err != nil {
			return "", false, err
		}
		from := abs
		if o, ok := overlay[abs]; ok {
			from = o
		}
		before[name] = from
		b, err := os.ReadFile(from)
		if os.IsNotExist(err) {
			before[name] = os.DevNull
			continue // the patch brings it back
		}
		if err != nil {
			return "", false, err
		}
		to := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return "", false, err
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			return "", false, err
		}
	}
	if err := apply(dir, patch); err != nil {
		return "", false, err
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		abs, _ := filepath.Abs(name)
		if inClients(name) && !strings.HasSuffix(name, ".go") {
			continue
		}
		overlay[abs] = filepath.Join(dir, name)
		if _, err := os.Stat(overlay[abs]); os.IsNotExist(err) {
			overlay[abs] = "" // the patch removes it
		} else if m != nil && strings.HasSuffix(name, ".go") {
			if err := m.markGo(name, before[name], overlay[abs]); err != nil {
				return "", false, err
			}
		}
	}
	if !clients {
		return id, false, nil
	}
	if m != nil {
		after := map[string]string{}
		for name := range seen {
			if ext := filepath.Ext(name); ext == ".ts" || ext == ".tsx" {
				if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
					after[name] = filepath.Join(dir, name)
				}
			}
		}
		if err := m.markClients(before, after); err != nil {
			return "", false, err
		}
	}
	for _, t := range clientTrees {
		if err := linkTree(t, filepath.Join(src, t)); err != nil {
			return "", false, err
		}
	}
	for name := range seen {
		to := filepath.Join(src, name)
		if err := os.Remove(to); err != nil && !os.IsNotExist(err) {
			return "", false, err
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return "", false, err
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			return "", false, err
		}
	}
	if err := inHost(slices.Collect(maps.Keys(seen)), src); err != nil {
		return "", false, err
	}
	return id, true, os.WriteFile(filepath.Join(src, "undone"), []byte(id), 0o644)
}

func inClients(name string) bool {
	return slices.ContainsFunc(clientTrees, func(tree string) bool { return strings.HasPrefix(name, tree+"/") })
}

// inHost refuses a patch of nothing but iPhone code that the iPhone host does
// not contain, such as a screen: the program would be the one with the fix.
func inHost(names []string, src string) error {
	if slices.ContainsFunc(names, func(name string) bool { return !strings.HasPrefix(name, "ios/") }) {
		return nil
	}
	var sums []string
	for _, root := range []string{".", src} {
		out, err := exec.CommandContext(context.Background(), "python3", "dst/clients/ios/kit/assemble.py", "--digest", "dst/clients/ios/kit", filepath.Join(root, "ios", "Packages")).Output()
		if err != nil {
			return fmt.Errorf("the sources of the iPhone host: %w", err)
		}
		sums = append(sums, string(out))
	}
	if sums[0] == sums[1] {
		return errors.New("the patch changes only iPhone code that the iPhone host does not contain")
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

// linkTree copies a source tree, with hard links where the disk allows it. Installed packages and build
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
		if err := os.Link(path, dest); !errors.Is(err, syscall.EXDEV) {
			return err
		}
		b, err := os.ReadFile(path) // work is on another disk
		if err != nil {
			return err
		}
		return os.WriteFile(dest, b, 0o644)
	})
}
