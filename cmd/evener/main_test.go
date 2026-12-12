package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

func TestRunCLIEnabledPluginsFlagWiresPresenceAndNames(t *testing.T) {
	var stderr bytes.Buffer
	fs, flags := newRunFlagSet(&stderr)
	if err := fs.Parse([]string{"--enabled-plugins= alpha, beta", "prompt"}); err != nil {
		t.Fatal(err)
	}
	got := flags.enabledPlugins.Value()
	if got == nil || !reflect.DeepEqual(*got, []string{"alpha", "beta"}) {
		t.Fatalf("enabled plugins = %#v", got)
	}
}

func TestMainRejectsEnabledPluginsWithResumeBeforeRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	exitCode := 0
	runCalled := false
	deps := defaultMainDeps()
	deps.args = []string{"--enabled-plugins=alpha", "--resume", "session", "prompt"}
	deps.stdout = &stdout
	deps.stderr = &stderr
	deps.exit = func(code int) { exitCode = code }
	deps.run = func(context.Context, runConfig) error { runCalled = true; return nil }
	mainWithDeps(deps)
	if exitCode != 2 {
		t.Fatalf("exit code = %d, want 2", exitCode)
	}
	if runCalled {
		t.Fatal("run called after an enabled-plugin/resume conflict")
	}
	requireOnlyStderr(t, &stdout, &stderr)
}

func TestMainBareInteractiveStartup(t *testing.T) {
	commandTokens := []string{
		"openai", "serve", "launch-check", "upgrade", "install", "plugin",
		"hub", "doctor", "migrate", "models", "providers", "github-copilot",
	}

	type result struct {
		stdout, stderr string
		exits          []int
		dispatchCalls  int
		runCalls       int
	}
	run := func(t *testing.T, args []string, stdin string, mode os.FileMode, dispatchHandled bool) result {
		t.Helper()
		var stdout, stderr bytes.Buffer
		got := result{}
		deps := defaultMainDeps()
		deps.args = args
		deps.stdin = strings.NewReader(stdin)
		deps.stdout = &stdout
		deps.stderr = &stderr
		deps.stdinMode = func() (os.FileMode, error) { return mode, nil }
		deps.exit = func(code int) { got.exits = append(got.exits, code) }
		deps.dispatch = func([]string, io.Reader, io.Writer, io.Writer) (bool, string, error) {
			got.dispatchCalls++
			return dispatchHandled, "evener test", nil
		}
		deps.notify = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
			return ctx, func() {}
		}
		deps.run = func(context.Context, runConfig) error {
			got.runCalls++
			return nil
		}
		mainWithDeps(deps)
		got.stdout = stdout.String()
		got.stderr = stderr.String()
		return got
	}

	t.Run("bare character device gets concise startup guidance", func(t *testing.T) {
		got := run(t, nil, "", os.ModeCharDevice, false)
		if got.runCalls != 0 || got.dispatchCalls != 1 {
			t.Fatalf("run calls = %d, dispatch calls = %d; want no agent run and one side-effect-free dispatch check", got.runCalls, got.dispatchCalls)
		}
		if !reflect.DeepEqual(got.exits, []int{1}) {
			t.Fatalf("exit codes = %v, want [1]", got.exits)
		}
		if got.stdout != "" || got.stderr == "" {
			t.Fatalf("stdout = %q, stderr = %q; want guidance on stderr only", got.stdout, got.stderr)
		}
		printedCommands := make(map[string]bool)
		for line := range strings.SplitSeq(got.stderr, "\n") {
			if fields := strings.Fields(line); len(fields) >= 2 {
				printedCommands[fields[0]] = true
			}
		}
		for _, token := range commandTokens {
			if !printedCommands[token] {
				t.Errorf("startup guidance is missing command token %q", token)
			}
		}
		if strings.Contains(got.stderr, "--model") || strings.Contains(got.stderr, "--timeout") {
			t.Fatalf("bare interactive guidance contains full run flags: %q", got.stderr)
		}
	})

	for _, tc := range []struct {
		name            string
		args            []string
		stdin           string
		mode            os.FileMode
		dispatchHandled bool
		wantExit        []int
		wantRun         int
		wantFullUsage   bool
	}{
		{name: "piped prompt", stdin: "do work", wantRun: 1},
		{name: "empty pipe", wantExit: []int{1}, wantFullUsage: true},
		{name: "explicit flags", args: []string{"--model", "openai/test"}, wantExit: []int{1}, wantFullUsage: true},
		{name: "help", args: []string{"--help"}, mode: os.ModeCharDevice, wantFullUsage: true},
		{name: "resume", args: []string{"--resume", "session-id"}, mode: os.ModeCharDevice, wantRun: 1},
		{name: "subcommand", args: []string{"hub"}, mode: os.ModeCharDevice, dispatchHandled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := run(t, tc.args, tc.stdin, tc.mode, tc.dispatchHandled)
			if !reflect.DeepEqual(got.exits, tc.wantExit) {
				t.Fatalf("exit codes = %v, want %v", got.exits, tc.wantExit)
			}
			if got.runCalls != tc.wantRun {
				t.Fatalf("run calls = %d, want %d", got.runCalls, tc.wantRun)
			}
			if tc.wantFullUsage && (!strings.Contains(got.stderr, "--model") || !strings.Contains(got.stderr, "--timeout")) {
				t.Fatalf("stderr does not contain full run usage flag tokens: %q", got.stderr)
			}
		})
	}
}

