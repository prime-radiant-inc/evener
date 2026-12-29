package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/fuzz/reflectfill"
	"primeradiant.com/evener/llm"
)

// renderToolCardForResult builds a one-round transcript (assistant call + paired
// result), renders it, and returns the markdown. It is the shared fixture for the
// result-body rendering tests: a single tool call named toolName whose result
// body is the given content string.
func renderToolCardForResult(t *testing.T, toolName, callID string, content any) string {
	t.Helper()
	entries := []transcript.Entry{
		toolCallEntry(call(callID, toolName, `{}`)),
		toolResultEntry(result(callID, toolName, content, false)),
	}
	return renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})
}

// delegateSendToolResult marshals res via the REAL delegate_send marshaler
// (marshalDelegateSendResult) and shapes a ToolResultData exactly like
// production: ToolState carries the JSON state
// (agent/internal/tool/registry.go's StateResult handling — json.Marshal(State)
// — is what session_tool_round.go actually persists), Content carries the
// LLM-facing footer text. toolResultStateOrContent (agent/internal/transcriptview/job.go)
// prefers ToolState, so this is the shape the renderers actually see.
func delegateSendToolResult(t *testing.T, callID string, res sendMessageResult, maxChars int) *llm.ToolResultData {
	t.Helper()
	value, err := marshalDelegateSendResult(res, maxChars)
	if err != nil {
		t.Fatalf("marshalDelegateSendResult: %v", err)
	}
	sr, ok := value.(tool.StateResult)
	if !ok {
		t.Fatalf("marshalDelegateSendResult returned %T, want tool.StateResult", value)
	}
	state, err := json.Marshal(sr.State)
	if err != nil {
		t.Fatalf("marshal delegate_send state: %v", err)
	}
	r := result(callID, "delegate_send", sr.Output, false)
	r.ToolState = state
	return r
}

