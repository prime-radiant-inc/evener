package sandbox

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

func TestNewWrapperValidation(t *testing.T) {
	if _, err := NewWrapper(ResolvedPolicy{Backend: BackendNone}, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/s"}); err == nil {
		t.Error("expected NewWrapper to refuse the non-enforcing BackendNone")
	}
	if _, err := NewWrapper(ResolvedPolicy{Backend: BackendSeatbelt}, "/usr/bin/sandbox-exec", SessionDirs{Scratch: "/tmp/s"}); err != nil {
		t.Errorf("NewWrapper must accept the seatbelt backend: %v", err)
	}
	for _, b := range []Backend{BackendBwrap, BackendSeatbelt} {
		for _, bin := range []string{"bwrap", "./bin/sandbox-exec"} {
			if _, err := NewWrapper(ResolvedPolicy{Backend: b}, bin, SessionDirs{Scratch: "/tmp/s"}); err == nil {
				t.Fatalf("backend %v: expected NewWrapper to refuse relative binary path %q", b, bin)
			}
		}
	}
}

func TestWrapPrependsBwrapAndSeparatesCommand(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	argv := []string{"/bin/bash", "-c", "echo hi"}
	got := w.Wrap(argv, cwd)

	if got[0] != "/usr/bin/bwrap" {
		t.Errorf("wrapped argv must start with the bwrap binary, got %q", got[0])
	}
	// --argv0 preserves the command's own argv[0].
	if !hasSeq(got, "--argv0", "/bin/bash") {
		t.Errorf("expected --argv0 /bin/bash: %v", got)
	}
	// Everything after the LAST "--" is the original command, unmodified.
	sep := slices.Index(got, "--")
	if sep < 0 {
		t.Fatalf("wrapped argv missing the -- command separator: %v", got)
	}
	if !slices.Equal(got[sep+1:], argv) {
		t.Errorf("command after -- = %v, want %v", got[sep+1:], argv)
	}
	// The bwrap flags carry the confinement.
	if !hasSeq(got, "--unshare-pid") || !hasSeq(got, "--proc", "/proc") {
		t.Errorf("wrapped argv missing confinement flags: %v", got)
	}
}

func TestNilWrapperIsIdentity(t *testing.T) {
	var w *Wrapper
	argv := []string{"/bin/echo", "hi"}
	if got := w.Wrap(argv, "/somewhere"); !slices.Equal(got, argv) {
		t.Errorf("nil wrapper Wrap must be identity, got %v", got)
	}
	cmd := exec.Command("/bin/echo", "hi") //nolint:noctx // test-only cmd, never run
	want := slices.Clone(cmd.Args)
	if err := w.Confine(cmd, "/somewhere"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if !slices.Equal(cmd.Args, want) || cmd.Dir != "" {
		t.Errorf("nil wrapper Confine must be identity, got args=%v dir=%q", cmd.Args, cmd.Dir)
	}
}

// TestConfineWrapsBwrapAndLeavesDir pins that Confine rewrites the command's argv
// with the backend invocation but does NOT touch cmd.Dir for bwrap — bwrap carries
// the working directory in its own argv (--chdir), so the caller's cmd.Dir is left
// as-is. (The Seatbelt cmd.Dir path is exercised on darwin by TestConfineSetsSeatbeltDir.)
func TestConfineWrapsBwrapAndLeavesDir(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	cmd := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
	orig := slices.Clone(cmd.Args)
	if err := w.Confine(cmd, cwd); err != nil {
		t.Fatalf("Confine: %v", err)
	}

	if cmd.Args[0] != "/usr/bin/bwrap" || cmd.Path != "/usr/bin/bwrap" {
		t.Errorf("Confine must prepend the bwrap binary: args[0]=%q path=%q", cmd.Args[0], cmd.Path)
	}
	sep := slices.Index(cmd.Args, "--")
	if sep < 0 || !slices.Equal(cmd.Args[sep+1:], orig) {
		t.Errorf("original command must survive after --: %v", cmd.Args)
	}
	if cmd.Dir != "" {
		t.Errorf("Confine must not set cmd.Dir for bwrap (uses --chdir), got %q", cmd.Dir)
	}
}

// TestConfineTrustedInfraKeepsNetworkUnderNetOff pins kata 83pm: MCP servers are
// trusted infrastructure (launched only from config layers the model cannot
// write), so under a net=off session policy Confine still severs the network
// (--unshare-net) for an ordinary spawned process, but ConfineTrustedInfra does
// NOT — while both retain identical filesystem confinement (the base hardening
// flags and the worktree bind survive either path).
func TestConfineTrustedInfraKeepsNetworkUnderNetOff(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, false)
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	ordinary := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
	if err := w.Confine(ordinary, cwd); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if !slices.Contains(ordinary.Args, "--unshare-net") {
		t.Errorf("model-authored spawn must be network-severed under net=off: %v", ordinary.Args)
	}

	infra := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
	if err := w.ConfineTrustedInfra(infra, cwd); err != nil {
		t.Fatalf("ConfineTrustedInfra: %v", err)
	}
	if slices.Contains(infra.Args, "--unshare-net") {
		t.Errorf("trusted-infrastructure spawn (MCP) must keep network under net=off: %v", infra.Args)
	}
	// Filesystem confinement is unchanged by the network carve-out.
	if !slices.Contains(infra.Args, "--unshare-pid") || !hasSeq(infra.Args, "--bind", cwd, cwd) {
		t.Errorf("trusted-infrastructure spawn must keep filesystem confinement: %v", infra.Args)
	}
}

// TestConfineTrustedInfraNilIsIdentity mirrors TestConfineNilIsIdentity for the
// trusted-infra entry point.
func TestConfineTrustedInfraNilIsIdentity(t *testing.T) {
	var w *Wrapper
	cmd := exec.Command("/bin/echo", "hi") //nolint:noctx // test-only cmd, never run
	want := slices.Clone(cmd.Args)
	if err := w.ConfineTrustedInfra(cmd, "/somewhere"); err != nil {
		t.Fatalf("ConfineTrustedInfra: %v", err)
	}
	if !slices.Equal(cmd.Args, want) || cmd.Dir != "" {
		t.Errorf("nil wrapper must be identity, got args=%v dir=%q", cmd.Args, cmd.Dir)
	}
}

// childEnvRecords reads the private child-env fd a confined command carries and
// returns its NUL-separated records. It decodes the payload itself rather than
// reusing the production encoder, so a test proves the wire format. The fd is
// closed at test end: a unit test never starts the launcher that would consume
// it.
func childEnvRecords(t *testing.T, cmd *exec.Cmd) []string {
	t.Helper()
	if i := slices.Index(cmd.Args, "--args"); i >= 0 && i+1 < len(cmd.Args) {
		fd, err := strconv.Atoi(cmd.Args[i+1])
		if err != nil || fd < childEnvFdBase || fd-childEnvFdBase >= len(cmd.ExtraFiles) {
			t.Fatalf("bwrap's --args %q names no fd the launcher inherits (%d extra files)", cmd.Args[i+1], len(cmd.ExtraFiles))
		}
		return fdRecords(t, cmd.ExtraFiles[fd-childEnvFdBase])
	}
	if len(cmd.ExtraFiles) != 1 {
		t.Fatalf("confined command must carry exactly one private child-env fd, got %d", len(cmd.ExtraFiles))
	}
	return fdRecords(t, cmd.ExtraFiles[0])
}

// fdRecords reads one private child-env fd and returns its NUL-separated
// records. The fd is closed at test end: a unit test never starts the launcher
// that would consume it.
func fdRecords(t *testing.T, f *os.File) []string {
	t.Helper()
	t.Cleanup(func() { _ = f.Close() })
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek private child-env fd: %v", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read private child-env fd: %v", err)
	}
	records := strings.Split(string(data), "\x00")
	if n := len(records); n > 0 && records[n-1] == "" {
		records = records[:n-1]
	}
	return records
}

// seatbeltChildEnv decodes the Seatbelt reader's "-NAME"/"+NAME=VALUE" records
// from the private fd at index i of cmd.ExtraFiles.
func seatbeltChildEnv(t *testing.T, cmd *exec.Cmd, i int) (map[string]string, []string) {
	t.Helper()
	if i >= len(cmd.ExtraFiles) {
		t.Fatalf("command carries %d extra files, want the child-env fd at index %d", len(cmd.ExtraFiles), i)
	}
	set := map[string]string{}
	var unset []string
	for _, rec := range fdRecords(t, cmd.ExtraFiles[i]) {
		switch {
		case strings.HasPrefix(rec, "-"):
			unset = append(unset, rec[1:])
		case strings.HasPrefix(rec, "+"):
			name, value, ok := strings.Cut(rec[1:], "=")
			if !ok {
				t.Fatalf("malformed seatbelt child-env record %q", rec)
			}
			set[name] = value
		default:
			t.Fatalf("unexpected seatbelt child-env record %q", rec)
		}
	}
	return set, unset
}

