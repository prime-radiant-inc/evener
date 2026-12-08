//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
)

// mcpHelperToolNames is the exact surface an opted-in ACP session's evener MCP
// server advertises. The names are native tool names, not human copy: they are
// the contract the harness calls.
var mcpHelperToolNames = []string{
	"notes_read",
	"notes_agent_set",
	"urls_add",
	"urls_remove",
	"task_list",
	"memory_read",
	"memory_write",
	"memory_edit",
	"memory_search",
	"memory_delete",
}

// mcpMutatingToolNames names the surface tools whose calls change durable
// state, so a call with no live prompt to belong to is refused.
var mcpMutatingToolNames = []string{
	"notes_agent_set",
	"urls_add",
	"urls_remove",
	"memory_write",
	"memory_edit",
	"memory_delete",
}

const (
	mcpHelperInFifo   = "helper-in.fifo"
	mcpHelperOutFifo  = "helper-out.fifo"
	mcpHelperCallWait = 10 * time.Second
)

// mcpHelperPreReport is the wire peer's safe account of launching the helper
// while it is still answering session/new. It carries shapes only — booleans,
// counts, tool names and JSON-RPC codes. The descriptor's command, argv and
// environment values never reach disk or test output: the grant is ephemeral.
type mcpHelperPreReport struct {
	Descriptors        int      `json:"descriptors"`
	CommandAbsolute    bool     `json:"command_absolute"`
	ArgCount           int      `json:"arg_count"`
	Launched           bool     `json:"launched"`
	LaunchedDescriptor bool     `json:"launched_descriptor"`
	Initialized        bool     `json:"initialized"`
	Listed             bool     `json:"listed"`
	Tools              []string `json:"tools,omitempty"`
	PreCommitCall      string   `json:"pre_commit_call,omitempty"`
	PreCommitErrorCode int      `json:"pre_commit_error_code,omitempty"`
	Outcome            string   `json:"outcome,omitempty"`
}

// mcpHelperDescriptor is the peer's decode of the single descriptor the worker
// supplied. Its values are used only to launch the helper, never persisted.
type mcpHelperDescriptor struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     []acp.EnvVariable `json:"env"`
}

type mcpReplyClass string

const (
	mcpReplyResult  mcpReplyClass = "result"
	mcpReplyError   mcpReplyClass = "error"
	mcpReplyEOF     mcpReplyClass = "eof"
	mcpReplyTimeout mcpReplyClass = "timeout"
	mcpReplyChannel mcpReplyClass = "channel"
)

// mcpSession is one helper's stdio MCP channel. The decoder runs on its own
// goroutine because a helper's channel can outlive the process that started it.
type mcpSession struct {
	enc     *json.Encoder
	frames  chan json.RawMessage
	cmd     *exec.Cmd
	closers []io.Closer
	dead    bool
}

func newMCPSession(cmd *exec.Cmd, stdin io.Writer, stdout io.Reader, closers []io.Closer) *mcpSession {
	s := &mcpSession{
		enc:     json.NewEncoder(stdin),
		frames:  make(chan json.RawMessage, 32),
		cmd:     cmd,
		closers: closers,
	}
	go func() {
		defer close(s.frames)
		dec := json.NewDecoder(stdout)
		for {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return
			}
			s.frames <- raw
		}
	}()
	return s
}

func (s *mcpSession) notify(method string) error {
	return s.enc.Encode(map[string]any{"jsonrpc": "2.0", "method": method})
}

