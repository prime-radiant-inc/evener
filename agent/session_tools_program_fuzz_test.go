//go:build evenerfuzz

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// FuzzShellToolsBufferedProgram drives the real registerShellTools handlers
// through their public Registry.ExecuteCall boundary. The execution environment
// is scripted: it records calls and returns only fuzzer-decoded values, so this
// target never starts a process, accesses the host filesystem, calls a provider,
// or observes wall time.
//
// The program invokes shell (on the non-streaming buffered path), list_dir,
// grep, and glob with schema-valid arguments. It checks:
//   - shell parse precedence, timeout clamping/capping, exact buffered-output
//     rendering, and clean propagation of cancellation/timeout/executor errors;
//   - list_dir's normalized depth/offset/limit forwarding plus its bounded,
//     record-oriented page and plain-text type markers;
//   - grep/glob's argument normalization, error propagation, and result format;
//   - deterministic replay: the same finite program produces identical results
//     and identical external-boundary call traces on a fresh fake environment.
//
// The fake is the execution-environment boundary, not a Evener-internal mock. It
// deliberately does not implement StreamingExecutor, keeping shell on the
// synchronous buffered path owned by session_tools_shell.go.
//
// Registry: native:agent:.:FuzzShellToolsBufferedProgram::session_tools_shell.go#registerShellTools
func FuzzShellToolsBufferedProgram(f *testing.F) {
	for _, seed := range [][]byte{
		nil,                              // normal success, defaults
		{1},                              // background rejected on buffered env
		{2},                              // timed-out result
		{4},                              // context-cancelled executor result
		{8},                              // ordinary executor error
		{16},                             // list_dir error
		{32},                             // grep error
		{64},                             // glob error
		{0, 0, 0, 1},                     // decodes a nonzero (now-inert) max-runtime byte
		{0, 0, 0, 6},                     // decodes a negative (now-inert) max-runtime byte
		stpForegroundOutputSeed(4, 3, 0), // default timeout caps at max timeout
		stpForegroundOutputSeed(4, 0, 4), // default timeout with no cap
		stpFilledSeed(96, 0xff),          // long background/list-error program
		stpFilledSeed(96, 0x55),          // long background/grep-error program
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		program := stpDecodeProgram(data)
		got := stpRunProgram(t, program)
		stpAssertProgram(t, program, got)

		// Replaying onto a fresh registry and external fake must preserve both the
		// model-facing results and the exact calls sent to the boundary.
		if replay := stpRunProgram(t, program); !reflect.DeepEqual(got, replay) {
			t.Fatalf("non-deterministic shell-tool replay:\nfirst=%#v\nsecond=%#v", got, replay)
		}
	})
}

func stpFilledSeed(n int, value byte) []byte {
	seed := make([]byte, n)
	for i := range seed {
		seed[i] = value
	}
	return seed
}

// stpForegroundOutputSeed makes command/description empty so the next bytes
// select nonempty no-newline stdout and stderr. This keeps fixed replay on the
// real buffered-output formatter while the defaultTimeout/maxTimeout selectors
// cover the session policy's precedence rule. maxRuntime is still decoded (it
// shapes the byte-program layout for existing seeds) but has no effect: the
// shell tool's max_runtime_ms argument was removed from the model-facing
// schema in commit 429e22d68 ("fix: hide shell runtime cap from models").
func stpForegroundOutputSeed(defaultTimeout, maxTimeout, maxRuntime byte) []byte {
	return []byte{
		0, defaultTimeout, maxTimeout, maxRuntime, // foreground flags and timeouts
		0, 0, // empty command/description suffixes
		2, 1, 0, // stdout: one non-newline character
		2, 1, 1, // stderr: one non-newline character
	}
}

// stpReader makes every byte slice a finite, bounded program. End-of-input is
// zero, so adding bytes only appends choices rather than changing earlier ones.
type stpReader struct {
	data []byte
	pos  int
}

func (r *stpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *stpReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *stpReader) text(max int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789_./-*"
	n := r.intn(max + 1)
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.intn(len(alphabet))]
	}
	return string(b)
}

func (r *stpReader) output() string {
	switch r.intn(5) {
	case 0:
		return ""
	case 1:
		return " \t"
	case 2:
		return r.text(24)
	case 3:
		return r.text(24) + "\n"
	default:
		return "line-" + r.text(18) + "\nnext-" + r.text(18)
	}
}

type stpProgram struct {
	background     bool
	timedOut       bool
	execErrorKind  int
	listError      bool
	grepError      bool
	globError      bool
	defaultTimeout int
	maxTimeout     int
	maxRuntime     int
	command        string
	description    string
	stdout         string
	stderr         string
	exitCode       int
	durationMS     int64

	listPath    string
	listDepth   int
	listOffset  int
	listLimit   int
	listEntries []execenv.DirEntry

	grepPattern string
	grepPath    string
	grepGlob    string
	grepCI      bool
	grepMax     int
	grepMode    string
	grepOutput  string

	globPattern string
	globPath    string
	globMatches []string
}

