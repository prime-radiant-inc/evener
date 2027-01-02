package toolexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// maxCommunicateOutputJSONDepth bounds the nested JSON value accepted when a
// provider double-encodes the default communicate output object. The raw
// argument cap bounds bytes; this separate structural bound keeps a compact
// deeply nested value from consuming disproportionate parser resources.
const maxCommunicateOutputJSONDepth = 64

// repairDefaultCommunicateEnvelope applies the documented defaults for the one
// canonical communicate output contract. The caller obtains envelope only from
// CommunicateEnvelopeFor, but this function repeats the equality guard so no
// future caller can accidentally apply a default-contract repair to a custom
// result schema.
func repairDefaultCommunicateEnvelope(envelope, args map[string]any) ([]repair.Change, bool, error) {
	if !isCanonicalDefaultCommunicateOutputEnvelope(envelope) {
		return nil, false, nil
	}

	var changes []repair.Change
	promoted := false
	quietNext, _ := args["next"].(string)
	quietMode := strings.TrimSpace(quietNext) == tool.CommunicateNextLogQuietlyAndEndTurn
	if raw, present := args["output"]; present {
		switch encoded := raw.(type) {
		case nil:
			if quietMode {
				delete(args, "output")
				changes = append(changes, repair.Change{Kind: repair.ChangeNormalizeDefault, Field: "output", Detail: "removed neutral null output"})
			} else {
				args["output"] = map[string]any{}
				changes = append(changes, repair.Change{Kind: repair.ChangeSynthesize, Field: "output", Detail: "synthesized default envelope"})
			}
		case string:
			decoded, err := decodeDefaultCommunicateOutputString(encoded)
			if err != nil {
				return nil, false, err
			}
			args["output"] = decoded
			promoted = true
			changes = append(changes, repair.Change{Kind: repair.ChangePromoteJSONObject, Field: "output", Detail: "promoted JSON object string"})
		}
	}

	if !quietMode {
		if _, present := args["content"]; !present {
			if output, ok := args["output"].(map[string]any); ok {
				if message, ok := output["message"].(string); ok && strings.TrimSpace(message) != "" {
					args["content"] = message
					changes = append(changes, repair.Change{Kind: repair.ChangeCopy, Field: "content", Detail: "copied output.message"})
				}
			}
		}
	}
	return changes, promoted, nil
}

func decodeDefaultCommunicateOutputString(encoded string) (map[string]any, error) {
	if len(encoded) > tool.MaxToolArgumentBytes {
		return nil, fmt.Errorf("exceeds the %d byte argument limit", tool.MaxToolArgumentBytes)
	}
	if !utf8.ValidString(encoded) {
		return nil, errors.New("is not valid UTF-8")
	}
	if !llm.WithinJSONDepth([]byte(encoded), maxCommunicateOutputJSONDepth) {
		return nil, fmt.Errorf("exceeds the maximum JSON depth of %d", maxCommunicateOutputJSONDepth)
	}
	decoder := json.NewDecoder(strings.NewReader(encoded))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, errors.New("is not valid JSON")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("contains trailing content")
		}
		return nil, errors.New("contains trailing invalid content")
	}
	output, ok := decoded.(map[string]any)
	if !ok {
		return nil, errors.New("does not decode to an object")
	}
	return output, nil
}

func communicateOutputStringObjectError(reason string) string {
	return "communicate: output is a JSON-looking string and must be passed as an object, not a quoted string; " + reason
}

func isCommunicateOutputSchemaPath(path string) bool {
	return path == "output" || strings.HasPrefix(path, "output/")
}

