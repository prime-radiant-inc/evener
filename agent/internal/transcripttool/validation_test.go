package transcripttool

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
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

// TestReadTranscriptNeutralMaterializedRetainedOptions covers the provider shape
// observed in 034HvTCI5LrwbM2ZZpBMqN. The semantically empty options must select
// the same retained-read mode and return the same result as their omission.
func TestReadTranscriptNeutralMaterializedRetainedOptions(t *testing.T) {
	t.Run("job default markdown", func(t *testing.T) {
		stateDir := t.TempDir()
		owner := identifier.MustNewSessionID()
		jobID := identifier.MustNewJobID(owner)
		jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", jobOutputBytes, true, int64(len("ready\n")), nil)
		deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}
		ref := "job:" + jobID

		omitted, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref})
		if err != nil {
			t.Fatalf("omitted options: %v", err)
		}
		materializedArgs := map[string]any{
			"transcript_ref": ref,
			"range":          "",
			"expand_turn":    float64(0),
			"format":         "markdown",
			"output_match":   "",
			"context_lines":  float64(0),
		}
		normalized, _ := toolexec.NormalizeRetainedReadArgs(materializedArgs)
		materialized, err := execReadTranscript(context.Background(), deps, normalized)
		if err != nil {
			t.Fatalf("materialized defaults: %v", err)
		}
		if !sameReadResult(omitted, materialized) {
			t.Fatalf("materialized job defaults changed result:\nomitted=%#v\nmaterialized=%#v", omitted, materialized)
		}
	})

	t.Run("artifact default page", func(t *testing.T) {
		deps, ref := artifactTranscriptFixture(t, "ready\n")
		omitted, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref})
		if err != nil {
			t.Fatalf("omitted options: %v", err)
		}
		materializedArgs := map[string]any{
			"transcript_ref": ref,
			"range":          nil,
			"expand_turn":    nil,
			"output_match":   "",
			"context_lines":  float64(0),
		}
		normalized, _ := toolexec.NormalizeRetainedReadArgs(materializedArgs)
		materialized, err := execReadTranscript(context.Background(), deps, normalized)
		if err != nil {
			t.Fatalf("materialized defaults: %v", err)
		}
		if !sameReadResult(omitted, materialized) {
			t.Fatalf("materialized artifact defaults changed result:\nomitted=%#v\nmaterialized=%#v", omitted, materialized)
		}
	})
}

func TestRegistryExecuteCallNormalizesMaterializedRetainedDefaults(t *testing.T) {
	t.Run("job", func(t *testing.T) {
		stateDir := t.TempDir()
		owner := identifier.MustNewSessionID()
		jobID := identifier.MustNewJobID(owner)
		jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", jobOutputBytes, true, int64(len("ready\n")), nil)
		assertRegistryRetainedDefaultView(t, &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}, "job:"+jobID, map[string]any{
			"range": "", "expand_turn": "0", "format": "", "output_match": "", "context_lines": "0",
		})
	})

	t.Run("artifact", func(t *testing.T) {
		deps, ref := artifactTranscriptFixture(t, "ready\n")
		assertRegistryRetainedDefaultView(t, deps, ref, map[string]any{
			"range": nil, "expand_turn": nil, "output_match": "", "context_lines": float64(0),
		})
		reg := tool.NewRegistry()
		if err := reg.Register(readTranscriptTool(deps)); err != nil {
			t.Fatalf("register read_transcript: %v", err)
		}
		formatResult := executeReadTranscriptFromRegistry(t, reg, "artifact-empty-format", map[string]any{"transcript_ref": ref, "format": ""})
		if !formatResult.IsError {
			t.Fatalf("artifact empty format succeeded: %#v", formatResult)
		}
	})
}