// TestRenderMarkdown_JobDelegateResult is the headline lifecycle case: a
// delegate create result — the real stable-delegate wire shape produced by
// marshalDelegateCreateResult (issue #194) — renders as the condensed
// status line (job identity via the delegate_id fallback, status, and
// transcript_ref), not a raw JSON dump.
func TestRenderMarkdown_JobDelegateResult(t *testing.T) {
	t.Parallel()
	childRef := "local:01CHILDJOB000000000000"
	body, err := marshalDelegateCreateResult(delegateCreateResult{
		DelegateID:    "dlg_delegate_1",
		Type:          "delegate",
		Status:        "completed",
		TranscriptRef: childRef,
		Resumable:     new(true),
	}, 0)
	if err != nil {
		t.Fatalf("marshalDelegateCreateResult: %v", err)
	}

	out := renderToolCardForResult(t, "delegate", "call_delegate", body)

	// The status line surfaces status and job identity without a legacy success field.
	if !strings.Contains(out, "status=completed") {
		t.Errorf("expected status=completed on the status line, got:\n%s", out)
	}
	// A stable-delegate create result carries no job_id family — the status line
	// must fall back to delegate_id (jobResult.effectiveJobID, session_outline.go).
	if !strings.Contains(out, "job_id=dlg_delegate_1") {
		t.Errorf("expected job_id=dlg_delegate_1 (delegate_id fallback), got:\n%s", out)
	}
	if strings.Contains(out, "success=") {
		t.Errorf("job result must not render legacy success field, got:\n%s", out)
	}
	if !strings.Contains(out, "transcript_ref="+childRef) {
		t.Errorf("expected transcript_ref=%s on the status line, got:\n%s", childRef, out)
	}

	// NOT a raw JSON dump: the issue #194 regression was exactly this — an
	// allowlist-unknown top-level key (e.g. child_session_id, model) made the
	// transcriptview job-result formatter bail to prettyJSON instead of the condensed status line.
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate create result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderMarkdown_DelegateSendResult drives the real delegate_send
// marshaler (marshalDelegateSendResult) so the fixture matches production's
// actual wire shape: sendMessageResult has no job_id family at all (only
// delegate_id), so the status line's job identity depends entirely on the
// delegate_id fallback (agent/internal/transcriptview/job.go effectiveJobID).
func TestRenderMarkdown_DelegateSendResult(t *testing.T) {
	t.Parallel()
	childRef := "local:01DELEGATESEND000000"
	output := "First line of the report.\nSECOND_LINE_NEEDLE summarizing findings.\nThird line with a conclusion."
	res := delegateSendToolResult(t, "call_send", sendMessageResult{
		DelegateID:    "dlg_01J",
		Type:          "delegate",
		Status:        jobstore.StatusCompleted,
		Action:        "started",
		TranscriptRef: childRef,
		Output:        output,
	}, 0)

	entries := []transcript.Entry{
		toolCallEntry(call("call_send", "delegate_send", `{}`)),
		toolResultEntry(res),
	}
	out := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})

	for _, want := range []string{
		"job_id=dlg_01J",
		"status=completed",
		"transcript_ref=" + childRef,
		"action=started",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("delegate_send render missing %q:\n%s", want, out)
		}
	}

	// The transcript_ref precedes the output, and the output de-escapes to real
	// newlines (the pre-#194 pin, replayed against the real marshaler).
	refIdx := strings.Index(out, childRef)
	outputIdx := strings.Index(out, "SECOND_LINE_NEEDLE")
	if refIdx < 0 || outputIdx < 0 || refIdx > outputIdx {
		t.Fatalf("transcript_ref (%d) must appear BEFORE the output body (%d):\n%s", refIdx, outputIdx, out)
	}
	if strings.Contains(out, `\n`) {
		t.Errorf("escaped \\n must not appear (output must be de-escaped), got:\n%s", out)
	}

	// NOT a raw JSON dump: delegate_send's new fields (task, description,
	// agent_type, ...) used to be allowlist-unknown, forcing the same fallback
	// via toolResultStateOrContent.
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate_send result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderOutline_JobLifecycleBrackets drives the real stable-delegate create
// marshaler so the fixture matches production's wire shape (issue #194): no
// job_id family, only delegate_id.
func TestRenderOutline_JobLifecycleBrackets(t *testing.T) {
	t.Parallel()
	childRef := "local:01OUTLINEJOB000000000"
	body, err := marshalDelegateCreateResult(delegateCreateResult{
		DelegateID:    "dlg_outline",
		Type:          "delegate",
		Status:        "completed",
		TranscriptRef: childRef,
	}, 0)
	if err != nil {
		t.Fatalf("marshalDelegateCreateResult: %v", err)
	}
	entries := []transcript.Entry{
		toolCallEntry(call("call_delegate", "delegate", `{}`)),
		toolResultEntry(result("call_delegate", "delegate", body, false)),
	}

	out := renderEntriesPageOutline(t, entries)

	want := "delegate[status=completed child=" + childRef + "]"
	if !strings.Contains(out, want) {
		t.Fatalf("outline missing job lifecycle bracket %q:\n%s", want, out)
	}
	if strings.Contains(out, "success=") {
		t.Fatalf("outline job bracket must not include legacy success field:\n%s", out)
	}
}

// TestRenderOutline_DelegateSendLifecycleBrackets drives the real
// delegate_send marshaler (marshalDelegateSendResult), via the same
// ToolState-carrying shape production actually emits.
func TestRenderOutline_DelegateSendLifecycleBrackets(t *testing.T) {
	t.Parallel()
	childRef := "local:01OUTLINEDELEGATESEND"
	res := delegateSendToolResult(t, "call_send", sendMessageResult{
		DelegateID:          "dlg_outline",
		Type:                "delegate",
		Status:              jobstore.StatusRunning,
		Action:              "started",
		RunningInBackground: true,
		TranscriptRef:       childRef,
	}, 0)
	entries := []transcript.Entry{
		toolCallEntry(call("call_send", "delegate_send", `{}`)),
		toolResultEntry(res),
	}

	out := renderEntriesPageOutline(t, entries)

	want := "delegate_send[status=running child=" + childRef + "]"
	if !strings.Contains(out, want) {
		t.Fatalf("outline missing delegate_send lifecycle bracket %q:\n%s", want, out)
	}
}

