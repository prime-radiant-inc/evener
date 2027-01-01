package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// This file replays the incident the provider-failure-feedback spec was written
// from, end to end against a scripted provider: a user input whose round grinds
// through failing attempts, the early stop, what settlement leaves behind, what
// an operator reading the transcript afterwards sees, and what the model is
// shown when the user types "continue". The unit-level tests around it each pin
// one component; these pin that the components add up to the spec's walkthrough.

// steppedContentClock returns a clock that advances by step on every read, so a
// scripted stream presents a content-event window measured in minutes while the
// test runs in milliseconds. An attempt with n content events reports a window
// of (n-1)*step, which is what the cap early-stop rule (≥60s) keys on. Guarded
// so the sequence stays monotonic no matter which goroutine reads it.
func steppedContentClock(step time.Duration) func() time.Time {
	var mu sync.Mutex
	at := time.Unix(0, 0).UTC()
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(step)
		return at
	}
}

// recoveringProvider scripts a provider that keeps failing a given way until
// the test declares it healed, after which it answers through the result tool.
// Recovery is keyed on the turn boundary rather than an attempt count on
// purpose: an early-stop rule that failed to trip then shows up as a group
// grinding through its whole retry budget, instead of being masked by an
// attempt that happens to succeed.
type recoveringProvider struct {
	// fail scripts the failing attempt; attempt is 1-based within the session.
	fail   func(attempt int) func(*llm.ChanStream)
	answer string

	mu       sync.Mutex
	attempts int
	healed   bool
}

func (p *recoveringProvider) stream(st *llm.ChanStream) {
	p.mu.Lock()
	healed := p.healed
	p.attempts++
	attempt := p.attempts
	p.mu.Unlock()
	if healed {
		streamCommunicate(p.answer)(st)
		return
	}
	p.fail(attempt)(st)
}

func (p *recoveringProvider) heal() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.healed = true
}

// streamCommunicate scripts a healthy round: the model answers through the
// result tool, which is what ends a turn cleanly.
func streamCommunicate(message string) func(*llm.ChanStream) {
	return func(st *llm.ChanStream) {
		call := communicateCall("c1", message)
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: call.ID, Name: call.Name, Type: "function"}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: call.ID, Arguments: call.Arguments}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}
}

// streamLongThenFail scripts a cap-shaped attempt: several content events, then
// a mid-stream death. Each delta advances the injected content clock, so the
// attempt reports the long content window the cap rule looks for.
func streamLongThenFail(chunk string, deltas int, err error) func(*llm.ChanStream) {
	return func(st *llm.ChanStream) {
		st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
		for range deltas {
			st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: chunk})
		}
		st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: err})
	}
}

func midStreamDeath() error {
	return llm.NewStreamError("openai", "stream ended without completion", nil)
}

// transcriptOutline renders the session's transcript the way
// `evener-doctor transcript --format outline` does — through the doctor package
// itself, so what these tests assert is what an operator actually reads.
func transcriptOutline(t *testing.T, s *Session) string {
	t.Helper()
	res, err := doctor.Transcript(t.Context(), s.stateDir, s.ID(), doctor.TranscriptOpts{Format: "outline"})
	if err != nil {
		t.Fatalf("doctor.Transcript: %v", err)
	}
	return doctor.RenderTranscript(res, "outline")
}

// modelVisibleText is every message the request carried, joined — what the
// model was actually shown for this turn.
func modelVisibleText(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Text())
		b.WriteString("\n")
	}
	return b.String()
}

// lastRequest is the request the most recent stream attempt sent.
func lastRequest(t *testing.T, a *scriptedStreamAdapter) llm.Request {
	t.Helper()
	reqs := a.Requests()
	if len(reqs) == 0 {
		t.Fatal("adapter recorded no requests")
	}
	return reqs[len(reqs)-1]
}

func unhealthyVerdict(t *testing.T, err error) *llm.ProviderUnhealthyError {
	t.Helper()
	var unhealthy *llm.ProviderUnhealthyError
	if !errors.As(err, &unhealthy) {
		t.Fatalf("ProcessInput error = %v (%T), want *llm.ProviderUnhealthyError", err, err)
	}
	return unhealthy
}

// assertOrdered checks that each fragment appears in text after the previous
// one, so an outline assertion pins order and not just presence.
func assertOrdered(t *testing.T, label, text string, fragments ...string) {
	t.Helper()
	at := 0
	for _, fragment := range fragments {
		i := strings.Index(text[at:], fragment)
		if i < 0 {
			t.Fatalf("%s = \n%s\nwant %q after position %d", label, text, fragment, at)
		}
		at += i + len(fragment)
	}
}

// steeringAsOtherShape recomposes a round's steering as if every failure in
// the group it describes had reported the given phase and content window,
// keeping the round's salvage and terminal error. A persisted steering equal
// to it describes a shape the round never produced.
func steeringAsOtherShape(rec *model.Round, terminalErr error, salvagedBytes int, phase llm.AttemptPhase, window time.Duration) string {
	described := *rec.SteeringGroup()
	described.Attempts = slices.Clone(described.Attempts)
	for i := range described.Attempts {
		if described.Attempts[i].Err != nil {
			described.Attempts[i].Phase = phase
			described.Attempts[i].ContentWindow = window
		}
	}
	other := &model.Round{}
	other.Append(described)
	return model.ComposeFailureSteering(other, terminalErr, salvagedBytes, "communicate")
}

// TestProviderFailureE2E_StallStreakSteersTheResumedTurn is the incident's first
// failing turn: every attempt opens a stream, reasons briefly, and dies with
// nothing salvageable. The streak rule stops the group at four attempts rather
// than burning the eleven-attempt budget, the round settles steering only, and
// the turn the user's "continue" runs carries that steering into the model's
// history.
func TestProviderFailureE2E_StallStreakSteersTheResumedTurn(t *testing.T) {
	t.Parallel()
	p := &recoveringProvider{
		answer: "here is the plan, in pieces",
		fail: func(int) func(*llm.ChanStream) {
			return streamReasoningThenFail(midStreamDeath())
		},
	}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script:   map[string]func(*llm.ChanStream){"primary": p.stream},
	}
	sess := settlementSession(t, a)
	drainSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := sess.ProcessInput(ctx, "write the plan", nil)

	verdict := unhealthyVerdict(t, err)
	if verdict.Shape != "stall" || verdict.Attempts != modelRetryFailFastAfter {
		t.Errorf("verdict = shape %q after %d attempts, want shape \"stall\" after %d",
			verdict.Shape, verdict.Attempts, modelRetryFailFastAfter)
	}
	// The budget allows eleven attempts; the streak rule is what stopped this.
	if got := a.Models(); len(got) != modelRetryFailFastAfter {
		t.Errorf("streamed %d attempts (%v), want %d: the streak rule must stop the group early",
			len(got), got, modelRetryFailFastAfter)
	}

	want := []schema.TurnKind{schema.TurnSteering, schema.TurnFailure}
	hist := sessionHistory(sess)
	assertKinds(t, "history", settledKinds(hist), want)
	assertKinds(t, "transcript", settledKinds(transcriptTurns(t, sess.TranscriptPath())), want)

	// The steering describes the evidence the round recorded. Nothing was
	// salvaged, so the persisted text is the composition of that evidence with
	// no salvage — and neither the silent-stall nor the transport-cap wording,
	// each of which would describe attempts this round never made: every
	// recorded failure opened its stream and died within a sub-cap window.
	rec := sess.roundSalvageRecorder()
	if partial, from := rec.BestSalvage(); partial != nil || from != nil {
		t.Errorf("round salvaged %+v from %q, want nothing: reasoning alone is never salvage", partial, from.Model)
	}
	steeringText := hist[len(hist)-2].Message.Text()
	if got := model.ComposeFailureSteering(rec, verdict, 0, sess.resultToolName()); got != steeringText {
		t.Errorf("persisted steering = %q, want the composition of the round's recorded evidence: %q", steeringText, got)
	}
	for _, other := range []string{
		steeringAsOtherShape(rec, verdict, 0, llm.PhaseSilentStall, 0),
		steeringAsOtherShape(rec, verdict, 0, llm.PhaseConsume, 90*time.Second),
	} {
		if steeringText == other {
			t.Errorf("persisted steering describes a shape this round did not produce: %q", steeringText)
		}
	}

	// What an operator reading the incident sees: a steering turn explaining the
	// failure and the failure marker, with no assistant turn — this group
	// produced nothing to salvage, so claiming otherwise would be a lie.
	outline := transcriptOutline(t, sess)
	assertOrdered(t, "outline", outline, "USER_INPUT", "STEERING", steeringText, "TURN_FAILURE")
	if strings.Contains(outline, "] ASSISTANT") {
		t.Errorf("outline = \n%s\nwant no ASSISTANT turn: the stall group salvaged nothing", outline)
	}

	// The user types "continue". The steering must reach the model, or the round
	// that failed is invisible to it and it starts over blind.
	p.heal()
	out, err := sess.ProcessInput(ctx, "continue", nil)
	if err != nil {
		t.Fatalf("resumed turn: %v, want it to succeed", err)
	}
	if out != "here is the plan, in pieces" {
		t.Errorf("resumed turn output = %q, want the provider's answer", out)
	}
	if got := len(a.Models()); got != modelRetryFailFastAfter+1 {
		t.Errorf("streamed %d attempts total, want %d: the resumed turn must take one healthy attempt",
			got, modelRetryFailFastAfter+1)
	}
	if sent := modelVisibleText(lastRequest(t, a)); !strings.Contains(sent, steeringText) {
		t.Errorf("resumed turn sent %d bytes of history without the failure steering; the model cannot see why its last turn produced nothing", len(sent))
	}
}

