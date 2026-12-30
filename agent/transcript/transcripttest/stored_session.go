package transcripttest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// BuildParentSession creates a stored parent session with a 4-turn transcript
// (USER, ASSISTANT, USER, ASSISTANT) and a corresponding meta file, for tests
// that branch a conversation without launching it. Returns the state directory
// and the parent ID.
func BuildParentSession(t *testing.T) (stateDir, parentID string) {
	t.Helper()
	stateDir = t.TempDir()
	parentID = "01PARENT00000000000000001"

	tpath := schema.SessionTranscriptPath(stateDir, parentID)
	tw, err := transcript.NewWriter(tpath, transcript.Header{
		SessionID:  parentID,
		CreatedAt:  time.Now().UTC(),
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		WorkingDir: "/tmp/test",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("first reply")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("second reply")),
	}
	for _, turn := range turns {
		if _, err := tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record turn: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close transcript: %v", err)
	}

	meta := schema.SessionMeta{
		ID:        parentID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 50},
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/test"},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
		TurnCount: 2,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	return stateDir, parentID
}

// SessionArtifactNames lists the entries of the state directory's sessions
// folder, so a test can compare what a failed operation left behind.
func SessionArtifactNames(t *testing.T, stateDir string) string {
	t.Helper()
	entries, err := os.ReadDir(schema.SessionsDir(stateDir))
	if err != nil {
		t.Fatalf("read session artifacts: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return strings.Join(names, "\n")
}

// TranscriptHeaderLine marshals a valid transcript header line for a session,
// so a test can plant raw transcript lines the transcript writer never emits.
func TranscriptHeaderLine(t *testing.T, id string) string {
	t.Helper()
	h := transcript.Header{Kind: "header", FormatVersion: transcript.FormatVersion, SessionID: id, CreatedAt: time.Now().UTC(), ProfileID: "openai", Model: "gpt-5.2", WorkingDir: "/tmp/test"}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	return string(b)
}

// NewIDWithForkLocks seeds both locks that survive unpublished rollback so
// the baseline still checks every directory entry.
func NewIDWithForkLocks(t *testing.T, stateDir string) (string, os.FileInfo) {
	t.Helper()
	id, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.WithSessionMetaWriteLock(stateDir, id, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	release, err := schema.TryTranscriptName(schema.SessionTranscriptPath(stateDir, id))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before, err := os.Stat(filepath.Join(schema.SessionsDir(stateDir), "."+id+".history-lock"))
	if err != nil {
		t.Fatal(err)
	}
	return id, before
}
