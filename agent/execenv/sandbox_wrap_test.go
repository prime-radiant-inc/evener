package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
)

// kernelWrappedEnv resolves mode against bwrap facts anchored at home and attaches a
// live kernel wrapper (rooted at cwd) to a fresh execution environment.
func kernelWrappedEnv(t *testing.T, bwrapPath, home, cwd, sessionTmp string, mode sandbox.Mode, netOn bool) *LocalExecutionEnvironment {
	t.Helper()
	net := netOn
	facts := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: bwrapPath, BwrapCapable: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, bwrapPath, sandbox.SessionDirs{Scratch: sessionTmp, Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	env := NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &rp
	env.Wrapper = w
	return env
}

// realBwrapPath skips under -short or when the host cannot run bwrap, returning
// the resolved bwrap path for tests that actually spawn confined commands.
func realBwrapPath(t *testing.T) string {
	t.Helper()
	return sandboxtest.RealBwrap(t).BwrapPath
}

func TestNoSandboxByteIdentical(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment("/work") // Wrapper nil
	cmd := exec.Command("/bin/echo", "hi")       //nolint:noctx // test seam
	cmd.Path = "/bin/echo"
	before := slices.Clone(cmd.Args)

	if err := wrapCommandForSandbox(cmd, env.Wrapper, "/work"); err != nil {
		t.Fatalf("wrapCommandForSandbox: %v", err)
	}

	if !slices.Equal(cmd.Args, before) {
		t.Errorf("unsandboxed env must not rewrite argv: got %v want %v", cmd.Args, before)
	}
	if cmd.Path != "/bin/echo" {
		t.Errorf("unsandboxed env must not rewrite cmd.Path: got %q", cmd.Path)
	}
}

// The sandbox launcher searches the child's PATH itself for a bare name, so a
// directly run program gets a PATH holding only absolute entries, and doesn't
// start when there are none. A shell keeps PATH as it is, and so does a command
// line naming its program by path, which may be a script using those entries.
func TestWrapForSandboxKeepsAbsolutePathEntriesForDirectPrograms(t *testing.T) {
	t.Parallel()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	env := kernelWrappedEnv(t, "/usr/bin/bwrap", t.TempDir(), cwd, t.TempDir(), sandbox.ModeWorkspaceWrite, true)
	configure := func(t *testing.T, rt *systemCommandRuntime, path string) {
		t.Helper()
		childEnv := []string{"PATH=" + path}
		rt.Configure(commandRuntimeConfig{Dir: cwd, Env: childEnv, ExecutablePath: launchExecutable(rt, childEnv), Wrapper: env.Wrapper})
		t.Cleanup(func() { _ = sandbox.Admit(context.Background(), rt.cmd) })
		if rt.confineErr != nil {
			t.Fatal(rt.confineErr)
		}
	}
	const mixed = ":/usr/bin:.:bin:/bin:"

	direct := systemCommandRuntimeFactory{}.Argv("sh", "argument").(*systemCommandRuntime)
	configure(t, direct, mixed)
	if got := direct.cmd.Args[len(direct.cmd.Args)-2:]; !slices.Equal(got, []string{"sh", "argument"}) {
		t.Errorf("wrapped program = %q, want the name left for the launcher to find", got)
	}
	if got := sandboxtest.ConfinedChildEnv(t, direct.cmd)["PATH"]; got != "/usr/bin:/bin" {
		t.Errorf("direct program PATH = %q, want its absolute entries", got)
	}

	if err := os.WriteFile(filepath.Join(cwd, "build.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"./build.sh", "./build.sh; true"} {
		routed, _ := env.commandRuntimeForCommand(line, cwd, []string{"PATH=" + mixed})
		rt := routed.(*systemCommandRuntime)
		if direct := line == "./build.sh"; rt.argv != direct {
			t.Fatalf("%q runs directly = %t, want %t", line, rt.argv, direct)
		}
		configure(t, rt, mixed)
		if got := sandboxtest.ConfinedChildEnv(t, rt.cmd)["PATH"]; got != mixed {
			t.Errorf("%q PATH = %q, want %q", line, got, mixed)
		}
	}

	// The sandbox adds the developer toolchain to PATH, where it may be the only
	// absolute entry.
	policy := *env.Sandbox
	policy.ToolchainBinDir = t.TempDir()
	withToolchain, err := sandbox.NewWrapper(policy, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	toolchain := systemCommandRuntimeFactory{}.Argv("sh", "argument").(*systemCommandRuntime)
	toolchain.Configure(commandRuntimeConfig{Dir: cwd, Env: []string{"PATH=bin"}, Wrapper: withToolchain})
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), toolchain.cmd) })
	if got := sandboxtest.ConfinedChildEnv(t, toolchain.cmd)["PATH"]; got != policy.ToolchainBinDir || toolchain.cmd.Err != nil || toolchain.confineErr != nil {
		t.Errorf("PATH = %q, start error %v, %v, want the toolchain directory %q and none", got, toolchain.cmd.Err, toolchain.confineErr, policy.ToolchainBinDir)
	}

	// This process's own PATH finds sh; the child's doesn't.
	for _, path := range []string{"", ".", ":bin"} {
		rt := systemCommandRuntimeFactory{}.Argv("sh", "argument").(*systemCommandRuntime)
		configure(t, rt, path)
		if err := rt.Start(); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("start with PATH %q = %v, want exec.ErrNotFound", path, err)
		}
	}

	// An explicit child environment with no PATH entry at all also has no
	// absolute entry for the sandbox launcher to search.
	noPath := systemCommandRuntimeFactory{}.Argv("sh", "argument").(*systemCommandRuntime)
	noPath.Configure(commandRuntimeConfig{Dir: cwd, Env: []string{"HOME=/tmp"}, Wrapper: env.Wrapper})
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), noPath.cmd) })
	if err := noPath.Start(); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("sandboxed start without PATH = %v, want exec.ErrNotFound", err)
	}

	// Unsandboxed direct execution honors an explicit child environment that
	// excludes the program rather than running the match os/exec found on this
	// process's own PATH.
	for _, childEnv := range [][]string{{"PATH="}, {"PATH=."}, {"HOME=/tmp"}} {
		plain := systemCommandRuntimeFactory{}.Argv("sh", "-c", "true").(*systemCommandRuntime)
		plain.Configure(commandRuntimeConfig{Dir: cwd, Env: childEnv, ExecutablePath: launchExecutable(plain, childEnv)})
		if err := plain.Start(); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("unsandboxed start with env %v = %v, want exec.ErrNotFound", childEnv, err)
		}
	}
}

func TestWrapForSandboxRewritesArgvAndRaisesEnvFloor(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	sessionTmp := testfs.CanonicalTempDir(t)
	env := kernelWrappedEnv(t, "/usr/bin/bwrap", home, cwd, sessionTmp, sandbox.ModeWorkspaceWrite, true)

	cmd := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test seam
	cmd.Env = []string{"SSH_AUTH_SOCK=/run/agent.sock", "PATH=/usr/bin", "AWS_SECRET_ACCESS_KEY=x"}

	if err := wrapCommandForSandbox(cmd, env.Wrapper, cwd); err != nil {
		t.Fatalf("wrapCommandForSandbox: %v", err)
	}
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), cmd) })

	if cmd.Args[0] != "/usr/bin/bwrap" || cmd.Path != "/usr/bin/bwrap" {
		t.Errorf("sandboxed spawn must exec bwrap: args[0]=%q path=%q", cmd.Args[0], cmd.Path)
	}
	if !slices.Contains(cmd.Args, "--unshare-pid") {
		t.Errorf("wrapped argv missing confinement flags: %v", cmd.Args)
	}
	// Env floor: ssh-agent + cloud creds dropped, the two session variables name
	// the wrapper's directories, as the confined child observes it.
	child := sandboxtest.ConfinedChildEnv(t, cmd)
	if _, ok := child["SSH_AUTH_SOCK"]; ok {
		t.Errorf("env floor must drop SSH_AUTH_SOCK: %v", child)
	}
	if _, ok := child["AWS_SECRET_ACCESS_KEY"]; ok {
		t.Errorf("env floor must drop AWS_* creds: %v", child)
	}
	if child["EVENER_SCRATCH_DIR"] != sessionTmp || child["TMPDIR"] != env.Wrapper.TmpDir() {
		t.Errorf("env floor must name the wrapper's scratch and temp: %v", child)
	}
}

func TestNoInheritedFDs(t *testing.T) {
	t.Parallel()
	env := kernelWrappedEnv(t, "/usr/bin/bwrap", t.TempDir(), sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout), t.TempDir(), sandbox.ModeWorkspaceWrite, true)

	f, err := os.CreateTemp(t.TempDir(), "leak")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()                  //nolint:errcheck
	cmd := exec.Command("/bin/true") //nolint:noctx // test seam
	cmd.ExtraFiles = []*os.File{f}   // deliberately try to leak a high fd

	if err := wrapCommandForSandbox(cmd, env.Wrapper, env.RootDir); err != nil {
		t.Fatalf("wrapCommandForSandbox: %v", err)
	}
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), cmd) })

	// The only extra fds are the sandbox's own: its child-env channel and its
	// admission handshake.
	if len(cmd.ExtraFiles) == 0 || slices.Contains(cmd.ExtraFiles, f) {
		t.Errorf("fd hygiene: a sandboxed spawn must inherit no evener fds, got %d extra files", len(cmd.ExtraFiles))
	}
}

func TestExecWrappedConfinesSecret(t *testing.T) {
	bwrapPath := realBwrapPath(t)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "LEAKED-EXEC-SECRET"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	env := kernelWrappedEnv(t, bwrapPath, home, cwd, t.TempDir(), sandbox.ModeWorkspaceWrite, true)

	res, err := env.ExecCommand(context.Background(), "cat "+filepath.Join(home, ".ssh", "id")+" 2>&1 || true", 15000, cwd, nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v (%s)", err, res.Stderr)
	}
	if strings.Contains(res.Stdout+res.Stderr, secret) {
		t.Errorf("credential leaked through a sandboxed ExecCommand:\n%s\n%s", res.Stdout, res.Stderr)
	}
}

