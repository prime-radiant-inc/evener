package codemode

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

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
)

// fsMaxReadBytes caps one fs read's raw size: a host response must fit a
// single wire frame, so a larger file refuses with EFBIG before reading.
const fsMaxReadBytes = 2 << 20

// One below execenv's 10,000 DirListBudget retention clamp so
// NewDirListBudget(0, fsMaxReaddirEntries, 0) keeps limit+1 lookahead
// and detects overflow in a single walk.
const fsMaxReaddirEntries = 9_999

// fsDirent is one readdir entry a run_code cell receives: the name, the
// file type kind bootstrap.js builds its Dirent predicates on, and the
// POSIX-style mode bits (file type | permissions) a Stats surface reports.
type fsDirent struct {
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

// FSCodeErr builds one Node-shaped fs error with the errno prefix the cell
// sees as err.code.
func FSCodeErr(code, msg string) error {
	return &FSHostError{Code: code, Message: code + ": " + msg}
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
		return FSCodeErr("EACCES", err.Error())
	}
	if _, limited := errors.AsType[*execenv.ReadLimitError](err); limited {
		return FSCodeErr("EFBIG", err.Error())
	}
	verb := fsVerb(op)
	for _, m := range fsErrnoMap {
		if errors.Is(err, m.target) {
			return FSCodeErr(m.code, m.desc+", "+verb+" '"+path+"'")
		}
	}
	return FSCodeErr("EIO", err.Error())
}

// fsReadTooBig answers the EFBIG refusal every in-cell read past the raw cap
// shares, pointing at the read_file and shell tools for the oversized bytes.
func fsReadTooBig(size int64) error {
	return &FSHostError{
		Code:    "EFBIG",
		Message: fmt.Sprintf("EFBIG: file is %d bytes; in-cell fs reads cap at %d — read it via the read_file or shell tool instead", size, fsMaxReadBytes),
	}
}

// fsKind names an entry's file type for the cell's Stats and Dirent
// predicates. The stat-reported mode is authoritative when the listing filled
// it; the typed flags cover entries whose listing only classified them.
func fsKind(e execenv.DirEntry) string {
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

// fsModeBits assembles the POSIX st_mode Node's Stats.mode carries: the
// file type bits for kind joined with the permission bits the stat reported.
func fsModeBits(kind string, mode fs.FileMode) uint32 {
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

func fsDirentFrom(e execenv.DirEntry) fsDirent {
	kind := fsKind(e)
	return fsDirent{
		Name: e.Name,
		Kind: kind,
		Mode: fsModeBits(kind, e.Mode),
	}
}

// fsEncoding validates the text encoding one readFile asked for, before
// any filesystem touch. The empty encoding is the Buffer (binary) shape.
func fsEncoding(enc string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(enc))
	switch norm {
	case "", "utf8", "utf-8", "base64", "base64url", "hex", "latin1", "binary", "ascii":
		return norm, nil
	}
	return "", &FSHostError{Code: "EINVAL", Message: "EINVAL: unsupported encoding '" + enc + "' (use utf8, base64, base64url, hex, latin1, binary, ascii, or no encoding for a Buffer)"}
}

func fsReaddirEncoding(enc string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(enc))
	switch norm {
	case "", "utf8", "utf-8", "buffer":
		return norm, nil
	}
	return "", &FSHostError{Code: "EINVAL", Message: "EINVAL: unsupported encoding '" + enc + "' (use utf8 or buffer)"}
}

// FSResult maps one filesystem operation outcome to a pre-encoded JSON reply.
// Environment errors take Node's errno shape, and a result value is marshaled
// once without HTML escaping and checked for a single wire frame with headroom,
// so oversized replies fail before PostToolUse, read tracking, or "completed"
// activity events run.
func FSResult(op, path string, val any, err error) (json.RawMessage, error) {
	if err != nil {
		return nil, fsHostErr(op, path, err)
	}
	encoded, err := codemodewire.MarshalNoEscapeHTML(val)
	if err != nil {
		return nil, fsHostErr(op, path, err)
	}
	if len(encoded)+4096 > codemodewire.MaxFrameBytes {
		return nil, &FSHostError{
			Code:    "EFBIG",
			Message: fmt.Sprintf("EFBIG: fs.%s result encodes to %d bytes, past the %d-byte in-cell reply cap — use the read_file, list_dir, or shell tool instead", op, len(encoded), codemodewire.MaxFrameBytes-4096),
		}
	}
	return json.RawMessage(encoded), nil
}

