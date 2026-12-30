package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func appendParentTranscript(t *testing.T, stateDir, parentID, suffix string) {
	t.Helper()
	path := schema.SessionTranscriptPath(stateDir, parentID)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open parent transcript: %v", err)
	}
	if _, err := f.WriteString(suffix); err != nil {
		_ = f.Close()
		t.Fatalf("append parent transcript: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close parent transcript: %v", err)
	}
}

func TestForkSession_RejectsMixedAPICallWithoutCreatingChild(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	appendParentTranscript(t, stateDir, parentID, "{\"kind\":\"api_call\"}\n")
	before := transcripttest.SessionArtifactNames(t, stateDir)

	childID, err := ForkSession(stateDir, parentID, 3, "edited", "")
	if !errors.Is(err, transcript.ErrUnsupportedFormat) {
		t.Fatalf("ForkSession error = %v, want transcript.ErrUnsupportedFormat", err)
	}
	if childID != "" {
		t.Fatalf("ForkSession child id = %q, want empty", childID)
	}
	if after := transcripttest.SessionArtifactNames(t, stateDir); after != before {
		t.Fatalf("session artifacts changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestForkSession_RejectsUnsupportedHeader(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		transform func(string) string
	}{
		{
			name: "version one",
			transform: func(raw string) string {
				return strings.Replace(raw, `"format_version":2`, `"format_version":1`, 1)
			},
		},
		{
			name: "missing version",
			transform: func(raw string) string {
				return strings.Replace(raw, `"format_version":2,`, "", 1)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir, parentID := transcripttest.BuildParentSession(t)
			parentPath := schema.SessionTranscriptPath(stateDir, parentID)
			raw, err := os.ReadFile(parentPath)
			if err != nil {
				t.Fatalf("read parent transcript: %v", err)
			}
			if err := os.WriteFile(parentPath, []byte(tt.transform(string(raw))), 0o644); err != nil {
				t.Fatalf("write parent transcript: %v", err)
			}

			if _, err := ForkSession(stateDir, parentID, 3, "edited", ""); !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("ForkSession error = %v, want transcript.ErrUnsupportedFormat", err)
			}
		})
	}
}