// TestProviderFailureE2E_CapShapePersistsDraftForTheResumedTurn is the
// incident's second failing turn: two attempts stream minutes of plan text and
// are cut mid-flight. Cap detection stops the group after the second instead of
// grinding the budget, settlement persists the larger partial as the model's
// own draft plus cap-shape steering, and the resumed turn shows the model both.
//
// The content clock is injected (settlementSessionWithContentClock): the cap
// rule keys on a ≥60s content-event window, which is the one thing about this
// shape a test cannot reproduce in real time. Everything else — the retry loop,
// the early stop, salvage selection, persistence, the resumed history — is the
// production path.
func TestProviderFailureE2E_CapShapePersistsDraftForTheResumedTurn(t *testing.T) {
	t.Parallel()
	const contentStep = 45 * time.Second
	const deltasPerAttempt = 3 // window = 2 * contentStep = 90s, over the cap bound
	draft := strings.Repeat("plan step. ", 400)
	trickle := strings.Repeat("plan step. ", 40)
	p := &recoveringProvider{
		answer: "splitting the plan into smaller writes",
		fail: func(attempt int) func(*llm.ChanStream) {
			// Every failing attempt is cap-shaped; only the first carries the big
			// draft, so keeping the LATEST partial rather than the LARGEST would
			// be visible in what settlement persists.
			chunk := trickle
			if attempt == 1 {
				chunk = draft
			}
			return streamLongThenFail(chunk, deltasPerAttempt, midStreamDeath())
		},
	}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script:   map[string]func(*llm.ChanStream){"primary": p.stream},
	}
	sess := settlementSessionWithContentClock(t, a, steppedContentClock(contentStep))
	drainSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := sess.ProcessInput(ctx, "write the plan", nil)

	verdict := unhealthyVerdict(t, err)
	if verdict.Shape != "cap" || verdict.Attempts != 2 {
		t.Errorf("verdict = shape %q after %d attempts, want shape \"cap\" after 2",
			verdict.Shape, verdict.Attempts)
	}
	if got := a.Models(); len(got) != 2 {
		t.Errorf("streamed %d attempts (%v), want 2: cap detection must stop the group after the second long cutoff",
			len(got), got)
	}

	want := []schema.TurnKind{schema.TurnAssistant, schema.TurnSteering, schema.TurnFailure}
	hist := sessionHistory(sess)
	assertKinds(t, "history", settledKinds(hist), want)
	assertKinds(t, "transcript", settledKinds(transcriptTurns(t, sess.TranscriptPath())), want)

	wantDraft := strings.Repeat(draft, deltasPerAttempt)
	salvaged := hist[len(hist)-3].Message.Text()
	if salvaged != wantDraft {
		t.Errorf("salvaged turn carried %d bytes, want the first attempt's %d-byte draft", len(salvaged), len(wantDraft))
	}
	steeringText := hist[len(hist)-2].Message.Text()
	if !strings.Contains(steeringText, "~90s of streaming, twice") {
		t.Errorf("steering = %q, want the cap template naming both long attempts", steeringText)
	}
	// The cap wording and its size advice come from the recorded evidence: the
	// composition of this round's groups, its verdict and the persisted draft's
	// own byte count is what was persisted, and the same attempts read as a
	// stall (a short content window) would have carried neither.
	rec := sess.roundSalvageRecorder()
	for _, a := range rec.SteeringGroup().Attempts {
		if a.Err != nil && a.ContentWindow < time.Minute {
			t.Errorf("recorded a %s content window, want the injected 90s window that makes the cutoff cap-shaped", a.ContentWindow)
		}
	}
	if got := model.ComposeFailureSteering(rec, verdict, len(salvaged), sess.resultToolName()); got != steeringText {
		t.Errorf("persisted steering = %q, want the composition of the recorded cap evidence and the draft's %d bytes: %q", steeringText, len(salvaged), got)
	}
	if steeringText == steeringAsOtherShape(rec, verdict, len(salvaged), llm.PhaseConsume, 0) {
		t.Errorf("cap-shaped steering = %q, equals the stall wording for the same salvage", steeringText)
	}
	if !strings.Contains(steeringText, "Do not start over.") {
		t.Errorf("steering = %q, want the draft-reuse wording for a substantial partial", steeringText)
	}

	// What an operator reading the incident sees: the salvaged draft standing as
	// an assistant turn, its steering, and the failure marker after it — an
	// ASSISTANT turn in a transcript no longer means the user was answered.
	assertOrdered(t, "outline", transcriptOutline(t, sess),
		"USER_INPUT", "ASSISTANT", "plan step.", "STEERING", "TURN_FAILURE")

	// The user types "continue". The model must see its own draft AND the
	// instruction to reuse it in smaller pieces; that pairing is the whole point
	// of settlement.
	p.heal()
	out, err := sess.ProcessInput(ctx, "continue", nil)
	if err != nil {
		t.Fatalf("resumed turn: %v, want it to succeed", err)
	}
	if out != "splitting the plan into smaller writes" {
		t.Errorf("resumed turn output = %q, want the provider's answer", out)
	}
	if got := len(a.Models()); got != 3 {
		t.Errorf("streamed %d attempts total, want 3: the resumed turn must take one healthy attempt", got)
	}
	sent := lastRequest(t, a)
	seenDraft := false
	for _, m := range sent.Messages {
		if m.Role == llm.RoleAssistant && m.Text() == wantDraft {
			seenDraft = true
		}
	}
	if !seenDraft {
		t.Error("resumed turn did not show the model its own salvaged draft")
	}
	if !strings.Contains(modelVisibleText(sent), steeringText) {
		t.Error("resumed turn did not show the model the steering that explains the draft")
	}
}

// TestProviderFailureE2E_TrickleStallSalvagesFragmentWithoutDraftClaim is the
// incident's third failing shape: unlike the first two tests, every attempt
// streams a short trickle of content deltas — never enough to cross the
// draft-reuse threshold — before dying mid-stream. Per the spec's resolution at
// b411e7f69, "nothing salvageable" means literally zero bytes: a small nonzero
// salvage is still salvage and must be persisted, but worded as a fragment
// rather than promised to the model as a reusable draft.
//
// Reuses streamLongThenFail (deltas, then a mid-stream death) with a small
// chunk count and no injected content clock, so the content window stays near
// zero and the shape reads as a stall rather than a cap.
func TestProviderFailureE2E_TrickleStallSalvagesFragmentWithoutDraftClaim(t *testing.T) {
	t.Parallel()
	const chunk = "plan step. "
	const deltasPerAttempt = 3
	trickle := strings.Repeat(chunk, deltasPerAttempt)
	if len(trickle) == 0 {
		t.Fatalf("fixture trickle is %d bytes, want a nonzero salvage", len(trickle))
	}
	p := &recoveringProvider{
		answer: "here is the plan, in pieces",
		fail: func(int) func(*llm.ChanStream) {
			return streamLongThenFail(chunk, deltasPerAttempt, midStreamDeath())
		},
	}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script:   map[string]func(*llm.ChanStream){"primary": p.stream},
	}
	sess := settlementSession(t, a)
	drainSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := sess.ProcessInput(ctx, "write the plan", nil)

	verdict := unhealthyVerdict(t, err)
	if verdict.Shape != "stall" || verdict.Attempts != modelRetryFailFastAfter {
		t.Errorf("verdict = shape %q after %d attempts, want shape \"stall\" after %d",
			verdict.Shape, verdict.Attempts, modelRetryFailFastAfter)
	}

	// A salvaged assistant turn IS persisted: nonzero salvage is salvage, never
	// "too small to bother".
	want := []schema.TurnKind{schema.TurnAssistant, schema.TurnSteering, schema.TurnFailure}
	hist := sessionHistory(sess)
	assertKinds(t, "history", settledKinds(hist), want)
	assertKinds(t, "transcript", settledKinds(transcriptTurns(t, sess.TranscriptPath())), want)

	salvaged := hist[len(hist)-3].Message.Text()
	if salvaged != trickle {
		t.Errorf("salvaged turn = %q, want the %d-byte trickle verbatim", salvaged, len(trickle))
	}

	// Settlement billed the fragment its actual size: the persisted steering
	// is the composition for a salvage of exactly the salvaged turn's bytes,
	// while a draft-sized salvage composes different wording.
	steeringText := hist[len(hist)-2].Message.Text()
	rec := sess.roundSalvageRecorder()
	if got := model.ComposeFailureSteering(rec, verdict, len(salvaged), sess.resultToolName()); got != steeringText {
		t.Errorf("persisted steering = %q, want the composition for the %d-byte fragment: %q", steeringText, len(salvaged), got)
	}
	if steeringText == model.ComposeFailureSteering(rec, verdict, len(salvaged)*100, sess.resultToolName()) {
		t.Errorf("fragment steering = %q, equals the wording for a draft-sized salvage", steeringText)
	}
	// No draft-reuse claim: a fragment this small is not a reusable draft, and
	// the zero-salvage and fragment shapes must not promise the model one.
	if strings.Contains(steeringText, "Treat it as your draft") || strings.Contains(steeringText, "Do not start over.") {
		t.Errorf("steering = %q makes a draft-reuse claim for a %d-byte fragment", steeringText, len(trickle))
	}

	// What an operator reading the incident sees: the salvaged fragment standing
	// as an assistant turn, the fragment steering, then the failure marker. The
	// outline trims trailing whitespace when it renders a turn, so this checks
	// for the trimmed fragment rather than the trickle's trailing space.
	assertOrdered(t, "outline", transcriptOutline(t, sess),
		"USER_INPUT", "ASSISTANT", strings.TrimSpace(trickle), "STEERING", steeringText, "TURN_FAILURE")

	// The user types "continue". The model must see its own fragment AND the
	// steering that explains it, exactly as the other settled shapes do.
	p.heal()
	out, err := sess.ProcessInput(ctx, "continue", nil)
	if err != nil {
		t.Fatalf("resumed turn: %v, want it to succeed", err)
	}
	if out != "here is the plan, in pieces" {
		t.Errorf("resumed turn output = %q, want the provider's answer", out)
	}
	if got := len(a.Models()); got != modelRetryFailFastAfter+1 {
		t.Errorf("streamed %d attempts total, want %d: the resumed turn must take one healthy attempt",
			got, modelRetryFailFastAfter+1)
	}
	sent := lastRequest(t, a)
	seenFragment := false
	for _, m := range sent.Messages {
		if m.Role == llm.RoleAssistant && m.Text() == trickle {
			seenFragment = true
		}
	}
	if !seenFragment {
		t.Error("resumed turn did not show the model its own salvaged fragment")
	}
	if !strings.Contains(modelVisibleText(sent), steeringText) {
		t.Error("resumed turn did not show the model the steering that explains the fragment")
	}
}

