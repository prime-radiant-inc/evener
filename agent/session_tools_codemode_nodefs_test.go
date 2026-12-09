package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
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
	raw, err := host.FSOp(context.Background(), req)
	if err != nil {
		return nil, err
	}
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("fs.%s(%q) returned %T, want a result object", req.Op, req.Path, raw)
	}
	return m, nil
}

func fsErrCode(t *testing.T, host *sessionCodeBridgeHost, req codemodewire.FSCallPayload) string {
	t.Helper()
	_, err := host.FSOp(context.Background(), req)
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

// TestCodeFSOpPreservesLiteralPathBytes pins that a run_code fs operation
// keeps the path's literal bytes: filenames with leading or trailing spaces
// are legal and must not be trimmed, and an EMPTY path names no entry at all —
// exists answers false and every other op reports it missing.
func TestCodeFSOpPreservesLiteralPathBytes(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	spaced := " spaced.txt "
	if err := os.WriteFile(filepath.Join(root, spaced), []byte("spaced body"), 0o644); err != nil {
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
// (an unsupported encoding on a missing file answers EINVAL, not ENOENT), and
// binary/ascii are accepted — ascii as Node's masked 7-bit decode.
func TestCodeFSOpReadFileValidatesEncodingBeforeReading(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte{0x80, 0x41, 0xe9}, 0o644); err != nil {
		t.Fatal(err)
	}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "missing.txt", Encoding: "utf16le"}); got != "EINVAL" {
		t.Fatalf("readFile(missing, utf16le) code = %q, want EINVAL before any read", got)
	}

	latin, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "binary"})
	if err != nil {
		t.Fatalf("readFile(binary): %v", err)
	}
	if got, _ := latin["data"].(string); got != "\u0080A\u00e9" {
		t.Fatalf("readFile(binary) = %q, want latin1 decoding", got)
	}
	ascii, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "ascii"})
	if err != nil {
		t.Fatalf("readFile(ascii): %v", err)
	}
	if got, _ := ascii["data"].(string); got != "\x00Ai" {
		t.Fatalf("readFile(ascii) = %q, want 7-bit masked decoding", got)
	}

	if err := os.WriteFile(filepath.Join(root, "b64u.bin"), []byte{0xfb, 0xff}, 0o644); err != nil {
		t.Fatal(err)
	}
	b64url, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "b64u.bin", Encoding: "base64url"})
	if err != nil {
		t.Fatalf("readFile(base64url): %v", err)
	}
	if got, _ := b64url["data"].(string); got != "-_8" {
		t.Fatalf("readFile(base64url) = %q, want %q", got, "-_8")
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

	entries, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "."})
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if env.budgetedCalls == 0 {
		t.Fatal("readdir never went through the budgeted lister")
	}
	typed, ok := entries["entries"].([]codeFSDirent)
	if !ok {
		t.Fatalf("readdir entries type = %T, want []codeFSDirent", entries["entries"])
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

	// A directory with exactly the cap succeeds completely.
	big := filepath.Join(root, "bigdir")
	if err := os.MkdirAll(big, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range codeFSMaxReaddirEntries {
		if err := os.WriteFile(filepath.Join(big, "e"+strconv.Itoa(i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	exact, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "bigdir"})
	if err != nil {
		t.Fatalf("readdir(exact-cap dir): %v", err)
	}
	exactEntries, _ := exact["entries"].([]codeFSDirent)
	if len(exactEntries) != codeFSMaxReaddirEntries {
		t.Fatalf("readdir(exact-cap dir) returned %d entries, want %d", len(exactEntries), codeFSMaxReaddirEntries)
	}

	// Adding one more entry crosses the cap and must surface EFBIG rather than truncating silently.
	if err := os.WriteFile(filepath.Join(big, "e_overflow"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "bigdir"}); got != "EFBIG" {
		t.Fatalf("readdir(over-cap dir) code = %q, want EFBIG", got)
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
	listing, err := fsOp(t, host2, codemodewire.FSCallPayload{Op: "readdir", Path: "dirA"})
	if err != nil {
		t.Fatalf("readdir(dirA rewritten to dirB): %v", err)
	}
	entries, _ := listing["entries"].([]codeFSDirent)
	if len(entries) != 1 || entries[0].Name != "from-b.txt" {
		t.Fatalf("readdir(rewritten) = %+v, want [from-b.txt]", entries)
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
	// filename, leaving the trimmed neighbor unread.
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt "), []byte("trailing-space"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "notes.txt ", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of trailing-space filename: %v", err)
	}
	if warn := guard.ReadBeforeWriteWarning("notes.txt "); warn != "" {
		t.Fatalf("reading literal trailing-space filename must clear its own warning, got %q", warn)
	}
	if warn := guard.ReadBeforeWriteWarning("notes.txt"); warn == "" {
		t.Fatal("reading \"notes.txt \" must not credit \"notes.txt\" on the read-before-write rail")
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

	entries, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "a"})
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	list, ok := entries["entries"].([]codeFSDirent)
	if !ok || len(list) != 1 {
		t.Fatalf("readdir entries = %#v, want one typed f.txt entry", entries["entries"])
	}
	if list[0].Name != "f.txt" || list[0].Kind != "file" {
		t.Fatalf("readdir entry = %#v, want a regular f.txt", list[0])
	}

	st, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "a/f.txt"})
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st["size"] != float64(10) || st["isDir"] != false || st["isRegular"] != true {
		t.Fatalf("stat = %#v, want a 10-byte regular file", st)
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
	if lst["isSymlink"] != true {
		t.Fatalf("lstat(link) = %#v, want isSymlink", lst)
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

	_, err := host.FSOp(context.Background(), codemodewire.FSCallPayload{Op: "readFile", Path: "big.bin"})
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
}

// --- End-to-end over a real code worker ---

var nodefsRealWorkerBinFixture struct {
	once sync.Once
	path string
	skip string
	err  error
}

// nodefsRealWorkerBinary compiles ../cmd/evener once per test binary into the
// agent tests' shared temp root with CGO_ENABLED=0, so the spawned code worker
// runs the real bootstrap.js end to end. Outside the mono-repo checkout it
// skips gracefully.
func nodefsRealWorkerBinary(t *testing.T) string {
	t.Helper()
	nodefsRealWorkerBinFixture.once.Do(func() {
		repoRoot, err := filepath.Abs("..")
		if err != nil {
			nodefsRealWorkerBinFixture.err = fmt.Errorf("resolve repo root: %w", err)
			return
		}
		cmdDir := filepath.Join(repoRoot, "cmd", "evener")
		if info, err := os.Stat(cmdDir); err != nil || !info.IsDir() {
			nodefsRealWorkerBinFixture.skip = "cmd/evener not present beside agent module"
			return
		}
		var outDir string
		if sharedAgentTempRoot != "" {
			outDir, err = os.MkdirTemp(sharedAgentTempRoot, "evener-nodefs-bin-*")
		} else {
			outDir, err = os.MkdirTemp("", "evener-nodefs-bin-*")
		}
		if err != nil {
			nodefsRealWorkerBinFixture.err = fmt.Errorf("create binary temp dir: %w", err)
			return
		}
		outPath := filepath.Join(outDir, "evener")
		cmd := exec.Command("go", "build", "-o", outPath, "./cmd/evener")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			nodefsRealWorkerBinFixture.err = fmt.Errorf("go build ./cmd/evener: %w\n%s", err, string(out))
			return
		}
		nodefsRealWorkerBinFixture.path = outPath
	})
	if nodefsRealWorkerBinFixture.skip != "" {
		t.Skip(nodefsRealWorkerBinFixture.skip)
	}
	if nodefsRealWorkerBinFixture.err != nil {
		t.Fatalf("%v", nodefsRealWorkerBinFixture.err)
	}
	return nodefsRealWorkerBinFixture.path
}

func runCodeCell(t *testing.T, sess *Session, code string) tool.ExecResult {
	t.Helper()
	res, err := sess.execRunCode(context.Background(), map[string]any{"code": code})
	if err != nil {
		t.Fatalf("execRunCode: %v", err)
	}
	execRes, ok := res.(tool.ExecResult)
	if !ok {
		t.Fatalf("execRunCode returned %T, want tool.ExecResult", res)
	}
	if execRes.IsError {
		t.Fatalf("run_code cell failed: %s", execRes.Output)
	}
	return execRes
}

// cellResultDoc decodes the JSON document a cell returned from run_code's
// output projection: the first line is the encoded return value, the rest is
// the workspace manifest.
func cellResultDoc(t *testing.T, res tool.ExecResult) string {
	t.Helper()
	firstLine, _, _ := strings.Cut(res.Output, "\n")
	var doc string
	if err := json.Unmarshal([]byte(firstLine), &doc); err != nil {
		t.Fatalf("cell output %q: %v", res.Output, err)
	}
	return doc
}

// TestRunCodeNodeFsBuiltinsEndToEnd drives a real code worker through the
// session bridge: dynamic import(), require(), the read-only fs surface,
// path, Buffer, and process.cwd() all resolve inside one cell, and a bound
// fs/promises module singleton survives the workspace snapshot/restore into
// a cold replacement worker.
func TestRunCodeNodeFsBuiltinsEndToEnd(t *testing.T) {
	t.Parallel()
	bin := nodefsRealWorkerBinary(t)

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes", "alpha.txt"), []byte("alpha body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes", "beta.txt"), []byte("beta body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{bin, "_code-worker"},
			testOnly:          testConfig{noSyncJobStore: true},
		}),
	)
	_ = drainEvents(sess)

	rootLit, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	cell1 := `
		const fsi = await import('fs');
		const req = require('fs');
		const fsp = await import('fs/promises');
		const text = fs.readFileSync('notes/alpha.txt', 'utf8');
		const names = fs.readdirSync('notes').sort();
		const st = fs.statSync('notes/alpha.txt');
		const viaPromises = await fs.promises.readFile('notes/alpha.txt', 'utf8');
		return JSON.stringify([
			typeof fsi.readFileSync === 'function',
			req === fs,
			typeof fsp.readFile === 'function',
			text === 'alpha body\n',
			JSON.stringify(names) === JSON.stringify(['alpha.txt', 'beta.txt']),
			st.isFile() === true && st.isDirectory() === false && typeof st.size === 'number',
			viaPromises === 'alpha body\n',
			path.join('notes', 'alpha.txt') === 'notes/alpha.txt',
			Buffer.from('hi').toString('base64') === 'aGk=',
			process.cwd() === ` + string(rootLit) + `,
		]);
	`
	res1 := runCodeCell(t, sess, cell1)
	var checks []bool
	if err := json.Unmarshal([]byte(cellResultDoc(t, res1)), &checks); err != nil {
		t.Fatalf("cell 1 result = %q: %v", res1.Output, err)
	}
	if len(checks) != 10 {
		t.Fatalf("cell 1 result = %q, want 10 checks", res1.Output)
	}
	for i, ok := range checks {
		if !ok {
			t.Fatalf("cell 1 check %d failed: %s", i, res1.Output)
		}
	}

	// Evict the session's worker so the next cell cold-starts a fresh worker
	// and must restore fsp from the workspace snapshot.
	sess.codeWorkerPool.CloseSessionWorker(sess.id)

	res2 := runCodeCell(t, sess, `
		const text = await fsp.readFile('notes/alpha.txt', 'utf8');
		return JSON.stringify([typeof fsp.readFile === 'function', text === 'alpha body\n']);
	`)
	var restored []bool
	if err := json.Unmarshal([]byte(cellResultDoc(t, res2)), &restored); err != nil {
		t.Fatalf("cell 2 result = %q: %v", res2.Output, err)
	}
	if len(restored) != 2 || !restored[0] || !restored[1] {
		t.Fatalf("fsp did not survive the snapshot/restore: %s", res2.Output)
	}
}

