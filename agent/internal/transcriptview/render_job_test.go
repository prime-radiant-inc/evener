package transcriptview

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// renderToolCardForResult builds a one-round transcript (assistant call + paired
// result), renders it, and returns the markdown. It is the shared fixture for the
// result-body rendering tests: a single tool call named toolName whose result
// body is the given content string.
func renderToolCardForResult(toolName, callID string, content any) string {
	entries := []transcript.Entry{
		toolCallEntry(call(callID, toolName, `{}`)),
		toolResultEntry(result(callID, toolName, content, false)),
	}
	return renderMarkdown(transcript.Header{}, entries, 0, renderOpts{})
}

// TestRenderMarkdown_JobSendMessageResult verifies the gated render also applies
// to job_send_message results that resume a delegate and return a transcript ref.
func TestRenderMarkdown_JobSendMessageResult(t *testing.T) {
	t.Parallel()
	childRef := "local:01RESUMEDJOB0000000000"
	body, err := json.Marshal(map[string]any{
		"target":                "job_old",
		"job_id":                "job_new",
		"type":                  "delegate",
		"status":                "failed",
		"reason":                "child_failed",
		"running_in_background": false,
		"timed_out":             false,
		"action":                "resumed",
		"resumed_from_job_id":   "job_old",
		"transcript_ref":        childRef,
		"output":                "context deadline exceeded",
		"truncated":             false,
	})
	if err != nil {
		t.Fatalf("marshal job_send_message result: %v", err)
	}

	out := renderToolCardForResult("job_send_message", "call_send", string(body))

	if !strings.Contains(out, "status=failed") {
		t.Errorf("expected status=failed, got:\n%s", out)
	}
	if !strings.Contains(out, "job_id=job_new") {
		t.Errorf("expected resumed job id, got:\n%s", out)
	}
	if !strings.Contains(out, "reason=child_failed") {
		t.Errorf("expected reason, got:\n%s", out)
	}
	if strings.Contains(out, "success=") {
		t.Errorf("job result must not render legacy success field, got:\n%s", out)
	}
	if !strings.Contains(out, childRef) {
		t.Errorf("expected transcript_ref %q, got:\n%s", childRef, out)
	}
	if !strings.Contains(out, "context deadline exceeded") {
		t.Errorf("expected the error output to be shown, got:\n%s", out)
	}
}
func TestRenderMarkdown_UnpairedDelegateSendUsesToolState(t *testing.T) {
	t.Parallel()
	state := []byte(`{"delegate_id":"dlg_unpaired","current_job_id":"job_unpaired","type":"delegate","status":"completed","running_in_background":false,"action":"started","transcript_ref":"local:01UNPAIRED","output":"done","truncated":false}`)
	res := result("send", "delegate_send", "done\n[delegate footer without lifecycle JSON]", false)
	res.ToolState = state
	entries := []transcript.Entry{toolResultEntry(res)}

	out := renderMarkdown(transcript.Header{}, entries, 0, renderOpts{})
	for _, want := range []string{
		"[call not shown] `delegate_send`",
		"job_id=job_unpaired",
		"status=completed",
		"transcript_ref=local:01UNPAIRED",
		"delegate_id=dlg_unpaired",
		"done",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("unpaired delegate_send render missing %q:\n%s", want, out)
		}
	}
}

