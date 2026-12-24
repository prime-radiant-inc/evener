package userdirs

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"testing"
)

func TestConfigRoot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		xdg  string
		home string
		err  error
		want string
	}{
		{name: "xdg wins", xdg: "/xdg", home: "/home", want: "/xdg/evener"},
		{name: "home fallback", home: "/home", want: "/home/.config/evener"},
		{name: "relative xdg is ignored", xdg: "xdg", home: "/home", want: "/home/.config/evener"},
		{name: "empty home", want: ""},
		{name: "relative home", home: "home", want: ""},
		{name: "relative xdg and relative home", xdg: "xdg", home: "home", want: ""},
		{name: "home lookup failure", err: os.ErrNotExist, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ConfigRoot(tc.xdg, func() (string, error) { return tc.home, tc.err })
			if got != tc.want {
				t.Fatalf("ConfigRoot() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConfigRootPropagatesOnlyHomeAvailability(t *testing.T) {
	t.Parallel()

	called := false
	got := ConfigRoot("/xdg", func() (string, error) {
		called = true
		return "", errors.New("should not be called")
	})
	if got != "/xdg/evener" || called {
		t.Fatalf("ConfigRoot with XDG = %q, home called=%v", got, called)
	}
}

func TestSubdir(t *testing.T) {
	t.Parallel()

	if got := Subdir("/cfg/evener", "skills"); got != "/cfg/evener/skills" {
		t.Fatalf("Subdir() = %q, want %q", got, "/cfg/evener/skills")
	}
	if got := Subdir("", "skills"); got != "" {
		t.Fatalf("Subdir(empty root) = %q, want empty", got)
	}
}

func TestPluginStore(t *testing.T) {
	t.Parallel()

	if got := PluginStore("/cfg/evener"); got != "/cfg/evener/plugins" {
		t.Fatalf("PluginStore() = %q, want %q", got, "/cfg/evener/plugins")
	}
	got := PluginContentDirs("/cfg/evener/plugins")
	want := []string{"/cfg/evener/plugins/cache", "/cfg/evener/plugins/bundled"}
	if !slices.Equal(got, want) {
		t.Fatalf("PluginContentDirs() = %v, want %v", got, want)
	}
	// An unavailable config root stays unavailable rather than turning into a
	// relative plugin store.
	if got := PluginStore(""); got != "" {
		t.Fatalf("PluginStore(unavailable root) = %q, want empty", got)
	}
}

func TestUserSkills(t *testing.T) {
	t.Parallel()

	if got := UserSkills("/cfg/evener"); got != "/cfg/evener/skills" {
		t.Fatalf("UserSkills() = %q, want %q", got, "/cfg/evener/skills")
	}
	if got := UserSkills(""); got != "" {
		t.Fatalf("UserSkills(unavailable root) = %q, want empty", got)
	}
}

func TestDefaultConfigRootUsesXDGConfigHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)

	if got, want := DefaultConfigRoot(), filepath.Join(root, "evener"); got != want {
		t.Fatalf("DefaultConfigRoot() = %q, want %q", got, want)
	}
}

func TestStateHomeForBucketDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		dir  string
		want string
	}{
		{name: "project bucket dir", dir: "/xdg/evener/projects/home-jesse-fSbf9SeZqM", want: "/xdg"},
		{name: "state home itself", dir: "/xdg", want: ""},
		{name: "projects dir, not a bucket", dir: "/xdg/evener/projects", want: ""},
		{name: "override root under projects-named parent", dir: "/tmp/projects/root", want: ""},
		{name: "flat scratch root", dir: "/tmp/scratch", want: ""},
		{name: "trailing separator", dir: "/xdg/evener/projects/home-jesse-fSbf9SeZqM/", want: "/xdg"},
		{name: "doubled separators", dir: "/xdg/evener//projects//b", want: "/xdg"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := StateHomeForBucketDir(tc.dir); got != tc.want {
				t.Fatalf("StateHomeForBucketDir(%q) = %q, want %q", tc.dir, got, tc.want)
			}
		})
	}
}

