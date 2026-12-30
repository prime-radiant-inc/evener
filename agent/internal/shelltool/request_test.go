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