func refusalWarnings(captured []events.SessionEvent) []events.WarningData {
	var out []events.WarningData
	for _, w := range warningEvents(captured) {
		if w.Code == llm.WarningCodeRefusal {
			out = append(out, w)
		}
	}
	return out
}

func TestSession_ProviderRefusalWarning_NonStreaming(t *testing.T) {
	t.Parallel()
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_1",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined-output"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{
					Code:    llm.WarningCodeRefusal,
					Message: "model refused to continue (category: cyber-sentinel): explanation-sentinel\r\n\x1b[2Kmore-detail",
				}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "recovered-after-refusal")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	out, err := sess.ProcessInput(context.Background(), "trigger refusal", nil)
	sess.Close()
	captured := <-eventsDone
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "recovered-after-refusal" {
		t.Fatalf("output = %q, want recovered-after-refusal", out)
	}
	got := refusalWarnings(captured)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1 (all warnings: %+v)", len(got), warningEvents(captured))
	}
	w := got[0]
	if w.Code != llm.WarningCodeRefusal {
		t.Errorf("Code = %q, want %q", w.Code, llm.WarningCodeRefusal)
	}
	if w.Source != string(diagnostic.SourceProvider) {
		t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
	}
	if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
		t.Errorf("Title/Hint must be populated, got Title=%q Hint=%q", w.Title, w.Hint)
	}
	if !strings.Contains(w.Message, "cyber-sentinel") || !strings.Contains(w.Message, "explanation-sentinel") {
		t.Errorf("Message missing category/explanation: %q", w.Message)
	}
	if strings.ContainsAny(w.Message, "\x1b\r\n") {
		t.Errorf("Message retained control characters: %q", w.Message)
	}
}

func TestSession_ProviderRefusalWarning_EmptyMessageFallback(t *testing.T) {
	t.Parallel()
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_blank",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{Code: llm.WarningCodeRefusal, Message: " \r\n\t "}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "done")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "trigger blank refusal", nil); err != nil {
		sess.Close()
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	got := refusalWarnings(<-eventsDone)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1", len(got))
	}
	if got[0].Source != string(diagnostic.SourceProvider) || strings.TrimSpace(got[0].Message) == "" {
		t.Fatalf("refusal warning = %+v, want provider source and non-empty message", got[0])
	}
}

func TestSession_ProviderRefusalWarning_StreamingAnthropicWire(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/messages") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprint(w, strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_stream_refusal","model":"claude-fable-5","usage":{"input_tokens":12}}}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cannot assist"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"bio-sentinel","explanation":"bio-detail-sentinel"}},"usage":{"output_tokens":4}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
				``,
			}, "\n"))
			return
		}
		fmt.Fprint(w, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_stream_done","model":"claude-fable-5","usage":{"input_tokens":20}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_comm_1","name":"communicate","input":{}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"content\":\"stream-recovered\",\"next\":\"send_and_end_turn\"}"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n"))
	}))
	t.Cleanup(srv.Close)

	client := registryClientAt(t, dir, map[string]registry.Provider{
		"anthropic-test": {
			Base:      "anthropic",
			APIKey:    "test-key",
			Transport: registry.Transport{BaseURL: srv.URL},
			Models: map[string]registry.Model{
				"claude-fable-5": {},
			},
		},
	}, []string{"anthropic-test"})
	profile := resolveClientProfile(t, client, "anthropic-test/claude-fable-5")
	sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "trigger streaming refusal", nil)
	sess.Close()
	captured := <-eventsDone
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "stream-recovered" {
		t.Fatalf("output = %q, want stream-recovered", out)
	}
	got := refusalWarnings(captured)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1 (all warnings: %+v)", len(got), warningEvents(captured))
	}
	w := got[0]
	if w.Code != llm.WarningCodeRefusal {
		t.Errorf("Code = %q, want %q", w.Code, llm.WarningCodeRefusal)
	}
	if w.Source != string(diagnostic.SourceProvider) {
		t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
	}
	if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
		t.Errorf("Title/Hint must be populated, got Title=%q Hint=%q", w.Title, w.Hint)
	}
	if !strings.Contains(w.Message, "bio-sentinel") || !strings.Contains(w.Message, "bio-detail-sentinel") {
		t.Errorf("Message missing category/explanation: %q", w.Message)
	}
}

func TestSession_ProviderRefusalWarning_DoesNotLeakToNotificationHook(t *testing.T) {
	t.Parallel()
	hookLog := filepath.Join(t.TempDir(), "notifications.log")
	pluginDir := writePluginHooks(t, "refusal-notif-plugin", fmt.Sprintf(`{
		"hooks": {
			"Notification": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "cat >> '%s'; printf '\\n' >> '%s'"}]}
			]
		}
	}`, hookLog, hookLog))

	const (
		categorySentinel    = "cyber-hook-sentinel"
		explanationSentinel = "refusal-explanation-hook-canary"
	)
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_hook",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{
					Code:    llm.WarningCodeRefusal,
					Message: "model refused to continue (category: " + categorySentinel + "): " + explanationSentinel,
				}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "recovered")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:   t.TempDir(),
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "trigger refusal with hook", nil); err != nil {
		sess.Close()
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	got := refusalWarnings(<-eventsDone)
	if len(got) != 1 || got[0].Code != llm.WarningCodeRefusal || got[0].Source != string(diagnostic.SourceProvider) ||
		!strings.Contains(got[0].Message, categorySentinel) || !strings.Contains(got[0].Message, explanationSentinel) {
		t.Fatalf("subscriber refusal warnings = %+v, want 1 warning carrying category and explanation", got)
	}
	logged, err := os.ReadFile(hookLog)
	if err != nil || strings.TrimSpace(string(logged)) == "" {
		t.Fatalf("expected Notification hook to run for ordinary turn warning (proving hook wiring); err=%v body=%q", err, logged)
	}
	if strings.Contains(string(logged), explanationSentinel) || strings.Contains(string(logged), categorySentinel) {
		t.Fatalf("Notification hook received provider refusal details:\n%s", logged)
	}
}

