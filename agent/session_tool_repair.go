package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"unicode/utf8"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/askargs"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/llm"
)

// maxCommunicateOutputJSONDepth bounds the nested JSON value accepted when a
// provider double-encodes the default communicate output object. The raw
// argument cap bounds bytes; this separate structural bound keeps a compact
// deeply nested value from consuming disproportionate parser resources.
const maxCommunicateOutputJSONDepth = 64

// prepareResult is the outcome of the pre-dispatch repair step. When PrevalErr
// is non-empty, execTool returns it as the tool's error result WITHOUT calling
// ExecuteCall — but still runs the full event/hook lifecycle.
type prepareResult struct {
	Call      llm.ToolCallData
	Changes   []repair.Change
	PrevalErr string
	Err       error
	// RawArgumentsRejected keeps unvalidated bytes out of hook input and
	// prevents a hook from replacing them. It is separate from PrevalErr so an
	// unknown tool can retain its established unknown-tool diagnostic.
	RawArgumentsRejected bool
}

// prepareToolCall heals a tool call before dispatch. t is the resolved tool
// (nil if the name is unknown). visibleNames and requestedVisible are already
// provider-visible names (the caller snapshots the name-map outside s.mu).
// resultToolName is the session's result tool (communicate) — the only tool
// whose default output envelope is eligible for the documented-defaults fill.
// finishReason is the round's stop reason ("" when no model response is in
// play); llm.FinishReasonLength disables JSON repair, since closing a
// truncated string would execute a silently truncated call.
func prepareToolCall(call llm.ToolCallData, t *tool.RegisteredTool, visibleNames []string, requestedVisible, resultToolName, finishReason string) prepareResult {
	res := prepareResult{Call: call}
	if strings.TrimSpace(res.Call.ID) == "" {
		res.Call.ID = tool.SynthesizedCallID()
	}
	if err := tool.ValidateRawArguments([]byte(res.Call.WireArguments())); err != nil {
		res.RawArgumentsRejected = true
		if t != nil {
			res.PrevalErr = err.Error()
			return res
		}
	}
	if t == nil {
		res.PrevalErr = repair.UnknownToolMessage(requestedVisible, visibleNames)
		return res
	}

	args := map[string]any{}
	var pendingJSONChanges []repair.Change
	if len(res.Call.Arguments) > 0 { // raw len, mirroring ExecuteCall (no TrimSpace)
		if err := t.UnmarshalArguments(res.Call.Arguments, &args); err != nil {
			// A length-stopped turn cut the argument stream mid-JSON. Never
			// repair that: closing the open string would execute a silently
			// truncated call (e.g. write half a file). Fail with the real
			// diagnosis instead.
			if finishReason == llm.FinishReasonLength {
				res.PrevalErr = repair.ExplainTruncatedCall(requestedVisible)
				return res
			}
			repaired, c := repair.RepairJSON(res.Call.Arguments)
			args = map[string]any{}
			if err2 := t.UnmarshalArguments(repaired, &args); err2 != nil {
				// Show the model's own bytes and the original parse error
				// (its offset refers to them, not the repaired form).
				res.PrevalErr = repair.ExplainJSONError(requestedVisible, t.Definition.Parameters, err, res.Call.Arguments)
				return res
			}
			// Keep repair changes pending until their repaired arguments are
			// committed below. Every early return through preparation otherwise
			// retains the model's raw bytes and must not claim a repair event.
			pendingJSONChanges = c
		}
	}
	if errText := unsupportedDelegateWaitOption(call.Name, args); errText != "" {
		res.PrevalErr = errText
		return res
	}
	if errText := retiredTaskListShapeError(call.Name, args); errText != "" {
		res.PrevalErr = errText
		return res
	}
	if errText := retiredResultToolShapeError(t.Definition.Name, resultToolName, t.Definition.Parameters, args); errText != "" {
		res.PrevalErr = errText
		return res
	}
	if t.Definition.Name == resultToolName {
		// The retired top-level message spelling must refuse here, before
		// generic repair drops it: a call carrying both message and a different
		// output.message would otherwise deliver the summary in place of the reply.
		if _, ok := args["message"]; ok {
			err := fmt.Errorf("invalid_request: %s uses content, not message", t.Definition.Name)
			res.PrevalErr = err.Error()
			res.Err = err
			return res
		}
	}

	if err := rejectUnavailableDelegateSandboxControls(t.Definition.Name, t.Definition.Parameters, args); err != nil {
		res.PrevalErr = err.Error()
		res.Err = err
		return res
	}
	if t.Definition.Name == "ask_user" {
		normalized, err := askargs.NormalizeAskUserArgs(args)
		if err != nil {
			res.PrevalErr = err.Error()
			return res
		}
		args = normalized
	}
	var retainedReadChanges []repair.Change
	if t.Definition.Name == "read_transcript" {
		args, retainedReadChanges = normalizeRetainedReadArgs(args)
	}
	if t.Definition.Name == "job_watch" {
		if err := refuseJobWatchReceiverArgs(args); err != nil {
			res.PrevalErr = err.Error()
			res.Err = err
			return res
		}
	}
	if t.Definition.Name == "job_status" || t.Definition.Name == "job_stop" {
		// The retired target spelling must refuse here, before generic repair
		// drops it: a call carrying both target and job_id would otherwise run
		// the job_id while the transcript still names the old target.
		if _, ok := args["target"]; ok {
			err := fmt.Errorf("invalid_request: %s uses job_id, not target", t.Definition.Name)
			res.PrevalErr = err.Error()
			res.Err = err
			return res
		}
	}

	// Bound only to the session's unbound result tool with the canonical
	// default output schema: repairs malformed legacy shapes (output:null,
	// JSON-stringified output objects, and output.message without top-level
	// message) without synthesizing or filling optional fields the schema
	// already permits to be omitted. Commit only if validation passes.
	var fillChanges []repair.Change
	var aliasChanges []repair.Change
	promotedOutputString := false
	if envelope, ok := communicateEnvelopeFor(t, resultToolName); ok {
		filled := make(map[string]any, len(args))
		maps.Copy(filled, args)
		// Resolve argument aliases before the envelope fill so a supplied alias
		// (e.g. contents) wins over the output.message fallback.
		aliasChanges = repair.NormalizeAliases(t.Definition.Name, t.Definition.Parameters, filled)
		var err error
		fillChanges, promotedOutputString, err = repairDefaultCommunicateEnvelope(envelope, filled)
		if err != nil {
			res.PrevalErr = communicateOutputStringObjectError(err.Error())
			return res
		}
		args = filled
	}
	// The tool's own normalizer runs before the schema gate, in the same
	// place dispatch runs it, so values it removes (task_list placeholders)
	// are gone before validation or generic repair can judge them. Dispatch
	// runs it again; normalizers are idempotent. A normalizer error is a
	// validation refusal, as at dispatch. read_transcript is the exception:
	// preparation normalizes it above and after repair, recording each change,
	// and its registered normalizer exists for the registry gate alone.
	if t.NormalizeArgs != nil && t.Definition.Name != "read_transcript" {
		normalized, err := t.NormalizeArgs(args)
		if err != nil {
			res.PrevalErr = err.Error()
			return res
		}
		args = normalized
	}
	if t.PreValidate != nil {
		if err := t.PreValidate(args); err != nil {
			res.PrevalErr = err.Error()
			return res
		}
	}

	if err := t.Schema.Validate(args); err != nil {
		// A length stop that cut the stream before any argument byte leaves
		// empty args; on a tool with required parameters that reads as a
		// "missing required field" schema error — the same misdiagnosis the
		// truncation message exists to prevent.
		if finishReason == llm.FinishReasonLength && len(res.Call.Arguments) == 0 {
			res.PrevalErr = repair.ExplainTruncatedCall(requestedVisible)
			return res
		}
		keep := handlerJudgedArgs(t.Definition.Name, args)
		if t.Definition.Name == resultToolName {
			// A supplied output must pass its schema, not disappear as an
			// optional placeholder and turn the call into a quiet yield.
			keep = append(keep, "output")
		}
		healed, c := repair.RepairArgs(t.Definition.Name, t.Definition.Parameters, args, keep...)
		finalErrorArgs := args
		// Scalar repair can turn provider-materialized strings such as
		// expand_turn="0" into their neutral numeric forms. Normalize those
		// newly typed defaults before the final schema gate and dispatch.
		if t.Definition.Name == "read_transcript" {
			var normalizedChanges []repair.Change
			healed, normalizedChanges = normalizeRetainedReadArgs(healed)
			retainedReadChanges = append(retainedReadChanges, normalizedChanges...)
			if len(normalizedChanges) > 0 {
				// finalErrorArgs starts from the first-pass normalized form, so
				// only carry over fields deleted by second-pass retained-read
				// normalization. Generic repair coercions stay unapplied.
				finalErrorArgs = make(map[string]any, len(args))
				maps.Copy(finalErrorArgs, args)
				for _, change := range normalizedChanges {
					delete(finalErrorArgs, change.Field)
				}
			}
		}
		if err2 := t.Schema.Validate(healed); err2 != nil {
			// Retained-read normalization was already applied to args. Preserve
			// that real, applied change in telemetry even when another field
			// remains invalid; failed generic repairs and envelope fills remain
			// deliberately unrecorded.
			if len(retainedReadChanges) > 0 {
				// finalErrorArgs is committed for retained-read normalization even
				// though another field failed. It includes any successful outer
				// JSON repair, so record both applied repair sets together.
				committedChanges := append([]repair.Change(nil), pendingJSONChanges...)
				committedChanges = append(committedChanges, retainedReadChanges...)
				if err := commitPreparedRepairs(&res, finalErrorArgs, committedChanges); err != nil {
					res.PrevalErr = repairCommitError()
					return res
				}
			}
			offendingPath := offendingField(err2)
			res.PrevalErr = repair.ExplainSchemaError(requestedVisible, t.Definition.Parameters, healed, offendingPath, offendingKeywordLocation(err2))
			if promotedOutputString && isCommunicateOutputSchemaPath(offendingPath) {
				res.PrevalErr += "\n" + communicateOutputStringObjectError("the decoded object did not satisfy the communicate output schema")
			}
			return res
		}
		args = healed
		committedChanges := append([]repair.Change(nil), pendingJSONChanges...)
		committedChanges = append(committedChanges, aliasChanges...)
		// The healed form carries the fill (it was validated above), so the
		// fill's changes belong in the record alongside the healing changes.
		committedChanges = append(committedChanges, fillChanges...)
		committedChanges = append(committedChanges, c...)
		committedChanges = append(committedChanges, retainedReadChanges...)
		if err := commitPreparedRepairs(&res, args, committedChanges); err != nil {
			res.PrevalErr = repairCommitError()
			return res
		}
	} else {
		committedChanges := append([]repair.Change(nil), pendingJSONChanges...)
		committedChanges = append(committedChanges, aliasChanges...)
		committedChanges = append(committedChanges, fillChanges...)
		committedChanges = append(committedChanges, retainedReadChanges...)
		if err := commitPreparedRepairs(&res, args, committedChanges); err != nil {
			res.PrevalErr = repairCommitError()
			return res
		}
	}
	return res
}

