package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// transcriptToolMaxChars is the explicit registry output limit applied to every
// transcript tool. The render/outline layer is the single source of truncation; this
// ceiling only stops the registry from re-truncating a render-bounded envelope into
// invalid JSON. It is a backstop, not a participant.
const transcriptToolMaxChars = 600_000

// retainedOutputMatchMaxChars leaves ample room for the bounded 64 KiB match
// payload even when JSON escaping expands every pattern character. The final
// envelope check below remains the authoritative backstop for the complete
// serialized response.
const retainedOutputMatchMaxChars = 64 << 10

// retainedReadDiagnosticValueMaxRunes bounds each caller-supplied value echoed
// in a retained-read validation error. Longer values become a valid JSON string
// suffixed with retainedReadDiagnosticTruncationMarker, so diagnostics stay
// readable without allowing an incompatible free-form option to dominate them.
const retainedReadDiagnosticValueMaxRunes = 256

const retainedReadDiagnosticTruncationMarker = "…[truncated]"

const artifactUnavailableReadError = "artifact_unavailable: retained artifact could not be read"

// transcriptTools returns the read-only transcript inspection tools. read_transcript
// is always available for job:<job_id> refs; archived session lookup tools are
// advertised only when state persistence is enabled.
func transcriptTools(deps *toolDeps) []tool.RegisteredTool {
	tools := []tool.RegisteredTool{
		readTranscriptTool(deps),
	}
	if deps != nil && deps.stateDir != "" {
		tools = append(tools,
			findSessionTranscriptsTool(deps),
		)
	}
	for i := range tools {
		tools[i].Limit = schema.ToolOutputLimit{MaxChars: transcriptToolMaxChars}
	}
	return tools
}

const (
	apiLogSource                        = "api_log"
	apiLogTranscriptPlaceholderMaxBytes = 1024
)

type apiLogTranscriptPlaceholder struct {
	Source                 string                      `json:"source"`
	PrivateEvidenceOmitted bool                        `json:"private_evidence_omitted"`
	ReRead                 apiLogTranscriptReadHandle  `json:"re_read"`
	Continuation           *apiLogTranscriptReadHandle `json:"continuation,omitempty"`
}

type apiLogTranscriptReadHandle struct {
	Tool          string `json:"tool"`
	TranscriptRef string `json:"transcript_ref,omitempty"`
	Source        string `json:"source"`
	AttemptID     string `json:"attempt_id,omitempty"`
	Body          string `json:"body,omitempty"`
	OffsetBytes   int    `json:"offset_bytes,omitempty"`
}

type apiLogTranscriptResultIdentity struct {
	TranscriptRef string `json:"transcript_ref,omitempty"`
	Source        string `json:"source"`
	Attempt       struct {
		AttemptID string `json:"attempt_id"`
	} `json:"attempt"`
	Body *struct {
		Body        string `json:"body"`
		OffsetBytes int    `json:"offset_bytes"`
	} `json:"body"`
	Continuation *apiLogBodyContinuation `json:"continuation"`
}

type apiLogBodyContinuation struct {
	AttemptID   string `json:"attempt_id"`
	Body        string `json:"body"`
	OffsetBytes int    `json:"offset_bytes"`
}

// projectToolResultsForTranscript replaces only explicit private API-log reads
// with a bounded re-read handle. The live history retains the complete output.
func projectToolResultsForTranscript(calls []llm.ToolCallData, results []tool.ExecResult, parts []llm.ContentPart) []llm.ContentPart {
	var projected []llm.ContentPart
	for i := range parts {
		if i >= len(calls) || i >= len(results) {
			continue
		}
		placeholder, ok := apiLogResultTranscriptPlaceholder(calls[i], results[i])
		if !ok || parts[i].ToolResult == nil {
			continue
		}
		if projected == nil {
			projected = append([]llm.ContentPart(nil), parts...)
		}
		toolResult := *parts[i].ToolResult
		toolResult.Content = placeholder
		projected[i].ToolResult = &toolResult
		projected[i].SchemaDisclosureKeys = nil
	}
	if projected == nil {
		return parts
	}
	return projected
}

