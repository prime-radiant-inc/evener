package shelltool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/sandbox"
)

func TestParseShellToolArgsClampsSmallMaxRuntime(t *testing.T) {
	t.Parallel()
	args, err := Parse(context.Background(), map[string]any{
		"command":        "exec tail -f /dev/null",
		"max_runtime_ms": float64(1),
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if args.MaxRuntimeMS != minShellMaxRuntimeMS {
		t.Fatalf("MaxRuntimeMS = %d, want clamp to %d", args.MaxRuntimeMS, minShellMaxRuntimeMS)
	}
}

func TestParseShellToolArgsMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    map[string]any
		want    Mode
		wantErr bool
	}{
		{name: "omitted", args: map[string]any{"command": "true"}, want: Foreground},
		{name: "foreground", args: map[string]any{"command": "true", "mode": "foreground"}, want: Foreground},
		{name: "background", args: map[string]any{"command": "true", "mode": "background"}, want: Background},
		{name: "detached", args: map[string]any{"command": "true", "mode": "detached"}, want: Detached},
		{name: "unknown", args: map[string]any{"command": "true", "mode": "daemon"}, wantErr: true},
		{name: "boolean", args: map[string]any{"command": "true", "mode": true}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(context.Background(), tt.args)
			if tt.wantErr {
				if err == nil || got != (Request{}) {
					t.Fatalf("invalid mode yielded (%+v, %v)", got, err)
				}
				return
			}
			if err != nil || got.Mode != tt.want {
				t.Fatalf("parse = (%q, %v), want (%q, nil)", got.Mode, err, tt.want)
			}
		})
	}
	t.Run("nested timeout with detached mode", func(t *testing.T) {
		args := map[string]any{"command": "exec true", "mode": "detached"}
		_, parseErr := Parse(WithNestedTimeoutMS(context.Background(), 5000), args)
		args["timeout_ms"] = float64(5000)
		raw := []byte(`{"command":"exec true","mode":"detached","timeout_ms":5000}`)
		_, before, prepareErr := PrepareNestedArgs(args, raw, 5000)
		_, after, finalizeErr := FinalizeNestedRuntime(raw, 5000)
		for _, err := range []error{parseErr, prepareErr, finalizeErr} {
			if !errors.Is(err, errDetachedShellTimeout) {
				t.Fatalf("detached errors: parse=%v, pre-hook=%v, post-hook=%v", parseErr, prepareErr, finalizeErr)
			}
		}
		if string(before) != string(raw) || string(after) != string(raw) {
			t.Fatalf("rejected arguments changed: pre-hook=%s, post-hook=%s", before, after)
		}
	})
}

func TestParseShellToolArgsRejectsNegativeMaxRuntime(t *testing.T) {
	t.Parallel()
	if _, err := Parse(context.Background(), map[string]any{
		"command":        "echo hi",
		"max_runtime_ms": -1,
	}); err == nil {
		t.Fatal("Parse with max_runtime_ms=-1: want error, got nil")
	}
}

func TestSleepOnlyCommand(t *testing.T) {
	t.Parallel()
	sleepOnly := []string{
		"sleep 30",
		"sleep 1.5",
		"sleep 5m",
		"sleep infinity",
		"  sleep   30  ",
		"exec sleep 30",
		"command sleep 30",
		"/bin/sleep 30",
		"/usr/bin/sleep 30",
		"sleep 30 && echo done",
		"sleep 10 && sleep 10",
		"sleep 30\nsleep 10",
		"echo waiting; sleep 30",
		"while true; do sleep 60; done",
		"for i in 1 2 3; do sleep 10; done",
	}
	for _, cmd := range sleepOnly {
		t.Run("sleep-only/"+cmd, func(t *testing.T) {
			t.Parallel()
			if !IsSleepOnlyCommand(cmd) {
				t.Fatalf("IsSleepOnlyCommand(%q) = false, want true", cmd)
			}
		})
	}
	allowed := []string{
		"true",
		"printf ok",
		"sleep 0.01 && ls",
		"sleep 0.01; ls",
		"until true; do sleep 0.01; done",
		"while true; do sleep 60; echo waiting; done",
		"sleep 30 &",
		"sleep 0.01 | cat",
		"sleep 30 > out.txt",
		"echo 'first;sleep 30;echo last'",
		`printf "%s\n" "a; sleep 30"`,
		"sleep $(printf 0.01)",
		"sleep 1.2.3",
		"sleep 0.01s extra",
	}
	for _, cmd := range allowed {
		t.Run("allowed/"+cmd, func(t *testing.T) {
			t.Parallel()
			if IsSleepOnlyCommand(cmd) {
				t.Fatalf("IsSleepOnlyCommand(%q) = true, want false", cmd)
			}
		})
	}
}

