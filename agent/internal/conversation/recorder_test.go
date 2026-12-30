package conversation

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestTurnRecorderPreservesFoldPositionsAcrossARefusal(t *testing.T) {
	t.Parallel()
	var recorder Recorder
	turn := schema.NewTurn(schema.TurnUserInput, llm.User("first"))
	recorder.LogPair(turn)
	boundary := recorder.Position()
	recorder.DiscardPair()
	recorder.LogPair(schema.NewTurn(schema.TurnSteering, llm.User("second")))
	recorder.NoteRecord(transcript.Record{Recorded: true, Ordinal: 9})
	recorder.SettlePair()
	if tail := recorder.Tail(boundary); len(tail) != 1 || !tail[0].Recorded() || tail[0].Ordinal() != 9 || tail[0].form != nil {
		t.Fatalf("record after an in-flight refusal: %+v", tail)
	}
	recorder.Prune()
	if recorder.Position() != boundary+1 || len(recorder.Tail(boundary)) != 0 {
		t.Fatalf("pruned position = %d, tail = %+v", recorder.Position(), recorder.Tail(boundary))
	}
}

func TestTurnHistoryOnlyStampsMatchingMessages(t *testing.T) {
	t.Parallel()
	live := schema.NewTurn(schema.TurnUserInput, llm.User("live"))
	history := History{live}
	var recorder Recorder
	recorder.NoteRecord(transcript.Record{Recorded: true, Offset: 30, Length: 50})
	recorder.StampStored(history, 0, llm.User("projection"))
	if history[0].Stored != nil {
		t.Fatal("a projected message must stay resident")
	}
	recorder.StampStored(history, 0, live.Message)
	if stored := history[0].Stored; stored == nil || stored.Offset != 30 || stored.Length != 50 {
		t.Fatalf("matching message lost its range: %+v", stored)
	}
}
