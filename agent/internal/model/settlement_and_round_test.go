package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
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

var errRecorderStreamDied = errors.New("stream died")

// roundOf builds a round holding the given completed groups, the way
// callModelWithFallback's chain walk leaves one.
func roundOf(groups ...Group) *Round {
	rec := &Round{}
	for _, g := range groups {
		rec.Append(g)
	}
	return rec
}

// salvagedGroup builds a group the way callModel fills one: a consume-phase
// failure per entry in salvaged, each carrying a partial of that many text
// bytes (a zero-byte entry is a reasoning-only partial, which is never salvage).
func salvagedGroup(modelName string, salvaged ...int) Group {
	g := Group{Model: modelName, Provider: "openai"}
	for _, n := range salvaged {
		var partial *llm.Response
		if n > 0 {
			partial = &llm.Response{Message: llm.Assistant(strings.Repeat("x", n))}
		}
		g.Observe(Attempt{Phase: llm.PhaseConsume, Err: errRecorderStreamDied, SalvagedBytes: n}, partial)
	}
	return g
}

// rejectedGroup builds a group that never got past stream open.
func rejectedGroup(modelName string) Group {
	g := Group{Model: modelName, Provider: "openai"}
	g.Observe(Attempt{Phase: llm.PhaseOpen, Err: errRecorderStreamDied}, nil)
	return g
}

// TestRoundRecorder_BestSalvageSpansAllGroups: selection is round-wide, so a
// fallback group that failed with a trickle never shadows the primary group's
// far larger partial.
func TestRoundRecorder_BestSalvageSpansAllGroups(t *testing.T) {
	t.Parallel()
	rec := roundOf(
		salvagedGroup("primary", 10_000),
		salvagedGroup("fallback-b", 12),
	)

	partial, from := rec.BestSalvage()
	if from == nil {
		t.Fatal("BestSalvage returned no group, want the primary group")
	}
	if from.Model != "primary" {
		t.Fatalf("salvage group = %q, want primary (the fallback's trickle must not shadow it)", from.Model)
	}
	if partial == nil || len(partial.Text()) != 10_000 {
		t.Fatalf("salvage partial = %+v, want the 10000-byte primary snapshot", partial)
	}
	if got := from.BestBytes; got != 10_000 {
		t.Fatalf("BestBytes = %d, want 10000", got)
	}
}

// TestRoundRecorder_BestSalvageIsLargestNotLatest: within a group, the retry
// that trickled must not replace the attempt that streamed most of the answer.
func TestRoundRecorder_BestSalvageIsLargestNotLatest(t *testing.T) {
	t.Parallel()
	rec := roundOf(salvagedGroup("primary", 100, 4))

	partial, from := rec.BestSalvage()
	if from == nil || partial == nil {
		t.Fatal("BestSalvage returned nothing, want the 100-byte attempt")
	}
	if len(partial.Text()) != 100 {
		t.Fatalf("salvage partial length = %d, want 100 (largest, not latest)", len(partial.Text()))
	}
}

// TestRoundRecorder_BestSalvageCountsAnyNonzeroBytes: there is no minimum —
// a single salvaged byte is salvage, and a reasoning-only partial (zero
// salvaged bytes) is not.
func TestRoundRecorder_BestSalvageCountsAnyNonzeroBytes(t *testing.T) {
	t.Parallel()
	oneByte := roundOf(salvagedGroup("primary", 1))
	if partial, from := oneByte.BestSalvage(); partial == nil || from == nil {
		t.Fatalf("BestSalvage with 1 salvaged byte = (%+v, %+v), want the snapshot", partial, from)
	}
	reasoningOnly := roundOf(salvagedGroup("primary", 0))
	if partial, from := reasoningOnly.BestSalvage(); partial != nil || from != nil {
		t.Fatalf("BestSalvage with 0 salvaged bytes = (%+v, %+v), want none (reasoning is never salvaged)", partial, from)
	}
}