// TestRenderMarkdown_JobResultHugeOutputBounded verifies a job result with a
// very long output is still bounded, and the ref stays visible before the
// truncated output.
func TestRenderMarkdown_JobResultHugeOutputBounded(t *testing.T) {
	t.Parallel()
	childRef := "local:01HUGEJOB00000000000000"
	// Far more than resultBodyWholeMax non-empty lines so truncation kicks in.
	output := makeNumberedLines(resultBodyWholeMax + 100)
	body, err := json.Marshal(map[string]any{
		"job_id":                "job_huge",
		"type":                  "delegate",
		"status":                "completed",
		"running_in_background": false,
		"timed_out":             false,
		"transcript_ref":        childRef,
		"output":                output,
		"truncated":             false,
	})
	if err != nil {
		t.Fatalf("marshal job result: %v", err)
	}

	out := renderToolCardForResult("delegate", "call_delegate", string(body))

	// Bounded: an elision marker is present.
	if !strings.Contains(out, "lines elided") {
		t.Errorf("huge job output must be truncated with an elision marker, got:\n%s", out)
	}
	// The ref is still visible even though the output was truncated.
	if !strings.Contains(out, childRef) {
		t.Errorf("transcript_ref must remain visible after truncation, got:\n%s", out)
	}
	// The ref comes before the output (and thus before the elision marker).
	refIdx := strings.Index(out, childRef)
	elideIdx := strings.Index(out, "lines elided")
	if refIdx < 0 || elideIdx < 0 || refIdx > elideIdx {
		t.Errorf("ref (%d) must precede the truncated output marker (%d):\n%s", refIdx, elideIdx, out)
	}
	// First line present (head), a deep-middle line absent (elided).
	if !strings.Contains(out, "line001") {
		t.Errorf("head of output must be present, got:\n%s", out)
	}
	if strings.Contains(out, "line050") {
		t.Errorf("a middle line should be elided, got:\n%s", out)
	}
}

// TestRenderMarkdown_JobResultWithExtraKeysFallsBack verifies that when a job
// result body carries keys beyond the known job-result fields, the render falls
// back to the general JSON pretty-print rather than hiding the extra evidence.
func TestRenderMarkdown_JobResultWithExtraKeysFallsBack(t *testing.T) {
	t.Parallel()
	bodyStr := `{"job_id":"job_extra","type":"delegate","status":"completed","running_in_background":false,"timed_out":false,"transcript_ref":"local:01X","output":"did stuff","truncated":false,"artifacts":["a.txt","b.txt"]}`

	out := renderToolCardForResult("delegate", "call_delegate", bodyStr)

	// The extra evidence must remain visible (not hidden by struct decoding).
	if !strings.Contains(out, "artifacts") {
		t.Errorf("extra 'artifacts' key must remain visible (fallback to JSON pretty-print), got:\n%s", out)
	}
	if !strings.Contains(out, "a.txt") || !strings.Contains(out, "b.txt") {
		t.Errorf("artifact values must remain visible, got:\n%s", out)
	}
}

func TestRenderMarkdown_JobResultPreservesStructuredResultNumbers(t *testing.T) {
	t.Parallel()
	bodyStr := `{"job_id":"job_structured","type":"delegate","status":"completed","running_in_background":false,"timed_out":false,"transcript_ref":"local:01STRUCTURED","output":"done","truncated":false,"structured_result":{"large_id":9007199254740993}}`

	out := renderToolCardForResult("delegate", "call_delegate", bodyStr)

	if !strings.Contains(out, "9007199254740993") {
		t.Fatalf("structured_result large integer must render exactly, got:\n%s", out)
	}
	if strings.Contains(out, "9007199254740992") {
		t.Fatalf("structured_result large integer was rounded, got:\n%s", out)
	}
}

func TestRenderMarkdown_JobResultMetadataVisible(t *testing.T) {
	t.Parallel()
	bodyStr := `{"target":"job_old","job_id":"job_new","type":"delegate","status":"running","reason":"foreground_timeout","running_in_background":true,"timed_out":true,"action":"resumed","resumed_from_job_id":"job_old","transcript_ref":"local:01META","output":"partial","truncated":true,"structured_result":{"ok":false},"structured_result_valid":false}`

	out := renderToolCardForResult("job_send_message", "call_send", bodyStr)

	for _, want := range []string{
		"target=job_old",
		"type=delegate",
		"action=resumed",
		"resumed_from_job_id=job_old",
		"running_in_background=true",
		"timed_out=true",
		"truncated=true",
		"structured_result_valid=false",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("job metadata %q must remain visible, got:\n%s", want, out)
		}
	}
}

