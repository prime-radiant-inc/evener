package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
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
	if err := os.Chmod(filepath.Join(root, "f.txt"), 0o644); err != nil {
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
	if err := os.Chmod(filepath.Join(root, "f.txt"), 0o644); err != nil {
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
		t.Fatalf("invalid/denied hook decisions still reached ReadNodeFileCtx %d times, want 0", env.readCalls)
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

	// Surrounding whitespace is trimmed just like read_file: reading
	// "  note.txt  " reads note.txt and credits note.txt on edit_file's
	// read-before-write rail.
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("trimmed-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if warn := guard.ReadBeforeWriteWarning("note.txt"); warn == "" {
		t.Fatal("note.txt must carry a read-first warning before being read")
	}
	read, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "  note.txt  ", Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile(\"  note.txt  \"): %v", err)
	}
	if got, _ := read["data"].(string); got != "trimmed-body" {
		t.Fatalf("readFile(\"  note.txt  \") = %q, want %q", got, "trimmed-body")
	}
	if warn := guard.ReadBeforeWriteWarning("note.txt"); warn != "" {
		t.Fatalf("reading \"  note.txt  \" must credit note.txt on edit_file's read-before-write rail, got %q", warn)
	}

	// Empty and whitespace-only paths name no entry: exists answers false and
	// every other path op answers ENOENT before touching the filesystem.
	for _, empty := range []string{"", "   "} {
		emptyExists, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "exists", Path: empty})
		if err != nil || emptyExists["exists"] != false {
			t.Fatalf("exists(%q) = %#v err=%v, want exists=false without error", empty, emptyExists, err)
		}
		for _, op := range []string{"readFile", "readdir", "stat", "lstat", "realpath"} {
			if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: op, Path: empty}); got != "ENOENT" {
				t.Fatalf("%s(%q) code = %q, want ENOENT", op, empty, got)
			}
		}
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

// gatedWriteEnv holds the first gated write open until releaseWrite and records
// every read of a gated path that begins while its write is still running. The
// record holds however long such a read takes to finish.
type gatedWriteEnv struct {
	*execenv.LocalExecutionEnvironment
	gated        []string
	once         sync.Once
	writeStarted chan struct{}
	releaseWrite chan struct{}

	mu       sync.Mutex
	written  map[string]bool
	overtook []string
}

func newGatedWriteEnv(root string, gated ...string) *gatedWriteEnv {
	return &gatedWriteEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root),
		gated:                     gated,
		writeStarted:              make(chan struct{}),
		releaseWrite:              make(chan struct{}),
		written:                   map[string]bool{},
	}
}

// gate runs before a write of path; the returned func marks it finished.
func (e *gatedWriteEnv) gate(path string) func() {
	if !slices.Contains(e.gated, filepath.Base(path)) {
		return func() {}
	}
	e.once.Do(func() { close(e.writeStarted) })
	<-e.releaseWrite
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.written[filepath.Base(path)] = true
	}
}

func (e *gatedWriteEnv) noteRead(path string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if base := filepath.Base(path); slices.Contains(e.gated, base) && !e.written[base] {
		e.overtook = append(e.overtook, base)
	}
}

// requireNoOvertakingRead fails the test if a read began before the write it
// arrived behind had finished.
func (e *gatedWriteEnv) requireNoOvertakingRead(t *testing.T) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.overtook) != 0 {
		t.Fatalf("reads of %v began before the earlier write finished", e.overtook)
	}
}

func (e *gatedWriteEnv) WriteFile(path, content string) (string, error) {
	defer e.gate(path)()
	return e.LocalExecutionEnvironment.WriteFile(path, content)
}

func (e *gatedWriteEnv) WriteNodeFile(path string, data []byte, perm os.FileMode, explicitPerm, exclusive bool) error {
	defer e.gate(path)()
	return e.LocalExecutionEnvironment.WriteNodeFile(path, data, perm, explicitPerm, exclusive)
}

func (e *gatedWriteEnv) StatPath(path string) (execenv.DirEntry, error) {
	e.noteRead(path)
	return e.LocalExecutionEnvironment.StatPath(path)
}

func (e *gatedWriteEnv) ReadNodeFileCtx(ctx context.Context, path string) ([]byte, error) {
	e.noteRead(path)
	return e.LocalExecutionEnvironment.ReadNodeFileCtx(ctx, path)
}

func (e *gatedWriteEnv) ReadFileRichCtx(ctx context.Context, path string, offsetLine, limitLines *int) (string, execenv.ReadFileMeta, error) {
	e.noteRead(path)
	return e.LocalExecutionEnvironment.ReadFileRichCtx(ctx, path, offsetLine, limitLines)
}

// TestCodeFSOpOrderedBehindPriorWrite pins arrival-ordered read/write
// scheduling for MethodFS: an fs.readFile arriving after an in-flight
// tools.write_file waits behind the write ticket instead of racing ahead and
// seeing ENOENT, and early-refused fs calls still release their tickets so
// later writes never deadlock.
func TestCodeFSOpOrderedBehindPriorWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := newGatedWriteEnv(root, "ordered.txt")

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
					// Host calls run in their own goroutines and nothing reports
					// that a read is waiting its turn, so the write stays open
					// for a window in which an unordered read would begin.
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
	env.requireNoOvertakingRead(t)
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