func TestModelFallbackWarning_AnthropicEndToEnd(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		requestedModel string
		servedModel    string
		fallbackBlock  string
		wantWarnings   int
		wantModels     []string
	}{
		{
			name:           "explicit fallback block with unchanged header model",
			requestedModel: "claude-fable-5",
			servedModel:    "claude-fable-5",
			fallbackBlock:  `{"type":"fallback","from":{"model":"claude-fable-5"},"to":{"model":"claude-sonnet-5"}}`,
			wantWarnings:   1,
			wantModels:     []string{"claude-fable-5", "claude-sonnet-5"},
		},
		{
			name:           "fallback block plus shifted header model deduplicates to one warning",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5",
			fallbackBlock:  `{"type":"fallback","from":{"model":"claude-opus-5-5"},"to":{"model":"claude-opus-5"}}`,
			wantWarnings:   1,
			wantModels:     []string{"claude-opus-5-5", "claude-opus-5"},
		},
		{
			name:           "silent served-vs-requested family shift without fallback block",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5-20260801",
			wantWarnings:   1,
			wantModels:     []string{"claude-opus-5-5", "claude-opus-5-20260801"},
		},
		{
			name:           "dated snapshot of same model emits zero warnings",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5-5-20260901",
			wantWarnings:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/messages" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				writeEvent := func(ev, data string) {
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, data)
					if flusher != nil {
						flusher.Flush()
					}
				}
				writeEvent("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","model":%q,"usage":{"input_tokens":10}}}`, tc.servedModel))
				idx := 0
				if tc.fallbackBlock != "" {
					writeEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, idx, tc.fallbackBlock))
					writeEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx))
					idx++
				}
				argsJSON, _ := json.Marshal(`{"content":"done","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`)
				writeEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"tu_done","name":"communicate"}}`, idx))
				writeEvent("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, idx, argsJSON))
				writeEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx))
				writeEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`)
				writeEvent("message_stop", `{"type":"message_stop"}`)
			}))
			t.Cleanup(srv.Close)

			client := registryClientAt(t, dir, map[string]registry.Provider{"anthropic-fb": {
				Base: "anthropic", APIKey: "test",
				Transport: registry.Transport{BaseURL: srv.URL},
			}}, []string{"anthropic-fb"})
			profile := resolveClientProfile(t, client, "anthropic-fb/"+tc.requestedModel)
			sess := newSession(t,
				withClient(client),
				withProfile(withTestSessionNamer(client, profile)),
				withDir(dir),
				withConfig(SessionConfig{
					StateDir: dir,
					testOnly: testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
				}),
			)

			collect := drainEvents(sess)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			var warnings []events.WarningData
			for _, ev := range collect() {
				if w, ok := ev.Data.(events.WarningData); ok && w.Code == llm.WarningCodeModelFallback {
					warnings = append(warnings, w)
				}
			}
			if len(warnings) != tc.wantWarnings {
				t.Fatalf("model_fallback warnings = %d (%+v), want %d", len(warnings), warnings, tc.wantWarnings)
			}
			for _, w := range warnings {
				if w.Source != string(diagnostic.SourceProvider) {
					t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
				}
				if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
					t.Errorf("Title/Hint must be non-empty: %+v", w)
				}
				for _, model := range tc.wantModels {
					if !strings.Contains(w.Message, model) {
						t.Errorf("Message %q missing model %q", w.Message, model)
					}
				}
			}
		})
	}
}

func TestSessionResponseModelShifted_CuratedAliasesAndSnapshots(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	cases := []struct {
		name        string
		ref         string
		servedModel string
		want        bool
	}{
		{"anthropic 1m alias to dated snapshot", "anthropic/claude-sonnet-4-5[1m]", "claude-sonnet-4-5-20250929", false},
		{"anthropic opus 5.5 dated snapshot", "anthropic/claude-opus-5-5", "claude-opus-5-5-20260901", false},
		{"openai dated snapshot", "openai/gpt-5", "gpt-5-2026-08-01", false},
		{"openai-codex wire_id alias", "openai-codex/gpt-5.6", "gpt-5.6-sol-2026-08-01", false},
		{"openrouter prefixed to bare snapshot", "openrouter/anthropic/claude-opus-5-5", "claude-opus-5-5-20260901", false},
		{"anthropic opus 5.5 shifted to opus 5", "anthropic/claude-opus-5-5", "claude-opus-5", true},
		{"anthropic fable 5 shifted to sonnet 5", "anthropic/claude-fable-5", "claude-sonnet-5", true},
		{"openai-codex gpt-5.6 shifted to luna", "openai-codex/gpt-5.6", "gpt-5.6-luna", true},
		{"deepseek hf weights snapshot", "deepseek/deepseek-v4-flash", "deepseek-ai/DeepSeek-V4-Flash-0731", false},
		{"deepseek hf weights tier shift", "deepseek/deepseek-v4-flash", "deepseek-ai/DeepSeek-V4-Pro-0813", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := client.Registry().ResolveListing(tc.ref)
			if err != nil {
				t.Fatalf("ResolveListing(%q): %v", tc.ref, err)
			}
			profile := provider.FromResolved(res, client.Registry())
			if got := responseModelShifted(profile, res.ModelID, tc.servedModel); got != tc.want {
				t.Errorf("responseModelShifted(%q -> %q) = %v, want %v", tc.ref, tc.servedModel, got, tc.want)
			}
		})
	}
}

// Fallback journeys for a prepared model call: the source identity each round
// carries, the pending source left after a completed round, continuation retry
// and the fallback chain walk.
//
// Each fallback lays out its own messages from the prepared round's turns.
// Preparing another round must leave those turns, the priced route and the
// primary request untouched.

// directPreparedModelCall builds the explicit value a direct callModelWithFallback
// test supplies when no round was prepared: the request, optional full-history
// shadow, requested effort, and the route priced for that profile and request.
func directPreparedModelCall(sess *Session, profile *provider.Profile, req llm.Request, fullHistory []llm.Message, effort string) preparedModelCall {
	return preparedModelCall{
		profile:         profile,
		request:         req,
		fullHistory:     fullHistory,
		reasoningEffort: effort,
		fallbackSource:  roundFallbackSource{route: sess.priceRoundRoute(profile, req)},
	}
}

// scriptedStreamAdapter answers Stream per model: either a rejection at open or
// a scripted event sequence. It records every request it was asked for, in
// order, so a fallback-chain test can assert which groups ran and how many
// attempts each burned, and an integration test can assert what history a later
// turn actually sent.
type scriptedStreamAdapter struct {
	provider string
	openErr  map[string]error
	script   map[string]func(*llm.ChanStream)

	mu       sync.Mutex
	requests []llm.Request
}

func (a *scriptedStreamAdapter) Name() string { return a.provider }

func (a *scriptedStreamAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_, _ = ctx, req
	return llm.Response{}, fmt.Errorf("scriptedStreamAdapter: Complete called for %q, want the streaming path", req.Model)
}

func (a *scriptedStreamAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	openErr := a.openErr[req.Model]
	script := a.script[req.Model]
	a.mu.Unlock()
	if openErr != nil {
		return nil, openErr
	}
	if script == nil {
		return nil, fmt.Errorf("scriptedStreamAdapter: no script for model %q", req.Model)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	_ = streamCtx
	st := llm.NewChanStream(cancel)
	go func() {
		defer st.CloseSend()
		script(st)
	}()
	return st, nil
}

// Models returns the models streamed, in call order.
func (a *scriptedStreamAdapter) Models() []string {
	reqs := a.Requests()
	models := make([]string, 0, len(reqs))
	for _, req := range reqs {
		models = append(models, req.Model)
	}
	return models
}

// Requests returns the requests streamed, in call order.
func (a *scriptedStreamAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

// streamThenFail scripts one attempt that emits text and then dies mid-stream —
// the consume-phase shape the early-stop rules count.
func streamThenFail(text string, err error) func(*llm.ChanStream) {
	return func(st *llm.ChanStream) {
		st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
		st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: text})
		st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: err})
	}
}

// unhealthyPrimarySession builds a session whose profile is "primary" and
// whose configured fallback chain is fallbacks, against the given scripted
// adapter, with a retry budget large enough that the early-stop rules, not the
// budget, decide when a group gives up. The caller decides whether to drain
// events or collect them for assertion.
func unhealthyPrimarySession(t *testing.T, a *scriptedStreamAdapter, fallbacks ...string) *Session {
	t.Helper()
	policy := llm.RetryPolicy{MaxRetries: 10, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}
	return newProviderStreamSession(t, a, "primary", policy, fallbacks)
}

// unhealthyChainSession builds a session whose fallback chain is
// primary → fallback-b → fallback-c against the given scripted adapter, with a
// retry budget large enough that the early-stop rules, not the budget, decide
// when a group gives up.
func unhealthyChainSession(t *testing.T, a *scriptedStreamAdapter) *Session {
	t.Helper()
	sess := unhealthyPrimarySession(t, a, "fallback-b", "fallback-c")
	drainSessionEvents(sess)
	return sess
}

