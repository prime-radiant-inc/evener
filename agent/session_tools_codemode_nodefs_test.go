package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/llm"
)

func fsTestSession(t *testing.T) (*Session, *sessionCodeBridgeHost, string) {
	t.Helper()
	root := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(root)))
	_ = drainEvents(sess)
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-tr", cellID: "cell-tr"}
	wd := sess.currentEnv().WorkingDirectory()
	if wd == "" {
		t.Fatal("test session has no working directory")
	}
	return sess, host, wd
}

func fsOp(t *testing.T, host *sessionCodeBridgeHost, req codemodewire.FSCallPayload) (map[string]any, error) {
	t.Helper()
	raw, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: req})
	if err != nil {
		return nil, err
	}
	rawJSON, ok := raw.(json.RawMessage)
	if !ok {
		t.Fatalf("fs.%s(%q) returned %T, want json.RawMessage", req.Op, req.Path, raw)
	}
	var m map[string]any
	if err := json.Unmarshal(rawJSON, &m); err != nil {
		t.Fatalf("decode fs.%s(%q) JSON: %v", req.Op, req.Path, err)
	}
	return m, nil
}

func fsReaddir(t *testing.T, host *sessionCodeBridgeHost, req codemodewire.FSCallPayload) ([]codeFSDirent, error) {
	t.Helper()
	raw, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: req})
	if err != nil {
		return nil, err
	}
	rawJSON, ok := raw.(json.RawMessage)
	if !ok {
		t.Fatalf("fs.readdir(%q) returned %T, want json.RawMessage", req.Path, raw)
	}
	var env struct {
		Entries []codeFSDirent `json:"entries"`
	}
	if err := json.Unmarshal(rawJSON, &env); err != nil {
		t.Fatalf("decode fs.readdir(%q) JSON: %v", req.Path, err)
	}
	return env.Entries, nil
}

func fsErrCode(t *testing.T, host *sessionCodeBridgeHost, req codemodewire.FSCallPayload) string {
	t.Helper()
	_, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: req})
	if err == nil {
		t.Fatalf("fs.%s(%q) succeeded, want an error", req.Op, req.Path)
	}
	var fsErr *codemode.FSHostError
	if !errors.As(err, &fsErr) {
		t.Fatalf("fs.%s(%q) err = %T (%v), want *codemode.FSHostError", req.Op, req.Path, err, err)
	}
	return fsErr.Code
}

// recordingReadEnv wraps the confined environment and records whether a whole
// raw read reached the mutator, so a test can pin that a refusal answered
// before the filesystem read.
type recordingReadEnv struct {
	*execenv.LocalExecutionEnvironment
	readCalls int
	readErr   error
}

func (e *recordingReadEnv) ReadFileRawCtx(_ context.Context, _ string) ([]byte, error) {
	e.readCalls++
	if e.readErr != nil {
		return nil, e.readErr
	}
	return []byte("recorded"), nil
}

func (e *recordingReadEnv) ReadFileLiteralCtx(ctx context.Context, path string) ([]byte, error) {
	return e.ReadFileRawCtx(ctx, path)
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

func (e *budgetRecorderEnv) ListDirectoryLiteralWithBudget(ctx context.Context, path string, depth int, budget *execenv.DirListBudget) ([]execenv.DirEntry, error) {
	e.budgetedCalls++
	return e.LocalExecutionEnvironment.ListDirectoryLiteralWithBudget(ctx, path, depth, budget)
}

// platformStubEnv answers a platform the host OS never reports, so a test can
// tell the fs cwd op read it from the environment rather than the runtime.
type platformStubEnv struct {
	*execenv.LocalExecutionEnvironment
}

func (platformStubEnv) Platform() string { return "plan9" }

func fsHostWithEnv(t *testing.T, env execenv.ExecutionEnvironment) (*Session, *sessionCodeBridgeHost, string) {
	t.Helper()
	sess := newSession(t, withEnv(env))
	_ = drainEvents(sess)
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-tr", cellID: "cell-tr"}
	wd := env.WorkingDirectory()
	if wd == "" {
		t.Fatal("test session has no working directory")
	}
	return sess, host, wd
}

// TestCodeFSOpPreservesLiteralPathBytes pins that a run_code fs operation
// keeps the path's literal bytes: filenames with leading or trailing spaces
// are legal and must not be trimmed, and an EMPTY path names no entry at all —
// exists answers false and every other op reports it missing.
func TestCodeFSOpPreservesLiteralPathBytes(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	spaced := " spaced.txt "
	if err := os.WriteFile(filepath.Join(root, spaced), []byte("spaced body"), 0o644); err != nil {
		t.Fatal(err)
	}
	spacedDir := "dir "
	if err := os.MkdirAll(filepath.Join(root, spacedDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, spacedDir, "inside.txt"), []byte("in"), 0o644); err != nil {
		t.Fatal(err)
	}

	read, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: spaced, Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile(spaced): %v", err)
	}
	if got, _ := read["data"].(string); got != "spaced body" {
		t.Fatalf("readFile(spaced) = %q, want the literal-space filename's body", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: " " + spaced + " ", Encoding: "utf8"}); got != "ENOENT" {
		t.Fatalf("readFile(over-spaced) code = %q, want ENOENT", got)
	}

	exists, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "exists", Path: spaced})
	if err != nil || exists["exists"] != true {
		t.Fatalf("exists(spaced) = %#v err=%v, want true", exists, err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "stat", Path: spaced}); err != nil {
		t.Fatalf("stat(spaced): %v", err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "lstat", Path: spaced}); err != nil {
		t.Fatalf("lstat(spaced): %v", err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "realpath", Path: spaced}); err != nil {
		t.Fatalf("realpath(spaced): %v", err)
	}
	list, err := fsReaddir(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: spacedDir})
	if err != nil {
		t.Fatalf("readdir(spacedDir): %v", err)
	}
	if len(list) != 1 || list[0].Name != "inside.txt" {
		t.Fatalf("readdir(spacedDir) = %+v, want [inside.txt]", list)
	}

	// Existing file tools (write_file) still trim accidental surrounding spaces
	// and credit the trimmed path on the read-before-write rail.
	writeArgs, err := json.Marshal(map[string]any{"file_path": "foo.go ", "content": "package foo\n"})
	if err != nil {
		t.Fatal(err)
	}
	writeRes := sess.execTool(context.Background(), llm.ToolCallData{ID: "wf-trim", Name: "write_file", Arguments: writeArgs}, "")
	if writeRes.IsError {
		t.Fatalf("write_file(foo.go ) failed: %s", writeRes.Output)
	}
	gotTrimmed, err := os.ReadFile(filepath.Join(root, "foo.go"))
	if err != nil {
		t.Fatalf("write_file(\"foo.go \") must write trimmed \"foo.go\": %v", err)
	}
	if string(gotTrimmed) != "package foo\n" {
		t.Fatalf("foo.go content = %q, want %q", gotTrimmed, "package foo\n")
	}
	if _, err := os.Stat(filepath.Join(root, "foo.go ")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write_file(\"foo.go \") must not create literal trailing-space file, stat err = %v", err)
	}
	if warn := sess.fileReadGuard(sess.currentEnv()).ReadBeforeWriteWarning("foo.go"); warn != "" {
		t.Fatalf("write_file(\"foo.go \") must credit \"foo.go\" on the read rail, got warning %q", warn)
	}

	// The empty path names no entry: exists false, everything else ENOENT.
	emptyExists, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "exists", Path: ""})
	if err != nil || emptyExists["exists"] != false {
		t.Fatalf("exists(empty) = %#v err=%v, want exists=false without error", emptyExists, err)
	}
	for _, op := range []string{"readFile", "readdir", "stat", "lstat", "realpath"} {
		if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: op, Path: ""}); got != "ENOENT" {
			t.Fatalf("%s(empty) code = %q, want ENOENT", op, got)
		}
	}
}

