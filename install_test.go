package evener_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agentplugin "primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/loopbackguard"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func installedServeAuthHeader(token string) http.Header {
	header := http.Header{}
	if token = strings.TrimSpace(token); token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	return header
}

func shutdownInstalledServe(ctx context.Context, entry rendezvous.Entry) error {
	transport, err := appwire.DialWebSocketWithHeaders(ctx, "ws://"+entry.Address+"/rpc", http.DefaultClient, installedServeAuthHeader(entry.HubToken))
	if err != nil {
		return err
	}
	client := appwire.NewClient(transport)
	defer client.Close()
	client.Start(context.WithoutCancel(ctx))
	if _, err := client.Initialize(ctx, appwire.InitializeParams{
		ClientInfo: appwire.ClientInfo{Name: "install-test-shutdown", Version: "test"},
	}); err != nil {
		return err
	}
	return client.ThreadShutdown(ctx, appwire.ThreadShutdownParams{
		Ref: appwire.Ref{SourceID: "local", ThreadID: entry.SessionID}.String(),
	})
}

// TestNativePreflightRefusesUnreadyInstalls is the native counterpart of
// TestWebPreflightRefusesNpmCiThroughASymlink (buildscripts_test.go): it drives the real
// scripts/native/native-preflight.sh at fixture directories through
// EVENER_NATIVE_DIR and pins what each state produces. The script never
// installs, so no npm runs — every branch is decided by what the fixture
// directory holds.
//
// Refusals are asserted by their actionable content (the directory they name
// and, where the fix is an install, `cd <dir> && npm ci`) rather than by whole
// -message equality, so the wording can change without the assertion going
// stale.
func TestNativePreflightRefusesUnreadyInstalls(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("scripts/native/native-preflight.sh requires a Unix shell")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skipf("sh is not available: %v", err)
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "scripts", "native", "native-preflight.sh")
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("native-preflight.sh: %v", err)
	}

	const fakeExpo = "#!/bin/sh\nexit 0\n"
	const sameLock = "SAME\n"

	// write lays down one fixture file, creating its parent directories.
	write := func(t *testing.T, dir, rel, content string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	setMtime := func(t *testing.T, path string, when time.Time) {
		t.Helper()
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatalf("chtimes %s: %v", path, err)
		}
	}
	symlink := func(t *testing.T, target, link string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(link), err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s -> %s: %v", link, target, err)
		}
	}
	// runShell drives the script under one shell, so the lockfile fixture can be
	// checked under both sh (dash on Linux) and bash without depending on which
	// shell /bin/sh happens to be.
	runShell := func(t *testing.T, shell, nativeDir string) (string, error) {
		t.Helper()
		env := installTestEnv(t, t.TempDir(), map[string]string{"EVENER_NATIVE_DIR": nativeDir})
		out, err := combinedOutputRetryingETXTBSY("", env, shell, script)
		return string(out), err
	}
	run := func(t *testing.T, nativeDir string) (string, error) {
		t.Helper()
		return runShell(t, "sh", nativeDir)
	}
	// runShellIn is runShell with an explicit child working directory, so a
	// relative EVENER_NATIVE_DIR can be driven from the directory it is
	// relative to.
	runShellIn := func(t *testing.T, dir, shell, nativeDir string) (string, error) {
		t.Helper()
		env := installTestEnv(t, t.TempDir(), map[string]string{"EVENER_NATIVE_DIR": nativeDir})
		out, err := combinedOutputRetryingETXTBSY(dir, env, shell, script)
		return string(out), err
	}
	// assertRefusal requires the refusal to name each of want.
	assertRefusal := func(t *testing.T, out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("refusal does not name %q:\n%s", w, out)
			}
		}
	}
	// assertInstallRefusal requires the refusal to name the directory, the
	// reason, and the install command the developer must run.
	assertInstallRefusal := func(t *testing.T, out, dir, reason string) {
		t.Helper()
		assertRefusal(t, out, dir, reason, "cd "+dir+" && npm ci")
	}
	// freshShared builds a shared install whose node_modules is newer than its
	// own lockfile, so only the branch under test decides the verdict.
	freshShared := func(t *testing.T, lockfile string, expoMode os.FileMode) string {
		t.Helper()
		shared := t.TempDir()
		write(t, shared, "package-lock.json", lockfile, 0o644)
		write(t, shared, "node_modules/.bin/expo", fakeExpo, expoMode)
		setMtime(t, filepath.Join(shared, "node_modules"), time.Now().Add(2*time.Hour))
		return shared
	}

	t.Run("missing install", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "package-lock.json", "{}\n", 0o644)

		out, err := run(t, dir)
		if err == nil {
			t.Fatalf("preflight accepted a missing install:\n%s", out)
		}
		assertInstallRefusal(t, out, dir, "is missing")
	})

	t.Run("missing package-lock.json", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "node_modules/.bin/expo", fakeExpo, 0o755)
		setMtime(t, filepath.Join(dir, "node_modules"), time.Now().Add(2*time.Hour))

		// `test -nt` reads an absent second file differently under dash and
		// bash, so this fixture must refuse identically under both.
		for _, shell := range []string{"sh", "bash"} {
			t.Run(shell, func(t *testing.T) {
				if _, err := exec.LookPath(shell); err != nil {
					t.Skipf("%s is not available: %v", shell, err)
				}
				out, err := runShell(t, shell, dir)
				if err == nil {
					t.Fatalf("%s accepted an install with no package-lock.json:\n%s", shell, out)
				}
				assertRefusal(t, out, dir, filepath.Join(dir, "package-lock.json"))
			})
		}
	})

	t.Run("stale real install", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "node_modules/.bin/expo", fakeExpo, 0o755)
		write(t, dir, "package-lock.json", "{}\n", 0o644)
		// Older than the lockfile, so freshness — not health — must refuse it.
		setMtime(t, filepath.Join(dir, "node_modules"), time.Now().Add(-2*time.Hour))

		out, err := run(t, dir)
		if err == nil {
			t.Fatalf("preflight accepted a stale install:\n%s", out)
		}
		assertInstallRefusal(t, out, dir, "older than package-lock.json")
	})

	// A symlinked install is refused outright: the bundle targets cannot
	// resolve through one. The falsification is controlled — the identical
	// tree bundled green as a real directory and failed at one module behind a
	// symlink ("expo could not be found within the project") — so the old
	// content-matched acceptance case and the stale and unhealthy symlink
	// variants are gone: no content state makes a symlink ready, and one
	// refusal covers them all.
	t.Run("symlinked install is refused for the bundle targets", func(t *testing.T) {
		shared := freshShared(t, sameLock, 0o755)

		work := t.TempDir()
		write(t, work, "package-lock.json", sameLock, 0o644)
		symlink(t, filepath.Join(shared, "node_modules"), filepath.Join(work, "node_modules"))

		out, err := run(t, work)
		if err == nil {
			t.Fatalf("preflight accepted a symlinked install:\n%s", out)
		}
		assertRefusal(t, out, filepath.Join(work, "node_modules"), "is a symlink to",
			filepath.Join(shared, "node_modules"), "never npm ci through the symlink",
			"rm "+filepath.Join(work, "node_modules"))
		assertInstallRefusal(t, out, work, "bundler resolves no")
	})

	t.Run("relative symlink target is reported absolutely", func(t *testing.T) {
		parent := t.TempDir()
		shared := filepath.Join(parent, "shared-install")
		work := filepath.Join(parent, "work")
		write(t, shared, "node_modules/.bin/expo", fakeExpo, 0o755)
		write(t, work, "package-lock.json", sameLock, 0o644)
		symlink(t, "../shared-install/node_modules", filepath.Join(work, "node_modules"))

		out, err := run(t, work)
		if err == nil {
			t.Fatalf("preflight accepted a relative-link symlinked install:\n%s", out)
		}
		assertRefusal(t, out, filepath.Join(shared, "node_modules"), "never npm ci through the symlink")
		if strings.Contains(out, "../shared-install") {
			t.Errorf("refusal names a relative shared path:\n%s", out)
		}
	})

	t.Run("directory named .bin/expo", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "package-lock.json", "{}\n", 0o644)
		// A searchable directory is "executable" to test -x, but it is not the
		// expo bin the bundler needs.
		if err := os.MkdirAll(filepath.Join(dir, "node_modules", ".bin", "expo"), 0o755); err != nil {
			t.Fatalf("mkdir expo dir: %v", err)
		}
		setMtime(t, filepath.Join(dir, "node_modules"), time.Now().Add(2*time.Hour))

		out, err := run(t, dir)
		if err == nil {
			t.Fatalf("preflight accepted a directory named .bin/expo:\n%s", out)
		}
		assertInstallRefusal(t, out, dir, "unhealthy")
	})

	t.Run("unexecutable .bin/expo", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "node_modules/.bin/expo", fakeExpo, 0o644) // no execute bit
		write(t, dir, "package-lock.json", "{}\n", 0o644)
		// Fresh enough to skip the stale branch, so the health check is what
		// refuses it.
		setMtime(t, filepath.Join(dir, "node_modules"), time.Now().Add(2*time.Hour))

		out, err := run(t, dir)
		if err == nil {
			t.Fatalf("preflight accepted an unexecutable .bin/expo:\n%s", out)
		}
		assertInstallRefusal(t, out, dir, "unhealthy")
	})

	t.Run("healthy real install", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "node_modules/.bin/expo", fakeExpo, 0o755)
		write(t, dir, "package-lock.json", "{}\n", 0o644)
		setMtime(t, filepath.Join(dir, "node_modules"), time.Now().Add(2*time.Hour))

		out, err := run(t, dir)
		if err != nil {
			t.Fatalf("preflight refused a healthy install: %v\n%s", err, out)
		}
		if strings.Contains(out, "ERROR") {
			t.Fatalf("healthy install produced a refusal:\n%s", out)
		}
	})

	t.Run("symlink refusal behind a relative EVENER_NATIVE_DIR names the absolute target", func(t *testing.T) {
		parent := t.TempDir()
		shared := filepath.Join(parent, "shared-install")
		work := filepath.Join(parent, "work")
		write(t, shared, "package-lock.json", sameLock, 0o644)
		write(t, shared, "node_modules/.bin/expo", fakeExpo, 0o755)
		setMtime(t, filepath.Join(shared, "node_modules"), time.Now().Add(2*time.Hour))
		write(t, work, "package-lock.json", sameLock, 0o644)
		symlink(t, "../shared-install/node_modules", filepath.Join(work, "node_modules"))

		// The override is relative and the child starts in the directory it is
		// relative to, so the relative symlink target must resolve the same way
		// an absolute override's would.
		out, err := runShellIn(t, parent, "sh", "work")
		if err == nil {
			t.Fatalf("preflight accepted a symlinked install behind a relative override:\n%s", out)
		}
		assertRefusal(t, out, filepath.Join(shared, "node_modules"), "never npm ci through the symlink")
		if strings.Contains(out, "../shared-install") {
			t.Errorf("refusal names a relative shared path:\n%s", out)
		}
	})

}

