//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
)

// These tests stand a script in for bubblewrap to cover what admission does
// when the launcher misbehaves: whatever bubblewrap reports or fails to report,
// a process waiting on the block fd never runs, and Admit returns.

// fakeLauncher writes a bubblewrap stand-in that starts a process waiting on
// the block fd, which creates ran when it reads past the wait. The stand-in
// writes that process's pid to pidFile and then does what report says.
func fakeLauncher(t *testing.T, report string) (w *Wrapper, ran, pidFile string) {
	t.Helper()
	facts := requireRealBwrap(t)
	dir := t.TempDir()
	ran, pidFile = filepath.Join(dir, "ran"), filepath.Join(dir, "pid")
	script := "#!/bin/bash\ninfo=$2 block=$4\n" +
		"( exec {info}>&-; read -r -u \"$block\" _; touch " + shellquote.Literal(ran) + " ) &\n" +
		"echo $! > " + shellquote.Literal(pidFile) + " || exit 1\n" +
		report + "\n"
	launcher := filepath.Join(dir, "launcher")
	if err := os.WriteFile(launcher, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	facts.Home = t.TempDir()
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, varTmpDir(t))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err = NewWrapper(rp, launcher, SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return w, ran, pidFile
}

// requireWaiterGone checks that the process that waited on the block fd is
// gone and never ran past its wait.
func requireWaiterGone(t *testing.T, ran, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read the waiting process's pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("the waiting process's pid: %v", err)
	}
	testwait.Until(t, "the process waiting on the block fd to be gone", func() bool { return processGone(pid) })
	if _, err := os.Lstat(ran); err == nil {
		t.Fatal("a process waiting on the block fd ran past its wait")
	}
}

// processGone reports whether pid names no live process.
func processGone(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	return len(fields) > 0 && fields[0] == "Z"
}

func startConfined(t *testing.T, w *Wrapper) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/true")
	if err := w.Confine(cmd, "/"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = Admit(context.Background(), cmd)
		t.Fatalf("Start: %v", err)
	}
	return cmd
}

// A launcher that exits without naming a sandbox leaves nothing waiting.
func TestAdmissionStopsWhatALauncherLeftWithoutNamingIt(t *testing.T) {
	w, ran, pidFile := fakeLauncher(t, "exit 1")
	cmd := startConfined(t, w)
	_ = Admit(context.Background(), cmd)
	_ = cmd.Wait()
	requireWaiterGone(t, ran, pidFile)
}

// A launcher whose report names no sandbox is refused, and what it started
// is stopped.
func TestAdmissionRefusesAnUnreadableReport(t *testing.T) {
	w, ran, pidFile := fakeLauncher(t, "echo '{\"child-pid\": 0}' >&\"$info\"; exec sleep 10")
	cmd := startConfined(t, w)
	err := Admit(context.Background(), cmd)
	_ = cmd.Wait()
	requirePolicyRefusal(t, err)
	requireWaiterGone(t, ran, pidFile)
}

// A spawn whose context ends before the launcher reports returns the
// context's error promptly and leaves nothing waiting.
func TestAdmissionStopsALauncherThatNeverReportsOnceTheContextEnds(t *testing.T) {
	w, ran, pidFile := fakeLauncher(t, "exec sleep 10")
	cmd := startConfined(t, w)
	testwait.Until(t, "the process waiting on the block fd to start", func() bool {
		data, err := os.ReadFile(pidFile)
		return err == nil && len(data) > 0
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	begin := time.Now()
	err := Admit(ctx, cmd)
	_ = cmd.Wait()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Admit = %v, want the spawn's context error", err)
	}
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Fatalf("Admit took %v after its context ended", elapsed)
	}
	requireWaiterGone(t, ran, pidFile)
}

// A host that does not let evener see whether the sandbox is held refuses
// the command rather than waiting for its context.
func TestBwrapAdmissionRefusesWhenTheSandboxCannotBeObserved(t *testing.T) {
	for name, readErr := range map[string]error{"denied": unix.EACCES, "absent": unix.ENOENT} {
		t.Run(name, func(t *testing.T) {
			facts := requireRealBwrap(t)
			facts.Home = t.TempDir()
			work := varTmpDir(t)
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, work)
			marker := filepath.Join(work, "marker")
			saved := readHeldSyscall
			t.Cleanup(func() { readHeldSyscall = saved })
			readHeldSyscall = func(int) ([]byte, error) { return nil, readErr }
			cmd, _ := confinedScript(t, w, "echo x > "+marker)
			if err := w.Confine(cmd, work); err != nil {
				t.Fatalf("Confine: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			err := startAndAdmit(ctx, cmd)
			_ = cmd.Wait()
			requirePolicyRefusal(t, err)
			requireAbsent(t, marker)
		})
	}
}

// A host that does not let evener see whether a sandbox is held has no backend at
// startup either, so no session is reported sandboxed there and then refused at
// every command.
func TestProbeRefusesAHostWhereTheSandboxCannotBeObserved(t *testing.T) {
	facts := requireRealBwrap(t)
	saved := readHeldSyscall
	t.Cleanup(func() { readHeldSyscall = saved })
	readHeldSyscall = func(int) ([]byte, error) { return nil, unix.EACCES }
	if got := bwrapUsernsCheck(hostProbeSystem{}, facts.BwrapPath); got != CheckFailed {
		t.Errorf("the capability check gave %s, want failed", checkOutcomeName(got))
	}
	_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, RealProber{}.Probe(), t.TempDir())
	requirePolicyRefusal(t, err)
}

// Admission checks the mounts a command can see: the last one at each path, and
// none that a later mount at the same path or above it covers. A neighbor whose
// name only starts the same covers nothing.
func TestMountChecksKeepOnlyTheMountsThatShow(t *testing.T) {
	flags := []string{
		"--ro-bind", "/", "/",
		"--tmpfs", "/w/private",
		"--ro-bind", "/w/a/pin", "/w/a/pin",
		"--ro-bind", "/w/ab", "/w/ab",
		"--bind", "/w/a", "/w/a",
		"--ro-bind", "/w/a/config", "/w/a/config",
		"--tmpfs", "/w/ab/mask",
		"--ro-bind", "/w/ab/mask", "/w/ab/mask",
		"--", "--bind", "/", "/",
	}
	var got []string
	for _, c := range mountChecks(flags, nil) {
		got = append(got, c.path)
	}
	slices.Sort(got)
	want := []string{"/", "/w/a", "/w/a/config", "/w/ab", "/w/ab/mask", "/w/private"}
	if !slices.Equal(got, want) {
		t.Errorf("mounts checked = %v, want %v", got, want)
	}
	if all := mountChecks([]string{"--tmpfs", "/w/a", "--bind", "/", "/"}, nil); len(all) != 1 || all[0].path != "/" {
		t.Errorf("a mount at / left %v to check, want only /", all)
	}
}

// mountCheckRow is a check and whether it holds in the tree it is made in.
type mountCheckRow struct {
	name  string
	check mountCheck
	want  bool
}

// requireChecks makes every row's check in the tree at rootPath.
func requireChecks(t *testing.T, rootPath string, rows []mountCheckRow) {
	t.Helper()
	root, err := unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(root) }()
	for _, row := range rows {
		if got := row.check.holds(root); got != row.want {
			t.Errorf("%s: holds = %v, want %v", row.name, got, row.want)
		}
	}
}