// FSReadOp performs one read-only fs operation (readFile, readdir, stat,
// lstat, exists, realpath, cwd) on env and returns the pre-encoded JSON
// result payload. Mutation ops are executed by the session host.
func FSReadOp(ctx context.Context, env execenv.ExecutionEnvironment, req codemodewire.FSCallPayload, path string) (json.RawMessage, error) {
	switch req.Op {
	case "readFile":
		enc, encErr := fsEncoding(req.Encoding)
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
				if info.Size > fsMaxReadBytes {
					return nil, fsReadTooBig(info.Size)
				}
			}
		}
		reader, ok := env.(execenv.NodeFileReader)
		if !ok {
			return nil, &FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.readFile"}
		}
		data, err := reader.ReadNodeFileCtx(ctx, path)
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		// The stat pre-check above can miss a file that grew between stat and
		// read (or an environment without FileStater); refuse here so a reply
		// past the read cap can never be built.
		if len(data) > fsMaxReadBytes {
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
		return FSResult(req.Op, path, result, nil)

	case "readdir":
		enc, encErr := fsReaddirEncoding(req.Encoding)
		if encErr != nil {
			return nil, encErr
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, &FSHostError{Code: "ECANCELED", Message: "ECANCELED: " + cerr.Error()}
		}
		lister, ok := env.(execenv.DirListBudgeter)
		if !ok {
			return nil, &FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.readdir"}
		}
		budget := execenv.NewDirListBudget(0, fsMaxReaddirEntries, 0)
		entries, err := lister.ListDirectoryWithBudget(ctx, path, 1, budget)
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		// Bound the listing before serializing entries. With fsMaxReaddirEntries
		// below DirListBudget's 10,000 retention clamp, the single walk's +1
		// lookahead distinguishes exact-cap directories from overflowing ones.
		if len(entries) > fsMaxReaddirEntries || budget.TruncatedAt() > 0 {
			return nil, &FSHostError{
				Code:    "EFBIG",
				Message: fmt.Sprintf("EFBIG: directory exceeds %d entries; in-cell fs.readdir caps at %d — page through the list_dir or shell tool instead", fsMaxReaddirEntries, fsMaxReaddirEntries),
			}
		}
		out := make([]fsDirent, 0, len(entries))
		for _, e := range entries {
			d := fsDirentFrom(e)
			if enc == "buffer" {
				d.Name = base64.StdEncoding.EncodeToString([]byte(e.Name))
			}
			out = append(out, d)
		}
		return FSResult(req.Op, path, map[string]any{"entries": out}, nil)

	case "stat", "lstat":
		st, ok := env.(execenv.FileStater)
		if !ok {
			return nil, &FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs." + req.Op}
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
		kind := fsKind(info)
		return FSResult(req.Op, path, map[string]any{
			"size":    float64(info.Size),
			"mode":    float64(fsModeBits(kind, info.Mode)),
			"kind":    kind,
			"mtimeMs": float64(info.ModTime.UnixMilli()),
		}, nil)

	case "exists":
		return FSResult(req.Op, path, map[string]any{"exists": env.FileExists(path)}, nil)

	case "realpath":
		st, ok := env.(execenv.FileStater)
		if !ok {
			return nil, &FSHostError{Code: "EOPNOTSUPP", Message: "EOPNOTSUPP: this execution environment does not support fs.realpath"}
		}
		rp, err := st.RealpathPath(path)
		if err != nil {
			return nil, fsHostErr(req.Op, path, err)
		}
		return FSResult(req.Op, path, map[string]any{"path": rp}, nil)

	case "cwd":
		return FSResult(req.Op, path, map[string]any{"path": env.WorkingDirectory(), "platform": env.Platform()}, nil)

	default:
		return nil, &FSHostError{Code: "EINVAL", Message: "EINVAL: unknown fs operation " + req.Op}
	}
}
