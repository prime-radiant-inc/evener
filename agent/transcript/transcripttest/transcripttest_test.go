package transcripttest

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestSeedTranscriptWritesHeaderAndTurnsInOrder(t *testing.T) {
	stateDir := t.TempDir()
	created := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)
	meta := schema.SessionMeta{ID: "sess-seed", CreatedAt: created, ProfileID: "openai", Model: "gpt-5.2"}
	first := schema.NewTurn(schema.TurnUserInput, llm.User("first"))
	first.Timestamp = time.Date(2026, 5, 4, 3, 2, 2, 0, time.UTC)
	second := schema.NewTurn(schema.TurnAssistant, llm.Assistant("second"))
	second.Timestamp = time.Date(2026, 5, 4, 3, 2, 3, 0, time.UTC)

	SeedTranscript(t, stateDir, meta, first, second)

	f, err := os.Open(schema.SessionTranscriptPath(stateDir, meta.ID))
	if err != nil {
		t.Fatalf("open seeded transcript: %v", err)
	}
	defer f.Close()
	var got []schema.Turn
	result, err := transcript.Scan(context.Background(), f, 0, func(_ []byte, entry transcript.Entry) error {
		got = append(got, entry.Turn)
		return nil
	})
	if err != nil {
		t.Fatalf("scan seeded transcript: %v", err)
	}
	if result.Header.SessionID != meta.ID || !result.Header.CreatedAt.Equal(meta.CreatedAt) ||
		result.Header.ProfileID != meta.ProfileID || result.Header.Model != meta.Model {
		t.Fatalf("seeded header = %+v, want session %q created %v profile %q model %q",
			result.Header, meta.ID, meta.CreatedAt, meta.ProfileID, meta.Model)
	}
	want := []schema.Turn{first, second}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("seeded turns = %+v, want %+v", got, want)
	}
}

func TestSeedTranscriptMatchesBaseWriterBytes(t *testing.T) {
	seededDir := t.TempDir()
	baseDir := t.TempDir()
	created := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)
	meta := schema.SessionMeta{ID: "sess-bytes", CreatedAt: created, ProfileID: "openai", Model: "gpt-5.2"}
	first := schema.NewTurn(schema.TurnUserInput, llm.User("first"))
	first.Timestamp = time.Date(2026, 5, 4, 3, 2, 2, 0, time.UTC)
	second := schema.NewTurn(schema.TurnAssistant, llm.Assistant("second"))
	second.Timestamp = time.Date(2026, 5, 4, 3, 2, 3, 0, time.UTC)

	SeedTranscript(t, seededDir, meta, first, second)

	tw, err := transcript.NewWriter(schema.SessionTranscriptPath(baseDir, meta.ID), transcript.Header{
		SessionID: meta.ID,
		CreatedAt: meta.CreatedAt,
		ProfileID: meta.ProfileID,
		Model:     meta.Model,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	for _, turn := range []schema.Turn{first, second} {
		if _, err := tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceVerbatim}); err != nil {
			_ = tw.Close()
			t.Fatalf("Record: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	seeded, err := os.ReadFile(schema.SessionTranscriptPath(seededDir, meta.ID))
	if err != nil {
		t.Fatalf("read seeded transcript: %v", err)
	}
	base, err := os.ReadFile(schema.SessionTranscriptPath(baseDir, meta.ID))
	if err != nil {
		t.Fatalf("read base transcript: %v", err)
	}
	if !bytes.Equal(seeded, base) {
		t.Fatalf("seeded transcript bytes = %q, want base bytes %q", seeded, base)
	}
}

func TestRecordTurnsWritesTurnsInOrder(t *testing.T) {
	path := schema.SessionTranscriptPath(t.TempDir(), "sess-close")
	tw, err := transcript.NewWriter(path, transcript.Header{SessionID: "sess-close", Model: "m"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("question")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer")),
	}
	RecordTurns(t, tw, turns)
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	defer f.Close()
	var got []schema.Turn
	if _, err := transcript.Scan(context.Background(), f, 0, func(_ []byte, entry transcript.Entry) error {
		got = append(got, entry.Turn)
		return nil
	}); err != nil {
		t.Fatalf("scan transcript: %v", err)
	}
	if !reflect.DeepEqual(got, turns) {
		t.Fatalf("recorded turns = %+v, want %+v", got, turns)
	}
}
