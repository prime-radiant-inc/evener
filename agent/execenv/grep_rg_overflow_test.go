package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/searchresult"
)

// rgOrderFixture writes a fake rg that emits one content-mode `--null` record
// per path, in the order given — standing in for ripgrep's parallel
// file-completion order.
func rgOrderFixture(t *testing.T, dir string, paths []string) string {
	t.Helper()
	var buf bytes.Buffer
	for _, p := range paths {
		buf.WriteString(p)
		buf.WriteString("\x001:NEEDLE" + strings.Repeat("n", 200) + "\n")
	}
	return rgStreamFixture(t, dir, "rg", buf.Bytes())
}

// Different emission orders may retain different subsets. Every order must
// respect the byte budget and disclose truncation.
func TestGrepOverflowIsBoundedAndDisclosedWhateverTheEmissionOrder(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 512)
	root := t.TempDir()
	const files = 12
	paths := make([]string, 0, files)
	for i := 1; i <= files; i++ {
		path := filepath.Join(root, fmt.Sprintf("f%02d.txt", i))
		if err := os.WriteFile(path, []byte("NEEDLE\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	ascending := append([]string(nil), paths...)
	descending := append([]string(nil), paths...)
	slices.Reverse(descending)

	run := func(rg string) string {
		env := NewLocalExecutionEnvironment(root)
		defer env.Cleanup()
		env.lookPath = func(name string) (string, error) {
			if name != "rg" {
				return "", errors.New("unexpected lookup " + name)
			}
			return rg, nil
		}
		out, err := env.Grep(context.Background(), "NEEDLE", root, "", false, 3, "content")
		if err != nil {
			t.Fatalf("Grep: %v", err)
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		order []string
	}{
		{"ascending", ascending},
		{"descending", descending},
	} {
		out := run(rgOrderFixture(t, t.TempDir(), tc.order))
		entries, notes := searchresult.Split(out)
		if len(entries) > 2*grepRetainedBytes {
			t.Errorf("%s emission retained %d bytes of entries under a %d-byte budget",
				tc.name, len(entries), grepRetainedBytes)
		}
		if !strings.Contains(notes, "retained-output cap") {
			t.Errorf("%s emission did not disclose the byte truncation: %q", tc.name, out)
		}
	}
}

// An ancestor .gitignore is outside the native walker's search base. Overflow
// must retain ripgrep's exclusions rather than rerun the native walker.
func TestGrepOverflowKeepsRipgrepsExclusions(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 256)

	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "kept.txt"), []byte("NEEDLE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "excluded.txt"), []byte("NEEDLE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRootGitignore(t, root, "excluded.txt\n")
	// The fake rg emits only the kept file's record, flooded past the budget —
	// the shape of a real rg that honored the ancestor .gitignore.
	record := []byte(filepath.Join(sub, "kept.txt") + "\x001:NEEDLE\n")
	rg, _ := floodFixture(t, t.TempDir(), "rg", record, 4096)
	env := rgFakeRgEnv(t, root, rg)

	got, err := env.Grep(context.Background(), "NEEDLE", sub, "", false, 100, "content")
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if strings.Contains(got, "excluded.txt") {
		t.Fatalf("an overflow result surfaced a file ripgrep excludes: %q", got)
	}
	if !strings.Contains(got, "retained-output cap") {
		t.Fatalf("an overflow result did not disclose the byte truncation: %q", got)
	}
}
