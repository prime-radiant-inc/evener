//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/internal/reviewmcp"
	"primeradiant.com/evener/internal/testwait"
)

// wantBindingRefusalCode is the refusal a live binding answers when its grant
// does not admit the caller. It is spelled as data here so the red observes it
// on the wire instead of importing the production constant it is testing.
const wantBindingRefusalCode = -32010

// envValue returns one descriptor env entry's value. Callers may compare it or
// scan it, but must never print it or write it to a non-fixture file.
func envValue(stdio *acp.McpServerStdio, name string) string {
	for _, entry := range stdio.Env {
		if entry.Name == name {
			return entry.Value
		}
	}
	return ""
}

// stdioWithEnvValue copies a descriptor and replaces one env value, leaving the
// command, argv, and every other entry untouched.
func stdioWithEnvValue(stdio *acp.McpServerStdio, name, value string) *acp.McpServerStdio {
	clone := *stdio
	clone.Args = append([]string(nil), stdio.Args...)
	clone.Env = make([]acp.EnvVariable, len(stdio.Env))
	copy(clone.Env, stdio.Env)
	found := false
	for i := range clone.Env {
		if clone.Env[i].Name == name {
			clone.Env[i].Value = value
			found = true
		}
	}
	if !found {
		clone.Env = append(clone.Env, acp.EnvVariable{Name: name, Value: value})
	}
	return &clone
}

// differentSameLength returns a string of the same length whose every byte
// differs from the input, so a grant check sees the right length and the wrong
// bytes.
func differentSameLength(value string) string {
	out := []byte(value)
	for i := range out {
		if out[i] == 'A' {
			out[i] = 'B'
		} else {
			out[i] = 'A'
		}
	}
	return string(out)
}

// initializeMCPHelper drives one fresh helper through initialize. The helper
// answers this locally, so it succeeds even after the issuing worker is gone.
func initializeMCPHelper(t *testing.T, session *mcpSession) {
	t.Helper()
	if _, class, _ := session.call(1, "initialize", mcpInitializeParams(), mcpHelperCallWait); class != mcpReplyResult {
		t.Fatalf("the helper did not answer initialize (%s)", class)
	}
	if err := session.notify("notifications/initialized"); err != nil {
		t.Fatalf("helper initialize notification: %v", err)
	}
}

func callNotesRead(session *mcpSession) (mcpReplyClass, int) {
	_, class, code := session.call(2, "tools/call", map[string]any{
		"name":      "notes_read",
		"arguments": map[string]any{},
	}, mcpHelperCallWait)
	return class, code
}

// TestServeACPMCPWrongGrantRefusedWithBindingCode is a TRUE RED: a helper with
// a doctored grant must be refused as no admitted binding (-32010), not as an
// internal error.
func TestServeACPMCPWrongGrantRefusedWithBindingCode(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-mcp-peer") + "\n[mcp.fixture]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	// The pre-commit probe on a valid grant observes the binding refusal code
	// on today's wire; the red compares against it instead of importing it.
	pre := waitMCPHelperPreReport(t, f.wd)
	if pre.PreCommitCall != string(mcpReplyError) || pre.PreCommitErrorCode == 0 {
		t.Fatalf("pre-commit tools/call outcome = %q with code %d, want a JSON-RPC error with a stable code (outcome %q)",
			pre.PreCommitCall, pre.PreCommitErrorCode, pre.Outcome)
	}

	f.completeTurn(client, entry, "mcp-wrong-grant")
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	grant := envValue(stdio, reviewmcp.GrantEnv)
	if grant == "" {
		t.Fatalf("recorded descriptor carries no grant entry")
	}

	// Post-commit, the recorded valid grant reaches the not-implemented
	// refusal, distinct from the pre-commit binding refusal.
	valid := launchMCPHelperAfterBinding(t, stdio)
	defer valid.close()
	initializeMCPHelper(t, valid)
	validClass, validCode := callNotesRead(valid)
	if validClass != mcpReplyResult {
		t.Fatalf("valid-grant post-commit tools/call outcome = %q with code %d, want the notes-read result",
			validClass, validCode)
	}

	// Same length, different bytes: the doctored grant must read as no admitted
	// binding, not as the helper's transport failure.
	doctored := stdioWithEnvValue(stdio, reviewmcp.GrantEnv, differentSameLength(grant))
	refused := launchMCPHelperAfterBinding(t, doctored)
	defer refused.close()
	initializeMCPHelper(t, refused)
	class, code := callNotesRead(refused)
	if class != mcpReplyError {
		t.Fatalf("doctored-grant tools/call outcome = %q, want a JSON-RPC error", class)
	}
	if code != pre.PreCommitErrorCode {
		t.Fatalf("doctored-grant tools/call code = %d, want the binding refusal %d (valid post-commit code was %d)",
			code, pre.PreCommitErrorCode, validCode)
	}
}

