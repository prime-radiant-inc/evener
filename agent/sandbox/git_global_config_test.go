package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// darwinHostWithGitGlobalConfig is a Seatbelt-capable Mac whose probe found the
// given global git config files.
func darwinHostWithGitGlobalConfig(paths ...string) HostFacts {
	h := darwinSeatbeltHost()
	h.GitGlobalConfigPaths = paths
	return h
}

// gitGlobalConfigFiles materializes a fake home holding both files git consults
// for global configuration. They must exist on disk because RootGuard stats a
// candidate to compare file identities.
func gitGlobalConfigFiles(t *testing.T) (home, dotfile, xdgFile string) {
	t.Helper()
	home = t.TempDir()
	dotfile = filepath.Join(home, ".gitconfig")
	xdgFile = filepath.Join(home, ".config", "git", "config")
	if err := os.MkdirAll(filepath.Dir(xdgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{dotfile, xdgFile} {
		if err := os.WriteFile(f, []byte("[user]\n\tname = t\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return home, dotfile, xdgFile
}

// gitConfigProbeSystem answers the calls probeGitGlobalConfigPaths makes: a home
// directory, an environment, and a real on-disk existence test.
type gitConfigProbeSystem struct {
	stubProbeSystem
	home    string
	homeErr error
}

func (s gitConfigProbeSystem) userHomeDir() (string, error) { return s.home, s.homeErr }
func (gitConfigProbeSystem) nonDirectoryFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// TestProbeGitGlobalConfigPaths pins which paths git actually consults
// (git-config(1) FILES: $XDG_CONFIG_HOME/git/config then ~/.gitconfig, BOTH read
// when both exist) and that anything else contributes nothing.
func TestProbeGitGlobalConfigPaths(t *testing.T) {
	t.Parallel()
	home, dotfile, xdgFile := gitGlobalConfigFiles(t)

	xdgHome := t.TempDir()
	xdgConfig := filepath.Join(xdgHome, "git", "config")
	if err := os.MkdirAll(filepath.Dir(xdgConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xdgConfig, []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	emptyHome := t.TempDir()
	// A DIRECTORY named like the config file must never be admitted: granting it
	// would widen a file-exact grant into a tree.
	dirHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirHome, ".gitconfig"), 0o755); err != nil {
		t.Fatal(err)
	}
	envGlobal := filepath.Join(t.TempDir(), "env-global")
	if err := os.WriteFile(envGlobal, []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	envDir := t.TempDir()

	for _, tc := range []struct {
		name   string
		system gitConfigProbeSystem
		want   []string
	}{
		{
			name:   "both files, XDG unset",
			system: gitConfigProbeSystem{home: home},
			want:   []string{xdgFile, dotfile},
		},
		{
			name:   "XDG_CONFIG_HOME redirects the first file",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"XDG_CONFIG_HOME": xdgHome}}, home: home},
			want:   []string{xdgConfig, dotfile},
		},
		{
			name:   "a relative XDG_CONFIG_HOME is ignored",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"XDG_CONFIG_HOME": "relative/config"}}, home: home},
			want:   []string{dotfile},
		},
		{
			name:   "no global config at all",
			system: gitConfigProbeSystem{home: emptyHome},
			want:   nil,
		},
		{
			name:   "a directory is never admitted",
			system: gitConfigProbeSystem{home: dirHome},
			want:   nil,
		},
		{
			name:   "no resolvable home",
			system: gitConfigProbeSystem{homeErr: errors.New("no home")},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_GLOBAL names the global config in place of the FILES",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": envGlobal}}, home: home},
			want:   []string{envGlobal},
		},
		{
			name:   "an explicit empty GIT_CONFIG_GLOBAL names no config",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": ""}}, home: home},
			want:   nil,
		},
		{
			name:   "a relative GIT_CONFIG_GLOBAL contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": "config"}}, home: home},
			want:   nil,
		},
		{
			name:   "a missing GIT_CONFIG_GLOBAL contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": filepath.Join(home, "absent")}}, home: home},
			want:   nil,
		},
		{
			name:   "a directory GIT_CONFIG_GLOBAL contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": envDir}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_GLOBAL on the null device contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull}}, home: home},
			want:   nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeGitGlobalConfigPaths(tc.system); !slices.Equal(got, tc.want) {
				t.Errorf("probeGitGlobalConfigPaths = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProbeGitSystemConfigPaths pins that only an actual override that git will
// read is granted: a non-empty absolute existing FILE, with GIT_CONFIG_NOSYSTEM
// not enabled. The built-in /etc/gitconfig already sits under a restricted
// system read root.
func TestProbeGitSystemConfigPaths(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	systemConfig := filepath.Join(home, "gitconfig-system")
	if err := os.WriteFile(systemConfig, []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		system gitConfigProbeSystem
		want   []string
	}{
		{
			name:   "an absolute existing override is granted",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig}}, home: home},
			want:   []string{systemConfig},
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=1 disables the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "1"}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=true disables the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "true"}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=0 leaves the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "0"}}, home: home},
			want:   []string{systemConfig},
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=0x0 leaves the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "0x0"}}, home: home},
			want:   []string{systemConfig},
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=0x1 disables the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "0x1"}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=010 disables the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "010"}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM with a leading space and 0 leaves the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": " 0"}}, home: home},
			want:   []string{systemConfig},
		},
		{
			name:   "a value git rejects as a boolean grants nothing because git will not run",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "maybe"}}, home: home},
			want:   nil,
		},
		{
			name:   "a relative override contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": "gitconfig-system"}}, home: home},
			want:   nil,
		},
		{
			name:   "a missing override contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": filepath.Join(home, "absent")}}, home: home},
			want:   nil,
		},
		{
			name:   "an empty override contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": ""}}, home: home},
			want:   nil,
		},
		{
			name:   "an override on the null device contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": os.DevNull}}, home: home},
			want:   nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeGitSystemConfigPaths(tc.system); !slices.Equal(got, tc.want) {
				t.Errorf("probeGitSystemConfigPaths = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGitConfigFileOverrideRejectsAParentAfterASymlink pins that the file an
// override admits is the file it grants: a ".." after a symlink resolves to a
// different object than filepath.Clean reports, so the spelling is refused
// rather than granting a directory the admission check never saw. A plain
// symlink, which names the file that was checked, is still admitted.
func TestGitConfigFileOverrideRejectsAParentAfterASymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "a", "b"), filepath.Join(repo, "link")); err != nil {
		t.Skipf("cannot create a symlink on this volume: %v", err)
	}
	config := filepath.Join(repo, ".config")
	if err := os.WriteFile(config, []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The cleaned spelling is a directory; the kernel resolves the symlink first
	// and reaches the regular file above.
	if err := os.MkdirAll(filepath.Join(base, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	system := gitConfigProbeSystem{home: base}
	attack := filepath.Join(repo, "link") + "/../.." + "/.config"
	if !system.nonDirectoryFile(attack) {
		t.Fatalf("fixture: %s must stat as a file", attack)
	}
	if got := gitConfigFileOverride(attack, system); len(got) != 0 {
		t.Errorf("a parent component after a symlink must not be granted: %v", got)
	}

	linkFile := filepath.Join(repo, "config-link")
	if err := os.Symlink(config, linkFile); err != nil {
		t.Fatal(err)
	}
	if got := gitConfigFileOverride(linkFile, system); !slices.Equal(got, []string{linkFile}) {
		t.Errorf("a plain symlink to the checked file must be granted as %q, got %v", linkFile, got)
	}
}

// TestNullDeviceGitConfigAddsNoRestrictedReadRoot pins the portable boundary of
// the Linux admission failure: Git config overrides naming /dev/null contribute
// no restricted read root and no bwrap bind. Every sandbox already provides
// /dev/null; binding it earlier is shadowed by --dev, which admission then
// reports as a mount mismatch. The probe uses hostProbeSystem's real filesystem
// check so restoring its /dev/null admission fails this test.
func TestNullDeviceGitConfigAddsNoRestrictedReadRoot(t *testing.T) {
	assertNoNullDeviceReadRoot := func(t *testing.T, host HostFacts) {
		t.Helper()
		cwd := canonicalTempDir(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
		if slices.Contains(rp.Spawned.ReadRoots, os.DevNull) {
			t.Errorf("/dev/null must not be a restricted read root: %v", rp.Spawned.ReadRoots)
		}
		if args := buildBwrapArgv(rp, SessionDirs{}, cwd); hasSeq(args, "--ro-bind", os.DevNull, os.DevNull) {
			t.Errorf("/dev/null must not be bound before --dev: %v", args)
		}
	}
	t.Run("GIT_CONFIG_GLOBAL", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		host := bwrapHost()
		host.Home = t.TempDir()
		host.GitGlobalConfigPaths = probeGitGlobalConfigPaths(hostProbeSystem{})
		assertNoNullDeviceReadRoot(t, host)
	})
	t.Run("GIT_CONFIG_SYSTEM", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
		host := bwrapHost()
		host.Home = t.TempDir()
		host.GitSystemConfigPaths = probeGitSystemConfigPaths(hostProbeSystem{})
		assertNoNullDeviceReadRoot(t, host)
	})
}