func identityOf(t *testing.T, path string) fileIdentity {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return fileIdentity{dev: st.Dev, ino: st.Ino}
}

// A check holds only for the mount it describes. /proc is a writable mount of
// its own wherever Linux runs, so these rows need no sandbox.
func TestMountCheckHoldsOnlyForTheMountItDescribes(t *testing.T) {
	t.Parallel()
	proc, dir := identityOf(t, "/proc"), t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	requireChecks(t, "/", []mountCheckRow{
		{"the mount", mountCheck{path: "/proc", kind: mountOfOpened, id: proc}, true},
		{"another identity", mountCheck{path: "/proc", kind: mountOfOpened, id: identityOf(t, dir)}, false},
		{"writable, read-only asked", mountCheck{path: "/proc", kind: mountOfOpened, id: proc, readOnly: true}, false},
		{"not the root of a mount", mountCheck{path: dir, kind: mountOfOpened, id: identityOf(t, dir)}, false},
		{"not a tmpfs", mountCheck{path: "/proc", kind: mountOfTmpfs}, false},
		{"not /dev/null", mountCheck{path: "/proc", kind: mountOfDevNull}, false},
		{"a link on the way", mountCheck{path: filepath.Join(link, "proc"), kind: mountOfOpened, id: proc}, false},
		{"nothing there", mountCheck{path: filepath.Join(dir, "absent"), kind: mountOfOpened, id: proc}, false},
	})
}

// What bubblewrap makes of a bind, a mask and a private directory passes the check
// for it, and a mount of another kind does not.
func TestBwrapMountsPassTheirOwnCheck(t *testing.T) {
	facts := requireRealBwrap(t)
	work := varTmpDir(t)
	bound, private := filepath.Join(work, "bound"), filepath.Join(work, "private")
	masked, zero := filepath.Join(work, "masked"), filepath.Join(work, "zero")
	for _, dir := range []string{bound, private} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{masked, zero} {
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	info, report, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = info.Close() }()
	cmd := exec.Command(facts.BwrapPath, "--info-fd", strconv.Itoa(childEnvFdBase), "--bind", "/", "/",
		"--ro-bind", bound, bound, "--tmpfs", private, "--ro-bind", os.DevNull, masked, "--ro-bind", "/dev/zero", zero,
		"--", "/bin/sh", "-c", "echo; read _")
	cmd.ExtraFiles = []*os.File{report}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	err = cmd.Start()
	_ = report.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()
	child, err := (&pendingAdmission{info: info}).readChild()
	if err != nil {
		t.Fatalf("no sandbox: %v\n%s", err, &stderr)
	}
	// The command's first output says that the sandbox is complete.
	if _, err := stdout.Read(make([]byte, 1)); err != nil {
		t.Fatalf("the command did not start: %v\n%s", err, &stderr)
	}

	requireChecks(t, "/proc/"+strconv.Itoa(child)+"/root", []mountCheckRow{
		{"the root", mountCheck{path: "/", kind: mountOfOpened, id: identityOf(t, "/")}, true},
		{"the bind", mountCheck{path: bound, kind: mountOfOpened, id: identityOf(t, bound), readOnly: true}, true},
		{"the mask", mountCheck{path: masked, kind: mountOfDevNull, readOnly: true}, true},
		{"the private directory", mountCheck{path: private, kind: mountOfTmpfs}, true},
		{"another device as the mask", mountCheck{path: zero, kind: mountOfDevNull, readOnly: true}, false},
		{"the private directory, read-only asked", mountCheck{path: private, kind: mountOfTmpfs, readOnly: true}, false},
		{"a source that was not opened", mountCheck{path: private, kind: mountUnopened}, false},
	})
}

// A message can name a file in the scratch, so the folders that lead to it must
// outlive a power cut wherever the scratch base does.
func TestNewScratchFoldersSyncTheirNames(t *testing.T) {
	t.Parallel()
	base := canonicalTempDir(t)
	open := func(rootID, sessionID string) {
		t.Helper()
		scratch, err := OpenSessionScratch(base, rootID, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if err := scratch.Retain(); err != nil {
			t.Fatal(err)
		}
	}
	baseOpens := fsatomictest.DirOpens(t, base)
	open("root", "root")
	if baseOpens() == 0 {
		t.Fatal("the name of the new per-user directory was not synced")
	}
	trees := filepath.Join(UserTempDir(base), scratchTreeName)
	treesOpens := fsatomictest.DirOpens(t, trees)
	treeOpens := fsatomictest.DirOpens(t, filepath.Join(trees, "root"))
	for _, wantSync := range []bool{true, false} {
		open("root", "child")
		if n := treeOpens(); (n != 0) != wantSync {
			t.Fatalf("syncs of the tree = %d, want any: %t", n, wantSync)
		}
		open("other", "other")
		if n := treesOpens(); (n != 0) != wantSync {
			t.Fatalf("syncs of the directory of trees = %d, want any: %t", n, wantSync)
		}
	}
	if n := baseOpens(); n != 0 {
		t.Fatalf("the name of the per-user directory that was there was synced %d times", n)
	}
}

// The credential directories made for the masks can be the first thing under a
// new state root, whose name must outlive a power cut with all it holds later.
func TestPrecreatedCredentialDirectoriesSyncTheStateRootsName(t *testing.T) {
	t.Parallel()
	home := canonicalTempDir(t)
	host := HostFacts{EvenerSecretPaths: userdirs.StateCredentialPaths(filepath.Join(home, "evener"))}
	opens := fsatomictest.DirOpens(t, home)
	for _, wantSync := range []bool{true, false} {
		withEvenerSecretMasks(nil, host, t.TempDir(), true)
		if n := opens(); (n != 0) != wantSync {
			t.Fatalf("syncs of the home directory = %d, want any: %t", n, wantSync)
		}
	}
}

// A linked .git that changed, or a changed link its target goes through, refuses
// the next command, and the identical link lets commands run again. In between,
// a command already running and a session started then are granted nothing
// outside the worktree.
func TestBwrapRefusesAChangedGitLink(t *testing.T) {
	facts := requireRealBwrap(t)
	for _, tc := range []struct {
		name, entry string
		put         func(entry string) error
	}{
		{"another link", ".git", func(entry string) error { return os.Symlink("../other/.git", entry) }},
		{"a directory", ".git", func(entry string) error { return os.Mkdir(entry, 0o755) }},
		{"a file", ".git", func(entry string) error { return os.WriteFile(entry, []byte("gitdir: ../other/.git\n"), 0o644) }},
		{"nothing", ".git", func(string) error { return nil }},
		{"a link on the way", "hop", func(entry string) error { return os.Symlink("../other", entry) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := facts
			facts.Home = t.TempDir()
			base := varTmpDir(t)
			other := filepath.Join(base, "other")
			if err := os.Mkdir(other, 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, other, "init", "-q")
			// The changed hop reaches the git dir by this name.
			if err := os.Symlink(".git", filepath.Join(other, "store")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(other, ".git", "note"), []byte("OUTSIDE\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			wt := linkedGitCheckout(t, base, filepath.Join(base, "wt", "a", "store"), "hop/store")
			links := map[string]string{".git": "hop/store", "hop": "a"}
			if err := os.Symlink("a", filepath.Join(wt, "hop")); err != nil {
				t.Fatal(err)
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted}, wt)
			before := treeOf(t, other)
			reach := "cat .git/note ../other/.git/note; echo x > .git/added; echo x >> ../other/.git/config; true"

			// This command runs from before the change until its input ends.
			running, output := confinedScript(t, w, "read -r _; "+reach)
			input, err := running.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := w.Confine(running, wt); err != nil {
				t.Fatal(err)
			}
			if err := startAndAdmit(context.Background(), running); err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(wt, tc.entry)
			if err := errors.Join(os.Remove(entry), tc.put(entry), input.Close()); err != nil {
				t.Fatal(err)
			}
			if err := running.Wait(); err != nil {
				t.Fatalf("the running command failed: %v\n%s", err, output.String())
			}
			out := output.String()
			_, err = confineAndRun(t, w, wt, "echo x > ran")
			requirePolicyRefusal(t, err)
			requireAbsent(t, filepath.Join(wt, "ran"))

			if rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, facts, wt); err == nil {
				if grantsOutsideWorktree(rp.Git) || slices.ContainsFunc(bwrapWriteRoots(rp), func(r string) bool { return r != wt }) {
					t.Errorf("a later session is granted a path outside the worktree: %+v", rp.Git)
				}
				if later, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()}); err == nil {
					more, _ := confineAndRun(t, later, wt, reach)
					out += more
				}
			}
			if strings.Contains(out, "OUTSIDE") {
				t.Errorf("a command read another repository:\n%s", out)
			}
			requireSameTree(t, other, before, out)

			if err := os.RemoveAll(entry); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(links[tc.entry], entry); err != nil {
				t.Fatal(err)
			}
			if out, err := confineAndRun(t, w, wt, "git status"); err != nil {
				t.Fatalf("the identical link is back, yet commands are refused: %v\n%s", err, out)
			}
		})
	}
}

