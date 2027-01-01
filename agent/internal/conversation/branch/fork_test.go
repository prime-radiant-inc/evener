package branch

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
)

// faultForkWriter wraps the real child transcript writer and fails one chosen
// Record call (recordFailAt, zero-based; -1 for none) or the Close.
type faultForkWriter struct {
	transcriptWriter
	recordFailAt int
	records      int
	closeErr     error
}

func (w *faultForkWriter) Record(turn schema.Turn, opts transcript.RecordOptions) (transcript.Record, error) {
	n := w.records
	w.records++
	if n == w.recordFailAt {
		return transcript.Record{}, errInjectedForkFault
	}
	return w.transcriptWriter.Record(turn, opts)
}

func (w *faultForkWriter) Close() error {
	err := w.transcriptWriter.Close()
	if w.closeErr != nil {
		return w.closeErr
	}
	return err
}

var errInjectedForkFault = errors.New("injected fork fault")

// A fork that fails while writing the child (a prefix or edited-turn append,
// the writer close, or the child meta save) returns the failure and leaves no
// child transcript or metadata behind. Rollback needs an uncontended
// process-wide metadata stripe, so this test and its cases run serially.
func TestForkSession_ChildWriteFailureLeavesNoChild(t *testing.T) {
	const divergenceTurn = 3 // two prefix turns, then the edited turn
	cases := []struct {
		name string
		deps func(parentID string) forkDeps
	}{
		{"prefix append", func(string) forkDeps { return faultingForkDeps(&faultForkWriter{recordFailAt: 0}, nil) }},
		{"edited turn append", func(string) forkDeps { return faultingForkDeps(&faultForkWriter{recordFailAt: 2}, nil) }},
		{"writer close", func(string) forkDeps {
			return faultingForkDeps(&faultForkWriter{recordFailAt: -1, closeErr: errInjectedForkFault}, nil)
		}},
		{"child meta save", func(parentID string) forkDeps {
			return faultingForkDeps(&faultForkWriter{recordFailAt: -1}, func(meta schema.SessionMeta) error {
				if meta.ID != parentID {
					return errInjectedForkFault
				}
				return nil
			})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, parentID := transcripttest.BuildParentSession(t)
			requested, _ := transcripttest.NewIDWithForkLocks(t, stateDir)
			before := transcripttest.SessionArtifactNames(t, stateDir)

			childID, err := forkWithDeps(afero.NewOsFs(), stateDir, parentID, divergenceTurn, "edited", "", tc.deps(parentID), Options{ChildID: requested})
			if !errors.Is(err, errInjectedForkFault) {
				t.Fatalf("fork error = %v, want the injected fault", err)
			}
			if childID != "" {
				t.Fatalf("fork child id = %q, want empty", childID)
			}
			if after := transcripttest.SessionArtifactNames(t, stateDir); after != before {
				t.Fatalf("session artifacts changed:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// faultingForkDeps writes the child through the real transcript writer
// wrapped in fault, and saves metadata for real unless failSave rejects it.
func faultingForkDeps(fault *faultForkWriter, failSave func(schema.SessionMeta) error) forkDeps {
	d := defaultForkDeps()
	d.newWriter = func(fs afero.Fs, path string, header transcript.Header) (transcriptWriter, error) {
		inner, err := transcript.NewWriterWithFS(fs, path, header)
		if err != nil {
			return nil, err
		}
		fault.transcriptWriter = inner
		return fault, nil
	}
	if failSave != nil {
		d.saveChild = func(fs afero.Fs, stateDir string, meta schema.SessionMeta, _ bool) error {
			if err := failSave(meta); err != nil {
				return err
			}
			return schema.SaveSessionMetaWithFS(fs, stateDir, meta)
		}
	}
	return d
}

// TestW3Init_ForkSession_OpenError covers the non-IsNotExist open error arm with
// a faulting filesystem. Permission bits are not reliable here: privileged test
// processes can read a mode-000 file.
func TestW3Init_ForkSession_OpenError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01W3FORKOPENDENIED0000001"
	fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes([]byte{0}))

	_, err := Fork(fs, stateDir, id, 1, "x", "", Options{})
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "open" || pathErr.Path != schema.SessionTranscriptPath(stateDir, id) {
		t.Fatalf("err = %v, want open parent transcript error", err)
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("err = %v, want wrapped injected open error", err)
	}
}

// childTranscriptCreateFailFS only faults creation of a newly minted
// transcript. Parent transcript/meta reads and the writer's MkdirAll proceed
// through the base filesystem so the fault reaches the child creation.
type childTranscriptCreateFailFS struct {
	afero.Fs
	parentTranscriptPath string
}

func (fs childTranscriptCreateFailFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if flag&os.O_CREATE != 0 && filepath.Dir(name) == filepath.Dir(fs.parentTranscriptPath) &&
		strings.HasSuffix(name, schema.SessionTranscriptSuffix) && name != fs.parentTranscriptPath {
		return nil, &os.PathError{Op: "create", Path: name, Err: fault.ErrInjected}
	}
	return fs.Fs.OpenFile(name, flag, perm)
}

// TestW3Init_ForkSession_NewWriterError covers the child-transcript creation
// failure arm with a filesystem boundary that fails only child creation.
func TestW3Init_ForkSession_NewWriterError(t *testing.T) {
	t.Parallel()
	const stateDir = "/state"
	id := "01W3FORKNEWWRITER00000001"
	base := afero.NewMemMapFs()
	parentPath := schema.SessionTranscriptPath(stateDir, id)
	writer, err := transcript.NewWriterWithFS(base, parentPath, transcript.Header{SessionID: id, ProfileID: "openai", Model: "gpt-5.2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User("task")), transcript.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	parentMeta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2"}
	if err := schema.SaveSessionMetaWithFS(base, stateDir, parentMeta); err != nil {
		t.Fatalf("save parent meta: %v", err)
	}

	fs := childTranscriptCreateFailFS{
		Fs:                   base,
		parentTranscriptPath: parentPath,
	}
	_, err = Fork(fs, stateDir, id, 1, "x", "", Options{})
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "create" || pathErr.Path == parentPath {
		t.Fatalf("err = %v, want create child transcript error", err)
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("err = %v, want wrapped injected child transcript create error", err)
	}
}

// A transcript record larger than the old 10 MiB fork limit is still within the
// transcript line cap, so fork and aside must replay it.
func TestForkAndAsideReplayLargeTranscriptLine(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	stateDir := "/state"
	parentID := "01PARENT00000000000000001"

	tw, err := transcript.NewWriterWithFS(fs, schema.SessionTranscriptPath(stateDir, parentID), transcript.Header{
		SessionID: parentID,
		CreatedAt: time.Now().UTC(),
		ProfileID: "openai",
		Model:     "gpt-5.2",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriterWithFS: %v", err)
	}
	huge := strings.Repeat("x", 11<<20)
	for _, turn := range []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(huge)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("reply")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second task")),
	} {
		if _, err := tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record turn: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close transcript: %v", err)
	}
	if err := schema.SaveSessionMetaWithFS(fs, stateDir, schema.SessionMeta{
		ID:        parentID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 50},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
		TurnCount: 2,
	}); err != nil {
		t.Fatalf("SaveSessionMetaWithFS: %v", err)
	}

	if _, err := Fork(fs, stateDir, parentID, 3, "edited", "", Options{}); err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if _, err := Aside(fs, stateDir, parentID, nil, Options{}); err != nil {
		t.Fatalf("Aside: %v", err)
	}
}

// When headerLine is empty the oversize content is the first (header) line;
// otherwise a small header precedes the oversize entry line.
func checkOversizeForkRecord(t *testing.T, id, headerLine string) {
	t.Helper()
	stateDir := t.TempDir()
	deps := defaultForkDeps()
	deps.maxScanToken = 1024
	dir := schema.SessionsDir(stateDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	body := transcripttest.TranscriptHeaderLine(t, id)
	if headerLine != "" {
		entry, err := json.Marshal(transcripttest.Entries([]schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("task"))})[0])
		if err != nil {
			t.Fatal(err)
		}
		body = headerLine + "\n" + string(entry)
	}
	body += strings.Repeat(" ", 2*deps.maxScanToken) + "\n"
	if err := os.WriteFile(schema.SessionTranscriptPath(stateDir, id), []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	_, err := forkWithDeps(afero.NewOsFs(), stateDir, id, 1, "x", "", deps, Options{})
	if !errors.Is(err, transcript.ErrLineTooLong) {
		t.Fatalf("err = %v, want ErrLineTooLong", err)
	}
}

// TestW3Init_ForkSession_HeaderScanError covers the bounded header-read error
// arm: the first transcript line exceeds the configured record limit.
func TestW3Init_ForkSession_HeaderScanError(t *testing.T) {
	t.Parallel()
	checkOversizeForkRecord(t, "01W3FORKHDRSCANERR0000001", "")
}

// TestW3Init_ForkSession_EntryScanError covers the bounded entry-read error arm:
// an entry line after a valid header exceeds the configured record limit.
func TestW3Init_ForkSession_EntryScanError(t *testing.T) {
	t.Parallel()
	id := "01W3FORKENTRYSCANERR00001"
	checkOversizeForkRecord(t, id, transcripttest.TranscriptHeaderLine(t, id))
}