// TestJobResultKnownKeysCoversLiveDelegateShapes is the schema-drift guard
// (issue #194 RCA fix plan item 3): it walks the REAL marshaled output of the
// two live result marshalers that feed the transcriptview job-result formatter/extractJobResult —
// marshalDelegateCreateResult (the "delegate" create tool) and
// marshalDelegateSendResult (the "delegate_send" tool, via the same
// tool.StateResult path session_tool_round.go actually persists) — and asserts
// every top-level key either marshaler ever emits is present in
// jobResultKnownKeys. reflectfill.Fill (fuzz/reflectfill)
// sets every field to a non-zero value via reflection, so a field added to
// either struct tomorrow is populated and checked with no edit to this test —
// the next drift fails CI, named, instead of silently degrading rendering to a
// raw JSON dump.
func TestJobResultKnownKeysCoversLiveDelegateShapes(t *testing.T) {
	t.Parallel()

	t.Run("delegateCreateResult via marshalDelegateCreateResult", func(t *testing.T) {
		var out delegateCreateResult
		reflectfill.Fill(t, reflect.ValueOf(&out).Elem(), "delegateCreateResult")
		// maxChars<=0 is unbounded (marshalBoundedJSON), so the fit-downgrade
		// path never drops a field out of the fully-populated fixture.
		wire, err := marshalDelegateCreateResult(out, 0)
		if err != nil {
			t.Fatalf("marshalDelegateCreateResult: %v", err)
		}
		assertKnownDelegateShapeRenders(t, "delegate", wire, "delegateCreateResult")
	})

	t.Run("delegate_send result via marshalDelegateSendResult", func(t *testing.T) {
		var res sendMessageResult
		reflectfill.Fill(t, reflect.ValueOf(&res).Elem(), "sendMessageResult")
		value, err := marshalDelegateSendResult(res, 0)
		if err != nil {
			t.Fatalf("marshalDelegateSendResult: %v", err)
		}
		sr, ok := value.(tool.StateResult)
		if !ok {
			t.Fatalf("marshalDelegateSendResult returned %T, want tool.StateResult", value)
		}
		// json.Marshal(State) is exactly what agent/internal/tool/registry.go
		// persists into ToolResultData.ToolState (the wire toolResultStateOrContent
		// hands to the transcriptview job-result formatter).
		wire, err := json.Marshal(sr.State)
		if err != nil {
			t.Fatalf("marshal delegate_send state: %v", err)
		}
		assertKnownDelegateShapeRenders(t, "delegate_send", string(wire), "delegate_send result")
	})
}

// TestJobResultToolsSurviveTranscriptProjections uses both production delegate
// marshalers and drives the renderer modes used by a condensed read, an exact
// expansion, and a bounded continuation preview. The capability list is
// machine data, so assert its field name and enum values rather than surrounding
// prose.
func TestJobResultToolsSurviveTranscriptProjections(t *testing.T) {
	t.Parallel()

	createWire, err := marshalDelegateCreateResult(delegateCreateResult{
		DelegateID:    "dlg_tools_create",
		Type:          "delegate",
		Status:        "completed",
		Tools:         []string{"shell", "read_file"},
		TranscriptRef: "local:tools-create",
	}, 0)
	if err != nil {
		t.Fatalf("marshalDelegateCreateResult: %v", err)
	}

	sendResult := delegateSendToolResult(t, "call_tools_send", sendMessageResult{
		DelegateID:    "dlg_tools_send",
		Type:          "delegate",
		Status:        jobstore.StatusCompleted,
		Action:        "completed",
		Tools:         []string{"shell", "read_file"},
		TranscriptRef: "local:tools-send",
	}, 0)
	sendWire := string(sendResult.ToolState)

	for _, tc := range []struct {
		name   string
		tool   string
		callID string
		wire   string
	}{
		{name: "create", tool: "delegate", callID: "call_tools_create", wire: createWire},
		{name: "send", tool: "delegate_send", callID: "call_tools_send", wire: sendWire},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, projection := range []struct {
				name string
				opts transcriptview.MarkdownOptions
			}{
				{name: "condensed", opts: transcriptview.MarkdownOptions{}},
				{name: "expansion", opts: transcriptview.MarkdownOptions{ExpandTurn: new(0)}},
				{name: "continuation", opts: transcriptview.MarkdownOptions{ExpandTurn: new(0), OffsetBytes: 1, MaxBytes: 1}},
			} {
				t.Run(projection.name, func(t *testing.T) {
					entries := []transcript.Entry{
						toolCallEntry(call(tc.callID, tc.tool, `{}`)),
						toolResultEntry(result(tc.callID, tc.tool, tc.wire, false)),
					}
					out := renderEntriesPageMarkdown(t, entries, projection.opts)
					if !strings.Contains(out, "tools=[shell,read_file]") {
						t.Fatalf("%s projection dropped capability tools:\n%s", projection.name, out)
					}
				})
			}
		})
	}
}

