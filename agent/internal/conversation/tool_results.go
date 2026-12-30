package conversation

import (
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// APILogSource identifies private API evidence in transcript reads.
const (
	APILogSource                        = "api_log"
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

// ProjectToolResultsForTranscript replaces only explicit private API-log reads
// with a bounded re-read handle. The live history retains the complete output.
func ProjectToolResultsForTranscript(calls []llm.ToolCallData, results []tool.ExecResult, parts []llm.ContentPart) []llm.ContentPart {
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
	resultIsAPILog := json.Unmarshal([]byte(result.Output), &resultIdentity) == nil && resultIdentity.Source == APILogSource
	var args map[string]any
	callIsAPILog := false
	if json.Unmarshal(call.Arguments, &args) == nil {
		callIsAPILog = tool.StringArg(args, "source") == APILogSource || strings.TrimSpace(tool.StringArg(args, "attempt_id")) != ""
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
		Source:        APILogSource,
		AttemptID:     resultIdentity.Attempt.AttemptID,
	}
	if resultIdentity.Body != nil {
		reRead.Body = resultIdentity.Body.Body
		reRead.OffsetBytes = resultIdentity.Body.OffsetBytes
	}
	placeholder := apiLogTranscriptPlaceholder{
		Source:                 APILogSource,
		PrivateEvidenceOmitted: true,
		ReRead:                 reRead,
	}
	if resultIsAPILog && resultIdentity.Continuation != nil {
		continuation := apiLogTranscriptReadHandle{
			Tool:          "read_session_transcript",
			TranscriptRef: reReadRef,
			Source:        APILogSource,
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
			Source:                 APILogSource,
			PrivateEvidenceOmitted: true,
			ReRead: apiLogTranscriptReadHandle{
				Tool:          "read_session_transcript",
				TranscriptRef: reReadRef,
				Source:        APILogSource,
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
