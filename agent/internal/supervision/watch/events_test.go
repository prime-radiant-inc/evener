package watch

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/events"
)

func TestS1Cov_watchEventWatchedIdentity(t *testing.T) {
	t.Parallel()
	// A concrete target resolves to itself regardless of data.
	if got := watchEventWatchedIdentity("job_x", events.JobStartedData{JobID: "job_y"}); got != "job_x" {
		t.Fatalf("concrete target identity = %q, want job_x", got)
	}
	// The wildcard target resolves to the event's job id for start/finish events.
	if got := watchEventWatchedIdentity("*", events.JobStartedData{JobID: "job_s"}); got != "job_s" {
		t.Fatalf("wildcard start identity = %q, want job_s", got)
	}
	if got := watchEventWatchedIdentity("*", events.JobFinishedData{JobID: "job_f"}); got != "job_f" {
		t.Fatalf("wildcard finish identity = %q, want job_f", got)
	}
	// The wildcard target on any other event falls back to the target itself.
	if got := watchEventWatchedIdentity("*", events.CommunicateData{}); got != "*" {
		t.Fatalf("wildcard other-event identity = %q, want *", got)
	}
}

func TestS1Cov_watchEventMatchesTarget(t *testing.T) {
	t.Parallel()
	// Session targets always match.
	if !watchEventMatchesTarget("caller", events.JobStartedData{JobID: "job_x"}) {
		t.Fatal("session target must match any event")
	}
	// Concrete targets match only the same job id.
	if !watchEventMatchesTarget("job_x", events.JobStartedData{JobID: "job_x"}) {
		t.Fatal("start event for the target job must match")
	}
	if watchEventMatchesTarget("job_x", events.JobFinishedData{JobID: "job_y"}) {
		t.Fatal("finish event for a different job must not match")
	}
	// Non job-lifecycle events default to matching a concrete target.
	if !watchEventMatchesTarget("job_x", events.CommunicateData{}) {
		t.Fatal("non-lifecycle event defaults to match")
	}
}

func TestIsSupportedWatchEventKind(t *testing.T) {
	t.Parallel()
	for _, kind := range ModelEventKinds {
		if !isSupportedWatchEventKind(kind) {
			t.Errorf("expected %q to be supported", kind)
		}
	}
	if isSupportedWatchEventKind(events.EventKind("nonexistent.event")) {
		t.Fatalf("expected false for non-existent kind")
	}
}

func TestCanonicalWatchEvents(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		if CanonicalEvents(nil) != nil {
			t.Fatalf("expected nil for empty input")
		}
	})
	t.Run("sorted copy", func(t *testing.T) {
		result := CanonicalEvents([]string{"c", "a", "b"})
		if len(result) != 3 || result[0] != "a" || result[1] != "b" || result[2] != "c" {
			t.Fatalf("expected sorted, got %v", result)
		}
	})
	t.Run("does not modify original", func(t *testing.T) {
		original := []string{"c", "a", "b"}
		_ = CanonicalEvents(original)
		if original[0] != "c" {
			t.Fatalf("original should not be modified")
		}
	})
}

func TestResolveEventKinds(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		kinds, wildcard := ResolveEventKinds(nil)
		if len(kinds) != 0 || wildcard {
			t.Fatalf("expected empty/non-wildcard, got %v %v", kinds, wildcard)
		}
	})
	t.Run("wildcard", func(t *testing.T) {
		_, wildcard := ResolveEventKinds([]string{"*"})
		if !wildcard {
			t.Fatalf("expected wildcard=true")
		}
	})
	t.Run("known event", func(t *testing.T) {
		kinds, _ := ResolveEventKinds([]string{"job.notification"})
		if len(kinds) != 1 {
			t.Fatalf("expected 1 kind, got %d", len(kinds))
		}
	})
	t.Run("unknown event skipped", func(t *testing.T) {
		kinds, _ := ResolveEventKinds([]string{"unknown.event"})
		if len(kinds) != 0 {
			t.Fatalf("expected 0 kinds for unknown event")
		}
	})
}

func TestCloneWatchEventFilter(t *testing.T) {
	t.Parallel()
	t.Run("nil", func(t *testing.T) {
		if CloneEventFilter(nil) != nil {
			t.Fatalf("expected nil for nil filter")
		}
	})
	t.Run("clone", func(t *testing.T) {
		filter := &EventFilter{ToolName: "read_file", Status: "ok"}
		clone := CloneEventFilter(filter)
		if clone == nil || clone.ToolName != "read_file" || clone.Status != "ok" {
			t.Fatalf("clone wrong: %+v", clone)
		}
		// Modify clone
		clone.ToolName = "modified"
		if filter.ToolName == "modified" {
			t.Fatalf("expected original to be unaffected")
		}
	})
}

func TestWatchEventFilterSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("nil", func(t *testing.T) {
		if EventFilterSnapshot(nil) != nil {
			t.Fatalf("expected nil for nil filter")
		}
	})
	t.Run("valid", func(t *testing.T) {
		filter := &EventFilter{ToolName: "exec_command", Status: "error"}
		snap := EventFilterSnapshot(filter)
		if snap == nil || snap.ToolName != "exec_command" || snap.Status != "error" {
			t.Fatalf("snapshot wrong: %+v", snap)
		}
	})
}