func apiLogResultTranscriptPlaceholder(call llm.ToolCallData, result tool.ExecResult) (string, bool) {
	if call.Name != "read_session_transcript" && result.ToolName != "read_session_transcript" {
		return "", false
	}
	// A prevalidation-only result may carry rejected raw arguments (including
	// unknown tool calls). Do not derive API-log identity from those bytes: the
	// raw validator is the presentation-free boundary that tells projection
	// whether decoding them is safe. Valid canceled API-log calls are not
	// prevalidation-only and retain the usual private-evidence placeholder.
	if result.PrevalOnly && tool.ValidateRawArguments([]byte(call.WireArguments())) != nil {
		return "", false
	}

	var resultIdentity apiLogTranscriptResultIdentity
	resultIsAPILog := json.Unmarshal([]byte(result.Output), &resultIdentity) == nil && resultIdentity.Source == apiLogSource
	var args map[string]any
	callIsAPILog := false
	if json.Unmarshal(call.Arguments, &args) == nil {
		callIsAPILog = tool.StringArg(args, "source") == apiLogSource || strings.TrimSpace(tool.StringArg(args, "attempt_id")) != ""
	}
	if !resultIsAPILog && !callIsAPILog {
		return "", false
	}
	if !resultIsAPILog {
		return `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","source":"api_log"}}`, true
	}

	// When the result's TranscriptRef is empty (legacy-bucket bare-ID read
	// where refFor returns ""), fall back to the original call's
	// transcript_ref so the re_read handle resolves to the same session the
	// model just read, not the current session.
	reReadRef := resultIdentity.TranscriptRef
	if reReadRef == "" {
		reReadRef = tool.StringArg(args, "transcript_ref")
	}
	reRead := apiLogTranscriptReadHandle{
		Tool:          "read_session_transcript",
		TranscriptRef: reReadRef,
		Source:        apiLogSource,
		AttemptID:     resultIdentity.Attempt.AttemptID,
	}
	if resultIdentity.Body != nil {
		reRead.Body = resultIdentity.Body.Body
		reRead.OffsetBytes = resultIdentity.Body.OffsetBytes
	}
	placeholder := apiLogTranscriptPlaceholder{
		Source:                 apiLogSource,
		PrivateEvidenceOmitted: true,
		ReRead:                 reRead,
	}
	if resultIsAPILog && resultIdentity.Continuation != nil {
		continuation := apiLogTranscriptReadHandle{
			Tool:          "read_session_transcript",
			TranscriptRef: reReadRef,
			Source:        apiLogSource,
			AttemptID:     resultIdentity.Continuation.AttemptID,
			Body:          resultIdentity.Continuation.Body,
			OffsetBytes:   resultIdentity.Continuation.OffsetBytes,
		}
		placeholder.Continuation = &continuation
	}
	encoded, err := json.Marshal(placeholder)
	if err != nil || len(encoded) > apiLogTranscriptPlaceholderMaxBytes {
		// The placeholder exceeds 1 KiB (likely a large body or continuation).
		// Trim optional body/continuation fields and re-encode with a minimal
		// re_read handle that preserves the transcript_ref so the handle
		// resolves to the same session, not the current session. The
		// transcript_ref is essential; body/continuation are optional replay
		// hints that the model can re-derive by re-reading.
		minimal := apiLogTranscriptPlaceholder{
			Source:                 apiLogSource,
			PrivateEvidenceOmitted: true,
			ReRead: apiLogTranscriptReadHandle{
				Tool:          "read_session_transcript",
				TranscriptRef: reReadRef,
				Source:        apiLogSource,
				AttemptID:     resultIdentity.Attempt.AttemptID,
			},
		}
		encoded, err = json.Marshal(minimal)
		if err != nil || len(encoded) > apiLogTranscriptPlaceholderMaxBytes {
			// Still too large (attempt_id alone exceeds 1 KiB — pathological).
			// Drop the attempt_id but keep the transcript_ref.
			minimal.ReRead.AttemptID = ""
			encoded, _ = json.Marshal(minimal)
		}
		return string(encoded), true
	}
	return string(encoded), true
}

type readSessionTranscriptArgs struct {
	TranscriptRef string
	Format        string
	Range         string
	ExpandTurn    *int
	OffsetBytes   int
	MaxBytes      int
}

func readTranscriptTool(deps *toolDeps) tool.RegisteredTool {
	return tool.RegisteredTool{
		Definition: tool.DefReadTranscript(), ReadOnly: true,
		NormalizeArgs: normalizeRetainedReadArgsForValidation,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			value, err := execReadTranscript(ctx, deps, args)
			if err != nil {
				return nil, err
			}
			if envelope, markdown := value.(transcriptview.MarkdownEnvelope); markdown && !strings.HasPrefix(envelope.TranscriptRef, "job:") {
				encoded, err := json.MarshalIndent(value, "", "  ")
				if err != nil {
					return nil, err
				}
				return tool.StateResult{Output: string(encoded), RequireCompleteOutput: true}, nil
			}
			return value, nil
		},
	}
}

var readTranscriptPublicRejectedParams = []string{"source", "attempt_id", "body", "max_bytes"}

type retainedReadArgs struct {
	Ref          string
	OffsetSet    bool
	OffsetBytes  int64
	OutputMatch  string
	ContextLines int
}

type retainedReadOperation uint8

