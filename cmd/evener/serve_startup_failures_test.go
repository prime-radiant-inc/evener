package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/llm"
)

// startupProbe records the startup steps a serve run reaches and the resources
// it releases on the way out.
type startupProbe struct {
	mu      sync.Mutex
	reached []string
	stopped []string
}

func (p *startupProbe) reach(step string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reached = append(p.reached, step)
}

func (p *startupProbe) release(step string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = append(p.stopped, step)
}

// errStartupCompleted is what a run that got through all of its startup steps
// returns from the HTTP server step.
var errStartupCompleted = errors.New("startup completed")

// startupReleased names the steps whose resource has a release the run owes.
var startupReleased = []string{"cpu", "trace", "pprof", "client", "attach"}

// instrumentStartup wraps each startup step of deps so the run records it, and
// so every step named in fail returns that step's own error. A step that
// succeeds still does its real work, so the later steps see real state.
func instrumentStartup(deps *serveDeps, p *startupProbe, fail map[string]error) {
	step := func(name string) error {
		p.reach(name)
		return fail[name]
	}
	deps.newFlagSet = func(name string, _ flag.ErrorHandling) *flag.FlagSet {
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		return fs
	}
	deps.serveLogOut = io.Discard
	deps.ensureConfigDirs = func() error { return step("config") }
	deps.getwd = func() (string, error) {
		if err := step("getwd"); err != nil {
			return "", err
		}
		return os.Getwd()
	}
	deps.seedMarketplaces = func(context.Context) error { return step("seed") }
	deps.resolveMeta = func(string, string, bool) (schema.SessionMeta, error) {
		if err := step("resolve"); err != nil {
			return schema.SessionMeta{}, err
		}
		return schema.SessionMeta{ID: "resume-id", ProfileID: "openai", Model: "gpt-test"}, nil
	}
	deps.startCPUProfile = func(string) (func(), error) {
		if err := step("cpu"); err != nil {
			return nil, err
		}
		return func() { p.release("cpu") }, nil
	}
	deps.startTrace = func(string) (func(), error) {
		if err := step("trace"); err != nil {
			return nil, err
		}
		return func() { p.release("trace") }, nil
	}
	deps.startLivePprof = func(*slog.Logger) (string, func(), error) {
		if err := step("pprof"); err != nil {
			return "", nil, err
		}
		return "", func() { p.release("pprof") }, nil
	}
	newClient := deps.newClient
	deps.newClient = func(stateDir string, w io.Writer) (*llm.Client, func() error, error) {
		if err := step("client"); err != nil {
			return nil, nil, err
		}
		client, closeClient, err := newClient(stateDir, w)
		return client, func() error { p.release("client"); return closeClient() }, err
	}
	attach := deps.attachAPILogger
	deps.attachAPILogger = func(ctx context.Context, c *llm.Client, dir string, w io.Writer, record bool) (func(string) error, func() error, error) {
		if err := step("attach"); err != nil {
			return nil, nil, err
		}
		reserve, closeLog, err := attach(ctx, c, dir, w, record)
		return reserve, func() error { p.release("attach"); return closeLog() }, err
	}
	buildProfile := deps.buildProfile
	deps.buildProfile = func(ctx context.Context, c *llm.Client, ref cmdutil.ModelRef, outputSchema string, launch profileLaunch) (*provider.Profile, *agent.StartupModelListing, error) {
		if err := step("profile"); err != nil {
			return nil, nil, err
		}
		return buildProfile(ctx, c, ref, outputSchema, launch)
	}
	applyCheap := deps.applyCheap
	deps.applyCheap = func(profile *provider.Profile, model string, c *llm.Client) (*provider.Profile, error) {
		if err := step("cheap"); err != nil {
			return nil, err
		}
		return applyCheap(profile, model, c)
	}
	provisionSandbox := deps.provisionSandbox
	deps.provisionSandbox = func(env *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, cwd string) error {
		if err := step("sandbox"); err != nil {
			return err
		}
		return provisionSandbox(env, cfg, cwd)
	}
	newSession := deps.newSession
	deps.newSession = func(c *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		if err := step("session"); err != nil {
			return nil, err
		}
		return newSession(c, profile, env, cfg)
	}
	deps.restoreSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
		return nil, step("restore")
	}
	// A run that gets past every step ends here rather than serving: its error
	// is not the injected one, so a step that was meant to stop the run fails
	// the test instead of hanging it.
	deps.serveHTTP = func(*http.Server, net.Listener) error { return errStartupCompleted }
	listen := deps.listen
	deps.listen = func(ctx context.Context, network, addr string) (net.Listener, error) {
		if err := step("listen"); err != nil {
			return nil, err
		}
		return listen(ctx, network, addr)
	}
}

