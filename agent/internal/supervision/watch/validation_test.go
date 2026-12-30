package watch

import (
	"errors"
	"strings"
	"testing"
)

func requireInvalidRequest(t *testing.T, err error, fields ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("invalid watch request accepted")
	}
	code, detail, _ := strings.Cut(err.Error(), ":")
	if code != "invalid_request" {
		t.Fatalf("error code = %q, want invalid_request", code)
	}
	for _, field := range fields {
		if !strings.Contains(detail, field) {
			t.Errorf("missing %q in %v", field, err)
		}
	}
}

// validateWatchSendDeliveryTarget rejects the non-delegate delivery targets
// before any store read: a missing delegate handle is a target_not_found, and
// the other rejections are not.
func TestS1Cov_validateWatchSendDeliveryTarget_EarlyArms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		target       string
		wantErr      bool
		wantNotFound bool
	}{
		{"empty", "", true, false},
		{"caller_alias", Caller, false, false},
		{"watched_alias", Watched, true, false},
		{"main", "main", true, true},
		{"star", "*", true, true},
		{"job_handle", "job_abc", true, false},
		{"non_delegate_token", "something", true, true},
		{"unknown_delegate", "dlg_ghost", true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWatchSendDeliveryTarget(tc.target)
			if (err != nil) != tc.wantErr {
				t.Fatalf("target %q: err = %v, want error %v", tc.target, err, tc.wantErr)
			}
			if errors.Is(err, ErrTargetNotFound) != tc.wantNotFound {
				t.Fatalf("target %q: not-found = %v, want %v", tc.target, !tc.wantNotFound, tc.wantNotFound)
			}
		})
	}
}

func TestWatchArgsIsOutputMatchOnly(t *testing.T) {
	t.Parallel()
	t.Run("output_match only", func(t *testing.T) {
		if !watchArgsIsOutputMatchOnly(Request{OutputMatch: "ERROR"}) {
			t.Fatalf("expected true for output_match only")
		}
	})
	t.Run("with events", func(t *testing.T) {
		if watchArgsIsOutputMatchOnly(Request{OutputMatch: "ERROR", Events: []string{"job.notification"}}) {
			t.Fatalf("expected false with events")
		}
	})
	t.Run("with every", func(t *testing.T) {
		if watchArgsIsOutputMatchOnly(Request{OutputMatch: "ERROR", Every: 3}) {
			t.Fatalf("expected false with every")
		}
	})
	t.Run("with progress", func(t *testing.T) {
		if watchArgsIsOutputMatchOnly(Request{OutputMatch: "ERROR", ProgressIntervalMS: 1000}) {
			t.Fatalf("expected false with progress")
		}
	})
	t.Run("no output_match", func(t *testing.T) {
		if watchArgsIsOutputMatchOnly(Request{}) {
			t.Fatalf("expected false for no output_match")
		}
	})
}

func TestWatchArgsIsProgressOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args Request
		want bool
	}{
		{name: "progress only", args: Request{ProgressIntervalMS: 1000}, want: true},
		{name: "progress with note", args: Request{ProgressIntervalMS: 1000, Note: "check"}, want: true},
		{name: "with output_match", args: Request{ProgressIntervalMS: 1000, OutputMatch: "ready"}, want: false},
		{name: "with events", args: Request{ProgressIntervalMS: 1000, Events: []string{"job.notification"}}, want: false},
		{name: "with every", args: Request{ProgressIntervalMS: 1000, Every: 2}, want: false},
		{name: "with event_filter", args: Request{ProgressIntervalMS: 1000, EventFilter: &EventFilter{ToolName: "read_file"}}, want: false},
		{name: "with after_seconds", args: Request{ProgressIntervalMS: 1000, AfterSeconds: 60}, want: false},
		{name: "with repeat_seconds", args: Request{ProgressIntervalMS: 1000, RepeatSeconds: 60}, want: false},
		{name: "zero progress", args: Request{}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := watchArgsIsProgressOnly(tc.args); got != tc.want {
				t.Fatalf("watchArgsIsProgressOnly(%+v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestValidateWatchEventArgs(t *testing.T) {
	t.Parallel()
	t.Run("valid wildcard", func(t *testing.T) {
		if err := ValidateEvents(Request{Events: []string{"*"}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("assistant.message rejected", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"assistant.message"}})
		requireInvalidRequest(t, err, "assistant.message")
	})
	t.Run("unknown event", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"unknown.event"}})
		requireInvalidRequest(t, err, "unknown.event")
	})
	t.Run("every with zero events", func(t *testing.T) {
		err := ValidateEvents(Request{Every: 3})
		requireInvalidRequest(t, err, "every", "events")
	})
	t.Run("every with multiple events", func(t *testing.T) {
		err := ValidateEvents(Request{Every: 3, Events: []string{"job.notification", "communicate"}})
		requireInvalidRequest(t, err, "every", "events")
	})
	t.Run("every with wildcard", func(t *testing.T) {
		err := ValidateEvents(Request{Every: 3, Events: []string{"*"}})
		requireInvalidRequest(t, err, "every", `"*"`)
	})
	t.Run("event_filter without events", func(t *testing.T) {
		err := ValidateEvents(Request{EventFilter: &EventFilter{}})
		requireInvalidRequest(t, err, "event_filter", "events", "assistant.tool")
	})
	t.Run("event_filter with wrong event", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"job.notification"}, EventFilter: &EventFilter{}})
		if err == nil {
			t.Fatalf("expected error for event_filter with non-assistant.tool event")
		}
	})
	t.Run("event_filter with communicate", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"communicate"}, EventFilter: &EventFilter{}})
		requireInvalidRequest(t, err, "event_filter", `source="parent"`, `["communicate"]`)
	})
	t.Run("event_filter invalid status", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{Status: "invalid"}})
		requireInvalidRequest(t, err, "event_filter.status", `"ok"`, `"error"`)
	})
	t.Run("event_filter valid status ok", func(t *testing.T) {
		if err := ValidateEvents(Request{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{Status: "ok"}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("event_filter valid status error", func(t *testing.T) {
		if err := ValidateEvents(Request{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{Status: "error"}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("event_filter empty status", func(t *testing.T) {
		if err := ValidateEvents(Request{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestValidateWatchTriggerShape(t *testing.T) {
	t.Parallel()
	t.Run("progress with session events", func(t *testing.T) {
		err := ValidateTrigger(Request{ProgressIntervalMS: 1000, Events: []string{"job.notification"}, Target: Caller})
		requireInvalidRequest(t, err, "events", "progress_interval_ms")
	})
	t.Run("progress with job target ok", func(t *testing.T) {
		if err := ValidateTrigger(Request{ProgressIntervalMS: 1000, Events: []string{"job.notification"}, Target: "job_123"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("no progress no error", func(t *testing.T) {
		if err := ValidateTrigger(Request{}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestCovWatchArgsHasCondition(t *testing.T) {
	t.Parallel()
	// No condition → false.
	if HasCondition(Request{}) {
		t.Fatal("empty args should not have condition")
	}

	// OutputMatch → true.
	if !HasCondition(Request{OutputMatch: "READY"}) {
		t.Fatal("output_match should be a condition")
	}

	// ProgressIntervalMS → true.
	if !HasCondition(Request{ProgressIntervalMS: 1000}) {
		t.Fatal("progress_interval_ms should be a condition")
	}

	// Events → true.
	if !HasCondition(Request{Events: []string{"assistant.tool"}}) {
		t.Fatal("events should be a condition")
	}

	// Receiver session target → true (target must be a session target).
	if !HasCondition(Request{ReceiverSessionID: "sess1", Target: "caller"}) {
		t.Fatal("receiver session target should be a condition")
	}
}

func TestCovNormalizeWatchArgs(t *testing.T) {
	t.Parallel()
	// Negative progress → error.
	err := Normalize(&Request{ProgressIntervalMS: -1})
	requireInvalidRequest(t, err, "progress_interval_ms")

	// Below minimum → clamped.
	a := Request{ProgressIntervalMS: 100}
	if err := Normalize(&a); err != nil {
		t.Fatalf("below-minimum normalization: %v", err)
	}
	if a.ProgressIntervalMS != MinProgressIntervalMS {
		t.Fatalf("clamped to min = %d, want %d", a.ProgressIntervalMS, MinProgressIntervalMS)
	}

	// Above maximum → clamped.
	a = Request{ProgressIntervalMS: maxProgressIntervalMS + 100}
	if err := Normalize(&a); err != nil {
		t.Fatalf("above-maximum normalization: %v", err)
	}
	if a.ProgressIntervalMS != maxProgressIntervalMS {
		t.Fatalf("clamped to max = %d, want %d", a.ProgressIntervalMS, maxProgressIntervalMS)
	}

	// Every:1 → 0.
	a = Request{Every: 1}
	if err := Normalize(&a); err != nil {
		t.Fatalf("every normalization: %v", err)
	}
	if a.Every != 0 {
		t.Fatalf("Every:1 should normalize to 0, got %d", a.Every)
	}

	// EventFilter with whitespace → trimmed and lowercased, empty → nil.
	a = Request{EventFilter: &EventFilter{ToolName: "  read_file  ", Status: "  OK  "}}
	if err := Normalize(&a); err != nil {
		t.Fatalf("filter normalization: %v", err)
	}
	if a.EventFilter.ToolName != "read_file" || a.EventFilter.Status != "ok" {
		t.Fatalf("filter not trimmed: %+v", a.EventFilter)
	}

	// EventFilter both empty after trim → nil.
	a = Request{EventFilter: &EventFilter{ToolName: "  ", Status: ""}}
	if err := Normalize(&a); err != nil {
		t.Fatalf("empty-filter normalization: %v", err)
	}
	if a.EventFilter != nil {
		t.Fatalf("empty filter should be nil: %+v", a.EventFilter)
	}

	// Nil EventFilter → stays nil.
	a = Request{}
	if err := Normalize(&a); err != nil {
		t.Fatalf("empty normalization: %v", err)
	}
	if a.EventFilter != nil {
		t.Fatal("nil filter should stay nil")
	}
}

func TestCovCloneWatchSendArgs(t *testing.T) {
	t.Parallel()
	// Nil → nil.
	if got := CloneSend(nil); got != nil {
		t.Fatal("nil should return nil")
	}

	orig := &Send{To: "caller"}
	clone := CloneSend(orig)
	if clone.To != "caller" {
		t.Fatalf("clone = %+v", clone)
	}
	clone.To = "modified"
	if orig.To == "modified" {
		t.Fatal("clone should be independent")
	}
}
