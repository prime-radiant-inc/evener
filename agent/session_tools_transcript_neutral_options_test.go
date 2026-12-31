package agent

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestSessionPreToolUseUpdatedInputNormalizesRetainedDefaultsAtExecution(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	jobID := identifier.MustNewJobID(sess.ID())
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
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
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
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
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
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
		jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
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
		jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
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
