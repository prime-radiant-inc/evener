package agent

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// modelSelection owns the ordering and acceptance of model choices. These
// tests exercise the value directly for the decision points that race in a
// live session: out-of-order issue arrival, a boundary rejection that must not
// cancel an earlier valid choice, acceptance superseding older queued and
// validating choices, and the validating window's advertised and metadata
// outcomes.

func TestModelSelectionIssuedOrderAndAcceptance(t *testing.T) {
	t.Parallel()

	first := NewOpenAIProfile("gpt-5.2")
	second := NewOpenAIProfile("gpt-5.4")

	t.Run("newest queued choice wins by issue not arrival", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		a, b := m.issue(), m.issue()
		if a == 0 || b <= a {
			t.Fatalf("issued picks = %d, %d; want a nonzero issue followed by a newer one", a, b)
		}
		// The newer pick stores first; the older pick's slower preflight
		// finishes after it.
		m.enqueue(pendingModelSwitch{seq: b, profile: second})
		m.enqueue(pendingModelSwitch{seq: a, profile: first})
		if !m.hasAnyQueued() {
			t.Fatal("queued picks reported empty")
		}
		got, ok := m.newest()
		if !ok || got.seq != b || got.profile != second {
			t.Fatalf("newest queued pick = seq %d profile %v; want newest issue %d", got.seq, got.profile, b)
		}
		popped, ok := m.popNewest()
		if !ok || popped.seq != b {
			t.Fatalf("first pop = seq %d (ok=%t); want newest issue %d", popped.seq, ok, b)
		}
		popped, ok = m.popNewest()
		if !ok || popped.seq != a || popped.profile != first {
			t.Fatalf("second pop = seq %d profile %v (ok=%t); want older issue %d", popped.seq, popped.profile, ok, a)
		}
		if _, ok := m.popNewest(); ok {
			t.Fatal("pop returned an entry after the queue drained")
		}
		if m.hasAnyQueued() {
			t.Fatal("drained queue still reported queued picks")
		}
	})

	t.Run("rejected choice leaves earlier valid choice queued", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		a, b := m.issue(), m.issue()
		m.enqueue(pendingModelSwitch{seq: a, profile: first})
		m.enqueue(pendingModelSwitch{seq: b, profile: second})
		got, ok := m.takeForValidation()
		if !ok || got.seq != b {
			t.Fatalf("validating pick = seq %d (ok=%t); want newest issue %d", got.seq, ok, b)
		}
		// The boundary rejects the newer pick: its validation failure is not
		// an acceptance and must not advance the accepted issue.
		m.settleValidation(false, false)
		if m.superseded(a) || m.superseded(b) {
			t.Fatal("a rejected choice superseded an earlier issued choice")
		}
		if !m.newerThanAccepted(a) {
			t.Fatal("a rejected choice advanced the accepted issue")
		}
		got, ok = m.takeForValidation()
		if !ok || got.seq != a || got.profile != first {
			t.Fatalf("next validating pick = seq %d profile %v (ok=%t); want the earlier valid issue %d", got.seq, got.profile, ok, a)
		}
	})

	t.Run("newer accepted pick supersedes older queued and validating choices", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		a, b, c := m.issue(), m.issue(), m.issue()
		m.enqueue(pendingModelSwitch{seq: a, profile: first})
		m.enqueue(pendingModelSwitch{seq: b, profile: second})
		if got, ok := m.takeForValidation(); !ok || got.seq != b {
			t.Fatalf("validating pick = seq %d (ok=%t); want issue %d", got.seq, ok, b)
		}
		m.recordAccepted(c)
		if !m.superseded(a) || !m.superseded(b) {
			t.Fatal("a newer accepted pick did not supersede older choices")
		}
		if m.superseded(c) {
			t.Fatal("the accepted pick was reported superseded by itself")
		}
		if m.newerThanAccepted(c) {
			t.Fatal("the accepted issue was reported newer than itself")
		}
		if got := m.advertisedProfile(); got != nil {
			t.Fatalf("advertised profile = %v while every choice is superseded; want none", got)
		}
		m.settleValidation(true, false)
		if _, ok := m.takeForValidation(); ok {
			t.Fatal("a superseded queued pick survived the accepted newer issue")
		}
		// Recording an older issue again must not move the watermark back.
		m.recordAccepted(a)
		if !m.superseded(b) {
			t.Fatal("re-recording an older issue moved the accepted watermark back")
		}
		d := m.issue()
		if !m.newerThanAccepted(d) {
			t.Fatal("a pick issued after the accepted one was not eligible to queue")
		}
	})
}

