package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestSetAgentNoteStoresSeparately(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	if _, changed := s.setAgentNote("agent work"); !changed {
		t.Fatalf("agent set not reported as change")
	}
	human, agent := s.notesSnapshot()
	if human != "" || agent != "agent work" {
		t.Fatalf("notes = %q, %q; want empty human, agent stored", human, agent)
	}
}

func assertNoControls(t *testing.T, surface, text string) {
	t.Helper()
	for _, r := range text {
		if unicode.IsControl(r) {
			t.Fatalf("%s = %q carries control rune %U", surface, text, r)
		}
	}
}

func TestStoredNoteSurfacesCarryNoTerminalControls(t *testing.T) {
	t.Parallel()
	const payload = "\x1b]0;owned\x07note\u009b31m\x7f"

	t.Run("human note", func(t *testing.T) {
		s := newNotesToolSession(t)
		response, err := s.SetHumanNote("outer-controls", payload)
		if err != nil {
			t.Fatalf("SetHumanNote: %v", err)
		}
		assertNoControls(t, "stored human note", response.Note)
		canonical, _ := s.notesSnapshot()
		assertNoControls(t, "canonical human note", canonical)
		queue := s.SteeringQueueSnapshot()
		if len(queue) != 1 {
			t.Fatalf("steering queue length = %d, want 1", len(queue))
		}
		assertNoControls(t, "human-note steering text", queue[0].Text)
		if !strings.Contains(response.Note, "note") {
			t.Fatalf("stored human note %q lost the printable part of the input", response.Note)
		}
	})

	t.Run("agent note", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		stored, changed := s.setAgentNote(payload)
		if !changed {
			t.Fatal("setAgentNote reported no change")
		}
		assertNoControls(t, "stored agent note", stored)
		if !strings.Contains(stored, "note") {
			t.Fatalf("stored agent note %q lost the printable part of the input", stored)
		}
	})

	t.Run("URL label", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		entry, err := s.addSessionURL("https://x.test/y", payload)
		if err != nil {
			t.Fatalf("addSessionURL: %v", err)
		}
		assertNoControls(t, "stored URL label", entry.Label)
		if !strings.Contains(entry.Label, "note") {
			t.Fatalf("stored URL label %q lost the printable part of the input", entry.Label)
		}
	})

	t.Run("web URL", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		entry, err := s.addSessionURL("https://x.test/\x1b]0;owned\x07", "")
		if err != nil {
			// Rejecting the URL outright is an equally safe outcome; what must
			// never happen is a stored value that carries the sequence.
			return
		}
		assertNoControls(t, "stored web URL", entry.URL)
	})

	t.Run("file path", func(t *testing.T) {
		s := newTestNotesSession(t, "/tmp/proj")
		entry, err := s.addSessionURL("a\x1bb.md", "")
		if err != nil {
			return
		}
		assertNoControls(t, "stored file URL", entry.URL)
	})
}