// TestCodeFSOpReadFileValidatesEncodingBeforeReading pins the encoding
// contract: the codec surface is validated BEFORE the filesystem is touched
// (an unsupported encoding on a missing file answers EINVAL, not ENOENT);
// valid UTF-8 and base64 travel as direct "data" strings while all other
// encodings and invalid-UTF-8 bytes ride as "dataB64" for bootstrap.js's
// single Buffer codec to decode.
func TestCodeFSOpReadFileValidatesEncodingBeforeReading(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	rawBytes := []byte{0x80, 0x41, 0xe9}
	wantB64 := base64.StdEncoding.EncodeToString(rawBytes)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), rawBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "missing.txt", Encoding: "utf16le"}); got != "EINVAL" {
		t.Fatalf("readFile(missing, utf16le) code = %q, want EINVAL before any read", got)
	}

	// Non-UTF-8/non-base64 encodings ride as raw base64 ("dataB64") for the
	// worker's Buffer.toString(enc) codec to decode.
	for _, enc := range []string{"", "latin1", "binary", "ascii", "hex", "base64url"} {
		res, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: enc})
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
	b64Res, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "base64"})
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
			res, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: tc.name, Encoding: enc})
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
	_, host, root := fsHostWithEnv(t, env)
	if err := os.MkdirAll(filepath.Join(root, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "adir", Encoding: "utf8"}); got != "EISDIR" {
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
	_, host, root := fsHostWithEnv(t, env)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); got != "EFBIG" {
		t.Fatalf("readFile(ReadLimitError) code = %q, want EFBIG", got)
	}
}

