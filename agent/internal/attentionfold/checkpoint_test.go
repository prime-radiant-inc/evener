package attentionfold

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

const checkpointSession = "checkpoint-session"

func appendCheckpointTurns(t *testing.T, path string, turns ...schema.Turn) {
	t.Helper()
	open := func() (*transcript.Writer, error) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return transcript.NewWriter(path, transcript.Header{SessionID: checkpointSession})
		}
		writer, _, _, err := transcript.OpenWriterForRestore(path, checkpointSession, nil)
		return writer, err
	}
	writer, err := open()
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range turns {
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func attentionTurn(id string) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, llm.User("owed "+id))
	turn.AttentionID = id
	return turn
}

func resolutionTurn(id string, disposition Resolution, generation uint64) schema.Turn {
	turn := schema.NewTurn(schema.TurnAttentionResolution, llm.User(""))
	turn.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: id, Disposition: string(disposition), ResumeGeneration: generation}
	return turn
}

// newCheckpointedTranscript writes a transcript long enough to earn a
// checkpoint and reads it once, so its checkpoint exists.
func newCheckpointedTranscript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "child"+schema.SessionTranscriptSuffix)
	filler := schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("x", attentionCheckpointMinBytes)))
	appendCheckpointTurns(t, path, attentionTurn("first"), filler, attentionTurn("second"), resolutionTurn("first", Consumed, 0))
	requireCheckpointedFold(t, path)
	return path
}

func readCheckpointPath(t *testing.T, path, sessionID string) (Fold, int64, error) {
	t.Helper()
	f, err := transcript.OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return ReadCheckpointed(f, path, sessionID)
}

// requireCheckpointedFold requires a checkpointed read of path to answer what a
// read of the whole transcript answers, and returns the offset both reached.
func requireCheckpointedFold(t *testing.T, path string) int64 {
	t.Helper()
	want, wantConsumed, wantErr := readConsuming(path, checkpointSession)
	got, consumed, err := readCheckpointPath(t, path, checkpointSession)
	if (err != nil) != (wantErr != nil) {
		t.Fatalf("checkpointed read error = %v, whole read error = %v", err, wantErr)
	}
	if consumed != wantConsumed || !reflect.DeepEqual(got, want) {
		t.Fatalf("checkpointed read = %+v at %d, want %+v at %d", got, consumed, want, wantConsumed)
	}
	return consumed
}

// checkpointResumesAt returns the offset a read of path would start from.
func checkpointResumesAt(t *testing.T, path string) int64 {
	t.Helper()
	f, err := transcript.OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return loadAttentionCheckpoint(path, f, info, checkpointSession).offset
}

func TestAttentionCheckpointSparesWhatWasAlreadyRead(t *testing.T) {
	path := newCheckpointedTranscript(t)
	end := requireCheckpointedFold(t, path)
	if got := checkpointResumesAt(t, path); got != end {
		t.Errorf("an unchanged transcript of %d bytes is read from %d", end, got)
	}
	appendCheckpointTurns(t, path, resolutionTurn("second", Consumed, 0), attentionTurn("third"))
	if got := checkpointResumesAt(t, path); got != end {
		t.Errorf("a transcript grown past %d is read from %d", end, got)
	}
	requireCheckpointedFold(t, path)
}

// A checkpoint is derived data: whatever happens to it or to the transcript it
// describes, the transcript decides the answer.
func TestAttentionCheckpointNeverOverridesTheTranscript(t *testing.T) {
	lastLine := func(b []byte) int { return bytes.LastIndexByte(b[:len(b)-1], '\n') + 1 }
	reword := func(b []byte) []byte { return bytes.Replace(b, []byte("owed second"), []byte("owed secund"), 1) }
	checkpoint := attentionCheckpointPath
	transcriptFile := func(path string) string { return path }
	for name, damage := range map[string]struct {
		file   func(path string) string
		change func([]byte) []byte
	}{
		"checkpoint cut short":    {checkpoint, func(b []byte) []byte { return b[:len(b)-20] }},
		"checkpoint emptied":      {checkpoint, func([]byte) []byte { return nil }},
		"checkpoint line altered": {checkpoint, reword},
		"transcript truncated":    {transcriptFile, func(b []byte) []byte { return b[:lastLine(b)] }},
		"transcript rewritten":    {transcriptFile, reword},
		"transcript replaced by a longer one": {transcriptFile, func(b []byte) []byte {
			b = bytes.ReplaceAll(b, []byte(`"first"`), []byte(`"other"`))
			return append(b, b[lastLine(b):]...)
		}},
		"transcript damaged": {transcriptFile, func(b []byte) []byte { return append(b, "{\"kind\":17}\n"...) }},
	} {
		t.Run(name, func(t *testing.T) {
			path := newCheckpointedTranscript(t)
			file := damage.file(path)
			before, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			after := damage.change(bytes.Clone(before))
			if bytes.Equal(before, after) {
				t.Fatal("the damage changed nothing")
			}
			if err := os.WriteFile(file, after, 0o600); err != nil {
				t.Fatal(err)
			}
			requireCheckpointedFold(t, path)
			requireCheckpointedFold(t, path)
		})
	}
}