// openPrimaryFallbackSession builds the session over the test's workspace
// directory, with primary as the profile, no retries and a single fallback-b
// model. Callers keep their own workspace, client, event drain and deferred
// Close.
func openPrimaryFallbackSession(t *testing.T, dir string, client *llm.Client) *Session {
	t.Helper()
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(client, NewOpenAIProfile("primary"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"fallback-b"},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func unhealthyChainRequest() llm.Request {
	return llm.Request{
		Provider: "openai",
		Model:    "primary",
		Messages: []llm.Message{llm.User("hi")},
	}
}

// continuationRecoveryRequest supplies an anchored delta, leaving only the
// terminal error to decide whether the full-history retry fires.
func continuationRecoveryRequest() llm.Request {
	return llm.Request{
		Provider:           "openai",
		Model:              "primary",
		Messages:           []llm.Message{llm.User("delta")},
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp_anchor",
	}
}

// TestRequestMessagesLaysOutTheSystemPromptAndHistory pins the layout a request
// dispatches and the fallback lays out: the system prompt leads as its own
// message, or, when the session folds it into the first user message, as that
// message's leading text. A history starting with another role takes the
// separate-message form either way.
func TestRequestMessagesLaysOutTheSystemPromptAndHistory(t *testing.T) {
	t.Parallel()
	const system = " \t\r\n "
	histories := map[string][]llm.Message{
		"empty":            nil,
		"leading-user":     {llm.User("first"), llm.Assistant("answer"), llm.User("second")},
		"leading-non-user": {llm.Assistant("earlier answer"), llm.User("now")},
		"single-user":      {llm.User("only")},
	}
	for _, tc := range []struct {
		name         string
		promptAsUser bool
	}{
		{name: "system-message"},
		{name: "prompt-as-user", promptAsUser: true},
	} {
		s := newSession(t, withConfig(SessionConfig{SystemPromptAsUser: tc.promptAsUser, testOnly: testConfig{skipGitSnapshot: true}}))
		for name, history := range histories {
			laid := s.requestMessages(system, history)
			// A prompt-as-user session folds the prompt into a leading user
			// message; any other shape keeps it as its own message.
			folds := tc.promptAsUser && len(history) > 0 && history[0].Role == llm.RoleUser
			if folds {
				if got := len(laid); got != len(history) {
					t.Errorf("%s/%s: laid out %d messages, want %d: the folded prompt rides the first user message", tc.name, name, got, len(history))
					continue
				}
				if got := laid[0].Text(); got != system+"\n\n"+history[0].Text() {
					t.Errorf("%s/%s: first message does not lead with the system prompt", tc.name, name)
				}
				if laid[0].Role != llm.RoleUser {
					t.Errorf("%s/%s: folded prompt landed on role %q, want user", tc.name, name, laid[0].Role)
				}
				continue
			}
			if got := len(laid); got != len(history)+1 {
				t.Errorf("%s/%s: laid out %d messages, want %d", tc.name, name, got, len(history)+1)
				continue
			}
			wantRole := llm.RoleSystem
			if tc.promptAsUser {
				wantRole = llm.RoleUser
			}
			if laid[0].Role != wantRole || laid[0].Text() != system {
				t.Errorf("%s/%s: leading message role %q text %q, want role %q carrying the system prompt", tc.name, name, laid[0].Role, laid[0].Text(), wantRole)
			}
			rest := laid[1:]
			if len(history) == 0 {
				rest = nil
			}
			if eq, _, _ := jsonEqual(t, rest, history); !eq {
				t.Errorf("%s/%s: the history does not follow the leading message unchanged", tc.name, name)
			}
		}
	}
}

// A fallback after a successful round must see the new input as well as the
// first one. Reusing the completed round's source would lose the new input.
func TestCompletedRoundLeavesNoFallbackSource(t *testing.T) {
	t.Parallel()
	const first, second = "first input", "second input"
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		FaultResponder: func(req llm.Request) error {
			if req.Model == "primary" && countMessageText(req.Messages, second) > 0 {
				return llm.ErrorFromHTTPStatus("openai", 404, "model not found", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	}
	sess := newSession(t, withAdapter(adapter), withProfile(NewOpenAIProfile("primary")),
		withConfig(SessionConfig{ModelFallbacks: []string{"fallback"}}))
	ctx := tripwireCtx(t)
	for _, input := range []string{first, second} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatalf("ProcessInput(%q): %v", input, err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want two primaries and one fallback", len(reqs))
	}
	if reqs[0].Model != "primary" || reqs[1].Model != "primary" || reqs[2].Model != "fallback" {
		t.Fatalf("unexpected model order: %q, %q, %q", reqs[0].Model, reqs[1].Model, reqs[2].Model)
	}
	if countMessageText(reqs[2].Messages, first) != 1 || countMessageText(reqs[2].Messages, second) != 1 {
		t.Fatal("fallback did not receive both inputs exactly once")
	}
}

// TestRoundWithoutFallbackRecordsNoSource pins independent preparations: two
// real preparations with different histories and models each keep their own
// source, priced route and projected request even after the second runs.
func TestRoundWithoutFallbackRecordsNoSource(t *testing.T) {
	t.Parallel()
	firstProfile := NewOpenAIProfile("first-model")
	secondProfile := NewOpenAIProfile("second-model")
	s := newSession(t,
		withProfile(firstProfile),
		withConfig(SessionConfig{testOnly: testConfig{skipGitSnapshot: true}}),
	)
	ctx := context.Background()
	s.mu.Lock()
	s.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("first preparation history"))}
	s.mu.Unlock()
	var firstTimings events.RoundTimings
	first, err := s.prepareModelRequestWithError(ctx, 0, &firstTimings)
	if err != nil {
		t.Fatalf("first prepareModelRequestWithError: %v", err)
	}
	if first.fallbackSource.route.Resolved().ModelID != firstProfile.Model() {
		t.Fatalf("first prepared route model = %q, want %q", first.fallbackSource.route.Resolved().ModelID, firstProfile.Model())
	}
	if first.request.Model != firstProfile.Model() {
		t.Fatalf("first prepared request model = %q, want %q", first.request.Model, firstProfile.Model())
	}

	s.mu.Lock()
	s.profile = secondProfile
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User("second preparation history")))
	s.mu.Unlock()
	var secondTimings events.RoundTimings
	second, err := s.prepareModelRequestWithError(ctx, 1, &secondTimings)
	if err != nil {
		t.Fatalf("second prepareModelRequestWithError: %v", err)
	}
	if second.fallbackSource.route.Resolved().ModelID != secondProfile.Model() {
		t.Fatalf("second prepared route model = %q, want %q", second.fallbackSource.route.Resolved().ModelID, secondProfile.Model())
	}
	if second.request.Model != secondProfile.Model() {
		t.Fatalf("second prepared request model = %q, want %q", second.request.Model, secondProfile.Model())
	}

	firstHistory := replay.Expand(first.fallbackSource.turns, first.fallbackSource.scope)
	if got := countMessageText(firstHistory, "first preparation history"); got != 1 {
		t.Fatalf("first fallback source lost its own history: got %d matching messages, want 1", got)
	}
	if got := countMessageText(firstHistory, "second preparation history"); got != 0 {
		t.Fatalf("second preparation replaced the first fallback source: got %d second-history messages, want 0", got)
	}
	if got := countMessageText(first.request.Messages, "first preparation history"); got != 1 {
		t.Fatalf("first projected request lost its own history: got %d matching messages, want 1", got)
	}
	if got := countMessageText(first.request.Messages, "second preparation history"); got != 0 {
		t.Fatalf("second preparation replaced the first projected request: got %d second-history messages, want 0", got)
	}
	secondHistory := replay.Expand(second.fallbackSource.turns, second.fallbackSource.scope)
	if got := countMessageText(secondHistory, "second preparation history"); got != 1 {
		t.Fatalf("second fallback source carried its own history %d times, want 1", got)
	}
	if got := countMessageText(second.request.Messages, "second preparation history"); got != 1 {
		t.Fatalf("second projected request carried its own history %d times, want 1", got)
	}
}

// TestFallbackChain_MidChainProviderUnhealthyAbortsWalk: the primary rejects
// permanently so the chain walks, the first fallback burns its consume-phase
// streak and returns llm.ProviderUnhealthyError, and that verdict ends the
// round — the second fallback is never tried and last-error-wins does not
// replace the verdict with a later group's failure. An unhealthy verdict
// indicts the provider's transport, which every same-provider fallback shares.
func TestFallbackChain_MidChainProviderUnhealthyAbortsWalk(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	midStreamErr := llm.ErrorFromHTTPStatus("openai", 503, "upstream stream died", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr: map[string]error{
			"primary":    permErr,
			"fallback-c": llm.ErrorFromHTTPStatus("openai", 403, "fallback-c denied", nil, nil),
		},
		script: map[string]func(*llm.ChanStream){
			"fallback-b": streamThenFail("partial draft", midStreamErr),
		},
	}
	sess := unhealthyChainSession(t, a)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))

	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); !ok {
		t.Fatalf("terminal error = %v (%T), want *llm.ProviderUnhealthyError from the fallback-b group", err, err)
	}
	got := a.Models()
	// The primary's permanent rejection is not retried; fallback-b burns the
	// four-attempt consume-phase streak; fallback-c is never reached.
	want := []string{"primary", "fallback-b", "fallback-b", "fallback-b", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("streamed models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("streamed models = %v, want %v", got, want)
		}
	}
}

// TestFallbackChain_ResetsAssistantTextBetweenGroups: spec's "Group-transition
// reset" — OnReset only fires between attempts WITHIN one group, so a chain
// walk from a group that already delivered partial output leaves that
// partial rendered above the next group's output. Before the fallback's
// callModel runs, the session must emit EventAssistantTextReset exactly once
// so the fallback's text replaces rather than appends to the primary's
// dangling partial.
func TestFallbackChain_ResetsAssistantTextBetweenGroups(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	stop := llm.FinishReason{Reason: llm.FinishReasonStop, Raw: "stop"}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"primary": streamThenFail("partial answer", permErr),
			"fallback-b": func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "fallback answered"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextEnd, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &stop})
			},
		},
	}
	sess := unhealthyPrimarySession(t, a, "fallback-b")
	evs, mu, done := collectEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v, want nil (fallback should succeed)", err)
	}

	sess.Close()
	<-done

	mu.Lock()
	var resets int
	for _, ev := range *evs {
		if ev.Kind == events.EventAssistantTextReset {
			resets++
		}
	}
	mu.Unlock()
	if resets != 1 {
		t.Fatalf("EventAssistantTextReset count = %d, want exactly 1 (once, before the fallback group runs)", resets)
	}
}

