//go:build unix

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/reviewmcp"
)

// delegationSecretEnv is the host variable a delegated child row declares and
// the parent does not: the forwarding chain has to carry its value to the child
// process and nowhere else.
const delegationSecretEnv = "DELEGATION_QUALIFICATION_TOKEN"

// delegationSecretValue is the marker scanned for. It is unique enough that a
// hit is the value and not a coincidence, and it is never printed.
const delegationSecretValue = "delegation-qualification-secret-7d1f0a"

// delegationEnvChildHarness renders one manual child row that declares one host
// environment name, so the child profile forwards exactly that value.
func (f *acpMCPFixture) delegationEnvChildHarness(id, recordDir, mode, envName string) string {
	return fmt.Sprintf("[[harness]]\nid=%q\ncommand=%q\nargs=[%q,%q,%q,%q,%q]\nenv=[%q]\n",
		id, f.exe, "-test.run="+delegationChildPeerRun, "--", recordDir, f.state, mode, envName)
}

// readProcEnv decodes one process's initial environment block. A process that
// has already exited answers ok=false, so a caller that needs the live child
// checks the timing itself.
func readProcEnv(pid int) (map[string]string, bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil, false
	}
	entries := map[string]string{}
	for entry := range bytes.SplitSeq(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		name, value, ok := strings.Cut(string(entry), "=")
		if !ok {
			continue
		}
		entries[name] = value
	}
	return entries, true
}

// readProcArgv decodes one process's command line.
func readProcArgv(pid int) ([]string, bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, false
	}
	argv := []string{}
	for arg := range bytes.SplitSeq(raw, []byte{0}) {
		if len(arg) == 0 {
			continue
		}
		argv = append(argv, string(arg))
	}
	return argv, true
}

// TestServeACPDelegationSecretsLeakNowhere is the delegation leak control: the
// helper grant every opted-in binding mints, and a provider token the child
// profile declares, reach no child argv, no worker diagnostic, no state file,
// and no delegate journal. The declared token does reach the child's
// environment: that is the forwarding the row asked for, not a leak.
func TestServeACPDelegationSecretsLeakNowhere(t *testing.T) {
	const harnessID = "child-leak"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	t.Setenv(delegationSecretEnv, delegationSecretValue)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationEnvChildHarness(harnessID, recordDir, "echo-brief", delegationSecretEnv) +
		fmt.Sprintf("\n[mcp.fixture]\ntools = true\nchildren = [%q]\n", harnessID))

	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	held := f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	grant := envValue(stdio, reviewmcp.GrantEnv)
	if grant == "" {
		t.Fatalf("recorded descriptor carries no grant entry")
	}
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)
	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "leak",
		"brief": "carry no secrets", "request_id": "req-leak-1",
	})
	if settled := waitDelegationSettled(t, session, 20, child.Run); settled.Outcome == "" {
		t.Fatalf("child never settled: %+v", settled)
	}

	// The child is resident, so its process is still inspectable.
	pid := delegationPeerPID(t, recordDir)
	if runtime.GOOS != "linux" {
		t.Skip("/proc exists only on Linux, so this host cannot read the child's argv and environment")
	}
	argv, ok := readProcArgv(pid)
	if !ok {
		t.Fatalf("read the child argv for pid %d", pid)
	}
	for i, arg := range argv {
		if strings.Contains(arg, grant) {
			t.Fatalf("child argv element %d carries the helper grant", i)
		}
		if strings.Contains(arg, delegationSecretValue) {
			t.Fatalf("child argv element %d carries the declared provider token", i)
		}
	}
	environ, ok := readProcEnv(pid)
	if !ok {
		t.Fatalf("read the child environment for pid %d", pid)
	}
	if got := environ[delegationSecretEnv]; got != delegationSecretValue {
		t.Fatalf("child environment %s is absent or changed, want the value its row declared", delegationSecretEnv)
	}
	for name, value := range environ {
		if strings.HasPrefix(name, "EVENER_") {
			t.Fatalf("child environment carries the Evener variable %q", name)
		}
		if strings.Contains(value, grant) {
			t.Fatalf("child environment value for %q carries the helper grant", name)
		}
	}

	f.cancelHeldTurn(client, entry, held.Turn)
	session.close()
	closeOwner()

	// The root and child transcripts, the child's owner journal and the
	// delegatestore journal are all regular files under the state dir; the run
	// dir holds the root peer's own sockets and receipts.
	for _, location := range []struct{ label, dir string }{
		{"state-dir", f.state},
		{"run-dir", f.run},
	} {
		for _, needle := range []struct{ label, value string }{
			{"the helper grant", grant},
			{"the declared provider token", delegationSecretValue},
		} {
			if hits := regularFileHits(t, location.dir, []byte(needle.value)); len(hits) != 0 {
				t.Fatalf("%s: %s appears in %d regular file(s): %v", location.label, needle.label, len(hits), hits)
			}
		}
	}
	if f.diag == nil {
		t.Fatalf("the fixture captured no serve diagnostics")
	}
	for _, needle := range []struct{ label, value string }{
		{"the helper grant", grant},
		{"the declared provider token", delegationSecretValue},
	} {
		if n := bytes.Count(f.diag.Bytes(), []byte(needle.value)); n != 0 {
			t.Fatalf("the serve diagnostic buffer carries %s (%d occurrence(s))", needle.label, n)
		}
	}

	// The child's own archive exists and is clean, so the walk above was not
	// vacuous. Its session metadata is the flat canonical file every reader
	// uses, not a copy inside the archive directory.
	childSessionID := delegationChildSessionID(t, child)
	childDir := delegationChildDir(t, f.state, child)
	if _, err := os.Stat(filepath.Join(childDir, "acp.json")); err != nil {
		t.Fatalf("child archive acp.json missing from %s: %v", childDir, err)
	}
	if _, err := os.Stat(schema.SessionMetaPath(f.state, childSessionID)); err != nil {
		t.Fatalf("child session meta missing: %v", err)
	}
	if _, err := os.Stat(schema.SessionDelegateJournalPath(f.state, entry.SessionID)); err != nil {
		t.Fatalf("the delegates journal is missing: %v", err)
	}
	if _, err := os.Stat(schema.SessionTranscriptPath(f.state, childSessionID)); err != nil {
		t.Fatalf("the child transcript is missing: %v", err)
	}
}