// TestRenderMarkdown_GenericJSONResultPrettyPrinted verifies a generic JSON result
// from a non-job tool is pretty-printed (indented) but NOT given the job
// status-line treatment — the no-false-positive case.
func TestRenderMarkdown_GenericJSONResultPrettyPrinted(t *testing.T) {
	t.Parallel()
	// A read_file result whose content is compact JSON.
	out := renderToolCardForResult("read_file", "call_read", `{"a":1,"b":[2,3]}`)

	// Pretty-printed: indentation introduces real newlines so "a" and "b" are on
	// separate lines, and the array elements expand.
	if !strings.Contains(out, `"a": 1`) {
		t.Errorf("expected pretty-printed JSON with spaced keys, got:\n%s", out)
	}
	if !strings.Contains(out, `"b":`) {
		t.Errorf("expected key b in pretty-printed JSON, got:\n%s", out)
	}
	// The compact single-line form should NOT survive verbatim (it was reformatted).
	if strings.Contains(out, `{"a":1,"b":[2,3]}`) {
		t.Errorf("compact JSON must be reformatted, not dumped verbatim, got:\n%s", out)
	}

	// NO false positive: the job status-line treatment must NOT appear.
	if strings.Contains(out, "job_id=") || strings.Contains(out, "transcript_ref=") {
		t.Errorf("non-job JSON must NOT get the job status-line treatment, got:\n%s", out)
	}
}

func TestPrettyJSONRejectsTrailingData(t *testing.T) {
	t.Parallel()
	if _, ok := prettyJSON(`{"a":1} {"b":2}`); ok {
		t.Fatal("prettyJSON must reject trailing data")
	}
}

// TestRenderMarkdown_NonJSONResultUnchanged verifies a plain-text (non-JSON)
// result renders exactly as before: no pretty-print, no status line.
func TestRenderMarkdown_NonJSONResultUnchanged(t *testing.T) {
	t.Parallel()
	plain := "ok  primeradiant.com/evener/agent  1.20s\nPASS"
	out := renderToolCardForResult("shell", "call_shell", plain)

	if !strings.Contains(out, "ok  primeradiant.com/evener/agent  1.20s") {
		t.Errorf("plain-text result must render unchanged, got:\n%s", out)
	}
	if !strings.Contains(out, "PASS") {
		t.Errorf("plain-text second line must render, got:\n%s", out)
	}
	// No job treatment.
	if strings.Contains(out, "job_id=") {
		t.Errorf("plain-text result must not get job treatment, got:\n%s", out)
	}
}

// TestRenderMarkdown_JobResultUnparseableFallsBack verifies that a job-named
// result whose body is not a job result falls back to normal/plain rendering.
func TestRenderMarkdown_JobResultUnparseableFallsBack(t *testing.T) {
	t.Parallel()
	plain := "delegate timeout"
	out := renderToolCardForResult("delegate", "call_delegate", plain)

	if !strings.Contains(out, "delegate timeout") {
		t.Errorf("non-JSON job body must render as plain text, got:\n%s", out)
	}
	if strings.Contains(out, "job_id=") {
		t.Errorf("non-decodable job body must not fabricate a status line, got:\n%s", out)
	}
}

