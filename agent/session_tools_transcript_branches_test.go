package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// ---------------------------------------------------------------------------
// transcriptTools
// ---------------------------------------------------------------------------

func TestTranscriptToolsNilDeps(t *testing.T) {
	t.Parallel()
	tools := transcriptTools(nil)
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool (read_transcript only), got %d", len(tools))
	}
	if tools[0].Definition.Name != "read_transcript" {
		t.Fatalf("expected read_transcript, got %q", tools[0].Definition.Name)
	}
	for _, tl := range tools {
		if tl.Limit.MaxChars != transcriptToolMaxChars {
			t.Fatalf("expected MaxChars=%d, got %d", transcriptToolMaxChars, tl.Limit.MaxChars)
		}
	}
}

func TestTranscriptToolsWithStateDir(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{stateDir: "/tmp/some-state"}
	tools := transcriptTools(deps)
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
}

// ---------------------------------------------------------------------------
// parseRetainedReadArgs
// ---------------------------------------------------------------------------

func TestParseRetainedReadArgs(t *testing.T) {
	t.Parallel()
	t.Run("default no special args", func(t *testing.T) {
		args := map[string]any{"transcript_ref": "local:abc"}
		parsed, op, err := parseRetainedReadArgs(args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if op != retainedReadDefault {
			t.Fatalf("expected default operation, got %d", op)
		}
		if parsed.Ref != "local:abc" {
			t.Fatalf("ref = %q", parsed.Ref)
		}
	})
	t.Run("search with output_match", func(t *testing.T) {
		args := map[string]any{"transcript_ref": "job:123", "output_match": "ERROR"}
		parsed, op, err := parseRetainedReadArgs(args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if op != retainedReadSearch {
			t.Fatalf("expected search operation, got %d", op)
		}
		if parsed.OutputMatch != "ERROR" {
			t.Fatalf("output_match = %q", parsed.OutputMatch)
		}
	})
	t.Run("page with offset_bytes", func(t *testing.T) {
		args := map[string]any{"transcript_ref": "job:123", "offset_bytes": float64(42)}
		parsed, op, err := parseRetainedReadArgs(args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if op != retainedReadPage {
			t.Fatalf("expected page operation, got %d", op)
		}
		if !parsed.OffsetSet || parsed.OffsetBytes != 42 {
			t.Fatalf("offset = %v (set=%v)", parsed.OffsetBytes, parsed.OffsetSet)
		}
	})
	t.Run("context_lines without output_match", func(t *testing.T) {
		_, _, err := parseRetainedReadArgs(map[string]any{"context_lines": float64(3)})
		if err == nil || !strings.Contains(err.Error(), "context_lines requires output_match") {
			t.Fatalf("expected context_lines error, got %v", err)
		}
	})
	t.Run("context_lines negative", func(t *testing.T) {
		_, _, err := parseRetainedReadArgs(map[string]any{"output_match": "x", "context_lines": float64(-1)})
		if err == nil || !strings.Contains(err.Error(), "context_lines must be between 0 and 10") {
			t.Fatalf("expected context_lines range error, got %v", err)
		}
	})
	t.Run("context_lines too high", func(t *testing.T) {
		_, _, err := parseRetainedReadArgs(map[string]any{"output_match": "x", "context_lines": float64(11)})
		if err == nil || !strings.Contains(err.Error(), "context_lines must be between 0 and 10") {
			t.Fatalf("expected context_lines range error, got %v", err)
		}
	})
	t.Run("context_lines valid", func(t *testing.T) {
		parsed, _, err := parseRetainedReadArgs(map[string]any{"output_match": "x", "context_lines": float64(5)})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.ContextLines != 5 {
			t.Fatalf("context_lines = %d", parsed.ContextLines)
		}
	})
	t.Run("output_match too large", func(t *testing.T) {
		huge := strings.Repeat("x", retainedOutputMatchMaxChars+1)
		_, _, err := parseRetainedReadArgs(map[string]any{"output_match": huge})
		if err == nil || !strings.Contains(err.Error(), "output_match must be at most") {
			t.Fatalf("expected output_match size error, got %v", err)
		}
	})
	t.Run("offset_bytes negative", func(t *testing.T) {
		_, _, err := parseRetainedReadArgs(map[string]any{"offset_bytes": float64(-1)})
		if err == nil || !strings.Contains(err.Error(), "offset_bytes must be non-negative") {
			t.Fatalf("expected offset error, got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// toolexec.RetainedReadIncompatibleFields
// ---------------------------------------------------------------------------

func TestRetainedReadIncompatibleFields(t *testing.T) {
	t.Parallel()
	t.Run("artifact range rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "artifact", map[string]any{"range": "1-5"}, retainedReadDefault, "range applies only to session")
	})
	t.Run("artifact expand_turn rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "artifact", map[string]any{"expand_turn": float64(1)}, retainedReadDefault, "expand_turn applies only to session")
	})
	t.Run("artifact format rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "artifact", map[string]any{"format": "markdown"}, retainedReadDefault, "format is not supported for artifact")
	})
	t.Run("artifact valid no special args", func(t *testing.T) {
		assertRetainedReadModeError(t, "artifact", map[string]any{"transcript_ref": "artifact:abc"}, retainedReadDefault, "")
	})
	t.Run("job range rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"range": "1-5"}, retainedReadDefault, "range applies only to session")
	})
	t.Run("job expand_turn rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"expand_turn": float64(1)}, retainedReadDefault, "expand_turn applies only to session")
	})
	t.Run("job format with offset rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "jsonl", "offset_bytes": float64(1)}, retainedReadPage, "format cannot be combined")
	})
	t.Run("job format markdown with offset accepted", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "markdown", "offset_bytes": float64(1)}, retainedReadPage, "")
	})
	t.Run("job format markdown with output_match accepted", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "markdown", "output_match": "READY"}, retainedReadSearch, "")
	})
	t.Run("job format non-markdown", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "jsonl"}, retainedReadDefault, "job: refs support only format=markdown")
	})
	t.Run("job format markdown ok", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "markdown"}, retainedReadDefault, "")
	})
	t.Run("job no format ok", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{}, retainedReadDefault, "")
	})
}

func assertRetainedReadModeError(t *testing.T, refKind string, args map[string]any, operation retainedReadOperation, want string) {
	t.Helper()
	incompatible := toolexec.RetainedReadIncompatibleFields(refKind, args)
	if len(incompatible) == 0 {
		if want != "" {
			t.Fatalf("incompatible fields = none, want error containing %q", want)
		}
		return
	}
	err := retainedReadArgsValidationError(refKind, args, incompatible, nil, operation)
	if want == "" || !strings.Contains(err.Error(), want) {
		t.Fatalf("mode validation error = %v, want substring %q", err, want)
	}
}

// ---------------------------------------------------------------------------
// compileOutputMatch
// ---------------------------------------------------------------------------

