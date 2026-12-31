package doctor

import (
	"context"
	"errors"
	"os"
	"testing"

	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestListSessionsIdleHistory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := stateHomeBucket(base, hash1)
	id := newSessionsTestSID(t)
	path, plain := transcripttest.SeedIdle(t, root, id)
	if err := schema.SaveSessionMeta(root, schema.SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	archive, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, generation os.FileInfo) {
		t.Helper()
		res, err := ListSessions(ctx, base, SessionsOpts{})
		if err != nil || len(res.Sessions) != 1 || len(res.Unreadable) != 0 {
			t.Fatalf("sessions: %d, unreadable: %+v, err: %v", len(res.Sessions), res.Unreadable, err)
		}
		row := res.Sessions[0]
		if row.SessionID != id || row.TranscriptBytes != int64(len(plain)) || !row.LastActivity.Equal(generation.ModTime()) {
			t.Errorf("row %s: %d bytes at %v, want %s: %d bytes at %v", row.SessionID, row.TranscriptBytes, row.LastActivity, id, len(plain), generation.ModTime())
		}
	}
	check(t.Context(), archive)
	ctx := filecheck.With(t.Context(), func(name string, f *os.File) error {
		if name != path {
			return nil
		}
		if err := os.Rename(path, path+".moved"); err != nil {
			return err
		}
		return os.WriteFile(path, plain, 0o600)
	})
	check(ctx, archive)
	restored, err := os.Stat(path)
	if err != nil || os.SameFile(archive, restored) {
		t.Fatalf("restore: %v", err)
	}
	check(t.Context(), restored)
}

func TestIdleDoctorWindow(t *testing.T) {
	t.Parallel()
	path, _ := transcripttest.SeedIdle(t, t.TempDir(), "doctor", schema.NewTurn(schema.TurnAssistant, llm.Assistant("final")))
	var checked *os.File
	ctx := filecheck.With(t.Context(), func(name string, f *os.File) error {
		checked = f
		return os.Rename(name, name+".moved")
	})
	window, ok, err := loadTranscriptWindow(ctx, path, "last:1")
	if err != nil || !ok || window.total != 2 || window.rendered != 1 || len(window.entries) != 1 || window.entries[0].Turn.Kind != schema.TurnAssistant {
		t.Errorf("window: %d entries of %d, %v, %v", len(window.entries), window.total, ok, err)
	}
	if _, err := checked.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("descriptor after range: %v", err)
	}
	path += ".moved"
	row, _, err := loadSessionRowTranscript(ctx, path, "")
	if err != nil || row.Header.SessionID != "doctor" || len(row.Entries) != 2 {
		t.Errorf("row after rename: %d entries, %v", len(row.Entries), err)
	}
	if _, err := checked.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("descriptor after row: %v", err)
	}
	if err := os.Truncate(path+".moved", 16); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadTranscriptWindow(ctx, path+".moved", "last:1"); !errors.Is(err, transcript.ErrArchiveRead) {
		t.Errorf("corrupt archive: %v", err)
	}
	if _, err := checked.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("descriptor after error: %v", err)
	}
}
