package hooks

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/plugin"
)

// TestInvalidMatcherHandling covers an invalid-regex matcher at dispatch and
// load time: Notification dispatch must not emit an EventWarning that could
// re-enter Notification dispatch, PreToolUse dispatch skips the hook silently,
// and Validate reports each invalid matcher once with its plugin, event, and
// matcher.
func TestInvalidMatcherHandling(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hooks []eventHook
		check func(t *testing.T, r *Runner)
	}{
		{
			name: "Notification dispatch does not emit a warning",
			hooks: []eventHook{
				namedCommandHook(plugin.HookNotification, "(", "broken-plugin", "echo should-not-run"),
			},
			check: func(t *testing.T, r *Runner) {
				const bound = 50
				depth := 0
				r.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
					if kind != events.EventWarning {
						return
					}
					depth++
					if depth > bound {
						// Stop the runaway so the test process survives to report the failure.
						return
					}
					r.RunNotification(context.Background(), Input{HookEventName: string(plugin.HookNotification)})
				})
				r.RunNotification(context.Background(), Input{HookEventName: string(plugin.HookNotification)})
				if depth > bound {
					t.Fatalf("invalid-matcher dispatch recursed past depth %d; MatchHooks must not emit on dispatch", bound)
				}
			},
		},
		{
			name: "PreToolUse dispatch skips the hook without emitting",
			hooks: []eventHook{
				namedCommandHook(plugin.HookPreToolUse, "(", "broken-plugin", "echo should-not-run"),
			},
			check: func(t *testing.T, r *Runner) {
				var emitted int
				r.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
					emitted++
				})
				for range 3 {
					if got := r.MatchHooks(plugin.HookPreToolUse, "Bash"); len(got) != 0 {
						t.Fatalf("invalid regex: hook must be skipped; got %d matches", len(got))
					}
				}
				if emitted != 0 {
					t.Fatalf("MatchHooks must not emit on the dispatch path; got %d events", emitted)
				}
			},
		},
		{
			name: "Validate reports an invalid matcher once",
			hooks: []eventHook{
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "(", Type: "command", Command: "echo x", PluginName: "broken-plugin"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "Bash|Edit", Type: "command", Command: "echo ok", PluginName: "good-plugin"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "echo all", PluginName: "good-plugin"}},
				{event: plugin.HookPreToolUse, hook: plugin.RegisteredHook{Matcher: "memory__.*", Type: "command", Command: "echo mcp", PluginName: "good-plugin"}},
			},
			check: func(t *testing.T, r *Runner) {
				diags := r.Validate()
				if len(diags) != 1 {
					t.Fatalf("expected exactly 1 invalid-matcher diagnostic, got %d: %+v", len(diags), diags)
				}
				d := diags[0]
				if d.PluginName != "broken-plugin" {
					t.Errorf("PluginName = %q, want %q", d.PluginName, "broken-plugin")
				}
				if d.Event != string(plugin.HookPreToolUse) {
					t.Errorf("Event = %q, want %q", d.Event, plugin.HookPreToolUse)
				}
				if !strings.Contains(d.Message, "broken-plugin") {
					t.Errorf("message %q should name the plugin", d.Message)
				}
				if !strings.Contains(d.Message, "(") {
					t.Errorf("message %q should name the offending matcher", d.Message)
				}
				if !strings.Contains(strings.ToLower(d.Message), "matcher") {
					t.Errorf("message %q should explain the matcher is invalid", d.Message)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(nil, "")
			for _, h := range tc.hooks {
				r.Add(h.event, h.hook)
			}
			tc.check(t, r)
		})
	}
}