// TestInstallTarget runs the install target's cases from one copy of the
// tracked working tree. They share the copy because the Go build cache keys a
// package on its directory: a second copy recompiles evener from scratch,
// while a second install from the same copy reuses the first one's build.
// Each case installs into its own HOME and staging directory.
func TestInstallTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("install integration test")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	fixtureRoot := copyTrackedWorkingTree(t, repoRoot)

	t.Run("GeneratedHome", func(t *testing.T) {
		installGeneratedHome(t, repoRoot, fixtureRoot)
	})
	t.Run("FailsWhenABinaryCopyFails", func(t *testing.T) {
		installFailsWhenABinaryCopyFails(t, fixtureRoot)
	})
}

func installGeneratedHome(t *testing.T, repoRoot, fixtureRoot string) {
	sourceNodeModulesPath := filepath.Join(repoRoot, "cmd", "evener-hub", "frontend", "node_modules")
	sourceNodeModulesBefore := fingerprintInstallTree(t, sourceNodeModulesPath)
	home := t.TempDir()
	configHome := filepath.Join(home, ".config")
	stateHome := filepath.Join(home, ".local", "state")
	cacheHome := filepath.Join(home, ".cache")
	env := installTestEnv(t, home, map[string]string{
		"XDG_CONFIG_HOME": configHome,
		"XDG_STATE_HOME":  stateHome,
		"XDG_CACHE_HOME":  cacheHome,
	})

	// The web build is left out (-o build-web): this test is about install's
	// own layout, and building the SPA would run the real npm toolchain.
	// Ordering the web build before the binaries is pinned by
	// TestMakeBuildsTheWebBeforeTheHub; the installed evener embeds the tracked
	// placeholder SPA here, which is all --version and --help need.
	runCommand(t, fixtureRoot, env, "make", "-o", "build-web", "install")

	binDir := filepath.Join(home, ".local", "bin")
	shareBinDir := filepath.Join(home, ".local", "share", "evener", "bin")
	assertNoEvenerDevInstalled(t, shareBinDir, binDir)
	for _, bin := range []string{"evener"} {
		installed := filepath.Join(shareBinDir, bin)
		info, err := os.Stat(installed)
		if err != nil {
			t.Fatalf("installed binary %s: %v", installed, err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("installed binary %s is not executable: mode %s", installed, info.Mode())
		}

		link := filepath.Join(binDir, bin)
		linkInfo, err := os.Lstat(link)
		if err != nil {
			t.Fatalf("installed link %s: %v", link, err)
		}
		if linkInfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("installed entry %s is not a symlink: mode %s", link, linkInfo.Mode())
		}
		target, err := os.Readlink(link)
		if err != nil {
			t.Fatalf("readlink %s: %v", link, err)
		}
		if target != installed {
			t.Fatalf("symlink %s -> %s, want %s", link, target, installed)
		}
	}

	if exists(filepath.Join(configHome, "evener")) {
		t.Fatalf("install created %s; Evener should create config dirs on first run", filepath.Join(configHome, "evener"))
	}
	if exists(filepath.Join(home, ".evener")) {
		t.Fatalf("install created %s; Evener should create runtime dirs on first run", filepath.Join(home, ".evener"))
	}

	evenerBin := filepath.Join(binDir, "evener")
	runCommand(t, fixtureRoot, env, evenerBin, "--version")
	runCommand(t, fixtureRoot, env, evenerBin, "hub", "--help")
	runCommand(t, fixtureRoot, env, evenerBin, "doctor", "help")
	runCommand(t, fixtureRoot, env, evenerBin, "migrate", "--dry-run")
	runCommand(t, fixtureRoot, env, evenerBin, "--list-sessions")

	for _, dir := range []string{
		filepath.Join(configHome, "evener", "skills"),
		filepath.Join(configHome, "evener", "plugins"),
	} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("first Evener run did not create %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
	}
	if exists(filepath.Join(home, ".evener")) {
		t.Fatalf("evener --list-sessions created %s; no hub runtime state should be needed", filepath.Join(home, ".evener"))
	}

	expectedAgents := expectedBundledAgents(t, repoRoot)
	expectedSkills := expectedBundledSkills(t, repoRoot)
	status := installedServeStatus(t, fixtureRoot, env, evenerBin)

	if status.Detailed == nil {
		t.Fatal("installed evener serve AppWire thread omitted diagnostics")
	}
	installedSkillNames := status.Detailed.SkillNames()
	assertContainsAll(t, "bundled agents", status.Detailed.Agents, expectedAgents)
	assertSameSet(t, "bundled skills", installedSkillNames, expectedSkills)

	sourceNodeModulesAfter := fingerprintInstallTree(t, sourceNodeModulesPath)
	if sourceNodeModulesBefore != sourceNodeModulesAfter {
		t.Fatalf("install mutated source checkout node_modules: before=%+v after=%+v", sourceNodeModulesBefore, sourceNodeModulesAfter)
	}
}

