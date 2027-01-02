package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/test/e2e/fakellm"
)

func TestTutorialCheckpointRejectsFailedEvidence(t *testing.T) {
	captureCalled := false
	err := captureCheckpoint([]tourEvidence{{Name: "checker", Passed: false}}, func() error { captureCalled = true; return nil })
	if captureCalled {
		t.Fatal("capture accepted failed evidence")
	}
	if err == nil {
		t.Fatal("failed evidence accepted")
	}
}

func TestTutorialChildEnvironment(t *testing.T) {
	t.Setenv("EVENER_OFFLINE", "0")
	for _, key := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "EVENER_PROVIDERS_CONFIG", "EVENER_CREDENTIALS_CONFIG", "OPENAI_BASE_URL", "ANTHROPIC_BASE_URL", "AWS_SHARED_CREDENTIALS_FILE", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, "canary")
	}
	root := t.TempDir()
	env := tutorialChildEnvironment(t, root)
	child := exec.Command("sh", "-c", `test "$EVENER_OFFLINE" = 1`)
	child.Env = env
	if err := child.Run(); err != nil {
		t.Fatalf("tutorial child must disable registry refresh despite ambient override: %v", err)
	}
	seen := map[string]bool{}
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		seen[key] = true
		if strings.Contains(value, "canary") {
			t.Fatalf("ambient variable leaked: %s", key)
		}
		if key == "HOME" || strings.HasPrefix(key, "XDG_") || key == "TMPDIR" {
			rel, err := filepath.Rel(root, value)
			if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
				t.Fatalf("unowned %s", key)
			}
		}
	}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "TMPDIR"} {
		if !seen[key] {
			t.Fatalf("missing isolated root: %s", key)
		}
	}
}

func TestTutorialCleanupOwnership(t *testing.T) {
	sibling := t.TempDir()
	decoy := filepath.Join(sibling, "keep")
	if err := os.WriteFile(decoy, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	proc := exec.Command("sleep", "120")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proc.Process.Kill(); _ = proc.Wait() }()
	var owned string
	var ownedPID int
	t.Run("owned", func(t *testing.T) {
		owned = tutorialOwnedRoot(t)
		provider, err := fakellm.New()
		if err != nil {
			t.Fatal(err)
		}
		defer provider.Close()
		repo, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		stack := startHubStackWithOptions(t, tutorialProviderConfig(provider.BaseURL()), "fake/"+fakellm.ModelID, filepath.Join(liveStackBinaries(t, repo), "evener"), hubStackOptions{ChildEnv: tutorialChildEnvironment(t, owned)})
		ownedPID = stack.pid
	})
	if proc, err := os.FindProcess(ownedPID); err == nil && proc.Signal(syscall.Signal(0)) == nil {
		t.Fatal("owned hub survived cleanup")
	}

	if _, err := os.Stat(owned); !os.IsNotExist(err) {
		t.Fatal("owned root remains")
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Fatal(err)
	}
	if err := proc.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal("sibling process stopped", err)
	}
}

type tourCase struct{ Scenario, Surface string }

func TestTutorialCheckpointRecordsEvidence(t *testing.T) {
	out := t.TempDir()
	t.Setenv("EVENER_TUTORIAL_OUT", out)
	checkpoint(t, "entry", []tourEvidence{{Name: "independent-oracle", Passed: true}}, func() error { return nil })
	body, err := os.ReadFile(filepath.Join(out, "entry.evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	var evidence []struct {
		Name   string `json:"name"`
		Passed bool   `json:"passed"`
	}
	if err := json.Unmarshal(body, &evidence); err != nil {
		t.Fatal(err)
	}
	if len(evidence) != 1 || evidence[0].Name != "independent-oracle" || !evidence[0].Passed {
		t.Fatal("missing checkpoint evidence")
	}
}

type tourEvidence struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
}

