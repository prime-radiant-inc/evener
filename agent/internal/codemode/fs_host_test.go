package codemode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
)

func fsReadCall(t *testing.T, env execenv.ExecutionEnvironment, req codemodewire.FSCallPayload) (map[string]any, error) {
	t.Helper()
	raw, err := FSReadOp(context.Background(), env, req, req.Path)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode fs.%s(%q) JSON: %v", req.Op, req.Path, err)
	}
	return m, nil
}

func fsReadErrCode(t *testing.T, env execenv.ExecutionEnvironment, req codemodewire.FSCallPayload) string {
	t.Helper()
	_, err := FSReadOp(context.Background(), env, req, req.Path)
	if err == nil {
		t.Fatalf("fs.%s(%q) succeeded, want an error", req.Op, req.Path)
	}
	var fsErr *FSHostError
	if !errors.As(err, &fsErr) {
		t.Fatalf("fs.%s(%q) err = %T (%v), want *codemode.FSHostError", req.Op, req.Path, err, err)
	}
	return fsErr.Code
}

func fsReadReaddir(t *testing.T, env execenv.ExecutionEnvironment, req codemodewire.FSCallPayload) ([]fsDirent, error) {
	t.Helper()
	raw, err := FSReadOp(context.Background(), env, req, req.Path)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Entries []fsDirent `json:"entries"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode fs.readdir(%q) JSON: %v", req.Path, err)
	}
	return resp.Entries, nil
}

// recordingReadEnv wraps the confined environment and records whether a whole
// raw read reached the reader, so a test can pin that a refusal answered
// before the filesystem read.
type recordingReadEnv struct {
	*execenv.LocalExecutionEnvironment
	readCalls int
	readErr   error
}

func (e *recordingReadEnv) ReadNodeFileCtx(_ context.Context, _ string) ([]byte, error) {
	e.readCalls++
	if e.readErr != nil {
		return nil, e.readErr
	}
	return []byte("recorded"), nil
}

// budgetRecorderEnv records whether readdir went through the context-aware
// budgeted lister.
type budgetRecorderEnv struct {
	*execenv.LocalExecutionEnvironment
	budgetedCalls int
}

func (e *budgetRecorderEnv) ListDirectoryWithBudget(ctx context.Context, path string, depth int, budget *execenv.DirListBudget) ([]execenv.DirEntry, error) {
	e.budgetedCalls++
	return e.LocalExecutionEnvironment.ListDirectoryWithBudget(ctx, path, depth, budget)
}

// platformStubEnv answers a platform the host OS never reports, so a test can
// tell the fs cwd op read it from the environment rather than the runtime.
type platformStubEnv struct {
	*execenv.LocalExecutionEnvironment
}

func (platformStubEnv) Platform() string { return "plan9" }

// TestCodeFSOpReadFileValidatesEncodingBeforeReading pins the encoding
// contract: the codec surface is validated BEFORE the filesystem is touched
// (an unsupported encoding on a missing file answers EINVAL, not ENOENT);
// valid UTF-8 and base64 travel as direct "data" strings while all other
// encodings and invalid-UTF-8 bytes ride as "dataB64" for bootstrap.js's
// single Buffer codec to decode.
func TestCodeFSOpReadFileValidatesEncodingBeforeReading(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	root := env.WorkingDirectory()
	rawBytes := []byte{0x80, 0x41, 0xe9}
	wantB64 := base64.StdEncoding.EncodeToString(rawBytes)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), rawBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if got := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "missing.txt", Encoding: "utf16le"}); got != "EINVAL" {
		t.Fatalf("readFile(missing, utf16le) code = %q, want EINVAL before any read", got)
	}

	// Non-UTF-8/non-base64 encodings ride as raw base64 ("dataB64") for the
	// worker's Buffer.toString(enc) codec to decode.
	for _, enc := range []string{"", "latin1", "binary", "ascii", "hex", "base64url"} {
		res, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: enc})
		if err != nil {
			t.Fatalf("readFile(%q): %v", enc, err)
		}
		if _, hasData := res["data"]; hasData {
			t.Fatalf("readFile(%q) unexpectedly returned direct data field: %#v", enc, res)
		}
		if got, _ := res["dataB64"].(string); got != wantB64 {
			t.Fatalf("readFile(%q) dataB64 = %q, want %q", enc, got, wantB64)
		}
	}

	// base64 rides directly as "data".
	b64Res, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "base64"})
	if err != nil {
		t.Fatalf("readFile(base64): %v", err)
	}
	if got, _ := b64Res["data"].(string); got != wantB64 {
		t.Fatalf("readFile(base64) data = %q, want %q", got, wantB64)
	}

	// Invalid UTF-8 bytes under utf8/utf-8 also fall back to "dataB64" so
	// bootstrap.js's single WHATWG UTF-8 decoder handles replacement.
	utf8Cases := []struct {
		name string
		raw  []byte
	}{
		{name: "trunc3.bin", raw: []byte{0x61, 0xe1, 0x80}},
		{name: "overlong3.bin", raw: []byte{0xe0, 0x80, 0x80}},
		{name: "surrogate.bin", raw: []byte{0xed, 0xa0, 0x80}},
		{name: "trunc4_ascii.bin", raw: []byte{0xf0, 0x90, 0x80, 0x41}},
	}
	for _, tc := range utf8Cases {
		if err := os.WriteFile(filepath.Join(root, tc.name), tc.raw, 0o644); err != nil {
			t.Fatal(err)
		}
		for _, enc := range []string{"utf8", "utf-8"} {
			res, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: tc.name, Encoding: enc})
			if err != nil {
				t.Fatalf("readFile(%s, %s): %v", tc.name, enc, err)
			}
			if _, hasData := res["data"]; hasData {
				t.Fatalf("readFile(%s, %s) unexpectedly returned data field: %#v", tc.name, enc, res)
			}
			want := base64.StdEncoding.EncodeToString(tc.raw)
			if got, _ := res["dataB64"].(string); got != want {
				t.Fatalf("readFile(%s, %s) dataB64 = %q, want %q", tc.name, enc, got, want)
			}
		}
	}
}

// TestCodeFSOpReadFileRefusesDirectoryWithoutReading pins that a readFile of a
// directory answers EISDIR from the stat pre-check, before the raw read is
// attempted.
func TestCodeFSOpReadFileRefusesDirectoryWithoutReading(t *testing.T) {
	t.Parallel()
	env := &recordingReadEnv{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir())}
	root := env.WorkingDirectory()
	if err := os.MkdirAll(filepath.Join(root, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "adir", Encoding: "utf8"}); got != "EISDIR" {
		t.Fatalf("readFile(dir) code = %q, want EISDIR", got)
	}
	if env.readCalls != 0 {
		t.Fatalf("readFile(dir) reached the raw read %d times, want the stat pre-check to refuse first", env.readCalls)
	}
}

// TestCodeFSOpReadFileMapsReadLimitErrorToEFBIG pins the typed cap mapping: a
// raw read that reports the environment's whole-file read limit surfaces as
// EFBIG to the cell, not a generic I/O error.
func TestCodeFSOpReadFileMapsReadLimitErrorToEFBIG(t *testing.T) {
	t.Parallel()
	env := &recordingReadEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir()),
		readErr:                   &execenv.ReadLimitError{Limit: 1 << 20},
	}
	root := env.WorkingDirectory()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); got != "EFBIG" {
		t.Fatalf("readFile(ReadLimitError) code = %q, want EFBIG", got)
	}
}

// TestCodeFSOpReaddirIsBudgetedAndTyped pins the readdir contract: the walk
// goes through the environment's context-aware budgeted lister, entries
// serialize as typed values carrying the file type kind and real POSIX mode
// bits, an exact-cap directory succeeds completely, and a directory past the
// entry cap fails with EFBIG instead of silently truncating.
func TestCodeFSOpReaddirIsBudgetedAndTyped(t *testing.T) {
	t.Parallel()
	env := &budgetRecorderEnv{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir())}
	root := env.WorkingDirectory()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "f.txt"), 0o644); err != nil {
		t.Fatal(err)
	}

	typed, err := fsReadReaddir(t, env, codemodewire.FSCallPayload{Op: "readdir", Path: "."})
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if env.budgetedCalls == 0 {
		t.Fatal("readdir never went through the budgeted lister")
	}
	byName := map[string]fsDirent{}
	for _, e := range typed {
		byName[e.Name] = e
	}
	f := byName["f.txt"]
	if f.Kind != "file" || f.Mode != 0o100644 {
		t.Fatalf("readdir entry f.txt = %+v, want kind file with st_mode 0100644", f)
	}
	d := byName["sub"]
	if d.Kind != "dir" {
		t.Fatalf("readdir entry sub = %+v, want kind dir", d)
	}

	// A directory with exactly the cap (9,999 entries) succeeds in a single walk.
	big := filepath.Join(root, "bigdir")
	if err := os.MkdirAll(big, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range fsMaxReaddirEntries {
		if err := os.WriteFile(filepath.Join(big, "e"+strconv.Itoa(i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	beforeExact := env.budgetedCalls
	exactEntries, err := fsReadReaddir(t, env, codemodewire.FSCallPayload{Op: "readdir", Path: "bigdir"})
	if err != nil {
		t.Fatalf("readdir(exact-cap dir): %v", err)
	}
	if len(exactEntries) != fsMaxReaddirEntries {
		t.Fatalf("readdir(exact-cap dir) returned %d entries, want %d", len(exactEntries), fsMaxReaddirEntries)
	}
	if calls := env.budgetedCalls - beforeExact; calls != 1 {
		t.Fatalf("readdir(exact-cap dir) invoked budgeted lister %d times, want 1", calls)
	}
	if fsMaxReaddirEntries != 9_999 {
		t.Fatalf("fsMaxReaddirEntries = %d, want 9999 (one below DirListBudget's 10,000 clamp for single-walk lookahead)", fsMaxReaddirEntries)
	}

	// Adding one more entry (10,000 total) crosses the cap and must surface EFBIG
	// in a single walk rather than truncating silently or probing a second time.
	if err := os.WriteFile(filepath.Join(big, "e_overflow"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeOverflow := env.budgetedCalls
	if got := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "readdir", Path: "bigdir"}); got != "EFBIG" {
		t.Fatalf("readdir(over-cap dir) code = %q, want EFBIG", got)
	}
	if calls := env.budgetedCalls - beforeOverflow; calls != 1 {
		t.Fatalf("readdir(over-cap dir) invoked budgeted lister %d times, want 1", calls)
	}
}

// TestCodeFSOpStatReportsModeBits pins that stat/lstat carry the entry's real
// POSIX mode bits and file type kind, so the cell's Stats surface can build
// every Node predicate from them.
func TestCodeFSOpStatReportsModeBits(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	root := env.WorkingDirectory()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "f.txt"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "stat", Path: "f.txt"})
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st["mode"] != float64(0o100644) || st["kind"] != "file" {
		t.Fatalf("stat = %#v, want mode 0100644 and kind file", st)
	}
	lst, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "lstat", Path: "f.txt"})
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if lst["mode"] != float64(0o100644) || lst["kind"] != "file" {
		t.Fatalf("lstat = %#v, want mode 0100644 and kind file", lst)
	}

	// Setuid, setgid, and sticky bits must survive into POSIX Stats.mode.
	if got := fsModeBits("file", 0o755|os.ModeSetuid); got != 0o104755 {
		t.Fatalf("fsModeBits(setuid) = %#o, want 0104755", got)
	}
	if got := fsModeBits("file", 0o755|os.ModeSetgid); got != 0o102755 {
		t.Fatalf("fsModeBits(setgid) = %#o, want 0102755", got)
	}
	stickyDir := filepath.Join(root, "sticky")
	if err := os.Mkdir(stickyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stickyDir, 0o755|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	dst, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "stat", Path: "sticky"})
	if err != nil {
		t.Fatalf("stat(sticky): %v", err)
	}
	if dst["mode"] != float64(0o41755) || dst["kind"] != "dir" {
		t.Fatalf("stat(sticky) = %#v, want mode 041755 and kind dir", dst)
	}
}

// TestCodeFSOpCwdReadsPlatformFromEnv pins that the fs cwd op answers the
// execution environment's platform, not the host binary's GOOS.
func TestCodeFSOpCwdReadsPlatformFromEnv(t *testing.T) {
	t.Parallel()
	env := &platformStubEnv{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir())}

	cwd, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "cwd"})
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if cwd["platform"] != "plan9" {
		t.Fatalf("cwd platform = %#v, want the environment's platform", cwd["platform"])
	}
}

// TestCodeFSOpReadFileReturnsRawUnnumberedContent pins the core ergonomic
// contract: fs.readFileSync returns the file's raw bytes, never read_file's
// numbered rendering, text encodings decode host-side, and no-encoding reads
// answer base64 for the Buffer path.
func TestCodeFSOpReadFileReturnsRawUnnumberedContent(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	root := env.WorkingDirectory()
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	read, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "notes.txt", Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile: %v", err)
	}
	if got, _ := read["data"].(string); got != "alpha\nbeta\n" {
		t.Fatalf("readFile data = %q, want the raw un-numbered content", got)
	}

	bin, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "notes.txt"})
	if err != nil {
		t.Fatalf("readFile (no encoding): %v", err)
	}
	b64, _ := bin["dataB64"].(string)
	raw, decErr := base64.StdEncoding.DecodeString(b64)
	if decErr != nil || string(raw) != "alpha\nbeta\n" {
		t.Fatalf("readFile dataB64 = %q (err=%v), want the raw file bytes", b64, decErr)
	}

	asB64, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "notes.txt", Encoding: "base64"})
	if err != nil {
		t.Fatalf("readFile base64: %v", err)
	}
	if got, _ := asB64["data"].(string); got != base64.StdEncoding.EncodeToString([]byte("alpha\nbeta\n")) {
		t.Fatalf("readFile base64 data = %q", got)
	}

	if code := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "missing.txt", Encoding: "utf8"}); code != "ENOENT" {
		t.Fatalf("readFile(missing) code = %q, want ENOENT", code)
	}
}

// TestCodeFSOpDirectorySurface pins readdir/stat/lstat/realpath/cwd over the
// confined environment.
func TestCodeFSOpDirectorySurface(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	root := env.WorkingDirectory()

	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "f.txt"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	list, err := fsReadReaddir(t, env, codemodewire.FSCallPayload{Op: "readdir", Path: "a"})
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("readdir entries = %#v, want one typed f.txt entry", list)
	}
	if list[0].Name != "f.txt" || list[0].Kind != "file" {
		t.Fatalf("readdir entry = %#v, want a regular f.txt", list[0])
	}

	st, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "stat", Path: "a/f.txt"})
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st["size"] != float64(10) || st["kind"] != "file" {
		t.Fatalf("stat = %#v, want a 10-byte regular file", st)
	}
	for _, dropped := range []string{"isDir", "isSymlink", "isRegular", "isExec"} {
		if _, exists := st[dropped]; exists {
			t.Fatalf("stat JSON unexpectedly includes unread key %q: %#v", dropped, st)
		}
	}
	if mtime, _ := st["mtimeMs"].(float64); mtime <= 0 {
		t.Fatalf("stat mtimeMs = %#v, want a timestamp", st["mtimeMs"])
	}

	if err := os.Symlink("f.txt", filepath.Join(root, "a", "link.txt")); err != nil {
		t.Fatal(err)
	}
	lst, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "lstat", Path: "a/link.txt"})
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if lst["kind"] != "symlink" {
		t.Fatalf("lstat(link) = %#v, want kind=symlink", lst)
	}

	rp, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "realpath", Path: "a/../a/f.txt"})
	if err != nil {
		t.Fatalf("realpath: %v", err)
	}
	wantRealpath, err := filepath.EvalSymlinks(filepath.Join(root, "a", "f.txt"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if got, _ := rp["path"].(string); got != wantRealpath {
		t.Fatalf("realpath = %q, want %q", got, wantRealpath)
	}

	cwd, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "cwd"})
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if cwd["path"] != root || cwd["platform"] != runtime.GOOS {
		t.Fatalf("cwd = %#v, want path=%q platform=%q", cwd, root, runtime.GOOS)
	}

	if runtime.GOOS == "linux" {
		rawDir := filepath.Join(root, "rawbytes")
		if err := os.MkdirAll(rawDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rawName := "\xff\xfe.bin"
		if err := os.WriteFile(filepath.Join(rawDir, rawName), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		bufList, err := fsReadReaddir(t, env, codemodewire.FSCallPayload{Op: "readdir", Path: "rawbytes", Encoding: "buffer"})
		if err != nil {
			t.Fatalf("readdir(encoding=buffer): %v", err)
		}
		wantB64 := base64.StdEncoding.EncodeToString([]byte(rawName))
		if len(bufList) != 1 || bufList[0].Name != wantB64 {
			t.Fatalf("readdir(encoding=buffer) entries = %#v, want single base64 name %q", bufList, wantB64)
		}
	}
}

// TestCodeFSOpErrorsAreNodeShaped pins the errno mapping.
func TestCodeFSOpErrorsAreNodeShaped(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	root := env.WorkingDirectory()
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if code := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "readdir", Path: "plain.txt"}); code != "ENOTDIR" {
		t.Fatalf("readdir(file) code = %q, want ENOTDIR", code)
	}
	if code := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "stat", Path: "missing"}); code != "ENOENT" {
		t.Fatalf("stat(missing) code = %q, want ENOENT", code)
	}
	if code := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "nope", Path: "x"}); code != "EINVAL" {
		t.Fatalf("unknown op code = %q, want EINVAL", code)
	}
}

// TestCodeFSOpRefusesReadsOverTheFrameBudget pins the size ceiling: a file
// whose raw bytes cannot cross a single host-response frame is refused with
// a clear pointer at the alternatives instead of hanging the sync call.
func TestCodeFSOpRefusesReadsOverTheFrameBudget(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	root := env.WorkingDirectory()
	big := make([]byte, 3<<20)
	if err := os.WriteFile(filepath.Join(root, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := FSReadOp(context.Background(), env, codemodewire.FSCallPayload{Op: "readFile", Path: "big.bin"}, "big.bin")
	var fsErr *FSHostError
	if !errors.As(err, &fsErr) {
		t.Fatalf("readFile(3 MiB) err = %T (%v), want FSHostError", err, err)
	}
	if fsErr.Code != "EFBIG" {
		t.Fatalf("readFile(3 MiB) code = %q, want EFBIG", fsErr.Code)
	}
}

// TestCodeFSOpExistsNeverThrows pins Node's existsSync contract: any failure
// answers exists=false.
func TestCodeFSOpExistsNeverThrows(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	root := env.WorkingDirectory()
	if err := os.WriteFile(filepath.Join(root, "here.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "exists", Path: "here.txt"})
	if err != nil || got["exists"] != true {
		t.Fatalf("exists(here) = %#v err=%v", got, err)
	}
	missing, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "exists", Path: "gone.txt"})
	if err != nil || missing["exists"] != false {
		t.Fatalf("exists(gone) = %#v err=%v, want exists=false without error", missing, err)
	}
}

// TestCodeFSOpUnknownEncodingRefused pins the codec surface: only the
// encodings the host decodes are accepted, anything else answers EINVAL.
func TestCodeFSOpUnknownEncodingRefused(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	root := env.WorkingDirectory()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsReadCall(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf16le"}); err == nil {
		t.Fatal("readFile with an unsupported encoding succeeded, want EINVAL")
	} else if code := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf16le"}); code != "EINVAL" {
		t.Fatalf("unsupported encoding code = %q, want EINVAL", code)
	}
	if code := fsReadErrCode(t, env, codemodewire.FSCallPayload{Op: "readdir", Path: ".", Encoding: "utf16le"}); code != "EINVAL" {
		t.Fatalf("unsupported readdir encoding code = %q, want EINVAL", code)
	}
}
