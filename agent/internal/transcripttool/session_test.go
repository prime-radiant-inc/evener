package transcripttool

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
)

func TestBucketAndSessionFromPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path    string
		bucket  string
		session string
	}{
		{"/state/bucket/sessions/abc.transcript.jsonl", "/state/bucket", "abc"},
		{"/tmp/evener/sessions/xyz123.transcript.jsonl", "/tmp/evener", "xyz123"},
	}
	for _, tc := range tests {
		bucket, session := bucketAndSessionFromPath(tc.path)
		if bucket != tc.bucket {
			t.Errorf("bucket = %q, want %q", bucket, tc.bucket)
		}
		if session != tc.session {
			t.Errorf("session = %q, want %q", session, tc.session)
		}
	}
}

func TestResolvedSessionMetaCurrentSession(t *testing.T) {
	t.Parallel()
	expectedMeta := schema.SessionMeta{ID: "current_session"}
	deps := &Sources{
		SessionID:   "current_session",
		CurrentMeta: func() schema.SessionMeta { return expectedMeta },
	}
	ref := bucketref.RefFor("", "current_session")
	meta := resolvedSessionMeta(deps, "/state/sessions/current_session.transcript.jsonl", ref)
	if meta.ID != "current_session" {
		t.Fatalf("meta.ID = %q", meta.ID)
	}
}

func TestResolvedSessionMetaNoCurrentMeta(t *testing.T) {
	t.Parallel()
	deps := &Sources{SessionID: "other_session"}
	// Non-current session ref, no meta.json — should degrade to zero meta with ID from path
	meta := resolvedSessionMeta(deps, "/nonexistent/sessions/xyz.transcript.jsonl", "local:xyz")
	if meta.ID != "xyz" {
		t.Fatalf("meta.ID = %q, want xyz", meta.ID)
	}
}

func TestResolvedSessionMetaNilDeps(t *testing.T) {
	t.Parallel()
	// resolvedSessionMeta dereferences deps, so passing nil panics.
	// Use an empty Sources with no currentMeta to test the fallback path.
	deps := &Sources{}
	meta := resolvedSessionMeta(deps, "/nonexistent/sessions/abc.transcript.jsonl", "local:abc")
	if meta.ID != "abc" {
		t.Fatalf("meta.ID = %q, want abc", meta.ID)
	}
}

func TestParseReadSessionTranscriptArgs(t *testing.T) {
	t.Parallel()
	t.Run("default markdown", func(t *testing.T) {
		args := map[string]any{"transcript_ref": "local:abc"}
		parsed, err := parseReadSessionTranscriptArgs(args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Format != "markdown" {
			t.Fatalf("format = %q, want markdown", parsed.Format)
		}
	})
	t.Run("format outline", func(t *testing.T) {
		parsed, err := parseReadSessionTranscriptArgs(map[string]any{"transcript_ref": "local:abc", "format": "outline"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Format != "outline" {
			t.Fatalf("format = %q", parsed.Format)
		}
	})
	t.Run("format jsonl", func(t *testing.T) {
		parsed, err := parseReadSessionTranscriptArgs(map[string]any{"transcript_ref": "local:abc", "format": "jsonl"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Format != "jsonl" {
			t.Fatalf("format = %q", parsed.Format)
		}
	})
	t.Run("unknown format", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"transcript_ref": "local:abc", "format": "xml"})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") || !strings.Contains(err.Error(), `"xml"`) {
			t.Fatalf("expected format error, got %v", err)
		}
	})
	t.Run("expand_turn negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(-1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: expand_turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("expand_turn with non-markdown", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"format": "outline", "expand_turn": float64(1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: expand_turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("offset_bytes without expanding", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"offset_bytes": float64(10)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: offset_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("offset_bytes negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "offset_bytes": float64(-1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: offset_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes without expanding", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"max_bytes": float64(100)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(-1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes zero", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(0)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes too large", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(transcriptview.MaxExpansionBytes + 1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes valid with expand_turn", func(t *testing.T) {
		parsed, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(1024)})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.MaxBytes != 1024 {
			t.Fatalf("max_bytes = %d", parsed.MaxBytes)
		}
	})
	t.Run("offset_bytes valid with expand_turn", func(t *testing.T) {
		parsed, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "offset_bytes": float64(100)})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.OffsetBytes != 100 {
			t.Fatalf("offset_bytes = %d", parsed.OffsetBytes)
		}
	})
}