// NormalizeRetainedReadArgs removes only the semantically empty retained-output
// options that providers commonly materialize. It runs before the registry
// schema gate for repair telemetry and again at the execution boundary so
// direct registry calls and post-hook updatedInput use the default view too.
// Artifact format is deliberately never removed: every explicit artifact
// format must remain available for the handler to reject.
func NormalizeRetainedReadArgs(args map[string]any) (map[string]any, []repair.Change) {
	ref := strings.TrimSpace(tool.StringArg(args, "transcript_ref"))
	jobRef := strings.HasPrefix(ref, "job:")
	artifactRef := strings.HasPrefix(ref, "artifact:")
	normalized := make(map[string]any, len(args))
	maps.Copy(normalized, args)
	changes := make([]repair.Change, 0, 5)
	remove := func(field string) {
		delete(normalized, field)
		changes = append(changes, repair.Change{Kind: repair.ChangeNormalizeDefault, Field: field, Detail: "removed neutral default"})
	}
	// Models with strict tool schemas must emit every key, and some write the
	// string "null" for the ones they mean to leave out. That is the same
	// absent-field intent as a JSON null. Two fields keep a "null" string: an
	// artifact ref's format is judged by the handler, and on a job or artifact
	// ref output_match is a regular expression where "null" is a real pattern.
	for _, field := range []string{"format", "range", "expand_turn", "offset_bytes", "output_match", "context_lines"} {
		value, present := normalized[field]
		if !present || !isNullPlaceholder(value) {
			continue
		}
		_, isText := value.(string)
		if (field == "format" && artifactRef) || (field == "output_match" && isText && (jobRef || artifactRef)) {
			continue
		}
		remove(field)
	}
	if !jobRef && !artifactRef {
		// A session ref has no search, so an empty output_match and a zero
		// context_lines are materialized defaults, and offset_bytes 0 is the
		// start of an expansion, the same as no offset. A nonzero offset_bytes
		// or context_lines, or a non-empty output_match, stays for the handler
		// to refuse. expand_turn 0 stays: Turn 0 is a real turn.
		if value, present := normalized["output_match"]; present && value == "" {
			remove("output_match")
		}
		for _, field := range []string{"offset_bytes", "context_lines"} {
			if value, present := normalized[field]; present && isNeutralRetainedInteger(value) {
				remove(field)
			}
		}
		return normalized, changes
	}
	if value, present := normalized["range"]; present && (value == nil || value == "") {
		remove("range")
	}
	if value, present := normalized["expand_turn"]; present && isNeutralRetainedInteger(value) {
		remove("expand_turn")
	}
	if value, present := normalized["output_match"]; present && (value == nil || value == "") {
		remove("output_match")
	}
	if value, present := normalized["context_lines"]; present && (value == nil || (isNeutralRetainedInteger(value) && tool.StringArg(normalized, "output_match") == "")) {
		remove("context_lines")
	}
	if jobRef {
		if value, present := normalized["format"]; present && isNeutralJobFormat(value) {
			remove("format")
		}
	}
	return normalized, changes
}

// handlerJudgedArgs names the arguments whose explicit presence the tool's
// handler judges, even when empty, so generic repair must not drop them.
// read_transcript rejects every argument its retained ref kind doesn't accept
// (RetainedReadIncompatibleFields), an empty format on an artifact ref included.
func handlerJudgedArgs(toolName string, args map[string]any) []string {
	if toolName != "read_transcript" {
		return nil
	}
	ref := strings.TrimSpace(tool.StringArg(args, "transcript_ref"))
	switch {
	case strings.HasPrefix(ref, "artifact:"):
		return RetainedReadIncompatibleFields("artifact", args)
	case strings.HasPrefix(ref, "job:"):
		return RetainedReadIncompatibleFields("job", args)
	}
	return nil
}

// NormalizeRetainedReadArgsForValidation extends the typed retained-default
// normalization just enough for provider stringified zero defaults to pass the
// registry schema gate. It is used only by read_transcript's registered-tool
// pre-validation hook; preparation retains scalar coercion and its telemetry.
func NormalizeRetainedReadArgsForValidation(args map[string]any) (map[string]any, error) {
	normalized, _ := NormalizeRetainedReadArgs(args)
	ref := strings.TrimSpace(tool.StringArg(normalized, "transcript_ref"))
	if !strings.HasPrefix(ref, "job:") && !strings.HasPrefix(ref, "artifact:") {
		return normalized, nil
	}
	copyNeeded := true
	copyForWrite := func() {
		if !copyNeeded {
			return
		}
		copyNeeded = false
		copyArgs := make(map[string]any, len(normalized))
		maps.Copy(copyArgs, normalized)
		normalized = copyArgs
	}
	remove := func(field string) {
		copyForWrite()
		delete(normalized, field)
	}
	if value, present := normalized["expand_turn"]; present && isNeutralRetainedStringInteger(value) {
		remove("expand_turn")
	}
	if value, present := normalized["context_lines"]; present && isNeutralRetainedStringInteger(value) {
		if tool.StringArg(normalized, "output_match") == "" {
			remove("context_lines")
		} else {
			copyForWrite()
			normalized["context_lines"] = float64(0)
		}
	}
	return normalized, nil
}

