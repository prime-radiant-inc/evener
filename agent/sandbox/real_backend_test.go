//go:build linux || darwin

package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// Helpers that run commands through a real backend, whichever this host has.

// safeBuffer is an output sink a command's two streams can share.
type safeBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// confinedScript is `bash -c script` with the sandbox's environment, its
// output collected, not yet confined.
func confinedScript(t *testing.T, w *Wrapper, script string) (*exec.Cmd, *safeBuffer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", script)
	cmd.Env = ApplyEnvFloor(os.Environ(), w.Policy(), w.SessionDirs(), w.Policy().SessionDir)
	out := &safeBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	return cmd, out
}

// startAndAdmit starts a confined command and admits it. Admission runs even when
// the start failed, because it also releases what Confine kept open.
func startAndAdmit(ctx context.Context, cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		_ = Admit(ctx, cmd)
		return err
	}
	return Admit(ctx, cmd)
}

// confineAndRun confines `bash -c script` through w.Confine and Admit, the
// path every spawn site takes, and runs it. A refused confinement returns its
// error and runs nothing.
func confineAndRun(t *testing.T, w *Wrapper, cwd, script string) (string, error) {
	t.Helper()
	cmd, out := confinedScript(t, w, script)
	if err := w.Confine(cmd, cwd); err != nil {
		return "", err
	}
	if err := startAndAdmit(context.Background(), cmd); err != nil {
		_ = cmd.Wait()
		return out.String(), err
	}
	err := cmd.Wait()
	return out.String(), err
}

func grantWrapper(t *testing.T, facts HostFacts, policy SandboxPolicy, cwd string) *Wrapper {
	t.Helper()
	rp, err := Resolve(policy, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := NewWrapper(rp, rp.HostBinaryPath(), SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return w
}

// varTmpDir returns a fresh directory outside /tmp, which the sandbox replaces
// with a private tmpfs.
func varTmpDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", "sbxgrant-")
	if err != nil {
		t.Skipf("create non-/tmp sandbox fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return identifier.ResolveClean(dir)
}

// treeOf returns every path under root with the content of each file, so two
// calls compare equal only when nothing there changed.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		tree[path] = d.Type().String()
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			tree[path] += string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func requireSameTree(t *testing.T, root string, before map[string]string, out string) {
	t.Helper()
	after := treeOf(t, root)
	for path, was := range before {
		if after[path] != was {
			t.Errorf("%s changed or disappeared\n%s", path, out)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("%s was created\n%s", path, out)
		}
	}
}

// ordinaryGitScript is everyday git work in a workspace: commit, branch, stash,
// rebase, gc and pack-refs. With UPDATE_SUBMODULE set it also moves the
// submodule off its recorded commit and runs a submodule update to put it back.
const ordinaryGitScript = `set -e
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
echo one >> f && git add f && git commit -qm one
git branch side && git checkout -q side
echo two >> g && git add g && git commit -qm two
git checkout -q -
echo three >> f && git stash -q && git stash pop -q && git commit -qam three
git rebase -q side
git gc -q
git pack-refs --all
if [ -n "$UPDATE_SUBMODULE" ]; then git -C sub checkout -q HEAD~1 && git submodule update -q; fi
`

// ordinaryGitFixture builds a repository with a submodule and a linked
// worktree that has the submodule initialized, and returns the main checkout,
// the linked worktree and the submodule's worktree.
func ordinaryGitFixture(t *testing.T) (main, linked, sub string) {
	t.Helper()
	base := varTmpDir(t)
	upstream := filepath.Join(base, "upstream")
	main, linked = filepath.Join(base, "main"), filepath.Join(base, "linked")
	for _, dir := range []string{upstream, main} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, dir, "init", "-q")
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte("start\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, dir, "add", "f")
		gittest.Run(t, dir, "commit", "-qm", "start")
	}
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "second")
	gittest.Run(t, main, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
	gittest.Run(t, main, "commit", "-qm", "add sub")
	gittest.Run(t, main, "worktree", "add", "-q", linked, "-b", "feat")
	gittest.Run(t, linked, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")
	return main, linked, filepath.Join(main, "sub")
}
