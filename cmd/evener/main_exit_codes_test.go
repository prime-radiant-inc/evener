package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/launchcheck"
)

// mainOutcome is everything a mainWithDeps run did that a caller can observe.
type mainOutcome struct {
	exits        []int
	stdout       string
	stderr       string
	dispatchRuns int
	runs         []runConfig
	// events records profiling, run and exit in the order they happened.
	events []string
}

// driveMain runs mainWithDeps with inert dependencies, then lets edit replace
// the ones the case is about.
func driveMain(t *testing.T, args []string, edit func(*mainDeps)) mainOutcome {
	t.Helper()
	var out mainOutcome
	var stdout, stderr bytes.Buffer
	deps := mainDeps{
		args:      args,
		stdin:     strings.NewReader(""),
		stdout:    &stdout,
		stderr:    &stderr,
		stdinMode: func() (os.FileMode, error) { return 0, nil },
		exit: func(code int) {
			out.exits = append(out.exits, code)
			out.events = append(out.events, "exit")
		},
		dispatch: func([]string, io.Reader, io.Writer, io.Writer) (bool, string, error) {
			out.dispatchRuns++
			return false, "", nil
		},
		startCPU: func(string) (func(), error) {
			out.events = append(out.events, "cpu-start")
			return func() { out.events = append(out.events, "cpu-stop") }, nil
		},
		startTrace: func(string) (func(), error) {
			out.events = append(out.events, "trace-start")
			return func() { out.events = append(out.events, "trace-stop") }, nil
		},
		notify: func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
			return context.WithCancel(ctx)
		},
		run: func(_ context.Context, cfg runConfig) error {
			out.events = append(out.events, "run")
			out.runs = append(out.runs, cfg)
			return nil
		},
	}
	if edit != nil {
		edit(&deps)
	}
	mainWithDeps(deps)
	out.stdout, out.stderr = stdout.String(), stderr.String()
	return out
}

func TestMainWithDepsExitCodes(t *testing.T) {
	dispatching := func(handled bool, err error) func(*mainDeps) {
		return func(d *mainDeps) {
			d.dispatch = func([]string, io.Reader, io.Writer, io.Writer) (bool, string, error) {
				return handled, "evener test", err
			}
		}
	}
	runFails := errors.New("run failed")

	tests := []struct {
		name     string
		args     []string
		edit     func(*mainDeps)
		wantExit []int
		// wantRuns is how many times the one-shot run starts.
		wantRuns int
	}{
		{name: "handled subcommand succeeds", args: []string{"plugin"}, edit: dispatching(true, nil)},
		{name: "subcommand help ends cleanly", args: []string{"plugin"}, edit: dispatching(true, flag.ErrHelp)},
		{name: "subcommand failure", args: []string{"plugin"}, edit: dispatching(true, errors.New("bad")), wantExit: []int{1}},
		{name: "subcommand exit code is passed through", args: []string{"hub"}, edit: dispatching(true, subcommandExitError(7)), wantExit: []int{7}},
		{name: "subcommand exit code zero is success", args: []string{"hub"}, edit: dispatching(true, subcommandExitError(0))},
		{name: "unknown flag", args: []string{"--not-a-flag"}, wantExit: []int{2}},
		{name: "help flag", args: []string{"--help"}},
		{name: "negative timeout", args: []string{"--timeout=-1s", "prompt"}, wantExit: []int{2}},
		{name: "enabled plugins cannot combine with resume", args: []string{"--enabled-plugins=a", "--resume=x", "prompt"}, wantExit: []int{2}},
		{name: "ask responder cannot combine with resume", args: []string{"--ask-responder=cmd", "--resume=x", "prompt"}, wantExit: []int{2}},
		{name: "no prompt", args: nil, wantExit: []int{1}},
		{
			name: "cpu profile cannot start",
			args: []string{"--cpu-profile=x", "prompt"},
			edit: func(d *mainDeps) {
				d.startCPU = func(string) (func(), error) { return nil, errors.New("cpu") }
			},
			wantExit: []int{1},
		},
		{
			name: "trace cannot start",
			args: []string{"--cpu-profile=x", "--trace=y", "prompt"},
			edit: func(d *mainDeps) {
				d.startTrace = func(string) (func(), error) { return nil, errors.New("trace") }
			},
			wantExit: []int{1},
		},
		{name: "run succeeds", args: []string{"prompt"}, wantRuns: 1},
		{
			name: "run fails",
			args: []string{"prompt"},
			edit: func(d *mainDeps) {
				d.run = func(context.Context, runConfig) error { return runFails }
			},
			wantExit: []int{1},
			wantRuns: 1,
		},
		{
			// Listing sessions needs no prompt, and a stdin whose mode cannot be
			// read still decides by the mode it did return.
			name: "list sessions without a prompt",
			args: []string{"--list-sessions"},
			edit: func(d *mainDeps) {
				d.stdinMode = func() (os.FileMode, error) { return os.ModeCharDevice, errors.New("ignored") }
			},
			wantRuns: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var runs int
			out := driveMain(t, tc.args, func(d *mainDeps) {
				if tc.edit != nil {
					tc.edit(d)
				}
				inner := d.run
				d.run = func(ctx context.Context, cfg runConfig) error {
					runs++
					return inner(ctx, cfg)
				}
			})
			if !slices.Equal(out.exits, tc.wantExit) {
				t.Errorf("exit codes = %v, want %v", out.exits, tc.wantExit)
			}
			if runs != tc.wantRuns {
				t.Errorf("run started %d times, want %d", runs, tc.wantRuns)
			}
			if out.stdout != "" {
				t.Errorf("stdout = %q, want nothing on the script-facing stream", out.stdout)
			}
		})
	}
}

