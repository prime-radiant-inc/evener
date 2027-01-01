package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/wirenames"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/llm"
)

const (
	codeErrPolicyDenied = "policy_denied"
)

// noteOuterToolResult records one settled outer tool call in the bounded ring.
func (s *Session) noteOuterToolResult(call llm.ToolCallData, originalArgs json.RawMessage, res tool.ExecResult, artifactRef string) {
	if s == nil || call.ID == "" || s.reg == nil || s.reg.Get("run_code") == nil {
		return
	}
	entry, retainOutput, record := codemode.BuildResultEntry(
		call.ID,
		toolcatalog.CanonicalName(call.Name, s.currentToolNameMap()),
		originalArgs,
		call.Arguments,
		res,
		artifactRef,
	)
	if !record {
		return
	}
	if retainOutput != "" {
		ref, err := s.putArtifact(retainOutput)
		if err != nil || ref == "" {
			return
		}
		entry.SetArtifactRef(ref)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	s.outerToolResultHistory.Record(entry)
}

// lastOuterToolResult resolves the newest non-error, non-excluded outer result.
func (s *Session) lastOuterToolResult(toolFilter string) (codemode.ResultEntry, bool) {
	toolFilter = wirenames.Canonical(toolcatalog.CanonicalName(toolFilter, s.currentToolNameMap()))
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outerToolResultHistory.Last(toolFilter, s.resultToolName())
}

// listOuterToolResults returns visible ring entries newest-first plus total visible count.
func (s *Session) listOuterToolResults(limit int) ([]codemode.ResultEntry, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outerToolResultHistory.List(limit)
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
	return transcripttool.ValidArtifactRef(ref) || isCanonicalJobRef(ref)
}

func isCallResultRef(ref string) bool {
	rest, ok := strings.CutPrefix(ref, "call:")
	return ok && strings.TrimSpace(rest) != ""
}

func isSelectorArtifactsRef(ref string) bool {
	return ref == "last" || strings.HasPrefix(ref, "last:") || isCallResultRef(ref)
}

func (s *Session) resolveSelectorForArtifactOp(op, ref string) (*codemode.ResultEntry, string, error) {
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

func (s *Session) resolveOuterToolResultRef(ref string) (codemode.ResultEntry, error) {
	if id, ok := strings.CutPrefix(ref, "call:"); ok {
		id = strings.TrimSpace(id)
		s.mu.Lock()
		entry, found := s.outerToolResultHistory.ByCall(id)
		s.mu.Unlock()
		if !found {
			return codemode.ResultEntry{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: "invalid_request: call:" + id + " is not in this session's tool-result window (it predates resume, was evicted, or never ran)"}
		}
		if entry.Excluded {
			return codemode.ResultEntry{}, &codemode.ArtifactHostError{Code: codeErrPolicyDenied, Message: "policy_denied: that tool result carries private evidence and is not available to artifacts.*"}
		}
		return entry, nil
	}
	filter := ""
	if ref != "last" {
		if rest, isLast := strings.CutPrefix(ref, "last:"); isLast {
			filter = strings.TrimSpace(rest)
		} else {
			return codemode.ResultEntry{}, &codemode.ArtifactHostError{Code: codeErrValidation, Message: `invalid_request: artifact ref must be artifact:<id>, job:<job_id>, call:<tool_call_id>, or "last"/"last:<tool>"`}
		}
	}
	entry, ok := s.lastOuterToolResult(filter)
	if !ok {
		return codemode.ResultEntry{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: fmt.Sprintf("invalid_request: no captured non-error outer tool result matches %q", lastRefLabel(filter))}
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
func (s *Session) openArtifactsReader(deps *transcripttool.Sources, ref string) (artifactsSource, int64, error) {
	if transcripttool.ValidArtifactRef(ref) {
		reader, total, err := transcripttool.OpenArtifact(deps, ref)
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
	source jobview.RetainedTarget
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

func (s *Session) openJobRetainedTarget(deps *transcripttool.Sources, ref string) (string, jobview.RetainedTarget, jobstore.OutputSnapshot, error) {
	if deps == nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: "job transcript unavailable: session state is not readable"}
	}
	jobID, err := transcripttool.ParseJobID(normalizeArtifactsRef(ref))
	if err != nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrValidation, Message: err.Error()}
	}
	if err := deps.FlushJob(jobID); err != nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
	}
	target, err := jobview.LocateRetainedTarget(deps.StateDir, jobID)
	if err != nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
	}
	meta, err := target.ReadMetadata()
	if err != nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &codemode.ArtifactHostError{Code: codeErrToolError, Message: err.Error()}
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

func (s *Session) openJobRetainedReader(deps *transcripttool.Sources, ref string) (io.ReaderAt, int64, error) {
	_, target, meta, err := s.openJobRetainedTarget(deps, ref)
	if err != nil {
		return nil, 0, err
	}
	return &jobRetainedReaderAt{source: target, base: meta.RetainedStart, total: meta.TotalBytes}, meta.TotalBytes - meta.RetainedStart, nil
}