// liveRegistryClient builds the client the live CLI tests dispatch through:
// the real registry, so the developer's environment and user layer name the
// instances exactly as a real run would.
func liveRegistryClient(t *testing.T) *llm.Client {
	t.Helper()
	r, err := registry.Load()
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	return llm.NewClient(llm.WithRegistry(r))
}

// TestNewSessionFromEnv verifies that we can create a working session
// from environment variables. This is the core wiring test.
func TestNewSessionFromEnv(t *testing.T) {
	requireLiveOpenAI(t)

	client := liveRegistryClient(t)

	profile := provider.NewOpenAIProfile("gpt-5.4-mini")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	sess, err := agent.NewSession(client, profile, env, agent.SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Session should emit SESSION_START on creation.
	select {
	case ev := <-sess.Events():
		if ev.Kind != events.EventSessionStart {
			t.Fatalf("expected SESSION_START, got %s", ev.Kind)
		}
	default:
		t.Fatal("expected SESSION_START event")
	}
}

// TestProcessInputSimplePrompt sends a simple prompt to the model and verifies
// that the session returns a non-empty text response.
func TestProcessInputSimplePrompt(t *testing.T) {
	requireLiveOpenAI(t)

	client := liveRegistryClient(t)

	profile := provider.NewOpenAIProfile("gpt-5.4-mini")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	sess, err := agent.NewSession(client, profile, env, agent.SessionConfig{
		MaxToolRoundsPerInput: 5,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	// Drain SESSION_START.
	<-sess.Events()

	ctx := context.Background()
	result, err := sess.ProcessInput(ctx, "Reply with exactly: HELLO EVENER", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(strings.ToUpper(result), "HELLO EVENER") {
		t.Fatalf("expected response to contain 'HELLO EVENER', got: %q", result)
	}
}

// TestProcessInputWithToolUse sends a prompt that requires the model to use a tool
// (write a file), then verifies the file was created.
func TestProcessInputWithToolUse(t *testing.T) {
	requireLiveOpenAI(t)

	client := liveRegistryClient(t)

	tmpDir := t.TempDir()
	profile := provider.NewOpenAIProfile("gpt-5.4-mini")
	env := execenv.NewLocalExecutionEnvironment(tmpDir)

	sess, err := agent.NewSession(client, profile, env, agent.SessionConfig{
		MaxToolRoundsPerInput: 10,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	// Drain SESSION_START.
	<-sess.Events()

	ctx := context.Background()
	_, err = sess.ProcessInput(ctx, "Create a file called hello.txt in the working directory "+tmpDir+" containing exactly the text 'Hello from evener'. Use the write_file tool. Do not explain, just create the file.", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	content, err := os.ReadFile(tmpDir + "/hello.txt")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(content), "Hello from evener") {
		t.Fatalf("expected file to contain 'Hello from evener', got: %q", string(content))
	}
}

func TestOpenAIDispatchesFromTopLevel(t *testing.T) {
	t.Setenv("EVENER_STATE_DIR", t.TempDir())

	origStatus := openAIStatusAction
	t.Cleanup(func() { openAIStatusAction = origStatus })

	openAIStatusAction = func(string, string) (authopenai.AuthStatus, error) {
		return authopenai.AuthStatus{
			SignedIn: true,
			Source:   authopenai.AuthSourceEnv,
		}, nil
	}

	var stdout, stderr bytes.Buffer
	handled, label, err := dispatchCLICommand([]string{"openai", "status"}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("dispatchCLICommand() error = %v", err)
	}
	if !handled {
		t.Fatal("dispatchCLICommand() handled = false, want true")
	}
	if label != "evener openai" {
		t.Fatalf("dispatchCLICommand() label = %q, want %q", label, "evener openai")
	}
	if got := strings.TrimSpace(stdout.String()); got != "state=signed-in source=env" {
		t.Fatalf("stdout = %q, want %q", got, "state=signed-in source=env")
	}
}

func TestOpenAIHelpShowsCommands(t *testing.T) {
	var stdout, stderr bytes.Buffer

	if err := runOpenAI(nil, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("runOpenAI() error = %v", err)
	}

	usage := stderr.String()
	if !strings.Contains(usage, "Usage: evener openai <command>") {
		t.Fatalf("usage = %q, want openai usage header", usage)
	}
	if !strings.Contains(usage, "login") || !strings.Contains(usage, "logout") || !strings.Contains(usage, "status") {
		t.Fatalf("usage = %q, want listed commands", usage)
	}
}

func TestResolveOpenAIResponsesContinuation(t *testing.T) {
	getenv := func(name string) string {
		if name == envvars.EVENEROpenAIResponsesContinuation.Name {
			return " auto "
		}
		return ""
	}
	if got := resolveOpenAIResponsesContinuation(" off ", getenv); got != "off" {
		t.Fatalf("CLI value = %q, want off", got)
	}
	if got := resolveOpenAIResponsesContinuation("", getenv); got != "auto" {
		t.Fatalf("env fallback = %q, want auto", got)
	}
	if got := resolveOpenAIResponsesContinuation("  ", func(string) string { return " off " }); got != "off" {
		t.Fatalf("blank CLI env fallback = %q, want off", got)
	}
}

func TestPrintRunEnvVars_IncludesOpenAIResponsesContinuation(t *testing.T) {
	var b strings.Builder
	printRunEnvVars(&b)
	if !strings.Contains(b.String(), envvars.EVENEROpenAIResponsesContinuation.Name) {
		t.Fatalf("run env help missing %s: %s", envvars.EVENEROpenAIResponsesContinuation.Name, b.String())
	}
	// Every other provider reads its own key and base URL; the help says so
	// rather than listing a roster that would drift from the registry.
	if !strings.Contains(b.String(), "<ID>_API_KEY / <ID>_BASE_URL") {
		t.Fatalf("run env help does not point at per-instance provider vars: %s", b.String())
	}
}

// TestOpenAISubcommandHelpReturnsErrHelp verifies that each openai subcommand
// prints its own usage and returns flag.ErrHelp when invoked with --help, so
// main can detect it and exit 0 without a "flag: help requested" error line.
func TestOpenAISubcommandHelpReturnsErrHelp(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		usagePrefix string
	}{
		{name: "login", args: []string{"login", "--help"}, usagePrefix: "Usage: evener openai login"},
		{name: "logout", args: []string{"logout", "--help"}, usagePrefix: "Usage: evener openai logout"},
		{name: "status", args: []string{"status", "--help"}, usagePrefix: "Usage: evener openai status"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runOpenAI(tc.args, strings.NewReader(""), &stdout, &stderr)
			if !errors.Is(err, flag.ErrHelp) {
				t.Fatalf("runOpenAI(%v) err = %v, want flag.ErrHelp", tc.args, err)
			}
			if !strings.Contains(stderr.String(), tc.usagePrefix) {
				t.Fatalf("stderr = %q, want prefix %q", stderr.String(), tc.usagePrefix)
			}
		})
	}
}

func TestTopLevelHelpShowsReasoningEffort(t *testing.T) {
	var stderr bytes.Buffer
	fs, _ := newRunFlagSet(&stderr)
	fs.Usage()
	usage := stderr.String()
	if !strings.Contains(usage, "--reasoning-effort") {
		t.Fatalf("evener --help missing --reasoning-effort:\n%s", usage)
	}
}

func TestTopLevelHelpListsSubcommands(t *testing.T) {
	var stderr bytes.Buffer
	fs, _ := newRunFlagSet(&stderr)
	fs.Usage()
	usage := stderr.String()

	for _, cmd := range []string{"openai", "serve", "launch-check", "upgrade", "install", "plugin", "hub", "doctor", "migrate", "models", "providers", "github-copilot"} {
		// The indented row, not a bare substring: "install" also appears inside
		// "Upgrade installed Evener binaries", so only the command row proves the
		// subcommand is listed.
		if !strings.Contains(usage, "  "+cmd+" ") {
			t.Errorf("usage missing subcommand %q:\n%s", cmd, usage)
		}
	}
	if !strings.Contains(usage, "Commands:") {
		t.Errorf("usage missing Commands section:\n%s", usage)
	}
}

func TestTopLevelHelpListsEveryRegisteredFlag(t *testing.T) {
	var stderr bytes.Buffer
	fs, _ := newRunFlagSet(&stderr)
	fs.Usage()
	usage := stderr.String()

	fs.VisitAll(func(f *flag.Flag) {
		want := "--" + f.Name
		if !strings.Contains(usage, want) {
			t.Errorf("usage missing registered flag %s:\n%s", want, usage)
		}
	})
}

func TestOpenAIStateDirDefaultIsUserScoped(t *testing.T) {
	xdgStateHome := t.TempDir()
	projectStateDir := filepath.Join(t.TempDir(), "project-state")
	t.Setenv("XDG_STATE_HOME", xdgStateHome)
	t.Setenv("EVENER_STATE_DIR", projectStateDir)

	workDirA := filepath.Join(t.TempDir(), "repo-a")
	workDirB := filepath.Join(t.TempDir(), "repo-b")
	if err := os.MkdirAll(workDirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDirB, 0o755); err != nil {
		t.Fatal(err)
	}

	gotA, err := resolveOpenAIStateDir(workDirA, "")
	if err != nil {
		t.Fatalf("resolveOpenAIStateDir() error = %v", err)
	}
	gotB, err := resolveOpenAIStateDir(workDirB, "")
	if err != nil {
		t.Fatalf("resolveOpenAIStateDir() error = %v", err)
	}
	want := filepath.Join(xdgStateHome, "evener")
	if gotA != want || gotB != want {
		t.Fatalf("state dirs = %q, %q; want both %q", gotA, gotB, want)
	}
}

func TestOpenAILoginPrintsURLAndSupportsManualFallback(t *testing.T) {
	// Force browser mode so this test is deterministic regardless of the
	// host's $DISPLAY / SSH env. The auto-detection path is covered by
	// dedicated tests below.
	t.Setenv("EVENER_LOGIN_HEADLESS", "0")

	stateDir := t.TempDir()
	redirectURL := "http://127.0.0.1:1455/auth/callback?code=manual-code&state=expected-state"

	origLogin := openAILoginAction
	origBrowser := openAIBrowserOpener
	t.Cleanup(func() {
		openAILoginAction = origLogin
		openAIBrowserOpener = origBrowser
	})

	openAIBrowserOpener = func(url string) error {
		if !strings.Contains(url, "oauth/authorize") {
			t.Fatalf("browser URL = %q, want authorize endpoint", url)
		}
		return nil
	}
	openAILoginAction = func(ctx context.Context, gotStateDir string, _ string, openBrowser func(string) error, readRedirectURL func(context.Context) (string, error)) (authopenai.AuthStatus, error) {
		if gotStateDir != stateDir {
			t.Fatalf("stateDir = %q, want %q", gotStateDir, stateDir)
		}
		if err := openBrowser("https://auth.openai.com/oauth/authorize?client_id=test"); err != nil {
			t.Fatalf("openBrowser() error = %v", err)
		}
		gotRedirectURL, err := readRedirectURL(ctx)
		if err != nil {
			t.Fatalf("readRedirectURL() error = %v", err)
		}
		if gotRedirectURL != redirectURL {
			t.Fatalf("redirect URL = %q, want %q", gotRedirectURL, redirectURL)
		}
		return authopenai.AuthStatus{
			SignedIn: true,
			Source:   authopenai.AuthSourceOAuth,
			Email:    "user@example.com",
		}, nil
	}

	var stdout, stderr bytes.Buffer
	if err := runOpenAI([]string{"login", "--state-dir", stateDir}, strings.NewReader(redirectURL+"\n"), &stdout, &stderr); err != nil {
		t.Fatalf("runOpenAI() error = %v", err)
	}

	if got := stdout.String(); !strings.Contains(got, "url=https://auth.openai.com/oauth/authorize?client_id=test") {
		t.Fatalf("stdout = %q, want printed authorize URL", got)
	}
	if got := strings.TrimSpace(stdout.String()); !strings.Contains(got, "state=signed-in source=oauth email=user@example.com") {
		t.Fatalf("stdout = %q, want signed-in status line", got)
	}
	if stderr.Len() == 0 {
		t.Fatal("stderr is empty, want the manual redirect prompt there, off the script-friendly stdout")
	}
}

func TestOpenAIDeviceLoginPrintsCodeAndStatus(t *testing.T) {
	stateDir := t.TempDir()

	origDevice := openAIDeviceLoginAction
	t.Cleanup(func() { openAIDeviceLoginAction = origDevice })

	openAIDeviceLoginAction = func(ctx context.Context, gotStateDir string, _ string, showPrompt func(authopenai.DeviceCode), notifyConcurrentLogin func()) (authopenai.AuthStatus, error) {
		if gotStateDir != stateDir {
			t.Fatalf("stateDir = %q, want %q", gotStateDir, stateDir)
		}
		if showPrompt == nil {
			t.Fatal("showPrompt = nil, want CLI prompt callback")
		}
		if notifyConcurrentLogin == nil {
			t.Fatal("notifyConcurrentLogin = nil, want CLI concurrent-login callback")
		}
		showPrompt(authopenai.DeviceCode{
			VerificationURL: "https://auth.openai.com/codex/device",
			UserCode:        "ABC-1234",
		})
		return authopenai.AuthStatus{
			SignedIn: true,
			Source:   authopenai.AuthSourceOAuth,
			Email:    "headless@example.com",
		}, nil
	}

	var stdout, stderr bytes.Buffer
	if err := runOpenAI([]string{"login", "--device", "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("runOpenAI() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "device_code_url=https://auth.openai.com/codex/device") {
		t.Fatalf("stdout = %q, want device_code_url line", out)
	}
	if !strings.Contains(out, "device_code=ABC-1234") {
		t.Fatalf("stdout = %q, want device_code line", out)
	}
	if !strings.Contains(out, "state=signed-in source=oauth email=headless@example.com") {
		t.Fatalf("stdout = %q, want signed-in status line", out)
	}
	if !strings.Contains(stderr.String(), "ABC-1234") {
		t.Fatalf("stderr = %q, want human-readable code", stderr.String())
	}
	if !strings.Contains(stdout.String(), "auth_mode=device") {
		t.Fatalf("stdout = %q, want auth_mode=device line", stdout.String())
	}
}

func TestIsHeadlessLoginForDecisionTable(t *testing.T) {
	cases := []struct {
		name string
		goos string
		env  map[string]string
		want bool
	}{
		{
			name: "EVENER_LOGIN_HEADLESS=1 forces headless",
			goos: "darwin",
			env:  map[string]string{"EVENER_LOGIN_HEADLESS": "1"},
			want: true,
		},
		{
			name: "EVENER_LOGIN_HEADLESS=true forces headless",
			goos: "linux",
			env:  map[string]string{"EVENER_LOGIN_HEADLESS": "true", "DISPLAY": ":0"},
			want: true,
		},
		{
			name: "EVENER_LOGIN_HEADLESS=0 forces not headless even without DISPLAY",
			goos: "linux",
			env:  map[string]string{"EVENER_LOGIN_HEADLESS": "0"},
			want: false,
		},
		{
			name: "EVENER_LOGIN_HEADLESS=false beats SSH_CONNECTION",
			goos: "linux",
			env:  map[string]string{"EVENER_LOGIN_HEADLESS": "false", "SSH_CONNECTION": "1.2.3.4 22 5.6.7.8 22"},
			want: false,
		},
		{
			name: "SSH_CONNECTION set → headless (mac)",
			goos: "darwin",
			env:  map[string]string{"SSH_CONNECTION": "1.2.3.4 22 5.6.7.8 22"},
			want: true,
		},
		{
			name: "SSH_TTY set → headless (windows)",
			goos: "windows",
			env:  map[string]string{"SSH_TTY": "/dev/pts/0"},
			want: true,
		},
		{
			name: "linux with no DISPLAY and no WAYLAND and no SSH → headless",
			goos: "linux",
			env:  map[string]string{},
			want: true,
		},
		{
			name: "linux with DISPLAY=:0 and no SSH → not headless",
			goos: "linux",
			env:  map[string]string{"DISPLAY": ":0"},
			want: false,
		},
		{
			name: "linux with WAYLAND_DISPLAY set → not headless",
			goos: "linux",
			env:  map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
			want: false,
		},
		{
			name: "darwin with no DISPLAY → not headless",
			goos: "darwin",
			env:  map[string]string{},
			want: false,
		},
		{
			name: "windows with no DISPLAY → not headless",
			goos: "windows",
			env:  map[string]string{},
			want: false,
		},
		{
			name: "freebsd treated like linux: no DISPLAY → headless",
			goos: "freebsd",
			env:  map[string]string{},
			want: true,
		},
	}

	for _, tc := range cases {

		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string { return tc.env[key] }
			if got := isHeadlessLoginFor(tc.goos, getenv); got != tc.want {
				t.Fatalf("isHeadlessLoginFor(%q, env=%v) = %v, want %v", tc.goos, tc.env, got, tc.want)
			}
		})
	}
}

func TestChooseLoginModeRespectsExplicitFlags(t *testing.T) {
	// Force the auto-detection result to "device" so we can verify that
	// explicit flags win over auto-detection.
	t.Setenv("EVENER_LOGIN_HEADLESS", "1")

	mode, _ := chooseLoginMode(true, false)
	if mode != "device" {
		t.Fatalf("--device forced: mode = %q, want device", mode)
	}
	mode, _ = chooseLoginMode(false, true)
	if mode != "browser" {
		t.Fatalf("--no-device forced: mode = %q, want browser", mode)
	}
	mode, reason := chooseLoginMode(false, false)
	if mode != "device" {
		t.Fatalf("auto + headless env: mode = %q, want device", mode)
	}
	if reason != "auto_no_display" {
		t.Fatalf("auto reason = %q, want auto_no_display", reason)
	}

	t.Setenv("EVENER_LOGIN_HEADLESS", "0")
	mode, reason = chooseLoginMode(false, false)
	if mode != "browser" {
		t.Fatalf("auto + not-headless env: mode = %q, want browser", mode)
	}
	if reason != "auto" {
		t.Fatalf("auto reason = %q, want auto", reason)
	}
}

func TestOpenAILoginRejectsConflictingFlags(t *testing.T) {
	stateDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	err := runOpenAI([]string{"login", "--device", "--no-device", "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("runOpenAI(--device --no-device) error = nil, want conflicting flags error")
	}
	if !errors.Is(err, errConflictingLoginFlows) {
		t.Fatalf("error = %v, want errConflictingLoginFlows", err)
	}
}

// TestOpenAILoginAutoSelectsDeviceWhenHeadless verifies that with no
// explicit --device flag, an environment that looks headless routes us
// through the device-code action.
func TestOpenAILoginAutoSelectsDeviceWhenHeadless(t *testing.T) {
	t.Setenv("EVENER_LOGIN_HEADLESS", "1")
	stateDir := t.TempDir()

	origDevice := openAIDeviceLoginAction
	origLogin := openAILoginAction
	t.Cleanup(func() {
		openAIDeviceLoginAction = origDevice
		openAILoginAction = origLogin
	})

	deviceCalled := false
	openAIDeviceLoginAction = func(ctx context.Context, gotStateDir string, _ string, showPrompt func(authopenai.DeviceCode), _ func()) (authopenai.AuthStatus, error) {
		deviceCalled = true
		if gotStateDir != stateDir {
			t.Fatalf("stateDir = %q, want %q", gotStateDir, stateDir)
		}
		showPrompt(authopenai.DeviceCode{
			VerificationURL: "https://auth.openai.com/codex/device",
			UserCode:        "AUTO-9999",
		})
		return authopenai.AuthStatus{
			SignedIn: true,
			Source:   authopenai.AuthSourceOAuth,
			Email:    "auto@example.com",
		}, nil
	}
	openAILoginAction = func(ctx context.Context, _ string, _ string, _ func(string) error, _ func(context.Context) (string, error)) (authopenai.AuthStatus, error) {
		t.Fatal("openAILoginAction (browser) called, want device path")
		return authopenai.AuthStatus{}, nil
	}

	var stdout, stderr bytes.Buffer
	if err := runOpenAI([]string{"login", "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("runOpenAI() error = %v", err)
	}
	if !deviceCalled {
		t.Fatal("device login action not called, want auto-detected device flow")
	}
	out := stdout.String()
	if !strings.Contains(out, "auth_mode=device") {
		t.Fatalf("stdout = %q, want auth_mode=device line", out)
	}
	if !strings.Contains(out, "auth_mode_reason=auto_no_display") {
		t.Fatalf("stdout = %q, want auth_mode_reason=auto_no_display in auth_mode line", out)
	}
	if strings.Contains(out, "auth_mode=device ") && strings.Contains(out, "(") {
		t.Fatalf("stdout = %q, want script-friendly auth_mode fields without parenthetical text", out)
	}
	if !strings.Contains(out, "device_code=AUTO-9999") {
		t.Fatalf("stdout = %q, want device_code line from stubbed action", out)
	}
}

func TestOpenAIStatusIsCompactAndScriptFriendly(t *testing.T) {
	stateDir := t.TempDir()

	origStatus := openAIStatusAction
	t.Cleanup(func() { openAIStatusAction = origStatus })

	expiry := time.Date(2026, 5, 8, 1, 2, 3, 0, time.UTC)
	openAIStatusAction = func(gotStateDir string, _ string) (authopenai.AuthStatus, error) {
		if gotStateDir != stateDir {
			t.Fatalf("stateDir = %q, want %q", gotStateDir, stateDir)
		}
		return authopenai.AuthStatus{
			SignedIn:     true,
			Source:       authopenai.AuthSourceOAuth,
			Email:        "user@example.com",
			AccountID:    "acct_123",
			WorkspaceID:  "ws_123",
			Expiry:       expiry,
			NeedsRefresh: true,
			NeedsLogin:   false,
		}, nil
	}

	var stdout, stderr bytes.Buffer
	if err := runOpenAI([]string{"status", "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("runOpenAI() error = %v", err)
	}

	if got := strings.TrimSpace(stdout.String()); got != "state=signed-in source=oauth email=user@example.com account_id=acct_123 workspace_id=ws_123 expiry=2026-05-08T01:02:03Z needs_refresh=true needs_login=false" {
		t.Fatalf("stdout = %q", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestOpenAILogoutDeletesOnlyEvenerOwnedAuthState(t *testing.T) {
	// Isolate from any OPENAI_API_KEY / stored OAuth in the dev environment
	// so the post-logout status reports signed-out, not env-fallback.
	oaitest.IsolateOpenAIAuth(t)
	stateDir := t.TempDir()

	if err := authopenai.SaveAuth(stateDir, "openai-codex", authopenai.AuthRecord{
		Version:      1,
		Provider:     "openai",
		Source:       authopenai.AuthSourceOAuth,
		ObtainedAt:   time.Date(2026, 5, 7, 23, 15, 0, 0, time.UTC),
		TokenType:    "Bearer",
		Scope:        "openid profile email offline_access",
		AccessToken:  "access-token",
		RefreshToken: "refresh-token",
		Expiry:       time.Date(2026, 5, 8, 0, 15, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	keepPath := filepath.Join(stateDir, "keep.txt")
	if err := os.WriteFile(keepPath, []byte("keep"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := runOpenAI([]string{"logout", "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("runOpenAI() error = %v", err)
	}

	if _, err := os.Stat(authopenai.AuthFilePath(stateDir, "openai-codex")); !os.IsNotExist(err) {
		t.Fatalf("auth file stat error = %v, want not exist", err)
	}
	if _, err := os.Stat(keepPath); err != nil {
		t.Fatalf("keep file stat error = %v, want nil", err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "state=signed-out source=signed-out deleted=true" {
		t.Fatalf("stdout = %q, want signed-out logout result", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestRunOpenAI_HelpAndUnknown(t *testing.T) {
	t.Run("help", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runOpenAI([]string{"help"}, strings.NewReader(""), &stdout, &stderr)
		if err != nil {
			t.Fatalf("runOpenAI(help) error = %v", err)
		}
		requireOnlyStderr(t, &stdout, &stderr)
	})

	t.Run("unknown command", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runOpenAI([]string{"frobnicate"}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatal("runOpenAI(frobnicate) error = nil, want error")
		}
		if unknown, ok := errors.AsType[*unknownSubcommandError](err); !ok || unknown.name != "frobnicate" {
			t.Fatalf("error = %v, want an unknownSubcommandError naming frobnicate", err)
		}
		requireOnlyStderr(t, &stdout, &stderr)
	})
}

func TestRunOpenAILogout_Errors(t *testing.T) {
	t.Run("unexpected arguments", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runOpenAILogout([]string{"unexpected-arg"}, &stdout, &stderr)
		if err == nil {
			t.Fatal("runOpenAILogout(unexpected-arg) error = nil, want error")
		}
		if !errors.Is(err, errUnexpectedArguments) {
			t.Fatalf("error = %v, want errUnexpectedArguments", err)
		}
	})

	t.Run("invalid flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runOpenAILogout([]string{"--invalid-flag"}, &stdout, &stderr)
		if err == nil {
			t.Fatal("runOpenAILogout(--invalid-flag) error = nil, want error")
		}
		// The usage lists the subcommand's own flags; the flag package's error
		// line names only the flag it rejected.
		if !strings.Contains(stderr.String(), "--state-dir") || stdout.Len() != 0 {
			t.Fatalf("stdout = %q, stderr = %q; want the flag error and usage on stderr only", stdout.String(), stderr.String())
		}
	})
}

func TestMakeRedirectURLReader_ContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reader := makeRedirectURLReader(strings.NewReader("http://example.com\n"), &bytes.Buffer{})
	_, err := reader(ctx)
	if err == nil {
		t.Fatal("expected error for cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestMakeRedirectURLReader_EmptyLine(t *testing.T) {
	reader := makeRedirectURLReader(strings.NewReader("\n"), &bytes.Buffer{})
	_, err := reader(context.Background())
	if err == nil {
		t.Fatal("expected error for empty line")
	}
	if !errors.Is(err, errRedirectURLRequired) {
		t.Fatalf("error = %v, want errRedirectURLRequired", err)
	}
}

func TestDispatchCLICommand_ServeError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	// runServe rather than the production runServeWithScratchReclaim, which is
	// the same path plus the scratch reclaim: reclaiming belongs to a real daemon
	// start, and a test that dispatches serve must not sweep the developer's own
	// scratch bases.
	handled, label, err := dispatchCLICommandWith([]string{"serve"}, strings.NewReader(""), &stdout, &stderr,
		cliCommandRunners{serve: runServe})
	if err == nil {
		t.Fatal("dispatchCLICommand(serve) error = nil, want error")
	}
	if !handled {
		t.Fatal("dispatchCLICommand(serve) handled = false, want true")
	}
	if label != "evener serve" {
		t.Fatalf("label = %q, want 'evener serve'", label)
	}
}

func TestDispatchCLICommand_Default(t *testing.T) {
	var stdout, stderr bytes.Buffer
	handled, label, err := dispatchCLICommand([]string{"frobnicate"}, strings.NewReader(""), &stdout, &stderr)
	if handled {
		t.Fatal("dispatchCLICommand(frobnicate) handled = true, want false")
	}
	if label != "" {
		t.Fatalf("label = %q, want empty", label)
	}
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
}

func TestDispatchCLICommand_NoArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	handled, label, err := dispatchCLICommand([]string{}, strings.NewReader(""), &stdout, &stderr)
	if handled {
		t.Fatal("dispatchCLICommand([]) handled = true, want false")
	}
	if label != "" {
		t.Fatalf("label = %q, want empty", label)
	}
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
}

func TestDrainEventsHuman_CommunicateAndSkillActivated(t *testing.T) {
	ch := make(chan events.SessionEvent, 3)
	ch <- events.SessionEvent{Kind: events.EventCommunicate, Data: events.CommunicateData{
		Message: "hello", EndTurn: true,
	}}
	ch <- events.SessionEvent{Kind: events.EventCommunicate, Data: events.CommunicateData{
		Message: "continuing", EndTurn: false,
	}}
	ch <- events.SessionEvent{Kind: events.EventSkillActivated, Data: events.SkillActivatedData{
		Name: "debug-skill",
	}}
	close(ch)
	var buf bytes.Buffer
	done := drainEventsHuman(ch, &buf)
	<-done
	out := buf.String()
	if !strings.Contains(out, "[communicate:end_turn] hello") {
		t.Errorf("expected end_turn communicate line for 'hello', got: %q", out)
	}
	if !strings.Contains(out, "[communicate] continuing") {
		t.Errorf("expected regular communicate line for 'continuing', got: %q", out)
	}
	if strings.Contains(out, "[communicate] hello") {
		t.Errorf("'hello' (EndTurn=true) must not get the regular prefix, got: %q", out)
	}
	if strings.Contains(out, "[communicate:end_turn] continuing") {
		t.Errorf("'continuing' (EndTurn=false) must not get the end_turn prefix, got: %q", out)
	}
	if !strings.Contains(out, "[skill] activated debug-skill") {
		t.Errorf("expected skill activated line, got: %q", out)
	}
}

func TestRunOpenAILogin_Errors(t *testing.T) {
	t.Run("unexpected arguments", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runOpenAILogin([]string{"unexpected"}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatal("runOpenAILogin(unexpected) error = nil, want error")
		}
		if !errors.Is(err, errUnexpectedArguments) {
			t.Fatalf("error = %v, want errUnexpectedArguments", err)
		}
	})

	t.Run("invalid flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := runOpenAILogin([]string{"--invalid"}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatal("runOpenAILogin(--invalid) error = nil, want error")
		}
		// The usage lists the subcommand's own flags; the flag package's error
		// line names only the flag it rejected.
		if !strings.Contains(stderr.String(), "--state-dir") || stdout.Len() != 0 {
			t.Fatalf("stdout = %q, stderr = %q; want the flag error and usage on stderr only", stdout.String(), stderr.String())
		}
	})
}

// requireOnlyStderr fails the test unless a command wrote its usage or
// refusal to stderr and left stdout, the script-facing stream, empty.
func requireOnlyStderr(t *testing.T, stdout, stderr *bytes.Buffer) {
	t.Helper()
	if stderr.Len() == 0 || stdout.Len() != 0 {
		t.Fatalf("stdout = %q, stderr = %q; want output on stderr only", stdout.String(), stderr.String())
	}
}

func TestMainCodeWorkerEarlyDispatch(t *testing.T) {
	var stdin, stdout, stderr bytes.Buffer
	initFrame, err := codemodewire.NewFrame(codemodewire.FrameInit, 1, 0, "init-bad", codemodewire.InitPayload{
		ProtocolVersion: codemodewire.ProtocolVersion + 1,
		BuildID:         "wrong",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := codemodewire.WriteFrame(&stdin, initFrame); err != nil {
		t.Fatal(err)
	}

	dispatchCalled := false
	exitCode := 0
	deps := defaultMainDeps()
	deps.args = []string{"_code-worker"}
	deps.stdin = &stdin
	deps.stdout = &stdout
	deps.stderr = &stderr
	deps.exit = func(code int) { exitCode = code }
	deps.dispatch = func([]string, io.Reader, io.Writer, io.Writer) (bool, string, error) {
		dispatchCalled = true
		return false, "", nil
	}
	mainWithDeps(deps)

	if dispatchCalled {
		t.Fatal("_code-worker must dispatch before deps.dispatch")
	}
	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1 on protocol mismatch", exitCode)
	}
	if stderr.Len() == 0 {
		t.Fatal("expected diagnostic on stderr")
	}
	fr := codemodewire.NewFrameReader(&stdout, codemodewire.MaxFrameBytes)
	f, err := fr.ReadFrame()
	if err != nil || f.Type != codemodewire.FrameReady {
		t.Fatalf("stdout must contain valid ready NDJSON frame, got (%v, %v)", f.Type, err)
	}
}