// TestRoundRecorder_RejectedGroupHoldsNoSalvage: a group the chain never
// opened is observed with no partial, and must hold no salvage of its own.
// Appending it must leave the round's salvage and steering group untouched.
func TestRoundRecorder_RejectedGroupHoldsNoSalvage(t *testing.T) {
	t.Parallel()
	rejected := rejectedGroup("fallback-c")
	if partial, from := roundOf(rejected).BestSalvage(); partial != nil || from != nil {
		t.Fatalf("BestSalvage over a rejected group = (%+v, %+v), want none", partial, from)
	}

	rec := roundOf(salvagedGroup("primary", 1000), rejected)
	partial, from := rec.BestSalvage()
	if from == nil || partial == nil || from.Model != "primary" || len(partial.Text()) != 1000 {
		t.Fatalf("BestSalvage = (%+v, %+v), want the primary's 1000-byte draft", partial, from)
	}
	if g := rec.SteeringGroup(); g == nil || g.Model != "primary" {
		t.Fatalf("SteeringGroup = %+v, want the primary group", g)
	}
	if sample := rec.QuotaSample(); sample.Model != "fallback-c" {
		t.Fatalf("QuotaSample = %+v, want the rejected last group", sample)
	}
}

// TestRoundRecorder_SteeringGroupPrefersSalvageProducer: the steering describes
// the group whose output was salvaged, even when a LATER group also failed in
// the consume phase.
func TestRoundRecorder_SteeringGroupPrefersSalvageProducer(t *testing.T) {
	t.Parallel()
	rec := roundOf(
		salvagedGroup("primary", 900),
		salvagedGroup("fallback-b", 0),
	)

	g := rec.SteeringGroup()
	if g == nil {
		t.Fatal("SteeringGroup = nil, want the salvage-producing group")
	}
	if g.Model != "primary" {
		t.Fatalf("SteeringGroup = %q, want primary (the salvage producer, not the last consume-phase group)", g.Model)
	}
}

// TestRoundRecorder_SteeringGroupFallsBackToLastConsumeGroup: with no salvage
// anywhere, a chain walk that ends on an open-phase fallback rejection still
// describes the group that actually broke mid-stream.
func TestRoundRecorder_SteeringGroupFallsBackToLastConsumeGroup(t *testing.T) {
	t.Parallel()
	rec := roundOf(
		salvagedGroup("primary", 0),
		rejectedGroup("fallback-b"),
	)

	g := rec.SteeringGroup()
	if g == nil {
		t.Fatal("SteeringGroup = nil, want the consume-phase group")
	}
	if g.Model != "primary" {
		t.Fatalf("SteeringGroup = %q, want primary (last consume-phase group, not last group)", g.Model)
	}
}

// TestRoundRecorder_SteeringGroupNilWithoutConsumePhase: nothing streamed,
// nothing to steer about.
func TestRoundRecorder_SteeringGroupNilWithoutConsumePhase(t *testing.T) {
	t.Parallel()
	empty := &Round{}
	if g := empty.SteeringGroup(); g != nil {
		t.Fatalf("SteeringGroup on an empty recorder = %+v, want nil", g)
	}
	rejected := roundOf(rejectedGroup("primary"), rejectedGroup("fallback-b"))
	if g := rejected.SteeringGroup(); g != nil {
		t.Fatalf("SteeringGroup with open-phase groups only = %+v, want nil", g)
	}
}

