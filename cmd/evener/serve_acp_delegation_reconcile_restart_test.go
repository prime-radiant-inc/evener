//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// TestServeACPDelegationRestartMaterializesChildArchive pins restart
// reconciliation for a child whose admission committed but whose archive never
// reached disk: a resumed worker rebuilds the child's owner journal, meta and
// empty transcript under the bare child session id, and keeps the child
// readable.
func TestServeACPDelegationRestartMaterializesChildArchive(t *testing.T) {
	const harnessID = "child-reconcile"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	rootRow := func() string { return f.wireHarness("acp-wire-resumable-peer") }
	children := func() string {
		return f.delegationChildHarness(harnessID, recordDir, "block") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID)
	}
	f.writeHarnesses(rootRow() + children())
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	_ = f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "reconcile",
		"brief": "lose the archive", "request_id": "req-reconcile-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	childSessionID := delegationChildSessionID(t, child)
	childDir := delegationChildDir(t, f.state, child)

	// The owner exits, then the child's on-disk archive is removed: the journal
	// committed its admission, but no child files survived the crash.
	session.close()
	closeOwner()
	if err := os.RemoveAll(childDir); err != nil {
		t.Fatalf("drop the child archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(childDir, "acp.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child archive acp.json survived the simulated crash: %v", err)
	}

	f.writeHarnesses(rootRow() + children())
	client, entry, closeOwner = f.boot("--resume", entry.SessionID)
	defer closeOwner()
	held := f.startHeldTurnAs(client, entry, "mcp-hold-reconcile")
	defer f.cancelHeldTurnAs(client, entry, held.Turn, "mcp-hold-reconcile")
	stdio = requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json"))
	session = launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	// The reload rebuilds the archive under the bare child session id, never
	// the dlg_ child identity. Session metadata stays in the flat canonical
	// file every reader uses.
	if _, err := os.Stat(filepath.Join(childDir, "acp.json")); err != nil {
		t.Fatalf("reconciled child acp.json: %v", err)
	}
	if _, err := os.Stat(schema.SessionMetaPath(f.state, childSessionID)); err != nil {
		t.Fatalf("reconciled child session meta: %v", err)
	}
	meta, err := schema.LoadSessionMeta(f.state, childSessionID)
	if err != nil {
		t.Fatalf("load the reconciled child session meta: %v", err)
	}
	if meta.ParentSessionID != entry.SessionID {
		t.Fatalf("reconciled child meta parent = %q, want the root session %q", meta.ParentSessionID, entry.SessionID)
	}
	profile, err := acpbridge.ProfileForSession(f.state, meta)
	if err != nil {
		t.Fatalf("profile of the reconciled child: %v", err)
	}
	if profile == "" {
		t.Fatal("reconciled child has no saved ACP profile")
	}
	if _, err := acpbridge.ReadMutationStatus(f.state, meta, nil); err != nil {
		t.Fatalf("mutation status of the reconciled child: %v", err)
	}

	transcriptPath := schema.SessionTranscriptPath(f.state, childSessionID)
	file, err := os.Open(transcriptPath)
	if err != nil {
		t.Fatalf("open the reconciled child transcript: %v", err)
	}
	header, err := transcript.ReadHeader(f.ctx, bufio.NewReader(file), 16<<20)
	if closeErr := file.Close(); closeErr != nil {
		t.Fatalf("close the reconciled child transcript: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read the reconciled child transcript header: %v", err)
	}
	if header.ParentSessionID != entry.SessionID {
		t.Fatalf("reconciled child transcript parent = %q, want the root session %q", header.ParentSessionID, entry.SessionID)
	}

	manifest := readDelegationManifest(t, session, 20)
	if !slices.ContainsFunc(manifest.Children, func(row delegationManifestRow) bool {
		return row.ChildID == child.ChildID
	}) {
		t.Fatalf("delegate_read manifest = %+v, want the reconciled child %q", manifest.Children, child.ChildID)
	}
}

