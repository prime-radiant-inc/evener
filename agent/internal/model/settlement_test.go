package model

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/llm"
)

// This file pins the settlement gate and the failure-steering composer, per
// docs/superpowers/specs/2026-08-07-provider-failure-feedback-design.md
// "Component 3: partial-preserving settlement". The template sentences below
// are copied from that section verbatim; they are model-visible product text,
// so the tests assert them character-for-character rather than by substring
// where the whole sentence is spec-worded.

const (
	wantDraftSentences = "Before the connection failed, you produced the response above. " +
		"Any tool calls in progress did not execute, and nothing was delivered or saved. " +
		"Treat it as your draft — re-send user-facing content through communicate and " +
		"re-issue file writes in smaller pieces, reusing the draft rather than " +
		"regenerating it. Do not start over."
	wantCapAdvice = "The transport cannot sustain responses that long. Keep each response " +
		"well under that size and continue your work across multiple rounds."
	wantSilentStall = "The provider accepted requests but streamed nothing."
)

// draftText is a salvage well past the draft-reuse wording threshold; the
// settlement gate bills it by its byte count, the way the caller renders it.
var draftText = strings.Repeat("plan ", 2000)

func textPart(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentText, Text: text}
}

func thinkingPart(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: text}}
}

func responseWith(parts ...llm.ContentPart) *llm.Response {
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: parts}}
}

// midStreamErr is the shape a stream that opened and then died reports.
func midStreamErr() error {
	return llm.NewStreamError("lunarouter", "openai-compatible stream ended without completion", nil)
}

// toolCallCapErr is the terminal error a runaway response produces when it
// exceeds MaxToolCallsPerResponse.
func toolCallCapErr() error {
	return &ResponseToolCallLimitError{
		Cause: llm.NewPermanentStreamError("lunarouter", "assistant response exceeded 100 tool calls", nil),
	}
}

// inBandErr is the shape the openai-compat adapter decodes an in-band
// {"error": ...} chunk into.
func inBandErr() error {
	return llm.ErrorFromHTTPStatus("lunarouter", 429,
		"chat.completions(stream): upstream quota exhausted", nil, nil)
}

func authErr() error {
	return llm.ErrorFromHTTPStatus("lunarouter", 401, "invalid api key", nil, nil)
}

func consumeAttempt(err error, d, window time.Duration, bytes int) Attempt {
	return Attempt{Phase: llm.PhaseConsume, Err: err, Duration: d, ContentWindow: window, SalvagedBytes: bytes}
}

func silentStallAttempt(d time.Duration) Attempt {
	return Attempt{Phase: llm.PhaseSilentStall, Err: llm.ErrSSEReadTimeout, Duration: d}
}

func openAttempt(err error) Attempt {
	return Attempt{Phase: llm.PhaseOpen, Err: err, Duration: time.Second}
}

func fastRejectAttempt(err error) Attempt {
	return Attempt{Phase: llm.PhaseFastReject, Err: err, Duration: 200 * time.Millisecond}
}

// stallGroup is the incident's stall shape: n mid-stream deaths at ~32s each.
func stallGroup(n int) Group {
	g := Group{Model: "kimi-k3", Provider: "lunarouter"}
	for range n {
		g.Attempts = append(g.Attempts, consumeAttempt(midStreamErr(), 32*time.Second, 20*time.Second, 40))
	}
	return g
}

// capGroup is the incident's cap shape: n attempts each streaming ~295s
// before the transport cut them.
func capGroup(n int) Group {
	g := Group{Model: "kimi-k3", Provider: "lunarouter"}
	for range n {
		g.Attempts = append(g.Attempts, consumeAttempt(midStreamErr(), 300*time.Second, 295*time.Second, 40000))
	}
	return g
}

