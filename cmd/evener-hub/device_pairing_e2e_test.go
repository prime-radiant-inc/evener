package hub

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtestenv"
)

func devicePairingBrowserEnv(ctx context.Context, t *testing.T, baseEnv []string, serverURL string, lookupEnv []string) []string {
	t.Helper()
	cache := resolvePlaywrightBrowsersPath(ctx, t, "frontend", "frontend", lookupEnv)
	return applyDevicePairingBrowserEnv(baseEnv, serverURL, cache)
}

func applyDevicePairingBrowserEnv(baseEnv []string, serverURL, browsersPath string) []string {
	env := make([]string, 0, len(baseEnv)+2)
	for _, entry := range baseEnv {
		key, _, _ := strings.Cut(entry, "=")
		if key == "EVENER_PAIRING_E2E_URL" || key == "PLAYWRIGHT_BROWSERS_PATH" {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"EVENER_PAIRING_E2E_URL="+serverURL,
		"PLAYWRIGHT_BROWSERS_PATH="+browsersPath,
	)
}

// Explicit opt-in: this launches the local browser and C toolchain. Ordinary Go
// tests exercise the authority without depending on those workstation tools.
func TestDevicePairingBrowserRoundTrip(t *testing.T) {
	if os.Getenv("EVENER_PAIRING_E2E") != "1" {
		t.Skip("set EVENER_PAIRING_E2E=1 for browser/native interoperability")
	}
	web := NewWebServer(hubcore.WebConfig{AuthToken: "synthetic-pairing-token", HubAddr: "100.64.1.2:9180"})
	server := httptest.NewServer(web.Handler())
	defer server.Close()
	cmd := exec.Command("node", "scripts/check-device-pairing-browser.mjs")
	cmd.Dir = "frontend"
	cmd.Env = devicePairingBrowserEnv(t.Context(), t, os.Environ(), server.URL, tutorialBrowserLookupEnv)
	output, err := cmd.CombinedOutput()
	t.Log(string(output))
	if err != nil {
		t.Fatal(err)
	}
}

// TestDevicePairingBrowserEnvPreservesPlaywrightCache proves that even after
// TestMain redirects HOME and XDG_CACHE_HOME into a throwaway root, the
// pairing browser subprocess receives PLAYWRIGHT_BROWSERS_PATH pointing at the
// caller's Playwright cache while HOME and XDG_CACHE_HOME stay isolated.
func TestDevicePairingBrowserEnvPreservesPlaywrightCache(t *testing.T) {
	if os.Getenv("EVENER_PAIRING_E2E") != "1" {
		t.Skip("set EVENER_PAIRING_E2E=1 for installed Playwright lookup")
	}
	if _, err := os.Stat(filepath.Join("frontend", "node_modules", "playwright-core", "lib", "server", "registry", "index.js")); err != nil {
		t.Skip("frontend/node_modules playwright-core not installed")
	}
	caller := t.TempDir()
	isolated := t.TempDir()
	lookupEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + caller,
		"USERPROFILE=" + caller,
		"LOCALAPPDATA=" + filepath.Join(caller, "local"),
	}
	baseEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(isolated, "home"),
		"XDG_CACHE_HOME=" + filepath.Join(isolated, "cache"),
	}
	got := envMap(devicePairingBrowserEnv(t.Context(), t, baseEnv, "http://127.0.0.1:19180", lookupEnv))

	var wantCache string
	switch runtime.GOOS {
	case "darwin":
		wantCache = filepath.Join(caller, "Library", "Caches", "ms-playwright")
	case "windows":
		wantCache = filepath.Join(caller, "local", "ms-playwright")
	default:
		wantCache = filepath.Join(caller, ".cache", "ms-playwright")
	}
	if got["PLAYWRIGHT_BROWSERS_PATH"] != wantCache {
		t.Fatalf("PLAYWRIGHT_BROWSERS_PATH = %q, want caller cache %q", got["PLAYWRIGHT_BROWSERS_PATH"], wantCache)
	}
	if got["HOME"] != filepath.Join(isolated, "home") || got["XDG_CACHE_HOME"] != filepath.Join(isolated, "cache") {
		t.Fatalf("isolated HOME/XDG_CACHE_HOME leaked: HOME=%q XDG_CACHE_HOME=%q", got["HOME"], got["XDG_CACHE_HOME"])
	}
	if got["EVENER_PAIRING_E2E_URL"] != "http://127.0.0.1:19180" {
		t.Fatalf("EVENER_PAIRING_E2E_URL = %q, want http://127.0.0.1:19180", got["EVENER_PAIRING_E2E_URL"])
	}

	// Verify against the real TestMain-redirected os.Environ() and pre-isolation lookup env.
	live := envMap(devicePairingBrowserEnv(t.Context(), t, os.Environ(), "http://127.0.0.1:19180", tutorialBrowserLookupEnv))
	if live["PLAYWRIGHT_BROWSERS_PATH"] == "" {
		t.Fatal("PLAYWRIGHT_BROWSERS_PATH is empty for TestMain-redirected pairing env")
	}
	if hubtestenv.ContainedIn(testEnv.Root, live["PLAYWRIGHT_BROWSERS_PATH"]) {
		t.Fatalf("PLAYWRIGHT_BROWSERS_PATH = %q resolved inside throwaway testEnv.Root %q", live["PLAYWRIGHT_BROWSERS_PATH"], testEnv.Root)
	}
	if !hubtestenv.ContainedIn(testEnv.Root, live["HOME"]) || !hubtestenv.ContainedIn(testEnv.Root, live["XDG_CACHE_HOME"]) {
		t.Fatalf("HOME/XDG_CACHE_HOME escaped testEnv.Root %q: HOME=%q XDG_CACHE_HOME=%q", testEnv.Root, live["HOME"], live["XDG_CACHE_HOME"])
	}

	// Relative PLAYWRIGHT_BROWSERS_PATH without INIT_CWD resolves from
	// cmd/evener-hub/frontend (matching check-device-pairing-browser.mjs's Dir).
	frontendAbs, err := filepath.Abs("frontend")
	if err != nil {
		t.Fatal(err)
	}
	relEnv := envMap(devicePairingBrowserEnv(t.Context(), t, baseEnv, "http://127.0.0.1:19180", []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + caller,
		"PLAYWRIGHT_BROWSERS_PATH=relative-browsers",
	}))
	wantRel := filepath.Join(frontendAbs, "relative-browsers")
	if relEnv["PLAYWRIGHT_BROWSERS_PATH"] != wantRel {
		t.Fatalf("relative PLAYWRIGHT_BROWSERS_PATH = %q, want %q (resolved from frontend dir)", relEnv["PLAYWRIGHT_BROWSERS_PATH"], wantRel)
	}

	// Explicit INIT_CWD still wins for a relative PLAYWRIGHT_BROWSERS_PATH.
	initCWDEnv := envMap(devicePairingBrowserEnv(t.Context(), t, baseEnv, "http://127.0.0.1:19180", []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + caller,
		"INIT_CWD=" + caller,
		"PLAYWRIGHT_BROWSERS_PATH=relative-browsers",
	}))
	wantInitCWD := filepath.Join(caller, "relative-browsers")
	if initCWDEnv["PLAYWRIGHT_BROWSERS_PATH"] != wantInitCWD {
		t.Fatalf("relative PLAYWRIGHT_BROWSERS_PATH with INIT_CWD = %q, want %q", initCWDEnv["PLAYWRIGHT_BROWSERS_PATH"], wantInitCWD)
	}

	// Absolute PLAYWRIGHT_BROWSERS_PATH is preserved verbatim.
	absCache := filepath.Join(caller, "explicit-browsers")
	absEnv := envMap(devicePairingBrowserEnv(t.Context(), t, baseEnv, "http://127.0.0.1:19180", []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + caller,
		"PLAYWRIGHT_BROWSERS_PATH=" + absCache,
	}))
	if absEnv["PLAYWRIGHT_BROWSERS_PATH"] != absCache {
		t.Fatalf("absolute PLAYWRIGHT_BROWSERS_PATH = %q, want %q", absEnv["PLAYWRIGHT_BROWSERS_PATH"], absCache)
	}
}