// commitPreparedRepairs is the only repair commit point: changes and their
// encoded arguments become observable together, or neither does.
func commitPreparedRepairs(res *prepareResult, args map[string]any, changes []repair.Change) error {
	if len(changes) == 0 {
		return nil
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return err
	}
	res.Call.Arguments = encoded
	res.Changes = append([]repair.Change(nil), changes...)
	return nil
}

func repairCommitError() string {
	return "invalid_request: repaired tool arguments could not be encoded as JSON; the call was not applied."
}

// repairDefaultCommunicateEnvelope applies the documented defaults for the one
// canonical communicate output contract. The caller obtains envelope only from
// communicateEnvelopeFor, but this function repeats the equality guard so no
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

// normalizeRetainedReadArgs removes only the semantically empty retained-output
// options that providers commonly materialize. It runs before the registry
// schema gate for repair telemetry and again at the execution boundary so
// direct registry calls and post-hook updatedInput use the default view too.
// Artifact format is deliberately never removed: every explicit artifact
// format must remain available for the handler to reject.
func normalizeRetainedReadArgs(args map[string]any) (map[string]any, []repair.Change) {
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
// (retainedReadIncompatibleFields), an empty format on an artifact ref included.
func handlerJudgedArgs(toolName string, args map[string]any) []string {
	if toolName != "read_transcript" {
		return nil
	}
	ref := strings.TrimSpace(tool.StringArg(args, "transcript_ref"))
	switch {
	case strings.HasPrefix(ref, "artifact:"):
		return retainedReadIncompatibleFields("artifact", args)
	case strings.HasPrefix(ref, "job:"):
		return retainedReadIncompatibleFields("job", args)
	}
	return nil
}

// normalizeRetainedReadArgsForValidation extends the typed retained-default
// normalization just enough for provider stringified zero defaults to pass the
// registry schema gate. It is used only by read_transcript's registered-tool
// pre-validation hook; preparation retains scalar coercion and its telemetry.
func normalizeRetainedReadArgsForValidation(args map[string]any) (map[string]any, error) {
	normalized, _ := normalizeRetainedReadArgs(args)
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

// changeStrings encodes changes as "kind:field:detail" for the telemetry event.
func changeStrings(changes []repair.Change) []string {
	out := make([]string, 0, len(changes))
	for _, c := range changes {
		out = append(out, string(c.Kind)+":"+c.Field+":"+c.Detail)
	}
	return out
}

// offendingField extracts the deepest cause's instance location from a
// jsonschema validation error, as a JSON-Pointer-style path (e.g.
// "updates/0", "questions/0/header"), or "" when it cannot be pinpointed
// (e.g. missing-required at the root, where the instance location is the
// root object itself). ExplainSchemaError walks this path against the schema
// and args to find the real container; it falls back to listing all required
// args when the path is empty.
func offendingField(err error) string {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return ""
	}
	for len(ve.Causes) > 0 {
		ve = ve.Causes[0]
	}
	return strings.Trim(ve.InstanceLocation, "/")
}

// offendingKeywordLocation returns the deepest failing cause's KeywordLocation
// (e.g. "/properties/x/maxLength" for a string that exceeded its limit,
// "/oneOf/0/not" for the delegate pairing rule, or "/oneOf" for a bare
// combinator). ExplainSchemaError derives the keyword name from its last
// segment and uses the full location to tell the oneOf multiple-match shape (a
// bare "/oneOf" with no per-arm causes) from a nested combinator failure whose
// location is deeper. Returns "" when no location can be pinpointed.
func offendingKeywordLocation(err error) string {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return ""
	}
	for len(ve.Causes) > 0 {
		ve = ve.Causes[0]
	}
	return ve.KeywordLocation
}