const (
	retainedReadDefault retainedReadOperation = iota
	retainedReadPage
	retainedReadSearch
)

type retainedPageBody struct {
	OffsetBytes   int64  `json:"offset_bytes"`
	BytesReturned int64  `json:"bytes_returned"`
	TotalBytes    int64  `json:"total_bytes"`
	Encoding      string `json:"encoding"`
	Data          string `json:"data"`
}

type retainedPageEnvelope struct {
	TranscriptRef     string                `json:"transcript_ref"`
	Representation    string                `json:"representation"`
	ContentType       string                `json:"content_type"`
	Page              retainedPageBody      `json:"page"`
	RetainedStartByte int64                 `json:"retained_start_bytes"`
	JobStatus         string                `json:"job_status,omitempty"`
	Continuation      *retainedContinuation `json:"continuation,omitempty"`
}

type retainedSearchResult struct {
	TranscriptRef         string                      `json:"transcript_ref"`
	OutputMatch           string                      `json:"output_match"`
	ContextLines          int                         `json:"context_lines"`
	OffsetBytes           int64                       `json:"offset_bytes"`
	RetainedStartBytes    int64                       `json:"retained_start_bytes"`
	TotalBytes            int64                       `json:"total_bytes"`
	JobStatus             string                      `json:"job_status,omitempty"`
	SearchComplete        bool                        `json:"search_complete"`
	SkippedPartialPrefix  bool                        `json:"skipped_partial_prefix"`
	Matches               []retainedSearchMatch       `json:"matches"`
	SkippedOversizedLines []retainedSearchSkippedLine `json:"skipped_oversized_lines,omitempty"`
	Continuation          *retainedContinuation       `json:"continuation,omitempty"`
}

func execReadTranscript(ctx context.Context, deps *toolDeps, args map[string]any) (any, error) {
	// Preparation normally removes materialized retained defaults before hooks,
	// but direct registry calls and PreToolUse updatedInput enter here afterward.
	// This idempotent execution-boundary pass deliberately has no repair
	// telemetry: it only selects the documented default operation.
	args, _ = normalizeRetainedReadArgs(args)
	for _, name := range readTranscriptPublicRejectedParams {
		if _, present := args[name]; present {
			if name == "source" || name == "attempt_id" || name == "body" {
				return nil, fmt.Errorf("invalid_request: %s is not supported by read_transcript; API-log inspection is available through evener doctor apilog", name)
			}
			return nil, errors.New("invalid_request: max_bytes is not supported by read_transcript; expansion pages are fixed at 16 KiB and continue with offset_bytes")
		}
	}
	parsed, operation, parseIssues := parseRetainedReadArgsWithIssues(args)
	if strings.HasPrefix(parsed.Ref, "artifact:") {
		incompatible := retainedReadIncompatibleFields("artifact", args)
		if len(parseIssues) > 0 || len(incompatible) > 0 {
			if len(incompatible) == 0 {
				return nil, errors.New("invalid_request: " + parseIssues[0].Reason)
			}
			return nil, retainedReadArgsValidationError("artifact", args, incompatible, parseIssues, operation)
		}
		if operation == retainedReadSearch {
			return searchArtifactTranscript(deps, parsed)
		}
		return pageArtifactTranscript(deps, parsed)
	}
	if strings.HasPrefix(parsed.Ref, "job:") {
		incompatible := retainedReadIncompatibleFields("job", args)
		if len(parseIssues) > 0 || len(incompatible) > 0 {
			if len(incompatible) == 0 {
				return nil, errors.New("invalid_request: " + parseIssues[0].Reason)
			}
			return nil, retainedReadArgsValidationError("job", args, incompatible, parseIssues, operation)
		}
		if operation == retainedReadPage {
			return pageJobTranscript(deps, parsed)
		}
		if operation == retainedReadSearch {
			return searchJobTranscript(deps, parsed)
		}
		return readJobTranscript(deps, parsed.Ref, strings.TrimSpace(tool.StringArg(args, "range")), strings.TrimSpace(tool.StringArg(args, "format")))
	}
	if len(parseIssues) > 0 {
		return nil, errors.New("invalid_request: " + parseIssues[0].Reason)
	}
	if operation == retainedReadSearch {
		return nil, errors.New("invalid_request: output_match applies only to job: and artifact: refs")
	}
	return execReadSessionTranscript(ctx, deps, args)
}

type retainedReadParseIssue struct {
	Field  string
	Reason string
}

