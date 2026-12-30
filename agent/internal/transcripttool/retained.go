package transcripttool

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/tool"
)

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
	TranscriptRef     string                       `json:"transcript_ref"`
	Representation    string                       `json:"representation"`
	ContentType       string                       `json:"content_type"`
	Page              retainedPageBody             `json:"page"`
	RetainedStartByte int64                        `json:"retained_start_bytes"`
	JobStatus         string                       `json:"job_status,omitempty"`
	Continuation      *retainedoutput.Continuation `json:"continuation,omitempty"`
}

type retainedSearchResult struct {
	TranscriptRef         string                       `json:"transcript_ref"`
	OutputMatch           string                       `json:"output_match"`
	ContextLines          int                          `json:"context_lines"`
	OffsetBytes           int64                        `json:"offset_bytes"`
	RetainedStartBytes    int64                        `json:"retained_start_bytes"`
	TotalBytes            int64                        `json:"total_bytes"`
	JobStatus             string                       `json:"job_status,omitempty"`
	SearchComplete        bool                         `json:"search_complete"`
	SkippedPartialPrefix  bool                         `json:"skipped_partial_prefix"`
	Matches               []retainedoutput.Match       `json:"matches"`
	SkippedOversizedLines []retainedoutput.SkippedLine `json:"skipped_oversized_lines,omitempty"`
	Continuation          *retainedoutput.Continuation `json:"continuation,omitempty"`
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

func retainedPageResult(ref string, retainedStart int64, jobStatus string, page retainedoutput.Page) retainedPageEnvelope {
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

func retainedSearchResultFor(args retainedReadArgs, jobStatus string, result retainedoutput.SearchEnvelope) retainedSearchResult {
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

func boundedRetainedSearchResult(args retainedReadArgs, jobStatus string, result retainedoutput.SearchEnvelope) (retainedSearchResult, error) {
	response := retainedSearchResultFor(args, jobStatus, result)
	encoded, err := json.Marshal(response)
	if err != nil {
		return retainedSearchResult{}, errors.New("retained search response could not be encoded")
	}
	if utf8.RuneCount(encoded) >= MaxChars {
		return retainedSearchResult{}, errors.New("invalid_request: output_match is too large for a bounded search response")
	}
	return response, nil
}
