package transcripttool

import (
	"context"
	"errors"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/toolexec"
)

func TestParseRetainedReadArgs(t *testing.T) {
	t.Parallel()
	t.Run("default no special args", func(t *testing.T) {
		args := map[string]any{"transcript_ref": "local:abc"}
		parsed, op, issues := parseRetainedReadArgsWithIssues(args)
		if len(issues) != 0 {
			t.Fatalf("unexpected issues: %v", issues)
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
		parsed, op, issues := parseRetainedReadArgsWithIssues(args)
		if len(issues) != 0 {
			t.Fatalf("unexpected issues: %v", issues)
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
		parsed, op, issues := parseRetainedReadArgsWithIssues(args)
		if len(issues) != 0 {
			t.Fatalf("unexpected issues: %v", issues)
		}
		if op != retainedReadPage {
			t.Fatalf("expected page operation, got %d", op)
		}
		if !parsed.OffsetSet || parsed.OffsetBytes != 42 {
			t.Fatalf("offset = %v (set=%v)", parsed.OffsetBytes, parsed.OffsetSet)
		}
	})
	t.Run("context_lines without output_match", func(t *testing.T) {
		_, _, issues := parseRetainedReadArgsWithIssues(map[string]any{"context_lines": float64(3)})
		if len(issues) != 1 || issues[0].Field != "context_lines" {
			t.Fatalf("expected context_lines error, got %v", issues)
		}
	})
	t.Run("context_lines negative", func(t *testing.T) {
		_, _, issues := parseRetainedReadArgsWithIssues(map[string]any{"output_match": "x", "context_lines": float64(-1)})
		if len(issues) != 1 || issues[0].Field != "context_lines" {
			t.Fatalf("expected context_lines range error, got %v", issues)
		}
	})
	t.Run("context_lines too high", func(t *testing.T) {
		_, _, issues := parseRetainedReadArgsWithIssues(map[string]any{"output_match": "x", "context_lines": float64(11)})
		if len(issues) != 1 || issues[0].Field != "context_lines" {
			t.Fatalf("expected context_lines range error, got %v", issues)
		}
	})
	t.Run("context_lines valid", func(t *testing.T) {
		parsed, _, issues := parseRetainedReadArgsWithIssues(map[string]any{"output_match": "x", "context_lines": float64(5)})
		if len(issues) != 0 {
			t.Fatalf("unexpected issues: %v", issues)
		}
		if parsed.ContextLines != 5 {
			t.Fatalf("context_lines = %d", parsed.ContextLines)
		}
	})
	t.Run("output_match too large", func(t *testing.T) {
		huge := strings.Repeat("x", retainedOutputMatchMaxChars+1)
		_, _, issues := parseRetainedReadArgsWithIssues(map[string]any{"output_match": huge})
		if len(issues) != 1 || issues[0].Field != "output_match" {
			t.Fatalf("expected output_match size error, got %v", issues)
		}
	})
	t.Run("offset_bytes negative", func(t *testing.T) {
		_, _, issues := parseRetainedReadArgsWithIssues(map[string]any{"offset_bytes": float64(-1)})
		if len(issues) != 1 || issues[0].Field != "offset_bytes" {
			t.Fatalf("expected offset error, got %v", issues)
		}
	})
}

func TestRetainedReadIncompatibleFields(t *testing.T) {
	t.Parallel()
	t.Run("artifact range rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "artifact", map[string]any{"range": "1-5"}, retainedReadDefault, "range")
	})
	t.Run("artifact expand_turn rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "artifact", map[string]any{"expand_turn": float64(1)}, retainedReadDefault, "expand_turn")
	})
	t.Run("artifact format rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "artifact", map[string]any{"format": "markdown"}, retainedReadDefault, "format")
	})
	t.Run("artifact valid no special args", func(t *testing.T) {
		assertRetainedReadModeError(t, "artifact", map[string]any{"transcript_ref": "artifact:abc"}, retainedReadDefault, "")
	})
	t.Run("job range rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"range": "1-5"}, retainedReadDefault, "range")
	})
	t.Run("job expand_turn rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"expand_turn": float64(1)}, retainedReadDefault, "expand_turn")
	})
	t.Run("job format with offset rejected", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "jsonl", "offset_bytes": float64(1)}, retainedReadPage, "format")
	})
	t.Run("job format markdown with offset accepted", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "markdown", "offset_bytes": float64(1)}, retainedReadPage, "")
	})
	t.Run("job format markdown with output_match accepted", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "markdown", "output_match": "READY"}, retainedReadSearch, "")
	})
	t.Run("job format non-markdown", func(t *testing.T) {
		assertRetainedReadModeError(t, "job", map[string]any{"format": "jsonl"}, retainedReadDefault, "format")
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
			t.Fatalf("incompatible fields = none, want %q", want)
		}
		return
	}
	err := retainedReadArgsValidationError(refKind, args, incompatible, nil, operation)
	if !slices.Equal(incompatible, []string{want}) || !strings.HasPrefix(err.Error(), "invalid_request:") || !strings.Contains(err.Error(), want+"=") {
		t.Fatalf("mode validation error = %v, want incompatible field %q", err, want)
	}
}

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
		if !errors.As(err, new(*syntax.Error)) || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("expected invalid regex error, got %v", err)
		}
	})
}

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
		if got := ValidArtifactRef(tc.ref); got != tc.want {
			t.Errorf("ValidArtifactRef(%q) = %v, want %v", tc.ref, got, tc.want)
		}
	}
}

