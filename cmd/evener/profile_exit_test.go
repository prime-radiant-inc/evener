package main

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

// The production exit is os.Exit, which skips deferred calls, and both
// profilers write their data when stopped. A failing run must therefore stop
// them before it exits, or the files it was asked for are left incomplete.
func TestMainWithDepsStopsProfilesBeforeAFailingExit(t *testing.T) {
	both := []string{"--cpu-profile", "cpu.out", "--trace", "trace.out"}
	tests := []struct {
		name  string
		args  []string
		setup func(*mainDeps)
		want  []string
		code  int
	}{
		{name: "run fails", args: append(slices.Clone(both), "prompt"), want: []string{"trace", "cpu"}, code: 1},
		{name: "no prompt", args: both, want: []string{"trace", "cpu"}, code: 1},
		{name: "invalid timeout", args: append(slices.Clone(both), "--timeout", "-1s", "prompt"), want: []string{"trace", "cpu"}, code: 2},
		{name: "trace does not start", args: append(slices.Clone(both), "prompt"), want: []string{"cpu"}, code: 1,
			setup: func(d *mainDeps) {
				d.startTrace = func(string) (func(), error) { return nil, errors.New("trace start failed") }
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stopped, stoppedAtExit []string
			var exits []int
			starter := func(name string) func(string) (func(), error) {
				return func(string) (func(), error) {
					return func() { stopped = append(stopped, name) }, nil
				}
			}
			deps := defaultMainDeps()
			deps.args = tt.args
			deps.stdin = strings.NewReader("")
			deps.stdout, deps.stderr = io.Discard, io.Discard
			deps.stdinMode = func() (os.FileMode, error) { return os.ModeCharDevice, nil }
			deps.startCPU, deps.startTrace = starter("cpu"), starter("trace")
			deps.notify = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
				return context.WithCancel(ctx)
			}
			deps.run = func(context.Context, runConfig) error { return errors.New("run failed") }
			deps.exit = func(code int) {
				exits = append(exits, code)
				stoppedAtExit = slices.Clone(stopped)
			}
			if tt.setup != nil {
				tt.setup(&deps)
			}

			mainWithDeps(deps)

			if !slices.Equal(exits, []int{tt.code}) {
				t.Fatalf("exit codes = %v, want one exit with %d", exits, tt.code)
			}
			if !slices.Equal(stoppedAtExit, tt.want) {
				t.Fatalf("stopped before exit: %v, want %v", stoppedAtExit, tt.want)
			}
			if !slices.Equal(stopped, tt.want) {
				t.Fatalf("stopped in total: %v, want each once: %v", stopped, tt.want)
			}
		})
	}
}
