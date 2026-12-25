package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"

	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/envvars"
)

// codexInstance is the instance `evener openai` manages when no --instance
// names another: the curated OAuth provider, whose record is
// auth/openai-codex.json under the state root (spec §9.5, §14.1). An
// instance named openai is the platform API and never reads that record.
const codexInstance = "openai-codex"

type openAILoginService interface {
	Login(context.Context, string, string) (authopenai.AuthStatus, error)
}

type openAIDeviceLoginService interface {
	LoginWithDevice(context.Context, string, string, func(authopenai.DeviceCode)) (authopenai.AuthStatus, error)
}

var openAILoginServiceFactory = func(openBrowser func(string) error, readRedirectURL func(context.Context) (string, error)) openAILoginService {
	return authopenai.NewService(authopenai.DefaultConfig(), nil).
		WithBrowserOpener(openBrowser).
		WithManualRedirectReader(readRedirectURL)
}

var openAILoginAction = func(ctx context.Context, stateDir, instanceName string, openBrowser func(string) error, readRedirectURL func(context.Context) (string, error)) (authopenai.AuthStatus, error) {
	return openAILoginServiceFactory(openBrowser, readRedirectURL).Login(ctx, stateDir, instanceName)
}

var openAIDeviceLoginServiceFactory = func(notifyConcurrentLogin func()) openAIDeviceLoginService {
	return authopenai.NewService(authopenai.DefaultConfig(), nil).
		WithConcurrentLoginNotifier(notifyConcurrentLogin)
}

var openAIDeviceLoginAction = func(ctx context.Context, stateDir, instanceName string, showPrompt func(authopenai.DeviceCode), notifyConcurrentLogin func()) (authopenai.AuthStatus, error) {
	return openAIDeviceLoginServiceFactory(notifyConcurrentLogin).LoginWithDevice(ctx, stateDir, instanceName, showPrompt)
}

var (
	resolveOpenAIStateDirAction = resolveOpenAIStateDir
	isHeadlessLoginAction       = isHeadlessLogin
)

// browserOpenCommand names the command that opens rawURL in the default
// browser on goos.
func browserOpenCommand(goos, rawURL string) (name string, args []string) {
	switch goos {
	case "darwin":
		return "open", []string{rawURL}
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", rawURL}
	default:
		return "xdg-open", []string{rawURL}
	}
}

var openAIBrowserOpener = func(rawURL string) error {
	name, args := browserOpenCommand(runtime.GOOS, rawURL)
	return exec.Command(name, args...).Start()
}

var (
	// errConflictingLoginFlows identifies a login that forces both the device
	// and the browser flow.
	errConflictingLoginFlows = errors.New("conflicting flags: --device and --no-device cannot both be set")
	// errRedirectURLRequired identifies an empty answer to the manual redirect
	// URL prompt.
	errRedirectURLRequired = errors.New("redirect URL is required")
)

func runOpenAI(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printOpenAIUsage(stderr)
		return nil
	}

	switch args[0] {
	case "login":
		return runOpenAILogin(args[1:], stdin, stdout, stderr)
	case "logout":
		return runOpenAILogout(args[1:], stdout, stderr)
	case "status":
		return runOpenAIStatus(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printOpenAIUsage(stderr)
		return nil
	default:
		printOpenAIUsage(stderr)
		return &unknownSubcommandError{group: "openai", name: args[0]}
	}
}

func runOpenAILogin(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("openai login", flag.ContinueOnError)
	fs.SetOutput(stderr)

	workDir := fs.String("dir", "", "working directory hint")
	stateDir := fs.String("state-dir", "", "override OpenAI auth state directory")
	instance := fs.String("instance", codexInstance, "instance name (default: "+codexInstance+")")
	device := fs.Bool("device", false, "force device-code flow")
	noDevice := fs.Bool("no-device", false, "force browser flow")
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: evener openai login [flags]\n\n")
		_, _ = fmt.Fprintf(stderr, "Start the OpenAI OAuth login flow.\n\n")
		_, _ = fmt.Fprintf(stderr, "By default, evener picks between the browser flow and the device-code flow\n")
		_, _ = fmt.Fprintf(stderr, "automatically. It uses device-code when it looks like there is no graphical\n")
		_, _ = fmt.Fprintf(stderr, "session: when $%s or $%s is set, or on Linux/BSD when\n", envvars.SSHConnection.Name, envvars.SSHTTY.Name)
		_, _ = fmt.Fprintf(stderr, "neither $%s nor $%s is set. macOS and Windows default to\n", envvars.Display.Name, envvars.WaylandDisplay.Name)
		_, _ = fmt.Fprintf(stderr, "the browser flow unless an SSH session is detected. Setting\n")
		_, _ = fmt.Fprintf(stderr, "%s=1 (or 0) overrides the detection.\n\n", envvars.EVENERLoginHeadless.Name)
		_, _ = fmt.Fprintf(stderr, "Flags:\n")
		_, _ = fmt.Fprintf(stderr, "  --dir <path>         Working directory hint\n")
		_, _ = fmt.Fprintf(stderr, "  --state-dir <path>   Override OpenAI auth state directory\n")
		_, _ = fmt.Fprintf(stderr, "  --instance <name>    Instance name (default: %s)\n", codexInstance)
		_, _ = fmt.Fprintf(stderr, "  --device             Force device-code flow (headless / remote sessions)\n")
		_, _ = fmt.Fprintf(stderr, "  --no-device          Force browser flow (overrides auto-detection)\n")
	}

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return unexpectedArguments(fs)
	}
	if *device && *noDevice {
		return errConflictingLoginFlows
	}

	resolvedStateDir, err := resolveOpenAIStateDirAction(*workDir, *stateDir)
	if err != nil {
		return err
	}
	instanceName := strings.TrimSpace(*instance)
	if instanceName == "" {
		instanceName = codexInstance
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	mode, reason := chooseLoginMode(*device, *noDevice)
	_, _ = fmt.Fprintf(stdout, "auth_mode=%s", mode)
	if reason != "" {
		_, _ = fmt.Fprintf(stdout, " auth_mode_reason=%s", reason)
	}
	_, _ = fmt.Fprintln(stdout)

	if mode == "device" {
		return runOpenAIDeviceLogin(ctx, resolvedStateDir, instanceName, stdout, stderr)
	}

	openBrowser := func(rawURL string) error {
		_, _ = fmt.Fprintf(stdout, "url=%s\n", rawURL)
		if err := openAIBrowserOpener(rawURL); err != nil {
			_, _ = fmt.Fprintf(stderr, "browser_open_error=%v\n", err)
		}
		return nil
	}

	status, err := openAILoginAction(ctx, resolvedStateDir, instanceName, openBrowser, makeRedirectURLReader(stdin, stderr))
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintln(stdout, formatOpenAIStatus(status))
	return nil
}