// installFailsWhenABinaryCopyFails pins install's failure propagation
// (SAFE-09): a copy failure into the managed share dir must make the install
// target exit nonzero. The defect was the loop reporting its last command's
// status, so a failed `install` followed by a succeeding `ln` — and a later
// iteration that did install cleanly — returned zero while the first managed
// binary was absent.
//
// The fixture's first bin, evener-missing, names a source the build stage
// never produces, so its copy fails; the real evener then installs and links
// successfully. That is exactly the sequence that used to mask the first
// failure. Asserting the output names evener-missing keeps the failure pinned
// to the copy rather than to an unrelated build-stage error.
func installFailsWhenABinaryCopyFails(t *testing.T, fixtureRoot string) {
	if runtime.GOOS == "windows" {
		t.Skip("the install loop requires a Unix shell")
	}

	home := t.TempDir()
	env := installTestEnv(t, home, map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
	})

	// -o build-web is left off for the reason installGeneratedHome
	// gives: this is about install's own error propagation, not the SPA.
	out, err := combinedOutputRetryingETXTBSY(fixtureRoot, env,
		"make", "-o", "build-web", "install", "EVENER_INSTALL_BINS=evener-missing evener")
	if err == nil {
		t.Fatalf("install exited zero after a binary copy failed:\n%s", out)
	}
	if !strings.Contains(string(out), "evener-missing") {
		t.Fatalf("install failed, but not on the failed copy; output:\n%s", out)
	}
}