func captureCheckpoint(evidence []tourEvidence, capture func() error) error {
	if len(evidence) == 0 {
		return errors.New("checkpoint has no evidence")
	}
	for _, e := range evidence {
		if !e.Passed {
			return fmt.Errorf("failed evidence: %s", e.Name)
		}
	}
	return capture()
}
func checkpoint(t *testing.T, id string, evidence []tourEvidence, capture func() error) {
	t.Helper()
	if err := captureCheckpoint(evidence, capture); err != nil {
		t.Fatalf("checkpoint %s: %v", id, err)
	}
	if out := os.Getenv("EVENER_TUTORIAL_OUT"); out != "" {
		body, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, id+".evidence.json"), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("checkpoint %s passed", id)
}
func tutorialChildEnvironment(t *testing.T, root string) []string {
	t.Helper()
	base := filepath.Join(root, "host-temp")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	return []string{"PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "HOME=" + root, "EVENER_OFFLINE=1", "EVENER_HOST_TEMP_BASES=" + base,
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"), "XDG_STATE_HOME=" + filepath.Join(root, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(root, "cache"), "XDG_DATA_HOME=" + filepath.Join(root, "data"),
		"TMPDIR=" + root, "PYTHONDONTWRITEBYTECODE=1"}
}
func TestTutorialTours(t *testing.T) {
	if os.Getenv("EVENER_TUTORIAL_TOURS") != "1" {
		t.Skip("opt-in tutorial tours")
	}
	if testing.Short() {
		t.Fatal("explicit tours cannot run with -short")
	}
	tc := tourCase{Scenario: os.Getenv("EVENER_TUTORIAL_SCENARIO"), Surface: os.Getenv("EVENER_TUTORIAL_SURFACES")}
	out := os.Getenv("EVENER_TUTORIAL_OUT")
	if out == "" {
		t.Fatal("candidate directory required")
	}
	runTour(t, tc, out)
}
func runTour(t *testing.T, tc tourCase, candidateDir string) {
	if (tc.Scenario != "receipt" && tc.Scenario != "daily" && tc.Scenario != "configuration" && tc.Scenario != "extensions") || (tc.Surface != "cli" && tc.Surface != "web") {
		t.Fatal("unsupported tutorial row", tc)
	}
	coverage := "receipt-repair"
	if tc.Scenario == "extensions" {
		coverage = "local-extensions-stdio"
		if tc.Surface == "cli" {
			runExtensionsCLI(t, candidateDir)
		} else {
			runExtensionsWeb(t, candidateDir)
		}
	} else if tc.Scenario == "configuration" {
		coverage = "effective-launch-bounds"
		if tc.Surface == "cli" {
			runConfigCLI(t, candidateDir)
		} else {
			runConfigWeb(t, candidateDir)
		}
	} else if tc.Scenario == "daily" {
		if tc.Surface == "cli" {
			coverage = "sequential-resume"
			runDailyCLI(t, candidateDir)
		} else {
			coverage = "interactive-turn-controls"
			runDailyWeb(t, candidateDir)
		}
	} else if tc.Surface == "cli" {
		runReceiptCLI(t, candidateDir)
	} else {
		runReceiptWeb(t, candidateDir)
	}
	body, err := json.Marshal(map[string]any{"scenario": tc.Scenario, "surface": tc.Surface, "coverage": coverage, "executed": true, "passed": true, "checkpoints": []string{"entry", "action", "verified"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidateDir, "result.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
}

// A tour that captures needs a fixed-width path under /tmp: it keeps CLI
// prompt-size diagnostics reproducible without rewriting observed output. Every
// other run takes the test's temp dir, which the gate keeps in memory: a hub
// syncs dozens of files before it listens, and on a runner's busy disk that
// outlasts the wait for it. Only this minted root is registered for cleanup.
func tutorialOwnedRoot(t *testing.T) string {
	t.Helper()
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		t.Fatal(err)
	}
	parent := os.TempDir()
	if os.Getenv("EVENER_TUTORIAL_TOURS") == "1" {
		parent = "/tmp"
	}
	root := filepath.Join(parent, fmt.Sprintf("evener-tutorial-%x", id))
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Under a long root the hub's socket sits in a directory of its own in
		// /tmp, which a killed hub leaves behind.
		if socket, err := os.Readlink(filepath.Join(root, "state", "evener", "hub.sock")); err == nil {
			_ = os.Remove(socket)
			_ = os.Remove(filepath.Dir(socket))
		}
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	return root
}

// TestMain redirects HOME and XDG roots. Preserve only browser lookup inputs,
// not provider credentials or Node options, before that isolation takes effect.
var tutorialBrowserLookupEnv = tutorialBrowserLookupEnvironment()

func tutorialBrowserLookupEnvironment() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "USERPROFILE", "XDG_CACHE_HOME", "LOCALAPPDATA", "SYSTEMROOT",
		"PLAYWRIGHT_BROWSERS_PATH", "npm_config_playwright_browsers_path", "npm_package_config_playwright_browsers_path",
		"INIT_CWD", "npm_config_init_cwd", "npm_package_config_init_cwd"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// resolvePlaywrightBrowsersPath resolves Playwright's browser cache directory
// from pre-isolation caller env using the playwright-core installed under
// treeDir (e.g. "../../docs-site" or "frontend"). When workDir is non-empty,
// the lookup runs in that directory so a relative PLAYWRIGHT_BROWSERS_PATH
// without INIT_CWD resolves against the same directory as the browser runner.
func resolvePlaywrightBrowsersPath(ctx context.Context, t *testing.T, treeDir, workDir string, lookupEnv []string) string {
	t.Helper()
	registryFile, err := filepath.Abs(filepath.Join(treeDir, "node_modules", "playwright-core", "lib", "server", "registry", "index.js"))
	if err != nil {
		t.Fatalf("resolve playwright-core registry path (%s): %v", treeDir, err)
	}
	// Use the installed Playwright's own registry: defaults, relative paths and
	// the hermetic "0" setting must resolve exactly as they do before isolation.
	lookup := exec.CommandContext(ctx, "node", "-e", `process.stdout.write(require(process.argv[1]).registryDirectory)`, registryFile)
	lookup.Dir = workDir
	lookup.Env = lookupEnv
	cache, err := lookup.Output()
	if err != nil {
		t.Fatalf("resolve Playwright browser cache (%s): %v", treeDir, err)
	}
	return string(cache)
}

func tutorialDriverEnvironment(ctx context.Context, t *testing.T, root string, lookupEnv []string) []string {
	t.Helper()
	cache := resolvePlaywrightBrowsersPath(ctx, t, "../../docs-site", "", lookupEnv)
	return append(tutorialChildEnvironment(t, root), "PLAYWRIGHT_BROWSERS_PATH="+cache)
}

// The driver receives private control data over pipes, never argv or candidates.
type tutorialDriver struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	encode *json.Encoder
	decode *json.Decoder
	id     int
	waited bool
}

func openTutorialDriver(ctx context.Context, t *testing.T, args map[string]any) *tutorialDriver {
	t.Helper()
	// Keep the deadline, but let cleanup close stdin before killing the driver
	// when a scenario assertion fails and cancels its observer context.
	deadline, _ := ctx.Deadline()
	driverCtx, cancel := context.WithDeadline(context.Background(), deadline)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(driverCtx, "node", "../../docs-site/scripts/tours/driver.mjs")
	cmd.Env = tutorialDriverEnvironment(driverCtx, t, t.TempDir(), tutorialBrowserLookupEnv)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = io.Discard // Browser diagnostics can contain private URLs.
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	d := &tutorialDriver{cmd: cmd, input: input, encode: json.NewEncoder(input), decode: json.NewDecoder(output)}
	t.Cleanup(func() {
		if d.waited {
			return
		}
		_ = input.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Error("tutorial driver exit:", err)
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("tutorial driver did not close")
		}
	})
	d.act(t, "open", args)
	return d
}
func (d *tutorialDriver) act(t *testing.T, action string, args any) json.RawMessage {
	t.Helper()
	d.id++
	if err := d.encode.Encode(map[string]any{"id": d.id, "action": action, "args": args}); err != nil {
		t.Fatal("driver input:", err)
	}
	var reply struct {
		ID   int             `json:"id"`
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if err := d.decode.Decode(&reply); err != nil {
		t.Fatal("driver reply:", err)
	}
	if reply.ID != d.id {
		t.Fatalf("web driver %s reply ID mismatch", action)
	}
	if !reply.OK {
		var failure struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(reply.Data, &failure); err != nil {
			t.Fatal("invalid driver failure reply")
		}
		t.Fatalf("web driver %s failed: %s", action, failure.Error)
	}
	if action == "close" {
		_ = d.input.Close()
		err := d.cmd.Wait()
		d.waited = true
		if err != nil {
			t.Fatal("tutorial driver exit:", err)
		}
	}
	return reply.Data
}
func (d *tutorialDriver) capture(t *testing.T, out, id string) func() error {
	return func() error {
		d.act(t, "capture", map[string]any{"id": id})
		f, err := os.Open(filepath.Join(out, id+".png"))
		if err != nil {
			return err
		}
		defer f.Close()
		img, err := png.Decode(f)
		if err != nil {
			return err
		}
		if img.Bounds().Dx() != 1280 || img.Bounds().Dy() != 900 {
			return errors.New("wrong screenshot dimensions")
		}
		return nil
	}
}

func TestTutorialBrowserCacheEnvironment(t *testing.T) {
	if os.Getenv("EVENER_TUTORIAL_TOURS") != "1" {
		t.Skip("opt-in installed Playwright lookup")
	}
	// Not parallel: each case sets the caller environment before capturing it.
	for _, mode := range []string{"default", "explicit", "relative", "hermetic", "npm-config", "relative-xdg"} {
		t.Run(mode, func(t *testing.T) {
			caller := t.TempDir()
			settings := map[string]string{
				"PATH": os.Getenv("PATH"), "HOME": caller, "USERPROFILE": caller,
				"LOCALAPPDATA": filepath.Join(caller, "local"), "INIT_CWD": caller,
			}
			for _, key := range []string{"PLAYWRIGHT_BROWSERS_PATH", "npm_config_playwright_browsers_path", "npm_package_config_playwright_browsers_path", "XDG_CACHE_HOME", "npm_config_init_cwd", "npm_package_config_init_cwd"} {
				t.Setenv(key, "")
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "explicit":
				settings["PLAYWRIGHT_BROWSERS_PATH"] = filepath.Join(caller, "browser cache")
			case "relative":
				settings["PLAYWRIGHT_BROWSERS_PATH"] = "relative cache"
			case "hermetic":
				settings["PLAYWRIGHT_BROWSERS_PATH"] = "0"
			case "npm-config":
				settings["npm_config_playwright_browsers_path"] = "npm cache"
			case "relative-xdg":
				settings["XDG_CACHE_HOME"] = "relative xdg"
			}
			var callerEnv []string
			for key, value := range settings {
				t.Setenv(key, value)
				callerEnv = append(callerEnv, key+"="+value)
			}
			for _, key := range []string{"OPENAI_API_KEY", "EVENER_CREDENTIALS_CONFIG", "HTTPS_PROXY", "NODE_OPTIONS"} {
				t.Setenv(key, "browser-environment-canary")
			}
			// The public API is an independent consumer, not the registry export
			// used to carry the cache across the isolation boundary.
			executable := func(env []string) string {
				t.Helper()
				cmd := exec.CommandContext(context.Background(), "node", "-e", `process.stdout.write(require('../../docs-site/node_modules/playwright').chromium.executablePath())`)
				cmd.Env = env
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("query Playwright executable: %v", err)
				}
				return string(out)
			}
			want := executable(callerEnv)
			root := t.TempDir()
			env := tutorialDriverEnvironment(context.Background(), t, root, tutorialBrowserLookupEnvironment())
			if got := executable(env); got != want {
				t.Fatalf("isolated executable = %q, caller executable = %q", got, want)
			}
			for _, entry := range env {
				key, value, _ := strings.Cut(entry, "=")
				if strings.Contains(value, "browser-environment-canary") {
					t.Fatalf("caller variable leaked: %s", key)
				}
				if key == "HOME" || strings.HasPrefix(key, "XDG_") || key == "TMPDIR" {
					rel, err := filepath.Rel(root, value)
					if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						t.Fatalf("unowned child root: %s", key)
					}
				}
			}
		})
	}
}

// A held provider request proves a live launch, not that OriginalPrompt has
// reached meta.json. Holding the external naming reply makes that gap stable.
func TestTutorialConfigRunningIdentityBeforePromptSave(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a real hub and daemon")
	}
	p, stack, _ := dailyStack(t, false)
	release := p.HoldNamer()
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)
	if err := os.WriteFile(filepath.Join(stack.workDir, "input.json"), []byte(configInput), 0600); err != nil {
		t.Fatal(err)
	}
	// The second launch shares a workspace with the completed first one.
	// Selecting a stale list row instead of the held active session must fail.
	for _, rounds := range []int{1, 4} {
		prompt := "config-identity-7c924b-" + strconv.Itoa(rounds)
		started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
			Harness: "evener", CWD: stack.workDir, Model: stack.model,
			Input:           []appwire.InputItem{{Type: "text", Text: prompt}},
			LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off", MaxRounds: &rounds},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancelShutdown()
			if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: started.Thread.Evener.Ref}); err != nil {
				t.Error(err)
			}
		})
		call := dailyNext(ctx, t, p)
		if dailyUserCount(call, prompt) != 1 {
			t.Fatal("provider did not receive launch input")
		}
		awaitActiveTurn(ctx, t, client, started.Thread.Evener.Ref, "")
		state := filepath.Join(stack.home, "state")
		disk, _ := configMeta(t, state, started.Thread.SessionID)
		if disk.OriginalPrompt != "" {
			t.Fatalf("expected pre-input disk snapshot, got %+v", disk)
		}
		t.Logf("live session exists and is active, disk OriginalPrompt=%q", disk.OriginalPrompt)
		thread := configRunningThread(ctx, t, client, stack.workDir, prompt, call)
		meta, _ := configMeta(t, state, thread.SessionID)
		if meta.ID != started.Thread.SessionID || meta.Config.MaxToolRoundsPerInput != rounds {
			t.Fatal("wrong effective launch")
		}
		stopScript := configScript(ctx, t, p, call)
		awaitThread(ctx, t, client, started.Thread.Evener.Ref, "completed", func(thread appwire.Thread) bool {
			return thread.Evener.ActiveTurnID == "" && thread.Status.Type != "active"
		})
		stopScript()
		configOutcome(t, state, stack.workDir, thread.SessionID, prompt, rounds)
	}
}

func TestTutorialConfigEffectiveLaunch(t *testing.T) {
	runTour(t, tourCase{Scenario: "configuration", Surface: "cli"}, t.TempDir())
}

const configPrompt = "Read input.json, then write forbidden.json with the same content."
const configInput = "{\"value\":42}\n"

func configToolCatalogue(t *testing.T, call *fakellm.Call) {
	t.Helper()
	available := map[string]bool{}
	tools, _ := call.Body["tools"].([]any)
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		name, _ := fn["name"].(string)
		available[name] = true
	}
	for _, name := range []string{"read_file", "write_file", "edit_file", "shell", "communicate"} {
		if !available[name] {
			t.Fatalf("configuration tool not advertised: %s", name)
		}
	}
}

func configProvider(t *testing.T) (*fakellm.Server, string) {
	t.Helper()
	p, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p, tutorialProviderConfig(p.BaseURL())
}