// TestACPDelegateDriverReconcileChildLeavesDeletedChildDeleted pins that a
// deleted child's tombstone outranks reconciliation: reopening the archive
// would resurrect the session directory and meta the deletion removed.
func TestACPDelegateDriverReconcileChildLeavesDeletedChildDeleted(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	child := seedReconcilableChild(t, stateDir, workingDir, true)
	if err := schema.TombstoneSessionMeta(stateDir, child.ChildSessionID); err != nil {
		t.Fatalf("tombstone the deleted child: %v", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, child.ChildSessionID)
	if err != nil {
		t.Fatalf("child session dir: %v", err)
	}
	if err := os.RemoveAll(sessionDir); err != nil {
		t.Fatalf("remove the deleted child's session dir: %v", err)
	}

	driver := newACPDelegateDriver(stateDir, workingDir)
	canResume, err := driver.ReconcileChild(t.Context(), child, false)
	if err != nil {
		t.Fatalf("reconcile a deleted child: %v", err)
	}
	if canResume {
		t.Fatal("a deleted child reconciled as resumable")
	}
	if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reconciliation recreated the deleted child's session dir: %v", err)
	}
}

// TestACPDelegateResumeChildLeavesDeletedChildDeleted pins that resuming a
// deleted child refuses before reopening its archive, so a follow-up cannot
// resurrect the session directory the deletion removed.
func TestACPDelegateResumeChildLeavesDeletedChildDeleted(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	child := seedReconcilableChild(t, stateDir, workingDir, true)
	if err := schema.TombstoneSessionMeta(stateDir, child.ChildSessionID); err != nil {
		t.Fatalf("tombstone the deleted child: %v", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, child.ChildSessionID)
	if err != nil {
		t.Fatalf("child session dir: %v", err)
	}
	if err := os.RemoveAll(sessionDir); err != nil {
		t.Fatalf("remove the deleted child's session dir: %v", err)
	}

	driver := newACPDelegateDriver(stateDir, workingDir)
	resumed, err := driver.ResumeChild(t.Context(), child)
	if !errors.Is(err, schema.ErrSessionDeleted) {
		t.Fatalf("resume of a deleted child = (%v, %v), want schema.ErrSessionDeleted", resumed, err)
	}
	if resumed {
		t.Fatal("a deleted child resumed")
	}
	if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume recreated the deleted child's session dir: %v", err)
	}
}

// seedDepartedVendorGroup starts a process group made of two direct children,
// records its claim for sessionID, and reaps the leader, leaving the survivor
// as the only group member. Both children are reaped by this process, so a
// container whose PID 1 does not reap orphans cannot leave a zombie that keeps
// answering the group probe.
func seedDepartedVendorGroup(t *testing.T, stateDir, sessionID string) (pgid int, survivorDone <-chan struct{}) {
	t.Helper()
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	leader := exec.Command("sleep", "300")
	leader.SysProcAttr = procgroup.SysProcAttr()
	if err := leader.Start(); err != nil {
		t.Fatalf("start the departed vendor leader: %v", err)
	}
	pgid = leader.Process.Pid
	started, ok := procgroup.ProcessStartTime(pgid)
	if !ok {
		procgroup.Kill(pgid)
		_ = leader.Wait()
		t.Fatal("the departed vendor leader has no process identity")
	}
	survivor := exec.Command("sleep", "300")
	survivor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := survivor.Start(); err != nil {
		procgroup.Kill(pgid)
		_ = leader.Wait()
		t.Fatalf("start the surviving vendor member: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = survivor.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		procgroup.Kill(pgid)
		select {
		case <-done:
		case <-time.After(testwait.Budget(t)):
			t.Errorf("the surviving vendor member did not exit")
		}
	})
	if err := acpbridge.SaveVendorGroup(stateDir, sessionID, pgid, started); err != nil {
		procgroup.Kill(pgid)
		<-done
		_ = leader.Wait()
		t.Fatalf("save the vendor group claim: %v", err)
	}
	// Reap the leader before reconciliation, leaving the survivor as the only
	// group member the claim's probe can see.
	_ = leader.Process.Kill()
	_ = leader.Wait()
	return pgid, done
}

// assertDepartedVendorGroupEnds pins that reconciliation ended the group and
// this process reaped its surviving member.
func assertDepartedVendorGroupEnds(t *testing.T, pgid int, survivorDone <-chan struct{}) {
	t.Helper()
	testwait.Until(t, "the departed vendor group to end", func() bool {
		return procgroup.GroupProbe(pgid) != nil
	})
	select {
	case <-survivorDone:
	case <-time.After(testwait.Budget(t)):
		t.Fatal("the surviving vendor member did not exit")
	}
}

