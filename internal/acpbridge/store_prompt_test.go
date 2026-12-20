package acpbridge

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestPromptTurnRecordsUserSteeringObservationAndCompletion(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	var records []transcript.Record
	s.SetHistoryHooks(func(r transcript.Record) { records = append(records, r) }, func(int64, *appwire.ConversationProvenanceState) {})

	if err := s.BeginPromptTurn("turn_m1"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	user := schema.NewTurn(schema.TurnUserInput, llm.User("hello"))
	user.ClientMutationID = "start-1"
	user.StableTurnID = "turn_m1"
	if err := s.RecordPromptTurn(user); err != nil {
		t.Fatalf("RecordPromptTurn user: %v", err)
	}
	steer := schema.NewTurn(schema.TurnSteering, llm.User("redirect"))
	steer.ClientMutationID = "steer-1"
	steer.StableTurnID = "turn_m2"
	steer.OwningTurnID = "turn_m1"
	if err := s.RecordPromptTurn(steer); err != nil {
		t.Fatalf("RecordPromptTurn steering: %v", err)
	}
	if err := s.Append("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer"))); err != nil {
		t.Fatalf("Append during prompt turn: %v", err)
	}
	if err := s.FinishPromptTurn("turn_m1", StatusCompleted, "end_turn"); err != nil {
		t.Fatalf("FinishPromptTurn: %v", err)
	}
	if len(records) != 4 {
		t.Fatalf("records = %d, want user, steering, assistant, completion", len(records))
	}
	if records[0].Turn.Kind != schema.TurnUserInput || records[1].Turn.Kind != schema.TurnSteering ||
		records[2].Turn.Kind != schema.TurnAssistant || records[3].Turn.Kind != schema.TurnCompletion {
		t.Fatalf("record kinds = %v", []schema.TurnKind{records[0].Turn.Kind, records[1].Turn.Kind, records[2].Turn.Kind, records[3].Turn.Kind})
	}
	if records[3].Turn.Completion == nil || records[3].Turn.Completion.Status != schema.TurnCompleted {
		t.Fatalf("completion record = %+v, want completed", records[3].Turn)
	}
	meta, err := schema.LoadSessionMeta(dir, "thread")
	if err != nil || meta.TurnCount != 1 || meta.AcceptedInputTurns != 1 {
		t.Fatalf("meta after prompt turn = %+v err=%v, want one counted turn", meta, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openStore(t, dir)
	idx := reopened.TranscriptMutationIndex()
	start, ok := idx.Turns["start-1"]
	if !ok || !start.User || start.StableTurnID != "turn_m1" {
		t.Fatalf("start transcript mark = %+v ok=%t, want user row for turn_m1", start, ok)
	}
	steered, ok := idx.Turns["steer-1"]
	if !ok || !steered.Steering || steered.StableTurnID != "turn_m2" {
		t.Fatalf("steering transcript mark = %+v ok=%t, want steering row for turn_m2", steered, ok)
	}
	completion, ok := idx.Completions["turn_m1"]
	if !ok || completion.Status != schema.TurnCompleted {
		t.Fatalf("completion mark = %+v ok=%t, want completed", completion, ok)
	}
}

func TestFinishPromptTurnUncertainCarriesExplanation(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	var records []transcript.Record
	s.SetHistoryHooks(func(r transcript.Record) { records = append(records, r) }, func(int64, *appwire.ConversationProvenanceState) {})
	if err := s.BeginPromptTurn("turn_m1"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	if err := s.FinishPromptTurn("turn_m1", StatusUncertain, "owner stopped after dispatch became possible"); err != nil {
		t.Fatalf("FinishPromptTurn uncertain: %v", err)
	}
	if len(records) != 1 || records[0].Turn.Kind != schema.TurnCompletion || records[0].Turn.Completion == nil {
		t.Fatalf("records = %+v, want one completion row", records)
	}
	if records[0].Turn.Completion.Status != schema.TurnInterrupted || records[0].Turn.Message.Text() == "" {
		t.Fatalf("uncertain completion = %+v, want interrupted with explanation", records[0].Turn)
	}
	if err := s.FinishPromptTurn("turn_m1", StatusCompleted, "end_turn"); err == nil {
		t.Fatal("finishing an already finished prompt turn succeeded")
	}
}
