// Package toolexec owns the preparation shared by every tool-call execution
// path: argument healing, the refusals that must run before generic repair
// can drop a key, and the default communicate output fill. Callers keep
// registry lookup, hooks, dispatch and side effects.
package toolexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/askargs"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/llm"
)

// PrepareResult is the outcome of the pre-dispatch repair step. When PrevalErr
// is non-empty, execTool returns it as the tool's error result WITHOUT calling
// ExecuteCall — but still runs the full event/hook lifecycle.
type PrepareResult struct {
	Call      llm.ToolCallData
	Changes   []repair.Change
	PrevalErr string
	Err       error
	// RawArgumentsRejected keeps unvalidated bytes out of hook input and
	// prevents a hook from replacing them. It is separate from PrevalErr so an
	// unknown tool can retain its established unknown-tool diagnostic.
	RawArgumentsRejected bool
}

// PrepareToolCall heals a tool call before dispatch. t is the resolved tool
// (nil if the name is unknown). visibleNames and requestedVisible are already
// provider-visible names (the caller snapshots the name-map outside s.mu).
// resultToolName is the session's result tool (communicate) — the only tool
// whose default output envelope is eligible for the documented-defaults fill.
// finishReason is the round's stop reason ("" when no model response is in
// play); llm.FinishReasonLength disables JSON repair, since closing a
// truncated string would execute a silently truncated call.
func PrepareToolCall(call llm.ToolCallData, t *tool.RegisteredTool, visibleNames []string, requestedVisible, resultToolName, finishReason string) PrepareResult {
	res := PrepareResult{Call: call}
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

	if err := delegatebox.RejectUnavailableControls(t.Definition.Name, t.Definition.Parameters, args); err != nil {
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
		args, retainedReadChanges = NormalizeRetainedReadArgs(args)
	}
	if t.Definition.Name == "job_watch" {
		if err := watch.RefuseReceiverArgs(args); err != nil {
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
	if envelope, ok := CommunicateEnvelopeFor(t, resultToolName); ok {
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
			healed, normalizedChanges = NormalizeRetainedReadArgs(healed)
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
			var offendingPath string
			res.PrevalErr, offendingPath = ExplainSchemaError(requestedVisible, t.Definition.Parameters, healed, err2)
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
func commitPreparedRepairs(res *PrepareResult, args map[string]any, changes []repair.Change) error {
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

// ChangeStrings encodes changes as "kind:field:detail" for the telemetry event.
func ChangeStrings(changes []repair.Change) []string {
	out := make([]string, 0, len(changes))
	for _, c := range changes {
		out = append(out, string(c.Kind)+":"+c.Field+":"+c.Detail)
	}
	return out
}

// ExplainSchemaError renders err, a schema validation failure of args, for the
// model and returns the message with the deepest failing cause's instance
// location as a JSON-Pointer-style path (e.g. "updates/0",
// "questions/0/header"), or "" when it cannot be pinpointed (e.g.
// missing-required at the root, where the instance location is the root
// object itself). repair.ExplainSchemaError walks that path against the schema
// and args to find the real container and falls back to listing all required
// args when the path is empty; it derives the keyword from the deepest
// cause's keyword location. A non-validation err explains with no location.
func ExplainSchemaError(toolName string, parameters, args map[string]any, err error) (message, offendingPath string) {
	ve := deepestValidationError(err)
	if ve == nil {
		return repair.ExplainSchemaError(toolName, parameters, args, "", ""), ""
	}
	offendingPath = strings.Trim(ve.InstanceLocation, "/")
	return repair.ExplainSchemaError(toolName, parameters, args, offendingPath, ve.KeywordLocation), offendingPath
}

// deepestValidationError returns the deepest failing cause of a jsonschema
// validation error, or nil when err is not one.
func deepestValidationError(err error) *jsonschema.ValidationError {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return nil
	}
	for len(ve.Causes) > 0 {
		ve = ve.Causes[0]
	}
	return ve
}

// ApplyUpdatedToolInput merges a hook's updatedInput map over call's decoded
// arguments using registered's decoder and writes the merged JSON back.
func ApplyUpdatedToolInput(call *llm.ToolCallData, registered tool.RegisteredTool, updated map[string]any) error {
	if call == nil || len(updated) == 0 {
		return nil
	}
	args := map[string]any{}
	if len(call.Arguments) > 0 {
		if err := registered.UnmarshalArguments(call.Arguments, &args); err != nil {
			return err
		}
	}
	maps.Copy(args, updated)
	b, err := json.Marshal(args)
	if err != nil {
		return err
	}
	call.Arguments = json.RawMessage(b)
	return nil
}