// TestACPDelegateDriverReconcileChildReapsPriorVendorGroup pins that a child
// whose worker departed without teardown has its leftover vendor group ended
// at reconciliation, before the archive is reopened.
func TestACPDelegateDriverReconcileChildReapsPriorVendorGroup(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	child := seedReconcilableChild(t, stateDir, workingDir, true)

	pgid, survivorDone := seedDepartedVendorGroup(t, stateDir, child.ChildSessionID)

	driver := newACPDelegateDriver(stateDir, workingDir)
	canResume, err := driver.ReconcileChild(t.Context(), child, false)
	if err != nil {
		t.Fatalf("reconcile the child with a departed vendor group: %v", err)
	}
	if !canResume {
		t.Fatal("reconcile dropped a child whose archive supports resume")
	}
	assertDepartedVendorGroupEnds(t, pgid, survivorDone)
}

// TestACPDelegateDriverReconcileChildReapsVendorGroupForTombstonedChild pins
// that a deleted child's reconciliation ends the vendor group its departed
// worker left behind without reopening the archive or removing its files.
func TestACPDelegateDriverReconcileChildReapsVendorGroupForTombstonedChild(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	child := seedReconcilableChild(t, stateDir, workingDir, true)
	if err := schema.TombstoneSessionMeta(stateDir, child.ChildSessionID); err != nil {
		t.Fatalf("tombstone the deleted child: %v", err)
	}
	pgid, survivorDone := seedDepartedVendorGroup(t, stateDir, child.ChildSessionID)
	sessionDir, err := schema.SessionDir(stateDir, child.ChildSessionID)
	if err != nil {
		t.Fatalf("child session dir: %v", err)
	}

	driver := newACPDelegateDriver(stateDir, workingDir)
	canResume, err := driver.ReconcileChild(t.Context(), child, false)
	if err != nil {
		t.Fatalf("reconcile a deleted child with a departed vendor group: %v", err)
	}
	if canResume {
		t.Fatal("a deleted child reconciled as resumable")
	}
	if _, err := os.Stat(sessionDir); err != nil {
		t.Fatalf("reconciliation removed the deleted child's session dir: %v", err)
	}
	assertDepartedVendorGroupEnds(t, pgid, survivorDone)
}

// seedReconcilableChild writes one child archive that records whether its
// harness advertised session resume, plus the vendor session a resumed worker
// must reopen. It answers the child the driver reconciles.
func seedReconcilableChild(t *testing.T, stateDir, workingDir string, resumeCapable bool) acpdelegate.Child {
	t.Helper()
	parentID := identifier.MustNewSessionID()
	childSessionID := identifier.MustNewSessionID()
	lineage := acpbridge.ChildLineage{
		ParentSessionID:      parentID,
		JobTreeRootSessionID: parentID,
		ACPHarness:           "fixture",
		Name:                 "reconciled-child",
	}
	store, err := acpbridge.Open(stateDir, childSessionID, "fixture", workingDir, acpbridge.WithChild(lineage))
	if err != nil {
		t.Fatalf("seed the child archive: %v", err)
	}
	if resumeCapable {
		if err := store.SetVendorID("child-vendor-id"); err != nil {
			_ = store.Close()
			t.Fatalf("record the child's vendor session: %v", err)
		}
	}
	if err := store.SetSupportsResume(resumeCapable); err != nil {
		_ = store.Close()
		t.Fatalf("record the child's resume advertisement: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the seeded archive: %v", err)
	}
	return acpdelegate.Child{
		ChildID:              identifier.MustNewDelegateID(),
		ChildSessionID:       childSessionID,
		Harness:              "fixture",
		Name:                 "reconciled-child",
		ParentSessionID:      parentID,
		JobTreeRootSessionID: parentID,
		WorkingDir:           workingDir,
	}
}

// TestACPDelegateDriverReconcileChildAnswersRecordedResumability pins what a
// settled, idle child's archive says about a follow-up: a resume-capable
// harness that recorded its vendor session is re-enterable, a harness that
// never offered resume is not, and the answer does not depend on the child
// having an open run at reload time.
func TestACPDelegateDriverReconcileChildAnswersRecordedResumability(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	driver := newACPDelegateDriver(stateDir, workingDir)

	resumable := seedReconcilableChild(t, stateDir, workingDir, true)
	canResume, err := driver.ReconcileChild(t.Context(), resumable, false)
	if err != nil {
		t.Fatalf("reconcile the resume-capable child: %v", err)
	}
	if !canResume {
		t.Fatalf("settled idle child with a recorded vendor session reconciled as not resumable, want resumable")
	}

	fixed := seedReconcilableChild(t, stateDir, workingDir, false)
	canResume, err = driver.ReconcileChild(t.Context(), fixed, false)
	if err != nil {
		t.Fatalf("reconcile the non-resumable child: %v", err)
	}
	if canResume {
		t.Fatalf("settled idle child whose harness never offered resume reconciled as resumable, want not resumable")
	}
}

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
	held := f.startHeldTurn(client, entry)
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
	f.waitTurnSettled(client, entry, held.Turn)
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