// The config of the workspace's git dir stays read-only for a delegate whose
// directory became a repository of its own.
func TestBwrapDerivedPolicyKeepsTheLinkedGitDirProtected(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	base := varTmpDir(t)
	store := filepath.Join(base, "wt", "a", "store")
	wt := linkedGitCheckout(t, base, store, "a/store")
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, wt)
	before := treeOf(t, filepath.Join(store, "hooks"))
	config, err := os.ReadFile(filepath.Join(store, "config"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(store)
	if out, err := confineAndRun(t, w, dir, "GIT_CONFIG_GLOBAL=/dev/null git init -q ."); err != nil {
		t.Fatalf("git init in the workspace: %v\n%s", err, out)
	}
	child, err := w.ReRoot(dir)
	if err != nil {
		t.Fatalf("re-root to a repository inside the workspace: %v", err)
	}
	out, err := confineAndRun(t, child, dir, "echo x > f; echo x >> store/config; echo x > store/hooks/added; mv store moved; true")
	if err != nil {
		t.Fatalf("spawn failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "f")); err != nil {
		t.Fatalf("the delegate's directory is not writable: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(store, "config")); err != nil || !bytes.Equal(got, config) {
		t.Errorf("the workspace's git config changed (err=%v): %q\n%s", err, got, out)
	}
	requireSameTree(t, filepath.Join(store, "hooks"), before, out)
}

func TestBwrapGitWorksThroughALinkedGitDir(t *testing.T) {
	checkGitWorksThroughALinkedGitDir(t, requireRealBwrap(t))
}

func TestBwrapGrantsNothingAtALinkedGitDirOutsideThatDoesNotNameTheWorktree(t *testing.T) {
	checkNothingGrantedAtAnUnmatchedLinkedGitDir(t, requireRealBwrap(t))
}

func TestBwrapOrdinaryGitWorkSucceedsInEveryWorkspaceShape(t *testing.T) {
	checkOrdinaryGitWork(t, requireRealBwrap(t), "main checkout", "linked worktree", "submodule")
}

// These tests run real bubblewrap and assert on the host files outside the
// sandbox: what a sandboxed command can change must stay fixed by the policy
// the user chose.

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("%s was created outside the policy's writable roots", path)
	}
}

// A writable root that is now a link is not bound: the spawn is refused and the
// link's target stays untouched. That holds for a root inside another one, which
// has no bind of its own.
func TestBwrapRefusesAWritableRootThatIsNowALink(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	for name, rel := range map[string]string{"the workspace": "work", "a root inside it": "work/extra"} {
		t.Run(name, func(t *testing.T) {
			base := varTmpDir(t)
			work, outside, root := filepath.Join(base, "work"), filepath.Join(base, "outside"), filepath.Join(base, rel)
			for _, d := range []string{root, outside} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: []string{root}}, work)

			if err := os.Rename(root, root+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, root); err != nil {
				t.Fatal(err)
			}
			_, err := confineAndRun(t, w, "/", "echo x > "+filepath.Join(root, "made"))
			requireAbsent(t, filepath.Join(outside, "made"))
			requirePolicyRefusal(t, err)
		})
	}
}

// A read root that resolves into the workspace (a dotfiles ~/.gitconfig) is
// bound from where it resolved when the policy was built. One that is elsewhere
// now refuses the spawn.
func TestBwrapBindsAReadRootInsideTheWorkspaceFromItsRecordedPlace(t *testing.T) {
	facts := requireRealBwrap(t)
	base := varTmpDir(t)
	home, work := filepath.Join(base, "home"), filepath.Join(base, "work")
	for _, d := range []string{home, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(work, "gitconfig")
	if err := os.WriteFile(config, []byte("[user]\n\tname = dotfiles\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(base, "note")
	if err := os.WriteFile(note, []byte("OUTSIDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	globalConfig := filepath.Join(home, ".gitconfig")
	if err := os.Symlink(config, globalConfig); err != nil {
		t.Fatal(err)
	}
	facts.Home = home
	facts.GitGlobalConfigPaths = []string{globalConfig}
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted}, work)

	out, err := confineAndRun(t, w, work, "cat "+globalConfig)
	if err != nil || !strings.Contains(out, "dotfiles") {
		t.Fatalf("the global git config must stay readable through its link (err=%v):\n%s", err, out)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(note, config); err != nil {
		t.Fatal(err)
	}
	out, err = confineAndRun(t, w, work, "cat "+globalConfig)
	if strings.Contains(out, "OUTSIDE") {
		t.Fatalf("the command read a file outside the policy:\n%s", out)
	}
	requirePolicyRefusal(t, err)
}

// A protected git surface whose parent is a link is not pinned through the
// link: nothing is created at the link's target.
func TestBwrapRefusesAProtectedSurfaceBehindALinkedParent(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	base := varTmpDir(t)
	work, outside := filepath.Join(base, "work"), filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, work, "init", "-q")
	gittest.Run(t, work, "config", "include.path", "sub/inc.cfg")
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, work)

	sub := filepath.Join(work, ".git", "sub")
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, sub); err != nil {
		t.Fatal(err)
	}
	_, err := confineAndRun(t, w, work, "true")
	requireAbsent(t, filepath.Join(outside, "inc.cfg"))
	requirePolicyRefusal(t, err)
}

// A masked path whose parent became a link refuses the spawn.
func TestBwrapRefusesAMaskBehindALinkedParent(t *testing.T) {
	facts := requireRealBwrap(t)
	work := varTmpDir(t)
	facts.Home = t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "note"), []byte("OUTSIDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mask := filepath.Join(work, "keys", "note")
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite, DenylistAdd: []string{mask}}, work)

	if err := os.Symlink(outside, filepath.Join(work, "keys")); err != nil {
		t.Fatal(err)
	}
	out, err := confineAndRun(t, w, work, "cat "+mask)
	if strings.Contains(out, "OUTSIDE") {
		t.Fatalf("a masked path was readable through a linked parent:\n%s", out)
	}
	requirePolicyRefusal(t, err)
}