// A failing startup step ends the run with that step's own error, runs nothing
// after it, and releases whatever the earlier steps started.
func TestServeStartupFailureStopsAtTheFailedStep(t *testing.T) {
	freshTail := []string{"pprof", "seed", "client", "attach", "profile", "cheap", "sandbox", "session", "listen"}
	until := func(prefix []string, last string) []string {
		all := slices.Concat(prefix, freshTail)
		return all[:slices.Index(all, last)+1]
	}
	config := []string{"config"}
	withCPU := []string{"--cpu-profile", "cpu.out"}
	withTrace := []string{"--trace", "trace.out"}

	tests := []struct {
		name string
		// args are added to the launch flags every row starts from.
		args []string
		// fail names the steps that return their own error; wantErr is the one
		// the run must return.
		fail    []string
		wantErr string
		// ran is every step the run reaches, in order.
		ran []string
		// sessions is how many sessions the run builds.
		sessions int
	}{
		{name: "config", wantErr: "config", fail: []string{"config"}, ran: config},
		{name: "getwd", args: []string{"--dir", "relative"}, wantErr: "getwd", fail: []string{"getwd"}, ran: []string{"config", "getwd"}},
		{name: "getwd without dir", args: []string{"--dir", ""}, wantErr: "getwd", fail: []string{"getwd"}, ran: []string{"config", "getwd"}},
		{name: "cpu profile", args: withCPU, wantErr: "cpu", fail: []string{"cpu"}, ran: []string{"config", "cpu"}},
		{name: "trace", args: slices.Concat(withCPU, withTrace), wantErr: "trace", fail: []string{"trace"}, ran: []string{"config", "cpu", "trace"}},
		{name: "pprof", args: slices.Concat(withCPU, withTrace), wantErr: "pprof", fail: []string{"pprof"}, ran: []string{"config", "cpu", "trace", "pprof"}},
		{name: "client", wantErr: "client", fail: []string{"client"}, ran: until(config, "client")},
		{name: "api logger", wantErr: "attach", fail: []string{"attach"}, ran: until(config, "attach")},
		{name: "profile", wantErr: "profile", fail: []string{"profile"}, ran: until(config, "profile")},
		{name: "cheap model", wantErr: "cheap", fail: []string{"cheap"}, ran: until(config, "cheap")},
		{name: "sandbox", wantErr: "sandbox", fail: []string{"sandbox"}, ran: until(config, "sandbox")},
		{name: "session", wantErr: "session", fail: []string{"session"}, ran: until(config, "session")},
		{name: "listen", args: slices.Concat(withCPU, withTrace), wantErr: "listen", fail: []string{"listen"}, ran: until([]string{"config", "cpu", "trace"}, "listen"), sessions: 1},
		{name: "resume meta", args: []string{"--resume", "resume-id"}, wantErr: "resolve", fail: []string{"resolve"}, ran: []string{"config", "resolve"}},
		{name: "restore", args: []string{"--resume", "resume-id"}, wantErr: "restore", fail: []string{"restore"},
			ran: []string{"config", "resolve", "pprof", "seed", "client", "attach", "profile", "cheap", "restore"}},
		// Seeding the default marketplaces is best effort: its failure is
		// reported, and startup goes on to the listener, which is what ends the
		// run here.
		{name: "seeding is not fatal", wantErr: "listen", fail: []string{"seed", "listen"}, ran: until(config, "listen"), sessions: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			deps, state, args := newClearServeDeps(t)
			probe := &startupProbe{}
			fail := map[string]error{}
			for _, step := range tc.fail {
				fail[step] = errors.New("injected " + step)
			}
			instrumentStartup(&deps, probe, fail)

			err := runServeWithDeps(slices.Concat(args, tc.args), deps)

			if !errors.Is(err, fail[tc.wantErr]) {
				t.Fatalf("serve error = %v, want the %s step's own error", err, tc.wantErr)
			}
			if tc.name == "seeding is not fatal" && errors.Is(err, fail["seed"]) {
				t.Fatalf("serve error = %v, want seeding to be a warning", err)
			}
			if !slices.Equal(probe.reached, tc.ran) {
				t.Fatalf("steps reached = %v, want %v", probe.reached, tc.ran)
			}
			var wantStopped []string
			for _, step := range tc.ran {
				if slices.Contains(startupReleased, step) && fail[step] == nil {
					wantStopped = append(wantStopped, step)
				}
			}
			slices.Sort(wantStopped)
			slices.Sort(probe.stopped)
			if !slices.Equal(probe.stopped, wantStopped) {
				t.Fatalf("released = %v, want exactly %v", probe.stopped, wantStopped)
			}
			built := 0
			for i := 0; state.session(i) != nil; i++ {
				built++
				if got := state.session(i).State(); got != agent.SessionClosed {
					t.Errorf("session %d state = %q after the failed startup, want %q", i, got, agent.SessionClosed)
				}
			}
			if built != tc.sessions {
				t.Fatalf("sessions built = %d, want %d", built, tc.sessions)
			}
		})
	}
}

