package apptranscript

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestIdleHistoryProjection(t *testing.T) {
	t.Parallel()
	path, plain := transcripttest.SeedIdle(t, t.TempDir(), "projection", schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer")))
	control := filepath.Join(t.TempDir(), "plain.jsonl")
	if err := os.WriteFile(control, plain, 0o600); err != nil {
		t.Fatal(err)
	}
	want := requireItemTurnsFromFile(t, control, testMaxLineBytes, sequentialTestProjector())
	got, err := ItemTurnProjectionFromFile(path, testMaxLineBytes, sequentialTestProjector())
	if err != nil || len(allTurnsItems(want)) != 2 || !reflect.DeepEqual(got.Turns, want) {
		t.Errorf("projection differs from plain history: %d turns: %v", len(got.Turns), err)
	}
	if err := os.Truncate(path, 16); err != nil {
		t.Fatal(err)
	}
	if _, err := ItemTurnProjectionFromFile(path, testMaxLineBytes, sequentialTestProjector()); !errors.Is(err, transcript.ErrArchiveRead) {
		t.Errorf("projection of truncated archive: %v", err)
	}
}
