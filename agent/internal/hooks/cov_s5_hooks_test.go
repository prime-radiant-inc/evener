package hooks

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/llm"
)

// NewRunner wires a prompt-hook adapter for a client and leaves it unset for
// nil while still constructing a usable Runner.
func TestNewRunner(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client *llm.Client
		model  string
		check  func(t *testing.T, r *Runner)
	}{
		{
			name:   "client wires prompt-hook adapter",
			client: llm.NewClient(),
			model:  "gpt-test",
			check: func(t *testing.T, r *Runner) {
				if r == nil || r.client == nil {
					t.Fatal("NewRunner with a client should wire a prompt-hook client")
				}
				if r.model != "gpt-test" {
					t.Errorf("model = %q, want gpt-test", r.model)
				}
			},
		},
		{
			name: "nil client leaves prompt-hook client unset",
			check: func(t *testing.T, r *Runner) {
				if r == nil || r.client != nil {
					t.Fatal("NewRunner(nil) should leave the prompt-hook client unset")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, NewRunner(tc.client, tc.model))
		})
	}
}

// executeCommandHook rejects the reserved powershell shell and any non-bash
// shell selection.
func TestExecuteCommandHook_ShellSelection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		shell   string
		wantErr string
	}{
		{name: "powershell is rejected", shell: "powershell", wantErr: "powershell"},
		{name: "non-bash shell is rejected", shell: "tcsh", wantErr: "unsupported shell"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := executeCommandHook(context.Background(),
				plugin.RegisteredHook{Type: "command", Command: "echo hi", Shell: tc.shell, Timeout: 5}, Input{}, newSystemCommandHookRuntime())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s shell should be rejected, got %v", tc.shell, err)
			}
		})
	}
}

// runHook skips a prompt hook without a client, treats an unknown handler type
// as a no-op that continues, and surfaces an infrastructure error as a
// non-blocking IsError output.
func TestRunHookOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hook  plugin.RegisteredHook
		check func(t *testing.T, out parsedHookOutput)
	}{
		{
			name: "prompt hook without a client is skipped",
			hook: plugin.RegisteredHook{Type: "prompt"},
			check: func(t *testing.T, out parsedHookOutput) {
				if !out.Continue || !strings.Contains(out.SystemMessage, "no LLM client") {
					t.Errorf("prompt hook without a client should be skipped, got %+v", out)
				}
			},
		},
		{
			name: "unknown hook type continues",
			hook: plugin.RegisteredHook{Type: "mystery"},
			check: func(t *testing.T, out parsedHookOutput) {
				if !out.Continue {
					t.Errorf("unknown hook type should continue, got %+v", out)
				}
			},
		},
		{
			name: "command shell error is non-blocking",
			hook: plugin.RegisteredHook{Type: "command", Command: "echo hi", Shell: "tcsh", Timeout: 5},
			check: func(t *testing.T, out parsedHookOutput) {
				if !out.Continue || !out.IsError {
					t.Errorf("a shell error should yield a non-blocking IsError output, got %+v", out)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			tc.check(t, r.runHook(context.Background(), tc.hook, plugin.HookPreToolUse, Input{}))
		})
	}
}

func TestMergeHookInputMaps(t *testing.T) {
	for _, tc := range []struct {
		name string
		dst  map[string]any
		src  map[string]any
		want map[string]any
	}{
		{
			name: "empty source returns destination",
			dst:  map[string]any{"a": 1},
			want: map[string]any{"a": 1},
		},
		{
			name: "nil destination is allocated from source",
			src:  map[string]any{"x": 1, "y": 2},
			want: map[string]any{"x": 1, "y": 2},
		},
		{
			name: "source overrides destination keys",
			dst:  map[string]any{"x": 1},
			src:  map[string]any{"x": 9, "z": 3},
			want: map[string]any{"x": 9, "z": 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mergeHookInputMaps(tc.dst, tc.src); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("mergeHookInputMaps = %v, want %v", got, tc.want)
			}
		})
	}
}

// RunSessionEndFor dispatches SessionEnd hooks (fire-and-forget, no result).
func TestRunSessionEndFor(t *testing.T) {
	r := newRunner(nil, "")
	h := namedCommandHook(plugin.HookSessionEnd, "*", "p", "true")
	r.Add(h.event, h.hook)
	// Must not panic and must complete synchronously.
	r.RunSessionEndFor(context.Background(), Input{}, "other")
}