func stpDecodeProgram(data []byte) stpProgram {
	r := &stpReader{data: data}
	flags := r.next()
	p := stpProgram{
		background:    flags&1 != 0,
		timedOut:      flags&2 != 0,
		execErrorKind: int((flags >> 2) & 3),
		listError:     flags&16 != 0,
		grepError:     flags&32 != 0,
		globError:     flags&64 != 0,
	}

	p.defaultTimeout = []int{0, 500, 1000, 2500, 5000}[r.intn(5)]
	p.maxTimeout = []int{0, 500, 1000, 2000, 4000}[r.intn(5)]
	p.maxRuntime = []int{0, 1, 999, 1000, 1500, 5000, -1}[r.intn(7)]
	p.command = "cmd_" + r.text(20)
	p.description = r.text(20)
	p.stdout = r.output()
	p.stderr = r.output()
	p.exitCode = []int{-1, 0, 1, 42, 124}[r.intn(5)]
	p.durationMS = int64([]int{0, 1, 17, 999, 2000}[r.intn(5)])

	p.listPath = "/virtual/" + r.text(12)
	p.listDepth = []int{-2, 0, 1, 2, 5}[r.intn(5)]
	p.listOffset = []int{-2, 0, 1, 2, 7, 99}[r.intn(6)]
	p.listLimit = []int{-2, 0, 1, 2, 5, 9}[r.intn(6)]
	p.listEntries = []execenv.DirEntry{
		{Name: "directory", IsDir: true},
		{Name: "link", IsSymlink: true, Size: 7},
		{Name: "program", IsExec: true, Size: 11},
		{Name: "plain", Size: 13},
	}
	for i, n := 0, r.intn(5); i < n; i++ {
		entry := execenv.DirEntry{
			Name: "entry_" + strconv.Itoa(i) + "_" + r.text(8),
			Size: int64(r.intn(1000)),
		}
		switch r.intn(4) {
		case 1:
			entry.IsDir = true
		case 2:
			entry.IsSymlink = true
		case 3:
			entry.IsExec = true
		}
		p.listEntries = append(p.listEntries, entry)
	}

	p.grepPattern = r.text(16)
	p.grepPath = "/virtual/" + r.text(12)
	p.grepGlob = r.text(12)
	p.grepCI = r.next()%2 == 1
	p.grepMax = []int{-2, 0, 1, 7, 100, 999}[r.intn(6)]
	p.grepMode = []string{"content", "files_with_matches", "count"}[r.intn(3)]
	p.grepOutput = "grep:" + r.output()

	p.globPattern = r.text(16)
	p.globPath = "/virtual/" + r.text(12)
	for i, n := 0, r.intn(5); i < n; i++ {
		p.globMatches = append(p.globMatches, "match_"+strconv.Itoa(i)+"_"+r.text(10))
	}
	return p
}

// stpWorkDir is the fake environment's working directory. With no cwd argument
// in the program, the shell tool resolves this directory and passes it to the
// executor.
const stpWorkDir = "/virtual/work"

type stpError string

func (e stpError) Error() string { return string(e) }

const (
	errSTPExec stpError = "scripted exec failure"
	errSTPList stpError = "scripted list failure"
	errSTPGrep stpError = "scripted grep failure"
	errSTPGlob stpError = "scripted glob failure"
)

type stpExecCall struct {
	command   string
	timeoutMS int
	workDir   string
}

type stpListCall struct {
	path  string
	depth int
}

type stpGrepCall struct {
	pattern string
	path    string
	glob    string
	ci      bool
	max     int
	mode    string
}

type stpGlobCall struct {
	pattern string
	path    string
}

// stpEnv is an external-boundary fake. It is intentionally non-streaming: the
// presence of StreamCommand would take shell through the job-manager path rather
// than session_tools_shell.go's deterministic buffered branch.
type stpEnv struct {
	agenttest.FakeEnv
	execResult  execenv.ExecResult
	execErr     error
	listEntries []execenv.DirEntry
	listErr     error
	grepOutput  string
	grepErr     error
	globMatches []string
	globErr     error

	execCalls []stpExecCall
	listCalls []stpListCall
	grepCalls []stpGrepCall
	globCalls []stpGlobCall
}

func (e *stpEnv) ExecCommand(_ context.Context, command string, timeoutMS int, workDir string, _ map[string]string) (execenv.ExecResult, error) {
	e.execCalls = append(e.execCalls, stpExecCall{command: command, timeoutMS: timeoutMS, workDir: workDir})
	return e.execResult, e.execErr
}

func (e *stpEnv) ListDirectory(path string, depth int) ([]execenv.DirEntry, error) {
	e.listCalls = append(e.listCalls, stpListCall{path: path, depth: depth})
	return append([]execenv.DirEntry(nil), e.listEntries...), e.listErr
}

func (e *stpEnv) Grep(ctx context.Context, pattern, path, globFilter string, caseInsensitive bool, maxResults int, outputMode string, contextLines ...int) (string, error) {
	e.grepCalls = append(e.grepCalls, stpGrepCall{
		pattern: pattern,
		path:    path,
		glob:    globFilter,
		ci:      caseInsensitive,
		max:     maxResults,
		mode:    outputMode,
	})
	return e.grepOutput, e.grepErr
}