func TestRegistryExecuteCallNormalizesStringifiedSearchContextZero(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", jobOutputBytes, true, int64(len("ready\n")), nil)
	reg := tool.NewRegistry()
	if err := reg.Register(readTranscriptTool(&Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner})); err != nil {
		t.Fatalf("register read_transcript: %v", err)
	}
	ref := "job:" + jobID
	numeric := executeReadTranscriptFromRegistry(t, reg, "numeric-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": float64(0)})
	if numeric.IsError {
		t.Fatalf("numeric zero search failed: %s", numeric.Output)
	}
	stringified := executeReadTranscriptFromRegistry(t, reg, "string-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": "0"})
	if stringified.IsError {
		t.Fatalf("stringified zero search failed: %s", stringified.Output)
	}
	if !sameReadResult(numeric.FullOutput, stringified.FullOutput) {
		t.Fatalf("stringified zero changed search result:\nnumeric=%s\nstringified=%s", numeric.FullOutput, stringified.FullOutput)
	}
	for _, value := range []string{"1", "11"} {
		result := executeReadTranscriptFromRegistry(t, reg, "nonzero-context-"+value, map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": value})
		if !result.IsError {
			t.Fatalf("nonzero string context_lines=%q succeeded: %#v", value, result)
		}
	}
}

func TestRegistryTreatsSessionNullRetainedOptionsAsAbsent(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	dir := transcripttest.NewBucket(t)
	id := identifier.MustNewSessionID()
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: id}, "session body")
	registered := readTranscriptTool(&Sources{StateDir: dir, SessionID: id})
	exec := registered.Exec
	var executedArgs map[string]any
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		executedArgs = args
		return exec(ctx, env, args)
	}
	if err := reg.Register(registered); err != nil {
		t.Fatalf("register read_transcript: %v", err)
	}
	for _, field := range []string{"format", "range", "expand_turn", "output_match", "context_lines"} {
		t.Run(field, func(t *testing.T) {
			executedArgs = nil
			result := executeReadTranscriptFromRegistry(t, reg, "session-null-"+field, map[string]any{"transcript_ref": "current", field: nil})
			if result.IsError {
				t.Fatalf("session %s=null failed: %s", field, result.Output)
			}
			if want := map[string]any{"transcript_ref": "current"}; !reflect.DeepEqual(executedArgs, want) {
				t.Fatalf("session %s=null executor args = %#v, want %#v", field, executedArgs, want)
			}
		})
	}
}

func TestRegistryPreservesSessionRetainedOptionRejections(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	if err := reg.Register(readTranscriptTool(nil)); err != nil {
		t.Fatalf("register read_transcript: %v", err)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "output match", args: map[string]any{"transcript_ref": "current", "output_match": "ready"}, want: "invalid_request: output_match"},
		{name: "context without output match", args: map[string]any{"transcript_ref": "current", "context_lines": float64(3)}, want: "invalid_request: context_lines"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := executeReadTranscriptFromRegistry(t, reg, "session-"+tc.name, tc.args)
			if !result.IsError || !strings.Contains(result.Output, tc.want) {
				t.Fatalf("session args %#v = %#v, want error containing %q", tc.args, result, tc.want)
			}
		})
	}
}

func assertRegistryRetainedDefaultView(t *testing.T, deps *Sources, ref string, materialized map[string]any) {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(readTranscriptTool(deps)); err != nil {
		t.Fatalf("register read_transcript: %v", err)
	}
	omitted := executeReadTranscriptFromRegistry(t, reg, "omitted", map[string]any{"transcript_ref": ref})
	if omitted.IsError {
		t.Fatalf("omitted defaults failed: %s", omitted.Output)
	}
	materialized["transcript_ref"] = ref
	got := executeReadTranscriptFromRegistry(t, reg, "materialized", materialized)
	if got.IsError {
		t.Fatalf("materialized defaults failed: %s", got.Output)
	}
	if !sameReadResult(omitted.FullOutput, got.FullOutput) {
		t.Fatalf("direct registry materialized defaults changed view:\nomitted=%s\nmaterialized=%s", omitted.FullOutput, got.FullOutput)
	}
	if strings.Contains(got.FullOutput, `"output_match"`) || strings.Contains(got.FullOutput, `"search_complete"`) {
		t.Fatalf("direct registry materialized defaults selected search: %s", got.FullOutput)
	}
}