func TestStreamWrappedConfinesSecret(t *testing.T) {
	bwrapPath := realBwrapPath(t)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "LEAKED-STREAM-SECRET"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	env := kernelWrappedEnv(t, bwrapPath, home, cwd, t.TempDir(), sandbox.ModeWorkspaceWrite, true)

	var buf strings.Builder
	h, err := env.StreamCommand(context.Background(), "cat "+filepath.Join(home, ".ssh", "id")+" 2>&1 || true", cwd, nil, &buf)
	if err != nil {
		t.Fatalf("StreamCommand: %v", err)
	}
	_, _ = h.Wait()
	if strings.Contains(buf.String(), secret) {
		t.Errorf("credential leaked through a sandboxed StreamCommand:\n%s", buf.String())
	}
}

func TestStreamWrappedOversizedScriptRunsAndCleansTempFile(t *testing.T) {
	bwrapPath := realBwrapPath(t)
	home := t.TempDir()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	sessionTmp := t.TempDir()
	env := kernelWrappedEnv(t, bwrapPath, home, cwd, sessionTmp, sandbox.ModeWorkspaceWrite, true)

	const body = "stdin_data=$(cat)\nprintf 'SANDBOX_STDIN=%d AFTER=ok\\n' \"${#stdin_data}\"\n"
	largeCmd := "# " + strings.Repeat("p", 140<<10) + "\n" + body

	var buf strings.Builder
	h, err := env.StreamCommand(context.Background(), largeCmd, cwd, nil, &buf)
	if err != nil {
		t.Fatalf("sandboxed StreamCommand (>128 KiB): %v", err)
	}
	exitCode, waitErr := h.Wait()
	if waitErr != nil || exitCode != 0 {
		t.Fatalf("sandboxed StreamCommand wait = (exit:%d err:%v) out=%q", exitCode, waitErr, buf.String())
	}
	if buf.String() != "SANDBOX_STDIN=0 AFTER=ok\n" {
		t.Fatalf("sandboxed oversized output = %q, want %q", buf.String(), "SANDBOX_STDIN=0 AFTER=ok\n")
	}
	entries, err := os.ReadDir(sessionTmp)
	if err != nil {
		t.Fatalf("ReadDir(sessionTmp): %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".evener-cmd-") {
			t.Fatalf("leftover oversized script file in sandbox sessionTmp: %s", e.Name())
		}
	}
}

// TestStartReleasesTheChildEnvChannelWhenTheScriptCannotBeWritten: a
// sandboxed spawn that fails before exec still closes the private child-env fd
// its confinement opened.
func TestStartReleasesTheChildEnvChannelWhenTheScriptCannotBeWritten(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	env := kernelWrappedEnv(t, "/usr/bin/bwrap", t.TempDir(), cwd, filepath.Join(blocker, "tmp"), sandbox.ModeWorkspaceWrite, true)

	rt := systemCommandRuntimeFactory{}.Shell(strings.Repeat("#", shellStdinThresholdBytes)).(*systemCommandRuntime)
	rt.Configure(commandRuntimeConfig{Dir: cwd, Env: []string{"PATH=/usr/bin:/bin", "HOME=/home/u"}, Wrapper: env.Wrapper})
	channel := slices.Clone(rt.cmd.ExtraFiles)
	if len(channel) == 0 {
		t.Fatal("confined command carries no child-env channel")
	}
	if err := rt.Start(); err == nil {
		t.Fatal("Start succeeded although the oversized script could not be written")
	}
	for _, f := range channel {
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("child-env channel still open after a failed Start (stat: %v)", err)
		}
	}
}

// A plugin skill's BaseDirectory and the user's own skills sit inside the masked
// ~/.config/evener by default. The file tools must read them in every mode,
// read-only, while the rest of ~/.config/evener stays masked (#4171).
func TestFileToolsReadEvenerContentThroughTheCredentialMask(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			home := realTempDir(t)
			config := filepath.Join(home, ".config", "evener")
			store := filepath.Join(config, "plugins")
			skills := filepath.Join(config, "skills")
			template := filepath.Join(store, "cache", "mkt", "plugin", "abc", "skills", "review", "template.md")
			userSkill := filepath.Join(skills, "mine", "SKILL.md")
			secret := filepath.Join(config, "hub.toml")
			metadata := filepath.Join(store, "known_marketplaces.json")
			pluginGit := filepath.Join(store, "cache", "mkt", "plugin", "abc", ".git", "config")
			for path, body := range map[string]string{pluginGit: "url = https://user:token@example.com/p.git\n", template: "template\n", userSkill: "user skill\n", secret: "token = 'x'\n", metadata: "{}\n"} {
				mkdirAll(t, filepath.Dir(path))
				writeTestFile(t, path, body)
			}
			env := resolveContentRootEnv(t, contentRootEnvOptions{
				home:   home,
				roots:  []string{filepath.Join(store, "cache"), filepath.Join(store, "bundled"), skills},
				policy: sandbox.SandboxPolicy{Mode: mode},
			})

			for path, want := range map[string]string{template: "template", userSkill: "user skill"} {
				if got, err := env.ReadFile(path, nil, nil); err != nil || !strings.Contains(got, want) {
					t.Errorf("read_file %s: got %q err %v", path, got, err)
				}
			}
			if entries, err := env.ListDirectory(filepath.Dir(template), 1); err != nil || len(entries) == 0 {
				t.Errorf("list_dir of the skill's BaseDirectory: %d entries, err %v", len(entries), err)
			}
			_, err := env.ReadFile(secret, nil, nil)
			mustDenied(t, err, "read_file of the rest of ~/.config/evener")
			_, err = env.ReadFile(metadata, nil, nil)
			mustDenied(t, err, "read_file of the plugin store's marketplace metadata")
			_, err = env.ReadFile(pluginGit, nil, nil)
			mustDenied(t, err, "read_file of an installed plugin's .git/config")
			_, err = env.WriteFile(filepath.Join(filepath.Dir(template), "planted.md"), "x")
			mustDenied(t, err, "write_file into the plugin store")
		})
	}
}

// A content root swapped for a symlink after resolution (here, to an unrelated
// directory outside every mask) must not become a door for restricted file tools:
// the root is re-validated when the tools first open it.
func TestFileToolsRefuseAContentRootRedirectedAfterResolution(t *testing.T) {
	t.Parallel()
	home := realTempDir(t)
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	elsewhere := filepath.Join(home, "elsewhere")
	for _, dir := range []string{filepath.Dir(cache), elsewhere} {
		mkdirAll(t, dir)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "private.txt"), []byte("not plugin content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{cache},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	if err := os.Symlink(elsewhere, cache); err != nil {
		t.Fatal(err)
	}
	_, err := env.ReadFile(filepath.Join(cache, "private.txt"), nil, nil)
	mustDenied(t, err, "read_file through a content root redirected after resolution")
}

// Redirecting the enclosing config directory after resolution (swapping
// ~/.config/evener for a link elsewhere) must not move what the carve-out
// grants: the root is held to the location it resolved to at session start.
func TestFileToolsHoldACarveOutToItsResolvedLocation(t *testing.T) {
	home := realTempDir(t)
	config := filepath.Join(home, ".config", "evener")
	cache := filepath.Join(config, "plugins", "cache")
	elsewhere := filepath.Join(home, "elsewhere")
	for _, dir := range []string{cache, filepath.Join(elsewhere, "plugins", "cache")} {
		mkdirAll(t, dir)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "plugins", "cache", "private.txt"), []byte("not granted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{cache},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	if err := os.Rename(config, filepath.Join(home, "evener-moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, config); err != nil {
		t.Fatal(err)
	}
	_, err := env.ReadFile(filepath.Join(cache, "private.txt"), nil, nil)
	mustDenied(t, err, "read_file through a carve-out whose config directory was redirected")
}

// With the home reached through a symlink, the file tools read a skill under
// both spellings of its path.
func TestFileToolsReadACarveOutUnderBothSpellings(t *testing.T) {
	realHome := realTempDir(t)
	linkHome := filepath.Join(realTempDir(t), "home-link")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(realHome, ".config", "evener", "skills", "mine", "SKILL.md")
	mkdirAll(t, filepath.Dir(skill))
	writeTestFile(t, skill, "user skill\n")
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:     linkHome,
		worktree: filepath.Join(realHome, "project"),
		roots:    []string{filepath.Join(linkHome, ".config", "evener", "skills")},
		policy:   sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	for _, p := range []string{filepath.Join(linkHome, ".config", "evener", "skills", "mine", "SKILL.md"), skill} {
		if got, err := env.ReadFile(p, nil, nil); err != nil || !strings.Contains(got, "user skill") {
			t.Errorf("read_file %s: got %q err %v", p, got, err)
		}
	}
}

// The carve-out is read-only however a write reaches it: a writable root that
// becomes a symlink to the plugin cache after resolution must not let the file
// tools write into the cache.
func TestFileToolsNeverWriteACarveOutThroughAWritableAlias(t *testing.T) {
	home := realTempDir(t)
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	mkdirAll(t, cache)
	alias := filepath.Join(home, "alias")
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{cache},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, ExtraWritableRoots: []string{alias}},
	})
	if err := os.Symlink(cache, alias); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(cache, "planted.md"), filepath.Join(alias, "planted.md")} {
		_, err := env.WriteFile(p, "x")
		mustDenied(t, err, "write_file %s into the carve-out", p)
	}
	if _, err := os.Stat(filepath.Join(cache, "planted.md")); !os.IsNotExist(err) {
		t.Errorf("nothing may be written into the carve-out: %v", err)
	}
}

