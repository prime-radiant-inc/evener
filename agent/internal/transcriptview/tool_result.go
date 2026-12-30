package transcriptview

import (
	"encoding/json"
	"fmt"
	"strings"

	"primeradiant.com/evener/llm"
)

const (
	// resultBodyWholeMax is the non-empty line count at or below which a tool
	// result renders whole (no head+tail). Spec §Tool Result Truncation: ≲30.
	resultBodyWholeMax = 30
	// resultHeadLines and resultTailLines are the head/tail non-empty line counts
	// used when a result is truncated. Spec: ≈ first 20 / last 10.
	resultHeadLines = 20
	resultTailLines = 10
	// resultLineMaxRunes bounds the width of a single rendered result line in the
	// condensed view, so one pathological line (a base64 payload, a one-line log dump, a
	// read_file of another transcript) can't dominate a card or blow the budget. full
	// renders (expand_turn) are exempt.
	resultLineMaxRunes = 300
)

// writeToolResultBody renders a tool result body, choosing the most legible form
// for the audit reader while never hiding evidence:
//
//   - When toolName is a job lifecycle tool and the body decodes as a jobResult
//     with no extra keys, it renders a status line with the job status and
//     transcript_ref before the output text. The ref-before-output layout means
//     the parent can pivot to the child even when the output is long and gets
//     truncated.
//   - Otherwise, when the body parses as JSON (object or array), it is
//     pretty-printed (indented, nesting de-escaped into real newlines).
//   - Otherwise the body renders verbatim, exactly as before.
//
// All three forms share the same adaptive fence and head+tail truncation as
// writeResultBody, so the output stays bounded and inner ``` fences cannot break
// the card.
func writeToolResultBody(b *strings.Builder, toolName string, result *llm.ToolResultData, full bool) {
	raw := ""
	if result != nil {
		raw = fmt.Sprint(result.Content)
	}

	if jobLifecycleTools[toolName] {
		if body, ok := jobResultBody(toolResultStateOrContent(result)); ok {
			writeFencedBody(b, body, full)
			return
		}
	}

	if pretty, ok := prettyJSON(raw); ok {
		writeFencedBody(b, pretty, full)
		return
	}

	if result == nil {
		writeFencedBody(b, raw, full)
		return
	}
	writeResultBody(b, result.Content, full)
}

// jobResultBody renders a decoded jobResult as a status line followed by its
// de-escaped output, or reports false so the caller falls back. It reports false
// when the body does not decode as a jobResult OR when it carries keys beyond the
// known job result fields: in that case the general JSON pretty-print keeps the
// extra evidence visible rather than the struct silently dropping it.
func jobResultBody(raw string) (string, bool) {
	r, ok := decodeRenderableJobResult(raw)
	if !ok {
		return "", false
	}
	// A delegate_send reply can carry earlier results of its delegate ahead
	// of its own (#3906). Each renders exactly as a reply does, after the
	// reply's status line so the ref survives truncation; any element with
	// evidence this projection doesn't capture sends the whole body to the
	// JSON fallback, as a top-level key would.
	var b strings.Builder
	b.WriteString(jobResultStatus(r, raw))
	for i, element := range r.EarlierResults {
		earlier, ok := decodeRenderableJobResult(string(element))
		if !ok || len(earlier.EarlierResults) != 0 {
			return "", false
		}
		b.WriteString(EarlierResultHeader(i, len(r.EarlierResults)))
		b.WriteString(jobResultStatus(earlier, string(element)))
		b.WriteString(jobResultOutput(earlier))
	}
	if len(r.EarlierResults) != 0 {
		b.WriteString(LatestResultHeader)
	}
	b.WriteString(jobResultOutput(r))
	return b.String(), true
}

// decodeRenderableJobResult decodes a job result body this projection can
// render whole: it reports false when the body isn't a job result or carries
// keys jobResult doesn't capture.
func decodeRenderableJobResult(raw string) (jobResult, bool) {
	r, ok := decodeJobResult(raw)
	if !ok || hasNonJobResultKeys(raw) {
		return jobResult{}, false
	}
	return r, true
}

// jobResultStatus is a job result's status line, with the ref prominent, and
// its metadata line.
func jobResultStatus(r jobResult, raw string) string {
	ref := r.TranscriptRef
	if ref == "" {
		ref = "(none)"
	}
	jobID := r.JobID
	if jobID == "" {
		jobID = r.effectiveJobID()
	}
	if jobID == "" {
		jobID = "(none)"
	}
	// An update a delegate_send reply carries settled nothing and has no
	// status; its metadata line says it is an update.
	status := r.Status
	if status == "" {
		status = "(none)"
	}
	statusParts := []string{
		"job_id=" + jobID,
		"status=" + status,
	}
	if r.Reason != "" {
		statusParts = append(statusParts, "reason="+r.Reason)
	}
	statusParts = append(statusParts, "transcript_ref="+ref)
	if len(r.Tools) > 0 {
		// The capability ceiling is frozen at delegate creation/send time. Keep
		// the ordered enum list visible in the condensed projection rather than
		// merely accepting it as a decoded-but-invisible field.
		statusParts = append(statusParts, "tools=["+strings.Join(r.Tools, ",")+"]")
	}
	var b strings.Builder
	b.WriteString(strings.Join(statusParts, " "))
	b.WriteString("\n")
	if metadata := jobResultMetadata(raw); metadata != "" {
		b.WriteString("metadata: ")
		b.WriteString(metadata)
		b.WriteString("\n")
	}
	return b.String()
}