func (e *stpEnv) Glob(_ context.Context, pattern, path string, includeIgnored ...bool) ([]string, error) {
	e.globCalls = append(e.globCalls, stpGlobCall{pattern: pattern, path: path})
	return append([]string(nil), e.globMatches...), e.globErr
}

type stpToolResult struct {
	toolName   string
	callID     string
	output     string
	fullOutput string
	isError    bool
}

func stpProjectResult(result tool.ExecResult) stpToolResult {
	return stpToolResult{
		toolName:   result.ToolName,
		callID:     result.CallID,
		output:     result.Output,
		fullOutput: result.FullOutput,
		isError:    result.IsError,
	}
}

type stpRunResult struct {
	shell stpToolResult
	list  stpToolResult
	grep  stpToolResult
	glob  stpToolResult

	execCalls []stpExecCall
	listCalls []stpListCall
	grepCalls []stpGrepCall
	globCalls []stpGlobCall
}

func stpRunProgram(t *testing.T, p stpProgram) stpRunResult {
	t.Helper()
	env := &stpEnv{
		FakeEnv:     agenttest.FakeEnv{WorkDir: stpWorkDir},
		execResult:  execenv.ExecResult{Stdout: p.stdout, Stderr: p.stderr, ExitCode: p.exitCode, TimedOut: p.timedOut, DurationMS: p.durationMS},
		listEntries: append([]execenv.DirEntry(nil), p.listEntries...),
		grepOutput:  p.grepOutput,
		globMatches: append([]string(nil), p.globMatches...),
	}
	switch p.execErrorKind {
	case 1:
		env.execErr = context.Canceled
	case 2:
		env.execErr = errSTPExec
	case 3:
		env.execErr = context.DeadlineExceeded
	}
	if p.listError {
		env.listErr = errSTPList
	}
	if p.grepError {
		env.grepErr = errSTPGrep
	}
	if p.globError {
		env.globErr = errSTPGlob
	}

	reg := tool.NewRegistry()
	deps := &toolDeps{cmdTimeouts: func() (int, int) { return p.defaultTimeout, p.maxTimeout }}
	if err := registerShellTools(reg, nil, deps); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}
	if err := registerListingTools(reg, nil, deps); err != nil {
		t.Fatalf("registerListingTools: %v", err)
	}

	call := func(name string, args map[string]any) stpToolResult {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal %s args: %v", name, err)
		}
		return stpProjectResult(reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
			ID:        "stp-" + name,
			Name:      name,
			Arguments: raw,
			Type:      "function",
		}))
	}

	result := stpRunResult{}
	mode := string(shelltool.Foreground)
	if p.background {
		mode = string(shelltool.Background)
	}
	// max_runtime_ms was removed from the model-facing shell schema (commit
	// 429e22d68, "fix: hide shell runtime cap from models"); p.maxRuntime is
	// still decoded to keep the byte-program layout stable for existing seeds,
	// but it is no longer sent and has no effect on the real boundary.
	result.shell = call("shell", map[string]any{
		"command":     p.command,
		"description": p.description,
		"mode":        mode,
	})
	result.list = call("list_dir", map[string]any{
		"path":   p.listPath,
		"depth":  p.listDepth,
		"offset": p.listOffset,
		"limit":  p.listLimit,
	})
	result.grep = call("grep", map[string]any{
		"pattern":          p.grepPattern,
		"path":             p.grepPath,
		"glob_filter":      p.grepGlob,
		"case_insensitive": p.grepCI,
		"max_results":      p.grepMax,
		"output_mode":      p.grepMode,
	})
	result.glob = call("glob", map[string]any{
		"pattern": p.globPattern,
		"path":    p.globPath,
	})
	result.execCalls = append([]stpExecCall(nil), env.execCalls...)
	result.listCalls = append([]stpListCall(nil), env.listCalls...)
	result.grepCalls = append([]stpGrepCall(nil), env.grepCalls...)
	result.globCalls = append([]stpGlobCall(nil), env.globCalls...)
	return result
}

func stpAssertProgram(t *testing.T, p stpProgram, got stpRunResult) {
	t.Helper()
	stpAssertShell(t, p, got.shell, got.execCalls)
	stpAssertList(t, p, got.list, got.listCalls)
	stpAssertGrep(t, p, got.grep, got.grepCalls)
	stpAssertGlob(t, p, got.glob, got.globCalls)
	for _, result := range []stpToolResult{got.shell, got.list, got.grep, got.glob} {
		if result.callID == "" || result.toolName == "" {
			t.Fatalf("partial tool result: %#v", result)
		}
		if !utf8.ValidString(result.output) || !utf8.ValidString(result.fullOutput) {
			t.Fatalf("tool result is not valid UTF-8: %#v", result)
		}
	}
}

