package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/codemodewire"
	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/buildinfo"
	doctorcmd "primeradiant.com/evener/cmd/evener-doctor"
	hubcmd "primeradiant.com/evener/cmd/evener-hub"
	migratecmd "primeradiant.com/evener/cmd/evener-migrate"
	"primeradiant.com/evener/cmd/evener/internal/cliprompt"
	"primeradiant.com/evener/cmd/evener/internal/launchcheck"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/codeworker"
)

// Alias for brevity within flag definitions.
type stringSliceFlag = cmdutil.StringSliceFlag

type runCLIFlags struct {
	*launchFlags
	resumeWith            *string
	listSessions          *bool
	noDefaultMarketplaces *bool
	runTimeout            *time.Duration
	askResponder          *string
}

func main() {
	// Before any work: the collector's target for the whole process, both the
	// one-shot run below and the long-lived `serve` and `hub` subcommands.
	tuneGCTarget(debug.SetGCPercent)
	mainWithDeps(defaultMainDeps())
}

type mainDeps struct {
	args       []string
	stdin      io.Reader
	stdout     io.Writer
	stderr     io.Writer
	stdinMode  func() (os.FileMode, error)
	exit       func(int)
	dispatch   func([]string, io.Reader, io.Writer, io.Writer) (bool, string, error)
	startCPU   func(string) (func(), error)
	startTrace func(string) (func(), error)
	notify     func(context.Context, ...os.Signal) (context.Context, context.CancelFunc)
	run        func(context.Context, runConfig) error
}

func defaultMainDeps() mainDeps {
	return defaultMainDepsWithStdin(os.Stdin)
}

func defaultMainDepsWithStdin(stdin *os.File) mainDeps {
	return mainDeps{
		args: os.Args[1:], stdin: stdin, stdout: os.Stdout, stderr: os.Stderr,
		stdinMode: func() (os.FileMode, error) {
			stat, err := stdin.Stat()
			if stat == nil {
				return 0, err
			}
			return stat.Mode(), err
		},
		exit: os.Exit, dispatch: dispatchCLICommand,
		startCPU: cmdutil.StartCPUProfile, startTrace: cmdutil.StartTrace,
		notify: notifyRunContext, run: runWithScratchReclaim,
	}
}

// notifyRunContext installs the one-shot run's signal handling on a SINGLE
// channel and derives both behaviors from the delivery count: the first
// SIGINT/SIGTERM cancels ctx so the run closes gracefully — flushing the
// transcript and writing --export-atif — and a repeat exits with 128+signal so
// a close wedged on a provider or lock stays endable by the signal harnesses
// send, not only by SIGKILL. The returned cancel stops the handler and ends the
// goroutine, so a caller that finishes normally leaves no global signal handler
// behind.
//
// One channel, not two, is load-bearing. signal.NotifyContext keeps its
// registration in place until its cancel runs, so a second channel for the
// escalation races it for each delivery: whichever was armed first consumes it,
// and the other either loses the cancellation (no graceful close) or starts its
// own count at one (the repeat is swallowed). Counting deliveries on one
// channel has no such window: a signal is always both the cancellation and the
// escalation's first delivery.
func notifyRunContext(parent context.Context, signals ...os.Signal) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan os.Signal, len(signals))
	signal.Notify(ch, signals...)
	stop := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		select {
		case <-stop:
			return
		case <-ch:
			cancel()
		}
		select {
		case <-stop:
		case sig := <-ch:
			os.Exit(exitCodeForSignal(sig))
		}
	}()
	return ctx, func() {
		cancel()
		stopOnce.Do(func() {
			signal.Stop(ch)
			close(stop)
		})
	}
}

// exitCodeForSignal mirrors the shell convention for a process ended by a
// signal (128 + number), so an escalated exit is distinguishable from the
// generic failure code.
func exitCodeForSignal(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 1
}