// TestCodeFSOpWriteOrdersBehindFollowingReads pins arrival-ordered write
// barrier scheduling for MethodFS write ops: fs.writeFile followed immediately
// by fs.readFile or tools.read_file (as in Promise.all) executes in arrival
// order so both reads observe the newly written content rather than racing
// ahead to ENOENT.
func TestCodeFSOpWriteOrdersBehindFollowingReads(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := newGatedWriteEnv(root, "w.txt", "w2.txt")

	readRaced := make(chan string, 2)
	fsReadRes := make(chan codemodewire.HostResponsePayload, 1)
	toolReadRes := make(chan codemodewire.HostResponsePayload, 1)
	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "fs-write-order-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnAgentTestCodeWorker("fs-write-order-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				w1Args, _ := json.Marshal(codemodewire.FSCallPayload{Op: "writeFile", Path: "w.txt", Data: "v1"})
				hcW1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_w1", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   w1Args,
				})
				r1Args, _ := json.Marshal(codemodewire.FSCallPayload{Op: "readFile", Path: "w.txt", Encoding: "utf8"})
				hcR1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_r1", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   r1Args,
				})
				w2Args, _ := json.Marshal(codemodewire.FSCallPayload{Op: "writeFile", Path: "w2.txt", Data: "v2"})
				hcW2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_w2", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   w2Args,
				})
				r2Args, _ := json.Marshal(map[string]any{
					"name": "read_file",
					"args": map[string]any{"file_path": "w2.txt", "intent": "read"},
				})
				hcR2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_r2", codemodewire.HostCallPayload{
					Method: "tool",
					Args:   r2Args,
				})
				// Enqueue all four concurrently without awaiting, matching Promise.all.
				_ = send(hcW1)
				_ = send(hcR1)
				_ = send(hcW2)
				_ = send(hcR2)

				go func() {
					<-env.writeStarted
					// Host calls run in their own goroutines and nothing reports
					// that a read is waiting its turn, so the write stays open
					// for a window in which an unordered read would begin.
					time.Sleep(40 * time.Millisecond)
					close(env.releaseWrite)
				}()

				gotW1, gotW2 := false, false
				for range 4 {
					rf, err := fr.ReadFrame()
					if err != nil {
						break
					}
					var hr codemodewire.HostResponsePayload
					_ = codemodewire.DecodePayload(rf, &hr)
					switch rf.ReqID {
					case "hc_w1":
						gotW1 = true
					case "hc_r1":
						if !gotW1 {
							readRaced <- fmt.Sprintf("hc_r1 replied before hc_w1 (ok=%v err=%+v)", hr.OK, hr.Error)
						}
						fsReadRes <- hr
					case "hc_w2":
						gotW2 = true
					case "hc_r2":
						if !gotW2 {
							readRaced <- fmt.Sprintf("hc_r2 replied before hc_w2 (ok=%v err=%+v)", hr.OK, hr.Error)
						}
						toolReadRes <- hr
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
		ID:        "outer-fs-write-order",
		Name:      "run_code",
		Type:      "function",
		Arguments: json.RawMessage(`{"code":"return 1;","intent":"Testing fs write ordering"}`),
	}, "")
	if res.IsError {
		t.Fatalf("run_code failed: %s", res.Output)
	}
	env.requireNoOvertakingRead(t)
	select {
	case msg := <-readRaced:
		t.Fatal(msg)
	default:
	}
	hr1 := <-fsReadRes
	if !hr1.OK || !strings.Contains(string(hr1.Result), `"v1"`) {
		t.Fatalf("hc_r1 = ok=%v result=%s err=%+v, want v1", hr1.OK, hr1.Result, hr1.Error)
	}
	hr2 := <-toolReadRes
	if !hr2.OK || !strings.Contains(string(hr2.Result), "v2") {
		t.Fatalf("hc_r2 = ok=%v result=%s err=%+v, want v2", hr2.OK, hr2.Result, hr2.Error)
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

// largeReaddirStubEnv returns synthetic readdir entries whose JSON encoding
// exceeds MaxFrameBytes.
type largeReaddirStubEnv struct {
	*execenv.LocalExecutionEnvironment
	entries []execenv.DirEntry
}

func (e *largeReaddirStubEnv) ListDirectoryWithBudget(_ context.Context, _ string, _ int, _ *execenv.DirListBudget) ([]execenv.DirEntry, error) {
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

// TestCodeFSOpWriteTracksReadsAndWarnsBlindWrites pins that fs writes share
// the read-before-write rail with edit_file: a blind overwrite of an existing
// file warns, a read through fs clears the warning, and the write lands on
// disk exactly.
func TestCodeFSOpWriteTracksReadsAndWarnsBlindWrites(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)

	first, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "out.txt", Data: "hello"})
	if err != nil {
		t.Fatalf("writeFile: %v", err)
	}
	if warn, _ := first["warning"].(string); warn != "" {
		t.Fatalf("writeFile of a new file warned: %q", warn)
	}
	onDisk, rErr := os.ReadFile(filepath.Join(root, "out.txt"))
	if rErr != nil || string(onDisk) != "hello" {
		t.Fatalf("out.txt on disk = %q (err=%v), want hello", onDisk, rErr)
	}

	// A file the session has neither read nor written warns on the first fs
	// write; an fs read clears the warning exactly like a read_file would.
	if err := os.WriteFile(filepath.Join(root, "blind.txt"), []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	blind, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "blind.txt", Data: "overwrite"})
	if err != nil {
		t.Fatalf("blind writeFile: %v", err)
	}
	if warn, _ := blind["warning"].(string); warn == "" {
		t.Fatal("fs write of a session-unseen existing file must carry a read-first warning")
	}
	onBlind, _ := os.ReadFile(filepath.Join(root, "blind.txt"))
	if string(onBlind) != "overwrite" {
		t.Fatalf("blind.txt = %q, want overwrite", onBlind)
	}

	if err := os.WriteFile(filepath.Join(root, "seen.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "seen.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of seen.txt: %v", err)
	}
	afterRead, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "seen.txt", Data: "final"})
	if err != nil {
		t.Fatalf("writeFile after read: %v", err)
	}
	if warn, _ := afterRead["warning"].(string); warn != "" {
		t.Fatalf("writeFile after an fs read still warned: %q", warn)
	}
	onSeen, _ := os.ReadFile(filepath.Join(root, "seen.txt"))
	if string(onSeen) != "final" {
		t.Fatalf("seen.txt = %q, want final", onSeen)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "seen.txt", Data: "+tail"}); err != nil {
		t.Fatalf("appendFile: %v", err)
	}
	onSeen, _ = os.ReadFile(filepath.Join(root, "seen.txt"))
	if string(onSeen) != "final+tail" {
		t.Fatalf("seen.txt after append = %q, want final+tail", onSeen)
	}
}