// A failed subcommand reports its error on stderr and not stdout, so a script
// reading stdout never mistakes the diagnostic for output.
func TestMainWithDepsReportsSubcommandFailureOnStderr(t *testing.T) {
	out := driveMain(t, []string{"plugin"}, func(d *mainDeps) {
		d.dispatch = func([]string, io.Reader, io.Writer, io.Writer) (bool, string, error) {
			return true, "evener plugin", errors.New("bad")
		}
	})
	if out.stderr == "" || out.stdout != "" {
		t.Fatalf("stdout = %q, stderr = %q; want the failure on stderr only", out.stdout, out.stderr)
	}
}

func TestMainWithDepsVersionNeedsNeitherSubcommandsNorRun(t *testing.T) {
	out := driveMain(t, []string{"--version"}, nil)
	if out.stdout == "" {
		t.Fatal("--version wrote nothing to stdout")
	}
	if out.dispatchRuns != 0 || len(out.runs) != 0 || len(out.exits) != 0 {
		t.Fatalf("dispatch = %d, runs = %d, exits = %v; want none of them", out.dispatchRuns, len(out.runs), out.exits)
	}
}

// Profiles are written when the process ends, so both stops must follow the
// run, and a profile that could not start must stop the process before the run.
func TestMainWithDepsStopsProfilesAfterTheRun(t *testing.T) {
	out := driveMain(t, []string{"--cpu-profile=cpu.out", "--trace=trace.out", "prompt"}, nil)
	if len(out.exits) != 0 {
		t.Fatalf("exits = %v, want none", out.exits)
	}
	runAt := slices.Index(out.events, "run")
	for _, stop := range []string{"cpu-stop", "trace-stop"} {
		at := slices.Index(out.events, stop)
		if at < 0 || runAt < 0 || at < runAt {
			t.Errorf("%s did not follow the run: events = %v", stop, out.events)
		}
		if slices.Index(out.events[at+1:], stop) >= 0 {
			t.Errorf("%s ran twice: events = %v", stop, out.events)
		}
	}
}

func TestMainWithDepsDoesNotStartProfilesNobodyAskedFor(t *testing.T) {
	out := driveMain(t, []string{"prompt"}, nil)
	if !reflect.DeepEqual(out.events, []string{"run"}) {
		t.Fatalf("events = %v, want only the run", out.events)
	}
}

func TestMainWithDepsPassesProfilePathsToTheirStarters(t *testing.T) {
	var cpuPath, tracePath string
	driveMain(t, []string{"--cpu-profile=cpu.out", "--trace=trace.out", "prompt"}, func(d *mainDeps) {
		d.startCPU = func(p string) (func(), error) { cpuPath = p; return func() {}, nil }
		d.startTrace = func(p string) (func(), error) { tracePath = p; return func() {}, nil }
	})
	if cpuPath != "cpu.out" || tracePath != "trace.out" {
		t.Fatalf("cpu profile path = %q, trace path = %q", cpuPath, tracePath)
	}
}

// The prompt and flags the parser read reach run.
func TestMainWithDepsHandsParsedInputToRun(t *testing.T) {
	out := driveMain(t, []string{"--model=openai/gpt-test", "--max-rounds=3", "do", "the", "thing"}, nil)
	if len(out.runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(out.runs))
	}
	cfg := out.runs[0]
	if cfg.prompt != "do the thing" || cfg.model != "openai/gpt-test" || cfg.maxRounds != 3 {
		t.Fatalf("run config = prompt %q, model %q, max rounds %d", cfg.prompt, cfg.model, cfg.maxRounds)
	}
}

