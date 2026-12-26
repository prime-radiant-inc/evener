package agent

import (
	"cmp"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
)

// DetailedStatus lists plugin agents and hook events in name order, with the
// supported and recognized-but-unsupported hook events merged into one ordering,
// so clients render a stable list however the session stores them.
func TestDetailedStatusListsAgentsAndHookEventsInNameOrder(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	names := []string{"golf", "alpha", "echo", "bravo", "hotel", "charlie", "foxtrot", "delta"}
	s.pluginAgents = map[string]plugin.Agent{}
	s.unsupportedPluginHookEvents = map[plugin.HookEvent]bool{}
	for _, name := range names {
		s.pluginAgents[name] = plugin.Agent{}
		s.unsupportedPluginHookEvents[plugin.HookEvent("Reserved"+name)] = true
	}
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "*", Type: "command", Command: "true"})
	s.hookRunner = runner

	ds := s.DetailedStatus()

	if !slices.IsSorted(ds.Agents) || len(ds.Agents) != len(names) {
		t.Fatalf("agents = %v, want %d names in order", ds.Agents, len(names))
	}
	if len(ds.HookEvents) != len(names)+1 {
		t.Fatalf("hook events = %v, want one supported event and %d unsupported", ds.HookEvents, len(names))
	}
	if !slices.IsSortedFunc(ds.HookEvents, func(a, b HookEventStatus) int { return cmp.Compare(a.Event, b.Event) }) {
		t.Fatalf("hook events are not in name order: %v", ds.HookEvents)
	}
}
