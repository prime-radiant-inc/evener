package transcripttool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp/syntax"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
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
