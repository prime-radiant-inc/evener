package hub

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var settingsUIControllerBuild struct {
	once sync.Once
	bin  string
	err  error
}

// settingsUIControllerBinary builds `evener` from the checkout after rebuilding
// cmd/evener-hub/frontend so the embedded SPA is fresh. Cached once per test
// binary and shared by the opt-in tutorial browser tour tests.
func settingsUIControllerBinary(t *testing.T, repoRoot string) string {
	t.Helper()
	settingsUIControllerBuild.once.Do(func() {
		if err := buildFrontendFromTree(repoRoot); err != nil {
			settingsUIControllerBuild.err = err
			return
		}
		dir := filepath.Join(testEnv.Root, "settings-ui-e2e-bin")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			settingsUIControllerBuild.err = fmt.Errorf("create %s: %w", dir, err)
			return
		}
		out := filepath.Join(dir, "evener")
		build := exec.Command("go", "build", "-o", out, "./cmd/evener/")
		build.Dir = repoRoot
		if combined, err := build.CombinedOutput(); err != nil {
			settingsUIControllerBuild.err = fmt.Errorf("build ./cmd/evener/: %w\n%s", err, combined)
			return
		}
		settingsUIControllerBuild.bin = out
	})
	if settingsUIControllerBuild.err != nil {
		t.Fatalf("build the tutorial controller binary: %v", settingsUIControllerBuild.err)
	}
	return settingsUIControllerBuild.bin
}

func buildFrontendFromTree(repoRoot string) error {
	frontendDir := filepath.Join(repoRoot, "cmd", "evener-hub", "frontend")
	build := exec.Command("npm", "run", "build")
	build.Dir = frontendDir
	if combined, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf(
			"build the production frontend (the hub embeds frontend/dist) in %s: %w\n%s\n"+
				"provision the frontend's node_modules first, then run `make build-web`",
			frontendDir, err, combined)
	}
	return nil
}

// assertHubServesBuiltSPA verifies the running hub serves the built SPA rather
// than the placeholder 503 response.
func assertHubServesBuiltSPA(t *testing.T, addr, token string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
	if err != nil {
		t.Fatalf("build the SPA probe request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("probe the hub index at http://%s/: %v", addr, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("read the hub index: %v", err)
	}
	text := string(body)
	if resp.StatusCode == http.StatusServiceUnavailable {
		t.Fatalf("hub is serving the placeholder dist (503) instead of the built SPA; run `make build-web` and rebuild")
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(text, `id="root"`) {
		t.Fatalf("hub index at http://%s/ is not the built SPA (status %d, body %q)", addr, resp.StatusCode, text)
	}
}