func TestDevicePairingBrowserEnvReplacesStaleOverrides(t *testing.T) {
	isolated := t.TempDir()
	baseEnv := []string{
		"HOME=" + filepath.Join(isolated, "home"),
		"XDG_CACHE_HOME=" + filepath.Join(isolated, "cache"),
		"PLAYWRIGHT_BROWSERS_PATH=" + filepath.Join(isolated, "stale"),
		"EVENER_PAIRING_E2E_URL=http://127.0.0.1:1",
	}
	got := envMap(applyDevicePairingBrowserEnv(baseEnv, "http://127.0.0.1:19180", "/caller/.cache/ms-playwright"))
	if got["PLAYWRIGHT_BROWSERS_PATH"] != "/caller/.cache/ms-playwright" {
		t.Fatalf("PLAYWRIGHT_BROWSERS_PATH = %q, want /caller/.cache/ms-playwright", got["PLAYWRIGHT_BROWSERS_PATH"])
	}
	if got["EVENER_PAIRING_E2E_URL"] != "http://127.0.0.1:19180" {
		t.Fatalf("EVENER_PAIRING_E2E_URL = %q, want http://127.0.0.1:19180", got["EVENER_PAIRING_E2E_URL"])
	}
	if got["HOME"] != filepath.Join(isolated, "home") || got["XDG_CACHE_HOME"] != filepath.Join(isolated, "cache") {
		t.Fatalf("HOME/XDG_CACHE_HOME changed: HOME=%q XDG_CACHE_HOME=%q", got["HOME"], got["XDG_CACHE_HOME"])
	}
	if preHome := envMap(tutorialBrowserLookupEnv)["HOME"]; preHome != "" && hubtestenv.ContainedIn(testEnv.Root, preHome) {
		t.Fatalf("tutorialBrowserLookupEnv HOME = %q was captured after hubtestenv.Redirect into %q", preHome, testEnv.Root)
	}

	// Against real TestMain-redirected os.Environ(), applying a caller browser
	// cache path keeps HOME and XDG_CACHE_HOME inside testEnv.Root while
	// forwarding PLAYWRIGHT_BROWSERS_PATH outside it.
	live := envMap(applyDevicePairingBrowserEnv(os.Environ(), "http://127.0.0.1:19180", "/caller/.cache/ms-playwright"))
	if live["PLAYWRIGHT_BROWSERS_PATH"] != "/caller/.cache/ms-playwright" || hubtestenv.ContainedIn(testEnv.Root, live["PLAYWRIGHT_BROWSERS_PATH"]) {
		t.Fatalf("PLAYWRIGHT_BROWSERS_PATH = %q, want caller cache outside %q", live["PLAYWRIGHT_BROWSERS_PATH"], testEnv.Root)
	}
	if !hubtestenv.ContainedIn(testEnv.Root, live["HOME"]) || !hubtestenv.ContainedIn(testEnv.Root, live["XDG_CACHE_HOME"]) {
		t.Fatalf("HOME/XDG_CACHE_HOME escaped testEnv.Root %q: HOME=%q XDG_CACHE_HOME=%q", testEnv.Root, live["HOME"], live["XDG_CACHE_HOME"])
	}
}
