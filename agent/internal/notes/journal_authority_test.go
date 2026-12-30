package notes_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provider"
)

func savedHumanNoteJournal(t *testing.T, stateDir string) (string, []byte) {
	t.Helper()
	s := newNotesSession(t, stateDir)
	if _, err := s.SetHumanNote("save", "sentinel"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(mutationstore.FilePath(stateDir, s.ID()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mutationstore.Decode(data, s.ID()); err != nil {
		t.Fatalf("unmodified journal: %v", err)
	}
	return s.ID(), data
}

func TestHumanNoteReadAuthorityRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id, data := savedHumanNoteJournal(t, stateDir)
	path := mutationstore.FilePath(stateDir, id)
	data = append([]byte(`{"unknown_notes_state":true,`), data[1:]...)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := agent.ReadCanonicalHumanNote(stateDir, id); err == nil {
		t.Fatal("read helper weakened strict decoding")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, data) {
		t.Fatal("failed read rewrote journal")
	}
}

func TestHumanNoteCleanCutoverDoesNotImportMetadata(t *testing.T) {
	t.Parallel()
	meta := newNotesSession(t, "").Meta()
	meta.HumanNote = "unsupported-old-note"
	stateDir := t.TempDir()
	note, present, err := agent.ReadCanonicalHumanNote(stateDir, meta.ID)
	if err != nil || present || note != "" {
		t.Fatalf("absent authority = %q, %v, %v", note, present, err)
	}
	client, _ := agenttest.OpenAIClient()
	restored, err := agent.RestoreSessionFromMetaWithConfig(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, agent.RestoreSessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if got := restored.Meta().HumanNote; got != "" {
		t.Fatalf("clean cutover imported metadata %q", got)
	}
	if _, err := restored.SetHumanNote("first", ""); err != nil {
		t.Fatal(err)
	}
	note, present, err = agent.ReadCanonicalHumanNote(stateDir, meta.ID)
	if err != nil || !present || note != "" {
		t.Fatalf("explicit empty authority = %q, %v, %v", note, present, err)
	}
}

func TestHumanNoteCleanCutoverRejectsOldJournalFields(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"notes_delivery_pending", "notes_stored_value", "notes_stored_value_set", "notes_inner_steer_id", "notes_adopted_intent"} {
		t.Run(field, func(t *testing.T) {
			stateDir := t.TempDir()
			id, data := savedHumanNoteJournal(t, stateDir)
			path := mutationstore.FilePath(stateDir, id)
			value := `"old"`
			if field == "notes_delivery_pending" || field == "notes_stored_value_set" {
				value = "true"
			}
			start := []byte(`"journal":{"save":{`)
			before, afterRecord, found := bytes.Cut(data, start)
			if !found {
				t.Fatal("saved journal has no save record")
			}
			data = fmt.Appendf(nil, "%s%s%q:%s,%s", before, start, field, value, afterRecord)
			if !json.Valid(data) {
				t.Fatal("invalid journal fixture")
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := mutationstore.New(afero.NewOsFs(), stateDir, id, mutationstore.Faults{}); err == nil || !strings.Contains(err.Error(), field) {
				t.Fatalf("old field %s was not rejected: %v", field, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, data) {
				t.Fatal("rejected journal was reset or migrated")
			}
		})
	}
}