func executeReadTranscriptFromRegistry(t *testing.T, reg *tool.Registry, id string, args map[string]any) tool.ExecResult {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{ID: id, Name: "read_transcript", Arguments: encoded})
}

func TestReadTranscriptCompositeInvalidJobReportsParseAndModeFields(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", jobOutputBytes, true, int64(len("ready\n")), nil)
	_, err := execReadTranscript(context.Background(), &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}, map[string]any{
		"transcript_ref": "job:" + jobID,
		"range":          "1-2",
		"expand_turn":    float64(1),
		"format":         "outline",
		"context_lines":  float64(-1),
	})
	if err == nil {
		t.Fatal("composite invalid job read succeeded")
	}
	for _, want := range []string{`range="1-2"`, "expand_turn=1", `format="outline"`, "context_lines=-1", `{"transcript_ref":"job:<job_id>"}`} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want %q", err, want)
		}
	}
}

func TestNormalizeRetainedReadArgsNeutralValues(t *testing.T) {
	t.Parallel()
	fields := []string{"range", "expand_turn", "format", "output_match", "context_lines"}
	tests := []struct {
		name        string
		ref         string
		args        map[string]any
		wantPresent []string
	}{
		{name: "session absent", ref: "current", args: map[string]any{}},
		{name: "session null", ref: "current", args: map[string]any{"range": nil, "expand_turn": nil, "format": nil, "output_match": nil, "context_lines": nil}},
		{name: "session empty and defaults", ref: "current", args: map[string]any{"range": "", "expand_turn": float64(0), "format": "markdown", "output_match": "", "context_lines": float64(0)}, wantPresent: []string{"range", "expand_turn", "format"}},
		{name: "session null strings", ref: "current", args: map[string]any{"range": "null", "expand_turn": "null", "format": "null", "output_match": "null", "context_lines": "null"}},
		{name: "session meaningful", ref: "current", args: map[string]any{"range": "1-2", "expand_turn": float64(1), "format": "outline", "output_match": "match", "context_lines": float64(1)}, wantPresent: fields},
		{name: "job absent", ref: "job:abc", args: map[string]any{}},
		{name: "job null", ref: "job:abc", args: map[string]any{"range": nil, "expand_turn": nil, "format": nil, "output_match": nil, "context_lines": nil}},
		{name: "job empty and defaults", ref: "job:abc", args: map[string]any{"range": "", "expand_turn": float64(0), "format": "markdown", "output_match": "", "context_lines": float64(0)}},
		{name: "job meaningful", ref: "job:abc", args: map[string]any{"range": "1-2", "expand_turn": float64(1), "format": "outline", "output_match": "match", "context_lines": float64(1)}, wantPresent: fields},
		{name: "artifact absent", ref: "artifact:abc", args: map[string]any{}},
		{name: "artifact null", ref: "artifact:abc", args: map[string]any{"range": nil, "expand_turn": nil, "format": nil, "output_match": nil, "context_lines": nil}, wantPresent: []string{"format"}},
		{name: "artifact empty and defaults", ref: "artifact:abc", args: map[string]any{"range": "", "expand_turn": float64(0), "format": "markdown", "output_match": "", "context_lines": float64(0)}, wantPresent: []string{"format"}},
		{name: "artifact meaningful", ref: "artifact:abc", args: map[string]any{"range": "1-2", "expand_turn": float64(1), "format": "outline", "output_match": "match", "context_lines": float64(1)}, wantPresent: fields},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			normalized, _ := toolexec.NormalizeRetainedReadArgs(mapWithTranscriptRef(tc.args, tc.ref))
			want := make(map[string]bool, len(tc.wantPresent))
			for _, name := range tc.wantPresent {
				want[name] = true
			}
			for _, name := range fields {
				_, got := normalized[name]
				if got != want[name] {
					t.Fatalf("%s present = %t, want %t; normalized=%#v", name, got, want[name], normalized)
				}
			}
		})
	}
}

