package transcripttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp/syntax"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
)

const jobOutputBytes = 8 << 20

func TestParseJobTranscriptID(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	t.Run("valid", func(t *testing.T) {
		id, err := deps.prepareJobRead("job:abc123")
		if err != nil || id != "abc123" {
			t.Fatalf("id=%q err=%v", id, err)
		}
	})
	t.Run("with whitespace", func(t *testing.T) {
		id, err := deps.prepareJobRead("job:  abc123  ")
		if err != nil || id != "abc123" {
			t.Fatalf("id=%q err=%v", id, err)
		}
	})
	t.Run("empty after prefix", func(t *testing.T) {
		_, err := deps.prepareJobRead("job:")
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("only whitespace", func(t *testing.T) {
		_, err := deps.prepareJobRead("job:   ")
		if err == nil {
			t.Fatalf("expected error for whitespace-only job id")
		}
	})
}

func TestPageJobTranscriptNilDeps(t *testing.T) {
	t.Parallel()
	_, err := pageJobTranscript(nil, retainedReadArgs{Ref: "job:abc"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestSearchJobTranscriptNilDeps(t *testing.T) {
	t.Parallel()
	_, err := searchJobTranscript(nil, retainedReadArgs{Ref: "job:abc", OutputMatch: "x"})
	if err == nil {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestReadJobTranscriptNilDeps(t *testing.T) {
	t.Parallel()
	_, err := readJobTranscript(nil, "job:abc", "markdown")
	if err == nil {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestReadJobTranscriptNonMarkdownFormat(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := readJobTranscript(deps, "job:abc", "jsonl")
	if err == nil || !strings.Contains(err.Error(), "jsonl") {
		t.Fatalf("expected format error, got %v", err)
	}
}

func TestReadJobTranscriptEmptyJobID(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := readJobTranscript(deps, "job:", "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestReadJobTranscriptFormatDefault(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, stateDir, owner, jobID, "", "default view", true)
	envelope, err := readLocalJobTranscriptForTest(t, stateDir, owner, jobID)
	if err != nil || envelope.Format != transcriptview.FormatMarkdown {
		t.Fatalf("default format = %q, err = %v", envelope.Format, err)
	}
}

func TestPageJobTranscriptEmptyJobID(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := pageJobTranscript(deps, retainedReadArgs{Ref: "job:"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestSearchJobTranscriptEmptyJobID(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := searchJobTranscript(deps, retainedReadArgs{Ref: "job:", OutputMatch: "x"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestSearchJobTranscriptInvalidRegex(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := searchJobTranscript(deps, retainedReadArgs{Ref: "job:abc", OutputMatch: "["})
	if !errors.As(err, new(*syntax.Error)) {
		t.Fatalf("expected regex error, got %v", err)
	}
}

func TestExecReadTranscriptJobDefaultOp(t *testing.T) {
	t.Parallel()
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: t.TempDir()}
	jobID := identifier.MustNewJobID(identifier.MustNewSessionID())
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "job:" + jobID})
	if err == nil || !errors.Is(err, jobview.ErrNotFound) {
		t.Fatalf("err = %v, want the arguments accepted and the job not found", err)
	}
}

// Job transcript reads refuse each unreadable request, and each refusal is
// the only thing that stops the read: the same request succeeds once the one
// bad input is corrected.
func TestReadJobTranscriptRefusesAnUnservableRequest(t *testing.T) {
	stateDir := t.TempDir()
	ownerSessionID := identifier.MustNewSessionID()
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: ownerSessionID}

	jobID := identifier.MustNewJobID(ownerSessionID)
	jobtest.Seed(t, stateDir, ownerSessionID, jobID, "", "job output\n", false)
	if _, err := readJobTranscript(deps, "job:"+jobID, ""); err != nil {
		t.Fatalf("a servable request failed: %v", err)
	}

	t.Run("no job manager", func(t *testing.T) {
		if _, err := readJobTranscript(nil, "job:"+jobID, ""); err == nil {
			t.Fatal("a read without dependencies succeeded")
		}
	})
	t.Run("a format other than markdown", func(t *testing.T) {
		if _, err := readJobTranscript(deps, "job:"+jobID, transcriptview.FormatJSONL); err == nil {
			t.Fatal("a jsonl read of a job transcript succeeded")
		}
	})
	t.Run("a reference naming no job", func(t *testing.T) {
		_, err := readJobTranscript(deps, "job: ", transcriptview.FormatMarkdown)
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("error = %v, want an invalid_request error", err)
		}
	})
	t.Run("an identifier that encodes no owner", func(t *testing.T) {
		// A malformed identifier is refused before any lookup, so it is
		// not reported as a well-formed job that is merely absent.
		_, err := readJobTranscript(deps, "job:missing", "")
		if err == nil || errors.Is(err, jobview.ErrNotFound) {
			t.Fatalf("error = %v, want a refusal that is not a missing job", err)
		}
	})
	t.Run("a job that left no output file", func(t *testing.T) {
		bare := identifier.MustNewJobID(ownerSessionID)
		jobtest.Seed(t, stateDir, ownerSessionID, bare, "", "", false)
		if err := os.Remove(filepath.Join(schema.SessionWorkDir(stateDir, ownerSessionID), "jobs", bare+".log")); err != nil {
			t.Fatal(err)
		}
		_, err := readJobTranscript(deps, "job:"+bare, transcriptview.FormatMarkdown)
		if err == nil || !strings.HasPrefix(err.Error(), "output_unavailable:") {
			t.Fatalf("error = %v, want an output_unavailable error", err)
		}
	})
}

func TestJobTranscriptHelpersAcceptMissingRecords(t *testing.T) {
	t.Parallel()
	empty, err := transcriptview.JobMarkdownEnvelope("", nil, "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Content == "" {
		t.Fatal("a missing job rendered nothing")
	}
	partial, err := transcriptview.JobMarkdownEnvelope("", nil, "partial", 10, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(partial.Content, "partial") || !strings.Contains(partial.Content, "3") {
		t.Fatalf("dropped shell job render = %q", partial.Content)
	}
	if tools := Tools(nil); len(tools) != 1 {
		t.Fatalf("Tools(nil) = %d tools, want 1", len(tools))
	}
}

func TestReadJobTranscriptBoundMarkerIsNonActionable(t *testing.T) {
	stateDir := t.TempDir()
	ownerSessionID := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSessionID)
	jobtest.Seed(t, stateDir, ownerSessionID, jobID, "", strings.Repeat("\x00", transcriptview.HardCapChars+1), false)
	result, err := readJobTranscript(&Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: ownerSessionID}, "job:"+jobID, transcriptview.FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	envelope := result.(transcriptview.MarkdownEnvelope)
	if strings.Contains(envelope.Content, "expand_turn") {
		t.Fatal("job transcript recommends unsupported expand_turn")
	}
	if strings.Contains(envelope.Content, "job_read_output") {
		t.Fatal("job transcript recommends a tool unavailable to the model")
	}
	if !envelope.Meta.Truncated || envelope.Continuation != nil || envelope.Expansion != nil {
		t.Fatal("job transcript omitted its non-actionable truncation notice")
	}
	encoded, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > transcriptview.HardCapChars {
		t.Fatalf("serialized job transcript = %d bytes, exceeds %d", len(encoded), transcriptview.HardCapChars)
	}
}

func readLocalJobTranscriptForTest(t *testing.T, stateDir, sessionID, jobID string) (transcriptview.MarkdownEnvelope, error) {
	t.Helper()
	value, err := execReadTranscript(context.Background(), &Sources{
		JobOutputBytes: jobOutputBytes,
		StateDir:       stateDir,
		SessionID:      sessionID,
	}, map[string]any{"transcript_ref": "job:" + jobID})
	if err != nil {
		return transcriptview.MarkdownEnvelope{}, err
	}
	envelope, ok := value.(transcriptview.MarkdownEnvelope)
	if !ok {
		t.Fatalf("read_transcript returned %T, want transcriptview.MarkdownEnvelope", value)
	}
	return envelope, nil
}

func TestReadTranscriptLocalJobOwnerAndForeignSnapshots(t *testing.T) {
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	foreign := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	callerSessionID := identifier.MustNewSessionID()
	foreignSessionID := identifier.MustNewSessionID()
	descendantSessionID := identifier.MustNewSessionID()

	for _, scope := range []struct {
		name     string
		stateDir string
		owner    string
	}{
		{name: "owner", stateDir: current, owner: callerSessionID},
		{name: "descendant", stateDir: current, owner: descendantSessionID},
		{name: "foreign", stateDir: foreign, owner: foreignSessionID},
	} {
		for _, terminal := range []bool{false, true} {
			name := fmt.Sprintf("%s/terminal=%t", scope.name, terminal)
			t.Run(name, func(t *testing.T) {
				jobID := identifier.MustNewJobID(scope.owner)
				marker := "MARKER " + name + "\n"
				jobtest.SeedRecord(t, scope.stateDir, scope.owner, jobID, "/untrusted/decoy.log", marker, jobOutputBytes, terminal, int64(len(marker)), nil)

				envelope, err := readLocalJobTranscriptForTest(t, current, callerSessionID, jobID)
				if err != nil {
					t.Fatalf("read local job: %v", err)
				}
				for _, want := range []string{
					jobID,
					marker,
					fmt.Sprintf("total_bytes: %d", len(marker)),
				} {
					if !strings.Contains(envelope.Content, want) {
						t.Fatalf("content = %q, want %q", envelope.Content, want)
					}
				}
				wantStatus := ": running\n"
				if terminal {
					wantStatus = ": completed\n"
					if !strings.Contains(envelope.Content, ": exit_zero\n") {
						t.Fatalf("terminal content = %q, want durable reason", envelope.Content)
					}
				}
				if !strings.Contains(envelope.Content, wantStatus) {
					t.Fatalf("content = %q, want %q", envelope.Content, wantStatus)
				}
				if envelope.TranscriptRef != "job:"+jobID || envelope.Meta.Range != "shell-log" || envelope.Meta.Truncated {
					t.Fatalf("envelope = %+v", envelope)
				}
			})
		}
	}
}

func TestReadTranscriptLocalJobUsesDerivedOutputAfterStoreClose(t *testing.T) {
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	decoy := filepath.Join(t.TempDir(), "decoy.log")
	if err := os.WriteFile(decoy, []byte("DECOY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	jobtest.Seed(t, current, owner, jobID, decoy, "CLOSED_STORE_REAL\n", true)
	store, err := jobstore.OpenNoSync(filepath.Join(schema.SessionWorkDir(current, owner), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	envelope, err := readLocalJobTranscriptForTest(t, current, owner, jobID)
	if err != nil {
		t.Fatalf("read after store close: %v", err)
	}
	if !strings.Contains(envelope.Content, "CLOSED_STORE_REAL") || strings.Contains(envelope.Content, "DECOY") {
		t.Fatalf("content = %q, want derived retained output after store close", envelope.Content)
	}
}

func TestReadTranscriptLocalJobOwnerAndForeignRetainedMetadata(t *testing.T) {
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	foreign := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	callerSessionID := identifier.MustNewSessionID()

	for _, scope := range []struct {
		name     string
		stateDir string
		owner    string
	}{
		{name: "owner", stateDir: current, owner: callerSessionID},
		{name: "foreign", stateDir: foreign, owner: identifier.MustNewSessionID()},
	} {
		t.Run(scope.name, func(t *testing.T) {
			const output = "DROP_ME:RETAINED"
			jobID := identifier.MustNewJobID(scope.owner)
			jobtest.SeedRecord(t, scope.stateDir, scope.owner, jobID, "/untrusted/decoy.log", output, int64(len("RETAINED")), true, int64(len(output)), nil)

			envelope, err := readLocalJobTranscriptForTest(t, current, callerSessionID, jobID)
			if err != nil {
				t.Fatalf("read retained local job: %v", err)
			}
			for _, want := range []string{"RETAINED", "total_bytes: 16", "dropped_bytes: 8"} {
				if !strings.Contains(envelope.Content, want) {
					t.Fatalf("content = %q, want %q", envelope.Content, want)
				}
			}
			if strings.Contains(envelope.Content, "DROP_ME") {
				t.Fatalf("content = %q, retained pruned prefix", envelope.Content)
			}
			if !envelope.Meta.Truncated {
				t.Fatalf("meta = %+v, want truncated retained snapshot", envelope.Meta)
			}
		})
	}
}

func TestReadTranscriptLocalJobRejectsOldIDBeforeIO(t *testing.T) {
	t.Parallel()
	_, err := readLocalJobTranscriptForTest(t, filepath.Join(t.TempDir(), "evener", "projects", jobtest.CurrentProject), identifier.MustNewSessionID(), "job_legacy")
	if !errors.Is(err, identifier.ValidateJobID("job_legacy")) {
		t.Fatalf("old job ID error = %v, want invalid job identifier", err)
	}
}

func TestReadTranscriptLocalJobRejectsMiddleCorruption(t *testing.T) {
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, flat, owner, jobID, "/decoy", "content\n", true)
	path := filepath.Join(schema.SessionWorkDir(flat, owner), "jobs.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("seeded event lines = %d, want 2", len(lines))
	}
	corrupt := lines[0] + "\n{not-json}\n" + lines[1] + "\n"
	if err := os.WriteFile(path, []byte(corrupt), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = readLocalJobTranscriptForTest(t, flat, owner, jobID)
	if !errors.As(err, new(*json.SyntaxError)) {
		t.Fatalf("middle-corrupt read error = %v", err)
	}
}

func TestReadTranscriptLocalJobToleratesTrailingPartialEvent(t *testing.T) {
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, flat, owner, jobID, "/decoy", "still running\n", false)
	path := filepath.Join(schema.SessionWorkDir(flat, owner), "jobs.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"kind":"job_finished"`); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	envelope, err := readLocalJobTranscriptForTest(t, flat, owner, jobID)
	if err != nil {
		t.Fatalf("trailing partial read: %v", err)
	}
	if !strings.Contains(envelope.Content, "still running") || !strings.Contains(envelope.Content, ": running\n") {
		t.Fatalf("content = %q", envelope.Content)
	}
}

func TestReadTranscriptLocalJobRejectsNewlineTerminatedTrailingCorruption(t *testing.T) {
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, flat, owner, jobID, "/decoy", "still running\n", false)
	path := filepath.Join(schema.SessionWorkDir(flat, owner), "jobs.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"kind\":\"job_finished\"\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = readLocalJobTranscriptForTest(t, flat, owner, jobID)
	if !errors.As(err, new(*json.SyntaxError)) {
		t.Fatalf("newline-terminated trailing corruption error = %v", err)
	}
}

func TestReadTranscriptLocalJobReportsMissingOutput(t *testing.T) {
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, flat, owner, jobID, "/decoy", "gone\n", true)
	if err := os.Remove(filepath.Join(schema.SessionWorkDir(flat, owner), "jobs", jobID+".log")); err != nil {
		t.Fatal(err)
	}

	_, err := readLocalJobTranscriptForTest(t, flat, owner, jobID)
	if err == nil || !strings.Contains(err.Error(), "output_unavailable") {
		t.Fatalf("missing-output error = %v, want output_unavailable", err)
	}
}

func appendLocalJobOutputForTranscriptTest(t *testing.T, stateDir, owner, jobID string, retention int64, output string) {
	t.Helper()
	path := filepath.Join(schema.SessionWorkDir(stateDir, owner), "jobs", jobID+".log")
	store, err := jobstore.OpenOutputNoSync(path, retention)
	if err != nil {
		t.Fatalf("open output for append: %v", err)
	}
	if _, err := store.Append([]byte(output)); err != nil {
		_ = store.Close()
		t.Fatalf("append output: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close appended output: %v", err)
	}
}

func TestReadTranscriptJobRawPageRunningAppendContinuation(t *testing.T) {
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	initial := strings.Repeat("x", retainedoutput.PageBytes) + "before"
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", initial, jobOutputBytes, false, 0, nil)
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}

	first := execRead(t, deps, map[string]any{"transcript_ref": "job:" + jobID, "offset_bytes": float64(0)})
	requireExactKeys(t, first, "transcript_ref", "representation", "content_type", "page", "retained_start_bytes", "job_status", "continuation")
	requirePage(t, first, 0, initial[:retainedoutput.PageBytes])
	if first["job_status"] != "running" || first["retained_start_bytes"] != float64(0) {
		t.Fatalf("running page metadata = %#v", first)
	}
	page := first["page"].(map[string]any)
	if page["total_bytes"] != float64(len(initial)) {
		t.Fatalf("first snapshot total_bytes = %v, want %d", page["total_bytes"], len(initial))
	}
	continuation := first["continuation"].(map[string]any)["offset_bytes"]

	appendLocalJobOutputForTranscriptTest(t, stateDir, owner, jobID, jobOutputBytes, "-after")
	second := execRead(t, deps, map[string]any{"transcript_ref": "job:" + jobID, "offset_bytes": continuation})
	requirePage(t, second, retainedoutput.PageBytes, "before-after")
	if second["job_status"] != "running" || second["page"].(map[string]any)["total_bytes"] != float64(len(initial)+len("-after")) {
		t.Fatalf("continued running snapshot = %#v", second)
	}

	markdown, err := readLocalJobTranscriptForTest(t, stateDir, owner, jobID)
	if err != nil || !strings.Contains(markdown.Content, "before-after") || !strings.Contains(markdown.Content, ": running\n") {
		t.Fatalf("no-argument markdown changed: envelope=%#v err=%v", markdown, err)
	}
}

func TestReadTranscriptJobContinuationOutrunByPruning(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	const retention = int64(20 << 10)
	initial := strings.Repeat("a", int(retention))
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", initial, retention, false, 0, nil)
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}
	first := execRead(t, deps, map[string]any{"transcript_ref": "job:" + jobID, "offset_bytes": float64(0)})
	continuation := first["continuation"].(map[string]any)["offset_bytes"]

	appendLocalJobOutputForTranscriptTest(t, stateDir, owner, jobID, retention, strings.Repeat("b", int(retention)))
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "job:" + jobID, "offset_bytes": continuation})
	if err == nil || !strings.Contains(err.Error(), "output_unavailable") || !strings.HasSuffix(err.Error(), " 20480") {
		t.Fatalf("pruned continuation error = %v", err)
	}
}

func TestReadTranscriptJobSearchDefersRunningEOFThenMatchesAfterAppend(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	const output = "head\nneedle"
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", output, jobOutputBytes, false, 0, nil)
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}

	deferred := execRead(t, deps, map[string]any{"transcript_ref": "job:" + jobID, "output_match": "needle"})
	requireExactKeys(t, deferred,
		"transcript_ref", "output_match", "context_lines", "offset_bytes",
		"retained_start_bytes", "total_bytes", "job_status", "search_complete",
		"skipped_partial_prefix", "matches", "continuation",
	)
	if deferred["job_status"] != "running" || len(deferred["matches"].([]any)) != 0 || deferred["search_complete"] != true {
		t.Fatalf("deferred search = %#v", deferred)
	}
	continuation := deferred["continuation"].(map[string]any)["offset_bytes"]
	if continuation != float64(len("head\n")) {
		t.Fatalf("deferred continuation = %v, want %d", continuation, len("head\n"))
	}

	appendLocalJobOutputForTranscriptTest(t, stateDir, owner, jobID, jobOutputBytes, " complete\n")
	completed := execRead(t, deps, map[string]any{"transcript_ref": "job:" + jobID, "output_match": "needle", "offset_bytes": continuation})
	requireMatch(t, completed, int64(len("head\n")), nil, "needle complete", nil)
	if completed["job_status"] != "running" || completed["search_complete"] != true || completed["total_bytes"] != float64(len(output)+len(" complete\n")) {
		t.Fatalf("completed running search = %#v", completed)
	}
}

func TestReadTranscriptJobSearchEvaluatesTerminalUnterminatedEOF(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	const output = "head\nneedle"
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", output, jobOutputBytes, true, int64(len(output)), nil)
	search := execRead(t, &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}, map[string]any{"transcript_ref": "job:" + jobID, "output_match": "needle"})
	requireMatch(t, search, int64(len("head\n")), nil, "needle", nil)
	if search["job_status"] != "terminal" || search["search_complete"] != true {
		t.Fatalf("terminal search = %#v", search)
	}
}

func TestReadTranscriptJobSearchPruneBoundaryHonesty(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		output              string
		retention           int64
		match               string
		wantLines           []string
		wantSkippedFragment bool
	}{
		{
			name:                "line aligned retained start includes first matching line",
			output:              "discard\nMATCH\n",
			retention:           int64(len("MATCH\n")),
			match:               `^MATCH$`,
			wantLines:           []string{"MATCH"},
			wantSkippedFragment: false,
		},
		{
			name:                "mid line retained start skips fragment",
			output:              "discard\nPARTIAL-MATCH\nHIT\n",
			retention:           int64(len("MATCH\nHIT\n")),
			match:               `MATCH|HIT`,
			wantLines:           []string{"HIT"},
			wantSkippedFragment: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			owner := identifier.MustNewSessionID()
			jobID := identifier.MustNewJobID(owner)
			jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", tc.output, tc.retention, true, int64(len(tc.output)), nil)

			search := execRead(t, &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}, map[string]any{
				"transcript_ref": "job:" + jobID,
				"output_match":   tc.match,
			})
			matches := search["matches"].([]any)
			if len(matches) != len(tc.wantLines) {
				t.Fatalf("matches = %#v, want lines %q", matches, tc.wantLines)
			}
			for i, want := range tc.wantLines {
				if got := matches[i].(map[string]any)["line"]; got != want {
					t.Fatalf("match %d line = %q, want %q", i, got, want)
				}
			}
			if got := search["skipped_partial_prefix"]; got != tc.wantSkippedFragment {
				t.Fatalf("skipped_partial_prefix = %v, want %t; search = %#v", got, tc.wantSkippedFragment, search)
			}
		})
	}
}

func TestReadTranscriptJobPageAndSearchRetainedFailuresArePathFree(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"deleted output", "open failure", "read failure"} {
		t.Run(fault, func(t *testing.T) {
			stateDir := t.TempDir()
			owner := identifier.MustNewSessionID()
			jobID := identifier.MustNewJobID(owner)
			jobtest.Seed(t, stateDir, owner, jobID, "/decoy", "ready\n", true)
			deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}
			output := filepath.Join(schema.SessionWorkDir(stateDir, owner), "jobs", jobID+".log")
			path := output
			if fault != "deleted output" {
				path += ".meta.json"
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "open failure":
				if err := os.Symlink(path, path); err != nil {
					t.Fatal(err)
				}
			case "read failure":
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			requests := []map[string]any{
				{"transcript_ref": "job:" + jobID, "offset_bytes": float64(0)},
				{"transcript_ref": "job:" + jobID, "output_match": "ready"},
			}
			failure := func(args map[string]any) string {
				t.Helper()
				_, err := execReadTranscript(t.Context(), deps, args)
				if err == nil || !strings.HasPrefix(err.Error(), "output_unavailable:") || !strings.Contains(err.Error(), jobID) || strings.Contains(err.Error(), stateDir) {
					t.Fatalf("%v: want path-free retained output failure, got %v", args, err)
				}
				return err.Error()
			}
			var reasons []string
			for _, args := range requests {
				reasons = append(reasons, failure(args))
			}
			if fault == "deleted output" {
				return
			}
			if err := os.Remove(output); err != nil {
				t.Fatal(err)
			}
			for i, args := range requests {
				if failure(args) == reasons[i] {
					t.Errorf("%v: unreadable output reported as deleted: %s", args, reasons[i])
				}
			}
		})
	}
}

func TestReadTranscriptJobPageAndSearchValidation(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	const output = "line\n"
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", output, jobOutputBytes, false, 0, nil)
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}
	tests := []struct {
		name string
		args map[string]any
		want []string
	}{
		{name: "outline format", args: map[string]any{"transcript_ref": "job:" + jobID, "format": "outline"}, want: []string{"invalid_request", "format"}},
		{name: "outline format plus page", args: map[string]any{"transcript_ref": "job:" + jobID, "format": "outline", "offset_bytes": float64(0)}, want: []string{"invalid_request", "format", "offset_bytes"}},
		{name: "outline format plus search", args: map[string]any{"transcript_ref": "job:" + jobID, "format": "outline", "output_match": "line"}, want: []string{"invalid_request", "format", "output_match"}},
		{name: "jsonl format plus search", args: map[string]any{"transcript_ref": "job:" + jobID, "format": "jsonl", "output_match": "line"}, want: []string{"invalid_request", "format", "output_match"}},
		{name: "range", args: map[string]any{"transcript_ref": "job:" + jobID, "range": "1-2"}, want: []string{"invalid_request", "range", `{"transcript_ref":"job:<job_id>"}`}},
		{name: "expand turn", args: map[string]any{"transcript_ref": "job:" + jobID, "expand_turn": float64(1)}, want: []string{"invalid_request", "expand_turn", `{"transcript_ref":"job:<job_id>"}`}},
		{name: "invalid re2", args: map[string]any{"transcript_ref": "job:" + jobID, "output_match": "["}, want: []string{"invalid_request", "output_match"}},
		{name: "beyond eof", args: map[string]any{"transcript_ref": "job:" + jobID, "offset_bytes": float64(6)}, want: []string{"invalid_request", "[0,5]", "job_status=running"}},
		{name: "empty job ref", args: map[string]any{"transcript_ref": "job:"}, want: []string{"invalid_request", "job:<job_id>"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := execReadTranscript(context.Background(), deps, tc.args)
			if err == nil {
				t.Fatal("read succeeded, want error")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %v, want substring %q", err, want)
				}
			}
		})
	}
}

// markdown is the default view, so an explicit format=markdown must be
// accepted alongside offset_bytes and output_match on job: refs.
func TestReadTranscriptJobMarkdownWithPageAndSearchAccepted(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	const output = "line\n"
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", output, jobOutputBytes, false, 0, nil)
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}

	page := execRead(t, deps, map[string]any{"transcript_ref": "job:" + jobID, "format": "markdown", "offset_bytes": float64(0)})
	requirePage(t, page, 0, "line\n")

	search := execRead(t, deps, map[string]any{"transcript_ref": "job:" + jobID, "format": "markdown", "output_match": "line"})
	if search["job_status"] == "" {
		t.Fatalf("search result missing job_status: %#v", search)
	}
}

func TestReadTranscriptJobOffsetBeforeRetentionReportsFirstAvailable(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	const output = "DROP_ME:RETAINED"
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", output, int64(len("RETAINED")), true, int64(len(output)), nil)
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "job:" + jobID, "offset_bytes": float64(0)})
	if err == nil || !strings.Contains(err.Error(), "output_unavailable") || !strings.HasSuffix(err.Error(), " 8") {
		t.Fatalf("before-retention error = %v", err)
	}
	page := execRead(t, deps, map[string]any{"transcript_ref": "job:" + jobID, "offset_bytes": float64(8)})
	requirePage(t, page, 8, "RETAINED")
	if page["retained_start_bytes"] != float64(8) || page["job_status"] != "terminal" {
		t.Fatalf("retained page = %#v", page)
	}
}

func TestBucketAndSessionFromPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path    string
		bucket  string
		session string
	}{
		{"/state/bucket/sessions/abc.transcript.jsonl", "/state/bucket", "abc"},
		{"/tmp/evener/sessions/xyz123.transcript.jsonl", "/tmp/evener", "xyz123"},
	}
	for _, tc := range tests {
		bucket, session := bucketAndSessionFromPath(tc.path)
		if bucket != tc.bucket {
			t.Errorf("bucket = %q, want %q", bucket, tc.bucket)
		}
		if session != tc.session {
			t.Errorf("session = %q, want %q", session, tc.session)
		}
	}
}

func TestResolvedSessionMetaCurrentSession(t *testing.T) {
	t.Parallel()
	expectedMeta := schema.SessionMeta{ID: "current_session"}
	deps := &Sources{
		SessionID:   "current_session",
		CurrentMeta: func() schema.SessionMeta { return expectedMeta },
	}
	ref := bucketref.RefFor("", "current_session")
	meta := resolvedSessionMeta(deps, "/state/sessions/current_session.transcript.jsonl", ref)
	if meta.ID != "current_session" {
		t.Fatalf("meta.ID = %q", meta.ID)
	}
}

func TestResolvedSessionMetaNoCurrentMeta(t *testing.T) {
	t.Parallel()
	deps := &Sources{SessionID: "other_session"}
	// Non-current session ref, no meta.json — should degrade to zero meta with ID from path
	meta := resolvedSessionMeta(deps, "/nonexistent/sessions/xyz.transcript.jsonl", "local:xyz")
	if meta.ID != "xyz" {
		t.Fatalf("meta.ID = %q, want xyz", meta.ID)
	}
}