// restartSeededChildRef is the child ref a restart must keep readable: the
// hosted child's bare session id under the local source, never the delegate id.
func restartSeededChildRef(t *testing.T, receipt delegationStartResult) string {
	t.Helper()
	return "local:" + delegationChildSessionID(t, receipt)
}

// TestServeACPDelegationRestartReseedsIdleChild pins the restart re-seed: a
// delegated child whose generation settled before the worker stopped is still
// resident in the root's delegate journal, so the resumed root must project the
// child's descendant row. Without it the root refuses every read and
// subscription addressed to local:<childSessionID> even though the child's
// archive and lineage survived the restart.
//
// The child completes one generation and stays resident; the worker is stopped
// and resumed from the same state directory over the same harness registry. The
// assertions address the child through the real AppWire wire boundary, exactly
// as the hub and a manager do.
func TestServeACPDelegationRestartReseedsIdleChild(t *testing.T) {
	const harnessID = "child-restart-seed"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-capable") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))

	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	held := f.startHeldTurn(client, entry)
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness":    harnessID,
		"name":       "restart-seed",
		"brief":      "the generation that must survive the restart",
		"request_id": "req-restart-seed-1",
	})
	settled := waitDelegationSettled(t, session, 20, child.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("generation-1 outcome = %q/%q, want a completed run before the restart", settled.Outcome, settled.Reason)
	}
	childRef := restartSeededChildRef(t, child)
	if child.ThreadRef != childRef {
		t.Fatalf("start receipt thread ref = %q, want the child ref %q", child.ThreadRef, childRef)
	}

	f.cancelHeldTurn(client, entry, held.Turn)
	session.close()
	closeOwner()

	resumed, resumedEntry, closeResumed := f.boot("--resume", entry.SessionID)
	defer closeResumed()

	t.Run("thread read of the child ref", func(t *testing.T) {
		read, err := resumed.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: childRef})
		if err != nil {
			t.Fatalf("thread/read of %q on the resumed root: %v", childRef, err)
		}
		if read.Thread.ID != delegationChildSessionID(t, child) {
			t.Fatalf("thread/read of %q after restart answered thread %q, want the child's descendant row",
				childRef, read.Thread.ID)
		}
		evener := read.Thread.Evener
		if evener.Ref != childRef {
			t.Fatalf("child row ref = %q, want %q", evener.Ref, childRef)
		}
		if evener.Kind != "subagent" {
			t.Fatalf("child row kind = %q, want %q", evener.Kind, "subagent")
		}
		if evener.ParentRef != resumedEntry.WorkspaceRef {
			t.Fatalf("child row parent = %q, want the resumed root %q", evener.ParentRef, resumedEntry.WorkspaceRef)
		}
	})

	t.Run("history subscription to the child ref", func(t *testing.T) {
		read, err := resumed.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true})
		if err != nil {
			t.Fatalf("subscribe %q on the resumed root: %v", childRef, err)
		}
		if read.Thread.ID != delegationChildSessionID(t, child) {
			t.Fatalf("subscribing read of %q after restart answered thread %q, want the child's descendant row",
				childRef, read.Thread.ID)
		}
	})
}

// retireDelegationChild retires a resident child outside its settlement: its
// process exits while idle and the driver releases its handles.
func retireDelegationChild(t *testing.T, stateDir string, receipt delegationStartResult, recordDir string) {
	t.Helper()
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	if err := os.WriteFile(filepath.Join(recordDir, "exit-now"), []byte("exit"), 0o600); err != nil {
		t.Fatalf("retire the child peer: %v", err)
	}
	testwait.UntilSeen(t, "the retired child process to exit", func() (bool, string) {
		err := unix.Kill(pid, 0)
		return errors.Is(err, unix.ESRCH), fmt.Sprintf("kill probe for pid %d: %v", pid, err)
	})
	vendorGroup := filepath.Join(delegationChildDir(t, stateDir, receipt), "acp-vendor-group.json")
	testwait.UntilSeen(t, "the retired child vendor group to release", func() (bool, string) {
		_, err := os.Stat(vendorGroup)
		return errors.Is(err, os.ErrNotExist), fmt.Sprintf("vendor group %s: %v", vendorGroup, err)
	})
}