func stpAssertShell(t *testing.T, p stpProgram, result stpToolResult, calls []stpExecCall) {
	t.Helper()
	if result.toolName != "shell" || result.callID != "stp-shell" {
		t.Fatalf("shell identity = %#v", result)
	}
	if p.background {
		if !result.isError || !strings.Contains(result.fullOutput, "background requires a streaming") {
			t.Fatalf("buffered background result = %#v", result)
		}
		if len(calls) != 0 {
			t.Fatalf("buffered background called executor: %#v", calls)
		}
		return
	}
	if len(calls) != 1 {
		t.Fatalf("shell executor calls = %#v, want one", calls)
	}
	wantTimeout := stpExpectedTimeout(p.defaultTimeout, p.maxTimeout)
	// The program never sends a cwd argument, so resolveShellWorkingDir falls
	// back to the environment's working directory (commit f404322a3, "feat(agent):
	// add validated, optional cwd to the shell exec tool") and the executor
	// receives it explicitly.
	if call := calls[0]; call.command != p.command || call.timeoutMS != wantTimeout || call.workDir != stpWorkDir {
		t.Fatalf("shell executor call = %#v, want command=%q timeout=%d workdir=%q", call, p.command, wantTimeout, stpWorkDir)
	}
	wantError := p.execErrorKind != 0
	if result.isError != wantError {
		t.Fatalf("shell IsError = %v, want %v: %#v", result.isError, wantError, result)
	}
	wantOutput := stpExpectedBufferedOutput(p, wantTimeout)
	if result.fullOutput != wantOutput || result.output != wantOutput {
		t.Fatalf("shell output = %q / %q, want %q", result.output, result.fullOutput, wantOutput)
	}
}

func stpExpectedTimeout(defaultTimeout, maxTimeout int) int {
	timeout := defaultTimeout
	if maxTimeout > 0 && timeout > maxTimeout {
		timeout = maxTimeout
	}
	return timeout
}

func stpExpectedBufferedOutput(p stpProgram, timeout int) string {
	var b strings.Builder
	if strings.TrimSpace(p.stdout) != "" {
		b.WriteString(p.stdout)
		if !strings.HasSuffix(p.stdout, "\n") {
			b.WriteByte('\n')
		}
	}
	if strings.TrimSpace(p.stderr) != "" {
		b.WriteString(p.stderr)
		if !strings.HasSuffix(p.stderr, "\n") {
			b.WriteByte('\n')
		}
	}
	if p.execErrorKind == 1 && !p.timedOut {
		b.WriteString("[ERROR: Command was canceled before completion. Partial output is shown above.]\n")
	} else if p.timedOut {
		fmt.Fprintf(&b, "[ERROR: Command timed out after %dms. Partial output is shown above.\nYou can retry with a longer timeout by setting the max_runtime_ms parameter.]\n", timeout)
	}
	fmt.Fprintf(&b, "exit_code=%d duration_ms=%d timed_out=%t\n", p.exitCode, p.durationMS, p.timedOut)
	return b.String()
}

func stpAssertList(t *testing.T, p stpProgram, result stpToolResult, calls []stpListCall) {
	t.Helper()
	if result.toolName != "list_dir" || result.callID != "stp-list_dir" {
		t.Fatalf("list identity = %#v", result)
	}
	if len(calls) != 1 {
		t.Fatalf("list calls = %#v, want one", calls)
	}
	wantDepth := p.listDepth
	if wantDepth <= 0 {
		wantDepth = 1
	}
	if call := calls[0]; call.path != p.listPath || call.depth != wantDepth {
		t.Fatalf("list call = %#v, want path=%q depth=%d", call, p.listPath, wantDepth)
	}
	if p.listError {
		if !result.isError || !strings.Contains(result.fullOutput, errSTPList.Error()) {
			t.Fatalf("list error result = %#v", result)
		}
		return
	}
	if result.isError {
		t.Fatalf("list success became error: %#v", result)
	}
	stpAssertBoundedListing(t, p, result.fullOutput)
	if result.output != result.fullOutput {
		t.Fatalf("small list was unexpectedly truncated: %#v", result)
	}
}

func stpAssertBoundedListing(t *testing.T, p stpProgram, output string) {
	t.Helper()
	offset := p.listOffset
	if offset <= 0 {
		offset = 0
	}
	limit := p.listLimit
	if limit <= 0 {
		// An unset limit applies the handler's default, which exceeds every
		// program's entry count, so the page holds every remaining entry.
		limit = len(p.listEntries)
	}
	start := offset
	if start > len(p.listEntries) {
		start = len(p.listEntries)
	}
	end := start + limit
	if end > len(p.listEntries) {
		end = len(p.listEntries)
	}
	entries := p.listEntries[start:end]
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, stpRenderedDirEntry(entry))
	}
	prefix := strings.Join(lines, "\n")
	if prefix != "" {
		if !strings.HasPrefix(output, prefix+"\n\n") {
			t.Fatalf("listing prefix = %q, want records %q", output, prefix)
		}
		output = strings.TrimPrefix(output, prefix+"\n\n")
	}
	if end < len(p.listEntries) {
		if !strings.Contains(output, fmt.Sprintf("%d of %d entries (offset %d)", len(entries), len(p.listEntries), offset)) ||
			!strings.Contains(output, fmt.Sprintf("list_dir(offset=%d)", offset+len(entries))) {
			t.Fatalf("truncated listing footer = %q", output)
		}
		return
	}
	if offset > 0 {
		want := fmt.Sprintf("%d of %d entries (offset %d)", len(entries), len(p.listEntries), offset)
		if output != want {
			t.Fatalf("offset listing footer = %q, want %q", output, want)
		}
		return
	}
	want := fmt.Sprintf("%d entries", len(p.listEntries))
	if output != want {
		t.Fatalf("complete listing footer = %q, want %q", output, want)
	}
}

