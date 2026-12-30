package admission

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// An ask round whose arguments cannot be parsed still owns the awaiting
// projection, with no questions to rebuild.
func TestRestoreAskRoundWithUnparseableArgumentsKeepsTheRoundWithoutQuestions(t *testing.T) {
	badJSON := llm.ToolCallData{ID: "bad-json", Name: "ask_user", Arguments: json.RawMessage(`{`)}
	duplicateLabels := llm.ToolCallData{ID: "bad-sem", Name: "ask_user", Arguments: json.RawMessage(`{"questions":[{"options":[{"label":"x"},{"label":"x"}]}]}`)}
	other := llm.ToolCallData{ID: "other", Name: "communicate", Arguments: json.RawMessage(`{}`)}
	history := []schema.Turn{
		restoreAssistantTurn(other, badJSON, duplicateLabels),
		restoreToolResultsTurn(restoreToolResult("bad-json", "ask_user"), restoreToolResult("bad-sem", "ask_user")),
	}
	pending, isAskRound := deriveRestoredAskPending(history, 0, nil)
	if !isAskRound || len(pending) != 0 {
		t.Fatalf("restored asks = %#v, ask round %v, want an ask round with no questions", pending, isAskRound)
	}
}

// TestDeriveRestoredAskPending_FailedAskPairNeverCollects pins the derivation
// rule that makes the #2057 phantom impossible for every fold interleaving:
// pending questions rebuild exclusively from a tool-results turn carrying a
// completed, non-error ask_user result (a posted question awaiting its
// answer). A failed ask leaves either no results turn at all (its record
// rolled back) or an error placeholder, and the assistant turn alone never
// collects -- so no transcript a rewrite tail can produce resurrects a failed
// ask as pending. Both shapes a failed ask pair can leave behind a fold's
// markers must derive idle and empty.
func TestDeriveRestoredAskPending_FailedAskPairNeverCollects(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	askTurn := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &ask}},
	})
	base := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nsummary\n[END SUMMARY]")),
		schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?")),
		askTurn,
	}
	errorResults := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: "ask1", Name: "ask_user", Content: "interrupted", IsError: true},
		}},
	})

	for name, history := range map[string][]schema.Turn{
		"no-results-turn":   base,
		"error-placeholder": append(append([]schema.Turn{}, base...), errorResults),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pending, isAskRound := deriveRestoredAskPending(history, 0, nil)
			if len(pending) != 0 || isAskRound {
				t.Fatalf("deriveRestoredAskPending = %d pending (isAskRound=%v), want 0: a failed ask has no completed non-error ask_user result to collect from", len(pending), isAskRound)
			}
			if got, _, _ := DeriveRestoredState(history, 0, nil); got != appwire.SessionStateIdle {
				t.Fatalf("DeriveRestoredState = %q, want %q", got, appwire.SessionStateIdle)
			}
		})
	}
}

// TestRoundEntryResolvesAskBoundary_SkipsBookkeepingTurnsToFindTheRealEntry
// covers a RoboRev #1907 round-2 Medium: roundEntryResolvesAskBoundary's
// backward walk only skips TurnAssistant/TurnToolResults on its way to the
// round's entry turn, so a non-decisive bookkeeping turn interleaved between
// them (TurnEnvironment, TurnNotesContext, TurnCheckpoint, TurnSummary,
// TurnModelSwitch, TurnHookCompleted, TurnSystem, or an unrelated non-carrier
// TurnFailure) is misread as the entry itself: turnResolvesAskBoundary's
// default case reports false for every one of these kinds, so the walk stops
// there and reports "did not resolve" even when the REAL entry turn, one
// step further back, is a genuine resolving TurnUserInput. The outer scan
// (deriveRestoredAskPending/DeriveRestoredState) already treats these same
// kinds as transparent pass-through (turnResolvesAskBoundary's own doc: "does
// not resolve... the round it happened to may have posted real content...
// still ahead in the scan"); the entry walk must match it. Builds a minimal
// history with a TurnEnvironment turn sitting between a resolving
// TurnUserInput entry and the round's own TurnAssistant/TurnToolResults pair.
func TestRoundEntryResolvesAskBoundary_SkipsBookkeepingTurnsToFindTheRealEntry(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?")),
		schema.NewTurn(schema.TurnEnvironment, llm.User("cwd: /repo")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("checking the schema")),
		schema.NewTurn(schema.TurnToolResults, llm.User("tool result")),
	}
	if !roundEntryResolvesAskBoundary(history, 3, 0, nil) {
		t.Fatal("roundEntryResolvesAskBoundary = false, want true (the real entry is a resolving TurnUserInput one step past the TurnEnvironment bookkeeping turn)")
	}
}

func TestRoundEntryResolvesAskBoundary_SkipsNonCarrierFailureToFindTheRealEntry(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?")),
		{Kind: schema.TurnFailure, Message: llm.System("provider failed"), Error: &schema.TurnFailureInfo{Message: "provider failed"}},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("checking the schema")),
		schema.NewTurn(schema.TurnToolResults, llm.User("tool result")),
	}
	if !roundEntryResolvesAskBoundary(history, 3, 0, nil) {
		t.Fatal("roundEntryResolvesAskBoundary = false, want true (a non-carrier TurnFailure is transparent bookkeeping before the resolving TurnUserInput entry)")
	}
}

// TestTurnResolvesAskBoundaryRejectsAgentAuthoredInput covers which turns count
// as the person answering a pending question: an input an agent session
// recorded is not a reply, so it cannot settle the ask.
func TestTurnResolvesAskBoundaryRejectsAgentAuthoredInput(t *testing.T) {
	t.Parallel()
	input := func(text string, author schema.TranscriptAuthor, inherited bool) schema.Turn {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
		turn.Authorship = &schema.TranscriptAuthorship{Author: author, Inherited: inherited}
		return turn
	}
	for name, tc := range map[string]struct {
		turn schema.Turn
		want bool
	}{
		"agent authorship": {turn: input("delegated assignment", schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "agent-session"}, false), want: false},
		"human authorship": {turn: input("yes, ship it", schema.TranscriptAuthor{Kind: schema.TranscriptAuthorHuman}, false), want: true},
		"nil authorship":   {turn: schema.NewTurn(schema.TurnUserInput, llm.User("yes, ship it")), want: true},
		// The fork's inherited copy of an unstamped reply is still the reply
		// that settles the ask, on the same predicate replay keeps it by.
		"inherited unknown authorship": {turn: input("yes, ship it", schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}, true), want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := turnResolvesAskBoundary(tc.turn, nil); got != tc.want {
				t.Fatalf("turnResolvesAskBoundary(%s) = %t, want %t", tc.turn.Kind, got, tc.want)
			}
		})
	}
}
