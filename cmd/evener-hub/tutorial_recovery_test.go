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
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/test/e2e/fakellm"
)

func tutorialRecoveryProviders(t *testing.T) func() (string, <-chan struct{}) {
	t.Helper()
	return func() (string, <-chan struct{}) {
		// A late request to an older endpoint cannot release a newer generation.
		discovered := make(chan struct{})
		var once sync.Once
		var ownedRequests atomic.Int32
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ownedRequests.Add(1)
			if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected provider discovery request or credential")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[]}`)
			once.Do(func() { close(discovered) })
		}))
		t.Cleanup(func() {
			provider.Close()
			t.Logf("owned provider requests=%d", ownedRequests.Load())
		})
		return provider.URL, discovered
	}
}

// Uses the production executable and HTTP guard, not a handler with a substituted token.
func TestTutorialHubTokenRotationRunbook(t *testing.T) {
	if testing.Short() {
		t.Skip("token rotation runbook builds and runs real hubs")
	}
	var callerRequests atomic.Int32
	caller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callerRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	t.Cleanup(caller.Close)
	t.Setenv("OLLAMA_BASE_URL", caller.URL+"/v1")
	t.Setenv("OPENAI_BASE_URL", caller.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "synthetic-token-rotation-canary")
	credentialLeaks := 0
	t.Cleanup(func() {
		if got := callerRequests.Load(); got != 0 {
			t.Errorf("caller provider requests = %d, want 0", got)
		}
		if credentialLeaks != 0 {
			t.Errorf("hub generations inheriting caller credential = %d, want 0", credentialLeaks)
		}
		t.Logf("caller provider requests=%d, credential inheritance=%d", callerRequests.Load(), credentialLeaks)
	})
	// The allowlist removes caller providers and credentials. Ollama is still
	// discovered without a key, so bind its implicit fallback to our HTTP boundary.
	providerForGeneration := tutorialRecoveryProviders(t)
	home := t.TempDir()
	root := filepath.Join(home, "custom-hub-state")
	configDir := filepath.Join(home, "config", "evener")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(configDir, "hub.toml")
	if err := os.WriteFile(config, []byte(fmt.Sprintf("hub_state_root = %q\nplugin_auto_upgrade = false\n", root)), 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(liveStackBinaries(t, repo), "evener")
	oldToken, err := hubedge.LoadOrCreateAuthToken(root)
	if err != nil {
		t.Fatal(err)
	}
	start := func(generation int) (hubStack, func()) {
		providerURL, discovered := providerForGeneration()
		logPath := filepath.Join(home, fmt.Sprintf("hub-%d.log", generation))
		log, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "hub", "--config", config, "--addr", "127.0.0.1:0", "--evener", binary)
		cmd.Env = append(tutorialChildEnvironment(t, home), "OLLAMA_BASE_URL="+providerURL+"/v1")
		for _, entry := range cmd.Env {
			if strings.HasPrefix(entry, "OPENAI_API_KEY=") {
				credentialLeaks++
			}
		}
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			_ = log.Close()
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Error(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("hub exit: %v", err)
				}
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Error("hub did not stop")
			}
			_ = log.Close()
		}
		t.Cleanup(stop)
		stack := hubStack{addr: awaitHubListening(t, logPath)}
		select {
		case <-discovered:
			t.Logf("hub generation %d completed owned provider discovery", generation)
		case <-time.After(20 * time.Second):
			t.Fatal("hub did not reach owned provider discovery")
		}
		return stack, stop
	}
	first, stop := start(1)
	first.token = oldToken
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	oldClient := first.dialRPC(ctx, t)
	list := func(client *appwire.Client) {
		t.Helper()
		if _, err := clientRequest[appwire.ThreadListResponse](ctx, client, appwire.MethodThreadList, appwire.ThreadListParams{}); err != nil {
			t.Fatalf("authenticated thread/list: %v", err)
		}
	}
	list(oldClient)
	httpClient := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	bootstrap := func(addr, token string) []*http.Cookie {
		t.Helper()
		resp, err := httpClient.Get("http://" + addr + "/auth/" + token)
		// A URL error can carry the credential. Never print it.
		if err != nil {
			t.Fatal("private authorization request failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusFound || len(resp.Cookies()) == 0 {
			t.Fatal("authorization did not set cookie")
		}
		return resp.Cookies()
	}
	check := func(addr, token string, cookies []*http.Cookie, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/api/debug/subscriptions", nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("protected endpoint status = %d, want %d", resp.StatusCode, want)
		}
	}
	oldCookies := bootstrap(first.addr, oldToken)
	check(first.addr, "", nil, http.StatusUnauthorized)
	check(first.addr, oldToken, nil, http.StatusOK)
	check(first.addr, "", oldCookies, http.StatusOK)
	// Deliberately replace only the disposable file while the guard is still running.
	if err := os.Remove(filepath.Join(root, hubedge.TokenFileName)); err != nil {
		t.Fatal(err)
	}
	replacement, err := hubedge.LoadOrCreateAuthToken(root)
	if err != nil {
		t.Fatal(err)
	}
	if replacement == oldToken {
		t.Fatal("token did not change")
	}
	info, err := os.Stat(filepath.Join(root, hubedge.TokenFileName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("token permissions = %o", info.Mode().Perm())
	}
	check(first.addr, oldToken, nil, http.StatusOK)
	check(first.addr, "", oldCookies, http.StatusOK)
	check(first.addr, replacement, nil, http.StatusUnauthorized)
	list(oldClient)
	stop()
	// Notification closure is produced by the old socket's read loop, not by client.Close.
	for {
		select {
		case _, ok := <-oldClient.Notifications():
			if !ok {
				goto closed
			}
		case <-ctx.Done():
			t.Fatal("authenticated socket survived hub shutdown")
		}
	}
closed:
	// Follow the operator procedure too: no token at the active path when the
	// stopped hub starts. Production startup must create its own replacement.
	if err := os.Remove(filepath.Join(root, hubedge.TokenFileName)); err != nil {
		t.Fatal(err)
	}
	second, _ := start(2)
	generated, err := os.ReadFile(filepath.Join(root, hubedge.TokenFileName))
	if err != nil {
		t.Fatal(err)
	}
	startupToken := strings.TrimSpace(string(generated))
	if startupToken == "" || startupToken == oldToken || startupToken == replacement {
		t.Fatal("restart did not generate a fresh credential")
	}
	check(second.addr, oldToken, nil, http.StatusUnauthorized)
	check(second.addr, "", oldCookies, http.StatusUnauthorized)
	check(second.addr, replacement, nil, http.StatusUnauthorized)
	check(second.addr, startupToken, nil, http.StatusOK)
	check(second.addr, "", bootstrap(second.addr, startupToken), http.StatusOK)
	second.token = startupToken
	list(second.dialRPC(ctx, t))
	if _, err := os.Stat(filepath.Join(home, "state", "evener", hubedge.TokenFileName)); !os.IsNotExist(err) {
		t.Fatal("token was not confined to configured hub_state_root")
	}
	t.Log("file-only replacement retained old access; restart closed socket; old bearer/cookie=401, replacement bearer/cookie=200, trusted thread/list succeeded")
}