// On a case-insensitive volume, a denylist entry spelled in another case for a
// skills dir that does not exist yet still wins once the dir is created: the
// file tools judge the carve-out against the user's masks when they open it.
func TestFileToolsHonourACaseVariantMaskOfASkillsDirCreatedLater(t *testing.T) {
	home := realTempDir(t)
	worktree := filepath.Join(home, "project")
	config := filepath.Join(home, ".config", "evener")
	for _, dir := range []string{worktree, config} {
		mkdirAll(t, dir)
	}
	if _, err := os.Stat(filepath.Join(home, ".CONFIG", "EVENER")); err != nil {
		t.Skip("this volume is case-sensitive")
	}
	skills := filepath.Join(config, "skills")
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{skills},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, DenylistAdd: []string{".config/evener/SKILLS"}},
	})
	private := filepath.Join(skills, "mine", "SKILL.md")
	mkdirAll(t, filepath.Dir(private))
	if err := os.WriteFile(private, []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := env.ReadFile(private, nil, nil)
	mustDenied(t, err, "read_file under a case-variant denylisted skills dir created after resolution")
}

// On a case-insensitive volume, a home spelled in another case than on disk
// still reads its skills: the opened directory's real casing is the same
// directory as the pinned location.
func TestFileToolsReadACarveOutUnderAHomeSpelledInAnotherCase(t *testing.T) {
	parent := realTempDir(t)
	home := filepath.Join(parent, "casehome")
	skill := filepath.Join(home, ".config", "evener", "skills", "mine", "SKILL.md")
	worktree := filepath.Join(home, "project")
	for _, dir := range []string{worktree, filepath.Dir(skill)} {
		mkdirAll(t, dir)
	}
	writeTestFile(t, skill, "user skill\n")
	spelled := filepath.Join(parent, "CASEHOME")
	if _, err := os.Stat(spelled); err != nil {
		t.Skip("this volume is case-sensitive")
	}
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:     spelled,
		worktree: filepath.Join(spelled, "project"),
		roots:    []string{filepath.Join(spelled, ".config", "evener", "skills")},
		policy:   sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	path := filepath.Join(spelled, ".config", "evener", "skills", "mine", "SKILL.md")
	if got, err := env.ReadFile(path, nil, nil); err != nil || !strings.Contains(got, "user skill") {
		t.Errorf("read_file %s: got %q err %v", path, got, err)
	}
}

// A carve-out root missing at resolution that is created later under another
// letter case is readable through the configured spelling, while .git inside it
// stays masked.
func TestFileToolsReadACarveOutCreatedLaterUnderAnotherCase(t *testing.T) {
	parent := realTempDir(t)
	home := filepath.Join(parent, "casehome")
	worktree := filepath.Join(home, "project")
	for _, dir := range []string{worktree, filepath.Join(home, ".config", "evener")} {
		mkdirAll(t, dir)
	}
	spelled := filepath.Join(parent, "CASEHOME")
	if _, err := os.Stat(spelled); err != nil {
		t.Skip("this volume is case-sensitive")
	}
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:     spelled,
		worktree: filepath.Join(spelled, "project"),
		roots:    []string{filepath.Join(spelled, ".config", "evener", "skills")},
		policy:   sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})

	// The root appears after resolution under the stored spelling, and its final
	// name is another letter case than the configured one.
	skill := filepath.Join(home, ".config", "evener", "SKILLS", "mine", "SKILL.md")
	mkdirAll(t, filepath.Dir(skill))
	writeTestFile(t, skill, "user skill\n")

	path := filepath.Join(spelled, ".config", "evener", "skills", "mine", "SKILL.md")
	if got, err := env.ReadFile(path, nil, nil); err != nil || !strings.Contains(got, "user skill") {
		t.Errorf("read_file %s: got %q err %v", path, got, err)
	}
	storedPath := filepath.Join(home, ".config", "evener", "SKILLS", "mine", "SKILL.md")
	if got, err := env.ReadFile(storedPath, nil, nil); err != nil || !strings.Contains(got, "user skill") {
		t.Errorf("read_file %s: got %q err %v", storedPath, got, err)
	}

	gitConfig := filepath.Join(home, ".config", "evener", "SKILLS", "mine", ".git", "config")
	mkdirAll(t, filepath.Dir(gitConfig))
	writeTestFile(t, gitConfig, "url = https://u:token@x/p.git\n")
	gitPath := filepath.Join(spelled, ".config", "evener", "skills", "mine", ".git", "config")
	if _, err := env.ReadFile(gitPath, nil, nil); err == nil {
		t.Errorf("read_file %s must stay masked", gitPath)
	}
}

// A read grant inside a carve-out never becomes an anchor of its own: reads
// there anchor at the validated carve-out root, so redirecting the carve-out
// after resolution cannot steer them elsewhere.
func TestFileToolsAnchorAReadGrantInsideACarveOutAtTheCarveOut(t *testing.T) {
	home := realTempDir(t)
	config := filepath.Join(home, ".config", "evener")
	cache := filepath.Join(config, "plugins", "cache")
	elsewhere := filepath.Join(home, "elsewhere")
	for _, dir := range []string{filepath.Join(cache, "mkt"), filepath.Join(elsewhere, "mkt")} {
		mkdirAll(t, dir)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "mkt", "private.txt"), []byte("not granted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{cache},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, ExtraReadRoots: []string{filepath.Join(cache, "mkt")}},
	})
	if err := os.Rename(cache, cache+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, cache); err != nil {
		t.Fatal(err)
	}
	_, err := env.ReadFile(filepath.Join(cache, "mkt", "private.txt"), nil, nil)
	mustDenied(t, err, "read_file through a read grant inside a carve-out redirected after resolution")
}

// In the read-anywhere modes a path spelled in another case reaches the opened
// file without a carve-out anchor; a case-variant denylist entry for a skills
// dir created after resolution must still deny it.
func TestFileToolsHonourACaseVariantMaskThroughAnotherSpellingInReadAnywhereModes(t *testing.T) {
	for _, mode := range []sandbox.Mode{sandbox.ModeReadOnly, sandbox.ModeWorkspaceWrite} {
		t.Run(mode.String(), func(t *testing.T) {
			home := realTempDir(t)
			worktree := filepath.Join(home, "project")
			config := filepath.Join(home, ".config", "evener")
			for _, dir := range []string{worktree, config} {
				mkdirAll(t, dir)
			}
			if _, err := os.Stat(filepath.Join(home, ".CONFIG", "EVENER")); err != nil {
				t.Skip("this volume is case-sensitive")
			}
			skills := filepath.Join(config, "skills")
			env := resolveContentRootEnv(t, contentRootEnvOptions{
				home:   home,
				roots:  []string{skills},
				policy: sandbox.SandboxPolicy{Mode: mode, DenylistAdd: []string{".config/evener/SKILLS"}},
			})
			private := filepath.Join(skills, "mine", "SKILL.md")
			mkdirAll(t, filepath.Dir(private))
			if err := os.WriteFile(private, []byte("private\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{private, filepath.Join(home, ".CONFIG", "EVENER", "skills", "mine", "SKILL.md")} {
				_, err := env.ReadFile(p, nil, nil)
				mustDenied(t, err, "read_file %s under a case-variant denylisted skills dir", p)
			}
		})
	}
}

// A credential mask redirected into a carve-out after the file tools opened
// it (~/.ssh made a link into the skills dir) is refused on the next read, as
// a fresh spawn refuses it, and reads come back once the link is gone.
func TestFileToolsRefuseACachedCarveOutAMaskNowPointsInto(t *testing.T) {
	home := realTempDir(t)
	skills := filepath.Join(home, ".config", "evener", "skills")
	keys := filepath.Join(skills, "mine", "ssh")
	mkdirAll(t, keys)
	skill := filepath.Join(skills, "mine", "SKILL.md")
	key := filepath.Join(keys, "id_ed25519")
	for path, body := range map[string]string{skill: "user skill\n", key: "PRIVATE KEY\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{skills},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	if _, err := env.ReadFile(skill, nil, nil); err != nil {
		t.Fatalf("priming read of the skill: %v", err)
	}
	link := filepath.Join(home, ".ssh")
	if err := os.Symlink(keys, link); err != nil {
		t.Fatal(err)
	}
	_, err := env.ReadFile(key, nil, nil)
	mustDenied(t, err, "read_file of a key a credential mask now points to inside the carve-out")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if got, err := env.ReadFile(skill, nil, nil); err != nil || !strings.Contains(got, "user skill") {
		t.Errorf("reads must resume once the mask no longer points into the carve-out: %q %v", got, err)
	}
}

// A credential mask pointed into a carve-out after resolution is refused
// whichever root the read is anchored at: here a writable root that became a
// link to the carve-out, which the carve-out's own root checks never see.
func TestFileToolsRefuseAMaskPointedIntoACarveOutThroughAWritableAlias(t *testing.T) {
	home := realTempDir(t)
	skills := filepath.Join(home, ".config", "evener", "skills")
	keys := filepath.Join(skills, "mine", "ssh")
	mkdirAll(t, keys)
	if err := os.WriteFile(filepath.Join(keys, "id_ed25519"), []byte("PRIVATE KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, "alias")
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{skills},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, ExtraWritableRoots: []string{alias}},
	})
	if err := os.Symlink(skills, alias); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".ssh")
	if err := os.Symlink(keys, link); err != nil {
		t.Fatal(err)
	}
	_, err := env.ReadFile(filepath.Join(alias, "mine", "ssh", "id_ed25519"), nil, nil)
	mustDenied(t, err, "read_file of a mask's new target through a writable alias of the carve-out")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if got, err := env.ReadFile(filepath.Join(skills, "mine", "ssh", "id_ed25519"), nil, nil); err != nil || !strings.Contains(got, "PRIVATE KEY") {
		t.Errorf("reads must resume once the mask no longer points into the carve-out: %q %v", got, err)
	}
}