func TestDefaultMainDepsStdinMode(t *testing.T) {
	open, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = open.Close() })
	mode, err := defaultMainDepsWithStdin(open).stdinMode()
	if err != nil || mode&os.ModeCharDevice != 0 {
		t.Fatalf("regular file stdin mode = %v, %v; want a non-device mode and no error", mode, err)
	}

	closed, err := os.CreateTemp(t.TempDir(), "closed-stdin")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	if mode, err := defaultMainDepsWithStdin(closed).stdinMode(); err == nil || mode != 0 {
		t.Fatalf("closed stdin mode = %v, %v; want the stat error and a zero mode", mode, err)
	}
}

func TestDispatchCLICommandWithRoutesEachCommandToItsOwnHandler(t *testing.T) {
	type call struct {
		command string
		args    []string
		stdin   io.Reader
		stdout  io.Writer
		stderr  io.Writer
	}
	var calls []call
	failures := map[string]error{}
	runner := func(command string) func([]string, io.Reader, io.Writer, io.Writer) error {
		failures[command] = errors.New(command + " failed")
		return func(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			calls = append(calls, call{command, args, stdin, stdout, stderr})
			return failures[command]
		}
	}
	failures["serve"] = errors.New("serve failed")
	runners := cliCommandRunners{
		serve: func(args []string) error {
			calls = append(calls, call{command: "serve", args: args})
			return failures["serve"]
		},
		launchCheck:  runner("launch-check"),
		openAI:       runner("openai"),
		copilot:      runner("github-copilot"),
		upgrade:      runner("upgrade"),
		install:      runner("install"),
		plugin:       runner("plugin"),
		hub:          runner("hub"),
		doctor:       runner("doctor"),
		migrate:      runner("migrate"),
		models:       runner("models"),
		providers:    runner("providers"),
		mcp:          runner("mcp"),
		harness:      runner("harness"),
		acpMCPHelper: runner("acp-mcp-helper"),
	}
	commands := []string{
		"serve", "launch-check", "openai", "github-copilot", "mcp", "upgrade", "install", "plugin",
		"hub", "doctor", "migrate", "models", "providers", "harness", "acp-mcp-helper",
	}
	for _, command := range commands {
		t.Run(command, func(t *testing.T) {
			calls = nil
			stdin, stdout, stderr := strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}
			handled, label, err := dispatchCLICommandWith([]string{command, "first", "--second"}, stdin, stdout, stderr, runners)
			if !handled || label != "evener "+command {
				t.Fatalf("handled = %v, label = %q; want handled with label %q", handled, label, "evener "+command)
			}
			if err != failures[command] { //nolint:errorlint // The runner's own error must come back unwrapped.
				t.Fatalf("error = %v, want the %s handler's error", err, command)
			}
			if len(calls) != 1 || calls[0].command != command {
				t.Fatalf("handlers called = %+v, want only %s", calls, command)
			}
			if !reflect.DeepEqual(calls[0].args, []string{"first", "--second"}) {
				t.Fatalf("%s got args %v, want the arguments after the command name", command, calls[0].args)
			}
			if command != "serve" && (calls[0].stdin != io.Reader(stdin) || calls[0].stdout != io.Writer(stdout) || calls[0].stderr != io.Writer(stderr)) {
				t.Fatalf("%s did not receive the caller's streams", command)
			}
		})
	}
	for _, args := range [][]string{nil, {}, {"unknown"}, {"--help"}} {
		calls = nil
		handled, label, err := dispatchCLICommandWith(args, strings.NewReader(""), io.Discard, io.Discard, runners)
		if handled || label != "" || err != nil || len(calls) != 0 {
			t.Fatalf("args %v: handled = %v, label = %q, err = %v, handlers = %+v; want nothing dispatched", args, handled, label, err, calls)
		}
	}
}