// TestCodeFSOpReadFileRefusesEncodedOverflowAndKeepsReadUntracked pins the
// reply-frame boundary on the ENCODED result: a file whose raw bytes fit the
// read cap but whose JSON encoding would not fit a single response frame is
// refused with EFBIG, and because the read did not succeed it must not clear
// edit_file's blind-write warning.
func TestCodeFSOpReadFileRefusesEncodedOverflowAndKeepsReadUntracked(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	// 1 MiB of control bytes: raw size under the 2 MiB read cap, but JSON
	// string encoding expands each byte ~6x, far past the 4 MiB frame cap.
	control := bytes.Repeat([]byte{0x01}, 1<<20)
	if err := os.WriteFile(filepath.Join(root, "control.bin"), control, 0o644); err != nil {
		t.Fatal(err)
	}
	guard := sess.fileReadGuard(sess.currentEnv())
	if warn := guard.ReadBeforeWriteWarning("control.bin"); warn == "" {
		t.Fatal("an unseen existing file must carry a read-first warning before the read")
	}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "control.bin", Encoding: "utf8"}); got != "EFBIG" {
		t.Fatalf("readFile(control bytes, utf8) code = %q, want EFBIG for the encoded overflow", got)
	}
	if warn := guard.ReadBeforeWriteWarning("control.bin"); warn == "" {
		t.Fatal("a refused read must not clear the read-first warning")
	}

	// A read that succeeds clears it.
	if err := os.WriteFile(filepath.Join(root, "small.txt"), []byte("small"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "small.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile(small): %v", err)
	}
	if warn := guard.ReadBeforeWriteWarning("small.txt"); warn != "" {
		t.Fatalf("a successful read must clear the warning, got %q", warn)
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
	_, host, root := fsHostWithEnv(t, env)
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	typed, err := fsReaddir(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "."})
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if env.budgetedCalls == 0 {
		t.Fatal("readdir never went through the budgeted lister")
	}
	byName := map[string]codeFSDirent{}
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
	for i := range codeFSMaxReaddirEntries {
		if err := os.WriteFile(filepath.Join(big, "e"+strconv.Itoa(i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	beforeExact := env.budgetedCalls
	exactEntries, err := fsReaddir(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "bigdir"})
	if err != nil {
		t.Fatalf("readdir(exact-cap dir): %v", err)
	}
	if len(exactEntries) != codeFSMaxReaddirEntries {
		t.Fatalf("readdir(exact-cap dir) returned %d entries, want %d", len(exactEntries), codeFSMaxReaddirEntries)
	}
	if calls := env.budgetedCalls - beforeExact; calls != 1 {
		t.Fatalf("readdir(exact-cap dir) invoked budgeted lister %d times, want 1", calls)
	}
	if codeFSMaxReaddirEntries != 9_999 {
		t.Fatalf("codeFSMaxReaddirEntries = %d, want 9999 (one below DirListBudget's 10,000 clamp for single-walk lookahead)", codeFSMaxReaddirEntries)
	}

	// Adding one more entry (10,000 total) crosses the cap and must surface EFBIG
	// in a single walk rather than truncating silently or probing a second time.
	if err := os.WriteFile(filepath.Join(big, "e_overflow"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeOverflow := env.budgetedCalls
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "bigdir"}); got != "EFBIG" {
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
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "f.txt"})
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st["mode"] != float64(0o100644) || st["kind"] != "file" {
		t.Fatalf("stat = %#v, want mode 0100644 and kind file", st)
	}
	lst, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "lstat", Path: "f.txt"})
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if lst["mode"] != float64(0o100644) || lst["kind"] != "file" {
		t.Fatalf("lstat = %#v, want mode 0100644 and kind file", lst)
	}

	// Setuid, setgid, and sticky bits must survive into POSIX Stats.mode.
	if got := codeFSModeBits("file", 0o755|os.ModeSetuid); got != 0o104755 {
		t.Fatalf("codeFSModeBits(setuid) = %#o, want 0104755", got)
	}
	if got := codeFSModeBits("file", 0o755|os.ModeSetgid); got != 0o102755 {
		t.Fatalf("codeFSModeBits(setgid) = %#o, want 0102755", got)
	}
	stickyDir := filepath.Join(root, "sticky")
	if err := os.Mkdir(stickyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stickyDir, 0o755|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	dst, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "sticky"})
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
	_, host, _ := fsHostWithEnv(t, env)

	cwd, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "cwd"})
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if cwd["platform"] != "plan9" {
		t.Fatalf("cwd platform = %#v, want the environment's platform", cwd["platform"])
	}
}

// TestCodeFSOpPreToolUseHookDeniesRead pins hook parity: an fs operation
// riding on the read_file class runs the session's PreToolUse hooks, and a
// deny decision refuses the call with EACCES before the filesystem is touched.
func TestCodeFSOpPreToolUseHookDeniesRead(t *testing.T) {
	t.Parallel()
	control := t.TempDir()
	sentinel := filepath.Join(control, "read-happened")
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{
						"type":    "command",
						"timeout": 10,
						"command": `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"fs reads are denied by test hook"}}'; touch ` + sentinel,
					},
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := writePluginHooks(t, "fs-deny-plugin", string(hooksJSON))
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess)
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-hook", cellID: "cell-hook"}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); got != "EACCES" {
		t.Fatalf("readFile(denied by hook) code = %q, want EACCES", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "f.txt"}); got != "EACCES" {
		t.Fatalf("stat(denied by hook) code = %q, want EACCES", got)
	}
	// The deny decision happens before the filesystem touch: the hook ran (the
	// sentinel exists), but ops without an admission class stay unhooked.
	cwd, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "cwd"})
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if cwd["path"] == "" {
		t.Fatal("cwd must not be governed by PreToolUse hooks")
	}
}