func parseRetainedReadArgsWithIssues(args map[string]any) (retainedReadArgs, retainedReadOperation, []retainedReadParseIssue) {
	parsed := retainedReadArgs{
		Ref:         strings.TrimSpace(tool.StringArg(args, "transcript_ref")),
		OutputMatch: tool.StringArg(args, "output_match"),
	}
	_, outputMatchSet := args["output_match"]
	_, contextSet := args["context_lines"]
	issues := make([]retainedReadParseIssue, 0, 3)
	if contextSet && !outputMatchSet {
		issues = append(issues, retainedReadParseIssue{Field: "context_lines", Reason: "context_lines requires output_match"})
	}
	if value := tool.OptionalIntArg(args, "context_lines"); value != nil {
		parsed.ContextLines = *value
	}
	if parsed.ContextLines < 0 || parsed.ContextLines > 10 {
		issues = append(issues, retainedReadParseIssue{Field: "context_lines", Reason: "context_lines must be between 0 and 10"})
	}
	if utf8.RuneCountInString(parsed.OutputMatch) > retainedOutputMatchMaxChars {
		issues = append(issues, retainedReadParseIssue{Field: "output_match", Reason: fmt.Sprintf("output_match must be at most %d characters", retainedOutputMatchMaxChars)})
	}
	if value := tool.OptionalIntArg(args, "offset_bytes"); value != nil {
		parsed.OffsetSet = true
		parsed.OffsetBytes = int64(*value)
	}
	if parsed.OffsetSet && parsed.OffsetBytes < 0 {
		issues = append(issues, retainedReadParseIssue{Field: "offset_bytes", Reason: "offset_bytes must be non-negative"})
	}
	if outputMatchSet {
		return parsed, retainedReadSearch, issues
	}
	if parsed.OffsetSet {
		return parsed, retainedReadPage, issues
	}
	return parsed, retainedReadDefault, issues
}

func retainedReadIncompatibleFields(refKind string, args map[string]any) []string {
	incompatible := make([]string, 0, 3)
	for _, name := range []string{"range", "expand_turn", "format"} {
		value, present := args[name]
		if !present || (name == "format" && refKind == "job" && isNeutralJobFormat(value)) {
			continue
		}
		incompatible = append(incompatible, name)
	}
	return incompatible
}

// retainedReadArgsValidationError is deliberately diagnostic: tool results are
// retained as repair telemetry, so include bounded, possibly truncated forms of
// every parse and mode incompatibility and a smallest valid call instead of
// naming only one key.
func retainedReadArgsValidationError(refKind string, args map[string]any, names []string, parseIssues []retainedReadParseIssue, operation retainedReadOperation) error {
	received := make([]string, 0, len(names)+len(parseIssues))
	reasons := make([]string, 0, len(names)+len(parseIssues))
	receivedFields := make(map[string]bool, len(names)+len(parseIssues))
	appendReceived := func(name string) {
		if receivedFields[name] {
			return
		}
		receivedFields[name] = true
		received = append(received, name+"="+boundedRetainedReadDiagnosticValue(args[name]))
	}
	for _, issue := range parseIssues {
		reasons = append(reasons, issue.Reason)
		appendReceived(issue.Field)
	}
	for _, name := range names {
		appendReceived(name)
		switch name {
		case "range", "expand_turn":
			reasons = append(reasons, name+" applies only to session transcript refs")
		case "format":
			if refKind == "artifact" {
				reasons = append(reasons, "format is not supported for artifact: refs")
			} else if operation != retainedReadDefault {
				reasons = append(reasons, "format cannot be combined with offset_bytes or output_match on job: refs")
			} else {
				reasons = append(reasons, "job: refs support only format=markdown")
			}
		}
	}
	if refKind == "artifact" {
		return fmt.Errorf("invalid_request: %s; incompatible fields: %s; minimal valid call: {\"transcript_ref\":\"artifact:<id>\"}", strings.Join(reasons, "; "), strings.Join(received, ", "))
	}
	return fmt.Errorf("invalid_request: %s; incompatible fields: %s; minimal valid call: {\"transcript_ref\":\"job:<job_id>\"}", strings.Join(reasons, "; "), strings.Join(received, ", "))
}

func boundedRetainedReadDiagnosticValue(value any) string {
	if text, ok := value.(string); ok {
		return boundedRetainedReadDiagnosticString(text)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return boundedRetainedReadDiagnosticString(fmt.Sprintf("%#v", value))
	}
	if utf8.RuneCountInString(string(encoded)) <= retainedReadDiagnosticValueMaxRunes {
		return string(encoded)
	}
	return boundedRetainedReadDiagnosticString(string(encoded))
}