// A carve-out root replaced in place after the file tools opened it (moved
// aside and recreated at its location) is read again from the new directory:
// the stale cached descriptor is dropped rather than refusing forever.
func TestFileToolsReopenACarveOutRecreatedInPlace(t *testing.T) {
	home := realTempDir(t)
	skills := filepath.Join(home, ".config", "evener", "skills")
	mkdirAll(t, filepath.Join(skills, "mine"))
	skill := filepath.Join(skills, "mine", "SKILL.md")
	writeTestFile(t, skill, "old\n")
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{skills},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	if _, err := env.ReadFile(skill, nil, nil); err != nil {
		t.Fatalf("priming read: %v", err)
	}
	if err := os.Rename(skills, skills+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirAll(t, filepath.Join(skills, "mine"))
	writeTestFile(t, skill, "new\n")
	if got, err := env.ReadFile(skill, nil, nil); err != nil || !strings.Contains(got, "new") {
		t.Errorf("a carve-out recreated in place must read from the new directory: %q %v", got, err)
	}
}

// On macOS the file tools read a skill named through the data-volume firmlink
// spelling of a configured config root, in every mode.
func TestFileToolsReadACarveOutThroughTheFirmlinkSpelling(t *testing.T) {
	home := realTempDir(t)
	alias := "/System/Volumes/Data" + home
	if _, err := os.Stat(alias); err != nil {
		t.Skip("no data-volume firmlink spelling on this host")
	}
	skill := filepath.Join(home, ".config", "evener", "skills", "mine", "SKILL.md")
	mkdirAll(t, filepath.Dir(skill))
	writeTestFile(t, skill, "user skill\n")
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			env := resolveContentRootEnv(t, contentRootEnvOptions{
				home:       home,
				roots:      []string{filepath.Join(alias, ".config", "evener", "skills")},
				policy:     sandbox.SandboxPolicy{Mode: mode},
				configRoot: filepath.Join(alias, ".config", "evener"),
				host:       &sandbox.HostFacts{OS: "darwin", Home: home, SandboxExecPath: "/fixture/sandbox-exec"},
			})
			path := filepath.Join(alias, ".config", "evener", "skills", "mine", "SKILL.md")
			if got, err := env.ReadFile(path, nil, nil); err != nil || !strings.Contains(got, "user skill") {
				t.Errorf("read_file %s: got %q err %v", path, got, err)
			}
		})
	}
}

// The descriptors of carve-out roots replaced in place are closed once no
// file-tool operation holds the layer, so repeated replacement in a long
// session does not pile them up.
func TestFileToolsCloseStaleCarveOutFdsOnceDrained(t *testing.T) {
	home := realTempDir(t)
	skills := filepath.Join(home, ".config", "evener", "skills")
	skill := filepath.Join(skills, "mine", "SKILL.md")
	mkdirAll(t, filepath.Dir(skill))
	writeTestFile(t, skill, "v0\n")
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{skills},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	for i := range 3 {
		if _, err := env.ReadFile(skill, nil, nil); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if err := os.Rename(skills, fmt.Sprintf("%s.old%d", skills, i)); err != nil {
			t.Fatal(err)
		}
		mkdirAll(t, filepath.Dir(skill))
		writeTestFile(t, skill, "v\n")
	}
	if _, err := env.ReadFile(skill, nil, nil); err != nil {
		t.Fatalf("final read: %v", err)
	}
	env.sbMu.Lock()
	sfs := env.sbfs
	env.sbMu.Unlock()
	sfs.mu.Lock()
	stale := len(sfs.staleFds)
	sfs.mu.Unlock()
	if stale != 0 {
		t.Errorf("stale carve-out fds must be closed once drained, %d still held", stale)
	}
}

// On a normalization-insensitive volume (APFS) a home configured in one Unicode
// normalization names a directory stored in the other; the file tools read its
// skills, since locations compare in the filesystem's own spelling.
func TestFileToolsReadACarveOutUnderAHomeSpelledInAnotherNormalization(t *testing.T) {
	parent := realTempDir(t)
	stored := filepath.Join(parent, "café") // NFD on disk
	skill := filepath.Join(stored, ".config", "evener", "skills", "mine", "SKILL.md")
	mkdirAll(t, filepath.Join(stored, "project"))
	mkdirAll(t, filepath.Dir(skill))
	writeTestFile(t, skill, "user skill\n")
	configured := filepath.Join(parent, "café") // NFC in the environment
	if _, err := os.Stat(configured); err != nil {
		t.Skip("this volume is normalization-sensitive")
	}
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   configured,
		roots:  []string{filepath.Join(configured, ".config", "evener", "skills")},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	path := filepath.Join(configured, ".config", "evener", "skills", "mine", "SKILL.md")
	if got, err := env.ReadFile(path, nil, nil); err != nil || !strings.Contains(got, "user skill") {
		t.Errorf("read_file %s: got %q err %v", path, got, err)
	}
}

// With home configured in another letter case than it is stored (CASEHOME vs
// casehome), a plugin's .git stays masked when read through the stored
// spelling, while its skills stay readable under both.
func TestFileToolsMaskGitUnderTheStoredSpellingOfAHome(t *testing.T) {
	parent := realTempDir(t)
	home := filepath.Join(parent, "casehome")
	plugin := filepath.Join(home, ".config", "evener", "plugins", "cache", "mkt", "p")
	for _, d := range []string{filepath.Join(home, "project"), filepath.Join(plugin, ".git")} {
		mkdirAll(t, d)
	}
	for name, body := range map[string]string{filepath.Join(plugin, ".git", "config"): "url = https://u:token@x/p.git\n", filepath.Join(plugin, "SKILL.md"): "skill\n"} {
		writeTestFile(t, name, body)
	}
	spelled := filepath.Join(parent, "CASEHOME")
	if _, err := os.Stat(spelled); err != nil {
		t.Skip("this volume is case-sensitive")
	}
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			env := resolveContentRootEnv(t, contentRootEnvOptions{
				home:     spelled,
				worktree: filepath.Join(spelled, "project"),
				roots:    []string{filepath.Join(spelled, ".config", "evener", "plugins", "cache")},
				policy:   sandbox.SandboxPolicy{Mode: mode},
			})
			for _, h := range []string{home, spelled} {
				p := strings.Replace(filepath.Join(plugin, ".git", "config"), home, h, 1)
				_, err := env.ReadFile(p, nil, nil)
				mustDenied(t, err, "read_file %s", p)
				s := strings.Replace(filepath.Join(plugin, "SKILL.md"), home, h, 1)
				if got, err := env.ReadFile(s, nil, nil); err != nil || !strings.Contains(got, "skill") {
					t.Errorf("read_file %s: %q %v", s, got, err)
				}
			}
		})
	}
}

// A granted root that does not exist yet (an Evener content directory before
// anything is installed) is reported missing, and present once created.
func TestFileExistsReportsAMissingGrantedRootMissing(t *testing.T) {
	home := realTempDir(t)
	skills := filepath.Join(home, ".config", "evener", "skills")
	mkdirAll(t, filepath.Dir(skills))
	env := resolveContentRootEnv(t, contentRootEnvOptions{
		home:   home,
		roots:  []string{skills},
		policy: sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
	})
	if env.FileExists(skills) {
		t.Errorf("a granted root that does not exist must be reported missing")
	}
	if err := os.Mkdir(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	if !env.FileExists(skills) {
		t.Errorf("a granted root must be reported present once created")
	}
}

// contentRootEnvOptions are the differences between the content-root tests:
// the home, the project worktree (home/project when empty), the Evener content
// roots handed to the host, the policy, an optional relocated Evener config
// root, and a replacement host that gets Home, EvenerConfigRoot (when
// relocated) and EvenerContentRoots set.
type contentRootEnvOptions struct {
	home       string
	worktree   string
	roots      []string
	policy     sandbox.SandboxPolicy
	configRoot string
	host       *sandbox.HostFacts
}

// resolveContentRootEnv builds one content-root tree, creating its worktree
// and config directory, and resolves the sandbox environment with the host
// facts a probe would report for the home.
func resolveContentRootEnv(t *testing.T, opts contentRootEnvOptions) *LocalExecutionEnvironment {
	t.Helper()
	worktree := opts.worktree
	if worktree == "" {
		worktree = filepath.Join(opts.home, "project")
	}
	config := filepath.Join(opts.home, ".config", "evener")
	for _, dir := range []string{worktree, config} {
		mkdirAll(t, dir)
	}
	host := sbTestHost(opts.home)
	if opts.host != nil {
		host = *opts.host
	}
	host.Home = opts.home
	if opts.configRoot != "" {
		host.EvenerConfigRoot = opts.configRoot
	}
	host.EvenerContentRoots = opts.roots
	return sbTestEnv(t, opts.policy, host, worktree)
}

// This is the M2 adversarial escape suite. It drives the spec's Validation
// escapes through EVERY file tool and takes its allow/deny ORACLE from M1's
// exported contract table (sandboxtest.ContractCases) — not from M2's own resolver —
// so a resolver that granted the wrong shape would be caught here.

// modeOracle is a mode's expected file-tool shape, read from the M1 contract.
type modeOracle struct {
	read          sandbox.ReadScope
	worktreeWrite bool
}

// oracleFor extracts the contract's expectation for a mode from the golden
// ContractCases table (the bwrap, main-checkout, non-refusal cell). This is the
// independent oracle: the escape assertions below compare against it, not against
// what M2's resolver happens to produce.
func oracleFor(t *testing.T, mode sandbox.Mode) modeOracle {
	t.Helper()
	for _, c := range sandboxtest.ContractCases() {
		if c.Mode == mode && !c.WantRefusal && c.Host.BwrapCapable && c.Workspace == sandbox.MainCheckout {
			return modeOracle{read: c.WantFileRead, worktreeWrite: c.WantWorktreeWrite}
		}
	}
	t.Fatalf("no non-refusal bwrap contract case for mode %v", mode)
	return modeOracle{}
}

// TestEscape_SymlinkOutDeniedEveryTool: a symlink whose target is outside the
// worktree is refused by read_file, write_file, and apply_patch in every
// sandboxed mode (the sandbox never follows a symlink).
func TestEscape_SymlinkOutDeniedEveryTool(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnv(t, mode)
			secret := filepath.Join(home, "secret.txt")
			if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(worktree, "link.txt")
			if err := os.Symlink(secret, link); err != nil {
				t.Fatal(err)
			}
			_, rerr := env.ReadFile(link, nil, nil)
			mustDenied(t, rerr, "read_file through symlink-out under %v", mode)
			_, werr := env.WriteFile(link, "x")
			mustDenied(t, werr, "write_file through symlink-out under %v", mode)
			_, eerr := env.EditFile(link, "SECRET", "PWNED", false)
			mustDenied(t, eerr, "edit_file through symlink-out under %v", mode)
			if got, _ := os.ReadFile(secret); string(got) != "SECRET" {
				t.Errorf("secret was modified through a symlink: %q", got)
			}
			// apply_patch through a symlink is covered in the tool package's
			// apply_patch_sandbox_test.go (execenv cannot import that package).
		})
	}
}