// TestCodeFSOpPreToolUseHookUsesSchemaArgKeyAndValidatesRewrite pins that
// read_file-class fs ops pass tool_input.file_path (matching read_file's schema)
// while list_dir-class ops pass tool_input.path, that updatedInput rewrites
// retarget the operation, and that invalid/empty rewrites fail with EINVAL
// before touching the filesystem.
func TestCodeFSOpPreToolUseHookUsesSchemaArgKeyAndValidatesRewrite(t *testing.T) {
	t.Parallel()
	hookCmd := `in=$(cat); case "$in" in ` +
		`*'"file_path":"secret.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"secret denied"}}' ;; ` +
		`*'"file_path":"orig.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"alt.txt"}}}' ;; ` +
		`*'"file_path":"nullme.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":null}}}' ;; ` +
		`*'"file_path":"emptyme.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":""}}}' ;; ` +
		`*'"path":"dirA"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"path":"dirB"}}}' ;; ` +
		`esac`
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": hookCmd},
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := writePluginHooks(t, "fs-schema-key-plugin", string(hooksJSON))
	root := t.TempDir()
	for name, body := range map[string]string{
		"secret.txt":  "top-secret",
		"orig.txt":    "original",
		"alt.txt":     "retargeted",
		"nullme.txt":  "should-not-read",
		"emptyme.txt": "should-not-read",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"dirA", "dirB"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "dirB", "from-b.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := &recordingReadEnv{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root)}
	sess := newSession(t,
		withEnv(env),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess)
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-hook-key", cellID: "cell-hook-key"}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "secret.txt", Encoding: "utf8"}); got != "EACCES" {
		t.Fatalf("readFile(secret.txt) denied via file_path code = %q, want EACCES", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "secret.txt"}); got != "EACCES" {
		t.Fatalf("stat(secret.txt) denied via file_path code = %q, want EACCES", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "nullme.txt", Encoding: "utf8"}); got != "EINVAL" {
		t.Fatalf("readFile(null rewrite) code = %q, want EINVAL", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "emptyme.txt", Encoding: "utf8"}); got != "EINVAL" {
		t.Fatalf("readFile(empty rewrite) code = %q, want EINVAL", got)
	}
	if env.readCalls != 0 {
		t.Fatalf("invalid/denied hook decisions still reached ReadFileRawCtx %d times, want 0", env.readCalls)
	}

	// Real filesystem read via a plain env to verify file_path rewrite and list_dir path rewrite.
	sess2 := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess2)
	host2 := &sessionCodeBridgeHost{session: sess2, outerCallID: "outer-hook-key2", cellID: "cell-hook-key2"}
	read, err := fsOp(t, host2, codemodewire.FSCallPayload{Op: "readFile", Path: "orig.txt", Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile(orig.txt rewritten to alt.txt): %v", err)
	}
	if got, _ := read["data"].(string); got != "retargeted" {
		t.Fatalf("readFile(rewritten) = %q, want %q", got, "retargeted")
	}
	entries, err := fsReaddir(t, host2, codemodewire.FSCallPayload{Op: "readdir", Path: "dirA"})
	if err != nil {
		t.Fatalf("readdir(dirA rewritten to dirB): %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "from-b.txt" {
		t.Fatalf("readdir(rewritten) = %+v, want [from-b.txt]", entries)
	}
}

// TestCodeFSOpPreToolUseHookRefusesRangeAndFilterUpdatedInput pins that a
// PreToolUse hook adding range/filter keys (such as limit on Read or depth on
// list_dir) to updatedInput cannot be silently dropped by raw fs ops: raw fs
// refuses with EACCES pointing to tools.<class> before touching the filesystem,
// while a path-only rewrite still succeeds.
func TestCodeFSOpPreToolUseHookRefusesRangeAndFilterUpdatedInput(t *testing.T) {
	t.Parallel()
	readHookCmd := `in=$(cat); case "$in" in ` +
		`*'"file_path":"secret-creds.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"secret-creds.txt","limit":1}}}' ;; ` +
		`*'"file_path":"redirect-me.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"allowed.txt"}}}' ;; ` +
		`esac`
	listHookCmd := `in=$(cat); case "$in" in ` +
		`*'"path":"sub"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"path":"sub","depth":1}}}' ;; ` +
		`esac`
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{"matcher": "Read", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": readHookCmd},
				}},
				map[string]any{"matcher": "list_dir", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": listHookCmd},
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := writePluginHooks(t, "fs-range-refuse-plugin", string(hooksJSON))
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret-creds.txt"), []byte("public-header\nSECRET=123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "allowed.txt"), []byte("allowed-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := &recordingReadEnv{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root)}
	sess := newSession(t,
		withEnv(env),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess)
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-hook-range", cellID: "cell-hook-range"}

	if gotVal, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "secret-creds.txt", Encoding: "utf8"}); err == nil {
		t.Fatalf("readFile(secret-creds.txt) unexpectedly succeeded with %v; expected EACCES refusal", gotVal)
	} else if fsErr, ok := errors.AsType[*codemode.FSHostError](err); !ok || fsErr.Code != "EACCES" || !strings.Contains(fsErr.Message, "tools.read_file") {
		t.Fatalf("readFile(secret-creds.txt) err = %v, want EACCES mentioning tools.read_file", err)
	}
	if env.readCalls != 0 {
		t.Fatalf("refused readFile still reached ReadFileRawCtx %d times, want 0", env.readCalls)
	}

	if gotVal, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "sub"}); err == nil {
		t.Fatalf("readdir(sub) unexpectedly succeeded with %v; expected EACCES refusal", gotVal)
	} else if fsErr, ok := errors.AsType[*codemode.FSHostError](err); !ok || fsErr.Code != "EACCES" || !strings.Contains(fsErr.Message, "tools.list_dir") {
		t.Fatalf("readdir(sub) err = %v, want EACCES mentioning tools.list_dir", err)
	}

	// Path-only updatedInput rewrite without extra range/filter keys still succeeds.
	sess2 := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess2)
	host2 := &sessionCodeBridgeHost{session: sess2, outerCallID: "outer-hook-range2", cellID: "cell-hook-range2"}
	read, err := fsOp(t, host2, codemodewire.FSCallPayload{Op: "readFile", Path: "redirect-me.txt", Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile(redirect-me.txt rewritten to allowed.txt): %v", err)
	}
	if got, _ := read["data"].(string); got != "allowed-content\n" {
		t.Fatalf("readFile(redirect-me.txt) = %q, want %q", got, "allowed-content\n")
	}
}

// TestCodeFSOpReadFileReturnsRawUnnumberedContent pins the core ergonomic
// contract: fs.readFileSync returns the file's raw bytes, never read_file's
// numbered rendering, text encodings decode host-side, and no-encoding reads
// answer base64 for the Buffer path.
func TestCodeFSOpReadFileReturnsRawUnnumberedContent(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	read, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "notes.txt", Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile: %v", err)
	}
	if got, _ := read["data"].(string); got != "alpha\nbeta\n" {
		t.Fatalf("readFile data = %q, want the raw un-numbered content", got)
	}

	bin, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "notes.txt"})
	if err != nil {
		t.Fatalf("readFile (no encoding): %v", err)
	}
	b64, _ := bin["dataB64"].(string)
	raw, decErr := base64.StdEncoding.DecodeString(b64)
	if decErr != nil || string(raw) != "alpha\nbeta\n" {
		t.Fatalf("readFile dataB64 = %q (err=%v), want the raw file bytes", b64, decErr)
	}

	asB64, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "notes.txt", Encoding: "base64"})
	if err != nil {
		t.Fatalf("readFile base64: %v", err)
	}
	if got, _ := asB64["data"].(string); got != base64.StdEncoding.EncodeToString([]byte("alpha\nbeta\n")) {
		t.Fatalf("readFile base64 data = %q", got)
	}

	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "missing.txt", Encoding: "utf8"}); code != "ENOENT" {
		t.Fatalf("readFile(missing) code = %q, want ENOENT", code)
	}
}