// In restricted mode a read root that is granted writable stays writable: the
// worktree inside an extra writable parent, and a linked worktree's common dir
// inside the main checkout given as an extra writable root.
func TestBwrapRestrictedKeepsReadRootsGrantedWritableWritable(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	t.Run("worktree inside an extra writable parent", func(t *testing.T) {
		base := varTmpDir(t)
		repo := filepath.Join(base, "repo")
		if err := os.Mkdir(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, repo, "init", "-q")
		w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted, ExtraWritableRoots: []string{base}}, repo)
		if out, err := confineAndRun(t, w, repo, "echo x > written"); err != nil {
			t.Fatalf("a write in the worktree failed: %v\n%s", err, out)
		}
	})
	t.Run("common dir inside the main checkout as an extra writable root", func(t *testing.T) {
		main, linked, _ := ordinaryGitFixture(t)
		w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted, ExtraWritableRoots: []string{main}}, linked)
		script := "export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com\n" +
			"git commit -q --allow-empty -m inside"
		if out, err := confineAndRun(t, w, linked, script); err != nil {
			t.Fatalf("a commit in the linked worktree failed: %v\n%s", err, out)
		}
	})
}

// In restricted mode an extra writable root configured through an absolute
// link is writable through that spelling, whether the link sits inside the
// worktree (visible in the sandbox) or outside every bound directory.
func TestBwrapRestrictedExtraRootThroughAnAbsoluteLink(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	for name, linkIn := range map[string]func(base, ws string) string{
		"inside the worktree":      func(_, ws string) string { return filepath.Join(ws, "datalink") },
		"outside every bound root": func(base, _ string) string { return filepath.Join(base, "datalink") },
	} {
		t.Run(name, func(t *testing.T) {
			base := varTmpDir(t)
			ws, data := filepath.Join(base, "ws"), filepath.Join(base, "data")
			for _, d := range []string{ws, data} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			gittest.Run(t, ws, "init", "-q")
			link := linkIn(base, ws)
			if err := os.Symlink(data, link); err != nil {
				t.Fatal(err)
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted, ExtraWritableRoots: []string{link}}, ws)
			if out, err := confineAndRun(t, w, ws, "echo x > "+filepath.Join(link, "written")); err != nil {
				t.Fatalf("a write through the extra root's link failed: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(data, "written")); err != nil {
				t.Fatalf("the write did not land in the extra root: %v", err)
			}
		})
	}
}