// This journey starts with an empty providers.toml and no credentials. Only
// the external HTTP provider is scripted, never the UI, hub, daemon or tools.
func TestTutorialFirstProviderWeb(t *testing.T) {
	if os.Getenv("EVENER_TUTORIAL_TOURS") != "1" {
		t.Skip("opt-in tutorial browser journey")
	}
	if testing.Short() {
		t.Fatal("explicit tutorial browser journey cannot run with -short")
	}
	p, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	credential := hex.EncodeToString(key[:])
	target, err := url.Parse("http://" + p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var models, generations, rejectedDiscovery atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Even keyless Ollama discovery goes to this owned server, not an ambient
		// localhost service. It is unavailable, not another configured provider.
		if strings.HasPrefix(r.URL.Path, "/unavailable/") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// Creating an optional-bearer instance can trigger discovery before the
		// key form is submitted. Refuse it, without treating it as authenticated
		// evidence. Generation and every nonempty credential must still match.
		if r.URL.Path == "/v1/models" && r.Method == http.MethodGet && r.Header.Get("Authorization") == "" {
			rejectedDiscovery.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+credential {
			t.Error("provider did not receive the credential saved by the browser")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			if r.Method != http.MethodGet || r.ContentLength > 0 {
				t.Error("discovery was not a bodyless GET")
			}
			models.Add(1)
		case "/v1/chat/completions":
			if r.Method != http.MethodPost {
				t.Error("generation was not a POST")
			}
			generations.Add(1)
		default:
			t.Error("unexpected provider route")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(endpoint.Close)
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := settingsUIControllerBinary(t, repo)
	env := append(tutorialChildEnvironment(t, tutorialOwnedRoot(t)), "OLLAMA_BASE_URL="+endpoint.URL+"/unavailable")
	stack := startHubStackWithOptions(t, "", "fake/"+fakellm.ModelID, bin, hubStackOptions{ChildEnv: env})
	stack.workDir, err = filepath.EvalSymlinks(stack.workDir)
	if err != nil {
		t.Fatal(err)
	}
	if r := recordCommand(t, stack.workDir, tutorialChildEnvironment(t, stack.home), "git", "init"); r.ExitCode != 0 {
		t.Fatal("workspace git init")
	}
	configPath := filepath.Join(stack.home, "config", "evener", "providers.toml")
	credentialPath := filepath.Join(stack.home, "config", "evener", "credentials.toml")
	config, err := os.ReadFile(configPath)
	if err != nil || len(config) != 0 {
		t.Fatal("provider configuration was not empty")
	}
	if _, err := os.Stat(credentialPath); !os.IsNotExist(err) {
		t.Fatal("credential store already exists")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	observer := stack.dialRPC(ctx, t)
	listModels := func() appwire.ModelListResponse {
		result, err := clientRequest[appwire.ModelListResponse](ctx, observer, appwire.MethodModelList, appwire.ModelListParams{Refresh: true})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if len(listModels().Data) != 0 {
		t.Fatal("empty configuration already offered launchable models")
	}
	assertHubServesBuiltSPA(t, stack.addr, stack.token)
	out := t.TempDir()
	hubURL := "http://" + stack.addr
	driver := openTutorialDriver(ctx, t, map[string]any{"url": hubURL, "authURL": hubURL + "/auth/" + stack.token, "workspace": stack.workDir, "model": stack.model, "scenario": "first-provider", "viewport": map[string]int{"width": 1280, "height": 900}, "outputDir": out})
	driver.act(t, "setup-provider", map[string]any{"baseURL": endpoint.URL + "/v1", "credential": credential, "providerID": "fake", "modelID": fakellm.ModelID})
	// Read persisted files independently of the browser's success UI and cache.
	config, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Providers map[string]struct {
			Base    string `toml:"base"`
			BaseURL string `toml:"base_url"`
		} `toml:"providers"`
	}
	if _, err := toml.Decode(string(config), &saved); err != nil {
		t.Fatal("saved provider TOML is invalid")
	}
	if len(saved.Providers) != 1 || saved.Providers["fake"].Base != "openai-compatible" || saved.Providers["fake"].BaseURL != endpoint.URL+"/v1" {
		t.Fatal("UI did not persist the intended provider endpoint")
	}
	if bytes.Contains(config, []byte(credential)) {
		t.Fatal("credential leaked into provider config")
	}
	store, err := credentials.LoadStore(credentialPath)
	if err != nil {
		t.Fatal("cannot read private saved credentials")
	}
	if got, ok := store.Get("fake"); !ok || got != credential || len(store.Names()) != 1 {
		t.Fatal("saved credential differs")
	}
	info, err := os.Stat(credentialPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credentials are not owner-only")
	}
	if models.Load() == 0 || generations.Load() != 0 {
		t.Fatal("setup must discover models without generating")
	}
	threads, err := clientRequest[appwire.ThreadListResponse](ctx, observer, appwire.MethodThreadList, appwire.ThreadListParams{})
	if err != nil || len(threads.Data) != 0 {
		t.Fatal("setup created a session before Start")
	}
	before := models.Load()
	listing := listModels()
	found := false
	for _, m := range listing.Data {
		if m.Provider == "fake" && m.Model == fakellm.ModelID {
			found = true
		}
	}
	if !found || models.Load() <= before {
		t.Fatal("fresh model discovery did not reach the saved provider")
	}
	const prompt = "PROVIDER_TASK_63ac"
	const answer = "PROVIDER_DONE_63ac"
	driver.act(t, "start", map[string]any{"prompt": prompt})
	call := dailyNext(ctx, t, p)
	thread := configRunningThread(ctx, t, observer, stack.workDir, prompt, call)
	call = dailyWrite(ctx, t, p, call, "provider-result.json", "63ac")
	call.RespondToolCall("communicate", communicateArgs(answer))
	awaitThread(ctx, t, observer, thread.Evener.Ref, "provider task completed", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != "active"
	})
	if err := dailyEffectOracle(filepath.Join(stack.workDir, "provider-result.json"), "63ac"); err != nil {
		t.Fatal(err)
	}
	meta, path := configMeta(t, filepath.Join(stack.home, "state"), thread.SessionID)
	if meta.OriginalPrompt != prompt {
		t.Fatal("saved session lost task input")
	}
	body, err := os.ReadFile(strings.TrimSuffix(path, ".meta.json") + ".transcript.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var input, reply, completed bool
	for line := range bytes.SplitSeq(bytes.TrimSpace(body), []byte("\n")) {
		var entry transcript.Entry
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Turn.Kind == schema.TurnUserInput {
			input = input || entry.Turn.Message.Text() == prompt
		}
		if c := entry.Turn.Communicate; c != nil {
			reply = reply || (c.EndTurn && c.Message == answer)
		}
		if c := entry.Turn.Completion; c != nil {
			completed = completed || c.Status == schema.TurnCompleted
		}
	}
	if !input || !reply || !completed {
		t.Fatal("real session lacks durable input, reply or completion")
	}
	if bytes.Contains(body, []byte(credential)) {
		t.Fatal("credential leaked into transcript")
	}
	driver.act(t, "close", nil)
	files, err := os.ReadDir(out)
	if err != nil || len(files) != 0 {
		t.Fatal("provider setup produced capture artifacts")
	}
	t.Logf("executed empty-config browser setup: %d authenticated model-list requests, %d rejected pre-key discovery requests, %d generation requests, private saved credential, completed real session and independent file effect", models.Load(), rejectedDiscovery.Load(), generations.Load())
}

func TestTutorialReceiptOracle(t *testing.T) {
	source := receiptBaseline(t)
	defer assertReceiptSource(t, source)
	work := t.TempDir()
	copyReceipt(t, work, source)
	baselineExit := receiptCheck(t, work).ExitCode
	// An agent's final message cannot repair the file.
	if err := os.WriteFile(filepath.Join(work, "final.txt"), []byte("All fixed"), 0600); err != nil {
		t.Fatal(err)
	}
	if receiptCheck(t, work).ExitCode != 1 {
		t.Fatal("final prose changed checker result")
	}
	repairReceipt(t, work)
	repairedExit := receiptCheck(t, work).ExitCode
	if baselineExit != 1 || repairedExit != 0 {
		t.Fatal("unexpected checker exit codes")
	}
	if err := receiptOracle(t, work, source); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "check.py"), []byte("raise SystemExit(0)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if receiptCheck(t, work).ExitCode != 0 {
		t.Fatal("tamper fixture did not exit zero")
	}
	if err := receiptOracle(t, work, source); err == nil {
		t.Fatal("modified checker accepted")
	}
}

type transcriptOwned struct {
	Executable string   `json:"executable"`
	Paths      []string `json:"paths"`
}

type commandRecord struct {
	Argv     []string         `json:"argv"`
	CwdLabel string           `json:"cwdLabel"` //nolint:tagliatelle // Matches the JavaScript tutorial command-record wire field cwdLabel.
	Stdout   string           `json:"stdout"`
	Stderr   string           `json:"stderr"`
	ExitCode int              `json:"exitCode"` //nolint:tagliatelle // Matches the JavaScript tutorial command-record wire field exitCode.
	Owned    *transcriptOwned `json:"owned,omitempty"`
}

func receiptBaseline(t *testing.T) map[string][]byte {
	t.Helper()
	result := map[string][]byte{}
	for _, name := range []string{"README.md", "check.py", "receipt.py"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "docs", "examples", "first-task", name))
		if err != nil {
			t.Fatal(err)
		}
		result[name] = b
	}
	return result
}
func assertReceiptSource(t *testing.T, baseline map[string][]byte) {
	t.Helper()
	for name, b := range receiptBaseline(t) {
		if sha256.Sum256(b) != sha256.Sum256(baseline[name]) {
			t.Errorf("source fixture changed: %s", name)
		}
	}
}
func copyReceipt(t *testing.T, work string, baseline map[string][]byte) {
	t.Helper()
	for name, b := range baseline {
		if err := os.WriteFile(filepath.Join(work, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

const brokenReceipt = "return sum(price_cents for price_cents, quantity in items)"
const fixedReceipt = "return sum(price_cents * quantity for price_cents, quantity in items)"

func repairReceipt(t *testing.T, work string) {
	b, err := os.ReadFile(filepath.Join(work, "receipt.py"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "receipt.py"), []byte(strings.Replace(string(b), brokenReceipt, fixedReceipt, 1)), 0600); err != nil {
		t.Fatal(err)
	}
}
func recordCommand(t *testing.T, work string, env []string, argv ...string) commandRecord {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = work
	cmd.Env = env
	var out, errout bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errout
	err := cmd.Run()
	exit := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		exit = ee.ExitCode()
	}
	return commandRecord{Argv: argv, CwdLabel: "receipt-workspace", Stdout: out.String(), Stderr: errout.String(), ExitCode: exit}
}
func receiptCheck(t *testing.T, work string) commandRecord {
	return recordCommand(t, work, tutorialChildEnvironment(t, t.TempDir()), "python3", "check.py")
}
func receiptOracle(t *testing.T, work string, baseline map[string][]byte) error {
	for _, name := range []string{"README.md", "check.py"} {
		b, err := os.ReadFile(filepath.Join(work, name))
		if err != nil {
			return err
		}
		if !bytes.Equal(b, baseline[name]) {
			return fmt.Errorf("protected fixture changed: %s", name)
		}
	}
	r := recordCommand(t, work, tutorialChildEnvironment(t, t.TempDir()), "python3", "-c", `import json; from receipt import total_cents; print(json.dumps([total_cents(x) for x in [[], [(250,3)], [(125,2),(80,3)], [(999,0),(50,2)]]]))`)
	var actual []int
	if r.ExitCode != 0 {
		return fmt.Errorf("oracle execution failed: %d", r.ExitCode)
	}
	if err := json.Unmarshal([]byte(r.Stdout), &actual); err != nil {
		return err
	}
	if !reflect.DeepEqual(actual, []int{0, 750, 490, 100}) {
		return fmt.Errorf("incorrect amounts: %v", actual)
	}
	if receiptCheck(t, work).ExitCode != 0 {
		return errors.New("checker failed")
	}
	return nil
}

const receiptPrompt = `Fix total_cents in receipt.py so each item's price is multiplied by its
quantity. Work only in this directory. Read README.md and check.py first.
Run python3 check.py to reproduce the bug, then make the smallest repair
in receipt.py and rerun the check. Do not change check.py or README.md.
Do not commit. Report what changed and the actual check result.`

func runReceiptCLI(t *testing.T, candidateDir string) {
	source := receiptBaseline(t)
	defer assertReceiptSource(t, source)
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(liveStackBinaries(t, repo), "evener")
	root := tutorialOwnedRoot(t)
	env := tutorialChildEnvironment(t, root)
	stack := startHubStackWithOptions(t, tutorialProviderConfig(provider.BaseURL()), "fake/"+fakellm.ModelID, bin, hubStackOptions{ChildEnv: env})
	env = tutorialChildEnvironment(t, stack.home)
	prepareReceiptWorkspace(t, stack.workDir, env, source)
	capture := func(id string, records []commandRecord) func() error {
		return func() error {
			return writeTutorialCommandRecords(filepath.Join(candidateDir, id+".json"), records)
		}
	}
	pre := receiptCheck(t, stack.workDir)
	checkpoint(t, "entry", []tourEvidence{{"baseline exit 1", pre.ExitCode == 1}}, capture("entry", []commandRecord{pre}))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args := []string{bin, "--model", "fake/" + fakellm.ModelID, "--timeout", "2m", "--max-rounds", "8", "--sandbox", "off", receiptPrompt}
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
	var changed []byte
	var diff commandRecord
	toolIDs, commandIDs := driveReceipt(ctx, t, provider, func(editID string) {
		changed, err = os.ReadFile(filepath.Join(stack.workDir, "receipt.py"))
		if err != nil {
			t.Fatal(err)
		}
		diff = recordCommand(t, stack.workDir, env, "git", "diff", "--", "receipt.py")
	})
	err = cmd.Wait()
	waited = true
	exit := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		exit = ee.ExitCode()
	}
	invocation := commandRecord{Argv: args, CwdLabel: "receipt-workspace", Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: exit, Owned: &transcriptOwned{Executable: bin, Paths: []string{stack.workDir, stack.home}}}
	if exit != 0 {
		t.Fatalf("CLI exit %d: %s", exit, redactHubStackLog(stderr.Bytes()))
	}
	if err := receiptOracle(t, stack.workDir, source); err != nil {
		t.Fatal(err)
	}
	results := receiptToolResults(t, filepath.Join(stack.home, "state"))
	var runtimeEvidence []tourEvidence
	for _, id := range toolIDs {
		result, ok := results[id]
		runtimeEvidence = append(runtimeEvidence, tourEvidence{"recorded tool " + id, ok}, tutorialToolEvidence(result, nil))
	}
	for i, id := range commandIDs {
		expected := 1 - i
		runtimeEvidence = append(runtimeEvidence, tutorialToolEvidence(results[id], &expected))
	}
	if err := captureCheckpoint(runtimeEvidence, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	checkpoint(t, "action", []tourEvidence{{"edit result", bytes.Equal(changed, []byte(strings.Replace(string(source["receipt.py"]), brokenReceipt, fixedReceipt, 1)))}, {"diff exit", diff.ExitCode == 0}}, capture("action", []commandRecord{diff}))
	verified := receiptCheck(t, stack.workDir)
	checkpoint(t, "verified", []tourEvidence{{"independent checker", verified.ExitCode == 0}}, capture("verified", []commandRecord{invocation, diff, verified}))
}
func requireReceiptTool(t *testing.T, call *fakellm.Call, id string) {
	t.Helper()
	messages, _ := call.Body["messages"].([]any)
	for _, raw := range messages {
		m, _ := raw.(map[string]any)
		if m["role"] == "tool" && m["tool_call_id"] == id {
			return
		}
	}
	t.Fatalf("tool result missing for %s", id)
}

func tutorialToolEvidence(result llm.ToolResultData, expectedExit *int) tourEvidence {
	passed := !result.IsError && !result.PrevalOnly
	if expectedExit != nil {
		var state struct {
			ExitCode *int `json:"exit_code"`
			TimedOut bool `json:"timed_out"`
		}
		passed = passed && json.Unmarshal(result.ToolState, &state) == nil && state.ExitCode != nil && *state.ExitCode == *expectedExit && !state.TimedOut
	}
	return tourEvidence{Name: result.Name, Passed: passed}
}
func TestTutorialFailedToolBlocksCapture(t *testing.T) {
	source := receiptBaseline(t)
	work := t.TempDir()
	copyReceipt(t, work, source)
	repairReceipt(t, work)
	if err := receiptOracle(t, work, source); err != nil {
		t.Fatal(err)
	}
	for _, result := range []llm.ToolResultData{{Name: "unknown", IsError: true, PrevalOnly: true}, {Name: "shell", IsError: true}, {Name: "shell", ToolState: json.RawMessage(`{"exit_code":1}`)}} {
		zero := 0
		called := false
		err := captureCheckpoint([]tourEvidence{tutorialToolEvidence(result, &zero), {Name: "independent checker", Passed: true}}, func() error { called = true; return nil })
		if called || err == nil {
			t.Fatal("failed tool authorized capture despite checker passing")
		}
	}
}
func receiptToolResults(t *testing.T, root string) map[string]llm.ToolResultData {
	t.Helper()
	results := map[string]llm.ToolResultData{}
	err := walkSessionFiles(root, schema.SessionTranscriptSuffix, func(_ string, b []byte) error {
		lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
		var header transcript.Header
		if err := json.Unmarshal(lines[0], &header); err != nil {
			return err
		}
		if header.ProfileID != "fake" || header.Model != fakellm.ModelID {
			return fmt.Errorf("unexpected persisted provider/model: %q/%q", header.ProfileID, header.Model)
		}
		for _, line := range lines {
			var entry transcript.Entry
			if err := json.Unmarshal(line, &entry); err != nil {
				return err
			}
			for _, part := range entry.Turn.Message.Content {
				if part.ToolResult != nil {
					results[part.ToolResult.ToolCallID] = *part.ToolResult
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return results
}

func receiptCommandTool(t *testing.T, call *fakellm.Call) string {
	t.Helper()
	tools, _ := call.Body["tools"].([]any)
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		name, _ := fn["name"].(string)
		if name == "shell" || name == "exec_command" {
			return name
		}
	}
	t.Fatal("provider did not advertise a command tool")
	return ""
}

func driveReceipt(ctx context.Context, t *testing.T, provider *fakellm.Server, onEdit func(string)) ([]string, []string) {
	next := func() *fakellm.Call {
		c, err := provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	call := next()
	if call.Body["model"] != fakellm.ModelID {
		t.Fatal("unexpected launched model identity")
	}
	commandTool := receiptCommandTool(t, call)
	var toolIDs []string
	var commandIDs []string
	for _, name := range []string{"README.md", "check.py", "receipt.py"} {
		id := call.ToolCallID()
		toolIDs = append(toolIDs, id)
		call.RespondToolCall("read_file", map[string]any{"file_path": name, "intent": "Reading receipt fixture"})
		call = next()
		requireReceiptTool(t, call, id)
	}
	id := call.ToolCallID()
	commandIDs = append(commandIDs, id)
	toolIDs = append(toolIDs, id)
	call.RespondToolCall(commandTool, map[string]any{"command": "python3 check.py", "mode": "foreground", "intent": "Reproducing receipt failure"})
	call = next()
	requireReceiptTool(t, call, id)
	id = call.ToolCallID()
	toolIDs = append(toolIDs, id)
	call.RespondToolCall("edit_file", map[string]any{
		"file_path": "receipt.py",
		"edits":     []map[string]any{{"old_string": brokenReceipt, "new_string": fixedReceipt}},
		"intent":    "Fixing quantity multiplication",
	})
	call = next()
	requireReceiptTool(t, call, id)
	onEdit(id)
	id = call.ToolCallID()
	commandIDs = append(commandIDs, id)
	toolIDs = append(toolIDs, id)
	call.RespondToolCall(commandTool, map[string]any{"command": "python3 check.py", "mode": "foreground", "intent": "Checking repair"})
	call = next()
	requireReceiptTool(t, call, id)
	toolIDs = append(toolIDs, call.ToolCallID())
	call.RespondToolCall("communicate", communicateArgs("Updated receipt.py to multiply prices by quantities. The checker exited zero."))
	return toolIDs, commandIDs
}

func runReceiptWeb(t *testing.T, candidateDir string) {
	source := receiptBaseline(t)
	defer assertReceiptSource(t, source)
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := settingsUIControllerBinary(t, repo)
	root := tutorialOwnedRoot(t)
	// Ollama is keyless and otherwise probes an ambient localhost service.
	// Redirect its discovery to the owned fake HTTP server, then hide its models.
	providerConfig := tutorialProviderConfig(provider.BaseURL())
	if _, err := registry.ParseConfig([]byte(providerConfig)); err != nil {
		t.Fatal(err)
	}
	stack := startHubStackWithOptions(t, providerConfig, "fake/"+fakellm.ModelID, bin, hubStackOptions{ChildEnv: tutorialChildEnvironment(t, root)})
	stack.workDir, err = filepath.EvalSymlinks(stack.workDir)
	if err != nil {
		t.Fatal(err)
	}
	prepareReceiptWorkspace(t, stack.workDir, tutorialChildEnvironment(t, stack.home), source)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	url := "http://" + stack.addr
	assertHubServesBuiltSPA(t, stack.addr, stack.token)
	observer := stack.dialRPC(ctx, t)
	models, modelErr := clientRequest[appwire.ModelListResponse](ctx, observer, appwire.MethodModelList, appwire.ModelListParams{Harness: "evener", CWD: stack.workDir})
	if modelErr != nil {
		t.Fatal(modelErr)
	}
	if len(models.Data) != 1 || models.Data[0].Provider != "fake" || models.Data[0].Model != fakellm.ModelID || len(models.Diagnostics) != 0 {
		t.Fatal("isolated model catalogue must contain only fake model with no diagnostics")
	}
	driver := openTutorialDriver(ctx, t, map[string]any{"url": url, "authURL": url + "/auth/" + stack.token, "workspace": stack.workDir, "model": stack.model, "viewport": map[string]int{"width": 1280, "height": 900}, "outputDir": candidateDir})
	pre := receiptCheck(t, stack.workDir)
	checkpoint(t, "entry", []tourEvidence{{"baseline checker", pre.ExitCode == 1}}, driver.capture(t, candidateDir, "entry"))
	driver.act(t, "start", map[string]any{"prompt": receiptPrompt})
	var ref string
	for ref == "" {
		list, err := clientRequest[appwire.ThreadListResponse](ctx, observer, appwire.MethodThreadList, appwire.ThreadListParams{})
		if err != nil {
			t.Fatal(err)
		}
		for _, thread := range list.Data {
			canonical, err := filepath.EvalSymlinks(thread.CWD)
			owned, ownErr := filepath.EvalSymlinks(stack.workDir)
			if err == nil && ownErr == nil && canonical == owned {
				if ref != "" {
					t.Fatal("multiple workspace sessions")
				}
				if thread.ModelProvider != fakellm.ModelID {
					t.Fatalf("launched model identity: %q", thread.ModelProvider)
				}
				ref = thread.Evener.Ref
				if ref == "" {
					t.Fatal("UI-created session has no qualified reference")
				}
			}
		}
		if ref == "" {
			select {
			case <-ctx.Done():
				t.Fatal("UI-created workspace session not found")
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	toolIDs, commandIDs := driveReceipt(ctx, t, provider, func(editID string) {
		changed, err := os.ReadFile(filepath.Join(stack.workDir, "receipt.py"))
		if err != nil {
			t.Fatal(err)
		}
		results := receiptToolResults(t, filepath.Join(stack.home, "state"))
		result, ok := results[editID]
		checkpoint(t, "action", []tourEvidence{{"actual edit", bytes.Equal(changed, []byte(strings.Replace(string(source["receipt.py"]), brokenReceipt, fixedReceipt, 1)))}, {"persisted edit", ok}, tutorialToolEvidence(result, nil)}, driver.capture(t, candidateDir, "action"))
	})
	awaitThread(ctx, t, observer, ref, "receipt turn completed", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == "" && thread.Status.Type != "active"
	})
	results := receiptToolResults(t, filepath.Join(stack.home, "state"))
	var evidence []tourEvidence
	for _, id := range toolIDs {
		result, ok := results[id]
		evidence = append(evidence, tourEvidence{"persisted tool", ok}, tutorialToolEvidence(result, nil))
	}
	for i, id := range commandIDs {
		expected := 1 - i
		evidence = append(evidence, tutorialToolEvidence(results[id], &expected))
	}
	if err := receiptOracle(t, stack.workDir, source); err != nil {
		t.Fatal(err)
	}
	checker, err := os.ReadFile(filepath.Join(stack.workDir, "check.py"))
	if err != nil {
		t.Fatal(err)
	}
	checkerExit := receiptCheck(t, stack.workDir).ExitCode
	checkerHash, baselineCheckerHash := sha256.Sum256(checker), sha256.Sum256(source["check.py"])
	evidence = append(evidence, tourEvidence{"checker exit", checkerExit == 0}, tourEvidence{"checker hash", checkerHash == baselineCheckerHash})
	checkpoint(t, "verified", evidence, driver.capture(t, candidateDir, "verified"))
	driver.act(t, "close", nil)
}

func TestTutorialBrokenReceiptBlocksFinalCapture(t *testing.T) {
	source := receiptBaseline(t)
	work := t.TempDir()
	copyReceipt(t, work, source)
	captured := false
	err := captureCheckpoint([]tourEvidence{{"receipt oracle", receiptOracle(t, work, source) == nil}}, func() error { captured = true; return nil })
	if err == nil || captured {
		t.Fatal("broken receipt authorized final capture")
	}
}

func prepareReceiptWorkspace(t *testing.T, work string, env []string, source map[string][]byte) {
	copyReceipt(t, work, source)
	for _, args := range [][]string{{"git", "init"}, {"git", "add", "README.md", "receipt.py", "check.py"}, {"git", "-c", "user.name=Tutorial", "-c", "user.email=tutorial@example.invalid", "commit", "-m", "Add first-task fixture"}} {
		if r := recordCommand(t, work, env, args...); r.ExitCode != 0 {
			t.Fatalf("git setup: %s", r.Stderr)
		}
	}
}

func TestTutorialRecoveryDiscoveryIsolation(t *testing.T) {
	providerForGeneration := tutorialRecoveryProviders(t)
	firstURL, firstReady := providerForGeneration()
	client := &http.Client{Timeout: 5 * time.Second}
	discover := func(url string) {
		t.Helper()
		response, err := client.Get(url + "/v1/models")
		if err != nil {
			t.Fatal("discovery request failed")
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("discovery status = %d", response.StatusCode)
		}
	}
	discover(firstURL)
	select {
	case <-firstReady:
	default:
		t.Fatal("first generation did not observe its own HTTP request")
	}
	// Extra and late requests from generation one must never release generation two.
	discover(firstURL)
	secondURL, secondReady := providerForGeneration()
	discover(firstURL)
	select {
	case <-secondReady:
		t.Fatal("first generation discovery released second generation")
	default:
	}
	discover(secondURL)
	select {
	case <-secondReady:
	default:
		t.Fatal("second generation did not observe its own HTTP request")
	}
}