// isNullPlaceholder reports a JSON null or the string "null", which models
// with strict schemas write for a field they mean to leave out.
func isNullPlaceholder(value any) bool {
	if value == nil {
		return true
	}
	text, ok := value.(string)
	return ok && strings.EqualFold(strings.TrimSpace(text), "null")
}

func isNeutralRetainedStringInteger(value any) bool {
	s, ok := value.(string)
	if !ok {
		return false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return err == nil && n == 0
}

func isNeutralRetainedInteger(value any) bool {
	switch value := value.(type) {
	case nil:
		return true
	case float64:
		return value == 0
	case float32:
		return value == 0
	case int:
		return value == 0
	case int8:
		return value == 0
	case int16:
		return value == 0
	case int32:
		return value == 0
	case int64:
		return value == 0
	case uint:
		return value == 0
	case uint8:
		return value == 0
	case uint16:
		return value == 0
	case uint32:
		return value == 0
	case uint64:
		return value == 0
	default:
		return false
	}
}

func isNeutralJobFormat(value any) bool {
	if value == nil {
		return true
	}
	format, ok := value.(string)
	return ok && (format == "" || strings.TrimSpace(format) == transcriptview.FormatMarkdown)
}

// unsupportedDelegateWaitOption prevents argument repair from turning an
// explicitly supplied, unsupported wait knob into an omitted field. That
// would otherwise let the delegate handler start work while the caller still
// believes it requested a wait.
func unsupportedDelegateWaitOption(toolName string, args map[string]any) string {
	if toolName != "delegate" {
		return ""
	}
	for _, field := range []string{"max_wait_ms", "block", "block_timeout_ms", "background"} {
		if _, supplied := args[field]; supplied {
			return fmt.Sprintf("invalid_request: delegate does not support %s; the option was not applied and no delegate was started", field)
		}
	}
	return ""
}

// retiredTaskListShapeError prevents argument repair from silently turning
// an old action-shaped task_list call into a bare view. Repair would
// otherwise drop the retired action/tasks/updates keys, validate the empty
// remainder, and return the list — while the model believes its mutations
// were applied. Naming the retired shape gets the model to the new contract
// in one retry instead.
func retiredTaskListShapeError(toolName string, args map[string]any) string {
	if toolName != "task_list" {
		return ""
	}
	var retired []string
	for _, key := range []string{"action", "tasks", "updates"} {
		if _, supplied := args[key]; supplied {
			retired = append(retired, key)
		}
	}
	if len(retired) == 0 {
		return ""
	}
	return fmt.Sprintf("invalid_request: task_list no longer takes %s; the call was not applied. Use {\"add\": [...]} to add tasks, {\"update\": [{\"id\": N, ...}]} to change them (omit status to leave it unchanged), or {} to view the list — all in one call.",
		strings.Join(retired, ", "))
}

// retiredResultToolShapeError prevents argument repair from silently dropping
// the retired end_turn field (which would turn end_turn=false into send_and_end_turn).
func retiredResultToolShapeError(toolName, resultToolName string, parameters, args map[string]any) string {
	if toolName != resultToolName {
		return ""
	}
	if _, supplied := args["end_turn"]; !supplied {
		return ""
	}
	awaitClause := ""
	if props, ok := parameters["properties"].(map[string]any); ok {
		if nextProp, ok := props["next"].(map[string]any); ok {
			if tool.SchemaEnumContains(nextProp["enum"], tool.CommunicateNextSendAndAwaitAnswer) {
				awaitClause = fmt.Sprintf(", next=%q to stop and wait on your partner's answer", tool.CommunicateNextSendAndAwaitAnswer)
			}
		}
	}
	return fmt.Sprintf("invalid_request: %s no longer takes end_turn; the call was not applied. Pass next=%q (default) to deliver and finish%s, next=%q for an update while keeping working, or next=%q with a brief wait/ack note to yield quietly.",
		toolName, tool.CommunicateNextSendAndEndTurn, awaitClause, tool.CommunicateNextSendAndContinue, tool.CommunicateNextLogQuietlyAndEndTurn)
}

func RetainedReadIncompatibleFields(refKind string, args map[string]any) []string {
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

// RegisterModelListTool registers the read-only model_list tool backed by the
// snapshot returned by snapshot on each call.
func RegisterModelListTool(reg *tool.Registry, snapshot func() *modelavailability.Snapshot) error {
	return reg.Register(tool.RegisteredTool{
		Definition: tool.DefModelList(), ReadOnly: true,
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			cursor, _ := args["cursor"].(string)
			// Zero leaves a bound unspecified, for Page to fill from the
			// cursor or the defaults.
			count, bytes := 0, 0
			if n, ok := args["max_count"].(float64); ok && n > 0 {
				count = int(n)
			}
			if n, ok := args["max_bytes"].(float64); ok && n > 0 {
				bytes = int(n)
			}
			if count > modelavailability.DefaultInlineMaxCount || bytes > modelavailability.DefaultInlineMaxBytes {
				return nil, errors.New("page bounds exceed contract")
			}
			page, err := snapshot().Page(cursor, count, bytes)
			if err != nil {
				// A non-nil value beside an error is rendered instead of the
				// error, so the model would see an empty page.
				return nil, err
			}
			return page, nil
		},
	})
}

// EnforceModelListJSONLimits guarantees model_list's registered limit can carry
// its documented inline byte contract without truncation.
func EnforceModelListJSONLimits(reg *tool.Registry) {
	if reg == nil {
		return
	}
	registered := reg.Get("model_list")
	if registered == nil {
		return
	}

	override := schema.ToolOutputLimit{Strategy: registered.Limit.Strategy}
	if registered.Limit.MaxChars < modelavailability.DefaultInlineMaxBytes {
		override.MaxChars = modelavailability.DefaultInlineMaxBytes
	}
	if registered.Limit.MaxLines > 0 && registered.Limit.MaxLines <= modelavailability.DefaultInlineMaxBytes {
		override.MaxLines = modelavailability.DefaultInlineMaxBytes + 1
	}
	if override.MaxChars == 0 && override.MaxLines == 0 {
		return
	}
	reg.OverrideLimits(map[string]schema.ToolOutputLimit{"model_list": override})
}

// ErrWaitRefused marks a call refused because its only purpose is to wait. The
// runtime offers no wait primitive: an agent with nothing else to do ends its
// turn and the completion wakes it.
var ErrWaitRefused = errors.New("wait-shaped call")

// WaitRefusalError is the refusal's error. Its text follows the breaker's park
// convention (tool.ParkPrefix), which other layers count refusals by.
type WaitRefusalError struct{ text string }

func (e WaitRefusalError) Error() string        { return tool.ParkPrefix + e.text }
func (e WaitRefusalError) Is(target error) bool { return target == ErrWaitRefused }

// WaitRefusal formats a wait-shaped refusal error naming resultTool.
func WaitRefusal(what, resultTool string) error {
	return WaitRefusalError{text: what + " " + tool.EndTurnToWait(resultTool)}
}

// RefuseRepeatedJobStatus turns a job_status result into a refusal when state
// repeats target's previous news-free poll state. Non-state results pass
// through unchanged.
func RefuseRepeatedJobStatus(polls *supervision.JobStatusPolls, target, state, resultTool string, value any, err error) (any, error) {
	if err != nil {
		return value, err
	}
	if _, ok := value.(tool.StateResult); !ok {
		return value, nil
	}
	if polls.RepeatsWithoutNews(target, state) {
		return "", WaitRefusal(target+" is still running and its status and phase have not changed since your last job_status call.", resultTool)
	}
	return value, nil
}

// RefuseSleepOnlyShell refuses a shell command that only sleeps.
func RefuseSleepOnlyShell(command, resultTool string) error {
	if !shelltool.IsSleepOnlyCommand(command) {
		return nil
	}
	return WaitRefusal("this command only sleeps, and it was not run. Run the work you are waiting for as a background job, then do other work or stop.", resultTool)
}