// TestRoundRecorder_HasConsumePhaseFailure covers each phase's contribution:
// the two consume-phase shapes count, the two zero-content-fast shapes do not,
// and a successful attempt never counts whatever phase it reports.
func TestRoundRecorder_HasConsumePhaseFailure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		phase llm.AttemptPhase
		err   error
		want  bool
	}{
		{"Consume", llm.PhaseConsume, errRecorderStreamDied, true},
		{"SilentStall", llm.PhaseSilentStall, errRecorderStreamDied, true},
		{"Open", llm.PhaseOpen, errRecorderStreamDied, false},
		{"FastReject", llm.PhaseFastReject, errRecorderStreamDied, false},
		{"SuccessfulAttempt", llm.PhaseConsume, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := Group{Model: "primary", Provider: "openai"}
			g.Observe(Attempt{Phase: tc.phase, Err: tc.err}, nil)
			rec := roundOf(g)
			if got := rec.HasConsumePhaseFailure(); got != tc.want {
				t.Fatalf("HasConsumePhaseFailure = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRoundRecorder_QuotaSampleIsLastGroup: the quota wait reports the group
// that ran last, the one whose error the round holds, never the primary's
// model or runtime when a fallback met the limit.
func TestRoundRecorder_QuotaSampleIsLastGroup(t *testing.T) {
	t.Parallel()
	last := Group{Model: "fallback-b", Provider: "openai", Elapsed: 7 * time.Second}
	rec := roundOf(Group{Model: "primary", Provider: "openai", Elapsed: time.Second}, last)

	if got := rec.QuotaSample(); got != (GroupSample{Model: "fallback-b", Elapsed: 7 * time.Second}) {
		t.Fatalf("QuotaSample = %+v, want the fallback group's model and elapsed", got)
	}
	var none *Round
	if got := none.QuotaSample(); got != (GroupSample{}) {
		t.Fatalf("QuotaSample on a nil round = %+v, want the zero sample", got)
	}
	if got := (&Round{}).QuotaSample(); got != (GroupSample{}) {
		t.Fatalf("QuotaSample on a round that ran no group = %+v, want the zero sample", got)
	}
}

func TestIsAbortError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "direct AbortError",
			err:  llm.NewAbortError("aborted", nil),
			want: true,
		},
		{
			name: "fmt.Errorf wrapped AbortError",
			err:  fmt.Errorf("during turn: %w", llm.NewAbortError("aborted", nil)),
			want: true,
		},
		{
			name: "ProviderUnhealthyError wrapping AbortError",
			err: &llm.ProviderUnhealthyError{
				Shape:    "stall",
				Attempts: 3,
				Elapsed:  time.Second,
				LastErr:  llm.NewAbortError("aborted", nil),
			},
			want: true,
		},
		{
			name: "plain unrelated error",
			err:  errors.New("boom"),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsAbortError(tt.err)
			if got != tt.want {
				t.Errorf("IsAbortError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestAttemptObserver_ContentWindow pins the content-event span to first to
// last content event on the content clock; a single content event reports a
// zero window with a consume-phase failure.
func TestAttemptObserver_ContentWindow(t *testing.T) {
	t.Parallel()
	base := time.Now()
	cases := []struct {
		name       string
		events     []time.Time
		wantPhase  llm.AttemptPhase
		wantWindow time.Duration
	}{
		{
			name:       "NoContent",
			wantPhase:  llm.PhaseFastReject,
			wantWindow: 0,
		},
		{
			name:       "SingleContentEvent",
			events:     []time.Time{base},
			wantPhase:  llm.PhaseConsume,
			wantWindow: 0,
		},
		{
			name:       "SpanFirstToLast",
			events:     []time.Time{base, base.Add(40 * time.Millisecond), base.Add(70 * time.Millisecond)},
			wantPhase:  llm.PhaseConsume,
			wantWindow: 70 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var attempt AttemptObserver
				for _, at := range tc.events {
					attempt.NoteContent(at)
				}
				obs := attempt.Observe(nil, errors.New("boom"), time.Now())

				if obs.Phase != tc.wantPhase {
					t.Fatalf("Phase = %v, want %v", obs.Phase, tc.wantPhase)
				}
				if obs.ContentWindow != tc.wantWindow {
					t.Fatalf("ContentWindow = %v, want %v", obs.ContentWindow, tc.wantWindow)
				}
			})
		})
	}
}

// TestAttemptObserver_SuccessObservation pins the accumulator's partial
// snapshot and salvageable bytes (text plus tool arguments, never reasoning)
// on a successful attempt, where phase stays unclassified.
func TestAttemptObserver_SuccessObservation(t *testing.T) {
	t.Parallel()
	const text = "hello"
	const args = `{"path":"/tmp/x"}`
	partial := responseWith(
		thinkingPart("reasoning is not salvaged"),
		textPart(text),
		toolCallPart("read_file", args),
	)
	var attempt AttemptObserver
	attempt.NoteContent(time.Unix(10, 0))
	attempt.NoteContent(time.Unix(12, 0))

	obs := attempt.Observe(partial, nil, time.Now())

	if obs.Partial != partial {
		t.Fatalf("Partial = %p, want the accumulator snapshot %p", obs.Partial, partial)
	}
	if want := len(text) + len(args); obs.SalvagedBytes != want {
		t.Fatalf("SalvagedBytes = %d, want %d (text plus tool args, no reasoning)", obs.SalvagedBytes, want)
	}
	if obs.ContentWindow != 2*time.Second {
		t.Fatalf("ContentWindow = %v, want 2s", obs.ContentWindow)
	}
	if obs.Phase != llm.PhaseOpen {
		t.Fatalf("success Phase = %v, want the zero/unclassified phase", obs.Phase)
	}
}

// handleModelError only reaches a terminal context-length warning for an error
// that no recovery handled, and only for the context-length kind. A turn that
// was cancelled while the provider answered with a content-filter error is a
// cancellation, never a compaction retry. Every production call passes the
// session's context manager, so haveContextMgr is always true here.
func TestClassifyModelErrorDecidesCancelRetryAndContextWarning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		isCancellation bool
		kind           llm.ErrorKind
		wantAction     ErrorAction
		wantWarn       bool // only read for a terminal decision
	}{
		{"cancellation beats a content-filter retry", true, llm.KindContentFilter, ErrorCancel, false},
		{"content filter retries after compaction", false, llm.KindContentFilter, ErrorContentFilterRetry, false},
		{"context length ends the round with a warning", false, llm.KindContextLength, ErrorTerminal, true},
		{"rate limit ends the round without a warning", false, llm.KindRateLimit, ErrorTerminal, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := (&Recovery{}).ClassifyError(tt.isCancellation, tt.kind, true)
			if got.Action != tt.wantAction {
				t.Fatalf("Action = %v, want %v", got.Action, tt.wantAction)
			}
			if tt.wantAction == ErrorTerminal && got.EmitContextLenWarn != tt.wantWarn {
				t.Fatalf("EmitContextLenWarn = %v, want %v", got.EmitContextLenWarn, tt.wantWarn)
			}
		})
	}
}