// The load boundary must also clean legacy notes and labels persisted raw.
func TestRestoredLegacyNotesCarryNoTerminalControls(t *testing.T) {
	t.Parallel()
	const payload = "\x1b]0;owned\x07note\u009b31m\u0085\x7f"
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()

	meta := schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "test",
		Model:     "gpt-5.2",
		AgentNote: payload,
		SessionURLs: []schema.SessionURL{{
			ID:    "u\x1b1",
			URL:   "https://x.test/a\u0085b\u009b31m",
			Label: payload,
		}},
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	// Human notes are canonical in the journal, independently of metadata.
	store, err := newClientMutationStore(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		note := payload
		snapshot.HumanNote = &note
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	client, _ := agenttest.OpenAIClient(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	restored := sess.Meta()
	assertNoControls(t, "restored agent note", restored.AgentNote)
	assertNoControls(t, "restored human note", restored.HumanNote)
	if !strings.Contains(restored.AgentNote, "note") {
		t.Fatalf("restored agent note %q lost its printable text", restored.AgentNote)
	}
	if len(restored.SessionURLs) != 1 {
		t.Fatalf("restored URL list = %d entries, want 1", len(restored.SessionURLs))
	}
	assertNoControls(t, "restored URL", restored.SessionURLs[0].URL)
	assertNoControls(t, "restored URL id", restored.SessionURLs[0].ID)
	assertNoControls(t, "restored URL label", restored.SessionURLs[0].Label)

	human, agentNote, urls, _ := sess.notesProjectionSnapshot()
	assertNoControls(t, "projection human note", human)
	assertNoControls(t, "projection agent note", agentNote)
	for _, entry := range urls {
		assertNoControls(t, "projection URL", entry.URL)
		assertNoControls(t, "projection URL id", entry.ID)
		assertNoControls(t, "projection URL label", entry.Label)
	}

	// The two disk readers the hub uses must hand back clean text as well: the
	// roster reads the file directly and never goes through a Session.
	if note, _, err := ReadCanonicalHumanNote(stateDir, sessionID); err != nil {
		t.Fatalf("ReadCanonicalHumanNote: %v", err)
	} else {
		assertNoControls(t, "strict reader note", note)
	}
	if note, present, err := ReadPersistedHumanNote(stateDir, sessionID); err != nil || !present {
		t.Fatalf("ReadPersistedHumanNote = (%q, %v, %v), want a present note", note, present, err)
	} else {
		assertNoControls(t, "light reader note", note)
	}
}

func TestReplayedLegacyHumanNoteIsSanitized(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	const payload = "\x1b]0;owned\x07replayed\u009b31m\x7f"

	if _, err := s.SetHumanNote("outer-legacy", payload); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	// Simulate a journal written by a binary that predates the write-path strip:
	// the record's Result is what a replay hands back, and it was stored raw.
	raw, err := json.Marshal(appwire.NotesHumanSetResponse{Note: payload})
	if err != nil {
		t.Fatalf("marshal legacy result: %v", err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		record := snapshot.Journal["outer-legacy"]
		record.Result = raw
		snapshot.Journal["outer-legacy"] = record
		return nil
	}); err != nil {
		t.Fatalf("record legacy human note result: %v", err)
	}

	response, err := s.SetHumanNote("outer-legacy", payload)
	if err != nil {
		t.Fatalf("replayed SetHumanNote: %v", err)
	}
	assertNoControls(t, "replayed response note", response.Note)
	if response.Note != notes.NormalizeWhiteboard(payload) {
		t.Fatalf("replayed response note = %q, want the normalized %q", response.Note, notes.NormalizeWhiteboard(payload))
	}
}

// A legacy journal's pending steering entry holds the text reconstructed at its
// original write. It is rebuilt into the live steering queue on restore and
// reaches both the model and the transcript, so the rebuild strips it like every
// other load path.
func TestRestoredLegacySteeringTextCarriesNoControls(t *testing.T) {
	t.Parallel()
	const payload = "human updated their whiteboard: legacy\x1b]0;owned\x07\u0085note"
	snapshot := mutationstore.Snapshot{
		SteeringOrder: []string{"cm_legacy"},
		PendingExecutions: mutationstore.PendingExecutions{
			"cm_legacy": appwire.PendingMutation{
				ExecutionState: "accepted",
				Input:          []appwire.InputItem{{Type: "text", Text: payload}},
			},
		},
	}

	entries := clientSteeringFromSnapshot(snapshot)
	if len(entries) != 1 {
		t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
	}
	for _, r := range entries[0].Text {
		if unicode.IsControl(r) && r != '\n' {
			t.Fatalf("rebuilt steering text = %q carries control rune %U", entries[0].Text, r)
		}
	}
	if !strings.Contains(entries[0].Text, "legacy") {
		t.Fatalf("rebuilt steering text %q lost its content", entries[0].Text)
	}
}