// bwrapChildEnv decodes the bwrap --args records the private fd carries.
func bwrapChildEnv(t *testing.T, cmd *exec.Cmd) (map[string]string, []string) {
	t.Helper()
	records := childEnvRecords(t, cmd)
	set := map[string]string{}
	var unset []string
	for i := 0; i < len(records); {
		switch records[i] {
		case "--setenv":
			if i+2 >= len(records) {
				t.Fatalf("truncated --setenv record: %q", records)
			}
			set[records[i+1]] = records[i+2]
			i += 3
		case "--unsetenv":
			if i+1 >= len(records) {
				t.Fatalf("truncated --unsetenv record: %q", records)
			}
			unset = append(unset, records[i+1])
			i += 2
		default:
			t.Fatalf("unexpected child-env record %q", records[i])
		}
	}
	return set, unset
}

// assertNoArgvValue fails when any element of args contains want: the launcher
// command line must never carry a configured secret value.
func assertNoArgvValue(t *testing.T, args []string, want string) {
	t.Helper()
	if joined := strings.Join(args, "\x00"); strings.Contains(joined, want) {
		t.Errorf("value %q is visible in the launcher argv: %v", want, args)
	}
}

// TestConfineAppliesEnvBehindBwrap is the backend half of the rule that a
// spawn's environment must never reach the sandbox LAUNCHER: bwrap is
// dynamically linked, so LD_PRELOAD et al. in its own environment run before any
// namespace or mount exists. The assignments ride a private fd (bwrap --args)
// that bwrap applies to the child after confinement is in place, so neither the
// launcher's environment nor its argv carries them, and the argv after "--"
// stays the original command.
func TestConfineAppliesEnvBehindBwrap(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	const hidden = "/tmp/evil.so"
	cmd := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
	cmd.Env = []string{"LD_PRELOAD=" + hidden, "MY_SERVER_FLAG=1"}
	orig := slices.Clone(cmd.Args)
	if err := w.Confine(cmd, cwd); err != nil {
		t.Fatalf("Confine: %v", err)
	}

	if cmd.Path != "/usr/bin/bwrap" {
		t.Errorf("Confine must still prepend the backend: path=%q", cmd.Path)
	}
	// The command itself is untouched and still last.
	sep := slices.Index(cmd.Args, "--")
	if sep < 0 || !slices.Equal(cmd.Args[sep+1:], orig) {
		t.Fatalf("original command must survive after --: %v", cmd.Args)
	}
	// issue #7009: the value must not be on the launcher command line, where
	// host process-list diagnostics sample it.
	assertNoArgvValue(t, cmd.Args, hidden)
	// The launcher is told where the private channel is (bwrapChildEnv reads
	// the fd it names).
	if !slices.Contains(cmd.Args[:sep], "--args") {
		t.Errorf("bwrap must be pointed at the private child-env fd with --args: %v", cmd.Args)
	}
	got, _ := bwrapChildEnv(t, cmd)
	for name, want := range map[string]string{"LD_PRELOAD": "/tmp/evil.so", "MY_SERVER_FLAG": "1"} {
		if got[name] != want {
			t.Errorf("private child-env fd set %s = %q, want %q", name, got[name], want)
		}
	}
	// The trusted-infra entry point carries the same child env and the network
	// carve-out, so a net=off policy still delivers config to the server.
	rpOff, cwdOff, _ := resolveFixture(t, ModeWorkspaceWrite, false)
	wOff, err := NewWrapper(rpOff, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	infra := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
	infra.Env = []string{"MY_SERVER_FLAG=1"}
	if err := wOff.ConfineTrustedInfra(infra, cwdOff); err != nil {
		t.Fatalf("ConfineTrustedInfra: %v", err)
	}
	if slices.Contains(infra.Args, "--unshare-net") {
		t.Errorf("trusted-infrastructure child env must keep the network carve-out: %v", infra.Args)
	}
	if set, _ := bwrapChildEnv(t, infra); set["MY_SERVER_FLAG"] != "1" {
		t.Errorf("trusted-infrastructure child env must still be delivered: %v", infra.Args)
	}
}

// TestConfineUnsetsLauncherNamesTheChildLacks: bwrap starts the confined child
// from the LAUNCHER's environment, so a launcher name the child's environment
// does not carry would reach the child anyway unless the child-env channel says
// otherwise. --unsetenv is that statement, delivered over the private fd beside
// the assignments. A child environment identical to the launcher's needs no
// channel, so the argv and fds stay untouched.
func TestConfineUnsetsLauncherNamesTheChildLacks(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	cmd := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
	cmd.Env = []string{"npm_config_cache=/tmp/scratch/npm"}
	orig := slices.Clone(cmd.Args)
	if err := w.Confine(cmd, cwd); err != nil {
		t.Fatalf("Confine: %v", err)
	}

	sep := slices.Index(cmd.Args, "--")
	if sep < 0 || !slices.Equal(cmd.Args[sep+1:], orig) {
		t.Fatalf("original command must survive after --: %v", cmd.Args)
	}
	set, unset := bwrapChildEnv(t, cmd)
	if !slices.Equal(unset, []string{"PATH"}) {
		t.Errorf("child-env unsets = %v, want the launcher's PATH the child lacks", unset)
	}
	if got := set["npm_config_cache"]; got != "/tmp/scratch/npm" {
		t.Errorf("child-env set npm_config_cache = %q, want the child's value", got)
	}

	same := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
	same.Env = slices.Clone(launcherEnv)
	want := slices.Clone(same.Args)
	if err := w.Confine(same, cwd); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	t.Cleanup(func() { _ = Admit(context.Background(), same) })
	if sep := slices.Index(same.Args, "--"); sep < 0 || !slices.Equal(same.Args[sep+1:], want) || slices.Contains(same.Args, "--args") {
		t.Errorf("a child environment equal to the launcher's must leave the child argv unchanged: %v", same.Args)
	}
}

// TestChildEnvArgvSeatbeltUsesReaderAfterSeparator pins the Seatbelt half: that
// backend has no args-from-fd flag, so a fixed reader on the confined side of
// the "--" applies the assignments from the private fd. sandbox-exec itself
// keeps the launcher env, and no value reaches the argv.
func TestChildEnvArgvSeatbeltUsesReaderAfterSeparator(t *testing.T) {
	argv := []string{"/usr/bin/sandbox-exec", "-p", "(version 1)", "--", "/bin/bash", "-c", "echo hi"}
	got := childEnvArgv(BackendSeatbelt, argv, 3, 3)
	want := []string{
		"/usr/bin/sandbox-exec", "-p", "(version 1)", "--",
		childEnvReader, "-e", childEnvScript(3),
		"/bin/bash", "-c", "echo hi",
	}
	if !slices.Equal(got, want) {
		t.Errorf("childEnvArgv =\n%v\nwant\n%v", got, want)
	}
	if script := childEnvScript(3); !strings.Contains(script, "my $fd = 3;") || !strings.Contains(script, "close $fh;") || !strings.Contains(script, "exec { $ARGV[0] } @ARGV;") {
		t.Errorf("seatbelt reader must read the private fd, close it, and exec the original command: %q", script)
	}
	if script := childEnvScript(7); !strings.Contains(script, "my $fd = 7;") {
		t.Errorf("seatbelt reader must use the fd it is given: %q", script)
	}
	// Nothing from the delta can reach this argv, because it carries none.
	if joined := strings.Join(got, "\x00"); strings.Contains(joined, "LD_PRELOAD") {
		t.Errorf("seatbelt wrapper argv must carry no assignments: %v", got)
	}
}

// TestChildEnvPayloadRecords pins both wire formats: bwrap's --args consumes
// bwrap flags, while the Seatbelt helper reads "-NAME" and "+NAME=VALUE".
// Unsets come first and names are sorted, so the payload is deterministic.
func TestChildEnvPayloadRecords(t *testing.T) {
	delta := childEnvDelta{
		Set:   map[string]string{"MULTI": "line1\nline2", "LD_PRELOAD": "/tmp/evil.so"},
		Unset: []string{"SSH_AUTH_SOCK"},
	}
	bwrap := strings.TrimSuffix(string(childEnvPayload(BackendBwrap, delta)), "\x00")
	wantBwrap := strings.Join([]string{
		"--unsetenv", "SSH_AUTH_SOCK",
		"--setenv", "LD_PRELOAD", "/tmp/evil.so",
		"--setenv", "MULTI", "line1\nline2",
	}, "\x00")
	if bwrap != wantBwrap {
		t.Errorf("bwrap payload = %q, want %q", bwrap, wantBwrap)
	}
	seatbelt := strings.TrimSuffix(string(childEnvPayload(BackendSeatbelt, delta)), "\x00")
	wantSeatbelt := strings.Join([]string{
		"-SSH_AUTH_SOCK",
		"+LD_PRELOAD=/tmp/evil.so",
		"+MULTI=line1\nline2",
	}, "\x00")
	if seatbelt != wantSeatbelt {
		t.Errorf("seatbelt payload = %q, want %q", seatbelt, wantSeatbelt)
	}
}

// TestChildEnvScriptAppliesTheFdWithoutEvaluatingValues proves the Seatbelt
// reader applies assignments from the private fd and treats a value as data: a
// value carrying shell syntax must arrive unchanged, a dotted name (legal for a
// process environment but not for a shell builtin) must be set, an empty value
// must stay empty, and an unset name must be gone. It runs the same script
// macOS's /usr/bin/perl executes, using the host perl.
func TestChildEnvScriptAppliesTheFdWithoutEvaluatingValues(t *testing.T) {
	reader, err := exec.LookPath(childEnvReader)
	if err != nil {
		t.Skipf("child-env reader %s not installed: %v", childEnvReader, err)
	}
	const value = "line1\nline2 $HOME $(id) `id`"
	f, err := childEnvFile(BackendSeatbelt, childEnvDelta{
		Set: map[string]string{
			"SECRET_VALUE":       value,
			"logging.level.root": "debug",
			"EMPTY_VALUE":        "",
		},
		Unset: []string{"AMBIENT_SECRET"},
	})
	if err != nil {
		t.Fatalf("childEnvFile: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	cmd := exec.Command(reader, "-e", childEnvScript(3), "/usr/bin/env")
	cmd.Env = []string{"AMBIENT_SECRET=ambient", "PATH=/usr/bin:/bin"}
	cmd.ExtraFiles = []*os.File{f}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child-env script: %v: %s", err, out)
	}
	env := string(out)
	for _, want := range []string{
		"SECRET_VALUE=" + value + "\n",
		"logging.level.root=debug\n",
		"EMPTY_VALUE=\n",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("child environment is missing %q:\n%s", want, env)
		}
	}
	if strings.Contains(env, "AMBIENT_SECRET=") {
		t.Errorf("unset name must not reach the child:\n%s", env)
	}
	// The reader closes the private fd before exec, so the server inherits no
	// extra descriptor.
	if _, err := os.Stat("/dev/fd"); err == nil {
		probe, err := childEnvFile(BackendSeatbelt, childEnvDelta{Set: map[string]string{"PROBE": "x"}})
		if err != nil {
			t.Fatalf("childEnvFile: %v", err)
		}
		t.Cleanup(func() { _ = probe.Close() })
		fdCheck := exec.Command(reader, "-e", childEnvScript(3), "/bin/sh", "-c", `if [ -e /dev/fd/3 ]; then echo open; else echo closed; fi`)
		fdCheck.ExtraFiles = []*os.File{probe}
		fdOut, err := fdCheck.CombinedOutput()
		if err != nil {
			t.Fatalf("fd check: %v: %s", err, fdOut)
		}
		if strings.TrimSpace(string(fdOut)) != "closed" {
			t.Errorf("child inherited the private fd: %s", fdOut)
		}
	}
}

// TestChildEnvRejectsEmbeddedNUL is the review fix for the private channel's
// framing: the payload is NUL-delimited, so a configured name or value carrying
// a NUL byte would split one record into several and let the trailing bytes be
// read as launcher flags by bwrap's --args (or as another assignment by the
// Seatbelt reader). The spawn is refused before anything is encoded, the
// command is left untouched, and the error names the variable without echoing
// its value.
func TestChildEnvRejectsEmbeddedNUL(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	const injected = "fixture-value-before-the-nul"
	cases := []struct {
		name     string
		env      string
		wantName string
	}{
		{"value", "MCP_TOKEN=" + injected + "\x00--args", "MCP_TOKEN"},
		{"name", "MCP\x00TOKEN=x", "MCP"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
			cmd.Env = []string{tc.env}
			orig := slices.Clone(cmd.Args)
			err := w.Confine(cmd, cwd)
			if err == nil {
				t.Fatal("a child env carrying a NUL byte must be refused")
			}
			if !strings.Contains(err.Error(), tc.wantName) {
				t.Errorf("error must name the offending variable: %v", err)
			}
			if strings.Contains(err.Error(), injected) {
				t.Errorf("error must not echo the value: %v", err)
			}
			if !slices.Equal(cmd.Args, orig) || cmd.ExtraFiles != nil {
				t.Errorf("a refused spawn must leave the command untouched: args=%v extraFiles=%v", cmd.Args, cmd.ExtraFiles)
			}
		})
	}
}