// TestServeACPDelegationSendResumeFailureClosesChild pins the failed-respawn
// contract: a retired child whose vendor session refuses session/resume refuses
// the follow-up typed `not_resumable` and closes resumability with the
// resume_failed reason instead of leaving a dead child resumable.
func TestServeACPDelegationSendResumeFailureClosesChild(t *testing.T) {
	const harnessID = "child-resume-failed"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-failed") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	first := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "resume-failed",
		"brief": "gen-one-brief", "request_id": "req-resume-failed-1",
	})
	firstReport := waitDelegationSettled(t, session, 20, first.Run)
	if firstReport.Outcome != string(appwire.DelegateOutcomeCompleted) || firstReport.Text != "gen-one-brief" {
		t.Fatalf("generation-1 report = %+v, want a completed run carrying its brief", firstReport)
	}
	if !firstReport.Resumable {
		t.Fatalf("generation-1 child reports resumable %v, want a resumable child", firstReport.Resumable)
	}

	retireDelegationChild(t, f.state, first, recordDir)

	code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
		"child_id":   first.ChildID,
		"after_run":  first.Run,
		"brief":      "gen-two-brief",
		"request_id": "req-resume-failed-2",
	})
	if code != "not_resumable" {
		t.Fatalf("failed-respawn refusal code = %q, want %q", code, "not_resumable")
	}
	assertNoDelegationRunGeneration(t, f.state, entry.SessionID, first.ChildID, 2)

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	closed := journalEventsOfKind(events, first.ChildID, "delegate_resumability_closed")
	if len(closed) != 1 {
		t.Fatalf("the failed respawn journaled %d resumability closures, want exactly 1: %v", len(closed), closed)
	}
	if got := journalString(t, journalObject(t, closed[0], "resumability_closed"), "reason"); got != "resume_failed" {
		t.Fatalf("failed-respawn closure reason = %q, want %q", got, "resume_failed")
	}
	waitDelegationChildRecord(t, recordDir, "session-resume-failed.json")
}

// TestServeACPDelegationSendRefusesNonResumableChild pins the other half of the
// not_resumable refusal: a child that ended without an offered resume is closed
// with a resumability reason, so a follow-up refuses typed before any respawn
// attempt can start a second generation.
func TestServeACPDelegationSendRefusesNonResumableChild(t *testing.T) {
	const harnessID = "child-no-resume"
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, t.TempDir(), "abrupt-exit") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	start := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "no-resume",
		"brief": "exit without a vendor session", "request_id": "req-no-resume-1",
	})
	settled := waitDelegationSettled(t, session, 20, start.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
		t.Fatalf("abrupt-exit outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeFailed)
	}

	code := delegationToolErrorCode(t, session, 30, "delegate_send", map[string]any{
		"child_id":   start.ChildID,
		"after_run":  start.Run,
		"brief":      "follow-up to a dead child",
		"request_id": "req-no-resume-2",
	})
	if code != "not_resumable" {
		t.Fatalf("non-resumable child refusal code = %q, want %q", code, "not_resumable")
	}
	assertNoDelegationRunGeneration(t, f.state, entry.SessionID, start.ChildID, 2)

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	if closed := journalEventsOfKind(events, start.ChildID, "delegate_resumability_closed"); len(closed) != 1 {
		t.Fatalf("the non-resumable child journaled %d resumability closures, want exactly 1: %v", len(closed), closed)
	}
}