func TestStateRoot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		xdg     string
		home    string
		err     error
		want    string
		wantErr bool
	}{
		{name: "xdg wins", xdg: "/xdg", home: "/home", want: "/xdg/evener"},
		{name: "xdg wins without a home", xdg: "/xdg", err: os.ErrNotExist, want: "/xdg/evener"},
		{name: "home fallback", home: "/home", want: "/home/.local/state/evener"},
		{name: "relative xdg is ignored", xdg: "xdg", home: "/home", want: "/home/.local/state/evener"},
		{name: "both unset", err: os.ErrNotExist, wantErr: true},
		{name: "empty home", wantErr: true},
		{name: "relative home", home: "home", wantErr: true},
		{name: "relative xdg and relative home", xdg: "xdg", home: "home", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := StateRoot(tc.xdg, func() (string, error) { return tc.home, tc.err })
			if tc.wantErr {
				if !errors.Is(err, ErrNoStateHome) {
					t.Fatalf("StateRoot() error = %v, want ErrNoStateHome", err)
				}
				if got != "" {
					t.Fatalf("StateRoot() = %q alongside an error, want empty", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("StateRoot() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("StateRoot() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStateHome(t *testing.T) {
	t.Parallel()

	got, err := StateHome("", func() (string, error) { return "/home", nil })
	if err != nil || got != "/home/.local/state" {
		t.Fatalf("StateHome() = %q, %v", got, err)
	}
	if _, err := StateHome("", func() (string, error) { return "", os.ErrNotExist }); !errors.Is(err, ErrNoStateHome) {
		t.Fatalf("StateHome() error = %v, want ErrNoStateHome", err)
	}
}

func TestDefaultStateRootReadsProcessEnvironment(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/explicit/state")
	got, err := DefaultStateRoot()
	if err != nil || got != "/explicit/state/evener" {
		t.Fatalf("DefaultStateRoot with XDG_STATE_HOME = %q, %v", got, err)
	}

	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/tester")
	got, err = DefaultStateRoot()
	if err != nil || got != "/home/tester/.local/state/evener" {
		t.Fatalf("DefaultStateRoot home fallback = %q, %v", got, err)
	}

	t.Setenv("HOME", "home")
	if _, err := DefaultStateRoot(); !errors.Is(err, ErrNoStateHome) {
		t.Fatalf("DefaultStateRoot with no XDG_STATE_HOME and a relative HOME error = %v, want ErrNoStateHome", err)
	}
	if _, err := DefaultStateHome(); !errors.Is(err, ErrNoStateHome) {
		t.Fatalf("DefaultStateHome with no XDG_STATE_HOME and a relative HOME error = %v, want ErrNoStateHome", err)
	}
}

// accountHome is the home directory the account database records for the
// test process's user, or skips the test when the platform has none.
func accountHome(t *testing.T) string {
	t.Helper()
	u, err := user.Current()
	if err != nil || !filepath.IsAbs(u.HomeDir) {
		t.Skipf("no absolute account home for the current user: %v", err)
	}
	return u.HomeDir
}

// A process started without HOME (a daemon unit, env -i) still resolves the
// user's real config and state roots from the account database, never a
// directory relative to where it happens to run.
func TestDefaultRootsFallBackToTheAccountHomeWithoutHOME(t *testing.T) {
	home := accountHome(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "")
	if err := os.Unsetenv("HOME"); err != nil {
		t.Fatal(err)
	}

	if got, err := HomeDir(); err != nil || got != home {
		t.Fatalf("HomeDir() = %q, %v, want the account home %q", got, err, home)
	}
	if got, want := DefaultConfigRoot(), filepath.Join(home, ".config", "evener"); got != want {
		t.Fatalf("DefaultConfigRoot() = %q, want %q", got, want)
	}
	if got, err := DefaultStateRoot(); err != nil || got != filepath.Join(home, ".local", "state", "evener") {
		t.Fatalf("DefaultStateRoot() = %q, %v, want it under the account home %q", got, err, home)
	}
}

func TestHomeDirPrefersHOME(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, err := HomeDir(); err != nil || got != home {
		t.Fatalf("HomeDir() = %q, %v, want %q", got, err, home)
	}
}

// Every home the home resolvers return is absolute: a relative HOME names no
// directory, so they report none rather than a path the working directory
// would anchor.
func TestHomeResolversReportNoHomeForARelativeHOME(t *testing.T) {
	t.Setenv("HOME", "relative-home")
	if got, err := HomeDir(); err == nil || got != "" {
		t.Fatalf("HomeDir() = %q, %v, want no home", got, err)
	}
	lookup := func(name string) (string, bool) {
		if name == "HOME" {
			return "relative-home", true
		}
		return "", false
	}
	if got := LocalHomeFromLookup(lookup); got != "" {
		t.Fatalf("LocalHomeFromLookup() = %q, want no home", got)
	}
}

// An empty HOME is the same as an unset one: the account home answers.
func TestHomeDirTreatsAnEmptyHOMEAsUnset(t *testing.T) {
	home := accountHome(t)
	t.Setenv("HOME", "")
	if got, err := HomeDir(); err != nil || got != home {
		t.Fatalf("HomeDir() = %q, %v, want the account home %q", got, err, home)
	}
}