// TestConfineWiresSeatbeltReader proves the production Seatbelt
// wiring on a host that cannot run sandbox-exec: it drives the real
// Confine, so the test fails if the wrapper stops attaching the
// payload fd or stops splicing the reader at the fd the payload actually landed
// on. Only the platform-specific policy rendering is stubbed (wrapSeatbelt is
// the package's existing seam); the same argv builder the darwin path uses still
// produces the sandbox-exec command. The live darwin suite proves the whole
// thing against the real kernel.
func TestConfineWiresSeatbeltReader(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeRestricted, true)
	rp.Backend = BackendSeatbelt
	sessionTmp := t.TempDir()
	realWrap := wrapSeatbelt
	wrapSeatbelt = func(argv []string, stubPolicy ResolvedPolicy, stubDirs SessionDirs, _ string) ([]string, error) {
		text, params := SeatbeltPolicy(stubPolicy, stubDirs, nil)
		return seatbeltArgs("/usr/bin/sandbox-exec", text, params, argv), nil
	}
	t.Cleanup(func() { wrapSeatbelt = realWrap })
	w, err := NewWrapper(rp, "/usr/bin/sandbox-exec", SessionDirs{Scratch: sessionTmp})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	const secret = "seatbelt-fixture-secret-value-7009"
	cmd := exec.Command("/usr/bin/env") //nolint:noctx // test-only cmd, never run
	cmd.Env = []string{"logging.level.root=debug", "MCP_SERVER_TOKEN=" + secret}
	orig := slices.Clone(cmd.Args)
	// A pre-existing extra file makes the payload land on child fd 4, so the
	// reader script must name the fd Confine computed, not a hardcoded 3.
	prior, err := os.CreateTemp(t.TempDir(), "prior-fd-*")
	if err != nil {
		t.Fatalf("create prior extra fd: %v", err)
	}
	t.Cleanup(func() { _ = prior.Close() })
	cmd.ExtraFiles = []*os.File{prior}

	if err := w.Confine(cmd, cwd); err != nil {
		t.Fatalf("Confine: %v", err)
	}

	if len(cmd.ExtraFiles) != 2 {
		t.Fatalf("confined command must gain exactly one private env fd, got %d extra files", len(cmd.ExtraFiles))
	}
	set, unset := seatbeltChildEnv(t, cmd, 1)
	if set["MCP_SERVER_TOKEN"] != secret || set["logging.level.root"] != "debug" {
		t.Errorf("private child-env fd did not carry the assignments: set=%v unset=%v", set, unset)
	}
	if !slices.Equal(unset, []string{"PATH"}) {
		t.Errorf("private child-env fd unsets = %v, want the launcher's PATH", unset)
	}

	reader := slices.Index(cmd.Args, childEnvReader)
	if reader < 0 || reader+2 >= len(cmd.Args) || cmd.Args[reader+1] != "-e" {
		t.Fatalf("seatbelt wrapper must invoke the fd reader with a script: %v", cmd.Args)
	}
	if want := "my $fd = 4;"; !strings.Contains(cmd.Args[reader+2], want) {
		t.Errorf("reader script must name the fd the payload landed on (%q): %q", want, cmd.Args[reader+2])
	}
	if !slices.Equal(cmd.Args[reader+3:], orig) {
		t.Errorf("original command must follow the reader untouched: %v", cmd.Args)
	}
	// The assignments are on the far side of the launcher: neither its argv nor
	// its environment may carry the secret.
	assertNoArgvValue(t, cmd.Args, secret)
	for _, kv := range cmd.Env {
		if strings.Contains(kv, secret) {
			t.Errorf("configured secret is in the launcher environment: %q", kv)
		}
	}
}

// TestChildEnvFdRoundTripsThroughRealBwrap proves the Linux path end to end:
// a configured value reaches the confined child's environment while staying off
// the launcher's command line.
func TestChildEnvFdRoundTripsThroughRealBwrap(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	const secret = "child-env-fixture-value-4e11"
	cmd := exec.Command("/bin/sh", "-c", `printf '%s' "$MCP_SERVER_TOKEN"`)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "MCP_SERVER_TOKEN=" + secret}
	if err := w.Confine(cmd, cwd); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	t.Cleanup(func() { _ = Admit(context.Background(), cmd) })
	assertNoArgvValue(t, cmd.Args, secret)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start confined command: %v", err)
	}
	if err := Admit(context.Background(), cmd); err != nil {
		_ = cmd.Wait()
		t.Fatalf("admit confined command: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("confined command: %v: %s", err, out.String())
	}
	if out.String() != secret {
		t.Errorf("confined child saw MCP_SERVER_TOKEN=%q, want %q", out.String(), secret)
	}
}

