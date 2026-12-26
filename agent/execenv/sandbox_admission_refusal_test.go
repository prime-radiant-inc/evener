//go:build linux

package execenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

// A command whose sandbox does not match its policy is refused at Start: the
// refusal reaches the caller, the command never runs, and the launcher is
// reaped.
func TestStartRefusedAtAdmissionRunsNothingAndReapsTheLauncher(t *testing.T) {
	bwrap := realBwrapPath(t)
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	extra, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: bwrap, BwrapCapable: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, ExtraWritableRoots: []string{extra}}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, bwrap, sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	rt := systemCommandRuntimeFactory{}.Shell("echo x > " + filepath.Join(extra, "marker")).(*systemCommandRuntime)
	rt.Configure(commandRuntimeConfig{Dir: cwd, Env: []string{"PATH=/usr/bin:/bin", "HOME=/home/u"}, Wrapper: w})
	restore := sandboxtest.ReplaceWithLink(t, extra, outside)
	err = rt.Start()
	restore()
	if _, refused := errors.AsType[*sandbox.RefusalError](err); !refused {
		t.Fatalf("Start = %v, want a sandbox refusal", err)
	}
	if rt.cmd.ProcessState == nil {
		t.Error("the refused launcher was not reaped")
	}
	for _, dir := range []string{extra, outside} {
		if _, err := os.Lstat(filepath.Join(dir, "marker")); err == nil {
			t.Errorf("the refused command wrote into %s", dir)
		}
	}
}

// A command whose context ends while its sandbox is still being set up reports
// what one that ends while running does: a timeout, or a cancellation.
func TestAContextThatEndsDuringAdmissionIsReportedAsSuch(t *testing.T) {
	// It never reports a sandbox, so admission waits until the context ends.
	launcher := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := kernelWrappedEnv(t, launcher, t.TempDir(), sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout), t.TempDir(), sandbox.ModeWorkspaceWrite, true)
	const setup = 500 * time.Millisecond
	for name, tc := range map[string]struct {
		timeout  int
		context  func() (context.Context, context.CancelFunc)
		err      error
		exitCode int
		timedOut bool
	}{
		"the command's own timeout": {
			timeout: int(setup.Milliseconds()),
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 30*time.Second)
			},
			err: context.DeadlineExceeded, exitCode: 124, timedOut: true,
		},
		"deadline": {
			timeout: 30000,
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), setup)
			},
			err: context.DeadlineExceeded, exitCode: 124, timedOut: true,
		},
		"cancelled": {
			timeout: 30000,
			context: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(setup, cancel)
				return ctx, cancel
			},
			err: context.Canceled, exitCode: 130,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := tc.context()
			defer cancel()
			start := time.Now()
			got, err := env.ExecCommand(ctx, "echo ran", tc.timeout, "", nil)
			if took := time.Since(start); took > 15*time.Second {
				t.Errorf("the command took %v to end", took)
			}
			if !errors.Is(err, tc.err) || got.ExitCode != tc.exitCode || got.TimedOut != tc.timedOut || got.Stdout != "" {
				t.Errorf("ExecCommand = exit %d, timed out %v, stdout %q, %v; want exit %d, timed out %v, %v",
					got.ExitCode, got.TimedOut, got.Stdout, err, tc.exitCode, tc.timedOut, tc.err)
			}
		})
	}
}

// A command whose time runs out, or that is cancelled, while the host check
// confirms its sandbox reports that, and does not run.
func TestAContextThatEndsDuringConfirmationIsReportedAsSuch(t *testing.T) {
	answer := make(chan struct{})
	t.Cleanup(func() { close(answer) })
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapRecheck: sandbox.NewBackendRecheck(func() sandbox.CheckOutcome {
		<-answer
		return sandbox.CheckInconclusive
	})}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &rp
	if env.Wrapper, err = sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()}); err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	const confirming = 100 * time.Millisecond
	run := map[string]func(ctx context.Context, timeoutMS int) (ExecResult, error){
		"a command line": func(ctx context.Context, timeoutMS int) (ExecResult, error) {
			return env.ExecCommand(ctx, "echo ran", timeoutMS, "", nil)
		},
		"a prepared command": func(ctx context.Context, timeoutMS int) (ExecResult, error) {
			return env.execPreparedCommand(ctx, env.commands().Argv("echo", "ran"), timeoutMS, "", nil)
		},
	}
	for name, exec := range run {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			got, err := exec(ctx, int(confirming.Milliseconds()))
			if !errors.Is(err, context.DeadlineExceeded) || got.ExitCode != 124 || !got.TimedOut || got.DurationMS < confirming.Milliseconds() || ctx.Err() != nil {
				t.Errorf("timed out: exit %d, timed out %v after %dms, %v", got.ExitCode, got.TimedOut, got.DurationMS, err)
			}
			cancelled, stop := context.WithCancel(ctx)
			time.AfterFunc(confirming, stop)
			got, err = exec(cancelled, 30000)
			if !errors.Is(err, context.Canceled) || got.ExitCode != 130 || got.TimedOut {
				t.Errorf("cancelled: exit %d, timed out %v, %v", got.ExitCode, got.TimedOut, err)
			}
		})
	}
	t.Run("a streamed command", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), confirming)
		defer cancel()
		if _, err := env.StreamCommand(ctx, "echo ran", "", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("StreamCommand = %v, want %v", err, context.DeadlineExceeded)
		}
	})
}
