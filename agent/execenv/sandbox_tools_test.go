package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// symlinkDiagRe extracts the named component and its resolved target from a
// symlinkDenialDiagnostic message (`"<component>" is a symlink to "<target>"`),
// so tests can assert on exactly which path the diagnostic named rather than
// substring-matching a message whose full quoted component path legitimately
// contains ancestor directory names as leading segments.
var symlinkDiagRe = regexp.MustCompile(`"([^"]+)" is a symlink to "([^"]+)"`)

// sandboxedModes are the three enforced modes M2 must satisfy.
var sandboxedModes = []sandbox.Mode{sandbox.ModeReadOnly, sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted}

func mustDenied(t *testing.T, err error, whatf string, args ...any) {
	t.Helper()
	what := fmt.Sprintf(whatf, args...)
	if err == nil {
		t.Fatalf("%s: expected a denial, got nil", what)
	}
	if _, ok := errors.AsType[*sandbox.DeniedError](err); !ok {
		t.Fatalf("%s: expected *sandbox.DeniedError, got %T: %v", what, err, err)
	}
}

// TestReadFileRefusesProcEnviron is the named containment hole: reading evener's own
// /proc/<pid>/environ must be denied in every sandboxed mode (it would otherwise
// leak evener's provider API key).
func TestReadFileRefusesProcEnviron(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, _, _ := sandboxedEnv(t, mode)
			for _, p := range []string{
				fmt.Sprintf("/proc/%d/environ", os.Getpid()),
				"/proc/self/environ",
				"/proc/1/environ",
			} {
				_, err := env.ReadFile(p, nil, nil)
				mustDenied(t, err, "read_file(%q) under %v", p, mode)
			}
		})
	}
}

// TestRestrictedConfinesReads: restricted confines file-tool reads to the
// worktree (a sibling-directory read is refused), while read-only/workspace-write
// allow an out-of-worktree, non-denylisted read.
func TestRestrictedConfinesReads(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, _ := sandboxedEnv(t, mode)
			sibling := filepath.Join(home, "sibling.txt")
			if err := os.WriteFile(sibling, []byte("neighbor data\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			out, err := env.ReadFile(sibling, nil, nil)
			if mode == sandbox.ModeRestricted {
				mustDenied(t, err, "restricted read_file of a sibling dir")
				return
			}
			if err != nil {
				t.Fatalf("%v: out-of-worktree non-denylisted read should be allowed: %v", mode, err)
			}
			if !strings.Contains(out, "neighbor data") {
				t.Errorf("%v: read returned %q", mode, out)
			}
		})
	}
}

// TestReadFileSymlinkOutRefused: a symlink whose target is outside the worktree is
// refused in every sandboxed mode (the sandbox never follows a symlink).
func TestReadFileSymlinkOutRefused(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnv(t, mode)
			secret := filepath.Join(home, "target.txt")
			if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(worktree, "innocent.txt")
			if err := os.Symlink(secret, link); err != nil {
				t.Fatal(err)
			}
			_, err := env.ReadFile(link, nil, nil)
			mustDenied(t, err, "%v read_file through an out-of-tree symlink", mode)
		})
	}
}

// TestSymlinkDenialNamesComponentAndTarget: a symlink-refusal denial's message
// must name the actual symlinked path component and either its resolved target
// or a scoping suggestion — not just the requested path's basename, which for a
// component-in-the-middle symlink names the wrong thing entirely and gives the
// model no way to retry successfully.
func TestSymlinkDenialNamesComponentAndTarget(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnv(t, mode)
			secretDir := filepath.Join(home, "secret-target-dir")
			if err := os.MkdirAll(secretDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(secretDir, "leaf.txt"), []byte("hi\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// linked-component is a symlink INSIDE the worktree, pointing at
			// secretDir; the read targets a file beneath it, so the denied path's
			// own basename ("leaf.txt") names the wrong thing — the symlinked
			// component is "linked-component".
			link := filepath.Join(worktree, "linked-component")
			if err := os.Symlink(secretDir, link); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(link, "leaf.txt")

			_, err := env.ReadFile(target, nil, nil)
			mustDenied(t, err, "%v read through a symlinked component", mode)
			var denied *sandbox.DeniedError
			if !errors.As(err, &denied) {
				t.Fatalf("expected *sandbox.DeniedError, got %T", err)
			}
			if strings.Contains(denied.Reason, "leaf.txt") {
				t.Errorf("%v: message should not merely name the requested path's basename: %q", mode, denied.Reason)
			}
			if !strings.Contains(denied.Reason, "linked-component") {
				t.Errorf("%v: message should name the symlinked component %q: %q", mode, "linked-component", denied.Reason)
			}
			if !strings.Contains(denied.Reason, secretDir) {
				t.Errorf("%v: message should state the symlink's resolved target %q: %q", mode, secretDir, denied.Reason)
			}
		})
	}
}