func TestResolvedSessionMetaNilDeps(t *testing.T) {
	t.Parallel()
	// resolvedSessionMeta dereferences deps, so passing nil panics.
	// Use an empty Sources with no currentMeta to test the fallback path.
	deps := &Sources{}
	meta := resolvedSessionMeta(deps, "/nonexistent/sessions/abc.transcript.jsonl", "local:abc")
	if meta.ID != "abc" {
		t.Fatalf("meta.ID = %q, want abc", meta.ID)
	}
}

func TestParseReadSessionTranscriptArgs(t *testing.T) {
	t.Parallel()
	t.Run("default markdown", func(t *testing.T) {
		args := map[string]any{"transcript_ref": "local:abc"}
		parsed, err := parseReadSessionTranscriptArgs(args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Format != "markdown" {
			t.Fatalf("format = %q, want markdown", parsed.Format)
		}
	})
	t.Run("format outline", func(t *testing.T) {
		parsed, err := parseReadSessionTranscriptArgs(map[string]any{"transcript_ref": "local:abc", "format": "outline"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Format != "outline" {
			t.Fatalf("format = %q", parsed.Format)
		}
	})
	t.Run("format jsonl", func(t *testing.T) {
		parsed, err := parseReadSessionTranscriptArgs(map[string]any{"transcript_ref": "local:abc", "format": "jsonl"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Format != "jsonl" {
			t.Fatalf("format = %q", parsed.Format)
		}
	})
	t.Run("unknown format", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"transcript_ref": "local:abc", "format": "xml"})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") || !strings.Contains(err.Error(), `"xml"`) {
			t.Fatalf("expected format error, got %v", err)
		}
	})
	t.Run("expand_turn negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(-1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: expand_turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("expand_turn with non-markdown", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"format": "outline", "expand_turn": float64(1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: expand_turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("offset_bytes without expanding", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"offset_bytes": float64(10)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: offset_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("offset_bytes negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "offset_bytes": float64(-1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: offset_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes without expanding", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"max_bytes": float64(100)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(-1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes zero", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(0)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes too large", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(transcriptview.MaxExpansionBytes + 1)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes valid with expand_turn", func(t *testing.T) {
		parsed, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(1024)})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.MaxBytes != 1024 {
			t.Fatalf("max_bytes = %d", parsed.MaxBytes)
		}
	})
	t.Run("offset_bytes valid with expand_turn", func(t *testing.T) {
		parsed, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "offset_bytes": float64(100)})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.OffsetBytes != 100 {
			t.Fatalf("offset_bytes = %d", parsed.OffsetBytes)
		}
	})
}