func TestModelSelectionValidatingLifecycle(t *testing.T) {
	t.Parallel()

	first := NewOpenAIProfile("gpt-5.2")
	second := NewOpenAIProfile("gpt-5.4")

	t.Run("advertised choice prefers queued then validating", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		if got := m.advertisedProfile(); got != nil {
			t.Fatalf("empty selection advertised %v; want none", got)
		}
		a, b := m.issue(), m.issue()
		m.enqueue(pendingModelSwitch{seq: a, profile: first})
		if got := m.advertisedProfile(); got != first {
			t.Fatalf("advertised profile = %v with a queued pick; want %v", got, first)
		}
		if _, ok := m.takeForValidation(); !ok {
			t.Fatal("takeForValidation found no queued pick")
		}
		if got := m.advertisedProfile(); got != first {
			t.Fatalf("advertised profile = %v while the pick validates; want %v", got, first)
		}
		m.enqueue(pendingModelSwitch{seq: b, profile: second})
		if got := m.advertisedProfile(); got != second {
			t.Fatalf("advertised profile = %v with a newer queued pick; want %v", got, second)
		}
	})

	t.Run("close cut requeues uncommitted validating pick", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		a := m.issue()
		m.enqueue(pendingModelSwitch{seq: a, profile: first})
		if _, ok := m.takeForValidation(); !ok {
			t.Fatal("takeForValidation found no queued pick")
		}
		// A close cut the application short after it returned no error: the
		// pick was not committed, so it stays owed.
		m.settleValidation(true, true)
		if got, ok := m.newest(); !ok || got.seq != a || got.profile != first {
			t.Fatalf("requeued pick = seq %d profile %v (ok=%t); want issue %d", got.seq, got.profile, ok, a)
		}
		if got := m.advertisedProfile(); got != first {
			t.Fatalf("advertised profile after close-cut requeue = %v; want %v", got, first)
		}
		if _, ok := m.takeForValidation(); !ok {
			t.Fatal("requeued pick could not be taken for validation again")
		}
		m.settleValidation(true, false)
		if _, ok := m.newest(); ok {
			t.Fatal("a committed application left its pick queued")
		}
		if got := m.advertisedProfile(); got != nil {
			t.Fatalf("advertised profile after committed application = %v; want none", got)
		}
	})

	t.Run("rejected application does not requeue even while closing", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		a := m.issue()
		m.enqueue(pendingModelSwitch{seq: a, profile: first})
		if _, ok := m.takeForValidation(); !ok {
			t.Fatal("takeForValidation found no queued pick")
		}
		m.settleValidation(false, true)
		if _, ok := m.newest(); ok {
			t.Fatal("a rejected application requeued its pick")
		}
		if got := m.advertisedProfile(); got != nil {
			t.Fatalf("advertised profile after rejected application = %v; want none", got)
		}
	})
}

func TestModelSelectionSavedPickSkipsSupersededAndUnrepresentableChoices(t *testing.T) {
	t.Parallel()

	responses := NewOpenAIProfile("gpt-5.4")
	chat := newOpenAICompatProfile("glm", "glm-4.6", 0)
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	history := []schema.Turn{doc}
	if len(unrepresentableHistoryKinds(history, chat.Protocol())) == 0 {
		t.Fatal("precondition: a non-user document must be unrepresentable for the chat target")
	}
	if got := len(unrepresentableHistoryKinds(history, responses.Protocol())); got != 0 {
		t.Fatalf("precondition: the responses target must carry the document, got %d offending kinds", got)
	}

	t.Run("newest carryable choice wins", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		older, blocked := m.issue(), m.issue()
		m.enqueue(pendingModelSwitch{seq: older, profile: responses})
		m.enqueue(pendingModelSwitch{seq: blocked, profile: chat})
		got := m.savedPick(history)
		if got == nil || got.seq != older || got.profile != responses {
			t.Fatalf("saved pick = %+v; want the older carryable choice (seq %d)", got, older)
		}
	})

	t.Run("validating choice is included", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		older := m.issue()
		m.enqueue(pendingModelSwitch{seq: older, profile: responses})
		validating := m.issue()
		m.enqueue(pendingModelSwitch{seq: validating, profile: responses})
		if got, ok := m.takeForValidation(); !ok || got.seq != validating {
			t.Fatalf("validating pick = seq %d (ok=%t); want issue %d", got.seq, ok, validating)
		}
		got := m.savedPick(history)
		if got == nil || got.seq != validating || got.profile != responses {
			t.Fatalf("saved pick = %+v; want the validating choice (seq %d)", got, validating)
		}
	})

	t.Run("accepted issue excludes its own and older choices", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		older := m.issue()
		m.enqueue(pendingModelSwitch{seq: older, profile: responses})
		accepted := m.issue()
		m.enqueue(pendingModelSwitch{seq: accepted, profile: responses})
		m.recordAccepted(accepted)
		if got := m.savedPick(history); got != nil {
			t.Fatalf("saved pick = %+v; want none once the accepted issue owns the selection", got)
		}
	})

	t.Run("no carryable choice leaves metadata unchanged", func(t *testing.T) {
		t.Parallel()
		var m modelSelection
		blocked := m.issue()
		m.enqueue(pendingModelSwitch{seq: blocked, profile: chat})
		if got := m.savedPick(history); got != nil {
			t.Fatalf("saved pick = %+v; want none when no queued choice can carry the history", got)
		}
	})
}