func TestTurnRunAttemptRecoveryDecisions(t *testing.T) {
	t.Parallel()
	docRequest := llm.Request{Messages: []llm.Message{{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID:     "doc-1",
				ImageData:      []byte("%PDF-1.7"),
				ImageMediaType: "application/pdf",
			},
		}},
	}}}
	tooLarge := llm.ErrorFromHTTPStatus("openai", 413, "payload too large", nil, nil)
	localCompaction := &llm.ContextBudgetError{Limit: "max_input"}

	for _, tc := range []struct {
		name  string
		check func(*Recovery) bool
	}{
		{"local admission compaction claims once", func(run *Recovery) bool {
			if !run.ClaimLocalAdmissionCompaction(localCompaction, true) {
				return false
			}
			return !run.ClaimLocalAdmissionCompaction(localCompaction, true)
		}},
		{"local admission compaction needs a context manager", func(run *Recovery) bool {
			return !run.ClaimLocalAdmissionCompaction(localCompaction, false)
		}},
		{"preview context retry needs an uncached tail", func(*Recovery) bool {
			if !NeedsPreviewContextRetry(tooLarge, llm.Request{UncachedTailMessages: 1}) {
				return false
			}
			return !NeedsPreviewContextRetry(tooLarge, llm.Request{})
		}},
		{"document payload retry claims once and names the document", func(run *Recovery) bool {
			if _, retry := run.ClaimDocumentRetry(false, docRequest); retry {
				return false
			}
			ids, retry := run.ClaimDocumentRetry(IsDocumentPayloadSizeRejection(tooLarge), docRequest)
			if !retry || len(ids) != 1 || ids[0] != "doc-1" {
				return false
			}
			_, retry = run.ClaimDocumentRetry(IsDocumentPayloadSizeRejection(tooLarge), docRequest)
			return !retry
		}},
		{"provider context recovery claims once and needs a context manager", func(run *Recovery) bool {
			if run.ClaimProviderContextRecovery(tooLarge, false) {
				return false
			}
			if !run.ClaimProviderContextRecovery(tooLarge, true) {
				return false
			}
			return !run.ClaimProviderContextRecovery(tooLarge, true)
		}},
		{"context-length document retry claims once", func(run *Recovery) bool {
			ids, retry := run.ClaimDocumentRetry(IsProviderContextLengthError(tooLarge), docRequest)
			if !retry || len(ids) != 1 || ids[0] != "doc-1" {
				return false
			}
			_, retry = run.ClaimDocumentRetry(IsProviderContextLengthError(tooLarge), docRequest)
			return !retry
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &Recovery{}
			if !tc.check(run) {
				t.Fatal("recovery decision did not hold")
			}
		})
	}
	t.Run("only image cap retries reset with the recovery loop", func(t *testing.T) {
		var run Recovery
		if !run.ClaimLocalAdmissionCompaction(localCompaction, true) || !run.ClaimProviderContextRecovery(tooLarge, true) {
			t.Fatal("first compaction refused")
		}
		if _, retry := run.ClaimDocumentRetry(true, docRequest); !retry {
			t.Fatal("first document retry refused")
		}
		if run.ClassifyError(false, llm.KindContentFilter, true).Action != ErrorContentFilterRetry {
			t.Fatal("first filtered response refused recovery")
		}
		capErr := llm.ErrorFromHTTPStatus("gw", 400, "too many images", nil, nil)
		images := llm.Request{Messages: []llm.Message{toolImageMessage()}}
		var first ImageCapRetries
		for i := range 64 {
			if ids := first.Claim(capErr, images); len(ids) != 1 || ids[0] != "img-1" {
				t.Fatalf("image retry %d: evictions = %v", i+1, ids)
			}
		}
		if len(first.Claim(capErr, images)) > 0 {
			t.Fatal("image retries exceeded the recovery loop budget")
		}
		var next ImageCapRetries
		if len(next.Claim(capErr, images)) != 1 {
			t.Fatal("new recovery loop refused image retry")
		}
		if _, retry := run.ClaimDocumentRetry(true, docRequest); retry || run.ClaimLocalAdmissionCompaction(localCompaction, true) || run.ClaimProviderContextRecovery(tooLarge, true) {
			t.Fatal("reopened a spent input claim")
		}
		if run.ClassifyError(false, llm.KindContentFilter, true).Action != ErrorTerminal || run.ClassifyError(false, llm.KindContextLength, true).EmitContextLenWarn {
			t.Fatal("repeated content filter recovery or provider warning")
		}
	})
}

