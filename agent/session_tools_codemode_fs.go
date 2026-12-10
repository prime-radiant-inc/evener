package agent

import (
	"context"
	"encoding/base64"
	"encoding/hex"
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
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

// codeFSMaxReadBytes caps one fs read's raw size: a host response must fit a
// single wire frame, so a larger file refuses with EFBIG before reading.
const codeFSMaxReadBytes = 2 << 20

const (
	codeFSMaxReaddirEntries   = 10000
	codeFSMaxReaddirNameBytes = 2 << 20
)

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
	case "readFile":
		return "open"
	case "readdir":
		return "scandir"
	case "stat", "lstat", "exists":
		return "stat"
	case "realpath":
		return "realpath"
	}
	return ""
}

// fsHostErr maps one environment failure onto Node's errno shape so the cell
// sees err.code (ENOENT, ENOTDIR, EACCES, ...); sandbox denials become EACCES
// and the whole-file read cap becomes EFBIG.
func fsHostErr(op, path string, err error) error {
	if err == nil {
		return nil
	}
	if _, denied := sandbox.AsDenied(err); denied {
		return &codemode.FSHostError{Code: "EACCES", Message: "EACCES: " + err.Error()}
	}
	if _, limited := errors.AsType[*execenv.ReadLimitError](err); limited {
		return &codemode.FSHostError{Code: "EFBIG", Message: "EFBIG: " + err.Error()}
	}
	verb := fsVerb(op)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return &codemode.FSHostError{Code: "ENOENT", Message: "ENOENT: no such file or directory, " + verb + " '" + path + "'"}
	case errors.Is(err, syscall.ENOTDIR):
		return &codemode.FSHostError{Code: "ENOTDIR", Message: "ENOTDIR: not a directory, " + verb + " '" + path + "'"}
	case errors.Is(err, syscall.EISDIR):
		return &codemode.FSHostError{Code: "EISDIR", Message: "EISDIR: illegal operation on a directory, " + verb + " '" + path + "'"}
	case errors.Is(err, os.ErrPermission):
		return &codemode.FSHostError{Code: "EACCES", Message: "EACCES: permission denied, " + verb + " '" + path + "'"}
	default:
		return &codemode.FSHostError{Code: "EIO", Message: "EIO: " + err.Error()}
	}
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

