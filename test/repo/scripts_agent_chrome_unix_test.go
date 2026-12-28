//go:build unix

package evener_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// agentChromeState is a private TMPDIR plus the per-name state directory the
// script derives from it. A fake curl on PATH lets the reuse branch run
// without a browser or network.
type agentChromeState struct {
	tmp  string
	root string
	path string
}

func newAgentChromeState(t *testing.T, name string) *agentChromeState {
	t.Helper()
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "bin")
	writeExecutableFixture(t, filepath.Join(bin, "curl"), "#!/usr/bin/env bash\nexit 0\n")
	return &agentChromeState{
		tmp:  tmp,
		root: filepath.Join(tmp, "agent-chrome-"+name),
		path: bin + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
}

func (s *agentChromeState) mkdir(t *testing.T, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(s.root, mode); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	if err := os.Chmod(s.root, mode); err != nil {
		t.Fatalf("chmod state dir: %v", err)
	}
}

func (s *agentChromeState) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.root, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// stageLiveReuse makes the script's reuse branch treat the state dir as a
// running instance: a live pid and the given port file contents.
func (s *agentChromeState) stageLiveReuse(t *testing.T, port string) {
	t.Helper()
	s.write(t, "pid", strconv.Itoa(os.Getpid()))
	s.write(t, "port", port)
}

// run executes the script with the fixture TMPDIR and fake curl, returning
// stdout, stderr, and the exit code.
func (s *agentChromeState) run(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{repoScriptPath(t, "scripts/ops/agent-chrome.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "TMPDIR="+s.tmp, "PATH="+s.path)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("run agent-chrome: %v\nstderr:\n%s", err, stderr.String())
	}
	return stdout.String(), stderr.String(), exitErr.ExitCode()
}

func TestAgentChromeRejectsInvalidPortBeforePrintingShell(t *testing.T) {
	cases := []struct {
		name string
		port string
	}{
		{name: "empty", port: ""},
		{name: "zero", port: "0"},
		{name: "above range", port: "65536"},
		{name: "trailing junk", port: "12345x"},
		{name: "not numeric", port: "not-a-port"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := newAgentChromeState(t, "u15-port")
			state.mkdir(t, 0o700)
			state.stageLiveReuse(t, tc.port)
			stdout, _, code := state.run(t, "u15-port")
			if code == 0 {
				t.Fatalf("exit code = 0, want refusal; stdout = %q", stdout)
			}
			if strings.Contains(stdout, "AGENT_CHROME_PORT") {
				t.Fatalf("stdout carries an unvalidated port: %q", stdout)
			}
		})
	}
}

func TestAgentChromePrintsValidatedPort(t *testing.T) {
	for _, port := range []string{"1", "43210", "65535"} {
		t.Run(port, func(t *testing.T) {
			state := newAgentChromeState(t, "u15-valid")
			state.mkdir(t, 0o700)
			state.stageLiveReuse(t, port)
			stdout, stderr, code := state.run(t, "u15-valid")
			if code != 0 {
				t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr)
			}
			if want := "export AGENT_CHROME_PORT=" + port + "\n"; stdout != want {
				t.Fatalf("stdout = %q, want %q", stdout, want)
			}
		})
	}
}

func TestAgentChromeCreatesStateDir0700(t *testing.T) {
	state := newAgentChromeState(t, "u15-create")
	_, stderr, code := state.run(t, "--kill", "u15-create")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr)
	}
	info, err := os.Stat(state.root)
	if err != nil {
		t.Fatalf("state dir was not created: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("state dir is not a directory")
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("state dir mode = %04o, want 0700", perm)
	}
}

func TestAgentChromeTightensLegacyStateDir(t *testing.T) {
	state := newAgentChromeState(t, "u15-legacy")
	state.mkdir(t, 0o755)
	state.stageLiveReuse(t, "43210")
	stdout, stderr, code := state.run(t, "u15-legacy")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr)
	}
	if want := "export AGENT_CHROME_PORT=43210\n"; stdout != want {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}
	info, err := os.Stat(state.root)
	if err != nil {
		t.Fatalf("stat state dir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("state dir mode = %04o, want 0700", perm)
	}
}

func TestAgentChromeTightensLegacyStateDirForShutdown(t *testing.T) {
	state := newAgentChromeState(t, "u15-legacy-kill")
	state.mkdir(t, 0o755)
	_, stderr, code := state.run(t, "--kill", "u15-legacy-kill")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr)
	}
	info, err := os.Stat(state.root)
	if err != nil {
		t.Fatalf("stat state dir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("state dir mode = %04o, want 0700", perm)
	}
}

func TestAgentChromeRefusesGroupOrWorldWritableStateDir(t *testing.T) {
	for _, mode := range []os.FileMode{0o775, 0o757, 0o777} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			state := newAgentChromeState(t, "u15-mode")
			state.mkdir(t, mode)
			state.stageLiveReuse(t, "43210")
			stdout, _, code := state.run(t, "u15-mode")
			if code == 0 {
				t.Fatalf("exit code = 0, want refusal; stdout = %q", stdout)
			}
			if strings.Contains(stdout, "AGENT_CHROME_PORT") {
				t.Fatalf("stdout carries a port from a group/world-writable state dir: %q", stdout)
			}
			info, err := os.Stat(state.root)
			if err != nil {
				t.Fatalf("stat state dir: %v", err)
			}
			if perm := info.Mode().Perm(); perm != mode {
				t.Fatalf("state dir mode = %04o, want unchanged %04o", perm, mode)
			}
		})
	}
}

func TestAgentChromeRefusesSymlinkStateDir(t *testing.T) {
	state := newAgentChromeState(t, "u15-link")
	target := filepath.Join(state.tmp, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir symlink target: %v", err)
	}
	if err := os.Symlink(target, state.root); err != nil {
		t.Fatalf("symlink state dir: %v", err)
	}
	state.stageLiveReuse(t, "43210")
	stdout, _, code := state.run(t, "u15-link")
	if code == 0 {
		t.Fatalf("exit code = 0, want refusal; stdout = %q", stdout)
	}
	if strings.Contains(stdout, "AGENT_CHROME_PORT") {
		t.Fatalf("stdout carries a port from a symlinked state dir: %q", stdout)
	}
}

func TestAgentChromeRefusesForeignOwnedStateDir(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chowning a fixture to another uid requires root")
	}
	state := newAgentChromeState(t, "u15-owner")
	state.mkdir(t, 0o700)
	state.stageLiveReuse(t, "43210")
	if err := os.Chown(state.root, 1, -1); err != nil {
		t.Fatalf("chown state dir: %v", err)
	}
	stdout, _, code := state.run(t, "u15-owner")
	if code == 0 {
		t.Fatalf("exit code = 0, want refusal; stdout = %q", stdout)
	}
	if strings.Contains(stdout, "AGENT_CHROME_PORT") {
		t.Fatalf("stdout carries a port from a foreign-owned state dir: %q", stdout)
	}
}
