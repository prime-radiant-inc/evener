// Package transcripttool binds transcript inspection tools to stored data and
// the current session's optional live read capabilities.
package transcripttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
)

// MaxChars is the explicit registry output limit applied to every
// transcript tool. The render/outline layer is the single source of truncation; this
// ceiling only stops the registry from re-truncating a render-bounded envelope into
// invalid JSON. It is a backstop, not a participant.
const MaxChars = 600_000

// Sources scopes transcript reads to the configured bucket and artifact tree.
type Sources struct {
	StateDir       string
	SessionID      string
	CurrentMeta    func() schema.SessionMeta
	JobOutputBytes int
	FlushJobOutput func(jobID string) error
	OpenArtifact   func(ref string) (*os.File, error)
}

// Tools returns the read-only transcript inspection tools. read_transcript
// is always available for job:<job_id> refs; archived session lookup tools are
// advertised only when state persistence is enabled.
func Tools(deps *Sources) []tool.RegisteredTool {
	tools := []tool.RegisteredTool{
		readTranscriptTool(deps),
	}
	if deps != nil && deps.StateDir != "" {
		tools = append(tools,
			findSessionTranscriptsTool(deps),
		)
	}
	for i := range tools {
		tools[i].Limit = schema.ToolOutputLimit{MaxChars: MaxChars}
	}
	return tools
}
func readTranscriptTool(deps *Sources) tool.RegisteredTool {
	return tool.RegisteredTool{
		Definition: tool.DefReadTranscript(), ReadOnly: true,
		NormalizeArgs: toolexec.NormalizeRetainedReadArgsForValidation,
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

func execReadTranscript(ctx context.Context, deps *Sources, args map[string]any) (any, error) {
	// Preparation normally removes materialized retained defaults before hooks,
	// but direct registry calls and PreToolUse updatedInput enter here afterward.
	// This idempotent execution-boundary pass deliberately has no repair
	// telemetry: it only selects the documented default operation.
	args, _ = toolexec.NormalizeRetainedReadArgs(args)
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
		incompatible := toolexec.RetainedReadIncompatibleFields("artifact", args)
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
		incompatible := toolexec.RetainedReadIncompatibleFields("job", args)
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
		return readJobTranscript(deps, parsed.Ref, strings.TrimSpace(tool.StringArg(args, "format")))
	}
	if len(parseIssues) > 0 {
		return nil, errors.New("invalid_request: " + parseIssues[0].Reason)
	}
	if operation == retainedReadSearch {
		return nil, errors.New("invalid_request: output_match applies only to job: and artifact: refs")
	}
	return execReadSessionTranscript(ctx, deps, args)
}
