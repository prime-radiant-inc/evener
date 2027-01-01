package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/llm"
)

type preparedFSWrite struct {
	bytes                 []byte
	appendMode, exclusive bool
	perm                  fs.FileMode
	explicitPerm          bool
}

func prepareFSWrite(req codemodewire.FSCallPayload) (preparedFSWrite, error) {
	if req.Data != "" && req.DataB64 != "" {
		return preparedFSWrite{}, codemode.FSCodeErr("EINVAL", "specify either data or data_base64, not both")
	}
	var data []byte
	if req.DataB64 != "" {
		var err error
		if data, err = base64.StdEncoding.DecodeString(req.DataB64); err != nil {
			return preparedFSWrite{}, codemode.FSCodeErr("EINVAL", "data_base64 is not valid base64")
		}
	} else if req.Encoding == "" || strings.EqualFold(req.Encoding, "utf8") || strings.EqualFold(req.Encoding, "utf-8") {
		data = []byte(req.Data)
	} else {
		return preparedFSWrite{}, codemode.FSCodeErr("EINVAL", "unsupported encoding '"+req.Encoding+"'")
	}
	flag := req.Flag
	if flag == "" {
		if flag = "w"; req.Op == "appendFile" {
			flag = "a"
		}
	}
	switch flag {
	case "w", "w+", "wx", "wx+", "a", "a+", "ax", "ax+":
	default:
		return preparedFSWrite{}, codemode.FSCodeErr("EINVAL", "unsupported fs flag '"+req.Flag+"'")
	}
	perm, explicitPerm, err := parseFSMode(req.Mode, 0o666)
	if err != nil {
		return preparedFSWrite{}, err
	}
	return preparedFSWrite{bytes: data, appendMode: flag[0] == 'a', exclusive: len(flag) >= 2 && flag[1] == 'x', perm: perm, explicitPerm: explicitPerm}, nil
}

func parseFSMode(mode *uint32, defaultPerm fs.FileMode) (fs.FileMode, bool, error) {
	if mode == nil {
		return defaultPerm, false, nil
	}
	if *mode > 0o7777 {
		return 0, false, codemode.FSCodeErr("EINVAL", "mode out of range")
	}
	return fs.FileMode(*mode), true, nil
}

func buildFSHookCall(callID, class, pathKey, path, newPath string, content *string) llm.ToolCallData {
	hookArgs := map[string]any{pathKey: path}
	if content != nil {
		hookArgs["content"] = *content
	}
	if newPath != "" {
		hookArgs["new_path"] = newPath
	}
	rawArgs, _ := json.Marshal(hookArgs)
	return llm.ToolCallData{ID: callID, Name: class, Type: "function", Arguments: rawArgs}
}

func (s *Session) runFSPreHook(ctx context.Context, callID, class, op, pathKey, path string, content *string) (string, bool, llm.ToolCallData, error) {
	hookCall := buildFSHookCall(callID, class, pathKey, path, "", content)
	early, updatedInput := s.runPreToolHooksWithUpdated(ctx, &hookCall, toolexec.PrepareResult{Call: hookCall})
	if early != nil {
		return "", false, hookCall, codemode.FSCodeErr("EACCES", early.Output)
	}
	if len(updatedInput) == 0 {
		return path, false, hookCall, nil
	}
	var updated map[string]any
	if err := json.Unmarshal(hookCall.Arguments, &updated); err != nil {
		return "", false, hookCall, codemode.FSCodeErr("EINVAL", "PreToolUse updatedInput is not a JSON object")
	}
	for k, v := range updated {
		if k == pathKey || (k == "content" && content != nil) {
			continue
		}
		if v != nil {
			return "", false, hookCall, codemode.FSCodeErr("EACCES", "PreToolUse hook imposed range/options on "+class+" that raw fs."+op+" cannot honor; use tools."+class+" instead")
		}
	}
	if raw, ok := updated[pathKey]; ok {
		if path, ok = raw.(string); !ok || strings.TrimSpace(path) == "" {
			return "", false, hookCall, codemode.FSCodeErr("EINVAL", "PreToolUse updatedInput."+pathKey+" must be a non-empty string")
		}
	}
	contentUpdated := false
	if _, hasContentUpdate := updatedInput["content"]; hasContentUpdate && content != nil {
		raw := updated["content"]
		str, ok := raw.(string)
		if !ok {
			return "", false, hookCall, codemode.FSCodeErr("EINVAL", "PreToolUse updatedInput.content must be a string")
		}
		*content = str
		contentUpdated = true
	}
	return path, contentUpdated, hookCall, nil
}

