package agent

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/sandbox"
)

// codeFSMaxReadBytes caps one fs read's raw size: a host response must fit a
// single wire frame, so a larger file refuses with EFBIG before reading.
const codeFSMaxReadBytes = 2 << 20

const (
	codeFSMaxReaddirEntries   = 10000
	codeFSMaxReaddirNameBytes = 2 << 20
)

// codeFSClass maps each fs op onto the canonical tool class its admission
// rides on, so sandbox ceilings and tool authorization apply exactly like the
// file tools. An empty class needs no tool admission (process facts only).
func codeFSClass(op string) string {
	switch op {
	case "readFile", "stat", "lstat", "exists", "realpath":
		return "read_file"
	case "readdir":
		return "list_dir"
	case "cwd":
		return ""
	}
	return ""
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
// sees err.code (ENOENT, ENOTDIR, EACCES, ...); sandbox denials become EACCES.
func fsHostErr(op, path string, err error) error {
	if err == nil {
		return nil
	}
	if _, denied := sandbox.AsDenied(err); denied {
		return &codemode.FSHostError{Code: "EACCES", Message: "EACCES: " + err.Error()}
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

func latin1String(data []byte) string {
	var b strings.Builder
	b.Grow(len(data))
	for _, c := range data {
		b.WriteRune(rune(c))
	}
	return b.String()
}

// FSOp executes one confined Node fs operation from a run_code cell. Reads
// answer raw un-numbered content through the session's current execution
// environment and track on the read-before-write rail exactly like the
// read_file tool, so an fs read clears edit_file's blind-write warning and
// vice versa.
func (h *sessionCodeBridgeHost) FSOp(ctx context.Context, req codemodewire.FSCallPayload) (any, error) {
	s := h.session
	if s == nil {
		return nil, &codemode.FSHostError{Code: "EACCES", Message: "EACCES: session unavailable for fs." + req.Op}
	}
	class := codeFSClass(req.Op)
	if req.Op != "cwd" && class == "" {
		return nil, &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: unknown fs operation " + req.Op}
	}
	path := strings.TrimSpace(req.Path)

	if err := s.abortIfClosing(ctx); err != nil {
		return nil, &codemode.FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + err.Error()}
	}
	if class != "" && (s.reg == nil || s.reg.Get(class) == nil) {
		return nil, &codemode.FSHostError{Code: "EACCES", Message: "EACCES: " + class + " is not authorized in this session, so fs." + req.Op + " is unavailable"}
	}

	intent := "fs." + req.Op
	if path != "" {
		intent += " " + path
	}
	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		CellID:      h.cellID,
		Kind:        "tool",
		Name:        class,
		Intent:      intent,
		Status:      "started",
	})

	val, opErr := s.execFSOp(ctx, req, class, path)

	endStatus := "completed"
	if opErr != nil {
		endStatus = "error"
	}
	s.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		CellID:      h.cellID,
		Kind:        "tool",
		Name:        class,
		Intent:      intent,
		Status:      endStatus,
	})
	return val, opErr
}

// execFSOp performs req's filesystem operation on the session's current
// environment, tracking reads on the read-before-write guard.
func (s *Session) execFSOp(ctx context.Context, req codemodewire.FSCallPayload, class, path string) (any, error) {
	env := s.currentEnv()
	guard := s.fileReadGuard(env)
	enc := strings.ToLower(strings.TrimSpace(req.Encoding))

	switch req.Op {
	case "readFile":
		// Refuse past the response-frame budget before reading a byte.
		if st, ok := env.(execenv.FileStater); ok {
			if info, err := st.StatPath(path); err == nil && info.Size > codeFSMaxReadBytes {
				return nil, &codemode.FSHostError{
					Code:    "EFBIG",
					Message: fmt.Sprintf("EFBIG: file is %d bytes; in-cell fs reads cap at %d — read it via the read_file or shell tool instead", info.Size, codeFSMaxReadBytes),
				}
			}
		}
		fm, ok := env.(execenv.FileMutator)
		if !ok {
			return nil, &codemode.FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.readFile"}
		}
		var data []byte
		var err error
		if cm, cok := env.(execenv.ContextualFileMutator); cok {
			data, err = cm.ReadFileRawCtx(ctx, path)
		} else {
			data, err = fm.ReadFileRaw(path)
		}
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		// The stat pre-check above can miss a file that grew between stat and
		// read (or an environment without FileStater); refuse here so a reply
		// past the frame budget can never be built.
		if len(data) > codeFSMaxReadBytes {
			return nil, &codemode.FSHostError{
				Code:    "EFBIG",
				Message: fmt.Sprintf("EFBIG: file is %d bytes; in-cell fs reads cap at %d — read it via the read_file or shell tool instead", len(data), codeFSMaxReadBytes),
			}
		}
		guard.TrackRead(path)
		switch enc {
		case "":
			return map[string]any{"dataB64": base64.StdEncoding.EncodeToString(data)}, nil
		case "utf8", "utf-8":
			return map[string]any{"data": string(data)}, nil
		case "base64":
			return map[string]any{"data": base64.StdEncoding.EncodeToString(data)}, nil
		case "hex":
			return map[string]any{"data": hex.EncodeToString(data)}, nil
		case "latin1", "binary", "ascii":
			return map[string]any{"data": latin1String(data)}, nil
		}
		return nil, &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: unsupported encoding '" + req.Encoding + "' (use utf8, base64, hex, latin1, or no encoding for a Buffer)"}

	case "readdir":
		if cerr := ctx.Err(); cerr != nil {
			return nil, &codemode.FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + cerr.Error()}
		}
		entries, err := env.ListDirectory(path, 1)
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		// Bound the listing before allocating per-entry maps: a huge directory
		// fails fast with a pointer at the alternatives instead of
		// materializing every entry first and failing at the frame cap.
		if len(entries) > codeFSMaxReaddirEntries {
			return nil, &codemode.FSHostError{
				Code:    "EFBIG",
				Message: fmt.Sprintf("EFBIG: directory has %d entries; in-cell fs.readdir caps at %d — page through the list_dir or shell tool instead", len(entries), codeFSMaxReaddirEntries),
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
		out := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			out = append(out, map[string]any{
				"name":      e.Name,
				"isDir":     e.IsDir,
				"isSymlink": e.IsSymlink,
				"isRegular": e.IsRegular,
			})
		}
		return map[string]any{"entries": out}, nil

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
		return map[string]any{
			"size":      float64(info.Size),
			"isDir":     info.IsDir,
			"isSymlink": info.IsSymlink,
			"isRegular": info.IsRegular,
			"isExec":    info.IsExec,
			"mtimeMs":   float64(info.ModTime.UnixMilli()),
		}, nil

	case "exists":
		if st, ok := env.(execenv.FileStater); ok {
			if _, err := st.StatPath(path); err == nil {
				return map[string]any{"exists": true}, nil
			}
		}
		return map[string]any{"exists": false}, nil

	case "realpath":
		st, ok := env.(execenv.FileStater)
		if !ok {
			return nil, &codemode.FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.realpath"}
		}
		rp, err := st.RealpathPath(path)
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		return map[string]any{"path": rp}, nil

	case "cwd":
		return map[string]any{"path": env.WorkingDirectory(), "platform": runtime.GOOS}, nil
	}
	return nil, &codemode.FSHostError{Code: "EINVAL", Message: "EINVAL: unknown fs operation " + req.Op}
}