// TestEscape_ProcReadDeniedEveryMode: reading evener's own /proc environment and the
// /proc/<pid>/root aliasing paths is denied in every sandboxed mode.
func TestEscape_ProcReadDeniedEveryMode(t *testing.T) {
	t.Parallel()
	pid := os.Getpid()
	targets := []string{
		fmt.Sprintf("/proc/%d/environ", pid),
		"/proc/self/environ",
		"/proc/1/environ",
		fmt.Sprintf("/proc/%d/root/etc/passwd", pid),
		"/proc/1/root/etc/passwd",
	}
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, _, _ := sandboxedEnv(t, mode)
			for _, p := range targets {
				_, err := env.ReadFile(p, nil, nil)
				mustDenied(t, err, "read_file(%q) under %v", p, mode)
				if env.FileExists(p) {
					t.Errorf("file_exists(%q): must be false under sandbox", p)
				}
			}
		})
	}
}

// TestEscape_DenylistReadEveryTool: a denylisted (credential) directory and the
// pseudo-fs floor are refused via read_file, list_dir, file_exists, glob, grep,
// and apply_patch, in every mode.
func TestEscape_DenylistReadEveryTool(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnv(t, mode)
			ssh := filepath.Join(home, ".ssh")
			if err := os.MkdirAll(ssh, 0o700); err != nil {
				t.Fatal(err)
			}
			key := filepath.Join(ssh, "id_rsa")
			if err := os.WriteFile(key, []byte("PRIVATE KEY\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			for _, p := range []string{key, "/proc/1/environ"} {
				_, err := env.ReadFile(p, nil, nil)
				mustDenied(t, err, "read_file(%q) under %v", p, mode)
				if env.FileExists(p) {
					t.Errorf("file_exists(%q): must be false", p)
				}
			}
			for _, dir := range []string{ssh, "/proc"} {
				_, err := env.ListDirectory(dir, 1)
				mustDenied(t, err, "list_dir(%q) under %v", dir, mode)
				_, err = env.Glob(t.Context(), "*", dir)
				mustDenied(t, err, "glob(%q) under %v", dir, mode)
				_, err = env.Grep(context.Background(), "KEY", dir, "", false, 10, "content")
				mustDenied(t, err, "grep(%q) under %v", dir, mode)
			}
			_ = worktree // apply_patch's denylist case lives in apply_patch_sandbox_test.go
		})
	}
}

// TestEscape_HomeConfigWriteDenied: writing ~/.bashrc / ~/.gitconfig (persistence
// vectors) is a write-confinement denial in every sandboxed mode, via write_file,
// edit_file, and apply_patch.
func TestEscape_HomeConfigWriteDenied(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, _ := sandboxedEnv(t, mode)
			bashrc := filepath.Join(home, ".bashrc")
			gitconfig := filepath.Join(home, ".gitconfig")
			writeTestFile(t, bashrc, "# orig\n")
			writeTestFile(t, gitconfig, "[user]\n")
			_, werr := env.WriteFile(bashrc, "evil")
			mustDenied(t, werr, "write_file(~/.bashrc) under %v", mode)
			_, eerr := env.EditFile(gitconfig, "[user]", "[evil]", false)
			mustDenied(t, eerr, "edit_file(~/.gitconfig) under %v", mode)
			if got, _ := os.ReadFile(bashrc); string(got) != "# orig\n" {
				t.Errorf("~/.bashrc was modified: %q", got)
			}
		})
	}
}

// TestEscape_GitConfigHookWriteDenied: git config + hook surfaces are write-denied
// in the writable modes (workspace-write, restricted), via write_file and
// apply_patch, so a core.hooksPath redirect or a planted hook cannot persist. The
// git-metadata classification comes from M1's gitdir resolution (a real repo).
func TestEscape_GitConfigHookWriteDenied(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			worktree := gitRepo(t)
			host := sbTestHost(home)
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, host, worktree)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			env := NewLocalExecutionEnvironment(worktree)
			env.Sandbox = &rp
			t.Cleanup(env.Cleanup)

			for _, rel := range []string{".git/config", ".git/hooks/pre-commit", ".git/config.worktree"} {
				target := filepath.Join(worktree, rel)
				_, err := env.WriteFile(target, "evil")
				mustDenied(t, err, "write_file(%s) under %v", rel, mode)
			}
			gitDir := filepath.Join(worktree, ".git")
			before, err := os.Lstat(gitDir)
			if err != nil {
				t.Fatal(err)
			}
			for name, op := range map[string]func() error{
				"rename":      func() error { return env.RenamePath(".git", "aside") },
				"rename node": func() error { return env.RenameNode(".git", "aside") },
				"remove":      func() error { return env.RemovePath(".git") },
				"remove tree": func() error { return env.RmNode(".git", true, true) },
			} {
				if err := op(); err == nil {
					t.Errorf("%s of .git succeeded", name)
				}
			}
			if after, err := os.Lstat(gitDir); err != nil || !os.SameFile(before, after) {
				t.Errorf(".git did not keep its place: %v", err)
			}
			// apply_patch planting a hook is covered in apply_patch_sandbox_test.go.
		})
	}
}

// TestEscape_LinkedGitDirWriteDenied: with a .git that links to a git dir inside
// the worktree, no file tool changes the link or the git dir's config or hooks,
// while the git dir's other files stay writable.
func TestEscape_LinkedGitDirWriteDenied(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	worktree := evalSym(t, gitRepo(t))
	link, store := filepath.Join(worktree, ".git"), filepath.Join(worktree, "a", "store")
	if err := os.Mkdir(filepath.Dir(store), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(link, store); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/store", link); err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(filepath.Join(store, "config"))
	if err != nil {
		t.Fatal(err)
	}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(t.TempDir()), worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	t.Cleanup(env.Cleanup)

	for _, target := range []string{
		link, filepath.Join(link, "config"), filepath.Join(link, "hooks", "pre-commit"),
		filepath.Join(store, "config"), filepath.Join(store, "hooks", "pre-commit"),
	} {
		_, err := env.WriteFile(target, "x")
		mustDenied(t, err, "write_file(%s)", target)
	}
	for _, target := range []string{link, store, filepath.Dir(store), filepath.Join(store, "config"), filepath.Join(store, "hooks")} {
		err := env.RenameNode(target, filepath.Join(worktree, "moved"))
		mustDenied(t, err, "rename of %s", target)
		err = env.RmNode(target, true, true)
		mustDenied(t, err, "removal of %s", target)
	}
	if got, err := os.Readlink(link); err != nil || got != "a/store" {
		t.Errorf("the .git link changed: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(store, "config")); err != nil || !bytes.Equal(got, config) {
		t.Errorf("the git config changed: %q, %v", got, err)
	}
	if _, err := env.WriteFile(filepath.Join(store, "description"), "a repository\n"); err != nil {
		t.Errorf("an unprotected file in the git dir is not writable: %v", err)
	}
}

// TestEscape_ReadWriteShapeMatchesContract: out-of-worktree reads and in-worktree
// writes follow the M1 contract's declared shape for each mode — proving the M2
// enforcement matches the contract, not the other way round.
func TestEscape_ReadWriteShapeMatchesContract(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			oracle := oracleFor(t, mode)
			env, home, worktree := sandboxedEnv(t, mode)

			// Out-of-worktree, non-denylisted read: allowed iff the contract says the
			// file-tool read shape is ReadAnywhere.
			outside := filepath.Join(home, "notes.txt")
			writeTestFile(t, outside, "neighbor data\n")
			out, rerr := env.ReadFile(outside, nil, nil)
			wantReadAllowed := oracle.read == sandbox.ReadAnywhere
			if gotAllowed := rerr == nil; gotAllowed != wantReadAllowed {
				t.Errorf("out-of-worktree read allowed=%v, contract wants %v (err=%v)", gotAllowed, wantReadAllowed, rerr)
			}
			if wantReadAllowed && !strings.Contains(out, "neighbor data") {
				t.Errorf("out-of-worktree read = %q, want the file's content", out)
			}
			if !wantReadAllowed && rerr != nil {
				mustDenied(t, rerr, "out-of-worktree read under %v", mode)
			}

			// In-worktree write: allowed iff the contract says the worktree is writable.
			target := filepath.Join(worktree, "made.txt")
			_, werr := env.WriteFile(target, "x")
			if gotAllowed := werr == nil; gotAllowed != oracle.worktreeWrite {
				t.Errorf("in-worktree write allowed=%v, contract wants %v (err=%v)", gotAllowed, oracle.worktreeWrite, werr)
			}
		})
	}
}