// TestRunCodeNodeFsConfinedEndToEnd pins the confinement contract through the
// full stack: on a sandbox-anchored environment, symlinked leaves, rooted
// traversal, and absolute escapes all answer Node-shaped EACCES.
func TestRunCodeNodeFsConfinedEndToEnd(t *testing.T) {
	t.Parallel()
	bin := nodefsRealWorkerBinary(t)

	stateRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateRoot, "secret.txt"), []byte("HOST_SIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	confined, err := execenv.NewConfinedFileEnvironment(stateRoot, "ws")
	if err != nil {
		t.Fatalf("NewConfinedFileEnvironment: %v", err)
	}
	t.Cleanup(confined.Cleanup)
	wsRoot := filepath.Join(stateRoot, "ws")
	if err := os.WriteFile(filepath.Join(wsRoot, "inside.txt"), []byte("inside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../secret.txt", filepath.Join(wsRoot, "link.txt")); err != nil {
		t.Fatal(err)
	}

	sess := newSession(t,
		withEnv(confined),
		withConfig(SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{bin, "_code-worker"},
			testOnly:          testConfig{noSyncJobStore: true},
		}),
	)
	_ = drainEvents(sess)

	res := runCodeCell(t, sess, `
		let symlinkCode = '';
		try { fs.readFileSync('link.txt', 'utf8'); } catch (e) { symlinkCode = e.code; }
		let travCode = '';
		try { fs.statSync('../../secret.txt'); } catch (e) { travCode = e.code; }
		let escCode = '';
		try { fs.readFileSync('/etc/hostname', 'utf8'); } catch (e) { escCode = e.code; }
		let inside = '';
		try { inside = fs.readFileSync('inside.txt', 'utf8'); } catch (e) { inside = 'err:' + e.code; }
		return JSON.stringify([symlinkCode, travCode, escCode, inside]);
	`)
	var got []string
	if err := json.Unmarshal([]byte(cellResultDoc(t, res)), &got); err != nil {
		t.Fatalf("confined cell result = %q: %v", res.Output, err)
	}
	if len(got) != 4 {
		t.Fatalf("confined cell result = %q, want 4 verdicts", res.Output)
	}
	for i, want := range []string{"EACCES", "EACCES", "EACCES", "inside\n"} {
		if got[i] != want {
			t.Fatalf("confined verdict %d = %q, want %q (all: %s)", i, got[i], want, res.Output)
		}
	}
}