// A cache root that only becomes a directory after session start (an unmounted
// drive) is judged by the overlay probe when it appears, so a root on a
// filesystem that refuses the overlay is still left out rather than aborting the
// first spawn that makes it servable (#4220).
func TestServableCacheRootProbesARootThatAppearsLate(t *testing.T) {
	dir := overlayFixtureDir(t)
	drive := filepath.Join(dir, "unmounted", "drive")
	link := filepath.Join(dir, "modcache")
	if err := os.Symlink(drive, link); err != nil {
		t.Fatal(err)
	}
	rp := ResolvedPolicy{
		CacheStrategy: CacheOverlay, CacheRoots: []string{link}, cacheRootsAt: map[string]string{link: drive},
		resolveHost: HostFacts{OS: "linux", Home: dir, OverlayLowerOK: func(string) bool { return false }},
	}
	if servableCacheRoot(rp, link) {
		t.Fatal("a dangling cache root must not be served")
	}
	if err := os.MkdirAll(drive, 0o755); err != nil {
		t.Fatal(err)
	}
	if servableCacheRoot(rp, link) {
		t.Errorf("a root the overlay cannot mount must stay unserved once it appears")
	}
	// Control: the same root on a host that can overlay it is served once it appears.
	rp.resolveHost.OverlayLowerOK = func(string) bool { return true }
	if !servableCacheRoot(rp, link) {
		t.Errorf("an overlayable cache root that appears must be served")
	}
}

// The session scratch is allocated after Resolve, so the wrapper drops any
// cache root sharing storage with it (scratch kept under ~/.cache): an overlay
// there would discard the scratch files between commands.
func TestNewWrapperDropsACacheRootHoldingTheSessionScratch(t *testing.T) {
	cache := t.TempDir()
	scratch := filepath.Join(cache, "evener", "scratch")
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	rp := ResolvedPolicy{Backend: BackendBwrap, CacheStrategy: CacheOverlay, CacheRoots: []string{cache}}
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: scratch})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(w.Policy().CacheRoots, cache) {
		t.Errorf("a cache root holding the session scratch must not be overlaid: %v", w.Policy().CacheRoots)
	}
}

// The same holds for the session temp directory, whose files a later command
// must find where an earlier one left them.
func TestNewWrapperDropsACacheRootHoldingTheSessionTmp(t *testing.T) {
	cache := t.TempDir()
	tmp := filepath.Join(cache, "evener", "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	rp := ResolvedPolicy{Backend: BackendBwrap, CacheStrategy: CacheOverlay, CacheRoots: []string{cache}}
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: t.TempDir(), Tmp: tmp})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(w.Policy().CacheRoots, cache) {
		t.Errorf("a cache root holding the session temp directory must not be overlaid: %v", w.Policy().CacheRoots)
	}
}

// Each spawn applies the sharing rule again: a write root whose link has been
// retargeted into a cache since resolution keeps that cache from being
// overlaid at the next spawn, and the cache is served again once it points
// elsewhere.
func TestServableCacheRootJudgesSharingAtEachSpawn(t *testing.T) {
	cache, elsewhere := clean(t.TempDir()), clean(t.TempDir())
	link := filepath.Join(t.TempDir(), "library")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	rp := ResolvedPolicy{CacheStrategy: CacheOverlay, CacheRoots: []string{cache}}
	rp.Spawned.WriteRoots = []string{link}
	if !servableCacheRoot(rp, cache) {
		t.Fatalf("fixture: the cache must be served while the write root points elsewhere")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cache, link); err != nil {
		t.Fatal(err)
	}
	if servableCacheRoot(rp, cache) {
		t.Errorf("a cache a write root now lands in must not be overlaid")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	if !servableCacheRoot(rp, cache) {
		t.Errorf("the cache must be served again once the write root points elsewhere")
	}
}

// TestModeRoundTrip proves every Mode round-trips through its wire name and
// that an unknown name is a typed error (not a silent default). The mode name
// is what the --sandbox flag carries and what a session persists, so a drift
// between String() and ParseMode would corrupt a resumed session's policy.
func TestModeRoundTrip(t *testing.T) {
	t.Parallel()
	for _, m := range AllModes() {
		name := m.String()
		if name == "" {
			t.Fatalf("Mode(%d).String() is empty", int(m))
		}
		got, err := ParseMode(name)
		if err != nil {
			t.Fatalf("ParseMode(%q): unexpected error %v", name, err)
		}
		if got != m {
			t.Fatalf("ParseMode(%q) = %v, want %v", name, got, m)
		}
	}

	// Off must be the zero value so a nil/absent policy is exactly today's
	// behavior (the whole "off is a no-op" guarantee rides on this).
	if ModeOff != 0 {
		t.Fatalf("ModeOff must be the zero value, got %d", int(ModeOff))
	}

	// The four spec mode names, spelled exactly as the --sandbox flag accepts.
	wantNames := map[Mode]string{
		ModeOff:            "off",
		ModeReadOnly:       "read-only",
		ModeWorkspaceWrite: "workspace-write",
		ModeRestricted:     "restricted",
	}
	for m, want := range wantNames {
		if got := m.String(); got != want {
			t.Errorf("Mode %d name = %q, want %q", int(m), got, want)
		}
	}

	if _, err := ParseMode("bogus"); err == nil {
		t.Error("ParseMode(\"bogus\") should error on an unknown name")
	}
	if _, err := ParseMode(""); err == nil {
		t.Error("ParseMode(\"\") should error on an empty name")
	}
	// Case/whitespace are normalized so "--sandbox Read-Only" and stray spaces
	// still resolve rather than silently falling through to a refusal path.
	if got, err := ParseMode("  Read-Only "); err != nil || got != ModeReadOnly {
		t.Errorf("ParseMode(\"  Read-Only \") = %v, %v; want ModeReadOnly, nil", got, err)
	}
}

// TestAtLeastAsConfiningMatrix pins the full mode-confinement lattice used by the
// per-delegate sandbox no-escalation floor: child.AtLeastAsConfining(parent) is
// true iff the child is no looser than the parent on BOTH the read and write axes.
// Modes are NOT a total order — read-only and restricted are incomparable and must
// be refused BOTH directions — so the whole 4x4 matrix is pinned cell-by-cell. A
// single wrong cell is a containment hole (a delegate less confined than its
// parent) or a false refusal.
func TestAtLeastAsConfiningMatrix(t *testing.T) {
	t.Parallel()
	// rows = child, cols = parent; want[child][parent] per the spec's matrix.
	want := map[Mode]map[Mode]bool{
		ModeOff: {
			ModeOff: true, ModeReadOnly: false, ModeWorkspaceWrite: false, ModeRestricted: false,
		},
		ModeReadOnly: {
			ModeOff: true, ModeReadOnly: true, ModeWorkspaceWrite: true, ModeRestricted: false,
		},
		ModeWorkspaceWrite: {
			ModeOff: true, ModeReadOnly: false, ModeWorkspaceWrite: true, ModeRestricted: false,
		},
		ModeRestricted: {
			ModeOff: true, ModeReadOnly: false, ModeWorkspaceWrite: true, ModeRestricted: true,
		},
	}
	for _, child := range AllModes() {
		for _, parent := range AllModes() {
			if got := child.AtLeastAsConfining(parent); got != want[child][parent] {
				t.Errorf("%s.AtLeastAsConfining(%s) = %v, want %v", child, parent, got, want[child][parent])
			}
		}
	}

	// The incomparable pair is refused BOTH directions — the property the plan
	// calls out explicitly, restated so a regression names it.
	if ModeReadOnly.AtLeastAsConfining(ModeRestricted) {
		t.Error("read-only must NOT be at least as confining as restricted (incomparable: read-only reads outside the worktree)")
	}
	if ModeRestricted.AtLeastAsConfining(ModeReadOnly) {
		t.Error("restricted must NOT be at least as confining as read-only (incomparable: restricted writes the worktree)")
	}

	// Every mode is at least as confining as itself (reflexive), and every mode is
	// allowed under an off parent (off is loosest on both axes).
	for _, m := range AllModes() {
		if !m.AtLeastAsConfining(m) {
			t.Errorf("%s must be at least as confining as itself", m)
		}
		if !m.AtLeastAsConfining(ModeOff) {
			t.Errorf("%s must be allowed under an off parent", m)
		}
	}
}

// TestDefaultDenylistIncludesPseudoFS pins the spec's secrets+pseudo-fs denylist
// exactly: the pseudo-filesystem masks (so read_file("/proc/<evener-pid>/environ")
// can't read evener's own API key) and every credential directory. A dropped entry
// here is a silent hole in the containment floor.
func TestDefaultDenylistIncludesPseudoFS(t *testing.T) {
	t.Parallel()
	home := "/fixture-home/tester"
	got := DefaultDenylist(home)

	wantPseudoFS := []string{
		"/proc", "/sys", "/dev/fd", "/dev/mem", "/run/user",
		"/run/docker.sock", "/var/run/docker.sock", "/run/podman/podman.sock",
		"/run/containerd/containerd.sock", "/run/dbus/system_bus_socket",
	}
	for _, p := range wantPseudoFS {
		if !slices.Contains(got, p) {
			t.Errorf("default denylist missing pseudo-fs path %q; got %v", p, got)
		}
	}

	wantSecrets := []string{
		".ssh", ".aws", ".config/gcloud", ".netrc", ".config/evener",
		".gnupg", ".docker/config.json", ".kube", ".git-credentials",
	}
	for _, rel := range wantSecrets {
		abs := filepath.Join(home, rel)
		if !slices.Contains(got, abs) {
			t.Errorf("default denylist missing credential path %q; got %v", abs, got)
		}
	}

	// Every entry is absolute after resolution — the enforcement layers compare
	// absolute paths, so a relative leak would never match and silently allow.
	for _, p := range got {
		if !filepath.IsAbs(p) {
			t.Errorf("default denylist entry %q is not absolute", p)
		}
	}

	// Exact-set assertion: the default denylist is precisely the pseudo-fs set
	// plus the home-resolved credential set — no more, no less. Inclusion checks
	// alone would miss an accidental extra/duplicated entry; the spec says the
	// set matches "exactly", so pin cardinality and membership.
	want := append([]string{}, wantPseudoFS...)
	for _, rel := range wantSecrets {
		want = append(want, filepath.Join(home, rel))
	}
	slices.Sort(want)
	gotSorted := append([]string{}, got...)
	slices.Sort(gotSorted)
	if !slices.Equal(gotSorted, want) {
		t.Errorf("default denylist is not the exact spec set:\n got: %v\nwant: %v", gotSorted, want)
	}
}

// TestDefaultDenylistIsCopy guards value-immutability: DefaultDenylist must hand
// back a fresh slice each call so a caller mutating the result can never poison
// the process-wide default set (a mid-session denylist relaxation would be an
// escape).
func TestDefaultDenylistIsCopy(t *testing.T) {
	t.Parallel()
	home := "/fixture-home/tester"
	a := DefaultDenylist(home)
	if len(a) == 0 {
		t.Fatal("default denylist is empty")
	}
	a[0] = "/tmp/poisoned"
	b := DefaultDenylist(home)
	if b[0] == "/tmp/poisoned" {
		t.Fatal("DefaultDenylist returned an aliased slice; mutation leaked into the default set")
	}
}

// TestPolicyDenylistAddRemove proves the user extension knobs: an add extends
// the masked set, a remove punches a hole in the default set, and the resolution
// is a pure function of the (immutable) SandboxPolicy value — there is no mutator
// the model could reach mid-session.
func TestPolicyDenylistAddRemove(t *testing.T) {
	t.Parallel()
	home := "/fixture-home/tester"

	pol := SandboxPolicy{
		Mode:        ModeRestricted,
		DenylistAdd: []string{"/opt/secret-vault", ".myapp/creds"},
		// Punch a hole in a removable credential entry, and ATTEMPT to remove a
		// pseudo-fs floor entry (which must be ignored — see below).
		DenylistRemove: []string{".config/evener", "/proc"},
	}

	eff := pol.EffectiveDenylist(home)

	// Added absolute + added home-relative both present.
	if !slices.Contains(eff, "/opt/secret-vault") {
		t.Errorf("user-added absolute path missing from effective denylist: %v", eff)
	}
	if !slices.Contains(eff, filepath.Join(home, ".myapp", "creds")) {
		t.Errorf("user-added home-relative path missing from effective denylist: %v", eff)
	}
	// Removed entry is gone even though it is in the default set.
	removed := filepath.Join(home, ".config", "evener")
	if slices.Contains(eff, removed) {
		t.Errorf("user-removed path %q still present in effective denylist: %v", removed, eff)
	}
	// The pseudo-fs floor is NON-REMOVABLE: even an explicit DenylistRemove of
	// /proc must be ignored (masking /proc guards evener's own API key in
	// /proc/<pid>/environ — a user must not be able to punch that hole open).
	if !slices.Contains(eff, "/proc") {
		t.Errorf("DenylistRemove punched the non-removable /proc floor: %v", eff)
	}
	for _, floor := range []string{"/sys", "/dev/fd", "/dev/mem", "/run/user"} {
		if !slices.Contains(eff, floor) {
			t.Errorf("effective denylist dropped pseudo-fs floor entry %q: %v", floor, eff)
		}
	}

	// Purity: resolving twice yields equal results and does not mutate the policy.
	eff2 := pol.EffectiveDenylist(home)
	if !slices.Equal(eff, eff2) {
		t.Errorf("EffectiveDenylist is not deterministic:\n first: %v\nsecond: %v", eff, eff2)
	}
	if len(pol.DenylistAdd) != 2 || len(pol.DenylistRemove) != 2 {
		t.Errorf("EffectiveDenylist mutated the policy value: %+v", pol)
	}
}

// TestDenylistAddIgnoresBlankEntries: an empty or whitespace-only denylist entry
// masks nothing; it must not turn into the home directory itself.
func TestDenylistAddIgnoresBlankEntries(t *testing.T) {
	t.Parallel()
	home := "/fixture-home/tester"
	base := SandboxPolicy{Mode: ModeRestricted}.EffectiveDenylist(home)
	got := SandboxPolicy{Mode: ModeRestricted, DenylistAdd: []string{"", "   ", "\t"}}.EffectiveDenylist(home)
	if !slices.Equal(got, base) {
		t.Errorf("blank denylist entries changed the effective denylist:\n got: %v\nwant: %v", got, base)
	}
}

func TestModeIsOff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{name: "off", value: "off", want: true},
		{name: "empty defaults off", value: "", want: true},
		{name: "upper with spaces", value: "  OFF  ", want: true},
		{name: "restricted is not off", value: "restricted", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ModeIsOff(tc.value); got != tc.want {
				t.Errorf("ModeIsOff(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestAsDenied(t *testing.T) {
	t.Parallel()
	for _, err := range []error{nil, errors.New("other")} {
		d, ok := AsDenied(err)
		if ok || d != nil {
			t.Fatalf("AsDenied(%v) = (%v, %v), want (nil, false)", err, d, ok)
		}
	}

	original := &DeniedError{Tool: "read_file", Reason: "outside read roots"}
	d, ok := AsDenied(original)
	if !ok || d != original {
		t.Fatalf("AsDenied(original) = (%v, %v), want original pointer and true", d, ok)
	}

	wrapped := errors.Join(errors.New("outer"), original)
	d, ok = AsDenied(wrapped)
	if !ok || d != original {
		t.Fatalf("AsDenied(wrapped) = (%v, %v), want original pointer and true", d, ok)
	}
}

func TestDenialReasonCurable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		reason DenialReason
		want   bool
	}{
		{name: "outside read roots", reason: DenialOutsideReadRoots, want: true},
		{name: "outside write roots", reason: DenialOutsideWriteRoots, want: true},
		{name: "writes disabled", reason: DenialWritesDisabled, want: true},
		{name: "root target", reason: DenialRootTarget, want: false},
		{name: "masked", reason: DenialMasked, want: false},
		{name: "git protected", reason: DenialGitProtected, want: false},
		{name: "symlink", reason: DenialSymlink, want: false},
		{name: "escape", reason: DenialEscape, want: false},
		{name: "unspecified", reason: DenialUnspecified, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.reason.Curable(); got != tc.want {
				t.Errorf("%v.Curable() = %v, want %v", tc.reason, got, tc.want)
			}
		})
	}
}