// TestServeACPMCPCrossBindingGrantRefused is a TRUE RED: worker A's grant
// against worker B's live address is refused as no admitted binding, never a
// success and never the not-implemented refusal.
func TestServeACPMCPCrossBindingGrantRefused(t *testing.T) {
	a := newACPMCPFixture(t)
	a.writeHarnesses(a.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\ntools = true\n")
	clientA, entryA, closeA := a.boot("--acp-harness", "fixture")
	defer closeA()
	a.completeTurn(clientA, entryA, "mcp-cross-a")
	grantA := envValue(requireEvenerStdio(t, a.recordedServers("session-new-mcp.json")), reviewmcp.GrantEnv)
	if grantA == "" {
		t.Fatalf("worker A's descriptor carries no grant entry")
	}

	b := newACPMCPFixture(t)
	b.writeHarnesses(b.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\ntools = true\n")
	clientB, entryB, closeB := b.boot("--acp-harness", "fixture")
	defer closeB()
	b.completeTurn(clientB, entryB, "mcp-cross-b")
	stdioB := requireEvenerStdio(t, b.recordedServers("session-new-mcp.json"))

	// B's live address with A's grant: valid for A only.
	crossed := stdioWithEnvValue(stdioB, reviewmcp.GrantEnv, grantA)
	session := launchMCPHelperAfterBinding(t, crossed)
	defer session.close()
	initializeMCPHelper(t, session)
	class, code := callNotesRead(session)
	if class != mcpReplyError {
		t.Fatalf("cross-binding tools/call outcome = %q, want a JSON-RPC error, never a success", class)
	}
	if code != wantBindingRefusalCode {
		t.Fatalf("cross-binding tools/call code = %d, want the binding refusal %d", code, wantBindingRefusalCode)
	}
}

// bootExpectExit starts a worker that is meant to be refused before it
// discovers, and returns the error it exits with.
func (f *acpMCPFixture) bootExpectExit(extra ...string) error {
	t := f.t
	t.Helper()
	life, stop := context.WithCancel(t.Context())
	defer stop()
	deps := f.serveDepsFor(life, stop)
	done := make(chan error, 1)
	args := append([]string{"--addr", "127.0.0.1:0", "--dir", f.wd, "--state-dir", f.state, "--run-dir", f.run}, extra...)
	go func() { done <- runServeWithDeps(args, deps) }()
	select {
	case err := <-done:
		return err
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
		return nil
	}
}

// TestServeACPMCPGrantInvalidatedOnFailedSetup is a control: a refused
// session/new ends the worker, its service socket, and the binding the
// descriptor named.
func TestServeACPMCPGrantInvalidatedOnFailedSetup(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\ntools = true\n")
	if err := os.WriteFile(filepath.Join(f.wd, "session-new-error.json"), []byte(`{"code":-32603,"message":"fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.bootExpectExit("--acp-harness", "fixture"); err == nil {
		t.Fatalf("worker exit = nil, want the refused setup to end the worker")
	}

	// The peer records the descriptor before it refuses session/new, so the
	// recorded address can be checked for the service it no longer names.
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	addr := envValue(stdio, reviewmcp.AddrEnv)
	if addr == "" {
		t.Fatalf("recorded descriptor carries no service address")
	}
	testwait.Until(t, "the refused setup's service socket to be gone", func() bool {
		_, err := os.Stat(addr)
		return errors.Is(err, fs.ErrNotExist)
	})

	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)
	if class, _ := callNotesRead(session); class != mcpReplyError {
		t.Fatalf("tools/call after a refused setup answered %q, want a JSON-RPC error", class)
	}
}

// TestServeACPMCPGrantInvalidatedOnShutdown is a control: closing the worker
// retires its socket and grant, no helper of its own exists while it runs, and
// a helper the test launched does not outlive the test's stdin close.
func TestServeACPMCPGrantInvalidatedOnShutdown(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	f.completeTurn(client, entry, "mcp-shutdown")
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	addr := envValue(stdio, reviewmcp.AddrEnv)
	if addr == "" {
		t.Fatalf("recorded descriptor carries no service address")
	}

	if pids := helperPIDsForAddr(addr); len(pids) != 0 {
		t.Fatalf("the live worker owns %d helper process(es) for its service, want none", len(pids))
	}

	closeOwner()

	testwait.Until(t, "the shut-down worker's service socket to be gone", func() bool {
		_, err := os.Stat(addr)
		return errors.Is(err, fs.ErrNotExist)
	})

	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)
	if class, _ := callNotesRead(session); class != mcpReplyError {
		t.Fatalf("tools/call with the retired grant answered %q, want a JSON-RPC error", class)
	}

	// Its stdin close is what ends the helper; nothing from this fixture may
	// remain once it is gone.
	waitHelperExitAfterStdinClose(t, session)
	testwait.Until(t, "no helper process to remain for the retired service", func() bool {
		return len(helperPIDsForAddr(addr)) == 0
	})
}

// waitHelperExitAfterStdinClose closes the helper's stdin so it sees EOF, then
// waits for the process to leave. Wait reaps it so no zombie reads as running.
func waitHelperExitAfterStdinClose(t *testing.T, session *mcpSession) {
	t.Helper()
	if len(session.closers) == 0 {
		t.Fatalf("helper session has no stdio closers")
	}
	if err := session.closers[0].Close(); err != nil {
		t.Fatalf("close the helper's stdin: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = session.cmd.Wait()
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(testwait.Budget(t)):
		t.Fatalf("the helper process is still running after its stdin closed")
	}
}

// helperPIDsForAddr reports the helper processes carrying addr in
// EVENER_MCP_ADDR. It reads /proc, so it answers empty where that filesystem
// does not exist; the lifecycle assertions do not depend on it there.
func helperPIDsForAddr(addr string) []int {
	if addr == "" {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	needle := []byte(reviewmcp.AddrEnv + "=" + addr)
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil || !bytes.Contains(cmdline, []byte("acp-mcp-helper")) {
			continue
		}
		environ, err := os.ReadFile("/proc/" + entry.Name() + "/environ")
		if err != nil || !bytes.Contains(environ, needle) {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// TestServeACPMCPGrantLeaksNowhere is a control: a live opted-in session's
// grant appears in no helper argv, no regular file under the worker's state or
// run dir, and not in the serve diagnostic buffer. Diagnostics name only the
// location, never the value.
func TestServeACPMCPGrantLeaksNowhere(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") + "\n[mcp.fixture]\ntools = true\n")
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	f.completeTurn(client, entry, "mcp-leak")
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	grant := envValue(stdio, reviewmcp.GrantEnv)
	if grant == "" {
		t.Fatalf("recorded descriptor carries no grant entry")
	}
	if envValue(stdio, reviewmcp.AddrEnv) == "" {
		t.Fatalf("recorded descriptor carries no service address")
	}

	// (a) The launched argv: the helper receives its binding through the
	// environment, so no argv element may carry the value.
	argv := append([]string{stdio.Command}, stdio.Args...)
	for i, arg := range argv {
		if strings.Contains(arg, grant) {
			t.Fatalf("helper argv element %d carries the grant", i)
		}
	}

	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)
	if cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", session.cmd.Process.Pid)); err == nil && bytes.Contains(cmdline, []byte(grant)) {
		t.Fatalf("the running helper's command line carries the grant")
	}
	waitHelperExitAfterStdinClose(t, session)

	// Stop the worker first so its diagnostics are flushed and the reads below
	// cannot race the writer.
	closeOwner()

	// (b) Every regular file the worker wrote under its state and run dirs.
	for _, location := range []struct{ label, dir string }{
		{"state-dir", f.state},
		{"run-dir", f.run},
	} {
		if hits := regularFileHits(t, location.dir, []byte(grant)); len(hits) != 0 {
			t.Fatalf("%s: the grant appears in %d regular file(s): %v", location.label, len(hits), hits)
		}
	}

	// (c) The serve diagnostic buffer.
	if f.diag == nil {
		t.Fatalf("the fixture captured no serve diagnostics")
	}
	if n := bytes.Count(f.diag.Bytes(), []byte(grant)); n != 0 {
		t.Fatalf("the serve diagnostic buffer carries the grant (%d occurrence(s))", n)
	}
}

// regularFileHits returns the paths, relative to dir, of regular files whose
// bytes contain needle. The paths are locations, never the needle.
func regularFileHits(t *testing.T, dir string, needle []byte) []string {
	t.Helper()
	var hits []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil //nolint:nilerr // an unreadable entry is skipped; the scan continues
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil //nolint:nilerr // an unreadable file cannot hide the needle; skip it
		}
		if bytes.Contains(raw, needle) {
			rel, relErr := filepath.Rel(dir, path)
			if relErr != nil {
				rel = entry.Name()
			}
			hits = append(hits, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan the worker's %s: %v", filepath.Base(dir), err)
	}
	return hits
}