func stpRenderedDirEntry(entry execenv.DirEntry) string {
	line := entry.Name
	switch {
	case entry.IsDir:
		line += "/"
	case entry.IsSymlink:
		line += "@"
	case entry.IsExec:
		line += "*"
	}
	if !entry.IsDir {
		line += "\t" + strconv.FormatInt(entry.Size, 10)
	}
	return line
}

func stpAssertGrep(t *testing.T, p stpProgram, result stpToolResult, calls []stpGrepCall) {
	t.Helper()
	if result.toolName != "grep" || result.callID != "stp-grep" {
		t.Fatalf("grep identity = %#v", result)
	}
	if len(calls) != 1 {
		t.Fatalf("grep calls = %#v, want one", calls)
	}
	wantMax := p.grepMax
	if wantMax <= 0 {
		wantMax = 100
	}
	wantCall := stpGrepCall{pattern: p.grepPattern, path: p.grepPath, glob: p.grepGlob, ci: p.grepCI, max: wantMax, mode: p.grepMode}
	if calls[0] != wantCall {
		t.Fatalf("grep call = %#v, want %#v", calls[0], wantCall)
	}
	if p.grepError {
		// ExecuteCall preserves a handler's nonempty value as FullOutput even
		// when that handler also returns an error. grep deliberately returns the
		// partial search result with its error, unlike list_dir/glob's empty/nil
		// error values.
		if !result.isError || result.fullOutput != p.grepOutput || result.output != p.grepOutput {
			t.Fatalf("grep partial-error result = %#v, want %q", result, p.grepOutput)
		}
		return
	}
	if result.isError || result.fullOutput != p.grepOutput || result.output != p.grepOutput {
		t.Fatalf("grep result = %#v, want %q", result, p.grepOutput)
	}
}

func stpAssertGlob(t *testing.T, p stpProgram, result stpToolResult, calls []stpGlobCall) {
	t.Helper()
	if result.toolName != "glob" || result.callID != "stp-glob" {
		t.Fatalf("glob identity = %#v", result)
	}
	if len(calls) != 1 {
		t.Fatalf("glob calls = %#v, want one", calls)
	}
	wantCall := stpGlobCall{pattern: p.globPattern, path: p.globPath}
	if calls[0] != wantCall {
		t.Fatalf("glob call = %#v, want %#v", calls[0], wantCall)
	}
	if p.globError {
		if !result.isError || !strings.Contains(result.fullOutput, errSTPGlob.Error()) {
			t.Fatalf("glob error result = %#v", result)
		}
		return
	}
	want := strings.Join(p.globMatches, "\n")
	if result.isError || result.fullOutput != want || result.output != want {
		t.Fatalf("glob result = %#v, want %q", result, want)
	}
}

// FuzzStatefulSessionToolsProgram drives the real root-session registry for
// communicate, ask_user, update_goal, and compact_context, plus restore,
// round persistence, job transcript reads, runtime registry, and vision
// requests. It uses a scripted provider, a fake clock, and a DenyEnv. Job
// journal and output fixtures live under the test's temporary directory.
func FuzzStatefulSessionToolsProgram(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		{0},
		{1, 2, 3, 4},
		{1, 3, 3, 7},
		{5, 8, 13, 21, 34},
		{255, 0, 255, 0, 255, 0},
		{255, 1, 0, 255, 2, 3},
		{1, 2, 3},
		{5, 8, 13, 21},
		{255, 0, 255, 0},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, program []byte) {
		stmRunRestoreContracts(t, program)
		stmRunRoundContracts(t, program)
		stmRunJobTranscriptContracts(t, program)
		first := stpRun(t, program)
		second := stpRun(t, program)
		if first != second {
			t.Fatalf("stateful tool program was not deterministic:\nfirst=%#v\nsecond=%#v", first, second)
		}
	})
}

type stpTrace struct {
	Results      string
	Communicated bool
	Output       string
	AskPending   int
	GoalStatus   string
	GoalIters    int
	PinnedNote   string
	ForcePending bool
	Instructions string
}

type statefulToolProgramReader struct {
	data []byte
	pos  int
}

func (r *statefulToolProgramReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *statefulToolProgramReader) bool() bool { return r.next()&1 != 0 }

func (r *statefulToolProgramReader) word() string {
	words := []string{"alpha", "coverage", "decision", "note", "result"}
	return words[int(r.next())%len(words)]
}