// contentFilterGroup is a group whose OWN stream the provider's content filter
// killed. That is the shape the filter carve-out exists for: this group's
// partial is the content that tripped the filter, so persisting it would pin it
// in history and defeat the ForceCompact recovery.
func contentFilterGroup(t *testing.T, n int) Group {
	t.Helper()
	g := Group{Model: "kimi-k3", Provider: "lunarouter"}
	for range n {
		g.Attempts = append(g.Attempts, consumeAttempt(filterBlockedErr(t), 20*time.Second, 10*time.Second, 40))
	}
	return g
}

func withSalvage(g Group, text string) Group {
	g.BestPartial = responseWith(textPart(text))
	g.BestBytes = len(text)
	return g
}

func TestClassifySettlement(t *testing.T) {
	t.Parallel()
	unhealthy := &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 4, Elapsed: 130 * time.Second, LastErr: midStreamErr()}

	tests := []struct {
		name          string
		rec           *Round
		terminal      error
		salvagedBytes int
		want          SettlementKind
	}{
		{
			name:          "consume-phase failure with salvage settles both turns",
			rec:           roundOf(withSalvage(capGroup(2), draftText)),
			terminal:      unhealthy,
			salvagedBytes: len(draftText),
			want:          SettleSalvageAndSteering,
		},
		{
			name:     "consume-phase failure with nothing salvageable is steering only",
			rec:      roundOf(stallGroup(4)),
			terminal: unhealthy,
			want:     SettleSteeringOnly,
		},
		{
			name:     "silent stalls settle",
			rec:      roundOf(Group{Attempts: []Attempt{silentStallAttempt(30 * time.Second)}}),
			terminal: midStreamErr(),
			want:     SettleSteeringOnly,
		},
		{
			name:     "permanent mid-stream error after one attempt settles",
			rec:      roundOf(stallGroup(1)),
			terminal: midStreamErr(),
			want:     SettleSteeringOnly,
		},
		{
			name:          "cancellation never settles even with salvage",
			rec:           roundOf(withSalvage(capGroup(2), draftText)),
			terminal:      context.Canceled,
			salvagedBytes: len(draftText),
			want:          SettleNone,
		},
		{
			name:          "abort error never settles",
			rec:           roundOf(withSalvage(capGroup(2), draftText)),
			terminal:      llm.NewAbortError("cancelled", context.Canceled),
			salvagedBytes: len(draftText),
			want:          SettleNone,
		},
		{
			// The partial is the runaway itself, so persisting it as a draft
			// would steer the model to re-issue the same calls.
			name:          "tool-call cap never settles even with salvage",
			rec:           roundOf(withSalvage(capGroup(2), strings.Repeat("[incomplete tool call: x] ", 100))),
			terminal:      toolCallCapErr(),
			salvagedBytes: len(strings.Repeat("[incomplete tool call: x] ", 100)),
			want:          SettleNone,
		},
		{
			name:     "context-length round with no consume-phase failure never settles",
			rec:      roundOf(Group{Attempts: []Attempt{openAttempt(llm.ErrorFromHTTPStatus("lunarouter", 413, "context length exceeded", nil, nil))}}),
			terminal: llm.ErrorFromHTTPStatus("lunarouter", 413, "context length exceeded", nil, nil),
			want:     SettleNone,
		},
		{
			name: "mixed round: primary consume-phase salvage survives a fallback context-length terminal",
			rec: roundOf(
				withSalvage(capGroup(2), draftText),
				Group{Model: "kimi-k3-mini", Attempts: []Attempt{openAttempt(llm.ErrorFromHTTPStatus("lunarouter", 413, "context length exceeded", nil, nil))}},
			),
			terminal:      llm.ErrorFromHTTPStatus("lunarouter", 413, "context length exceeded", nil, nil),
			salvagedBytes: len(draftText),
			want:          SettleSalvageAndSteering,
		},
		{
			name:     "open-phase rejection round never settles",
			rec:      roundOf(Group{Attempts: []Attempt{openAttempt(authErr()), openAttempt(authErr())}}),
			terminal: authErr(),
			want:     SettleNone,
		},
		{
			name:     "fast zero-content rejections never settle",
			rec:      roundOf(Group{Attempts: []Attempt{fastRejectAttempt(inBandErr()), fastRejectAttempt(inBandErr())}}),
			terminal: inBandErr(),
			want:     SettleNone,
		},
		{
			name:     "content filter with a consume-phase failure is steering only",
			rec:      roundOf(contentFilterGroup(t, 2)),
			terminal: filterBlockedErr(t),
			want:     SettleSteeringOnly,
		},
		{
			name:          "content filter never persists the salvage it filtered",
			rec:           roundOf(withSalvage(contentFilterGroup(t, 2), draftText)),
			terminal:      filterBlockedErr(t),
			salvagedBytes: len(draftText),
			want:          SettleSteeringOnly,
		},
		{
			name: "mixed round: primary consume-phase salvage survives a fallback content-filter terminal",
			rec: roundOf(
				withSalvage(stallGroup(4), draftText),
				Group{Model: "kimi-k3-mini", Attempts: []Attempt{consumeAttempt(filterBlockedErr(t), 20*time.Second, 10*time.Second, 40)}},
			),
			terminal:      filterBlockedErr(t),
			salvagedBytes: len(draftText),
			want:          SettleSalvageAndSteering,
		},
		{
			name:     "content filter without a consume-phase failure never settles",
			rec:      roundOf(Group{Attempts: []Attempt{openAttempt(filterBlockedErr(t))}}),
			terminal: filterBlockedErr(t),
			want:     SettleNone,
		},
		{
			name:     "reasoning-only partial is not salvage",
			rec:      roundOf(Group{Attempts: []Attempt{consumeAttempt(midStreamErr(), 30*time.Second, 20*time.Second, 0)}, BestPartial: responseWith(thinkingPart("thinking hard")), BestBytes: 0}),
			terminal: midStreamErr(),
			want:     SettleSteeringOnly,
		},
		{
			name:     "nil recorder with an unrelated error never settles",
			rec:      nil,
			terminal: authErr(),
			want:     SettleNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifySettlement(tc.rec, tc.terminal, tc.salvagedBytes); got != tc.want {
				t.Fatalf("classifySettlement = %v, want %v", got, tc.want)
			}
		})
	}
}

