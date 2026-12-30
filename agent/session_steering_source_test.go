package agent

// Tests for steering provenance (issue #24): steering that originates from the
// human user (the steer button, or queued user input drained as steering) is
// marked Source="user" on the SteeringInjectedData event and persisted on the
// transcript turn, so UIs can render it as user speech rather than as a
// system-looking steering divider. Daemon/system nudges keep an empty Source.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestSteerFromUser_EmitsUserSourceAndPersists(t *testing.T) {
	t.Parallel()
	sess := newQueueSession(t, t.TempDir(), SessionConfig{})
	defer sess.Close()

	// One user-sent steering message (the steer button path) and one
	// daemon/system nudge, drained together at a turn boundary.
	sess.SteerFromUser("please focus on the tests")
	sess.Steer("<SYSTEM-REMINDER>system nudge</SYSTEM-REMINDER>")
	sess.injectDrainedSteering()

	sess.mu.Lock()
	turns := append([]schema.Turn{}, sess.history...)
	sess.mu.Unlock()
	if len(turns) != 2 {
		t.Fatalf("history turns = %d, want 2", len(turns))
	}
	for i, want := range []string{events.SteeringSourceUser, ""} {
		if turns[i].Kind != schema.TurnSteering {
			t.Fatalf("turn %d kind = %s, want STEERING", i, turns[i].Kind)
		}
		if turns[i].SteeringSource != want {
			t.Fatalf("turn %d SteeringSource = %q, want %q", i, turns[i].SteeringSource, want)
		}
	}

	// The source marker must survive transcript serialization (JSONL round
	// trip) so reload/hydration can render user steering as user speech.
	raw, err := json.Marshal(turns[0])
	if err != nil {
		t.Fatalf("marshal turn: %v", err)
	}
	var back schema.Turn
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal turn: %v", err)
	}
	if back.SteeringSource != events.SteeringSourceUser {
		t.Fatalf("round-tripped SteeringSource = %q, want %q", back.SteeringSource, events.SteeringSourceUser)
	}

	sess.Close()

	var sources []string
	var texts []string
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.SteeringInjectedData); ok {
			sources = append(sources, d.Source)
			texts = append(texts, d.Text)
		}
	}
	if len(sources) != 2 {
		t.Fatalf("steering events = %d, want 2 (%v)", len(sources), texts)
	}
	if sources[0] != events.SteeringSourceUser || !strings.Contains(texts[0], "focus on the tests") {
		t.Fatalf("user steering event = {source:%q text:%q}, want source %q", sources[0], texts[0], events.SteeringSourceUser)
	}
	if sources[1] != "" || !strings.Contains(texts[1], "system nudge") {
		t.Fatalf("system steering event = {source:%q text:%q}, want empty source", sources[1], texts[1])
	}
}

func TestSteerFromUserWithImages_EmitsUserSource(t *testing.T) {
	t.Parallel()
	sess := newQueueSession(t, t.TempDir(), SessionConfig{})
	defer sess.Close()

	sess.SteerFromUserWithImages("look at this", []ImageAttachment{{
		MediaType: "image/png",
		Data:      sessionPngSig,
		Name:      "shot.png",
	}})
	sess.injectDrainedSteering()
	sess.Close()

	found := false
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.SteeringInjectedData); ok {
			found = true
			if d.Source != events.SteeringSourceUser {
				t.Fatalf("Source = %q, want %q", d.Source, events.SteeringSourceUser)
			}
			if len(d.Images) != 1 {
				t.Fatalf("Images = %d, want 1", len(d.Images))
			}
		}
	}
	if !found {
		t.Fatal("expected a STEERING_INJECTED event")
	}
}

// TestDrainAsSteer_MarksUserSource covers the queued-user-input path: text the
// user typed into the queue, force-drained into the in-flight turn as
// steering, is still user speech.
func TestDrainAsSteer_MarksUserSource(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionProcessing}
	if err := s.DrainAsSteerWithInput(context.Background(), "human queued text", nil); err != nil {
		t.Fatalf("DrainAsSteerWithInput: %v", err)
	}
	got := s.drainSteeringForTurn()
	if len(got) != 1 {
		t.Fatalf("drained = %d, want 1", len(got))
	}
	if got[0].Source != events.SteeringSourceUser {
		t.Fatalf("drained steering Source = %q, want %q", got[0].Source, events.SteeringSourceUser)
	}
}

