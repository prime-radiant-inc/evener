package schema

import "testing"

func TestSessionMetaSharedNotesDefaultsEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSessionMeta(dir, SessionMeta{ID: "notesempty1"}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	got, err := LoadSessionMeta(dir, "notesempty1")
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got.HumanNote != "" || got.AgentNote != "" || len(got.SessionURLs) != 0 {
		t.Fatalf("defaults = %+v", got)
	}
}