// The node_modules guard above must not fire on vite's own cache churn:
// vite/vitest rewrite node_modules/.vite and .vite-temp on every run, and
// with several worktrees symlinking one real install, a concurrent vitest
// anywhere flips those bytes between the guard's two fingerprints. The guard
// exists to catch the INSTALL mutating the checkout; vite's scratch space
// cannot witness that, so it stays outside the digest.
func TestFingerprintInstallTreeIgnoresViteCacheChurn(t *testing.T) {
	t.Parallel()
	tree := t.TempDir()
	pkgDir := filepath.Join(tree, "somepkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTreeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTreeFile(filepath.Join(pkgDir, "index.js"), "module.exports = 1\n")
	writeTreeFile(filepath.Join(tree, ".vite", "deps", "chunk.js"), "cache v1")

	before := fingerprintInstallTree(t, tree)

	writeTreeFile(filepath.Join(tree, ".vite", "deps", "chunk.js"), "cache v2")
	writeTreeFile(filepath.Join(tree, ".vite-temp", "scratch.js"), "in flight")
	if after := fingerprintInstallTree(t, tree); before != after {
		t.Fatalf("vite cache churn changed the node_modules fingerprint: before=%+v after=%+v", before, after)
	}

	writeTreeFile(filepath.Join(pkgDir, "index.js"), "module.exports = 2\n")
	if after := fingerprintInstallTree(t, tree); before == after {
		t.Fatal("a real package mutation no longer changes the node_modules fingerprint")
	}
}

func TestInstallScriptInstallsReleaseArchive(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("release archive install integration test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("install.sh requires a Unix shell")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "install.sh")

	for _, tc := range []struct {
		name     string
		osName   string
		archName string
		asset    string
	}{
		{
			name:     "linux amd64",
			osName:   "Linux",
			archName: "x86_64",
			asset:    "evener_linux_amd64.tar.gz",
		},
		{
			name:     "darwin arm64",
			osName:   "Darwin",
			archName: "arm64",
			asset:    "evener_darwin_arm64.tar.gz",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			fixtures := t.TempDir()
			archive := filepath.Join(fixtures, tc.asset)
			writeInstallReleaseArchive(t, archive, strings.TrimSuffix(tc.asset, ".tar.gz"))

			fakeBin, urlFile := writeInstallScriptFakeBin(t, fixtures, tc.osName, tc.archName)

			env := installTestEnv(t, home, map[string]string{
				"PATH":                      fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"EVENER_INSTALL_VERSION":    "v1.2.3",
				"EVENER_FAKE_CURL_ARCHIVE":  archive,
				"EVENER_FAKE_CURL_URL_FILE": urlFile,
			})
			runCommand(t, repoRoot, env, "sh", script)

			expectedURL := "https://github.com/prime-radiant-inc/evener/releases/download/v1.2.3/" + tc.asset
			data, err := os.ReadFile(urlFile)
			if err != nil {
				t.Fatalf("read fake curl URL: %v", err)
			}
			urls := strings.Split(strings.TrimSpace(string(data)), "\n")
			wantURLs := []string{expectedURL, "https://github.com/prime-radiant-inc/evener/releases/download/v1.2.3/checksums.txt"}
			if len(urls) != 2 || urls[0] != wantURLs[0] || urls[1] != wantURLs[1] {
				t.Fatalf("download URLs = %q, want %q", urls, wantURLs)
			}

			binDir := filepath.Join(home, ".local", "bin")
			shareBinDir := filepath.Join(home, ".local", "share", "evener", "bin")
			assertNoEvenerDevInstalled(t, shareBinDir, binDir)
			for _, bin := range []string{"evener"} {
				installed := filepath.Join(shareBinDir, bin)
				info, err := os.Stat(installed)
				if err != nil {
					t.Fatalf("installed binary %s: %v", installed, err)
				}
				if info.Mode().Perm()&0o111 == 0 {
					t.Fatalf("installed binary %s is not executable: mode %s", installed, info.Mode())
				}

				link := filepath.Join(binDir, bin)
				target, err := os.Readlink(link)
				if err != nil {
					t.Fatalf("readlink %s: %v", link, err)
				}
				if target != installed {
					t.Fatalf("symlink %s -> %s, want %s", link, target, installed)
				}
			}
		})
	}
}

func TestInstallScriptPreservesDownloadFailuresAndClassifies404(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("release archive install integration test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("install.sh requires a Unix shell")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "install.sh")

	for _, tc := range []struct {
		name       string
		version    string
		httpStatus string
		curlExit   string
		wantExit   int
		wantAdvice bool
	}{
		{name: "latest 404", version: "latest", httpStatus: "404", curlExit: "22", wantExit: 22, wantAdvice: true},
		{name: "latest 401", version: "latest", httpStatus: "401", curlExit: "22", wantExit: 22},
		{name: "latest 403", version: "latest", httpStatus: "403", curlExit: "22", wantExit: 22},
		{name: "latest 429", version: "latest", httpStatus: "429", curlExit: "22", wantExit: 22},
		{name: "latest 500", version: "latest", httpStatus: "500", curlExit: "22", wantExit: 22},
		{name: "latest DNS failure", version: "latest", httpStatus: "000", curlExit: "6", wantExit: 6},
		{name: "latest TLS failure", version: "latest", httpStatus: "000", curlExit: "35", wantExit: 35},
		{name: "latest redirect failure", version: "latest", httpStatus: "000", curlExit: "47", wantExit: 47},
		{name: "latest receive failure", version: "latest", httpStatus: "000", curlExit: "56", wantExit: 56},
		{name: "pinned 404", version: "v1.2.3", httpStatus: "404", curlExit: "22", wantExit: 22},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home, out, runErr := runInstallScript(t, script, "Darwin", "arm64", map[string]string{
				"EVENER_INSTALL_VERSION":     tc.version,
				"EVENER_FAKE_CURL_HTTP_CODE": tc.httpStatus,
				"EVENER_FAKE_CURL_EXIT":      tc.curlExit,
			})
			if runErr == nil {
				t.Fatalf("install succeeded; output = %s", out)
			}
			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) {
				t.Fatalf("run error is not an exit error: %v", runErr)
			}
			if got := exitErr.ExitCode(); got != tc.wantExit {
				t.Fatalf("exit status = %d, want %d; output = %s", got, tc.wantExit, out)
			}
			if !strings.Contains(out, fakeCurlDiagnostic) {
				t.Fatalf("curl diagnostic sentinel was lost; output = %s", out)
			}
			gotAdvice := strings.Contains(out, "EVENER_INSTALL_VERSION=snapshot")
			if gotAdvice != tc.wantAdvice {
				t.Fatalf("snapshot advice = %v, want %v; output = %s", gotAdvice, tc.wantAdvice, out)
			}
			assertNothingInstalled(t, home, out)
		})
	}
}