func TestDeniedErrorRedaction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		err          DeniedError
		wantRedacted string
		forbidInMsg  []string
	}{
		{"omits full path", DeniedError{Mode: ModeWorkspaceWrite, Tool: "write_file", Path: "/fixture-home/alice/.ssh/id_rsa", Reason: "credential path masked"}, "id_rsa", []string{"/fixture-home/alice/.ssh"}},
		{"absolute path basename", DeniedError{Path: "/fixture-home/alice/.aws/credentials"}, "credentials", nil},
		{"relative path unchanged", DeniedError{Path: "pkg/secret.go"}, "pkg/secret.go", nil},
		{"empty path", DeniedError{}, "", nil},
		{"sensitive omits basename", DeniedError{Mode: ModeReadOnly, Tool: "read_file", Path: "/fixture-home/alice/.ssh/id_rsa", Reason: "credential path masked", Sensitive: true}, "<denied>", []string{"id_rsa", ".ssh"}},
		{"non-sensitive keeps basename", DeniedError{Tool: "write_file", Path: "/fixture-home/alice/notes/todo.txt"}, "todo.txt", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.err.Redacted(); got != tc.wantRedacted {
				t.Fatalf("Redacted() = %q, want %q", got, tc.wantRedacted)
			}
			msg := tc.err.Error()
			for _, forbid := range tc.forbidInMsg {
				if strings.Contains(msg, forbid) {
					t.Fatalf("message %q must not echo %q", msg, forbid)
				}
			}
		})
	}
}

