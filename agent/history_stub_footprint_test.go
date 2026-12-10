package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/schema"
)

// TestStubSweep_StatelessSessionNeverStubs pins the stateless boundary: with
// no state directory there is no transcript to re-read, so the sweep must
// leave every turn resident.
func TestStubSweep_StatelessSessionNeverStubs(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.stateDir != "" {
		t.Fatalf("fixture is not stateless: StateDir = %q", s.stateDir)
	}
	for _, turn := range plainTurns(12) {
		s.appendTurn(turn.Kind, turn.Message)
	}
	if stubbed := sweepResidentHistory(t, s); stubbed != 0 {
		t.Fatalf("stateless sweep stubbed %d turns, want none", stubbed)
	}
	for i, turn := range residentHistoryCopy(s) {
		if turn.BodyStub != nil {
			t.Fatalf("stateless turn %d was stubbed", i)
		}
	}
}

// TestStubSweep_DropsExactlyThePayloadBytes uses a tool result larger than
// the transcript's ordinary payloads. The sweep must drop the result bytes
// themselves while the stored token parts keep exactly the pricing the turn
// had before the drop.
func TestStubSweep_DropsExactlyThePayloadBytes(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	const payloadBytes = 4 << 20
	payload := strings.Repeat("x", payloadBytes)
	recordResidentTurns(t, s, stringToolResultTurn("call-big", payload))
	recordResidentTurns(t, s, plainTurns(6)...)
	before := residentHistoryCopy(s)[0]
	if len(before.Message.Content) != 1 || before.Message.Content[0].ToolResult == nil {
		t.Fatalf("fixture tool result content = %+v, want one tool result", before.Message.Content)
	}
	if got := len(before.Message.Content[0].ToolResult.Content.(string)); got != payloadBytes {
		t.Fatalf("recorded tool result = %d bytes, want %d", got, payloadBytes)
	}
	want := contextmgr.EstimateTokenPartsFor(s.profile.Resolved(), []schema.Turn{before})
	if want.Chars == 0 {
		t.Fatal("pre-sweep estimate priced no characters")
	}

	sweepResidentHistory(t, s)
	after := residentHistoryCopy(s)[0]
	if after.BodyStub == nil {
		t.Fatal("4 MiB tool result stayed resident")
	}
	if after.BodyStub.Parts.Chars != want.Chars {
		t.Fatalf("stored chars = %d, want the pre-sweep count %d", after.BodyStub.Parts.Chars, want.Chars)
	}
	if len(after.Message.Content) != 1 {
		t.Fatalf("swept content has %d parts, want 1", len(after.Message.Content))
	}
	result := after.Message.Content[0].ToolResult
	if result == nil {
		t.Fatal("swept tool-result part is missing")
	}
	if result.Content != nil {
		t.Fatal("swept tool result kept its payload")
	}
}