// TestSymlinkDenialIgnoresAncestorSymlink: the diagnostic must anchor its walk at
// the sandbox's granted root, not filesystem "/". A granted root commonly sits
// under a symlinked ANCESTOR (macOS /var → /private/var, a symlinked $HOME) that
// the confined resolver deliberately TOLERATES (see TestReadToleratesSymlinkedAncestor
// below) — only a symlink COMPONENT INSIDE the root causes a denial. If the
// diagnostic walked from "/" it would report that tolerated, irrelevant ancestor
// symlink instead of the real in-root offender.
func TestSymlinkDenialIgnoresAncestorSymlink(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			realParent := filepath.Join(base, "real")
			worktreeReal := filepath.Join(realParent, "project")
			if err := os.MkdirAll(worktreeReal, 0o755); err != nil {
				t.Fatal(err)
			}
			// ancestor-link → realParent: a symlinked ANCESTOR of the root, tolerated
			// by the confined resolver, so the granted root itself is spelled through
			// this symlink (as it is whenever the session cwd is a symlinked path).
			ancestorLink := filepath.Join(base, "ancestor-link")
			if err := os.Symlink(realParent, ancestorLink); err != nil {
				t.Fatal(err)
			}
			worktree := filepath.Join(ancestorLink, "project")

			fileTool := sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{worktree}}
			if mode == sandbox.ModeRestricted {
				fileTool = sandbox.AccessScope{
					Read:       sandbox.ReadWorktreeOnly,
					ReadRoots:  []string{worktree},
					WriteRoots: []string{worktree},
				}
			}
			env := NewLocalExecutionEnvironment(worktree)
			env.Sandbox = &sandbox.ResolvedPolicy{Mode: mode, Backend: sandbox.BackendBwrap, FileTool: fileTool}
			t.Cleanup(env.Cleanup)

			// The actual offender: a symlink COMPONENT strictly INSIDE the root.
			secretDir := filepath.Join(base, "secret-target-dir")
			if err := os.MkdirAll(secretDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(secretDir, "leaf.txt"), []byte("hi\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(worktreeReal, "linked-component")
			if err := os.Symlink(secretDir, link); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(worktree, "linked-component", "leaf.txt")

			_, err := env.ReadFile(target, nil, nil)
			mustDenied(t, err, "%v read through a symlinked component inside the root", mode)
			var denied *sandbox.DeniedError
			if !errors.As(err, &denied) {
				t.Fatalf("expected *sandbox.DeniedError, got %T", err)
			}
			// Extract exactly which component the message claims is the symlink and
			// what it resolves to, rather than substring-matching: the full quoted
			// component path legitimately CONTAINS "ancestor-link" as a leading path
			// segment (it's part of the root's own spelling), so a bare
			// strings.Contains("ancestor-link") check cannot distinguish "correctly
			// named linked-component, whose path happens to run through
			// ancestor-link" from "incorrectly named ancestor-link itself".
			m := symlinkDiagRe.FindStringSubmatch(denied.Reason)
			if m == nil {
				t.Fatalf("%v: message does not match the expected symlink-naming shape: %q", mode, denied.Reason)
			}
			namedComponent, resolvedTarget := m[1], m[2]
			if filepath.Base(namedComponent) != "linked-component" {
				t.Errorf("%v: named component = %q, want basename \"linked-component\" (not the tolerated ancestor symlink): %q", mode, namedComponent, denied.Reason)
			}
			if resolvedTarget != secretDir {
				t.Errorf("%v: resolved target = %q, want %q: %q", mode, resolvedTarget, secretDir, denied.Reason)
			}
		})
	}
}

// TestReadToleratesSymlinkedAncestor: when a granted root sits under a SYMLINKED
// ancestor (macOS /var → /private/var, a symlinked $HOME or project parent), an
// in-root file must be BOTH readable and writable. Reads anchor at the cached root
// fd the same way writes do — tolerating a symlinked ANCESTOR of the root while
// still refusing a symlink COMPONENT inside the root (the escape vector). This
// guards the read/write asymmetry where the from-"/" no-symlink walk refused any
// symlinked ancestor of a read target, leaving in-root files writable but not
// readable.
func TestReadToleratesSymlinkedAncestor(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			realParent := filepath.Join(base, "real")
			worktreeReal := filepath.Join(realParent, "project")
			if err := os.MkdirAll(worktreeReal, 0o755); err != nil {
				t.Fatal(err)
			}
			// link → realParent, so link/project reaches the real worktree through a
			// symlinked path component (the ancestor).
			if err := os.Symlink(realParent, filepath.Join(base, "link")); err != nil {
				t.Fatal(err)
			}
			worktree := filepath.Join(base, "link", "project")

			// The granted root retains the symlinked ancestor, as it does when the
			// session cwd is itself a symlinked path (openRootDir follows the symlink
			// once to open the root; enforcement anchors there).
			fileTool := sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{worktree}}
			if mode == sandbox.ModeRestricted {
				fileTool = sandbox.AccessScope{
					Read:       sandbox.ReadWorktreeOnly,
					ReadRoots:  []string{worktree},
					WriteRoots: []string{worktree},
				}
			}
			env := NewLocalExecutionEnvironment(worktree)
			env.Sandbox = &sandbox.ResolvedPolicy{Mode: mode, Backend: sandbox.BackendBwrap, FileTool: fileTool}
			t.Cleanup(env.Cleanup)

			target := filepath.Join(worktree, "note.txt")
			if _, err := env.WriteFile(target, "under a symlinked ancestor\n"); err != nil {
				t.Fatalf("%v: in-root write under a symlinked ancestor should succeed: %v", mode, err)
			}
			out, err := env.ReadFile(target, nil, nil)
			if err != nil {
				t.Fatalf("%v: in-root read under a symlinked ancestor should succeed: %v", mode, err)
			}
			if !strings.Contains(out, "under a symlinked ancestor") {
				t.Errorf("%v: read returned %q", mode, out)
			}

			// A symlink COMPONENT inside the root is still refused: tolerance is for
			// ancestors of the root, never for a symlink within it.
			secret := filepath.Join(base, "secret.txt")
			if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(secret, filepath.Join(worktreeReal, "escape.txt")); err != nil {
				t.Fatal(err)
			}
			_, eerr := env.ReadFile(filepath.Join(worktree, "escape.txt"), nil, nil)
			mustDenied(t, eerr, "%v read through a symlink component inside the root", mode)
		})
	}
}