// TestDecodeJobResult exercises the unified decode path directly: a full job
// result decodes, while empty and non-matching bodies report false so callers
// fall back.
func TestDecodeJobResult(t *testing.T) {
	t.Parallel()
	t.Run("full struct decodes with all fields", func(t *testing.T) {
		body := `{"job_id":"job_decode","type":"delegate","status":"completed","running_in_background":false,"timed_out":false,"transcript_ref":"local:01Z","output":"line one\nline two","truncated":false}`
		r, ok := decodeJobResult(body)
		if !ok {
			t.Fatalf("expected decode to succeed for %q", body)
		}
		if r.JobID != "job_decode" {
			t.Errorf("JobID: got %q, want job_decode", r.JobID)
		}
		if r.Status != "completed" {
			t.Errorf("Status: got %q, want completed", r.Status)
		}
		if r.TranscriptRef != "local:01Z" {
			t.Errorf("TranscriptRef: got %q, want local:01Z", r.TranscriptRef)
		}
		// Output is de-escaped into a real newline by the JSON decoder.
		if r.Output != "line one\nline two" {
			t.Errorf("Output: got %q, want de-escaped two-line string", r.Output)
		}
	})

	t.Run("empty body reports false", func(t *testing.T) {
		if _, ok := decodeJobResult("   "); ok {
			t.Errorf("empty body must report false")
		}
	})

	t.Run("non-JSON body reports false", func(t *testing.T) {
		if _, ok := decodeJobResult("not json at all"); ok {
			t.Errorf("non-JSON body must report false")
		}
	})

	t.Run("trailing data reports false", func(t *testing.T) {
		body := `{"job_id":"job_decode","type":"delegate","status":"completed","transcript_ref":"local:01Z"} {"job_id":"job_other"}`
		if _, ok := decodeJobResult(body); ok {
			t.Errorf("job result with trailing data must report false")
		}
	})

	t.Run("extractJobResult subset agrees with decode", func(t *testing.T) {
		body := `{"job_id":"job_failed","type":"delegate","status":"failed","reason":"child_failed","running_in_background":false,"timed_out":false,"transcript_ref":"local:01Q","output":"boom","truncated":false}`
		info, ok := extractJobResult(body)
		if !ok {
			t.Fatalf("extractJobResult should succeed")
		}
		full, _ := decodeJobResult(body)
		if info.jobID != full.JobID || info.status != full.Status || info.transcriptRef != full.TranscriptRef {
			t.Errorf("subset %+v disagrees with full decode %+v", info, full)
		}
	})

	t.Run("delegate_send ids decode to concrete job pivot", func(t *testing.T) {
		body := `{"delegate_id":"dlg_decode","started_job_id":"job_started","current_job_id":"job_current","latest_job_id":"job_current","type":"delegate","status":"running","transcript_ref":"local:01D"}`
		r, ok := decodeJobResult(body)
		if !ok {
			t.Fatalf("expected decode to succeed for delegate_send body")
		}
		if r.effectiveJobID() != "job_current" {
			t.Fatalf("effectiveJobID = %q, want job_current", r.effectiveJobID())
		}
		info, ok := extractJobResult(body)
		if !ok {
			t.Fatalf("extractJobResult should succeed")
		}
		if info.jobID != "job_current" || info.transcriptRef != "local:01D" {
			t.Fatalf("extractJobResult = %+v, want job_current/local:01D", info)
		}
	})
}

// TestRenderMarkdown_GenericJSONArrayResult verifies a top-level JSON array body
// (not just objects) is also pretty-printed.
func TestRenderMarkdown_GenericJSONArrayResult(t *testing.T) {
	t.Parallel()
	out := renderToolCardForResult("read_file", "call_read", `[1,2,3]`)
	// Pretty-printed arrays put each element on its own line.
	if !strings.Contains(out, "1,\n") {
		t.Errorf("expected pretty-printed array with each element on its own line, got:\n%s", out)
	}
}

// TestPrettyJSON_PreservesBigInt verifies that a non-subagent JSON result
// containing an integer larger than 2^53 is rendered with the EXACT original
// digits (float64 decoding would silently mangle it to the nearest
// representable value).
func TestPrettyJSON_PreservesBigInt(t *testing.T) {
	t.Parallel()
	// 2^53 + 1 — the smallest integer that cannot be represented exactly as
	// float64 (which would round it down to 9007199254740992).
	out := renderToolCardForResult("read_file", "call_read", `{"id":9007199254740993}`)
	if !strings.Contains(out, "9007199254740993") {
		t.Errorf("expected exact big int literal 9007199254740993 in output, got:\n%s", out)
	}
}

// TestPrettyJSON_NoHTMLEscaping verifies that a JSON result containing URL
// metacharacters and angle brackets is rendered with literal & and < > rather
// than the \u-escaped forms produced by the default json.MarshalIndent.
func TestPrettyJSON_NoHTMLEscaping(t *testing.T) {
	t.Parallel()
	out := renderToolCardForResult("read_file", "call_read", `{"url":"https://x/?a=1&b=2","tag":"<x>"}`)
	if !strings.Contains(out, "&") {
		t.Errorf("expected literal & in output (not \\u0026), got:\n%s", out)
	}
	if !strings.Contains(out, "<") {
		t.Errorf("expected literal < in output (not \\u003c), got:\n%s", out)
	}
	if !strings.Contains(out, ">") {
		t.Errorf("expected literal > in output (not \\u003e), got:\n%s", out)
	}
}