// call sends one request and classifies the answer by request id. A frame with
// an error object is a JSON-RPC error, distinct from a result that marks a
// tool-level refusal; the caller decides which shape the contract requires.
func (s *mcpSession) call(id int, method string, params any, within time.Duration) (json.RawMessage, mcpReplyClass, int) {
	if s.dead {
		return nil, mcpReplyChannel, 0
	}
	if err := s.enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		s.dead = true
		return nil, mcpReplyChannel, 0
	}
	timer := time.NewTimer(within)
	defer timer.Stop()
	for {
		select {
		case raw, ok := <-s.frames:
			if !ok {
				s.dead = true
				return nil, mcpReplyEOF, 0
			}
			var frame struct {
				ID     json.RawMessage
				Result json.RawMessage
				Error  json.RawMessage
			}
			if json.Unmarshal(raw, &frame) != nil {
				continue
			}
			if len(frame.ID) == 0 {
				continue
			}
			if string(frame.ID) != strconv.Itoa(id) {
				continue
			}
			if len(frame.Error) > 0 && string(frame.Error) != "null" {
				var errorObject struct {
					Code int `json:"code"`
				}
				_ = json.Unmarshal(frame.Error, &errorObject)
				return nil, mcpReplyError, errorObject.Code
			}
			if len(frame.Result) == 0 || string(frame.Result) == "null" {
				return nil, mcpReplyChannel, 0
			}
			return frame.Result, mcpReplyResult, 0
		case <-timer.C:
			s.dead = true
			return nil, mcpReplyTimeout, 0
		}
	}
}

// close ends the helper through its process and channel ends. Nothing is left
// running for a later test to trip over.
func (s *mcpSession) close() {
	if s == nil {
		return
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
	}
	for _, closer := range s.closers {
		_ = closer.Close()
	}
}

func mcpInitializeParams() map[string]any {
	return map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "acp-mcp-helper-peer", "version": "1"},
	}
}

func mcpHelperEnv(entries []acp.EnvVariable) []string {
	env := os.Environ()
	for _, entry := range entries {
		env = append(env, entry.Name+"="+entry.Value)
	}
	return env
}

// startMCPHelperOverFifos launches the descriptor's own executable with the
// fixture's named pipes as its stdio, then speaks MCP over those pipes. The
// peer owns both directions while it is still answering session/new.
func startMCPHelperOverFifos(descriptor mcpHelperDescriptor) (*mcpSession, error) {
	for _, name := range []string{mcpHelperInFifo, mcpHelperOutFifo} {
		if err := syscall.Mkfifo(name, 0600); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("create the helper channel: %w", err)
		}
	}
	in, err := os.OpenFile(mcpHelperInFifo, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open the helper's stdin channel: %w", err)
	}
	out, err := os.OpenFile(mcpHelperOutFifo, os.O_RDWR, 0)
	if err != nil {
		_ = in.Close()
		return nil, fmt.Errorf("open the helper's stdout channel: %w", err)
	}
	stdin, err := os.OpenFile(mcpHelperInFifo, os.O_RDONLY, 0)
	if err != nil {
		_ = in.Close()
		_ = out.Close()
		return nil, fmt.Errorf("open the helper's stdin: %w", err)
	}
	stdout, err := os.OpenFile(mcpHelperOutFifo, os.O_WRONLY, 0)
	if err != nil {
		_ = in.Close()
		_ = out.Close()
		_ = stdin.Close()
		return nil, fmt.Errorf("open the helper's stdout: %w", err)
	}
	cmd := exec.Command(descriptor.Command, descriptor.Args...)
	cmd.Env = mcpHelperEnv(descriptor.Env)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		_ = out.Close()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("launch the helper: %w", err)
	}
	return newMCPSession(cmd, in, out, []io.Closer{in, out, stdin, stdout}), nil
}

