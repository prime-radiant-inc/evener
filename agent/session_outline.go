package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// readOutlineEnvelope is the wire shape returned for an outline read.
// turns_total is the authoritative entry count (the same number range accepts).
// truncated/elided_turns report the budget elision honestly.
// This is a flat envelope (no nested meta) per spec §"format: outline".
type readOutlineEnvelope struct {
	TranscriptRef string `json:"transcript_ref,omitempty"`
	Format        string `json:"format"`
	TurnsTotal    int    `json:"turns_total"`
	Content       string `json:"content"`
	Truncated     bool   `json:"truncated"`
	ElidedTurns   int    `json:"elided_turns"`
	Hint          string `json:"hint"`
}

// outlineHint is the single top-level next-call hint on an outline response.
// Turn numbers shown in the outline are the same numbers range and expand_turn
// accept — no translation step.
const outlineHint = "turn numbers here are what range and expand_turn accept: range=\"7-20\" or range=\"last:40\" to zoom in; expand_turn=N (markdown only) to expand a single turn's results"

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

// renderOutline builds the per-session outline content and its honest elision
// counts. start and end are inclusive bounds over the entry-list index
// (entries[i] → absolute turn number i), matching the numbers range accepts.
// Pass start=0, end=len(entries)-1 for the whole session.
//
// The result index is built over ALL entries so call→result pairing works for
// lifecycle brackets even when the result turn is outside [start, end].
// TOOL_RESULTS turns fold under their owning ASSISTANT turn, and private
// attention-resolution markers have no standalone line, exactly as the markdown
// renderer does. The result is bounded by convBudgetChars:
// when the filtered lines exceed it, head + tail are kept and the middle is dropped
// with an honest "… N turns elided …" marker, so the output is never an unbounded wall.
func renderOutline(entries []transcript.Entry, start, end int) (content string, truncated bool, elidedTurns int) {
	idx := buildResultIndex(entries, 0)

	var lines []string
	for i := range entries {
		if i < start || i > end {
			continue // outside requested range
		}
		line, ok := outlineLine(entries, i, &idx)
		if !ok {
			continue // TOOL_RESULTS folds under its owning assistant turn
		}
		lines = append(lines, line)
	}

	return boundOutline(lines)
}

// outlineLine builds the single outline line for entries[seq], or reports false
// when the entry gets no standalone line. The line is dot-separated:
//
//	<seq> · <Role> · <tool names in call order> · <purpose/first-line> · <status> · <result size> [truncated]
//
// Empty segments are dropped, so a plain user turn is just "<seq> · User · <text>".
func outlineLine(entries []transcript.Entry, seq int, idx *resultIndex) (string, bool) {
	t := entries[seq].Turn
	if t.Kind == schema.TurnToolResults || !t.Kind.PublicTranscript() {
		return "", false
	}

	role := outlineRoleLabel(t.Kind)
	segs := []string{strconv.Itoa(seq), role}

	if t.Kind == schema.TurnAssistant {
		segs = append(segs, assistantOutlineSegments(t, idx)...)
		return strings.Join(lineSegments(segs), " · "), true
	}

	// Non-assistant turns: just the first line of their text, if any.
	if text := firstLineClamp(turnPlainText(t), 100); text != "" {
		segs = append(segs, text)
	}
	return strings.Join(lineSegments(segs), " · "), true
}

// assistantOutlineSegments builds the assistant-specific trailing segments of an
// outline line: tool names (in call order), a short purpose/first-line, the
// aggregated tool status, and the result-size note. When the turn contains one
// or more job lifecycle calls, each lifecycle call's status/child=<ref> is
// surfaced as a compact bracket segment instead of a result-size note, so the
// parent to child audit pivot works even when multiple jobs are returned in one
// round.
func assistantOutlineSegments(t schema.Turn, idx *resultIndex) []string {
	calls := toolCallsInOrder(t)

	if len(calls) == 0 {
		// Pure text/thinking assistant turn (e.g. the result tool, or reasoning).
		if text := firstLineClamp(turnPlainText(t), 100); text != "" {
			return []string{text}
		}
		return nil
	}

	names := make([]string, len(calls))
	for i, c := range calls {
		names[i] = c.Name
	}
	segs := []string{strings.Join(names, ", ")}

	// Job lifecycle turn: surface one audit-pivot bracket per lifecycle call.
	// This handles both the single-call case and the parallel case.
	if brackets := jobLifecycleBrackets(calls, idx); len(brackets) > 0 {
		segs = append(segs, brackets...)
		return segs
	}

	if purpose := firstLineClamp(turnPlainText(t), 80); purpose != "" {
		segs = append(segs, purpose)
	}
	segs = append(segs, callStatus(calls, idx), resultSizeNote(calls, idx))
	return segs
}