// TestFallbackChain_NoResetWhenNoGroupProducedOutput is the negative control
// for TestFallbackChain_ResetsAssistantTextBetweenGroups: the primary is
// rejected at stream open (nothing ever rendered), so the fallback's
// callModel must run with NO reset — there is nothing on screen to clear.
// Without the BestSalvage() guard, an unconditional reset would still pass
// the "exactly 1" assertion above (that test's primary always has output);
// this is the case that actually discriminates a guarded reset from an
// unconditional one.
func TestFallbackChain_NoResetWhenNoGroupProducedOutput(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	stop := llm.FinishReason{Reason: llm.FinishReasonStop, Raw: "stop"}
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr: map[string]error{
			"primary": permErr,
		},
		script: map[string]func(*llm.ChanStream){
			"fallback-b": func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "fallback answered"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextEnd, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &stop})
			},
		},
	}
	sess := unhealthyPrimarySession(t, a, "fallback-b")
	evs, mu, done := collectEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v, want nil (fallback should succeed)", err)
	}

	sess.Close()
	<-done

	mu.Lock()
	var resets int
	for _, ev := range *evs {
		if ev.Kind == events.EventAssistantTextReset {
			resets++
		}
	}
	mu.Unlock()
	if resets != 0 {
		t.Fatalf("EventAssistantTextReset count = %d, want 0 (the primary never rendered anything)", resets)
	}
}

// TestContinuationRecovery_SkippedOnProviderUnhealthyVerdict: the primary group
// burns its consume-phase streak and settles with llm.ProviderUnhealthyError.
// The verdict wraps its last attempt error, and that attempt error names a
// missing previous_response — so without a guard the verdict matches the
// continuation-recovery predicate *through* the wrapped error and the round
// spends a second full retry group against a provider RetryStream just declared
// unhealthy. Exactly one group must run.
func TestContinuationRecovery_SkippedOnProviderUnhealthyVerdict(t *testing.T) {
	t.Parallel()
	// A mid-stream in-band failure whose text names the anchor as missing: the
	// only error shape that reaches the recovery predicate through the verdict.
	midStreamErr := llm.ErrorFromHTTPStatus("openai", 503, "previous_response resp_anchor not found", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"primary": streamThenFail("partial draft", midStreamErr),
		},
	}
	sess := unhealthyPrimarySession(t, a)
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), continuationRecoveryRequest(), []llm.Message{llm.User("full history")}, ""))

	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); !ok {
		t.Fatalf("terminal error = %v (%T), want *llm.ProviderUnhealthyError", err, err)
	}
	reqs := a.Requests()
	for _, req := range reqs {
		if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
			t.Fatalf("continuation-recovery re-call issued after an unhealthy verdict (requests: %d)", len(reqs))
		}
	}
	if len(reqs) != modelRetryFailFastAfter {
		t.Fatalf("stream attempts = %d, want %d (the primary group alone)", len(reqs), modelRetryFailFastAfter)
	}
}

// TestContinuationRecovery_SkippedWithoutRetainedHistory pins the retry's own
// precondition: the rebuilt request sends the history the round retained, so a
// delta paired with none must decline rather than dispatch a message-less
// round.
func TestContinuationRecovery_SkippedWithoutRetainedHistory(t *testing.T) {
	t.Parallel()
	anchorMissing := llm.ErrorFromHTTPStatus("openai", 404, "previous_response resp_anchor not found", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr:  map[string]error{"primary": anchorMissing},
	}
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := newSession(t,
		withAdapter(a),
		withProfile(NewOpenAIProfile("primary")),
		withConfig(SessionConfig{LLMRetryPolicy: &policy}),
	)
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), continuationRecoveryRequest(), nil, ""))

	if !errors.Is(err, anchorMissing) {
		t.Fatalf("terminal error = %v, want the anchor rejection itself — a message-less recovery round would replace it", err)
	}
	for _, req := range a.Requests() {
		if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
			t.Fatalf("recovery re-call issued with no retained history: %+v", req)
		}
	}
}

func TestFallbackChain_ContinuationRejectionRetriesFullHistoryBeforeModelFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{
			"code":    "previous_response_not_found",
			"message": "Previous response not found",
			"type":    "invalid_request_error",
		},
	}, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch len(req.Messages) {
			case 1:
				return llm.Response{}, continuationErr
			case 2:
				if req.Model != "primary" {
					t.Fatalf("same-endpoint recovery model = %q, want primary", req.Model)
				}
				return agenttest.FinalResponse("full-history recovery answered"), nil
			default:
				t.Fatalf("unexpected request messages: %+v", req.Messages)
				return llm.Response{}, nil
			}
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	req := phase8DeltaRequest()
	_, usedReq, attempt, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), req, phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	if usedReq.HistoryMode != llm.HistoryModeFullHistoryFallback {
		t.Fatalf("used history mode = %q, want %q", usedReq.HistoryMode, llm.HistoryModeFullHistoryFallback)
	}
	if attempt.HistoryMode != llm.HistoryModeFullHistoryFallback {
		t.Fatalf("attempt history mode = %q, want %q", attempt.HistoryMode, llm.HistoryModeFullHistoryFallback)
	}
	requests := f.Requests()
	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2", len(requests))
	}
	if requests[0].HistoryMode != llm.HistoryModeResponsesDelta || requests[0].PreviousResponseID != "resp_phase8_anchor" {
		t.Fatalf("first request = %+v", requests[0])
	}
	if requests[1].HistoryMode != llm.HistoryModeFullHistoryFallback ||
		requests[1].PreviousResponseID != "" ||
		requests[1].Continuation != nil ||
		requestMessagesContainText(requests[1].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[1].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("full-history retry request = %+v", requests[1])
	}
}

func TestFallbackChain_ContinuationRecoveryFailureThenModelFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{"code": "previous_response_not_found", "message": "Previous response not found"},
	}, nil)
	recoveryErr := llm.ErrorFromHTTPStatus("openai", 403, "recovery denied", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				if req.HistoryMode == llm.HistoryModeResponsesDelta {
					return llm.Response{}, continuationErr
				}
				if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
					return llm.Response{}, recoveryErr
				}
			case "fallback-b":
				return agenttest.FinalResponse("fallback model answered"), nil
			}
			t.Fatalf("unexpected request: model=%q history_mode=%q", req.Model, req.HistoryMode)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	_, usedReq, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), phase8DeltaRequest(), phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	if usedReq.Model != "fallback-b" || usedReq.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("used request = %+v", usedReq)
	}
	got := f.Models()
	want := []string{"primary", "primary", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("models = %v, want %v", got, want)
		}
	}
	requests := f.Requests()
	if len(requests) != 3 {
		t.Fatalf("request count = %d, want 3", len(requests))
	}
	if requests[2].HistoryMode != llm.HistoryModeFullHistory ||
		requests[2].PreviousResponseID != "" ||
		requests[2].Continuation != nil ||
		requestMessagesContainText(requests[2].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[2].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("model fallback request = %+v", requests[2])
	}
}

func TestFallbackChain_NonContinuationErrorSkipsFullHistoryRetry(t *testing.T) {
	dir := t.TempDir()
	c := llm.NewClient()

	invalidErr := llm.ErrorFromHTTPStatus("openai", 422, "input item is invalid", map[string]any{
		"error": map[string]any{"code": "invalid_request_error", "message": "input item is invalid"},
	}, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				return llm.Response{}, invalidErr
			case "fallback-b":
				return agenttest.FinalResponse("fallback model answered"), nil
			}
			t.Fatalf("unexpected model %q", req.Model)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), phase8DeltaRequest(), phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	got := f.Models()
	want := []string{"primary", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("models = %v, want %v", got, want)
		}
	}
	requests := f.Requests()
	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2", len(requests))
	}
	if requests[1].HistoryMode != llm.HistoryModeFullHistory ||
		requests[1].PreviousResponseID != "" ||
		requests[1].Continuation != nil ||
		requestMessagesContainText(requests[1].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[1].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("model fallback request = %+v", requests[1])
	}
}

func phase8DeltaRequest() llm.Request {
	return llm.Request{
		Provider:           "openai",
		Model:              "primary",
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp_phase8_anchor",
		Continuation: &llm.ContinuationMetadata{
			PreviousResponseIDHash: "cont-handle-v1:response_id:phase8",
		},
		Messages: []llm.Message{
			llm.User("PHASE8_DELTA_ONLY_MARKER"),
		},
	}
}

// phase8FullHistory is the message list the round kept when it cut the delta:
// callModelWithFallback's own parameter now, never a request field.
func phase8FullHistory() []llm.Message {
	return []llm.Message{
		llm.User("PHASE8_FULL_HISTORY_MARKER"),
		llm.Assistant("prior assistant"),
	}
}

func TestSession_WebSearch_FlagSetOnRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "done"}},
			},
			Finish: llm.FinishReason{Reason: "stop"},
			Usage:  llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		})
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatalf("no requests captured")
	}
	if !reqs[0].WebSearch {
		t.Fatalf("WebSearch flag not set on request")
	}
}

