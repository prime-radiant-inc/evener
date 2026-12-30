package model

import (
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/llm"
)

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
