package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

// codeFSMaxReadBytes caps one fs read's raw size: a host response must fit a
// single wire frame, so a larger file refuses with EFBIG before reading.
const codeFSMaxReadBytes = 2 << 20

// One below execenv's 10,000 DirListBudget retention clamp so
// NewDirListBudget(0, codeFSMaxReaddirEntries, 0) keeps limit+1 lookahead
// and detects overflow in a single walk.
const codeFSMaxReaddirEntries = 9_999

// codeFSDirent is one readdir entry a run_code cell receives: the name, the
// file type kind bootstrap.js builds its Dirent predicates on, and the
// POSIX-style mode bits (file type | permissions) a Stats surface reports.
type codeFSDirent struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Mode uint32 `json:"mode"`
}

func fsVerb(op string) string {
	switch op {
	case "readFile", "writeFile", "appendFile":
		return "open"
	case "readdir":
		return "scandir"
	case "stat", "lstat", "exists":
		return "stat"
	case "rm", "unlink":
		return "unlink"
	case "mkdir", "rename", "realpath":
		return op
	}
	return ""
}

func fsCodeErr(code, msg string) error {
	return &codemode.FSHostError{Code: code, Message: code + ": " + msg}
}

var fsErrnoMap = []struct {
	target     error
	code, desc string
}{
	{syscall.ENOTEMPTY, "ENOTEMPTY", "directory not empty"},
	{os.ErrExist, "EEXIST", "file already exists"},
	{os.ErrNotExist, "ENOENT", "no such file or directory"},
	{syscall.ENOTDIR, "ENOTDIR", "not a directory"},
	{syscall.EISDIR, "EISDIR", "illegal operation on a directory"},
	{syscall.EXDEV, "EXDEV", "cross-device link not permitted"},
	{syscall.EROFS, "EROFS", "read-only file system"},
	{syscall.EMLINK, "EMLINK", "too many links"},
	{syscall.EINVAL, "EINVAL", "invalid argument"},
	{syscall.EPERM, "EPERM", "operation not permitted"},
	{os.ErrPermission, "EACCES", "permission denied"},
}

// fsHostErr maps one environment failure onto Node's errno shape so the cell
// sees err.code (ENOENT, ENOTDIR, EACCES, ...); sandbox denials become EACCES
// and the whole-file read cap becomes EFBIG.
func fsHostErr(op, path string, err error) error {
	if err == nil {
		return nil
	}
	if _, denied := sandbox.AsDenied(err); denied {
		return fsCodeErr("EACCES", err.Error())
	}
	if _, limited := errors.AsType[*execenv.ReadLimitError](err); limited {
		return fsCodeErr("EFBIG", err.Error())
	}
	verb := fsVerb(op)
	for _, m := range fsErrnoMap {
		if errors.Is(err, m.target) {
			return fsCodeErr(m.code, m.desc+", "+verb+" '"+path+"'")
		}
	}
	return fsCodeErr("EIO", err.Error())
}

// fsReadTooBig answers the EFBIG refusal every in-cell read past the raw cap
// shares, pointing at the read_file and shell tools for the oversized bytes.
func fsReadTooBig(size int64) error {
	return &codemode.FSHostError{
		Code:    "EFBIG",
		Message: fmt.Sprintf("EFBIG: file is %d bytes; in-cell fs reads cap at %d — read it via the read_file or shell tool instead", size, codeFSMaxReadBytes),
	}
}

// codeFSKind names an entry's file type for the cell's Stats and Dirent
// predicates. The stat-reported mode is authoritative when the listing filled
// it; the typed flags cover entries whose listing only classified them.
func codeFSKind(e execenv.DirEntry) string {
	if e.Mode != 0 {
		switch {
		case e.Mode.IsDir():
			return "dir"
		case e.Mode&os.ModeSymlink != 0:
			return "symlink"
		case e.Mode&os.ModeNamedPipe != 0:
			return "fifo"
		case e.Mode&os.ModeSocket != 0:
			return "socket"
		case e.Mode&os.ModeDevice != 0 && e.Mode&os.ModeCharDevice != 0:
			return "chardev"
		case e.Mode&os.ModeDevice != 0:
			return "blockdev"
		case e.Mode.IsRegular():
			return "file"
		}
		return "other"
	}
	switch {
	case e.IsDir:
		return "dir"
	case e.IsSymlink:
		return "symlink"
	case e.IsRegular:
		return "file"
	}
	return "other"
}