// TestSession_WebSearch_FlagNotSetWhenBaseURLDiverges pins that an
// instance with its own base_url no longer inherits the vendor's
// provider-level web_search (llm/registry's endpoint gate), so the request
// this session builds must not carry the flag - a gateway that does not
// implement the hosted tool rejects it, ending the session on turn one.
// "gw" is the fixture's base=openai instance pointed at a different
// base_url (profile_testhelpers_test.go); it never sets web_search itself.
//
// This test only proves the session's own derivation (providerWebSearchEnabled
// -> profile.SupportsWebSearch -> registry.BoolValue) reads a gated profile
// correctly - BoolValue collapses nil and false alike, so it would pass
// unchanged whether the registry stripped WebSearch to nil or to false. It
// cannot, on its own, see a fail-open gap at the wire-building layer, where
// a caller that sets Request.WebSearch directly (bypassing
// providerWebSearchEnabled entirely - cmd/llmcall's --web-search flag, for
// one) would hit a protocol adapter's own gate (caps.WebSearch == nil ||
// *caps.WebSearch), which treats nil as permissive. The wire-layer leak is
// pinned separately and directly in llm/providers/responses
// (TestBuildBody_WebSearchNilCapsIsFailOpen); this test closes the gap at
// its own layer instead by also asserting the resolved Caps.WebSearch
// pointer itself is explicit false, not nil, so a registry regression back
// to nil'ing the cap fails here even though req.WebSearch would still read
// false.
func TestSession_WebSearch_FlagNotSetWhenBaseURLDiverges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("gw", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "done"}},
			},
			Finish: llm.FinishReason{Reason: "stop"},
			Usage:  llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		})
	})
	c.Register(f)

	profile := resolveTestProfile("gw", nil, "gpt-5.2")
	if profile.SupportsWebSearch() {
		t.Fatal("pre-condition: gw must not resolve web_search (its base_url diverges from openai's default)")
	}
	if ws := profile.Resolved().Caps.WebSearch; ws == nil || *ws {
		t.Fatalf("pre-condition: gw's resolved Caps.WebSearch must be an explicit false, not nil (nil is fail-open at the adapter layer): %v", ws)
	}

	sess := newSession(t, withClient(c), withProfile(withTestSessionNamer(c, profile)), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatalf("no requests captured")
	}
	if reqs[0].WebSearch {
		t.Fatalf("WebSearch flag set on request for a base_url-diverged instance")
	}
}

func TestSession_RecordInputTokens_SkipsWebSearchResponse(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Response 1: contains ContentWebSearch — inflated tokens should NOT be recorded.
	// Response 2: no web search — tokens should be recorded normally.
	c.Register(newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Query: "test query"}},
					{Kind: llm.ContentText, Text: "Found results via web search."},
				},
			},
			Usage: llm.Usage{InputTokens: 200_000}, // inflated ~2x
		})
	}, func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "done"}},
			},
			Usage: llm.Usage{InputTokens: 100_000}, // real count
		})
	}))

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-opus-4-6")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()

	// First call: web search response with inflated tokens.
	if _, err := sess.ProcessInput(ctx, "search something", nil); err != nil {
		t.Fatal(err)
	}

	// The inflated 200K should NOT have been recorded as lastInputTokens;
	// the prior value (0 for a fresh session) must be preserved.
	lit := sess.contextMgr.LastInputTokens()
	if lit != 0 {
		t.Fatalf("lastInputTokens after web-search response = %d, want 0 (inflated tokens must not be recorded; prior value must be preserved)", lit)
	}

	// Second call: normal response.
	if _, err := sess.ProcessInput(ctx, "follow up", nil); err != nil {
		t.Fatal(err)
	}

	// Now the real 100K should be recorded.
	lit2 := sess.contextMgr.LastInputTokens()
	if lit2 != 100_000 {
		t.Fatalf("lastInputTokens after normal response = %d, want 100000", lit2)
	}
}

// kata 3xbh: when the model API call fails mid-session and retries are
// exhausted, ProcessInput must return the provider error to the caller
// rather than swallow it and return ("", nil). Toil and other callers cannot
// distinguish "agent finished" from "provider died" otherwise.
func TestSession_ProvideErrorReturnsErrorToCaller(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// Adapter that returns a non-retryable stream-open error mimicking the
	// gpt-5.4 "failed on both endpoints" production failure: the provider
	// stream cannot be opened at all.
	f := &streamingAdapter{
		name: "openai",
		streamErr: llm.NewStreamError("openai",
			`openai: model "gpt-5.4" failed on both endpoints — `+
				`/v1/responses: empty stream (model not supported); `+
				`/v1/chat/completions: openai error (status=403)`, nil),
	}
	c.Register(f)

	// Zero retries so the test runs fast: one attempt, fail, propagate.
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.4")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	drainEvents(sess)

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err == nil {
		t.Fatalf("ProcessInput: got nil error, want provider error (got output %q)", out)
	}
	// The caller needs enough context to identify the failure as a provider
	// error, not an agent-quiescence. The wrapper must mention "provider" so
	// callers (e.g. toil) can pattern-match without parsing adapter-specific
	// error message formats.
	msg := err.Error()
	if !strings.Contains(strings.ToLower(msg), "provider") {
		t.Fatalf("ProcessInput error message does not contain \"provider\": %q", msg)
	}
	// And the original adapter detail must still be reachable via Unwrap so
	// callers that want to log the underlying cause can still get it.
	if !strings.Contains(msg, "failed on both endpoints") && !strings.Contains(msg, "openai") {
		t.Fatalf("ProcessInput error message does not retain adapter detail: %q", msg)
	}
	// The underlying llm.Error must remain reachable via errors.As so callers
	// inspecting status codes / provider names continue to work.
	if _, ok := errors.AsType[llm.Error](err); !ok {
		t.Fatalf("ProcessInput error does not unwrap to llm.Error: %v", err)
	}
}

func TestSession_NonRetryableProviderErrorLeavesSessionIdle(t *testing.T) {
	t.Parallel()
	adapter := newFakeErrAdapter("kimi-anthropic", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus(
				"kimi-anthropic", http.StatusForbidden,
				"billing-cycle quota exhausted", nil, nil,
			)
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(communicateCall("after_failure", "recovered")), nil
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(
		client,
		namedInstanceProfile("kimi-anthropic", "kimi-for-coding", "k3"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{LLMRetryPolicy: &policy},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	sess.getOrCreateGoalStore().Set("recover from provider failure", sess.sclock().Now())

	collect := drainEvents(sess)

	_, processErr := sess.ProcessInput(context.Background(), "trigger quota failure", nil)
	if processErr == nil || !strings.Contains(processErr.Error(), "billing-cycle quota exhausted") {
		t.Fatalf("ProcessInput error = %v, want quota detail", processErr)
	}
	if _, ok := errors.AsType[llm.Error](processErr); !ok {
		t.Fatalf("ProcessInput error does not unwrap to llm.Error: %v", processErr)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests after failure = %d, want 1", got)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after provider failure = %q, want %q", got, SessionIdle)
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusBlocked {
		t.Fatalf("goal after provider failure = %+v, want blocked", snap)
	}

	out, secondErr := sess.ProcessInput(context.Background(), "try again", nil)
	if secondErr != nil || out != "recovered" {
		t.Fatalf("second ProcessInput = (%q, %v), want (%q, nil)", out, secondErr, "recovered")
	}
	sess.Close()
	evs := collect()

	var errorEvents, turnEndedEvents, goalEndedEvents int
	var blockedGoalEnded int
	for _, ev := range evs {
		switch ev.Kind {
		case events.EventError:
			errorEvents++
		case events.EventTurnEnded:
			turnEndedEvents++
		case events.EventGoalEnded:
			goalEndedEvents++
			if data, ok := ev.Data.(events.GoalEndedData); ok && data.Status == string(goal.StatusBlocked) {
				blockedGoalEnded++
			}
		}
	}
	if errorEvents == 0 {
		t.Fatal("events contain no error event")
	}
	if turnEndedEvents == 0 {
		t.Fatal("events contain no turn-ended event")
	}
	if goalEndedEvents != 1 || blockedGoalEnded != 1 {
		t.Fatalf("provider failure emitted goal-ended events = %d (blocked = %d), want exactly one blocked report", goalEndedEvents, blockedGoalEnded)
	}
}

// kata 3xbh: agent quiescence — the agent calls communicate and finishes
// its turn — must still return (output, nil). This is the today-success
// case; do not break it.
func TestSession_AgentQuiescenceReturnsNilError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	comm := communicateCall("c1", "done")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	drainEvents(sess)

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: got error %v (output %q), want nil error", err, out)
	}
	if strings.TrimSpace(out) != "done" {
		t.Fatalf("ProcessInput output: got %q want %q", out, "done")
	}
}

func TestSession_ProviderErrorDoesNotRecordAssistantTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name: "openai",
		streamErr: llm.NewStreamError("openai",
			`openai: model "gpt-5.4" failed on both endpoints — `+
				`/v1/responses: empty stream (model not supported); `+
				`/v1/chat/completions: openai error (status=403)`, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.4")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err = sess.ProcessInput(ctx, "hi", nil)
	if err == nil {
		t.Fatal("ProcessInput: got nil error, want provider error")
	}
	tpath := sess.TranscriptPath()
	sess.Close()
	if tpath == "" {
		t.Fatal("TranscriptPath is empty; session lacks state dir")
	}

	data, rerr := transcriptview.ReadTranscriptFull(context.Background(), tpath, "")
	if rerr != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", rerr)
	}
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			t.Fatalf("terminal provider failure recorded assistant turn: %+v", entry.Turn)
		}
	}
}