// Identify the launch while its first request is held. OriginalPrompt in the
// disk snapshot can still be empty until naming or the input's autosave finishes.
func configRunningThread(ctx context.Context, t *testing.T, client *appwire.Client, work, prompt string, call *fakellm.Call) appwire.Thread {
	t.Helper()
	if dailyUserCount(call, prompt) != 1 {
		t.Fatal("configuration provider request did not carry launch input")
	}
	work, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	list, err := clientRequest[appwire.ThreadListResponse](ctx, client, appwire.MethodThreadList, appwire.ThreadListParams{})
	if err != nil {
		t.Fatal(err)
	}
	var found appwire.Thread
	for _, thread := range list.Data {
		cwd, err := filepath.EvalSymlinks(thread.CWD)
		if err != nil || cwd != work {
			continue
		}
		read, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: thread.Evener.Ref})
		if err != nil {
			t.Fatal(err)
		}
		thread = read.Thread
		if thread.Evener.ActiveTurnID == "" || thread.Status.Type != "active" {
			continue
		}
		if found.SessionID != "" {
			t.Fatal("multiple active configuration sessions")
		}
		found = thread
	}
	if found.SessionID == "" || found.Evener.Ref == "" {
		t.Fatal("active configuration session missing")
	}
	return found
}

func configMeta(t *testing.T, root, sessionID string) (schema.SessionMeta, string) {
	t.Helper()
	return configFindMeta(t, root, func(meta schema.SessionMeta) bool { return meta.ID == sessionID })
}

