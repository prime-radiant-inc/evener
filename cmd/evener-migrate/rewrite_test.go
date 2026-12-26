package migrate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRewriteLegacyPaths_RewritesTextFile(t *testing.T) {
	dst := t.TempDir()
	old := filepath.Join(t.TempDir(), "legacy-root") // any distinct absolute string works as "old"
	nw := filepath.Join(t.TempDir(), "new-root")

	target := filepath.Join(dst, "known_marketplaces.json")
	body := `{"acme":{"installLocation":"` + old + `/marketplaces/acme"}}`
	if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if err := rewriteLegacyPaths(dst, old, nw, &stdout); err != nil {
		t.Fatalf("rewriteLegacyPaths: %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"acme":{"installLocation":"` + nw + `/marketplaces/acme"}}`
	if string(got) != want {
		t.Fatalf("rewritten content = %q, want %q", got, want)
	}
	if !strings.Contains(stdout.String(), "rewrote 1 path reference(s) in "+target) {
		t.Fatalf("stdout = %q, want a log line naming the file and count", stdout.String())
	}
}

func TestRewriteLegacyPaths_LeavesBinaryFileUntouched(t *testing.T) {
	dst := t.TempDir()
	old := filepath.Join(t.TempDir(), "legacy-root")
	nw := filepath.Join(t.TempDir(), "new-root")

	target := filepath.Join(dst, "index.db")
	// A NUL byte anywhere in the sniff window marks this as binary.
	body := append([]byte(old+"/some/path\x00binary-tail"), 0, 1, 2, 3)
	if err := os.WriteFile(target, body, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if err := rewriteLegacyPaths(dst, old, nw, &stdout); err != nil {
		t.Fatalf("rewriteLegacyPaths: %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("binary file was modified: got %q, want unchanged %q", got, body)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want no rewrite logged for a binary file", stdout.String())
	}
}

func TestRewriteLegacyPaths_SkipsGitDirectories(t *testing.T) {
	dst := t.TempDir()
	old := filepath.Join(t.TempDir(), "legacy-root")
	nw := filepath.Join(t.TempDir(), "new-root")

	repo := filepath.Join(dst, "marketplaces", "acme")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A tracked-looking file with a legacy path reference: must not be
	// touched, since it lives inside a git-managed working tree.
	tracked := filepath.Join(repo, "marketplace.json")
	body := `{"note":"` + old + `/somewhere"}`
	if err := os.WriteFile(tracked, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// Something living inside .git itself, in case the walk ever reaches it.
	gitInternal := filepath.Join(repo, ".git", "config")
	if err := os.WriteFile(gitInternal, []byte(old+"/somewhere"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if err := rewriteLegacyPaths(dst, old, nw, &stdout); err != nil {
		t.Fatalf("rewriteLegacyPaths: %v", err)
	}

	got, err := os.ReadFile(tracked)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("file inside git-managed tree was modified: got %q, want unchanged %q", got, body)
	}
	gitGot, err := os.ReadFile(gitInternal)
	if err != nil {
		t.Fatal(err)
	}
	if string(gitGot) != old+"/somewhere" {
		t.Fatalf(".git internal file was modified: got %q", gitGot)
	}
}

func TestRewriteLegacyPaths_SkipsFilesOverSizeCap(t *testing.T) {
	dst := t.TempDir()
	old := filepath.Join(t.TempDir(), "legacy-root")
	nw := filepath.Join(t.TempDir(), "new-root")

	target := filepath.Join(dst, "huge.jsonl")
	body := old + "/x " + strings.Repeat("a", maxRewriteFileSize+1)
	if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if err := rewriteLegacyPaths(dst, old, nw, &stdout); err != nil {
		t.Fatalf("rewriteLegacyPaths: %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("oversized file was modified")
	}
}

func TestRewriteLegacyPaths_IdempotentSecondRun(t *testing.T) {
	dst := t.TempDir()
	old := filepath.Join(t.TempDir(), "legacy-root")
	nw := filepath.Join(t.TempDir(), "new-root")

	target := filepath.Join(dst, "meta.json")
	body := `{"cwd":"` + old + `/proj"}`
	if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	var first bytes.Buffer
	if err := rewriteLegacyPaths(dst, old, nw, &first); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if !strings.Contains(first.String(), "rewrote 1 path reference(s)") {
		t.Fatalf("first pass stdout = %q, want a rewrite logged", first.String())
	}

	var second bytes.Buffer
	if err := rewriteLegacyPaths(dst, old, nw, &second); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if second.Len() != 0 {
		t.Fatalf("second pass stdout = %q, want no further rewrites (idempotent)", second.String())
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"cwd":"` + nw + `/proj"}`
	if string(got) != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
}

func TestRewriteLegacyPaths_SkipsSymlinks(t *testing.T) {
	dst := t.TempDir()
	old := filepath.Join(t.TempDir(), "legacy-root")
	nw := filepath.Join(t.TempDir(), "new-root")

	outside := filepath.Join(t.TempDir(), "outside.txt")
	body := old + "/somewhere"
	if err := os.WriteFile(outside, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dst, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	var stdout bytes.Buffer
	if err := rewriteLegacyPaths(dst, old, nw, &stdout); err != nil {
		t.Fatalf("rewriteLegacyPaths: %v", err)
	}

	got, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("symlink target was modified: got %q, want unchanged %q", got, body)
	}
}

func legacyRewriteDirs(t *testing.T) (dst, oldRoot, newRoot string) {
	t.Helper()
	return t.TempDir(), filepath.Join(t.TempDir(), "legacy-root"), filepath.Join(t.TempDir(), "new-root")
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func runRewriteLegacyPaths(t *testing.T, dst, oldRoot, newRoot string) (string, error) {
	t.Helper()
	var stdout bytes.Buffer
	err := rewriteLegacyPaths(dst, oldRoot, newRoot, &stdout)
	return stdout.String(), err
}

func TestRewriteLegacyPaths(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "rewrites text file",
			run: func(t *testing.T) {
				dst, old, nw := legacyRewriteDirs(t)
				target := filepath.Join(dst, "known_marketplaces.json")
				writeTestFile(t, target, []byte(`{"acme":{"installLocation":"`+old+`/marketplaces/acme"}}`))
				stdout, err := runRewriteLegacyPaths(t, dst, old, nw)
				if err != nil {
					t.Fatalf("rewriteLegacyPaths: %v", err)
				}
				want := `{"acme":{"installLocation":"` + nw + `/marketplaces/acme"}}`
				if got := readTestFile(t, target); got != want {
					t.Fatalf("rewritten content = %q, want %q", got, want)
				}
				if !strings.Contains(stdout, "rewrote 1 path reference(s) in "+target) {
					t.Fatalf("stdout = %q, want a log line naming the file and count", stdout)
				}
			},
		},
		{
			name: "leaves binary file untouched",
			run: func(t *testing.T) {
				dst, old, nw := legacyRewriteDirs(t)
				target := filepath.Join(dst, "index.db")
				// A NUL byte anywhere in the sniff window marks this as binary.
				body := append([]byte(old+"/some/path\x00binary-tail"), 0, 1, 2, 3)
				writeTestFile(t, target, body)
				stdout, err := runRewriteLegacyPaths(t, dst, old, nw)
				if err != nil {
					t.Fatalf("rewriteLegacyPaths: %v", err)
				}
				if got := readTestFile(t, target); got != string(body) {
					t.Fatalf("binary file was modified: got %q, want unchanged %q", got, body)
				}
				if stdout != "" {
					t.Fatalf("stdout = %q, want no rewrite logged for a binary file", stdout)
				}
			},
		},
		{
			name: "skips git directories",
			run: func(t *testing.T) {
				dst, old, nw := legacyRewriteDirs(t)
				repo := filepath.Join(dst, "marketplaces", "acme")
				makeTestDir(t, filepath.Join(repo, ".git"))
				tracked := filepath.Join(repo, "marketplace.json")
				body := `{"note":"` + old + `/somewhere"}`
				writeTestFile(t, tracked, []byte(body))
				gitInternal := filepath.Join(repo, ".git", "config")
				writeTestFile(t, gitInternal, []byte(old+"/somewhere"))
				if _, err := runRewriteLegacyPaths(t, dst, old, nw); err != nil {
					t.Fatalf("rewriteLegacyPaths: %v", err)
				}
				if got := readTestFile(t, tracked); got != body {
					t.Fatalf("file inside git-managed tree was modified: got %q, want unchanged %q", got, body)
				}
				if got := readTestFile(t, gitInternal); got != old+"/somewhere" {
					t.Fatalf(".git internal file was modified: got %q", got)
				}
			},
		},
		{
			name: "skips files over size cap",
			run: func(t *testing.T) {
				dst, old, nw := legacyRewriteDirs(t)
				target := filepath.Join(dst, "huge.jsonl")
				body := old + "/x " + strings.Repeat("a", maxRewriteFileSize+1)
				writeTestFile(t, target, []byte(body))
				if _, err := runRewriteLegacyPaths(t, dst, old, nw); err != nil {
					t.Fatalf("rewriteLegacyPaths: %v", err)
				}
				if got := readTestFile(t, target); got != body {
					t.Fatal("oversized file was modified")
				}
			},
		},
		{
			name: "idempotent second run",
			run: func(t *testing.T) {
				dst, old, nw := legacyRewriteDirs(t)
				target := filepath.Join(dst, "meta.json")
				writeTestFile(t, target, []byte(`{"cwd":"`+old+`/proj"}`))
				first, err := runRewriteLegacyPaths(t, dst, old, nw)
				if err != nil {
					t.Fatalf("first pass: %v", err)
				}
				if !strings.Contains(first, "rewrote 1 path reference(s)") {
					t.Fatalf("first pass stdout = %q, want a rewrite logged", first)
				}
				second, err := runRewriteLegacyPaths(t, dst, old, nw)
				if err != nil {
					t.Fatalf("second pass: %v", err)
				}
				if second != "" {
					t.Fatalf("second pass stdout = %q, want no further rewrites (idempotent)", second)
				}
				want := `{"cwd":"` + nw + `/proj"}`
				if got := readTestFile(t, target); got != want {
					t.Fatalf("content = %q, want %q", got, want)
				}
			},
		},
		{
			name: "skips symlinks",
			run: func(t *testing.T) {
				dst, old, nw := legacyRewriteDirs(t)
				outside := filepath.Join(t.TempDir(), "outside.txt")
				body := old + "/somewhere"
				writeTestFile(t, outside, []byte(body))
				if err := os.Symlink(outside, filepath.Join(dst, "link.txt")); err != nil {
					t.Skipf("symlinks unsupported: %v", err)
				}
				if _, err := runRewriteLegacyPaths(t, dst, old, nw); err != nil {
					t.Fatalf("rewriteLegacyPaths: %v", err)
				}
				if got := readTestFile(t, outside); got != body {
					t.Fatalf("symlink target was modified: got %q, want unchanged %q", got, body)
				}
			},
		},
		{
			name: "missing root errors",
			run: func(t *testing.T) {
				missing := filepath.Join(t.TempDir(), "does-not-exist")
				if _, err := runRewriteLegacyPaths(t, missing, "/old", "/new"); err == nil {
					t.Fatal("rewriteLegacyPaths on non-existent dir should error")
				}
			},
		},
		{
			name: "read-only target errors",
			run: func(t *testing.T) {
				dst, old, nw := legacyRewriteDirs(t)
				target := filepath.Join(dst, "readonly.json")
				writeTestFile(t, target, []byte(`{"path":"`+old+`/data"}`))
				if err := os.Chmod(target, 0o444); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(target, 0o644) })
				if _, err := runRewriteLegacyPaths(t, dst, old, nw); err == nil {
					t.Fatal("rewriteLegacyPaths on read-only file should error")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

func TestLooksBinary(t *testing.T) {
	large := bytes.Repeat([]byte("a"), binarySniffWindow+100)
	withNUL := append([]byte(nil), large...)
	withNUL[binarySniffWindow] = 0
	tests := []struct {
		name string
		data []byte
		want bool
	}{
		{name: "invalid UTF-8", data: []byte{0xfe, 0xff}, want: true},
		{name: "large valid UTF-8", data: large, want: false},
		{name: "NUL past sniff window", data: withNUL, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := looksBinary(tc.data); got != tc.want {
				t.Fatalf("looksBinary(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