func boundedRetainedReadDiagnosticString(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return `"` + retainedReadDiagnosticTruncationMarker + `"`
	}
	if utf8.RuneCountInString(string(encoded)) <= retainedReadDiagnosticValueMaxRunes {
		return string(encoded)
	}
	var prefix strings.Builder
	for _, r := range value {
		candidate := prefix.String() + string(r) + retainedReadDiagnosticTruncationMarker
		encoded, err = json.Marshal(candidate)
		if err != nil || utf8.RuneCountInString(string(encoded)) > retainedReadDiagnosticValueMaxRunes {
			break
		}
		prefix.WriteRune(r)
	}
	encoded, _ = json.Marshal(prefix.String() + retainedReadDiagnosticTruncationMarker)
	return string(encoded)
}

func compileOutputMatch(expression string) (*regexp.Regexp, error) {
	compiled, err := regexp.Compile(expression)
	if err != nil {
		return nil, fmt.Errorf("invalid_request: output_match is not valid RE2: %w", err)
	}
	return compiled, nil
}

func validArtifactTranscriptRef(ref string) bool {
	const prefix = "artifact:"
	const hexLength = 32
	if len(ref) != len(prefix)+hexLength || !strings.HasPrefix(ref, prefix) {
		return false
	}
	for _, c := range ref[len(prefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func openArtifactTranscript(deps *toolDeps, ref string) (artifactReadSeekCloser, int64, error) {
	if !validArtifactTranscriptRef(ref) {
		return nil, 0, errors.New("invalid_request: artifact transcript_ref must be a valid artifact:<id>")
	}
	if deps == nil || deps.openArtifact == nil {
		return nil, 0, errors.New("artifact_expired: artifact is not available in this root session tree")
	}
	reader, err := deps.openArtifact(ref)
	if err != nil {
		switch {
		case errors.Is(err, artifactstore.ErrInvalidRef):
			return nil, 0, errors.New("invalid_request: artifact transcript_ref must be a valid artifact:<id>")
		case errors.Is(err, artifactstore.ErrExpired):
			return nil, 0, errors.New("artifact_expired: artifact is not available in this root session tree")
		default:
			return nil, 0, errors.New("artifact_unavailable: retained artifact could not be opened")
		}
	}
	total, err := reader.Seek(0, io.SeekEnd)
	if err != nil || total < 0 {
		_ = reader.Close()
		return nil, 0, errors.New("artifact_unavailable: retained artifact size could not be read")
	}
	return reader, total, nil
}

func pageArtifactTranscript(deps *toolDeps, args retainedReadArgs) (any, error) {
	reader, total, err := openArtifactTranscript(deps, args.Ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	offset := args.OffsetBytes
	page, err := readRetainedPage(reader, 0, total, offset)
	if err != nil {
		if errors.Is(err, errRetainedOffsetOutOfRange) {
			return nil, fmt.Errorf("invalid_request: offset_bytes %d is beyond EOF %d; valid byte interval is [0,%d]", offset, total, total)
		}
		return nil, errors.New(artifactUnavailableReadError)
	}
	return retainedPageResult(args.Ref, 0, "", page), nil
}

type artifactSearchSource struct {
	reader io.ReaderAt
	total  int64
}

func (s artifactSearchSource) ReadWindow(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	snapshot := jobstore.OutputWindowSnapshot{Start: offset, End: offset, TotalBytes: s.total}
	if offset < 0 || offset > s.total {
		return snapshot, jobstore.ErrInvalidOffset
	}
	if maxBytes < 0 {
		return snapshot, jobstore.ErrInvalidLimit
	}
	end := min(s.total, offset+int64(maxBytes))
	if end < offset {
		end = s.total
	}
	snapshot.End = end
	snapshot.Content = make([]byte, int(end-offset))
	if len(snapshot.Content) > 0 {
		read, err := s.reader.ReadAt(snapshot.Content, offset)
		if err != nil && (!errors.Is(err, io.EOF) || read != len(snapshot.Content)) {
			return jobstore.OutputWindowSnapshot{}, fmt.Errorf("read artifact search window: %w", err)
		}
		if read != len(snapshot.Content) {
			return jobstore.OutputWindowSnapshot{}, io.ErrUnexpectedEOF
		}
	}
	snapshot.Truncated = offset > 0 || end < s.total
	return snapshot, nil
}

func searchArtifactTranscript(deps *toolDeps, args retainedReadArgs) (any, error) {
	compiled, err := compileOutputMatch(args.OutputMatch)
	if err != nil {
		return nil, err
	}
	reader, total, err := openArtifactTranscript(deps, args.Ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	if args.OffsetBytes > total {
		return nil, fmt.Errorf("invalid_request: offset_bytes %d is beyond EOF %d; valid byte interval is [0,%d]", args.OffsetBytes, total, total)
	}
	result, err := searchRetainedOutput(artifactSearchSource{reader: reader, total: total}, retainedSearchOptions{
		Regexp:       compiled,
		StartOffset:  args.OffsetBytes,
		ContextLines: args.ContextLines,
	})
	if err != nil {
		return nil, errors.New(artifactUnavailableReadError)
	}
	return boundedRetainedSearchResult(args, "", result)
}

// flushLiveJobOutput pays a running job's output barrier before a path-based
// read resolves its log. The output store publishes at most once per sync
// interval, so without this read a running job's transcript or artifact tools
// serve the last published prefix and miss every byte appended since, even
// when the tool runs in the process that owns the job. Flush is that same
// barrier taken now; closed jobs have no live owner and need none.
func flushLiveJobOutput(deps *toolDeps, jobID string) error {
	if deps == nil || deps.flushLiveJobOutput == nil {
		return nil
	}
	return deps.flushLiveJobOutput(jobID)
}

// flushLiveJobOutput publishes the output metadata of a job this process is
// still running. Path readers clamp to the published window, so the publish is
// what makes bytes appended since the last barrier visible to them. The job ID
// encodes its owner, and watchHolderSessions names every live session in this
// process (the root, delegates, and their descendants), so one lookup covers a
// reader in this session, a delegate, or an ancestor. A saved or out-of-process
// job has no live holder and keeps the sidecar it has.
func (s *Session) flushLiveJobOutput(jobID string) error {
	holder := s.jobOwnerSession(jobID)
	if holder == nil || holder.jobManager == nil {
		return nil
	}
	holder.jobManager.mu.Lock()
	run := holder.jobManager.running[jobID]
	holder.jobManager.mu.Unlock()
	if run == nil || run.output == nil {
		return nil
	}
	return run.output.Flush()
}

// jobOwnerSession finds the live session a job ID's encoded owner names, when
// that session is in this process's session tree. It covers reads in either
// direction: a delegate reading its root's job, or a session reading another
// live delegate's job. An unencoded ID or an owner outside the live tree names
// no running store.
func (s *Session) jobOwnerSession(jobID string) *Session {
	encoded := encodedJobOwner(jobID)
	if encoded == "" {
		return nil
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.id == encoded {
			return holder
		}
	}
	return nil
}

func pageJobTranscript(deps *toolDeps, args retainedReadArgs) (any, error) {
	if deps == nil {
		// Preserve the legacy nil-dependency validation contract used by callers
		// that have no job reader at all. Real registered tools always provide deps.
		return nil, errors.New("invalid_request: offset_bytes applies only to session transcript refs when the job transcript reader is unavailable")
	}
	jobID, err := parseJobTranscriptID(args.Ref)
	if err != nil {
		return nil, err
	}
	if err := flushLiveJobOutput(deps, jobID); err != nil {
		return nil, err
	}
	target, err := locateLocalJobRetainedTarget(deps.stateDir, jobID)
	if err != nil {
		return nil, err
	}
	snapshot, err := (localJobSearchSource{target: target}).ReadWindow(args.OffsetBytes, retainedOutputPageBytes)
	if err != nil {
		return nil, err
	}
	page, err := readRetainedPage(bytes.NewReader(snapshot.Content), snapshot.Start, snapshot.TotalBytes, args.OffsetBytes)
	if err != nil {
		return nil, err
	}
	return retainedPageResult(args.Ref, snapshot.RetainedStart, localJobEnvelopeStatus(target.Record), page), nil
}

func searchJobTranscript(deps *toolDeps, args retainedReadArgs) (any, error) {
	if deps == nil {
		return nil, errors.New("job transcript unavailable: job manager is not available")
	}
	jobID, err := parseJobTranscriptID(args.Ref)
	if err != nil {
		return nil, err
	}
	if err := flushLiveJobOutput(deps, jobID); err != nil {
		return nil, err
	}
	compiled, err := compileOutputMatch(args.OutputMatch)
	if err != nil {
		return nil, err
	}
	target, err := locateLocalJobRetainedTarget(deps.stateDir, jobID)
	if err != nil {
		return nil, err
	}
	metadata, err := readLocalJobRetainedMetadata(target)
	if err != nil {
		return nil, err
	}
	offset := args.OffsetBytes
	if !args.OffsetSet {
		offset = metadata.RetainedStart
	}
	if offset < metadata.RetainedStart {
		return nil, fmt.Errorf("output_unavailable: job %q offset %d is no longer retained; first available offset is %d", jobID, offset, metadata.RetainedStart)
	}
	if offset > metadata.TotalBytes {
		return nil, fmt.Errorf(
			"invalid_request: offset_bytes %d is beyond EOF %d; valid byte interval is [%d,%d]; job_status=%s",
			offset, metadata.TotalBytes, metadata.RetainedStart, metadata.TotalBytes, localJobEnvelopeStatus(target.Record),
		)
	}
	result, err := searchRetainedOutput(localJobSearchSource{target: target}, retainedSearchOptions{
		Regexp:            compiled,
		StartOffset:       offset,
		ContextLines:      args.ContextLines,
		SkipPartialPrefix: metadata.RetainedStartPartial && offset == metadata.RetainedStart,
		DeferEOFFragment:  target.Record != nil && !target.Record.Status.IsTerminal(),
	})
	if err != nil {
		return nil, err
	}
	args.OffsetBytes = offset
	return boundedRetainedSearchResult(args, localJobEnvelopeStatus(target.Record), result)
}

func parseJobTranscriptID(ref string) (string, error) {
	jobID := strings.TrimSpace(strings.TrimPrefix(ref, "job:"))
	if jobID == "" {
		return "", errors.New("invalid_request: job transcript_ref must be job:<job_id>")
	}
	return jobID, nil
}

func retainedPageResult(ref string, retainedStart int64, jobStatus string, page retainedPage) retainedPageEnvelope {
	return retainedPageEnvelope{
		TranscriptRef:  ref,
		Representation: "raw_bytes",
		ContentType:    "text/plain",
		Page: retainedPageBody{
			OffsetBytes:   page.OffsetBytes,
			BytesReturned: page.BytesReturned,
			TotalBytes:    page.TotalBytes,
			Encoding:      page.Encoding,
			Data:          page.Data,
		},
		RetainedStartByte: retainedStart,
		JobStatus:         jobStatus,
		Continuation:      page.Continuation,
	}
}

func retainedSearchResultFor(args retainedReadArgs, jobStatus string, result retainedSearchEnvelope) retainedSearchResult {
	for i := range result.Matches {
		if result.Matches[i].Before == nil {
			result.Matches[i].Before = make([]string, 0)
		}
		if result.Matches[i].After == nil {
			result.Matches[i].After = make([]string, 0)
		}
	}
	return retainedSearchResult{
		TranscriptRef:         args.Ref,
		OutputMatch:           args.OutputMatch,
		ContextLines:          args.ContextLines,
		OffsetBytes:           result.OffsetBytes,
		RetainedStartBytes:    result.RetainedStartBytes,
		TotalBytes:            result.TotalBytes,
		JobStatus:             jobStatus,
		SearchComplete:        result.SearchComplete,
		SkippedPartialPrefix:  result.SkippedPartialPrefix,
		Matches:               result.Matches,
		SkippedOversizedLines: result.SkippedOversized,
		Continuation:          result.Continuation,
	}
}

func boundedRetainedSearchResult(args retainedReadArgs, jobStatus string, result retainedSearchEnvelope) (retainedSearchResult, error) {
	response := retainedSearchResultFor(args, jobStatus, result)
	encoded, err := json.Marshal(response)
	if err != nil {
		return retainedSearchResult{}, errors.New("retained search response could not be encoded")
	}
	if utf8.RuneCount(encoded) >= transcriptToolMaxChars {
		return retainedSearchResult{}, errors.New("invalid_request: output_match is too large for a bounded search response")
	}
	return response, nil
}

// execReadSessionTranscript validates the arguments before it resolves or opens
// the transcript.
func execReadSessionTranscript(ctx context.Context, deps *toolDeps, args map[string]any) (any, error) {
	parsed, err := parseReadSessionTranscriptArgs(args)
	if err != nil {
		return nil, err
	}
	path, ref, err := transcriptsearch.Resolve(parsed.TranscriptRef, deps.stateDir, deps.sessionID)
	if err != nil {
		return nil, err
	}
	bucketDir := filepath.Dir(filepath.Dir(path))
	meta := resolvedSessionMeta(deps, path, ref)
	switch parsed.Format {
	case transcriptview.FormatMarkdown:
		envelope, err := transcriptview.ReadMarkdownPage(ctx, path, bucketDir, ref, meta, transcriptview.MarkdownOptions{
			Range:       parsed.Range,
			ExpandTurn:  parsed.ExpandTurn,
			OffsetBytes: parsed.OffsetBytes,
			MaxBytes:    parsed.MaxBytes,
		})
		if err != nil {
			return nil, err
		}
		return envelope, nil
	case transcriptview.FormatOutline:
		envelope, err := transcriptview.ReadOutline(ctx, path, bucketDir, ref, transcriptview.OutlineOptions{Range: parsed.Range})
		if err != nil {
			return nil, err
		}
		return envelope, nil
	case transcriptview.FormatJSONL:
		envelope, err := transcriptview.ReadRaw(ctx, path, bucketDir, ref, transcriptview.RawOptions{Range: parsed.Range})
		if err != nil {
			return nil, err
		}
		return envelope, nil
	default:
		panic("validated transcript format")
	}
}

func parseReadSessionTranscriptArgs(args map[string]any) (readSessionTranscriptArgs, error) {
	parsed := readSessionTranscriptArgs{
		TranscriptRef: strings.TrimSpace(tool.StringArg(args, "transcript_ref")),
		Format:        strings.TrimSpace(tool.StringArg(args, "format")),
		Range:         strings.TrimSpace(tool.StringArg(args, "range")),
		ExpandTurn:    tool.OptionalIntArg(args, "expand_turn"),
	}
	if value := tool.OptionalIntArg(args, "offset_bytes"); value != nil {
		parsed.OffsetBytes = *value
	}
	if value := tool.OptionalIntArg(args, "max_bytes"); value != nil {
		parsed.MaxBytes = *value
	}

	if parsed.ExpandTurn != nil && *parsed.ExpandTurn < 0 {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: expand_turn must be non-negative")
	}

	if parsed.Format == "" {
		parsed.Format = transcriptview.FormatMarkdown
	}
	switch parsed.Format {
	case transcriptview.FormatMarkdown, transcriptview.FormatOutline, transcriptview.FormatJSONL:
	default:
		return readSessionTranscriptArgs{}, fmt.Errorf("invalid_request: unknown format %q: use markdown, outline, or jsonl", parsed.Format)
	}
	if parsed.ExpandTurn != nil && parsed.Format != transcriptview.FormatMarkdown {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: expand_turn applies only to transcript markdown")
	}

	expanding := parsed.ExpandTurn != nil
	if _, present := args["offset_bytes"]; present && !expanding {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: offset_bytes requires expand_turn")
	}
	if parsed.OffsetBytes < 0 {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: offset_bytes must be non-negative")
	}
	if _, present := args["max_bytes"]; present && !expanding {
		return readSessionTranscriptArgs{}, errors.New("invalid_request: max_bytes requires expand_turn")
	}
	if parsed.MaxBytes < 0 || parsed.MaxBytes > transcriptview.MaxExpansionBytes {
		return readSessionTranscriptArgs{}, fmt.Errorf("invalid_request: max_bytes must be between 1 and %d", transcriptview.MaxExpansionBytes)
	}
	if _, present := args["max_bytes"]; present && parsed.MaxBytes == 0 {
		return readSessionTranscriptArgs{}, fmt.Errorf("invalid_request: max_bytes must be between 1 and %d", transcriptview.MaxExpansionBytes)
	}
	return parsed, nil
}

func readJobTranscript(deps *toolDeps, ref, rangeArg, format string) (any, error) {
	_ = rangeArg
	if deps == nil {
		return nil, errors.New("job transcript unavailable: job manager is not available")
	}
	if format == "" {
		format = transcriptview.FormatMarkdown
	}
	if format != transcriptview.FormatMarkdown {
		return nil, fmt.Errorf("job transcript format %q is not supported: use markdown", format)
	}
	jobID := strings.TrimSpace(strings.TrimPrefix(ref, "job:"))
	if jobID == "" {
		return nil, errors.New("invalid_request: job transcript_ref must be job:<job_id>")
	}
	if err := flushLiveJobOutput(deps, jobID); err != nil {
		return nil, err
	}
	snap, err := readLocalJobSnapshot(deps.stateDir, jobID, maxJobOutputRetentionBytes)
	if err != nil {
		return nil, err
	}
	envelope, err := transcriptview.JobMarkdownEnvelope(ref, snap.Record, snap.Content, snap.TotalBytes, snap.DroppedBytes, snap.Truncated)
	if err != nil {
		return nil, err
	}
	return envelope, nil
}

// resolvedSessionMeta returns the render metadata for the resolved transcript.
// When the resolved ref is the current session, the live in-memory meta is used.
// Otherwise the meta.json sitting next to the transcript is loaded; a missing or
// unreadable meta degrades gracefully to a zero meta (the transcript still renders,
// with the session ID filled in from the path so it stays identifiable).
func resolvedSessionMeta(deps *toolDeps, path, ref string) schema.SessionMeta {
	if deps.currentMeta != nil && ref == encodeRef("", deps.sessionID) {
		return deps.currentMeta()
	}
	bucketDir, sessionID := bucketAndSessionFromPath(path)
	if meta, err := schema.LoadSessionMeta(bucketDir, sessionID); err == nil {
		return meta
	}
	return schema.SessionMeta{ID: sessionID}
}

// bucketAndSessionFromPath splits a resolved transcript path
// (<bucketDir>/sessions/<id>.transcript.jsonl) back into its bucket dir and
// session ID.
func bucketAndSessionFromPath(path string) (bucketDir, sessionID string) {
	bucketDir = filepath.Dir(filepath.Dir(path))
	sessionID = strings.TrimSuffix(filepath.Base(path), schema.SessionTranscriptSuffix)
	return bucketDir, sessionID
}