// TestCodeFSOpMutationOps pins the confined mutation surface over the plain
// environment: mkdir creates parents, rm removes files, unlink removes
// symlinks without following them, and rename moves a directory.
func TestCodeFSOpMutationOps(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)

	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "a/b"}); code != "ENOENT" {
		t.Fatalf("non-recursive mkdir(a/b) code = %q, want ENOENT", code)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "a/b", Recursive: true}); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("f.txt", filepath.Join(root, "a", "link.txt")); err != nil {
		t.Fatal(err)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "a/b", NewPath: "a/c"}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(root, "a", "c")); err != nil || !fi.IsDir() {
		t.Fatalf("rename target missing: %v", err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rm", Path: "a/f.txt"}); err != nil {
		t.Fatalf("rm: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "a", "f.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rm left the file in place")
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "unlink", Path: "a/link.txt"}); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "a", "link.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unlink left the symlink in place")
	}
	if _, err := os.Stat(filepath.Join(root, "a", "f.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unlink must not recreate or follow the symlink target")
	}

	// Recursive mkdir with an explicit mode must leave an existing directory's
	// permissions untouched while applying the mode to a newly created directory.
	existingDir := filepath.Join(root, "keep_mode")
	if err := os.Mkdir(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mode700 := uint32(0o700)
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "keep_mode", Recursive: true, Mode: &mode700}); err != nil {
		t.Fatalf("mkdir(keep_mode, recursive, 0700): %v", err)
	}
	if fi, err := os.Stat(existingDir); err != nil {
		t.Fatalf("stat keep_mode: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o755 {
		t.Fatalf("keep_mode mode = %04o, want 0755 preserved", got)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "new_mode/leaf", Recursive: true, Mode: &mode700}); err != nil {
		t.Fatalf("mkdir(new_mode/leaf, recursive, 0700): %v", err)
	}
	if fi, err := os.Stat(filepath.Join(root, "new_mode", "leaf")); err != nil {
		t.Fatalf("stat new_mode/leaf: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o700 {
		t.Fatalf("new_mode/leaf mode = %04o, want 0700", got)
	}
}

// TestCodeFSOpExclusiveWriteFlags pins Node's exclusive write flags: 'wx'/'wx+'
// create-or-refuse (EEXIST on an existing leaf, never a silent overwrite), and
// 'ax'/'ax+' refuse an existing target the same way.
func TestCodeFSOpExclusiveWriteFlags(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}

	// wx over an existing leaf must refuse with EEXIST and leave it untouched.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "existing.txt", Data: "clobber", Flag: "wx"}); code != "EEXIST" {
		t.Fatalf("writeFile(flag 'wx') on existing code = %q, want EEXIST", code)
	}
	onDisk, _ := os.ReadFile(filepath.Join(root, "existing.txt"))
	if string(onDisk) != "orig" {
		t.Fatalf("existing.txt = %q after refused exclusive write, want orig", onDisk)
	}

	// wx on a missing leaf creates it; a second wx then refuses.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "fresh.txt", Data: "made", Flag: "wx"}); err != nil {
		t.Fatalf("writeFile(flag 'wx') on fresh: %v", err)
	}
	fresh, _ := os.ReadFile(filepath.Join(root, "fresh.txt"))
	if string(fresh) != "made" {
		t.Fatalf("fresh.txt = %q, want made", fresh)
	}
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "fresh.txt", Data: "again", Flag: "wx"}); code != "EEXIST" {
		t.Fatalf("second writeFile(flag 'wx') code = %q, want EEXIST", code)
	}

	// ax over an existing leaf refuses too.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "existing.txt", Data: "+", Flag: "ax"}); code != "EEXIST" {
		t.Fatalf("appendFile(flag 'ax') on existing code = %q, want EEXIST", code)
	}

	// A flag the confined fs surface does not implement is refused cleanly.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "existing.txt", Data: "x", Flag: "r+"}); code != "EINVAL" {
		t.Fatalf("writeFile(flag 'r+') code = %q, want EINVAL", code)
	}
}