// toolCallsInOrder returns the tool calls of an assistant turn in recorded
// (call) order.
func toolCallsInOrder(t schema.Turn) []*llm.ToolCallData {
	var calls []*llm.ToolCallData
	for i := range t.Message.Content {
		p := &t.Message.Content[i]
		if p.Kind == llm.ContentToolCall && p.ToolCall != nil {
			calls = append(calls, p.ToolCall)
		}
	}
	return calls
}

// jobLifecycleBrackets returns one compact bracket string per job lifecycle call
// in calls (in call order), each of the form
// "delegate[status=completed child=local:X]". It returns nil when no call in the
// turn is a lifecycle tool, so the caller can fall back to ordinary result-size
// rendering.
func jobLifecycleBrackets(calls []*llm.ToolCallData, idx *resultIndex) []string {
	var brackets []string
	for _, c := range calls {
		if !jobLifecycleTools[c.Name] {
			continue
		}
		paired, ok := idx.byCallID[c.ID]
		if !ok {
			continue
		}
		info, ok := extractJobResult(toolResultStateOrContent(paired.result))
		if !ok {
			continue
		}
		child := info.transcriptRef
		if child == "" {
			child = "(none)"
		}
		brackets = append(brackets, fmt.Sprintf("%s[status=%s child=%s]", c.Name, info.status, child))
	}
	return brackets
}

// callStatus aggregates the status of a turn's tool calls into one label: "error"
// if any paired result is an error, "ok" if all calls have non-error results, and
// "pending" if any call has no result yet.
func callStatus(calls []*llm.ToolCallData, idx *resultIndex) string {
	anyPending := false
	for _, c := range calls {
		paired, ok := idx.byCallID[c.ID]
		if !ok {
			anyPending = true
			continue
		}
		if paired.result.IsError {
			return "error"
		}
	}
	if anyPending {
		return "pending"
	}
	return "ok"
}

// resultSizeNote summarizes the size of a turn's tool results as "<N> lines"
// (summed non-empty result lines across the round), with a trailing "[truncated]"
// when any result would be head+tail truncated or width-clamped by the markdown
// renderer (more than resultBodyWholeMax non-empty lines, or any line wider than
// resultLineMaxRunes). Returns "" when no results are paired yet.
func resultSizeNote(calls []*llm.ToolCallData, idx *resultIndex) string {
	total := 0
	anyTruncated := false
	anyResult := false
	for _, c := range calls {
		paired, ok := idx.byCallID[c.ID]
		if !ok {
			continue
		}
		anyResult = true
		content := fmt.Sprint(paired.result.Content)
		n := len(nonEmptyLines(content))
		total += n
		if n > resultBodyWholeMax || anyLineWiderThan(content, resultLineMaxRunes) {
			anyTruncated = true
		}
	}
	if !anyResult {
		return ""
	}
	note := fmt.Sprintf("%d lines", total)
	if anyTruncated {
		note += " [truncated]"
	}
	return note
}

// anyLineWiderThan reports whether any non-empty line of s exceeds limit runes.
func anyLineWiderThan(s string, limit int) bool {
	for _, line := range nonEmptyLines(s) {
		if len([]rune(line)) > limit {
			return true
		}
	}
	return false
}