// TestInstallScriptRejectsTamperedArchive feeds install.sh a checksums.txt
// whose digest cannot match the served archive: the install must fail closed
// at verification, before anything is installed.
// TestInstallScriptReportsMissingLatestReleaseAsset pins install.sh's
// behavior when the default ("latest") download 404s: the documented
// quickstart one-liner sets no EVENER_INSTALL_VERSION, so a release whose
// "latest" tag has no matching evener_<os>_<arch>.tar.gz asset must fail
// with an actionable message pointing at EVENER_INSTALL_VERSION=snapshot,
// not a bare curl error.
func TestInstallScriptReportsMissingLatestReleaseAsset(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("release archive install integration test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("install.sh requires a Unix shell")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "install.sh")

	home, out, runErr := runInstallScript(t, script, "Darwin", "arm64", map[string]string{
		"EVENER_INSTALL_VERSION": "latest",
		"EVENER_FAKE_CURL_404":   "evener_darwin_arm64.tar.gz",
	})
	if runErr == nil {
		t.Fatalf("install succeeded despite a 404 on the release asset; output = %s", out)
	}
	if !strings.Contains(out, "Failed to download") {
		t.Fatalf("failure does not report the download error; output = %s", out)
	}
	if !strings.Contains(out, "EVENER_INSTALL_VERSION=snapshot") {
		t.Fatalf("failure does not point at the snapshot workaround; output = %s", out)
	}
	assertNothingInstalled(t, home, out)
}

// TestInstallScriptReportsMissingPinnedReleaseAsset pins that a 404 against
// an explicitly pinned version (not "latest") gets the download-failure
// message without the "latest" nudge — pointing at snapshot would be wrong
// advice when the user already asked for a specific tag.
func TestInstallScriptReportsMissingPinnedReleaseAsset(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("release archive install integration test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("install.sh requires a Unix shell")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "install.sh")

	home, out, runErr := runInstallScript(t, script, "Darwin", "arm64", map[string]string{
		"EVENER_INSTALL_VERSION": "v0.1.0",
		"EVENER_FAKE_CURL_404":   "evener_darwin_arm64.tar.gz",
	})
	if runErr == nil {
		t.Fatalf("install succeeded despite a 404 on the release asset; output = %s", out)
	}
	if !strings.Contains(out, "Failed to download") {
		t.Fatalf("failure does not report the download error; output = %s", out)
	}
	if strings.Contains(out, "EVENER_INSTALL_VERSION=snapshot") {
		t.Fatalf("pinned-version failure should not suggest snapshot; output = %s", out)
	}
	assertNothingInstalled(t, home, out)
}

func TestInstallScriptRejectsTamperedArchive(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("release archive install integration test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("install.sh requires a Unix shell")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "install.sh")

	home, out, runErr := runInstallScript(t, script, "Darwin", "arm64", map[string]string{
		"EVENER_FAKE_CURL_BAD_SHA": "1",
	})
	if runErr == nil {
		t.Fatalf("install succeeded against a tampered checksum; output = %s", out)
	}
	if !strings.Contains(out, "Checksum verification failed") {
		t.Fatalf("failure does not name checksum verification; output = %s", out)
	}
	assertNothingInstalled(t, home, out)
}

// The verification step used to pipe grep straight into the checksum tool.
// A pipeline reports its last command's status, and macOS's /sbin/sha256sum
// exits 0 on empty input, so a checksums.txt with no line for this archive —
// exactly what the live snapshot channel serves, because it writes
// "dist/<name>" and the grep anchored on a bare name — read as "verified" and
// installed the archive unchecked. Every non-unique match must now be a hard
// failure before the checksum tool sees anything.
func TestInstallScriptRejectsChecksumsItCannotMatch(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("release archive install integration test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("install.sh requires a Unix shell")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "install.sh")

	for _, tc := range []struct {
		name    string
		knobs   map[string]string
		wantMsg string
	}{
		{
			name:    "no entry for this archive",
			knobs:   map[string]string{"EVENER_FAKE_CURL_SUM_NAME": "evener_linux_amd64.tar.gz"},
			wantMsg: "has no entry for evener_darwin_arm64.tar.gz",
		},
		{
			name:    "entry hidden behind an unexpected path prefix",
			knobs:   map[string]string{"EVENER_FAKE_CURL_SUM_PREFIX": "build/artifacts/"},
			wantMsg: "has no entry for evener_darwin_arm64.tar.gz",
		},
		{
			name:    "two entries for the same archive",
			knobs:   map[string]string{"EVENER_FAKE_CURL_SUM_DUPLICATE": "1"},
			wantMsg: "has more than one entry for evener_darwin_arm64.tar.gz",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home, out, runErr := runInstallScript(t, script, "Darwin", "arm64", tc.knobs)
			if runErr == nil {
				t.Fatalf("install succeeded against an unverifiable checksums.txt; output = %s", out)
			}
			if !strings.Contains(out, tc.wantMsg) {
				t.Fatalf("output does not report %q; output = %s", tc.wantMsg, out)
			}
			assertNothingInstalled(t, home, out)
		})
	}
}

// The snapshot channel published today lists "dist/<name>"; goreleaser lists
// the bare name. install.sh has to verify against both, or the transition
// breaks every install.
func TestInstallScriptVerifiesDistPrefixedChecksums(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("release archive install integration test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("install.sh requires a Unix shell")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "install.sh")

	home, out, runErr := runInstallScript(t, script, "Darwin", "arm64", map[string]string{
		"EVENER_FAKE_CURL_SUM_PREFIX": "dist/",
	})
	if runErr != nil {
		t.Fatalf("install failed against dist/-prefixed checksums: %v; output = %s", runErr, out)
	}
	if !strings.Contains(out, "evener_darwin_arm64.tar.gz: OK") {
		t.Fatalf("output does not show the archive being verified; output = %s", out)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "evener", "bin", "evener")); err != nil {
		t.Fatalf("evener was not installed: %v; output = %s", err, out)
	}
}

// runInstallScript drives install.sh against fake uname/curl for the given
// platform, with extra environment knobs layered on, and returns the HOME it
// installed into alongside the combined output and the run error.
func runInstallScript(t *testing.T, script, osName, archName string, knobs map[string]string) (home, out string, runErr error) {
	t.Helper()

	home = t.TempDir()
	fixtures := t.TempDir()
	root := installArchiveRoot(osName, archName)
	archive := filepath.Join(fixtures, root+".tar.gz")
	writeInstallReleaseArchive(t, archive, root)
	fakeBin, urlFile := writeInstallScriptFakeBin(t, fixtures, osName, archName)

	overrides := map[string]string{
		"PATH":                      fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"EVENER_INSTALL_VERSION":    "v1.2.3",
		"EVENER_FAKE_CURL_ARCHIVE":  archive,
		"EVENER_FAKE_CURL_URL_FILE": urlFile,
	}
	maps.Copy(overrides, knobs)

	cmd := exec.Command("sh", script)
	cmd.Env = installTestEnv(t, home, overrides)
	combined, runErr := cmd.CombinedOutput()
	return home, string(combined), runErr
}

// installArch maps a `uname -m` answer to the release archive's arch token.
// installArchiveRoot composes the archive's directory name (and, with
// ".tar.gz", the asset name) the same way install.sh does. Both live here
// rather than in install_fuzz_test.go so the untagged tests can use them too.
func installArch(arch string) string {
	if arch == "x86_64" {
		return "amd64"
	}
	return arch
}

func installArchiveRoot(osName, arch string) string {
	return "evener_" + strings.ToLower(osName) + "_" + installArch(arch)
}

const fakeCurlDiagnostic = "curl-diagnostic-7f3c"

func assertNothingInstalled(t *testing.T, home, out string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "evener", "bin", "evener")); !os.IsNotExist(err) {
		t.Fatalf("a binary was installed despite the failed verification; stat err = %v; output = %s", err, out)
	}
}

// writeInstallScriptFakeBin writes fake `uname` and `curl` executables into a
// fixtures/bin directory so install.sh can run without touching the real
// network or the host's actual OS/arch, and returns that directory alongside
// the file curl records the download URL into. Shared by every test that
// drives install.sh directly.
func writeInstallScriptFakeBin(t *testing.T, fixtures, osName, archName string) (fakeBin, urlFile string) {
	t.Helper()

	fakeBin = filepath.Join(fixtures, "bin")
	if err := os.Mkdir(fakeBin, 0o755); err != nil {
		t.Fatalf("mkdir fake bin: %v", err)
	}
	writeExecutable(t, filepath.Join(fakeBin, "uname"), fmt.Sprintf(`#!/bin/sh
case "$1" in
  -s) echo %q ;;
  -m) echo %q ;;
  *) echo "unsupported uname args: $*" >&2; exit 2 ;;
esac
`, osName, archName))

	urlFile = filepath.Join(fixtures, "curl-url")
	writeExecutable(t, filepath.Join(fakeBin, "curl"), `#!/bin/sh
out=
url=
write_format=
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -w) write_format="$2"; shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
if [ -z "$out" ]; then
  echo "missing -o" >&2
  exit 2
fi
printf '%s\n' "$url" >> "$EVENER_FAKE_CURL_URL_FILE"
http_code=${EVENER_FAKE_CURL_HTTP_CODE:-200}
if [ -n "${EVENER_FAKE_CURL_404:-}" ] && [ "$(basename "$url")" = "$EVENER_FAKE_CURL_404" ]; then
  http_code=404
fi
if [ -n "$write_format" ] && [ "$write_format" != '%{http_code}' ]; then
	echo "invalid write format" >&2
	exit 2
fi
if [ -n "$write_format" ]; then
	printf '%s' "$http_code"
fi
if [ -n "${EVENER_FAKE_CURL_EXIT:-}" ]; then
	echo "curl-diagnostic-7f3c" >&2
	cp "$EVENER_FAKE_CURL_ARCHIVE" "$out"
	exit "$EVENER_FAKE_CURL_EXIT"
fi
if [ -n "${EVENER_FAKE_CURL_404:-}" ] && [ "$(basename "$url")" = "$EVENER_FAKE_CURL_404" ]; then
	echo "curl-diagnostic-7f3c" >&2
	exit 22
fi
case "$(basename "$url")" in
  checksums.txt)
    # Serve the archive's real digest so verification passes; the tamper knob
    # serves a digest that cannot match.
    if [ -n "${EVENER_FAKE_CURL_BAD_SHA:-}" ]; then
      sum="0000000000000000000000000000000000000000000000000000000000000000"
    elif command -v sha256sum >/dev/null 2>&1; then
      sum=$(sha256sum "$EVENER_FAKE_CURL_ARCHIVE" | cut -d' ' -f1)
    else
      sum=$(shasum -a 256 "$EVENER_FAKE_CURL_ARCHIVE" | cut -d' ' -f1)
    fi
    # EVENER_FAKE_CURL_SUM_PREFIX reproduces the path prefix a publisher may put
    # on the artifact name ("dist/" — what the hand-rolled channel wrote and the
    # live snapshot still carries); EVENER_FAKE_CURL_SUM_NAME serves an entry for
    # some other artifact, so no line matches at all.
    name=${EVENER_FAKE_CURL_SUM_NAME:-$(basename "$EVENER_FAKE_CURL_ARCHIVE")}
    printf '%s  %s%s\n' "$sum" "${EVENER_FAKE_CURL_SUM_PREFIX:-}" "$name" > "$out"
    if [ -n "${EVENER_FAKE_CURL_SUM_DUPLICATE:-}" ]; then
      printf '%s  %s\n' "0000000000000000000000000000000000000000000000000000000000000000" "$name" >> "$out"
    fi
    ;;
  *)
    cp "$EVENER_FAKE_CURL_ARCHIVE" "$out"
    ;;
esac
`)
	return fakeBin, urlFile
}

// TestInstallScriptWarnsAboutLegacySerf pins install.sh's completion-message
// nudge toward evener migrate: a machine with an existing ~/.serf or interim
// ~/.evener gets told to migrate before first launch, and a clean machine
// gets no such nudge.
func TestInstallScriptWarnsAboutLegacySerf(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("release archive install integration test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("install.sh requires a Unix shell")
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	script := filepath.Join(repoRoot, "install.sh")

	for _, tc := range []struct {
		name        string
		seedLegacy  bool
		seedInterim bool
		wantMessage bool
	}{
		{name: "legacy serf present", seedLegacy: true, wantMessage: true},
		{name: "interim evener present", seedInterim: true, wantMessage: true},
		{name: "clean machine", wantMessage: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			if tc.seedLegacy {
				if err := os.MkdirAll(filepath.Join(home, ".serf"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.seedInterim {
				if err := os.MkdirAll(filepath.Join(home, ".evener"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			fixtures := t.TempDir()
			archive := filepath.Join(fixtures, "evener_darwin_arm64.tar.gz")
			writeInstallReleaseArchive(t, archive, "evener_darwin_arm64")
			fakeBin, urlFile := writeInstallScriptFakeBin(t, fixtures, "Darwin", "arm64")

			env := installTestEnv(t, home, map[string]string{
				"PATH":                      fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"EVENER_INSTALL_VERSION":    "v1.2.3",
				"EVENER_FAKE_CURL_ARCHIVE":  archive,
				"EVENER_FAKE_CURL_URL_FILE": urlFile,
			})

			cmd := exec.Command("sh", script)
			cmd.Dir = repoRoot
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("install.sh failed: %v\n%s", err, out)
			}

			output := string(out)
			gotMessage := strings.Contains(output, "evener migrate")
			if gotMessage != tc.wantMessage {
				t.Fatalf("evener migrate mention in output = %v, want %v\noutput:\n%s", gotMessage, tc.wantMessage, out)
			}
			if tc.wantMessage {
				if !strings.Contains(output, "--dry-run") {
					t.Fatalf("legacy migration guidance omits --dry-run:\n%s", output)
				}
				if strings.Contains(output, "README.md") {
					t.Fatalf("legacy migration guidance points at stale README.md documentation:\n%s", output)
				}
			}
		})
	}
}

func installedServeStatus(t *testing.T, repoRoot string, baseEnv []string, evenerBin string) installedStatus {
	t.Helper()

	runDir := t.TempDir()
	workDir := t.TempDir()
	// The session asks its provider for a model list as it starts; this one
	// has none, so the catalog's answer stands.
	provider := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(provider.Close)
	providersPath := filepath.Join(t.TempDir(), "providers.toml")
	if err := os.WriteFile(providersPath, fmt.Appendf(nil, `
default = "work"

[providers.work]
base     = "openai"
base_url = %q
api_key  = "sk-install-test"
`, provider.URL), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}

	env := overlayEnv(baseEnv, map[string]string{
		"EVENER_PROVIDERS_CONFIG": providersPath,
	})

	var stdout, stderr bytes.Buffer
	cmd := exec.Command(evenerBin,
		"serve",
		"--model", "work/gpt-5.2",
		"--addr", "127.0.0.1:0",
		"--dir", workDir,
		"--run-dir", runDir,
	)
	cmd.Dir = repoRoot
	cmd.Env = env
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start installed evener serve: %v", err)
	}

	// done closes once the serve has exited, so both the readiness check and
	// the cleanups can observe the exit; a one-shot value would be consumed by
	// whichever read it first and leave the other blocking forever.
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()

	var entry rendezvous.Entry
	// Reap the serve if readiness never arrives: the shutdown cleanup below is
	// registered only after the wait and needs a published entry, so a failed
	// wait would otherwise leave the daemon running with its output unread.
	t.Cleanup(func() {
		if entry.Address != "" {
			return
		}
		_ = cmd.Process.Kill()
		<-done
		t.Logf("installed evener serve did not start\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	})
	testwait.Until(t, "the installed evener serve to publish a rendezvous entry", func() bool {
		select {
		case <-done:
			t.Fatalf("installed evener serve exited before rendezvous entry: %v\nstdout:\n%s\nstderr:\n%s", waitErr, stdout.String(), stderr.String())
		default:
		}

		entries, err := rendezvous.List(runDir)
		if err != nil {
			t.Fatalf("list rendezvous entries: %v", err)
		}
		if len(entries) > 0 && entries[0].Address != "" {
			entry = entries[0]
			return true
		}
		return false
	})

	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = shutdownInstalledServe(shutdownCtx, entry)
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})

	client := http.Client{Timeout: 2 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	transport, err := appwire.DialWebSocketWithHeaders(ctx, entry.Endpoint, &client, installedServeAuthHeader(entry.HubToken))
	if err != nil {
		t.Fatalf("dial installed evener serve AppWire: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	wireClient := appwire.NewClient(transport)
	wireClient.Start(ctx)
	defer wireClient.Close()
	if _, err := wireClient.Initialize(ctx, appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: "install-test", Version: "test"}}); err != nil {
		t.Fatalf("initialize installed evener serve AppWire: %v", err)
	}
	response, err := wireClient.ThreadRead(ctx, appwire.ThreadReadParams{})
	if err != nil {
		t.Fatalf("read installed evener serve thread: %v", err)
	}
	diagnostics := response.Thread.Evener.Diagnostics
	if diagnostics == nil {
		return installedStatus{}
	}
	detailed := &installedDetailedStatus{Agents: diagnostics.Agents}
	for _, skill := range diagnostics.Skills {
		detailed.Skills = append(detailed.Skills, installedSkillInfo{Name: skill.Name})
	}
	return installedStatus{Detailed: detailed}
}

type installedStatus struct {
	Detailed *installedDetailedStatus `json:"detailed"`
}

type installedDetailedStatus struct {
	Agents []string             `json:"agents"`
	Skills []installedSkillInfo `json:"skills"`
}

type installedSkillInfo struct {
	Name string `json:"name"`
}

func (s installedDetailedStatus) SkillNames() []string {
	names := make([]string, 0, len(s.Skills))
	for _, meta := range s.Skills {
		names = append(names, meta.Name)
	}
	return names
}

func expectedBundledAgents(t *testing.T, repoRoot string) []string {
	t.Helper()

	dir := filepath.Join(repoRoot, "internal", "bundled", "agents")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read bundled agents: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read bundled agent %s: %v", entry.Name(), err)
		}
		agent, err := agentplugin.ParseAgent(data, "builtin")
		if err != nil {
			t.Fatalf("parse bundled agent %s: %v", entry.Name(), err)
		}
		names = append(names, agent.Name)
	}
	slices.Sort(names)
	return names
}

func expectedBundledSkills(t *testing.T, repoRoot string) []string {
	t.Helper()

	dir := filepath.Join(repoRoot, "internal", "bundled", "skills")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read bundled skills: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillFile := filepath.Join(dir, entry.Name(), "SKILL.md")
		data, err := os.ReadFile(skillFile)
		if err != nil {
			t.Fatalf("read bundled skill %s: %v", entry.Name(), err)
		}
		descriptor, _, err := skill.Parse(data, skillFile)
		if err != nil {
			t.Fatalf("parse bundled skill %s: %v", entry.Name(), err)
		}
		if descriptor.Unavailable || !descriptor.Controls.UserInvocable {
			continue
		}
		names = append(names, descriptor.CatalogName)
	}
	slices.Sort(names)
	return names
}

func assertContainsAll(t *testing.T, label string, got, want []string) {
	t.Helper()

	gotSet := make(map[string]bool, len(got))
	for _, name := range got {
		gotSet[name] = true
	}
	var missing []string
	for _, name := range want {
		if !gotSet[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(got)
		t.Fatalf("%s missing %v; got %v", label, missing, got)
	}
}

func assertSameSet(t *testing.T, label string, got, want []string) {
	t.Helper()

	got = append([]string(nil), got...)
	want = append([]string(nil), want...)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

type installTreeFingerprint struct {
	exists bool
	mode   fs.FileMode
	digest [sha256.Size]byte
}

func fingerprintInstallTree(t *testing.T, root string) installTreeFingerprint {
	t.Helper()

	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return installTreeFingerprint{}
	}
	if err != nil {
		t.Fatalf("stat install tree %s: %v", root, err)
	}

	fingerprint := installTreeFingerprint{exists: true, mode: info.Mode()}
	if info.IsDir() {
		hash := sha256.New()
		hashInstallTree(t, hash, root, "")
		copy(fingerprint.digest[:], hash.Sum(nil))
		return fingerprint
	}

	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(root)
		if err != nil {
			t.Fatalf("read install tree symlink %s: %v", root, err)
		}
		fingerprint.digest = sha256.Sum256([]byte(target))
		return fingerprint
	}
	data, err := os.ReadFile(root)
	if err != nil {
		t.Fatalf("read install tree %s: %v", root, err)
	}
	fingerprint.digest = sha256.Sum256(data)
	return fingerprint
}

func hashInstallTree(t *testing.T, hash interface{ Write([]byte) (int, error) }, root, relative string) {
	t.Helper()

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read install tree %s: %v", root, err)
	}
	for _, entry := range entries {
		// vite's dep-optimizer cache is rewritten by every vite/vitest run,
		// and worktrees symlink one shared node_modules — so a concurrent run
		// anywhere flips these bytes between two fingerprints. They cannot
		// witness an install mutating the checkout, which is the only thing
		// this digest exists to catch.
		if relative == "" && (entry.Name() == ".vite" || entry.Name() == ".vite-temp") {
			continue
		}
		entryPath := filepath.Join(root, entry.Name())
		entryRelative := filepath.ToSlash(filepath.Join(relative, entry.Name()))
		info, err := os.Lstat(entryPath)
		if err != nil {
			t.Fatalf("stat install tree entry %s: %v", entryPath, err)
		}

		_, _ = hash.Write([]byte("entry\x00" + entryRelative + "\x00" + info.Mode().String() + "\x00"))
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(entryPath)
			if err != nil {
				t.Fatalf("read install tree symlink %s: %v", entryPath, err)
			}
			_, _ = hash.Write([]byte(target))
		case info.IsDir():
			hashInstallTree(t, hash, entryPath, entryRelative)
		case info.Mode().IsRegular():
			data, err := os.ReadFile(entryPath)
			if err != nil {
				t.Fatalf("read install tree entry %s: %v", entryPath, err)
			}
			_, _ = hash.Write(data)
		default:
			t.Fatalf("unsupported install tree entry %s: mode %s", entryPath, info.Mode())
		}
		_, _ = hash.Write([]byte{0})
	}
}

func copyTrackedWorkingTree(t *testing.T, repoRoot string) string {
	t.Helper()

	root, err := filepath.Abs(repoRoot)
	if err != nil {
		t.Fatalf("make repository root absolute: %v", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve repository root %s: %v", root, err)
	}

	cmd := exec.Command("git", "-C", root, "ls-files", "-z")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("list tracked working-tree files: %v", err)
	}
	parts := bytes.Split(output, []byte{0})
	if len(parts) == 0 || len(parts[len(parts)-1]) != 0 {
		t.Fatalf("git ls-files output is not NUL terminated")
	}
	parts = parts[:len(parts)-1]
	slices.SortFunc(parts, bytes.Compare)

	fixtureRoot := t.TempDir()
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		relative := string(part)
		clean := path.Clean(relative)
		if relative == "" || path.IsAbs(relative) || clean != relative || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(relative, "\\") {
			t.Fatalf("unsafe tracked path %q", relative)
		}
		if _, ok := seen[relative]; ok {
			t.Fatalf("duplicate tracked path %q", relative)
		}
		seen[relative] = struct{}{}

		sourcePath := filepath.Join(root, filepath.FromSlash(relative))
		sourceInfo, err := os.Lstat(sourcePath)
		if err != nil {
			t.Fatalf("stat tracked working-tree file %s: %v", relative, err)
		}
		if sourceInfo.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("tracked working-tree symlink is not supported: %s", relative)
		}
		if !sourceInfo.Mode().IsRegular() {
			t.Fatalf("tracked working-tree entry is not a regular file: %s mode %s", relative, sourceInfo.Mode())
		}
		resolvedSource, err := filepath.EvalSymlinks(sourcePath)
		if err != nil {
			t.Fatalf("resolve tracked working-tree file %s: %v", relative, err)
		}
		withinRoot, err := filepath.Rel(resolvedRoot, resolvedSource)
		if err != nil || filepath.IsAbs(withinRoot) || withinRoot == ".." || strings.HasPrefix(withinRoot, ".."+string(os.PathSeparator)) {
			t.Fatalf("tracked working-tree path escapes repository root: %s", relative)
		}

		destinationPath := filepath.Join(fixtureRoot, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(destinationPath), 0o755); err != nil {
			t.Fatalf("make fixture parent for %s: %v", relative, err)
		}
		if _, err := os.Lstat(destinationPath); err == nil {
			t.Fatalf("fixture destination already exists: %s", relative)
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat fixture destination %s: %v", relative, err)
		}
		data, err := os.ReadFile(sourcePath)
		if err != nil {
			t.Fatalf("read tracked working-tree file %s: %v", relative, err)
		}
		if err := os.WriteFile(destinationPath, data, sourceInfo.Mode().Perm()); err != nil {
			t.Fatalf("copy tracked working-tree file %s: %v", relative, err)
		}
		if err := os.Chmod(destinationPath, sourceInfo.Mode().Perm()); err != nil {
			t.Fatalf("preserve mode for tracked working-tree file %s: %v", relative, err)
		}
	}
	return fixtureRoot
}