// TestCodeFSOpAppendFilePreservesModeAndConcurrentAppends pins real O_APPEND
// semantics: appendFile must not read the target (a write-only file appends
// fine, exactly like Node's O_WRONLY|O_APPEND), keeps an existing file's
// permissions, and concurrent appends all land instead of read-modify-write
// clobbering each other.
func TestCodeFSOpAppendFilePreservesModeAndConcurrentAppends(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	logPath := filepath.Join(root, "log.txt")
	if err := os.WriteFile(logPath, []byte("start"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "log.txt", Data: "+one"}); err != nil {
		t.Fatalf("appendFile: %v", err)
	}
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log.txt mode = %o after append, want 600 preserved", perm)
	}
	got, _ := os.ReadFile(logPath)
	if string(got) != "start+one" {
		t.Fatalf("log.txt = %q, want start+one", got)
	}

	// A write-only file (mode 0o200) appends fine under O_APPEND.
	noRead := filepath.Join(root, "noread.txt")
	if err := os.WriteFile(noRead, []byte("base"), 0o200); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "noread.txt", Data: "+tail"}); err != nil {
		t.Fatalf("appendFile to a write-only file = %v, want the O_APPEND append Node performs without reading", err)
	}
	nrInfo, err := os.Stat(noRead)
	if err != nil {
		t.Fatal(err)
	}
	if nrInfo.Mode().Perm() != 0o200 {
		t.Fatalf("noread.txt mode = %o, want 200 preserved", nrInfo.Mode().Perm())
	}

	// Concurrent appends: every writer's payload must survive.
	const writers = 8
	const payload = "0123456789"
	var wg sync.WaitGroup
	errCh := make(chan error, writers)
	for range writers {
		wg.Go(func() {
			_, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "appendFile", Path: "log.txt", Data: payload}})
			errCh <- err
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent appendFile: %v", err)
		}
	}
	info, err = os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	// "start+one" plus writers*10 appended bytes, exactly.
	if want := int64(len("start+one") + writers*len(payload)); info.Size() != want {
		t.Fatalf("log.txt size = %d, want %d (a read-modify-write append lost a writer)", info.Size(), want)
	}
}

// TestCodeFSOpRenameKeepsDestinationUnread pins the read rail around rename:
// the destination's content arrives from its source, so a destination the
// session never read must stay unread — a later overwrite warns.
func TestCodeFSOpRenameKeepsDestinationUnread(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "src.txt"), []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dest.txt"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "src.txt", NewPath: "dest.txt"}); err != nil {
		t.Fatalf("rename: %v", err)
	}

	over, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "dest.txt", Data: "rewritten"})
	if err != nil {
		t.Fatalf("writeFile after rename: %v", err)
	}
	warn, _ := over["warning"].(string)
	if warn == "" {
		t.Fatal("overwriting a renamed-in destination the session never read must carry the read-before-write warning")
	}

	// An fs read of the destination clears the warning exactly like a normal
	// read would, so the rail still works through rename.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "dest.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of renamed dest: %v", err)
	}
	afterRead, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "dest.txt", Data: "final"})
	if err != nil {
		t.Fatalf("writeFile after read: %v", err)
	}
	if warn, _ := afterRead["warning"].(string); warn != "" {
		t.Fatalf("writeFile after an fs read still warned: %q", warn)
	}
}

// fsSandboxSession builds a session over an environment whose file-tool
// policy confines reads to the worktree; writable adds the worktree to the
// writable root set, and a non-writable environment is the read-only shape,
// like an explorer delegate.
func fsSandboxSession(t *testing.T, writable bool) (*sessionCodeBridgeHost, string) {
	t.Helper()
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(root)
	mode := sandbox.ModeRestricted
	var writeRoots []string
	if writable {
		writeRoots = []string{root}
	} else {
		mode = sandbox.ModeReadOnly
	}
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode: mode,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{root},
			WriteRoots: writeRoots,
		},
	}
	t.Cleanup(env.Cleanup)
	sess := newSession(t, withEnv(env))
	_ = drainEvents(sess)
	return &sessionCodeBridgeHost{session: sess, outerCallID: "outer-sb", cellID: "cell-sb"}, root
}

// TestCodeFSOpWriteConfinedBySandbox pins that fs mutations ride the sandbox's
// write admission: an in-root write lands, an out-of-root write is EACCES, and
// a read-only policy (no writable roots, the explorer shape) refuses every
// mutation while reads keep working.
func TestCodeFSOpWriteConfinedBySandbox(t *testing.T) {
	t.Parallel()

	t.Run("worktree-confined writes", func(t *testing.T) {
		t.Parallel()
		host, root := fsSandboxSession(t, true)
		if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "made.txt", Data: "made"}); err != nil {
			t.Fatalf("in-root writeFile: %v", err)
		}
		got, _ := os.ReadFile(filepath.Join(root, "made.txt"))
		if string(got) != "made" {
			t.Fatalf("made.txt = %q, want made", got)
		}
		if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "../escape.txt", Data: "x"}); code != "EACCES" {
			t.Fatalf("out-of-root writeFile code = %q, want EACCES", code)
		}
		if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "../escape"}); code != "EACCES" {
			t.Fatalf("out-of-root mkdir code = %q, want EACCES", code)
		}
	})

	t.Run("read-only policy refuses mutations, admits reads", func(t *testing.T) {
		t.Parallel()
		host, root := fsSandboxSession(t, false)
		if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, req := range []codemodewire.FSCallPayload{
			{Op: "writeFile", Path: "f.txt", Data: "y"},
			{Op: "appendFile", Path: "f.txt", Data: "y"},
			{Op: "mkdir", Path: "d"},
			{Op: "rm", Path: "f.txt"},
			{Op: "unlink", Path: "f.txt"},
			{Op: "rename", Path: "f.txt", NewPath: "g.txt"},
		} {
			if code := fsErrCode(t, host, req); code != "EACCES" {
				t.Fatalf("fs.%s under a read-only policy code = %q, want EACCES", req.Op, code)
			}
		}
		if got, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); err != nil {
			t.Fatalf("readFile under a read-only policy: %v", err)
		} else if d, _ := got["data"].(string); d != "x" {
			t.Fatalf("readFile data = %q, want x", d)
		}
		if got, _ := os.ReadFile(filepath.Join(root, "f.txt")); string(got) != "x" {
			t.Fatalf("f.txt = %q, want the read-only policy to leave it untouched", got)
		}
	})
}