// outlineRoleLabel maps a turn kind to its capitalized outline role label. The
// conversational roles match the markdown renderer's headings
// (User/Assistant/Steering/…); harness context kinds derive their CamelCase
// label from the kind token (Environment, NotesContext, MemoryContext) rather
// than the renderer's prose heading.
func outlineRoleLabel(kind schema.TurnKind) string {
	if kind.HarnessContext() {
		return camelCaseKindLabel(kind)
	}
	switch kind {
	case schema.TurnUserInput:
		return "User"
	case schema.TurnAssistant:
		return "Assistant"
	case schema.TurnSteering:
		return "Steering"
	case schema.TurnSummary:
		return "Summary"
	case schema.TurnCheckpoint:
		return "Checkpoint"
	case schema.TurnSystem:
		return "System"
	case schema.TurnToolResults, schema.TurnTool:
		return "ToolResults"
	default:
		return string(kind)
	}
}

// camelCaseKindLabel renders a harness context kind token as its CamelCase
// outline label: ENVIRONMENT → Environment, NOTES_CONTEXT → NotesContext.
// Lowercasing each part first keeps the label stable for an upper-case token,
// and a future harness context kind gains a label without a per-kind display
// case here.
func camelCaseKindLabel(kind schema.TurnKind) string {
	parts := strings.Split(strings.ToLower(string(kind)), "_")
	for i, part := range parts {
		if part == "" {
			continue
		}
		r, size := utf8.DecodeRuneInString(part)
		parts[i] = string(unicode.ToUpper(r)) + part[size:]
	}
	return strings.Join(parts, "")
}

// turnPlainText returns the concatenated text content of a turn (assistant/user
// text and thinking), used for the short purpose/first-line outline segment.
func turnPlainText(t schema.Turn) string {
	var parts []string
	for i := range t.Message.Content {
		p := &t.Message.Content[i]
		switch p.Kind {
		case llm.ContentText:
			if p.Text != "" {
				parts = append(parts, p.Text)
			}
		case llm.ContentThinking:
			if p.Thinking != nil && p.Thinking.Text != "" {
				parts = append(parts, p.Thinking.Text)
			}
		}
	}
	return strings.Join(parts, " ")
}

// lineSegments returns segs flattened to one line each, preserving order and
// dropping the empty ones. A segment can carry provider- or model-chosen text
// (a tool name, a job's status or child ref), and the outline is one line per
// turn, so a line break in a segment becomes a space rather than a forged
// line.
func lineSegments(segs []string) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		if s = runetrim.OneLine(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// outlineMarkerReserve is the width reserved for the elision marker, whose exact
// elided count is known only after the head and tail are chosen.
const outlineMarkerReserve = 80

// boundOutline joins outline lines into a single text block bounded by
// convBudgetChars. When the joined lines fit, it returns them whole. Otherwise it
// keeps a head and a tail of lines and drops the middle, splicing an honest
// "… N turns elided — read a range to see them …" marker where the drop occurred,
// and returns truncated=true with the dropped-line count. The kept head/tail are
// sized so the final content (including the marker) stays within the budget.
func boundOutline(lines []string) (content string, truncated bool, elidedTurns int) {
	full := strings.Join(lines, "\n")
	if len([]rune(full)) <= convBudgetChars {
		return full, false, 0
	}

	// Budget the kept lines: grow head and tail alternately until adding the next
	// line would push the rendered block (head + marker + tail) over the budget.
	n := len(lines)
	head, tail := 0, 0
	used := 0
	// Reserve room for the marker; its exact elided count is known only at the end,
	// so reserve a generous fixed width that bounds the marker length.
	budget := convBudgetChars - outlineMarkerReserve

	for head+tail < n {
		// Prefer growing the head, then the tail, alternately, so both ends survive.
		if head <= tail && head < n-tail {
			cost := len([]rune(lines[head])) + 1 // +1 for newline
			if used+cost > budget {
				break
			}
			used += cost
			head++
		}
		if tail < n-head {
			cost := len([]rune(lines[n-1-tail])) + 1
			if used+cost > budget {
				break
			}
			used += cost
			tail++
		}
	}

	elided := n - head - tail
	if elided <= 0 {
		// Everything fit after all (only possible if markerReserve over-reserved);
		// return the whole block.
		return full, false, 0
	}

	var b strings.Builder
	for i := 0; i < head; i++ {
		b.WriteString(lines[i])
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "… %d turns elided — read a range to see them …\n", elided)
	for i := n - tail; i < n; i++ {
		b.WriteString(lines[i])
		if i < n-1 {
			b.WriteByte('\n')
		}
	}
	return b.String(), true, elided
}
