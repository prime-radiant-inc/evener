//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// delegationServeHelperEnv marks the re-executed test binary as the serve
// process, so the parent drives the production signal wiring.
const (
	delegationServeHelperEnv     = "DELEGATION_SIGTERM_SERVE_HELPER"
	delegationHarnessRegistryEnv = "DELEGATION_SIGTERM_HARNESS_REGISTRY"
	delegationTokenEnv           = "DELEGATION_SERVE_TOKEN"
	delegationToken              = "delegation-serve-test-token"
)

// TestServeACPDelegationSIGTERMServeHelper is the child side of the restart
// coverage: it runs a real serve process under the production signal handler.
func TestServeACPDelegationSIGTERMServeHelper(t *testing.T) {
	if os.Getenv(delegationServeHelperEnv) != "1" {
		t.Skip("helper process; driven by the delegation SIGTERM coverage")
	}
	// TestMain clears EVENER_* after exec, so restore the token the parent
	// passed under a non-EVENER name before serving.
	t.Setenv(envvars.EVENERHubToken.Name, os.Getenv(delegationTokenEnv))
	// The package's TestMain gives this re-executed helper its own throwaway
	// env roots, so copy the profile registry the parent wrote into the root
	// this process resolves.
	if src := os.Getenv(delegationHarnessRegistryEnv); src != "" {
		root, err := userdirs.DefaultStateRoot()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "serve helper: resolve state root: %v\n", err)
			os.Exit(1)
		}
		if err := os.MkdirAll(root, 0700); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "serve helper: create state root: %v\n", err)
			os.Exit(1)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "serve helper: read harness registry: %v\n", err)
			os.Exit(1)
		}
		if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), data, 0600); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "serve helper: install harness registry: %v\n", err)
			os.Exit(1)
		}
	}
	args := []string{}
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if err := runServe(args); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "serve helper: %v\n", err)
		os.Exit(1)
	}
}

// delegationServeProcess is one real serve subprocess.
type delegationServeProcess struct {
	cmd  *exec.Cmd
	addr string
	out  *syncBuffer
	once sync.Once
	err  error
}

// startDelegationServe boots the test binary as a serve process on a free port.
func startDelegationServe(t *testing.T, f *acpMCPFixture, extra ...string) *delegationServeProcess {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a serve port: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release the serve port: %v", err)
	}
	args := append([]string{"--acp-harness", "fixture", "--addr", addr, "--dir", f.wd, "--state-dir", f.state, "--run-dir", f.run}, extra...)
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestServeACPDelegationSIGTERMServeHelper$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), delegationServeHelperEnv+"=1",
		delegationHarnessRegistryEnv+"="+filepath.Join(f.root, "acp-harnesses.toml"),
		delegationTokenEnv+"="+delegationToken)
	proc := &delegationServeProcess{cmd: cmd, addr: addr, out: &syncBuffer{}}
	cmd.Stdout, cmd.Stderr = proc.out, proc.out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the serve process: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		proc.wait(t, 5*time.Second)
	})
	return proc
}

// wait joins the serve process once and answers its exit error.
func (p *delegationServeProcess) wait(t *testing.T, budget time.Duration) error {
	t.Helper()
	p.once.Do(func() {
		done := make(chan error, 1)
		go func() { done <- p.cmd.Wait() }()
		select {
		case p.err = <-done:
		case <-time.After(budget):
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			p.err = <-done
		}
	})
	return p.err
}

// dialDelegationServe waits for the serve process to accept AppWire and returns
// the root session's rendezvous view.
func dialDelegationServe(ctx context.Context, t *testing.T, proc *delegationServeProcess) (*appwire.Client, rendezvous.Entry) {
	t.Helper()
	var client *appwire.Client
	var entry rendezvous.Entry
	testwait.UntilSeen(t, "the serve process to accept AppWire", func() (bool, string) {
		transport, err := dialServeURL(ctx, "ws://"+proc.addr+"/rpc", delegationToken)
		if err != nil {
			return false, fmt.Sprintf("dial: %v\n%s", err, proc.out.String())
		}
		candidate := appwire.NewClient(transport)
		candidate.Start(ctx)
		if _, err := candidate.Initialize(ctx, appwire.InitializeParams{
			ClientInfo: appwire.ClientInfo{Name: "delegation-restart-test", Version: "1"},
		}); err != nil {
			candidate.Close()
			return false, fmt.Sprintf("initialize: %v\n%s", err, proc.out.String())
		}
		threads, err := candidate.ThreadList(ctx, appwire.ThreadListParams{})
		if err != nil || len(threads.Data) == 0 {
			candidate.Close()
			return false, fmt.Sprintf("thread list: %v\n%s", err, proc.out.String())
		}
		client = candidate
		entry = rendezvous.Entry{
			SessionID:    threads.Data[0].ID,
			WorkspaceRef: appwire.Ref{SourceID: "local", ThreadID: threads.Data[0].ID}.String(),
		}
		return true, ""
	})
	return client, entry
}