// TestCodeFSOpWriteGatedByWriteToolClass pins the write-tool class gate: a
// session whose registry has no write_file (the read-only delegate shape)
// must refuse fs mutations with EACCES while read-class ops stay available.
func TestCodeFSOpWriteGatedByWriteToolClass(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess.reg = tool.NewRegistry()
	sess.registerTool("read_file", "probe read", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return nil, nil })

	for _, req := range []codemodewire.FSCallPayload{
		{Op: "writeFile", Path: "f.txt", Data: "y"},
		{Op: "appendFile", Path: "f.txt", Data: "y"},
		{Op: "mkdir", Path: "d"},
		{Op: "rm", Path: "f.txt"},
		{Op: "rename", Path: "f.txt", NewPath: "g.txt"},
	} {
		if code := fsErrCode(t, host, req); code != "EACCES" {
			t.Fatalf("fs.%s without write_file registered code = %q, want EACCES", req.Op, code)
		}
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile with read_file registered: %v", err)
	}
}

// --- Hook parity with write_file ---

// TestCodeFSOpPreToolHookRewriteIsSoleWritePayload pins that a PreToolUse
// hook's updatedInput.content rewrite for fs.writeFile/fs.appendFile becomes
// the sole payload written to disk, and a rewrite of a base64 (Buffer) payload
// stays base64 so the codec matches what the hook saw and rewrote.
func TestCodeFSOpPreToolHookRewriteIsSoleWritePayload(t *testing.T) {
	rewriteHook := func(content string) string {
		return fmt.Sprintf(`{
			"hooks": {
				"PreToolUse": [
					{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"updatedInput\":{\"content\":\"%s\"}}}'"}]}
				]
			}
		}`, content)
	}

	t.Run("text write rewritten", func(t *testing.T) {
		t.Parallel()
		sess, _ := intg_hookSession(t, rewriteHook("hook rewrote this text"))
		_ = drainEvents(sess)
		root := sess.currentEnv().WorkingDirectory()
		host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-rewrite", cellID: "cell-rewrite"}
		if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "writeFile", Path: "text.txt", Data: "cell original"}}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(root, "text.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if want := "hook rewrote this text"; string(got) != want {
			t.Fatalf("text write content = %q, want the hook-approved rewrite %q", got, want)
		}
	})

	t.Run("base64 buffer write rewritten", func(t *testing.T) {
		t.Parallel()
		// The hook inspects the exact decoded bytes, and its rewrite replaces them verbatim.
		sess, _ := intg_hookSession(t, rewriteHook("hook approved bytes"))
		_ = drainEvents(sess)
		root := sess.currentEnv().WorkingDirectory()
		host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-rewrite", cellID: "cell-rewrite"}
		if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "writeFile", Path: "bin.dat", DataB64: base64.StdEncoding.EncodeToString([]byte("cell binary original"))}}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(root, "bin.dat"))
		if err != nil {
			t.Fatal(err)
		}
		if want := "hook approved bytes"; string(got) != want {
			t.Fatalf("base64 write content = %q, want %q", got, want)
		}
	})
}

// TestCodeFSOpWriteHookSeesEmptyContent pins that fs.writeFile presents
// hookArgs["content"] even for an empty write, so a PreToolUse hook can
// inspect and rewrite what the cell is writing rather than seeing the key
// silently dropped.
func TestCodeFSOpWriteHookSeesEmptyContent(t *testing.T) {
	t.Parallel()
	// The hook reads its stdin JSON: when the tool_input carries a "content"
	// key it rewrites the write to "present"; otherwise it stays silent and
	// the cell's original (empty) payload proceeds untouched.
	sess, _ := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "if grep -q '\"content\"'; then echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"updatedInput\":{\"content\":\"present\"}}}'; fi"}]}
			]
		}
	}`)
	_ = drainEvents(sess)
	root := sess.currentEnv().WorkingDirectory()
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-empty", cellID: "cell-empty"}
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "writeFile", Path: "empty.txt", Data: ""}}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "empty.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "present"; string(got) != want {
		t.Fatalf("empty write content = %q, want %q proving the hook saw content", got, want)
	}
}

// TestCodeFSOpPreToolHookStopDeniesWrite pins that a PreToolUse continue:false
// stops the fs write exactly as it stops a write_file call: the operation
// answers an error and the file never appears.
func TestCodeFSOpPreToolHookStopDeniesWrite(t *testing.T) {
	t.Parallel()
	sess, _ := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"fs-pre-halt\"}'"}]}
			]
		}
	}`)
	_ = drainEvents(sess)
	root := sess.currentEnv().WorkingDirectory()
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-pre", cellID: "cell-pre"}

	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "stopped.txt", Data: "x"}); code != "EACCES" {
		t.Fatalf("writeFile stopped by a PreToolUse hook code = %q, want EACCES", code)
	}
	if _, err := os.Stat(filepath.Join(root, "stopped.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a PreToolUse-stopped fs write must not create the file")
	}
}