// filterBlockedErr builds a genuine KindContentFilter error, failing the test
// if the construction does not actually classify as one — the gate keys on the
// kind, so a miscategorised fixture would silently test nothing.
func filterBlockedErr(t *testing.T) error {
	t.Helper()
	err := llm.ErrorFromHTTPStatus("lunarouter", 400,
		"the response was blocked by the content filter", nil, nil)
	if llm.Kind(err) != llm.KindContentFilter {
		t.Fatalf("fixture kind = %v, want KindContentFilter", llm.Kind(err))
	}
	return err
}

func TestComposeFailureSteering(t *testing.T) {
	t.Parallel()
	fallbackAuthGroup := Group{Model: "kimi-k3-mini", Provider: "lunarouter", Attempts: []Attempt{openAttempt(authErr())}}

	tests := []struct {
		name          string
		rec           *Round
		terminal      error
		salvagedBytes int
		want          string
	}{
		{
			name:     "stall shape, four attempts",
			rec:      roundOf(stallGroup(4)),
			terminal: &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 4, Elapsed: 130 * time.Second, LastErr: midStreamErr()},
			want:     "The provider stopped responding mid-stream, 4 times over 2 minutes.",
		},
		{
			name:     "stall shape, one attempt reads truthfully in the singular",
			rec:      roundOf(stallGroup(1)),
			terminal: midStreamErr(),
			want:     "The provider stopped responding mid-stream.",
		},
		{
			name:     "silent stall shape",
			rec:      roundOf(Group{Attempts: []Attempt{silentStallAttempt(30 * time.Second), silentStallAttempt(30 * time.Second)}}),
			terminal: &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 2, Elapsed: 65 * time.Second, LastErr: llm.ErrSSEReadTimeout},
			want:     wantSilentStall,
		},
		{
			name:          "cap shape, twice, with a substantial draft",
			rec:           roundOf(capGroup(2)),
			terminal:      &llm.ProviderUnhealthyError{Shape: "cap", Attempts: 2, Elapsed: 600 * time.Second, LastErr: midStreamErr()},
			salvagedBytes: 40000,
			want: "The transport cut off your response after ~295s of streaming, twice. " +
				wantDraftSentences + " " + wantCapAdvice,
		},
		{
			name:     "cap shape, single attempt, no count clause",
			rec:      roundOf(capGroup(1)),
			terminal: midStreamErr(),
			want:     "The transport cut off your response after ~295s of streaming. " + wantCapAdvice,
		},
		{
			name:     "decoded in-band error reports what the provider said",
			rec:      roundOf(Group{Attempts: []Attempt{consumeAttempt(inBandErr(), 40*time.Second, 30*time.Second, 120)}}),
			terminal: inBandErr(),
			want:     "The provider reported: lunarouter error (status=429): chat.completions(stream): upstream quota exhausted.",
		},
		{
			name: "mixed round describes the stall group and notes the fallback",
			rec: roundOf(
				stallGroup(4),
				fallbackAuthGroup,
			),
			terminal: authErr(),
			want: "The provider stopped responding mid-stream, 4 times over 2 minutes. " +
				"The configured fallback model also failed (authentication error).",
		},
		{
			name:          "small fragment gets fragment wording and no draft instruction",
			rec:           roundOf(stallGroup(4)),
			terminal:      &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 4, Elapsed: 130 * time.Second, LastErr: midStreamErr()},
			salvagedBytes: 128,
			want: "The provider stopped responding mid-stream, 4 times over 2 minutes. " +
				"A small fragment (128 bytes) was produced and not delivered.",
		},
		{
			name:     "content filter gets filter wording with no draft reference",
			rec:      roundOf(contentFilterGroup(t, 2)),
			terminal: filterBlockedErr(t),
			want:     "The provider blocked this response under its content policy. Nothing was delivered or saved.",
		},
		{
			name: "mixed round describes the salvage-producing stall group, not the fallback's content filter",
			rec: roundOf(
				withSalvage(stallGroup(4), strings.Repeat("plan ", 2000)),
				Group{Model: "kimi-k3-mini", Attempts: []Attempt{consumeAttempt(filterBlockedErr(t), 20*time.Second, 10*time.Second, 40)}},
			),
			terminal:      filterBlockedErr(t),
			salvagedBytes: 40000,
			want: "The provider stopped responding mid-stream, 4 times over 2 minutes. " +
				"The configured fallback model also failed (content filter error). " +
				wantDraftSentences,
		},
		{
			name:     "unhealthy verdict without recorded attempts still renders its shape",
			rec:      &Round{},
			terminal: &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 4, Elapsed: 130 * time.Second, LastErr: midStreamErr()},
			want:     "The provider stopped responding mid-stream, 4 times over 2 minutes.",
		},
		{
			name:     "unhealthy cap verdict without recorded attempts still renders the cap template",
			rec:      &Round{},
			terminal: &llm.ProviderUnhealthyError{Shape: "cap", Attempts: 2, Elapsed: 590 * time.Second, LastErr: midStreamErr()},
			want:     "The transport cut off your response after ~295s of streaming, twice. " + wantCapAdvice,
		},
		{
			name:     "nothing to describe yields no steering",
			rec:      roundOf(Group{Attempts: []Attempt{openAttempt(authErr())}}),
			terminal: authErr(),
			want:     "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComposeFailureSteering(tc.rec, tc.terminal, tc.salvagedBytes, "communicate")
			if got != tc.want {
				t.Fatalf("composeFailureSteering =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// TestComposeFailureSteering_NamesTheGivenResultTool pins that the draft
// wording points at the caller's result tool. A session that renamed it
// (Config.ResultToolName) must never be told to re-send through a tool it does
// not expose.
func TestComposeFailureSteering_NamesTheGivenResultTool(t *testing.T) {
	t.Parallel()
	rec := roundOf(capGroup(2))

	got := ComposeFailureSteering(rec, midStreamErr(), 40000, "report_result")

	if !strings.Contains(got, "through report_result and re-issue") {
		t.Fatalf("steering %q, want the draft wording to name report_result", got)
	}
	if strings.Contains(got, "communicate") {
		t.Fatalf("steering %q names a result tool the caller did not configure", got)
	}
}

// TestComposeFailureSteering_OneAttemptIsNeverRepeatedly guards the honesty rule
// the spec calls out by name: a permanent mid-stream error settles after ONE
// attempt, and plural wording there would be a lie.
func TestComposeFailureSteering_OneAttemptIsNeverRepeatedly(t *testing.T) {
	t.Parallel()
	rec := roundOf(stallGroup(1))

	got := ComposeFailureSteering(rec, midStreamErr(), 0, "communicate")

	for _, banned := range []string{"repeatedly", "1 times", "twice"} {
		if strings.Contains(got, banned) {
			t.Fatalf("one-attempt steering %q must not contain %q", got, banned)
		}
	}
}

// TestComposeFailureSteering_OneTemplatePerTerminalClass pins the spec's "every
// terminal-error class that can reach settlement maps to exactly one template"
// requirement: no output may carry two shape sentences.
func TestComposeFailureSteering_OneTemplatePerTerminalClass(t *testing.T) {
	t.Parallel()
	shapeMarkers := []string{
		"The provider stopped responding mid-stream",
		wantSilentStall,
		"The transport cut off your response after",
		"The provider reported:",
		"The provider blocked this response under its content policy.",
	}

	tests := []struct {
		name     string
		rec      *Round
		terminal error
	}{
		{"stall", roundOf(stallGroup(4)), &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 4, Elapsed: 130 * time.Second, LastErr: midStreamErr()}},
		{"silent stall", roundOf(Group{Attempts: []Attempt{silentStallAttempt(30 * time.Second)}}), midStreamErr()},
		{"cap", roundOf(capGroup(2)), &llm.ProviderUnhealthyError{Shape: "cap", Attempts: 2, Elapsed: 600 * time.Second, LastErr: midStreamErr()}},
		{"decoded in-band", roundOf(Group{Attempts: []Attempt{consumeAttempt(inBandErr(), 40*time.Second, 30*time.Second, 120)}}), inBandErr()},
		{"content filter", roundOf(contentFilterGroup(t, 2)), filterBlockedErr(t)},
		{"mixed round ending on an open-phase fallback", roundOf(stallGroup(4), Group{Attempts: []Attempt{openAttempt(authErr())}}), authErr()},
		// Nothing salvageable, so the described group IS the one that filtered.
		{"mixed round ending on a fallback content filter", roundOf(
			stallGroup(4),
			Group{Attempts: []Attempt{consumeAttempt(filterBlockedErr(t), 20*time.Second, 10*time.Second, 40)}},
		), filterBlockedErr(t)},
		// Salvage moves the described group back to the primary, whose failure
		// no filter touched: the stall template wins over the terminal error's.
		{"mixed round whose salvage-producing group stalled while the fallback filtered", roundOf(
			withSalvage(stallGroup(4), strings.Repeat("plan ", 2000)),
			Group{Attempts: []Attempt{consumeAttempt(filterBlockedErr(t), 20*time.Second, 10*time.Second, 40)}},
		), filterBlockedErr(t)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComposeFailureSteering(tc.rec, tc.terminal, 0, "communicate")
			matched := 0
			for _, m := range shapeMarkers {
				if strings.Contains(got, m) {
					matched++
				}
			}
			if matched != 1 {
				t.Fatalf("steering %q matched %d shape templates, want exactly 1", got, matched)
			}
		})
	}
}

// TestComposeFailureSteering_CapAdviceOnlyForCapShape pins the spec's "Cap shape
// adds" scoping: the size advice is meaningless for a stall and must not leak.
func TestComposeFailureSteering_CapAdviceOnlyForCapShape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		rec     *Round
		wantCap bool
	}{
		{"stall", roundOf(stallGroup(4)), false},
		{"silent stall", roundOf(Group{Attempts: []Attempt{silentStallAttempt(30 * time.Second)}}), false},
		{"in-band", roundOf(Group{Attempts: []Attempt{consumeAttempt(inBandErr(), 40*time.Second, 30*time.Second, 120)}}), false},
		{"cap", roundOf(capGroup(2)), true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComposeFailureSteering(tc.rec, midStreamErr(), 40000, "communicate")
			if strings.Contains(got, wantCapAdvice) != tc.wantCap {
				t.Fatalf("steering %q: cap advice present = %v, want %v", got, !tc.wantCap, tc.wantCap)
			}
		})
	}
}

