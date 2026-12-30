package sandbox

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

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
