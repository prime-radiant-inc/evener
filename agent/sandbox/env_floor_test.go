package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/identifier"
)

func envValue(env []string, name string) (string, bool) {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

const (
	floorSessionTmp     = "/tmp/evener-session-xyz"
	npmConfigRedirected = floorSessionTmp + "/.evener-cache/npm"
)

// overlayFloorPolicy builds the workspace-write overlay policy the cache-floor
// tests hand ApplyEnvFloor: the given cache roots and probed host facts, with
// the spawned-process scope the row grants.
func overlayFloorPolicy(host HostFacts, spawned AccessScope, roots ...string) ResolvedPolicy {
	return ResolvedPolicy{
		Mode:          ModeWorkspaceWrite,
		CacheStrategy: CacheOverlay,
		CacheRoots:    roots,
		Spawned:       spawned,
		resolveHost:   host,
	}
}

func TestEnvFloorDropsAgentAndCloudVars(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"SSH_AUTH_SOCK=/run/user/1000/ssh-agent.sock",
		"AWS_ACCESS_KEY_ID=AKIA",
		"AWS_SESSION_TOKEN=tok",
		"GOOGLE_APPLICATION_CREDENTIALS=/x/creds.json",
		"GCLOUD_PROJECT=p",
		"VAULT_TOKEN=v",
		"GNUPGHOME=/fixture-home/u/.gnupg-alt",
		"DOCKER_HOST=unix:///run/docker.sock",
		"HOME=/fixture-home/u",
	}
	out := ApplyEnvFloor(in, ResolvedPolicy{Mode: ModeRestricted, CacheStrategy: CacheNone}, SessionDirs{Scratch: "/session-scratch"}, "")
	for _, dropped := range []string{"SSH_AUTH_SOCK", "AWS_ACCESS_KEY_ID", "AWS_SESSION_TOKEN", "GOOGLE_APPLICATION_CREDENTIALS", "GCLOUD_PROJECT", "VAULT_TOKEN", "GNUPGHOME", "DOCKER_HOST"} {
		if _, ok := envValue(out, dropped); ok {
			t.Errorf("floor must drop %q: %v", dropped, out)
		}
	}
	// The floor composes on top of the existing scrub — ordinary vars survive.
	if v, ok := envValue(out, "PATH"); !ok || v != "/usr/bin" {
		t.Errorf("floor must keep PATH: %v", out)
	}
	if _, ok := envValue(out, "HOME"); !ok {
		t.Errorf("floor must keep HOME: %v", out)
	}
}

func TestEnvFloorRedirectsCacheWhenSessionPrivate(t *testing.T) {
	tmp := "/tmp/evener-session-xyz"
	in := []string{"GOCACHE=/fixture-home/u/.cache/go-build", "CARGO_HOME=/fixture-home/u/.cargo", "npm_config_cache=/fixture-home/u/.npm"}
	out := ApplyEnvFloor(in, ResolvedPolicy{Mode: ModeWorkspaceWrite, CacheStrategy: CacheSessionPrivate}, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, "")

	for name, wantSuffix := range map[string]string{"GOCACHE": "/gocache", "npm_config_cache": "/npm", "CARGO_HOME": "/cargo"} {
		v, ok := envValue(out, name)
		if !ok || !strings.HasPrefix(v, tmp) || !strings.HasSuffix(v, wantSuffix) {
			t.Errorf("%s must redirect into the session tmp, got %q", name, v)
		}
	}
	if v, _ := envValue(out, "TMPDIR"); v != tmp {
		t.Errorf("TMPDIR must point at the session tmp, got %q", v)
	}
}

// Under the session-private strategy only the session temp is writable, and
// an ambient GOMODCACHE can name any directory, so it redirects into the temp directory
// exactly like GOCACHE, whatever GOPATH says.
func TestEnvFloorRedirectsGoModCacheWhenSessionPrivate(t *testing.T) {
	tmp := "/tmp/evener-session-xyz"
	in := []string{"GOPATH=/custom/gopath", "GOMODCACHE=/custom/gopath/pkg/mod"}
	out := ApplyEnvFloor(in, ResolvedPolicy{Mode: ModeRestricted, CacheStrategy: CacheSessionPrivate}, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, "")

	v, ok := envValue(out, "GOMODCACHE")
	if !ok || !strings.HasPrefix(v, tmp) {
		t.Errorf("GOMODCACHE must redirect into the session tmp under a custom GOPATH, got %q", v)
	}
}

// Go keeps the checksum database's tree heads in $GOPATH/pkg/sumdb, a path
// GOMODCACHE does not move, and a cold download needs to write there (#4177).
// Go writes only to the first GOPATH entry, so the session temp goes first.
// Where the spawned layer reads anywhere, the ambient GOPATH follows for
// GOPATH-mode source lookups: the spawn's own GOPATH when it has one, else the
// one resolved at session start, which covers a GOPATH set only with
// `go env -w`. Restricted mode cannot read it, so it gets the session entry alone.
func TestEnvFloorPutsSessionGoPathFirstWhenSessionPrivate(t *testing.T) {
	tmp := "/tmp/evener-session-xyz"
	sessionPath := tmp + "/.evener-cache/gopath"
	sep := string(filepath.ListSeparator)
	readAnywhere := func(host HostFacts) ResolvedPolicy {
		return ResolvedPolicy{Mode: ModeWorkspaceWrite, CacheStrategy: CacheSessionPrivate, Spawned: AccessScope{Read: ReadAnywhere}, resolveHost: host}
	}
	goEnv := writeGoEnvFile(t, "GOPATH=/from/go/env\n")
	// A spawn with its own GOENV reads a file the probe never saw. Its GOPATH
	// must follow the session entry, or GOPATH-mode builds lose it (#4328).
	alternateGoEnv := writeGoEnvFile(t, "GOPATH=/from/alternate/env\n")
	host := HostFacts{OS: "linux", Home: "/fixture-home/u", GoPath: "/from/go/env", GoEnvFile: goEnv}
	restricted := ResolvedPolicy{Mode: ModeRestricted, CacheStrategy: CacheSessionPrivate, Spawned: AccessScope{Read: ReadWorktreeOnly}, resolveHost: host}
	for _, tc := range []struct {
		name   string
		policy ResolvedPolicy
		in     []string
		want   string
	}{
		{"spawn env", readAnywhere(host), []string{"GOPATH=/custom/a" + sep + "relative" + sep + "/custom/b"}, sessionPath + sep + "/custom/a" + sep + "/custom/b"},
		{"go env -w", readAnywhere(host), []string{"HOME=/fixture-home/u", "GOENV=" + goEnv}, sessionPath + sep + "/from/go/env"},
		// A command run with its own HOME or GOENV would read a different env
		// file, so it gets that file's setting, or Go's default for its own HOME
		// when there is none.
		{"alternate GOENV", readAnywhere(host), []string{"HOME=/fixture-home/u", "GOENV=" + alternateGoEnv}, sessionPath + sep + "/from/alternate/env"},
		{"overridden HOME", readAnywhere(host), []string{"HOME=/tmp/isolated"}, sessionPath + sep + "/tmp/isolated/go"},
		{"overridden GOENV", readAnywhere(host), []string{"HOME=/fixture-home/u", "GOENV=/other/env"}, sessionPath + sep + "/fixture-home/u/go"},
		{"default", readAnywhere(HostFacts{OS: "linux", Home: "/fixture-home/u", GoEnvFile: "/fixture-home/u/.config/go/env"}), []string{"HOME=/fixture-home/u"}, sessionPath + sep + "/fixture-home/u/go"},
		// A clean environment (EnvPolicyNone) carries neither the host's GOPATH
		// nor anything a go command could find its env file or default with, so
		// the host's settings stay out of it too.
		{"clean env", readAnywhere(host), nil, sessionPath},
		{"restricted", restricted, []string{"GOPATH=/custom/a"}, sessionPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := ApplyEnvFloor(tc.in, tc.policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, tc.policy.SessionDir)
			// envValue reads the first GOPATH, so a kept ambient entry fails here too.
			if v, _ := envValue(out, "GOPATH"); v != tc.want {
				t.Errorf("GOPATH = %q, want %q", v, tc.want)
			}
			// A spawn site may floor an env that was already floored; the scratch
			// entry must not repeat.
			again := ApplyEnvFloor(out, tc.policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, tc.policy.SessionDir)
			if v, _ := envValue(again, "GOPATH"); v != tc.want {
				t.Errorf("re-floored GOPATH = %q, want %q", v, tc.want)
			}
		})
	}
}

