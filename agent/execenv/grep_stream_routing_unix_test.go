//go:build linux || darwin

package execenv

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// The rg routing must not depend on reported size or on #4568's capture bound:
// ripgrep's --max-filesize is metadata-based, so a stream that stats small —
// a FIFO, /proc/kmsg — is searched to its end, and a named target bypasses
// the flag outright. The targets that must never reach rg are a named
// non-regular file, a search rooted inside a pseudo-filesystem root, and a
// file named inside one (the /proc/kmsg class: a deliberate request, bounded
// by the native arm's per-file read cap instead of rg's unbounded read).
// Every case here keeps rg "installed" through the lookPath seam and proves
// the routing with the argv recorder: rg is invoked zero times.
func TestGrepNeverHandsStreamsToRipgrep(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	stream := filepath.Join(root, "stream")
	if err := syscall.Mkfifo(stream, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pseudo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pseudo", "keep.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, filepath.Join(root, "pseudo"))
	rec := &grepArgvRecorder{}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.EnvPolicy = EnvPolicyNone
	env.commandFactory = rec
	env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }

	// A named FIFO routes native and is refused by the type check without a
	// writer ever appearing.
	got, err := env.Grep(t.Context(), "needle", stream, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("named FIFO = %q, want no matches from a stream entry", got)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("named FIFO went to ripgrep: argv calls = %d, want 0", rec.argvCalls)
	}

	// A search rooted inside a pseudo root routes native and still searches.
	got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pseudo"), "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.FromSlash("pseudo/keep.txt"); got != want {
		t.Fatalf("pseudo-rooted search = %q, want %q", got, want)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("pseudo-rooted search went to ripgrep: argv calls = %d, want 0", rec.argvCalls)
	}

	// A file named inside a pseudo root — the /proc/kmsg class — routes
	// native and is still read, bounded by the per-file cap.
	got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pseudo", "keep.txt"), "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if want := "1:needle"; got != want {
		t.Fatalf("file named inside a pseudo root = %q, want %q", got, want)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("file named inside a pseudo root went to ripgrep: argv calls = %d, want 0", rec.argvCalls)
	}
}

// A symlink alias can spell pseudo-filesystem content as an ordinary path —
// /tmp/proc-alias -> /proc makes /tmp/proc-alias/version stat as a small
// regular file — so the routing classifies what the target resolves to as
// well as how it is spelled (#4574 round 3, MEDIUM). The aliased target
// still gets searched, by the native arm, bounded by its read cap; and a
// directory symlink in a walked tree contributes nothing: fs.WalkDir does
// not descend through one, so the walk cannot reach pseudo content behind
// an alias either.
func TestGrepResolvesPseudoRootAliasesWhenRouting(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	for _, dir := range []string{"pseudo", "plain"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "pseudo", "keep.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plain", "keep2.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Join(root, "pseudo"), alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "plain"), filepath.Join(root, "plainlink")); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, filepath.Join(root, "pseudo"))

	aliased := filepath.Join(alias, "keep.txt")
	if !grepTakesNativeArm(aliased) {
		t.Fatalf("grepTakesNativeArm(%q) = false, want the resolved pseudo path to route native", aliased)
	}

	rec := &grepArgvRecorder{}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.EnvPolicy = EnvPolicyNone
	env.commandFactory = rec
	env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }

	// Ripgrep is installed and never invoked: the resolved target is
	// pseudo-rooted, and the native arm still reads it through the alias.
	got, err := env.Grep(t.Context(), "needle", aliased, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("aliased pseudo target went to ripgrep: argv calls = %d, want 0", rec.argvCalls)
	}
	if want := "1:needle"; got != want {
		t.Fatalf("aliased pseudo target = %q, want %q from the native arm reading through the alias", got, want)
	}

	// A walk over the tree cannot reach pseudo content behind the alias:
	// the stubbed pseudo root is skipped at its real name, and no directory
	// symlink — alias or plainlink — is descended through.
	got, err = env.Grep(t.Context(), "needle", root, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.FromSlash("plain/keep2.txt"); got != want {
		t.Fatalf("walk over symlinked aliases = %q, want only %q", got, want)
	}
}

// The kernel's own /proc behind a symlink, the reviewer's exact fixture.
// Classifying needs no privilege — resolving and stat'ing the alias never
// reads the file, which is what makes kmsg, root-only to read, safe to
// classify.
func TestGrepResolvesAProcAliasWhenRouting(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc exists only on Linux")
	}
	t.Parallel()
	alias := filepath.Join(t.TempDir(), "proc-alias")
	if err := os.Symlink("/proc", alias); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{filepath.Join(alias, "kmsg"), filepath.Join(alias, "version")} {
		if !grepTakesNativeArm(target) {
			t.Errorf("grepTakesNativeArm(%q) = false, want the aliased /proc path to route native", target)
		}
	}
}