func TestNormalizeRetainedReadArgsPreservesExplicitZeroOffset(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"job:abc", "artifact:abc"} {
		t.Run(ref, func(t *testing.T) {
			normalized, _ := toolexec.NormalizeRetainedReadArgs(map[string]any{"transcript_ref": ref, "offset_bytes": float64(0)})
			if _, present := normalized["offset_bytes"]; !present {
				t.Fatal("normalization removed explicit offset_bytes=0")
			}
			_, operation, issues := parseRetainedReadArgsWithIssues(normalized)
			if len(issues) != 0 || operation != retainedReadPage {
				t.Fatalf("offset_bytes=0 parsed as operation=%d issues=%v, want retained page", operation, issues)
			}
		})
	}
}

func mapWithTranscriptRef(args map[string]any, ref string) map[string]any {
	withRef := make(map[string]any, len(args)+1)
	maps.Copy(withRef, args)
	withRef["transcript_ref"] = ref
	return withRef
}

func TestRetainedReadIncompatibleArgsDiagnostics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		kind string
		args map[string]any
		want []string
	}{
		{
			name: "job reports every meaningful incompatibility",
			kind: "job",
			args: map[string]any{"range": "1-2", "expand_turn": float64(1), "format": "outline"},
			want: []string{`range="1-2"`, "expand_turn=1", `format="outline"`, `{"transcript_ref":"job:<job_id>"}`},
		},
		{
			name: "artifact reports every meaningful incompatibility",
			kind: "artifact",
			args: map[string]any{"range": "1-2", "expand_turn": float64(1), "format": "markdown"},
			want: []string{`range="1-2"`, "expand_turn=1", `format="markdown"`, `{"transcript_ref":"artifact:<id>"}`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			incompatible := toolexec.RetainedReadIncompatibleFields(tc.kind, tc.args)
			if len(incompatible) == 0 {
				t.Fatal("incompatible fields = none, want diagnostic error")
			}
			err := retainedReadArgsValidationError(tc.kind, tc.args, incompatible, nil, retainedReadDefault)
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want %q", err, want)
				}
			}
		})
	}
}

func TestRetainedReadDiagnosticBoundsLongReceivedRange(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", jobOutputBytes, true, int64(len("ready\n")), nil)
	_, err := execReadTranscript(context.Background(), &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}, map[string]any{
		"transcript_ref": "job:" + jobID,
		"range":          strings.Repeat("界", 300),
	})
	if err == nil {
		t.Fatal("long incompatible range succeeded")
	}
	message := err.Error()
	const receivedPrefix = "range="
	_, fields, found := strings.Cut(message, receivedPrefix)
	if !found {
		t.Fatalf("diagnostic missing received range: %q", message)
	}
	value, _, found := strings.Cut(fields, ";")
	if !found {
		t.Fatalf("diagnostic missing received range: %q", message)
	}
	if got := utf8.RuneCountInString(value); got > 256 {
		t.Fatalf("received range length = %d runes, want at most 256: %q", got, value)
	}
	var decoded string
	if err := json.Unmarshal([]byte(value), &decoded); err != nil {
		t.Fatalf("received range is not readable JSON string %q: %v", value, err)
	}
	if !utf8.ValidString(decoded) || !strings.HasSuffix(decoded, "…[truncated]") {
		t.Fatalf("received range = %q, want valid UTF-8 with truncation marker", decoded)
	}
}

func TestArtifactExplicitFormatsRemainRejected(t *testing.T) {
	t.Parallel()
	for _, format := range []any{nil, "", "markdown", "outline"} {
		if incompatible := toolexec.RetainedReadIncompatibleFields("artifact", map[string]any{"format": format}); len(incompatible) == 0 {
			t.Fatalf("format %#v was accepted for artifact ref", format)
		}
	}
}

func sameReadResult(a, b any) bool {
	encodedA, err := json.Marshal(a)
	if err != nil {
		return false
	}
	encodedB, err := json.Marshal(b)
	if err != nil {
		return false
	}
	var decodedA, decodedB any
	if json.Unmarshal(encodedA, &decodedA) != nil || json.Unmarshal(encodedB, &decodedB) != nil {
		return false
	}
	return reflect.DeepEqual(decodedA, decodedB)
}