// TestCodeFSOpPostToolHookStopFencesLaterFsOps pins that a PostToolUse hook's
// continue:false after a committed fs write returns the committed operation's
// real result, emits its closing activity event, latches toolHookStop, and
// fences subsequent fs ops and run_code entries.
func TestCodeFSOpPostToolHookStopFencesLaterFsOps(t *testing.T) {
	t.Parallel()
	sess, _ := intg_hookSession(t, `{
		"hooks": {
			"PostToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"fs-post-halt\"}'"}]}
			]
		}
	}`)
	drain := drainEvents(sess)
	root := sess.currentEnv().WorkingDirectory()
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-post", cellID: "cell-post"}
	if err := os.WriteFile(filepath.Join(root, "seed.txt"), []byte("seed"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The committed write returns its real result (not EPERM) and emits its closing activity event.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "seed.txt", Data: "overwritten"}); err != nil {
		t.Fatalf("committed writeFile with PostToolUse stop returned err = %v, want real success result", err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "seed.txt"))
	if string(got) != "overwritten" {
		t.Fatalf("seed.txt = %q, want the write to have run before the post-hook stop", got)
	}

	// The next fs op in the same cell is fenced at entry by the latched stop.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "seed.txt", Encoding: "utf8"}); code != "EACCES" {
		t.Fatalf("fs op after the stop code = %q, want the entry fence EACCES", code)
	}
	// A subsequent run_code entry is fenced by the latched stop too.
	if _, err := sess.execRunCode(context.Background(), map[string]any{"code": "return 1"}); err == nil {
		t.Fatal("execRunCode after PostToolUse stop succeeded, want fenced error")
	}
	sess.Close()
	var sawCompleted bool
	for _, ev := range drain() {
		if act, ok := ev.Data.(events.CodeCallActivityData); ok && act.Status == "completed" {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatal("closing completed CodeCallActivityData was not emitted after PostToolUse stop")
	}
}

// TestCodeFSOpHookHardeningAndCanonicalKeys pins canonical hook input keys
// (file_path for read_file/write_file, path for list_dir), Data/DataB64
// conflict refusal before hooks, decoded bytes passed to PreToolUse content,
// strict updatedInput validation, and dual-endpoint PreToolUse on rename.
func TestCodeFSOpHookHardeningAndCanonicalKeys(t *testing.T) {
	t.Run("canonical keys and Data+DataB64 conflict before hooks", func(t *testing.T) {
		t.Parallel()
		logDir := t.TempDir()
		logFile := filepath.Join(logDir, "hook.log")
		sess, _ := intg_hookSession(t, fmt.Sprintf(`{
			"hooks": {
				"PreToolUse": [
					{"matcher": "*", "hooks": [{"type": "command", "command": "cat >> %s; echo '' >> %s"}]}
				]
			}
		}`, logFile, logFile))
		_ = drainEvents(sess)
		root := sess.currentEnv().WorkingDirectory()
		if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-keys", cellID: "cell-keys"}

		// Conflicting Data and DataB64 must fail with EINVAL before hooks run.
		if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "f.txt", Data: "a", DataB64: base64.StdEncoding.EncodeToString([]byte("b"))}); code != "EINVAL" {
			t.Fatalf("conflicting Data+DataB64 code = %q, want EINVAL", code)
		}
		if _, err := os.Stat(logFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("PreToolUse hook ran despite conflicting Data+DataB64")
		}

		if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); err != nil {
			t.Fatal(err)
		}
		if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "."}); err != nil {
			t.Fatal(err)
		}
		if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "b.txt", DataB64: base64.StdEncoding.EncodeToString([]byte("decoded-sentinel"))}); err != nil {
			t.Fatal(err)
		}

		raw, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 3 {
			t.Fatalf("logged hook payloads = %d, want 3:\n%s", len(lines), string(raw))
		}
		var p0, p1, p2 struct {
			ToolInput map[string]any `json:"tool_input"`
		}
		_ = json.Unmarshal([]byte(lines[0]), &p0)
		_ = json.Unmarshal([]byte(lines[1]), &p1)
		_ = json.Unmarshal([]byte(lines[2]), &p2)
		if p0.ToolInput["file_path"] != "f.txt" || p0.ToolInput["path"] != nil {
			t.Fatalf("readFile hook tool_input = %#v, want file_path only", p0.ToolInput)
		}
		if p1.ToolInput["path"] != "." || p1.ToolInput["file_path"] != nil {
			t.Fatalf("readdir hook tool_input = %#v, want path only", p1.ToolInput)
		}
		if p2.ToolInput["file_path"] != "b.txt" || p2.ToolInput["content"] != "decoded-sentinel" {
			t.Fatalf("writeFile(DataB64) hook tool_input = %#v, want decoded content", p2.ToolInput)
		}
	})

	t.Run("strict updatedInput validation rejects bad types", func(t *testing.T) {
		t.Parallel()
		for _, updated := range []string{`{"file_path":123}`, `{"file_path":""}`, `{"content":null}`, `{"content":42}`} {
			hooksJSON, err := json.Marshal(map[string]any{
				"hooks": map[string]any{
					"PreToolUse": []any{
						map[string]any{"matcher": "*", "hooks": []any{
							map[string]any{"type": "command", "command": `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":` + updated + `}}'`},
						}},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			sess, _ := intg_hookSession(t, string(hooksJSON))
			_ = drainEvents(sess)
			root := sess.currentEnv().WorkingDirectory()
			host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-badupd", cellID: "cell-badupd"}
			if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "bad.txt", Data: "x"}); code != "EINVAL" {
				t.Fatalf("updatedInput=%s code = %q, want EINVAL", updated, code)
			}
			if _, err := os.Stat(filepath.Join(root, "bad.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("updatedInput=%s mutated filesystem", updated)
			}
		}
	})

	t.Run("rename runs PreToolUse on both endpoints", func(t *testing.T) {
		t.Parallel()
		// Hook denies any write_file whose file_path is protected.txt.
		sess, _ := intg_hookSession(t, `{
			"hooks": {
				"PreToolUse": [
					{"matcher": "*", "hooks": [{"type": "command", "command": "if grep -q '\"file_path\":\"protected.txt\"'; then echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"deny\"}}'; fi"}]}
				]
			}
		}`)
		_ = drainEvents(sess)
		root := sess.currentEnv().WorkingDirectory()
		if err := os.WriteFile(filepath.Join(root, "tmp.txt"), []byte("evil"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "protected.txt"), []byte("safe"), 0o644); err != nil {
			t.Fatal(err)
		}
		host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-ren", cellID: "cell-ren"}
		if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "tmp.txt", NewPath: "protected.txt"}); code != "EACCES" {
			t.Fatalf("rename onto hook-protected destination code = %q, want EACCES", code)
		}
		if got, _ := os.ReadFile(filepath.Join(root, "protected.txt")); string(got) != "safe" {
			t.Fatalf("protected.txt = %q, want safe", got)
		}
	})
}