// FSOp executes one confined Node fs operation from a run_code cell with
// tool-class admission, PreToolUse/PostToolUse hooks, and read-rail parity.
func (h *sessionCodeBridgeHost) FSOp(ctx context.Context, req codemode.BridgeFSRequest) (any, error) {
	ticket, _ := req.OrderTicket.(*codemode.NestedCallTicket)
	payload := req.Payload
	s := h.session
	if s == nil {
		return nil, codemode.FSCodeErr("EACCES", "session unavailable for fs."+payload.Op)
	}
	class, known := codemodewire.FSClass(payload.Op)
	if !known {
		return nil, &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: unknown fs operation " + payload.Op}
	}
	// An empty or whitespace-only path names no entry at all: exists answers
	// false and every other op reports it missing, before hooks or any
	// filesystem touch.
	path := payload.Path
	if (payload.Op != "cwd" && strings.TrimSpace(path) == "") || (payload.Op == "rename" && strings.TrimSpace(payload.NewPath) == "") {
		if payload.Op == "exists" {
			return json.RawMessage(`{"exists":false}`), nil
		}
		return nil, codemode.FSHostErr(payload.Op, "", os.ErrNotExist)
	}

	checkFence := func() error {
		hookStopped, cancelErr := h.checkCellFence(ctx, class != "")
		if hookStopped {
			return codemode.FSCodeErr("EACCES", "fs."+payload.Op+" fenced after post-tool hook requested stop")
		}
		if cancelErr != nil {
			return codemode.FSCodeErr("ECANCELED", cancelErr.Error())
		}
		return nil
	}
	if err := checkFence(); err != nil {
		return nil, err
	}
	if class != "" && (s.reg == nil || s.reg.Get(class) == nil) {
		return nil, codemode.FSCodeErr("EACCES", class+" is not authorized in this session, so fs."+payload.Op+" is unavailable")
	}

	var writePrep preparedFSWrite
	isWriteContent := payload.Op == "writeFile" || payload.Op == "appendFile"
	if isWriteContent {
		var err error
		if writePrep, err = prepareFSWrite(payload); err != nil {
			return nil, err
		}
	} else if payload.Op == "mkdir" {
		var err error
		if writePrep.perm, writePrep.explicitPerm, err = parseFSMode(payload.Mode, 0o777); err != nil {
			return nil, err
		}
	}

	if ticket != nil {
		if err := ticket.Await(ctx); err != nil {
			return nil, codemode.FSCodeErr("ECANCELED", err.Error())
		}
	} else if class != "" && h.scheduler != nil {
		isReadOnly := class != "write_file"
		releaseSched, err := h.scheduler.Admit(ctx, isReadOnly)
		if err != nil {
			return nil, codemode.FSCodeErr("ECANCELED", err.Error())
		}
		defer releaseSched()
	}
	if err := checkFence(); err != nil {
		return nil, err
	}
	if class != "" {
		if err := s.admitToolExecution(h.outerCtx()); err != nil {
			return nil, &codemode.FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + err.Error()}
		}
	}

	innerCallID := strings.TrimSpace(req.CallID)
	if innerCallID == "" {
		innerCallID = "code-" + ulid.Make().String()
	}
	dispatchCtx := nestedDispatchContext(ctx, h.outerTurnCtx, h.outerCallID, innerCallID)

	hasPostHooks := class != "" && s.hookRunner != nil && (s.hookRunner.Has(plugin.HookPostToolUse) || s.hookRunner.Has(plugin.HookPostToolUseFailure))
	var call llm.ToolCallData
	if class != "" {
		var preErr error
		call, path, payload.NewPath, preErr = h.runFSOpPreToolHooks(dispatchCtx, innerCallID, class, payload, isWriteContent, &writePrep, hasPostHooks)
		if preErr != nil {
			return nil, preErr
		}
		if err := checkFence(); err != nil {
			return nil, err
		}
	}

	var activity events.CodeCallActivityData
	if class != "" {
		intent := "fs." + payload.Op
		if path != "" {
			intent += " " + path
		}
		activity = events.CodeCallActivityData{
			OuterCallID: h.outerCallID,
			InnerCallID: innerCallID,
			CellID:      h.cellID,
			Kind:        "tool",
			Name:        class,
			Intent:      intent,
			Status:      "started",
		}
		s.emitCodeCallActivity(activity)
	}

	startTime := s.sclock().Now()
	rawVal, opErr := s.execFSOp(ctx, payload, path, writePrep)
	durMS := max(s.sclock().Now().Sub(startTime).Milliseconds(), 0)

	fsErr, hasFSErr := errors.AsType[*codemode.FSHostError](opErr)
	isValidationErr := hasFSErr && fsErr.Code == "EINVAL"
	if hasPostHooks && !isValidationErr {
		execRes := tool.ExecResult{ToolName: class, CallID: innerCallID, DurationMS: durMS, IsError: opErr != nil, Err: opErr}
		if opErr != nil {
			execRes.Output, execRes.FullOutput = opErr.Error(), opErr.Error()
		} else {
			outStr := string(rawVal)
			execRes.Output, execRes.FullOutput = outStr, outStr
		}
		earlyPost, hookStopped, hookStopReason := s.runPostToolHooksWithStatus(dispatchCtx, call, execRes)
		if hookStopped && req.OnHookStop != nil {
			req.OnHookStop(hookStopReason)
		}
		if earlyPost != nil && opErr == nil {
			rawVal = nil
			opErr = codemode.FSCodeErr("EACCES", earlyPost.Output)
		}
	}

	if class != "" {
		activity.Status = "completed"
		activity.DurationMS = durMS
		if opErr != nil {
			activity.Status = "error"
			activity.Error = opErr.Error()
		}
		s.emitCodeCallActivity(activity)
	}
	if opErr != nil {
		return nil, opErr
	}
	return rawVal, nil
}