// TestServeACPDelegationSendAfterRetireResumes pins the post-retirement
// follow-up contract: a resume-advertising child that exits between generations
// is retired outside its settlement, so the next delegate_send must rebind its
// vendor session through session/resume instead of trusting a stale liveness
// bit. The send itself never closes resumability; the spent generation's own
// settlement does.
func TestServeACPDelegationSendAfterRetireResumes(t *testing.T) {
	const harnessID = "child-resume-retired"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-retired") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	first := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "resume-retired",
		"brief": "gen-one-brief", "request_id": "req-resume-retire-1",
	})
	firstReport := waitDelegationSettled(t, session, 20, first.Run)
	if firstReport.Outcome != string(appwire.DelegateOutcomeCompleted) || firstReport.Text != "gen-one-brief" {
		t.Fatalf("generation-1 report = %+v, want a completed run carrying its brief", firstReport)
	}
	if !firstReport.Resumable || firstReport.Phase == string(appwire.DelegatePhaseClosed) {
		t.Fatalf("generation-1 child reports phase %q resumable %v, want a resumable child", firstReport.Phase, firstReport.Resumable)
	}

	// Retire the child outside its settlement: its process exits while idle and
	// the driver releases its handles, leaving the controller's liveness bit
	// stale until something re-checks the session.
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	if err := os.WriteFile(filepath.Join(recordDir, "exit-now"), []byte("exit"), 0o600); err != nil {
		t.Fatalf("retire the child peer: %v", err)
	}
	testwait.UntilSeen(t, "the retired child process to exit", func() (bool, string) {
		err := unix.Kill(pid, 0)
		return errors.Is(err, unix.ESRCH), fmt.Sprintf("kill probe for pid %d: %v", pid, err)
	})
	vendorGroup := filepath.Join(delegationChildDir(t, f.state, first), "acp-vendor-group.json")
	testwait.UntilSeen(t, "the retired child vendor group to release", func() (bool, string) {
		_, err := os.Stat(vendorGroup)
		return errors.Is(err, os.ErrNotExist), fmt.Sprintf("vendor group %s: %v", vendorGroup, err)
	})

	second := sendDelegation(t, session, 30, map[string]any{
		"child_id":   first.ChildID,
		"after_run":  first.Run,
		"brief":      "gen-two-brief",
		"request_id": "req-resume-retire-2",
	})
	if second.ChildID != first.ChildID || second.Run == first.Run {
		t.Fatalf("follow-up receipt = %+v, want a new run under child %q", second, first.ChildID)
	}

	settled := waitDelegationSettled(t, session, 40, second.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) || settled.Text != "gen-two-brief" {
		t.Fatalf("the follow-up to a retired child settled %+v, want a completed generation 2 carrying its brief", settled)
	}
	if settled.Generation != 2 {
		t.Fatalf("follow-up generation = %d, want 2", settled.Generation)
	}
	waitDelegationChildRecord(t, recordDir, "session-resume.json")

	// The resumed generation is the child's last, so its own settlement carries
	// the one closure; the send never closed resumability as a failed respawn.
	batches := delegationJournalBatches(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	settlement := delegationBatchSettlement(t, batches, first.ChildID, 2)
	if settlement == nil {
		t.Fatalf("the journal holds no generation-2 settlement batch for %s", first.ChildID)
	}
	closures := journalEventsOfKind(settlement, first.ChildID, "delegate_resumability_closed")
	if len(closures) != 1 {
		t.Fatalf("the generation-2 settlement batch carries %d resumability closures, want exactly 1: %v",
			len(closures), settlement)
	}
	if got := journalString(t, journalObject(t, closures[0], "resumability_closed"), "reason"); got != "followup_limit" {
		t.Fatalf("generation-2 closure reason = %q, want %q", got, "followup_limit")
	}
}

// TestACPDelegateRetirePeer answers ACP initialize and session/new, then exits
// when the controller closes its transport. It is a real process, so a retired
// session's liveness is decided by the same signals production reads.
func TestACPDelegateRetirePeer(t *testing.T) {
	if os.Args[len(os.Args)-1] != "retire-peer" {
		return
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var request struct {
			ID     json.RawMessage
			Method string
		}
		if err := in.Decode(&request); err != nil {
			os.Exit(0)
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}
		case "session/new":
			result = acp.NewSessionResponse{SessionId: "vendor"}
		case "session/shutdown":
			return
		default:
			os.Exit(3)
		}
		if err := out.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}); err != nil {
			os.Exit(2)
		}
	}
}