func TestReadSessionTranscriptArgs(t *testing.T) {
	t.Parallel()
	args := readSessionTranscriptArgs{
		TranscriptRef: "local:abc",
		Format:        "markdown",
		Range:         "1-5",
		OffsetBytes:   100,
		MaxBytes:      1024,
	}
	if args.TranscriptRef != "local:abc" {
		t.Fatalf("ref = %q", args.TranscriptRef)
	}
}

func TestParseReadSessionTranscriptArgsExpandTurnValid(t *testing.T) {
	t.Parallel()
	expand := 2
	parsed, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(2)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ExpandTurn == nil || *parsed.ExpandTurn != 2 {
		t.Fatalf("expand_turn = %v, want 2", parsed.ExpandTurn)
	}
	_ = expand
}

func TestParseReadSessionTranscriptArgsWhitespaceTrimmingTranscript(t *testing.T) {
	t.Parallel()
	parsed, err := parseReadSessionTranscriptArgs(map[string]any{
		"transcript_ref": "  local:abc  ",
		"format":         "  markdown  ",
		"range":          "  1-5  ",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.TranscriptRef != "local:abc" {
		t.Fatalf("ref = %q", parsed.TranscriptRef)
	}
	if parsed.Format != "markdown" {
		t.Fatalf("format = %q", parsed.Format)
	}
	if parsed.Range != "1-5" {
		t.Fatalf("range = %q", parsed.Range)
	}
}

func TestParseReadSessionTranscriptArgsExpandTurnWithMarkdown(t *testing.T) {
	t.Parallel()
	parsed, err := parseReadSessionTranscriptArgs(map[string]any{
		"format":      "markdown",
		"expand_turn": float64(3),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ExpandTurn == nil || *parsed.ExpandTurn != 3 {
		t.Fatalf("expand_turn = %v", parsed.ExpandTurn)
	}
}

func TestResolvedSessionMetaPrefersTheLiveSession(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	current, absent := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: current})
	deps := &Sources{StateDir: dir, SessionID: current, CurrentMeta: func() schema.SessionMeta {
		return schema.SessionMeta{ID: current, Name: "live"}
	}}
	if meta := resolvedSessionMeta(deps, schema.SessionTranscriptPath(dir, current), bucketref.RefFor("", current)); meta.Name != "live" {
		t.Errorf("live session meta = %+v", meta)
	}
	if meta := resolvedSessionMeta(deps, schema.SessionTranscriptPath(dir, absent), bucketref.RefFor("", absent)); meta.ID != absent {
		t.Errorf("fallback meta = %+v, want an ID-only record", meta)
	}
}

// Reading a session transcript answers in the format asked for, markdown by
// default, and refuses a format it does not know.
func TestReadSessionTranscriptAnswersInTheRequestedFormat(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	current := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: current})
	deps := &Sources{StateDir: dir, SessionID: current}
	ref := bucketref.RefFor("", current)
	read := func(format string) any {
		t.Helper()
		got, err := execReadSessionTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "format": format})
		if err != nil {
			t.Fatalf("format %q: %v", format, err)
		}
		return got
	}

	for _, format := range []string{"", transcriptview.FormatMarkdown} {
		envelope, ok := read(format).(transcriptview.MarkdownEnvelope)
		if !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatMarkdown || envelope.Meta.TurnsTotal != 0 || envelope.Content == "" {
			t.Errorf("format %q envelope = %#v", format, envelope)
		}
	}
	if envelope, ok := read(transcriptview.FormatOutline).(transcriptview.OutlineEnvelope); !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatOutline || envelope.TurnsTotal != 0 {
		t.Errorf("outline envelope = %#v", envelope)
	}
	if envelope, ok := read(transcriptview.FormatJSONL).(transcriptview.RawEnvelope); !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatJSONL || envelope.Meta.LinesReturned != 1 {
		t.Errorf("jsonl envelope = %#v", envelope)
	}
	if _, err := execReadSessionTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "format": "future"}); err == nil {
		t.Error("an unknown format was accepted")
	}
}