// runFSOpPreToolHooks runs the PreToolUse hooks for one fs operation, under
// the canonical tool class its admission rides on so a hook sees the same
// input shape a read_file, list_dir, or write_file tool call produces. A deny
// or stop decision refuses the operation with EACCES before the filesystem is
// touched; a hook that rewrites the input can retarget paths or write content,
// while any non-nil extra key (range, filter, or other option raw fs cannot
// apply) is refused with EACCES rather than silently dropped. When no
// PreToolUse hook is registered it skips hook dispatch and only builds the
// ToolCallData when a post-tool hook needs it.
func (h *sessionCodeBridgeHost) runFSOpPreToolHooks(ctx context.Context, innerCallID, class string, req codemodewire.FSCallPayload, isWriteContent bool, writePrep *preparedFSWrite, needCallForPost bool) (llm.ToolCallData, string, string, error) {
	hasPre := h.session.hookRunner != nil && h.session.hookRunner.Has(plugin.HookPreToolUse)
	if !hasPre && !needCallForPost {
		return llm.ToolCallData{}, req.Path, req.NewPath, nil
	}
	pathKey := "file_path"
	if class == "list_dir" {
		pathKey = "path"
	}
	var writeContent string
	var contentPtr *string
	if isWriteContent {
		writeContent = string(writePrep.bytes)
		contentPtr = &writeContent
	}
	if !hasPre {
		call := buildFSHookCall(innerCallID, class, pathKey, req.Path, req.NewPath, contentPtr)
		return call, req.Path, req.NewPath, nil
	}
	path, contentUpdated, call, err := h.session.runFSPreHook(ctx, innerCallID, class, req.Op, pathKey, req.Path, contentPtr)
	if err != nil {
		return call, "", "", err
	}
	if contentUpdated && contentPtr != nil {
		writePrep.bytes = []byte(*contentPtr)
	}
	newPath := req.NewPath
	if req.Op == "rename" {
		newPath, _, _, err = h.session.runFSPreHook(ctx, innerCallID+"-dst", class, req.Op, "file_path", req.NewPath, nil)
		if err != nil {
			return call, "", "", err
		}
		call = buildFSHookCall(innerCallID, class, pathKey, path, newPath, nil)
	}
	return call, path, newPath, nil
}