func stpRun(t *testing.T, program []byte) stpTrace {
	t.Helper()
	r := &statefulToolProgramReader{data: program}
	s, env := stpNewSession(t, program)
	for _, name := range []string{"communicate", "ask_user", "update_goal", "compact_context"} {
		if registered := s.reg.Get(name); registered == nil || registered.Exec == nil {
			t.Fatalf("stateful tool %q was not registered", name)
		}
	}

	ctx := context.Background()
	var results []string
	stpExercisePinnedContracts(t, s, env, ctx, &results)

	steps := int(r.next()%10) + 1
	for step := 0; step < steps; step++ {
		switch r.next() % 8 {
		case 0:
			res := stpCall(t, s, env, ctx, fmt.Sprintf("communicate-%d", step), "communicate", stpCommunicateArgs(r.word(), r.bool()))
			stpRecord(&results, res)
		case 1:
			res := stpCall(t, s, env, ctx, fmt.Sprintf("ask-%d", step), "ask_user", stpAskArgs(r.word()))
			stpRecord(&results, res)
		case 2:
			before := s.askPendingCount()
			res := stpCall(t, s, env, ctx, fmt.Sprintf("ask-bad-%d", step), "ask_user", stpDuplicateAskArgs())
			if !res.IsError || s.askPendingCount() != before {
				t.Fatalf("invalid ask changed pending state: before=%d after=%d result=%#v", before, s.askPendingCount(), res)
			}
			stpRecord(&results, res)
		case 3:
			started, err := s.SetGoal(ctx, "goal "+r.word())
			if err != nil || started {
				t.Fatalf("SetGoal returned started=%v err=%v without a kick callback", started, err)
			}
			results = append(results, "set-goal")
		case 4:
			status := []string{"complete", "blocked", "invalid"}[int(r.next())%3]
			res := stpCall(t, s, env, ctx, fmt.Sprintf("goal-%d", step), "update_goal", map[string]any{"status": status})
			stpRecord(&results, res)
		case 5:
			note := r.word()
			if r.bool() {
				note = ""
			}
			res := stpCall(t, s, env, ctx, fmt.Sprintf("compact-%d", step), "compact_context", map[string]any{
				"note_to_self":            note,
				"compaction_instructions": r.word(),
			})
			stpRecord(&results, res)
		case 6:
			if instructions, ok := s.takeForceRequest(); ok {
				results = append(results, "consume-compact:"+instructions)
			} else {
				results = append(results, "consume-compact:none")
			}
		case 7:
			name := []string{"communicate", "ask_user", "update_goal", "compact_context"}[int(r.next())%4]
			res := s.reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "stp-raw", Name: name, Arguments: []byte{r.next(), r.next()}, Type: "function"})
			stpAssertResult(t, name, res)
			stpRecord(&results, res)
		}
	}

	status, iterations, _ := s.GoalStatus()
	s.mu.Lock()
	forcePending := s.forceRequested
	instructions := s.pendingInstructions
	s.mu.Unlock()
	return stpTrace{
		Results:      strings.Join(results, "|"),
		Communicated: s.communicated(),
		Output:       s.communicateOutput(),
		AskPending:   s.askPendingCount(),
		GoalStatus:   status,
		GoalIters:    iterations,
		PinnedNote:   s.pinnedNote(),
		ForcePending: forcePending,
		Instructions: instructions,
	}
}

func stpNewSession(t *testing.T, program []byte) (*Session, *agenttest.DenyEnv) {
	t.Helper()
	env := &agenttest.DenyEnv{WorkDir: t.TempDir(), Seed: stpSeed(program)}
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(llm.Request) llm.Response {
			return agenttest.FinalResponse("unused scripted boundary")
		},
	})
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		clock:            agenttest.NewFakeClock(),
	}
	cfg.testOnly = testConfig{
		skipGitSnapshot:     true,
		environmentInfo:     stpEnvironmentInfo,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
	}
	// The text-only gpt-5.2-codex row: a session model that sees tool-result
	// images natively skips image descriptions by default, and this program
	// pins the tool-side state around the describing call.
	s, err := NewSession(client, NewOpenAIProfile("gpt-5.2-codex"), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	return s, env
}

func stpEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "stateful-fuzz",
		OSVersion:  "stateful-fuzz",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func stpSeed(data []byte) uint64 {
	var out uint64
	for i, b := range data {
		if i == 8 {
			break
		}
		out |= uint64(b) << (8 * i)
	}
	return out
}