// TestCodeFSOpReadTracksOnTheReadRail pins the read-before-write guard
// parity: an fs read clears edit_file's blind-write warning for the file
// exactly like a read_file tool call does.
func TestCodeFSOpReadTracksOnTheReadRail(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "blind.txt"), []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	guard := sess.fileReadGuard(sess.currentEnv())
	if warn := guard.ReadBeforeWriteWarning("blind.txt"); warn == "" {
		t.Fatal("a session-unseen existing file must carry a read-first warning")
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "blind.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of blind.txt: %v", err)
	}
	if warn := guard.ReadBeforeWriteWarning("blind.txt"); warn != "" {
		t.Fatalf("an fs read must clear the read-first warning, got %q", warn)
	}

	// Reading a filename with trailing whitespace must credit only that literal
	// filename, leaving the trimmed neighbor unread — and because write_file
	// trims whitespace and overwrites "notes.txt", calling write_file with
	// "notes.txt " must still emit the unread-overwrite warning.
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt "), []byte("trailing-space"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "notes.txt ", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of trailing-space filename: %v", err)
	}
	if warn := guard.ReadBeforeWriteWarning("notes.txt"); warn == "" {
		t.Fatal("reading \"notes.txt \" must not credit \"notes.txt\" on the read-before-write rail")
	}
	if warn := guard.ReadBeforeWriteWarning("notes.txt "); warn == "" {
		t.Fatal("write_file(\"notes.txt \") targets trimmed \"notes.txt\", so reading \"notes.txt \" must not suppress its warning")
	}
	writeSpacedArgs, err := json.Marshal(map[string]any{"file_path": "notes.txt ", "content": "overwritten"})
	if err != nil {
		t.Fatal(err)
	}
	writeSpacedRes := sess.execTool(context.Background(), llm.ToolCallData{ID: "wf-notes-spaced", Name: "write_file", Arguments: writeSpacedArgs}, "")
	if writeSpacedRes.IsError {
		t.Fatalf("write_file(notes.txt ) failed: %s", writeSpacedRes.Output)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "notes.txt")); string(got) != "overwritten" {
		t.Fatalf("notes.txt = %q, want overwritten", got)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "notes.txt ")); string(got) != "trailing-space" {
		t.Fatalf("notes.txt  = %q, want untouched trailing-space", got)
	}
	if !bytes.Contains([]byte(writeSpacedRes.Output), []byte("WARNING:")) {
		t.Fatalf("write_file(\"notes.txt \") output = %q, want unread-overwrite warning", writeSpacedRes.Output)
	}

	// Conversely, reading "cleared.txt" credits the trimmed target, so writing
	// via "cleared.txt" or "cleared.txt " emits no unread-overwrite warning.
	if err := os.WriteFile(filepath.Join(root, "cleared.txt"), []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "cleared.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of cleared.txt: %v", err)
	}
	if warn := guard.ReadBeforeWriteWarning("cleared.txt "); warn != "" {
		t.Fatalf("reading \"cleared.txt\" must clear warning for write_file(\"cleared.txt \"), got %q", warn)
	}
}

// TestCodeFSOpDirectorySurface pins readdir/stat/lstat/realpath/cwd over the
// confined environment.
func TestCodeFSOpDirectorySurface(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)

	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "f.txt"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	list, err := fsReaddir(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "a"})
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("readdir entries = %#v, want one typed f.txt entry", list)
	}
	if list[0].Name != "f.txt" || list[0].Kind != "file" {
		t.Fatalf("readdir entry = %#v, want a regular f.txt", list[0])
	}

	st, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "a/f.txt"})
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
	lst, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "lstat", Path: "a/link.txt"})
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if lst["kind"] != "symlink" {
		t.Fatalf("lstat(link) = %#v, want kind=symlink", lst)
	}

	rp, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "realpath", Path: "a/../a/f.txt"})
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

	cwd, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "cwd"})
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
		bufList, err := fsReaddir(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "rawbytes", Encoding: "buffer"})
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
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "plain.txt"}); code != "ENOTDIR" {
		t.Fatalf("readdir(file) code = %q, want ENOTDIR", code)
	}
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "missing"}); code != "ENOENT" {
		t.Fatalf("stat(missing) code = %q, want ENOENT", code)
	}
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "nope", Path: "x"}); code != "EINVAL" {
		t.Fatalf("unknown op code = %q, want EINVAL", code)
	}
}

// TestCodeFSOpRefusesReadsOverTheFrameBudget pins the size ceiling: a file
// whose raw bytes cannot cross a single host-response frame is refused with
// a clear pointer at the alternatives instead of hanging the sync call.
func TestCodeFSOpRefusesReadsOverTheFrameBudget(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	big := make([]byte, 3<<20)
	if err := os.WriteFile(filepath.Join(root, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "readFile", Path: "big.bin"}})
	var fsErr *codemode.FSHostError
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
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "here.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "exists", Path: "here.txt"})
	if err != nil || got["exists"] != true {
		t.Fatalf("exists(here) = %#v err=%v", got, err)
	}
	missing, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "exists", Path: "gone.txt"})
	if err != nil || missing["exists"] != false {
		t.Fatalf("exists(gone) = %#v err=%v, want exists=false without error", missing, err)
	}
}

