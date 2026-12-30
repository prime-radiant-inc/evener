package agent

// Tests for steering provenance (issue #24): steering that originates from the
// human user (the steer button, or queued user input drained as steering) is
// marked Source="user" on the SteeringInjectedData event and persisted on the
// transcript turn, so UIs can render it as user speech rather than as a
// system-looking steering divider. Daemon/system nudges keep an empty Source.

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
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

// Every kind in the enum must be produced by at least one non-test call site.
// This is the net that catches a kind going stale — the failure mode the
// deleted read-only classifier rule showed, where the UI kept a rule for a
// message the daemon had stopped sending and nothing noticed.
func TestEverySteeringKindHasAProducer(t *testing.T) {
	t.Parallel()
	files := agentSourceFiles(t)
	for _, kind := range events.AllSteeringKinds {
		constName := steeringKindConstName(kind)
		references := 0
		for _, file := range files {
			references += steeringKindReferenceCount(file, constName)
		}
		if references == 0 {
			t.Errorf("kind %q (events.%s) has no producer in agent/*.go", kind, constName)
		}
	}
}

func TestSteeringKindProducerReferencesRequireEventsSelector(t *testing.T) {
	t.Parallel()
	file, err := parser.ParseFile(token.NewFileSet(), "producer.go", []byte(`package agent

// events.SteeringKindTasksDone
var text = "SteeringKindTasksDone"
var bare = SteeringKindTasksDone
var _ = other.SteeringKindTasksDone
var _ = events.SteeringKindTasksDone
`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := steeringKindReferenceCount(file, "SteeringKindTasksDone"); got != 1 {
		t.Fatalf("steering kind reference count = %d, want 1", got)
	}
}

// steeringKindReferenceCount counts events.SteeringKind* selector references in
// parsed Go source; comments, string literals, and unrelated identifiers do not
// count as producer references.
func steeringKindReferenceCount(file *ast.File, constName string) (count int) {
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != constName {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if ok && pkg.Name == "events" {
			count++
		}
		return true
	})
	return count
}

// steeringKindConstName maps "tasks-done" to "SteeringKindTasksDone".
func steeringKindConstName(kind string) string {
	var out strings.Builder
	out.WriteString("SteeringKind")
	for part := range strings.SplitSeq(kind, "-") {
		if part == "" {
			continue
		}
		out.WriteString(strings.ToUpper(part[:1]))
		out.WriteString(part[1:])
	}
	return out.String()
}

// TestNoProducerPassesEmptySourceAndEmptyKindToTrySteerEnqueue is the
// producer-side counterpart to TestEverySteeringKindHasAProducer: that test
// catches a kind that stops being produced anywhere; this one catches a call
// site that never carried one in the first place. trySteerWithImagesAndProvenance
// (the provenance-carrying steer path) once hardcoded BOTH source and kind to
// "" on the way to trySteerEnqueue, so every steer that carried causal
// provenance rendered as a bare, unlabelled divider -- forever, not just on
// old transcripts, because nothing checked producer -> kind the way this does.
//
// An empty SOURCE alone is legitimate (steerKind's daemon-authored callers
// have no source and a real kind; see steeringKindConstName's sibling test
// above), so this only flags a call that carries NEITHER: no source AND no
// kind, the shape that renders unlabelled with no way to tell live or on
// reload.
func TestNoProducerPassesEmptySourceAndEmptyKindToTrySteerEnqueue(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(".", name)
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "trySteerEnqueue" || len(call.Args) != 5 {
				return true
			}
			source, kind := call.Args[3], call.Args[4]
			if isEmptyStringLiteral(source) && isEmptyStringLiteral(kind) {
				t.Errorf("%s: trySteerEnqueue call passes literal \"\" for both source and kind; this steer renders unlabelled with no way to tell live or on reload", fset.Position(call.Pos()))
			}
			return true
		})
	}
}

// isEmptyStringLiteral reports whether e is the literal "" -- a static check,
// not a runtime one: a variable that happens to hold "" at runtime does not
// match, matching this test's target (a call site that never wired a kind
// through) rather than a value that could be non-empty depending on the
// caller.
func isEmptyStringLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING && lit.Value == `""`
}