type bufferedShellEnv struct {
	execenv.ExecutionEnvironment
	timeoutMS int
}

func (e *bufferedShellEnv) ExecCommand(_ context.Context, _ string, timeoutMS int, _ string, _ map[string]string) (execenv.ExecResult, error) {
	e.timeoutMS = timeoutMS
	return execenv.ExecResult{
		ExitCode:   -1,
		DurationMS: int64(timeoutMS),
		TimedOut:   true,
	}, nil
}

func TestBufferedShellHonorsMaxRuntime(t *testing.T) {
	t.Parallel()
	env := &bufferedShellEnv{}
	out, err := RunBuffered(context.Background(), env, Request{
		Command:        "sleep 30",
		BlockTimeoutMS: 5000,
		MaxRuntimeMS:   1000,
	}, nil)
	if err != nil {
		t.Fatalf("RunBuffered: %v", err)
	}
	if env.timeoutMS != 1000 {
		t.Fatalf("ExecCommand timeout = %d, want max_runtime_ms cap 1000", env.timeoutMS)
	}
	if !strings.Contains(out.Output, "max_runtime_ms") {
		t.Fatalf("timeout output = %q, want max_runtime_ms guidance", out.Output)
	}
}

func TestShellToolConfinedCwdOutsideWorkingDirectory(t *testing.T) {
	t.Parallel()
	for _, policy := range []sandbox.ResolvedPolicy{
		{Mode: sandbox.ModeReadOnly}, {Mode: sandbox.ModeWorkspaceWrite}, {Mode: sandbox.ModeRestricted}, {Mode: sandbox.ModeOff, WriteBlocked: true},
	} {
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		env.Sandbox = &policy
		if _, err := ResolveWorkingDir(env, t.TempDir()); err == nil {
			t.Fatalf("policy %+v accepted external cwd", policy)
		}
	}
}

func TestShellCwdWithShellOperatorsGetsPathHint(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("directory names with ; are POSIX-only")
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "a;b"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)
	t.Cleanup(env.Cleanup)

	got, err := ResolveWorkingDir(env, "a;b")
	if err != nil || got != filepath.Join(root, "a;b") {
		t.Fatalf("existing directory a;b = %q, %v; want it accepted", got, err)
	}
	for _, fragment := range []string{
		"missing 2>/dev/null || sed -n 1p x",
		"missing && ls",
		"missing | head",
		"missing; ls",
		"cd missing",
		"ls -la missing",
		"git -C missing status",
	} {
		if _, err := ResolveWorkingDir(env, fragment); !errors.Is(err, ErrCwdIsCommand) {
			t.Fatalf("cwd %q error = %v, want ErrCwdIsCommand", fragment, err)
		}
	}
	_, err = ResolveWorkingDir(env, "my missing dir")
	if !errors.Is(err, ErrCwdNotFound) || errors.Is(err, ErrCwdIsCommand) {
		t.Fatalf("missing path with spaces error = %v, want only ErrCwdNotFound", err)
	}
	_, err = ResolveWorkingDir(env, "missing")
	if !errors.Is(err, ErrCwdNotFound) || errors.Is(err, ErrCwdIsCommand) {
		t.Fatalf("plain missing path error = %v, want only ErrCwdNotFound", err)
	}
}

func TestShellTimeoutPolicyDefaults(t *testing.T) {
	t.Parallel()
	defaultTimeouts := func() (int, int) { return job.DefaultBlockTimeoutMS, job.MaxBlockTimeoutMS }
	customDefTimeouts := func() (int, int) { return 30_000, job.MaxBlockTimeoutMS }

	if got := ApplyTimeoutPolicy(Request{Mode: Foreground}, defaultTimeouts); got.BlockTimeoutMS != job.DefaultBlockTimeoutMS {
		t.Fatalf("default foreground BlockTimeoutMS = %d, want %d", got.BlockTimeoutMS, job.DefaultBlockTimeoutMS)
	}
	if got := ApplyTimeoutPolicy(Request{Mode: Foreground, BlockTimeoutMS: 45_000}, defaultTimeouts); got.BlockTimeoutMS != 45_000 {
		t.Fatalf("explicit foreground BlockTimeoutMS = %d, want 45000", got.BlockTimeoutMS)
	}
	if got := ApplyTimeoutPolicy(Request{Mode: Background}, defaultTimeouts); got.BlockTimeoutMS != job.DefaultBlockTimeoutMS {
		t.Fatalf("background BlockTimeoutMS = %d, want %d", got.BlockTimeoutMS, job.DefaultBlockTimeoutMS)
	}
	if got := ApplyTimeoutPolicy(Request{Mode: Foreground}, customDefTimeouts); got.BlockTimeoutMS != 30_000 {
		t.Fatalf("custom default BlockTimeoutMS = %d, want 30000", got.BlockTimeoutMS)
	}
}
