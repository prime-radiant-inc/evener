package transcriptview

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestLargestTranscriptExpansionPrefixHandlesUTF8EncodingTransitions(t *testing.T) {
	t.Parallel()
	raw := []byte("€€€")
	envelope := MarkdownEnvelope{
		TranscriptRef: "local:test",
		Format:        FormatMarkdown,
		ContentType:   "text/markdown",
		Meta:          MarkdownMeta{TurnsTotal: 1, TurnsRendered: 1},
		Expansion: &TurnExpansion{
			ExpandTurn: 0,
			TotalBytes: 100,
			Encoding:   "utf8",
			Data:       string(raw),
		},
		Continuation: &TurnContinuation{ExpandTurn: 0, OffsetBytes: len(raw)},
	}
	three := transcriptEnvelopeWithExpansionBytes(envelope, raw[:3])
	encodedThree, err := json.MarshalIndent(three, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	padding := HardCapChars - len(encodedThree)
	if padding <= 0 {
		t.Fatalf("test envelope metadata unexpectedly exceeds cap: %d", len(encodedThree))
	}
	envelope.Content = strings.Repeat("x", padding)

	best, err := largestTranscriptExpansionPrefix(envelope, raw, HardCapChars)
	if err != nil {
		t.Fatalf("size UTF-8 expansion: %v", err)
	}
	if best != 3 {
		t.Fatalf("largest fitting expansion prefix = %d, want 3-byte UTF-8 boundary", best)
	}
}

// TestBoundReadMarkdownEnvelopeWithHint_EscapeHeavyExpansion covers the
// escape-heavy expansion fallback path (lines 1163-1187) where the expansion
// itself exceeds the serialized hard cap after content bounding.
func TestBoundReadMarkdownEnvelopeWithHint_EscapeHeavyExpansion(t *testing.T) {
	t.Parallel()
	// Create raw bytes that are non-UTF8 so the expansion is base64-encoded,
	// which expands 3 bytes -> 4 chars, making it easier to exceed the cap.
	raw := make([]byte, 300000)
	for i := range raw {
		raw[i] = 0xFF // non-UTF8, forces base64 encoding
	}
	expansion := &TurnExpansion{
		ExpandTurn:     1,
		OffsetBytes:    0,
		BytesReturned:  len(raw),
		TotalBytes:     len(raw),
		Representation: transcriptV2JSONLRepresentation,
		Encoding:       "base64",
		Data:           base64.StdEncoding.EncodeToString(raw),
	}
	envelope := MarkdownEnvelope{
		TranscriptRef: "local:abc",
		Format:        "markdown",
		ContentType:   "text/markdown",
		Content:       "some content",
		Meta:          MarkdownMeta{TurnsTotal: 1, TurnsRendered: 1},
		Expansion:     expansion,
	}
	out, err := boundReadMarkdownEnvelopeWithHint(envelope, transcriptExpansionReadHint)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The output should be bounded — either the expansion was shrunk or removed.
	encoded, _ := json.MarshalIndent(out, "", "  ")
	if len(encoded) > HardCapChars {
		t.Fatalf("output exceeds hard cap: %d > %d", len(encoded), HardCapChars)
	}
}

// TestBoundReadMarkdownEnvelopeWithHint_ExpansionDecodeError covers the
// decode error path (lines 1150-1152).
func TestBoundReadMarkdownEnvelopeWithHint_ExpansionDecodeError(t *testing.T) {
	t.Parallel()
	envelope := MarkdownEnvelope{
		TranscriptRef: "local:abc",
		Format:        "markdown",
		ContentType:   "text/markdown",
		Content:       strings.Repeat("x", HardCapChars+1000), // force over-cap
		Meta:          MarkdownMeta{TurnsTotal: 1, TurnsRendered: 1},
		Expansion: &TurnExpansion{
			ExpandTurn:     1,
			OffsetBytes:    0,
			BytesReturned:  10,
			TotalBytes:     10,
			Representation: transcriptV2JSONLRepresentation,
			Encoding:       "base64",
			Data:           "!!!invalid-base64!!!", // invalid base64
		},
	}
	_, err := boundReadMarkdownEnvelopeWithHint(envelope, transcriptExpansionReadHint)
	if err == nil {
		t.Fatal("expected error for invalid base64 expansion")
	}
}

// TestBoundReadMarkdownEnvelopeWithHint_LargeContentNoExpansion covers the
// path where content exceeds the cap and there's no expansion (line 1146).
func TestBoundReadMarkdownEnvelopeWithHint_LargeContentNoExpansion(t *testing.T) {
	t.Parallel()
	envelope := MarkdownEnvelope{
		TranscriptRef: "local:abc",
		Format:        "markdown",
		ContentType:   "text/markdown",
		Content:       strings.Repeat("x", HardCapChars+1000),
		Meta:          MarkdownMeta{TurnsTotal: 1, TurnsRendered: 1},
	}
	out, err := boundReadMarkdownEnvelopeWithHint(envelope, transcriptExpansionReadHint)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Meta.Truncated {
		t.Fatal("expected truncated content")
	}
	encoded, _ := json.MarshalIndent(out, "", "  ")
	if len(encoded) > HardCapChars {
		t.Fatalf("output exceeds hard cap: %d > %d", len(encoded), HardCapChars)
	}
}

// TestBoundReadMarkdownEnvelopeWithHint_FitsAsIs covers the path where
// the envelope fits without any bounding (line 1142-1144).
func TestBoundReadMarkdownEnvelopeWithHint_FitsAsIs(t *testing.T) {
	t.Parallel()
	envelope := MarkdownEnvelope{
		TranscriptRef: "local:abc",
		Format:        "markdown",
		ContentType:   "text/markdown",
		Content:       "short content",
		Meta:          MarkdownMeta{TurnsTotal: 1, TurnsRendered: 1},
	}
	out, err := boundReadMarkdownEnvelopeWithHint(envelope, transcriptExpansionReadHint)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Content != "short content" {
		t.Fatalf("expected content unchanged, got %q", out.Content)
	}
	if out.Meta.Truncated {
		t.Fatal("expected not truncated")
	}
}

// TestBoundReadMarkdownEnvelopeWithHint_BoundedExpansion covers the path
// where content is bounded and expansion fits (lines 1156-1158).
func TestBoundReadMarkdownEnvelopeWithHint_BoundedExpansion(t *testing.T) {
	t.Parallel()
	// Content is large but can be bounded; expansion is small and fits.
	raw := []byte("small expansion data")
	envelope := MarkdownEnvelope{
		TranscriptRef: "local:abc",
		Format:        "markdown",
		ContentType:   "text/markdown",
		Content:       strings.Repeat("x", HardCapChars-1000),
		Meta:          MarkdownMeta{TurnsTotal: 1, TurnsRendered: 1},
		Expansion: &TurnExpansion{
			ExpandTurn:     1,
			OffsetBytes:    0,
			BytesReturned:  len(raw),
			TotalBytes:     len(raw),
			Representation: transcriptV2JSONLRepresentation,
			Encoding:       "utf8",
			Data:           string(raw),
		},
	}
	out, err := boundReadMarkdownEnvelopeWithHint(envelope, transcriptExpansionReadHint)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	encoded, _ := json.MarshalIndent(out, "", "  ")
	if len(encoded) > HardCapChars {
		t.Fatalf("output exceeds hard cap: %d > %d", len(encoded), HardCapChars)
	}
}

// TestTranscriptEnvelopeWithExpansionBytes_NoContinuation covers the
// nil-continuation path when the data reaches the end (line 1314).
func TestTranscriptEnvelopeWithExpansionBytes_NoContinuation(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{
		Expansion: &TurnExpansion{
			ExpandTurn:  1,
			OffsetBytes: 0,
			TotalBytes:  5,
		},
	}
	result := transcriptEnvelopeWithExpansionBytes(env, []byte("hello"))
	if result.Continuation != nil {
		t.Fatal("expected nil continuation when data reaches total")
	}
}

// TestTranscriptEnvelopeWithExpansionBytes_WithContinuation covers the
// continuation path (line 1312).
func TestTranscriptEnvelopeWithExpansionBytes_WithContinuation(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{
		Expansion: &TurnExpansion{
			ExpandTurn:  1,
			OffsetBytes: 0,
			TotalBytes:  100,
		},
	}
	result := transcriptEnvelopeWithExpansionBytes(env, []byte("hello"))
	if result.Continuation == nil {
		t.Fatal("expected continuation when data does not reach total")
	}
	if result.Continuation.OffsetBytes != 5 {
		t.Fatalf("expected continuation offset 5, got %d", result.Continuation.OffsetBytes)
	}
}

// TestTranscriptEnvelopeWithExpansionBytes_NonUTF8 covers the base64 path
// (lines 1305-1308).
func TestTranscriptEnvelopeWithExpansionBytes_NonUTF8(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{
		Expansion: &TurnExpansion{
			ExpandTurn:  1,
			OffsetBytes: 0,
			TotalBytes:  3,
		},
	}
	data := []byte{0xFF, 0xFE, 0xFD}
	result := transcriptEnvelopeWithExpansionBytes(env, data)
	if result.Expansion.Encoding != "base64" {
		t.Fatalf("expected base64 encoding, got %q", result.Expansion.Encoding)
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