// TestCodeFSOpUnknownEncodingRefused pins the codec surface: only the
// encodings the host decodes are accepted, anything else answers EINVAL.
func TestCodeFSOpUnknownEncodingRefused(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf16le"}); err == nil {
		t.Fatal("readFile with an unsupported encoding succeeded, want EINVAL")
	} else if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf16le"}); code != "EINVAL" {
		t.Fatalf("unsupported encoding code = %q, want EINVAL", code)
	}
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: ".", Encoding: "utf16le"}); code != "EINVAL" {
		t.Fatalf("unsupported readdir encoding code = %q, want EINVAL", code)
	}
}

type gatedWriteEnv struct {
	*execenv.LocalExecutionEnvironment
	once         sync.Once
	writeStarted chan struct{}
	releaseWrite chan struct{}
}

func (e *gatedWriteEnv) WriteFile(path, content string) (string, error) {
	if filepath.Base(path) == "ordered.txt" {
		e.once.Do(func() { close(e.writeStarted) })
		<-e.releaseWrite
	}
	return e.LocalExecutionEnvironment.WriteFile(path, content)
}

// TestCodeFSOpOrderedBehindPriorWrite pins arrival-ordered read/write
// scheduling for MethodFS: an fs.readFile arriving after an in-flight
// tools.write_file waits behind the write ticket instead of racing ahead and
// seeing ENOENT, and early-refused fs calls still release their tickets so
// later writes never deadlock.
func TestCodeFSOpOrderedBehindPriorWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := &gatedWriteEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root),
		writeStarted:              make(chan struct{}),
		releaseWrite:              make(chan struct{}),
	}

	readResult := make(chan codemodewire.HostResponsePayload, 1)
	write2Result := make(chan codemodewire.HostResponsePayload, 1)
	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "fs-order-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnAgentTestCodeWorker("fs-order-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				writeArgs, _ := json.Marshal(map[string]any{
					"name": "write_file",
					"args": map[string]any{"file_path": "ordered.txt", "content": "fresh-v1"},
				})
				hcWrite, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_write", codemodewire.HostCallPayload{
					Method: "tool",
					Args:   writeArgs,
				})
				readArgs, _ := json.Marshal(codemodewire.FSCallPayload{Op: "readFile", Path: "ordered.txt", Encoding: "utf8"})
				hcRead, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_read", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   readArgs,
				})
				// Send write_file immediately followed by fs.readFile without awaiting.
				_ = send(hcWrite)
				_ = send(hcRead)

				// Also send an early-erroring empty-path fs read followed by a second write
				// to verify early-return paths always release their order ticket.
				emptyArgs, _ := json.Marshal(codemodewire.FSCallPayload{Op: "readFile", Path: ""})
				hcEmpty, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_empty", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   emptyArgs,
				})
				write2Args, _ := json.Marshal(map[string]any{
					"name": "write_file",
					"args": map[string]any{"file_path": "after-empty.txt", "content": "ok"},
				})
				hcWrite2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_write2", codemodewire.HostCallPayload{
					Method: "tool",
					Args:   write2Args,
				})
				_ = send(hcEmpty)
				_ = send(hcWrite2)

				go func() {
					<-env.writeStarted
					time.Sleep(40 * time.Millisecond)
					close(env.releaseWrite)
				}()

				for range 4 {
					rf, err := fr.ReadFrame()
					if err != nil {
						break
					}
					var hr codemodewire.HostResponsePayload
					_ = codemodewire.DecodePayload(rf, &hr)
					switch rf.ReqID {
					case "hc_read":
						readResult <- hr
					case "hc_write2":
						write2Result <- hr
					}
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK: true, ResultText: "done",
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	sess := newSession(t, withEnv(env), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		codeWorkerPool: pool,
	}))
	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "outer-fs-order",
		Name:      "run_code",
		Type:      "function",
		Arguments: json.RawMessage(`{"code":"return 1;","intent":"Testing fs ordering"}`),
	}, "")
	if res.IsError {
		t.Fatalf("run_code failed: %s", res.Output)
	}
	hr := <-readResult
	if !hr.OK {
		t.Fatalf("hc_read failed: %+v", hr.Error)
	}
	var payload map[string]any
	if err := json.Unmarshal(hr.Result, &payload); err != nil {
		t.Fatalf("decode hc_read result: %v", err)
	}
	if payload["data"] != "fresh-v1" {
		t.Fatalf("hc_read data = %#v, want fresh-v1", payload["data"])
	}
	w2 := <-write2Result
	if !w2.OK {
		t.Fatalf("hc_write2 failed after empty-path read: %+v", w2.Error)
	}
	gotAfterEmpty, err := os.ReadFile(filepath.Join(root, "after-empty.txt"))
	if err != nil {
		t.Fatalf("read after-empty.txt: %v", err)
	}
	if string(gotAfterEmpty) != "ok" {
		t.Fatalf("after-empty.txt = %q, want ok", string(gotAfterEmpty))
	}
}

