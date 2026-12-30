package transcripttool

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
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