func TestCompileOutputMatch(t *testing.T) {
	t.Parallel()
	t.Run("valid regex", func(t *testing.T) {
		re, err := compileOutputMatch("ERR.*")
		if err != nil || re == nil {
			t.Fatalf("expected valid regex, got re=%v err=%v", re, err)
		}
	})
	t.Run("invalid regex", func(t *testing.T) {
		_, err := compileOutputMatch("[")
		if err == nil || !strings.Contains(err.Error(), "output_match is not valid RE2") {
			t.Fatalf("expected invalid regex error, got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// validArtifactTranscriptRef
// ---------------------------------------------------------------------------

func TestValidArtifactTranscriptRef(t *testing.T) {
	t.Parallel()
	tests := []struct {
		ref  string
		want bool
	}{
		{"artifact:" + strings.Repeat("a", 32), true},
		{"artifact:" + strings.Repeat("0", 32), true},
		{"artifact:" + strings.Repeat("f", 32), true},
		{"artifact:" + strings.Repeat("9", 32), true},
		{"artifact:abc", false},                        // too short
		{"artifact:" + strings.Repeat("g", 32), false}, // non-hex char
		{"artifact:" + strings.Repeat("A", 32), false}, // uppercase not hex lowercase
		{"notartifact:" + strings.Repeat("a", 32), false},
		{"", false},
		{strings.Repeat("a", 32), false}, // missing prefix
	}
	for _, tc := range tests {
		if got := validArtifactTranscriptRef(tc.ref); got != tc.want {
			t.Errorf("validArtifactTranscriptRef(%q) = %v, want %v", tc.ref, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// parseJobTranscriptID
// ---------------------------------------------------------------------------

func TestParseJobTranscriptID(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		id, err := parseJobTranscriptID("job:abc123")
		if err != nil || id != "abc123" {
			t.Fatalf("id=%q err=%v", id, err)
		}
	})
	t.Run("with whitespace", func(t *testing.T) {
		id, err := parseJobTranscriptID("job:  abc123  ")
		if err != nil || id != "abc123" {
			t.Fatalf("id=%q err=%v", id, err)
		}
	})
	t.Run("empty after prefix", func(t *testing.T) {
		_, err := parseJobTranscriptID("job:")
		if err == nil || !strings.Contains(err.Error(), "must be job:<job_id>") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("only whitespace", func(t *testing.T) {
		_, err := parseJobTranscriptID("job:   ")
		if err == nil {
			t.Fatalf("expected error for whitespace-only job id")
		}
	})
}

// ---------------------------------------------------------------------------
// renderJobTranscript / renderDelegateJobTranscript / renderShellJobTranscript
// ---------------------------------------------------------------------------

func TestRetainedPageResult(t *testing.T) {
	t.Parallel()
	page := retainedPage{
		OffsetBytes:   10,
		BytesReturned: 5,
		TotalBytes:    100,
		Encoding:      "utf8",
		Data:          "hello",
		Continuation:  &retainedContinuation{OffsetBytes: 15},
	}
	env := retainedPageResult("job:abc", 5, "completed", page)
	if env.TranscriptRef != "job:abc" {
		t.Fatalf("ref = %q", env.TranscriptRef)
	}
	if env.Representation != "raw_bytes" {
		t.Fatalf("representation = %q", env.Representation)
	}
	if env.ContentType != "text/plain" {
		t.Fatalf("content_type = %q", env.ContentType)
	}
	if env.Page.Data != "hello" {
		t.Fatalf("data = %q", env.Page.Data)
	}
	if env.RetainedStartByte != 5 {
		t.Fatalf("retainedStart = %d", env.RetainedStartByte)
	}
	if env.JobStatus != "completed" {
		t.Fatalf("jobStatus = %q", env.JobStatus)
	}
	if env.Continuation == nil || env.Continuation.OffsetBytes != 15 {
		t.Fatalf("continuation = %v", env.Continuation)
	}
}

func TestRetainedPageResultNoContinuation(t *testing.T) {
	t.Parallel()
	page := retainedPage{
		OffsetBytes:   0,
		BytesReturned: 5,
		TotalBytes:    5,
		Encoding:      "utf8",
		Data:          "hello",
	}
	env := retainedPageResult("job:xyz", 0, "", page)
	if env.Continuation != nil {
		t.Fatalf("expected nil continuation")
	}
}

// ---------------------------------------------------------------------------
// retainedSearchResultFor
// ---------------------------------------------------------------------------

func TestRetainedSearchResultFor(t *testing.T) {
	t.Parallel()
	t.Run("nil before/after get initialized", func(t *testing.T) {
		result := retainedSearchEnvelope{
			Matches: []retainedSearchMatch{
				{Line: "match1", Before: nil, After: nil},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "match", ContextLines: 2}
		out := retainedSearchResultFor(args, "running", result)
		if out.TranscriptRef != "job:abc" {
			t.Fatalf("ref = %q", out.TranscriptRef)
		}
		if out.JobStatus != "running" {
			t.Fatalf("status = %q", out.JobStatus)
		}
		if len(out.Matches) != 1 {
			t.Fatalf("expected 1 match")
		}
		if out.Matches[0].Before == nil {
			t.Fatalf("expected Before to be initialized to empty slice")
		}
		if out.Matches[0].After == nil {
			t.Fatalf("expected After to be initialized to empty slice")
		}
	})
	t.Run("with before/after preserved", func(t *testing.T) {
		result := retainedSearchEnvelope{
			Matches: []retainedSearchMatch{
				{Line: "match1", Before: []string{"ctx1"}, After: []string{"ctx2"}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "match"}
		out := retainedSearchResultFor(args, "", result)
		if len(out.Matches[0].Before) != 1 || out.Matches[0].Before[0] != "ctx1" {
			t.Fatalf("Before not preserved: %v", out.Matches[0].Before)
		}
		if len(out.Matches[0].After) != 1 || out.Matches[0].After[0] != "ctx2" {
			t.Fatalf("After not preserved: %v", out.Matches[0].After)
		}
	})
}

// ---------------------------------------------------------------------------
// boundedRetainedSearchResult
// ---------------------------------------------------------------------------

func TestBoundedRetainedSearchResult(t *testing.T) {
	t.Parallel()
	t.Run("within limit", func(t *testing.T) {
		result := retainedSearchEnvelope{
			Matches: []retainedSearchMatch{
				{Line: "small match", Before: []string{}, After: []string{}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "small"}
		out, err := boundedRetainedSearchResult(args, "completed", result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.TranscriptRef != "job:abc" {
			t.Fatalf("ref = %q", out.TranscriptRef)
		}
	})
	t.Run("over limit", func(t *testing.T) {
		huge := strings.Repeat("x", transcriptToolMaxChars+1)
		result := retainedSearchEnvelope{
			Matches: []retainedSearchMatch{
				{Line: huge, Before: []string{}, After: []string{}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: huge}
		_, err := boundedRetainedSearchResult(args, "", result)
		if err == nil || !strings.Contains(err.Error(), "output_match is too large") {
			t.Fatalf("expected too-large error, got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// bucketAndSessionFromPath
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// resolvedSessionMeta
// ---------------------------------------------------------------------------

func TestResolvedSessionMetaCurrentSession(t *testing.T) {
	t.Parallel()
	expectedMeta := schema.SessionMeta{ID: "current_session"}
	deps := &toolDeps{
		sessionID:   "current_session",
		currentMeta: func() schema.SessionMeta { return expectedMeta },
	}
	ref := encodeRef("", "current_session")
	meta := resolvedSessionMeta(deps, "/state/sessions/current_session.transcript.jsonl", ref)
	if meta.ID != "current_session" {
		t.Fatalf("meta.ID = %q", meta.ID)
	}
}

func TestResolvedSessionMetaNoCurrentMeta(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{sessionID: "other_session"}
	// Non-current session ref, no meta.json — should degrade to zero meta with ID from path
	meta := resolvedSessionMeta(deps, "/nonexistent/sessions/xyz.transcript.jsonl", "local:xyz")
	if meta.ID != "xyz" {
		t.Fatalf("meta.ID = %q, want xyz", meta.ID)
	}
}

func TestResolvedSessionMetaNilDeps(t *testing.T) {
	t.Parallel()
	// resolvedSessionMeta dereferences deps, so passing nil panics.
	// Use an empty toolDeps with no currentMeta to test the fallback path.
	deps := &toolDeps{}
	meta := resolvedSessionMeta(deps, "/nonexistent/sessions/abc.transcript.jsonl", "local:abc")
	if meta.ID != "abc" {
		t.Fatalf("meta.ID = %q, want abc", meta.ID)
	}
}

// ---------------------------------------------------------------------------
// projectToolResultsForTranscript
// ---------------------------------------------------------------------------

func TestProjectToolResultsForTranscriptNoProjection(t *testing.T) {
	t.Parallel()
	calls := []llm.ToolCallData{{Name: "read_file", Arguments: json.RawMessage(`{}`)}}
	results := []tool.ExecResult{{ToolName: "read_file", Output: `{"content":"hello"}`}}
	parts := []llm.ContentPart{{ToolResult: &llm.ToolResultData{Content: "original"}}}
	out := projectToolResultsForTranscript(calls, results, parts)
	// No API log results, so parts should be returned unchanged (same backing)
	if &out[0] != &parts[0] {
		t.Fatal("parts were copied although no result needed projecting")
	}
	if content, ok := out[0].ToolResult.Content.(string); !ok || content != "original" {
		t.Fatalf("content should be unchanged, got %v", out[0].ToolResult.Content)
	}
}

func TestProjectToolResultsForTranscriptWithProjection(t *testing.T) {
	t.Parallel()
	// Call with source=api_log triggers projection
	resultJSON := `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"}}`
	calls := []llm.ToolCallData{{
		Name:      "read_session_transcript",
		Arguments: json.RawMessage(`{"source":"api_log"}`),
	}}
	results := []tool.ExecResult{{ToolName: "read_session_transcript", Output: resultJSON}}
	parts := []llm.ContentPart{{ToolResult: &llm.ToolResultData{Content: "original"}}}
	out := projectToolResultsForTranscript(calls, results, parts)
	if content, ok := out[0].ToolResult.Content.(string); !ok || content == "original" {
		t.Fatalf("content should be projected to placeholder, got %v", out[0].ToolResult.Content)
	}
	if c, _ := out[0].ToolResult.Content.(string); !strings.Contains(c, "api_log") {
		t.Fatalf("expected api_log in projected content: %q", c)
	}
}

func TestProjectToolResultsForTranscriptInvalidUnknownCallPreservesDiagnostic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args func() []byte
	}{
		{
			name: "invalid UTF-8",
			args: func() []byte {
				args := append([]byte(`{"source":"api_log","hint":"`), 0xff)
				return append(args, []byte(`"}`)...)
			},
		},
		{
			name: "over limit",
			args: func() []byte {
				base := `{"source":"api_log"}`
				return []byte(base + strings.Repeat(" ", tool.MaxToolArgumentBytes+1-len(base)))
			},
		},
		{
			name: "numeric overflow",
			args: func() []byte {
				return []byte(`{"source":"api_log","overflow":1e1000}`)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const diagnostic = "invalid_request: unknown tool read_session_transcript"
			calls := []llm.ToolCallData{{Name: "read_session_transcript", Arguments: tc.args()}}
			results := []tool.ExecResult{{ToolName: "read_session_transcript", Output: diagnostic, FullOutput: diagnostic, IsError: true, PrevalOnly: true}}
			parts := []llm.ContentPart{{ToolResult: &llm.ToolResultData{Content: diagnostic}}}

			out := projectToolResultsForTranscript(calls, results, parts)
			content, ok := out[0].ToolResult.Content.(string)
			if !ok || content != diagnostic {
				t.Fatalf("projected raw-rejected diagnostic = %#v, want exact %q", out[0].ToolResult.Content, diagnostic)
			}
		})
	}
}

func TestProjectToolResultsForTranscriptResultIdentitySurvivesCallDecodeError(t *testing.T) {
	t.Parallel()
	const resultJSON = `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"}}`
	calls := []llm.ToolCallData{{Name: "read_session_transcript", Arguments: json.RawMessage(`{"source":"api_log","overflow":1e1000}`)}}
	results := []tool.ExecResult{{ToolName: "read_session_transcript", Output: resultJSON, PrevalOnly: true}}
	parts := []llm.ContentPart{{ToolResult: &llm.ToolResultData{Content: "original"}}}

	out := projectToolResultsForTranscript(calls, results, parts)
	content, ok := out[0].ToolResult.Content.(string)
	if !ok || content == "original" || !strings.Contains(content, `"att_1"`) {
		t.Fatalf("independently identified API-log result = %#v, want projected result placeholder", out[0].ToolResult.Content)
	}
}

func TestProjectToolResultsForTranscriptNilToolResult(t *testing.T) {
	t.Parallel()
	calls := []llm.ToolCallData{{Name: "read_session_transcript", Arguments: json.RawMessage(`{"source":"api_log"}`)}}
	results := []tool.ExecResult{{ToolName: "read_session_transcript", Output: `{"source":"api_log"}`}}
	parts := []llm.ContentPart{{ToolResult: nil}}
	out := projectToolResultsForTranscript(calls, results, parts)
	if out[0].ToolResult != nil {
		t.Fatalf("nil ToolResult should be preserved")
	}
}

func TestProjectToolResultsForTranscriptIndexOutOfRange(t *testing.T) {
	t.Parallel()
	// More parts than calls/results — extra parts should be preserved
	parts := []llm.ContentPart{
		{ToolResult: &llm.ToolResultData{Content: "first"}},
		{ToolResult: &llm.ToolResultData{Content: "second"}},
	}
	out := projectToolResultsForTranscript(nil, nil, parts)
	if out[1].ToolResult.Content != "second" {
		t.Fatalf("second part should be unchanged")
	}
}

// ---------------------------------------------------------------------------
// apiLogResultTranscriptPlaceholder
// ---------------------------------------------------------------------------

func TestApiLogResultTranscriptPlaceholderNotAPILog(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{Name: "read_file", Arguments: json.RawMessage(`{}`)}
	result := tool.ExecResult{ToolName: "read_file", Output: `{"content":"hello"}`}
	_, ok := apiLogResultTranscriptPlaceholder(call, result)
	if ok {
		t.Fatalf("expected ok=false for non-api_log result")
	}
}

func TestApiLogResultTranscriptPlaceholderCallIsAPILog(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		Name:      "read_session_transcript",
		Arguments: json.RawMessage(`{"source":"api_log"}`),
	}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: `{"source":"transcript"}`}
	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true for call with source=api_log")
	}
	if !strings.Contains(placeholder, "api_log") {
		t.Fatalf("expected api_log in placeholder: %q", placeholder)
	}
	if !strings.Contains(placeholder, "private_evidence_omitted") {
		t.Fatalf("expected private_evidence_omitted in placeholder")
	}
}

func TestApiLogResultTranscriptPlaceholderCallWithAttemptID(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		Name:      "other_tool",
		Arguments: json.RawMessage(`{"attempt_id":"att_123"}`),
	}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: `{"source":"transcript"}`}
	_, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true for call with attempt_id")
	}
}

func TestApiLogResultTranscriptPlaceholderResultIsAPILog(t *testing.T) {
	t.Parallel()
	resultJSON := `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"}}`
	call := llm.ToolCallData{Name: "other", Arguments: json.RawMessage(`{}`)}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}
	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true")
	}
	if !strings.Contains(placeholder, "att_1") {
		t.Fatalf("expected attempt_id in placeholder: %q", placeholder)
	}
}

func TestApiLogResultTranscriptPlaceholderResultWithBody(t *testing.T) {
	t.Parallel()
	resultJSON := `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"},"body":{"body":"data","offset_bytes":10}}`
	call := llm.ToolCallData{Name: "x", Arguments: json.RawMessage(`{}`)}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}
	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true")
	}
	if !strings.Contains(placeholder, "data") {
		t.Fatalf("expected body data in placeholder: %q", placeholder)
	}
}

func TestApiLogResultTranscriptPlaceholderResultWithContinuation(t *testing.T) {
	t.Parallel()
	resultJSON := `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"},"continuation":{"attempt_id":"att_2","body":"cont"}}`
	call := llm.ToolCallData{Name: "x", Arguments: json.RawMessage(`{}`)}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}
	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true")
	}
	if !strings.Contains(placeholder, "att_2") {
		t.Fatalf("expected continuation attempt_id in placeholder: %q", placeholder)
	}
}

// ---------------------------------------------------------------------------
// parseReadSessionTranscriptArgs
// ---------------------------------------------------------------------------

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
		if err == nil || !strings.Contains(err.Error(), "unknown format") {
			t.Fatalf("expected format error, got %v", err)
		}
	})
	t.Run("expand_turn negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(-1)})
		if err == nil || !strings.Contains(err.Error(), "expand_turn must be non-negative") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("expand_turn with non-markdown", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"format": "outline", "expand_turn": float64(1)})
		if err == nil || !strings.Contains(err.Error(), "expand_turn applies only to transcript markdown") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("offset_bytes without expanding", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"offset_bytes": float64(10)})
		if err == nil || !strings.Contains(err.Error(), "offset_bytes requires expand_turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("offset_bytes negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "offset_bytes": float64(-1)})
		if err == nil || !strings.Contains(err.Error(), "offset_bytes must be non-negative") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes without expanding", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"max_bytes": float64(100)})
		if err == nil || !strings.Contains(err.Error(), "max_bytes requires expand_turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes negative", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(-1)})
		if err == nil || !strings.Contains(err.Error(), "max_bytes must be between") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes zero", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(0)})
		if err == nil || !strings.Contains(err.Error(), "max_bytes must be between") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("max_bytes too large", func(t *testing.T) {
		_, err := parseReadSessionTranscriptArgs(map[string]any{"expand_turn": float64(1), "max_bytes": float64(transcriptview.MaxExpansionBytes + 1)})
		if err == nil || !strings.Contains(err.Error(), "max_bytes must be between") {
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

// ---------------------------------------------------------------------------
// execReadTranscript rejected params
// ---------------------------------------------------------------------------

func TestExecReadTranscriptRejectedParams(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	t.Run("source rejected", func(t *testing.T) {
		_, err := execReadTranscript(context.Background(), deps, map[string]any{"source": "api_log"})
		if err == nil || !strings.Contains(err.Error(), "invalid_request: source is not supported") {
			t.Fatalf("expected source rejection, got %v", err)
		}
	})
	t.Run("attempt_id rejected", func(t *testing.T) {
		_, err := execReadTranscript(context.Background(), deps, map[string]any{"attempt_id": "att_1"})
		if err == nil || !strings.Contains(err.Error(), "invalid_request: attempt_id is not supported") {
			t.Fatalf("expected attempt_id rejection, got %v", err)
		}
	})
	t.Run("body rejected", func(t *testing.T) {
		_, err := execReadTranscript(context.Background(), deps, map[string]any{"body": "request"})
		if err == nil || !strings.Contains(err.Error(), "invalid_request: body is not supported") {
			t.Fatalf("expected body rejection, got %v", err)
		}
	})
	t.Run("max_bytes rejected", func(t *testing.T) {
		_, err := execReadTranscript(context.Background(), deps, map[string]any{"max_bytes": float64(100)})
		if err == nil || !strings.Contains(err.Error(), "invalid_request: max_bytes is not supported") {
			t.Fatalf("expected max_bytes rejection, got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// artifactSearchSource.ReadWindow
// ---------------------------------------------------------------------------

func TestArtifactSearchSourceReadWindow(t *testing.T) {
	t.Parallel()
	t.Run("valid window", func(t *testing.T) {
		data := []byte("hello world data")
		src := artifactSearchSource{reader: bytes.NewReader(data), total: int64(len(data))}
		snap, err := src.ReadWindow(0, 5)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(snap.Content) != "hello" {
			t.Fatalf("content = %q", string(snap.Content))
		}
		if !snap.Truncated {
			t.Fatalf("expected truncated=true for partial read")
		}
	})
	t.Run("offset negative", func(t *testing.T) {
		src := artifactSearchSource{reader: bytes.NewReader([]byte("x")), total: 1}
		_, err := src.ReadWindow(-1, 1)
		if err == nil || !errors.Is(err, jobstore.ErrInvalidOffset) {
			t.Fatalf("expected ErrInvalidOffset, got %v", err)
		}
	})
	t.Run("offset beyond total", func(t *testing.T) {
		src := artifactSearchSource{reader: bytes.NewReader([]byte("x")), total: 1}
		_, err := src.ReadWindow(10, 1)
		if err == nil || !errors.Is(err, jobstore.ErrInvalidOffset) {
			t.Fatalf("expected ErrInvalidOffset, got %v", err)
		}
	})
	t.Run("maxBytes negative", func(t *testing.T) {
		src := artifactSearchSource{reader: bytes.NewReader([]byte("x")), total: 1}
		_, err := src.ReadWindow(0, -1)
		if err == nil || !errors.Is(err, jobstore.ErrInvalidLimit) {
			t.Fatalf("expected ErrInvalidLimit, got %v", err)
		}
	})
	t.Run("full read not truncated", func(t *testing.T) {
		data := []byte("hello")
		src := artifactSearchSource{reader: bytes.NewReader(data), total: int64(len(data))}
		snap, err := src.ReadWindow(0, 10)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if snap.Truncated {
			t.Fatalf("expected not truncated for full read from offset 0")
		}
	})
	t.Run("empty content", func(t *testing.T) {
		src := artifactSearchSource{reader: bytes.NewReader(nil), total: 0}
		snap, err := src.ReadWindow(0, 10)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(snap.Content) != 0 {
			t.Fatalf("expected empty content")
		}
		if snap.Truncated {
			t.Fatalf("expected not truncated for empty source")
		}
	})
}

// ---------------------------------------------------------------------------
// openArtifactTranscript
// ---------------------------------------------------------------------------

func TestOpenArtifactTranscriptInvalidRef(t *testing.T) {
	t.Parallel()
	_, _, err := openArtifactTranscript(&toolDeps{}, "not-a-valid-ref")
	if err == nil || !strings.Contains(err.Error(), "must be a valid artifact:<id>") {
		t.Fatalf("expected invalid ref error, got %v", err)
	}
}

func TestOpenArtifactTranscriptNilDeps(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := openArtifactTranscript(nil, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_expired") {
		t.Fatalf("expected artifact_expired error, got %v", err)
	}
}

func TestOpenArtifactTranscriptNilOpenArtifact(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	deps := &toolDeps{}
	_, _, err := openArtifactTranscript(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_expired") {
		t.Fatalf("expected artifact_expired error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// pageJobTranscript / searchJobTranscript nil deps
// ---------------------------------------------------------------------------

func TestPageJobTranscriptNilDeps(t *testing.T) {
	t.Parallel()
	_, err := pageJobTranscript(nil, retainedReadArgs{Ref: "job:abc"})
	if err == nil || !strings.Contains(err.Error(), "job transcript reader is unavailable") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestSearchJobTranscriptNilDeps(t *testing.T) {
	t.Parallel()
	_, err := searchJobTranscript(nil, retainedReadArgs{Ref: "job:abc", OutputMatch: "x"})
	if err == nil || !strings.Contains(err.Error(), "job manager is not available") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestReadJobTranscriptNilDeps(t *testing.T) {
	t.Parallel()
	_, err := readJobTranscript(nil, "job:abc", "", "markdown")
	if err == nil || !strings.Contains(err.Error(), "job manager is not available") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestReadJobTranscriptNonMarkdownFormat(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := readJobTranscript(deps, "job:abc", "", "jsonl")
	if err == nil || !strings.Contains(err.Error(), "job transcript format") {
		t.Fatalf("expected format error, got %v", err)
	}
}

func TestReadJobTranscriptEmptyJobID(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := readJobTranscript(deps, "job:", "", "")
	if err == nil || !strings.Contains(err.Error(), "must be job:<job_id>") {
		t.Fatalf("expected error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// execReadTranscript search on non-job/artifact ref
// ---------------------------------------------------------------------------

func TestExecReadTranscriptSearchOnSessionRef(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "local:abc", "output_match": "x"})
	if err == nil || !strings.Contains(err.Error(), "output_match applies only to job: and artifact: refs") {
		t.Fatalf("expected error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// boundReadMarkdownEnvelope (wrapper)
// ---------------------------------------------------------------------------

func TestReadTranscriptToolRegistration(t *testing.T) {
	tl := readTranscriptTool(nil)
	if !tl.ReadOnly {
		t.Fatalf("expected read_transcript to be read-only")
	}
	if tl.Definition.Name != "read_transcript" {
		t.Fatalf("name = %q", tl.Definition.Name)
	}
}

// ---------------------------------------------------------------------------
// Helper: newToolDeps is already available in the test helpers
// ---------------------------------------------------------------------------

func TestFindSessionTranscriptsTool(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&toolDeps{stateDir: "/tmp"})
	if tl.Definition.Name != "find_session_transcripts" {
		t.Fatalf("name = %q", tl.Definition.Name)
	}
}

// ---------------------------------------------------------------------------
// transcriptview.OutlineEnvelope and related
// ---------------------------------------------------------------------------

func TestOpenArtifactTranscriptExpired(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref) // will fail for a non-existent ref
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err = openArtifactTranscript(deps, ref)
	if err == nil {
		t.Fatalf("expected error for non-existent artifact")
	}
	if !strings.Contains(err.Error(), "artifact_unavailable") && !strings.Contains(err.Error(), "artifact_expired") {
		t.Fatalf("expected artifact error, got %v", err)
	}
}

func TestOpenArtifactTranscriptValid(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte("hello world"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref)
	}}
	reader, total, err := openArtifactTranscript(deps, ref)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer func() { _ = reader.Close() }()
	if total != int64(len("hello world")) {
		t.Fatalf("total = %d, want %d", total, len("hello world"))
	}
}

// ---------------------------------------------------------------------------
// pageArtifactTranscript
// ---------------------------------------------------------------------------

func TestPageArtifactTranscriptValid(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte("hello world"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref)
	}}
	result, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: ref})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	env, ok := result.(retainedPageEnvelope)
	if !ok {
		t.Fatalf("expected retainedPageEnvelope, got %T", result)
	}
	if env.Page.Data != "hello world" {
		t.Fatalf("data = %q", env.Page.Data)
	}
}

func TestPageArtifactTranscriptOffsetOutOfRange(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte("hi"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref)
	}}
	_, err = pageArtifactTranscript(deps, retainedReadArgs{Ref: ref, OffsetSet: true, OffsetBytes: 100})
	if err == nil || !strings.Contains(err.Error(), "beyond EOF") {
		t.Fatalf("expected beyond EOF error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// searchArtifactTranscript
// ---------------------------------------------------------------------------

func TestSearchArtifactTranscriptValid(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	content := "line one\nERROR here\nline three"
	ref, err := store.Put([]byte(content))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref)
	}}
	result, err := searchArtifactTranscript(deps, retainedReadArgs{Ref: ref, OutputMatch: "ERROR"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	env, ok := result.(retainedSearchResult)
	if !ok {
		t.Fatalf("expected retainedSearchResult, got %T", result)
	}
	if len(env.Matches) != 1 {
		t.Fatalf("expected 1 match, got %d", len(env.Matches))
	}
	if !strings.Contains(env.Matches[0].Line, "ERROR") {
		t.Fatalf("match line = %q", env.Matches[0].Line)
	}
}

func TestSearchArtifactTranscriptInvalidRegex(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return nil, errors.New("not found")
	}}
	_, err := searchArtifactTranscript(deps, retainedReadArgs{Ref: ref, OutputMatch: "["})
	if err == nil || !strings.Contains(err.Error(), "not valid RE2") {
		t.Fatalf("expected regex error, got %v", err)
	}
}

func TestSearchArtifactTranscriptOffsetBeyondEOF(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte("hi"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref)
	}}
	_, err = searchArtifactTranscript(deps, retainedReadArgs{Ref: ref, OutputMatch: "x", OffsetBytes: 100})
	if err == nil || !strings.Contains(err.Error(), "beyond EOF") {
		t.Fatalf("expected beyond EOF error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// execReadTranscript with artifact: refs
// ---------------------------------------------------------------------------

func TestExecReadTranscriptArtifactSearch(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte("found it\nnot here"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref)
	}}
	_, err = execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "output_match": "found"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExecReadTranscriptArtifactPage(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte("paged content"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref)
	}}
	_, err = execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "offset_bytes": float64(0)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExecReadTranscriptArtifactRangeRejected(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	deps := &toolDeps{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "range": "1-5"})
	if err == nil || !strings.Contains(err.Error(), "range applies only to session") {
		t.Fatalf("expected error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// execReadTranscript with job: refs - format validation
// ---------------------------------------------------------------------------

func TestExecReadTranscriptJobFormatNonMarkdown(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "job:abc", "format": "jsonl"})
	if err == nil || !strings.Contains(err.Error(), "job: refs support only format=markdown") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestExecReadTranscriptJobRangeRejected(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "job:abc", "range": "1-5"})
	if err == nil || !strings.Contains(err.Error(), "range applies only to session") {
		t.Fatalf("expected error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// transcriptview.MarkdownMeta structure
// ---------------------------------------------------------------------------

func TestAPILogTranscriptPlaceholderJSON(t *testing.T) {
	t.Parallel()
	p := apiLogTranscriptPlaceholder{
		Source:                 apiLogSource,
		PrivateEvidenceOmitted: true,
		ReRead: apiLogTranscriptReadHandle{
			Tool:          "read_session_transcript",
			TranscriptRef: "local:abc",
			Source:        apiLogSource,
			AttemptID:     "att_1",
		},
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, "api_log") {
		t.Fatalf("expected source in json: %s", s)
	}
	if !strings.Contains(s, "private_evidence_omitted") {
		t.Fatalf("expected private_evidence_omitted in json")
	}
}

func TestAPILogTranscriptReadHandleJSON(t *testing.T) {
	t.Parallel()
	h := apiLogTranscriptReadHandle{
		Tool:        "read_session_transcript",
		Source:      apiLogSource,
		AttemptID:   "att_1",
		Body:        "request",
		OffsetBytes: 100,
	}
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "attempt_id") {
		t.Fatalf("expected attempt_id in json")
	}
}

// ---------------------------------------------------------------------------
// readSessionTranscriptArgs structure
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// retainedReadOperation constants
// ---------------------------------------------------------------------------

func TestRetainedReadOperationValues(t *testing.T) {
	t.Parallel()
	if retainedReadDefault != 0 {
		t.Fatalf("retainedReadDefault = %d, want 0", retainedReadDefault)
	}
	if retainedReadPage == retainedReadDefault {
		t.Fatalf("retainedReadPage should differ from default")
	}
	if retainedReadSearch == retainedReadDefault || retainedReadSearch == retainedReadPage {
		t.Fatalf("retainedReadSearch should differ from default and page")
	}
}

// ---------------------------------------------------------------------------
// transcriptview.MarkdownEnvelope structure
// ---------------------------------------------------------------------------

func TestRetainedReadArgs(t *testing.T) {
	t.Parallel()
	args := retainedReadArgs{
		Ref:          "job:abc",
		OffsetSet:    true,
		OffsetBytes:  100,
		OutputMatch:  "ERROR",
		ContextLines: 3,
	}
	if args.Ref != "job:abc" {
		t.Fatalf("ref = %q", args.Ref)
	}
}

// ---------------------------------------------------------------------------
// retainedPageBody / retainedPageEnvelope structures
// ---------------------------------------------------------------------------

func TestRetainedPageBodyJSON(t *testing.T) {
	t.Parallel()
	body := retainedPageBody{
		OffsetBytes:   10,
		BytesReturned: 50,
		TotalBytes:    100,
		Encoding:      "utf8",
		Data:          "page data",
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "offset_bytes") {
		t.Fatalf("expected offset_bytes in json")
	}
}

func TestRetainedPageEnvelopeJSON(t *testing.T) {
	t.Parallel()
	env := retainedPageEnvelope{
		TranscriptRef:     "job:abc",
		Representation:    "raw_bytes",
		ContentType:       "text/plain",
		Page:              retainedPageBody{Data: "x"},
		RetainedStartByte: 5,
		JobStatus:         "completed",
		Continuation:      &retainedContinuation{OffsetBytes: 10},
	}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, want := range []string{"transcript_ref", "representation", "content_type", "page", "retained_start_bytes", "job_status", "continuation"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in json: %s", want, s)
		}
	}
}

// ---------------------------------------------------------------------------
// retainedSearchResult structure
// ---------------------------------------------------------------------------

func TestRetainedSearchResultJSON(t *testing.T) {
	t.Parallel()
	result := retainedSearchResult{
		TranscriptRef:      "job:abc",
		OutputMatch:        "ERR",
		ContextLines:       2,
		OffsetBytes:        10,
		RetainedStartBytes: 0,
		TotalBytes:         100,
		JobStatus:          "running",
		SearchComplete:     true,
		Matches:            []retainedSearchMatch{{Line: "ERR here", Before: []string{}, After: []string{}}},
		Continuation:       &retainedContinuation{OffsetBytes: 50},
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, want := range []string{"transcript_ref", "output_match", "context_lines", "offset_bytes", "retained_start_bytes", "total_bytes", "job_status", "search_complete", "matches", "continuation"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in json: %s", want, s)
		}
	}
}

// ---------------------------------------------------------------------------
// apiLogTranscriptResultIdentity structure
// ---------------------------------------------------------------------------

func TestAPILogTranscriptResultIdentity(t *testing.T) {
	t.Parallel()
	raw := `{"transcript_ref":"local:abc","source":"api_log","attempt":{"attempt_id":"att_1"},"body":{"body":"data","offset_bytes":5},"continuation":{"attempt_id":"att_2"}}`
	var id apiLogTranscriptResultIdentity
	if err := json.Unmarshal([]byte(raw), &id); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if id.TranscriptRef != "local:abc" {
		t.Fatalf("ref = %q", id.TranscriptRef)
	}
	if id.Attempt.AttemptID != "att_1" {
		t.Fatalf("attempt_id = %q", id.Attempt.AttemptID)
	}
	if id.Body == nil || id.Body.Body != "data" {
		t.Fatalf("body = %v", id.Body)
	}
	if id.Continuation == nil || id.Continuation.AttemptID != "att_2" {
		t.Fatalf("continuation = %v", id.Continuation)
	}
}

// ---------------------------------------------------------------------------
// fmt usage / error messages
// ---------------------------------------------------------------------------

func TestReadTranscriptPublicRejectedParams(t *testing.T) {
	t.Parallel()
	expected := []string{"source", "attempt_id", "body", "max_bytes"}
	if len(readTranscriptPublicRejectedParams) != len(expected) {
		t.Fatalf("expected %d params, got %d", len(expected), len(readTranscriptPublicRejectedParams))
	}
	for i, p := range expected {
		if readTranscriptPublicRejectedParams[i] != p {
			t.Errorf("param[%d] = %q, want %q", i, readTranscriptPublicRejectedParams[i], p)
		}
	}
}

// ---------------------------------------------------------------------------
// execReadTranscript artifact format rejected
// ---------------------------------------------------------------------------

func TestExecReadTranscriptArtifactFormatRejected(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	_, err := execReadTranscript(context.Background(), &toolDeps{}, map[string]any{"transcript_ref": ref, "format": "markdown"})
	if err == nil || !strings.Contains(err.Error(), "format is not supported for artifact") {
		t.Fatalf("expected error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// readJobTranscript format default
// ---------------------------------------------------------------------------

func TestReadJobTranscriptFormatDefault(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	// Empty format defaults to markdown, but will fail on snapshot read since
	// stateDir is empty — the error should be about the job not being found,
	// not about the format.
	_, err := readJobTranscript(deps, "job:nonexistent", "", "")
	// Should fail on snapshot read, not format validation
	if err == nil {
		t.Fatalf("expected error for nonexistent job")
	}
	// Should not contain format error since format defaults to markdown
	if strings.Contains(err.Error(), "format") {
		t.Fatalf("format should default to markdown, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// artifactUnavailableReadError constant
// ---------------------------------------------------------------------------

func TestArtifactUnavailableReadError(t *testing.T) {
	t.Parallel()
	if artifactUnavailableReadError != "artifact_unavailable: retained artifact could not be read" {
		t.Fatalf("artifactUnavailableReadError = %q", artifactUnavailableReadError)
	}
}

// ---------------------------------------------------------------------------
// apiLogTranscriptPlaceholderMaxBytes / transcriptview.MaxExpansionBytes constants
// ---------------------------------------------------------------------------

func TestAPILogTranscriptPlaceholderMaxBytes(t *testing.T) {
	t.Parallel()
	if apiLogTranscriptPlaceholderMaxBytes != 1024 {
		t.Fatalf("apiLogTranscriptPlaceholderMaxBytes = %d, want 1024", apiLogTranscriptPlaceholderMaxBytes)
	}
}

func TestRetainedOutputMatchMaxChars(t *testing.T) {
	t.Parallel()
	if retainedOutputMatchMaxChars != 64<<10 {
		t.Fatalf("retainedOutputMatchMaxChars = %d, want %d", retainedOutputMatchMaxChars, 64<<10)
	}
}

func TestTranscriptToolMaxChars(t *testing.T) {
	t.Parallel()
	if transcriptToolMaxChars != 600_000 {
		t.Fatalf("transcriptToolMaxChars = %d, want 600000", transcriptToolMaxChars)
	}
}

// ---------------------------------------------------------------------------
// transcriptExpansionReadHint constant
// ---------------------------------------------------------------------------

func TestExecReadTranscriptSourceThenAttemptID(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	// Source is checked first
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"source": "api_log", "attempt_id": "x"})
	if err == nil || !strings.Contains(err.Error(), "source is not supported") {
		t.Fatalf("expected source error first, got %v", err)
	}
}

func TestExecReadTranscriptBodyOnlyRejected(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"body": "request"})
	if err == nil || !strings.Contains(err.Error(), "body is not supported") {
		t.Fatalf("expected body error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// format constants used in readRaw
// ---------------------------------------------------------------------------

func TestAPILogBodyContinuationType(t *testing.T) {
	t.Parallel()
	// Just verify the type exists and can be used
	var c *apiLogBodyContinuation
	if c != nil {
		t.Fatalf("nil should be nil")
	}
}

// ---------------------------------------------------------------------------
// compileOutputMatch / retainedSearchOptions (integration)
// ---------------------------------------------------------------------------

func TestRetainedSearchOptions(t *testing.T) {
	t.Parallel()
	// Verify type usage
	opts := retainedSearchOptions{
		Regexp:       nil,
		StartOffset:  0,
		ContextLines: 2,
	}
	if opts.ContextLines != 2 {
		t.Fatalf("context_lines = %d", opts.ContextLines)
	}
}

// ---------------------------------------------------------------------------
// helper: io interface compliance
// ---------------------------------------------------------------------------

func TestArtifactReadSeekCloserInterface(t *testing.T) {
	t.Parallel()
	// bytes.Reader implements ReaderAt, Seeker, and is a Closer via NopCloser
	// Verify interface compliance
	var _ artifactReadSeekCloser = struct {
		io.ReaderAt
		io.Seeker
		io.Closer
	}{
		bytes.NewReader(nil),
		bytes.NewReader(nil),
		io.NopCloser(nil),
	}
}

// ---------------------------------------------------------------------------
// format checking in execReadTranscript for job: page/search
// ---------------------------------------------------------------------------

func TestExecReadTranscriptJobPageFormatRejected(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": "job:abc",
		"offset_bytes":   float64(0),
		"format":         "outline",
	})
	if err == nil || !strings.Contains(err.Error(), "format cannot be combined") {
		t.Fatalf("expected format+offset error, got %v", err)
	}
}

func TestExecReadTranscriptJobSearchFormatRejected(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": "job:abc",
		"output_match":   "x",
		"format":         "outline",
	})
	if err == nil || !strings.Contains(err.Error(), "format cannot be combined") {
		t.Fatalf("expected format+search error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// fmt.Sprintf / Fprintf usage verification
// ---------------------------------------------------------------------------

func TestPageJobTranscriptEmptyJobID(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := pageJobTranscript(deps, retainedReadArgs{Ref: "job:"})
	if err == nil || !strings.Contains(err.Error(), "must be job:<job_id>") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestSearchJobTranscriptEmptyJobID(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := searchJobTranscript(deps, retainedReadArgs{Ref: "job:", OutputMatch: "x"})
	if err == nil || !strings.Contains(err.Error(), "must be job:<job_id>") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestSearchJobTranscriptInvalidRegex(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := searchJobTranscript(deps, retainedReadArgs{Ref: "job:abc", OutputMatch: "["})
	if err == nil || !strings.Contains(err.Error(), "not valid RE2") {
		t.Fatalf("expected regex error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// readMarkdownPage-related constants and helpers
// ---------------------------------------------------------------------------

func TestParseRetainedReadArgsContextLinesZero(t *testing.T) {
	t.Parallel()
	parsed, _, err := parseRetainedReadArgs(map[string]any{"output_match": "x", "context_lines": float64(0)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ContextLines != 0 {
		t.Fatalf("context_lines = %d", parsed.ContextLines)
	}
}

// ---------------------------------------------------------------------------
// parseRetainedReadArgs context_lines=10 valid
// ---------------------------------------------------------------------------

func TestParseRetainedReadArgsContextLinesTen(t *testing.T) {
	t.Parallel()
	parsed, _, err := parseRetainedReadArgs(map[string]any{"output_match": "x", "context_lines": float64(10)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ContextLines != 10 {
		t.Fatalf("context_lines = %d", parsed.ContextLines)
	}
}

// ---------------------------------------------------------------------------
// parseRetainedReadArgs offset=0
// ---------------------------------------------------------------------------

func TestParseRetainedReadArgsOffsetZero(t *testing.T) {
	t.Parallel()
	parsed, op, err := parseRetainedReadArgs(map[string]any{"offset_bytes": float64(0)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if op != retainedReadPage {
		t.Fatalf("expected page operation for offset=0")
	}
	if !parsed.OffsetSet || parsed.OffsetBytes != 0 {
		t.Fatalf("offset = %v (set=%v)", parsed.OffsetBytes, parsed.OffsetSet)
	}
}

// ---------------------------------------------------------------------------
// parseReadSessionTranscriptArgs expand_turn valid
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// retainedPage structure - continuation field
// ---------------------------------------------------------------------------

func TestRetainedPageWithContinuation(t *testing.T) {
	t.Parallel()
	page := retainedPage{
		OffsetBytes:   0,
		BytesReturned: 5,
		TotalBytes:    100,
		Encoding:      "utf8",
		Data:          "hello",
		Continuation:  &retainedContinuation{OffsetBytes: 5},
	}
	if page.Continuation == nil || page.Continuation.OffsetBytes != 5 {
		t.Fatalf("continuation = %v", page.Continuation)
	}
}

// ---------------------------------------------------------------------------
// retainedSearchEnvelope / retainedSearchMatch / retainedSearchSkippedLine
// ---------------------------------------------------------------------------

func TestRetainedSearchEnvelope(t *testing.T) {
	t.Parallel()
	env := retainedSearchEnvelope{
		OffsetBytes:          10,
		RetainedStartBytes:   0,
		TotalBytes:           100,
		SearchComplete:       true,
		SkippedPartialPrefix: true,
		Matches: []retainedSearchMatch{
			{Line: "match", Before: []string{"before"}, After: []string{"after"}},
		},
		SkippedOversized: []retainedSearchSkippedLine{{StartByte: 20, EndByte: 50000}},
		Continuation:     &retainedContinuation{OffsetBytes: 50},
	}
	if len(env.Matches) != 1 {
		t.Fatalf("expected 1 match")
	}
	if env.Matches[0].Line != "match" {
		t.Fatalf("line = %q", env.Matches[0].Line)
	}
	if len(env.SkippedOversized) != 1 {
		t.Fatalf("expected 1 skipped line")
	}
}

// ---------------------------------------------------------------------------
// fmt error format verification for pageArtifactTranscript offset error
// ---------------------------------------------------------------------------

func TestPageArtifactTranscriptOffsetExactEOF(t *testing.T) {
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	data := []byte("hello")
	ref, err := store.Put(data)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return store.Open(ref)
	}}
	// offset == total should be valid (reads zero bytes at EOF)
	result, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: ref, OffsetSet: true, OffsetBytes: int64(len(data))})
	if err != nil {
		t.Fatalf("unexpected error at EOF: %v", err)
	}
	env := result.(retainedPageEnvelope)
	if env.Page.BytesReturned != 0 {
		t.Fatalf("expected 0 bytes at EOF, got %d", env.Page.BytesReturned)
	}
}

// ---------------------------------------------------------------------------
// apiLogTranscriptReadHandle usage
// ---------------------------------------------------------------------------

func TestAPILogTranscriptReadHandleWithBody(t *testing.T) {
	t.Parallel()
	h := apiLogTranscriptReadHandle{
		Tool:        "read_session_transcript",
		Source:      apiLogSource,
		AttemptID:   "att_1",
		Body:        "response",
		OffsetBytes: 50,
	}
	if h.Body != "response" {
		t.Fatalf("body = %q", h.Body)
	}
	if h.OffsetBytes != 50 {
		t.Fatalf("offset = %d", h.OffsetBytes)
	}
}

// ---------------------------------------------------------------------------
// execReadTranscript with job: default (markdown) operation
// ---------------------------------------------------------------------------

func TestExecReadTranscriptJobDefaultOp(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{stateDir: t.TempDir()}
	jobID := identifier.MustNewJobID(identifier.MustNewSessionID())
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "job:" + jobID})
	if err == nil || !isJobNotFoundErr(err) {
		t.Fatalf("err = %v, want the arguments accepted and the job not found", err)
	}
}

// ---------------------------------------------------------------------------
// parseRetainedReadArgs output_match at exact limit
// ---------------------------------------------------------------------------

func TestParseRetainedReadArgsOutputMatchAtLimit(t *testing.T) {
	t.Parallel()
	exact := strings.Repeat("x", retainedOutputMatchMaxChars)
	parsed, op, err := parseRetainedReadArgs(map[string]any{"output_match": exact})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if op != retainedReadSearch {
		t.Fatalf("expected search operation")
	}
	if len(parsed.OutputMatch) != retainedOutputMatchMaxChars {
		t.Fatalf("output_match length = %d", len(parsed.OutputMatch))
	}
}

// ---------------------------------------------------------------------------
// largestTranscriptExpansionPrefix with empty envelope expansion
// ---------------------------------------------------------------------------

func TestFindSessionTranscriptsToolRegistration(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&toolDeps{stateDir: "/tmp/some-state"})
	if !tl.ReadOnly {
		t.Fatalf("expected find_session_transcripts to be read-only")
	}
}

// ---------------------------------------------------------------------------
// spliceAfterHeader integration
// ---------------------------------------------------------------------------

func TestPageArtifactTranscriptInvalidRef(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: "not-valid"})
	if err == nil || !strings.Contains(err.Error(), "must be a valid artifact") {
		t.Fatalf("expected error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// searchArtifactTranscript invalid ref
// ---------------------------------------------------------------------------

func TestSearchArtifactTranscriptInvalidRef(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{}
	_, err := searchArtifactTranscript(deps, retainedReadArgs{Ref: "not-valid", OutputMatch: "x"})
	if err == nil || !strings.Contains(err.Error(), "must be a valid artifact") {
		t.Fatalf("expected error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// openArtifactTranscript with ErrInvalidRef
// ---------------------------------------------------------------------------

func TestOpenArtifactTranscriptErrInvalidRef(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return nil, artifactstore.ErrInvalidRef
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := openArtifactTranscript(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "invalid_request: artifact transcript_ref must be a valid artifact:<id>") {
		t.Fatalf("expected invalid_request error, got %v", err)
	}
}

func TestOpenArtifactTranscriptErrExpired(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return nil, artifactstore.ErrExpired
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := openArtifactTranscript(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_expired") {
		t.Fatalf("expected artifact_expired error, got %v", err)
	}
}

func TestOpenArtifactTranscriptGenericError(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return nil, errors.New("disk failure")
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := openArtifactTranscript(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_unavailable") {
		t.Fatalf("expected artifact_unavailable error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// pageArtifactTranscript on an artifact with no bytes
// ---------------------------------------------------------------------------

func TestPageArtifactTranscriptEmptyArtifact(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return &errorArtifactReader{}, nil
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	// The reader reports a zero size and fails every read, so success shows an
	// empty artifact is answered without reading it.
	result, err := pageArtifactTranscript(deps, retainedReadArgs{Ref: ref})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	env := result.(retainedPageEnvelope)
	if env.Page.BytesReturned != 0 {
		t.Fatalf("expected 0 bytes for empty artifact, got %d", env.Page.BytesReturned)
	}
}

type errorArtifactReader struct{}

func (e *errorArtifactReader) ReadAt(p []byte, off int64) (n int, err error) {
	return 0, errors.New("read error")
}
func (e *errorArtifactReader) Seek(offset int64, whence int) (int64, error) {
	return 0, nil
}
func (e *errorArtifactReader) Close() error { return nil }

// ---------------------------------------------------------------------------
// artifactSearchSource ReadWindow with read error
// ---------------------------------------------------------------------------

func TestArtifactSearchSourceReadWindowReadError(t *testing.T) {
	t.Parallel()
	src := artifactSearchSource{
		reader: &errorArtifactReader{},
		total:  100,
	}
	_, err := src.ReadWindow(0, 10)
	if err == nil {
		t.Fatalf("expected read error")
	}
}

// ---------------------------------------------------------------------------
// pageArtifactTranscript seek error (Seek returns negative)
// ---------------------------------------------------------------------------

func TestOpenArtifactTranscriptSeekError(t *testing.T) {
	t.Parallel()
	deps := &toolDeps{openArtifact: func(ref string) (artifactReadSeekCloser, error) {
		return &seekErrorArtifactReader{}, nil
	}}
	ref := "artifact:" + strings.Repeat("a", 32)
	_, _, err := openArtifactTranscript(deps, ref)
	if err == nil || !strings.Contains(err.Error(), "artifact_unavailable") {
		t.Fatalf("expected artifact_unavailable error, got %v", err)
	}
}

type seekErrorArtifactReader struct{}

func (s *seekErrorArtifactReader) ReadAt(p []byte, off int64) (n int, err error) {
	return 0, io.EOF
}
func (s *seekErrorArtifactReader) Seek(offset int64, whence int) (int64, error) {
	return -1, errors.New("seek error")
}
func (s *seekErrorArtifactReader) Close() error { return nil }

// ---------------------------------------------------------------------------
// artifactSearchSource ReadWindow with io.ErrUnexpectedEOF
// ---------------------------------------------------------------------------

func TestArtifactSearchSourceReadWindowShortRead(t *testing.T) {
	t.Parallel()
	// ReaderAt that returns fewer bytes than requested (but not EOF)
	src := artifactSearchSource{
		reader: &shortReadArtifactReader{data: []byte("hello")},
		total:  10, // intentionally larger than actual data
	}
	_, err := src.ReadWindow(0, 10)
	if err == nil {
		t.Fatalf("expected error for short read with mismatched total")
	}
}

type shortReadArtifactReader struct {
	data []byte
}

func (s *shortReadArtifactReader) ReadAt(p []byte, off int64) (n int, err error) {
	if off >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n = copy(p, s.data[off:])
	if n < len(p) {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}
func (s *shortReadArtifactReader) Seek(offset int64, whence int) (int64, error) {
	return int64(len(s.data)), nil
}
func (s *shortReadArtifactReader) Close() error { return nil }

// ---------------------------------------------------------------------------
// Format strings verification
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// readTranscriptTool Exec function
// ---------------------------------------------------------------------------

func TestReadTranscriptToolExec(t *testing.T) {
	t.Parallel()
	tl := readTranscriptTool(nil)
	// Call the Exec function with invalid args to verify it works
	_, err := tl.Exec(nil, nil, map[string]any{"source": "api_log"})
	if err == nil || !strings.Contains(err.Error(), "source is not supported") {
		t.Fatalf("expected source rejection, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// findSessionTranscriptsTool Exec function
// ---------------------------------------------------------------------------

func TestFindSessionTranscriptsToolExec(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&toolDeps{stateDir: t.TempDir()})
	if tl.Exec == nil {
		t.Fatalf("expected Exec to be set")
	}
}

// ---------------------------------------------------------------------------
// parseReadSessionTranscriptArgs expand_turn with markdown format valid
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// boundReadMarkdownEnvelopeWithHint: expansion over cap, decode then content trim fails
// ---------------------------------------------------------------------------

func TestApiLogResultTranscriptPlaceholder_LegacyBucketCarriesCallTranscriptRef(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		Name:      "read_session_transcript",
		Arguments: json.RawMessage(`{"transcript_ref":"02wMz5Txv5aIxgf9yVdd0N","source":"api_log"}`),
	}
	// Result from a legacy-bucket read: ref is empty because refFor returns ""
	// for grammar-incompatible bucket names.
	resultJSON := `{"source":"api_log","transcript_ref":"","attempt":{"attempt_id":"att_1"}}`
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}

	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true for api_log result with empty transcript_ref")
	}
	// The placeholder must carry the original call's transcript_ref so the
	// re_read handle resolves to the SAME session the model just read.
	if !strings.Contains(placeholder, "02wMz5Txv5aIxgf9yVdd0N") {
		t.Fatalf("re_read handle lost the transcript_ref for legacy-bucket api_log read; placeholder does not carry the bare session ID, so it resolves to the CURRENT session:\n%s", placeholder)
	}
}

// TestApiLogResultTranscriptPlaceholder_SizeOverflowPreservesFallbackRef
// asserts that when the placeholder exceeds 1 KiB, the response still
// carries the fallback transcript_ref so the re_read handle resolves to the
// same session, not the current session. Today the size-overflow branch
// returns a generic re_read handle with no transcript_ref.
func TestApiLogResultTranscriptPlaceholder_SizeOverflowPreservesFallbackRef(t *testing.T) {
	t.Parallel()
	sid := "02wMz5Txv5aIxgf9yVdd0N"
	call := llm.ToolCallData{
		Name:      "read_session_transcript",
		Arguments: json.RawMessage(`{"transcript_ref":"` + sid + `","source":"api_log"}`),
	}
	// Result with a large body that exceeds 1 KiB when encoded.
	largeBody := strings.Repeat("x", 1200)
	resultJSON := `{"source":"api_log","transcript_ref":"","attempt":{"attempt_id":"att_1"},"body":{"body":"` + largeBody + `","offset_bytes":0}}`
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}

	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatal("expected ok=true for api_log result")
	}
	// The placeholder must still carry the transcript_ref so the re_read
	// handle resolves to the same session, not the current session.
	if !strings.Contains(placeholder, sid) {
		t.Fatalf("size-overflow placeholder lost the transcript_ref; re_read targets current session:\n%s", placeholder)
	}
}