// probeMCPHelperBeforeBinding runs while the peer is still handling
// session/new, before it replies. The helper answers initialize and tools/list
// against its issuing worker; any tools/call is expected to be refused with a
// JSON-RPC error because no binding has committed yet.
func probeMCPHelperBeforeBinding(rawServers json.RawMessage) {
	var servers []json.RawMessage
	if len(rawServers) > 0 && string(rawServers) != "null" {
		_ = json.Unmarshal(rawServers, &servers)
	}
	report := mcpHelperPreReport{Descriptors: len(servers)}
	defer func() { writeMCPHelperReport("mcp-helper-pre.json", report) }()
	if len(servers) != 1 {
		report.Outcome = "descriptor-count"
		return
	}
	var descriptor mcpHelperDescriptor
	if err := json.Unmarshal(servers[0], &descriptor); err != nil {
		report.Outcome = "descriptor-decode"
		return
	}
	report.CommandAbsolute = filepath.IsAbs(descriptor.Command)
	report.ArgCount = len(descriptor.Args)
	if !report.CommandAbsolute {
		report.Outcome = "non-absolute-command"
		return
	}
	if len(descriptor.Args) == 0 {
		// A bare argv would start the whole test binary as a test suite, not a
		// helper. The descriptor must name its hidden subcommand; without it
		// there is nothing to speak to, and the assertion that fails is the
		// one expecting a functioning helper.
		report.Outcome = "missing-helper-arguments"
		return
	}
	session, err := startMCPHelperOverFifos(descriptor)
	if err != nil {
		report.Outcome = "launch"
		return
	}
	defer session.close()
	report.Launched = true
	report.LaunchedDescriptor = session.cmd.Path == descriptor.Command
	if _, class, _ := session.call(1, "initialize", mcpInitializeParams(), mcpHelperCallWait); class != mcpReplyResult {
		report.Outcome = "initialize_" + string(class)
		return
	}
	report.Initialized = true
	if err := session.notify("notifications/initialized"); err != nil {
		report.Outcome = string(mcpReplyChannel)
		return
	}
	raw, class, _ := session.call(2, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		report.Outcome = "list_" + string(class)
		return
	}
	report.Listed = true
	report.Tools = mcpToolNames(raw)
	_, class, code := session.call(3, "tools/call", map[string]any{
		"name":      "notes_read",
		"arguments": map[string]any{},
	}, mcpHelperCallWait)
	switch class {
	case mcpReplyError:
		report.PreCommitCall = string(mcpReplyError)
		report.PreCommitErrorCode = code
	case mcpReplyResult:
		report.PreCommitCall = string(mcpReplyResult)
	default:
		report.PreCommitCall = string(class)
	}
	report.Outcome = "answered"
}

func writeMCPHelperReport(name string, report any) {
	if raw, err := json.Marshal(report); err == nil {
		_ = os.WriteFile(name, raw, 0600)
	}
}

