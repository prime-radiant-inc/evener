package transcriptview

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// TestReadSessionTranscriptPagedExpansionRendersTheTranscriptOnce proves the
// oversized expand_turn read renders the transcript one time. The reader used
// to render the full range first and then render it again with head/tail
// evidence once the expansion's size was known, discarding the first render;
// the bounded decision is made before rendering, so both shapes share one
// render.
func TestReadSessionTranscriptPagedExpansionRendersTheTranscriptOnce(t *testing.T) {
	dir := newBucket(t)
	sessionID := identifier.MustNewSessionID()
	fixed := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var turns []schema.Turn
	for _, text := range []string{"first turn", "second turn", "third turn"} {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
		turn.Timestamp = fixed
		turns = append(turns, turn)
	}
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"}, turns...)

	// The paged path (offset_bytes > 0 with an expansion larger than
	// max_bytes) is the shape that used to render twice.
	var renders int
	orig := renderTranscriptForRead
	renderTranscriptForRead = func(header transcript.Header, entries []transcript.Entry, rangeSpec string, opt renderOpts) (string, readMeta) {
		renders++
		return orig(header, entries, rangeSpec, opt)
	}
	defer func() { renderTranscriptForRead = orig }()

	expand := 1
	path := schema.SessionTranscriptPath(dir, sessionID)
	envelope, err := ReadMarkdownPage(context.Background(), path, dir, "local:"+sessionID, schema.SessionMeta{ID: sessionID, Model: "test-model"}, MarkdownOptions{
		ExpandTurn:  &expand,
		OffsetBytes: 1,
		MaxBytes:    16,
	})
	if err != nil {
		t.Fatalf("paged expansion read: %v", err)
	}
	if renders != 1 {
		t.Fatalf("paged expansion read rendered the transcript %d times, want 1", renders)
	}
	if envelope.Expansion == nil {
		t.Fatal("paged expansion read omitted the expansion")
	}
}