func TestExecReadTranscriptRejectedParams(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	t.Run("source rejected", func(t *testing.T) {
		_, err := execReadTranscript(context.Background(), deps, map[string]any{"source": "api_log"})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: source") {
			t.Fatalf("expected source rejection, got %v", err)
		}
	})
	t.Run("attempt_id rejected", func(t *testing.T) {
		_, err := execReadTranscript(context.Background(), deps, map[string]any{"attempt_id": "att_1"})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: attempt_id") {
			t.Fatalf("expected attempt_id rejection, got %v", err)
		}
	})
	t.Run("body rejected", func(t *testing.T) {
		_, err := execReadTranscript(context.Background(), deps, map[string]any{"body": "request"})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: body") {
			t.Fatalf("expected body rejection, got %v", err)
		}
	})
	t.Run("max_bytes rejected", func(t *testing.T) {
		_, err := execReadTranscript(context.Background(), deps, map[string]any{"max_bytes": float64(100)})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: max_bytes") {
			t.Fatalf("expected max_bytes rejection, got %v", err)
		}
	})
}

func TestExecReadTranscriptSearchOnSessionRef(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "local:abc", "output_match": "x"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: output_match") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestExecReadTranscriptArtifactRangeRejected(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	deps := &Sources{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "range": "1-5"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: range") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestExecReadTranscriptJobFormatNonMarkdown(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "job:abc", "format": "jsonl"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") || !strings.Contains(err.Error(), `format="jsonl"`) {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestExecReadTranscriptJobRangeRejected(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": "job:abc", "range": "1-5"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: range") {
		t.Fatalf("expected error, got %v", err)
	}
}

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

func TestExecReadTranscriptArtifactFormatRejected(t *testing.T) {
	t.Parallel()
	ref := "artifact:" + strings.Repeat("a", 32)
	_, err := execReadTranscript(context.Background(), &Sources{}, map[string]any{"transcript_ref": ref, "format": "markdown"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: format") {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestRetainedOutputMatchMaxChars(t *testing.T) {
	t.Parallel()
	if retainedOutputMatchMaxChars != 64<<10 {
		t.Fatalf("retainedOutputMatchMaxChars = %d, want %d", retainedOutputMatchMaxChars, 64<<10)
	}
}

func TestExecReadTranscriptSourceThenAttemptID(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	// Source is checked first
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"source": "api_log", "attempt_id": "x"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: source") {
		t.Fatalf("expected source error first, got %v", err)
	}
}

func TestExecReadTranscriptBodyOnlyRejected(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{"body": "request"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: body") {
		t.Fatalf("expected body error, got %v", err)
	}
}

func TestExecReadTranscriptJobPageFormatRejected(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": "job:abc",
		"offset_bytes":   float64(0),
		"format":         "outline",
	})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: format") {
		t.Fatalf("expected format+offset error, got %v", err)
	}
}

func TestExecReadTranscriptJobSearchFormatRejected(t *testing.T) {
	t.Parallel()
	deps := &Sources{}
	_, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": "job:abc",
		"output_match":   "x",
		"format":         "outline",
	})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: format") {
		t.Fatalf("expected format+search error, got %v", err)
	}
}

func TestParseRetainedReadArgsContextLinesZero(t *testing.T) {
	t.Parallel()
	parsed, _, issues := parseRetainedReadArgsWithIssues(map[string]any{"output_match": "x", "context_lines": float64(0)})
	if len(issues) != 0 {
		t.Fatalf("unexpected issues: %v", issues)
	}
	if parsed.ContextLines != 0 {
		t.Fatalf("context_lines = %d", parsed.ContextLines)
	}
}

func TestParseRetainedReadArgsContextLinesTen(t *testing.T) {
	t.Parallel()
	parsed, _, issues := parseRetainedReadArgsWithIssues(map[string]any{"output_match": "x", "context_lines": float64(10)})
	if len(issues) != 0 {
		t.Fatalf("unexpected issues: %v", issues)
	}
	if parsed.ContextLines != 10 {
		t.Fatalf("context_lines = %d", parsed.ContextLines)
	}
}

func TestParseRetainedReadArgsOffsetZero(t *testing.T) {
	t.Parallel()
	parsed, op, issues := parseRetainedReadArgsWithIssues(map[string]any{"offset_bytes": float64(0)})
	if len(issues) != 0 {
		t.Fatalf("unexpected issues: %v", issues)
	}
	if op != retainedReadPage {
		t.Fatalf("expected page operation for offset=0")
	}
	if !parsed.OffsetSet || parsed.OffsetBytes != 0 {
		t.Fatalf("offset = %v (set=%v)", parsed.OffsetBytes, parsed.OffsetSet)
	}
}

func TestParseRetainedReadArgsOutputMatchAtLimit(t *testing.T) {
	t.Parallel()
	exact := strings.Repeat("x", retainedOutputMatchMaxChars)
	parsed, op, issues := parseRetainedReadArgsWithIssues(map[string]any{"output_match": exact})
	if len(issues) != 0 {
		t.Fatalf("unexpected issues: %v", issues)
	}
	if op != retainedReadSearch {
		t.Fatalf("expected search operation")
	}
	if len(parsed.OutputMatch) != retainedOutputMatchMaxChars {
		t.Fatalf("output_match length = %d", len(parsed.OutputMatch))
	}
}