func TestSession_SingleAttemptMetadataRecorded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	comm := communicateCall("c1", "ok")
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		resp := agenttest.ToolCallResponse(comm)
		resp.ID = "resp_1"
		resp.Provider = "openai"
		resp.Model = req.Model
		resp.Raw = map[string]any{"endpoint_url": "https://api.openai.com/v1/responses"}
		return resp
	}))
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	tpath := sess.TranscriptPath()
	sess.Close()
	if tpath == "" {
		t.Fatal("TranscriptPath is empty")
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	if len(data.Entries) == 0 {
		t.Fatalf("no transcript entries")
	}
	var assistant schema.Turn
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			assistant = entry.Turn
		}
	}
	if assistant.Kind == "" {
		t.Fatalf("no assistant transcript entry")
	}
	if assistant.ResponseID != "resp_1" {
		t.Fatalf("ResponseID = %q", assistant.ResponseID)
	}
	if assistant.ResponseProvider != "openai" ||
		assistant.ResponseModel != "gpt-5.2" ||
		assistant.ResponseRequestModel != "gpt-5.2" ||
		assistant.ResponseEndpoint != "https://api.openai.com/v1/responses" {
		t.Fatalf("assistant response metadata = %+v", assistant)
	}
	if !strings.HasPrefix(assistant.AttemptGroupID, "ag_") {
		t.Fatalf("AttemptGroupID = %q", assistant.AttemptGroupID)
	}
	if err := identifier.ValidateAgentCallID(assistant.AttemptGroupID); err != nil {
		t.Fatalf("AttemptGroupID %q: %v", assistant.AttemptGroupID, err)
	}
	if assistant.ResponseContextMarker != "" ||
		assistant.ResponseRequestFingerprint != "" ||
		assistant.ResponseStorageScopeFingerprint != "" {
		t.Fatalf("anchor eligibility metadata should stay empty in Phase 1A: %+v", assistant)
	}
	// An override serves this session, so no API attempt is begun and the
	// turn records no wire protocol.
	if assistant.ResponseProtocol != "" {
		t.Fatalf("ResponseProtocol = %q, want empty for an override-served turn", assistant.ResponseProtocol)
	}
}

func TestSession_SanitizesCustomAdapterEndpointMetadata(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		endpoint string
		want     string
	}{
		{
			name:     "credential components",
			endpoint: "https://endpoint-user:endpoint-password@provider.test/v1/responses?credential=endpoint-query#endpoint-fragment",
			want:     "https://provider.test/v1/responses",
		},
		{
			name:     "invalid endpoint",
			endpoint: "://not-a-valid-endpoint?credential=endpoint-query",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
				resp := agenttest.ToolCallResponse(communicateCall("c1", "ok"))
				resp.Raw = map[string]any{"endpoint_url": tt.endpoint}
				return resp
			}))
			sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			go func() {
				for range sess.Events() {
				}
			}()
			if _, err := sess.ProcessInput(context.Background(), "hi", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			transcriptPath := sess.TranscriptPath()
			sess.Close()

			data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath, "")
			if err != nil {
				t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
			}
			var assistant schema.Turn
			for _, entry := range data.Entries {
				if entry.Turn.Kind == schema.TurnAssistant {
					assistant = entry.Turn
				}
			}
			if got := assistant.ResponseEndpoint; got != tt.want {
				t.Fatalf("ResponseEndpoint = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSingleAttemptRequestMetadataCreatesSemanticGroup(t *testing.T) {
	t.Parallel()
	req, attempt := singleAttemptRequestMetadata(llm.Request{
		Model:       "gpt-5.2",
		Provider:    "openai",
		HistoryMode: llm.HistoryModeResponsesDelta,
		Continuation: &llm.ContinuationMetadata{
			PreviousResponseIDHash: "cont-handle-v1:response_id:abc",
		},
	})

	if !strings.HasPrefix(attempt.AttemptGroupID, "ag_") {
		t.Fatalf("AttemptGroupID = %q", attempt.AttemptGroupID)
	}
	if req.Continuation == nil || req.Continuation.PreviousResponseIDHash != "cont-handle-v1:response_id:abc" {
		t.Fatalf("request continuation = %+v", req.Continuation)
	}
	if attempt.PreviousResponseIDHash != "cont-handle-v1:response_id:abc" {
		t.Fatalf("PreviousResponseIDHash = %q", attempt.PreviousResponseIDHash)
	}
}

func TestSingleAttemptRequestMetadataDefaultsToFullHistory(t *testing.T) {
	t.Parallel()
	req, attempt := singleAttemptRequestMetadata(llm.Request{Model: "gpt-5.2", Provider: "openai"})
	if req.HistoryMode != llm.HistoryModeFullHistory || attempt.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("history mode = request %q, attempt %q, want full history", req.HistoryMode, attempt.HistoryMode)
	}
	if attempt.AttemptGroupID == "" || attempt.RequestModel != "gpt-5.2" {
		t.Fatalf("attempt = %+v, want a group id and the request model", attempt)
	}
}

func TestResponseHasServerWebSearch(t *testing.T) {
	t.Parallel()
	if replay.ResponseHasServerWebSearch([]llm.ContentPart{{Kind: llm.ContentText, Text: "answer"}}) {
		t.Fatal("a text-only response was read as a web search")
	}
	if !replay.ResponseHasServerWebSearch([]llm.ContentPart{{Kind: llm.ContentText}, {Kind: llm.ContentWebSearch}}) {
		t.Fatal("a response with a web-search part was not detected")
	}
}

// A profile whose row does not serve provider-native web search never enables
// it; one that does enables it for a session with no sandbox.
func TestProviderWebSearchEnabledFollowsTheProfileCapability(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.providerWebSearchEnabled(withWebSearch(NewOpenAIProfile("gpt-5.2"), false)) {
		t.Fatal("web search was enabled for a profile that does not serve it")
	}
	if !s.providerWebSearchEnabled(withWebSearch(NewOpenAIProfile("gpt-5.2"), true)) {
		t.Fatal("web search was disabled for a profile that serves it")
	}
}

// kata ts0x: when the agent loop terminates a turn because of a provider
// failure (HTTP error from an adapter), the EventError it emits must carry a
// structured Cause field. Downstream consumers (toil, hub, debug-run) today
// substring-match the error message; a typed Cause lets them dispatch
// reliably on provider/model/status.
func TestProviderErrorEmitsStructuredCause(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected provider error from ProcessInput")
	}
	sess.Close()
	evs := collect()

	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventError {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no EventError emitted for provider failure")
	}
	d, ok := found.Data.(events.ErrorData)
	if !ok {
		t.Fatalf("EventError data: got %T, want ErrorData", found.Data)
	}
	if d.Cause == nil {
		t.Fatal("ErrorData.Cause is nil; expected structured provider cause")
	}
	if got, want := d.Cause.Kind, "provider"; got != want {
		t.Errorf("Cause.Kind: got %q want %q", got, want)
	}
	if got, want := d.Cause.Provider, "openai"; got != want {
		t.Errorf("Cause.Provider: got %q want %q", got, want)
	}
	if got, want := d.Cause.Model, "gpt-5.2"; got != want {
		t.Errorf("Cause.Model: got %q want %q", got, want)
	}
	if got, want := d.Cause.Status, 403; got != want {
		t.Errorf("Cause.Status: got %d want %d", got, want)
	}
}

func TestProviderErrorTranscriptRemainsSemanticOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected provider error from ProcessInput")
	}
	tpath := sess.TranscriptPath()
	sess.Close()
	if tpath == "" {
		t.Fatal("TranscriptPath is empty; session lacks state dir")
	}

	data, rerr := transcriptview.ReadTranscriptFull(context.Background(), tpath, "")
	if rerr != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", rerr)
	}
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			t.Fatalf("provider error recorded assistant turn: %+v", entry.Turn)
		}
	}
}

// kata ts0x: non-provider errors (anything that does not unwrap to llm.Error
// with a non-empty Provider) must leave ErrorData.Cause nil. Back-compat: a
// nil Cause is the explicit signal that the failure source is unknown.
func TestNonProviderErrorOmitsCause(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: errors.New("opaque non-llm failure"),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.getOrCreateGoalStore().Set("preserve generic failure behavior", sess.sclock().Now())

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected non-nil error from ProcessInput")
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after non-provider failure = %q, want %q", got, SessionIdle)
	}
	if snap, ok := sess.getOrCreateGoalStore().Snapshot(); !ok || snap.Status != goal.StatusBlocked {
		t.Fatalf("goal after non-provider failure = %+v, want blocked", snap)
	}
	sess.Close()
	evs := collect()

	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventError {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no EventError emitted for non-provider failure")
	}
	d, ok := found.Data.(events.ErrorData)
	if !ok {
		t.Fatalf("EventError data: got %T, want ErrorData", found.Data)
	}
	if d.Cause != nil {
		t.Fatalf("ErrorData.Cause: got %+v, want nil for non-provider error", d.Cause)
	}
}