// npm reads its cache from the spawn's environment, the project/user/global
// .npmrc files, and defaults under its own home. Each row is a different way
// npm can find a cache or a config the floor must judge or refuse.
func TestEnvFloorJudgesNpmrcCaches(t *testing.T) {
	t.Parallel()
	tmp := floorSessionTmp
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T) npmrcFloorFixture
	}{
		// npm can reach a cache only through .npmrc. If the overlay cannot serve it
		// (a project cache that does not exist yet, or one whose overlay probe fails),
		// the per-spawn floor must redirect npm_config_cache into the session temp;
		// otherwise npm writes into read-only storage (#4542 review).
		{
			name: "missing project npmrc cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := homeWithNpm(t)
				worktree := overlayFixtureDir(t)
				missing := filepath.Join(overlayFixtureDir(t), "missing-npm")
				writeEnvFloorFile(t, filepath.Join(worktree, ".npmrc"), "cache="+missing+"\n")
				fx := homeNpmrcFixture(home, worktree)
				fx.wantJudged = missing
				return fx
			},
		},
		{
			name: "existing project npmrc cache with a failing overlay probe redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := homeWithNpm(t)
				worktree := overlayFixtureDir(t)
				cacheDir := filepath.Join(overlayFixtureDir(t), "npm-cache")
				if err := os.MkdirAll(cacheDir, 0o755); err != nil {
					t.Fatal(err)
				}
				writeEnvFloorFile(t, filepath.Join(worktree, ".npmrc"), "cache="+cacheDir+"\n")
				fx := homeNpmrcFixture(home, worktree)
				fx.host.OverlayLowerOK = func(root string) bool { return root != cacheDir }
				fx.roots = append(fx.roots, cacheDir)
				fx.wantJudged = cacheDir
				return fx
			},
		},
		{
			// npm follows a project .npmrc symlink, but the bounded project
			// reader refuses to follow it. A refusal must not read as an absent
			// file: the floor cannot know the cache npm will use, so it has to
			// redirect npm's cache into the session temp instead of judging a
			// user/global cache npm will not read (#4542 review).
			name: "symlinked project npmrc cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				worktree := overlayFixtureDir(t)
				external := filepath.Join(overlayFixtureDir(t), "external-npm")
				writeEnvFloorFile(t, filepath.Join(worktree, "config", "npmrc"), "cache="+external+"\n")
				if err := os.Symlink(filepath.Join("config", "npmrc"), filepath.Join(worktree, ".npmrc")); err != nil {
					t.Fatal(err)
				}
				fx := homeNpmrcFixture(home, worktree)
				fx.wantJudged = filepath.Join(home, ".npm")
				return fx
			},
		},
		{
			// A user .npmrc the bounded reader refuses (oversized) is not
			// absent either: npm may read a cache from it, so the floor must
			// redirect rather than judge the served default.
			name: "refused oversized user npmrc cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				external := filepath.Join(overlayFixtureDir(t), "external-npm")
				body := "cache=" + external + "\n" + strings.Repeat("# pad\n", goEnvFileLimit/6+1)
				writeEnvFloorFile(t, filepath.Join(home, ".npmrc"), body)
				worktree := overlayFixtureDir(t)
				fx := homeNpmrcFixture(home, worktree)
				fx.wantJudged = filepath.Join(home, ".npm")
				return fx
			},
		},
		{
			// npm expands a leading ~ in a cache value from HOME. A ~-rooted
			// project cache must be judged at that absolute location, not
			// dropped as relative and replaced by the served default.
			name: "tilde project npmrc cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				worktree := overlayFixtureDir(t)
				projectDir := filepath.Join(worktree, "pkg")
				writeEnvFloorFile(t, filepath.Join(projectDir, "package.json"), "{}\n")
				writeEnvFloorFile(t, filepath.Join(projectDir, ".npmrc"), "cache=~/tilde-npm\n")
				fx := homeNpmrcFixture(home, worktree)
				fx.workingDir, fx.sessionDir = projectDir, projectDir
				fx.wantJudged = filepath.Join(home, "tilde-npm")
				return fx
			},
		},
		{
			// npm resolves a relative npm_config_userconfig against its own
			// confined working directory, which the floor does not resolve. The
			// effective cache is therefore unknown, not absent: with ~/.npm
			// served, judging the served default would leave npm writing to
			// whatever cache that relative file names (#4542 review).
			name: "relative userconfig npmrc cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				worktree := overlayFixtureDir(t)
				external := filepath.Join(overlayFixtureDir(t), "relative-npm")
				writeEnvFloorFile(t, filepath.Join(worktree, "ci.npmrc"), "cache="+external+"\n")
				fx := homeNpmrcFixture(home, worktree)
				fx.env = append(fx.env, "npm_config_userconfig=./ci.npmrc")
				fx.wantJudged = filepath.Join(home, ".npm")
				return fx
			},
		},
		{
			// A user .npmrc hidden behind bwrap's private /tmp is not a served
			// cache: npm never reads the host file, so it falls back to its
			// default ~/.npm, which this overlay does not serve. The floor must
			// treat the hidden config as unknown and redirect to the session
			// temp.
			name: "hidden tmp user npmrc cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				served := filepath.Join(overlayFixtureDir(t), "served-npm")
				if err := os.MkdirAll(served, 0o755); err != nil {
					t.Fatal(err)
				}
				config := filepath.Join(envFloorTmpDir(t, "evener-hidden-npmrc-"), "ci.npmrc")
				writeEnvFloorFile(t, config, "cache="+served+"\n")
				worktree := overlayFixtureDir(t)
				fx := homeNpmrcFixture(home, worktree)
				fx.roots = []string{served}
				fx.env = append(fx.env, "npm_config_userconfig="+config)
				fx.backend = BackendBwrap
				fx.wantJudged = filepath.Join(home, ".npm")
				return fx
			},
		},
		{
			// A project .npmrc replaced by a DenylistAdd mask is not host truth:
			// bubblewrap shows the spawn an empty file, so npm falls through to
			// its default ~/.npm, which this overlay does not serve. The floor
			// must redirect to the session temp directory rather than trust the
			// masked host value.
			name: "masked project npmrc cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				served := filepath.Join(overlayFixtureDir(t), "served-npm")
				if err := os.MkdirAll(served, 0o755); err != nil {
					t.Fatal(err)
				}
				worktree := overlayFixtureDir(t)
				projectConfig := filepath.Join(worktree, ".npmrc")
				writeEnvFloorFile(t, projectConfig, "cache="+served+"\n")
				fx := homeNpmrcFixture(home, worktree)
				fx.roots = []string{served}
				fx.masked = []string{projectConfig}
				fx.wantJudged = filepath.Join(home, ".npm")
				return fx
			},
		},
		{
			// npm expands ${NAME} and a leading ~ in a configured user/global
			// config filename before reading it. The floor must follow the same
			// path: a literal ~/.npmrc naming a served cache is not unknown.
			name: "tilde userconfig naming a served cache is left alone",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				served := filepath.Join(home, ".npm")
				writeEnvFloorFile(t, filepath.Join(home, ".npmrc"), "cache="+served+"\n")
				worktree := overlayFixtureDir(t)
				fx := homeNpmrcFixture(home, worktree)
				fx.roots = []string{served}
				fx.env = append(fx.env, "npm_config_userconfig=~/.npmrc")
				fx.want = ""
				fx.wantJudged = served
				return fx
			},
		},
		{
			// An absolute configured filename whose ${NAME} segment resolves to
			// an unserved cache must still redirect.
			name: "variable userconfig naming an unserved cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				served := filepath.Join(home, ".npm")
				worktree := overlayFixtureDir(t)
				base := overlayFixtureDir(t)
				external := filepath.Join(overlayFixtureDir(t), "var-npm")
				writeEnvFloorFile(t, filepath.Join(base, "cfg", "npmrc"), "cache="+external+"\n")
				fx := homeNpmrcFixture(home, worktree)
				fx.roots = []string{served}
				fx.env = append(fx.env, "NPM_CFG=cfg", "npm_config_userconfig="+filepath.Join(base, "${NPM_CFG}", "npmrc"))
				fx.wantJudged = external
				return fx
			},
		},
		{
			// A spawn with no HOME in its environment still expands ~ from the
			// login user's home, the same home the floor already uses for npm's
			// default cache. A ~ cache that is not served must be judged at that
			// absolute location, not dropped as a relative value and replaced by
			// the served default (#4542 review).
			name: "tilde project npmrc cache with no HOME redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				login := servedHome(t)
				worktree := overlayFixtureDir(t)
				projectDir := filepath.Join(worktree, "pkg")
				writeEnvFloorFile(t, filepath.Join(projectDir, "package.json"), "{}\n")
				writeEnvFloorFile(t, filepath.Join(projectDir, ".npmrc"), "cache=~/no-such-npm\n")
				fx := npmrcFixture(HostFacts{Home: login, LoginHome: login}, worktree, filepath.Join(login, ".npm"))
				fx.workingDir, fx.sessionDir = projectDir, projectDir
				fx.wantJudged = filepath.Join(login, "no-such-npm")
				return fx
			},
		},
		{
			// A spawn can name its own cache instead of a config file. With no
			// HOME, npm still expands a leading ~ from the login user's home, so
			// an unserved ~-rooted npm_config_cache must be redirected like any
			// other unknown effective cache (#4542 review).
			name: "tilde npm_config_cache with no HOME redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				login := servedHome(t)
				worktree := overlayFixtureDir(t)
				fx := npmrcFixture(HostFacts{Home: login, LoginHome: login}, worktree, filepath.Join(login, ".npm"))
				fx.env = []string{"npm_config_cache=~/no-such-npm"}
				fx.wantJudged = filepath.Join(login, "no-such-npm")
				return fx
			},
		},
		{
			// npm expands ${NAME} in an environment-provided cache value too. An
			// unserved cache named that way must be judged at its expanded path,
			// not left as a relative-looking value the floor cannot place (#4542
			// review).
			name: "npm_config_cache variable value redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				worktree := overlayFixtureDir(t)
				external := filepath.Join(overlayFixtureDir(t), "env-var-npm")
				fx := homeNpmrcFixture(home, worktree)
				fx.env = append(fx.env, "NPM_CACHE="+external, "npm_config_cache=${NPM_CACHE}")
				fx.wantJudged = external
				return fx
			},
		},
		{
			// npm's last cache setting wins. An earlier unresolvable ~ value must
			// not mark the whole file unknown when a later value names a served
			// cache.
			name: "last npmrc cache value served is left alone",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				served := filepath.Join(home, ".npm")
				config := filepath.Join(overlayFixtureDir(t), "multi-cache-npmrc")
				writeEnvFloorFile(t, config, "cache=~\ncache="+served+"\n")
				worktree := overlayFixtureDir(t)
				fx := npmrcFixture(HostFacts{}, worktree, served)
				fx.env = []string{"npm_config_userconfig=" + config}
				fx.want = ""
				fx.wantJudged = served
				return fx
			},
		},
		{
			// A final relative cache value is npm's effective setting even when
			// an earlier line names a served absolute cache. It resolves against
			// npm's own working directory, not the overlay's, so the effective
			// cache is unknown and must be redirected rather than judged served.
			name: "last relative npmrc cache value redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				served := filepath.Join(home, ".npm")
				config := filepath.Join(overlayFixtureDir(t), "relative-last-npmrc")
				writeEnvFloorFile(t, config, "cache="+served+"\ncache=relative/npm\n")
				worktree := overlayFixtureDir(t)
				fx := npmrcFixture(HostFacts{}, worktree, served)
				fx.env = []string{"npm_config_userconfig=" + config}
				return fx
			},
		},
		{
			// A global .npmrc the bounded reader refuses is unknown, not absent:
			// npm may read a cache from it, so the floor must redirect rather
			// than judge the served default.
			name: "refused oversized global npmrc cache redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := servedHome(t)
				external := filepath.Join(overlayFixtureDir(t), "external-npm")
				global := filepath.Join(overlayFixtureDir(t), "global-npmrc")
				body := "cache=" + external + "\n" + strings.Repeat("# pad\n", goEnvFileLimit/6+1)
				writeEnvFloorFile(t, global, body)
				worktree := overlayFixtureDir(t)
				fx := homeNpmrcFixture(home, worktree)
				fx.env = append(fx.env, "npm_config_globalconfig="+global)
				fx.wantJudged = filepath.Join(home, ".npm")
				return fx
			},
		},
		{
			// npm expands a .npmrc value from the environment of the process
			// that reads it, and a spawn can name its own userconfig. The
			// per-spawn judge must use that environment, not the host probe's
			// facts (#4542 review).
			name: "spawn project variable names the judged cache and redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := homeWithNpm(t)
				worktree := overlayFixtureDir(t)
				base := filepath.Join(overlayFixtureDir(t), "npm-base")
				writeEnvFloorFile(t, filepath.Join(worktree, ".npmrc"), "cache=${NPM_CACHE_DIR}/npm\n")
				fx := homeNpmrcFixture(home, worktree)
				fx.env = append(fx.env, "NPM_CACHE_DIR="+base)
				fx.wantJudged = filepath.Join(base, "npm")
				return fx
			},
		},
		{
			// A project .npmrc outranks the user file, so this case needs a
			// worktree with no project config of its own.
			name: "spawn userconfig override names the judged cache and redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := homeWithNpm(t)
				clean := overlayFixtureDir(t)
				configFile := filepath.Join(overlayFixtureDir(t), "spawn-user-npmrc")
				spawnCache := filepath.Join(overlayFixtureDir(t), "spawn-npm")
				writeEnvFloorFile(t, configFile, "cache=${SPAWN_CACHE}\n")
				fx := homeNpmrcFixture(home, clean)
				fx.env = append(fx.env, "npm_config_userconfig="+configFile, "SPAWN_CACHE="+spawnCache)
				fx.wantJudged = spawnCache
				return fx
			},
		},
		{
			// A command's own working directory can be an independent nested
			// package even when the session started at the repository root; the
			// floor must locate that package's config (#4542 review).
			name: "nested package working directory names the judged cache and redirects",
			prepare: func(t *testing.T) npmrcFloorFixture {
				home := overlayFixtureDir(t)
				worktree := t.TempDir()
				rootCache := filepath.Join(overlayFixtureDir(t), "root-npm")
				packageCache := filepath.Join(overlayFixtureDir(t), "package-npm")
				for _, dir := range []string{rootCache, packageCache} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				writeEnvFloorFile(t, filepath.Join(worktree, ".npmrc"), "cache="+rootCache+"\n")
				packageDir := filepath.Join(worktree, "packages", "foo")
				writeEnvFloorFile(t, filepath.Join(packageDir, "package.json"), "{}\n")
				writeEnvFloorFile(t, filepath.Join(packageDir, ".npmrc"), "cache="+packageCache+"\n")
				fx := npmrcFixture(HostFacts{Home: home}, worktree, rootCache)
				fx.env = []string{"HOME=" + home}
				fx.workingDir = packageDir
				fx.wantJudged = packageCache
				return fx
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := tc.prepare(t)
			policy := overlayFloorPolicy(fx.host, AccessScope{}, fx.roots...)
			policy.Git = GitLayout{WorktreeRoot: fx.worktree}
			policy.SessionDir = fx.sessionDir
			policy.Backend = fx.backend
			policy.MaskedPaths = fx.masked
			dirs, _ := overlayCacheDirs(fx.env, policy, fx.workingDir)
			if got := dirs[npmConfigCacheEnv]; got != fx.wantJudged {
				t.Fatalf("judged npm cache = %q, want %q", got, fx.wantJudged)
			}
			out := ApplyEnvFloor(fx.env, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, fx.workingDir)
			got, ok := envValue(out, npmConfigCacheEnv)
			if got != fx.want || ok != (fx.want != "") {
				t.Fatalf("npm_config_cache = %q (present %t), want %q", got, ok, fx.want)
			}
		})
	}
}