// read_transcript's NormalizeArgs folds exactly the neutral fields it removes
// for job refs; other present values keep their own fingerprint. The breaker
// hashes this normalizer's output, so comparing normalized maps pins the
// folding without depending on parking (read-only tools are never parked).
func TestReadTranscriptFingerprintFoldsOnlyNeutralJobDefaults(t *testing.T) {
	t.Parallel()
	readTranscript := readTranscriptTool(&Sources{})
	normalize := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		var args map[string]any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		normalized, err := readTranscript.NormalizeArgs(args)
		if err != nil {
			t.Fatalf("normalize %s: %v", raw, err)
		}
		return normalized
	}
	job := normalize(t, `{"transcript_ref":"job:j1"}`)
	for _, folded := range []string{
		`{"transcript_ref":"job:j1","range":""}`,
		`{"transcript_ref":"job:j1","format":null}`,
		`{"transcript_ref":"job:j1","context_lines":0}`,
	} {
		if got := normalize(t, folded); !reflect.DeepEqual(got, job) {
			t.Errorf("%s should normalize to %s, got %v", folded, job, got)
		}
	}
	for _, distinct := range [][2]string{
		{`{"transcript_ref":"job:j1","offset_bytes":0}`, `{"transcript_ref":"job:j1"}`},
		{`{"transcript_ref":"current","range":""}`, `{"transcript_ref":"current"}`},
	} {
		want := normalize(t, distinct[1])
		if got := normalize(t, distinct[0]); reflect.DeepEqual(got, want) {
			t.Errorf("%s must keep its own fingerprint, normalized to %v", distinct[0], got)
		}
	}
}

// strictSchemaPlaceholders are argument shapes from models whose strict tool
// schemas make them emit every key: zero or the string "null" for a field they
// mean to leave unset. Each must read exactly like omitting the field.
var strictSchemaPlaceholders = []struct {
	name string
	args map[string]any
}{
	{"offset zero", map[string]any{"offset_bytes": float64(0)}},
	{"context zero", map[string]any{"context_lines": float64(0)}},
	{"output_match null string", map[string]any{"output_match": "null"}},
	{"output_match empty", map[string]any{"output_match": ""}},
	{"output_match null string with context zero", map[string]any{"output_match": "null", "context_lines": float64(0)}},
	{"format null string", map[string]any{"format": "null"}},
	{"range null string", map[string]any{"range": "null"}},
	{"expand_turn null string", map[string]any{"expand_turn": "null"}},
	{"offset null string", map[string]any{"offset_bytes": "null"}},
	{"context null string", map[string]any{"context_lines": "null"}},
	{"every key", map[string]any{
		"format": "null", "range": "null", "expand_turn": "null",
		"offset_bytes": float64(0), "output_match": "null", "context_lines": float64(0),
	}},
}

func readTranscriptRegistry(t *testing.T, deps *Sources) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(readTranscriptTool(deps)); err != nil {
		t.Fatalf("register read_transcript: %v", err)
	}
	return reg
}

func TestReadTranscriptSessionRefTreatsStrictSchemaPlaceholdersAsAbsent(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID}, "semantic turn")
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: dir, SessionID: sessionID}
	reg := readTranscriptRegistry(t, deps)

	omitted, err := execReadTranscript(context.Background(), deps, map[string]any{})
	if err != nil {
		t.Fatalf("omitted options: %v", err)
	}
	registryOmitted := executeReadTranscriptFromRegistry(t, reg, "omitted", map[string]any{})
	if registryOmitted.IsError {
		t.Fatalf("registry omitted options: %s", registryOmitted.Output)
	}
	for _, tc := range strictSchemaPlaceholders {
		t.Run("exec "+tc.name, func(t *testing.T) {
			got, err := execReadTranscript(context.Background(), deps, tc.args)
			if err != nil {
				t.Fatalf("execReadTranscript(%v): %v", tc.args, err)
			}
			if !sameReadResult(omitted, got) {
				t.Fatalf("placeholders changed the read:\nomitted=%#v\ngot=%#v", omitted, got)
			}
		})
		t.Run("registry "+tc.name, func(t *testing.T) {
			got := executeReadTranscriptFromRegistry(t, reg, "placeholder", tc.args)
			if got.IsError {
				t.Fatalf("registry rejected %v: %s", tc.args, got.Output)
			}
			if !sameReadResult(registryOmitted.FullOutput, got.FullOutput) {
				t.Fatalf("placeholders changed the read:\nomitted=%s\ngot=%s", registryOmitted.FullOutput, got.FullOutput)
			}
		})
	}
}