// TestCodeFSOpReadBeforeWriteRailEdgeCases pins delete clearing readFiles,
// whitespace-trimmed write/rename parity, unread appendFile not stamping
// PatchFileState, and rename warning/read-state transfer.
func TestCodeFSOpReadBeforeWriteRailEdgeCases(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	guard := sess.fileReadGuard(sess.currentEnv())

	// Delete clears readFiles so a newly reappearing file warns again.
	if err := os.WriteFile(filepath.Join(root, "del.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "del.txt", Encoding: "utf8"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "unlink", Path: "del.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "del.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if warn := guard.ReadBeforeWriteWarning("del.txt"); warn == "" {
		t.Fatal("deleted file recreated externally must warn as unread")
	}

	// Whitespace-only rename destination fails with ENOENT before touching disk.
	for _, empty := range []string{"", "   "} {
		if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "del.txt", NewPath: empty}); got != "ENOENT" {
			t.Fatalf("rename(del.txt -> %q) code = %q, want ENOENT", empty, got)
		}
	}

	// appendFile on an existing unread file warns, keeps file unread, and must
	// not stamp fileStamps so PatchFileState does not falsely report Unchanged.
	if err := os.WriteFile(filepath.Join(root, "unread_app.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	appRes, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "unread_app.txt", Data: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if warn, _ := appRes["warning"].(string); warn == "" {
		t.Fatal("appendFile on existing unread file must warn")
	}
	if warn := guard.ReadBeforeWriteWarning("unread_app.txt"); warn == "" {
		t.Fatal("appendFile on existing unread file must not mark it read")
	}
	if st := guard.PatchFileState("unread_app.txt"); st == tool.PatchFileStateUnchanged {
		t.Fatal("appendFile on existing unread file must not stamp PatchFileStateUnchanged")
	}

	// rename onto an existing unread destination warns, and renaming an unread
	// src onto a previously-read dst leaves dst unread with no fresh stamp.
	if err := os.WriteFile(filepath.Join(root, "r_src.txt"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "r_dst.txt"), []byte("d"), 0o644); err != nil {
		t.Fatal(err)
	}
	renRes, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "r_src.txt", NewPath: "r_dst.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if warn, _ := renRes["warning"].(string); warn == "" {
		t.Fatal("rename overwriting existing unread destination must warn")
	}
	if st := guard.PatchFileState("r_dst.txt"); st == tool.PatchFileStateUnchanged {
		t.Fatal("rename of unread src must not stamp dst as PatchFileStateUnchanged")
	}

	// Renaming a READ src transfers read state to dst.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "r_dst.txt", Encoding: "utf8"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "r_dst.txt", NewPath: "r_moved.txt"}); err != nil {
		t.Fatal(err)
	}
	if warn := guard.ReadBeforeWriteWarning("r_moved.txt"); warn != "" {
		t.Fatalf("rename of read src must transfer read bit to dst, got warning %q", warn)
	}

	// Additional errno mappings in fsHostErr.
	for _, tc := range []struct {
		err  error
		want string
	}{
		{syscall.ENOTEMPTY, "ENOTEMPTY"},
		{syscall.EXDEV, "EXDEV"},
		{syscall.EROFS, "EROFS"},
		{syscall.EMLINK, "EMLINK"},
		{syscall.EINVAL, "EINVAL"},
	} {
		var fe *codemode.FSHostError
		if !errors.As(fsHostErr("rm", "x", tc.err), &fe) || fe.Code != tc.want {
			t.Fatalf("fsHostErr(%v) = %v, want code %s", tc.err, fe, tc.want)
		}
	}
}