// TestResolvedPolicyToleratesSymlinkedAncestor guards the macOS write-denial fix
// at the layer it lives: unlike TestReadToleratesSymlinkedAncestor (which hand-
// builds a policy whose roots retain the symlinked spelling), this resolves the
// policy through sandbox.Resolve, so ClassifyWorkspace CANONICALIZES the writable
// root (link → realdir, the /var → /private/var analogue) while the env still
// spells targets through the symlinked ancestor. In-root reads and writes must
// succeed, an out-of-worktree write must be denied, and an in-root symlink
// component must still be refused.
func TestResolvedPolicyToleratesSymlinkedAncestor(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			realParent := filepath.Join(base, "realdir")
			home := filepath.Join(base, "home")
			for _, d := range []string{realParent, home} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(realParent, filepath.Join(base, "link")); err != nil {
				t.Fatal(err)
			}
			worktree := filepath.Join(base, "link", "wt")
			if err := os.MkdirAll(worktree, 0o755); err != nil {
				t.Fatal(err)
			}
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, sbTestHost(home), worktree)
			if err != nil {
				t.Fatalf("Resolve(%v): %v", mode, err)
			}
			if !strings.Contains(rp.FileTool.WriteRoots[0], "realdir") {
				t.Fatalf("expected a canonicalized write root, got %v", rp.FileTool.WriteRoots)
			}
			env := NewLocalExecutionEnvironment(worktree)
			env.Sandbox = &rp
			t.Cleanup(env.Cleanup)

			target := filepath.Join(worktree, "note.txt")
			if _, err := env.WriteFile(target, "hi\n"); err != nil {
				t.Fatalf("%v: in-root write under a symlinked ancestor should succeed: %v", mode, err)
			}
			if out, err := env.ReadFile(target, nil, nil); err != nil || !strings.Contains(out, "hi") {
				t.Fatalf("%v: in-root read should succeed: out=%q err=%v", mode, out, err)
			}

			// Out-of-worktree write stays denied (containment not weakened).
			_, werr := env.WriteFile(filepath.Join(home, "evil.txt"), "x")
			mustDenied(t, werr, "%v out-of-worktree write under a symlinked ancestor", mode)

			// A symlink COMPONENT inside the root is still refused.
			secret := filepath.Join(base, "secret.txt")
			if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(secret, filepath.Join(realParent, "wt", "escape.txt")); err != nil {
				t.Fatal(err)
			}
			_, eerr := env.ReadFile(filepath.Join(worktree, "escape.txt"), nil, nil)
			mustDenied(t, eerr, "%v read through an in-root symlink component", mode)
		})
	}
}