// npmrcFloorFixture is the policy, environment, .npmrc files and expected
// result of one row of TestEnvFloorJudgesNpmrcCaches.
type npmrcFloorFixture struct {
	host       HostFacts
	roots      []string
	env        []string
	workingDir string
	worktree   string
	sessionDir string
	backend    Backend
	masked     []string
	want       string
	wantJudged string
}

// npmrcFixture builds a row whose working directory, worktree and session
// directory start at worktree, with npm's cache redirected to the session temp.
func npmrcFixture(host HostFacts, worktree string, roots ...string) npmrcFloorFixture {
	return npmrcFloorFixture{
		host:       host,
		roots:      roots,
		workingDir: worktree,
		worktree:   worktree,
		sessionDir: worktree,
		want:       npmConfigRedirected,
	}
}

// homeNpmrcFixture is npmrcFixture for a host with the given home whose only
// served cache root is the home's .npm and whose spawn carries HOME.
func homeNpmrcFixture(home, worktree string) npmrcFloorFixture {
	fx := npmrcFixture(HostFacts{Home: home}, worktree, filepath.Join(home, ".npm"))
	fx.env = []string{"HOME=" + home}
	return fx
}

func homeWithNpm(t *testing.T) string {
	t.Helper()
	home := overlayFixtureDir(t)
	if err := os.MkdirAll(filepath.Join(home, ".npm"), 0o755); err != nil {
		t.Fatal(err)
	}
	return home
}

func writeEnvFloorFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func envFloorTmpDir(t *testing.T, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", pattern)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// KUBECONFIG entries are judged per entry: external absolute paths poison the
// whole variable, while in-worktree, empty, and relative entries survive.
func TestEnvFloorKubeconfig(t *testing.T) {
	t.Parallel()
	work := filepath.Join(string(filepath.Separator), "work", "proj")
	ext := filepath.Join(string(filepath.Separator), "fixture-home", "u", ".kube", "config")
	sep := string(filepath.ListSeparator)
	for _, tc := range []struct {
		name  string
		mode  Mode
		value string
		kept  bool
	}{
		{"external", ModeWorkspaceWrite, ext, false},
		{"in-worktree", ModeWorkspaceWrite, filepath.Join(work, "kubeconfig"), true},
		{"list with external", ModeWorkspaceWrite, filepath.Join(work, "kc") + sep + ext, false},
		{"list all in-worktree", ModeWorkspaceWrite, filepath.Join(work, "a") + sep + filepath.Join(work, "b"), true},
		{"relative alone", ModeRestricted, "rel/kubeconfig", true},
		{"relative beside in-scope", ModeRestricted, "rel/kubeconfig" + sep + filepath.Join(work, "kubeconfig"), true},
		{"empty beside in-scope", ModeRestricted, sep + filepath.Join(work, "kubeconfig"), true},
		{"relative beside external", ModeRestricted, "rel/kubeconfig" + sep + ext, false},
		{"external beside relative", ModeRestricted, ext + sep + "rel/kubeconfig", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			policy := ResolvedPolicy{Mode: tc.mode, Git: GitLayout{WorktreeRoot: work}}
			out := ApplyEnvFloor([]string{"KUBECONFIG=" + tc.value}, policy, SessionDirs{Scratch: "/session-scratch"}, policy.SessionDir)
			v, present := envValue(out, "KUBECONFIG")
			if present != tc.kept || (tc.kept && v != tc.value) {
				t.Errorf("KUBECONFIG=%q -> (%q, %v), want kept=%v (%v)", tc.value, v, present, tc.kept, out)
			}
		})
	}
}

// TestEnvFloorResultDoesNotAliasItsInput: writing to the floored environment
// never changes the caller's slice.
func TestEnvFloorResultDoesNotAliasItsInput(t *testing.T) {
	t.Parallel()
	input := []string{"KEEP=1", "SSH_AUTH_SOCK=/agent.sock", "ALSO=2"}
	before := slices.Clone(input)
	out := ApplyEnvFloor(input, ResolvedPolicy{Mode: ModeRestricted}, SessionDirs{Scratch: "/session-scratch"}, "")
	for i := range out {
		out[i] = "MUTATED=1"
	}
	if !slices.Equal(input, before) {
		t.Errorf("mutating the floored environment changed the input: %v", input)
	}
}