// TestSystemSteeringPaths_KeepEmptySource pins the other queue entry points
// (internal Steer callers: task reminders, hook context, job notifications, …)
// to the empty system source so they keep the steering-divider rendering.
func TestSystemSteeringPaths_KeepEmptySource(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.Steer("system nudge")
	s.steerWithProvenance("watch nudge", nil, "")
	got := s.drainSteeringForTurn()
	if len(got) != 2 {
		t.Fatalf("drained = %d, want 2", len(got))
	}
	for i, msg := range got {
		if msg.Source != "" {
			t.Fatalf("entry %d Source = %q, want empty", i, msg.Source)
		}
	}
}

// Steering from every entry point lands in the queue, hook context is wrapped
// as a system reminder, empty hook text is dropped, and draining empties the
// pending state.
func TestSteeringEntryPointsQueueAndDrain(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.hasPendingSteering() {
		t.Fatal("new session unexpectedly has pending steering")
	}
	s.Steer("plain")
	s.steerWithProvenance("provenance", queueWatchProvenance(), "")
	if !s.trySteerWithProvenanceAndNotify("notify", queueWatchProvenance(), "") {
		t.Fatal("open session rejected steering with notify")
	}
	s.deliverHookContext("")
	s.deliverHookContext("hook context")
	s.deliverHookUserMessage("")
	s.deliverHookUserMessage("hook warning")
	entries := s.drainSteering()
	if len(entries) != 4 {
		t.Fatalf("steering entries = %d, want 4 (plain, provenance, notify, hook context or message)", len(entries))
	}
	if got := wrapHookContext("hook context"); got == "hook context" || !strings.Contains(got, "hook context") {
		t.Fatalf("wrapped hook context = %q, want the text inside a wrapper", got)
	}
	if msg := (&Session{}).steeringMessageToLLM(entries[0]); msg.Role != llm.RoleUser {
		t.Fatalf("text steering role = %q, want user", msg.Role)
	}
	if s.hasPendingSteering() {
		t.Fatal("drained steering remains pending")
	}
}

// TestSteeringInjectedDataFromMessage covers steeringInjectedDataFromMessage.
func TestSteeringInjectedDataFromMessage(t *testing.T) {
	t.Parallel()
	msg := steeringMessage{
		Text:             "steer message",
		ClientMutationID: "mut_1",
		StableTurnID:     "turn_1",
		Source:           "user",
		Kind:             "agent_message",
	}
	data := steeringInjectedDataFromMessage(msg)
	if data.Text != "steer message" || data.ClientMutationID != "mut_1" ||
		data.StableTurnID != "turn_1" || data.Source != "user" || data.Kind != "agent_message" {
		t.Fatalf("data = %+v", data)
	}
	// With images.
	msg.Images = []ImageAttachment{{
		MediaType: "image/png",
		Data:      []byte("img"),
		Name:      "test.png",
	}}
	data = steeringInjectedDataFromMessage(msg)
	if len(data.Images) != 1 || data.Images[0].MediaType != "image/png" {
		t.Fatalf("images = %+v", data.Images)
	}
}

// Tests for steering Kind (system steering voice): the daemon names what it
// injected (events.SteeringKind*) at the queue-enqueue call site, and that
// name must travel through the steering queue, the emitted
// SteeringInjectedData event, and the persisted transcript turn so a reader
// gets a labeled steer instead of one guessed from the message's prose.

func TestSteerKindReachesTheInjectedEvent(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.steerKind("nudge", events.SteeringKindCompactNudge)
	msgs := s.drainSteeringForTurn()
	if len(msgs) != 1 {
		t.Fatalf("queued %d messages, want 1", len(msgs))
	}
	if msgs[0].Kind != events.SteeringKindCompactNudge {
		t.Errorf("queued Kind = %q, want %q", msgs[0].Kind, events.SteeringKindCompactNudge)
	}
	got := steeringInjectedDataFromMessage(msgs[0])
	if got.Kind != events.SteeringKindCompactNudge {
		t.Errorf("event Kind = %q, want %q", got.Kind, events.SteeringKindCompactNudge)
	}
}

func TestSteerLeavesKindEmpty(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.Steer("no kind here")
	msgs := s.drainSteeringForTurn()
	if len(msgs) != 1 {
		t.Fatalf("queued %d messages, want 1", len(msgs))
	}
	if msgs[0].Kind != "" {
		t.Errorf("queued Kind = %q, want empty", msgs[0].Kind)
	}
}

func TestConsumeSteeringMessagePersistsKindOnTheTurn(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.consumeSteeringMessage(steeringMessage{Text: "x", Kind: events.SteeringKindLoopDetected})
	last := s.history[len(s.history)-1]
	if last.SteeringKind != events.SteeringKindLoopDetected {
		t.Errorf("turn SteeringKind = %q, want %q", last.SteeringKind, events.SteeringKindLoopDetected)
	}
}
