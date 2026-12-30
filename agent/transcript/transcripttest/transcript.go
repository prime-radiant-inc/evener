// Package transcripttest holds test-support helpers that seed session
// transcripts.
package transcripttest

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// SeedTranscript creates the JSONL transcript file for meta in stateDir
// and writes turns verbatim so restore tests exercise the real decode path.
func SeedTranscript(t *testing.T, stateDir string, meta schema.SessionMeta, turns ...schema.Turn) {
	t.Helper()
	tpath := schema.SessionTranscriptPath(stateDir, meta.ID)
	tw, err := transcript.NewWriter(tpath, transcript.Header{
		SessionID: meta.ID,
		CreatedAt: meta.CreatedAt,
		ProfileID: meta.ProfileID,
		Model:     meta.Model,
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	RecordTurns(t, tw, turns)
}

// RecordTurns writes turns verbatim to tw and closes it.
func RecordTurns(t *testing.T, tw *transcript.Writer, turns []schema.Turn) {
	t.Helper()
	for i, turn := range turns {
		if _, err := tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceVerbatim}); err != nil {
			_ = tw.Close()
			t.Fatalf("record transcript turn %d (%s): %v", i, turn.Kind, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close transcript writer: %v", err)
	}
}

// ReadPersistedEntries reopens the session transcript through the restore path.
func ReadPersistedEntries(t *testing.T, stateDir, sessionID string) []transcript.Entry {
	t.Helper()
	tw, entries, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(stateDir, sessionID), sessionID)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	return entries
}

// Entries wraps turns in transcript entries at consecutive sequence numbers.
func Entries(turns []schema.Turn) []transcript.Entry {
	entries := make([]transcript.Entry, len(turns))
	for i, turn := range turns {
		entries[i] = transcript.Entry{Kind: "entry", Seq: i, Turn: turn}
	}
	return entries
}
