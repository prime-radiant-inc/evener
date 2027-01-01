package agent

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
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestReadTranscriptReadsShellJobRef(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jm := s.jobManager
	rec, err := jm.createShell(createShellOpts{Command: "printf hello"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	run := runningJobByID(t, jm, rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("hello\n")); err != nil {
		t.Fatalf("appendJobOutput: %v", err)
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "read",
		Name:      "read_transcript",
		Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":"job:%s"}`, rec.JobID)),
	})
	if res.IsError {
		t.Fatalf("read_transcript returned error: %s", res.Output)
	}
	var out transcriptview.MarkdownEnvelope
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, res.Output)
	}
	if out.TranscriptRef != "job:"+rec.JobID {
		t.Fatalf("transcript_ref = %q, want job:%s", out.TranscriptRef, rec.JobID)
	}
	if out.ContentType != "text/markdown" {
		t.Fatalf("content_type = %q, want text/markdown", out.ContentType)
	}
	if !strings.Contains(out.Content, "hello") {
		t.Fatalf("content missing shell output: %q", out.Content)
	}
	if !strings.Contains(out.Content, "total_bytes: 6") {
		t.Fatalf("content missing retained byte count: %q", out.Content)
	}
	if strings.Contains(out.Content, "dropped_bytes:") {
		t.Fatalf("complete output should not report dropped bytes: %q", out.Content)
	}
}

// TestReadTranscriptReadsUnpersistedShellJobRef covers a job owned by a
// session with no state dir. Its store lives under the process's unpersisted
// state root, and the read bounds its symlink refusal at that root, so a temp
// dir reached through a symlink (macOS's /var -> /private/var) does not refuse
// the read.
func TestReadTranscriptReadsUnpersistedShellJobRef(t *testing.T) {
	s := newTestSession(t)
	jm := s.jobManager
	rec, err := jm.createShell(createShellOpts{Command: "printf hello"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	// Assert the session is unpersisted, so the test cannot silently start
	// covering the state-dir path.
	if got := s.StateDir(); got != "" {
		t.Fatalf("session state dir = %q, want empty so the job store uses the unpersisted root", got)
	}
	owner, err := identifier.JobOwnerSessionID(rec.JobID)
	if err != nil {
		t.Fatalf("JobOwnerSessionID: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(schema.SessionWorkDir("", owner), "jobs.jsonl")); statErr != nil {
		t.Fatalf("job journal is not under the unpersisted state root: %v", statErr)
	}

	run := runningJobByID(t, jm, rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("hello\n")); err != nil {
		t.Fatalf("appendJobOutput: %v", err)
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "read",
		Name:      "read_transcript",
		Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":"job:%s"}`, rec.JobID)),
	})
	if res.IsError {
		t.Fatalf("read_transcript of an unpersisted job returned error: %s", res.Output)
	}
	var out transcriptview.MarkdownEnvelope
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, res.Output)
	}
	if !strings.Contains(out.Content, "hello") {
		t.Fatalf("content missing shell output: %q", out.Content)
	}
}

func readBoundTranscript(t *testing.T, sources *transcripttool.Sources, args map[string]any, dest any) {
	t.Helper()
	reg := tool.NewRegistry()
	for _, registered := range transcripttool.Tools(sources) {
		if err := reg.Register(registered); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res := callRegisteredTool(t, reg, nil, "read_transcript", string(raw))
	if res.IsError || res.Truncated {
		t.Fatalf("read_transcript: %+v", res)
	}
	if err := json.Unmarshal([]byte(res.Output), dest); err != nil {
		t.Fatalf("decode read_transcript: %v (output: %s)", err, res.Output)
	}
}

func TestReadTranscriptSearchEnvelopeStaysBelowRegistryBackstop(t *testing.T) {
	t.Parallel()
	const maxPatternChars = 65_536
	s := newArtifactTestRoot(t)
	ref, err := s.artifactStore.Put([]byte("short retained line\n"))
	if err != nil {
		t.Fatalf("put artifact: %v", err)
	}
	pattern := strings.Repeat("<", maxPatternChars) // Go's JSON encoder expands each rune to \\u003c.
	args, err := json.Marshal(map[string]any{"transcript_ref": ref, "output_match": pattern})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	result := s.execTool(context.Background(), llm.ToolCallData{
		ID: "large-read-transcript-search", Name: "read_transcript", Type: "function", Arguments: args,
	}, "")
	if result.IsError {
		t.Fatalf("large valid RE2 search failed: %s", result.Output)
	}
	if result.Truncated {
		t.Fatalf("search relied on generic truncation: %#v", result)
	}
	if !json.Valid([]byte(result.Output)) {
		t.Fatalf("search response is not exact JSON: %q", result.Output)
	}
	if got := len([]rune(result.Output)); got >= transcripttool.MaxChars {
		t.Fatalf("serialized search response = %d characters, want < %d", got, transcripttool.MaxChars)
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(result.Output), &envelope); err != nil {
		t.Fatalf("decode exact response: %v", err)
	}
	if envelope["output_match"] != pattern || envelope["transcript_ref"] != ref {
		t.Fatalf("search envelope lost fixed fields: keys=%v", envelope)
	}
}

func TestForeignTranscriptReadDoesNotBroadenJobTools(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	foreign := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	caller := newSession(t, withConfig(SessionConfig{StateDir: current, MaxSubagentDepth: 1}))
	foreignOwner := identifier.MustNewSessionID()
	foreignJobID := identifier.MustNewJobID(foreignOwner)
	jobtest.SeedRecord(t, foreign, foreignOwner, foreignJobID, "/untrusted/decoy.log", "FOREIGN_MARKER\n", job.MaxOutputRetentionBytes, false, 0, nil)
	var envelope transcriptview.MarkdownEnvelope
	readBoundTranscript(t, caller.transcriptSources(), map[string]any{"transcript_ref": "job:" + foreignJobID}, &envelope)
	if !strings.Contains(envelope.Content, "FOREIGN_MARKER") || envelope.TranscriptRef != "job:"+foreignJobID {
		t.Fatalf("foreign envelope = %+v", envelope)
	}

	listedValue, err := jobListTool(caller, map[string]any{}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("job_list: %v", err)
	}
	listed := listedValue.(tool.StateResult).State.(jobListResult)
	for _, job := range listed.Items {
		if job.JobID == foreignJobID {
			t.Fatalf("job_list disclosed foreign job %q", foreignJobID)
		}
	}
	if _, err := jobStatusTool(caller, map[string]any{"job_id": foreignJobID}, jobToolResultDefaultMaxChar); !errors.Is(err, jobview.ErrNotFound) {
		t.Fatalf("job_status error = %v, want scoped not found", err)
	}
	if _, err := jobStopTool(context.Background(), caller, map[string]any{"job_id": foreignJobID}, jobToolResultDefaultMaxChar); !errors.Is(err, jobview.ErrNotFound) {
		t.Fatalf("job_stop error = %v, want scoped not found", err)
	}
	if _, err := jobWatchTool(caller, map[string]any{
		"operation": "create", "source": foreignJobID,
		"events": []any{"job.notification"},
	}, jobToolResultDefaultMaxChar); err == nil {
		t.Fatal("job_watch accepted foreign source")
	}
}