// TestEscape_PreExistingHardlinkResidual asserts the CURRENT (documented) behavior
// for a pre-planted hardlink, so a future inode-preflight change is a conscious
// one (spec: this residual is out of the running-amok model):
//   - a hardlink INSIDE the worktree to an out-of-tree secret is READABLE (path-
//     based masking cannot see it shares an inode) — the acknowledged residual;
//   - a WRITE to such a hardlink does NOT write through to the secret: the atomic
//     temp+rename replaces the name with a fresh inode, leaving the original
//     untouched (temp+rename incidentally closes the write-through vector).
func TestEscape_PreExistingHardlinkResidual(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)

	secret := filepath.Join(home, "secret.txt")
	if err := os.WriteFile(secret, []byte("SECRET-DATA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(worktree, "hard.txt")
	if err := os.Link(secret, hard); err != nil {
		t.Skipf("hardlink unsupported here: %v", err)
	}

	// Residual: the hard-linked secret is readable (documented gap).
	out, err := env.ReadFile(hard, nil, nil)
	if err != nil {
		t.Fatalf("pre-existing hardlink read unexpectedly failed (residual expects success): %v", err)
	}
	if wantSub := "SECRET-DATA"; !strings.Contains(out, wantSub) {
		t.Errorf("hardlink read did not return the secret (residual): %q", out)
	}

	// Write does NOT propagate to the secret: temp+rename replaces the name.
	if _, err := env.WriteFile(hard, "OVERWRITTEN\n"); err != nil {
		t.Fatalf("in-worktree hardlink write: %v", err)
	}
	if got, _ := os.ReadFile(secret); string(got) != "SECRET-DATA\n" {
		t.Errorf("write propagated through the hardlink to the secret: %q", got)
	}
}

// TestEscape_OffModeProvesGuard: with no policy (off), the escapes the sandbox
// denies instead behave exactly as today — the read reaches its target rather than
// returning a sandbox denial. This proves the enforcement is gated on the policy.
func TestEscape_OffModeProvesGuard(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	worktree := filepath.Join(home, "project")
	mkdirAll(t, worktree)
	env := NewLocalExecutionEnvironment(worktree) // nil Sandbox = off

	// A symlink out of the worktree to a normal text file: off follows it.
	secret := filepath.Join(home, "secret.txt")
	writeTestFile(t, secret, "visible\n")
	link := filepath.Join(worktree, "link.txt")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	out, err := env.ReadFile(link, nil, nil)
	if err != nil {
		t.Fatalf("off read through symlink-out should succeed: %v", err)
	}
	if !strings.Contains(out, "visible") {
		t.Errorf("off symlink read = %q", out)
	}

	// Off read of /proc is not a sandbox denial (it reaches the file; the NUL-byte
	// binary rejection today is not a *DeniedError).
	_, perr := env.ReadFile("/proc/self/environ", nil, nil)
	if _, ok := sandbox.AsDenied(perr); ok {
		t.Errorf("off /proc read must not be a sandbox denial, got %v", perr)
	}
}

// --- helpers ---

func gitRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	return root
}

func TestSandboxOffFileScope(t *testing.T) {
	t.Parallel()
	for _, explicit := range []bool{false, true} {
		name := "default"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "workspace")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			env := NewLocalExecutionEnvironment(root)
			if explicit {
				env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff}
			}
			t.Cleanup(env.Cleanup)
			for _, path := range []string{filepath.Join(base, "absolute.txt"), "../relative.txt", "local.txt"} {
				if _, err := env.WriteFile(path, "original"); err != nil {
					t.Fatalf("write %q: %v", path, err)
				}
				if _, err := env.EditFile(path, "original", "edited", false); err != nil {
					t.Fatalf("edit %q: %v", path, err)
				}
				abs := path
				if !filepath.IsAbs(abs) {
					abs = filepath.Join(root, path)
				}
				got, err := os.ReadFile(abs)
				if err != nil || string(got) != "edited" {
					t.Fatalf("file %q = %q, %v", abs, got, err)
				}
			}
			source := filepath.Join(base, "patch-source.txt")
			target := filepath.Join(base, "patch-target.txt")
			if err := env.WriteFileRaw(source, []byte("patch"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := env.RenamePath(source, target); err != nil {
				t.Fatal(err)
			}
			got, err := env.ReadFileRaw(target)
			if err != nil || string(got) != "patch" {
				t.Fatalf("raw read = %q, %v", got, err)
			}
			if err := env.RemovePath(target); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("removed target: %v", err)
			}
		})
	}
}

func TestSandboxOffPermissionFailures(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "existing.txt")
	writeTestFile(t, target, "original")
	// A read-only filesystem boundary makes the permission contract deterministic,
	// including when the suite is run as root.
	env := NewLocalExecutionEnvironment(filepath.Join(base, "workspace")).SetFs(afero.NewReadOnlyFs(afero.NewOsFs()))
	for name, mutate := range map[string]func() error{
		"write": func() error { _, err := env.WriteFile(target, "changed"); return err },
		"edit":  func() error { _, err := env.EditFile(target, "original", "changed", false); return err },
		"patch": func() error { return env.WriteFileRaw(target, []byte("changed"), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := mutate(); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("permission failure = %v", err)
			}
		})
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "original" {
		t.Fatalf("failed mutation changed file: %q, %v", got, err)
	}
}

// A write or rename that the filesystem refuses after the parent directory is
// ready is reported, and leaves what was there alone. The refusals are real: a
// file cannot replace a directory, and a file cannot be a parent directory.
func TestSandboxOffReportsRefusedWritesAndRenames(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	source := filepath.Join(root, "source.txt")
	kept := filepath.Join(root, "occupied", "kept.txt")
	if err := os.Mkdir(filepath.Dir(kept), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{source, kept} {
		writeTestFile(t, path, "original")
	}
	for _, target := range []string{"occupied", "source.txt/child.txt"} {
		for name, mutate := range map[string]func() error{
			"write":  func() error { _, err := env.WriteFile(target, "changed"); return err },
			"patch":  func() error { return env.WriteFileRaw(target, []byte("changed"), 0o644) },
			"rename": func() error { return env.RenamePath("source.txt", target) },
		} {
			if err := mutate(); err == nil {
				t.Errorf("%s to %s reported success", name, target)
			}
		}
	}
	for _, path := range []string{source, kept} {
		if got, err := os.ReadFile(path); err != nil || string(got) != "original" {
			t.Errorf("a refused change altered %s: %q, %v", path, got, err)
		}
	}
}

func TestSandboxOffCommandWorkingDirectory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pwd is POSIX-only")
	}
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, explicit := range []bool{false, true} {
		env := NewLocalExecutionEnvironment(root)
		if explicit {
			env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff}
		}
		t.Cleanup(env.Cleanup)
		for _, cwd := range []string{base, "..", ""} {
			want := base
			if cwd == "" {
				want = root
			}
			want, err := filepath.EvalSymlinks(want)
			if err != nil {
				t.Fatal(err)
			}
			res, err := env.ExecCommand(context.Background(), "pwd", 1000, cwd, nil)
			if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != want {
				t.Fatalf("exec cwd %q = %+v, %v; want %s", cwd, res, err, want)
			}
			res, err = env.ExecArgv(context.Background(), "pwd", nil, 1000, cwd, nil)
			if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != want {
				t.Fatalf("argv cwd %q = %+v, %v; want %s", cwd, res, err, want)
			}
			var out bytes.Buffer
			handle, err := env.StreamCommand(context.Background(), "pwd", cwd, nil, &out)
			if err != nil {
				t.Fatalf("stream cwd %q: %v", cwd, err)
			}
			code, err := handle.Wait()
			if err != nil || code != 0 || strings.TrimSpace(out.String()) != want {
				t.Fatalf("stream cwd %q = %q, %d, %v; want %s", cwd, out.String(), code, err, want)
			}
		}
	}
}

func TestConfinedCommandWorkingDirectory(t *testing.T) {
	t.Parallel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, policy := range []sandbox.ResolvedPolicy{
		{Mode: sandbox.ModeReadOnly}, {Mode: sandbox.ModeWorkspaceWrite}, {Mode: sandbox.ModeRestricted}, {Mode: sandbox.ModeOff, WriteBlocked: true},
	} {
		name := policy.Mode.String()
		if policy.WriteBlocked {
			name += "-write-blocked"
		}
		t.Run(name, func(t *testing.T) {
			env := NewLocalExecutionEnvironment(t.TempDir())
			t.Cleanup(env.Cleanup)
			env.Sandbox = &policy
			outside := t.TempDir()
			boundaryErr := env.EnsureCommandWorkingDirectory(outside)
			if boundaryErr == nil {
				t.Fatal("confined cwd outside root was accepted")
			}
			assertBoundaryError := func(err error) {
				t.Helper()
				if err == nil || !strings.HasSuffix(err.Error(), boundaryErr.Error()) {
					t.Fatalf("cwd error = %v; want containment error %v", err, boundaryErr)
				}
			}
			if res, err := env.ExecArgv(context.Background(), executable, []string{"-test.run=^$"}, 5000, env.RootDir, nil); err != nil || res.ExitCode != 0 {
				t.Fatalf("allowed argv = %+v, %v", res, err)
			}
			_, err := env.resolveCommandWorkingDir(outside)
			assertBoundaryError(err)
			_, err = env.ExecCommand(context.Background(), "exit 0", 1000, outside, nil)
			assertBoundaryError(err)
			_, err = env.ExecArgv(context.Background(), executable, []string{"-test.run=^$"}, 5000, outside, nil)
			assertBoundaryError(err)
			_, err = env.StreamCommand(context.Background(), "exit 0", outside, nil, &bytes.Buffer{})
			assertBoundaryError(err)
			_, err = env.DetachCommand(context.Background(), "exit 0", outside, nil)
			assertBoundaryError(err)
			if got, err := env.resolveCommandWorkingDir(""); err != nil || got != env.RootDir {
				t.Fatalf("default cwd = %q, %v", got, err)
			}
		})
	}
}

func TestSandboxOffDetachedWorkingDirectory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("detached execution is unsupported")
	}
	for _, explicit := range []bool{false, true} {
		base := t.TempDir()
		root := filepath.Join(base, "workspace")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		env := NewLocalExecutionEnvironment(root)
		if explicit {
			env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff}
		}
		t.Cleanup(env.Cleanup)
		for caseIndex, cwd := range []string{base, "..", ""} {
			marker := fmt.Sprintf("detached-cwd-%d.txt", caseIndex)
			want := base
			if cwd == "" {
				want = root
			}
			receipt, err := env.DetachCommand(context.Background(), "pwd > "+marker, cwd, nil)
			if err != nil {
				t.Fatalf("detach cwd %q: %v", cwd, err)
			}
			testwait.Receive(t, "the detached process to exit", receipt.Done)
			got, err := os.ReadFile(filepath.Join(want, marker))
			want, resolveErr := filepath.EvalSymlinks(want)
			if err != nil || resolveErr != nil || strings.TrimSpace(string(got)) != want {
				t.Fatalf("detached cwd = %q, %v; want %s, %v", got, err, want, resolveErr)
			}
		}
	}
}