func mcpToolNames(raw json.RawMessage) []string {
	var listed struct {
		Tools []struct {
			Name string `json:"name"`
		}
	}
	if json.Unmarshal(raw, &listed) != nil {
		return nil
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func mcpToolsMatch(got []string) bool {
	sortedGot := slices.Clone(got)
	slices.Sort(sortedGot)
	sortedWant := slices.Clone(mcpHelperToolNames)
	slices.Sort(sortedWant)
	return slices.Equal(sortedGot, sortedWant)
}

func waitMCPHelperPreReport(t *testing.T, dir string) mcpHelperPreReport {
	t.Helper()
	var report mcpHelperPreReport
	testwait.Until(t, "the peer's pre-commit helper report", func() bool {
		raw, err := os.ReadFile(filepath.Join(dir, "mcp-helper-pre.json"))
		if err != nil {
			return false
		}
		var parsed mcpHelperPreReport
		if json.Unmarshal(raw, &parsed) != nil {
			return false
		}
		report = parsed
		return true
	})
	return report
}

// requireEvenerStdio returns the single stdio descriptor, or fails with a shape
// summary that never prints a command path or an environment value.
func requireEvenerStdio(t *testing.T, servers []acp.McpServer) *acp.McpServerStdio {
	t.Helper()
	if len(servers) != 1 || servers[0].Stdio == nil {
		t.Fatalf("recorded MCP servers = %s, want exactly one stdio server", describeServers(servers))
	}
	stdio := servers[0].Stdio
	if stdio.Name != "evener" {
		t.Fatalf("recorded MCP server name = %q, want evener", stdio.Name)
	}
	if !filepath.IsAbs(stdio.Command) {
		t.Fatalf("recorded MCP command absolute = %t, want an absolute path", filepath.IsAbs(stdio.Command))
	}
	return stdio
}

// launchMCPHelperAfterBinding launches a fresh helper from a recorded
// descriptor after the binding committed. Test code owns both pipes here, so
// the helper's answers cannot be split with another reader.
func launchMCPHelperAfterBinding(t *testing.T, stdio *acp.McpServerStdio) *mcpSession {
	t.Helper()
	if len(stdio.Args) == 0 {
		t.Fatalf("descriptor carries no helper arguments, so there is nothing to launch")
	}
	cmd := exec.Command(stdio.Command, stdio.Args...)
	cmd.Env = mcpHelperEnv(stdio.Env)
	cmd.Stderr = nil
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("helper stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("helper stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("launch helper: %v", err)
	}
	return newMCPSession(cmd, stdin, stdout, []io.Closer{stdin, stdout})
}

// TestServeACPMCPHelperAnswersBeforeBindingCommit pins that the helper an
// opted-in descriptor names answers initialize and lists exactly the ten tool
// names while session/new is still unanswered, i.e. before the binding
// commits.
func TestServeACPMCPHelperAnswersBeforeBindingCommit(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-mcp-peer") + "\n[mcp.fixture]\ntools = true\n")
	_, _, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	report := waitMCPHelperPreReport(t, f.wd)
	if !report.Initialized {
		t.Fatalf("the helper did not answer initialize before the binding committed (outcome %q, launched=%t, argCount=%d)",
			report.Outcome, report.Launched, report.ArgCount)
	}
	if !report.Listed {
		t.Fatalf("the helper did not answer tools/list before the binding committed (outcome %q)", report.Outcome)
	}
	if !mcpToolsMatch(report.Tools) {
		t.Fatalf("tools/list returned %d tool(s) %v, want exactly the ten evener tools %v",
			len(report.Tools), report.Tools, mcpHelperToolNames)
	}
}

// TestServeACPMCPToolsCallRefusedBeforeBinding pins that a tools/call
// before session/new commits is refused with a JSON-RPC error object carrying
// a stable code, not a tool result.
func TestServeACPMCPToolsCallRefusedBeforeBinding(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-mcp-peer") + "\n[mcp.fixture]\ntools = true\n")
	_, _, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	report := waitMCPHelperPreReport(t, f.wd)
	if report.PreCommitCall != string(mcpReplyError) || report.PreCommitErrorCode == 0 {
		t.Fatalf("pre-commit tools/call outcome = %q with code %d, want a JSON-RPC error with a stable code (outcome %q, initialized=%t)",
			report.PreCommitCall, report.PreCommitErrorCode, report.Outcome, report.Initialized)
	}
	t.Logf("pre-commit binding refusal code = %d", report.PreCommitErrorCode)
}

// TestServeACPMCPToolsNotImplementedAfterBinding pins the post-binding
// admission per tool at an idle parent: notes_read is implemented and answers
// a result, the remaining three reads answer the not-implemented refusal, and
// every mutator answers the live-prompt refusal because a completed turn
// leaves the parent idle. Every refusal code stays distinct from the
// pre-commit binding refusal.
func TestServeACPMCPToolsNotImplementedAfterBinding(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-mcp-peer") + "\n[mcp.fixture]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	pre := waitMCPHelperPreReport(t, f.wd)
	if pre.PreCommitCall != string(mcpReplyError) || pre.PreCommitErrorCode == 0 {
		t.Fatalf("pre-commit tools/call outcome = %q with code %d, want a JSON-RPC error with a stable code to compare against (outcome %q)",
			pre.PreCommitCall, pre.PreCommitErrorCode, pre.Outcome)
	}

	f.completeTurn(client, entry, "mcp-post-binding")

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	if _, class, _ := session.call(1, "initialize", mcpInitializeParams(), mcpHelperCallWait); class != mcpReplyResult {
		t.Fatalf("the helper did not answer initialize after the binding committed (%s)", class)
	}
	if err := session.notify("notifications/initialized"); err != nil {
		t.Fatalf("helper initialize notification: %v", err)
	}
	// A completed turn leaves the parent idle, so mutating tools have no live
	// prompt to belong to. The implemented reads answer a result (memory_read
	// and memory_search refuse these empty arguments as tool errors); every
	// mutator is gated on a live prompt.
	wantCode := map[string]int{
		"notes_agent_set": wantLivePromptRefusalCode,
		"urls_add":        wantLivePromptRefusalCode,
		"urls_remove":     wantLivePromptRefusalCode,
		"memory_write":    wantLivePromptRefusalCode,
		"memory_edit":     wantLivePromptRefusalCode,
		"memory_delete":   wantLivePromptRefusalCode,
	}
	codes := make(map[string]int, len(wantCode))
	for i, tool := range mcpHelperToolNames {
		raw, class, code := session.call(10+i, "tools/call", map[string]any{
			"name":      tool,
			"arguments": map[string]any{},
		}, mcpHelperCallWait)
		if tool == "notes_read" || tool == "task_list" {
			if class != mcpReplyResult {
				t.Errorf("tools/call %s outcome = %q with code %d, want a result now that it is implemented", tool, class, code)
				continue
			}
			var result struct {
				IsError bool `json:"isError"` //nolint:tagliatelle // MCP tool result wire shape is camelCase
			}
			if json.Unmarshal(raw, &result) != nil {
				t.Errorf("tools/call %s result is not an MCP tool result", tool)
				continue
			}
			if result.IsError {
				t.Errorf("tools/call %s result isError = true, want a successful result", tool)
			}
			continue
		}
		if tool == "memory_read" || tool == "memory_search" {
			// These empty arguments are the tool's own refusal, a result with
			// isError, distinct from the protocol-level not-implemented refusal.
			if class != mcpReplyResult {
				t.Errorf("tools/call %s outcome = %q with code %d, want a tool result now that it is implemented", tool, class, code)
				continue
			}
			var result struct {
				IsError bool `json:"isError"` //nolint:tagliatelle // MCP tool result wire shape is camelCase
			}
			if json.Unmarshal(raw, &result) != nil {
				t.Errorf("tools/call %s result is not an MCP tool result", tool)
				continue
			}
			if !result.IsError {
				t.Errorf("tools/call %s result isError = false, want the tool-level refusal these empty arguments earn", tool)
			}
			continue
		}
		want, known := wantCode[tool]
		if !known {
			t.Errorf("tools/call %s has no post-binding expectation", tool)
			continue
		}
		if class != mcpReplyError {
			t.Errorf("tools/call %s outcome = %q, want a JSON-RPC error", tool, class)
			continue
		}
		if code == 0 {
			t.Errorf("tools/call %s returned an error without a code", tool)
			continue
		}
		codes[tool] = code
		if code != want {
			t.Errorf("tools/call %s code = %d, want %d", tool, code, want)
		}
		if code == pre.PreCommitErrorCode {
			t.Errorf("tools/call %s code %d equals the pre-commit binding refusal code; want distinct codes", tool, code)
		}
	}
	t.Logf("post-binding codes = %v, pre-commit binding refusal code = %d", codes, pre.PreCommitErrorCode)
}

// TestServeACPMCPDescriptorEnvPinsNamedPair pins that an opted-in
// session/new descriptor carries the helper subcommand and exactly two env
// entries, the private Unix socket address and the per-binding grant.
func TestServeACPMCPDescriptorEnvPinsNamedPair(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\ntools = true\n")
	_, _, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	if !slices.Equal(stdio.Args, []string{"acp-mcp-helper"}) {
		t.Fatalf("descriptor args = %q, want [acp-mcp-helper]", stdio.Args)
	}
	if len(stdio.Env) != 2 {
		t.Fatalf("descriptor env entry count = %d, want exactly 2 (%s, %s)",
			len(stdio.Env), "EVENER_MCP_ADDR", "EVENER_MCP_GRANT")
	}
	byName := make(map[string]string, len(stdio.Env))
	for _, entry := range stdio.Env {
		byName[entry.Name] = entry.Value
	}
	address, ok := byName["EVENER_MCP_ADDR"]
	if !ok {
		t.Fatalf("descriptor env names = %v, want EVENER_MCP_ADDR", envNames(stdio.Env))
	}
	grant, ok := byName["EVENER_MCP_GRANT"]
	if !ok {
		t.Fatalf("descriptor env names = %v, want EVENER_MCP_GRANT", envNames(stdio.Env))
	}
	if grant == "" {
		t.Fatalf("descriptor grant entry is empty")
	}
	if !filepath.IsAbs(address) {
		t.Fatalf("descriptor address absolute = %t, want an absolute socket path", filepath.IsAbs(address))
	}
	info, err := os.Stat(address)
	if err != nil {
		t.Fatalf("descriptor address does not name an existing socket: %v", err)
	}
	if info.Mode().Type() != os.ModeSocket {
		t.Fatalf("descriptor address names a %s, want a Unix socket", info.Mode().Type())
	}
}

// TestServeACPMCPSettingsManagedOptInKeepsGate is a VERIFICATION test, expected
// to pass on the current code: a Settings-managed non-pi harness opted in
// through the [mcp.<id>] overlay emits the evener descriptor while its private
// executable and managed-install launch gate stay exactly as the no-overlay
// baseline.
func TestServeACPMCPSettingsManagedOptInKeepsGate(t *testing.T) {
	f := newACPMCPFixture(t)
	bin := filepath.Join(f.root, "harnesses", "codex", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run='^TestServeACPWirePeer$' -- 'acp-wire-peer'\n", f.exe)
	if err := os.WriteFile(filepath.Join(bin, "codex-acp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "acp-harnesses-managed.toml"), []byte("enabled=['codex']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	baseline := inventoryRow(t, f.root, "codex")
	if !baseline.Registered || !baseline.Installed || !baseline.PrivateExecutable {
		t.Fatalf("baseline managed codex row = %+v, want registered, installed from its private bin directory", gateShapeOf(baseline))
	}

	f.writeHarnesses("[mcp.codex]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "codex")
	defer closeOwner()
	requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	f.completeTurn(client, entry, "codex-managed")

	after := inventoryRow(t, f.root, "codex")
	if after.PrivateExecutable != baseline.PrivateExecutable ||
		after.LaunchBlocked != baseline.LaunchBlocked ||
		after.Registered != baseline.Registered ||
		after.Installed != baseline.Installed {
		t.Fatalf("managed codex row changed by the overlay: baseline %+v, after %+v",
			gateShapeOf(baseline), gateShapeOf(after))
	}
}

type gateShape struct {
	PrivateExecutable bool
	LaunchBlocked     bool
	Registered        bool
	Installed         bool
}

func gateShapeOf(entry acpprofile.InventoryEntry) gateShape {
	return gateShape{
		PrivateExecutable: entry.PrivateExecutable,
		LaunchBlocked:     entry.LaunchBlocked,
		Registered:        entry.Registered,
		Installed:         entry.Installed,
	}
}

func inventoryRow(t *testing.T, root, id string) acpprofile.InventoryEntry {
	t.Helper()
	rows, err := acpprofile.Inventory(root)
	if err != nil {
		t.Fatalf("inventory: %v", err)
	}
	for _, row := range rows {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("inventory row %q missing", id)
	return acpprofile.InventoryEntry{}
}

// envNames reports the entry names only; values stay off every diagnostic.
func envNames(env []acp.EnvVariable) []string {
	names := make([]string, 0, len(env))
	for _, entry := range env {
		names = append(names, entry.Name)
	}
	return names
}
