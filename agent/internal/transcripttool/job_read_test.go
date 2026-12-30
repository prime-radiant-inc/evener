package transcripttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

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