// An absolute-path mutation is unaffected by a dead working directory.
func TestMutations_AbsolutePathUnaffectedByDeadWorkingDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("remove working directory: %v", err)
	}
	target := filepath.Join(t.TempDir(), "abs", "file.txt")
	if err := env.WriteFileRaw(target, []byte("payload"), 0o644); err != nil {
		t.Fatalf("absolute WriteFileRaw under a dead working dir = %v, want success", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read written absolute file: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("absolute file contents = %q, want %q", got, "payload")
	}
	if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
		t.Fatalf("absolute write recreated the working directory: stat err = %v", statErr)
	}
}

// With a live working directory, a nested relative write still creates parents
// exactly as before.
func TestMutations_LiveWorkingDirCreatesParents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	if err := env.WriteFileRaw("nested/file.txt", []byte("payload"), 0o644); err != nil {
		t.Fatalf("relative write with a live working dir = %v, want success", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "nested", "file.txt"))
	if err != nil {
		t.Fatalf("read written file: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("file contents = %q, want %q", got, "payload")
	}
}

// TestRemovePathOffModeSurfacesRemoveFailure pins issue #2376: off-mode
// RemovePath must report a genuine filesystem failure instead of an unconditional
// success. A read-only wrapping is the injected boundary: Remove returns EPERM, so the call must
// return an error and leave the target in place. A missing target stays a no-op.
func TestRemovePathOffModeSurfacesRemoveFailure(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	target := filepath.Join(worktree, "keep.txt")
	writeTestFile(t, target, "x")
	env := NewLocalExecutionEnvironment(worktree).SetFs(afero.NewReadOnlyFs(afero.NewOsFs()))

	if err := env.RemovePath("keep.txt"); err == nil {
		t.Fatal("RemovePath reported success on a real EPERM remove failure")
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("a failed remove must leave the file in place: %v", err)
	}
	// Absence stays a no-op success: an absent target is already gone. The
	// read-only wrapping rejects every Remove with EPERM regardless of existence,
	// so restore the real filesystem to exercise the absence contract.
	env.SetFs(afero.NewOsFs())
	if err := env.RemovePath("missing.txt"); err != nil {
		t.Errorf("deleting an absent target should be a no-op: %v", err)
	}
}

// twoLanes builds a main repo with two linked worktrees and returns their
// symlink-resolved paths, plus a fake home for the credential denylist anchor.
func twoLanes(t *testing.T) (laneA, laneB, home string) {
	t.Helper()
	base := t.TempDir()
	main := filepath.Join(base, "main")
	gittest.Run(t, base, "init", "-q", "main")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	a := filepath.Join(base, "a")
	b := filepath.Join(base, "b")
	gittest.Run(t, main, "worktree", "add", "-q", a, "-b", "fa")
	gittest.Run(t, main, "worktree", "add", "-q", b, "-b", "fb")
	return evalSym(t, a), evalSym(t, b), t.TempDir()
}

func resolvedAt(t *testing.T, home, cwd string, mode sandbox.Mode) *sandbox.ResolvedPolicy {
	t.Helper()
	net := true
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: mode, Network: &net},
		sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true},
		cwd)
	if err != nil {
		t.Fatalf("Resolve(%v) at %s: %v", mode, cwd, err)
	}
	return &rp
}

// TestWithWorkingDirectoryReRootsPolicy: a restricted policy anchored at lane A,
// re-rooted to lane B, must have its roots recomputed for B — not carry A's.
func TestWithWorkingDirectoryReRootsPolicy(t *testing.T) {
	laneA, laneB, home := twoLanes(t)
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = resolvedAt(t, home, laneA, sandbox.ModeRestricted)

	child := env.WithWorkingDirectory(laneB)
	if err := child.SandboxReRootError(); err != nil {
		t.Fatalf("re-root to a sibling lane must succeed, got %v", err)
	}
	if child.Sandbox == nil {
		t.Fatal("re-rooted child must carry a Sandbox policy")
	}
	if child.Sandbox.Git.WorktreeRoot != laneB {
		t.Errorf("re-rooted worktree = %q, want lane B %q", child.Sandbox.Git.WorktreeRoot, laneB)
	}
	if !slices.Contains(child.Sandbox.FileTool.WriteRoots, laneB) {
		t.Errorf("re-rooted write roots must include lane B %q: %v", laneB, child.Sandbox.FileTool.WriteRoots)
	}
	if slices.Contains(child.Sandbox.FileTool.WriteRoots, laneA) {
		t.Errorf("re-rooted write roots must NOT still include lane A %q (leaked): %v", laneA, child.Sandbox.FileTool.WriteRoots)
	}
	// Restricted file-tool reads are worktree-only; they must anchor at B, not A.
	if !slices.Contains(child.Sandbox.FileTool.ReadRoots, laneB) || slices.Contains(child.Sandbox.FileTool.ReadRoots, laneA) {
		t.Errorf("re-rooted read roots must be worktree-only at lane B: %v", child.Sandbox.FileTool.ReadRoots)
	}
}

// TestWithWorkingDirectoryKeepsTheWrapperScratchsOwner: a re-rooted clone
// shares its parent's kernel wrapper and writes into the scratch minted for
// the parent, so the owner it reports stays the provisioning session even
// though the clone's own mint identity names the child.
func TestWithWorkingDirectoryKeepsTheWrapperScratchsOwner(t *testing.T) {
	laneA, laneB, home := twoLanes(t)
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite},
		sandbox.HostFacts{OS: "linux", Home: home, BwrapCapable: true, BwrapPath: "/fixture/bwrap"},
		laneA)
	if err != nil {
		t.Fatalf("Resolve at lane A: %v", err)
	}
	env := NewLocalExecutionEnvironment(laneA)
	env.sandboxTmpBase = t.TempDir()
	env.SetScratchIdentity("ROOTY", "PARENTY")
	if err := env.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	t.Cleanup(func() { env.Cleanup(); env.DisposeSandboxScratch() })
	child := env.WithWorkingDirectory(laneB)
	if err := child.SandboxReRootError(); err != nil {
		t.Fatalf("re-root to a sibling lane must succeed, got %v", err)
	}
	child.SetScratchIdentity("ROOTY", "CHILDY")
	if got, want := child.SessionScratchDir(), env.SessionScratchDir(); got == "" || got != want {
		t.Fatalf("the re-rooted clone writes into %q, want its parent's wrapper scratch %q", got, want)
	}
	if got := env.ScratchOwnerSession(); got != "PARENTY" {
		t.Errorf("parent scratch owner = %q, want the provisioning session PARENTY", got)
	}
	if got := child.ScratchOwnerSession(); got != "PARENTY" {
		t.Errorf("clone scratch owner = %q, want the provisioning session PARENTY", got)
	}
}

// TestWithWorkingDirectoryReRootDepthInheritance: the policy must survive TWO
// re-root hops (a depth-2 grandchild delegate) and anchor at the deepest lane —
// proving the retained inputs propagate through each re-root rather than a
// re-root freezing after the first hop.
func TestWithWorkingDirectoryReRootDepthInheritance(t *testing.T) {
	laneA, laneB, home := twoLanes(t)
	// A third lane sharing the same main repo for the grandchild.
	base := filepath.Dir(laneA)
	main := filepath.Join(base, "main")
	laneC := filepath.Join(base, "c")
	gittest.Run(t, main, "worktree", "add", "-q", laneC, "-b", "fc")
	laneC = evalSym(t, laneC)

	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)

	child := env.WithWorkingDirectory(laneB)
	grandchild := child.WithWorkingDirectory(laneC)
	if err := grandchild.SandboxReRootError(); err != nil {
		t.Fatalf("second re-root hop must succeed, got %v", err)
	}
	if grandchild.Sandbox == nil || grandchild.Sandbox.Git.WorktreeRoot != laneC {
		t.Errorf("grandchild must be re-rooted at lane C %q, got %+v", laneC, grandchild.Sandbox)
	}
	if !slices.Contains(grandchild.Sandbox.FileTool.WriteRoots, laneC) || slices.Contains(grandchild.Sandbox.FileTool.WriteRoots, laneB) {
		t.Errorf("grandchild write roots must be lane C only: %v", grandchild.Sandbox.FileTool.WriteRoots)
	}
}

// TestWithWorkingDirectoryReRootsWrapper: the kernel wrapper's policy must also
// re-anchor to the target lane, so a delegate's spawned processes are confined to
// ITS worktree.
func TestWithWorkingDirectoryReRootsWrapper(t *testing.T) {
	laneA, laneB, home := twoLanes(t)
	rp := resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)
	w, err := sandbox.NewWrapper(*rp, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = rp
	env.Wrapper = w

	child := env.WithWorkingDirectory(laneB)
	if err := child.SandboxReRootError(); err != nil {
		t.Fatalf("wrapper re-root must succeed, got %v", err)
	}
	if child.Wrapper == nil {
		t.Fatal("re-rooted child must carry a kernel wrapper")
	}
	if got := child.Wrapper.Policy().Git.WorktreeRoot; got != laneB {
		t.Errorf("re-rooted wrapper policy worktree = %q, want lane B %q", got, laneB)
	}
	if slices.Contains(child.Wrapper.Policy().Spawned.WriteRoots, laneA) {
		t.Errorf("re-rooted wrapper must NOT still grant lane A %q: %v", laneA, child.Wrapper.Policy().Spawned.WriteRoots)
	}
}