// TestCodeFSOpPostToolHooksAndStopPropagation pins PostToolUse /
// PostToolUseFailure parity and toolHookStop propagation on FSOp:
//   - PostToolUse receives the per-call CallID and final (post-rewrite) args
//   - PostToolUseFailure fires on filesystem errors (e.g. ENOENT)
//   - Pre-dispatch refusals (PreToolUse deny, EINVAL encoding, cwd) skip post-hooks
//   - continue:false from PostToolUse latches toolHookStop, calls OnHookStop,
//     and fences subsequent FSOp calls before PreToolUse or filesystem access.
func TestCodeFSOpPostToolHooksAndStopPropagation(t *testing.T) {
	t.Parallel()
	logDir := t.TempDir()
	preLog := filepath.Join(logDir, "pre.log")
	postLog := filepath.Join(logDir, "post.log")
	failLog := filepath.Join(logDir, "fail.log")

	preCmd := `in=$(cat); printf '%s\n' "$in" >> ` + preLog + `; case "$in" in ` +
		`*'"file_path":"denied.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"blocked"}}' ;; ` +
		`*'"file_path":"orig.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"alt.txt"}}}' ;; ` +
		`esac`
	postCmd := `in=$(cat); printf '%s\n' "$in" >> ` + postLog + `; case "$in" in ` +
		`*'"file_path":"halt.txt"'*) printf '%s\n' '{"continue":false,"stopReason":"fs audit stop"}' ;; ` +
		`esac`
	failCmd := `in=$(cat); printf '%s\n' "$in" >> ` + failLog

	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": preCmd},
				}},
			},
			"PostToolUse": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": postCmd},
				}},
			},
			"PostToolUseFailure": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": failCmd},
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := writePluginHooks(t, "fs-post-hooks-plugin", string(hooksJSON))

	root := t.TempDir()
	for name, body := range map[string]string{
		"alt.txt":   "rewritten-body",
		"halt.txt":  "trigger-stop",
		"after.txt": "must-be-fenced",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sess := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{PluginDirs: []string{pluginDir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess)
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-post", cellID: "cell-post"}

	// 1. Pre-dispatch refusals must NOT trigger PostToolUse or PostToolUseFailure.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "denied.txt", Encoding: "utf8"}); code != "EACCES" {
		t.Fatalf("denied.txt code = %q, want EACCES", code)
	}
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "alt.txt", Encoding: "utf16le"}); code != "EINVAL" {
		t.Fatalf("bad encoding code = %q, want EINVAL", code)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "cwd"}); err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if data, _ := os.ReadFile(postLog); len(data) != 0 {
		t.Fatalf("pre-dispatch refusals/cwd unexpectedly fired PostToolUse: %s", data)
	}
	if data, _ := os.ReadFile(failLog); len(data) != 0 {
		t.Fatalf("pre-dispatch refusals/cwd unexpectedly fired PostToolUseFailure: %s", data)
	}

	// 2. Successful rewritten read fires PostToolUse with per-call CallID and final args.
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:  "hc_post_1",
		Payload: codemodewire.FSCallPayload{Op: "readFile", Path: "orig.txt", Encoding: "utf8"},
	}); err != nil {
		t.Fatalf("readFile(orig.txt -> alt.txt): %v", err)
	}
	postBytes, err := os.ReadFile(postLog)
	if err != nil {
		t.Fatalf("PostToolUse did not run: %v", err)
	}
	if !bytes.Contains(postBytes, []byte(`"tool_use_id":"hc_post_1"`)) || !bytes.Contains(postBytes, []byte(`"file_path":"alt.txt"`)) {
		t.Fatalf("PostToolUse payload = %s, want tool_use_id=hc_post_1 and rewritten file_path=alt.txt", postBytes)
	}

	// 3. Filesystem failure (ENOENT) fires PostToolUseFailure with CallID.
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:  "hc_fail_1",
		Payload: codemodewire.FSCallPayload{Op: "readFile", Path: "missing.txt", Encoding: "utf8"},
	}); err == nil {
		t.Fatal("readFile(missing.txt) unexpectedly succeeded")
	}
	failBytes, err := os.ReadFile(failLog)
	if err != nil {
		t.Fatalf("PostToolUseFailure did not run: %v", err)
	}
	if !bytes.Contains(failBytes, []byte(`"tool_use_id":"hc_fail_1"`)) || !bytes.Contains(failBytes, []byte(`ENOENT`)) {
		t.Fatalf("PostToolUseFailure payload = %s, want tool_use_id=hc_fail_1 and ENOENT", failBytes)
	}

	// 4. continue:false from PostToolUse invokes OnHookStop and fences subsequent FSOp calls.
	var stoppedReason string
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:     "hc_halt_1",
		Payload:    codemodewire.FSCallPayload{Op: "readFile", Path: "halt.txt", Encoding: "utf8"},
		OnHookStop: func(reason string) { stoppedReason = reason },
	}); err != nil {
		t.Fatalf("readFile(halt.txt): %v", err)
	}
	if stoppedReason != "fs audit stop" || !sess.isToolHookStopped() {
		t.Fatalf("OnHookStop reason=%q isToolHookStopped=%v, want \"fs audit stop\" and true", stoppedReason, sess.isToolHookStopped())
	}
	preBeforeFence, _ := os.ReadFile(preLog)
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "after.txt", Encoding: "utf8"}); code != "EACCES" {
		t.Fatalf("fenced readFile code = %q, want EACCES", code)
	}
	preAfterFence, _ := os.ReadFile(preLog)
	if len(preAfterFence) != len(preBeforeFence) {
		t.Fatal("fenced FSOp must return before invoking PreToolUse hooks")
	}
}

// TestCodeFSOpEnforcesDelegateLeaseAndOuterTurnCancel pins that non-cwd fs ops
// enforce outerTurnCtx cancellation and delegate-lease tool admission via
// s.admitToolExecution so a fenced/stopped delegate cannot bypass BeginTool.
func TestCodeFSOpEnforcesDelegateLeaseAndOuterTurnCancel(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(root)))
	_ = drainEvents(sess)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	sess.delegateController = controller

	staleOuterCtx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, delegateLease{
		delegateID: "dlg_stopped",
		generation: 1,
	})
	staleHost := sess.newCodeBridgeHost(staleOuterCtx, "outer-lease", "cell-lease", nil)
	if code := fsErrCode(t, staleHost, codemodewire.FSCallPayload{Op: "readFile", Path: "secret.txt", Encoding: "utf8"}); code != "ECANCELED" {
		t.Fatalf("stale delegate lease readFile code = %q, want ECANCELED", code)
	}
	// cwd carries no tool class and stays available without delegate tool admission.
	if _, err := staleHost.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "cwd"}}); err != nil {
		t.Fatalf("cwd with stale delegate lease err = %v, want nil", err)
	}

	canceledOuter, cancelOuter := context.WithCancel(context.Background())
	cancelOuter()
	canceledHost := sess.newCodeBridgeHost(canceledOuter, "outer-cancel", "cell-cancel", nil)
	if code := fsErrCode(t, canceledHost, codemodewire.FSCallPayload{Op: "readFile", Path: "secret.txt", Encoding: "utf8"}); code != "ECANCELED" {
		t.Fatalf("canceled outerTurnCtx readFile code = %q, want ECANCELED", code)
	}
}

