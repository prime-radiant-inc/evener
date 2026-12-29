package transcriptview

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/llm"
)

// renderJobTranscript renders one job:<job_id> read. A delegate's retained
// output is its final report, it has no command, and it may carry a
// structured_result, so it gets its own heading; everything else is a shell
// job's process log.
func renderJobTranscript(rec *jobstore.JobRecord, output string, total, dropped int64) string {
	if rec != nil && string(rec.Type) == "delegate" {
		return renderDelegateJobTranscript(rec, output, total, dropped)
	}
	return renderShellJobTranscript(rec, output, total, dropped)
}

// renderDelegateJobTranscript renders a delegate job's report. The
// structured_result is appended as JSON with its validity flag, so one read
// carries both the report text and the machine-readable result together with
// whether it parsed. It deliberately omits the delegate's transcript_ref: this
// view reports one job's evidence, not the child's separate conversation.
func renderDelegateJobTranscript(rec *jobstore.JobRecord, output string, total, dropped int64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Delegate Job %s\n\n", rec.JobID)
	if rec.Status != "" {
		fmt.Fprintf(&b, "- status: %s\n", rec.Status)
	}
	if rec.Reason != "" {
		fmt.Fprintf(&b, "- reason: %s\n", rec.Reason)
	}
	if task := strings.TrimSpace(rec.Task); task != "" {
		fmt.Fprintf(&b, "- task: %s\n", strings.ReplaceAll(task, "\n", " "))
	}
	fmt.Fprintf(&b, "- total_bytes: %d\n", total)
	if dropped > 0 {
		fmt.Fprintf(&b, "- dropped_bytes: %d\n", dropped)
	}
	b.WriteString("\n```text\n")
	b.WriteString(output)
	if output != "" && !strings.HasSuffix(output, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("```\n")
	if rec.StructuredResult != nil {
		if encoded, err := json.Marshal(rec.StructuredResult); err == nil {
			valid := rec.StructuredResultValid != nil && *rec.StructuredResultValid
			fmt.Fprintf(&b, "\nstructured_result (valid=%v): %s\n", valid, encoded)
		}
	}
	if reason := strings.TrimSpace(rec.StructuredResultReason); reason != "" {
		fmt.Fprintf(&b, "structured_result_reason: %s\n", reason)
	}
	return b.String()
}

// JobMarkdownEnvelope renders and bounds one job transcript read.
func JobMarkdownEnvelope(ref string, rec *jobstore.JobRecord, output string, total, dropped int64, snapshotTruncated bool) (MarkdownEnvelope, error) {
	envelope := MarkdownEnvelope{
		TranscriptRef: ref,
		Format:        FormatMarkdown,
		ContentType:   "text/markdown",
		Content:       renderJobTranscript(rec, output, total, dropped),
		Meta: MarkdownMeta{
			TurnsTotal:    1,
			Range:         "shell-log",
			TurnsRendered: 1,
			Truncated:     snapshotTruncated || dropped > 0 || total > int64(len([]byte(output))),
		},
	}
	return boundReadMarkdownEnvelopeWithHint(envelope, jobTranscriptTruncationNotice)
}

func renderShellJobTranscript(rec *jobstore.JobRecord, output string, total, dropped int64) string {
	var b strings.Builder
	jobID := ""
	status := ""
	reason := ""
	command := ""
	if rec != nil {
		jobID = rec.JobID
		status = string(rec.Status)
		reason = rec.Reason
		command = rec.Command
	}
	fmt.Fprintf(&b, "# Shell Job %s\n\n", jobID)
	if status != "" {
		fmt.Fprintf(&b, "- status: %s\n", status)
	}
	if reason != "" {
		fmt.Fprintf(&b, "- reason: %s\n", reason)
	}
	if command != "" {
		fmt.Fprintf(&b, "- command: `%s`\n", strings.ReplaceAll(command, "`", "\\`"))
	}
	fmt.Fprintf(&b, "- total_bytes: %d\n", total)
	if dropped > 0 {
		fmt.Fprintf(&b, "- dropped_bytes: %d\n", dropped)
	}
	b.WriteString("\n```text\n")
	b.WriteString(output)
	if output != "" && !strings.HasSuffix(output, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("```\n")
	return b.String()
}

// jobRefInfo is the audit-pivot extract of a job lifecycle tool result: the job
// status and its transcript_ref, so the parent can pivot to the child without
// reading the full result body. Extracted by extractJobResult; transcript
// rendering uses decodeJobResult directly for full result-body access.
type jobRefInfo struct {
	jobID         string
	status        string
	transcriptRef string
}

// jobResult is the common transcript-ref-bearing result shape returned by
// delegate, delegate_send, and legacy job_send_message results.
type jobResult struct {
	DelegateID            string   `json:"delegate_id"`
	StartedJobID          string   `json:"started_job_id"`
	CurrentJobID          string   `json:"current_job_id"`
	LatestJobID           string   `json:"latest_job_id"`
	JobID                 string   `json:"job_id"`
	Type                  string   `json:"type"`
	Status                string   `json:"status"`
	Reason                string   `json:"reason"`
	RunningInBackground   bool     `json:"running_in_background"`
	TimedOut              bool     `json:"timed_out"`
	Action                string   `json:"action"`
	ResumedFromJobID      string   `json:"resumed_from_job_id"`
	TranscriptRef         string   `json:"transcript_ref"`
	Output                string   `json:"output"`
	Truncated             bool     `json:"truncated"`
	Tools                 []string `json:"tools"`
	StructuredResult      any      `json:"structured_result"`
	StructuredResultValid *bool    `json:"structured_result_valid"`
	// EarlierResults are earlier results a delegate_send wait carried ahead
	// of its own (#3906), each a job result body of its own.
	EarlierResults []json.RawMessage `json:"earlier_results"`
}

func (r jobResult) effectiveJobID() string {
	// DelegateID is the fallback, checked last: the stable-delegate result shape
	// (agent/session_tools.go's delegateCreateResult, agent/session_tools_jobs.go's
	// delegateSendResult) carries no job_id family member at all, so without this
	// fallback a delegate/delegate_send result always has an empty job identity
	// (issue #194).
	for _, id := range []string{r.JobID, r.CurrentJobID, r.StartedJobID, r.LatestJobID, r.DelegateID} {
		if id != "" {
			return id
		}
	}
	return ""
}

// jobLifecycleTools are the tool names whose results carry jobResult bodies
// with transcript refs. Their outline lines are special-cased to surface the
// child ref.
var jobLifecycleTools = map[string]bool{
	"delegate":         true,
	"delegate_send":    true,
	"job_send_message": true,
}

// decodeJobResult is the single decode path for a job lifecycle tool result
// body. It reports false when the body is empty, does not parse as JSON, or is a
// runtime send result without a concrete job/transcript_ref, so callers can fall
// back to ordinary rendering. The outline (extractJobResult) projects this to
// its status/ref subset; the markdown renderer uses the full struct (output).
func decodeJobResult(body string) (jobResult, bool) {
	body = strings.TrimSpace(body)
	if body == "" {
		return jobResult{}, false
	}
	var r jobResult
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	if err := decodeSingleJSON(dec, &r); err != nil {
		return jobResult{}, false
	}
	if r.effectiveJobID() == "" && r.TranscriptRef == "" {
		return jobResult{}, false
	}
	return r, true
}

func decodeSingleJSON(dec *json.Decoder, v any) error {
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

// extractJobResult parses a job lifecycle tool result body and returns its
// job_id/status/transcript_ref subset for the outline line. It reports false
// when the body does not decode as a jobResult, so callers fall back to the
// ordinary result-size rendering.
func extractJobResult(body string) (jobRefInfo, bool) {
	r, ok := decodeJobResult(body)
	if !ok {
		return jobRefInfo{}, false
	}
	return jobRefInfo{
		jobID:         r.effectiveJobID(),
		status:        r.Status,
		transcriptRef: r.TranscriptRef,
	}, true
}

func toolResultStateOrContent(result *llm.ToolResultData) string {
	if result == nil {
		return ""
	}
	if len(result.ToolState) > 0 {
		return string(result.ToolState)
	}
	return fmt.Sprint(result.Content)
}
