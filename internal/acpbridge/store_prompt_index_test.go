package acpbridge

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestTranscriptMutationIndexTracksLivePromptWrites(t *testing.T) {
	s := openStore(t, t.TempDir())
	if err := s.BeginPromptTurn("turn_live"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	user := schema.NewTurn(schema.TurnUserInput, llm.User("hello"))
	user.ClientMutationID = "start-live"
	user.StableTurnID = "turn_live"
	if err := s.RecordPromptTurn(user); err != nil {
		t.Fatalf("RecordPromptTurn user: %v", err)
	}
	steer := schema.NewTurn(schema.TurnSteering, llm.User("redirect"))
	steer.ClientMutationID = "steer-live"
	steer.StableTurnID = "turn_steer"
	steer.OwningTurnID = "turn_live"
	if err := s.RecordPromptTurn(steer); err != nil {
		t.Fatalf("RecordPromptTurn steering: %v", err)
	}
	if err := s.FinishPromptTurn("turn_live", StatusInterrupted, "stopped"); err != nil {
		t.Fatalf("FinishPromptTurn: %v", err)
	}
	index := s.TranscriptMutationIndex()
	if mark, ok := index.Turns["start-live"]; !ok || !mark.User || mark.TurnID != "turn_live" {
		t.Fatalf("live user mark = %+v ok=%t", mark, ok)
	}
	if mark, ok := index.Turns["steer-live"]; !ok || !mark.Steering || mark.TurnID != "turn_live" || mark.StableTurnID != "turn_steer" {
		t.Fatalf("live steering mark = %+v ok=%t", mark, ok)
	}
	if completion, ok := index.Completions["turn_live"]; !ok || completion.Status != schema.TurnInterrupted {
		t.Fatalf("live completion = %+v ok=%t", completion, ok)
	}
}