// The guard cuts a settled live response at the first forged turn boundary and
// drops everything the model emitted after it, so the invented turn's tool
// calls never reach execToolBatch.
func TestStripLiveRolloverTruncatesTextAndDropsPostBoundaryParts(t *testing.T) {
	t.Parallel()
	const suffix = "\nuser\n<delegate-notification delegate_id=\"d\">done</delegate-notification>"
	resp := llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "Waiting on the reviewer."},
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning before the boundary"}},
		{Kind: llm.ContentText, Text: "Waiting." + suffix},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "write_file"}},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c2", Name: "shell"}},
	}}}

	strip, ok := StripLiveRollover(&resp)
	if !ok {
		t.Fatal("StripLiveRollover reported no rollover")
	}
	// The newline that ends the model's last prose line is before the
	// boundary and stays with it; the forged turn starts at "user".
	if strip.Marker != "user" || strip.Bytes != len(suffix)-len("\n") {
		t.Fatalf("strip = %+v, want the user boundary and %d bytes", strip, len(suffix)-len("\n"))
	}
	if strip.Parts != 3 || strip.ToolCalls != 2 {
		t.Fatalf("strip dropped parts/calls = %d/%d, want 3/2", strip.Parts, strip.ToolCalls)
	}
	if got := resp.Text(); got != "Waiting on the reviewer.Waiting.\n" {
		t.Fatalf("text after strip = %q", got)
	}
	if calls := resp.ToolCalls(); len(calls) != 0 {
		t.Fatalf("tool calls after strip = %+v, want none", calls)
	}
	if len(resp.Message.Content) != 3 || resp.Message.Content[1].Kind != llm.ContentThinking {
		t.Fatalf("content after strip = %+v, want both texts and the reasoning before the boundary", resp.Message.Content)
	}
}

// A frame a model shows inside a fence is quoted content, a machinery part is
// the harness's own framing, and `model_output -> thought -> function_call` is
// a legal Interactions answer: the guard leaves all three whole.
func TestStripLiveRolloverLeavesLegalContentWhole(t *testing.T) {
	t.Parallel()
	fenced := "The frame looks like:\n\n```\n<job-notification job_id=\"j\">done</job-notification>\n```\n"
	for _, content := range [][]llm.ContentPart{
		{{Kind: llm.ContentText, Text: fenced}, {Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "write_file"}}},
		{{Kind: llm.ContentText, Text: "<system-reminder>x</system-reminder>", Machinery: true}, {Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "write_file"}}},
		{
			{Kind: llm.ContentText, Text: "Waiting for the runner."},
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{GoogleInteraction: true, Signature: "sig"}},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "write_file"}},
		},
	} {
		resp := llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: content}}
		if strip, ok := StripLiveRollover(&resp); ok {
			t.Fatalf("StripLiveRollover stripped legal content: %+v", strip)
		}
		if len(resp.ToolCalls()) != 1 {
			t.Fatalf("legal content lost its tool call: %+v", resp.Message.Content)
		}
	}
}
