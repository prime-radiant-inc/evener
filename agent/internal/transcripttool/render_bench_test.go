package transcripttool

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// benchOverbudgetTranscript writes a session transcript whose rendered
// markdown exceeds the conversation budget, so a read must drop turns from
// both ends of the window.
func benchOverbudgetTranscript(b *testing.B) (*Sources, error) {
	dir := transcripttest.NewBucket(b)
	sessionID := identifier.MustNewSessionID()
	path := schema.SessionTranscriptPath(dir, sessionID)
	fixed := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		return nil, err
	}
	text := strings.Repeat("turn body ", 70) // ~700 chars per turn
	for i := range 60 {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("turn %d: %s", i, text)))
		turn.Timestamp = fixed
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			_ = w.Close()
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	transcripttest.SaveSessionSpec(b, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: fixed})
	return &Sources{StateDir: dir, SessionID: sessionID}, nil
}

// BenchmarkReadSessionTranscriptBudgetedMarkdown measures a markdown read that
// must shrink an over-budget window. The front shrink used to pay one full
// render per dropped turn; it now probes through the limited writer, which
// stops at the budget.
func BenchmarkReadSessionTranscriptBudgetedMarkdown(b *testing.B) {
	deps, err := benchOverbudgetTranscript(b)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := execReadSessionTranscript(context.Background(), deps, nil); err != nil {
			b.Fatalf("budgeted read: %v", err)
		}
	}
}

// BenchmarkReadSessionTranscriptPagedExpansion measures an expand_turn read
// served page-wise. The reader used to render the full range and then render
// it again with head/tail evidence; the bounded decision now precedes one
// render.
func BenchmarkReadSessionTranscriptPagedExpansion(b *testing.B) {
	deps, err := benchOverbudgetTranscript(b)
	if err != nil {
		b.Fatal(err)
	}
	args := map[string]any{"range": "0-59", "expand_turn": float64(30), "offset_bytes": float64(1), "max_bytes": float64(256)}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := execReadSessionTranscript(context.Background(), deps, args); err != nil {
			b.Fatalf("paged expansion read: %v", err)
		}
	}
}
