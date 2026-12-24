package hubtestenv

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/loopbackguard"
	"primeradiant.com/evener/llm/registry"
)

func TestRedirectClearsRetiredHubAddr(t *testing.T) {
	const helper = "EVENER_HUB_TEST_RETIRED_ENV_HELPER"
	if os.Getenv(helper) == "1" {
		if _, ok := os.LookupEnv("EVENER_HUB_ADDR"); !ok {
			t.Fatal("retired setting was not inherited")
		}
		env := Redirect("evener-hub-retired-env-test-")
		defer env.Discard()
		if _, ok := os.LookupEnv("EVENER_HUB_ADDR"); ok {
			t.Fatal("retired EVENER_HUB_ADDR survived isolation")
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRedirectClearsRetiredHubAddr$")
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "EVENER_HUB_ADDR=") && !strings.HasPrefix(entry, RootVar+"=") && !strings.HasPrefix(entry, helper+"=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "EVENER_HUB_ADDR=127.0.0.1:19371", RootVar+"="+t.TempDir(), helper+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("retired setting isolation: %v\n%s", err, out)
	}
}

// TestRedirectKeepsProviderSettingsOnlyForLiveRuns re-executes this binary with
// a provider key set: a default run must not see it, and a run that opts in to
// real services must.
func TestRedirectKeepsProviderSettingsOnlyForLiveRuns(t *testing.T) {
	const helper = "EVENER_HUB_TEST_PROVIDER_ENV_HELPER"
	key := envvars.OpenAICompatibleAPIKey
	if want, ok := os.LookupEnv(helper); ok {
		env := Redirect("evener-hub-provider-env-test-")
		defer env.Discard()
		if got := key.Getenv(); got != want {
			t.Fatalf("%s = %q after Redirect, want %q", key.Name, got, want)
		}
		return
	}
	for _, tc := range []struct{ name, optIn, want string }{
		{"default run", "EVENER_LIVE_TESTS=0", ""},
		{"live tests", "EVENER_LIVE_TESTS=1", "a-key"},
		{"an end-to-end switch", "EVENER_VOICE_RELAY_E2E=1", "a-key"},
	} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(withoutLiveSwitches(os.Environ()), RootVar+"="+t.TempDir(), key.Assignment("a-key"), tc.optIn, helper+"="+tc.want)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", tc.name, err, out)
		}
	}
}

func withoutLiveSwitches(environ []string) []string {
	return slices.DeleteFunc(environ, func(entry string) bool { return loopbackguard.OptedIn([]string{entry}) })
}

// TestRedirectClearsWhatTheProviderRegistryReads records every variable the
// registry looks up when all of them answer, so a new provider's key is either
// cleared or fails here. HOME is redirected instead.
func TestRedirectClearsWhatTheProviderRegistryReads(t *testing.T) {
	if loopbackguard.OptedIn(os.Environ()) {
		t.Skip("a live run keeps its provider settings")
	}
	var mu sync.Mutex
	read := map[string]bool{}
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(name string) (string, bool) {
			mu.Lock()
			defer mu.Unlock()
			read[name] = true
			return "set", true
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Instances()) == 0 {
		t.Fatal("no instances resolved, so nothing was recorded")
	}
	mu.Lock()
	defer mu.Unlock()
	delete(read, envvars.Home.Name)
	for _, v := range HostConfigEnvVars() {
		delete(read, v.Name)
	}
	if len(read) > 0 {
		t.Fatalf("the provider registry reads variables Redirect leaves in place: %v", slices.Sorted(maps.Keys(read)))
	}
}

// TestContainedInResolvesSymlinksAndTraversal pins the containment test every
// package's guard relies on: it must see through a symlinked root (a macOS temp
// root lives under /var, which is /private/var), refuse a link planted under
// the root that points outside it, refuse dot-dot traversal, and still accept
// a default nothing has created yet.
func TestContainedInResolvesSymlinksAndTraversal(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{realRoot, outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sep := string(os.PathSeparator)
	type containmentCase struct {
		name, root, path string
		want             bool
	}
	check := func(t *testing.T, cases []containmentCase) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := ContainedIn(tc.root, tc.path); got != tc.want {
					t.Errorf("ContainedIn(%q, %q) = %v, want %v", tc.root, tc.path, got, tc.want)
				}
			})
		}
	}
	check(t, []containmentCase{
		{"descendant nothing has created yet", realRoot, filepath.Join(realRoot, "config", "evener", "AGENTS.md"), true},
		{"dot-dot traversal", realRoot, realRoot + sep + ".." + sep + "outside" + sep + "x", false},
		{"the root itself", realRoot, realRoot, false},
		{"sibling sharing the root as a prefix", realRoot, realRoot + "-sibling", false},
		{"relative path", realRoot, "config" + sep + "evener", false},
		{"empty path", realRoot, "", false},
	})
	t.Run("through symlinks", func(t *testing.T) {
		link := filepath.Join(base, "link")
		escape := filepath.Join(realRoot, "escape")
		dangling := filepath.Join(realRoot, "dangling")
		for _, ln := range []struct{ path, target string }{
			{link, realRoot},
			{escape, outside},
			{dangling, filepath.Join(outside, "not-yet-created")},
		} {
			if err := os.Symlink(ln.target, ln.path); err != nil {
				t.Skipf("symlink unsupported: %v", err)
			}
		}
		check(t, []containmentCase{
			{"root reached through a symlink", link, filepath.Join(realRoot, "home"), true},
			{"path reached through a symlink", realRoot, filepath.Join(link, "home"), true},
			{"symlink planted under the root", realRoot, filepath.Join(escape, "AGENTS.md"), false},
			{"dangling symlink planted under the root", realRoot, filepath.Join(dangling, "AGENTS.md"), false},
		})
	})
}

// TestRootsOutsideExpandsGlobs pins that a glob among the paths handed to
// PathsOutside is judged by what it matches, not by its literal prefix: a
// symlinked project directory planted under the state root and pointing outside
// it is reported, and a pattern with no matches is judged on its own path.
func TestRootsOutsideExpandsGlobs(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	projects := filepath.Join(root, "state", "evener", "projects")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	env := &Env{Root: root}
	roots := []NamedPath{{Name: "state glob", Path: filepath.Join(projects, "*")}}
	if got := env.PathsOutside(roots); len(got) != 0 {
		t.Fatalf("PathsOutside with no matches = %q, want none", got)
	}
	t.Run("escaping match", func(t *testing.T) {
		escape := filepath.Join(projects, "escape")
		if err := os.Symlink(outside, escape); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		t.Cleanup(func() {
			if err := os.Remove(escape); err != nil {
				t.Error(err)
			}
		})
		got := env.PathsOutside(roots)
		if len(got) != 1 || !strings.Contains(got[0], escape) {
			t.Fatalf("PathsOutside with an escaping match = %q, want exactly that match reported", got)
		}
	})
}