func stpExercisePinnedContracts(t *testing.T, s *Session, env *agenttest.DenyEnv, ctx context.Context, results *[]string) {
	t.Helper()
	s.Steer("queued before terminal communicate")
	first := stpCall(t, s, env, ctx, "communicate-first", "communicate", stpCommunicateArgs("first", true))
	if first.IsError || !s.communicated() || s.communicateOutput() == "" {
		t.Fatalf("first terminal communicate did not establish result state: %#v", first)
	}
	firstOutput := s.communicateOutput()
	stpRecord(results, first)

	second := stpCall(t, s, env, ctx, "communicate-second", "communicate", stpCommunicateArgs("second", true))
	if second.IsError || s.communicateOutput() != firstOutput {
		t.Fatalf("later terminal communicate replaced first result: first=%q now=%q result=%#v", firstOutput, s.communicateOutput(), second)
	}
	stpRecord(results, second)

	nonTerminal := stpCall(t, s, env, ctx, "communicate-progress", "communicate", stpCommunicateArgs("progress", false))
	if nonTerminal.IsError || s.communicateOutput() != firstOutput {
		t.Fatalf("non-terminal communicate changed terminal result: %#v", nonTerminal)
	}
	stpRecord(results, nonTerminal)

	pendingBefore := s.askPendingCount()
	validAsk := stpCall(t, s, env, ctx, "ask-valid", "ask_user", stpAskArgs("choice"))
	if validAsk.IsError || s.askPendingCount() != pendingBefore+1 {
		t.Fatalf("valid ask did not add exactly one pending question: before=%d after=%d result=%#v", pendingBefore, s.askPendingCount(), validAsk)
	}
	stpRecord(results, validAsk)
	invalidAsk := stpCall(t, s, env, ctx, "ask-invalid", "ask_user", stpDuplicateAskArgs())
	if !invalidAsk.IsError || s.askPendingCount() != pendingBefore+1 {
		t.Fatalf("semantic-invalid ask changed pending questions: %#v", invalidAsk)
	}
	stpRecord(results, invalidAsk)

	started, err := s.SetGoal(ctx, "finish deterministic coverage")
	if err != nil || started {
		t.Fatalf("SetGoal returned started=%v err=%v without a kick callback", started, err)
	}
	goal := stpCall(t, s, env, ctx, "goal-complete", "update_goal", map[string]any{"status": "complete"})
	status, _, ok := s.GoalStatus()
	if goal.IsError || !ok || status != "complete" {
		t.Fatalf("update_goal did not terminalize active goal: result=%#v status=%q ok=%v", goal, status, ok)
	}
	stpRecord(results, goal)
	noActive := stpCall(t, s, env, ctx, "goal-repeat", "update_goal", map[string]any{"status": "blocked"})
	if noActive.IsError || noActive.Output == "" || len(noActive.ToolState) == 0 {
		t.Fatalf("repeat update_goal did not report terminal goal: %#v", noActive)
	}
	if status, _, ok = s.GoalStatus(); !ok || status != "complete" {
		t.Fatalf("repeat update_goal changed goal status: %q", status)
	}
	stpRecord(results, noActive)

	compact := stpCall(t, s, env, ctx, "compact-first", "compact_context", map[string]any{
		"note_to_self":            "retain this evidence",
		"compaction_instructions": "keep protocol details",
	})
	if compact.IsError || s.pinnedNote() != "retain this evidence" {
		t.Fatalf("first compact did not retain note: %#v note=%q", compact, s.pinnedNote())
	}
	stpRecord(results, compact)
	duplicateCompact := stpCall(t, s, env, ctx, "compact-duplicate", "compact_context", map[string]any{
		"note_to_self":            "must not replace",
		"compaction_instructions": "must not replace",
	})
	if !duplicateCompact.IsError || s.pinnedNote() != "retain this evidence" {
		t.Fatalf("duplicate compact clobbered pending note: %#v note=%q", duplicateCompact, s.pinnedNote())
	}
	stpRecord(results, duplicateCompact)
	if instructions, ok := s.takeForceRequest(); !ok || instructions != "keep protocol details" {
		t.Fatalf("force compact request = %q, %v", instructions, ok)
	}
	clear := stpCall(t, s, env, ctx, "compact-clear", "compact_context", map[string]any{"note_to_self": ""})
	if clear.IsError || s.pinnedNote() != "" {
		t.Fatalf("compact clear did not clear note: %#v note=%q", clear, s.pinnedNote())
	}
	stpRecord(results, clear)
}

func stpCommunicateArgs(message string, endTurn bool) map[string]any {
	next := tool.CommunicateNextSendAndEndTurn
	if !endTurn {
		next = tool.CommunicateNextSendAndContinue
	}
	return map[string]any{
		"content": message,
		"next":    next,
		"output": map[string]any{
			"message":   "structured " + message,
			"data":      map[string]any{"kind": message},
			"artifacts": []any{"artifact-" + message},
		},
	}
}

func stpAskArgs(word string) map[string]any {
	return map[string]any{
		"questions": []any{map[string]any{
			"header":   "Choice",
			"question": "Choose " + word,
			"options": []any{
				map[string]any{"label": "first", "description": "first option", "recommended": true},
				map[string]any{"label": "second", "description": "second option"},
			},
		}},
	}
}

func stpDuplicateAskArgs() map[string]any {
	return map[string]any{
		"questions": []any{map[string]any{
			"header":   "Choice",
			"question": "duplicate labels",
			"options": []any{
				map[string]any{"label": "same", "description": "one"},
				map[string]any{"label": "same", "description": "two"},
			},
		}},
	}
}

func stpCall(t *testing.T, s *Session, env *agenttest.DenyEnv, ctx context.Context, id, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	res := s.reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: id, Name: name, Arguments: raw, Type: "function"})
	stpAssertResult(t, name, res)
	return res
}

func stpAssertResult(t *testing.T, name string, res tool.ExecResult) {
	t.Helper()
	if res.ToolName != name || res.CallID == "" {
		t.Fatalf("malformed %s result: %#v", name, res)
	}
	if !utf8.ValidString(res.Output) || !utf8.ValidString(res.FullOutput) {
		t.Fatalf("%s returned invalid UTF-8", name)
	}
	if len(res.ToolState) > 0 && !json.Valid(res.ToolState) {
		t.Fatalf("%s returned invalid tool state: %q", name, res.ToolState)
	}
}