// The production wiring hands each command to the handler that owns it: the
// same arguments produce what that handler writes when called directly.
func TestDispatchCLICommandWiresEachCommandToItsHandler(t *testing.T) {
	tests := []struct {
		command string
		args    []string
		direct  func(args []string, stdout, stderr io.Writer) error
	}{
		{"launch-check", []string{"--help"}, launchcheck.RunLaunchCheck},
		{"openai", []string{"--help"}, func(a []string, o, e io.Writer) error { return runOpenAI(a, strings.NewReader(""), o, e) }},
		{"upgrade", []string{"--help"}, runUpgrade},
		{"plugin", []string{"--help"}, func(a []string, o, e io.Writer) error { return runPlugin(a, strings.NewReader(""), o, e) }},
		{"models", []string{"--help"}, func(a []string, o, e io.Writer) error { return runModels(a, strings.NewReader(""), o, e) }},
		{"providers", []string{"--help"}, func(a []string, o, e io.Writer) error { return runProviders(a, strings.NewReader(""), o, e) }},
		{"github-copilot", []string{"--help"}, func(a []string, o, e io.Writer) error {
			return runGitHubCopilot(a, strings.NewReader(""), o, e)
		}},
		{"mcp", []string{"--help"}, func(a []string, o, e io.Writer) error { return runMCP(a, strings.NewReader(""), o, e) }},
		{"harness", []string{"--help"}, func(a []string, o, e io.Writer) error { return runHarness(a, strings.NewReader(""), o, e) }},
		{"install", []string{"--help"}, func(a []string, o, e io.Writer) error { return runInstall(a, strings.NewReader(""), o, e) }},
	}
	for _, tc := range tests {
		t.Run(tc.command, func(t *testing.T) {
			var gotOut, gotErr, wantOut, wantErr bytes.Buffer
			handled, label, err := dispatchCLICommand(append([]string{tc.command}, tc.args...), strings.NewReader(""), &gotOut, &gotErr)
			wantErrValue := tc.direct(tc.args, &wantOut, &wantErr)
			if !handled || label != "evener "+tc.command {
				t.Fatalf("handled = %v, label = %q", handled, label)
			}
			if !errors.Is(err, wantErrValue) && err != wantErrValue { //nolint:errorlint // nil must match nil.
				t.Fatalf("error = %v, want what the handler returns directly: %v", err, wantErrValue)
			}
			if gotOut.String() != wantOut.String() || gotErr.String() != wantErr.String() {
				t.Fatalf("dispatched output differs from the handler's own:\nstdout %q vs %q\nstderr %q vs %q",
					gotOut.String(), wantOut.String(), gotErr.String(), wantErr.String())
			}
			if gotOut.Len()+gotErr.Len() == 0 {
				t.Fatalf("%s %v wrote nothing, so the comparison proves no routing", tc.command, tc.args)
			}
		})
	}
}

// The production exit is os.Exit, which skips deferred calls, and both
// profilers write their data when stopped. A failing run must therefore stop
// them before it exits, or the files it was asked for are left incomplete.
func TestMainWithDepsStopsProfilesBeforeAFailingExit(t *testing.T) {
	both := []string{"--cpu-profile", "cpu.out", "--trace", "trace.out"}
	bothStopped := []string{"cpu-start", "trace-start", "trace-stop", "cpu-stop", "exit"}
	tests := []struct {
		name  string
		args  []string
		setup func(*mainDeps)
		want  []string
		code  int
	}{
		{name: "run fails", args: append(slices.Clone(both), "prompt"), want: bothStopped, code: 1},
		{name: "no prompt", args: both, want: bothStopped, code: 1},
		{name: "invalid timeout", args: append(slices.Clone(both), "--timeout", "-1s", "prompt"), want: bothStopped, code: 2},
		{name: "trace does not start", args: append(slices.Clone(both), "prompt"), want: []string{"cpu-start", "cpu-stop", "exit"}, code: 1,
			setup: func(d *mainDeps) {
				d.startTrace = func(string) (func(), error) { return nil, errors.New("trace start failed") }
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := driveMain(t, tt.args, func(d *mainDeps) {
				d.dispatch = dispatchCLICommand
				d.stdinMode = func() (os.FileMode, error) { return os.ModeCharDevice, nil }
				d.run = func(context.Context, runConfig) error { return errors.New("run failed") }
				if tt.setup != nil {
					tt.setup(d)
				}
			})
			if !slices.Equal(out.exits, []int{tt.code}) {
				t.Fatalf("exit codes = %v, want one exit with %d", out.exits, tt.code)
			}
			if !slices.Equal(out.events, tt.want) {
				t.Fatalf("profile and exit events = %v, want %v", out.events, tt.want)
			}
		})
	}
}

func TestLaunchCheckDispatchesFromTopLevel(t *testing.T) {
	var stdout, stderr bytes.Buffer
	args := []string{
		"launch-check",
		"--protocol", appwire.ProtocolVersion,
		"--model", "openrouter/free",
		"--json",
	}
	handled, label, err := dispatchCLICommand(args, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("dispatchCLICommand: %v", err)
	}
	if !handled || label != "evener "+args[0] {
		t.Fatalf("handled = %v, label = %q", handled, label)
	}
	// Verify that RunLaunchCheck actually wrote a valid launch contract to stdout.
	// A no-op implementation returning nil without output would pass the routing
	// checks above but fail here.
	var out struct {
		Protocol string `json:"protocol"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	if out.Protocol != appwire.ProtocolVersion || out.Provider != "openrouter" || out.Model != "free" {
		t.Fatalf("launch check output=%+v", out)
	}
}