func mainWithDeps(deps mainDeps) {
	// Report the evener build version in agent session metadata. The provider
	// User-Agent is stamped by cmdutil.NewRegistryClient when the client loads.
	agent.BuildVersion = buildinfo.Version()

	// Quick flags that don't need full flag.Parse().
	if len(deps.args) > 0 && deps.args[0] == "--version" {
		_, _ = fmt.Fprintln(deps.stdout, "evener", buildinfo.VersionLong())
		return
	}

	if len(deps.args) > 0 && deps.args[0] == "_code-worker" {
		exePath, _ := os.Executable()
		buildID := codemodewire.BuildIdentity(buildinfo.VersionLong(), exePath)
		if err := codeworker.Run(deps.stdin, deps.stdout, buildID); err != nil {
			_, _ = fmt.Fprintf(deps.stderr, "evener _code-worker: %v\n", err)
			deps.exit(1)
		}
		return
	}

	// An inherited TMPDIR can name a session temp container that has already
	// been deleted. Nothing below may inherit it. Placed after the version
	// query, which needs no temp dir.
	tmpdir := envvars.TmpDir.Getenv()
	if !cmdutil.TempDirExists(tmpdir) {
		_ = envvars.TmpDir.Unsetenv()
	}

	// A hub or serve daemon outlives the session that launched it. Its TMPDIR
	// can name a live session temp container or scratch tree that the
	// session's teardown reclaims, so the daemon must not keep one even
	// though it exists right now.
	if len(deps.args) > 0 && (deps.args[0] == "hub" || deps.args[0] == "serve") &&
		agentsandbox.IsSessionScopedPath(tmpdir) {
		_ = envvars.TmpDir.Unsetenv()
	}

	// Subcommand dispatch — before flag.Parse() so subcommands get their own flag sets.
	if handled, label, err := deps.dispatch(deps.args, deps.stdin, deps.stdout, deps.stderr); handled {
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				// Subcommand printed usage via fs.Usage; exit cleanly.
				return
			}
			// subcommandExit carries the exit code from a library-style
			// subcommand (Run returning a non-zero int). The subcommand
			// already printed its own diagnostics; propagate the code.
			if code, ok := errors.AsType[subcommandExitError](err); ok {
				if code != 0 {
					deps.exit(int(code))
				}
				return
			}
			_, _ = fmt.Fprintf(deps.stderr, "%s: %v\n", label, err)
			deps.exit(1)
			return
		}
		return
	}

	fs, flags := newRunFlagSet(deps.stderr)
	if err := fs.Parse(deps.args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		deps.exit(2)
		return
	}
	if err := rejectPluginSelectionWithResume(flags.enabledPlugins.Value(), *flags.resume, *flags.resumeLast); err != nil {
		_, _ = fmt.Fprintf(deps.stderr, "evener: %v\n", err)
		deps.exit(2)
		return
	}
	if err := rejectAskResponderWithResume(*flags.askResponder, *flags.resume, *flags.resumeWith, *flags.resumeLast); err != nil {
		_, _ = fmt.Fprintf(deps.stderr, "evener: %v\n", err)
		deps.exit(2)
		return
	}

	// Both profilers write their data when stopped, and deps.exit is os.Exit,
	// which skips deferred calls. Every exit from here on goes through exit.
	var profileStops []func()
	stopProfiles := func() {
		for _, stop := range slices.Backward(profileStops) {
			stop()
		}
		profileStops = nil
	}
	defer stopProfiles()
	exit := func(code int) {
		stopProfiles()
		deps.exit(code)
	}
	if *flags.cpuProfile != "" {
		stop, err := deps.startCPU(*flags.cpuProfile)
		if err != nil {
			_, _ = fmt.Fprintf(deps.stderr, "evener: %v\n", err)
			exit(1)
			return
		}
		profileStops = append(profileStops, stop)
	}
	if *flags.traceFile != "" {
		stop, err := deps.startTrace(*flags.traceFile)
		if err != nil {
			_, _ = fmt.Fprintf(deps.stderr, "evener: %v\n", err)
			exit(1)
			return
		}
		profileStops = append(profileStops, stop)
	}

	isResume := *flags.resume != "" || *flags.resumeWith != "" || *flags.resumeLast || *flags.listSessions
	mode, _ := deps.stdinMode()
	stdinIsCharDevice := (mode & os.ModeCharDevice) != 0
	prompt := cliprompt.Read(fs.Args(), *flags.listSessions, deps.stdin, stdinIsCharDevice)

	if prompt == "" && !isResume {
		if len(deps.args) == 0 && stdinIsCharDevice {
			printStartupUsage(deps.stderr)
		} else {
			fs.Usage()
		}
		exit(1)
		return
	}
	if *flags.runTimeout < 0 {
		_, _ = fmt.Fprintf(deps.stderr, "evener: invalid --timeout %s: must be non-negative\n", flags.runTimeout.String())
		exit(2)
		return
	}

	// SIGTERM is registered alongside SIGINT: a campaign harness that kills a
	// run at its wall deadline sends SIGTERM, and the default disposition would
	// terminate the process before the deferred sess.Close() ran. That close is
	// where the transcript is flushed and --export-atif writes the trajectory,
	// so ignoring SIGTERM loses exactly the record a timed-out run needs. Every
	// other entry point (serve, evener-hub, attach) already listens for both.
	ctx, cancel := deps.notify(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	err := deps.run(ctx, runConfig{
		prompt:                      prompt,
		model:                       *flags.model,
		fastCheapModel:              *flags.fastCheapModel,
		visionModel:                 *flags.visionModel,
		workDir:                     *flags.workDir,
		stateDir:                    *flags.stateDir,
		disableMemory:               *flags.disableMemory,
		systemPrompt:                *flags.systemPrompt,
		systemPromptAppend:          []string(flags.systemPromptAppend),
		maxRounds:                   *flags.maxRounds,
		maxSubagentDepth:            *flags.maxSubagentDepth,
		maxConcurrentDelegates:      *flags.maxConcurrentDelegates,
		maxRetainedTerminal:         *flags.maxRetainedTerminal,
		shareTaskStore:              *flags.shareTaskStore,
		resultToolName:              *flags.resultToolName,
		reasoningEffort:             *flags.reasoningEffort,
		contextStrategy:             *flags.contextStrategy,
		compactAtPercent:            *flags.compactAtPercent,
		exportATIF:                  *flags.exportATIF,
		exportATIFProviderHandles:   *flags.exportATIFProviderHandles,
		outputSchema:                *flags.outputSchema,
		verbose:                     *flags.verbose,
		agentName:                   *flags.agentName,
		skillsDirs:                  []string(flags.skillsDirs),
		mcpServers:                  []string(flags.mcpServers),
		mcpConfigs:                  []string(flags.mcpConfigs),
		trustProjectMCP:             *flags.trustProjectMCP,
		pluginDirs:                  []string(flags.pluginDirs),
		enabledPlugins:              flags.enabledPlugins.Value(),
		noDefaultMarketplaces:       *flags.noDefaultMarketplaces,
		systemPromptAsUser:          *flags.systemPromptAsUser,
		openAIResponsesContinuation: *flags.openAIResponsesContinuation,
		providerIdleTimeout:         *flags.providerIdleTimeout,
		sandboxMode:                 *flags.sandbox,
		sandboxNet:                  *flags.sandboxNet,
		commitProvenance:            *flags.commitProvenance,
		worktreeDir:                 *flags.worktreeDir,
		apiLog:                      *flags.apiLog,
		preloadTools:                []string(flags.preloadTools),
		codeMode:                    *flags.codeMode,
		codeModeExplicit:            explicitBoolFlag(fs, "code-mode", *flags.codeMode),
		toolMode:                    *flags.toolMode,
		codeLLMModel:                *flags.codeLLMModel,
		runTimeout:                  *flags.runTimeout,
		askResponder:                *flags.askResponder,
		stdout:                      deps.stdout,
		stderr:                      deps.stderr,
		resume:                      *flags.resume,
		resumeWith:                  *flags.resumeWith,
		resumeLast:                  *flags.resumeLast,
		listSessions:                *flags.listSessions,
	})
	if err != nil {
		_, _ = fmt.Fprintf(deps.stderr, "evener: %v\n", err)
		cancel()
		exit(1)
		return
	}
}