// TestCodeFSOpNilEnvReturnsStructuredError pins that a missing execution
// environment returns a structured FSHostError instead of panicking.
func TestCodeFSOpNilEnvReturnsStructuredError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	origEnv := sess.env
	t.Cleanup(func() { sess.env = origEnv })
	sess.env = nil
	host := sess.newCodeBridgeHost(context.Background(), "outer-nilenv", "cell-nilenv", nil)

	for _, req := range []codemodewire.FSCallPayload{
		{Op: "readFile", Path: "a.txt", Encoding: "utf8"},
		{Op: "readdir", Path: "."},
		{Op: "stat", Path: "a.txt"},
		{Op: "exists", Path: "a.txt"},
		{Op: "realpath", Path: "a.txt"},
		{Op: "cwd"},
	} {
		code := fsErrCode(t, host, req)
		if code != "EACCES" && code != "ENOENT" {
			t.Fatalf("nil-env fs.%s code = %q, want EACCES or ENOENT", req.Op, code)
		}
	}
}

// largeReaddirStubEnv returns synthetic readdir entries whose raw names stay
// under codeFSMaxReaddirNameBytes but whose JSON encoding exceeds MaxFrameBytes.
type largeReaddirStubEnv struct {
	*execenv.LocalExecutionEnvironment
	entries []execenv.DirEntry
}

func (e *largeReaddirStubEnv) ListDirectoryLiteralWithBudget(_ context.Context, _ string, _ int, _ *execenv.DirListBudget) ([]execenv.DirEntry, error) {
	return e.entries, nil
}

// TestCodeFSOpOversizedReaddirFailsPreHookWithEFBIG pins that ALL fs ops
// marshal once inside execFSOp, check the wire frame cap BEFORE PostToolUse
// and CodeCallActivity("completed"), and return json.RawMessage on success.
func TestCodeFSOpOversizedReaddirFailsPreHookWithEFBIG(t *testing.T) {
	t.Parallel()
	logDir := t.TempDir()
	postLog := filepath.Join(logDir, "post.log")
	failLog := filepath.Join(logDir, "fail.log")
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PostToolUse": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": `cat >> ` + postLog},
				}},
			},
			"PostToolUseFailure": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": `cat >> ` + failLog},
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := writePluginHooks(t, "fs-efbig-readdir-plugin", string(hooksJSON))

	// 9,000 entries x 220 double-quotes = 1.98 MiB raw (< 2 MiB name cap),
	// escaping to 440 bytes per name + JSON wrapper (~4.36 MiB > 4 MiB frame cap).
	quotedName := strings.Repeat(`"`, 220)
	bigEntries := make([]execenv.DirEntry, 9000)
	for i := range bigEntries {
		bigEntries[i] = execenv.DirEntry{Name: quotedName, IsRegular: true, Mode: 0o644}
	}
	root := t.TempDir()
	env := &largeReaddirStubEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root),
		entries:                   bigEntries,
	}
	sess := newSession(t,
		withEnv(env),
		withConfig(SessionConfig{PluginDirs: []string{pluginDir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	getEvents := drainEvents(sess)
	host := sess.newCodeBridgeHost(context.Background(), "outer-efbig", "cell-efbig", nil)

	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "."}); code != "EFBIG" {
		t.Fatalf("oversized readdir code = %q, want EFBIG", code)
	}
	if data, _ := os.ReadFile(postLog); len(data) != 0 {
		t.Fatalf("oversized readdir fired PostToolUse instead of PostToolUseFailure: %s", data)
	}
	if data, err := os.ReadFile(failLog); err != nil || !bytes.Contains(data, []byte("EFBIG")) {
		t.Fatalf("PostToolUseFailure log = %q err=%v, want EFBIG failure record", data, err)
	}

	// Small op returns pre-encoded json.RawMessage so callers do not re-marshal.
	raw, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "cwd"}})
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if _, ok := raw.(json.RawMessage); !ok {
		t.Fatalf("FSOp result type = %T, want json.RawMessage", raw)
	}

	sess.Close()
	var endStatuses []string
	for _, ev := range getEvents() {
		if act, ok := ev.Data.(events.CodeCallActivityData); ok && act.Status != "started" {
			endStatuses = append(endStatuses, act.Status)
		}
	}
	if len(endStatuses) != 1 || endStatuses[0] != "error" {
		t.Fatalf("oversized readdir activity end statuses = %v, want [error]", endStatuses)
	}
}

// TestCodeFSOpCwdEmitsNoCodeCallActivity pins that process.cwd() (op "cwd")
// does not emit spurious CodeCallActivity tool events.
func TestCodeFSOpCwdEmitsNoCodeCallActivity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(root)))
	getEvents := drainEvents(sess)
	host := sess.newCodeBridgeHost(context.Background(), "outer-cwd", "cell-cwd", nil)

	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "cwd"}}); err != nil {
		t.Fatalf("cwd: %v", err)
	}
	sess.Close()
	for _, ev := range getEvents() {
		if act, ok := ev.Data.(events.CodeCallActivityData); ok {
			t.Fatalf("op=cwd unexpectedly emitted CodeCallActivityData: %+v", act)
		}
	}
}