// utf8String decodes bytes using WHATWG maximal-valid-prefix UTF-8 replacement
// so fs.readFileSync(path, "utf8") matches Buffer.toString("utf8") and produces
// valid UTF-8 before JSON serialization.
func utf8String(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	var b strings.Builder
	b.Grow(len(data))
	for i := 0; i < len(data); {
		c := data[i]
		if c < 0x80 {
			b.WriteByte(c)
			i++
			continue
		}
		var size int
		lo, hi := byte(0x80), byte(0xbf)
		switch {
		case c < 0xc2:
			b.WriteRune(utf8.RuneError)
			i++
			continue
		case c < 0xe0:
			size = 2
		case c < 0xf0:
			size = 3
			switch c {
			case 0xe0:
				lo = 0xa0
			case 0xed:
				hi = 0x9f
			}
		case c < 0xf5:
			size = 4
			switch c {
			case 0xf0:
				lo = 0x90
			case 0xf4:
				hi = 0x8f
			}
		default:
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		k := 1
		bad := false
		for ; k < size; k++ {
			if i+k >= len(data) {
				bad = true
				break
			}
			cb := data[i+k]
			clo, chi := byte(0x80), byte(0xbf)
			if k == 1 {
				clo, chi = lo, hi
			}
			if cb < clo || cb > chi {
				bad = true
				break
			}
		}
		if bad {
			b.WriteRune(utf8.RuneError)
			i += k
			continue
		}
		b.Write(data[i : i+size])
		i += size
	}
	return b.String()
}

// latin1String decodes bytes as Node's latin1/binary — one byte, one code
// point — into UTF-8 text.
func latin1String(data []byte) string {
	var b strings.Builder
	b.Grow(len(data))
	for _, c := range data {
		if c < 0x80 {
			b.WriteByte(c)
		} else {
			b.WriteByte(0xc0 | c>>6)
			b.WriteByte(0x80 | c&0x3f)
		}
	}
	return b.String()
}

// asciiString decodes bytes as Node's ascii: every byte masked to its seven
// low bits.
func asciiString(data []byte) string {
	var b strings.Builder
	b.Grow(len(data))
	for _, c := range data {
		b.WriteByte(c & 0x7f)
	}
	return b.String()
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

// FSOp executes one confined Node fs operation from a run_code cell. Reads
// answer raw un-numbered content through the session's current execution
// environment and track on the read-before-write rail exactly like the
// read_file tool, so an fs read clears edit_file's blind-write warning and
// vice versa. Operations riding on the read_file or list_dir classes run the
// session's PreToolUse hooks first, honoring deny and stop decisions exactly
// like the tool call they stand in for.
func (h *sessionCodeBridgeHost) FSOp(ctx context.Context, req codemode.BridgeFSRequest) (any, error) {
	ticket, _ := req.OrderTicket.(*nestedCallTicket)
	if ticket != nil {
		defer ticket.Release()
	}
	payload := req.Payload
	s := h.session
	if s == nil {
		return nil, &codemode.FSHostError{Code: "EACCES", Message: "EACCES: session unavailable for fs." + payload.Op}
	}
	class, known := codemodewire.FSClass(payload.Op)
	if !known {
		return nil, &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: unknown fs operation " + payload.Op}
	}
	// The path's literal bytes are preserved: leading/trailing spaces are
	// legal filename characters. An empty path names no entry at all: exists
	// answers false and every other op reports it missing, before hooks or
	// any filesystem touch.
	path := payload.Path
	if payload.Op != "cwd" && path == "" {
		if payload.Op == "exists" {
			return json.RawMessage(`{"exists":false}`), nil
		}
		return nil, fsHostErr(payload.Op, "", os.ErrNotExist)
	}

	checkFence := func() error {
		hookStopped, cancelErr := h.checkCellFence(ctx, class != "")
		if hookStopped {
			return &codemode.FSHostError{Code: "EACCES", Message: "EACCES: fs." + payload.Op + " fenced after post-tool hook requested stop"}
		}
		if cancelErr != nil {
			return &codemode.FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + cancelErr.Error()}
		}
		return nil
	}
	if err := checkFence(); err != nil {
		return nil, err
	}
	if class != "" && (s.reg == nil || s.reg.Get(class) == nil) {
		return nil, &codemode.FSHostError{Code: "EACCES", Message: "EACCES: " + class + " is not authorized in this session, so fs." + payload.Op + " is unavailable"}
	}
	if ticket != nil {
		if err := ticket.Await(ctx); err != nil {
			return nil, &codemode.FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + err.Error()}
		}
	} else if class != "" && h.scheduler != nil {
		releaseSched, err := h.scheduler.Admit(ctx, true)
		if err != nil {
			return nil, &codemode.FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + err.Error()}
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
		call, path, preErr = h.runFSOpPreToolHooks(dispatchCtx, innerCallID, class, payload, hasPostHooks)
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
	rawVal, opErr := s.execFSOp(ctx, payload, path)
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
			opErr = &codemode.FSHostError{Code: "EACCES", Message: "EACCES: " + earlyPost.Output}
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

func fsHookArgKey(class string) string {
	if class == "read_file" {
		return "file_path"
	}
	return "path"
}

// runFSOpPreToolHooks runs the PreToolUse hooks for one fs operation, under
// the canonical tool class its admission rides on so a hook sees the same
// input shape a read_file or list_dir tool call produces. A deny or stop
// decision refuses the operation with EACCES before the filesystem is
// touched; a hook that rewrites the input can retarget the path, while any
// non-nil extra key (range, filter, or other option raw fs cannot apply) is
// refused with EACCES rather than silently dropped. When no PreToolUse hook is
// registered it skips hook dispatch and only builds the ToolCallData when a
// post-tool hook needs it.
func (h *sessionCodeBridgeHost) runFSOpPreToolHooks(ctx context.Context, innerCallID, class string, req codemodewire.FSCallPayload, needCallForPost bool) (llm.ToolCallData, string, error) {
	hasPre := h.session.hookRunner != nil && h.session.hookRunner.Has(plugin.HookPreToolUse)
	if !hasPre && !needCallForPost {
		return llm.ToolCallData{}, req.Path, nil
	}
	argKey := fsHookArgKey(class)
	args, _ := json.Marshal(map[string]any{argKey: req.Path})
	call := llm.ToolCallData{ID: innerCallID, Name: class, Type: "function", Arguments: args}
	if !hasPre {
		return call, req.Path, nil
	}
	early, changed := h.session.runPreToolHooks(ctx, &call, prepareResult{Call: call})
	if early != nil {
		return call, "", &codemode.FSHostError{Code: "EACCES", Message: "EACCES: " + early.Output}
	}
	if changed {
		var updated map[string]any
		if err := json.Unmarshal(call.Arguments, &updated); err != nil {
			return call, "", &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: PreToolUse hook produced invalid arguments for " + class}
		}
		for k, v := range updated {
			if k != argKey && v != nil {
				return call, "", &codemode.FSHostError{
					Code:    "EACCES",
					Message: "EACCES: PreToolUse hook imposed range/options on " + class + " that raw fs." + req.Op + " cannot honor; use tools." + class + " instead",
				}
			}
		}
		rewritten, ok := updated[argKey].(string)
		if !ok || rewritten == "" {
			return call, "", &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: PreToolUse hook rewrote " + argKey + " to an invalid or empty value"}
		}
		return call, rewritten, nil
	}
	return call, req.Path, nil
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
func (s *Session) execFSOp(ctx context.Context, req codemodewire.FSCallPayload, path string) (json.RawMessage, error) {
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
		var data []byte
		var err error
		switch reader := env.(type) {
		case execenv.NodeFileReader:
			data, err = reader.ReadFileLiteralCtx(ctx, path)
		case execenv.ContextualFileMutator:
			data, err = reader.ReadFileRawCtx(ctx, path)
		default:
			fm, ok := env.(execenv.FileMutator)
			if !ok {
				return nil, &codemode.FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.readFile"}
			}
			data, err = fm.ReadFileRaw(path)
		}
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
		switch enc {
		case "":
			result = map[string]any{"dataB64": base64.StdEncoding.EncodeToString(data)}
		case "utf8", "utf-8":
			result = map[string]any{"data": utf8String(data)}
		case "base64":
			result = map[string]any{"data": base64.StdEncoding.EncodeToString(data)}
		case "base64url":
			result = map[string]any{"data": base64.RawURLEncoding.EncodeToString(data)}
		case "hex":
			result = map[string]any{"data": hex.EncodeToString(data)}
		case "latin1", "binary":
			result = map[string]any{"data": latin1String(data)}
		case "ascii":
			result = map[string]any{"data": asciiString(data)}
		}
		// The reply must fit a single host-response frame: JSON string escapes
		// can expand text well past the raw cap, so the encoded result is
		// sized before the read is credited anywhere.
		encoded, mErr := encodeFSResult(req.Op, path, result)
		if mErr != nil {
			return nil, mErr
		}
		s.trackLiteralReadFile(path)
		return encoded, nil

	case "readdir":
		enc, encErr := codeFSReaddirEncoding(req.Encoding)
		if encErr != nil {
			return nil, encErr
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, &codemode.FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + cerr.Error()}
		}
		// The budgeted lister is cancellation-aware and entry-capped, so a
		// readerless FIFO or a huge directory cannot deadlock or flood the
		// cell; environments without the budgeted seam fall back to the
		// plain listing.
		var entries []execenv.DirEntry
		var err error
		var budget *execenv.DirListBudget
		var listBudgeted func(context.Context, string, int, *execenv.DirListBudget) ([]execenv.DirEntry, error)
		switch lister := env.(type) {
		case execenv.NodeFileReader:
			listBudgeted = lister.ListDirectoryLiteralWithBudget
		case execenv.DirListBudgeter:
			listBudgeted = lister.ListDirectoryWithBudget
		}
		if listBudgeted != nil {
			budget = execenv.NewDirListBudget(0, codeFSMaxReaddirEntries, 0)
			entries, err = listBudgeted(ctx, path, 1, budget)
		} else {
			entries, err = env.ListDirectory(path, 1)
		}
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		// Bound the listing before serializing entries. Because DirListBudget
		// clamps its retained window at maxListDirWalkEntries (10,000), a
		// truncated walk at the cap probes one entry past it to distinguish an
		// exact-cap directory from an overflowing one.
		overflow := len(entries) > codeFSMaxReaddirEntries
		if !overflow && listBudgeted != nil && budget.TruncatedAt() > 0 {
			probe, pErr := listBudgeted(ctx, path, 1, execenv.NewDirListBudget(codeFSMaxReaddirEntries, 1, 0))
			if pErr != nil {
				return nil, fsHostErr(req.Op, path, pErr)
			}
			overflow = len(probe) > 0
		}
		if overflow {
			return nil, &codemode.FSHostError{
				Code:    "EFBIG",
				Message: fmt.Sprintf("EFBIG: directory exceeds %d entries; in-cell fs.readdir caps at %d — page through the list_dir or shell tool instead", codeFSMaxReaddirEntries, codeFSMaxReaddirEntries),
			}
		}
		nameBytes := 0
		for _, e := range entries {
			nameBytes += len(e.Name)
		}
		if nameBytes > codeFSMaxReaddirNameBytes {
			return nil, &codemode.FSHostError{
				Code:    "EFBIG",
				Message: fmt.Sprintf("EFBIG: directory entry names total %d bytes; in-cell fs.readdir caps at %d — page through the list_dir or shell tool instead", nameBytes, codeFSMaxReaddirNameBytes),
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
		if nfr, ok := env.(execenv.NodeFileReader); ok {
			return encodeFSResult(req.Op, path, map[string]any{"exists": nfr.FileExistsLiteral(path)})
		}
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