// TestListDirRestrictedAndDenylist: list_dir cannot escape the worktree under
// restricted, and cannot enumerate a denylisted directory in any mode.
func TestListDirRestrictedAndDenylist(t *testing.T) {
	t.Parallel()

	t.Run("restricted-escape", func(t *testing.T) {
		t.Parallel()
		env, home, _ := sandboxedEnv(t, sandbox.ModeRestricted)
		if err := os.MkdirAll(filepath.Join(home, "elsewhere"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := env.ListDirectory(filepath.Join(home, "elsewhere"), 1)
		mustDenied(t, err, "restricted list_dir outside the worktree")
	})

	t.Run("denylisted-proc", func(t *testing.T) {
		t.Parallel()
		for _, mode := range sandboxedModes {
			env, _, _ := sandboxedEnv(t, mode)
			_, err := env.ListDirectory("/proc", 1)
			mustDenied(t, err, "%v list_dir of /proc", mode)
		}
	})
}

// TestListDirSkipsMaskedEntries: listing a directory that contains a masked
// subtree (e.g. ~/.ssh under $HOME) never enumerates the masked entry.
func TestListDirSkipsMaskedEntries(t *testing.T) {
	t.Parallel()
	// read-only reads anywhere, so $HOME is listable; ~/.ssh under it must be
	// elided from the listing.
	env, home, _ := sandboxedEnv(t, sandbox.ModeReadOnly)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "visible.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ents, err := env.ListDirectory(home, 1)
	if err != nil {
		t.Fatalf("list_dir(home): %v", err)
	}
	sawVisible := false
	for _, e := range ents {
		if e.Name == ".ssh" {
			t.Errorf("list_dir enumerated the masked .ssh directory: %+v", e)
		}
		if e.Name == "visible.txt" {
			sawVisible = true
		}
	}
	if !sawVisible {
		t.Error("list_dir should still enumerate non-masked entries")
	}
}

// TestFileExistsDenylistedFalse: file_exists on a denylisted/secret path returns
// false without leaking existence, even though the file really exists on disk.
func TestFileExistsDenylistedFalse(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)

	ssh := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	realKey := filepath.Join(ssh, "id_rsa")
	if err := os.WriteFile(realKey, []byte("KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if env.FileExists(realKey) {
		t.Error("file_exists must return false for a denylisted path even when it exists")
	}
	if env.FileExists("/proc/1/environ") {
		t.Error("file_exists must return false for a pseudo-fs path")
	}

	// A real in-worktree file still reports true.
	realFile := filepath.Join(worktree, "here.txt")
	if err := os.WriteFile(realFile, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !env.FileExists(realFile) {
		t.Error("file_exists must return true for a real in-worktree file")
	}
}

// TestReadFileOffModeIdentical: a nil-policy env reproduces today's afero read
// (byte-identical, including the line-numbered formatting and image handling),
// and a sandboxed in-worktree read returns the SAME formatted output — the
// sandbox read path preserves the output contract.
func TestReadFileOffModeIdentical(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	target := filepath.Join(worktree, "hello.txt")
	content := "line one\nline two\nline three\n"
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	off := NewLocalExecutionEnvironment(worktree)
	offOut, err := off.ReadFile(target, nil, nil)
	if err != nil {
		t.Fatalf("off read: %v", err)
	}
	if !strings.Contains(offOut, "1\tline one") || !strings.Contains(offOut, "3\tline three") {
		t.Fatalf("off read did not produce today's line-numbered output: %q", offOut)
	}

	// The same file read under an enforced policy (rooted at the worktree) yields
	// identical formatted output.
	home := filepath.Dir(worktree)
	rp := resolvePolicy(t, sandbox.ModeWorkspaceWrite, home, worktree)
	sb := NewLocalExecutionEnvironment(worktree)
	sb.Sandbox = rp
	t.Cleanup(sb.Cleanup)
	sbOut, err := sb.ReadFile(target, nil, nil)
	if err != nil {
		t.Fatalf("sandboxed read: %v", err)
	}
	if sbOut != offOut {
		t.Errorf("sandboxed read output differs from off:\n off=%q\n  sb=%q", offOut, sbOut)
	}
}

// ---- Task 3: write surface (write_file, edit_file) ----

// TestReadOnlyDeniesWrites: read-only mode denies write_file and edit_file with a
// typed error (writes are tmp-only per the mode matrix).
func TestReadOnlyDeniesWrites(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	target := filepath.Join(worktree, "file.txt")

	_, werr := env.WriteFile(target, "content")
	mustDenied(t, werr, "read-only write_file")

	// Seed a file directly on disk so edit_file has something to open, then confirm
	// the edit itself is denied.
	if err := os.WriteFile(target, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, eerr := env.EditFile(target, "original", "changed", false)
	mustDenied(t, eerr, "read-only edit_file")
	// The on-disk bytes must be untouched.
	b, _ := os.ReadFile(target)
	if string(b) != "original\n" {
		t.Errorf("read-only edit_file mutated the file: %q", b)
	}
}

// TestWriteConfinedToWritableRoots: workspace-write and restricted confine writes
// to the worktree; a write outside it is refused, and an in-worktree write lands.
func TestWriteConfinedToWritableRoots(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnv(t, mode)

			// Outside the worktree → denied.
			outside := filepath.Join(home, "outside.txt")
			_, werr := env.WriteFile(outside, "nope")
			mustDenied(t, werr, "%v write outside worktree", mode)
			if _, err := os.Stat(outside); err == nil {
				t.Errorf("%v: denied write must not create the file", mode)
			}

			// Inside the worktree (with a fresh subdir) → allowed and readable back.
			target := filepath.Join(worktree, "sub", "made.txt")
			if _, err := env.WriteFile(target, "hello sandbox\n"); err != nil {
				t.Fatalf("%v: in-worktree write should succeed: %v", mode, err)
			}
			got, err := os.ReadFile(target)
			if err != nil || string(got) != "hello sandbox\n" {
				t.Fatalf("%v: wrote bytes not found: got %q err %v", mode, got, err)
			}
		})
	}
}

// TestWriteFileReachesSessionScratch: the per-session scratch directory
// (sandbox.SessionScratch, provisioned by EnableSandbox and exported to spawned
// processes as $TMPDIR/$EVENER_SCRATCH_DIR) must also be writable AND readable back
// through the file tools in every enforced mode — docs/internals/sandbox-internals.md documents
// "temp only" (read-only) and "worktree + temp" (workspace-write/restricted) as
// part of the file-tool grant, not just the kernel-wrapped spawned-process layer.
// Regression coverage for kata g8q6: a model's write_file into its own session
// scratch dir was denied because ResolvedPolicy.FileTool never carried the
// concrete scratch path (Resolve runs before NewSessionScratch creates it).
func TestWriteFileReachesSessionScratch(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, _, _ := sandboxedEnv(t, mode)
			tmp, err := sandbox.NewSessionScratch("")
			if err != nil {
				t.Fatalf("NewSessionScratch: %v", err)
			}
			env.ownedScratch = tmp
			granted := env.Sandbox.WithSessionScratch(tmp.Dir)
			env.Sandbox = &granted

			target := filepath.Join(tmp.Dir, "scratch.txt")
			if _, err := env.WriteFile(target, "hello scratch\n"); err != nil {
				t.Fatalf("%v: write_file to the session's own scratch dir should succeed: %v", mode, err)
			}
			got, err := env.ReadFile(target, nil, nil)
			if err != nil || !strings.Contains(got, "hello scratch") {
				t.Fatalf("%v: read_file of the just-written scratch file failed: got %q err %v", mode, got, err)
			}
		})
	}
}