// TestServeACPDelegationSIGTERMKeepsResumableChildReenterable pins the bare
// SIGTERM path: the resident child is closed without a stop fence, its journal
// records no resumability closure, and a resumed worker re-establishes the
// vendor session so delegate_send reaches the child again.
func TestServeACPDelegationSIGTERMKeepsResumableChildReenterable(t *testing.T) {
	const harnessID = "child-sigterm-resume"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-retired") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))

	first := startDelegationServe(t, f)
	client, entry := dialDelegationServe(f.ctx, t, first)
	_ = f.startHeldTurn(client, entry)
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)
	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "sigterm-resume",
		"brief": "survive the signal", "request_id": "req-sigterm-resume-1",
	})
	if settled := waitDelegationSettled(t, session, 20, child.Run); settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("first run outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeCompleted)
	}

	if err := first.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal the serve process: %v", err)
	}
	if err := first.wait(t, 15*time.Second); err != nil {
		t.Fatalf("serve exit after SIGTERM: %v\n%s", err, first.out.String())
	}
	session.close()
	client.Close()
	waitDelegationPeerExit(t, recordDir)

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	if got := len(journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed")); got != 0 {
		t.Fatalf("bare SIGTERM committed %d resumability closures, want none", got)
	}

	second := startDelegationServe(t, f, "--resume", entry.SessionID)
	client, entry = dialDelegationServe(f.ctx, t, second)
	defer client.Close()
	_ = f.startHeldTurnAs(client, entry, "mcp-hold-restart")
	stdio = requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json"))
	session = launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	follow := sendDelegation(t, session, 20, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run,
		"brief": "after the signal", "request_id": "req-sigterm-resume-2",
	})
	if follow.Run == child.Run {
		t.Fatalf("follow-up reused the settled run %q", follow.Run)
	}
	settled := waitDelegationSettled(t, session, 30, follow.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("post-restart run outcome = %q/%q, want %q", settled.Outcome, settled.Reason, appwire.DelegateOutcomeCompleted)
	}
	waitDelegationChildRecord(t, recordDir, "session-resume.json")
}

// TestACPDelegateDriverSeedsMidRunRecovery pins the mid-run recovery leg: a
// child archive that crashed with an active receipt reconciles to no active
// receipt, an uncertain outcome and one clean completion record.
func TestACPDelegateDriverSeedsMidRunRecovery(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	parentID := identifier.MustNewSessionID()
	childSessionID := identifier.MustNewSessionID()
	lineage := acpbridge.ChildLineage{
		ParentSessionID: parentID, JobTreeRootSessionID: parentID,
		ACPHarness: "fixture", Name: "seeded-mid-run",
	}
	store, err := acpbridge.Open(stateDir, childSessionID, "fixture", workingDir, acpbridge.WithChild(lineage))
	if err != nil {
		t.Fatalf("seed the child archive: %v", err)
	}
	receipt, fresh, err := store.Begin("seed-active", "collect evidence", []byte(`[]`))
	if err != nil || !fresh {
		t.Fatalf("seed the active receipt: fresh=%v err=%v", fresh, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the seeded archive: %v", err)
	}
	assertChildActiveReceipt(t, stateDir, childSessionID, "seed-active")

	driver := newACPDelegateDriver(stateDir, workingDir)
	canResume, err := driver.ReconcileChild(t.Context(), acpdelegate.Child{
		ChildID: "dlg_seeded", ChildSessionID: childSessionID, Harness: "fixture",
		Name: "seeded-mid-run", ParentSessionID: parentID, JobTreeRootSessionID: parentID,
		WorkingDir: workingDir,
	}, true)
	if err != nil {
		t.Fatalf("reconcile the seeded child: %v", err)
	}
	if canResume {
		t.Fatal("a child with no recorded resume capability reconciled as resumable")
	}
	recovered, err := acpbridge.Open(stateDir, childSessionID, "fixture", workingDir, acpbridge.WithChild(lineage))
	if err != nil {
		t.Fatalf("reopen the reconciled archive: %v", err)
	}
	defer func() { _ = recovered.Close() }()
	if got, ok := recovered.Lookup("seed-active"); !ok || got.Status != acpbridge.StatusUncertain {
		t.Fatalf("recovered receipt = %+v found=%v, want status %q", got, ok, acpbridge.StatusUncertain)
	}
	assertChildActiveReceipt(t, stateDir, childSessionID, "")
	assertSingleCompletionRecord(t, stateDir, childSessionID, receipt.TurnID)
}

// assertChildActiveReceipt pins the child journal's active receipt id.
func assertChildActiveReceipt(t *testing.T, stateDir, childSessionID, want string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, "sessions", childSessionID, "acp.json"))
	if err != nil {
		t.Fatalf("read the child owner journal: %v", err)
	}
	var journal struct {
		Active string `json:"active"`
	}
	if err := json.Unmarshal(raw, &journal); err != nil {
		t.Fatalf("decode the child owner journal: %v", err)
	}
	if journal.Active != want {
		t.Fatalf("child active receipt = %q, want %q", journal.Active, want)
	}
}

// assertSingleCompletionRecord pins one completion marker for the recovered
// turn in the child transcript.
func assertSingleCompletionRecord(t *testing.T, stateDir, childSessionID, turnID string) {
	t.Helper()
	file, err := os.Open(schema.SessionTranscriptPath(stateDir, childSessionID))
	if err != nil {
		t.Fatalf("open the child transcript: %v", err)
	}
	defer func() { _ = file.Close() }()
	reader := bufio.NewReader(file)
	if _, err := transcript.ReadHeader(t.Context(), reader, transcript.DefaultMaxLineBytes); err != nil {
		t.Fatalf("read the child transcript header: %v", err)
	}
	completions := 0
	for {
		line, complete, _, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if err != nil || !complete {
			break
		}
		var entry struct {
			Turn struct {
				Kind       string `json:"kind"`
				TurnID     string `json:"turn_id"`
				Completion *struct {
					Status string `json:"status"`
				} `json:"completion"`
			} `json:"turn"`
		}
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		if entry.Turn.Kind != string(schema.TurnCompletion) || entry.Turn.TurnID != turnID {
			continue
		}
		completions++
		if entry.Turn.Completion == nil || entry.Turn.Completion.Status != string(schema.TurnInterrupted) {
			t.Fatalf("recovered completion = %+v, want interrupted", entry.Turn.Completion)
		}
	}
	if completions != 1 {
		t.Fatalf("recovered turn has %d completion records, want 1", completions)
	}
}