// TestComposeFailureSteering_NoInterruptWording keeps interrupt steering out of
// this composer — the spec gives interrupts their own one-line steering that
// makes no provider-failure claim, composed elsewhere.
func TestComposeFailureSteering_NoInterruptWording(t *testing.T) {
	t.Parallel()
	recs := []*Round{
		roundOf(stallGroup(4)),
		roundOf(capGroup(2)),
		roundOf(Group{Attempts: []Attempt{silentStallAttempt(30 * time.Second)}}),
	}

	for _, rec := range recs {
		got := ComposeFailureSteering(rec, midStreamErr(), 4096, "communicate")
		if strings.Contains(got, "interrupt") {
			t.Fatalf("failure steering %q must not mention interruption", got)
		}
	}
}

// TestComposeFailureSteering_NoSalvageOmitsSalvageWording pins that zero bytes
// produces neither the draft instruction nor the fragment sentence.
func TestComposeFailureSteering_NoSalvageOmitsSalvageWording(t *testing.T) {
	t.Parallel()
	rec := roundOf(stallGroup(4))

	got := ComposeFailureSteering(rec, midStreamErr(), 0, "communicate")

	if strings.Contains(got, "draft") {
		t.Fatalf("steering with no salvage %q must not reference a draft", got)
	}
	if strings.Contains(got, "fragment") {
		t.Fatalf("steering with no salvage %q must not reference a fragment", got)
	}
}