func newRunFlagSet(stderr io.Writer) (*flag.FlagSet, *runCLIFlags) {
	fs := flag.NewFlagSet("evener", flag.ContinueOnError)
	fs.SetOutput(stderr)
	flags := &runCLIFlags{launchFlags: registerLaunchFlags(fs)}

	flags.resumeWith = fs.String("resume-with", "", "start a new prompt using a previous session's `id` as context")
	flags.listSessions = fs.Bool("list-sessions", false, "list saved sessions and exit")
	flags.noDefaultMarketplaces = fs.Bool("no-default-marketplaces", false, "do not seed the default plugin marketplaces on first run")
	flags.runTimeout = fs.Duration("timeout", 0, "overall one-shot run timeout (0 disables; rate-limit retries use their finite fallback)")
	flags.askResponder = fs.String("ask-responder", "", "command run via `sh -c` to answer ask_user questions: gets the questions as JSON on stdin, its stdout is the reply; makes the session interactive (up to "+strconv.Itoa(askResponderMaxRounds)+" rounds per input)")
	fs.Usage = func() {
		printRunUsage(stderr, fs)
	}
	return fs, flags
}

func printRunUsage(w io.Writer, fs *flag.FlagSet) {
	_, _ = fmt.Fprintf(w, "Usage: evener --model <provider/model> [flags] <prompt>\n")
	_, _ = fmt.Fprintf(w, "       evener <command> [flags]\n\n")
	_, _ = fmt.Fprintf(w, "A non-interactive coding agent.\n\n")
	_, _ = fmt.Fprintf(w, "The prompt can be passed as arguments or piped via stdin.\n")
	_, _ = fmt.Fprintf(w, "--model can be omitted when %s supplies a default or when resuming.\n\n", envvars.EVENERModel.Name)
	_, _ = fmt.Fprintf(w, "Commands:\n")
	printRunCommands(w)
	_, _ = fmt.Fprintf(w, "\nRun 'evener <command> --help' for command-specific flags.\n\n")
	_, _ = fmt.Fprintf(w, "Options:\n")
	printLongFlagDefaults(w, fs)
	_, _ = fmt.Fprintf(w, "\nEnvironment variables:\n")
	printRunEnvVars(w)
}

func printStartupUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: evener <command> [flags]")
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Commands:")
	printRunCommands(w)
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Run 'evener hub' for the interactive web UI.")
	_, _ = fmt.Fprintln(w, "Run 'evener --help' for agent flags and environment variables.")
}

func printRunCommands(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "  openai\tManage OpenAI OAuth login (login, logout, status)\n")
	_, _ = fmt.Fprintf(tw, "  github-copilot\tManage GitHub Copilot subscription login (login, logout, status)\n")
	_, _ = fmt.Fprintf(tw, "  mcp\tManage MCP server OAuth sign-in (status, login, logout)\n")
	_, _ = fmt.Fprintf(tw, "  serve\tRun the evener HTTP/RPC server\n")
	_, _ = fmt.Fprintf(tw, "  launch-check\tValidate launch contract for a provider/model\n")
	_, _ = fmt.Fprintf(tw, "  upgrade\tUpgrade installed Evener binaries\n")
	_, _ = fmt.Fprintf(tw, "  install\tInstall Evener on a remote macOS or Linux host over SSH\n")
	_, _ = fmt.Fprintf(tw, "  plugin\tManage plugin marketplaces and plugins\n")
	_, _ = fmt.Fprintf(tw, "  hub\tRun the interactive web UI\n")
	_, _ = fmt.Fprintf(tw, "  doctor\tRead-only forensic inspector for sessions/jobs/watches\n")
	_, _ = fmt.Fprintf(tw, "  migrate\tMigrate user data to the final evener layout\n")
	_, _ = fmt.Fprintf(tw, "  models\tInspect the provider registry (list, inspect, refresh)\n")
	_, _ = fmt.Fprintf(tw, "  providers\tInspect and author provider instances (list, probe, add)\n")
	_, _ = fmt.Fprintf(tw, "  harness\tCheck that an ACP harness opens a session (check)\n")
	_ = tw.Flush()
}

