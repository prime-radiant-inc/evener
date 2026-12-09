package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// benchOverbudgetTranscript writes a session transcript whose rendered
// markdown exceeds the conversation budget, so a read must drop turns from
// both ends of the window.
func benchOverbudgetTranscript(b *testing.B) (*toolDeps, error) {
	dir := newBucket(b)
	sessionID := identifier.MustNewSessionID()
	path := transcriptPath(dir, sessionID)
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
	saveFindMeta(b, dir, findMetaSpec{id: sessionID, updated: fixed})
	return &toolDeps{stateDir: dir, sessionID: sessionID}, nil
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

// TestReadSessionTranscriptPagedExpansionRendersTheTranscriptOnce proves the
// oversized expand_turn read renders the transcript one time. The reader used
// to render the full range first and then render it again with head/tail
// evidence once the expansion's size was known, discarding the first render;
// the bounded decision is made before rendering, so both shapes share one
// render.
func TestReadSessionTranscriptPagedExpansionRendersTheTranscriptOnce(t *testing.T) {
	dir := newBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := transcriptPath(dir, sessionID)
	fixed := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"first turn", "second turn", "third turn"} {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
		turn.Timestamp = fixed
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			_ = w.Close()
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: fixed})

	// The paged path (offset_bytes > 0 with an expansion larger than
	// max_bytes) is the shape that used to render twice.
	var renders int
	orig := renderTranscriptForRead
	renderTranscriptForRead = func(header transcript.Header, entries []transcript.Entry, rangeSpec string, opt renderOpts) (string, readMeta) {
		renders++
		return orig(header, entries, rangeSpec, opt)
	}
	defer func() { renderTranscriptForRead = orig }()

	deps := &toolDeps{stateDir: dir, sessionID: sessionID}
	result := executeReadSessionTranscript(t, deps, map[string]any{
		"expand_turn":  float64(1),
		"offset_bytes": float64(1),
		"max_bytes":    float64(16),
	})
	if result.IsError {
		t.Fatalf("paged expansion read: %s", result.Output)
	}
	if renders != 1 {
		t.Fatalf("paged expansion read rendered the transcript %d times, want 1", renders)
	}

	var envelope struct {
		Expansion *json.RawMessage `json:"expansion"`
	}
	if err := json.Unmarshal([]byte(result.Output), &envelope); err != nil {
		t.Fatalf("decode expansion envelope: %v", err)
	}
	if envelope.Expansion == nil {
		t.Fatal("paged expansion read omitted the expansion")
	}
}