// TestClassifySettlement_SalvageNeedsNoByteFloor pins that a one-byte partial
// settles as salvage: the spec forbids a salvage floor, and wording — not
// persistence — is what scales with size.
func TestClassifySettlement_SalvageNeedsNoByteFloor(t *testing.T) {
	t.Parallel()
	rec := roundOf(withSalvage(stallGroup(4), "x"))

	if got := ClassifySettlement(rec, midStreamErr(), 1); got != SettleSalvageAndSteering {
		t.Fatalf("classifySettlement with a 1-byte partial = %v, want SettleSalvageAndSteering", got)
	}
	// Model-visible product text: the count agrees with its unit at n=1.
	got := ComposeFailureSteering(rec, midStreamErr(), 1, "communicate")
	if !strings.Contains(got, "A small fragment (1 byte) was produced and not delivered.") {
		t.Fatalf("steering %q, want the fragment sentence", got)
	}
}

// TestComposeFailureSteering_UnwrappedUnhealthyCancellation keeps a cancelled
// round out of settlement even when the cancellation arrives wrapped.
func TestClassifySettlement_WrappedCancellation(t *testing.T) {
	t.Parallel()
	rec := roundOf(withSalvage(capGroup(2), draftText))
	wrapped := errors.Join(errors.New("round aborted"), context.Canceled)

	if got := ClassifySettlement(rec, wrapped, len(draftText)); got != SettleNone {
		t.Fatalf("classifySettlement on a wrapped cancellation = %v, want SettleNone", got)
	}
}