// Flag values that serve rejects have no step of their own to fail, so the
// rows check what the run did before refusing: the launch flags are read before
// any step runs, the model before the client exists, the reasoning effort once
// the profile states the model's ladder, and the sandbox mode after the cheap
// model is chosen.
func TestServeRefusesBadLaunchFlagsAtTheirStep(t *testing.T) {
	tests := []struct {
		name string
		args []string
		// wantErr is the error identity, when the flag package or the run defines
		// one.
		wantErr error
		ran     []string
	}{
		{name: "unknown flag", args: []string{"--no-such-flag"}},
		{name: "help", args: []string{"-h"}, wantErr: flag.ErrHelp},
		{name: "reasoning effort", args: []string{"--reasoning-effort", "no-such-level"}, ran: []string{"config", "pprof", "seed", "client", "attach", "profile"}},
		{name: "sandbox mode", args: []string{"--sandbox", "no-such-mode"}, ran: []string{"config", "pprof", "seed", "client", "attach", "profile", "cheap"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			deps, state, args := newClearServeDeps(t)
			probe := &startupProbe{}
			instrumentStartup(&deps, probe, nil)

			err := runServeWithDeps(slices.Concat(args, tc.args), deps)

			if err == nil {
				t.Fatal("serve accepted the flag")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("serve error = %v, want %v", err, tc.wantErr)
			}
			if !slices.Equal(probe.reached, tc.ran) {
				t.Fatalf("steps reached = %v, want %v", probe.reached, tc.ran)
			}
			var wantStopped []string
			for _, step := range tc.ran {
				if slices.Contains(startupReleased, step) {
					wantStopped = append(wantStopped, step)
				}
			}
			slices.Sort(wantStopped)
			slices.Sort(probe.stopped)
			if !slices.Equal(probe.stopped, wantStopped) {
				t.Fatalf("released = %v, want exactly %v", probe.stopped, wantStopped)
			}
			if state.session(0) != nil {
				t.Fatal("a session was built for a refused launch")
			}
		})
	}
}

// The state directory is where the per-session API log is reserved: a state
// directory that is a file refuses to start the logger instead of running a
// session whose log goes nowhere.
func TestServeRefusesAStateDirectoryThatIsAFile(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(stateFile, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := serveAttachSessionAPILogger(t.Context(), llm.NewClient(), stateFile, io.Discard, false); err == nil {
		t.Fatal("the API logger attached under a state directory that is a file")
	}
}