func runCommand(t *testing.T, dir string, env []string, name string, args ...string) {
	t.Helper()

	out, err := combinedOutputRetryingETXTBSY(dir, env, name, args...)
	if err != nil {
		t.Fatalf("%s %s failed: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}

// combinedOutputRetryingETXTBSY runs the command and returns its combined
// output, retrying while the exec fails with ETXTBSY. Tests in this package
// exec files they wrote moments earlier (the install script tests' stand-in
// curl and uname); any forked child of the test binary inherits the whole
// descriptor table, so a sibling forked between our write and close briefly
// holds a writable fd to the freshly written file and the kernel refuses to
// exec it — golang/go#22315. The condition clears as soon as that child
// reaches its own execve, so a short bounded retry (the same treatment
// cmd/go gives test binaries) keeps the exec honest: non-ETXTBSY failures
// return immediately and the caller still sees a real exec failure. The
// 50-attempt bound is a retry budget, not a testwait condition: it caps how
// many times a whole make install may re-run before the caller reports.
//
// The grandchild case is matched textually: when the freshly written file is
// exec'd by a shell spawned by make, the ETXTBSY surfaces only as the shell's
// "Text file busy" diagnostic in the combined output, never as the errno.
func combinedOutputRetryingETXTBSY(dir string, env []string, name string, args ...string) ([]byte, error) {
	var out []byte
	var err error
	for range 50 {
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err = cmd.CombinedOutput()
		if !isETXTBSYExecFailure(err, out) {
			return out, err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return out, err
}

func isETXTBSYExecFailure(err error, out []byte) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ETXTBSY) {
		return true
	}
	return bytes.Contains(bytes.ToLower(out), []byte("text file busy"))
}

// assertNoEvenerDevInstalled fails if an install put evener-dev, the dev
// tooling binary, into the managed dir or on PATH. Install archives no longer
// carry it, so the skip path is exercised with a legacy archive in
// internal/remoteinstall/remoteinstall_test.go.
func assertNoEvenerDevInstalled(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		_, err := os.Lstat(filepath.Join(dir, "evener-dev"))
		if err == nil {
			t.Fatalf("the install put evener-dev into %s; it is dev tooling, not part of an install", dir)
		}
		if !os.IsNotExist(err) {
			t.Fatalf("lstat %s: %v", filepath.Join(dir, "evener-dev"), err)
		}
	}
}

// writeInstallReleaseArchive writes a release archive as releases ship it:
// evener alone. evener-dev is dev tooling with no install path and no longer
// rides in the archive.
func writeInstallReleaseArchive(t *testing.T, path, root string) {
	t.Helper()

	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create release archive: %v", err)
	}
	defer file.Close()

	gz := gzip.NewWriter(file)
	defer gz.Close()

	tw := tar.NewWriter(gz)
	defer tw.Close()

	for _, bin := range []string{"evener"} {
		body := fmt.Sprintf("#!/bin/sh\necho %s\n", bin)
		header := &tar.Header{
			Name: filepath.ToSlash(filepath.Join(root, bin)),
			Mode: 0o755,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()

	// A freshly written executable can fail execve with ETXTBSY: os.WriteFile
	// holds the file open for writing, and a sibling parallel test that forks for
	// its own os/exec in that window leaves the child holding the write fd until it
	// execs. syscall.ForkLock is the standard guard — fork/exec takes it for
	// writing, so holding it for reading across the write excludes any concurrent
	// fork. See Go issue #22315. (These tests are -short-skipped, but the full
	// integration suite runs them in parallel.)
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", path, err)
	}
}

// installTestEnv is the environment install and the binary it installs run in:
// this process's, with its own home, none of the host's Evener or provider
// configuration, and no catalog refresh.
func installTestEnv(t *testing.T, home string, extra map[string]string) []string {
	t.Helper()

	overrides := map[string]string{
		"HOME":       home,
		"GOMODCACHE": goEnv(t, "GOMODCACHE"),
		"GOCACHE":    goEnv(t, "GOCACHE"),
		"GOPATH":     goEnv(t, "GOPATH"),
		// The Makefile stages binaries through INSTALL_BUILD_DIR, which
		// defaults to .build/install. The install integration test runs from
		// a temporary tracked-working-tree fixture, so this explicit home
		// path keeps its staging output isolated from other test processes.
		"INSTALL_BUILD_DIR": filepath.Join(home, "install-build"),

		envvars.EVENEROffline.Name: "1",
	}
	maps.Copy(overrides, extra)
	// Removed rather than blanked: Evener refuses some of these when empty.
	hostConfig := loopbackguard.HostConfigEnvVars()
	base := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return slices.ContainsFunc(hostConfig, func(v envvars.Var) bool { return v.Name == key })
	})
	return overlayEnv(base, overrides)
}

func goEnv(t *testing.T, key string) string {
	t.Helper()

	out, err := exec.Command("go", "env", key).Output()
	if err != nil {
		t.Fatalf("go env %s: %v", key, err)
	}
	value := strings.TrimSpace(string(out))
	if value == "" {
		t.Fatalf("go env %s returned empty value", key)
	}
	return value
}

func overlayEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, item := range base {
		key, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		if _, override := overrides[key]; override {
			continue
		}
		out = append(out, item)
	}
	for key, value := range overrides {
		out = append(out, fmt.Sprintf("%s=%s", key, value))
	}
	return out
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