// codeFSModeBits assembles the POSIX st_mode Node's Stats.mode carries: the
// file type bits for kind joined with the permission bits the stat reported.
func codeFSModeBits(kind string, mode fs.FileMode) uint32 {
	var typeBits uint32
	switch kind {
	case "file":
		typeBits = 0o100000
	case "dir":
		typeBits = 0o40000
	case "symlink":
		typeBits = 0o120000
	case "fifo":
		typeBits = 0o10000
	case "socket":
		typeBits = 0o140000
	case "chardev":
		typeBits = 0o20000
	case "blockdev":
		typeBits = 0o60000
	}
	bits := typeBits | uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		bits |= 0o1000
	}
	return bits
}

func codeFSDirentFrom(e execenv.DirEntry) codeFSDirent {
	kind := codeFSKind(e)
	return codeFSDirent{
		Name: e.Name,
		Kind: kind,
		Mode: codeFSModeBits(kind, e.Mode),
	}
}

// codeFSEncoding validates the text encoding one readFile asked for, before
// any filesystem touch. The empty encoding is the Buffer (binary) shape.
func codeFSEncoding(enc string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(enc))
	switch norm {
	case "", "utf8", "utf-8", "base64", "base64url", "hex", "latin1", "binary", "ascii":
		return norm, nil
	}
	return "", &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: unsupported encoding '" + enc + "' (use utf8, base64, base64url, hex, latin1, binary, ascii, or no encoding for a Buffer)"}
}

func codeFSReaddirEncoding(enc string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(enc))
	switch norm {
	case "", "utf8", "utf-8", "buffer":
		return norm, nil
	}
	return "", &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: unsupported encoding '" + enc + "' (use utf8 or buffer)"}
}

type preparedFSWrite struct {
	bytes                 []byte
	appendMode, exclusive bool
	perm                  fs.FileMode
	explicitPerm          bool
}

