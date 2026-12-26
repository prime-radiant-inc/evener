package agent

import "testing"

// The live-child lookups skip a child whose session was torn down: its record is
// retained as terminal history, but nothing may be walked into or driven.
func TestLiveSubagentLookupsSkipClosedChildren(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	live := newSession(t)
	gone := newSession(t)
	liveSub := &subagent{id: live.ID(), sess: live}
	goneSub := &subagent{id: gone.ID(), sess: gone, closed: true}
	root.subagents.track(liveSub)
	root.subagents.track(goneSub)
	// Registered after the sessions so it runs first: the root must not close
	// children that are still being torn down by their own cleanups.
	t.Cleanup(func() {
		root.subagents.mu.Lock()
		delete(root.subagents.subs, liveSub.id)
		delete(root.subagents.subs, goneSub.id)
		root.subagents.mu.Unlock()
	})

	if got := root.liveDirectSubagents(); len(got) != 1 || got[0] != liveSub {
		t.Fatalf("liveDirectSubagents = %v, want only the live child", got)
	}
	if got := liveSubagentSession(root.subagents, live.ID()); got != live {
		t.Fatalf("liveSubagentSession(live) = %p, want %p", got, live)
	}
	if got := liveSubagentSession(root.subagents, gone.ID()); got != nil {
		t.Fatalf("liveSubagentSession(closed) = %p, want nil", got)
	}
	if got := liveSubagentSession(root.subagents, "missing"); got != nil {
		t.Fatalf("liveSubagentSession(missing) = %p, want nil", got)
	}
}