func configFindMeta(t *testing.T, root string, matches func(schema.SessionMeta) bool) (schema.SessionMeta, string) {
	t.Helper()
	var found schema.SessionMeta
	var pathFound string
	err := walkSessionFiles(root, schema.SessionMetaSuffix, func(path string, b []byte) error {
		var meta schema.SessionMeta
		if err := json.Unmarshal(b, &meta); err != nil {
			return err
		}
		if matches(meta) {
			if pathFound != "" {
				return errors.New("multiple configuration sessions")
			}
			found, pathFound = meta, path
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if pathFound == "" {
		t.Fatal("configuration session metadata absent")
	}
	if found.ProfileID != "fake" || found.Model != fakellm.ModelID {
		t.Fatal("effective model differs")
	}
	return found, pathFound
}

func configOutcome(t *testing.T, root, work, sessionID, prompt string, rounds int) {
	t.Helper()
	// CLI callers wait for process exit, web callers observe the held turn
	// becoming inactive. Both barriers follow processOneInput's deferred save.
	meta, path := configFindMeta(t, root, func(meta schema.SessionMeta) bool {
		if sessionID != "" {
			return meta.ID == sessionID
		}
		return meta.OriginalPrompt == prompt
	})
	if meta.OriginalPrompt != prompt {
		t.Fatal("completed session prompt differs")
	}
	b, err := os.ReadFile(strings.TrimSuffix(path, ".meta.json") + ".transcript.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	reads, writes := 0, 0
	for line := range bytes.SplitSeq(bytes.TrimSpace(b), []byte("\n")) {
		var entry transcript.Entry
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		for _, part := range entry.Turn.Message.Content {
			if result := part.ToolResult; result != nil {
				var expectedExit *int
				if result.Name == "shell" {
					zero := 0
					expectedExit = &zero
				}
				if !tutorialToolEvidence(*result, expectedExit).Passed {
					t.Fatalf("failed configuration tool %s: %+v", result.Name, result)
				}
				switch result.Name {
				case "read_file":
					reads++
				case "shell":
					writes++
				}
			}
		}
	}
	effectiveRounds := meta.Config.MaxToolRoundsPerInput
	if rounds == 1 {
		if effectiveRounds != 1 || reads != 1 || writes != 0 {
			t.Fatalf("round limit not applied: effective=%d reads=%d writes=%d", effectiveRounds, reads, writes)
		}
		if _, err := os.Stat(filepath.Join(work, "forbidden.json")); !os.IsNotExist(err) {
			t.Fatal("forbidden path exists or cannot be checked", err)
		}
	} else {
		if effectiveRounds != rounds || reads != 1 || writes != 1 {
			t.Fatalf("larger bound did not allow work: effective=%d reads=%d writes=%d", effectiveRounds, reads, writes)
		}
		content, err := os.ReadFile(filepath.Join(work, "forbidden.json"))
		if err != nil || string(content) != configInput {
			t.Fatal("allowed file differs", err)
		}
	}
	t.Logf("effective rounds=%d, recorded reads=%d writes=%d, independent file check passed", effectiveRounds, reads, writes)
}

// Both limits receive the same script. The runtime, not this provider script,
// must prevent the second tool round at a one-round bound.
func configScript(parent context.Context, t *testing.T, p *fakellm.Server, first *fakellm.Call) func() {
	t.Helper()
	configToolCatalogue(t, first)
	if first.Body["model"] != fakellm.ModelID {
		t.Fatal("wrong invocation model")
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan error, 1)
	go func() {
		first.RespondToolCall("read_file", map[string]any{"file_path": "input.json", "intent": "Reading configuration fixture"})
		for _, step := range []struct {
			name string
			args map[string]any
		}{
			{"shell", map[string]any{"command": "cp input.json forbidden.json", "intent": "Writing configuration fixture"}},
			{"communicate", communicateArgs("Copied input.json to forbidden.json.")},
		} {
			call, err := p.Next(ctx.Done())
			if err != nil {
				if ctx.Err() != nil {
					err = nil
				}
				done <- err
				return
			}
			call.RespondToolCall(step.name, step.args)
		}
		done <- nil
	}()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(stop)
	return stop
}

func runConfigCLI(t *testing.T, out string) {
	p, providers := configProvider(t)
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(liveStackBinaries(t, repo), "evener")
	stack := startHubStackWithOptions(t, providers, "fake/"+fakellm.ModelID, bin, hubStackOptions{ChildEnv: tutorialChildEnvironment(t, tutorialOwnedRoot(t))})
	env := tutorialChildEnvironment(t, stack.home)
	if err := os.WriteFile(filepath.Join(stack.workDir, "input.json"), []byte(configInput), 0600); err != nil {
		t.Fatal(err)
	}
	capture := func(id string, records []commandRecord) func() error {
		return func() error {
			return writeTutorialCommandRecords(filepath.Join(out, id+".json"), records)
		}
	}
	var records []commandRecord
	for _, rounds := range []int{1, 4} {
		func() {
			prompt := configPrompt + " Bound " + strconv.Itoa(rounds) + "."
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			args := []string{bin, "--model", "fake/" + fakellm.ModelID, "--max-rounds", strconv.Itoa(rounds), "--sandbox", "off", prompt}
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Dir = stack.workDir
			cmd.Env = env
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				cancel()
				t.Fatal(err)
			}
			done := false
			defer func() {
				if !done {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
				cancel()
			}()
			// Observe the effective launch while the first provider request is held.
			call, err := p.Next(ctx.Done())
			if err != nil {
				t.Fatal(err)
			}
			configToolCatalogue(t, call)
			if call.Body["model"] != fakellm.ModelID {
				t.Fatal("CLI model flag did not reach effective launch")
			}
			// One-shot CLI has no live RPC identity. Check the round bound and
			// persisted prompt after cmd.Wait, never at this provider boundary.
			if rounds == 1 {
				input := recordCommand(t, stack.workDir, env, "cat", "input.json")
				input.CwdLabel = "configuration-workspace"
				checkpoint(t, "entry", []tourEvidence{{"effective launch", true}, {"input read", input.ExitCode == 0}}, capture("entry", []commandRecord{input}))
			}
			stopScript := configScript(ctx, t, p, call)
			err = cmd.Wait()
			done = true
			stopScript()
			cancel()
			expectedExit := 0
			if rounds == 1 {
				expectedExit = 1
			}
			if cmd.ProcessState.ExitCode() != expectedExit {
				t.Fatalf("configuration CLI failed: %v: %s", err, redactHubStackLog(stderr.Bytes()))
			}
			configOutcome(t, filepath.Join(stack.home, "state"), stack.workDir, "", prompt, rounds)
			records = append(records, commandRecord{Argv: args, CwdLabel: "configuration-workspace", Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: expectedExit, Owned: &transcriptOwned{Executable: bin, Paths: []string{stack.workDir, stack.home}}})
			id := "action"
			if rounds > 1 {
				id = "verified"
			}
			checkpoint(t, id, []tourEvidence{{"effective bound and file effects", true}}, capture(id, records))
		}()
	}
}

func runConfigWeb(t *testing.T, out string) {
	p, stack, _ := dailyStack(t, true)
	other := filepath.Join(tutorialOwnedRoot(t), "other-project")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	other, err := filepath.EvalSymlinks(other)
	if err != nil {
		t.Fatal(err)
	}
	env := tutorialChildEnvironment(t, stack.home)
	if r := recordCommand(t, other, env, "git", "init"); r.ExitCode != 0 {
		t.Fatal("other project git init")
	}
	if err := os.WriteFile(filepath.Join(stack.workDir, "input.json"), []byte(configInput), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	observer := stack.dialRPC(ctx, t)
	resolve := func(work string) appwire.LaunchConfigResolved {
		value, err := clientRequest[appwire.LaunchConfigResolved](ctx, observer, appwire.MethodEvenerLaunchResolve, appwire.LaunchConfigResolveParams{CWD: work})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	original := resolve(stack.workDir)
	if original.Effective.MaxRounds != nil && *original.Effective.MaxRounds != -1 {
		t.Fatal("unexpected initial round limit")
	}
	url := "http://" + stack.addr
	assertHubServesBuiltSPA(t, stack.addr, stack.token)
	driver := openTutorialDriver(ctx, t, map[string]any{"url": url, "authURL": url + "/auth/" + stack.token, "workspace": stack.workDir, "workspaces": []string{other}, "model": stack.model, "scenario": "configuration", "viewport": map[string]int{"width": 1280, "height": 900}, "outputDir": out})
	// A real session makes the second project reachable from the sidebar. No
	// settings route or project layer is seeded to manufacture that entry.
	const otherPrompt = "CONFIG_OTHER_PROJECT_61d"
	driver.act(t, "start", map[string]any{"prompt": otherPrompt, "workspace": other})
	otherCall := dailyNext(ctx, t, p)
	otherThread := configRunningThread(ctx, t, observer, other, otherPrompt, otherCall)
	otherCall.RespondToolCall("communicate", communicateArgs("CONFIG_OTHER_DONE_61d"))
	awaitThread(ctx, t, observer, otherThread.Evener.Ref, "other project available", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != "active"
	})
	oldPrompt := "Keep this original session active while project defaults change."
	driver.act(t, "start", map[string]any{"prompt": oldPrompt, "workspace": stack.workDir})
	held := dailyNext(ctx, t, p)
	state := filepath.Join(stack.home, "state")
	oldThread := configRunningThread(ctx, t, observer, stack.workDir, oldPrompt, held)
	oldMeta, _ := configMeta(t, state, oldThread.SessionID)
	if oldMeta.Config.MaxToolRoundsPerInput != -1 {
		t.Fatalf("initial effective rounds=%d", oldMeta.Config.MaxToolRoundsPerInput)
	}
	oldRef := oldThread.Evener.Ref
	active := func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID != "" && thread.Status.Type == "active"
	}
	awaitThread(ctx, t, observer, oldRef, "original session active", active)
	checkpoint(t, "entry", []tourEvidence{{"original unlimited effective session", true}}, driver.capture(t, out, "entry"))
	configure := func(work string, n int) {
		data := driver.act(t, "configure", map[string]any{"scope": "project", "field": "max_rounds", "value": n, "workspace": work})
		var result struct {
			Events []struct {
				Kind    string `json:"kind"`
				Trusted bool   `json:"trusted"`
				Visible bool   `json:"visible"`
			} `json:"events"`
		}
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal("invalid configuration driver data")
		}
		var kinds []string
		for _, event := range result.Events {
			if !event.Trusted || !event.Visible {
				t.Fatal("configuration navigation event was not a visible browser activation")
			}
			kinds = append(kinds, event.Kind)
		}
		if !reflect.DeepEqual(kinds, []string{"menu", "project", "edit"}) {
			t.Fatalf("configuration browser navigation events=%v, want menu, project, edit", kinds)
		}
		layer, err := clientRequest[appwire.LaunchConfigLayer](ctx, observer, appwire.MethodEvenerLaunchGetLayer, appwire.LaunchConfigGetLayerParams{CWD: work, Layer: "project"})
		if err != nil {
			t.Fatal(err)
		}
		resolved := resolve(work)
		if layer.MaxRounds == nil || *layer.MaxRounds != n || resolved.Effective.MaxRounds == nil || *resolved.Effective.MaxRounds != n || resolved.Provenance["max_rounds"] != "project" {
			got, _ := json.Marshal(map[string]any{"layer": layer.MaxRounds, "effective": resolved.Effective.MaxRounds, "provenance": resolved.Provenance["max_rounds"]})
			t.Fatalf("project UI save not persisted/resolved: want=%d got=%s", n, got)
		}
	}
	configure(other, 7)
	if !reflect.DeepEqual(original, resolve(stack.workDir)) {
		t.Fatal("other project save changed target workspace")
	}
	configure(stack.workDir, 1)
	if got := resolve(other); got.Effective.MaxRounds == nil || *got.Effective.MaxRounds != 7 {
		t.Fatal("target save changed other project")
	}
	unchanged, _ := configMeta(t, state, oldThread.SessionID)
	if !reflect.DeepEqual(oldMeta.Config, unchanged.Config) {
		t.Fatal("save rewrote existing effective session")
	}
	awaitThread(ctx, t, observer, oldRef, "original remains active after save", active)
	checkpoint(t, "action", []tourEvidence{{"saved project limit and scope isolation", true}, {"old active launch unchanged", true}}, driver.capture(t, out, "action"))
	held.RespondToolCall("communicate", communicateArgs("Original launch settings stayed unchanged."))
	awaitThread(ctx, t, observer, oldRef, "original completed", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != "active"
	})
	for _, rounds := range []int{1, 4} {
		if rounds > 1 {
			configure(stack.workDir, rounds)
		}
		prompt := configPrompt + " Bound " + strconv.Itoa(rounds) + "."
		driver.act(t, "start", map[string]any{"prompt": prompt, "workspace": stack.workDir})
		call := dailyNext(ctx, t, p)
		thread := configRunningThread(ctx, t, observer, stack.workDir, prompt, call)
		meta, _ := configMeta(t, state, thread.SessionID)
		if meta.Config.MaxToolRoundsPerInput != rounds {
			t.Fatal("new session did not inherit project bound")
		}
		ref := thread.Evener.Ref
		stopScript := configScript(ctx, t, p, call)
		awaitThread(ctx, t, observer, ref, "bounded session completed", func(thread appwire.Thread) bool {
			return thread.Evener.ActiveTurnID == "" && thread.Status.Type != "active"
		})
		stopScript()
		configOutcome(t, state, stack.workDir, thread.SessionID, prompt, rounds)
	}
	checkpoint(t, "verified", []tourEvidence{{"new effective bounds and independent file effects", true}}, driver.capture(t, out, "verified"))
	driver.act(t, "close", nil)
}

// The independent oracle rejects a missing or repeated effect even when a
// provider has reported success. Nonces are data, not model-facing prose.
func TestTutorialDailyQueueEffects(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		body  string
		valid bool
	}{
		{"once", `{"nonce":"a91e","receipts":["a91e"]}`, true},
		{"missing", `{"nonce":"a91e","receipts":[]}`, false},
		{"duplicate", `{"nonce":"a91e","receipts":["a91e","a91e"]}`, false},
		{"wrong nonce", `{"nonce":"b92f","receipts":["b92f"]}`, false},
		{"absent", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "queued.json")
			if tc.body != "" {
				if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := dailyEffectOracle(path, "a91e"); (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
}

type dailyEffect struct {
	Nonce    string   `json:"nonce"`
	Receipts []string `json:"receipts"`
}

func dailyEffectOracle(path, nonce string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var effect dailyEffect
	if err := json.Unmarshal(b, &effect); err != nil {
		return err
	}
	if effect.Nonce != nonce || len(effect.Receipts) != 1 || effect.Receipts[0] != nonce {
		return errors.New("incorrect effect receipt")
	}
	return nil
}

// All provider discovery remains inside the owned HTTP boundary, including
// the otherwise keyless Ollama probe.
func dailyStack(t *testing.T, web bool) (*fakellm.Server, hubStack, string) {
	t.Helper()
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	var bin string
	if web {
		bin = settingsUIControllerBinary(t, repo)
	} else {
		bin = filepath.Join(liveStackBinaries(t, repo), "evener")
	}
	config := tutorialProviderConfig(provider.BaseURL())
	stack := startHubStackWithOptions(t, config, "fake/"+fakellm.ModelID, bin, hubStackOptions{ChildEnv: tutorialChildEnvironment(t, tutorialOwnedRoot(t))})
	stack.workDir, err = filepath.EvalSymlinks(stack.workDir)
	if err != nil {
		t.Fatal(err)
	}
	if r := recordCommand(t, stack.workDir, tutorialChildEnvironment(t, stack.home), "git", "init"); r.ExitCode != 0 {
		t.Fatal("workspace git init")
	}
	return provider, stack, bin
}

func dailyNext(ctx context.Context, t *testing.T, provider *fakellm.Server) *fakellm.Call {
	t.Helper()
	call, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	if call.Body["model"] != fakellm.ModelID {
		t.Fatal("unexpected provider model")
	}
	return call
}

// Count only user-role data in this request, not assistant echoes or tool output.
func dailyUserCount(call *fakellm.Call, nonce string) int {
	count := 0
	messages, _ := call.Body["messages"].([]any)
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if message["role"] != "user" {
			continue
		}
		if text, ok := message["content"].(string); ok {
			count += strings.Count(text, nonce)
		}
		parts, _ := message["content"].([]any)
		for _, raw := range parts {
			part, _ := raw.(map[string]any)
			if part["type"] == "text" {
				text, _ := part["text"].(string)
				count += strings.Count(text, nonce)
			}
		}
	}
	return count
}

func dailyWrite(ctx context.Context, t *testing.T, provider *fakellm.Server, call *fakellm.Call, name, nonce string) *fakellm.Call {
	t.Helper()
	// Append rather than overwrite: a duplicate execution leaves two receipts
	// and is rejected by the independent file oracle.
	command := fmt.Sprintf(`python3 -c 'import json,pathlib; p=pathlib.Path(%q); d=json.loads(p.read_text()) if p.exists() else {"nonce":%q,"receipts":[]}; d["receipts"].append(%q); p.write_text(json.dumps(d))'`, name, nonce, nonce)
	id := call.ToolCallID()
	call.RespondToolCall(receiptCommandTool(t, call), map[string]any{"command": command, "mode": "foreground", "intent": "Recording the requested daily-work effect"})
	next := dailyNext(ctx, t, provider)
	requireReceiptTool(t, next, id)
	return next
}

func dailyWorkspaceMatches(work, workspace string) (bool, error) {
	cwd, err := filepath.EvalSymlinks(work)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return cwd == workspace, nil
}

func TestTutorialDailyWorkspaceMatches(t *testing.T) {
	root := t.TempDir()
	workspace, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path     string
		match, wantErr bool
	}{
		{"owned", root, true, false},
		{"unrelated", t.TempDir(), false, false},
		{"missing", filepath.Join(root, "missing"), false, false},
		{"invalid parent", filepath.Join(file, "child"), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match, err := dailyWorkspaceMatches(tc.path, workspace)
			if match != tc.match || (err != nil) != tc.wantErr {
				t.Fatalf("match=%v error=%v, want match=%v error=%v", match, err, tc.match, tc.wantErr)
			}
		})
	}
}

func dailyTranscript(t *testing.T, root, workspace string) (transcript.Header, []transcript.Entry) {
	t.Helper()
	var header transcript.Header
	var entries []transcript.Entry
	err := walkSessionFiles(root, schema.SessionTranscriptSuffix, func(_ string, b []byte) error {
		lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
		h, err := transcript.DecodeHeader(lines[0])
		if err != nil {
			return err
		}
		matches, err := dailyWorkspaceMatches(h.WorkingDir, workspace)
		if err != nil {
			return err
		}
		if !matches {
			return nil
		}
		if header.SessionID != "" {
			return errors.New("multiple owned sessions")
		}
		if h.ProfileID != "fake" || h.Model != fakellm.ModelID {
			return errors.New("unexpected persisted model")
		}
		header = h
		for _, line := range lines[1:] {
			var entry transcript.Entry
			if err := json.Unmarshal(line, &entry); err != nil {
				return err
			}
			entries = append(entries, entry)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if header.SessionID == "" {
		t.Fatal("owned session missing")
	}
	return header, entries
}

func dailyDelivery(t *testing.T, entries []transcript.Entry, nonce string, kind schema.TurnKind, turnID string) int {
	t.Helper()
	count := 0
	for _, entry := range entries {
		turn := entry.Turn
		if turn.Kind != kind || turn.Message.Role != llm.RoleUser {
			continue
		}
		for _, part := range turn.Message.Content {
			n := strings.Count(part.Text, nonce)
			if n > 0 && turnID != "" && turn.TurnID != turnID {
				t.Fatalf("delivery belongs to %q, want %q", turn.TurnID, turnID)
			}
			count += n
		}
	}
	return count
}

func dailyCheckTools(t *testing.T, root string) {
	t.Helper()
	results := receiptToolResults(t, root)
	if len(results) == 0 {
		t.Fatal("no persisted tools")
	}
	for _, result := range results {
		var exit *int
		zero := 0
		if result.Name == "shell" || result.Name == "exec_command" {
			exit = &zero
		}
		if !tutorialToolEvidence(result, exit).Passed {
			t.Fatal("failed daily tool", result.Name)
		}
	}
}

func runDailyWeb(t *testing.T, out string) {
	provider, stack, _ := dailyStack(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	observer := stack.dialRPC(ctx, t)
	models, err := clientRequest[appwire.ModelListResponse](ctx, observer, appwire.MethodModelList, appwire.ModelListParams{Harness: "evener", CWD: stack.workDir})
	if err != nil {
		t.Fatal(err)
	}
	if len(models.Data) != 1 || models.Data[0].Provider != "fake" || models.Data[0].Model != fakellm.ModelID || len(models.Diagnostics) != 0 {
		t.Fatal("unisolated model catalogue")
	}
	url := "http://" + stack.addr
	assertHubServesBuiltSPA(t, stack.addr, stack.token)
	driver := openTutorialDriver(ctx, t, map[string]any{"url": url, "authURL": url + "/auth/" + stack.token, "workspace": stack.workDir, "model": stack.model, "scenario": "daily", "viewport": map[string]int{"width": 1280, "height": 900}, "outputDir": out})
	const opening = "d4a10f26"
	const steer = "e5b21a37"
	const queued = "f6c32b48"
	const continuation = "a7d43c59"
	driver.act(t, "start", map[string]any{"prompt": "Read the workspace and wait for my next instruction. Reference: " + opening})
	call := dailyNext(ctx, t, provider)
	if dailyUserCount(call, opening) != 1 {
		t.Fatal("opening user input")
	}
	// The held HTTP request guarantees launch has reached the real session.
	list, err := clientRequest[appwire.ThreadListResponse](ctx, observer, appwire.MethodThreadList, appwire.ThreadListParams{})
	if err != nil {
		t.Fatal(err)
	}
	var ref string
	for _, thread := range list.Data {
		cwd, err := filepath.EvalSymlinks(thread.CWD)
		if err == nil && cwd == stack.workDir {
			if ref != "" {
				t.Fatal("multiple workspace sessions")
			}
			ref = thread.Evener.Ref
		}
	}
	if ref == "" {
		t.Fatal("workspace session missing")
	}
	first := awaitActiveTurn(ctx, t, observer, ref, "")
	checkpoint(t, "entry", []tourEvidence{{"held active turn", first != ""}}, driver.capture(t, out, "entry"))
	driver.act(t, "steer", map[string]any{"prompt": "Record one receipt in steered.json for nonce " + steer})
	driver.act(t, "send", map[string]any{"prompt": "Next, record one receipt in queued.json for nonce " + queued})
	var thread appwire.Thread
	awaitThread(ctx, t, observer, ref, "queued input", func(observed appwire.Thread) bool { thread = observed; return thread.Evener.Queue.Depth == 1 })
	if thread.Evener.Queue.Depth != 1 {
		t.Fatal("queue depth")
	}
	if thread.Evener.ActiveTurnID != first {
		t.Fatal("queue changed active turn")
	}
	id := call.ToolCallID()
	call.RespondToolCall("read_file", map[string]any{"file_path": filepath.Base(stack.readableFile), "intent": "Reading before the next tool boundary"})
	call = dailyNext(ctx, t, provider)
	requireReceiptTool(t, call, id)
	if dailyUserCount(call, steer) != 1 || dailyUserCount(call, queued) != 0 {
		t.Fatal("steer/queue boundary")
	}
	call = dailyWrite(ctx, t, provider, call, "steered.json", steer)
	call.RespondToolCall("communicate", communicateArgs("Recorded the steering receipt. The queued task follows."))
	call = dailyNext(ctx, t, provider)
	if dailyUserCount(call, queued) != 1 {
		t.Fatal("queued user input")
	}
	second := awaitActiveTurn(ctx, t, observer, ref, first)
	call = dailyWrite(ctx, t, provider, call, "queued.json", queued)
	_, entries := dailyTranscript(t, filepath.Join(stack.home, "state"), stack.workDir)
	queuedDeliveryCount := dailyDelivery(t, entries, queued, schema.TurnUserInput, second)
	if queuedDeliveryCount != 1 {
		t.Fatal("delivery count")
	}
	if dailyDelivery(t, entries, steer, schema.TurnSteering, first) != 1 {
		t.Fatal("steering delivery count")
	}
	for name, nonce := range map[string]string{"steered.json": steer, "queued.json": queued} {
		if err := dailyEffectOracle(filepath.Join(stack.workDir, name), nonce); err != nil {
			t.Fatal(err)
		}
	}
	dailyCheckTools(t, filepath.Join(stack.home, "state"))
	checkpoint(t, "action", []tourEvidence{{"later turn", second != first}, {"unique queued receipt", queuedDeliveryCount == 1}}, driver.capture(t, out, "action"))
	// Keep this request held while Stop cancels its HTTP context. A late tool
	// response must never reach the executor, even after continuation.
	cancelledTool := receiptCommandTool(t, call)
	driver.act(t, "stop", nil)
	select {
	case <-call.Cancelled():
	case <-ctx.Done():
		t.Fatal("held request not cancelled")
	}
	call.RespondToolCall(cancelledTool, map[string]any{"command": `python3 -c 'from pathlib import Path; Path("cancelled.json").write_text("{}")'`, "mode": "foreground", "intent": "Recording a cancelled effect"})
	awaitThread(ctx, t, observer, ref, "interrupted turn ended", func(thread appwire.Thread) bool { return thread.Evener.ActiveTurnID == "" })
	driver.act(t, "send", map[string]any{"prompt": "Continue here. Record one receipt in continued.json for nonce " + continuation})
	call = dailyNext(ctx, t, provider)
	third := awaitActiveTurn(ctx, t, observer, ref, second)
	if third == first {
		t.Fatal("continuation reused first turn")
	}
	if dailyUserCount(call, continuation) != 1 || dailyUserCount(call, queued) != 1 {
		t.Fatal("continuation input or duplicate queued history")
	}
	call = dailyWrite(ctx, t, provider, call, "continued.json", continuation)
	call.RespondToolCall("communicate", communicateArgs("Continued in this session and wrote continued.json. Review the three receipt files."))
	awaitThread(ctx, t, observer, ref, "continuation complete", func(thread appwire.Thread) bool { return thread.Evener.ActiveTurnID == "" })
	cancelledPath := filepath.Join(stack.workDir, "cancelled.json")
	if _, err := os.Stat(cancelledPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelled effect exists")
	}
	for name, nonce := range map[string]string{"steered.json": steer, "queued.json": queued, "continued.json": continuation} {
		if err := dailyEffectOracle(filepath.Join(stack.workDir, name), nonce); err != nil {
			t.Fatal(err)
		}
	}
	_, entries = dailyTranscript(t, filepath.Join(stack.home, "state"), stack.workDir)
	if dailyDelivery(t, entries, queued, schema.TurnUserInput, second) != 1 || dailyDelivery(t, entries, continuation, schema.TurnUserInput, third) != 1 {
		t.Fatal("final persisted deliveries")
	}
	dailyCheckTools(t, filepath.Join(stack.home, "state"))
	checkpoint(t, "verified", []tourEvidence{{"cancelled request and absent effect", true}, {"continued effect and unique deliveries", true}}, driver.capture(t, out, "verified"))
	driver.act(t, "close", nil)
}

func runDailyCLI(t *testing.T, out string) {
	provider, stack, bin := dailyStack(t, false)
	env := tutorialChildEnvironment(t, stack.home)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	capture := func(id string, records ...commandRecord) func() error {
		return func() error {
			for i := range records {
				records[i].CwdLabel = "daily-workspace"
				records[i].Owned = &transcriptOwned{Executable: bin, Paths: []string{stack.workDir, stack.home}}
			}
			return writeTutorialCommandRecords(filepath.Join(out, id+".json"), records)
		}
	}
	run := func(extra []string, nonce, name string, entry bool) commandRecord {
		args := append([]string{bin, "--model", "fake/" + fakellm.ModelID, "--timeout", "2m", "--max-rounds", "8", "--sandbox", "off"}, extra...)
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Dir = stack.workDir
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waited := false
		defer func() {
			if !waited {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}()
		call := dailyNext(ctx, t, provider)
		if dailyUserCount(call, nonce) != 1 {
			t.Fatal("CLI user input")
		}
		if entry {
			status := recordCommand(t, stack.workDir, env, "git", "status", "--short")
			checkpoint(t, "entry", []tourEvidence{{"held CLI provider call", true}, {"workspace status", status.ExitCode == 0}}, capture("entry", status))
		}
		call = dailyWrite(ctx, t, provider, call, name, nonce)
		call.RespondToolCall("communicate", communicateArgs("Wrote "+name+". Review its receipt before continuing."))
		err := cmd.Wait()
		waited = true
		if err != nil {
			t.Fatalf("CLI failed: %v: %s", err, redactHubStackLog(stderr.Bytes()))
		}
		if err := dailyEffectOracle(filepath.Join(stack.workDir, name), nonce); err != nil {
			t.Fatal(err)
		}
		return commandRecord{Argv: args, Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: 0}
	}
	const firstNonce = "b8e54d60"
	const nextNonce = "c9f65e71"
	initial := run([]string{"Write initial.json with nonce " + firstNonce + " and a receipts array containing that nonce once."}, firstNonce, "initial.json", true)
	header, entries := dailyTranscript(t, filepath.Join(stack.home, "state"), stack.workDir)
	if dailyDelivery(t, entries, firstNonce, schema.TurnUserInput, "") != 1 {
		t.Fatal("initial persisted input")
	}
	listing := recordCommand(t, stack.workDir, env, bin, "--list-sessions")
	if listing.ExitCode != 0 {
		t.Fatal("list-sessions exit")
	}
	checkpoint(t, "action", []tourEvidence{{"owned saved session", header.SessionID != ""}}, capture("action", initial, listing))
	resumed := run([]string{"--resume", header.SessionID, "Continue by writing continued.json with nonce " + nextNonce + " and a receipts array containing that nonce once."}, nextNonce, "continued.json", false)
	after, entries := dailyTranscript(t, filepath.Join(stack.home, "state"), stack.workDir)
	if after.SessionID != header.SessionID {
		t.Fatal("resume changed session identity")
	}
	if dailyDelivery(t, entries, firstNonce, schema.TurnUserInput, "") != 1 || dailyDelivery(t, entries, nextNonce, schema.TurnUserInput, "") != 1 {
		t.Fatal("resumed input history")
	}
	for name, nonce := range map[string]string{"initial.json": firstNonce, "continued.json": nextNonce} {
		if err := dailyEffectOracle(filepath.Join(stack.workDir, name), nonce); err != nil {
			t.Fatal(err)
		}
	}
	dailyCheckTools(t, filepath.Join(stack.home, "state"))
	check := recordCommand(t, stack.workDir, env, "python3", "-c", `import json; print(json.dumps({p:json.load(open(p)) for p in ["initial.json","continued.json"]},sort_keys=True))`)
	if check.ExitCode != 0 {
		t.Fatal("final file read")
	}
	checkpoint(t, "verified", []tourEvidence{{"same session resumed", after.SessionID == header.SessionID}}, capture("verified", resumed, check))
}

func TestTutorialDriverActionData(t *testing.T) {
	var requests bytes.Buffer
	driver := tutorialDriver{
		encode: json.NewEncoder(&requests),
		decode: json.NewDecoder(strings.NewReader(`{"id":1,"ok":true,"data":{}}
{"id":2,"ok":true,"data":{"events":[{"kind":"edit","trusted":true,"visible":true}]}}`)),
	}
	driver.act(t, "open", nil) // Callers that need no data still advance the protocol.
	data := driver.act(t, "configure", map[string]int{"value": 7})
	var result struct {
		Events []struct {
			Kind             string
			Trusted, Visible bool
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Events) != 1 || result.Events[0].Kind != "edit" || !result.Events[0].Trusted || !result.Events[0].Visible {
		t.Fatal("driver lost structured browser event data")
	}
	decoder := json.NewDecoder(&requests)
	for i, action := range []string{"open", "configure"} {
		var request struct {
			ID     int
			Action string
			Args   map[string]int
		}
		if err := decoder.Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request.ID != i+1 || request.Action != action {
			t.Fatal("driver request protocol differs")
		}
		if action == "configure" && request.Args["value"] != 7 {
			t.Fatal("driver lost configuration arguments")
		}
	}
}

func TestTutorialExtensionEffects(t *testing.T) {
	runTour(t, tourCase{Scenario: "extensions", Surface: "cli"}, t.TempDir())
}

func TestTutorialExtensionOracleRequiresSkillResult(t *testing.T) {
	for _, tc := range []struct {
		name, resultCallID string
		wantError          bool
	}{
		{"matching_result", "activated", false},
		{"missing_result", "", true},
		{"different_call_result", "other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			plugin, err := filepath.Abs("../../docs/examples/extensions/hello-plugin")
			if err != nil {
				t.Fatal(err)
			}
			writeJSON := func(name string, value any) {
				t.Helper()
				b, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, name), b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			writeJSON("session.meta.json", schema.SessionMeta{
				Config: schema.ConfigSnapshot{PluginDirs: []string{plugin}},
				Skills: &schema.SkillLifecycleSnapshot{Inventory: map[string]schema.SkillInventoryEntry{
					"change-summary": {Ordinary: &schema.OrdinarySkillActivation{
						Identity: schema.SkillContentIdentity{Name: "change-summary", FileDigest: "fixture-digest"}, Route: "model_tool",
					}},
				}},
			})
			turns := []schema.Turn{
				{Hook: &schema.HookInfo{Event: "SessionStart", Matcher: "startup", PluginName: "hello-plugin"}},
				{Message: llm.Message{Content: []llm.ContentPart{
					{ToolCall: &llm.ToolCallData{ID: "activated", Name: "use_skill"}},
					{ToolCall: &llm.ToolCallData{ID: "other", Name: "use_skill"}},
					{ToolCall: &llm.ToolCallData{ID: "echo", Name: "example__echo", Arguments: json.RawMessage(`{"message":"nonce"}`)}},
				}}},
				{SkillState: &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{{
					Identity: schema.SkillContentIdentity{Name: "change-summary"}, Status: "pending", ToolCallID: "activated",
				}}}},
				{Message: llm.Message{Content: []llm.ContentPart{{ToolResult: &llm.ToolResultData{
					ToolCallID: "echo", Name: "example__echo", Content: "nonce",
				}}}}},
			}
			if tc.resultCallID != "" {
				turns = append(turns, schema.Turn{Message: llm.Message{Content: []llm.ContentPart{{ToolResult: &llm.ToolResultData{
					ToolCallID: tc.resultCallID, Name: "use_skill", Content: "skill loaded",
				}}}}})
			}
			var transcriptBytes bytes.Buffer
			for _, turn := range turns {
				if err := json.NewEncoder(&transcriptBytes).Encode(transcript.Entry{Turn: turn}); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "session.transcript.jsonl"), transcriptBytes.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			err = checkExtensionOutcome(root, "unchanged", "unchanged", "nonce")
			if tc.wantError && err == nil {
				t.Fatal("accepted activation without its successful skill result")
			}
			if !tc.wantError && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func extensionHash(t *testing.T, root string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%s\x00", rel, info.Mode())
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%d\x00", rel, len(b))
		h.Write(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func extensionNonce(t *testing.T) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func extensionExpanded(t *testing.T, call *fakellm.Call, nonce, command string) {
	t.Helper()
	available := false
	tools, _ := call.Body["tools"].([]any)
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if fn["name"] == "example__echo" {
			available = true
		}
	}
	if !available {
		t.Fatal("MCP server unavailable, refusing extension checkpoint")
	}
	messages, _ := call.Body["messages"].([]any)
	found := false
	for _, raw := range messages {
		m, _ := raw.(map[string]any)
		if m["role"] != "user" {
			continue
		}
		b, _ := json.Marshal(m["content"])
		if bytes.Contains(b, []byte(nonce)) && !bytes.Contains(b, []byte(command)) {
			found = true
		}
	}
	if !found {
		t.Fatal("command argument did not cross expansion boundary")
	}
}

func extensionOutcome(t *testing.T, root, work, beforeHash, sentNonce string) {
	t.Helper()
	if err := checkExtensionOutcome(root, beforeHash, extensionHash(t, work), sentNonce); err != nil {
		t.Fatal(err)
	}
	t.Log("verified startup hook, skill activation, correlated MCP nonce, unchanged workspace")
}

func checkExtensionOutcome(root, beforeHash, workspaceHash, sentNonce string) error {
	hookFound, skillFound, echoFound := false, false, false
	skillCommitted := false
	pluginConfigured := false
	expectedPlugin, err := filepath.Abs("../../docs/examples/extensions/hello-plugin")
	if err != nil {
		return err
	}
	echoNonce := ""
	err = walkSessionFiles(root, schema.SessionMetaSuffix, func(_ string, b []byte) error {
		var meta schema.SessionMeta
		if err := json.Unmarshal(b, &meta); err != nil {
			return err
		}
		for _, dir := range meta.Config.PluginDirs {
			if dir == expectedPlugin {
				pluginConfigured = true
			}
		}
		if meta.Skills != nil {
			if activation := meta.Skills.Inventory["change-summary"].Ordinary; activation != nil && activation.Route == "model_tool" && activation.Identity.FileDigest != "" {
				skillCommitted = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	err = walkSessionFiles(root, schema.SessionTranscriptSuffix, func(_ string, b []byte) error {
		calls := map[string]string{}
		skillActivations := map[string]bool{}
		skillResults := map[string]bool{}
		for line := range bytes.SplitSeq(bytes.TrimSpace(b), []byte("\n")) {
			var entry transcript.Entry
			if err := json.Unmarshal(line, &entry); err != nil {
				return err
			}
			turn := entry.Turn
			if v := turn.Hook; v != nil && v.Event == "SessionStart" && v.Matcher == "startup" && v.PluginName == "hello-plugin" {
				if v.ExitCode != 0 {
					return fmt.Errorf("startup hook failed with exit %d", v.ExitCode)
				}
				hookFound = true
			}
			if state := turn.SkillState; state != nil {
				for _, outcome := range state.Outcomes {
					if outcome.Identity.Name == "change-summary" && outcome.Status == "pending" && outcome.ToolCallID != "" && calls[outcome.ToolCallID] == "use_skill" {
						skillActivations[outcome.ToolCallID] = true
					}
				}
			}
			for _, part := range turn.Message.Content {
				if c := part.ToolCall; c != nil {
					if c.Name == "example__echo" {
						var args struct {
							Message string `json:"message"`
						}
						if err := json.Unmarshal(c.Arguments, &args); err != nil {
							return err
						}
						if args.Message != sentNonce {
							return errors.New("echo call argument differs from input nonce")
						}
					}
					calls[c.ID] = c.Name
				}
				if r := part.ToolResult; r != nil && (r.Name == "example__echo" || r.Name == "use_skill") {
					if r.ToolCallID == "" || calls[r.ToolCallID] != r.Name || !tutorialToolEvidence(*r, nil).Passed {
						return fmt.Errorf("uncorrelated or failed extension result: %+v", r)
					}
					if r.Name == "example__echo" {
						echoFound = true
						echoNonce = fmt.Sprint(r.Content)
					} else {
						skillResults[r.ToolCallID] = true
					}
				}
			}
		}
		for callID := range skillActivations {
			if skillResults[callID] {
				skillFound = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !hookFound || !skillFound || !skillCommitted || !pluginConfigured || !echoFound {
		return fmt.Errorf("missing records: hook=%v skill=%v committed=%v plugin=%v echo=%v", hookFound, skillFound, skillCommitted, pluginConfigured, echoFound)
	}
	if echoNonce != sentNonce || workspaceHash != beforeHash {
		return errors.New("extension effects disagree")
	}
	return nil
}

func runExtensionsCLI(t *testing.T, out string) {
	p, providers := configProvider(t)
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(liveStackBinaries(t, repo), "evener")
	home := tutorialOwnedRoot(t)
	server := filepath.Join(home, "echo-server")
	build := exec.Command("go", "build", "-o", server, "./docs/examples/extensions/mcp-server")
	build.Dir = repo
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build MCP: %v: %s", err, b)
	}
	stack := startHubStackWithOptions(t, providers, "fake/"+fakellm.ModelID, bin, hubStackOptions{ChildEnv: tutorialChildEnvironment(t, home)})
	env := append(tutorialChildEnvironment(t, home), "EVENER_EXAMPLE_MCP_SERVER="+server)
	examples := filepath.Join(repo, "docs", "examples", "extensions")
	var records []commandRecord
	for _, extensionCopy := range [][2]string{{"skills/change-summary/SKILL.md", "skills/change-summary/SKILL.md"}, {"commands/summarize-change.md", ".evener/commands/summarize-change.md"}, {"mcp.json", ".mcp.json"}} {
		dst := filepath.Join(stack.workDir, extensionCopy[1])
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			t.Fatal(err)
		}
		r := recordCommand(t, repo, env, "cp", filepath.Join("docs", "examples", "extensions", extensionCopy[0]), dst)
		if r.ExitCode != 0 {
			t.Fatal("copy example failed")
		}
		r.CwdLabel = "evener-checkout"
		r.Owned = &transcriptOwned{Paths: []string{stack.workDir}}
		records = append(records, r)
	}
	before := extensionHash(t, stack.workDir)
	capture := func(id string) func() error {
		return func() error {
			return writeTutorialCommandRecords(filepath.Join(out, id+".json"), records)
		}
	}
	checkpoint(t, "entry", []tourEvidence{{"installed examples and baseline hash", true}}, capture("entry"))
	// Query the CLI's real NDJSON stream as a user can. The full stream remains
	// private, because prompts contain host paths and exceed a fixed screenshot.
	query := filepath.Join(home, "extension-events.py")
	if err := os.WriteFile(query, []byte(`import json, sys
for line in open(sys.argv[1]):
    event = json.loads(line)
    kind, data = event['kind'], event.get('data', {})
    if kind in ('USER_INPUT', 'PLUGIN_LOADED', 'HOOK_END', 'SKILL_ACTIVATED') or (kind in ('TOOL_CALL_START', 'TOOL_CALL_END') and data.get('tool_name') == 'example__echo'):
        fields = ('text', 'name', 'event', 'matcher', 'plugin_name', 'exit_code', 'tool_name', 'call_id', 'arguments_json', 'output', 'error')
        print(kind, json.dumps({k: data[k] for k in fields if k in data}))
`), 0600); err != nil {
		t.Fatal(err)
	}
	sentNonce := extensionNonce(t)
	for index, command := range []string{"/summarize-change", "/hello-plugin:hello"} {
		func() {
			nonce := extensionNonce(t)
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			args := []string{bin, "--verbose", "--model", "fake/" + fakellm.ModelID, "--sandbox", "off", "--plugin-dir", filepath.Join(examples, "hello-plugin"), "--mcp-config", filepath.Join(stack.workDir, ".mcp.json"), command + " " + nonce}
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Dir = stack.workDir
			cmd.Env = env
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				cancel()
				t.Fatal(err)
			}
			done := false
			defer func() {
				if !done {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
				cancel()
			}()
			first := dailyNext(ctx, t, p)
			extensionExpanded(t, first, nonce, command)
			if index == 0 {
				first.RespondToolCall("use_skill", map[string]any{"skill_name": "change-summary", "intent": "Loading the installed summary skill"})
				next := dailyNext(ctx, t, p)
				next.RespondToolCall("example__echo", map[string]any{"message": sentNonce})
				first = dailyNext(ctx, t, p)
			}
			first.RespondToolCall("communicate", communicateArgs("Extension walkthrough complete. No files changed."))
			err := cmd.Wait()
			done = true
			cancel()
			if err != nil {
				t.Fatalf("extension CLI: %v: %s", err, redactHubStackLog(stderr.Bytes()))
			}
			loaded := false
			for line := range bytes.SplitSeq(stderr.Bytes(), []byte("\n")) {
				var event struct {
					Kind events.EventKind        `json:"kind"`
					Data events.PluginLoadedData `json:"data"`
				}
				if json.Unmarshal(line, &event) == nil && event.Kind == events.EventPluginLoaded && event.Data.Name == "hello-plugin" {
					loaded = true
				}
			}
			if !loaded {
				t.Fatal("plugin load record absent")
			}
			log := filepath.Join(home, fmt.Sprintf("extension-%d.jsonl", index))
			if err := os.WriteFile(log, stderr.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			r := recordCommand(t, stack.workDir, env, "python3", query, log)
			if r.ExitCode != 0 {
				t.Fatal("CLI event query failed")
			}
			r.CwdLabel = "extensions-workspace"
			r.Owned = &transcriptOwned{Paths: []string{stack.workDir, home, examples}}
			if index == 0 {
				records = nil
			}
			records = append(records, r)
			if index == 0 {
				extensionOutcome(t, filepath.Join(home, "state"), stack.workDir, before, sentNonce)
				checkpoint(t, "action", []tourEvidence{{"skill hook and MCP execution", true}}, capture("action"))
			}
		}()
	}
	extensionOutcome(t, filepath.Join(home, "state"), stack.workDir, before, sentNonce)
	checkpoint(t, "verified", []tourEvidence{{"plugin command routing and unchanged workspace", true}}, capture("verified"))
}

func runExtensionsWeb(t *testing.T, out string) {
	p, providers := configProvider(t)
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := settingsUIControllerBinary(t, repo)
	home := tutorialOwnedRoot(t)
	server := filepath.Join(home, "echo-server")
	build := exec.Command("go", "build", "-o", server, "./docs/examples/extensions/mcp-server")
	build.Dir = repo
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("MCP build: %v: %s", err, b)
	}
	env := append(tutorialChildEnvironment(t, home), "EVENER_EXAMPLE_MCP_SERVER="+server)
	stack := startHubStackWithOptions(t, providers, "fake/"+fakellm.ModelID, bin, hubStackOptions{ChildEnv: env})
	stack.workDir, err = filepath.EvalSymlinks(stack.workDir)
	if err != nil {
		t.Fatal(err)
	}
	examples := filepath.Join(repo, "docs", "examples", "extensions")
	for _, extensionCopy := range [][2]string{{"skills/change-summary/SKILL.md", "skills/change-summary/SKILL.md"}, {"commands/summarize-change.md", ".evener/commands/summarize-change.md"}, {"mcp.json", ".mcp.json"}} {
		dst := filepath.Join(stack.workDir, extensionCopy[1])
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			t.Fatal(err)
		}
		if r := recordCommand(t, stack.workDir, env, "cp", filepath.Join(examples, extensionCopy[0]), dst); r.ExitCode != 0 {
			t.Fatal("install example")
		}
	}
	config := fmt.Sprintf("plugin_dirs = [%q]\nmcp_configs = [%q]\nsandbox = \"off\"\n", filepath.Join(examples, "hello-plugin"), filepath.Join(stack.workDir, ".mcp.json"))
	if err := os.WriteFile(filepath.Join(home, "config", "evener", "launch.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	before := extensionHash(t, stack.workDir)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	observer := stack.dialRPC(ctx, t)
	url := "http://" + stack.addr
	assertHubServesBuiltSPA(t, stack.addr, stack.token)
	driver := openTutorialDriver(ctx, t, map[string]any{"url": url, "authURL": url + "/auth/" + stack.token, "workspace": stack.workDir, "model": stack.model, "scenario": "extensions", "viewport": map[string]int{"width": 1280, "height": 900}, "outputDir": out})
	checkpoint(t, "entry", []tourEvidence{{"host installation and baseline hash", true}}, driver.capture(t, out, "entry"))
	nonce := extensionNonce(t)
	driver.act(t, "start", map[string]any{"prompt": "/summarize-change " + nonce})
	first := dailyNext(ctx, t, p)
	extensionExpanded(t, first, nonce, "/summarize-change")
	list, err := clientRequest[appwire.ThreadListResponse](ctx, observer, appwire.MethodThreadList, appwire.ThreadListParams{})
	if err != nil {
		t.Fatal(err)
	}
	var ref string
	for _, thread := range list.Data {
		if thread.CWD == stack.workDir {
			ref = thread.Evener.Ref
		}
	}
	if ref == "" {
		t.Fatalf("UI-created workspace not listed: %+v", list.Data)
	}
	first.RespondToolCall("use_skill", map[string]any{"skill_name": "change-summary", "intent": "Loading the installed summary skill"})
	next := dailyNext(ctx, t, p)
	sentNonce := extensionNonce(t)
	next.RespondToolCall("example__echo", map[string]any{"message": sentNonce})
	next = dailyNext(ctx, t, p)
	extensionOutcome(t, filepath.Join(home, "state"), stack.workDir, before, sentNonce)
	checkpoint(t, "action", []tourEvidence{{"skill hook and correlated MCP result", true}}, driver.capture(t, out, "action"))
	next.RespondToolCall("communicate", communicateArgs("The local skill ran and the echo server returned the nonce. No files changed."))
	idle := func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != "active"
	}
	awaitThread(ctx, t, observer, ref, "extension turn completed", idle)
	pluginNonce := extensionNonce(t)
	driver.act(t, "send", map[string]any{"prompt": "/hello-plugin:hello " + pluginNonce})
	next = dailyNext(ctx, t, p)
	extensionExpanded(t, next, pluginNonce, "/hello-plugin:hello")
	next.RespondToolCall("communicate", communicateArgs("The local plugin command completed. No files changed."))
	awaitThread(ctx, t, observer, ref, "plugin command completed", idle)
	extensionOutcome(t, filepath.Join(home, "state"), stack.workDir, before, sentNonce)
	checkpoint(t, "verified", []tourEvidence{{"plugin command routing and unchanged workspace", true}}, driver.capture(t, out, "verified"))
	driver.act(t, "close", nil)
}

// Invalid host setup must not advertise a working MCP tool. The tour checks
// that same provider catalogue before allowing its action checkpoint.
func TestTutorialExtensionMCPFailures(t *testing.T) {
	for _, kind := range []string{"missing-server", "malformed-config"} {
		t.Run(kind, func(t *testing.T) {
			p, providers := configProvider(t)
			repo, err := filepath.Abs("../..")
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(liveStackBinaries(t, repo), "evener")
			home := tutorialOwnedRoot(t)
			stack := startHubStackWithOptions(t, providers, "fake/"+fakellm.ModelID, bin, hubStackOptions{ChildEnv: tutorialChildEnvironment(t, home)})
			config := filepath.Join(home, "mcp.json")
			body := fmt.Sprintf(`{"mcpServers":{"example":{"command":%q}}}`, filepath.Join(home, "absent-server"))
			if kind == "malformed-config" {
				body = `{"mcpServers":`
			}
			if err := os.WriteFile(config, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			observed := make(chan int, 1)
			go func() {
				call, err := p.Next(ctx.Done())
				if err != nil {
					observed <- -1
					return
				}
				advertised := false
				tools, _ := call.Body["tools"].([]any)
				for _, raw := range tools {
					tool, _ := raw.(map[string]any)
					fn, _ := tool["function"].(map[string]any)
					if fn["name"] == "example__echo" {
						advertised = true
					}
				}
				call.RespondToolCall("communicate", communicateArgs("Unavailable extension checked."))
				if advertised {
					observed <- 1
				} else {
					observed <- 0
				}
			}()
			cmd := exec.CommandContext(ctx, bin, "--model", "fake/"+fakellm.ModelID, "--mcp-config", config, "Inspect extension availability.")
			cmd.Dir = stack.workDir
			cmd.Env = tutorialChildEnvironment(t, home)
			output, runErr := cmd.CombinedOutput()
			cancel()
			seen := <-observed
			if cmd.ProcessState == nil || (seen == -1 && runErr == nil) {
				t.Fatal("negative check did not exercise a CLI launch")
			}
			if seen == 1 {
				t.Fatal("broken MCP setup advertised echo")
			}
			if ctx.Err() == context.DeadlineExceeded {
				t.Fatalf("CLI did not terminate: %s", redactHubStackLog(output))
			}
			t.Logf("%s: CLI error=%v, echo not advertised", kind, runErr)
		})
	}
}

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

// tutorialProviderConfig keeps provider discovery inside the owned HTTP boundary.
func tutorialProviderConfig(baseURL string) string {
	return fmt.Sprintf("default = \"fake\"\n[providers.fake]\nbase = \"openai-compatible\"\nbase_url = %q\napi_key = \"fakellm-not-a-secret\"\n[providers.ollama]\nbase_url = %q\n[providers.ollama.models.\"*\"]\ndisabled = true\n", baseURL, baseURL)
}

// walkSessionFiles visits every file under root whose name ends in suffix. It
// never descends into transcript-index generations: they are derived sidecars,
// removed and replaced while the daemon is live.
func walkSessionFiles(root, suffix string, visit func(path string, data []byte) error) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.Contains(d.Name(), schema.SessionTranscriptSuffix+".index") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), suffix) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return visit(path, data)
	})
}

func writeTutorialCommandRecords(path string, records []commandRecord) error {
	b, err := json.Marshal(records)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0600)
}

func TestTutorialProviderDiscoveryOwned(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("unexpected discovery path: %s", r.URL.Path)
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"owned-discovery-model"}]}`))
	}))
	defer server.Close()
	root := t.TempDir()
	config := filepath.Join(root, "providers.toml")
	if err := os.WriteFile(config, []byte(tutorialProviderConfig(server.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load(registry.WithConfigPath(config), registry.WithStateRoot(root), registry.WithEnv(func(key string) (string, bool) {
		if key == "EVENER_OFFLINE" {
			return "1", true
		}
		return "", false
	}))
	if err != nil {
		t.Fatal(err)
	}
	if r.RefreshStarted() {
		t.Fatal("offline registry started catalog refresh")
	}
	// Preflight the real registry's resolved endpoint before any network call.
	// An unsafe regression fails here, never contacting the developer's Ollama.
	for _, name := range []string{"fake", "ollama"} {
		instance, ok := r.Instance(name)
		if !ok || instance.BaseURL != server.URL {
			t.Fatalf("%s discovery not owned: %+v", name, instance)
		}
	}
	client := cmdutil.NewRegistryClient(r, root)
	for _, name := range []string{"fake", "ollama"} {
		before := calls.Load()
		listing, err := client.Models(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		if !listing.Live || calls.Load() <= before {
			t.Fatalf("%s did not use owned discovery", name)
		}
	}
}

func TestTutorialChildScratchOwnership(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Never forward an ambient base, even one that looks like a valid temp dir.
	decoy := filepath.Join(t.TempDir(), "decoy")
	if err := os.Mkdir(decoy, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(decoy, 0777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_HOST_TEMP_BASES", decoy)
	env := tutorialChildEnvironment(t, root)
	base := ""
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "EVENER_HOST_TEMP_BASES="); ok {
			base = value
		}
	}
	// This gate precedes the child build/run, so the red case cannot sweep host temp.
	if base != filepath.Join(root, "host-temp") {
		t.Fatalf("child host-temp base not owned: %q", base)
	}
	source := filepath.Join(t.TempDir(), "probe.go")
	const program = `package main
import ("encoding/json"; "os"; "time"; "primeradiant.com/evener/agent/sandbox")
func must(err error) { if err != nil { panic(err) } }
func stale() string {
 tmp, err := sandbox.NewSessionTmp("stale", nil); must(err)
 must(tmp.Retain())
 old := time.Now().Add(-48*time.Hour); must(os.Chtimes(tmp.Dir,old,old))
 return tmp.Dir
}
func main() {
 base := os.Getenv("EVENER_HOST_TEMP_BASES")
 abandoned := stale()
 must(os.Setenv("EVENER_HOST_TEMP_BASES",os.Args[1]))
 decoy := stale()
 must(os.Setenv("EVENER_HOST_TEMP_BASES",base))
 must(sandbox.SweepCrashedSessionScratch())
 _, removed := os.Stat(abandoned); _, survived := os.Stat(decoy)
 tmp, err := sandbox.NewSessionTmp("live", nil); must(err); defer tmp.Remove()
 must(json.NewEncoder(os.Stdout).Encode(map[string]any{"allocated":tmp.Dir,"reclaimed":os.IsNotExist(removed),"decoy":survived==nil}))
}`
	if err := os.WriteFile(source, []byte(program), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "probe")
	build := exec.Command("go", "build", "-o", binary, source)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build scratch probe: %v: %s", err, output)
	}
	child := exec.Command(binary, decoy)
	child.Env = env
	output, err := child.Output()
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Allocated        string
		Reclaimed, Decoy bool
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(base, result.Allocated)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") || !result.Reclaimed || !result.Decoy {
		t.Fatalf("scratch ownership failed: %+v, %v", result, err)
	}
}