// TestJobResult_EffectiveJobIDDelegateIDFallback pins jobResult.effectiveJobID's
// priority order (agent/internal/transcriptview/job.go): the legacy job_id family first
// (JobID, CurrentJobID, StartedJobID, LatestJobID, in that order), DelegateID as
// the fallback for the stable-delegate shape (issue #194 RCA fix plan item 2,
// which carries no job_id family at all), empty when nothing is set.
func TestJobResult_EffectiveJobIDDelegateIDFallback(t *testing.T) {
	t.Parallel()

	t.Run("delegate_id used when no job_id family is present", func(t *testing.T) {
		r := jobResult{DelegateID: "dlg_only"}
		if got := r.effectiveJobID(); got != "dlg_only" {
			t.Errorf("effectiveJobID() = %q, want dlg_only (delegate_id fallback)", got)
		}
	})

	t.Run("job_id family takes priority over delegate_id", func(t *testing.T) {
		r := jobResult{DelegateID: "dlg_low_priority", CurrentJobID: "job_wins"}
		if got := r.effectiveJobID(); got != "job_wins" {
			t.Errorf("effectiveJobID() = %q, want job_wins (job_id family before delegate_id)", got)
		}
	})

	t.Run("empty when nothing set", func(t *testing.T) {
		r := jobResult{}
		if got := r.effectiveJobID(); got != "" {
			t.Errorf("effectiveJobID() = %q, want empty", got)
		}
	})
}

// A delegate_send reply that carries earlier, not yet delivered results
// renders its own status line first, so its ref survives truncation, then each
// earlier result as a reply renders, then its own output (#3906).
func TestJobResultBodyRendersEarlierResults(t *testing.T) {
	t.Parallel()
	raw := `{"delegate_id":"dlg_1","status":"completed","action":"completed","running_in_background":false,"output":"second","earlier_results":[{"delegate_id":"dlg_1","status":"failed","reason":"boom","action":"completed","running_in_background":false,"truncated":true,"output":"first","structured_result":{"ok":false}}]}`
	body, ok := jobResultBody(raw)
	if !ok {
		t.Fatalf("jobResultBody(%s) fell back", raw)
	}
	want := "job_id=dlg_1 status=completed transcript_ref=(none)\n" +
		"metadata: delegate_id=dlg_1 action=completed running_in_background=false\n" +
		"earlier result 1 of 1, not delivered before:\n" +
		"job_id=dlg_1 status=failed reason=boom transcript_ref=(none)\n" +
		"metadata: delegate_id=dlg_1 action=completed running_in_background=false truncated=true\n" +
		"first\n" +
		"structured_result:\n{\n  \"ok\": false\n}\n" +
		"latest result:\n" +
		"second\n"
	if body != want {
		t.Fatalf("body =\n%s\nwant\n%s", body, want)
	}
}

// An earlier result carrying evidence the projection doesn't capture, or
// nesting earlier results of its own, sends the whole body to the JSON
// fallback, as an unknown top-level key does.
func TestJobResultBodyFallsBackOnUncapturedEarlierEvidence(t *testing.T) {
	t.Parallel()
	for _, element := range []string{
		`{"delegate_id":"dlg_1","status":"completed","surprise":1}`,
		`{"delegate_id":"dlg_1","status":"completed","earlier_results":[{"delegate_id":"dlg_1","status":"completed"}]}`,
	} {
		raw := `{"delegate_id":"dlg_1","status":"completed","earlier_results":[` + element + `]}`
		if body, ok := jobResultBody(raw); ok {
			t.Fatalf("jobResultBody(%s) = %q, want the JSON fallback", raw, body)
		}
	}
}

func TestS3Cov_PrettyJSON(t *testing.T) {
	t.Parallel()
	got, ok := prettyJSON(`{"b":1,"a":2}`)
	if !ok || !strings.Contains(got, "\n") {
		t.Fatalf("expected indented JSON, got %q ok=%v", got, ok)
	}
	if _, ok := prettyJSON("plain text"); ok {
		t.Fatal("plain text should not be pretty JSON")
	}
	if _, ok := prettyJSON("42"); ok {
		t.Fatal("bare scalar should not be attempted")
	}
	if _, ok := prettyJSON(""); ok {
		t.Fatal("empty should be false")
	}
}

