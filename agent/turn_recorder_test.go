package agent

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestTurnRecorderPreservesFoldPositionsAcrossARefusal(t *testing.T) {
	t.Parallel()
	var recorder turnRecorder
	turn := schema.NewTurn(schema.TurnUserInput, llm.User("first"))
	recorder.logPair(turn)
	boundary := recorder.position()
	recorder.discardPair()
	recorder.logPair(schema.NewTurn(schema.TurnSteering, llm.User("second")))
	recorder.noteRecord(transcript.Record{Recorded: true, Ordinal: 9})
	recorder.settlePair()
	if tail := recorder.tail(boundary); len(tail) != 1 || !tail[0].recorded || tail[0].ordinal != 9 || tail[0].form != nil {
		t.Fatalf("record after an in-flight refusal: %+v", tail)
	}
	recorder.prune()
	if recorder.position() != boundary+1 || len(recorder.tail(boundary)) != 0 {
		t.Fatalf("pruned position = %d, tail = %+v", recorder.position(), recorder.tail(boundary))
	}
}

func TestTurnHistoryOnlyStampsMatchingMessages(t *testing.T) {
	t.Parallel()
	live := schema.NewTurn(schema.TurnUserInput, llm.User("live"))
	history := turnHistory{live}
	record := recordedOrdinal{recorded: true, offset: 30, length: 50}
	history.stampStored(0, llm.User("projection"), record)
	if history[0].Stored != nil {
		t.Fatal("a projected message must stay resident")
	}
	history.stampStored(0, live.Message, record)
	if stored := history[0].Stored; stored == nil || stored.Offset != 30 || stored.Length != 50 {
		t.Fatalf("matching message lost its range: %+v", stored)
	}
}
