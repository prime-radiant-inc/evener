package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
)

func TestResolvedSessionMetaPrefersTheLiveSession(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	current, absent := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: current})
	deps := &toolDeps{stateDir: dir, sessionID: current, currentMeta: func() schema.SessionMeta {
		return schema.SessionMeta{ID: current, Name: "live"}
	}}
	if meta := resolvedSessionMeta(deps, transcriptPath(dir, current), encodeRef("", current)); meta.Name != "live" {
		t.Errorf("live session meta = %+v", meta)
	}
	if meta := resolvedSessionMeta(deps, transcriptPath(dir, absent), encodeRef("", absent)); meta.ID != absent {
		t.Errorf("fallback meta = %+v, want an ID-only record", meta)
	}
}

// Reading a session transcript answers in the format asked for, markdown by
// default, and refuses a format it does not know.
func TestReadSessionTranscriptAnswersInTheRequestedFormat(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	current := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: current})
	deps := &toolDeps{stateDir: dir, sessionID: current}
	ref := encodeRef("", current)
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