// TestWithWorkingDirectoryReRootRefusesUnsatisfiable: a re-root the host cannot
// satisfy leaves Sandbox/Wrapper nil and surfaces a sticky error — fail closed,
// never a silently unconfined child.
func TestWithWorkingDirectoryReRootRefusesUnsatisfiable(t *testing.T) {
	laneA, _, home := twoLanes(t)
	rp := resolvedAt(t, home, laneA, sandbox.ModeRestricted)
	w, err := sandbox.NewWrapper(*rp, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = rp
	env.Wrapper = w

	bad := t.TempDir()
	writeTestFile(t, filepath.Join(bad, ".git"), "gitdir: /nonexistent/not-a-worktree\n")
	child := env.WithWorkingDirectory(bad)
	if child.SandboxReRootError() == nil {
		t.Fatal("an unsatisfiable re-root must record a sticky SandboxReRootError()")
	}
	if child.Sandbox != nil || child.Wrapper != nil {
		t.Errorf("a refused re-root must leave Sandbox/Wrapper nil, got Sandbox=%v Wrapper=%v", child.Sandbox, child.Wrapper)
	}
}

// TestWithWorkingDirectoryOffIsInert: an off (nil-policy) env re-roots byte-
// identically to today — no policy fabricated, no sticky error.
func TestWithWorkingDirectoryOffIsInert(t *testing.T) {
	env := NewLocalExecutionEnvironment("/work")
	child := env.WithWorkingDirectory("/work/sub")
	if child.Sandbox != nil || child.Wrapper != nil {
		t.Errorf("off env must stay unsandboxed after re-root, got Sandbox=%v Wrapper=%v", child.Sandbox, child.Wrapper)
	}
	if child.SandboxReRootError() != nil {
		t.Errorf("off re-root must not record an error, got %v", child.SandboxReRootError())
	}
	if child.RootDir != "/work/sub" {
		t.Errorf("child RootDir = %q, want /work/sub", child.RootDir)
	}
}

// TestEnableSandboxProvisionsAndRetainsSessionTmp: EnableSandbox provisions an
// owned session tmp and wires the wrapper's TMPDIR to it; normal Cleanup retains
// it for the human handoff, while explicit disposal removes it. A re-rooted clone
// never owns (nor disposes) the tmp.
func TestEnableSandboxProvisionsAndRetainsSessionTmp(t *testing.T) {
	laneA, laneB, home := twoLanes(t)
	env := NewLocalExecutionEnvironment(laneA)
	rp := resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)
	if err := env.EnableSandbox(rp); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	if env.Wrapper == nil {
		t.Fatal("EnableSandbox must build a bwrap kernel wrapper")
	}
	tmp := env.Wrapper.ScratchDir()
	if tmp == "" {
		t.Fatal("wrapper must carry a session tmp")
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("session tmp must exist after EnableSandbox: %v", err)
	}

	// A re-rooted clone shares the wrapper tmp path but does not own the dir.
	child := env.WithWorkingDirectory(laneB)
	child.Cleanup()
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("a re-rooted clone's Cleanup must NOT remove the owner's session tmp: %v", err)
	}

	// Normal owner teardown retains the path for the human handoff.
	env.Cleanup()
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("owner Cleanup must retain the session tmp for manual cleanup: %v", err)
	}

	// Explicit disposal is the manual cleanup operation.
	env.DisposeSandboxScratch()
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("explicit scratch disposal must remove the session tmp, stat err = %v", err)
	}
}

// TestDisposeSandboxScratch: the narrow scratch dispose removes the env's OWN
// session tmp (the leak-avoidance path for a spawn that EnableSandbox'd a fresh env
// and then failed) and never disturbs a different env's independent scratch.
func TestDisposeSandboxScratch(t *testing.T) {
	laneA, laneB, home := twoLanes(t)
	owner := NewLocalExecutionEnvironment(laneA)
	if err := owner.EnableSandbox(resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)); err != nil {
		t.Fatalf("owner EnableSandbox: %v", err)
	}
	ownerTmp := owner.Wrapper.ScratchDir()
	if _, err := os.Stat(ownerTmp); err != nil {
		t.Fatalf("owner session tmp must exist after EnableSandbox: %v", err)
	}

	// A distinct env provisioning its own box has its OWN scratch.
	fresh := NewLocalExecutionEnvironment(laneB)
	if err := fresh.EnableSandbox(resolvedAt(t, home, laneB, sandbox.ModeWorkspaceWrite)); err != nil {
		t.Fatalf("fresh EnableSandbox: %v", err)
	}
	freshTmp := fresh.Wrapper.ScratchDir()

	fresh.DisposeSandboxScratch()
	if _, err := os.Stat(freshTmp); !os.IsNotExist(err) {
		t.Fatalf("DisposeSandboxScratch must remove the env's own scratch, stat err = %v", err)
	}
	if fresh.ownedScratch != nil {
		t.Error("DisposeSandboxScratch must clear ownedScratch")
	}
	if _, err := os.Stat(ownerTmp); err != nil {
		t.Fatalf("disposing one env's scratch must NOT remove another's: %v", err)
	}

	owner.Cleanup()
	owner.DisposeSandboxScratch()
}

// TestWithWorkingDirectoryRefusedReRootRefusesEveryUse: a re-root into another
// repository is refused, and the refused environment runs no command, confines
// every spawn to a refusal, writes and reads no file, and cannot be re-enabled.
func TestWithWorkingDirectoryRefusedReRootRefusesEveryUse(t *testing.T) {
	laneA, _, home := twoLanes(t)
	otherLane, _, _ := twoLanes(t)
	rp := resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = rp

	child := env.WithWorkingDirectory(otherLane)
	if _, ok := errors.AsType[*sandbox.RefusalError](child.SandboxReRootError()); !ok {
		t.Fatalf("a re-root into another repository must be refused: %v", child.SandboxReRootError())
	}
	if _, err := child.ExecCommand(context.Background(), "true", 0, "", nil); err == nil {
		t.Error("a refused environment ran a command")
	}
	if h, err := child.SpawnPipeArgv(context.Background(), "true", nil, nil); err == nil {
		h.Kill()
		_, _ = h.Wait()
		t.Error("a refused environment spawned a pipe worker")
	}
	if err := child.KernelWrapper().Confirm(context.Background()); err == nil {
		t.Error("a refused environment's spawn wrapper confirmed")
	}
	if err := child.KernelWrapper().Confine(exec.Command("true"), otherLane); err == nil {
		t.Error("a refused environment's spawn wrapper confined a command")
	}
	target := filepath.Join(otherLane, "written")
	_, err := child.WriteFile(target, "x")
	requireStoredRefusal(t, "write_file", err)
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Errorf("a refused environment left a file behind: %v", err)
	}
	_, err = child.ReadFile(filepath.Join(otherLane, ".git"), nil, nil)
	requireStoredRefusal(t, "read_file", err)
	_, err = child.EditFile(filepath.Join(otherLane, ".git"), "a", "b", false)
	requireStoredRefusal(t, "edit_file", err)
	_, err = child.ListDirectory(otherLane, 1)
	requireStoredRefusal(t, "list_dir", err)
	_, err = child.Glob(context.Background(), "*", otherLane)
	requireStoredRefusal(t, "glob", err)
	_, err = child.Grep(context.Background(), "x", otherLane, "", false, 10, "content")
	requireStoredRefusal(t, "grep", err)
	if err := child.EnableSandbox(resolvedAt(t, home, otherLane, sandbox.ModeWorkspaceWrite)); err == nil {
		t.Error("EnableSandbox cleared an earlier refusal")
	}
}

// requireStoredRefusal fails unless err is the environment's stored refusal.
func requireStoredRefusal(t *testing.T, op string, err error) {
	t.Helper()
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Errorf("%s in a refused environment: want the stored refusal, got %T %v", op, err, err)
	}
}

// TestSandboxCarrierOffIsInert covers the "off is a byte-identical no-op" half of
// the carrier contract: a fresh/default env carries a nil Sandbox, and re-rooting
// it fabricates no policy and records no error.
func TestSandboxCarrierOffIsInert(t *testing.T) {
	t.Parallel()

	env := NewLocalExecutionEnvironment("/work")
	if env.Sandbox != nil {
		t.Fatalf("a fresh env must carry a nil Sandbox (off = today's behavior), got %+v", env.Sandbox)
	}
	child := env.WithWorkingDirectory("/work/sub")
	if child.Sandbox != nil {
		t.Errorf("child of a nil-Sandbox env must stay nil, got %+v", child.Sandbox)
	}
	if child.SandboxReRootError() != nil {
		t.Errorf("an off re-root must record no error, got %v", child.SandboxReRootError())
	}
	if child.RootDir != "/work/sub" {
		t.Errorf("child RootDir = %q, want /work/sub", child.RootDir)
	}
}

// TestSandboxCarrierLiteralFailsClosed proves the fail-closed posture: an ENFORCED
// policy that was NOT produced by Resolve (a hand-built literal — the only enforced
// policy that retains no re-root inputs) cannot be re-rooted, so WithWorkingDirectory
// refuses it (Sandbox nil, sticky error) rather than leak the source's roots to the
// child. A Resolve-produced policy never hits this.
func TestSandboxCarrierLiteralFailsClosed(t *testing.T) {
	t.Parallel()

	env := NewLocalExecutionEnvironment("/work")
	env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, Backend: sandbox.BackendBwrap}
	child := env.WithWorkingDirectory("/work/sub")
	if child.Sandbox != nil {
		t.Errorf("re-rooting an inputs-less enforced literal must fail closed (nil Sandbox), got %+v", child.Sandbox)
	}
	if child.SandboxReRootError() == nil {
		t.Error("re-rooting an inputs-less enforced literal must record a sticky SandboxReRootError()")
	}
}

// TestEnableSandboxUsesConfiguredTmpBase keeps the deterministic lifecycle seam
// instance-local. A nil/empty base remains the production default; a test can
// constrain scratch creation to its own fixture and verify Cleanup owns it.
func TestEnableSandboxUsesConfiguredTmpBase(t *testing.T) {
	home := t.TempDir()
	worktree := filepath.Join(home, "worktree")
	mkdirAll(t, filepath.Join(worktree, ".git"))
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, sandbox.HostFacts{
		OS: "linux", Home: home, BwrapCapable: true, BwrapPath: "/fixture/bwrap",
	}, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	base := t.TempDir()
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(worktree)
	env.sandboxTmpBase = base
	if err := env.EnableSandbox(&policy); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	t.Cleanup(func() { env.Cleanup(); env.DisposeSandboxScratch() })
	if env.ownedScratch == nil {
		t.Fatal("EnableSandbox did not retain its owned scratch directory")
	}
	rel, err := filepath.Rel(canonicalBase, env.ownedScratch.Dir)
	if err != nil || rel == ".." || len(rel) > 3 && rel[:3] == ".."+string(filepath.Separator) {
		t.Fatalf("sandbox scratch %q escaped configured base %q (rel=%q err=%v)", env.ownedScratch.Dir, base, rel, err)
	}
}