func TestDeniedErrorMessage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  DeniedError
		want string
	}{
		{
			name: "restricted non-sensitive path is named in the denial message",
			err: DeniedError{
				Mode:   ModeRestricted,
				Tool:   "write_file",
				Path:   "/fixture-home/alice/notes/todo.txt",
				Reason: "outside the sandbox's writable roots; this sandbox policy is fixed for the session",
			},
			want: "sandbox: write_file denied (todo.txt): outside the sandbox's writable roots; this sandbox policy is fixed for the session [sandbox mode: restricted]",
		},
		{
			name: "restricted sensitive path is redacted from the denial message",
			err: DeniedError{
				Mode:      ModeRestricted,
				Tool:      "write_file",
				Path:      "/fixture-home/alice/.ssh/id_rsa",
				Reason:    "credential or pseudo-filesystem path is masked",
				Sensitive: true,
			},
			want: "sandbox: write_file denied (<denied>): credential or pseudo-filesystem path is masked [sandbox mode: restricted]",
		},
		{
			name: "off mode omits the mode tag",
			err: DeniedError{
				Mode:   ModeOff,
				Tool:   "write_file",
				Path:   "/fixture-home/alice/notes/todo.txt",
				Reason: "outside the sandbox's writable roots; this sandbox policy is fixed for the session",
			},
			want: "sandbox: write_file denied (todo.txt): outside the sandbox's writable roots; this sandbox policy is fixed for the session",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.err.Error(); got != tc.want {
				t.Errorf("Error() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestNewEscalationRequest: the approval card for a denial names exactly what an
// approval reaches. A file-tool denial is precise and did not run; a denial that
// carries a command is a shell denial that may have partly run; a symlinked
// request shows the resolved target with the spelling asked for; a sensitive
// path is never shown.
func TestNewEscalationRequest(t *testing.T) {
	t.Parallel()
	t.Run("file tool", func(t *testing.T) {
		t.Parallel()
		got := NewEscalationRequest("esc_1", &DeniedError{Mode: ModeReadOnly, Tool: "write_file", Path: "/wt/f"})
		want := EscalationRequest{ID: "esc_1", Mode: ModeReadOnly, Tool: "write_file", Kind: EscalationFileTool, DeniedPath: "/wt/f"}
		if got != want {
			t.Errorf("request = %+v, want %+v", got, want)
		}
	})
	t.Run("shell", func(t *testing.T) {
		t.Parallel()
		d := &DeniedError{Mode: ModeRestricted, Tool: "shell", Path: "/etc/x", Command: "cat /etc/x", OutputSoFar: "partial"}
		got := NewEscalationRequest("esc_2", d)
		want := EscalationRequest{
			ID: "esc_2", Mode: ModeRestricted, Tool: "shell", Kind: EscalationShell, DeniedPath: "/etc/x",
			Command: "cat /etc/x", OutputSoFar: "partial", PartiallyRan: true,
		}
		if got != want {
			t.Errorf("request = %+v, want %+v", got, want)
		}
	})
	t.Run("symlinked path", func(t *testing.T) {
		t.Parallel()
		got := NewEscalationRequest("esc_3", &DeniedError{Tool: "write_file", Path: "/wt/link/out", GrantTarget: "/real/out"})
		if got.DeniedPath != "/real/out" || got.RequestedPath != "/wt/link/out" {
			t.Errorf("request = target %q requested %q, want /real/out and /wt/link/out", got.DeniedPath, got.RequestedPath)
		}
	})
	t.Run("sensitive path", func(t *testing.T) {
		t.Parallel()
		got := NewEscalationRequest("esc_4", &DeniedError{Tool: "read_file", Path: "/fixture-home/u/.ssh/id_rsa", GrantTarget: "/real/id_rsa", Sensitive: true})
		if got.DeniedPath == "/fixture-home/u/.ssh/id_rsa" || got.DeniedPath == "/real/id_rsa" || got.RequestedPath != "" {
			t.Errorf("request exposes a sensitive path: %+v", got)
		}
	})
}

// TestProviderWebRegistry pins registry provider IDs and fail-closed net=off
// refusal for both known and unknown providers.
func TestProviderWebRegistry(t *testing.T) {
	for _, tc := range []struct {
		id     string
		egress bool
		known  bool
	}{
		{"openai", true, true},
		{"openai-codex", true, true},
		{"anthropic", true, true},
		{"google", true, true},
		{"gemini", true, false}, // retired tag
		{"some-new-provider", true, false},
	} {
		egress, known := WebEgress(tc.id)
		if egress != tc.egress || known != tc.known {
			t.Errorf("WebEgress(%q) = (%v, %v), want (%v, %v)", tc.id, egress, known, tc.egress, tc.known)
		}
		if ProviderWebAllowedUnderNetOff(tc.id) {
			t.Errorf("%q must be refused under net=off", tc.id)
		}
	}
}

func TestEnforcementLine(t *testing.T) {
	// off announces nothing.
	if got := EnforcementLine(ResolvedPolicy{Mode: ModeOff}); got != "" {
		t.Errorf("off must produce no enforcement line, got %q", got)
	}
	rp := ResolvedPolicy{Mode: ModeWorkspaceWrite, Network: false, Backend: BackendBwrap, CacheStrategy: CacheSessionPrivate}
	line := EnforcementLine(rp)
	for _, want := range []string{"bwrap", "enforcing workspace-write", "network off", "secrets masked", "cache private"} {
		if !strings.Contains(line, want) {
			t.Errorf("enforcement line %q must mention %q", line, want)
		}
	}
	// The old CLI-flag/cache-jargon must be gone: plain words only.
	if strings.Contains(line, "--sandbox") || strings.Contains(line, "session-private") || strings.Contains(line, "overlay") {
		t.Errorf("enforcement line %q must not use flag/cache jargon", line)
	}
	overlay := EnforcementLine(ResolvedPolicy{Mode: ModeWorkspaceWrite, Network: true, Backend: BackendBwrap, CacheStrategy: CacheOverlay})
	if !strings.Contains(overlay, "network on") || !strings.Contains(overlay, "secrets masked") || !strings.Contains(overlay, "cache shared-read/private-write") {
		t.Errorf("enforcement line %q must reflect net on + secrets masked + shared-read/private-write cache", overlay)
	}
}

// darwinHostWithDeveloperTools is a Seatbelt-capable Mac whose probe found the
// given developer-toolchain roots.
func darwinHostWithDeveloperTools(roots ...string) HostFacts {
	h := darwinSeatbeltHost()
	h.DeveloperToolRoots = roots
	return h
}

// developerToolDirs materializes two real directories standing in for
// /Applications/Xcode.app and /Library/Developer/CommandLineTools. They must
// exist on disk because RootGuard stats a candidate to compare file identities.
func developerToolDirs(t *testing.T) (xcode, clt string) {
	t.Helper()
	base := t.TempDir()
	xcode = filepath.Join(base, "Xcode.app")
	clt = filepath.Join(base, "CommandLineTools")
	for _, d := range []string{xcode, clt} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return xcode, clt
}

// TestProbeDeveloperToolRootsHandlesAMissingToolchain: xcode-select failing, or
// naming a directory that does not exist, must contribute nothing rather than
// emit a bogus root.
func TestProbeDeveloperToolRootsHandlesAMissingToolchain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		system stubProbeSystem
	}{
		{"xcode-select fails", stubProbeSystem{xcodeSelectErr: errors.New("no developer dir")}},
		{"xcode-select is silent", stubProbeSystem{xcodeSelectOut: "\n"}},
		{"the named directory is absent", stubProbeSystem{xcodeSelectOut: "/nonexistent/Developer\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, root := range probeDeveloperToolRoots(tc.system) {
				if root != commandLineToolsRoot {
					t.Errorf("unexpected developer root %q", root)
				}
			}
		})
	}
}

// TestEnclosingAppBundleWidensToTheBundle: an Xcode install's active developer
// directory is inside the .app, but its tools dyld-load frameworks and stat an
// Info.plist from SIBLING bundle directories, so the bundle is the grant unit. A
// developer directory outside any bundle (the Command Line Tools) is unchanged.
func TestEnclosingAppBundleWidensToTheBundle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"/Applications/Xcode.app/Contents/Developer", "/Applications/Xcode.app"},
		{"/Applications/Xcode-beta.app/Contents/Developer", "/Applications/Xcode-beta.app"},
		{"/Library/Developer/CommandLineTools", "/Library/Developer/CommandLineTools"},
		{"", ""},
	} {
		if got := enclosingAppBundle(tc.in); got != tc.want {
			t.Errorf("enclosingAppBundle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// goRootDir materializes a directory standing in for a Go toolchain installed
// under the home directory, with the go binary a PATH entry names. It exists on
// disk because the probe reads the layout and RootGuard stats a grant, and its
// path is symlink-resolved because a grant is compared in canonical form.
func goRootDir(t *testing.T) string {
	t.Helper()
	root := filepath.Join(testfs.CanonicalTempDir(t), "sdk", "go1.27.5")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "go"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	// The toolchain's own tools, which the probe requires before granting, for
	// the platform the fake host reports.
	tool := filepath.Join(root, "pkg", "tool", (goRootProbeSystem{}).goos()+"_"+runtime.GOARCH)
	if err := os.MkdirAll(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tool, "compile"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

// goLink returns a path standing in for a go that PATH names through a link
// from a bin directory outside the toolchain (Homebrew's, ~/.local/bin).
func goLink(t *testing.T, target, dir string) string {
	t.Helper()
	link := filepath.Join(dir, "go")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

// goRootHosts are the host facts of each backend restricted mode runs on. The
// Go toolchain grant is not a macOS concern, so neither backend may skip it.
func goRootHosts(goRoot string) map[string]HostFacts {
	darwin := darwinSeatbeltHost()
	darwin.GoRoot = goRoot
	linux := bwrapHost()
	linux.GoRoot = goRoot
	return map[string]HostFacts{"seatbelt": darwin, "bwrap": linux}
}

// TestGoRootGrantByMode: a restricted session's SPAWNED processes may read
// the Go toolchain the go on PATH runs from, while the model's file tools stay
// confined to the worktree. The other modes' spawned layer already reads
// anywhere minus the denylist, so the grant must add nothing there (a stray
// root list would turn ReadAnywhere into a roots-only surface for a backend
// that consults ReadRoots).
func TestGoRootGrantByMode(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	cwd := mainRepo(t)

	for name, host := range goRootHosts(root) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
			if err != nil {
				t.Fatalf("Resolve(restricted): %v", err)
			}
			if !slices.Contains(rp.Spawned.ReadRoots, root) {
				t.Errorf("restricted spawned read roots must include the Go toolchain root %q, got %v", root, rp.Spawned.ReadRoots)
			}
			if slices.Contains(rp.FileTool.ReadRoots, root) {
				t.Errorf("the Go toolchain root %q must NOT reach the file-tool layer: %v", root, rp.FileTool.ReadRoots)
			}

			for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite} {
				rp, err := Resolve(SandboxPolicy{Mode: mode}, host, cwd)
				if err != nil {
					t.Fatalf("Resolve(%v): %v", mode, err)
				}
				if slices.Contains(rp.Spawned.ReadRoots, root) {
					t.Errorf("%v spawned read roots must not gain the Go toolchain root %q: %v", mode, root, rp.Spawned.ReadRoots)
				}
			}
		})
	}
}

// TestGoRootRefusesSharedTrees proves the grant reuses the RootGuard. The root
// is derived from a PATH entry, so it is untrusted input like every other
// configured root: one that names the home directory, an ancestor of it, or a
// temp root would hand a spawned process a whole multi-tenant tree, and the
// denylist could not catch it because that tree sits above every masked path.
func TestGoRootRefusesSharedTrees(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	home := filepath.Dir(cwd) // make the worktree sit under the resolved home

	for _, tc := range []struct{ name, goRoot string }{
		{"the home directory", home},
		{"an ancestor of the home directory", filepath.Dir(home)},
		{"a temp root", os.TempDir()},
		{"a relative path", "relative/go"},
		{"nothing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for name, base := range goRootHosts(tc.goRoot) {
				host := base
				host.Home = home
				rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
				if err != nil {
					t.Fatalf("Resolve(%s): %v", name, err)
				}
				for _, granted := range rp.Spawned.ReadRoots {
					if granted == tc.goRoot {
						t.Errorf("%s granted the Go toolchain root %q, got roots %v", name, tc.goRoot, rp.Spawned.ReadRoots)
					}
					if granted != cwd && identifier.PathUnder(cwd, granted) {
						t.Errorf("%s granted %q, an ancestor of the worktree %q", name, granted, cwd)
					}
				}
			}
		})
	}
}