type boolFlag interface {
	IsBoolFlag() bool
}

func printLongFlagDefaults(w io.Writer, fs *flag.FlagSet) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fs.VisitAll(func(f *flag.Flag) {
		param, usage := flag.UnquoteUsage(f)
		option := "--" + f.Name
		if bf, ok := f.Value.(boolFlag); !ok || !bf.IsBoolFlag() {
			option += " <" + param + ">"
		}
		_, _ = fmt.Fprintf(tw, "  %s\t%s\n", option, usage)
	})
	_ = tw.Flush()
}

func printRunEnvVars(w io.Writer) {
	envvars.PrintHelpTable(w, append([]envvars.Var{
		envvars.EVENERModel,
		envvars.EVENEROpenAIResponsesContinuation,
		envvars.EVENERReasoningEffort,
		envvars.EVENERStateDir,
		envvars.EVENERProvidersConfig,
		envvars.EVENERAllowedDecisions,
		envvars.OpenAIAPIKey,
		envvars.AnthropicAPIKey,
		envvars.GeminiAPIKey,
		envvars.GoogleAPIKey,
		envvars.OpenRouterAPIKey,
	}, envvars.ImplicitProviderVars))
}

// subcommandExitError carries a non-zero exit code from a library-style
// subcommand (Run returning int) through the error-returning dispatch
// contract. It is not an error to print — the subcommand already wrote its
// own diagnostics.
type subcommandExitError int

func (c subcommandExitError) Error() string { return fmt.Sprintf("exit code %d", int(c)) }

// runWithScratchReclaim and runServeWithScratchReclaim are the production entry
// points to `evener` and `evener serve`. Reclaiming the session scratch that
// sessions retained and never came back for belongs to a real process start, so
// it hangs off these adapters rather than run and runServe themselves, where a
// test driving either would sweep the developer's own scratch bases. Both hand
// it in as a dependency rather than calling it up front because the workspace to
// leave alone is the one each entry point resolves from its own --dir.
func runWithScratchReclaim(ctx context.Context, cfg runConfig) error {
	cfg.reclaimScratch = startScratchReclaim
	return run(ctx, cfg)
}

func runServeWithScratchReclaim(args []string) error {
	deps := defaultServeDeps()
	deps.reclaimScratch = startScratchReclaim
	return runServeWithDeps(args, deps)
}

func dispatchCLICommand(args []string, stdin io.Reader, stdout, stderr io.Writer) (bool, string, error) {
	return dispatchCLICommandWith(args, stdin, stdout, stderr, cliCommandRunners{
		serve: runServeDaemon,
		launchCheck: func(args []string, _ io.Reader, stdout, stderr io.Writer) error {
			return launchcheck.RunLaunchCheck(args, stdout, stderr)
		},
		openAI: runOpenAI,
		upgrade: func(args []string, _ io.Reader, stdout, stderr io.Writer) error {
			return runUpgrade(args, stdout, stderr)
		},
		install: runInstall,
		plugin:  runPlugin,
		hub: func(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			defer startQuietRelease()()
			// The hub's attach subcommand bridges AppWire over this process's
			// stdin/stdout, so they must be threaded through rather than dropped:
			// nil makes it fall back to os.Stdin/os.Stdout, which breaks callers
			// that supply their own streams.
			if code := hubcmd.Run(args, stdin, stdout, stderr); code != 0 {
				return subcommandExitError(code)
			}
			return nil
		},
		doctor: func(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			if code := doctorcmd.Run(args, stdin, stdout, stderr); code != 0 {
				return subcommandExitError(code)
			}
			return nil
		},
		migrate: func(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			if code := migratecmd.Run(args, stdin, stdout, stderr); code != 0 {
				return subcommandExitError(code)
			}
			return nil
		},
		models:       runModels,
		providers:    runProviders,
		harness:      runHarness,
		copilot:      runGitHubCopilot,
		mcp:          runMCP,
		acpMCPHelper: runACPMCPHelper,
	})
}