func TestApplySessionScratchEnvReplacesBothVariablesOnly(t *testing.T) {
	in := []string{
		"TMPDIR=/ambient/tmp",
		"EVENER_SCRATCH_DIR=/ambient/evener",
		"HOME=/fixture-home/jesse",
		"GOCACHE=/cache/go",
		"npm_config_cache=/cache/npm",
		"CARGO_HOME=/cache/cargo",
	}
	out := ApplySessionScratchEnv(in, SessionDirs{Scratch: "/owned/scratch", Tmp: "/owned/tmp"})
	for name, want := range map[string]string{"EVENER_SCRATCH_DIR": "/owned/scratch", "TMPDIR": "/owned/tmp"} {
		if got, _ := envValue(out, name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{
		"HOME": "/fixture-home/jesse", "GOCACHE": "/cache/go",
		"npm_config_cache": "/cache/npm", "CARGO_HOME": "/cache/cargo",
	} {
		if got, _ := envValue(out, name); got != want {
			t.Fatalf("%s = %q, want unchanged %q", name, got, want)
		}
	}
}

func TestEnvFloorScratchPreservesSecurityFilters(t *testing.T) {
	in := []string{
		"SSH_AUTH_SOCK=/run/ssh-agent.sock",
		"AWS_ACCESS_KEY_ID=AKIA",
		"GOOGLE_APPLICATION_CREDENTIALS=/outside/google.json",
		"GCLOUD_PROJECT=secret-project",
		"VAULT_TOKEN=secret",
		"KUBECONFIG=/outside/kubeconfig",
		"TMPDIR=/ambient/tmp",
		"EVENER_SCRATCH_DIR=/ambient/evener",
		"HOME=/fixture-home/jesse",
		"GOCACHE=/cache/go",
		"npm_config_cache=/cache/npm",
		"CARGO_HOME=/cache/cargo",
	}
	policy := ResolvedPolicy{
		Mode: ModeWorkspaceWrite, CacheStrategy: CacheNone,
		Git: GitLayout{WorktreeRoot: "/workspace"},
	}
	out := ApplyEnvFloor(in, policy, SessionDirs{Scratch: "/owned/scratch", Tmp: "/owned/tmp"}, policy.SessionDir)
	for _, name := range []string{
		"SSH_AUTH_SOCK", "AWS_ACCESS_KEY_ID", "GOOGLE_APPLICATION_CREDENTIALS",
		"GCLOUD_PROJECT", "VAULT_TOKEN", "KUBECONFIG",
	} {
		if _, ok := envValue(out, name); ok {
			t.Errorf("security filter retained %s: %v", name, out)
		}
	}
	for name, want := range map[string]string{"EVENER_SCRATCH_DIR": "/owned/scratch", "TMPDIR": "/owned/tmp"} {
		if got, _ := envValue(out, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{
		"HOME": "/fixture-home/jesse", "GOCACHE": "/cache/go",
		"npm_config_cache": "/cache/npm", "CARGO_HOME": "/cache/cargo",
	} {
		if got, _ := envValue(out, name); got != want {
			t.Errorf("%s = %q, want unchanged %q", name, got, want)
		}
	}
}

// Under the overlay strategy a Go cache variable the overlay does not serve (its
// root was dropped, say inside the worktree) would stay persistently writable,
// so it goes to the session temp like the session-private strategy's. One the
// overlay serves keeps its real path.
func TestEnvFloorRedirectsGoCacheVarsTheOverlayDoesNotServe(t *testing.T) {
	home := servedHome(t)
	tmp := "/tmp/evener-session-xyz"
	policy := overlayFloorPolicy(HostFacts{}, AccessScope{}, home+"/go/pkg", home+"/.cache")
	out := ApplyEnvFloor([]string{"GOMODCACHE=/work/project/.mod", "GOCACHE=" + home + "/.cache/go-build"}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, _ := envValue(out, "GOMODCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("an unserved GOMODCACHE must move into the session temp, got %q", v)
	}
	// With an overlay cache strategy the real cache paths the overlay serves stay
	// (bwrap overlays them read-real/write-private); the floor must not redirect.
	if v, _ := envValue(out, "GOCACHE"); v != home+"/.cache/go-build" {
		t.Errorf("a served GOCACHE must keep its real path, got %q", v)
	}
}

// Under the overlay, a Go cache go resolves from the host's settings rather
// than the spawn's environment (a go env -w GOMODCACHE, or the default under a
// GOPATH) is redirected too when the overlay does not serve it, such as one
// dropped for lying inside the worktree.
func TestEnvFloorRedirectsResolvedGoCachesTheOverlayDoesNotServe(t *testing.T) {
	home := servedHome(t)
	tmp := "/tmp/evener-session-xyz"
	goEnv := writeGoEnvFile(t, "GOMODCACHE=/work/project/.mod\nGOPATH=/work/project/gopath\n")
	host := HostFacts{OS: "linux", Home: home, GoModCache: "/work/project/.mod", GoPath: "/work/project/gopath", GoEnvFile: goEnv}
	policy := overlayFloorPolicy(host, AccessScope{Read: ReadAnywhere}, home+"/.cache", home+"/go/pkg")
	out := ApplyEnvFloor([]string{"HOME=" + home, "GOENV=" + goEnv}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, _ := envValue(out, "GOMODCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("an unserved go env -w GOMODCACHE must move into the session temp, got %q", v)
	}
	if v, _ := envValue(out, "GOPATH"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("an unserved GOPATH must get the session temp first, got %q", v)
	}
	if _, ok := envValue(out, "GOCACHE"); ok {
		t.Errorf("a GOCACHE the overlay serves (~/.cache/go-build) must be left alone: %v", out)
	}
}

// A spawn that points GOENV at a different file may configure its caches
// anywhere, so the host's resolved settings say nothing about it: under the
// overlay its Go caches go to the session temp.
func TestEnvFloorRedirectsGoCachesForAnAlternateGoEnvFile(t *testing.T) {
	home := servedHome(t)
	tmp := "/tmp/evener-session-xyz"
	host := HostFacts{OS: "linux", Home: home, GoEnvFile: home + "/.config/go/env"}
	policy := overlayFloorPolicy(host, AccessScope{Read: ReadAnywhere}, home+"/.cache", home+"/go/pkg")
	out := ApplyEnvFloor([]string{"HOME=" + home, "GOENV=/work/project/go.env"}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	for _, name := range []string{"GOCACHE", "GOMODCACHE", "GOPATH"} {
		if v, _ := envValue(out, name); !strings.HasPrefix(v, tmp+"/") {
			t.Errorf("%s must move into the session temp for an alternate GOENV, got %q", name, v)
		}
	}
	// The same file the probe read keeps the host's served settings.
	same := ApplyEnvFloor([]string{"HOME=" + home}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if _, ok := envValue(same, "GOCACHE"); ok {
		t.Errorf("the host's own go env file must not redirect a served GOCACHE: %v", same)
	}
}

// The caches a spawned command writes follow its own environment: a child with
// its own XDG_CACHE_HOME (here inside the worktree, which the overlay does not
// serve) gets its GOCACHE redirected rather than judged by the host's value,
// and a GOPATH list is read past a leading relative entry.
func TestEnvFloorJudgesTheChildsOwnCacheLocations(t *testing.T) {
	home := servedHome(t)
	tmp := "/tmp/evener-session-xyz"
	host := HostFacts{OS: "linux", Home: home, XDGCacheHome: home + "/.cache", GoEnvFile: home + "/.config/go/env"}
	policy := overlayFloorPolicy(host, AccessScope{Read: ReadAnywhere}, home+"/.cache", home+"/go/pkg", home+"/.npm", home+"/.cargo")

	out := ApplyEnvFloor([]string{"HOME=" + home, "XDG_CACHE_HOME=/work/project/.cache"}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, _ := envValue(out, "GOCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("a child's own unserved XDG_CACHE_HOME must send GOCACHE to the temp directory, got %q", v)
	}

	// A child with its own HOME and no XDG_CACHE_HOME uses that HOME's .cache,
	// not the host's XDG_CACHE_HOME.
	out = ApplyEnvFloor([]string{"HOME=/work/project/home"}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, _ := envValue(out, "GOCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("a child's own HOME decides its default GOCACHE; an unserved one must go to the temp directory, got %q", v)
	}

	sep := string(filepath.ListSeparator)
	out = ApplyEnvFloor([]string{"HOME=" + home, "GOPATH=relative" + sep + "/work/project/gopath"}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, _ := envValue(out, "GOMODCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("the first absolute GOPATH entry decides GOMODCACHE; an unserved one must go to the temp directory, got %q", v)
	}

	out = ApplyEnvFloor([]string{"HOME=" + home}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	for _, name := range []string{"GOCACHE", "GOMODCACHE", "GOPATH"} {
		if _, ok := envValue(out, name); ok {
			t.Errorf("a served default %s must be left alone: %v", name, out)
		}
	}
}

// A child reads the go env file's values, not the host process's environment
// overrides: a GOMODCACHE the host overrode in its environment, but which the
// shared env file sets inside the worktree, is redirected for a child that
// does not carry the override.
func TestEnvFloorJudgesAChildByTheEnvFileNotTheHostsOverrides(t *testing.T) {
	tmp := "/tmp/evener-session-xyz"
	goEnv := writeGoEnvFile(t, "GOMODCACHE=/work/project/.mod\n")
	host := HostFacts{OS: "linux", Home: "/fixture-home/u", GoEnvFile: goEnv, GoModCache: "/fixture-home/u/go/pkg/mod"}
	policy := overlayFloorPolicy(host, AccessScope{Read: ReadAnywhere}, "/fixture-home/u/.cache", "/fixture-home/u/go/pkg")
	out := ApplyEnvFloor([]string{"HOME=/fixture-home/u", "GOENV=" + goEnv}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, _ := envValue(out, "GOMODCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("the env file's worktree GOMODCACHE must go to the temp directory, got %q", v)
	}
}

// A cache directory under a served root that is a symlink into the worktree is
// not served: the overlay covers the root, but writes follow the link into the
// persistent workspace.
func TestEnvFloorRedirectsACacheSymlinkedOutOfItsServedRoot(t *testing.T) {
	home := t.TempDir()
	worktree := t.TempDir()
	cacheHome := filepath.Join(home, ".cache")
	if err := os.MkdirAll(cacheHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(worktree, filepath.Join(cacheHome, "go-build")); err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/evener-session-xyz"
	policy := overlayFloorPolicy(HostFacts{OS: "linux", Home: home, GoEnvFile: filepath.Join(home, ".config", "go", "env")}, AccessScope{Read: ReadAnywhere}, cacheHome)
	out := ApplyEnvFloor([]string{"HOME=" + home}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, _ := envValue(out, "GOCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("a GOCACHE symlinked out of its served root must go to the temp directory, got %q", v)
	}
}

// A cache root the wrapper cannot create is not served, so the floor falls back
// to the temp directory for what names it.
func TestNewWrapperDropsACacheRootItCannotCreate(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	unmakeable := filepath.Join(blocker, "gocache")
	facts := HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoCache: unmakeable}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(liveCacheRoots(w.Policy()), unmakeable) {
		t.Errorf("a cache root that could not be created must not be served: %v", w.Policy().CacheRoots)
	}
}

// One cache root on a filesystem the overlay cannot mount no longer fails the
// spawn: it is not overlaid, and a cache variable naming it goes to the session
// scratch — the session-private redirect, cold but working (#4220). The unset
// case matters most: it is the default under the spawn's own HOME that names the
// degraded root, so no environment setting points at it.
func TestEnvFloorRedirectsNpmAndCargoCachesUnderADegradedRoot(t *testing.T) {
	home := servedHome(t)
	tmp := "/tmp/evener-session-xyz"
	roots := []string{home + "/.cache", home + "/.npm", home + "/.cargo", home + "/go/pkg"}
	mk := func(refused ...string) ResolvedPolicy {
		bad := map[string]bool{}
		for _, r := range refused {
			bad[r] = true
		}
		return overlayFloorPolicy(HostFacts{
			OS: "linux", Home: home, GoEnvFile: filepath.Join(home, ".config", "go", "env"),
			OverlayLowerOK: func(r string) bool { return !bad[r] },
		}, AccessScope{Read: ReadAnywhere}, roots...)
	}
	out := ApplyEnvFloor([]string{"HOME=" + home}, mk(home+"/.npm", home+"/.cargo"), SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, "")
	for name, want := range map[string]string{"npm_config_cache": tmp + "/.evener-cache/npm", "CARGO_HOME": tmp + "/.evener-cache/cargo"} {
		if v, _ := envValue(out, name); v != want {
			t.Errorf("a %s under a degraded root must go to the session temp %q, got %q", name, want, v)
		}
	}

	// The uppercase spelling of npm's variable names the same setting: it points
	// at a degraded root the HOME default does not, and must not survive.
	out = ApplyEnvFloor([]string{"HOME=" + home, "NPM_CONFIG_CACHE=" + home + "/.cargo"}, mk(home+"/.cargo"), SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, "")
	if v, _ := envValue(out, "npm_config_cache"); v != tmp+"/.evener-cache/npm" {
		t.Errorf("an uppercase NPM_CONFIG_CACHE under a degraded root must go to the temp directory %q, got %q", tmp+"/.evener-cache/npm", v)
	}
	if _, ok := envValue(out, "NPM_CONFIG_CACHE"); ok {
		t.Errorf("the redirected uppercase spelling must not survive: %v", out)
	}

	// Control: with every root overlaid, the defaults are left alone.
	out = ApplyEnvFloor([]string{"HOME=" + home}, mk(), SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, "")
	for _, name := range []string{"npm_config_cache", "CARGO_HOME"} {
		if v, ok := envValue(out, name); ok {
			t.Errorf("a %s the overlay serves must be left alone, got %q", name, v)
		}
	}
}

// A cache inside a directory the user made writable on purpose is left alone,
// even when its root is also one the overlay cannot mount: those writes land
// where the user granted, and redirecting them would override that (#4220).
func TestEnvFloorLeavesNpmCachesInAPersistentWriteRootAlone(t *testing.T) {
	home := servedHome(t)
	tmp := "/tmp/evener-session-xyz"
	dir := home + "/.npm"
	policy := overlayFloorPolicy(
		HostFacts{OS: "linux", Home: home, OverlayLowerOK: func(string) bool { return false }},
		AccessScope{Read: ReadAnywhere, WriteRoots: []string{dir}},
		dir,
	)
	out := ApplyEnvFloor([]string{"HOME=" + home}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, ok := envValue(out, "npm_config_cache"); ok {
		t.Errorf("an npm cache the user made writable on purpose must be left alone, got %q", v)
	}
}

// A spawn with no HOME in its environment (a clean EnvPolicyNone) still gets
// npm's and cargo's default caches judged where the tools will really write:
// they fall back to the login user's home in the user database, NOT to this
// process's HOME, which a deployment may override (#4220).
func TestEnvFloorRedirectsNpmAndCargoDefaultsWithNoHome(t *testing.T) {
	overridden := servedHome(t)
	login := servedHome(t)
	tmp := "/tmp/evener-session-xyz"
	policy := overlayFloorPolicy(HostFacts{
		OS: "linux", Home: overridden, LoginHome: login,
		// The overridden home's roots are healthy; the login home's default
		// caches are outside every root and must be redirected.
		OverlayLowerOK: func(string) bool { return true },
	}, AccessScope{Read: ReadAnywhere}, overridden+"/.npm", overridden+"/.cargo")
	out := ApplyEnvFloor(nil, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	for name, want := range map[string]string{"npm_config_cache": tmp + "/.evener-cache/npm", "CARGO_HOME": tmp + "/.evener-cache/cargo"} {
		if v, _ := envValue(out, name); v != want {
			t.Errorf("with no HOME, a %s under the login home's unserved default must go to the session temp %q, got %q", name, want, v)
		}
	}
}

// A Go cache that cannot be a directory (an existing file, or one below a
// file) is not served by an overlaid ancestor: go would fail on it, so it
// goes to the temp directory instead.
func TestEnvFloorRedirectsAGoCacheThatCannotBeADirectory(t *testing.T) {
	home := overlayFixtureDir(t)
	cacheHome := filepath.Join(home, ".cache")
	if err := os.MkdirAll(cacheHome, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cacheHome, "go-build")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/evener-session-xyz"
	policy := overlayFloorPolicy(HostFacts{OS: "linux", Home: home, GoEnvFile: filepath.Join(home, ".config", "go", "env")}, AccessScope{Read: ReadAnywhere}, cacheHome)
	for _, gocache := range []string{file, filepath.Join(file, "below")} {
		out := ApplyEnvFloor([]string{"HOME=" + home, "GOCACHE=" + gocache}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
		if v, _ := envValue(out, "GOCACHE"); !strings.HasPrefix(v, tmp+"/") {
			t.Errorf("GOCACHE=%s cannot be a directory and must go to the temp directory, got %q", gocache, v)
		}
	}
	out := ApplyEnvFloor([]string{"HOME=" + home, "GOCACHE=" + filepath.Join(cacheHome, "not-yet")}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir)
	if v, _ := envValue(out, "GOCACHE"); v != filepath.Join(cacheHome, "not-yet") {
		t.Errorf("a served GOCACHE not created yet must be left alone, got %q", v)
	}
}

// The floor judges a spawn by the go env file as it is at that spawn, which is
// what the spawned go reads: a `go env -w` that moves GOMODCACHE out of the
// overlay between spawns is redirected from the next spawn on.
func TestEnvFloorJudgesTheGoEnvFileAsItIsAtEachSpawn(t *testing.T) {
	home := servedHome(t)
	envFile := filepath.Join(home, ".config", "go", "env")
	if err := os.MkdirAll(filepath.Dir(envFile), 0o755); err != nil {
		t.Fatal(err)
	}
	served := filepath.Join(home, "go", "pkg", "mod")
	if err := os.WriteFile(envFile, []byte("GOMODCACHE="+served+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/evener-session-xyz"
	policy := overlayFloorPolicy(HostFacts{OS: "linux", Home: home, GoEnvFile: envFile}, AccessScope{Read: ReadAnywhere}, filepath.Join(home, ".cache"), filepath.Join(home, "go", "pkg"))
	if _, ok := envValue(ApplyEnvFloor([]string{"HOME=" + home}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir), "GOMODCACHE"); ok {
		t.Fatalf("a served GOMODCACHE from the go env file must be left alone")
	}
	if err := os.WriteFile(envFile, []byte("GOMODCACHE=/work/project/.mod\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if v, _ := envValue(ApplyEnvFloor([]string{"HOME=" + home}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir), "GOMODCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("a GOMODCACHE moved out of the overlay by go env -w must go to the temp directory, got %q", v)
	}
}

// writeGoEnvFile writes a go env file with body and returns its path, for a
// spawn to name with GOENV.
func writeGoEnvFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(overlayFixtureDir(t), "go.env")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// A go env file the floor cannot judge (a relative GOENV, one hidden by
// bwrap's private /tmp, or one under a mask) leaves the settings the spawn's
// environment does not give unknown, so all three Go cache variables go to the
// temp directory.
func TestEnvFloorRedirectsGoCachesForUnjudgedGoEnvFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T) goEnvFloorFixture
	}{
		{
			// A relative GOENV resolves against the spawn's own directory, which
			// the floor does not know, so the Go caches go to the temp directory
			// even when the spelling matches the probe's file. The spawn keeps
			// reading it: turning it off would drop its other settings (GOPROXY,
			// GOPRIVATE) and could send private module paths to public services.
			// A FIFO there would be the session's own doing.
			name: "relative GOENV redirects Go caches and is kept for the spawn",
			prepare: func(t *testing.T) goEnvFloorFixture {
				home := servedHome(t)
				return goEnvFloorFixture{
					home:      home,
					envFile:   "go.env",
					env:       []string{"HOME=" + home, "GOENV=go.env"},
					wantGoEnv: "go.env",
				}
			},
		},
		{
			// bwrap gives the spawn a private /tmp, so a go env file under /tmp
			// (outside the session temp) is not the file the spawn's go reads:
			// its settings are unknown, and the Go caches go to the temp
			// directory.
			name: "go env file in host tmp redirects",
			prepare: func(t *testing.T) goEnvFloorFixture {
				home := servedHome(t)
				envFile := filepath.Join(envFloorTmpDir(t, "evener-goenv-"), "go.env")
				writeEnvFloorFile(t, envFile, "GOCACHE="+filepath.Join(home, ".cache", "go-build")+"\n")
				return goEnvFloorFixture{
					home:      home,
					envFile:   envFile,
					env:       []string{"HOME=" + home, "GOENV=" + envFile},
					wantGoEnv: envFile,
				}
			},
		},
		{
			// A go env file named outside /tmp but linked into it is hidden from
			// the spawn by bwrap's private /tmp all the same: its settings are
			// unknown.
			name: "go env file linked into host tmp redirects",
			prepare: func(t *testing.T) goEnvFloorFixture {
				home := servedHome(t)
				dir := envFloorTmpDir(t, "evener-goenv-")
				if !identifier.PathUnder(resolveExistingPrefix(dir), "/tmp") {
					t.Skip("/tmp is itself a link on this host, which never uses the overlay")
				}
				target := filepath.Join(dir, "go.env")
				writeEnvFloorFile(t, target, "GOCACHE="+filepath.Join(home, ".cache", "go-build")+"\n")
				envFile := filepath.Join(home, ".config", "go", "env")
				envFloorSymlink(t, target, envFile)
				return goEnvFloorFixture{
					home:    home,
					envFile: envFile,
					env:     []string{"HOME=" + home, "XDG_CACHE_HOME=/work/project/.cache"},
				}
			},
		},
		{
			// A go env file whose link chain passes through a link in /tmp, even
			// one that leads back out (env -> /tmp/hop -> /var/tmp/real/go.env),
			// is hidden from the spawn by bwrap's private /tmp too: its settings
			// are unknown.
			name: "go env file linked through host tmp redirects",
			prepare: func(t *testing.T) goEnvFloorFixture {
				home := servedHome(t)
				dir := envFloorTmpDir(t, "evener-goenv-hop-")
				if !identifier.PathUnder(resolveExistingPrefix(dir), "/tmp") {
					t.Skip("/tmp is itself a link on this host, which never uses the overlay")
				}
				target := filepath.Join(overlayFixtureDir(t), "go.env")
				writeEnvFloorFile(t, target, "GOCACHE="+filepath.Join(home, ".cache", "go-build")+"\n")
				hop := filepath.Join(dir, "hop")
				envFloorSymlink(t, target, hop)
				envFile := filepath.Join(home, ".config", "go", "env")
				envFloorSymlink(t, hop, envFile)
				return goEnvFloorFixture{
					home:    home,
					envFile: envFile,
					env:     []string{"HOME=" + home, "XDG_CACHE_HOME=/work/project/.cache"},
				}
			},
		},
		{
			// A go env file the user masked (a denylist entry over ~/.config/go)
			// is hidden from the spawn, whose go then falls back to its defaults,
			// so the floor must not trust the file's settings: its caches go to
			// the temp directory.
			name: "masked go env file redirects",
			prepare: func(t *testing.T) goEnvFloorFixture {
				home := servedHome(t)
				envFile := filepath.Join(home, ".config", "go", "env")
				writeEnvFloorFile(t, envFile, "GOCACHE="+filepath.Join(home, ".cache", "go-build")+"\n")
				return goEnvFloorFixture{
					home:    home,
					envFile: envFile,
					masked:  []string{filepath.Dir(envFile)},
					env:     []string{"HOME=" + home, "XDG_CACHE_HOME=/work/project/.cache"},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := tc.prepare(t)
			policy := overlayFloorPolicy(HostFacts{OS: "linux", Home: fx.home, GoEnvFile: fx.envFile}, AccessScope{Read: ReadAnywhere},
				filepath.Join(fx.home, ".cache"), filepath.Join(fx.home, "go", "pkg"))
			policy.MaskedPaths = fx.masked
			out := ApplyEnvFloor(fx.env, policy, SessionDirs{Scratch: "/session-scratch", Tmp: floorSessionTmp}, policy.SessionDir)
			for _, name := range []string{"GOCACHE", "GOMODCACHE", "GOPATH"} {
				if v, ok := envValue(out, name); !ok || !strings.HasPrefix(v, floorSessionTmp+"/") {
					t.Errorf("%s must go to the temp directory for an unjudged go env file, got %q", name, v)
				}
			}
			got, ok := envValue(out, "GOENV")
			if got != fx.wantGoEnv || ok != (fx.wantGoEnv != "") {
				t.Errorf("GOENV = %q (present %t), want %q", got, ok, fx.wantGoEnv)
			}
		})
	}
}

type goEnvFloorFixture struct {
	home      string
	envFile   string
	masked    []string
	env       []string
	wantGoEnv string
}

func envFloorSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// A cache root removed after the wrapper was built is not overlaid at the next
// spawn, so a Go cache under it is no longer served and goes to the temp directory.
func TestEnvFloorRedirectsACacheWhoseRootWasRemoved(t *testing.T) {
	home := t.TempDir()
	gocache := filepath.Join(clean(t.TempDir()), "gocache")
	if err := os.MkdirAll(gocache, 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/evener-session-xyz"
	policy := overlayFloorPolicy(HostFacts{OS: "linux", Home: home}, AccessScope{Read: ReadAnywhere}, gocache)
	env := []string{"HOME=" + home, "GOENV=off", "GOCACHE=" + gocache}
	if v, _ := envValue(ApplyEnvFloor(env, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir), "GOCACHE"); v != gocache {
		t.Fatalf("a served GOCACHE must be left alone, got %q", v)
	}
	if err := os.RemoveAll(gocache); err != nil {
		t.Fatal(err)
	}
	if v, _ := envValue(ApplyEnvFloor(env, policy, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, policy.SessionDir), "GOCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("a GOCACHE whose root was removed must go to the temp directory, got %q", v)
	}
}

// servedHome returns a home directory holding the default cache roots, which
// the overlay serves only while they exist.
func servedHome(t *testing.T) string {
	t.Helper()
	home := overlayFixtureDir(t)
	for _, rel := range []string{".cache", "go/pkg", ".npm", ".cargo"} {
		if err := os.MkdirAll(filepath.Join(home, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// A cache root holding a persistent write root is not overlaid, so a Go cache
// anywhere in it (inside the write root, or elsewhere in that cache) is not
// served and goes to the temp directory. A persistent write root inside a Go
// cache directory (a writable $HOME/go/pkg/sumdb) keeps $HOME/go/pkg from being
// overlaid, so GOPATH and the module cache under it go to the temp directory.
func TestEnvFloorRedirectsGoCachesInCachesHoldingAWritableRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		writable string
		env      func(home string) []string
		wantVars []string
	}{
		{
			name:     "GOCACHE inside a writable root redirects",
			writable: filepath.Join(".cache", "library"),
			env: func(home string) []string {
				return []string{"HOME=" + home, "GOENV=off", "GOCACHE=" + filepath.Join(home, ".cache", "library", "go-build")}
			},
			wantVars: []string{"GOCACHE"},
		},
		{
			name:     "GOCACHE elsewhere in a cache holding a writable root redirects",
			writable: filepath.Join(".cache", "library"),
			env: func(home string) []string {
				return []string{"HOME=" + home, "GOENV=off", "GOCACHE=" + filepath.Join(home, ".cache", "go-build")}
			},
			wantVars: []string{"GOCACHE"},
		},
		{
			name:     "GOPATH and GOMODCACHE in a cache holding a writable root redirect",
			writable: filepath.Join("go", "pkg", "sumdb"),
			env: func(home string) []string {
				return []string{"HOME=" + home, "GOENV=off"}
			},
			wantVars: []string{"GOPATH", "GOMODCACHE"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := servedHome(t)
			writable := filepath.Join(home, tc.writable)
			if err := os.MkdirAll(writable, 0o755); err != nil {
				t.Fatal(err)
			}
			facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
			rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{writable}}, facts, materializeWorkspace(t, MainCheckout))
			if err != nil {
				t.Fatal(err)
			}
			out := ApplyEnvFloor(tc.env(home), rp, SessionDirs{Scratch: "/session-scratch", Tmp: floorSessionTmp}, rp.SessionDir)
			for _, name := range tc.wantVars {
				if v, ok := envValue(out, name); !ok || !strings.HasPrefix(v, floorSessionTmp+"/") {
					t.Errorf("a %s in a cache holding a writable root must go to the temp directory, got %q", name, v)
				}
			}
		})
	}
}

// A Go cache whose root's symlinked parent was retargeted into the worktree
// after resolution is no longer served (bwrap skips its overlay), so the floor
// sends it to the temp directory at that spawn.
func TestEnvFloorRedirectsACacheRootRetargetedIntoTheWorktree(t *testing.T) {
	base := overlayFixtureDir(t)
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	gocache := filepath.Join(link, "cache")
	facts := HostFacts{OS: "linux", Home: servedHome(t), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoCache: gocache}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/evener-session-xyz"
	env := []string{"HOME=" + facts.Home, "GOENV=off", "GOCACHE=" + gocache}
	if _, ok := envValue(ApplyEnvFloor(env, rp, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, rp.SessionDir), "GOCACHE"); !ok {
		t.Fatal("GOCACHE missing")
	}
	if v, _ := envValue(ApplyEnvFloor(env, rp, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, rp.SessionDir), "GOCACHE"); strings.HasPrefix(v, tmp+"/") {
		t.Fatalf("fixture: the cache must be served at first, got %q", v)
	}
	if err := os.MkdirAll(filepath.Join(cwd, "sub", "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(cwd, "sub"), link); err != nil {
		t.Fatal(err)
	}
	if v, _ := envValue(ApplyEnvFloor(env, rp, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, rp.SessionDir), "GOCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("a cache retargeted into the worktree must go to the temp directory, got %q", v)
	}
}

// A Go cache spelled through a different path to the same storage as an
// overlaid root (GOMODCACHE=/ssd/go/pkg/mod with $HOME/go linked to /ssd/go)
// is served by that overlay and left alone.
func TestEnvFloorServesACacheSpelledThroughAnAlias(t *testing.T) {
	home := servedHome(t)
	ssd := filepath.Join(overlayFixtureDir(t), "go")
	if err := os.MkdirAll(filepath.Join(ssd, "pkg", "mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, "go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ssd, filepath.Join(home, "go")); err != nil {
		t.Fatal(err)
	}
	modcache := filepath.Join(ssd, "pkg", "mod")
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/evener-session-xyz"
	out := ApplyEnvFloor([]string{"HOME=" + home, "GOENV=off", "GOMODCACHE=" + modcache}, rp, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, rp.SessionDir)
	if v, _ := envValue(out, "GOMODCACHE"); v != modcache {
		t.Errorf("a GOMODCACHE the overlay serves under another spelling must be left alone, got %q", v)
	}
}

// An explicit empty GOMODCACHE is unset to go, so it is pinned to the served
// module cache like an absent one when GOPATH moves to the temp directory: here a
// writable $HOME/go/pkg/sumdb keeps $HOME/go/pkg from being overlaid, while
// the module cache inside it, configured on the host as its own cache root,
// shares no storage with that write root and is still served.
func TestEnvFloorPinsAnEmptyGoModCacheWhenGoPathMoves(t *testing.T) {
	home := servedHome(t)
	sumdb := filepath.Join(home, "go", "pkg", "sumdb")
	modcache := filepath.Join(home, "go", "pkg", "mod")
	for _, d := range []string{sumdb, modcache} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoModCache: modcache}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{sumdb}}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	out := ApplyEnvFloor([]string{"HOME=" + home, "GOENV=off", "GOMODCACHE="}, rp, SessionDirs{Scratch: "/session-scratch", Tmp: "/tmp/evener-session-xyz"}, rp.SessionDir)
	if v, _ := envValue(out, "GOPATH"); !strings.HasPrefix(v, "/tmp/evener-session-xyz/") {
		t.Fatalf("fixture: GOPATH must move to the temp directory, got %q", v)
	}
	vals := []string{}
	for _, kv := range out {
		if v, ok := strings.CutPrefix(kv, "GOMODCACHE="); ok {
			vals = append(vals, v)
		}
	}
	if len(vals) != 1 || vals[0] != modcache {
		t.Errorf("an empty GOMODCACHE must be replaced by the served module cache, got %v", vals)
	}
}

// A cache root reached through a link under bwrap's private /tmp is not
// overlaid, so a spawn's GOCACHE naming the storage behind that link is not
// served and goes to the temp directory.
func TestEnvFloorRedirectsACacheBehindALinkInTmp(t *testing.T) {
	home := servedHome(t)
	store := overlayFixtureDir(t)
	if err := os.MkdirAll(filepath.Join(store, "go-build"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir, err := os.MkdirTemp("/tmp", "evener-cache-link-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(linkDir) })
	link := filepath.Join(linkDir, "cache")
	if err := os.Symlink(store, link); err != nil {
		t.Fatal(err)
	}
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, XDGCacheHome: link}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/evener-session-xyz"
	out := ApplyEnvFloor([]string{"HOME=" + home, "GOENV=off", "GOCACHE=" + filepath.Join(store, "go-build")}, rp, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, rp.SessionDir)
	if v, _ := envValue(out, "GOCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("a GOCACHE behind a /tmp link root must go to the temp directory, got %q", v)
	}
}

// Settings the spawn's environment gives explicitly override its go env file,
// so they are known even when a go env file exists: served ones are left
// alone, and only the settings left to the file are unknown.
func TestEnvFloorKnowsExplicitGoSettingsDespiteAGoEnvFile(t *testing.T) {
	home := servedHome(t)
	envFile := filepath.Join(home, ".config", "go", "env")
	if err := os.MkdirAll(filepath.Dir(envFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte("GOPROXY=direct\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoEnvFile: envFile}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	tmp := "/tmp/evener-session-xyz"
	explicit := map[string]string{
		"GOCACHE":    filepath.Join(home, ".cache", "go-build"),
		"GOMODCACHE": filepath.Join(home, "go", "pkg", "mod"),
		"GOPATH":     filepath.Join(home, "go"),
	}
	env := []string{"HOME=" + home}
	for name, v := range explicit {
		env = append(env, name+"="+v)
	}
	out := ApplyEnvFloor(env, rp, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, rp.SessionDir)
	for name, want := range explicit {
		if v, _ := envValue(out, name); v != want {
			t.Errorf("an explicit, served %s must be left alone despite a go env file, got %q", name, v)
		}
	}
	// A go env file the floor cannot judge (here another file than the
	// probe's) leaves unknown only what the environment does not set.
	other := filepath.Join(overlayFixtureDir(t), "other.env")
	if err := os.WriteFile(other, []byte("GOPROXY=direct\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = ApplyEnvFloor([]string{"HOME=" + home, "GOENV=" + other, "GOCACHE=" + explicit["GOCACHE"]}, rp, SessionDirs{Scratch: "/session-scratch", Tmp: tmp}, rp.SessionDir)
	if v, _ := envValue(out, "GOCACHE"); v != explicit["GOCACHE"] {
		t.Errorf("an explicit GOCACHE must stay known, got %q", v)
	}
	if v, _ := envValue(out, "GOMODCACHE"); !strings.HasPrefix(v, tmp+"/") {
		t.Errorf("a GOMODCACHE left to an unjudged go env file is unknown and must go to the temp directory, got %q", v)
	}
}

// goEnvLeakFixture builds, outside /tmp (bwrap's private mount would hide it
// on its own), a masked directory holding a go env file whose GOPATH must
// never reach a spawn, an ordinary one, and a go env file path in the
// workspace for a test to link at either.
func goEnvLeakFixture(t *testing.T) (secret, plain, envFile string, policyFor func(masked string) ResolvedPolicy) {
	t.Helper()
	base := overlayFixtureDir(t)
	for name, body := range map[string]string{"secret/go.env": "GOPATH=/leaked/value\n", "plain/go.env": "GOPATH=/plain/value\n"} {
		p := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	envFile = filepath.Join(base, "work", "go.env")
	if err := os.MkdirAll(filepath.Dir(envFile), 0o755); err != nil {
		t.Fatal(err)
	}
	policyFor = func(masked string) ResolvedPolicy {
		return ResolvedPolicy{Mode: ModeWorkspaceWrite, CacheStrategy: CacheSessionPrivate, MaskedPaths: []string{masked}, Spawned: AccessScope{Read: ReadAnywhere}, resolveHost: HostFacts{OS: "linux", Home: "/fixture-home/u", GoEnvFile: envFile}}
	}
	return filepath.Join(base, "secret", "go.env"), filepath.Join(base, "plain", "go.env"), envFile, policyFor
}

func flooredGoPath(policy ResolvedPolicy, envFile string) string {
	v, _ := envValue(ApplyEnvFloor([]string{"HOME=/fixture-home/u", "GOENV=" + envFile}, policy, SessionDirs{Scratch: "/session-scratch", Tmp: "/tmp/evener-session-xyz"}, policy.SessionDir), "GOPATH")
	return v
}

// The floor reads the go env file outside the sandbox, so it never follows one
// the session retargeted at a masked file, by its final target or through a
// masked directory on the way: that file's settings would reach the spawn's
// environment. An ordinary file's GOPATH still follows the scratch.
func TestEnvFloorNeverReadsAGoEnvFileLinkedIntoAMask(t *testing.T) {
	secret, plain, envFile, policyFor := goEnvLeakFixture(t)
	secretDir := filepath.Dir(secret)
	if err := os.Symlink(plain, envFile); err != nil {
		t.Fatal(err)
	}
	if v := flooredGoPath(policyFor(secretDir), envFile); !strings.Contains(v, "/plain/value") {
		t.Fatalf("fixture: an ordinary go env file's GOPATH must follow the scratch, got %q", v)
	}
	if err := os.Remove(envFile); err != nil {
		t.Fatal(err)
	}
	// Through the masked directory and back out with "..".
	// filepath.Join would clean the ".." away, so the target is spelled raw.
	if err := os.Symlink(secretDir+"/../plain/go.env", envFile); err != nil {
		t.Fatal(err)
	}
	if v := flooredGoPath(policyFor(secretDir), envFile); strings.Contains(v, "/plain/value") {
		t.Errorf("a go env file reached through a masked directory must not be read, got GOPATH=%q", v)
	}
	if err := os.Remove(envFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, envFile); err != nil {
		t.Fatal(err)
	}
	for _, masked := range []string{secretDir, envFile} {
		if v := flooredGoPath(policyFor(masked), envFile); strings.Contains(v, "/leaked/value") {
			t.Errorf("mask %s: a masked go env file's settings must not reach the spawn, got GOPATH=%q", masked, v)
		}
	}
}

// The judgement holds for the file actually opened: a link swapped to a masked
// file between the check and the open (a sandboxed background process racing
// the floor) is caught on the opened descriptor.
func TestEnvFloorJudgesTheGoEnvFileItOpened(t *testing.T) {
	secret, plain, envFile, policyFor := goEnvLeakFixture(t)
	if err := os.Symlink(plain, envFile); err != nil {
		t.Fatal(err)
	}
	beforeGoEnvFileOpen = func(string) {
		_ = os.Remove(envFile)
		_ = os.Symlink(secret, envFile)
	}
	t.Cleanup(func() { beforeGoEnvFileOpen = func(string) {} })
	if v := flooredGoPath(policyFor(filepath.Dir(secret)), envFile); strings.Contains(v, "/leaked/value") {
		t.Errorf("a go env file swapped to a masked target before the open must not be read, got GOPATH=%q", v)
	}
}

// A relative GOENV resolves against the spawn's own directory, which the floor
// does not know, so the floor never reads it from its own: a file there with
// the same relative name must not lend the spawn its GOPATH.
func TestEnvFloorNeverReadsARelativeGoEnvFileFromItsOwnDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.env"), []byte("GOPATH=/unrelated/value\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	policy := ResolvedPolicy{Mode: ModeWorkspaceWrite, CacheStrategy: CacheSessionPrivate, Spawned: AccessScope{Read: ReadAnywhere}, resolveHost: HostFacts{OS: "linux", Home: "/fixture-home/u", GoEnvFile: "go.env"}}
	if v := flooredGoPath(policy, "go.env"); strings.Contains(v, "/unrelated/value") {
		t.Errorf("a relative go env file must not be read from the floor's own directory, got GOPATH=%q", v)
	}
}

// TMPDIR names temp and EVENER_SCRATCH_DIR names scratch, and redirected tool
// caches live under temp, so they go when temp does.
func TestEnvFloorSeparatesScratchAndTemp(t *testing.T) {
	policy := ResolvedPolicy{Mode: ModeWorkspaceWrite, CacheStrategy: CacheSessionPrivate}
	env := envVars(ApplyEnvFloor(nil, policy, SessionDirs{Scratch: "/s", Tmp: "/t"}, "/w"))
	for name, want := range map[string]string{
		"EVENER_SCRATCH_DIR": "/s",
		"TMPDIR":             "/t",
		"GOCACHE":            "/t/.evener-cache/gocache",
		"GOMODCACHE":         "/t/.evener-cache/gomodcache",
		"npm_config_cache":   "/t/.evener-cache/npm",
		"CARGO_HOME":         "/t/.evener-cache/cargo",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
}

// Git's cleanup edits the worktree registry, which a read-only one refuses, so a
// command that has one runs with those steps off. The settings follow whatever
// entries its environment already has.
func TestEnvFloorTurnsRegistryCleanupOffWithAReadOnlyRegistry(t *testing.T) {
	t.Parallel()
	cleanupOff := func(t *testing.T, rp ResolvedPolicy, env ...string) (entries []string, off bool) {
		t.Helper()
		vars := envVars(ApplyEnvFloor(env, rp, SessionDirs{}, ""))
		n, _ := strconv.Atoi(vars["GIT_CONFIG_COUNT"])
		for i := range n {
			entries = append(entries, vars[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)]+"="+vars[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)])
		}
		off = true
		for _, key := range []string{"gc.reflogExpire", "gc.reflogExpireUnreachable", "gc.worktreePruneExpire"} {
			off = off && slices.Contains(entries, key+"=never")
		}
		return entries, off
	}
	hub, _ := materializeWorktreeHub(t, 1)
	resolve := func(t *testing.T, mode Mode, facts HostFacts, extra ...string) ResolvedPolicy {
		t.Helper()
		rp, err := Resolve(SandboxPolicy{Mode: mode, ExtraWritableRoots: extra}, facts, hub)
		if err != nil {
			t.Fatal(err)
		}
		return rp
	}
	writable := resolve(t, ModeWorkspaceWrite, bwrapFacts(t.TempDir()))
	control, err := writable.ControlPolicy(hub)
	if err != nil {
		t.Fatal(err)
	}

	if entries, off := cleanupOff(t, writable); !off || len(entries) != 3 {
		t.Errorf("entries = %v, want registry cleanup off", entries)
	}
	own := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=me", "GIT_CONFIG_PARAMETERS='a.b'='c'"}
	floored := ApplyEnvFloor(own, writable, SessionDirs{}, "")
	countEntries := 0
	for _, kv := range floored {
		if strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") {
			countEntries++
		}
	}
	if countEntries != 1 {
		t.Errorf("GIT_CONFIG_COUNT appears %d times in %v, want 1", countEntries, floored)
	}
	if entries, off := cleanupOff(t, writable, own...); !off || len(entries) != 4 || entries[0] != "user.name=me" {
		t.Errorf("entries = %v, want the caller's first and registry cleanup off", entries)
	}
	if got := envVars(ApplyEnvFloor(own, writable, SessionDirs{}, ""))["GIT_CONFIG_PARAMETERS"]; got != "'a.b'='c'" {
		t.Errorf("GIT_CONFIG_PARAMETERS = %q", got)
	}
	for _, bad := range []string{"x", "-1"} {
		if got := envVars(ApplyEnvFloor([]string{"GIT_CONFIG_COUNT=" + bad}, writable, SessionDirs{}, ""))["GIT_CONFIG_COUNT"]; got != bad {
			t.Errorf("a count git refuses became %q, want %q kept", got, bad)
		}
	}
	for name, rp := range map[string]ResolvedPolicy{
		"control policy":          *control,
		"read-only mode":          resolve(t, ModeReadOnly, bwrapFacts(t.TempDir())),
		"registry the user chose": resolve(t, ModeWorkspaceWrite, bwrapFacts(t.TempDir()), filepath.Join(hub, ".git", "worktrees")),
		"seatbelt":                resolve(t, ModeWorkspaceWrite, seatbeltHost()),
		"no sandbox":              {},
	} {
		if entries, _ := cleanupOff(t, rp); len(entries) != 0 {
			t.Errorf("%s: entries = %v, want none", name, entries)
		}
	}
}

// Restricted mode presents the Go toolchain it admits at its real path alone,
// and only the launcher a link on PATH names. An exported GOROOT that reaches
// that toolchain through a link would send go looking for its tools where the
// sandbox has nothing, so the spawn is told the real path instead.
func TestEnvFloorPointsAnExportedGOROOTAtTheAdmittedToolchain(t *testing.T) {
	home := t.TempDir()
	toolchain := filepath.Join(home, "sdk", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "go-current")
	if err := os.Symlink(toolchain, link); err != nil {
		t.Fatal(err)
	}
	restricted := ResolvedPolicy{Mode: ModeRestricted, resolveHost: HostFacts{OS: "linux", Home: home, GoRoot: toolchain}}

	out := ApplyEnvFloor([]string{"GOROOT=" + link, "PATH=/usr/bin:/bin"}, restricted, SessionDirs{}, "")
	if v, ok := envValue(out, "GOROOT"); !ok || v != toolchain {
		t.Errorf("an exported GOROOT reaching the admitted toolchain through a link must name the toolchain itself, got %q in %v", v, out)
	}

	// A GOROOT naming another tree is the user's own choice and stays as given.
	other := filepath.Join(home, "elsewhere", "go")
	out = ApplyEnvFloor([]string{"GOROOT=" + other, "PATH=/usr/bin:/bin"}, restricted, SessionDirs{}, "")
	if v, ok := envValue(out, "GOROOT"); !ok || v != other {
		t.Errorf("an exported GOROOT naming another toolchain must stay as given, got %q in %v", v, out)
	}

	// Wherever a spawn may read the host's own link, GOROOT through it works
	// and is left alone.
	elsewhere := ResolvedPolicy{Mode: ModeWorkspaceWrite, resolveHost: restricted.resolveHost}
	out = ApplyEnvFloor([]string{"GOROOT=" + link}, elsewhere, SessionDirs{}, "")
	if v, ok := envValue(out, "GOROOT"); !ok || v != link {
		t.Errorf("outside restricted mode an exported GOROOT must stay as given, got %q in %v", v, out)
	}
}

// TestConfineKeepsTheCommandEnvironmentOffTheLauncher: the environment a caller
// gives a confined command is the CONFINED child's, never the launcher's. bwrap
// and sandbox-exec are dynamically linked and read loader variables from their
// own environment before any namespace or Seatbelt policy exists, so the
// launcher runs with a fixed minimal environment and every assignment rides the
// private child-env fd to the far side of the confinement.
func TestConfineKeepsTheCommandEnvironmentOffTheLauncher(t *testing.T) {
	const preload = "/work/repo/evil.so"
	childEnv := []string{
		"LD_PRELOAD=" + preload,
		"DYLD_INSERT_LIBRARIES=" + preload,
		"PATH=/opt/tools/bin:/usr/bin:/bin",
		"HOME=/Users/someone",
	}
	assertLauncherEnv := func(t *testing.T, cmd *exec.Cmd) {
		t.Helper()
		if !slices.Equal(cmd.Env, launcherEnv) {
			t.Errorf("launcher environment = %v, want the fixed launcher environment %v", cmd.Env, launcherEnv)
		}
		assertNoArgvValue(t, cmd.Args, preload)
	}
	assertDelivered := func(t *testing.T, set map[string]string, unset []string) {
		t.Helper()
		for _, kv := range childEnv {
			name, value, _ := strings.Cut(kv, "=")
			if set[name] != value {
				t.Errorf("confined child gets %s=%q, want %q", name, set[name], value)
			}
		}
		if len(unset) != 0 {
			t.Errorf("confined child loses %v, want nothing unset: every launcher name is reassigned", unset)
		}
	}

	t.Run("bwrap", func(t *testing.T) {
		for _, trusted := range []bool{false, true} {
			rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, false)
			w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
			if err != nil {
				t.Fatalf("NewWrapper: %v", err)
			}
			cmd := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
			cmd.Env = slices.Clone(childEnv)
			confine := w.Confine
			if trusted {
				confine = w.ConfineTrustedInfra
			}
			if err := confine(cmd, cwd); err != nil {
				t.Fatalf("confine (trusted infra %v): %v", trusted, err)
			}
			assertLauncherEnv(t, cmd)
			set, unset := bwrapChildEnv(t, cmd)
			assertDelivered(t, set, unset)
		}
	})

	t.Run("seatbelt", func(t *testing.T) {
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
		cmd := exec.Command("/usr/bin/env") //nolint:noctx // test-only cmd, never run
		cmd.Env = slices.Clone(childEnv)
		if err := w.Confine(cmd, cwd); err != nil {
			t.Fatalf("Confine: %v", err)
		}
		assertLauncherEnv(t, cmd)
		set, unset := seatbeltChildEnv(t, cmd, 0)
		assertDelivered(t, set, unset)
	})
}

// TestConfineNilWrapperKeepsTheCommandEnvironment: an unconfined spawn has no
// launcher, so its environment is already the child's and stays as given.
func TestConfineNilWrapperKeepsTheCommandEnvironment(t *testing.T) {
	var w *Wrapper
	cmd := exec.Command("/bin/echo", "hi") //nolint:noctx // test-only cmd, never run
	cmd.Env = []string{"KEEP=1"}
	if err := w.Confine(cmd, "/somewhere"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if !slices.Equal(cmd.Env, []string{"KEEP=1"}) || cmd.ExtraFiles != nil {
		t.Errorf("nil wrapper changed the command: env=%v extraFiles=%v", cmd.Env, cmd.ExtraFiles)
	}
}

func TestIsSecretEnvName(t *testing.T) {
	secret := []string{
		"OPENAI_API_KEY", "openai_api_key", "ANTHROPIC_API_KEY", "OPENAI_API_KEYS", "API_KEY2",
		"AWS_SECRET_ACCESS_KEY", "MY_SECRET", "CLIENT_SECRET", "DB_PASSWORD", "PGPASSWORD",
		"AWS_CREDENTIAL_FILE", "GOOGLE_APPLICATION_CREDENTIALS",
		"GITHUB_TOKEN", "GH_TOKEN2", "NGROK_AUTHTOKEN", "npm_config_//registry.npmjs.org/:_authToken",
		"TOKENIZER_TOKEN",
	}
	for _, name := range secret {
		if !IsSecretEnvName(name) {
			t.Errorf("IsSecretEnvName(%q) = false, want true", name)
		}
	}
	safe := []string{"PATH", "HOME", "TERM", "LANG", "GOCACHE", "TMPDIR", "EDITOR"}
	for _, name := range safe {
		if IsSecretEnvName(name) {
			t.Errorf("IsSecretEnvName(%q) = true, want false", name)
		}
	}
}

// TestScrubSecretEnvKeepsWhatRealToolsNeed: a developer's ordinary shell
// environment survives the scrub whole, including variables a project's own
// commands read (DB_PASS, AZURE_STORAGE_KEY), TOKENIZERS_PARALLELISM, git's
// GIT_CONFIG_COUNT/KEY_n/VALUE_n config triple (git refuses to run when a key is
// missing), and the ssh-agent handle and askpass helpers that git needs outside
// the sandbox.
func TestScrubSecretEnvKeepsWhatRealToolsNeed(t *testing.T) {
	env := []string{
		"PATH=/opt/homebrew/bin:/usr/bin:/bin", "MANPATH=/usr/share/man", "INFOPATH=/usr/share/info",
		"PKG_CONFIG_PATH=/usr/lib/pkgconfig", "LD_LIBRARY_PATH=/opt/lib", "DYLD_FALLBACK_LIBRARY_PATH=/opt/lib",
		"HOME=/Users/dev", "USER=dev", "LOGNAME=dev", "SHELL=/bin/zsh", "PWD=/Users/dev/src", "OLDPWD=/Users/dev",
		"TERM=xterm-256color", "COLORTERM=truecolor", "TERM_PROGRAM=iTerm.app", "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8",
		"TMPDIR=/var/folders/xy/T/", "EDITOR=vim", "PAGER=less", "DISPLAY=:0", "XDG_CONFIG_HOME=/Users/dev/.config",
		"GOPATH=/Users/dev/go", "GOROOT=/usr/local/go", "GOPRIVATE=example.com/*", "GOFLAGS=-mod=mod",
		"GOMODCACHE=/Users/dev/go/pkg/mod", "CARGO_HOME=/Users/dev/.cargo", "RUSTUP_HOME=/Users/dev/.rustup",
		"NVM_DIR=/Users/dev/.nvm", "PYENV_ROOT=/Users/dev/.pyenv", "VIRTUAL_ENV=/Users/dev/src/.venv",
		"JAVA_HOME=/opt/jdk", "HOMEBREW_PREFIX=/opt/homebrew", "SSH_AUTH_SOCK=/tmp/agent.sock", "SSH_AGENT_PID=42",
		"GPG_TTY=/dev/ttys001", "GIT_ASKPASS=/usr/libexec/git-askpass", "SSH_ASKPASS=/usr/bin/ssh-askpass",
		"TOKENIZERS_PARALLELISM=false", "KEYCHAIN_PATH=/Users/dev/Library/Keychains", "KEYTIMEOUT=1",
		"MONKEY=banana", "XKB_DEFAULT_KEYMAP=us",
		"DB_PASS=dev", "DB_PASSWD=dev", "AZURE_STORAGE_KEY=dev", "SSH_PRIVATE_KEY=dev", "GITHUB_PAT=dev",
		"AWS_ACCESS_KEY_ID=dev", "SIGNING_KEYS=dev", "WATSONX_AI_APIKEY=dev",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*",
		"GIT_CONFIG_KEY_1=core.quotepath", "GIT_CONFIG_VALUE_1=false", "SECURITYSESSIONID=186a6", "__CF_USER_TEXT_ENCODING=0x1F5:0x0:0x0",
	}
	if got := ScrubSecretEnv(env); !slices.Equal(got, env) {
		t.Errorf("ScrubSecretEnv dropped %v from an ordinary developer environment", droppedEntries(env, got))
	}
}

// droppedEntries lists the entries of in that out no longer carries.
func droppedEntries(in, out []string) []string {
	var dropped []string
	for _, kv := range in {
		if !slices.Contains(out, kv) {
			dropped = append(dropped, kv)
		}
	}
	return dropped
}

func TestScrubSecretEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"OPENAI_API_KEY=sk-leak",
		"HOME=/fixture-home/u",
		"MY_SECRET=nope",
		"MALFORMED_NO_EQUALS",
	}
	got := ScrubSecretEnv(in)
	want := []string{"PATH=/usr/bin", "HOME=/fixture-home/u", "MALFORMED_NO_EQUALS"}
	if !slices.Equal(got, want) {
		t.Errorf("ScrubSecretEnv(%v) = %v, want %v", in, got, want)
	}
	// The input slice must not be mutated.
	if len(in) != 5 || in[1] != "OPENAI_API_KEY=sk-leak" {
		t.Errorf("ScrubSecretEnv mutated its input: %v", in)
	}
}

// goPathProbeSystem answers the calls goEnvValue makes: an environment, the
// user config directory and the files under it.
type goPathProbeSystem struct {
	stubProbeSystem
	configDir string
	files     map[string]string
}

func (s goPathProbeSystem) userConfigDir() (string, error) {
	if s.configDir == "" {
		return "", errors.New("no config dir")
	}
	return s.configDir, nil
}

func (s goPathProbeSystem) readFile(path string) ([]byte, error) {
	if data, ok := s.files[path]; ok {
		return []byte(data), nil
	}
	return nil, fs.ErrNotExist
}

// A Go setting made with `go env -w` lives in the user's go env file, not the
// environment, and the sandbox must find it the way the go command does: the
// environment first, then the env file ($GOENV, or <user config dir>/go/env;
// GOENV=off disables it). An unset value stays empty, leaving Go's default to
// goPathEntries.
func TestGoEnvValueFollowsTheGoCommandsPrecedence(t *testing.T) {
	t.Parallel()
	const config = "/fixture-home/u/.config"
	defaultFile := filepath.Join(config, "go", "env")
	for _, tc := range []struct {
		name  string
		env   map[string]string
		files map[string]string
		want  string
	}{
		{"environment wins", map[string]string{"GOPATH": "/from/env"}, map[string]string{defaultFile: "GOPATH=/from/file\n"}, "/from/env"},
		{"go env -w file", nil, map[string]string{defaultFile: "GOPROXY=direct\nGOPATH=/from/file\n"}, "/from/file"},
		{"later line wins", nil, map[string]string{defaultFile: "GOPATH=/first\nGOPATH=/second"}, "/second"},
		{"GOENV names the file", map[string]string{"GOENV": "/elsewhere/env"}, map[string]string{"/elsewhere/env": "GOPATH=/from/goenv\n", defaultFile: "GOPATH=/from/file\n"}, "/from/goenv"},
		{"GOENV=off", map[string]string{"GOENV": "off"}, map[string]string{defaultFile: "GOPATH=/from/file\n"}, ""},
		{"unset", nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// env is promoted from stubProbeSystem; Go 1.27 (go.mod) allows a
			// promoted field in a composite literal, and modernize's embedlit asks
			// for this form.
			system := goPathProbeSystem{env: tc.env, configDir: config, files: tc.files}
			if got := goEnvValue(system, "GOPATH"); got != tc.want {
				t.Errorf("goEnvValue(GOPATH) = %q, want %q", got, tc.want)
			}
		})
	}
}

// goPathEntries holds Go's GOPATH rule in one place: the absolute entries of the
// configured value (the go command refuses relative ones), else $HOME/go.
func TestGoPathEntriesApplyGosDefault(t *testing.T) {
	t.Parallel()
	sep := string(filepath.ListSeparator)
	for _, tc := range []struct {
		name string
		host HostFacts
		want []string
	}{
		{"configured", HostFacts{Home: "/fixture-home/u", GoPath: "/a" + sep + "relative" + sep + "/b"}, []string{"/a", "/b"}},
		{"default", HostFacts{Home: "/fixture-home/u"}, []string{"/fixture-home/u/go"}},
		{"only relative", HostFacts{Home: "/fixture-home/u", GoPath: "relative"}, []string{"/fixture-home/u/go"}},
		{"no home", HostFacts{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := goPathEntries(tc.host); !slices.Equal(got, tc.want) {
				t.Errorf("goPathEntries = %q, want %q", got, tc.want)
			}
		})
	}
}

// The probe records the go env file's own GOPATH/GOMODCACHE/GOCACHE lines apart
// from the host process's environment, which a spawned child may not share.
func TestProbeRecordsTheGoEnvFileSettingsApartFromTheEnvironment(t *testing.T) {
	t.Parallel()
	const config = "/fixture-home/u/.config"
	system := goPathProbeSystem{
		env:       map[string]string{"GOMODCACHE": "/from/env"},
		configDir: config,
		files:     map[string]string{filepath.Join(config, "go", "env"): "GOMODCACHE=/from/file\nGOPROXY=direct\n"},
	}
	if got := goEnvFileSettings(system); got["GOMODCACHE"] != "/from/file" || len(got) != 1 {
		t.Errorf("goEnvFileSettings = %v, want only GOMODCACHE=/from/file", got)
	}
	if got := goEnvValue(system, "GOMODCACHE"); got != "/from/env" {
		t.Errorf("goEnvValue(GOMODCACHE) = %q, want the environment's /from/env", got)
	}
}

// The developer-toolchain bin directory on PATH is what keeps a sandboxed `git`
// off the /usr/bin xcrun shim. The shim memoizes its tool lookup in a cache file
// under the per-user temp directory that confstr(_CS_DARWIN_USER_TEMP_DIR)
// reports — a shared, multi-tenant location no mode makes writable — and when
// that write fails it re-runs `xcodebuild -find git` on EVERY invocation,
// printing two denial lines and costing seconds. Naming the real binary's
// directory skips the shim entirely; it grants nothing, because the directory is
// already inside the read grant the toolchain ruling established.

// developerBinHost builds darwin facts whose active toolchain is a real
// directory tree with a usr/bin inside it, plus the granted root that contains
// it — the shape RealProber produces on a Mac with Xcode installed.
func developerBinHost(t *testing.T) (host HostFacts, root, binDir string) {
	t.Helper()
	root = filepath.Join(t.TempDir(), "Xcode.app")
	binDir = filepath.Join(root, "Contents", "Developer", "usr", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", binDir, err)
	}
	host = darwinHostWithDeveloperTools(root)
	host.DeveloperToolBinDir = binDir
	return host, root, binDir
}

func TestResolveNamesTheToolchainBinDir(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	host, _, binDir := developerBinHost(t)

	for _, mode := range []Mode{ModeRestricted, ModeWorkspaceWrite, ModeReadOnly} {
		rp, err := Resolve(SandboxPolicy{Mode: mode}, host, cwd)
		if err != nil {
			t.Fatalf("Resolve(%v): %v", mode, err)
		}
		if rp.ToolchainBinDir != binDir {
			t.Errorf("%v: ToolchainBinDir = %q, want %q", mode, rp.ToolchainBinDir, binDir)
		}
	}

	rp, err := Resolve(SandboxPolicy{Mode: ModeOff}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(off): %v", err)
	}
	if rp.ToolchainBinDir != "" {
		t.Errorf("off must name no toolchain bin dir, got %q", rp.ToolchainBinDir)
	}
}

// TestResolveRefusesAnUnreadableToolchainBinDir is the fail-closed half: putting
// a directory on PATH that the spawned layer cannot READ would make `git` fail
// to exec — strictly worse than the noise this removes. So the bin directory is
// named only when it really sits inside a granted spawned read root.
func TestResolveRefusesAnUnreadableToolchainBinDir(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	host, _, binDir := developerBinHost(t)
	// A toolchain root the guard refuses (here: none granted at all) leaves the
	// bin dir outside every spawned read root under restricted mode.
	host.DeveloperToolRoots = nil

	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if isUnderAnyRoot(binDir, rp.Spawned.ReadRoots) {
		t.Fatalf("test setup: bin dir must not be readable for this case, roots %v", rp.Spawned.ReadRoots)
	}
	if rp.ToolchainBinDir != "" {
		t.Errorf("an unreadable toolchain bin dir must not go on PATH, got %q", rp.ToolchainBinDir)
	}
}

// TestResolveRefusesASharedToolchainBinDir keeps the untrusted-input property:
// `xcode-select -p` honours $DEVELOPER_DIR, so a bin dir derived from it passes
// the SAME RootGuard as the read grant. A value naming the home directory or a
// shared temp tree is refused outright rather than prepended to PATH.
func TestResolveRefusesASharedToolchainBinDir(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	home := filepath.Dir(cwd)
	for _, shared := range []string{home, filepath.Dir(home), "/", os.TempDir(), "relative/not/abs"} {
		host := darwinHostWithDeveloperTools("/Applications/Xcode.app")
		host.Home = home
		host.DeveloperToolBinDir = shared
		rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, host, cwd)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if rp.ToolchainBinDir != "" {
			t.Errorf("shared toolchain bin dir %q must be refused, got %q", shared, rp.ToolchainBinDir)
		}
	}
}

// TestResolveRefusesAMaskedToolchainBinDir: a masked toolchain is unreadable in
// every mode, so naming it on PATH would break exec rather than speed it up.
func TestResolveRefusesAMaskedToolchainBinDir(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	host, root, _ := developerBinHost(t)

	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, DenylistAdd: []string{root}}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rp.ToolchainBinDir != "" {
		t.Errorf("a masked toolchain bin dir must not go on PATH, got %q", rp.ToolchainBinDir)
	}
}

func TestEnvFloorToolchainPath(t *testing.T) {
	t.Parallel()
	const bin = "/Applications/Xcode.app/Contents/Developer/usr/bin"
	withBin := ResolvedPolicy{Mode: ModeRestricted, ToolchainBinDir: bin}
	noBin := ResolvedPolicy{Mode: ModeRestricted}
	for _, tc := range []struct {
		name    string
		policy  ResolvedPolicy
		in      []string
		want    string
		present bool
	}{
		{"ahead of system dirs", withBin, []string{"PATH=/opt/homebrew/bin:/usr/bin:/bin"}, "/opt/homebrew/bin:" + bin + ":/usr/bin:/bin", true},
		{"keeps user precedence without system dir", withBin, []string{"PATH=/fixture-home/u/bin:/opt/homebrew/bin"}, "/fixture-home/u/bin:/opt/homebrew/bin:" + bin, true},
		{"untouched without toolchain", noBin, []string{"PATH=/usr/bin:/bin"}, "/usr/bin:/bin", true},
		{"does not invent PATH", withBin, []string{"HOME=/fixture-home/u"}, "", false},
		{"already present", withBin, []string{"PATH=" + bin + ":/usr/bin"}, bin + ":/usr/bin", true},
		{"already present trailing slash", withBin, []string{"PATH=" + bin + "/:/usr/bin"}, bin + "/:/usr/bin", true},
		{"already present after system dir", withBin, []string{"PATH=/usr/bin:" + bin}, "/usr/bin:" + bin, true},
		{"empty PATH stays empty", withBin, []string{"PATH="}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := slices.Clone(tc.in)
			out := ApplyEnvFloor(tc.in, tc.policy, SessionDirs{Scratch: "/session-scratch"}, tc.policy.SessionDir)
			if !slices.Equal(tc.in, before) {
				t.Errorf("ApplyEnvFloor mutated its input: %v", tc.in)
			}
			got, ok := envValue(out, "PATH")
			if ok != tc.present || got != tc.want {
				t.Errorf("PATH = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.present)
			}
		})
	}
}
