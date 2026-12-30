package watch

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeWatchSource(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		_, err := NormalizeSource("")
		requireInvalidRequest(t, err, "source")
	})
	t.Run("whitespace only", func(t *testing.T) {
		_, err := NormalizeSource("   ")
		if err == nil {
			t.Fatalf("expected error for whitespace-only source")
		}
	})
	t.Run("self", func(t *testing.T) {
		src, err := NormalizeSource("self")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != SelfSession {
			t.Fatalf("Kind = %v", src.Kind)
		}
		if src.Public != "self" {
			t.Fatalf("Public = %q", src.Public)
		}
	})
	t.Run("parent", func(t *testing.T) {
		src, err := NormalizeSource("parent")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != ParentSession {
			t.Fatalf("Kind = %v", src.Kind)
		}
	})
	t.Run("job id", func(t *testing.T) {
		src, err := NormalizeSource("job_abc123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != ConcreteJob {
			t.Fatalf("Kind = %v", src.Kind)
		}
		if src.Public != "job_abc123" {
			t.Fatalf("Public = %q", src.Public)
		}
	})
	t.Run("job id with job: prefix", func(t *testing.T) {
		src, err := NormalizeSource("job:job_abc123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != ConcreteJob {
			t.Fatalf("Kind = %v", src.Kind)
		}
		if src.Public != "job_abc123" {
			t.Fatalf("Public = %q, want job_abc123 (prefix stripped)", src.Public)
		}
	})
	t.Run("delegate id", func(t *testing.T) {
		src, err := NormalizeSource("dlg_abc123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != Delegate {
			t.Fatalf("Kind = %v", src.Kind)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		_, err := NormalizeSource("unknown_source")
		if err == nil || !strings.Contains(err.Error(), "source_not_watchable") {
			t.Fatalf("expected source_not_watchable error, got %v", err)
		}
	})
}

func TestWatchPublicSource(t *testing.T) {
	t.Parallel()
	t.Run("non-empty source", func(t *testing.T) {
		if got := PublicSource("self", "job_123"); got != "self" {
			t.Fatalf("expected 'self', got %q", got)
		}
	})
	t.Run("empty source with caller target", func(t *testing.T) {
		if got := PublicSource("", Caller); got != "self" {
			t.Fatalf("expected 'self', got %q", got)
		}
	})
	t.Run("empty source with job target", func(t *testing.T) {
		if got := PublicSource("", "job_123"); got != "job_123" {
			t.Fatalf("expected 'job_123', got %q", got)
		}
	})
}

func TestIsWatchSessionTarget(t *testing.T) {
	t.Parallel()
	if !IsSessionTarget(Caller) {
		t.Fatalf("expected true for caller alias")
	}
	if !IsSessionTarget("*") {
		t.Fatalf("expected true for '*'")
	}
	if IsSessionTarget("job_123") {
		t.Fatalf("expected false for job target")
	}
	if IsSessionTarget("dlg_123") {
		t.Fatalf("expected false for delegate target")
	}
	if IsSessionTarget("") {
		t.Fatalf("expected false for empty target")
	}
}

func TestWatchTargetNotFoundError(t *testing.T) {
	t.Parallel()
	err := TargetNotFoundError("job_123")
	if !errors.Is(err, ErrTargetNotFound) {
		t.Fatalf("expected ErrTargetNotFound, got %v", err)
	}
	if !strings.Contains(err.Error(), "job_123") {
		t.Fatalf("expected target in error: %v", err)
	}
}

func TestWatchTargetTerminalError(t *testing.T) {
	t.Parallel()
	err := TargetTerminalError("job_456", "completed")
	if !strings.Contains(err.Error(), "job_456") {
		t.Fatalf("expected target in error: %v", err)
	}
	if !strings.Contains(err.Error(), "completed") {
		t.Fatalf("expected status in error: %v", err)
	}
	if !strings.Contains(err.Error(), "target_terminal") {
		t.Fatalf("expected 'target_terminal' in error: %v", err)
	}
}

func TestStableWatchSourceID(t *testing.T) {
	t.Parallel()
	t.Run("explicit delegate ID", func(t *testing.T) {
		if id := StableSourceID(Request{SourceDelegateID: "dlg_1"}); id != "dlg_1" {
			t.Fatalf("expected 'dlg_1', got %q", id)
		}
	})
	t.Run("source is delegate", func(t *testing.T) {
		if id := StableSourceID(Request{Source: "dlg_abc"}); id != "dlg_abc" {
			t.Fatalf("expected 'dlg_abc', got %q", id)
		}
	})
	t.Run("source is job", func(t *testing.T) {
		if id := StableSourceID(Request{Source: "job_123"}); id != "" {
			t.Fatalf("expected empty for job source, got %q", id)
		}
	})
	t.Run("empty", func(t *testing.T) {
		if id := StableSourceID(Request{}); id != "" {
			t.Fatalf("expected empty for empty args, got %q", id)
		}
	})
}

func TestStableWatchSourceSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("no stable source", func(t *testing.T) {
		if snap := stableWatchSourceSnapshot(Request{}); snap != "" {
			t.Fatalf("expected empty for no stable source, got %q", snap)
		}
	})
	t.Run("with delegate source", func(t *testing.T) {
		if snap := stableWatchSourceSnapshot(Request{Source: "dlg_abc"}); snap != "dlg_abc" {
			t.Fatalf("expected 'dlg_abc', got %q", snap)
		}
	})
	t.Run("with stable receiver", func(t *testing.T) {
		if snap := stableWatchSourceSnapshot(Request{Source: "self", StableReceiver: true}); snap != "self" {
			t.Fatalf("expected 'self', got %q", snap)
		}
	})
}

func TestApplyStableReceiverWatchSend(t *testing.T) {
	t.Parallel()
	t.Run("nil args", func(t *testing.T) {
		ApplyStableReceiverSend(nil) // should be a no-op
	})
	t.Run("existing send", func(t *testing.T) {
		a := &Request{Send: &Send{To: "dlg_1"}}
		ApplyStableReceiverSend(a)
		if a.Send.To != "dlg_1" {
			t.Fatalf("expected existing send to be preserved")
		}
	})
	t.Run("stable receiver creates send", func(t *testing.T) {
		a := &Request{StableReceiver: true}
		ApplyStableReceiverSend(a)
		if a.Send == nil {
			t.Fatalf("expected send to be created")
		}
		if a.Send.To != StableReceiverTarget {
			t.Fatalf("expected To=%q, got %q", StableReceiverTarget, a.Send.To)
		}
		if !a.ReceiverSendInternal {
			t.Fatalf("expected ReceiverSendInternal=true")
		}
	})
	t.Run("non-stable no send", func(t *testing.T) {
		a := &Request{}
		ApplyStableReceiverSend(a)
		if a.Send != nil {
			t.Fatalf("expected nil send for non-stable receiver")
		}
	})
}

func TestErrWatchTargetNotFound(t *testing.T) {
	t.Parallel()
	if ErrTargetNotFound == nil {
		t.Fatalf("expected non-nil sentinel")
	}
	if ErrTargetNotFound.Error() != "target_not_found" {
		t.Fatalf("error = %q", ErrTargetNotFound.Error())
	}
}

// The config hash is the watch's identity: spellings of one request hash
// alike, and changing what is watched, what fires it, or who receives it changes
// the hash.
func TestNormalizedWatchConfigHashIdentity(t *testing.T) {
	base := func() Request {
		return Request{
			Target:             "job_config",
			OutputMatch:        "ready",
			Events:             []string{"assistant.tool", "communicate"},
			EventFilter:        &EventFilter{ToolName: "read_file", Status: "ok"},
			Send:               &Send{To: "dlg_config"},
			ReceiverSessionID:  "receiver",
			ReceiverDelegateID: "dlg_config",
		}
	}
	want := ConfigHash(base())

	same := base()
	same.Events = []string{"communicate", "assistant.tool"}
	same.ReceiverSessionID = " receiver "
	same.ReceiverDelegateID = " dlg_config "
	if got := ConfigHash(same); got != want {
		t.Fatalf("equivalent request hashed differently: %q vs %q", got, want)
	}

	for name, edit := range map[string]func(*Request){
		"receiver session":  func(a *Request) { a.ReceiverSessionID = "other" },
		"receiver delegate": func(a *Request) { a.ReceiverDelegateID = "dlg_other" },
		"events":            func(a *Request) { a.Events = []string{"communicate"} },
		"target":            func(a *Request) { a.Target = "job_other" },
		"output match":      func(a *Request) { a.OutputMatch = "done" },
		"every":             func(a *Request) { a.Every = 3 },
		"filter tool":       func(a *Request) { a.EventFilter.ToolName = "shell" },
		"filter status":     func(a *Request) { a.EventFilter.Status = "error" },
		"send target":       func(a *Request) { a.Send.To = "dlg_other" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := base()
			edit(&changed)
			if ConfigHash(changed) == want {
				t.Fatalf("changing %s left the hash unchanged", name)
			}
		})
	}
}

// TestNormalizedWatchConfigHash_TimerModeAndNoteAreIdentity pins what a timer's
// configured identity is. A one-shot and a repeating timer collapse to the same
// derived interval, and the note is what the fire says when it arrives, so a
// hash built from the derived interval alone calls three different watches the
// same watch.
func TestNormalizedWatchConfigHash_TimerModeAndNoteAreIdentity(t *testing.T) {
	t.Parallel()
	base := Request{Operation: "create", Source: "self", Target: "caller"}
	timer := func(mutate func(*Request)) Request {
		a := base
		mutate(&a)
		return a
	}
	hashes := map[string]string{}
	for _, tc := range []struct {
		name string
		args Request
	}{
		{"after_300", timer(func(a *Request) { a.AfterSeconds = 300 })},
		{"repeat_300", timer(func(a *Request) { a.RepeatSeconds = 300 })},
		{"repeat_300_note", timer(func(a *Request) { a.RepeatSeconds = 300; a.Note = "check the build" })},
		{"repeat_300_other_note", timer(func(a *Request) { a.RepeatSeconds = 300; a.Note = "check the deploy" })},
	} {
		hash := ConfigHash(tc.args)
		if previous, clash := hashes[hash]; clash {
			t.Errorf("%s hashes the same as %s (%s); timer mode and note are part of the identity", tc.name, previous, hash)
			continue
		}
		hashes[hash] = tc.name
	}
}