// runServeDaemon is the serve subcommand of a process that exists to host one
// session, so it may set that process's limits.
func runServeDaemon(args []string) error {
	limitServeProcs(runtime.GOMAXPROCS)
	defer startQuietRelease()()
	return runServeWithScratchReclaim(args)
}

type cliCommandRunners struct {
	serve        func([]string) error
	launchCheck  func([]string, io.Reader, io.Writer, io.Writer) error
	openAI       func([]string, io.Reader, io.Writer, io.Writer) error
	copilot      func([]string, io.Reader, io.Writer, io.Writer) error
	upgrade      func([]string, io.Reader, io.Writer, io.Writer) error
	install      func([]string, io.Reader, io.Writer, io.Writer) error
	plugin       func([]string, io.Reader, io.Writer, io.Writer) error
	hub          func([]string, io.Reader, io.Writer, io.Writer) error
	doctor       func([]string, io.Reader, io.Writer, io.Writer) error
	migrate      func([]string, io.Reader, io.Writer, io.Writer) error
	models       func([]string, io.Reader, io.Writer, io.Writer) error
	providers    func([]string, io.Reader, io.Writer, io.Writer) error
	mcp          func([]string, io.Reader, io.Writer, io.Writer) error
	harness      func([]string, io.Reader, io.Writer, io.Writer) error
	acpMCPHelper func([]string, io.Reader, io.Writer, io.Writer) error
}

func dispatchCLICommandWith(args []string, stdin io.Reader, stdout, stderr io.Writer, runners cliCommandRunners) (bool, string, error) {
	if len(args) == 0 {
		return false, "", nil
	}

	switch args[0] {
	case "serve":
		return true, "evener serve", runners.serve(args[1:])
	case "launch-check":
		return true, "evener launch-check", runners.launchCheck(args[1:], stdin, stdout, stderr)
	case "openai":
		return true, "evener openai", runners.openAI(args[1:], stdin, stdout, stderr)
	case "github-copilot":
		return true, "evener github-copilot", runners.copilot(args[1:], stdin, stdout, stderr)
	case "mcp":
		return true, "evener mcp", runners.mcp(args[1:], stdin, stdout, stderr)
	case "upgrade":
		return true, "evener upgrade", runners.upgrade(args[1:], stdin, stdout, stderr)
	case "install":
		return true, "evener install", runners.install(args[1:], stdin, stdout, stderr)
	case "plugin":
		return true, "evener plugin", runners.plugin(args[1:], stdin, stdout, stderr)
	case "hub":
		return true, "evener hub", runners.hub(args[1:], stdin, stdout, stderr)
	case "doctor":
		return true, "evener doctor", runners.doctor(args[1:], stdin, stdout, stderr)
	case "migrate":
		return true, "evener migrate", runners.migrate(args[1:], stdin, stdout, stderr)
	case "models":
		return true, "evener models", runners.models(args[1:], stdin, stdout, stderr)
	case "providers":
		return true, "evener providers", runners.providers(args[1:], stdin, stdout, stderr)
	case "harness":
		return true, "evener harness", runners.harness(args[1:], stdin, stdout, stderr)
	case "acp-mcp-helper":
		return true, "evener acp-mcp-helper", runners.acpMCPHelper(args[1:], stdin, stdout, stderr)
	default:
		return false, "", nil
	}
}
