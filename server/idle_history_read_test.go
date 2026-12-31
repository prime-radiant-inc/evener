package server

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestIdleRecordedRange(t *testing.T) {
	t.Parallel()
	// The gap begins in the first frame and ends in the next.
	path, plain := transcripttest.SeedIdle(t, t.TempDir(), "range", schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("x", 4<<20))))
	start := int64(bytes.LastIndexByte(plain[:len(plain)-1], '\n') + 1)
	end := int64(len(plain))
	h := &threadHistory{historyPublication: &historyPublication{}, path: path}
	if got, err := h.RecordedLength(); err != nil || got != end {
		t.Errorf("recorded length %d, want %d: %v", got, end, err)
	}
	if got, err := h.captureBoundary(); err != nil || got != end {
		t.Errorf("recovery boundary %d, want %d: %v", got, end, err)
	}
	if header, err := transcriptHeader(path, transcript.DefaultMaxLineBytes); err != nil || header.SessionID != "range" {
		t.Errorf("header identity: %v", err)
	}
	gap := overlayGap{offset: start, ordinal: 2}
	records, next, err := readRecordedEntries(path, gap, end)
	if err != nil || len(records) != 1 || next != 3 || records[0].Offset != start || records[0].Length != end-start || records[0].Ordinal != 2 {
		t.Errorf("gap read: %d records, next %d: %v", len(records), next, err)
	}
	archive, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	archive[len(archive)-1] ^= 1
	if err := os.WriteFile(path, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	if records, _, err := readRecordedEntries(path, gap, end); !errors.Is(err, transcript.ErrArchiveRead) || len(records) != 0 {
		t.Errorf("damaged range returned %d records: %v", len(records), err)
	}
}
