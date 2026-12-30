package agent

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/plugin"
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
		jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
		deps := &toolDeps{stateDir: stateDir, sessionID: owner}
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
		jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
		assertRegistryRetainedDefaultView(t, &toolDeps{stateDir: stateDir, sessionID: owner}, "job:"+jobID, map[string]any{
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
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
	reg := tool.NewRegistry()
	if err := reg.Register(readTranscriptTool(&toolDeps{stateDir: stateDir, sessionID: owner})); err != nil {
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
	registered := readTranscriptTool(nil)
	var executedArgs map[string]any
	registered.Exec = func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		executedArgs = args
		return "executed", nil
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
		{name: "output match", args: map[string]any{"transcript_ref": "current", "output_match": "ready"}, want: "output_match applies only"},
		{name: "context without output match", args: map[string]any{"transcript_ref": "current", "context_lines": float64(3)}, want: "context_lines requires output_match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := executeReadTranscriptFromRegistry(t, reg, "session-"+tc.name, tc.args)
			if !result.IsError || !strings.Contains(result.Output, tc.want) {
				t.Fatalf("session args %#v = %#v, want error containing %q", tc.args, result, tc.want)
			}
		})
	}
}

func TestSessionPreToolUseUpdatedInputNormalizesRetainedDefaultsAtExecution(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	jobID := identifier.MustNewJobID(sess.ID())
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
	hookClient := llm.NewClient()
	hookClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"hookSpecificOutput":{"updatedInput":{"range":"","expand_turn":"0","format":"","output_match":"","context_lines":"0"}}}`)}
	}})
	runner := hooks.NewRunner(hookClient, "gpt-5.2")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "read_transcript", Type: "prompt", Prompt: "supply defaults"})
	sess.hookRunner = runner
	repairedCh := drainRepairedEvents(sess)

	result := execReadTranscriptThroughSession(t, sess, "hook-updated-defaults", map[string]any{"transcript_ref": "job:" + jobID})
	if result.IsError {
		t.Fatalf("hook-updated default read failed: %s", result.Output)
	}
	if strings.Contains(result.FullOutput, `"output_match"`) || strings.Contains(result.FullOutput, `"search_complete"`) {
		t.Fatalf("hook-updated defaults selected search instead of default view: %s", result.FullOutput)
	}
	if repaired := closeAndDrainRepairedEvents(sess, repairedCh); len(repaired) != 0 {
		t.Fatalf("execution-boundary normalization emitted repair telemetry: %+v", repaired)
	}
}

func TestSessionRetainedReadNormalizationTelemetrySurvivesFinalSchemaFailure(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	jobID := identifier.MustNewJobID(sess.ID())
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
	eventsCh := make(chan retainedReadEventCapture, 1)
	go func() {
		var captured retainedReadEventCapture
		for event := range sess.Events() {
			switch data := event.Data.(type) {
			case events.ToolCallRepairedData:
				captured.repaired = append(captured.repaired, data)
			case events.ToolCallStartData:
				if data.CallID == "normalized-then-invalid" {
					captured.startArgs = data.ArgumentsJSON
				}
			}
		}
		eventsCh <- captured
	}()

	result := execReadTranscriptThroughSession(t, sess, "normalized-then-invalid", map[string]any{
		"transcript_ref": "job:" + jobID,
		"output_match":   "",
		"context_lines":  float64(0),
		"offset_bytes":   float64(-1),
	})
	if !result.IsError {
		t.Fatalf("invalid offset read succeeded: %#v", result)
	}
	if !strings.Contains(result.Output, "offset_bytes") {
		t.Fatalf("final schema failure = %q, want remaining offset_bytes error", result.Output)
	}
	sess.Close()
	captured := <-eventsCh
	assertReadRepairTelemetry(t, captured.repaired, "normalized-then-invalid", "output_match", "context_lines")
	var startArgs map[string]any
	if err := json.Unmarshal([]byte(captured.startArgs), &startArgs); err != nil {
		t.Fatalf("unmarshal normalized start args %q: %v", captured.startArgs, err)
	}
	// The start event carries the model's original argument bytes (before
	// normalization) so live display matches reload, which uses
	// SentArguments() = the original valid-JSON bytes. The normalization
	// itself is still recorded via ToolCallRepaired (asserted above).
	for _, field := range []string{"output_match", "context_lines"} {
		if _, present := startArgs[field]; !present {
			t.Fatalf("start arguments missing original field %q: %#v", field, startArgs)
		}
	}
	if got := startArgs["offset_bytes"]; got != float64(-1) {
		t.Fatalf("start arguments offset_bytes = %#v, want -1", got)
	}
}

func TestSessionSecondPassRetainedNormalizationTelemetryAppliesFinalArgs(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	jobID := identifier.MustNewJobID(sess.ID())
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
	eventsCh := make(chan retainedReadEventCapture, 1)
	go func() {
		var captured retainedReadEventCapture
		for event := range sess.Events() {
			switch data := event.Data.(type) {
			case events.ToolCallRepairedData:
				captured.repaired = append(captured.repaired, data)
			case events.ToolCallStartData:
				if data.CallID == "second-pass-normalized-then-invalid" {
					captured.startArgs = data.ArgumentsJSON
				}
			}
		}
		eventsCh <- captured
	}()

	result := execReadTranscriptThroughSession(t, sess, "second-pass-normalized-then-invalid", map[string]any{
		"transcript_ref": "job:" + jobID,
		"expand_turn":    "0",
		"offset_bytes":   float64(-1),
	})
	if !result.IsError {
		t.Fatalf("invalid offset read succeeded: %#v", result)
	}
	if !strings.Contains(result.Output, "offset_bytes") {
		t.Fatalf("final schema failure = %q, want remaining offset_bytes error", result.Output)
	}
	sess.Close()
	captured := <-eventsCh
	assertReadRepairTelemetry(t, captured.repaired, "second-pass-normalized-then-invalid", "expand_turn")
	var startArgs map[string]any
	if err := json.Unmarshal([]byte(captured.startArgs), &startArgs); err != nil {
		t.Fatalf("unmarshal normalized start args %q: %v", captured.startArgs, err)
	}
	// The start event carries the model's original argument bytes (before
	// normalization) so live display matches reload. The normalization is
	// still recorded via ToolCallRepaired (asserted above).
	if _, present := startArgs["expand_turn"]; !present {
		t.Fatalf("start arguments missing original expand_turn: %#v", startArgs)
	}
	if got := startArgs["offset_bytes"]; got != float64(-1) {
		t.Fatalf("start arguments offset_bytes = %#v, want -1", got)
	}
}

type retainedReadEventCapture struct {
	repaired  []events.ToolCallRepairedData
	startArgs string
}

func assertRegistryRetainedDefaultView(t *testing.T, deps *toolDeps, ref string, materialized map[string]any) {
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

func TestSessionExecToolRepairsMaterializedRetainedReadDefaults(t *testing.T) {
	t.Parallel()
	t.Run("job defaults reach the registered executor", func(t *testing.T) {
		stateDir := t.TempDir()
		sess := newSession(t, withConfig(SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 1,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}))
		jobID := identifier.MustNewJobID(sess.ID())
		jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
		repairedCh := drainRepairedEvents(sess)

		result := execReadTranscriptThroughSession(t, sess, "job-defaults", map[string]any{
			"transcript_ref": "job:" + jobID,
			"range":          "",
			"expand_turn":    float64(0),
			"format":         "markdown",
			"output_match":   "",
			"context_lines":  float64(0),
		})
		if result.IsError {
			t.Fatalf("registered job read failed: %s", result.Output)
		}
		nullableResult := execReadTranscriptThroughSession(t, sess, "job-null-defaults", map[string]any{
			"transcript_ref": "job:" + jobID,
			"range":          nil,
			"expand_turn":    nil,
			"format":         nil,
		})
		if nullableResult.IsError {
			t.Fatalf("registered nullable job read failed: %s", nullableResult.Output)
		}
		repaired := closeAndDrainRepairedEvents(sess, repairedCh)
		assertReadRepairTelemetry(t, repaired, "job-defaults", "range", "expand_turn", "format", "output_match", "context_lines")
		assertReadRepairTelemetry(t, repaired, "job-null-defaults", "range", "expand_turn", "format")
	})

	t.Run("artifact defaults reach the registered executor while format remains explicit", func(t *testing.T) {
		sess := newArtifactTestRoot(t)
		ref, err := sess.artifactStore.Put([]byte("ready\n"))
		if err != nil {
			t.Fatalf("put artifact: %v", err)
		}
		repairedCh := drainRepairedEvents(sess)
		result := execReadTranscriptThroughSession(t, sess, "artifact-defaults", map[string]any{
			"transcript_ref": ref,
			"range":          nil,
			"expand_turn":    nil,
			"output_match":   "",
			"context_lines":  float64(0),
		})
		if result.IsError {
			t.Fatalf("registered artifact read failed: %s", result.Output)
		}
		formatResult := execReadTranscriptThroughSession(t, sess, "artifact-null-format", map[string]any{"transcript_ref": ref, "format": nil})
		if !formatResult.IsError || !strings.Contains(formatResult.Output, "format is not supported for artifact") {
			t.Fatalf("artifact explicit null format = %#v, want artifact format rejection", formatResult)
		}
		assertReadRepairTelemetry(t, closeAndDrainRepairedEvents(sess, repairedCh), "artifact-defaults", "range", "expand_turn", "output_match", "context_lines")
	})
}

// TestSessionExecToolTreatsNullSessionOptionsAsAbsent covers #4085: a model
// that sends an optional field as null on a session ref means to leave it out,
// so the read must return what the omitted call returns.
func TestSessionExecToolTreatsNullSessionOptionsAsAbsent(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	omitted := execReadTranscriptThroughSession(t, sess, "session-omitted", map[string]any{"transcript_ref": "current"})
	if omitted.IsError {
		t.Fatalf("omitted session read failed: %s", omitted.Output)
	}
	for _, field := range []string{"format", "range", "expand_turn", "output_match", "context_lines"} {
		result := execReadTranscriptThroughSession(t, sess, "session-null-"+field, map[string]any{"transcript_ref": "current", field: nil})
		if result.IsError {
			t.Errorf("session %s=null failed: %s", field, result.Output)
			continue
		}
		if got, want := firstJSONValue(t, result.Output), firstJSONValue(t, omitted.Output); !reflect.DeepEqual(got, want) {
			t.Errorf("session %s=null changed result:\nomitted=%#v\nnull=%#v", field, want, got)
		}
	}
}

// firstJSONValue decodes the read result itself. The repeat breaker appends a
// nudge after the JSON once the same result comes back twice in a row.
func firstJSONValue(t *testing.T, output string) any {
	t.Helper()
	var value any
	if err := json.NewDecoder(strings.NewReader(output)).Decode(&value); err != nil {
		t.Fatalf("decode read result: %v\n%s", err, output)
	}
	return value
}

func TestReadTranscriptCompositeInvalidJobReportsParseAndModeFields(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
	_, err := execReadTranscript(context.Background(), &toolDeps{stateDir: stateDir, sessionID: owner}, map[string]any{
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

func TestSessionExecToolNormalizesCoercedRetainedReadDefaults(t *testing.T) {
	t.Parallel()
	t.Run("job", func(t *testing.T) {
		stateDir := t.TempDir()
		sess := newSession(t, withConfig(SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 1,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}))
		jobID := identifier.MustNewJobID(sess.ID())
		jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
		ref := "job:" + jobID
		repairedCh := drainRepairedEvents(sess)

		defaults := execReadTranscriptThroughSession(t, sess, "job-string-zeros", map[string]any{"transcript_ref": ref, "expand_turn": "0", "output_match": "", "context_lines": "0"})
		if defaults.IsError {
			t.Fatalf("stringified job defaults failed: %s", defaults.Output)
		}
		search := execReadTranscriptThroughSession(t, sess, "job-string-search-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": "1"})
		if search.IsError {
			t.Fatalf("stringified job search context failed: %s", search.Output)
		}
		nullContext := execReadTranscriptThroughSession(t, sess, "job-null-search-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": nil})
		if nullContext.IsError {
			t.Fatalf("null job search context failed: %s", nullContext.Output)
		}
		nullOutputMatch := execReadTranscriptThroughSession(t, sess, "job-null-output-match", map[string]any{"transcript_ref": ref, "output_match": nil})
		if nullOutputMatch.IsError {
			t.Fatalf("null job output match failed: %s", nullOutputMatch.Output)
		}
		meaningful := execReadTranscriptThroughSession(t, sess, "job-string-nonzero-expand", map[string]any{"transcript_ref": ref, "expand_turn": "1"})
		if !meaningful.IsError {
			t.Fatal("nonzero job expand_turn succeeded")
		}
		repaired := closeAndDrainRepairedEvents(sess, repairedCh)
		assertReadRepairChanges(t, repaired, "job-string-zeros", "coerce_type:expand_turn:", "coerce_type:context_lines:", "normalize_default:output_match:", "normalize_default:expand_turn:", "normalize_default:context_lines:")
		assertReadRepairChanges(t, repaired, "job-null-search-context", "normalize_default:context_lines:")
		assertReadRepairChanges(t, repaired, "job-null-output-match", "normalize_default:output_match:")
	})

	t.Run("artifact", func(t *testing.T) {
		sess := newArtifactTestRoot(t)
		ref, err := sess.artifactStore.Put([]byte("ready\n"))
		if err != nil {
			t.Fatalf("put artifact: %v", err)
		}
		repairedCh := drainRepairedEvents(sess)

		defaults := execReadTranscriptThroughSession(t, sess, "artifact-string-zeros", map[string]any{"transcript_ref": ref, "expand_turn": "0", "output_match": "", "context_lines": "0"})
		if defaults.IsError {
			t.Fatalf("stringified artifact defaults failed: %s", defaults.Output)
		}
		search := execReadTranscriptThroughSession(t, sess, "artifact-string-search-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": "1"})
		if search.IsError {
			t.Fatalf("stringified artifact search context failed: %s", search.Output)
		}
		nullContext := execReadTranscriptThroughSession(t, sess, "artifact-null-search-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": nil})
		if nullContext.IsError {
			t.Fatalf("null artifact search context failed: %s", nullContext.Output)
		}
		nullOutputMatch := execReadTranscriptThroughSession(t, sess, "artifact-null-output-match", map[string]any{"transcript_ref": ref, "output_match": nil})
		if nullOutputMatch.IsError {
			t.Fatalf("null artifact output match failed: %s", nullOutputMatch.Output)
		}
		meaningful := execReadTranscriptThroughSession(t, sess, "artifact-string-nonzero-expand", map[string]any{"transcript_ref": ref, "expand_turn": "1"})
		if !meaningful.IsError {
			t.Fatal("nonzero artifact expand_turn succeeded")
		}
		repaired := closeAndDrainRepairedEvents(sess, repairedCh)
		assertReadRepairChanges(t, repaired, "artifact-string-zeros", "coerce_type:expand_turn:", "coerce_type:context_lines:", "normalize_default:output_match:", "normalize_default:expand_turn:", "normalize_default:context_lines:")
		assertReadRepairChanges(t, repaired, "artifact-null-search-context", "normalize_default:context_lines:")
		assertReadRepairChanges(t, repaired, "artifact-null-output-match", "normalize_default:output_match:")
	})
}

func execReadTranscriptThroughSession(t *testing.T, sess *Session, id string, args map[string]any) tool.ExecResult {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return sess.execTool(context.Background(), llm.ToolCallData{ID: id, Name: "read_transcript", Arguments: encoded}, "")
}

func closeAndDrainRepairedEvents(sess *Session, repairedCh <-chan []events.ToolCallRepairedData) []events.ToolCallRepairedData {
	sess.Close()
	return <-repairedCh
}

func assertReadRepairTelemetry(t *testing.T, repaired []events.ToolCallRepairedData, callID string, fields ...string) {
	t.Helper()
	for _, event := range repaired {
		if event.ToolName != "read_transcript" || event.CallID != callID {
			continue
		}
		if len(event.Changes) != len(fields) {
			t.Fatalf("repair changes = %v, want one per field %v", event.Changes, fields)
		}
		for _, field := range fields {
			found := false
			for _, change := range event.Changes {
				if strings.HasPrefix(change, "normalize_default:"+field+":") {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("repair changes = %v, want normalized %q", event.Changes, field)
			}
		}
		return
	}
	t.Fatalf("no read_transcript repair event for %q: %+v", callID, repaired)
}

func assertReadRepairChanges(t *testing.T, repaired []events.ToolCallRepairedData, callID string, want ...string) {
	t.Helper()
	for _, event := range repaired {
		if event.ToolName != "read_transcript" || event.CallID != callID {
			continue
		}
		if len(event.Changes) != len(want) {
			t.Fatalf("repair changes = %v, want one change per %v", event.Changes, want)
		}
		for _, prefix := range want {
			count := 0
			for _, change := range event.Changes {
				if strings.HasPrefix(change, prefix) {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("repair changes = %v, want exactly one %q", event.Changes, prefix)
			}
		}
		return
	}
	t.Fatalf("no read_transcript repair event for %q: %+v", callID, repaired)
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
			_, operation, err := parseRetainedReadArgs(normalized)
			if err != nil || operation != retainedReadPage {
				t.Fatalf("offset_bytes=0 parsed as operation=%d err=%v, want retained page", operation, err)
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
	jobtest.SeedRecord(t, stateDir, owner, jobID, "/decoy", "ready\n", maxJobOutputRetentionBytes, true, int64(len("ready\n")), nil)
	_, err := execReadTranscript(context.Background(), &toolDeps{stateDir: stateDir, sessionID: owner}, map[string]any{
		"transcript_ref": "job:" + jobID,
		"range":          strings.Repeat("界", 300),
	})
	if err == nil {
		t.Fatal("long incompatible range succeeded")
	}
	message := err.Error()
	const receivedPrefix = "incompatible fields: range="
	_, fields, found := strings.Cut(message, receivedPrefix)
	if !found {
		t.Fatalf("diagnostic missing received range: %q", message)
	}
	value, _, found := strings.Cut(fields, "; minimal valid call:")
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