func TestAttentionCheckpointBelongsToItsSession(t *testing.T) {
	path := newCheckpointedTranscript(t)
	if _, _, err := readCheckpointPath(t, path, "another-session"); err == nil {
		t.Fatal("a checkpoint answered for a session its transcript does not name")
	}
}

func TestArchivedAttention(t *testing.T) {
	path := filepath.Join(t.TempDir(), checkpointSession+schema.SessionTranscriptSuffix)
	appendCheckpointTurns(t, path, attentionTurn("first"), schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("x", attentionCheckpointMinBytes))))
	plain, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	transcripttest.Archive(t, path)
	var cursor Cursor
	reader := Reader(ReadCheckpointed)
	for _, read := range []func(string, string) (Fold, error){Read, cursor.Read, reader.Existing} {
		fold, err := read(path, checkpointSession)
		if err != nil || !reflect.DeepEqual(fold.PendingIDs(), []string{"first"}) {
			t.Errorf("pending: %v, %v", fold.PendingIDs(), err)
		}
	}
	if _, err := reader.Existing(path, "other"); err == nil {
		t.Error("cached another session's attention")
	}
	if got := checkpointResumesAt(t, path); got != plain.Size() {
		t.Errorf("resume offset %d, want %d", got, plain.Size())
	}
	appendCheckpointTurns(t, path, resolutionTurn("first", Consumed, 0), attentionTurn("next"))
	for _, read := range []func(string, string) (Fold, error){cursor.Read, reader.Existing} {
		fold, err := read(path, checkpointSession)
		if err != nil || !reflect.DeepEqual(fold.PendingIDs(), []string{"next"}) {
			t.Errorf("restored pending: %v, %v", fold.PendingIDs(), err)
		}
	}
	transcripttest.Archive(t, path)
	if err := os.Truncate(path, 16); err != nil {
		t.Fatal(err)
	}
	for _, read := range []func(string, string) (Fold, error){Read, cursor.Read, reader.Existing} {
		if _, err := read(path, checkpointSession); !errors.Is(err, transcript.ErrArchiveRead) {
			t.Errorf("damaged archive returned %v", err)
		}
	}
}

func TestArchivedAttentionAfterCopyOver(t *testing.T) {
	filler := schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("x", attentionCheckpointMinBytes)))
	path, backup := transcripttest.SeedIdle(t, t.TempDir(), checkpointSession, attentionTurn("other"), filler, attentionTurn("next"))
	// The shorter archive has a different pending turn, but the same last
	// page before the apparent append. Both generations occupy the same inode.
	prefix := backup[:bytes.LastIndexByte(backup[:len(backup)-1], '\n')+1]
	transcripttest.OverwriteArchive(t, path, bytes.ReplaceAll(prefix, []byte("other"), []byte("first")))
	var cursor Cursor
	reader := Reader(ReadCheckpointed)
	check := func(want ...string) {
		t.Helper()
		for _, read := range []func(string, string) (Fold, error){cursor.Read, reader.Existing} {
			fold, err := read(path, checkpointSession)
			if err != nil || !reflect.DeepEqual(fold.PendingIDs(), want) {
				t.Errorf("pending: %v, %v, want %v", fold.PendingIDs(), err, want)
			}
		}
	}
	check("first")
	transcripttest.OverwriteArchive(t, path, backup)
	check("other", "next")
}

func TestAttentionCheckpointGeneration(t *testing.T) {
	path := newCheckpointedTranscript(t)
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	info, err := old.Stat()
	if err != nil {
		t.Fatal(err)
	}
	retired := loadAttentionCheckpoint(path, old, info, checkpointSession)
	if retired.offset == 0 {
		t.Fatal("missing original checkpoint")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := bytes.Replace(data, []byte("owed first"), []byte("owed other"), 1)
	if bytes.Equal(data, replacement) {
		t.Fatal("attention content did not change")
	}
	stage := path + ".replacement"
	if err := os.WriteFile(stage, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stage, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stage, path); err != nil {
		t.Fatal(err)
	}
	if got := checkpointResumesAt(t, path); got != 0 {
		t.Errorf("new file reused %d bytes from retired checkpoint", got)
	}
	if err := os.Remove(attentionCheckpointPath(path)); err != nil {
		t.Fatal(err)
	}
	requireCheckpointedFold(t, path)
	before, err := os.ReadFile(attentionCheckpointPath(path))
	if err != nil {
		t.Fatal(err)
	}
	_ = saveAttentionCheckpoint(path, old, info, retired.offset, retired.lines)
	after, err := os.ReadFile(attentionCheckpointPath(path))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("retired reader replaced current checkpoint: %v", err)
	}
}

func TestShortTranscriptsGetNoAttentionCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "child"+schema.SessionTranscriptSuffix)
	appendCheckpointTurns(t, path, attentionTurn("first"))
	requireCheckpointedFold(t, path)
	if _, err := os.Stat(attentionCheckpointPath(path)); !os.IsNotExist(err) {
		t.Fatalf("checkpoint of a short transcript: stat error = %v, want none written", err)
	}
}