func stpRecord(results *[]string, res tool.ExecResult) {
	*results = append(*results, fmt.Sprintf("%s:%t:%s", res.ToolName, res.IsError, res.Output))
}

// FuzzShellNotificationRenderProgram exercises durable-record projection,
// terminal excerpt resolution, and all three notification render shapes. The
// job store and output log live below t.TempDir; no process or provider runs.
func FuzzShellNotificationRenderProgram(f *testing.F) {
	f.Add(uint8(0), "short output\n", "exit_zero")
	f.Add(uint8(1), strings.Repeat("x", delivery.TerminalExcerptBytes+20), "done")
	f.Add(uint8(2), "frame", "output_match: ready")
	f.Add(uint8(3), "watch body", "event: ASSISTANT_TEXT_END")
	f.Add(uint8(4), "missing", "not_found")
	f.Add(uint8(5), "running", "")
	f.Add(uint8(6), strings.Repeat("delegate\n", 1200), "completed")
	f.Add(uint8(7), "ignored", "watch")
	f.Add(uint8(8), "", "empty_output")
	f.Add(uint8(9), "default event", "")
	f.Add(uint8(16), "lane output", "completed")
	f.Add(uint8(22), "lane output", "completed")

	f.Fuzz(func(t *testing.T, mode uint8, content, reason string) {
		if len(content) > delivery.TerminalExcerptBytes*2 {
			content = content[:delivery.TerminalExcerptBytes*2]
		}
		jm := newTestJM(t)
		defer func() { _ = jm.Close() }()
		s := &Session{id: jm.SessionID(), jobManager: jm}

		code := int(mode%7) - 2
		jobProv := provenance.WithWatch(nil, "watch-job", "gen", "delivery-job", jm.SessionID(), "caller")
		noteProv := provenance.WithWatch(nil, "watch-note", "gen", "delivery-note", jm.SessionID(), "caller")
		rec := &jobstore.JobRecord{
			JobID: "job_render", Type: jobstore.JobShell, Status: jobstore.StatusCompleted,
			Reason: reason, OutputBytes: int64(len(content)),
			ExitCode: &code, Provenance: jobProv,
		}
		if mode&4 != 0 {
			rec.NotificationProvenance = noteProv
		}
		n := delivery.FromRecord(rec)
		if n.Provenance == rec.Provenance || (rec.NotificationProvenance != nil && n.Provenance == rec.NotificationProvenance) {
			t.Fatal("notification provenance was not cloned")
		}

		var excerpt delivery.NotificationExcerpt
		terminalWithOutput := false
		switch mode % 8 {
		case 0, 1:
			writeFinishedJobWithOutput(t, jm, rec.JobID, rec.Type, content)
			terminalWithOutput = true
			excerpt = s.terminalNotificationExcerpt(n)
		case 2:
			n = delivery.WatchSendTokenNotification("job_render", jobstore.WatchSendState{
				Key:        jobstore.WatchSendKey{ResolvedWatchedIdentity: "job_render", ResolvedSendTo: "caller"},
				DeliveryID: "delivery-1", TriggerReason: reason,
			})
			n.WatchSendFrame = content
			excerpt = s.terminalNotificationExcerpt(n)
		case 3:
			n.JobID = ""
			n.Status = delivery.JobNotificationEventWatch
			excerpt = s.terminalNotificationExcerpt(n)
		case 4:
			excerpt = s.terminalNotificationExcerpt(n) // no durable record
		case 5:
			running, err := createTestShell(jm, createShellOpts{Command: "scripted"})
			if err != nil {
				t.Fatalf("create running shell: %v", err)
			}
			n.JobID = running.JobID
			n.Status = string(jobstore.StatusRunning)
			excerpt = s.terminalNotificationExcerpt(n)
		case 6:
		case 7:
			n.Status = delivery.JobNotificationEventWatch
			excerpt = s.terminalNotificationExcerpt(n)
		}
		if mode&8 != 0 {
			n.Status = ""
		}
		block := delivery.FormatJobNotificationBlock(n, excerpt, delivery.TranscriptReaderDirect)
		if !utf8.ValidString(block) || !strings.HasPrefix(block, "<job-notification ") || !strings.HasSuffix(block, "</job-notification>") {
			t.Fatalf("malformed notification block: %q", block)
		}
		if terminalWithOutput && content != "" && excerpt.Text == "" {
			t.Fatalf("terminal output was not excerpted: mode=%d len=%d", mode, len(content))
		}
		if !terminalWithOutput && excerpt != (delivery.NotificationExcerpt{}) {
			t.Fatalf("watch notification received terminal excerpt: %+v", excerpt)
		}
		if got := delivery.NotificationTranscriptRef(n); got == "" && n.JobID != "" {
			t.Fatal("job notification has no transcript reference fallback")
		}
		if mode&8 != 0 && n.WatchSend == nil && !strings.Contains(block, `event="running"`) {
			t.Fatalf("empty status did not render the default running event: %q", block)
		}
	})
}
