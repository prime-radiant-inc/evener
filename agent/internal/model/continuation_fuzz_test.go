//go:build evenerfuzz

package model

import (
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func FuzzResponsesContinuationEligibility(f *testing.F) {
	f.Add([]byte{0})
	f.Add([]byte{1, 1, 0, 0})
	f.Add([]byte{1, 1, 2, 1, 1})
	f.Add([]byte{1, 0, 4, 2, 3, 5})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64 {
			data = data[:64]
		}
		next := func(i int) byte {
			if len(data) == 0 {
				return 0
			}
			return data[i%len(data)]
		}

		history := make([]schema.Turn, 0, 10)
		if next(0)&1 != 0 {
			history = append(history, schema.Turn{Kind: schema.TurnCheckpoint})
		}
		anchor := schema.Turn{
			Kind:                            schema.TurnAssistant,
			Message:                         llm.Assistant("anchor"),
			Timestamp:                       time.Unix(int64(next(1)), 0).UTC(),
			ResponseID:                      "resp",
			ResponseIDHash:                  "hash",
			ResponseEndpoint:                "endpoint",
			ResponseStorageScopeFingerprint: "scope",
			ResponseRequestFingerprint:      "request",
			ResponseContextMarker:           responseContextMarkerV2,
		}
		callID := strings.TrimSpace(string(data))
		if callID == "" {
			callID = "call"
		}
		anchor.Message.Content = append(anchor.Message.Content, llm.ContentPart{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: callID, Name: "tool"},
		})
		if next(2)&1 != 0 {
			anchor.ResponseIDHash = ""
		}
		history = append(history, anchor)

		for i := 3; i < len(data) && len(history) < 10; i++ {
			switch next(i) % 6 {
			case 0:
				history = append(history, schema.Turn{Kind: schema.TurnUserInput, Message: llm.User(string(data[:i]))})
			case 1:
				history = append(history, schema.Turn{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed(callID, "tool", "ok", false)})
			case 2:
				history = append(history, schema.Turn{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("orphan", "tool", "bad", true)})
			case 3:
				history = append(history, schema.Turn{Kind: schema.TurnSteering, Message: llm.User("steer")})
			case 4:
				history = append(history, schema.Turn{Kind: schema.TurnUserInput, Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentImage}}}})
			case 5:
				history = append(history, schema.Turn{Kind: schema.TurnSummary})
			}
		}

		systemPromptAsUser := next(3)&4 != 0
		candidate, decision := SelectContinuationAnchor(systemPromptAsUser, history)
		candidate2, decision2 := SelectContinuationAnchor(systemPromptAsUser, append([]schema.Turn(nil), history...))
		if decision != decision2 || candidate.TurnIndex != candidate2.TurnIndex || len(candidate.Delta) != len(candidate2.Delta) {
			t.Fatalf("continuation selection is not deterministic: (%+v,%+v) vs (%+v,%+v)", candidate, decision, candidate2, decision2)
		}
		if decision.HistoryMode == llm.HistoryModeResponsesDelta {
			if decision.Reason != "continuation_anchor_candidate" || candidate.TurnIndex < 0 || candidate.TurnIndex >= len(history) || len(candidate.Delta) == 0 {
				t.Fatalf("invalid delta decision: candidate=%+v decision=%+v history=%d", candidate, decision, len(history))
			}
		}

		reservation := ReserveContinuationHistory(history)
		if !reservation.StillCurrent(history) {
			t.Fatal("fresh history reservation must still be current")
		}
		changed := append([]schema.Turn(nil), history...)
		changed = append(changed, schema.Turn{Kind: schema.TurnUserInput})
		if reservation.StillCurrent(changed) {
			t.Fatal("reservation must reject a changed history length")
		}
	})
}