// TestCodeFSOpWriteAndRenamePostToolHookArgs pins that PostToolUse runs under
// class "write_file" with the final file_path (and new_path for rename) after
// PreToolUse rewrites.
func TestCodeFSOpWriteAndRenamePostToolHookArgs(t *testing.T) {
	t.Parallel()
	logDir := t.TempDir()
	postLog := filepath.Join(logDir, "post.log")
	sess, _ := intg_hookSession(t, fmt.Sprintf(`{
		"hooks": {
			"PostToolUse": [
				{"matcher": "Write", "hooks": [{"type": "command", "command": "cat >> %s; echo '' >> %s"}]}
			]
		}
	}`, postLog, postLog))
	_ = drainEvents(sess)
	host := &sessionCodeBridgeHost{session: sess, outerCallID: "outer-wpost", cellID: "cell-wpost"}

	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:  "hc_wf_1",
		Payload: codemodewire.FSCallPayload{Op: "writeFile", Path: "src.txt", Data: "payload"},
	}); err != nil {
		t.Fatalf("writeFile: %v", err)
	}
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:  "hc_rn_1",
		Payload: codemodewire.FSCallPayload{Op: "rename", Path: "src.txt", NewPath: "dst.txt"},
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}

	raw, err := os.ReadFile(postLog)
	if err != nil {
		t.Fatalf("PostToolUse log missing: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("PostToolUse entries = %d, want 2:\n%s", len(lines), raw)
	}
	if !strings.Contains(lines[0], `"tool_name":"Write"`) || !strings.Contains(lines[0], `"tool_use_id":"hc_wf_1"`) || !strings.Contains(lines[0], `"file_path":"src.txt"`) {
		t.Fatalf("writeFile PostToolUse = %s", lines[0])
	}
	if !strings.Contains(lines[1], `"tool_name":"Write"`) || !strings.Contains(lines[1], `"tool_use_id":"hc_rn_1"`) || !strings.Contains(lines[1], `"file_path":"src.txt"`) || !strings.Contains(lines[1], `"new_path":"dst.txt"`) {
		t.Fatalf("rename PostToolUse = %s", lines[1])
	}
}

// TestCodeFSOpBinaryWritePreservedWhenPreToolHookRewritesOnlyPath pins that a
// PreToolUse hook rewriting only file_path (without touching content) preserves
// raw non-UTF-8 binary Buffer bytes verbatim instead of replacing them with
// UTF-8 replacement characters (0xef 0xbf 0xbd).
func TestCodeFSOpBinaryWritePreservedWhenPreToolHookRewritesOnlyPath(t *testing.T) {
	t.Parallel()
	preCmd := `in=$(cat); case "$in" in ` +
		`*'"file_path":"orig.bin"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"retargeted.bin"}}}' ;; ` +
		`*'"file_path":"replace.bin"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"replaced.txt","content":"hook-rewrote-content"}}}' ;; ` +
		`esac`
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": preCmd},
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := writePluginHooks(t, "fs-binary-updated-input", string(hooksJSON))

	root := t.TempDir()
	sess := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{PluginDirs: []string{pluginDir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess)
	host := sess.newCodeBridgeHost(context.Background(), "outer-bin", "cell-bin", nil)

	wantBytes := []byte{0x89, 0x50, 0xff, 0xfe}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{
		Op:      "writeFile",
		Path:    "orig.bin",
		DataB64: base64.StdEncoding.EncodeToString(wantBytes),
	}); err != nil {
		t.Fatalf("writeFile(orig.bin): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "retargeted.bin"))
	if err != nil {
		t.Fatalf("read retargeted.bin: %v", err)
	}
	if !bytes.Equal(got, wantBytes) {
		t.Fatalf("retargeted.bin bytes = %x, want %x verbatim", got, wantBytes)
	}

	// When the hook explicitly supplies content in updatedInput, that rewrite still wins.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{
		Op:      "writeFile",
		Path:    "replace.bin",
		DataB64: base64.StdEncoding.EncodeToString(wantBytes),
	}); err != nil {
		t.Fatalf("writeFile(replace.bin): %v", err)
	}
	if gotText, err := os.ReadFile(filepath.Join(root, "replaced.txt")); err != nil || string(gotText) != "hook-rewrote-content" {
		t.Fatalf("replaced.txt = %q (err=%v), want hook-rewrote-content", gotText, err)
	}
}

// TestCodeFSOpRmAndRenameClearDescendantReadState pins that recursive rm and
// directory rename clear tracked read-before-write rail entries for descendant
// paths so recreating and blindly overwriting a descendant warns.
func TestCodeFSOpRmAndRenameClearDescendantReadState(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)

	// 1. Recursive rm clears descendant read state.
	dir := filepath.Join(root, "dir")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "dir/a.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile(dir/a.txt): %v", err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rm", Path: "dir", Recursive: true}); err != nil {
		t.Fatalf("rm(dir, recursive): %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("external-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "dir/a.txt", Data: "blind-overwrite"})
	if err != nil {
		t.Fatalf("writeFile(dir/a.txt): %v", err)
	}
	if warn, _ := res["warning"].(string); warn == "" {
		t.Fatal("writeFile(dir/a.txt) after recursive rm and external recreate omitted blind-write warning")
	}

	// 2. Directory rename clears descendant read state under the old directory.
	dir2 := filepath.Join(root, "dir2")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "b.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "dir2/b.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile(dir2/b.txt): %v", err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "dir2", NewPath: "dir3"}); err != nil {
		t.Fatalf("rename(dir2, dir3): %v", err)
	}
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "b.txt"), []byte("external-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "dir2/b.txt", Data: "blind-overwrite"})
	if err != nil {
		t.Fatalf("writeFile(dir2/b.txt): %v", err)
	}
	if warn, _ := res2["warning"].(string); warn == "" {
		t.Fatal("writeFile(dir2/b.txt) after directory rename and external recreate omitted blind-write warning")
	}
}