// chooseLoginMode picks "device" or "browser" given the flag state. The
// returned reason is script-friendly key/value content for auth_mode_reason
// (empty when no extra reason should be printed).
func chooseLoginMode(forceDevice, forceBrowser bool) (mode, reason string) {
	switch {
	case forceDevice:
		return "device", "forced"
	case forceBrowser:
		return "browser", "forced"
	}
	if isHeadlessLoginAction() {
		return "device", "auto_no_display"
	}
	return "browser", "auto"
}

// isHeadlessLogin reports whether the current session looks unable to open
// a browser. It is best-effort: env-var inspection only.
func isHeadlessLogin() bool {
	return isHeadlessLoginFor(runtime.GOOS, os.Getenv)
}

// isHeadlessLoginFor is the testable core of isHeadlessLogin. Pass a goos
// string ("linux", "darwin", "windows", ...) and an env lookup function.
func isHeadlessLoginFor(goos string, getenv func(string) string) bool {
	if v := envvars.EVENERLoginHeadless.FromTrimmed(getenv); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	if envvars.SSHConnection.FromTrimmed(getenv) != "" || envvars.SSHTTY.FromTrimmed(getenv) != "" {
		return true
	}
	switch goos {
	case "darwin", "windows":
		return false
	default:
		// Linux, BSDs, and anything else unix-y: need a display server.
		if envvars.Display.FromTrimmed(getenv) == "" && envvars.WaylandDisplay.FromTrimmed(getenv) == "" {
			return true
		}
		return false
	}
}

func runOpenAIDeviceLogin(ctx context.Context, stateDir, instanceName string, stdout, stderr io.Writer) error {
	prompt := func(dc authopenai.DeviceCode) {
		// Machine-readable lines first, mirroring the browser flow's
		// `url=` convention so scripts can parse stdout uniformly.
		_, _ = fmt.Fprintf(stdout, "device_code_url=%s\n", dc.VerificationURL)
		_, _ = fmt.Fprintf(stdout, "device_code=%s\n", dc.UserCode)
		// Human-readable guidance on stderr — keeps stdout pristine for
		// pipelines that only want the key=value pairs and the final
		// status line.
		_, _ = fmt.Fprintf(stderr, "\nTo sign in, open this URL on any device:\n  %s\n", dc.VerificationURL)
		_, _ = fmt.Fprintf(stderr, "and enter the code:\n  %s\n", dc.UserCode)
		_, _ = fmt.Fprintln(stderr, "\nDevice codes are a common phishing target. Never share this code.")
		_, _ = fmt.Fprintln(stderr, "Waiting for authorization (this command will exit automatically)...")
	}

	notifyConcurrentLogin := func() {
		// Machine-readable signal first so scripts can branch on it,
		// then a human-readable explanation on stderr.
		_, _ = fmt.Fprintln(stdout, "concurrent_login=detected")
		_, _ = fmt.Fprintln(stderr, "Detected concurrent login; using existing OAuth state.")
	}

	status, err := openAIDeviceLoginAction(ctx, stateDir, instanceName, prompt, notifyConcurrentLogin)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintln(stdout, formatOpenAIStatus(status))
	return nil
}

func resolveOpenAIStateDir(workDir, override string) (string, error) {
	_ = workDir
	if strings.TrimSpace(override) != "" {
		return override, nil
	}
	return authopenai.DefaultStateDir()
}

func makeRedirectURLReader(stdin io.Reader, stderr io.Writer) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		_, _ = fmt.Fprintln(stderr, "Paste the full redirect URL and press Enter:")

		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil && err != io.EOF {
			return "", err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return "", errRedirectURLRequired
		}
		return line, nil
	}
}

func printOpenAIUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "Usage: evener openai <command> [flags]\n\n")
	_, _ = fmt.Fprintf(w, "Manage Evener's OpenAI OAuth state.\n\n")
	_, _ = fmt.Fprintf(w, "Commands:\n")
	_, _ = fmt.Fprintf(w, "  login    Sign in with OpenAI OAuth\n")
	_, _ = fmt.Fprintf(w, "  logout   Delete locally stored OpenAI OAuth state\n")
	_, _ = fmt.Fprintf(w, "  status   Show current OpenAI auth status\n")
}