// assertKnownDelegateShapeRenders proves every field a live delegate marshaler
// emits stays on the condensed job-result status line instead of degrading to
// the raw JSON fallback.
func assertKnownDelegateShapeRenders(t *testing.T, toolName, wire, label string) {
	t.Helper()
	entries := []transcript.Entry{
		toolCallEntry(call("call_check", toolName, `{}`)),
		toolResultEntry(result("call_check", toolName, wire, false)),
	}
	out := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})
	if !strings.Contains(out, "job_id=") || !strings.Contains(out, "status=") {
		t.Fatalf("%s: condensed status line missing, got:\n%s", label, out)
	}
	if strings.Contains(out, `"delegate_id":`) {
		t.Fatalf("%s: unknown key degraded the status line to a raw JSON dump:\n%s", label, out)
	}
}

// TestRenderMarkdown_DelegateCreateErrorSurfaces guards against a narrower
// version of the issue #194 regression: once "error" is added to
// jobResultKnownKeys so a failed-but-identified delegate create no longer dumps
// raw JSON, the StartError text itself must still be visible in the condensed
// rendering (via jobResultMetadataKeys) — not silently dropped now that the
// dump-with-full-evidence fallback no longer fires for it.
func TestRenderMarkdown_DelegateCreateErrorSurfaces(t *testing.T) {
	t.Parallel()
	body, err := marshalDelegateCreateResult(delegateCreateResult{
		DelegateID: "dlg_partial_fail",
		Type:       "delegate",
		Status:     "failed",
		StartError: "sandbox denied: escalation beyond parent floor",
	}, 0)
	if err != nil {
		t.Fatalf("marshalDelegateCreateResult: %v", err)
	}

	out := renderToolCardForResult(t, "delegate", "call_delegate", body)

	if !strings.Contains(out, "sandbox denied: escalation beyond parent floor") {
		t.Errorf("StartError must remain visible in the condensed rendering, got:\n%s", out)
	}
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate create result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderMarkdown_DelegateCreateArtifactsDirSurfaces pins that the artifacts
// directory stays visible in the condensed status line instead of becoming a
// known-but-invisible key the moment the raw-JSON fallback stops firing.
func TestRenderMarkdown_DelegateCreateArtifactsDirSurfaces(t *testing.T) {
	t.Parallel()
	body, err := marshalDelegateCreateResult(delegateCreateResult{
		DelegateID:   "dlg_artifacts",
		Type:         "delegate",
		Status:       "created",
		ArtifactsDir: "/state/sessions/sess_child/artifacts",
	}, 0)
	if err != nil {
		t.Fatalf("marshalDelegateCreateResult: %v", err)
	}

	out := renderToolCardForResult(t, "delegate", "call_artifacts", body)

	if !strings.Contains(out, "artifacts_dir=/state/sessions/sess_child/artifacts") {
		t.Errorf("artifacts_dir must stay visible in the condensed rendering, got:\n%s", out)
	}
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate create result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}