func prepareFSWrite(req codemodewire.FSCallPayload) (preparedFSWrite, error) {
	if req.Data != "" && req.DataB64 != "" {
		return preparedFSWrite{}, fsCodeErr("EINVAL", "specify either data or data_base64, not both")
	}
	var data []byte
	if req.DataB64 != "" {
		var err error
		if data, err = base64.StdEncoding.DecodeString(req.DataB64); err != nil {
			return preparedFSWrite{}, fsCodeErr("EINVAL", "data_base64 is not valid base64")
		}
	} else if req.Encoding == "" || strings.EqualFold(req.Encoding, "utf8") || strings.EqualFold(req.Encoding, "utf-8") {
		data = []byte(req.Data)
	} else {
		return preparedFSWrite{}, fsCodeErr("EINVAL", "unsupported encoding '"+req.Encoding+"'")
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
		return preparedFSWrite{}, fsCodeErr("EINVAL", "unsupported fs flag '"+req.Flag+"'")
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
		return 0, false, fsCodeErr("EINVAL", "mode out of range")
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
		return "", false, hookCall, fsCodeErr("EACCES", early.Output)
	}
	if len(updatedInput) == 0 {
		return path, false, hookCall, nil
	}
	var updated map[string]any
	if err := json.Unmarshal(hookCall.Arguments, &updated); err != nil {
		return "", false, hookCall, fsCodeErr("EINVAL", "PreToolUse updatedInput is not a JSON object")
	}
	for k, v := range updated {
		if k == pathKey || (k == "content" && content != nil) {
			continue
		}
		if v != nil {
			return "", false, hookCall, fsCodeErr("EACCES", "PreToolUse hook imposed range/options on "+class+" that raw fs."+op+" cannot honor; use tools."+class+" instead")
		}
	}
	if raw, ok := updated[pathKey]; ok {
		if path, ok = raw.(string); !ok || strings.TrimSpace(path) == "" {
			return "", false, hookCall, fsCodeErr("EINVAL", "PreToolUse updatedInput."+pathKey+" must be a non-empty string")
		}
	}
	contentUpdated := false
	if _, hasContentUpdate := updatedInput["content"]; hasContentUpdate && content != nil {
		raw := updated["content"]
		str, ok := raw.(string)
		if !ok {
			return "", false, hookCall, fsCodeErr("EINVAL", "PreToolUse updatedInput.content must be a string")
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
		return nil, fsCodeErr("EACCES", "session unavailable for fs."+payload.Op)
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
		return nil, fsHostErr(payload.Op, "", os.ErrNotExist)
	}

	checkFence := func() error {
		hookStopped, cancelErr := h.checkCellFence(ctx, class != "")
		if hookStopped {
			return fsCodeErr("EACCES", "fs."+payload.Op+" fenced after post-tool hook requested stop")
		}
		if cancelErr != nil {
			return fsCodeErr("ECANCELED", cancelErr.Error())
		}
		return nil
	}
	if err := checkFence(); err != nil {
		return nil, err
	}
	if class != "" && (s.reg == nil || s.reg.Get(class) == nil) {
		return nil, fsCodeErr("EACCES", class+" is not authorized in this session, so fs."+payload.Op+" is unavailable")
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
			return nil, fsCodeErr("ECANCELED", err.Error())
		}
	} else if class != "" && h.scheduler != nil {
		isReadOnly := class != "write_file"
		releaseSched, err := h.scheduler.Admit(ctx, isReadOnly)
		if err != nil {
			return nil, fsCodeErr("ECANCELED", err.Error())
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
			opErr = fsCodeErr("EACCES", earlyPost.Output)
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
		return nil, fsCodeErr("EOPNOTSUPP", "this execution environment does not support fs."+req.Op)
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
		return nil, fsHostErr(req.Op, path, err)
	}
	if warn != "" {
		return encodeFSResult(req.Op, path, map[string]any{"warning": warn})
	}
	return encodeFSResult(req.Op, path, map[string]any{})
}

// encodeFSResult marshals an fs op result once without HTML escaping and
// verifies it fits a single wire frame with headroom, so oversized replies fail
// inside execFSOp with EFBIG before PostToolUse, read tracking, or "completed"
// activity events run.
func encodeFSResult(op, path string, val any) (json.RawMessage, error) {
	encoded, err := codemodewire.MarshalNoEscapeHTML(val)
	if err != nil {
		return nil, fsHostErr(op, path, err)
	}
	if len(encoded)+4096 > codemodewire.MaxFrameBytes {
		return nil, &codemode.FSHostError{
			Code:    "EFBIG",
			Message: fmt.Sprintf("EFBIG: fs.%s result encodes to %d bytes, past the %d-byte in-cell reply cap — use the read_file, list_dir, or shell tool instead", op, len(encoded), codemodewire.MaxFrameBytes-4096),
		}
	}
	return json.RawMessage(encoded), nil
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
	case "readFile":
		enc, encErr := codeFSEncoding(req.Encoding)
		if encErr != nil {
			return nil, encErr
		}
		// Refuse a directory from the stat pre-check, and past the read cap,
		// before reading a byte.
		if st, ok := env.(execenv.FileStater); ok {
			if info, err := st.StatPath(path); err == nil {
				if info.IsDir {
					return nil, fsHostErr(req.Op, path, syscall.EISDIR)
				}
				if info.Size > codeFSMaxReadBytes {
					return nil, fsReadTooBig(info.Size)
				}
			}
		}
		reader, ok := env.(execenv.NodeFileReader)
		if !ok {
			return nil, &codemode.FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.readFile"}
		}
		data, err := reader.ReadNodeFileCtx(ctx, path)
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		// The stat pre-check above can miss a file that grew between stat and
		// read (or an environment without FileStater); refuse here so a reply
		// past the read cap can never be built.
		if len(data) > codeFSMaxReadBytes {
			return nil, fsReadTooBig(int64(len(data)))
		}
		var result map[string]any
		switch {
		case (enc == "utf8" || enc == "utf-8") && utf8.Valid(data):
			result = map[string]any{"data": string(data)}
		case enc == "base64":
			result = map[string]any{"data": base64.StdEncoding.EncodeToString(data)}
		default:
			result = map[string]any{"dataB64": base64.StdEncoding.EncodeToString(data)}
		}
		// The reply must fit a single host-response frame: JSON string escapes
		// can expand text well past the raw cap, so the encoded result is
		// sized before the read is credited anywhere.
		encoded, mErr := encodeFSResult(req.Op, path, result)
		if mErr != nil {
			return nil, mErr
		}
		s.trackReadFile(path)
		return encoded, nil

	case "writeFile", "appendFile", "mkdir", "unlink", "rm", "rename":
		return s.execFSWriteOp(env, req, path, writePrep)

	case "readdir":
		enc, encErr := codeFSReaddirEncoding(req.Encoding)
		if encErr != nil {
			return nil, encErr
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, &codemode.FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + cerr.Error()}
		}
		lister, ok := env.(execenv.DirListBudgeter)
		if !ok {
			return nil, &codemode.FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.readdir"}
		}
		budget := execenv.NewDirListBudget(0, codeFSMaxReaddirEntries, 0)
		entries, err := lister.ListDirectoryWithBudget(ctx, path, 1, budget)
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		// Bound the listing before serializing entries. With codeFSMaxReaddirEntries
		// below DirListBudget's 10,000 retention clamp, the single walk's +1
		// lookahead distinguishes exact-cap directories from overflowing ones.
		if len(entries) > codeFSMaxReaddirEntries || budget.TruncatedAt() > 0 {
			return nil, &codemode.FSHostError{
				Code:    "EFBIG",
				Message: fmt.Sprintf("EFBIG: directory exceeds %d entries; in-cell fs.readdir caps at %d — page through the list_dir or shell tool instead", codeFSMaxReaddirEntries, codeFSMaxReaddirEntries),
			}
		}
		out := make([]codeFSDirent, 0, len(entries))
		for _, e := range entries {
			d := codeFSDirentFrom(e)
			if enc == "buffer" {
				d.Name = base64.StdEncoding.EncodeToString([]byte(e.Name))
			}
			out = append(out, d)
		}
		return encodeFSResult(req.Op, path, map[string]any{"entries": out})

	case "stat", "lstat":
		st, ok := env.(execenv.FileStater)
		if !ok {
			return nil, &codemode.FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs." + req.Op}
		}
		var info execenv.DirEntry
		var err error
		if req.Op == "stat" {
			info, err = st.StatPath(path)
		} else {
			info, err = st.LstatPath(path)
		}
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		kind := codeFSKind(info)
		return encodeFSResult(req.Op, path, map[string]any{
			"size":    float64(info.Size),
			"mode":    float64(codeFSModeBits(kind, info.Mode)),
			"kind":    kind,
			"mtimeMs": float64(info.ModTime.UnixMilli()),
		})

	case "exists":
		return encodeFSResult(req.Op, path, map[string]any{"exists": env.FileExists(path)})

	case "realpath":
		st, ok := env.(execenv.FileStater)
		if !ok {
			return nil, &codemode.FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.realpath"}
		}
		rp, err := st.RealpathPath(path)
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		return encodeFSResult(req.Op, path, map[string]any{"path": rp})

	case "cwd":
		return encodeFSResult(req.Op, path, map[string]any{"path": env.WorkingDirectory(), "platform": env.Platform()})

	default:
		return nil, &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: unknown fs operation " + req.Op}
	}
}