// openRetiredPeerSession opens a real fixture session and closes it, so the
// returned handle names a harness that has exited.
func openRetiredPeerSession(t *testing.T, cwd string) *acpclient.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.Command(os.Args[0], "-test.run=^TestACPDelegateRetirePeer$", "--", "retire-peer")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	session, err := acpclient.Open(ctx, cmd, cwd, "", nil, nil, nil)
	if err != nil {
		t.Fatalf("open the fixture ACP session: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("close the fixture ACP session: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !exited(session.TransportDone()) || !exited(session.Done()) {
		if time.Now().After(deadline) {
			t.Fatalf("the fixture ACP session did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return session
}

// TestACPDelegateRetireRetriesAFailedSessionClose pins the retry contract a
// stop depends on: a close that cannot confirm the harness exited keeps the
// resident handle and the vendor-group claim, so the next stop retries the
// close instead of answering a close that never happened.
func TestACPDelegateRetireRetriesAFailedSessionClose(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	const (
		childID   = "dlg_retire_retry"
		sessionID = "child-retire-retry"
	)
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", workingDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	live := &acpDelegateChild{sessionID: sessionID, store: store}
	driver := newACPDelegateDriver(stateDir, workingDir)
	driver.mu.Lock()
	driver.children[childID] = live
	driver.mu.Unlock()
	if err := acpbridge.SaveVendorGroup(stateDir, sessionID, 1<<30, time.Now()); err != nil {
		t.Fatalf("SaveVendorGroup: %v", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatalf("schema.SessionDir: %v", err)
	}
	claimPath := filepath.Join(sessionDir, "acp-vendor-group.json")

	attempts := 0
	driver.closeSession = func(*acpclient.Session) error {
		attempts++
		if attempts == 1 {
			return errors.New("probe harness has not exited")
		}
		return nil
	}

	if err := driver.retire(childID, live); err == nil {
		t.Fatalf("retire(%s) reported success while the harness had not exited", childID)
	}
	if attempts != 1 {
		t.Fatalf("retire(%s) made %d close attempts, want 1", childID, attempts)
	}
	if driver.child(childID) != live {
		t.Fatalf("failed close dropped the resident child; a later stop would find no handle to close")
	}
	if _, statErr := os.Stat(claimPath); statErr != nil {
		t.Fatalf("failed close spent the vendor-group claim: %v", statErr)
	}
	if err := live.store.SetVendorID("probe"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("failed close left the archive store open: %v", err)
	}

	if err := driver.retire(childID, live); err != nil {
		t.Fatalf("retried retire(%s): %v", childID, err)
	}
	if attempts != 2 {
		t.Fatalf("retried retire(%s) made %d close attempts, want 2", childID, attempts)
	}
	if driver.child(childID) != nil {
		t.Fatalf("successful close kept the resident child")
	}
	if _, statErr := os.Stat(claimPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("successful close kept the vendor-group claim: %v", statErr)
	}
}

// TestACPDelegateResumeRetiresADeadResidentHandle pins the resume decision: a
// handle whose harness already exited can never answer a follow-up, so resume
// must retire it instead of reporting the child reachable.
func TestACPDelegateResumeRetiresADeadResidentHandle(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	const (
		childID   = "dlg_retire_dead_resume"
		sessionID = "child-retire-dead-resume"
	)
	session := openRetiredPeerSession(t, workingDir)
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", workingDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	driver := newACPDelegateDriver(stateDir, workingDir)
	live := &acpDelegateChild{sessionID: sessionID, session: session, store: store}
	driver.mu.Lock()
	driver.children[childID] = live
	driver.mu.Unlock()
	child := acpdelegate.Child{ChildID: childID, ChildSessionID: sessionID, Harness: "fixture", WorkingDir: workingDir}

	resumed, err := driver.ResumeChild(t.Context(), child)
	if resumed || err == nil {
		t.Fatalf("ResumeChild reported the dead handle reachable: resumed=%v err=%v", resumed, err)
	}
	if driver.child(childID) != nil {
		t.Fatalf("ResumeChild kept the dead resident handle")
	}
	if resumed, err := driver.ResumeChild(t.Context(), child); resumed || err == nil {
		t.Fatalf("second ResumeChild reported the child reachable: resumed=%v err=%v", resumed, err)
	}
}

// TestACPDelegateSendRefusesADeadResidentHandle pins the send decision: a
// handle whose harness exited must be refused before the driver records a run,
// never handed to the prompt path.
func TestACPDelegateSendRefusesADeadResidentHandle(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	const (
		childID   = "dlg_retire_dead_send"
		sessionID = "child-retire-dead-send"
	)
	session := openRetiredPeerSession(t, workingDir)
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", workingDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	driver := newACPDelegateDriver(stateDir, workingDir)
	live := &acpDelegateChild{sessionID: sessionID, session: session, store: store, observer: &acpDelegateObserver{store: store}}
	driver.mu.Lock()
	driver.children[childID] = live
	driver.mu.Unlock()
	child := acpdelegate.Child{ChildID: childID, ChildSessionID: sessionID, Harness: "fixture", WorkingDir: workingDir, Generation: 1}

	ending, err := driver.Send(t.Context(), child)
	if err == nil {
		t.Fatalf("Send reported %+v on a dead handle", ending)
	}
	if ending.Status != acpdelegate.OutcomeFailed || ending.Reason != "unavailable" {
		t.Fatalf("Send ending = %+v, want an unavailable failure", ending)
	}
	if _, recorded := store.Lookup(childID + "-run-1"); recorded {
		t.Fatalf("Send started a run on a dead handle")
	}
	_ = store.Close()
}

// bindAbortFixture assembles one bind-aborted child: a real harness session, an
// archive store and the vendor-group claim bindChild records before it notices
// the spawn was cancelled.
func bindAbortFixture(t *testing.T, sessionID string) (*acpDelegateDriver, *acpDelegateChild, string) {
	t.Helper()
	stateDir, workingDir := t.TempDir(), t.TempDir()
	session := openRetiredPeerSession(t, workingDir)
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", workingDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	if err := acpbridge.SaveVendorGroup(stateDir, sessionID, 1<<30, time.Now()); err != nil {
		t.Fatalf("SaveVendorGroup: %v", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatalf("schema.SessionDir: %v", err)
	}
	return newACPDelegateDriver(stateDir, workingDir), &acpDelegateChild{sessionID: sessionID, session: session, store: store}, filepath.Join(sessionDir, "acp-vendor-group.json")
}

// TestACPDelegateBindAbortRetainsAFailedClose pins the bind-abort contract: a
// close that cannot confirm the aborted harness exited keeps a resident handle,
// so the controller's stop can retry it instead of reporting a clean closure.
func TestACPDelegateBindAbortRetainsAFailedClose(t *testing.T) {
	const (
		childID   = "dlg_bind_abort"
		sessionID = "child-bind-abort"
	)
	driver, live, claimPath := bindAbortFixture(t, sessionID)
	attempts := 0
	driver.closeSession = func(*acpclient.Session) error {
		attempts++
		if attempts == 1 {
			return errors.New("probe harness has not exited")
		}
		return nil
	}

	driver.retainBindAbort(childID, live)
	if attempts != 1 {
		t.Fatalf("bind abort made %d close attempts, want 1", attempts)
	}
	if driver.child(childID) != live {
		t.Fatalf("a bind abort whose close failed left no resident handle; a later stop would find nothing to close")
	}
	if _, statErr := os.Stat(claimPath); statErr != nil {
		t.Fatalf("a bind abort whose close failed spent the vendor-group claim: %v", statErr)
	}

	if err := driver.Close(context.Background(), childID); err != nil {
		t.Fatalf("Close after a bind abort: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("Close after a bind abort made %d close attempts, want 2", attempts)
	}
	if driver.child(childID) != nil {
		t.Fatalf("Close after a bind abort kept the resident handle")
	}
	if _, statErr := os.Stat(claimPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Close after a bind abort kept the vendor-group claim: %v", statErr)
	}
}

// TestACPDelegateCloseRetriesAHandleABindAbortKept pins the close that arrives
// while the binding still owns the process: it waits for the binding's exit and
// then retries the close of whatever handle the abort kept.
func TestACPDelegateCloseRetriesAHandleABindAbortKept(t *testing.T) {
	const (
		childID   = "dlg_bind_abort_spawn"
		sessionID = "child-bind-abort-spawn"
	)
	driver, live, claimPath := bindAbortFixture(t, sessionID)
	attempts := 0
	driver.closeSession = func(*acpclient.Session) error {
		attempts++
		if attempts == 1 {
			return errors.New("probe harness has not exited")
		}
		return nil
	}
	cancelled := make(chan struct{})
	spawn := &acpDelegateSpawn{cancel: func() { close(cancelled) }, done: make(chan struct{})}
	driver.mu.Lock()
	driver.spawning[childID] = spawn
	driver.mu.Unlock()
	closed := make(chan error, 1)
	go func() { closed <- driver.Close(context.Background(), childID) }()
	<-cancelled // Close has read the registry and is waiting on the binding.
	driver.retainBindAbort(childID, live)
	close(spawn.done)

	if err := <-closed; err != nil {
		t.Fatalf("Close after a bind abort: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("Close after a bind abort made %d close attempts, want 2", attempts)
	}
	if driver.child(childID) != nil {
		t.Fatalf("Close after a bind abort kept the resident handle")
	}
	if _, statErr := os.Stat(claimPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Close after a bind abort kept the vendor-group claim: %v", statErr)
	}
}