// TestGoToolchainInsideTheWorktreeAddsNoRoot: a toolchain the checkout ships is
// admitted with the worktree. Naming it again as a root would grant whatever
// replaces it.
func TestGoToolchainInsideTheWorktreeAddsNoRoot(t *testing.T) {
	t.Parallel()
	cwd := writableMainRepo(t)
	toolchain := filepath.Join(cwd, "vendor", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(cwd, "vendor")) })

	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	if slices.Contains(rp.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain inside the worktree must not be a read root of its own: %v", rp.Spawned.ReadRoots)
	}
}

// goRootProbeSystem stands in for a host whose own PATH holds, or does not
// hold, the given go.
type goRootProbeSystem struct {
	stubProbeSystem
	goBin             string
	noGoOnProcessPath bool
	goosValue         string // the platform the fake host reports, when not the stub's
}

func (s goRootProbeSystem) goos() string {
	if s.goosValue != "" {
		return s.goosValue
	}
	return s.stubProbeSystem.goos()
}

func (s goRootProbeSystem) lookPath(name string) (string, error) {
	if name == "go" && s.goBin != "" && !s.noGoOnProcessPath {
		return s.goBin, nil
	}
	return "", errors.New("not found")
}

// nonDirectoryFile answers from the real filesystem: the probe reads the
// toolchain layout around the path lookPath named.
func (s goRootProbeSystem) nonDirectoryFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// TestProbeGoRootNamesTheToolchainOnPath: PATH names go through the toolchain's
// own bin directory, or through a link from another bin directory. Either way
// the grant is the toolchain the binary lives in.
func TestProbeGoRootNamesTheToolchainOnPath(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	goBin := filepath.Join(root, "bin", "go")
	link := goLink(t, goBin, t.TempDir())

	for name, path := range map[string]string{
		"the toolchain's own bin directory": goBin,
		"a link from another bin directory": link,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := probeGoRoot(goRootProbeSystem{goBin: path}); got != root {
				t.Errorf("probeGoRoot(%q) = %q, want %q", path, got, root)
			}
		})
	}
}

// TestProbeGoRootContributesNothing: no go on PATH, a link whose target is
// gone, a version manager's shim (a program of its own, not a link into a
// toolchain), or a relative entry must report nothing rather than emit a
// bogus root. A session never fails to start over it.
func TestProbeGoRootContributesNothing(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	shims := t.TempDir()
	if err := os.WriteFile(filepath.Join(shims, "go"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	// A wrapper script named go in a bin directory of its own, with no toolchain
	// tools beside it.
	wrapper := filepath.Join(t.TempDir(), "local", "bin")
	if err := os.MkdirAll(wrapper, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wrapper, "go"), nil, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, path string }{
		{"no go on PATH", ""},
		{"a version manager's shim", filepath.Join(shims, "go")},
		{"a wrapper script in a bin directory", filepath.Join(wrapper, "go")},
		{"a link whose target is gone", goLink(t, filepath.Join(root, "bin", "missing"), t.TempDir())},
		{"a relative PATH entry", "relative/bin/go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeGoRoot(goRootProbeSystem{goBin: tc.path}); got != "" {
				t.Errorf("probeGoRoot(%q) = %q, want nothing", tc.path, got)
			}
		})
	}
}

// TestProbeGoRootResolvesGoOnTheCommandPath: a daemon started outside the login
// shell (launchd, systemd, a GUI app) inherits a PATH without the developer
// tool directories, so the probe resolves go where a spawned command does, on
// the PATH commands are given. When that PATH is set it is the only one
// consulted: a go only the daemon's own PATH holds is not one a spawned
// command can run.
func TestProbeGoRootResolvesGoOnTheCommandPath(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	goBin := filepath.Join(root, "bin", "go")
	direct, linked, directory, empty := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Symlink(goBin, filepath.Join(direct, "go")); err != nil {
		t.Fatal(err)
	}
	goLink(t, goBin, linked)
	if err := os.Mkdir(filepath.Join(directory, "go"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		commandPath string
		system      goRootProbeSystem
		wantRoot    string
	}{
		{"go is on the command PATH only", direct, goRootProbeSystem{noGoOnProcessPath: true}, root},
		{"the command PATH links to it", linked, goRootProbeSystem{noGoOnProcessPath: true}, root},
		{"the command PATH names a directory called go", directory, goRootProbeSystem{goBin: goBin}, ""},
		{"the command PATH holds no go", empty, goRootProbeSystem{goBin: goBin}, ""},
		{"no command PATH leaves this process's", "", goRootProbeSystem{goBin: goBin}, root},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			facts := (RealProber{system: tc.system, CommandPATH: tc.commandPath}).Probe()
			if facts.GoRoot != tc.wantRoot {
				t.Errorf("probe found the toolchain at %q, want %q", facts.GoRoot, tc.wantRoot)
			}
		})
	}
}

// TestGoToolchainInsideTheWorktreeIsKnownByIdentity: on a case-insensitive
// filesystem (macOS) PATH may spell the checkout with another capitalisation. A
// toolchain that is inside the worktree by file identity must not become a read
// root of its own whatever its spelling: the worktree already admits it, and a
// separate root would grant whatever a task replaces it with.
func TestGoToolchainInsideTheWorktreeIsKnownByIdentity(t *testing.T) {
	t.Parallel()
	// A checkout whose own name has letters, so another capitalisation of it
	// names the same directory only where the filesystem ignores case.
	cwd := filepath.Join(testfs.CanonicalTempDir(t), "Project")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, cwd, "init", "-q")
	gittest.Run(t, cwd, "commit", "-q", "--allow-empty", "-m", "init")
	toolchain := filepath.Join(cwd, "vendor", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(cwd, "vendor")) })

	spelled := filepath.Join(filepath.Dir(cwd), strings.ToUpper(filepath.Base(cwd)), "vendor", "go")
	if !sameFile(spelled, toolchain) {
		t.Skip("the filesystem distinguishes capitalisation")
	}

	host := darwinSeatbeltHost()
	host.GoRoot = spelled
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	for _, root := range rp.Spawned.ReadRoots {
		if root != cwd && sameFile(root, toolchain) {
			t.Errorf("a toolchain inside the worktree became a separate read root, spelled %q: %v", root, rp.Spawned.ReadRoots)
		}
	}
}