func TestForkSession_RejectsUnknownTranscriptFields(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		transform func(string) string
	}{
		{
			name: "header",
			transform: func(raw string) string {
				return strings.Replace(raw, `"format_version":2`, `"format_version":2,"unknown":true`, 1)
			},
		},
		{
			name: "entry",
			transform: func(raw string) string {
				return strings.Replace(raw, `"seq":0`, `"seq":0,"unknown":true`, 1)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir, parentID := transcripttest.BuildParentSession(t)
			parentPath := schema.SessionTranscriptPath(stateDir, parentID)
			raw, err := os.ReadFile(parentPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(parentPath, []byte(tt.transform(string(raw))), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ForkSession(stateDir, parentID, 3, "edited", ""); err == nil {
				t.Fatal("ForkSession accepted an unknown transcript field")
			}
		})
	}
}

func TestForkSession_UsesFirstNonEmptyRecordAsHeader(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	parentPath := schema.SessionTranscriptPath(stateDir, parentID)
	raw, err := os.ReadFile(parentPath)
	if err != nil {
		t.Fatalf("read parent transcript: %v", err)
	}
	if err := os.WriteFile(parentPath, append([]byte("\n"), raw...), 0o644); err != nil {
		t.Fatalf("write parent transcript: %v", err)
	}

	childID, err := ForkSession(stateDir, parentID, 3, "edited", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if childID == "" {
		t.Fatal("ForkSession child id is empty")
	}
}

func TestForkSession_RejectsMalformedCompleteInteriorRecordWithoutCreatingChild(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	appendParentTranscript(t, stateDir, parentID, "{not valid json\n")
	before := transcripttest.SessionArtifactNames(t, stateDir)
	childID, err := ForkSession(stateDir, parentID, 3, "edited", "")
	if err == nil {
		t.Fatal("ForkSession error is nil, want malformed-record failure")
	}
	if childID != "" {
		t.Fatalf("ForkSession child id = %q, want empty", childID)
	}
	if after := transcripttest.SessionArtifactNames(t, stateDir); after != before {
		t.Fatalf("session artifacts changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestForkSession_RejectsMalformedCompleteEntry(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	appendParentTranscript(t, stateDir, parentID, "{\"kind\":\"entry\",\"turn\":\"not-an-object\"}\n")

	var lineErr *transcript.LineError
	if _, err := ForkSession(stateDir, parentID, 3, "edited", ""); !errors.As(err, &lineErr) {
		t.Fatalf("ForkSession error = %v, want malformed-entry failure", err)
	}
}

func TestForkSession_IgnoresIncompleteFinalRecord(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	appendParentTranscript(t, stateDir, parentID, "{\"kind\":\"entry\",\"seq\":9,\"tur")

	childID, err := ForkSession(stateDir, parentID, 3, "edited", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if childID == "" {
		t.Fatal("ForkSession child id is empty")
	}
}

// writeRawForkTranscript writes a header line followed by verbatim raw JSONL
// lines, so fork tests can plant blank, corrupt, and non-entry lines the normal
// transcript.Writer would never emit.
func writeRawForkTranscript(t *testing.T, stateDir, id string, headerLine string, lines []string) {
	t.Helper()
	dir := schema.SessionsDir(stateDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := schema.SessionTranscriptPath(stateDir, id)
	body := headerLine + "\n" + strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
}

func forkEntryLine(t *testing.T, kind schema.TurnKind, text string) string {
	t.Helper()
	var msg llm.Message
	if kind == schema.TurnUserInput {
		msg = llm.User(text)
	} else {
		msg = llm.Assistant(text)
	}
	e := transcript.Entry{Kind: "entry", Turn: schema.NewTurn(kind, msg)}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal entry: %v", err)
	}
	return string(b)
}

// TestS2Cov_ForkSession_BlankLinesAndValidEntriesFork proves blank lines do not
// change the semantic entry positions used for divergence.
func TestS2Cov_ForkSession_BlankLinesAndValidEntriesFork(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	lines := []string{
		"", // blank line, skipped
		forkEntryLine(t, schema.TurnUserInput, "first task"),
		"",
		forkEntryLine(t, schema.TurnAssistant, "first reply"),
		forkEntryLine(t, schema.TurnUserInput, "second task"),
	}
	writeRawForkTranscript(t, stateDir, parentID, transcripttest.TranscriptHeaderLine(t, parentID), lines)

	// Entries are [U(first), A(first reply), U(second)]. Fork at turn 3.
	childID, err := ForkSession(stateDir, parentID, 3, "edited second", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if childID == "" {
		t.Fatal("empty child id")
	}
	childMeta, err := schema.LoadSessionMeta(stateDir, childID)
	if err != nil {
		t.Fatalf("load child meta: %v", err)
	}
	if childMeta.DivergenceTurn != 3 {
		t.Fatalf("DivergenceTurn = %d, want 3", childMeta.DivergenceTurn)
	}
}

func TestS2Cov_ForkSession_EmptyTranscript(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01PARENTEMPTY000000000001"
	dir := schema.SessionsDir(stateDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(schema.SessionTranscriptPath(stateDir, id), nil, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, err := ForkSession(stateDir, id, 1, "x", "")
	if !errors.Is(err, transcript.ErrMissingHeader) {
		t.Fatalf("err = %v, want ErrMissingHeader", err)
	}
}

func TestS2Cov_ForkSession_BadHeader(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01PARENTBADHDR00000000001"
	writeRawForkTranscript(t, stateDir, id, `{not json`, []string{forkEntryLine(t, schema.TurnUserInput, "x")})
	_, err := ForkSession(stateDir, id, 1, "x", "")
	var lineErr *transcript.LineError
	if !errors.As(err, &lineErr) || lineErr.Line != 1 {
		t.Fatalf("err = %v, want a header-line error", err)
	}
}

func TestS2Cov_ForkSession_DivergenceNotUserInput(t *testing.T) {
	t.Parallel()
	stateDir, id := transcripttest.BuildParentSession(t)
	// Turn 2 is the ASSISTANT entry — not a valid divergence point.
	_, err := ForkSession(stateDir, id, 2, "x", "")
	if !errors.Is(err, ErrDivergencePositionNotUserInput) {
		t.Fatalf("err = %v, want it to wrap ErrDivergencePositionNotUserInput", err)
	}
}

func TestS2Cov_ForkSession_MissingParentMeta(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "01PARENTNOMETA00000000001"
	lines := []string{forkEntryLine(t, schema.TurnUserInput, "task")}
	writeRawForkTranscript(t, stateDir, id, transcripttest.TranscriptHeaderLine(t, id), lines)
	// Intentionally no meta file saved.
	_, err := ForkSession(stateDir, id, 1, "x", "")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want load-meta error", err)
	}
}

// TestW3Init_ForkSession_ParentMetaSaveError covers the parent-fork-label save
// failure arm: the child is written and saved successfully, but the parent
// meta's save finds a directory where its cross-process lock belongs.
func TestW3Init_ForkSession_ParentMetaSaveError(t *testing.T) {
	t.Parallel()
	stateDir, id := transcripttest.BuildParentSession(t)

	// A directory in the lock's place refuses the parent's save while the child's
	// (a different id) succeeds.
	lock := filepath.Join(schema.SessionsDir(stateDir), id+schema.SessionMetaLockSuffix)
	if err := errors.Join(os.Remove(lock), os.Mkdir(lock, 0o755)); err != nil {
		t.Fatalf("plant a directory for the lock: %v", err)
	}

	_, err := ForkSession(stateDir, id, 1, "x", "branch-label")
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != lock {
		t.Fatalf("err = %v, want parent meta save error", err)
	}
}