func TestS3Cov_JobResultBody(t *testing.T) {
	t.Parallel()

	t.Run("renders job result with output", func(t *testing.T) {
		t.Parallel()
		raw := `{"job_id":"J1","status":"completed","transcript_ref":"local:abc","output":"line one\nline two"}`
		body, ok := jobResultBody(raw)
		if !ok {
			t.Fatal("expected ok")
		}
		for _, want := range []string{"job_id=J1", "status=completed", "transcript_ref=local:abc", "line one"} {
			if !strings.Contains(body, want) {
				t.Errorf("body missing %q:\n%s", want, body)
			}
		}
	})

	t.Run("non-job JSON returns false", func(t *testing.T) {
		t.Parallel()
		if _, ok := jobResultBody(`{"unrelated":"value"}`); ok {
			t.Fatal("expected false for non-job body")
		}
	})

	t.Run("extra keys returns false", func(t *testing.T) {
		t.Parallel()
		if _, ok := jobResultBody(`{"job_id":"J1","status":"ok","transcript_ref":"r","surprise":1}`); ok {
			t.Fatal("expected false when unknown keys present")
		}
	})
}

// TestJobResultMetadata_MalformedJSON covers the decode-error path in
// jobResultMetadata: malformed JSON returns "".
func TestJobResultMetadata_MalformedJSON(t *testing.T) {
	t.Parallel()
	if got := jobResultMetadata("{not valid json"); got != "" {
		t.Errorf("jobResultMetadata(malformed) = %q, want empty", got)
	}
}

// TestJobResultMetadata_KnownKeys covers the happy path: a valid JSON object
// with known metadata keys produces a "k=v k=v" summary string.
func TestJobResultMetadata_KnownKeys(t *testing.T) {
	t.Parallel()
	raw := `{"child_session_id":"child_01","model":"gpt-4","agent_type":"worker"}`
	got := jobResultMetadata(raw)
	for _, want := range []string{"child_session_id=child_01", "model=gpt-4", "agent_type=worker"} {
		if !strings.Contains(got, want) {
			t.Errorf("jobResultMetadata(%q) = %q, want it to contain %q", raw, got, want)
		}
	}
}

// TestHasNonJobResultKeys_Unparseable covers the unparseable-body path in
// hasNonJobResultKeys: bad JSON returns false.
func TestHasNonJobResultKeys_Unparseable(t *testing.T) {
	t.Parallel()
	if hasNonJobResultKeys("{not json") {
		t.Error("hasNonJobResultKeys(malformed) = true, want false")
	}
}

// TestHasNonJobResultKeys_UnknownKey covers the positive case: a body with an
// unknown key returns true.
func TestHasNonJobResultKeys_UnknownKey(t *testing.T) {
	t.Parallel()
	if !hasNonJobResultKeys(`{"job_id":"j1","unknown_field":"x"}`) {
		t.Error(`hasNonJobResultKeys({"job_id":"j1","unknown_field":"x"}) = false, want true`)
	}
}

// TestHasNonJobResultKeys_OnlyKnownKeys covers the negative case: a body with
// only known keys returns false.
func TestHasNonJobResultKeys_OnlyKnownKeys(t *testing.T) {
	t.Parallel()
	if hasNonJobResultKeys(`{"job_id":"j1","exit_code":0}`) {
		t.Error(`hasNonJobResultKeys(only known keys) = true, want false`)
	}
}

// TestPrettyJSONValue covers prettyJSONValue's happy and error paths.
func TestPrettyJSONValue(t *testing.T) {
	t.Parallel()
	// A simple map encodes fine.
	got, ok := prettyJSONValue(map[string]any{"a": 1})
	if !ok || !strings.Contains(got, `"a"`) {
		t.Errorf(`prettyJSONValue(map) = %q, %v`, got, ok)
	}
}

func TestS3Cov_ToolResultStateOrContent(t *testing.T) {
	t.Parallel()
	if got := toolResultStateOrContent(nil); got != "" {
		t.Fatalf("nil => %q", got)
	}
	// ToolState wins over Content when present.
	r := &llm.ToolResultData{ToolState: []byte(`{"state":1}`), Content: "content"}
	if got := toolResultStateOrContent(r); got != `{"state":1}` {
		t.Fatalf("state => %q", got)
	}
	// Falls back to Content when no state.
	if got := toolResultStateOrContent(&llm.ToolResultData{Content: "body"}); got != "body" {
		t.Fatalf("content => %q", got)
	}
}