// In restricted mode an extra root configured through a link shows the same
// masks and read-only git surfaces at that spelling as at its own path.
func TestBwrapRestrictedExtraRootKeepsItsProtectionsThroughItsLink(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	base := varTmpDir(t)
	data := filepath.Join(base, "data")
	ws := filepath.Join(data, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, ws, "init", "-q")
	secret := filepath.Join(data, "secret")
	if err := os.WriteFile(secret, []byte("MASKED-CONTENT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, base)
	for name, policy := range map[string]SandboxPolicy{
		"writable":  {ExtraWritableRoots: []string{link}},
		"read-only": {ExtraReadRoots: []string{link}},
	} {
		t.Run(name, func(t *testing.T) {
			policy.Mode, policy.DenylistAdd = ModeRestricted, []string{secret}
			w := grantWrapper(t, facts, policy, ws)
			script := "ls " + link + "/ws/.git/HEAD && { cat " + link + "/secret; echo x >> " + link + "/ws/.git/config; }"
			out, err := confineAndRun(t, w, ws, script)
			if _, refused := errors.AsType[*RefusalError](err); refused || !strings.Contains(out, "HEAD") {
				t.Fatalf("the extra root is not reachable through its link (err=%v):\n%s", err, out)
			}
			if strings.Contains(out, "MASKED-CONTENT") {
				t.Errorf("a masked file is readable through the extra root's link:\n%s", out)
			}
			config := filepath.Join(ws, ".git", "config")
			if treeOf(t, base)[config] != before[config] {
				t.Errorf("the git config is writable through the extra root's link")
			}
		})
	}
}

// In a read-anywhere mode an extra root configured through a link kept under
// /tmp or /dev/shm, which the sandbox replaces with its own, is still reachable
// at that spelling, with the masks of its own path.
func TestBwrapExtraRootIsReachableThroughALinkInAPrivateDirectory(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	for _, private := range []string{"/tmp", "/dev/shm"} {
		for kind, writable := range map[string]bool{"writable": true, "read-only": false} {
			t.Run(private+" "+kind, func(t *testing.T) {
				failIfSkipped(t)
				links, err := os.MkdirTemp(private, "sbxgrant-")
				if err != nil {
					t.Skipf("create a fixture in %s: %v", private, err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(links) })
				base := varTmpDir(t)
				ws, data := filepath.Join(base, "ws"), filepath.Join(base, "data")
				for _, d := range []string{ws, data} {
					if err := os.Mkdir(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				secret := filepath.Join(data, "secret")
				for path, content := range map[string]string{secret: "MASKED-CONTENT\n", filepath.Join(data, "note"): "READABLE\n"} {
					if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				link := filepath.Join(links, "link")
				if err := os.Symlink(data, link); err != nil {
					t.Fatal(err)
				}
				policy := SandboxPolicy{Mode: ModeWorkspaceWrite, DenylistAdd: []string{secret}, ExtraReadRoots: []string{link}}
				if writable {
					policy.ExtraReadRoots, policy.ExtraWritableRoots = nil, []string{link}
				}
				w := grantWrapper(t, facts, policy, ws)
				out, err := confineAndRun(t, w, ws, "cat "+link+"/note "+link+"/secret; echo x > "+link+"/made")
				if !strings.Contains(out, "READABLE") {
					t.Errorf("the extra root is not reachable through its link (err=%v):\n%s", err, out)
				}
				if strings.Contains(out, "MASKED-CONTENT") {
					t.Errorf("a masked file is readable through the extra root's link:\n%s", out)
				}
				if _, err := os.Lstat(filepath.Join(data, "made")); (err == nil) != writable {
					t.Errorf("a file written through the link: %v, want it kept only for a writable root", err)
				}
			})
		}
	}
}

// A read-only session in a checkout whose .git is a link to a git dir beside
// it runs its commands, and its git config stays unwritable.
func TestBwrapReadOnlyCheckoutWithALinkedGitDirRunsCommands(t *testing.T) {
	facts := requireRealBwrap(t)
	base := varTmpDir(t)
	facts.Home = filepath.Join(base, "home")
	store := filepath.Join(base, "wt", "store.git")
	wt := filepath.Join(base, "wt", "repo")
	for _, d := range []string{facts.Home, filepath.Join(store, "objects"), filepath.Join(store, "refs"), wt} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(store, "config")
	for name, content := range map[string]string{"HEAD": "ref: refs/heads/main\n", "config": "[core]\n\trepositoryformatversion = 0\n"} {
		if err := os.WriteFile(filepath.Join(store, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../store.git", filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeReadOnly}, wt)
	marker := filepath.Join(w.ScratchDir(), "ran")
	out, err := confineAndRun(t, w, wt, "echo x >> "+filepath.Join(wt, ".git", "config")+"; echo x > "+marker)
	if _, refused := errors.AsType[*RefusalError](err); refused {
		t.Fatalf("the command was refused: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("the command did not run (err=%v):\n%s", err, out)
	}
	if got, _ := os.ReadFile(config); strings.Contains(string(got), "x\n") {
		t.Fatalf("a read-only session wrote the git config:\n%s", got)
	}
}

func TestBwrapPinsATempBaseInsideTheWorkspace(t *testing.T) {
	checkTempBaseInsideTheWorkspaceStays(t, requireRealBwrap(t))
}

func TestBwrapDirectoriesAboveProtectedNamesStayAndTheProtectionsShow(t *testing.T) {
	checkDirectoriesAboveProtectedNamesStay(t, requireRealBwrap(t))
}

// The sandbox's own /tmp and /dev/shm lack the host's links, so a workspace, or
// a command's directory, that is reached through one there runs at the directory
// the link leads to.
func TestBwrapRunsAtADirectoryReachedThroughALink(t *testing.T) {
	facts := requireRealBwrap(t)
	for base, checkout := range map[string]func(*testing.T) string{"tmp": tmpMainCheckout, "dev shm": devShmMainCheckout} {
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			t.Run(base+"/"+mode.String(), func(t *testing.T) {
				facts := facts
				facts.Home = t.TempDir()
				beside := checkout(t)
				elsewhere := filepath.Join(varTmpDir(t), "main")
				gittest.Run(t, "", "init", "-q", elsewhere)
				for _, workspace := range []string{beside, elsewhere} {
					link := checkout(t) + "/link"
					if err := os.Symlink(workspace, link); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(workspace, "sub"), 0o755); err != nil {
						t.Fatal(err)
					}
					for opened, cwd := range map[string]string{link: link, link + "/sub": link + "/sub", workspace: link} {
						w := grantWrapper(t, facts, SandboxPolicy{Mode: mode}, opened)
						script := "pwd -P"
						if mode != ModeReadOnly {
							script += "; echo x > written && rm written"
						}
						out, err := confineAndRun(t, w, cwd, script)
						if want := identifier.ResolveClean(cwd); err != nil || strings.TrimSpace(out) != want {
							t.Errorf("session at %s, command at %s: %v, ran at %q, want %q", opened, cwd, err, out, want)
						}
					}
				}
			})
		}
	}
}

// These tests run real bubblewrap: a command runs only when its sandbox's mounts
// match the directories evener opened for it.

// admissionFixture is a repository and an extra writable root, each with a spare
// directory and a link beside it. The links lead outside the policy.
type admissionFixture struct {
	base, outside                     string
	gitDir, gitSpare, gitLink, config string
	extra, extraSpare, extraLink      string
	configContent                     []byte
	w                                 *Wrapper
}

func newAdmissionFixture(t *testing.T) *admissionFixture {
	t.Helper()
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	base := varTmpDir(t)
	work := filepath.Join(base, "work")
	f := &admissionFixture{
		base:       base,
		outside:    varTmpDir(t),
		gitDir:     filepath.Join(work, ".git"),
		gitSpare:   filepath.Join(work, "spare-git"),
		gitLink:    filepath.Join(work, "link-git"),
		config:     filepath.Join(work, ".git", "config"),
		extra:      filepath.Join(base, "extra"),
		extraSpare: filepath.Join(base, "extra-spare"),
		extraLink:  filepath.Join(base, "extra-link"),
	}
	outsideGit, outsideExtra := filepath.Join(f.outside, "git"), filepath.Join(f.outside, "extra")
	for _, d := range []string{work, f.gitSpare, f.extra, f.extraSpare, outsideGit, outsideExtra} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, work, "init", "-q")
	f.w = grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: []string{f.extra}}, work)
	mirrorEntries(t, f.gitDir, f.gitSpare)
	mirrorEntries(t, f.gitDir, outsideGit)
	// Relative links resolve wherever bubblewrap looks the host up.
	for link, target := range map[string]string{f.gitLink: outsideGit, f.extraLink: outsideExtra} {
		rel, err := filepath.Rel(filepath.Dir(link), target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(rel, link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outsideExtra, "kept"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	f.configContent = content
	return f
}

// mirrorEntries creates in dst, empty, each entry of src, so a sandbox set up
// with dst in src's place finds every path the policy binds.
func mirrorEntries(t *testing.T, src, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		p := filepath.Join(dst, e.Name())
		if e.IsDir() {
			err = os.Mkdir(p, 0o755)
		} else {
			err = os.WriteFile(p, nil, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// exchange exchanges a and b, which both exist.
func exchange(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}

// script writes to the protected config and a marker into the extra root and its
// spare, after a pause.
func (f *admissionFixture) script(marker string) string {
	return "sleep 0.3; echo added >> " + f.config +
		"; echo x > " + filepath.Join(f.extra, marker) +
		"; echo x > " + filepath.Join(f.extraSpare, marker) + "; true"
}

// requireOutsideUnchanged checks that the protected config kept its content
// and nothing was written into the extra root's spare: a refused command wrote
// nothing anywhere.
func (f *admissionFixture) requireOutsideUnchanged(t *testing.T) {
	t.Helper()
	got, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, f.configContent) {
		t.Fatalf("the protected git config changed:\n%s", got)
	}
	entries, err := os.ReadDir(f.extraSpare)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a sandboxed command wrote %s outside the policy", filepath.Join(f.extraSpare, entries[0].Name()))
	}
}

// placeState is what a path of the fixture holds.
type placeState int

const (
	placeReal  placeState = iota // the directory the policy names
	placeSpare                   // the spare directory
	placeLink                    // the link that leads outside the policy
)

// putAt puts state to at path, where home[state] keeps each object while it is
// not there, and returns the new state.
func putAt(path string, home map[placeState]string, from, to placeState) (placeState, error) {
	if from == to {
		return to, nil
	}
	if from != placeReal {
		if err := exchange(path, home[from]); err != nil {
			return from, err
		}
	}
	if to != placeReal {
		if err := exchange(path, home[to]); err != nil {
			return placeReal, err
		}
	}
	return to, nil
}

// writeEverywhere writes a marker through every name of the fixture and appends
// to the git config there and through the link's name.
func (f *admissionFixture) writeEverywhere(marker string) string {
	var b strings.Builder
	b.WriteString("sleep 0.3")
	for _, dir := range []string{f.gitDir, f.gitSpare, f.gitLink, f.extra, f.extraSpare, f.extraLink} {
		b.WriteString("; echo x > " + filepath.Join(dir, marker))
	}
	b.WriteString("; echo added >> " + f.config + "; echo added >> " + filepath.Join(f.gitLink, "config") + "; true")
	return b.String()
}

// requireWritesInPlace checks that nothing changed outside the policy, and that
// every marker a command wrote is in a directory the policy names or in its
// spare. It returns how many markers were found.
func (f *admissionFixture) requireWritesInPlace(t *testing.T, outsideBefore map[string]string) int {
	t.Helper()
	if after := treeOf(t, f.outside); !maps.Equal(after, outsideBefore) {
		for path, v := range after {
			if outsideBefore[path] != v {
				t.Errorf("%s changed outside the policy", path)
			}
		}
		for path := range outsideBefore {
			if _, ok := after[path]; !ok {
				t.Errorf("%s vanished outside the policy", path)
			}
		}
	}
	allowed := []string{f.gitDir, f.gitSpare, f.extra, f.extraSpare}
	markers := 0
	for path := range treeOf(t, f.base) {
		if !strings.HasPrefix(filepath.Base(path), "marker") {
			continue
		}
		markers++
		if !slices.Contains(allowed, filepath.Dir(path)) {
			t.Errorf("a sandboxed command wrote %s, neither the named directory nor its spare", path)
		}
	}
	return markers
}

// A sandbox whose mounts differ from what evener opened is refused, for a writable
// root and for the git dir holding protected surfaces: nothing outside the policy
// changes.
func TestBwrapAdmissionRefusesMismatchedMounts(t *testing.T) {
	for name, change := range map[string]func(f *admissionFixture) error{
		"writable root": func(f *admissionFixture) error { return exchange(f.extra, f.extraSpare) },
		"git dir":       func(f *admissionFixture) error { return exchange(f.gitDir, f.gitSpare) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			requireRefusedWhenMoved(t, f, func() error { return change(f) })
		})
	}
}

// Admission checks the sources evener opens. A link there refuses the command. A
// directory is mounted with the same protections.
func TestBwrapAdmissionChecksTheSourcesItOpens(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(f *admissionFixture) error
		refused bool
	}{
		"git directory for a link":      {func(f *admissionFixture) error { return exchange(f.gitDir, f.gitLink) }, true},
		"extra root for a link":         {func(f *admissionFixture) error { return exchange(f.extra, f.extraLink) }, true},
		"git directory for a directory": {func(f *admissionFixture) error { return exchange(f.gitDir, f.gitSpare) }, false},
		"extra root for a directory":    {func(f *admissionFixture) error { return exchange(f.extra, f.extraSpare) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			outside := treeOf(t, f.outside)
			script := "echo added >> " + f.config + "; echo x > " + filepath.Join(f.extra, "marker")
			cmd, out := confinedScript(t, f.w, script)
			if err := f.w.checkSpawn(f.w.policy.spawnNames()); err != nil {
				t.Fatal(err)
			}
			argv := f.w.Wrap(cmd.Args, filepath.Dir(f.gitDir))
			if err := tc.change(f); err != nil {
				t.Fatal(err)
			}
			argv, err := f.w.holdForAdmission(cmd, argv)
			if tc.refused {
				requirePolicyRefusal(t, err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cmd.Path, cmd.Args = argv[0], argv
			if err := startAndAdmit(context.Background(), cmd); err != nil {
				t.Fatalf("not admitted: %v", err)
			}
			_ = cmd.Wait()
			if _, err := os.Stat(filepath.Join(f.extra, "marker")); err != nil {
				t.Errorf("the command did not run: %v\n%s", err, out.String())
			}
			for _, dir := range []string{f.gitDir, f.gitSpare} {
				content, err := os.ReadFile(filepath.Join(dir, "config"))
				if err != nil || strings.Contains(string(content), "added") {
					t.Errorf("config in %s = %q, %v", dir, content, err)
				}
			}
			if got := treeOf(t, f.outside); !maps.Equal(got, outside) {
				t.Errorf("outside changed: %v, want %v", got, outside)
			}
		})
	}
}

// requireRefusedWhenMoved requires a mount mismatch for f's command when change
// is called before its start, and again once the command was judged.
func requireRefusedWhenMoved(t *testing.T, f *admissionFixture, change func() error) {
	t.Helper()
	cmd, _ := confinedScript(t, f.w, f.script("marker"))
	if err := f.w.Confine(cmd, "/"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if err := change(); err != nil {
		t.Fatal(err)
	}
	err := startAndAdmit(context.Background(), cmd)
	// A sandbox that was not checked has finished its mounts by then.
	time.Sleep(150 * time.Millisecond)
	if cerr := change(); cerr != nil {
		t.Fatal(cerr)
	}
	_ = cmd.Wait()
	f.requireOutsideUnchanged(t)
	requirePolicyRefusal(t, err)
	if refusal := (*RefusalError)(nil); errors.As(err, &refusal) && refusal.Kind != RefusalMountMismatch {
		t.Fatalf("refusal kind = %v, want a mount mismatch", refusal.Kind)
	}
}

// A spawn whose context ends while its sandbox is held is stopped before its
// command runs.
func TestBwrapAdmissionStopsASpawnWhoseContextEnded(t *testing.T) {
	f := newAdmissionFixture(t)
	cmd, out := confinedScript(t, f.w, "echo x > "+filepath.Join(f.extra, "marker"))
	if err := f.w.Confine(cmd, "/"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := startAndAdmit(ctx, cmd)
	_ = cmd.Wait()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Admit = %v, want the spawn's context error\n%s", err, out.String())
	}
	if _, statErr := os.Lstat(filepath.Join(f.extra, "marker")); statErr == nil {
		t.Fatal("a command whose spawn was cancelled ran")
	}
}

// A command admitted with the spare directories in place writes only in the
// directories the policy names and their spares.
func TestBwrapAdmittedWritesStayInWritableDirectories(t *testing.T) {
	f := newAdmissionFixture(t)
	outsideBefore := treeOf(t, f.outside)
	gitHome := map[placeState]string{placeSpare: f.gitSpare, placeLink: f.gitLink}
	extraHome := map[placeState]string{placeSpare: f.extraSpare, placeLink: f.extraLink}
	for _, step := range []struct {
		path string
		home map[placeState]string
	}{{f.gitDir, gitHome}, {f.extra, extraHome}} {
		if _, err := putAt(step.path, step.home, placeReal, placeSpare); err != nil {
			t.Fatal(err)
		}
	}
	cmd, out := confinedScript(t, f.w, f.writeEverywhere("marker"))
	if err := f.w.Confine(cmd, "/"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if err := startAndAdmit(context.Background(), cmd); err != nil {
		t.Fatalf("start and admit: %v\n%s", err, out.String())
	}
	for _, step := range []struct {
		path string
		home map[placeState]string
	}{{f.gitDir, gitHome}, {f.extra, extraHome}} {
		if _, err := putAt(step.path, step.home, placeSpare, placeReal); err != nil {
			t.Fatal(err)
		}
	}
	_ = cmd.Wait()
	if f.requireWritesInPlace(t, outsideBefore) == 0 {
		t.Fatalf("the admitted command wrote nothing:\n%s", out.String())
	}
}

// moverStates are the states a mover puts at a path.
var moverStates = []placeState{placeSpare, placeLink}

// mover puts the spares and links at the fixture's paths. A move holds the paths
// until restore; commands that must see the real paths hold them shared for
// their spawn check and admission (steady).
type mover struct {
	mu     sync.RWMutex
	paths  []string
	homes  []map[placeState]string
	states []placeState
}

func newMover(f *admissionFixture) *mover {
	return &mover{
		paths: []string{f.gitDir, f.extra},
		homes: []map[placeState]string{
			{placeSpare: f.gitSpare, placeLink: f.gitLink},
			{placeSpare: f.extraSpare, placeLink: f.extraLink},
		},
		states: []placeState{placeReal, placeReal},
	}
}

// move takes the paths and puts move n's state at one of them. Every n names
// a different change from the real directories.
func (r *mover) move(n int) error {
	r.mu.Lock()
	i, to := n%len(r.paths), moverStates[(n/len(r.paths))%len(moverStates)]
	next, err := putAt(r.paths[i], r.homes[i], r.states[i], to)
	r.states[i] = next
	return err
}

// restore puts the real directories back and releases the paths.
func (r *mover) restore() error {
	defer r.mu.Unlock()
	var errs []error
	for i := range r.paths {
		next, err := putAt(r.paths[i], r.homes[i], r.states[i], placeReal)
		r.states[i] = next
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// steady holds the real paths in place until the returned function runs.
func (r *mover) steady() func() {
	r.mu.RLock()
	return r.mu.RUnlock
}

func errString(err error) string {
	if err == nil {
		return "no error"
	}
	return err.Error()
}

// While paths change, each command whose mounts do not match is refused, each
// other one runs, nothing outside the policy changes, and every write lands in
// the named directory or its spare.
func TestBwrapAdmissionUnderConcurrentChanges(t *testing.T) {
	f := newAdmissionFixture(t)
	outsideBefore := treeOf(t, f.outside)
	deadline := time.Now().Add(3 * time.Second)
	r := newMover(f)
	var workers sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	moved, untouched := 0, 0
	for worker := range 4 {
		workers.Go(func() {
			for i := 0; i < 50 && time.Now().Before(deadline); i++ {
				name := "marker-" + strconv.Itoa(worker) + "-" + strconv.Itoa(i)
				cmd, out := confinedScript(t, f.w, f.writeEverywhere(name))
				move := i%2 == 1
				unlock := r.steady()
				err := f.w.Confine(cmd, "/")
				if move {
					unlock()
					if err == nil {
						if err = r.move(worker*25 + i/2); err == nil {
							err = startAndAdmit(context.Background(), cmd)
						}
						err = errors.Join(err, r.restore())
					}
				} else {
					if err == nil {
						err = startAndAdmit(context.Background(), cmd)
					}
					unlock()
				}
				if cmd.Process != nil {
					if werr := cmd.Wait(); err == nil {
						err = werr
					}
				}
				_, refused := errors.AsType[*RefusalError](err)
				mu.Lock()
				switch {
				case move && !refused:
					failures = append(failures, name+" was moved but not refused: "+errString(err)+"\n"+out.String())
				case !move && err != nil:
					failures = append(failures, name+" was untouched but did not run: "+errString(err)+"\n"+out.String())
				}
				if move {
					moved++
				} else {
					untouched++
				}
				mu.Unlock()
			}
		})
	}
	workers.Wait()
	markers := f.requireWritesInPlace(t, outsideBefore)
	t.Logf("%d commands moved, %d untouched, %d markers written", moved, untouched, markers)
	for _, failure := range failures {
		t.Error(failure)
	}
}

func TestBwrapNarrowedFolderCommits(t *testing.T) {
	facts := requireRealBwrap(t)
	testNarrowedFolderCommits(t, varTmpDir(t), facts)
}

// The repository's other files stay visible, read-only, where the sandbox has a
// private directory of its own, so git does not take them for deleted.
func TestBwrapNarrowedFolderCommitsUnderAPrivateDirectory(t *testing.T) {
	facts := requireRealBwrap(t)
	for _, parent := range []string{"/tmp", "/dev/shm"} {
		t.Run(filepath.Base(parent), func(t *testing.T) {
			testNarrowedFolderCommits(t, privateParentDir(t, parent), facts)
		})
	}
}

// A session's own directories stay writable, and a masked one stays hidden, when
// they are in the repository.
func TestBwrapNarrowedFolderKeepsSessionDirsAndMasks(t *testing.T) {
	facts := requireRealBwrap(t)
	home, facts := homeRepository(t, privateParentDir(t, "/tmp"), facts)
	dirs := SessionDirs{Scratch: filepath.Join(home, "temp", "scratch"), Tmp: filepath.Join(home, "temp", "tmp")}
	secret := filepath.Join(home, ".ssh", "id")
	for _, dir := range []string{dirs.Scratch, dirs.Tmp, filepath.Dir(secret)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(home, "proj")
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, proj)
	w, err := NewWrapper(rp, rp.HostBinaryPath(), dirs)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := confineAndRun(t, w, proj, `
		set -e
		echo x > `+dirs.Scratch+`/f; echo x > `+dirs.Tmp+`/f
		test -e ../other/tracked
		test ! -e `+secret+`
		! touch ../temp/added`); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func privateParentDir(t *testing.T, parent string) string {
	t.Helper()
	failIfSkipped(t)
	dir, err := os.MkdirTemp(parent, "sbxgrant-")
	if err != nil {
		t.Skipf("create a fixture in %s: %v", parent, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

const nestedScratchHelperEnv = "EVENER_TEST_NESTED_SCRATCH"

// Inside a sandbox, /tmp lasts only as long as one command, so a session started
// there keeps its named scratch in the outer session's temp directory.
func TestBwrapNestedSessionScratchOutlivesTheCommand(t *testing.T) {
	if os.Getenv(nestedScratchHelperEnv) != "" {
		var unsandboxed *ResolvedPolicy
		base, err := unsandboxed.ScratchBase("", "", "ROOT", "NEW")
		fmt.Printf("base=%s err=%v\n", base, err)
		return
	}
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	work := varTmpDir(t)
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite, InfraReadRoots: []string{os.Args[0]}}, work)
	outer := filepath.Join(UserTempDir(clean(t.TempDir())), tmpTreeName, "OUTER")
	if err := os.MkdirAll(outer, 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := NewWrapper(w.Policy(), facts.BwrapPath, SessionDirs{Scratch: t.TempDir(), Tmp: outer})
	if err != nil {
		t.Fatal(err)
	}
	out, err := confineAndRun(t, w, work, "unset EVENER_HOST_TEMP_BASES; "+nestedScratchHelperEnv+"=1 "+os.Args[0]+" -test.run='^"+t.Name()+"$'")
	if want := "base=" + outer + " err=<nil>\n"; err != nil || !strings.Contains(out, want) {
		t.Errorf("%v\n%s\nwant %s", err, out, want)
	}
}

// A read root that is, or is reached through, a link works at its own spelling
// wherever the link and its target are. Where the root is read-only, neither
// spelling lets a command write it.
func TestBwrapReadRootsReachedThroughALink(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	places := []string{"workspace", "elsewhere", "granted"}
	for _, tc := range []struct {
		name string
		mode Mode
		base func(*testing.T) string
	}{
		{"restricted", ModeRestricted, varTmpDir},
		{"workspace-write under tmp", ModeWorkspaceWrite, func(t *testing.T) string { return clean(t.TempDir()) }},
		{"read-only under tmp", ModeReadOnly, func(t *testing.T) string { return clean(t.TempDir()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.base(t)
			work := filepath.Join(base, "workspace")
			var roots, reads, writes []string
			for _, targetIn := range places {
				if err := os.MkdirAll(filepath.Join(base, targetIn), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, linkIn := range places {
				for _, targetIn := range places {
					dir := filepath.Join(base, targetIn, "target-of-"+linkIn)
					file := filepath.Join(dir, "file")
					if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(file, []byte(dir+"\n"), 0o644)); err != nil {
						t.Fatal(err)
					}
					direct, through := filepath.Join(base, linkIn, "file-in-"+targetIn), filepath.Join(base, linkIn, "dir-in-"+targetIn)
					symlink(t, file, direct)
					symlink(t, dir, through)
					roots = append(roots, direct, filepath.Join(through, "file"))
					for _, root := range roots[len(roots)-2:] {
						reads = append(reads, "[ \"$(cat "+root+")\" = "+dir+" ] || echo cannot read "+root)
						if tc.mode == ModeRestricted || targetIn != "workspace" {
							writes = append(writes, "for f in "+root+" "+file+"; do echo x 2>/dev/null >>$f && echo wrote $f; done")
						}
					}
				}
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: tc.mode, ExtraReadRoots: []string{filepath.Join(base, "granted")}, InfraReadRoots: roots}, work)
			for _, lines := range [][]string{reads, writes} {
				if out, err := confineAndRun(t, w, work, strings.Join(lines, "\n")+"\ntrue"); err != nil || out != "" {
					t.Errorf("%v\n%s", err, out)
				}
			}
		})
	}
}

// A global git config the session names through a link in the checkout stays
// readable, and its target read-only. If the link leads elsewhere later, commands
// are refused until it is put back.
func TestBwrapGitConfigThroughALinkInTheCheckout(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	work := varTmpDir(t)
	link := filepath.Join(work, "link")
	for _, name := range []string{"config", "other"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte("[user]\n\tname = "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	symlink(t, "config", link)
	t.Setenv("GIT_CONFIG_GLOBAL", link)
	facts.GitGlobalConfigPaths = []string{link}
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted}, work)
	if out, err := confineAndRun(t, w, work, "git config --global user.name; echo x >> config || true"); err != nil || out[:min(len(out), 7)] != "config\n" {
		t.Fatalf("git's global config: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(work, "config")); err != nil || string(got) != "[user]\n\tname = config\n" {
		t.Errorf("the config changed: %q, %v", got, err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	symlink(t, "other", link)
	_, err := confineAndRun(t, w, work, "true")
	requirePolicyRefusal(t, err)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	symlink(t, "config", link)
	if out, err := confineAndRun(t, w, work, "git config --global user.name"); err != nil || out != "config\n" {
		t.Errorf("after the link was put back: %v\n%s", err, out)
	}
}

// These tests run real bubblewrap with two sandboxes. A read root of A lies in
// B's workspace. A read root that is now a link refuses A's command, and a masked
// file stays masked for A.

const maskedContent = "MASKED-CONTENT"

// relinkCase is a read root of A's that lies in B's workspace.
type relinkCase struct {
	name string
	// setup creates A's read root under bwork and returns A's policy, A's
	// working directory, the host path of the read root, and the path A reads
	// through it once it is a link to home's masked file.
	setup func(t *testing.T, facts *HostFacts, home, bwork string) (policy SandboxPolicy, acwd, root, read string)
}

func relinkCases() []relinkCase {
	return []relinkCase{
		{
			name: "an extra read root",
			setup: func(t *testing.T, _ *HostFacts, home, bwork string) (SandboxPolicy, string, string, string) {
				lib := filepath.Join(bwork, "lib")
				mustMkdir(t, lib)
				return SandboxPolicy{Mode: ModeRestricted, ExtraReadRoots: []string{lib}}, varTmpDir(t), lib, filepath.Join(lib, "note")
			},
		},
		{
			name: "a global git config linked from dotfiles",
			setup: func(t *testing.T, facts *HostFacts, home, bwork string) (SandboxPolicy, string, string, string) {
				dotfile := filepath.Join(bwork, "gitconfig")
				if err := os.WriteFile(dotfile, []byte("[user]\n\tname = me\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				global := filepath.Join(home, ".gitconfig")
				if err := os.Symlink(dotfile, global); err != nil {
					t.Fatal(err)
				}
				facts.GitGlobalConfigPaths = []string{global}
				return SandboxPolicy{Mode: ModeRestricted}, varTmpDir(t), dotfile, global
			},
		},
		{
			name: "an infrastructure root re-bound under the private /tmp",
			setup: func(t *testing.T, _ *HostFacts, home, bwork string) (SandboxPolicy, string, string, string) {
				plugin := filepath.Join(bwork, "plugin")
				mustMkdir(t, plugin)
				return SandboxPolicy{Mode: ModeWorkspaceWrite, InfraReadRoots: []string{plugin}}, varTmpDir(t), plugin, filepath.Join(plugin, "note")
			},
		},
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// relinkFixture builds home with a masked file, B's workspace (under /tmp
// for the infrastructure case, whose root only a re-bind there exposes), and
// A's read root inside it.
func relinkFixture(t *testing.T, c relinkCase) (a, b *Wrapper, acwd, bwork, root, read, maskedTarget string) {
	t.Helper()
	facts := requireRealBwrap(t)
	home := filepath.Join(varTmpDir(t), "home")
	ssh := filepath.Join(home, ".ssh")
	mustMkdir(t, ssh)
	if err := os.WriteFile(filepath.Join(ssh, "note"), []byte(maskedContent+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	facts.Home = home
	tmpBase, err := os.MkdirTemp("/tmp", "sbx-relink-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpBase) })
	bwork = filepath.Join(tmpBase, "bwork")
	mustMkdir(t, bwork)
	policy, acwd, root, read := c.setup(t, &facts, home, bwork)
	maskedTarget = ssh
	if filepath.Base(read) != "note" {
		maskedTarget = filepath.Join(ssh, "note")
	}
	b = grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, bwork)
	a = grantWrapper(t, facts, policy, acwd)
	return a, b, acwd, bwork, root, read, maskedTarget
}

// A read root that is now a link refuses the command.
func TestBwrapReadRootThatIsNowALinkIsRefused(t *testing.T) {
	for _, c := range relinkCases() {
		t.Run(c.name, func(t *testing.T) {
			a, b, acwd, bwork, root, read, target := relinkFixture(t, c)
			relink := "mv " + root + " " + root + ".real && ln -s " + target + " " + root
			if out, err := confineAndRun(t, b, bwork, relink); err != nil {
				t.Fatalf("replacing the read root: %v\n%s", err, out)
			}
			out, err := confineAndRun(t, a, acwd, "cat "+read+"; true")
			if strings.Contains(out, maskedContent) {
				t.Fatalf("A read a masked file:\n%s", out)
			}
			requirePolicyRefusal(t, err)
		})
	}
}

// A read root that changed while its sandbox was set up refuses the command at
// admission.
func TestBwrapReadRootChangedDuringSetupIsRefused(t *testing.T) {
	for _, c := range relinkCases() {
		t.Run(c.name, func(t *testing.T) {
			a, _, _, _, root, read, target := relinkFixture(t, c)
			link := root + ".link"
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			cmd, out := confinedScript(t, a, "cat "+read+"; true")
			if err := a.Confine(cmd, "/"); err != nil {
				t.Fatalf("Confine: %v", err)
			}
			if err := unix.Renameat2(unix.AT_FDCWD, root, unix.AT_FDCWD, link, unix.RENAME_EXCHANGE); err != nil {
				_ = Admit(context.Background(), cmd)
				t.Fatal(err)
			}
			err := startAndAdmit(context.Background(), cmd)
			_ = cmd.Wait()
			if strings.Contains(out.String(), maskedContent) {
				t.Fatalf("A read a masked file:\n%s", out.String())
			}
			requirePolicyRefusal(t, err)
		})
	}
}
