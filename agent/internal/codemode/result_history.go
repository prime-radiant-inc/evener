package codemode

import (
	"encoding/json"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

const (
	// ResultHistoryEntryCap is the maximum number of settled outer tool calls
	// retained for artifacts.* access.
	ResultHistoryEntryCap = 64
	// ResultHistoryInlineBytes caps the inline output bytes held by the
	// history; recording evicts oldest entries until both bounds hold.
	ResultHistoryInlineBytes = 8 << 20
	// ResultEntryInlineCap is the largest output a single captured call keeps
	// inline; larger successful outputs are offloaded as artifact handles.
	ResultEntryInlineCap = 256 << 10
)

// ResultEntry retains one settled outer tool call for artifacts.* access.
// Excluded entries tombstone private evidence and API-log calls: they keep the
// call identity for policy decisions but never retain output or a handle.
type ResultEntry struct {
	CallID   string
	Tool     string
	IsError  bool
	Excluded bool
	Ref      string
	Output   string
	Bytes    int
}

// BuildResultEntry constructs the history record for one settled outer tool
// call. canonicalTool is the call's canonical tool name; originalArgs and
// call.Arguments are both checked for private API-log reads. When a successful
// call has no handle and its raw output exceeds ResultEntryInlineCap,
// retainOutput holds the raw output the caller must store as an artifact and
// attach with SetArtifactRef. record is false when the call must not enter the
// history.
func BuildResultEntry(call llm.ToolCallData, canonicalTool string, originalArgs json.RawMessage, res tool.ExecResult, artifactRef string) (entry ResultEntry, retainOutput string, record bool) {
	entry = ResultEntry{
		CallID:  call.ID,
		Tool:    canonicalTool,
		IsError: res.IsError,
		Bytes:   len(res.FullOutput),
	}
	if isAPILogToolCall(canonicalTool, originalArgs) || isAPILogToolCall(canonicalTool, call.Arguments) {
		entry.Excluded = true
		return entry, "", true
	}
	raw := shellFamilyRawOutput(canonicalTool, res, res.FullOutput)
	if jobID, totalBytes := shellResultJobInfo(canonicalTool, res); jobID != "" {
		entry.Ref, entry.Bytes = "job:"+jobID, max(entry.Bytes, int(totalBytes))
		return entry, "", true
	}
	if artifactRef != "" {
		entry.Ref = artifactRef
		return entry, "", true
	}
	if len(raw) <= ResultEntryInlineCap {
		entry.Output = raw
		entry.Bytes = len(raw)
		return entry, "", true
	}
	if entry.IsError {
		return ResultEntry{}, "", false
	}
	entry.Bytes = len(raw)
	return entry, raw, true
}

// SetArtifactRef attaches the stored artifact handle for raw output that
// BuildResultEntry returned for retention.
func (e *ResultEntry) SetArtifactRef(ref string) {
	e.Ref = ref
}

// callRef returns the selector that names this entry's outer call.
func (e ResultEntry) callRef() string {
	return "call:" + e.CallID
}

// ListValue projects the entry into the item artifacts.list exposes to
// code-mode cells.
func (e ResultEntry) ListValue() map[string]any {
	out := map[string]any{"ref": e.callRef(), "tool": e.Tool, "bytes": e.Bytes, "isError": e.IsError}
	if e.Ref != "" {
		out["handle"] = e.Ref
	}
	return out
}

// LastValue projects the entry into the result artifacts.last exposes to
// code-mode cells.
func (e ResultEntry) LastValue() map[string]any {
	out := map[string]any{"ref": e.callRef(), "tool": e.Tool, "callId": e.CallID, "bytes": e.Bytes, "truncated": false}
	if e.Ref != "" {
		out["handle"] = e.Ref
	} else {
		encoding, data := jobview.EncodeRawOutputBytes([]byte(e.Output))
		out["data"] = data
		if encoding == "base64" {
			out["encoding"] = encoding
		}
	}
	return out
}

func isAPILogToolCall(canonicalTool string, rawArgs json.RawMessage) bool {
	if (canonicalTool != "read_transcript" && canonicalTool != "read_session_transcript") || len(rawArgs) == 0 {
		return false
	}
	var probe struct {
		Source    string `json:"source"`
		AttemptID string `json:"attempt_id"`
	}
	return json.Unmarshal(rawArgs, &probe) == nil &&
		(strings.TrimSpace(probe.Source) == conversation.APILogSource || strings.TrimSpace(probe.AttemptID) != "")
}

func shellResultJobInfo(canonicalTool string, res tool.ExecResult) (string, int64) {
	if canonicalTool != "shell" {
		return "", 0
	}
	var probe struct {
		JobID      string `json:"job_id"`
		TotalBytes int64  `json:"total_bytes"`
	}
	_ = json.Unmarshal(res.ToolState, &probe)
	return probe.JobID, probe.TotalBytes
}

// shellFamilyRawOutput extracts raw command output from shell StructuredValue
// (preserving raw non-UTF-8 bytes) before falling back to ToolState JSON.
func shellFamilyRawOutput(toolName string, res tool.ExecResult, fallback string) string {
	if toolName != "shell" && toolName != "run_shell_command" && toolName != "exec_command" && toolName != "exec" {
		return fallback
	}
	if m, ok := res.StructuredValue.(map[string]any); ok {
		if raw, ok := m["output"].(string); ok {
			return raw
		}
	}
	var probe struct {
		Output *string `json:"output"`
	}
	if json.Unmarshal(res.ToolState, &probe) != nil || probe.Output == nil {
		return fallback
	}
	return *probe.Output
}

// ResultHistory is the bounded newest-last window of settled outer tool calls
// visible to artifacts.*. It owns eviction, by-call, last and list selection.
// It takes no locks; callers hold their session lock around every call. The
// zero value is ready to use.
type ResultHistory struct {
	entries     []ResultEntry
	inlineBytes int
}

// Record appends entry as the newest result, evicting the oldest entries until
// the count and inline-byte bounds hold. An excluded entry always discards its
// payload and handle.
func (h *ResultHistory) Record(entry ResultEntry) {
	if entry.Excluded {
		entry.Output = ""
		entry.Ref = ""
	}
	h.entries = append(h.entries, entry)
	h.inlineBytes += len(entry.Output)
	for len(h.entries) > ResultHistoryEntryCap ||
		(h.inlineBytes > ResultHistoryInlineBytes && len(h.entries) > 1) {
		h.inlineBytes -= len(h.entries[0].Output)
		h.entries[0] = ResultEntry{}
		h.entries = h.entries[1:]
	}
}

// ByCall returns the captured entry with the exact call ID. An excluded call
// is found as a tombstone so callers can deny access to it.
func (h *ResultHistory) ByCall(id string) (ResultEntry, bool) {
	for _, e := range slices.Backward(h.entries) {
		if e.CallID == id {
			return e, true
		}
	}
	return ResultEntry{}, false
}

// Last returns the newest visible successful entry for toolFilter, skipping
// excluded entries, errors, run_code and resultTool. An empty toolFilter
// matches any tool.
func (h *ResultHistory) Last(toolFilter, resultTool string) (ResultEntry, bool) {
	for _, e := range slices.Backward(h.entries) {
		if e.Excluded || e.IsError || e.Tool == "run_code" || e.Tool == resultTool {
			continue
		}
		if toolFilter != "" && e.Tool != toolFilter {
			continue
		}
		return e, true
	}
	return ResultEntry{}, false
}

// List returns visible entries newest-first up to limit, defaulting to 20 when
// limit is not positive, plus the total visible count. Excluded entries are
// never listed.
func (h *ResultHistory) List(limit int) ([]ResultEntry, int) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, ResultHistoryEntryCap)
	var out []ResultEntry
	visible := 0
	for _, e := range slices.Backward(h.entries) {
		if e.Excluded {
			continue
		}
		visible++
		if len(out) < limit {
			out = append(out, e)
		}
	}
	return out, visible
}

// Clear drops every entry and its inline-byte accounting.
func (h *ResultHistory) Clear() {
	*h = ResultHistory{}
}