// jobResultOutput is a job result's output and structured result.
func jobResultOutput(r jobResult) string {
	var b strings.Builder
	if r.Output != "" {
		b.WriteString(r.Output) // already de-escaped (real newlines) by the JSON decoder
		b.WriteString("\n")
	}
	if r.StructuredResult != nil {
		b.WriteString("structured_result:\n")
		if pretty, ok := prettyJSONValue(r.StructuredResult); ok {
			b.WriteString(pretty)
		} else {
			fmt.Fprint(&b, r.StructuredResult)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// jobResultKnownKeys is the set of JSON keys captured by jobResult. A body with
// any key outside this set is rendered via the general JSON
// pretty-print so the extra evidence stays visible.
var jobResultKnownKeys = map[string]bool{
	"delegate_id":              true,
	"started_job_id":           true,
	"current_job_id":           true,
	"latest_job_id":            true,
	"target":                   true,
	"job_id":                   true,
	"type":                     true,
	"status":                   true,
	"reason":                   true,
	"exhaustion_budget":        true,
	"exhaustion_limit":         true,
	"resumable":                true,
	"running_in_background":    true,
	"timed_out":                true,
	"action":                   true,
	"resumed_from_job_id":      true,
	"transcript_ref":           true,
	"output":                   true,
	"truncated":                true,
	"exit_code":                true,
	"structured_result":        true,
	"structured_result_valid":  true,
	"structured_result_reason": true,
	"delivered":                true,
	"message_type":             true,
	"wait_ignored_reason":      true,
	// The stable-delegate identity fields below were introduced by 31fc13ae3
	// ("Route delegate creation through stable resources"), 731a6bf05
	// ("Preserve stable delegate identity in bounded create results"), and
	// 0c182da4f ("fix: preserve stable delegate tool projections") — see
	// delegateCreateResult (agent/session_tools.go) and
	// delegateSendResult (agent/session_tools_jobs.go). Neither struct carries a
	// job_id family member; a "delegate"/"delegate_send" result identifies
	// itself via delegate_id alone (jobResult.effectiveJobID's fallback).
	// TestJobResultKnownKeysCoversLiveDelegateShapes (transcript_render_job_test.go)
	// walks both structs' real marshaled output and fails, naming the key, the
	// next time either struct grows a field this allowlist doesn't know — issue #194.
	"child_session_id":    true, // delegateCreateResult
	"name":                true, // delegateCreateResult (display label)
	"model":               true, // delegateCreateResult
	"sandbox":             true, // delegateCreateResult
	"worktree":            true, // delegateCreateResult, delegateSendResult
	"warnings":            true, // delegateCreateResult, delegateSendResult
	"error":               true, // delegateCreateResult (StartError)
	"task":                true, // delegateSendResult
	"description":         true, // delegateSendResult
	"agent_type":          true, // delegateSendResult
	"requested_model":     true, // delegateSendResult
	"resolved_profile_id": true, // delegateSendResult
	"resolved_model":      true, // delegateSendResult
	"reasoning_effort":    true, // delegateSendResult
	"run_started_at":      true, // delegateSendResult
	"run_ended_at":        true, // delegateSendResult
	"latest_activity_at":  true, // delegateSendResult
	"cumulative_usage":    true, // delegateSendResult
	"tools":               true, // delegateCreateResult, delegateSendResult
	"artifacts_dir":       true, // delegateCreateResult
	"earlier_results":     true, // delegateSendResult, each rendered as a reply is
}

var jobResultMetadataKeys = []string{
	"delegate_id",
	"started_job_id",
	"current_job_id",
	"latest_job_id",
	"target",
	"type",
	"action",
	"resumed_from_job_id",
	"exhaustion_budget",
	"exhaustion_limit",
	"resumable",
	"running_in_background",
	"timed_out",
	"truncated",
	"exit_code",
	"structured_result_valid",
	"structured_result_reason",
	"delivered",
	"message_type",
	"wait_ignored_reason",
	// Stable-delegate identity/diagnostic scalars (see jobResultKnownKeys
	// above). "error" belongs here, not a dedicated status-line segment like
	// reason, because unlike reason it's specific to the create path and would
	// otherwise become a known-but-invisible key — silently dropped evidence
	// the moment it stops triggering the raw-JSON-dump fallback.
	"child_session_id",
	"name",
	"model",
	"error",
	"task",
	"description",
	"agent_type",
	"requested_model",
	"resolved_profile_id",
	"resolved_model",
	"artifacts_dir",
	"reasoning_effort",
	"run_started_at",
	"run_ended_at",
	"latest_activity_at",
}

func jobResultMetadata(raw string) string {
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(raw)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return ""
	}
	var parts []string
	for _, k := range jobResultMetadataKeys {
		v, ok := m[k]
		if !ok {
			continue
		}
		if s := scalarString(v); s != "" {
			parts = append(parts, k+"="+s)
		}
	}
	return strings.Join(parts, " ")
}

// hasNonJobResultKeys reports whether the JSON object in raw carries any
// top-level key the jobResult struct does not capture. A non-object or
// unparseable body reports false (the struct decode already gates those).
func hasNonJobResultKeys(raw string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &m); err != nil {
		return false
	}
	for k := range m {
		if !jobResultKnownKeys[k] {
			return true
		}
	}
	return false
}

func prettyJSONValue(v any) (string, bool) {
	pretty, err := encodeTranscriptJSON(v)
	if err != nil {
		return "", false
	}
	return pretty, true
}

// prettyJSON re-indents a JSON object or array body for readability, returning
// false when the body is not JSON. Only bodies whose first non-space byte is '{'
// or '[' are attempted, so plain text and scalars are left untouched (a bare
// number or quoted string is valid JSON but not worth reformatting).
func prettyJSON(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := decodeSingleJSON(dec, &v); err != nil {
		return "", false
	}
	pretty, err := encodeTranscriptJSON(v)
	if err != nil {
		return "", false
	}
	return pretty, true
}
