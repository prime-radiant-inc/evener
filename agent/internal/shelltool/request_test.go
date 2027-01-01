package shelltool

import (
	"context"
	"errors"
	"testing"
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
