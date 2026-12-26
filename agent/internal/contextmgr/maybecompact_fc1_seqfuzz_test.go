package contextmgr

import (
	"context"
	"os"

	"pgregory.net/rapid"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"

	"testing"
)

// TestFc1MaybeCompactSeqFuzz is the pressure-driven counterpart to
// TestCompactionSeqFuzz. Where the latter drives the user-initiated /compact
// entry point (ForceCompact, which always runs the checkpoint layer), this one
// drives the AUTOMATIC entry point MaybeCompact across a drawn sequence of
// turn-appends interleaved with pressure changes — both real (appending content
// grows char/4 pressure) and injected (RecordInputTokens plants an API
// measurement, the baseline MaybeCompact prefers). The client is nil, so only the
// deterministic checkpoint layer (Layer 1, gated at CheckpointThreshold) can ever
// fire; the LLM summarization layer is excluded exactly as the unit tests exclude
// it (no deterministic content contract).
//
// This exercises the parts ForceCompact never reaches: the pressure gate itself,
// the token-measurement invalidation that stops both layers cascading in one pass,
// and the interaction between a planted measurement and the char/4 fallback across
// repeated compaction. After each op it checks, weakest-first:
//
//	I1 (shrink-only): an add op grows history; a MaybeCompact op never grows it
//	   (checkpoint either shrinks or no-ops); a RecordInputTokens op leaves it
//	   unchanged. Together: history length shrinks ONLY across a compaction.
//	I2 (single checkpoint, at the front): at most one TurnCheckpoint, always at
//	   index 0 — the shape a reload depends on.
//	I3/I4 (no orphaned result / no dangling call): call/result pairs are never
//	   split by a compaction cutoff.
//	I5 (retained content survives): every user message, terminal agent reply, and
//	   working note ever added still appears verbatim — live in the tail or folded
//	   into the checkpoint (which re-extracts them on re-compaction).
//	I6 (pressure bound): the estimated post-op pressure is finite and non-negative.
//
// evener:fuzz rapid
func TestFc1MaybeCompactSeqFuzz(t *testing.T) {
	if os.Getenv("EVENER_FUZZ_TESTS") != "1" {
		t.Skip("fuzz: skipped by default; run `make test-fuzz`, or EVENER_FUZZ_TESTS=1 go test ./agent/internal/contextmgr -run TestFc1MaybeCompactSeqFuzz -count=1 -v")
	}
	rapid.Check(t, func(rt *rapid.T) {
		m := newFc1MaybeCompactModel(rapid.IntRange(1, 4).Draw(rt, "preserveRecent"))
		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for i := range steps {
			op := rapid.SampledFrom(fc1MaybeCompactOps).Draw(rt, "op")
			lenBefore := len(m.history)
			m.applyOp(rt, op, i)
			switch op {
			case fc1OpMaybeCompact:
				if len(m.history) > lenBefore {
					rt.Fatalf("step %d: MaybeCompact GREW history %d -> %d", i, lenBefore, len(m.history))
				}
			case fc1OpRecordTokens:
				if len(m.history) != lenBefore {
					rt.Fatalf("step %d: RecordInputTokens changed history %d -> %d", i, lenBefore, len(m.history))
				}
			default:
				if len(m.history) <= lenBefore {
					rt.Fatalf("step %d: add op %d did not grow history (%d -> %d)", i, op, lenBefore, len(m.history))
				}
			}
			m.checkInvariants(rt, i)
		}
	})
}

type fc1MaybeCompactOp int

const (
	fc1OpAddUser fc1MaybeCompactOp = iota
	fc1OpAddNote
	fc1OpAddEdit
	fc1OpAddRead
	fc1OpAddCommunicate
	fc1OpRecordTokens
	fc1OpMaybeCompact
)

var fc1MaybeCompactOps = []fc1MaybeCompactOp{
	fc1OpAddUser, fc1OpAddNote, fc1OpAddEdit, fc1OpAddRead, fc1OpAddCommunicate,
	fc1OpRecordTokens, fc1OpMaybeCompact,
}

// fc1MaybeCompactSysPromptChars is the fixed system-prompt size fed to the
// pressure estimate. fc1MaybeCompactWindow is the context window; both are small
// so a handful of appended turns, or a planted measurement, can cross the
// checkpoint threshold and actually trigger compaction within a bounded sequence.
const (
	fc1MaybeCompactSysPromptChars = 400
	fc1MaybeCompactWindow         = 1200
)

type fc1MaybeCompactModel struct {
	history        []schema.Turn
	preserveRecent int
	cm             *Manager

	userTokens  []string
	agentTokens []string
	noteTokens  []string

	ctr int
}

func newFc1MaybeCompactModel(preserveRecent int) *fc1MaybeCompactModel {
	// nil client: only the deterministic checkpoint layer can fire.
	cm := NewManager(testProfile("openai", "test", fc1MaybeCompactWindow), nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = preserveRecent
	return &fc1MaybeCompactModel{preserveRecent: preserveRecent, cm: cm}
}

func (m *fc1MaybeCompactModel) applyOp(rt *rapid.T, op fc1MaybeCompactOp, _ int) {
	switch op {
	case fc1OpAddUser:
		tok := nextModelID(&m.ctr, "USER")
		m.history = append(m.history, schema.Turn{Kind: schema.TurnUserInput, Message: llm.User(tok + " asks a question")})
		m.userTokens = append(m.userTokens, tok)

	case fc1OpAddNote:
		appendNoteTurn(&m.history, &m.noteTokens, &m.ctr)

	case fc1OpAddEdit:
		appendEditRound(&m.history, &m.ctr)

	case fc1OpAddRead:
		appendReadRound(&m.history, &m.ctr)

	case fc1OpAddCommunicate:
		appendCommunicateRound(&m.history, &m.agentTokens, &m.ctr)

	case fc1OpRecordTokens:
		// Plant an API measurement the estimator prefers as a baseline. Drawing up
		// to ~1.5x the window lets it push pressure across the checkpoint threshold
		// (exercising the measurement path) or sit below it (exercising the reset).
		tokens := rapid.IntRange(0, fc1MaybeCompactWindow*3/2).Draw(rt, "recordTokens")
		m.cm.RecordInputTokens(tokens, len(m.history), "")

	case fc1OpMaybeCompact:
		m.cm.MaybeCompact(context.Background(), &m.history, fc1MaybeCompactSysPromptChars, noopEmit)
	}
}

func (m *fc1MaybeCompactModel) checkInvariants(rt *rapid.T, step int) {
	// I2: at most one checkpoint, at index 0.
	checkpoints := 0
	for idx, t := range m.history {
		if t.Kind == schema.TurnCheckpoint {
			checkpoints++
			if idx != 0 {
				rt.Fatalf("step %d: checkpoint at index %d, must be 0", step, idx)
			}
		}
	}
	if checkpoints > 1 {
		rt.Fatalf("step %d: %d checkpoint turns, want <=1", step, checkpoints)
	}

	// I3/I4: every tool result references an earlier call, and every call has a result.
	requireToolCallPairing(rt, step, m.history)

	// I5: all retained content survives, including across repeated compaction.
	requireTrackedTokens(rt, step, m.history, m.userTokens, m.agentTokens, m.noteTokens)

	// I6: pressure stays a finite, non-negative fraction.
	p := m.cm.EstimatePressure(m.history, fc1MaybeCompactSysPromptChars)
	if p < 0 || p != p { // NaN check: p != p is true only for NaN.
		rt.Fatalf("step %d: pressure out of range: %v", step, p)
	}
}
