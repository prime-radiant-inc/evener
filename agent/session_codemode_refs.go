package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/wirenames"
	"primeradiant.com/evener/llm"
)

const (
	codeErrPolicyDenied           = "policy_denied"
	outerToolResultsCap           = 64
	outerToolResultsInlineBytes   = 8 << 20
	outerToolResultEntryInlineCap = 256 << 10
)

// outerToolResult retains one settled outer tool call for artifacts.* access.
// Excluded entries tombstone private evidence/api_log calls without content.
type outerToolResult struct {
	CallID   string
	Tool     string
	IsError  bool
	Excluded bool
	Ref      string
	Output   string
	Bytes    int
}

// noteOuterToolResult records one settled outer tool call in the bounded ring.
func (s *Session) noteOuterToolResult(call llm.ToolCallData, originalArgs json.RawMessage, res tool.ExecResult, artifactRef string) {
	if s == nil || call.ID == "" || s.reg == nil || s.reg.Get("run_code") == nil {
		return
	}
	entry := outerToolResult{
		CallID:  call.ID,
		Tool:    canonicalToolName(call.Name, s.currentToolNameMap()),
		IsError: res.IsError,
		Bytes:   len(res.FullOutput),
	}
	if isAPILogToolCall(entry.Tool, originalArgs) || isAPILogToolCall(entry.Tool, call.Arguments) {
		entry.Excluded = true
	} else {
		raw := shellFamilyRawOutput(entry.Tool, res, res.FullOutput)
		if jobID, totalBytes := shellResultJobInfo(entry.Tool, res); jobID != "" {
			entry.Ref, entry.Bytes = "job:"+jobID, max(entry.Bytes, int(totalBytes))
		} else if artifactRef != "" {
			entry.Ref = artifactRef
		} else if len(raw) <= outerToolResultEntryInlineCap {
			entry.Output = raw
			entry.Bytes = len(raw)
		} else if !entry.IsError {
			ref, err := s.putArtifact(raw)
			if err != nil || ref == "" {
				return
			}
			entry.Ref = ref
			entry.Bytes = len(raw)
		} else {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	s.outerToolResults = append(s.outerToolResults, entry)
	s.outerToolResultsBytes += len(entry.Output)
	for len(s.outerToolResults) > outerToolResultsCap ||
		(s.outerToolResultsBytes > outerToolResultsInlineBytes && len(s.outerToolResults) > 1) {
		s.outerToolResultsBytes -= len(s.outerToolResults[0].Output)
		s.outerToolResults[0] = outerToolResult{}
		s.outerToolResults = s.outerToolResults[1:]
	}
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
		(strings.TrimSpace(probe.Source) == apiLogSource || strings.TrimSpace(probe.AttemptID) != "")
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

// lastOuterToolResult resolves the newest non-error, non-excluded outer result.
func (s *Session) lastOuterToolResult(toolFilter string) (outerToolResult, bool) {
	toolFilter = wirenames.Canonical(canonicalToolName(toolFilter, s.currentToolNameMap()))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range slices.Backward(s.outerToolResults) {
		if e.Excluded || e.IsError || e.Tool == "run_code" || e.Tool == s.resultToolName() {
			continue
		}
		if toolFilter != "" && e.Tool != toolFilter {
			continue
		}
		return e, true
	}
	return outerToolResult{}, false
}

// listOuterToolResults returns visible ring entries newest-first plus total visible count.
func (s *Session) listOuterToolResults(limit int) ([]outerToolResult, int) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, outerToolResultsCap)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []outerToolResult
	visible := 0
	for _, e := range slices.Backward(s.outerToolResults) {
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

func outerToolResultListValue(e outerToolResult) map[string]any {
	out := map[string]any{"ref": "call:" + e.CallID, "tool": e.Tool, "bytes": e.Bytes, "isError": e.IsError}
	if e.Ref != "" {
		out["handle"] = e.Ref
	}
	return out
}

func outerToolResultLastValue(e outerToolResult) map[string]any {
	out := map[string]any{"ref": "call:" + e.CallID, "tool": e.Tool, "callId": e.CallID, "bytes": e.Bytes, "truncated": false}
	if e.Ref != "" {
		out["handle"] = e.Ref
	} else {
		encoding, data := encodeRawOutputBytes([]byte(e.Output))
		out["data"] = data
		if encoding == "base64" {
			out["encoding"] = encoding
		}
	}
	return out
}

func lastRefLabel(filter string) string {
	if filter == "" {
		return "last"
	}
	return "last:" + filter
}

func normalizeArtifactsRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "job_") {
		return "job:" + ref
	}
	return ref
}

func isCanonicalJobRef(ref string) bool {
	rest, ok := strings.CutPrefix(ref, "job:")
	return ok && strings.TrimSpace(rest) != ""
}

func isConcreteArtifactsRef(ref string) bool {
	return validArtifactTranscriptRef(ref) || isCanonicalJobRef(ref)
}

func isCallResultRef(ref string) bool {
	rest, ok := strings.CutPrefix(ref, "call:")
	return ok && strings.TrimSpace(rest) != ""
}

func isSelectorArtifactsRef(ref string) bool {
	return ref == "last" || strings.HasPrefix(ref, "last:") || isCallResultRef(ref)
}

func (s *Session) resolveSelectorForArtifactOp(op, ref string) (*outerToolResult, string, error) {
	switch {
	case op == "last":
		entry, ok := s.lastOuterToolResult(ref)
		if !ok {
			return nil, "", &codemode.ArtifactHostError{
				Code:    codeErrToolError,
				Message: fmt.Sprintf("invalid_request: no captured non-error outer tool result matches %q", lastRefLabel(ref)),
			}
		}
		return &entry, normalizeArtifactsRef(entry.Ref), nil
	case op != "list" && isSelectorArtifactsRef(ref):
		entry, err := s.resolveOuterToolResultRef(ref)
		if err != nil {
			return nil, "", err
		}
		return &entry, normalizeArtifactsRef(entry.Ref), nil
	}
	return nil, "", nil
}

func (s *Session) resolveOuterToolResultRef(ref string) (outerToolResult, error) {
	if id, ok := strings.CutPrefix(ref, "call:"); ok {
		id = strings.TrimSpace(id)
		s.mu.Lock()
		for _, e := range slices.Backward(s.outerToolResults) {
			if e.CallID == id {
				s.mu.Unlock()
				if e.Excluded {
					return outerToolResult{}, &codemode.ArtifactHostError{Code: codeErrPolicyDenied, Message: "policy_denied: that tool result carries private evidence and is not available to artifacts.*"}
				}
				return e, nil
			}
		}
		s.mu.Unlock()
		return outerToolResult{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: "invalid_request: call:" + id + " is not in this session's tool-result window (it predates resume, was evicted, or never ran)"}
	}
	filter := ""
	if ref != "last" {
		if rest, isLast := strings.CutPrefix(ref, "last:"); isLast {
			filter = strings.TrimSpace(rest)
		} else {
			return outerToolResult{}, &codemode.ArtifactHostError{Code: codeErrValidation, Message: `invalid_request: artifact ref must be artifact:<id>, job:<job_id>, call:<tool_call_id>, or "last"/"last:<tool>"`}
		}
	}
	entry, ok := s.lastOuterToolResult(filter)
	if !ok {
		return outerToolResult{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: fmt.Sprintf("invalid_request: no captured non-error outer tool result matches %q", lastRefLabel(filter))}
	}
	return entry, nil
}

type artifactsSource interface {
	io.ReaderAt
	io.Closer
}

type closeWrapReaderAt struct{ io.ReaderAt }

func (closeWrapReaderAt) Close() error { return nil }

// openArtifactsReader opens a concrete artifact:<id> or job:<job_id> ref to a bounded reader plus total size.
func (s *Session) openArtifactsReader(deps *toolDeps, ref string) (artifactsSource, int64, error) {
	if validArtifactTranscriptRef(ref) {
		reader, total, err := openArtifactTranscript(deps, ref)
		if err != nil {
			return nil, 0, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
		}
		return reader, total, nil
	}
	if norm := normalizeArtifactsRef(ref); isCanonicalJobRef(norm) {
		rAt, window, err := s.openJobRetainedReader(deps, norm)
		if err != nil {
			return nil, 0, err
		}
		return closeWrapReaderAt{rAt}, window, nil
	}
	return nil, 0, &codemode.ArtifactHostError{Code: codeErrValidation, Message: `invalid_request: artifact ref must be a concrete artifact:<id> or job:<job_id>`}
}

// jobRetainedReaderAt adapts a job's retained output window to io.ReaderAt anchored at retainedStart.
type jobRetainedReaderAt struct {
	source localJobSearchSource
	base   int64
	total  int64
}

func (r *jobRetainedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("jobRetainedReaderAt.ReadAt: negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	rem := r.total - r.base - off
	if rem <= 0 {
		return 0, io.EOF
	}
	want := int(min(int64(len(p)), rem))
	snap, err := r.source.ReadWindow(r.base+off, want)
	if err != nil {
		return 0, err
	}
	n := copy(p[:want], snap.Content)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (s *Session) openJobRetainedTarget(deps *toolDeps, ref string) (string, localJobRetainedTarget, jobstore.OutputSnapshot, error) {
	if deps == nil {
		return "", localJobRetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: "job transcript unavailable: session state is not readable"}
	}
	jobID, err := parseJobTranscriptID(normalizeArtifactsRef(ref))
	if err != nil {
		return "", localJobRetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrValidation, Message: err.Error()}
	}
	if err := flushLiveJobOutput(deps, jobID); err != nil {
		return "", localJobRetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
	}
	target, err := locateLocalJobRetainedTarget(deps.stateDir, jobID)
	if err != nil {
		return "", localJobRetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
	}
	meta, err := readLocalJobRetainedMetadata(target)
	if err != nil {
		return "", localJobRetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
	}
	return jobID, target, meta, nil
}

func resolveJobLifetimeOffset(jobID string, meta jobstore.OutputSnapshot, req codemode.BridgeArtifactRequest) (int64, error) {
	if !req.OffsetSet && req.OffsetBytes == 0 {
		return meta.RetainedStart, nil
	}
	offset := req.OffsetBytes
	if offset < 0 {
		return 0, &codemode.ArtifactHostError{
			Code:    codeErrValidation,
			Message: fmt.Sprintf("invalid_request: offsetBytes %d is out of range; valid byte interval is [%d,%d]", offset, meta.RetainedStart, meta.TotalBytes),
		}
	}
	if offset < meta.RetainedStart {
		return 0, &codemode.ArtifactHostError{
			Code:    codeErrToolError,
			Message: fmt.Sprintf("output_unavailable: job %q offset %d is no longer retained; first available offset is %d", jobID, offset, meta.RetainedStart),
		}
	}
	if offset > meta.TotalBytes {
		return 0, &codemode.ArtifactHostError{
			Code:    codeErrValidation,
			Message: fmt.Sprintf("invalid_request: offsetBytes %d is beyond EOF %d; valid byte interval is [%d,%d]", offset, meta.TotalBytes, meta.RetainedStart, meta.TotalBytes),
		}
	}
	return offset, nil
}

func (s *Session) openJobRetainedReader(deps *toolDeps, ref string) (io.ReaderAt, int64, error) {
	_, target, meta, err := s.openJobRetainedTarget(deps, ref)
	if err != nil {
		return nil, 0, err
	}
	return &jobRetainedReaderAt{source: localJobSearchSource{target: target}, base: meta.RetainedStart, total: meta.TotalBytes}, meta.TotalBytes - meta.RetainedStart, nil
}