func TestS3Cov_ExtractJobResult(t *testing.T) {
	t.Parallel()
	info, ok := extractJobResult(`{"job_id":"J1","status":"completed","transcript_ref":"local:x"}`)
	if !ok || info.jobID != "J1" || info.status != "completed" || info.transcriptRef != "local:x" {
		t.Fatalf("extract => %+v ok=%v", info, ok)
	}
	if _, ok := extractJobResult(`not json`); ok {
		t.Fatal("non-json should be false")
	}
	if _, ok := extractJobResult(`{"status":"x"}`); ok {
		t.Fatal("no job id nor ref should be false")
	}
}

// A long earlier result can't push the reply's ref out of a condensed card:
// the card is truncated, and the ref is still on it, ahead of the elision.
func TestJobResultBodyKeepsRefAheadOfLongEarlierResults(t *testing.T) {
	t.Parallel()
	childRef := "local:child-ref"
	longOutput, err := json.Marshal(makeNumberedLines(resultBodyWholeMax + 100))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	raw := `{"delegate_id":"dlg_1","type":"delegate","status":"completed","action":"completed","transcript_ref":"` + childRef + `","output":"second","earlier_results":[{"delegate_id":"dlg_1","status":"failed","output":` + string(longOutput) + `}]}`
	out := renderToolCardForResult("delegate_send", "call_send", raw)
	// The condensed card's status line, not the fallback's delegate_send text.
	if !strings.Contains(out, "job_id=dlg_1 status=completed transcript_ref="+childRef) {
		t.Fatalf("want the condensed job-result card, got:\n%s", out)
	}
	refIdx, elideIdx := strings.Index(out, childRef), strings.Index(out, "lines elided")
	if elideIdx < 0 || refIdx < 0 || refIdx > elideIdx {
		t.Fatalf("ref at %d, elision at %d: want a truncated card with the ref ahead of the elision:\n%s", refIdx, elideIdx, out)
	}
}

// Several earlier results are numbered oldest first, each ahead of the next,
// and the reply's own output follows the latest-result label.
func TestJobResultBodyNumbersSeveralEarlierResults(t *testing.T) {
	t.Parallel()
	raw := `{"delegate_id":"dlg_1","status":"completed","output":"OUT-3","earlier_results":[{"delegate_id":"dlg_1","status":"failed","output":"OUT-1"},{"delegate_id":"dlg_1","status":"stopped","output":"OUT-2"}]}`
	body, ok := jobResultBody(raw)
	if !ok {
		t.Fatalf("jobResultBody(%s) fell back", raw)
	}
	assertOrdered(t, "jobResultBody", body, "status=completed",
		"earlier result 1 of 2", "status=failed", "OUT-1",
		"earlier result 2 of 2", "status=stopped", "OUT-2",
		"latest result:", "OUT-3")
}

// An update a delegate_send reply carries ahead of its result settled
// nothing, so its block in the transcript claims no status (an empty field
// reads "(none)", as job_id and transcript_ref do): the metadata line says it
// is an update and its message follows.
func TestJobResultBodyRendersAnEarlierUpdateWithoutAStatus(t *testing.T) {
	t.Parallel()
	raw := `{"delegate_id":"dlg_1","type":"delegate","action":"completed","status":"completed","running_in_background":false,"truncated":false,"output":"done","earlier_results":[{"delegate_id":"dlg_1","type":"delegate","action":"update","status":"","running_in_background":false,"truncated":false,"output":"which table?"}]}`
	body, ok := jobResultBody(raw)
	if !ok {
		t.Fatalf("jobResultBody(%s) fell back", raw)
	}
	want := "job_id=dlg_1 status=completed transcript_ref=(none)\n" +
		"metadata: delegate_id=dlg_1 type=delegate action=completed running_in_background=false truncated=false\n" +
		"earlier result 1 of 1, not delivered before:\n" +
		"job_id=dlg_1 status=(none) transcript_ref=(none)\n" +
		"metadata: delegate_id=dlg_1 type=delegate action=update running_in_background=false truncated=false\n" +
		"which table?\n" +
		"latest result:\n" +
		"done\n"
	if body != want {
		t.Fatalf("body =\n%s\nwant\n%s", body, want)
	}
}