// TestEditFileSandboxedPreservesContract: edit_file under sandbox reads via the fd,
// applies the same fuzzy/uniqueness logic, and writes back atomically.
func TestEditFileSandboxedPreservesContract(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	target := filepath.Join(worktree, "code.go")
	if err := os.WriteFile(target, []byte("func A() {}\nfunc B() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := env.EditFile(target, "func B() {}", "func C() {}", false); err != nil {
		t.Fatalf("sandboxed edit_file: %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "func A() {}\nfunc C() {}\n" {
		t.Errorf("edit_file result = %q", got)
	}

	// Non-unique old_string is still rejected under sandbox.
	if err := os.WriteFile(target, []byte("dup\ndup\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := env.EditFile(target, "dup", "x", false); err == nil {
		t.Error("sandboxed edit_file must still reject a non-unique old_string")
	}
}

// TestWriteOffModeIdentical: a nil-policy write reproduces today's afero write.
func TestWriteOffModeIdentical(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	target := filepath.Join(worktree, "out.txt")
	off := NewLocalExecutionEnvironment(worktree)
	msg, err := off.WriteFile(target, "abc")
	if err != nil {
		t.Fatalf("off write: %v", err)
	}
	if !strings.Contains(msg, "wrote 3 bytes") {
		t.Errorf("off write summary = %q", msg)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "abc" {
		t.Errorf("off write content = %q", got)
	}
}

// TestRemoveMissingParentIsNoop: a sandboxed apply_patch delete of a target whose
// PARENT directory does not exist is a no-op success, matching off-mode's
// best-effort delete — a raw ENOENT/ENOTDIR must not fail the whole apply_patch.
// A genuine policy denial (outside the writable root) is still surfaced.
func TestRemoveMissingParentIsNoop(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)

	// Parent directory absent → target already gone → no error.
	if err := env.RemovePath(filepath.Join(worktree, "no", "such", "dir", "file.txt")); err != nil {
		t.Errorf("delete with an absent parent dir should be a no-op: %v", err)
	}
	// Target absent but parent present → also a no-op.
	if err := env.RemovePath(filepath.Join(worktree, "gone.txt")); err != nil {
		t.Errorf("delete of an absent target should be a no-op: %v", err)
	}
	// An existing in-root file is actually removed.
	f := filepath.Join(worktree, "real.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.RemovePath(f); err != nil {
		t.Fatalf("delete of an existing in-root file: %v", err)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Errorf("delete did not remove the file: stat err=%v", err)
	}
	// Outside the writable root → genuine denial, never a swallowed no-op.
	mustDenied(t, env.RemovePath(filepath.Join(home, "outside.txt")), "delete outside the writable root")
}

// TestRemoveNonEmptyDirSurfacesFailure pins issue #2376 on the sandboxed path: a
// delete of a NONEMPTY directory is a real filesystem failure (unlinkat EISDIR,
// then AT_REMOVEDIR ENOTEMPTY), not absence. It must surface as an error and leave
// the directory on disk rather than reporting the path as applied. An empty
// directory still removes (TestRemoveEmptyDirSurvivesUnlinkPermission covers that).
func TestRemoveNonEmptyDirSurfacesFailure(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	dir := filepath.Join(worktree, "full")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "child.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.RemovePath(dir); err == nil {
		t.Fatal("delete of a nonempty directory reported success")
	}
	if _, err := os.Stat(filepath.Join(dir, "child.txt")); err != nil {
		t.Errorf("a failed delete must leave the nonempty directory in place: %v", err)
	}
}

// ---- Task 4: browse surface (glob, grep) ----

// TestGlobRestrictedOutsideRefused: under restricted, a glob base outside the
// worktree is refused.
func TestGlobRestrictedOutsideRefused(t *testing.T) {
	t.Parallel()
	env, home, _ := sandboxedEnv(t, sandbox.ModeRestricted)
	if err := os.WriteFile(filepath.Join(home, "x.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := env.Glob(t.Context(), "*.txt", home)
	mustDenied(t, err, "restricted glob outside worktree")
}

// TestGlobSymlinkNoEscape: a glob that would traverse a symlink out of the root
// yields no out-of-root match.
func TestGlobSymlinkNoEscape(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	outside := filepath.Join(home, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "loot.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(worktree, "link")); err != nil {
		t.Fatal(err)
	}
	// An in-worktree file so the glob has a legitimate match too.
	if err := os.WriteFile(filepath.Join(worktree, "real.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	matches, err := env.Glob(t.Context(), "**/*.txt", worktree)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	for _, m := range matches {
		if strings.Contains(m, "loot.txt") || strings.Contains(m, "outside") {
			t.Errorf("glob escaped through a symlink: %q", m)
		}
	}
}

// TestGlobSkipsMaskedMatches: a glob over an allowed base that contains a masked
// subtree never returns a match from the masked subtree (the load-bearing
// post-filter), while still returning non-masked matches.
func TestGlobSkipsMaskedMatches(t *testing.T) {
	t.Parallel()
	env, home, _ := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", "vault"))
	vault := filepath.Join(home, "vault")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "secret.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "visible.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	matches, err := env.Glob(t.Context(), "**/*.txt", home)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	sawVisible := false
	for _, m := range matches {
		if strings.Contains(m, "vault") {
			t.Errorf("glob returned a masked match: %q", m)
		}
		if strings.HasSuffix(m, "visible.txt") {
			sawVisible = true
		}
	}
	if !sawVisible {
		t.Error("glob should still return non-masked matches")
	}
}

func TestSandboxBrowseBraceAlternatives(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	for _, name := range []string{"one.ts", "two.css", "three.go"} {
		if err := os.WriteFile(filepath.Join(worktree, name), []byte("needle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	matches, err := env.Glob(t.Context(), "*.{ts,css}", worktree)
	if err != nil {
		t.Fatalf("sandbox glob brace alternatives: %v", err)
	}
	if len(matches) != 2 {
		t.Fatalf("sandbox glob brace alternatives = %v, want two matches", matches)
	}
	out, err := env.Grep(context.Background(), "needle", worktree, "*.{ts,css}", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("sandbox grep brace alternatives: %v", err)
	}
	if !strings.Contains(out, "one.ts") || !strings.Contains(out, "two.css") || strings.Contains(out, "three.go") {
		t.Fatalf("sandbox grep brace alternatives = %q", out)
	}
}

// TestSandboxWritePreservesMode: a sandboxed write over an existing file keeps its
// mode (the atomic temp+rename must not silently strip an executable bit), while a
// fresh file gets the default mode.
func TestSandboxWritePreservesMode(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)

	script := filepath.Join(worktree, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := env.EditFile(script, "echo hi", "echo bye", false); err != nil {
		t.Fatalf("edit_file: %v", err)
	}
	if info, err := os.Stat(script); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o755 {
		t.Errorf("edit_file stripped the mode: got %o, want 0755", info.Mode().Perm())
	}

	// write_file over the same file also preserves the mode.
	if _, err := env.WriteFile(script, "#!/bin/sh\ntrue\n"); err != nil {
		t.Fatalf("write_file: %v", err)
	}
	if info, err := os.Stat(script); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o755 {
		t.Errorf("write_file over existing file changed the mode: got %o, want 0755", info.Mode().Perm())
	}

	// A fresh file gets the default 0644 independent of the process umask.
	fresh := filepath.Join(worktree, "new.txt")
	if _, err := env.WriteFile(fresh, "hello"); err != nil {
		t.Fatalf("write_file new: %v", err)
	}
	if info, err := os.Stat(fresh); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o644 {
		t.Errorf("fresh write mode: got %o, want 0644", info.Mode().Perm())
	}
}

// TestFileExistsGrantedRoot: file_exists on the worktree root itself is true even
// under restricted (its parent is outside the read roots).
func TestFileExistsGrantedRoot(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	if !env.FileExists(worktree) {
		t.Error("file_exists on the worktree root must be true under restricted")
	}
}

// TestGrepDenylistedBaseRefused: a grep whose base is a denylisted dir (/proc) is
// refused, in every mode.
func TestGrepDenylistedBaseRefused(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		env, _, _ := sandboxedEnv(t, mode)
		_, err := env.Grep(context.Background(), "root", "/proc", "", false, 10, "content")
		mustDenied(t, err, "%v grep base /proc", mode)
	}
}

// TestGrepNativeSkipsDenylist: the native grep fallback never returns a line from
// a masked (denylisted) path, while still matching non-masked files. Uses a
// non-hidden denylisted dir so this is distinct from grepNative's dotfile skip,
// and forces the native path by making ripgrep "absent".
func TestGrepNativeSkipsDenylist(t *testing.T) {
	// Mutates the package execLookPath seam; not parallel.
	vault := "vault" // non-hidden, under home
	env, home, worktree := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", vault))

	vaultDir := filepath.Join(home, vault)
	if err := os.MkdirAll(vaultDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const pat = "NEEDLE_TOKEN"
	if err := os.WriteFile(filepath.Join(vaultDir, "secret.txt"), []byte(pat+" in vault\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "visible.txt"), []byte(pat+" in worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := execLookPath
	execLookPath = func(string) (string, error) { return "", errors.New("no rg") }
	t.Cleanup(func() { execLookPath = orig })

	dirRes, err := env.GrepStructured(context.Background(), pat, home, "", false, 100, "content")
	if err != nil {
		t.Fatalf("native GrepStructured(dir): %v", err)
	}
	if strings.Contains(dirRes.Text, "vault") {
		t.Errorf("native grep leaked a denylisted match:\n%s", dirRes.Text)
	}
	if !strings.Contains(dirRes.Text, "visible.txt") {
		t.Errorf("native grep should still match non-denylisted files:\n%s", dirRes.Text)
	}
	if len(dirRes.Rows) != 1 || dirRes.Rows[0].Path != "visible.txt" || dirRes.Rows[0].Line != 1 || dirRes.Rows[0].Text != pat+" in worktree" || dirRes.Truncated {
		t.Fatalf("native GrepStructured(dir) rows = %+v (truncated=%v), want 1 match at visible.txt:1", dirRes.Rows, dirRes.Truncated)
	}

	filePath := filepath.Join(worktree, "visible.txt")
	fileRes, err := env.GrepStructured(context.Background(), pat, filePath, "", false, 100, "content")
	if err != nil {
		t.Fatalf("native GrepStructured(file): %v", err)
	}
	if !strings.Contains(fileRes.Text, pat+" in worktree") {
		t.Fatalf("native GrepStructured(file) text = %q, want match text", fileRes.Text)
	}
	if len(fileRes.Rows) != 1 || fileRes.Rows[0].Path != "visible.txt" || fileRes.Rows[0].Line != 1 || fileRes.Rows[0].Text != pat+" in worktree" || fileRes.Truncated {
		t.Fatalf("native GrepStructured(file) rows = %+v (truncated=%v), want 1 match at visible.txt:1", fileRes.Rows, fileRes.Truncated)
	}
}

// TestGrepSandboxedUsesNativeWalkWhateverRipgrepState: a sandboxed grep never
// surfaces a match from a denylisted descendant under an allowed base, whether
// ripgrep is absent or present with output that would leak it. The rg
// subprocess is unconfined, so a sandboxed session always uses the
// denylist-aware native walk.
func TestGrepSandboxedUsesNativeWalkWhateverRipgrepState(t *testing.T) {
	t.Parallel()
	const pat = "NEEDLE_TOKEN"
	for _, tc := range []struct {
		name      string
		rgPresent bool
	}{
		{name: "rg absent"},
		{name: "rg present", rgPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", "vault"))
			if tc.rgPresent {
				rg := rgStreamFixture(t, t.TempDir(), "rg", []byte(filepath.Join(home, "vault", "secret.txt")+"\x001:"+pat+" in vault\n"))
				env.lookPath = func(string) (string, error) { return rg, nil }
			} else {
				env.lookPath = func(string) (string, error) { return "", errors.New("no rg") }
			}
			vaultDir := filepath.Join(home, "vault")
			if err := os.MkdirAll(vaultDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(vaultDir, "secret.txt"), []byte(pat+" in vault\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(worktree, "visible.txt"), []byte(pat+" in worktree\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			dirRes, err := env.GrepStructured(context.Background(), pat, home, "", false, 100, "content")
			if err != nil {
				t.Fatalf("GrepStructured(dir): %v", err)
			}
			if strings.Contains(dirRes.Text, "vault") {
				t.Errorf("sandboxed grep leaked a denylisted match:\n%s", dirRes.Text)
			}
			if !strings.Contains(dirRes.Text, "visible.txt") {
				t.Errorf("sandboxed grep should still match non-denylisted files:\n%s", dirRes.Text)
			}
			if len(dirRes.Rows) != 1 || dirRes.Rows[0].Path != "visible.txt" || dirRes.Rows[0].Line != 1 || dirRes.Rows[0].Text != pat+" in worktree" || dirRes.Truncated {
				t.Fatalf("GrepStructured(dir) rows = %+v (truncated=%v), want 1 match at visible.txt:1", dirRes.Rows, dirRes.Truncated)
			}

			filePath := filepath.Join(worktree, "visible.txt")
			fileRes, err := env.GrepStructured(context.Background(), pat, filePath, "", false, 100, "content")
			if err != nil {
				t.Fatalf("GrepStructured(file): %v", err)
			}
			if !strings.Contains(fileRes.Text, pat+" in worktree") {
				t.Fatalf("GrepStructured(file) text = %q, want match text", fileRes.Text)
			}
			if len(fileRes.Rows) != 1 || fileRes.Rows[0].Path != "visible.txt" || fileRes.Rows[0].Line != 1 || fileRes.Rows[0].Text != pat+" in worktree" || fileRes.Truncated {
				t.Fatalf("GrepStructured(file) rows = %+v (truncated=%v), want 1 match at visible.txt:1", fileRes.Rows, fileRes.Truncated)
			}
		})
	}
}

// TestGrepSandboxedIgnoresRipgrep: a sandboxed grep must not surface matches from a
// denylisted descendant under an allowed base, EVEN when ripgrep is present. The rg
// subprocess is unconfined in M2 (its kernel wrapping is M3), so a sandboxed session
// always uses the denylist-aware native walk. Contrast TestGrepNativeSkipsDenylist,
// which forces rg absent; this proves the confinement holds with rg present too.
func TestGrepSandboxedIgnoresRipgrep(t *testing.T) {
	// Mutates the package execLookPath seam; not parallel.
	realRg, err := exec.LookPath("rg")
	if err != nil {
		t.Skip("ripgrep not installed; cannot exercise the rg-present path")
	}
	// Force rg "present" at the real binary so a regression that runs the unconfined
	// subprocess would actually read (and leak) the denylisted descendant.
	orig := execLookPath
	execLookPath = func(string) (string, error) { return realRg, nil }
	t.Cleanup(func() { execLookPath = orig })

	const vault = "vault" // non-hidden, denylisted descendant under home
	env, home, worktree := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", vault))
	vaultDir := filepath.Join(home, vault)
	if err := os.MkdirAll(vaultDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const pat = "NEEDLE_TOKEN"
	if err := os.WriteFile(filepath.Join(vaultDir, "secret.txt"), []byte(pat+" in vault\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "visible.txt"), []byte(pat+" in worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := env.Grep(context.Background(), pat, home, "", false, 100, "content")
	if err != nil {
		t.Fatalf("sandboxed grep: %v", err)
	}
	if strings.Contains(out, "vault") {
		t.Errorf("sandboxed grep leaked a denylisted match despite rg being present:\n%s", out)
	}
	if !strings.Contains(out, "visible.txt") {
		t.Errorf("sandboxed grep should still match non-denylisted files:\n%s", out)
	}
}

// TestGlobGrepOffIdentical: a nil-policy env reproduces today's os.DirFS glob and
// native grep behavior.
func TestGlobGrepOffIdentical(t *testing.T) {
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, "a.txt"), []byte("hit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "b.md"), []byte("hit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	off := NewLocalExecutionEnvironment(worktree)

	matches, err := off.Glob(t.Context(), "*.txt", worktree)
	if err != nil || len(matches) != 1 || !strings.HasSuffix(matches[0], "a.txt") {
		t.Fatalf("off glob = %v err %v", matches, err)
	}

	orig := execLookPath
	execLookPath = func(string) (string, error) { return "", errors.New("no rg") }
	t.Cleanup(func() { execLookPath = orig })
	out, err := off.Grep(context.Background(), "hit", worktree, "", false, 100, "content")
	if err != nil {
		t.Fatalf("off native grep: %v", err)
	}
	if !strings.Contains(out, "a.txt") || !strings.Contains(out, "b.md") {
		t.Errorf("off native grep = %q", out)
	}
}

// TestSandboxGrepSearchesOneNamedFile: a sandboxed grep whose path names a
// file searches that file the way the unsandboxed walk does (#4137): no
// filename prefix on content or count lines, its workspace-relative path for files-with-matches (#6176), and
// the same dotfile, glob-filter, and skip rules. A masked file stays refused.
func TestSandboxGrepSearchesOneNamedFile(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, _, worktree := sandboxedEnvWithDenylist(t, mode, filepath.Join("~", "project", "vault"))
			for name, content := range map[string]string{
				"sub/p.md":     "before\nneedle one\nafter\nneedle two\n",
				"sub/.hidden":  "needle\n",
				"vault/secret": "needle\n",
			} {
				full := filepath.Join(worktree, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(worktree, "sub", "p.md")
			for _, tc := range []struct {
				mode string
				want string
			}{
				{mode: "content", want: "2:needle one\n4:needle two"},
				{mode: "files_with_matches", want: filepath.FromSlash("sub/p.md")},
				{mode: "count", want: "2"},
			} {
				got, err := env.Grep(t.Context(), "needle", file, "", false, 100, tc.mode)
				if err != nil {
					t.Fatalf("grep %s: %v", tc.mode, err)
				}
				if got != tc.want {
					t.Errorf("grep %s = %q, want %q", tc.mode, got, tc.want)
				}
			}

			if got, err := env.Grep(t.Context(), "needle", file, "*.go", false, 100, "files_with_matches"); err != nil || got != "" {
				t.Errorf("grep with a non-matching glob filter = %q, %v; want no result", got, err)
			}
			skipAll := func(string) bool { return true }
			if got, err := env.GrepConfinedFiles(t.Context(), "needle", file, "", false, 100, "files_with_matches", 0, skipAll); err != nil || got != "" {
				t.Errorf("grep of a skipped file = %q, %v; want no result", got, err)
			}
			if got, err := env.Grep(t.Context(), "needle", filepath.Join(worktree, "sub", ".hidden"), "", false, 100, "files_with_matches"); err != nil || got != "" {
				t.Errorf("grep of a named dotfile = %q, %v; want no result", got, err)
			}
			_, err := env.Grep(t.Context(), "needle", filepath.Join(worktree, "vault", "secret"), "", false, 100, "files_with_matches")
			mustDenied(t, err, "grep of a masked file")
		})
	}
}

// Confined file tools write both of the session's directories, and granting them
// leaves a write-blocked or read-only workspace closed.
func TestConfinedFileToolsCanWriteTemp(t *testing.T) {
	requireSessionTmpPlatform(t)
	for _, tc := range []struct {
		name   string
		policy func(t *testing.T, home, worktree string) *sandbox.ResolvedPolicy
	}{
		{"write-blocked", func(*testing.T, string, string) *sandbox.ResolvedPolicy {
			return &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
		}},
		{"read-only", func(t *testing.T, home, worktree string) *sandbox.ResolvedPolicy {
			return resolvedAt(t, home, worktree, sandbox.ModeReadOnly)
		}},
		{"restricted", func(t *testing.T, home, worktree string) *sandbox.ResolvedPolicy {
			return resolvedAt(t, home, worktree, sandbox.ModeRestricted)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := canonicalWorldTemp(t)
			home, worktree := realTempDir(t), realTempDir(t)
			env := NewLocalExecutionEnvironment(worktree)
			env.sandboxTmpBase = realTempDir(t)
			t.Cleanup(func() { _ = env.DisposeSessionScratch() })
			if err := env.EnableSandbox(tc.policy(t, home, worktree)); err != nil {
				t.Fatalf("EnableSandbox: %v", err)
			}
			tmp := filepath.Join(sandbox.UserTempDir(world), "tmp", "unnamed")
			for _, dir := range []string{tmp, env.SessionScratchDir()} {
				path := filepath.Join(dir, "note")
				if _, err := env.WriteFile(path, "here\n"); err != nil {
					t.Fatalf("write_file into %s: %v", dir, err)
				}
				if got, err := env.ReadFile(path, nil, nil); err != nil || !strings.Contains(got, "here") {
					t.Errorf("read_file of %s: got %q err %v", path, got, err)
				}
			}
			if tc.name == "restricted" { // restricted confines reads; it writes the workspace
				return
			}
			_, err := env.WriteFile(filepath.Join(worktree, "new"), "x")
			mustDenied(t, err, "write_file into the workspace")
		})
	}
}