func TestReadTranscriptSessionRefStillRefusesContradictoryOptions(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID}, "semantic turn")
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: dir, SessionID: sessionID}
	reg := readTranscriptRegistry(t, deps)

	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"real offset without expand_turn", map[string]any{"offset_bytes": float64(5)}, "invalid_request: offset_bytes"},
		{"real offset beside placeholders", map[string]any{"offset_bytes": float64(5), "output_match": "null", "context_lines": float64(0)}, "invalid_request: offset_bytes"},
		{"real context without output_match", map[string]any{"context_lines": float64(3)}, "invalid_request: context_lines"},
		{"real output_match on a session ref", map[string]any{"output_match": "ready"}, "invalid_request: output_match"},
	} {
		t.Run("exec "+tc.name, func(t *testing.T) {
			_, err := execReadTranscript(context.Background(), deps, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
		t.Run("registry "+tc.name, func(t *testing.T) {
			got := executeReadTranscriptFromRegistry(t, reg, "contradiction", tc.args)
			if !got.IsError || !strings.Contains(got.Output, tc.want) {
				t.Fatalf("result = %#v, want error containing %q", got, tc.want)
			}
		})
	}
}

func TestReadTranscriptJobRefTreatsNullStringsAsAbsent(t *testing.T) {
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	output := "ready\nvalue is null\n"
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", output, jobOutputBytes, true, int64(len(output)), nil)
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}
	ref := "job:" + jobID
	omitted, err := execReadTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref})
	if err != nil {
		t.Fatalf("omitted options: %v", err)
	}
	got, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": ref, "format": "null", "range": "null", "expand_turn": "null",
		"offset_bytes": "null", "context_lines": "null",
	})
	if err != nil {
		t.Fatalf("null strings: %v", err)
	}
	if !sameReadResult(omitted, got) {
		t.Fatalf("null strings changed the job read:\nomitted=%#v\ngot=%#v", omitted, got)
	}
}

// On a job or artifact ref output_match is a regular expression, and "null" is
// a legitimate pattern that must search, with or without context.
func TestReadTranscriptRetainedRefSearchesLiteralNull(t *testing.T) {
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	output := "ready\nvalue is null\n"
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", output, jobOutputBytes, true, int64(len(output)), nil)
	deps := &Sources{JobOutputBytes: jobOutputBytes, StateDir: stateDir, SessionID: owner}
	for _, args := range []map[string]any{
		{"transcript_ref": "job:" + jobID, "output_match": "null"},
		{"transcript_ref": "job:" + jobID, "output_match": "NULL", "context_lines": float64(1)},
	} {
		got, err := execReadTranscript(context.Background(), deps, args)
		if err != nil {
			t.Fatalf("search %v: %v", args, err)
		}
		encoded, _ := json.Marshal(got)
		if !strings.Contains(string(encoded), `"search_complete"`) {
			t.Fatalf("search %v did not run a search: %s", args, encoded)
		}
	}
}

// A read_transcript call whose context is already cancelled stops before it
// returns transcript content, for every transcript format.
func TestReadTranscriptToolHonorsCancelledContext(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID}, "semantic turn")
	registered := readTranscriptTool(&Sources{JobOutputBytes: jobOutputBytes, StateDir: dir, SessionID: sessionID})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for _, format := range []string{"markdown", "outline", "jsonl"} {
		t.Run(format, func(t *testing.T) {
			_, err := registered.Exec(ctx, nil, map[string]any{"format": format})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Exec error = %v, want context.Canceled", err)
			}
		})
	}
}