func TestReadSessionTranscriptArgs(t *testing.T) {
	t.Parallel()
	args := readSessionTranscriptArgs{
		TranscriptRef: "local:abc",
		Format:        "markdown",
		Range:         "1-5",
		OffsetBytes:   100,
		MaxBytes:      1024,
	}
	if args.TranscriptRef != "local:abc" {
		t.Fatalf("ref = %q", args.TranscriptRef)
	}
}

func TestParseReadSessionTranscriptArgsExpandTurnValid(t *testing.T) {
	t.Parallel()
	expand := 2
	parsed, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(2)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ExpandTurn == nil || *parsed.ExpandTurn != 2 {
		t.Fatalf("expand_turn = %v, want 2", parsed.ExpandTurn)
	}
	_ = expand
}

func TestParseReadSessionTranscriptArgsWhitespaceTrimmingTranscript(t *testing.T) {
	t.Parallel()
	parsed, err := parseReadSessionTranscriptArgs(map[string]any{
		"transcript_ref": "  local:abc  ",
		"format":         "  markdown  ",
		"range":          "  1-5  ",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.TranscriptRef != "local:abc" {
		t.Fatalf("ref = %q", parsed.TranscriptRef)
	}
	if parsed.Format != "markdown" {
		t.Fatalf("format = %q", parsed.Format)
	}
	if parsed.Range != "1-5" {
		t.Fatalf("range = %q", parsed.Range)
	}
}

func TestParseReadSessionTranscriptArgsExpandTurnWithMarkdown(t *testing.T) {
	t.Parallel()
	parsed, err := parseReadSessionTranscriptArgs(map[string]any{
		"format":      "markdown",
		"expand_turn": float64(3),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ExpandTurn == nil || *parsed.ExpandTurn != 3 {
		t.Fatalf("expand_turn = %v", parsed.ExpandTurn)
	}
}

func TestResolvedSessionMetaPrefersTheLiveSession(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	current, absent := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: current})
	deps := &Sources{StateDir: dir, SessionID: current, CurrentMeta: func() schema.SessionMeta {
		return schema.SessionMeta{ID: current, Name: "live"}
	}}
	if meta := resolvedSessionMeta(deps, schema.SessionTranscriptPath(dir, current), bucketref.RefFor("", current)); meta.Name != "live" {
		t.Errorf("live session meta = %+v", meta)
	}
	if meta := resolvedSessionMeta(deps, schema.SessionTranscriptPath(dir, absent), bucketref.RefFor("", absent)); meta.ID != absent {
		t.Errorf("fallback meta = %+v, want an ID-only record", meta)
	}
}

// Reading a session transcript answers in the format asked for, markdown by
// default, and refuses a format it does not know.
func TestReadSessionTranscriptAnswersInTheRequestedFormat(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	current := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: current})
	deps := &Sources{StateDir: dir, SessionID: current}
	ref := bucketref.RefFor("", current)
	read := func(format string) any {
		t.Helper()
		got, err := execReadSessionTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "format": format})
		if err != nil {
			t.Fatalf("format %q: %v", format, err)
		}
		return got
	}

	for _, format := range []string{"", transcriptview.FormatMarkdown} {
		envelope, ok := read(format).(transcriptview.MarkdownEnvelope)
		if !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatMarkdown || envelope.Meta.TurnsTotal != 0 || envelope.Content == "" {
			t.Errorf("format %q envelope = %#v", format, envelope)
		}
	}
	if envelope, ok := read(transcriptview.FormatOutline).(transcriptview.OutlineEnvelope); !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatOutline || envelope.TurnsTotal != 0 {
		t.Errorf("outline envelope = %#v", envelope)
	}
	if envelope, ok := read(transcriptview.FormatJSONL).(transcriptview.RawEnvelope); !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatJSONL || envelope.Meta.LinesReturned != 1 {
		t.Errorf("jsonl envelope = %#v", envelope)
	}
	if _, err := execReadSessionTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "format": "future"}); err == nil {
		t.Error("an unknown format was accepted")
	}
}