func TestWatchEventFilterMatchesOnlyReadableToolCallEnds(t *testing.T) {
	t.Parallel()
	filter := &EventFilter{ToolName: "bash"}
	for name, ev := range map[string]events.SessionEvent{
		"another kind of event":    {Kind: events.EventToolCallStart, Data: events.ToolCallEndData{ToolName: "bash"}},
		"tool end with other data": {Kind: events.EventToolCallEnd, Data: events.WarningData{Message: "x"}},
	} {
		if watchEventFilterMatches(filter, ev) {
			t.Fatalf("%s: filter matched", name)
		}
	}
	if !watchEventFilterMatches(filter, events.SessionEvent{Kind: events.EventToolCallEnd, Data: events.ToolCallEndData{ToolName: "bash"}}) {
		t.Fatal("control: a matching tool end did not match")
	}
	if !watchEventFilterMatches(nil, events.SessionEvent{Kind: events.EventToolCallStart}) {
		t.Fatal("a watch with no filter must match every event")
	}
}

// A send-to-watched watch never reports the session's own events back to the
// session it watches, but it does report a concrete job it watches.
func TestEvaluateWatchEventSendToWatchedSkipsSessionTargets(t *testing.T) {
	t.Parallel()
	errorKinds := map[events.EventKind]bool{events.EventError: true}
	cases := []struct {
		name        string
		snap        EventSnapshot
		ev          events.SessionEvent
		wantMatched bool
		wantSend    bool
	}{
		{
			name: "session target sent to the watched session",
			snap: EventSnapshot{Target: Caller, TargetActive: true, EventKinds: errorKinds, HasSend: true, SendTo: Watched},
			ev:   events.SessionEvent{Kind: events.EventError},
		},
		{
			name:        "session target sent to the caller",
			snap:        EventSnapshot{Target: Caller, TargetActive: true, EventKinds: errorKinds, HasSend: true, SendTo: Caller},
			ev:          events.SessionEvent{Kind: events.EventError},
			wantMatched: true, wantSend: true,
		},
		{
			name:        "concrete job sent to the watched identity",
			snap:        EventSnapshot{Target: "job_x", TargetActive: true, EventKinds: map[events.EventKind]bool{events.EventJobFinished: true}, HasSend: true, SendTo: Watched},
			ev:          events.SessionEvent{Kind: events.EventJobFinished, Data: events.JobFinishedData{JobID: "job_x"}},
			wantMatched: true, wantSend: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := EvaluateEvent(tc.snap, tc.ev); got.Matched != tc.wantMatched || got.Send != tc.wantSend {
				t.Fatalf("decision = %+v, want matched=%v send=%v", got, tc.wantMatched, tc.wantSend)
			}
		})
	}
}

func TestS1Cov_watchEventFilterMatches(t *testing.T) {
	t.Parallel()
	toolEnd := func(name, errText string) events.SessionEvent {
		return events.SessionEvent{
			Kind: events.EventToolCallEnd,
			Data: events.ToolCallEndData{ToolName: name, Error: errText},
		}
	}

	// A nil filter matches everything.
	if !watchEventFilterMatches(nil, events.SessionEvent{Kind: events.EventCommunicate}) {
		t.Fatal("nil filter must match")
	}
	// A non-tool-call event never matches a concrete filter.
	if watchEventFilterMatches(&EventFilter{ToolName: "read_file"}, events.SessionEvent{Kind: events.EventCommunicate}) {
		t.Fatal("non-tool-call event must not match")
	}
	// Wrong data shape → false.
	if watchEventFilterMatches(&EventFilter{}, events.SessionEvent{Kind: events.EventToolCallEnd, Data: events.JobStartedData{}}) {
		t.Fatal("mismatched data type must not match")
	}
	// Tool name mismatch → false.
	if watchEventFilterMatches(&EventFilter{ToolName: "edit_file"}, toolEnd("read_file", "")) {
		t.Fatal("tool name mismatch must not match")
	}
	// Name-only filter (status omitted) still matches that tool's completion.
	if !watchEventFilterMatches(&EventFilter{ToolName: "read_file"}, toolEnd("read_file", "")) {
		t.Fatal("name-only filter must match a completion of that tool")
	}
	// Status mismatch (filter wants error, event is ok) → false.
	if watchEventFilterMatches(&EventFilter{Status: "error"}, toolEnd("read_file", "")) {
		t.Fatal("status mismatch must not match")
	}
	// Full match on name + error status → true.
	if !watchEventFilterMatches(&EventFilter{ToolName: "read_file", Status: "error"}, toolEnd("read_file", "boom")) {
		t.Fatal("name+status match must succeed")
	}
}

func TestWatchQuietCommunicateDoesNotMatch(t *testing.T) {
	for _, wildcard := range []bool{false, true} {
		snap := EventSnapshot{
			TargetActive: true, WildcardEvents: wildcard, EventKinds: map[events.EventKind]bool{events.EventToolCallEnd: true},
			TriggerKind: events.EventToolCallEnd, TriggerEvery: 2, EventCount: 1,
		}
		data := events.ToolCallEndData{ToolName: "communicate", ToolState: json.RawMessage(`{"communicate_quiet":true}`)}
		if got := EvaluateEvent(snap, events.SessionEvent{Kind: events.EventToolCallEnd, Data: data}); got.Matched || got.EventCount != 1 {
			t.Errorf("wildcard=%v: successful quiet result matched or changed count: %+v", wildcard, got)
		}
		data.Error = "test failure"
		if got := EvaluateEvent(snap, events.SessionEvent{Kind: events.EventToolCallEnd, Data: data}); !got.Matched || got.EventCount != 2 {
			t.Errorf("wildcard=%v: failed call did not match: %+v", wildcard, got)
		}
	}
}