func (s *Session) execFSWriteOp(env execenv.ExecutionEnvironment, req codemodewire.FSCallPayload, path string, wp preparedFSWrite) (json.RawMessage, error) {
	nm, ok := env.(execenv.NodeFileMutator)
	if !ok {
		return nil, codemode.FSCodeErr("EOPNOTSUPP", "this execution environment does not support fs."+req.Op)
	}
	var warn string
	var err error
	switch req.Op {
	case "writeFile", "appendFile":
		if wp.appendMode {
			existed, wasRead := env.FileExists(path), s.wasFileReadIn(env, path)
			if existed && !wasRead {
				warn = readBeforeWriteWarningMsg
			}
			if err = nm.AppendNodeFile(path, wp.bytes, wp.perm, wp.explicitPerm, wp.exclusive); err == nil {
				if !existed || wasRead {
					s.trackFileChange(path, false)
				} else {
					s.clearSubtreeReadStateIn(env, path)
				}
			}
		} else {
			warn = s.readBeforeWriteWarningIn(env, path)
			if err = nm.WriteNodeFile(path, wp.bytes, wp.perm, wp.explicitPerm, wp.exclusive); err == nil {
				s.trackFileChange(path, false)
			}
		}
	case "mkdir":
		err = nm.MkdirNode(path, wp.perm, wp.explicitPerm, req.Recursive)
	case "unlink", "rm":
		if req.Op == "unlink" {
			err = nm.UnlinkNode(path)
		} else {
			err = nm.RmNode(path, req.Recursive, req.Force)
		}
		if err == nil {
			s.clearSubtreeReadStateIn(env, path)
		}
	case "rename":
		warn = s.readBeforeWriteWarningIn(env, req.NewPath)
		wasSrcRead := s.wasFileReadIn(env, path)
		if err = nm.RenameNode(path, req.NewPath); err == nil {
			s.clearSubtreeReadStateIn(env, path)
			s.clearSubtreeReadStateIn(env, req.NewPath)
			if wasSrcRead {
				s.trackFileChange(req.NewPath, false)
			}
		}
	}
	if err != nil {
		return nil, codemode.FSHostErr(req.Op, path, err)
	}
	if warn != "" {
		return codemode.EncodeFSResult(req.Op, path, map[string]any{"warning": warn})
	}
	return codemode.EncodeFSResult(req.Op, path, map[string]any{})
}

// execFSOp performs req's filesystem operation on the session's current
// environment, tracking reads on the read-before-write guard, and returns the
// pre-encoded JSON result payload.
func (s *Session) execFSOp(ctx context.Context, req codemodewire.FSCallPayload, path string, writePrep preparedFSWrite) (json.RawMessage, error) {
	env := s.currentEnv()
	if env == nil {
		return nil, &codemode.FSHostError{Code: "EACCES", Message: "EACCES: execution environment unavailable for fs." + req.Op}
	}
	switch req.Op {
	case "writeFile", "appendFile", "mkdir", "unlink", "rm", "rename":
		return s.execFSWriteOp(env, req, path, writePrep)
	}
	encoded, err := codemode.FSReadOp(ctx, env, req, path)
	if err != nil {
		return nil, err
	}
	if req.Op == "readFile" {
		s.trackReadFile(path)
	}
	return encoded, nil
}