// namesToolchain reports whether any granted root is the toolchain directory
// or lies inside it: the toolchain granted as a root of its own.
func namesToolchain(roots []string, toolchain string) bool {
	return slices.ContainsFunc(roots, func(root string) bool { return underByIdentity(root, toolchain) })
}

// TestRestrictedAdmitsAToolchainInAnotherWorktreeOnlyThere: a toolchain kept
// in a worktree of the same repository is admitted with that worktree and no
// other. A session in a different worktree gets no root for it: that tree is
// writable by the session working in it, so a task there could replace the
// toolchain with a link and have this session read wherever the link leads.
// The rule holds however the policy was resolved, from a fresh probe or a
// re-rooted one.
func TestRestrictedAdmitsAToolchainInAnotherWorktreeOnlyThere(t *testing.T) {
	t.Parallel()
	_, laneA, laneB := twoLinkedLanes(t)
	toolchain := filepath.Join(laneA, "vendor", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, base := range goRootHosts(toolchain) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host := base
			inItsWorktree, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneA)
			if err != nil {
				t.Fatalf("Resolve(restricted) in the toolchain's worktree: %v", err)
			}
			if namesToolchain(inItsWorktree.Spawned.ReadRoots, toolchain) {
				t.Errorf("a toolchain inside the worktree became a read root of its own: %v", inItsWorktree.Spawned.ReadRoots)
			}
			elsewhere, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneB)
			if err != nil {
				t.Fatalf("Resolve(restricted) in a sibling worktree: %v", err)
			}
			if namesToolchain(elsewhere.Spawned.ReadRoots, toolchain) {
				t.Errorf("a toolchain kept in another worktree became a read root here: %v", elsewhere.Spawned.ReadRoots)
			}
			moved, err := elsewhere.ReRoot(laneA)
			if err != nil {
				t.Fatalf("ReRoot into the toolchain's worktree: %v", err)
			}
			if namesToolchain(moved.Spawned.ReadRoots, toolchain) {
				t.Errorf("after moving into the toolchain's worktree it became a read root of its own: %v", moved.Spawned.ReadRoots)
			}
			moved, err = inItsWorktree.ReRoot(laneB)
			if err != nil {
				t.Fatalf("ReRoot out of the toolchain's worktree: %v", err)
			}
			if namesToolchain(moved.Spawned.ReadRoots, toolchain) {
				t.Errorf("after moving out of the toolchain's worktree it became a read root of its own: %v", moved.Spawned.ReadRoots)
			}
		})
	}
}

// TestRestrictedGrantsAToolchainUnderAStaleWorktreeRegistration: git's worktree
// registry can still name a directory that is no longer a worktree. A toolchain
// installed there is an ordinary one outside every worktree and is granted;
// what decides is the toolchain's own place, not an old registration.
func TestRestrictedGrantsAToolchainUnderAStaleWorktreeRegistration(t *testing.T) {
	t.Parallel()
	cwd := writableMainRepo(t)
	outside := t.TempDir()
	toolchain := filepath.Join(outside, "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(cwd, ".git", "worktrees", "stale")
	if err := os.MkdirAll(registry, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(registry, "gitdir"), []byte(filepath.Join(outside, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	if !slices.Contains(rp.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain under a directory an old registry entry names was not granted: %v", rp.Spawned.ReadRoots)
	}
}

// TestRestrictedGrantsAToolchainToASessionOutsideAnyRepository: a session in a
// directory that is not a git worktree gets the toolchain grant as usual.
func TestRestrictedGrantsAToolchainToASessionOutsideAnyRepository(t *testing.T) {
	t.Parallel()
	toolchain := goRootDir(t)
	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, t.TempDir())
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	if !slices.Contains(rp.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain was not granted to a session outside any repository: %v", rp.Spawned.ReadRoots)
	}
}

// TestRestrictedAdmitsAToolchainInANestedRepositoryOnlyWithItsWorktree: an SDK
// built from a source checkout of its own, kept inside a worktree of the
// session's repository, belongs to that worktree as much as any other directory
// in it. The checkout's own git entry must not hide the worktree around it.
func TestRestrictedAdmitsAToolchainInANestedRepositoryOnlyWithItsWorktree(t *testing.T) {
	t.Parallel()
	_, laneA, laneB := twoLinkedLanes(t)
	nested := filepath.Join(laneA, "go-src")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, nested, "init", "-q")
	toolchain := filepath.Join(nested, "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	inItsWorktree, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneA)
	if err != nil {
		t.Fatalf("Resolve(restricted) in the worktree holding the checkout: %v", err)
	}
	if namesToolchain(inItsWorktree.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain inside the worktree became a read root of its own: %v", inItsWorktree.Spawned.ReadRoots)
	}
	elsewhere, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneB)
	if err != nil {
		t.Fatalf("Resolve(restricted) in a sibling worktree: %v", err)
	}
	if namesToolchain(elsewhere.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain in a nested repository inside another worktree became a read root here: %v", elsewhere.Spawned.ReadRoots)
	}
}

// TestProbeGoRootNamesAToolchainBuiltForEitherDarwinArchitecture: macOS runs an
// Intel Go toolchain on Apple Silicon under Rosetta and the other way round, so
// a darwin host accepts a toolchain whose tools sit in either architecture's
// directory. The probe still judges the layout on disk and runs nothing.
func TestProbeGoRootNamesAToolchainBuiltForEitherDarwinArchitecture(t *testing.T) {
	t.Parallel()
	for name, tools := range map[string]string{"arm64": "darwin_arm64", "amd64": "darwin_amd64"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(testfs.CanonicalTempDir(t), "sdk", "go-"+tools)
			if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "bin", "go"), nil, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "pkg", "tool", tools), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "pkg", "tool", tools, "compile"), nil, 0o755); err != nil {
				t.Fatal(err)
			}
			if got := probeGoRoot(goRootProbeSystem{goBin: filepath.Join(root, "bin", "go"), goosValue: "darwin"}); got != root {
				t.Errorf("a darwin toolchain with its tools in %s was not named: got %q, want %q", tools, got, root)
			}
		})
	}
}

// TestARestrictedSessionsToolchainIsNotGrantedToSandboxesInsideItsWorkspace: a
// sandbox for a folder or repository inside a restricted session's workspace gets
// no read root for a toolchain the session can write, however far it is derived.
// One outside the workspace is granted to each of them.
func TestARestrictedSessionsToolchainIsNotGrantedToSandboxesInsideItsWorkspace(t *testing.T) {
	t.Parallel()
	workspace := testfs.CanonicalTempDir(t)
	folder := filepath.Join(workspace, "folder")
	deeper := filepath.Join(folder, "deeper")
	inside, outside := filepath.Join(workspace, "sdk", "go"), goRootDir(t)
	for _, dir := range []string{deeper, filepath.Join(inside, "bin")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for toolchain, granted := range map[string]bool{inside: false, outside: true} {
		for name, host := range goRootHosts(toolchain) {
			rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, workspace)
			if err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{folder, deeper} {
				own, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, dir)
				if err != nil {
					t.Fatal(err)
				}
				child, err := rp.AcceptDerived(own)
				if err != nil {
					t.Fatal(err)
				}
				if got := namesToolchain(child.Spawned.ReadRoots, toolchain); got != granted {
					t.Errorf("%s: toolchain %s granted in %s = %v, want %v", name, toolchain, dir, got, granted)
				}
				rp = child
			}
		}
	}
}

// TestSandboxesRefuseAToolchainThatMovedAfterTheSessionStarted: the toolchain is
// recorded like every read root, so a sandbox derived once its path leads
// elsewhere is refused.
func TestSandboxesRefuseAToolchainThatMovedAfterTheSessionStarted(t *testing.T) {
	t.Parallel()
	for name, host := range goRootHosts(goRootDir(t)) {
		cwd := mainRepo(t)
		rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
		if err != nil {
			t.Fatal(err)
		}
		moved := host.GoRoot + "-" + name
		if err := os.Rename(host.GoRoot, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, host.GoRoot); err != nil {
			t.Fatal(err)
		}
		if _, err := rp.ReRoot(cwd); err == nil {
			t.Errorf("%s: a sandbox was derived with the toolchain at another place", name)
		}
		if err := os.Remove(host.GoRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(moved, host.GoRoot); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRestrictedKeepsAMaskedToolchainHidden: a toolchain in a masked place is
// not granted, and a mask inside a granted one stays.
func TestRestrictedKeepsAMaskedToolchainHidden(t *testing.T) {
	t.Parallel()
	for name, host := range goRootHosts(goRootDir(t)) {
		for masked, granted := range map[string]bool{filepath.Dir(host.GoRoot): false, filepath.Join(host.GoRoot, "private"): true} {
			rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, DenylistAdd: []string{masked}}, host, mainRepo(t))
			if err != nil {
				t.Fatal(err)
			}
			if got := namesToolchain(rp.Spawned.ReadRoots, host.GoRoot); got != granted {
				t.Errorf("%s: toolchain granted with %s masked = %v, want %v", name, masked, got, granted)
			}
			if !slices.Contains(rp.MaskedPaths, masked) {
				t.Errorf("%s: %s is not masked", name, masked)
			}
		}
	}
}
