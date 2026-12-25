//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// dialConcurrentACPClient opens an independent AppWire connection whose
// requests dispatch while another connection's serial worker is busy, so a
// concurrent turn/start can land while shutdown is held inside its drain.
func dialConcurrentACPClient(t *testing.T, f *acpMCPFixture, entry rendezvous.Entry) *appwire.Client {
	t.Helper()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+entry.HubToken)
	transport, err := appwire.DialWebSocketWithHeaders(f.ctx, entry.Endpoint, http.DefaultClient, header)
	if err != nil {
		t.Fatalf("dial concurrent AppWire client: %v", err)
	}
	client := appwire.NewClient(transport)
	client.Start(f.ctx)
	if _, err := client.Initialize(f.ctx, appwire.InitializeParams{
		ClientInfo: appwire.ClientInfo{Name: "shutdown-racing-test", Version: "1"},
	}); err != nil {
		client.Close()
		t.Fatalf("initialize concurrent AppWire client: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

// delegationJobsStop sends one owned-delegate stop for a child through the
// real wire and returns the typed answer, or the mapped refusal.
func delegationJobsStop(t *testing.T, f *acpMCPFixture, client *appwire.Client, ref, childID string, maxWaitMS int) (appwire.SessionStopResponse, error) {
	t.Helper()
	var response appwire.SessionStopResponse
	err := client.Request(f.ctx, appwire.MethodEvenerJobsStop, appwire.SessionStopRequest{
		Mode: "owned_delegate",
		OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{
			Ref:        ref,
			DelegateID: childID,
			MaxWaitMS:  maxWaitMS,
		},
	}, &response)
	return response, err
}

// delegationWireErrorInfo decodes the typed evener error inside a wire refusal.
func delegationWireErrorInfo(t *testing.T, err error) string {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("refusal is not a wire error: %v", err)
	}
	if wire.Data == nil {
		t.Fatalf("wire refusal %v carries no typed data", err)
	}
	raw, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil {
		t.Fatalf("encode wire refusal data: %v", marshalErr)
	}
	var data appwire.ErrorData
	if decodeErr := json.Unmarshal(raw, &data); decodeErr != nil {
		t.Fatalf("decode wire refusal data %s: %v", raw, decodeErr)
	}
	return string(data.EvenerErrorInfo)
}

// delegationJournalSeq reads one event's journal sequence number.
func delegationJournalSeq(t *testing.T, event map[string]any) uint64 {
	t.Helper()
	seq, ok := event["seq"].(float64)
	if !ok {
		t.Fatalf("journal event %v carries no numeric seq", event)
	}
	return uint64(seq)
}

// waitDelegationPeerExit waits for one child's recorded process to die.
func waitDelegationPeerExit(t *testing.T, recordDir string) {
	t.Helper()
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	testwait.UntilSeen(t, "the child peer process to exit", func() (bool, string) {
		err := unix.Kill(pid, 0)
		return errors.Is(err, unix.ESRCH), fmt.Sprintf("kill probe for pid %d: %v", pid, err)
	})
}

// requireDelegationChildClosed asserts a child's process, vendor group and ACP
// owner journal are all closed after its stop settled.
func requireDelegationChildClosed(t *testing.T, f *acpMCPFixture, receipt delegationStartResult, recordDir string) {
	t.Helper()
	waitDelegationPeerExit(t, recordDir)
	dir := delegationChildDir(t, f.state, receipt)
	testwait.UntilSeen(t, "the child vendor group to release", func() (bool, string) {
		_, err := os.Stat(filepath.Join(dir, "acp-vendor-group.json"))
		return errors.Is(err, os.ErrNotExist), fmt.Sprintf("vendor group: %v", err)
	})
	raw, err := os.ReadFile(filepath.Join(dir, "acp.json"))
	if err != nil {
		t.Fatalf("read the child ACP owner journal: %v", err)
	}
	var journal struct {
		Active string `json:"active"`
	}
	if err := json.Unmarshal(raw, &journal); err != nil {
		t.Fatalf("decode the child ACP owner journal: %v", err)
	}
	if journal.Active != "" {
		t.Fatalf("closed child keeps active receipt %q in %s", journal.Active, raw)
	}
}

// TestServeACPDelegationJobsStopRunningChildFence pins the three-step stop
// fence an owned-delegate stop commits for a running child: the subtree stop
// request, one settlement batch of run_finished plus delivery_acknowledged with
// no terminal_prepared, then the teardown batch closing resumability and
// completing the subtree stop.
func TestServeACPDelegationJobsStopRunningChildFence(t *testing.T) {
	const harnessID = "child-stop-running"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "stop-running",
		"brief": "stay inside the run", "request_id": "req-stop-running-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	response, err := delegationJobsStop(t, f, client, entry.WorkspaceRef, child.ChildID, 0)
	if err != nil {
		t.Fatalf("owned-delegate stop of a running child: %v", err)
	}
	if response.Job == nil {
		t.Fatalf("owned-delegate stop answered no job receipt: %+v", response)
	}
	if response.Job.JobID != child.ChildID {
		t.Fatalf("stop receipt jobId = %q, want the requested child %q", response.Job.JobID, child.ChildID)
	}
	if response.Job.Outcome != "stop_requested" {
		t.Fatalf("stop receipt outcome = %q, want %q", response.Job.Outcome, "stop_requested")
	}
	if response.Job.Status == "" {
		t.Fatalf("stop receipt carries no phase status: %+v", response.Job)
	}

	journalPath := schema.SessionDelegateJournalPath(f.state, entry.SessionID)
	var requested, finished map[string]any
	testwait.UntilSeen(t, "the running child's stop fence to commit", func() (bool, string) {
		events := readDelegationJournal(t, journalPath)
		requests := journalEventsOfKind(events, child.ChildID, "delegate_subtree_stop_requested")
		finishedRuns := journalEventsOfKind(events, child.ChildID, "delegate_run_finished")
		closed := journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed")
		completed := journalEventsOfKind(events, child.ChildID, "delegate_subtree_stop_completed")
		if len(requests) != 1 {
			return false, fmt.Sprintf("%d subtree stop requests", len(requests))
		}
		if len(finishedRuns) != 1 {
			return false, fmt.Sprintf("%d run_finished events", len(finishedRuns))
		}
		if len(closed) != 1 {
			return false, fmt.Sprintf("%d resumability closures", len(closed))
		}
		if len(completed) != 1 {
			return false, fmt.Sprintf("%d subtree stop completions", len(completed))
		}
		requested, finished = requests[0], finishedRuns[0]
		return true, ""
	})

	events := readDelegationJournal(t, journalPath)
	requested = journalEventsOfKind(events, child.ChildID, "delegate_subtree_stop_requested")[0]
	finished = journalEventsOfKind(events, child.ChildID, "delegate_run_finished")[0]
	closed := journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed")[0]
	completed := journalEventsOfKind(events, child.ChildID, "delegate_subtree_stop_completed")[0]

	if got := journalString(t, journalObject(t, requested, "subtree_stop_requested"), "target_delegate_id"); got != child.ChildID {
		t.Fatalf("subtree stop request target = %q, want %q", got, child.ChildID)
	}
	finish := journalObject(t, finished, "run_finished")
	outcome := journalObject(t, finish, "outcome")
	if got := journalString(t, outcome, "status"); got != "stopped" {
		t.Fatalf("fenced run outcome status = %q, want %q", got, "stopped")
	}
	if got := journalString(t, outcome, "reason"); got != "stopped_by_parent" {
		t.Fatalf("fenced run outcome reason = %q, want %q", got, "stopped_by_parent")
	}
	deliveryID := journalString(t, finish, "delivery_id")
	if deliveryID == "" {
		t.Fatalf("fenced run carries no delivery id: %v", finish)
	}
	acks := journalEventsOfKind(events, child.ChildID, "delegate_delivery_acknowledged")
	if len(acks) != 1 {
		t.Fatalf("fenced run has %d delivery acknowledgements, want exactly 1", len(acks))
	}
	if got := journalString(t, journalObject(t, acks[0], "delivery_acknowledged"), "delivery_id"); got != deliveryID {
		t.Fatalf("acknowledged delivery = %q, want the fenced run's %q", got, deliveryID)
	}
	if got := len(journalEventsOfKind(events, child.ChildID, "delegate_terminal_prepared")); got != 0 {
		t.Fatalf("fenced run committed %d terminal_prepared events, want none", got)
	}
	if got := journalString(t, journalObject(t, closed, "resumability_closed"), "reason"); got != "stopped_by_parent" {
		t.Fatalf("closed resumability reason = %q, want %q", got, "stopped_by_parent")
	}
	requestSeq, ok := journalObject(t, completed, "subtree_stop_completed")["request_seq"].(float64)
	if !ok || uint64(requestSeq) != delegationJournalSeq(t, requested) {
		t.Fatalf("subtree stop completion request_seq = %v, want %d", journalObject(t, completed, "subtree_stop_completed")["request_seq"], delegationJournalSeq(t, requested))
	}

	// The fence order is request, settlement, teardown.
	if delegationJournalSeq(t, finished) <= delegationJournalSeq(t, requested) {
		t.Fatalf("run_finished seq %d does not follow the stop request seq %d", delegationJournalSeq(t, finished), delegationJournalSeq(t, requested))
	}
	if delegationJournalSeq(t, acks[0]) <= delegationJournalSeq(t, finished) {
		t.Fatalf("delivery acknowledgement seq %d does not follow run_finished seq %d", delegationJournalSeq(t, acks[0]), delegationJournalSeq(t, finished))
	}
	if delegationJournalSeq(t, closed) <= delegationJournalSeq(t, acks[0]) {
		t.Fatalf("resumability closure seq %d does not follow the acknowledgement seq %d", delegationJournalSeq(t, closed), delegationJournalSeq(t, acks[0]))
	}
	if delegationJournalSeq(t, completed) <= delegationJournalSeq(t, closed) {
		t.Fatalf("subtree stop completion seq %d does not follow the closure seq %d", delegationJournalSeq(t, completed), delegationJournalSeq(t, closed))
	}

	requireDelegationChildClosed(t, f, child, recordDir)

	report := readDelegationRun(t, session, 20, child.Run, "", 0)
	if report.Phase != string(appwire.DelegatePhaseClosed) {
		t.Fatalf("stopped child phase = %q, want %q", report.Phase, appwire.DelegatePhaseClosed)
	}
	if report.Outcome != "stopped" || report.Reason != "stopped_by_parent" {
		t.Fatalf("stopped child report outcome/reason = %q/%q, want stopped/stopped_by_parent", report.Outcome, report.Reason)
	}
}

// TestServeACPDelegationJobsStopIdleChildCloses pins the idle leg: stopping a
// settled resumable child closes its process, store and vendor group, journals
// one stopped_by_parent resumability closure, and preserves generation 1's
// outcome. A second stop answers already_closed.
func TestServeACPDelegationJobsStopIdleChildCloses(t *testing.T) {
	const harnessID = "child-stop-idle"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "resume-capable") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "stop-idle",
		"brief": "gen-one-brief", "request_id": "req-stop-idle-1",
	})
	settled := waitDelegationSettled(t, session, 20, child.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCompleted) || !settled.Resumable {
		t.Fatalf("generation-1 report = %+v, want a completed resumable child", settled)
	}

	response, err := delegationJobsStop(t, f, client, entry.WorkspaceRef, child.ChildID, 5000)
	if err != nil {
		t.Fatalf("owned-delegate stop of an idle child: %v", err)
	}
	if response.Job == nil || response.Job.JobID != child.ChildID {
		t.Fatalf("idle stop receipt = %+v, want the requested child %q", response.Job, child.ChildID)
	}
	if response.Job.Status != "closed" {
		t.Fatalf("idle stop status = %q, want %q", response.Job.Status, "closed")
	}
	if response.Job.Outcome != "stopped" {
		t.Fatalf("idle stop outcome = %q, want %q", response.Job.Outcome, "stopped")
	}

	requireDelegationChildClosed(t, f, child, recordDir)

	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	closed := journalEventsOfKind(events, child.ChildID, "delegate_resumability_closed")
	if len(closed) != 1 {
		t.Fatalf("idle close journaled %d resumability closures, want exactly 1", len(closed))
	}
	if got := journalString(t, journalObject(t, closed[0], "resumability_closed"), "reason"); got != "stopped_by_parent" {
		t.Fatalf("idle close reason = %q, want %q", got, "stopped_by_parent")
	}
	if got := len(journalEventsOfKind(events, child.ChildID, "delegate_subtree_stop_requested")); got != 0 {
		t.Fatalf("idle close committed %d subtree stop fences, want none", got)
	}

	report := readDelegationRun(t, session, 30, child.Run, "", 0)
	if report.Phase != string(appwire.DelegatePhaseClosed) || report.Resumable {
		t.Fatalf("closed idle child report = %+v, want a non-resumable closed child", report)
	}
	if report.Outcome != settled.Outcome || report.Text != settled.Text {
		t.Fatalf("idle close rewrote generation-1 report: %+v, want outcome %q text %q", report, settled.Outcome, settled.Text)
	}

	again, err := delegationJobsStop(t, f, client, entry.WorkspaceRef, child.ChildID, 5000)
	if err != nil {
		t.Fatalf("repeated owned-delegate stop: %v", err)
	}
	if again.Job == nil || again.Job.Status != "closed" || again.Job.Outcome != "already_closed" {
		t.Fatalf("repeated stop receipt = %+v, want closed/already_closed", again.Job)
	}
}

// TestServeACPDelegationJobsStopRefusals pins the typed refusals: an unknown
// delegate maps to resourceNotFound and a job-shaped request to invalidParams.
func TestServeACPDelegationJobsStopRefusals(t *testing.T) {
	const harnessID = "child-stop-refusals"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	_, err := delegationJobsStop(t, f, client, entry.WorkspaceRef, "dlg_unknown", 0)
	if err == nil {
		t.Fatal("stopping an unknown delegate succeeded")
	}
	if got := delegationWireErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
		t.Fatalf("unknown delegate refusal info = %q, want %q", got, appwire.ErrorResourceNotFound)
	}

	var response appwire.SessionStopResponse
	err = client.Request(f.ctx, appwire.MethodEvenerJobsStop, appwire.SessionStopRequest{
		Mode: "job",
		Job:  &appwire.SessionJobStopParams{Ref: entry.WorkspaceRef, JobID: "job_unknown", MaxWaitMS: 0},
	}, &response)
	if err == nil {
		t.Fatal("a job-shaped stop request was admitted")
	}
	if got := delegationWireErrorInfo(t, err); got != string(appwire.ErrorInvalidParams) {
		t.Fatalf("job-shaped stop refusal info = %q, want %q", got, appwire.ErrorInvalidParams)
	}
}

// TestServeACPDelegationDelegateStopSettlesCancelled pins the single-run stop
// verb: delegate_stop on a running child cancels its process, settles the run
// cancelled/parent_interrupt, replays one request idempotently, answers
// already_settled for a settled latest run, refuses a stale after_run and
// publishes a schema requiring child_id, after_run and request_id.
func TestServeACPDelegationDelegateStopSettlesCancelled(t *testing.T) {
	// Each child records into its own directory, so one child's files cannot
	// stand in for the other's.
	const harnessID, wireHarnessID = "child-delegate-stop", "child-delegate-stop-wire"
	recordDir, wireRecordDir := t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		f.delegationChildHarness(wireHarnessID, wireRecordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", harnessID, wireHarnessID))
	client, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "delegate-stop",
		"brief": "stay inside the run", "request_id": "req-delegate-stop-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	arguments := map[string]any{
		"child_id": child.ChildID, "after_run": child.Run, "request_id": "req-delegate-stop-2",
	}
	delegationToolCall(t, session, 20, "delegate_stop", arguments)
	waitDelegationChildRecord(t, recordDir, "cancel-seen.json")

	settled := waitDelegationSettled(t, session, 30, child.Run)
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}

	// The same request replays without committing a second finish.
	delegationToolCall(t, session, 40, "delegate_stop", arguments)
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	if got := len(journalEventsOfKind(events, child.ChildID, "delegate_run_finished")); got != 1 {
		t.Fatalf("replayed delegate_stop committed %d run_finished events, want 1", got)
	}

	// A settled latest run answers already_settled for a fresh request.
	noop := delegationToolCall(t, session, 50, "delegate_stop", map[string]any{
		"child_id": child.ChildID, "after_run": child.Run, "request_id": "req-delegate-stop-3",
	})
	var noopResult struct {
		StructuredContent struct {
			Status string `json:"status"`
		} `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(noop, &noopResult); err != nil {
		t.Fatalf("delegate_stop no-op result does not decode: %v", err)
	}
	if noopResult.StructuredContent.Status != "already_settled" {
		t.Fatalf("settled-latest delegate_stop status = %q, want %q", noopResult.StructuredContent.Status, "already_settled")
	}

	if code := delegationToolErrorCode(t, session, 60, "delegate_stop", map[string]any{
		"child_id": child.ChildID, "after_run": "run_stale", "request_id": "req-delegate-stop-4",
	}); code != "after_run_stale" {
		t.Fatalf("stale after_run refusal code = %q, want %q", code, "after_run_stale")
	}

	raw, class, _ := session.call(70, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q, want a result", class)
	}
	var listing struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Required []string `json:"required"`
			} `json:"inputSchema"` //nolint:tagliatelle // the MCP tool schema wire field is camelCase
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		t.Fatalf("tools/list does not decode: %v", err)
	}
	var required []string
	for _, tool := range listing.Tools {
		if tool.Name == "delegate_stop" {
			required = tool.InputSchema.Required
		}
	}
	want := map[string]bool{"child_id": false, "after_run": false, "request_id": false}
	for _, name := range required {
		if _, ok := want[name]; ok {
			want[name] = true
		}
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("delegate_stop schema required = %v, want %q", required, name)
		}
	}

	// The AppWire single-run stop answers stopping and settles the same way.
	second := startDelegation(t, session, 80, map[string]any{
		"harness": wireHarnessID, "name": "delegate-stop-wire",
		"brief": "stay inside the run", "request_id": "req-delegate-stop-5",
	})
	waitDelegationChildRecord(t, wireRecordDir, "prompt-seen.json")
	var wireResponse appwire.DelegateStopResponse
	if err := client.Request(f.ctx, appwire.MethodEvenerDelegateStop, appwire.DelegateStopParams{
		Ref:        entry.WorkspaceRef,
		DelegateID: second.ChildID,
	}, &wireResponse); err != nil {
		t.Fatalf("evener/delegate/stop of a running child: %v", err)
	}
	if wireResponse.Outcome != appwire.DelegateStopStopping {
		t.Fatalf("evener/delegate/stop answer = %+v, want outcome %q", wireResponse, appwire.DelegateStopStopping)
	}
	waitDelegationChildRecord(t, wireRecordDir, "cancel-seen.json")
	wireSettled := waitDelegationSettled(t, session, 90, second.Run)
	if wireSettled.Outcome != "cancelled" || wireSettled.Reason != "parent_interrupt" {
		t.Fatalf("wire-stopped run = %q/%q, want cancelled/parent_interrupt", wireSettled.Outcome, wireSettled.Reason)
	}
}

// requireDelegationPeerExitWithin fails unless the child peer's process dies
// within budget, so a stop that only settled the journal is distinguished from
// one that tore the in-flight spawn down.
func requireDelegationPeerExitWithin(t *testing.T, recordDir string, budget time.Duration) {
	t.Helper()
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("decode the child peer pid: %v", err)
	}
	deadline := time.Now().Add(budget)
	for {
		if err := unix.Kill(pid, 0); errors.Is(err, unix.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the child process %d still ran %s after its pre-bind stop", pid, budget)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireNoDelegationChildRecord asserts the child peer never recorded one
// lifecycle file, so a stop that landed before the prompt can prove it.
func requireNoDelegationChildRecord(t *testing.T, dir, name string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child peer recorded %s, want the file to stay absent: %v", name, err)
	}
}

// TestServeACPDelegationPrebindRunStopNeverPrompts pins the pre-bind single-run
// stop: a delegate_stop that arrives while the child is still negotiating its
// ACP session settles the run cancelled without ever sending the prompt, and
// the stopped spawn's process is torn down.
func TestServeACPDelegationPrebindRunStopNeverPrompts(t *testing.T) {
	const harnessID = "child-prebind-run-stop"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "negotiate-pause") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "prebind-run-stop",
		"brief": "never reaches a prompt", "request_id": "req-prebind-run-stop-1",
	})
	waitDelegationChildRecord(t, recordDir, "initialize-seen.json")
	if status := delegationStopStatus(t, session, 20, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run, "request_id": "req-prebind-run-stop-2",
	}); status != "cancel_requested" {
		t.Fatalf("pre-bind delegate_stop status = %q, want %q", status, "cancel_requested")
	}

	settled := waitDelegationSettled(t, session, 30, child.Run)
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("pre-bind stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	requireDelegationPeerExitWithin(t, recordDir, 5*time.Second)
	requireNoDelegationChildRecord(t, recordDir, "prompt-seen.json")
	waitDelegationPeerExit(t, recordDir)
}

// TestServeACPDelegationPrebindPermanentStopTearsDown pins the pre-bind close:
// an owned-delegate stop that arrives while the child is still negotiating
// fences the run stopped, tears the launched process down and never sends the
// prompt.
func TestServeACPDelegationPrebindPermanentStopTearsDown(t *testing.T) {
	const harnessID = "child-prebind-close"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "negotiate-pause") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "prebind-close",
		"brief": "never reaches a prompt", "request_id": "req-prebind-close-1",
	})
	waitDelegationChildRecord(t, recordDir, "initialize-seen.json")

	response, err := delegationJobsStop(t, f, client, entry.WorkspaceRef, child.ChildID, 5000)
	if err != nil {
		t.Fatalf("pre-bind owned-delegate stop: %v", err)
	}
	if response.Job == nil || response.Job.Status != "closed" || response.Job.Outcome != "stopped" {
		t.Fatalf("pre-bind stop receipt = %+v, want closed/stopped", response.Job)
	}

	requireDelegationPeerExitWithin(t, recordDir, 5*time.Second)
	requireDelegationChildClosed(t, f, child, recordDir)
	requireNoDelegationChildRecord(t, recordDir, "prompt-seen.json")
	report := readDelegationRun(t, session, 30, child.Run, "", 0)
	if report.Outcome != "stopped" || report.Reason != "stopped_by_parent" {
		t.Fatalf("pre-bind closed run = %+v, want stopped/stopped_by_parent", report)
	}
}

// delegationStopCallResult is one delegate_stop tool result relayed from the
// goroutine that ran it while the test observed the in-flight stop.
type delegationStopCallResult struct {
	class mcpReplyClass
	code  int
	raw   json.RawMessage
}

// TestServeACPDelegationFollowUpAfterStopWaitsForCancel pins the stop ordering:
// a delegate_stop on a prompt that is slow to answer its cancel does not settle
// the run early, and once it answers, the follow-up runs on the resident child
// instead of colliding with the prompt the stop was still cancelling.
func TestServeACPDelegationFollowUpAfterStopWaitsForCancel(t *testing.T) {
	const harnessID = "child-slow-cancel"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "slow-cancel") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "slow-cancel",
		"brief": "hold until cancelled", "request_id": "req-slow-cancel-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	stopResult := make(chan delegationStopCallResult, 1)
	go func() {
		raw, class, code := session.call(20, "tools/call", map[string]any{
			"name": "delegate_stop",
			"arguments": map[string]any{
				"child_id": child.ChildID, "after_run": child.Run, "request_id": "req-slow-cancel-2",
			},
		}, 3*mcpHelperCallWait)
		stopResult <- delegationStopCallResult{class: class, code: code, raw: raw}
	}()
	waitDelegationChildRecord(t, recordDir, "cancel-seen.json")
	select {
	case result := <-stopResult:
		t.Fatalf("delegate_stop returned before the child answered its cancel: %+v", result)
	default:
	}
	journalPath := schema.SessionDelegateJournalPath(f.state, entry.SessionID)
	if finished := journalEventsOfKind(readDelegationJournal(t, journalPath), child.ChildID, "delegate_run_finished"); len(finished) != 0 {
		t.Fatalf("the run settled %d times while its cancellation was still in flight", len(finished))
	}

	if err := os.WriteFile(filepath.Join(recordDir, "cancel-release"), []byte("release"), 0o600); err != nil {
		t.Fatalf("release the child's cancel answer: %v", err)
	}
	waitDelegationChildRecord(t, recordDir, "cancel-replied.json")
	result := <-stopResult
	if result.class != mcpReplyResult {
		t.Fatalf("delegate_stop outcome = %q with JSON-RPC code %d, want a tool result", result.class, result.code)
	}
	var stopEnvelope struct {
		IsError           bool `json:"isError"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
		StructuredContent struct {
			Status string `json:"status"`
		} `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(result.raw, &stopEnvelope); err != nil {
		t.Fatalf("delegate_stop result does not decode: %v (raw %s)", err, result.raw)
	}
	if stopEnvelope.IsError || stopEnvelope.StructuredContent.Status != "cancel_requested" {
		t.Fatalf("delegate_stop result = %+v, want a cancel_requested receipt", stopEnvelope)
	}

	settled := waitDelegationSettled(t, session, 30, child.Run)
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}

	follow := sendDelegation(t, session, 40, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run,
		"brief": "after the cancel", "request_id": "req-slow-cancel-3",
	})
	content := waitDelegationSettled(t, session, 50, follow.Run)
	if content.Outcome != string(appwire.DelegateOutcomeCompleted) || content.Text != "after the cancel" {
		t.Fatalf("follow-up after the stop = %+v, want a completed run carrying its brief", content)
	}
	var promptRecord struct {
		Seen  bool   `json:"seen"`
		Brief string `json:"brief"`
	}
	if err := json.Unmarshal(waitDelegationChildRecord(t, recordDir, "followup-prompt-seen.json"), &promptRecord); err != nil {
		t.Fatalf("decode the follow-up record: %v", err)
	}
	if !promptRecord.Seen || promptRecord.Brief != "after the cancel" {
		t.Fatalf("follow-up prompt record = %+v, want the brief %q", promptRecord, "after the cancel")
	}
}

// TestServeACPDelegationStopAfterBindBeforePromptNeverPrompts pins the window
// between a child's registration and its first prompt: a stop that lands there
// is remembered for the run, which settles cancelled/parent_interrupt without
// ever sending a prompt.
func TestServeACPDelegationStopAfterBindBeforePromptNeverPrompts(t *testing.T) {
	const harnessID = "child-post-bind-stop"
	recordDir := t.TempDir()
	previousDeadline := acpDelegateRunDeadline
	acpDelegateRunDeadline = 2 * time.Second
	t.Cleanup(func() { acpDelegateRunDeadline = previousDeadline })

	cancelled := make(chan string, 1)
	acpDelegateBeforePrompt = func(d *acpDelegateDriver, childID string) {
		_ = d.Cancel(context.Background(), childID)
		select {
		case cancelled <- childID:
		default:
		}
	}
	t.Cleanup(func() { acpDelegateBeforePrompt = nil })

	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	started := time.Now()
	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "post-bind-stop",
		"brief": "never reaches a prompt", "request_id": "req-post-bind-stop-1",
	})
	select {
	case got := <-cancelled:
		if got != child.ChildID {
			t.Fatalf("pre-prompt stop fired for child %q, want %q", got, child.ChildID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the pre-prompt stop hook never fired")
	}

	settled := waitDelegationSettledWithin(t, session, 20, child.Run, 10*time.Second)
	requireNoDelegationChildRecord(t, recordDir, "prompt-seen.json")
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("pre-prompt stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	if elapsed := time.Since(started); elapsed >= 4*time.Second {
		t.Fatalf("the pre-prompt stopped run settled after %s, want an immediate settlement", elapsed)
	}

	// The follow-up generation arms the same way, so a stop before its prompt
	// also settles cancelled without ever sending one.
	started = time.Now()
	follow := sendDelegation(t, session, 30, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run,
		"brief": "the follow-up never reaches a prompt", "request_id": "req-post-bind-stop-2",
	})
	select {
	case got := <-cancelled:
		if got != child.ChildID {
			t.Fatalf("follow-up pre-prompt stop fired for child %q, want %q", got, child.ChildID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the follow-up pre-prompt stop hook never fired")
	}
	followed := waitDelegationSettledWithin(t, session, 40, follow.Run, 10*time.Second)
	requireNoDelegationChildRecord(t, recordDir, "prompt-seen.json")
	if followed.Outcome != "cancelled" || followed.Reason != "parent_interrupt" {
		t.Fatalf("follow-up pre-prompt stopped run = %q/%q, want cancelled/parent_interrupt", followed.Outcome, followed.Reason)
	}
	if elapsed := time.Since(started); elapsed >= 4*time.Second {
		t.Fatalf("the follow-up pre-prompt stopped run settled after %s, want an immediate settlement", elapsed)
	}
}

// TestServeACPDelegationStopAfterPromptStillCancels pins the other side of the
// window: a stop that lands after the prompt started still reaches the child as
// session/cancel and keeps the partial report it captured.
func TestServeACPDelegationStopAfterPromptStillCancels(t *testing.T) {
	const harnessID = "child-post-prompt-cancel"
	recordDir := t.TempDir()
	acpDelegateBeforePrompt = nil

	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "deadline-partial") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "post-prompt-cancel",
		"brief": "hold with a partial report", "request_id": "req-post-prompt-cancel-1",
	})
	waitDelegationChildRecord(t, recordDir, "partial-streamed.json")
	if status := delegationStopStatus(t, session, 20, map[string]any{
		"child_id": child.ChildID, "after_run": child.Run, "request_id": "req-post-prompt-cancel-2",
	}); status != "cancel_requested" {
		t.Fatalf("in-flight delegate_stop status = %q, want %q", status, "cancel_requested")
	}
	waitDelegationChildRecord(t, recordDir, "cancel-seen.json")
	settled := waitDelegationSettled(t, session, 30, child.Run)
	if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("in-flight stopped run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	if settled.Text != delegationDeadlinePartialText {
		t.Fatalf("in-flight stopped run text = %q, want the captured partial report %q", settled.Text, delegationDeadlinePartialText)
	}
}

// TestServeACPDelegationStopVerbsRequireDelegation pins the MCP delegation
// gate on the human stop verbs: a root started without a children allowlist
// hosts no delegated children, so both evener/jobs/stop and
// evener/delegate/stop must answer as unregistered methods instead of serving
// a delegation surface the root never opted into.
func TestServeACPDelegationStopVerbsRequireDelegation(t *testing.T) {
	roots := []struct {
		name    string
		harness string
	}{
		{name: "plain", harness: ""},
		{name: "surface-only", harness: "\n[mcp.fixture]\ntools = true\n"},
	}
	for _, root := range roots {
		t.Run(root.name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			f.writeHarnesses(f.wireHarness("acp-wire-peer") + root.harness)
			client, entry, _ := f.boot("--acp-harness", "fixture")

			requests := []struct {
				method  string
				request any
			}{
				{
					method: appwire.MethodEvenerJobsStop,
					request: appwire.SessionStopRequest{
						Mode:          "owned_delegate",
						OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{Ref: entry.WorkspaceRef, DelegateID: "dlg_absent"},
					},
				},
				{
					method:  appwire.MethodEvenerDelegateStop,
					request: appwire.DelegateStopParams{Ref: entry.WorkspaceRef, DelegateID: "dlg_absent"},
				},
			}
			for _, tc := range requests {
				var response appwire.SessionStopResponse
				err := client.Request(f.ctx, tc.method, tc.request, &response)
				var wire appwire.WireError
				if !errors.As(err, &wire) || wire.Code != appwire.CodeMethodNotFound {
					t.Fatalf("%s on a non-delegation root = %v, want method not found", tc.method, err)
				}
			}
		})
	}
}

// delegationRefusalInfo returns a wire refusal's typed evener code, or the
// empty string when the failure carries no typed evener error.
func delegationRefusalInfo(err error) string {
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Data == nil {
		return ""
	}
	raw, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil {
		return ""
	}
	var data appwire.ErrorData
	if json.Unmarshal(raw, &data) != nil {
		return ""
	}
	return string(data.EvenerErrorInfo)
}

// The boot client's read context is its own connection lifetime, not the
// serve process's signal context. thread/shutdown cancels the process, so a
// client bound to that cancellation closes its socket before reading the
// shutdown reply. Verify the fixture client remains usable after serve's
// deferred stopSignals cancels the process context.
func TestServeACPBootClientSurvivesServeStop(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer"))
	runCtx, cancelRun := context.WithCancel(t.Context())
	t.Cleanup(cancelRun)
	var stopSignals context.CancelFunc
	f.depsHook = func(deps serveDeps) serveDeps {
		inner := deps.notifyContext
		deps.notifyContext = func(ctx context.Context, sig ...os.Signal) (context.Context, context.CancelFunc) {
			life, stop := inner(ctx, sig...)
			stopSignals = stop
			return life, stop
		}
		deps.runContext = func(context.Context) (context.Context, context.CancelFunc) {
			return runCtx, cancelRun
		}
		return deps
	}
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	stopSignals()
	var response appwire.EmptyResponse
	if err := client.Request(f.ctx, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: entry.WorkspaceRef}, &response); err != nil {
		t.Fatalf("thread/shutdown after the serve stop context was canceled: %v", err)
	}
}

// TestServeACPDelegationShutdownFencesAndClosesChildren pins the shutdown
// contract: once a shutdown starts, a concurrent turn/start answers the typed
// shutting_down refusal, and the drain durably closes every running and idle
// child before the process ends.
func TestServeACPDelegationShutdownFencesAndClosesChildren(t *testing.T) {
	const (
		runningHarness = "child-shutdown-running"
		idleHarness    = "child-shutdown-idle"
	)
	runningDir, idleDir := t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(runningHarness, runningDir, "block") +
		f.delegationChildHarness(idleHarness, idleDir, "resume-capable") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", runningHarness, idleHarness))
	// The idle child's close cannot confirm exit during the shutdown's first
	// pass. The drain's driver close confirms it, and the journal must record
	// that closure instead of leaving the child resumable.
	var idlePID atomic.Int64
	var failed atomic.Bool
	drainStarted := make(chan struct{})
	releaseDrain := make(chan struct{})
	var enterDrain sync.Once
	f.depsHook = func(deps serveDeps) serveDeps {
		deps.newDelegateDriver = func(stateDir, workingDir string) *acpDelegateDriver {
			driver := newACPDelegateDriver(stateDir, workingDir)
			driver.closeSession = func(session *acpclient.Session) error {
				enterDrain.Do(func() {
					close(drainStarted)
					<-releaseDrain
				})
				pgid, _, ok := session.ProcessIdentity()
				if !ok {
					return errors.New("probe session has no process identity")
				}
				if int64(pgid) == idlePID.Load() && !failed.Swap(true) {
					return errors.New("probe harness has not exited yet")
				}
				return session.Close()
			}
			return driver
		}
		return deps
	}
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	releaseBarrier := sync.OnceFunc(func() { close(releaseDrain) })
	defer releaseBarrier()
	racingClient := dialConcurrentACPClient(t, f, entry)
	_ = f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	running := startDelegation(t, session, 10, map[string]any{
		"harness": runningHarness, "name": "running",
		"brief": "stay inside the run", "request_id": "req-shutdown-1",
	})
	idle := startDelegation(t, session, 20, map[string]any{
		"harness": idleHarness, "name": "idle",
		"brief": "settle before the shutdown", "request_id": "req-shutdown-2",
	})
	if settled := waitDelegationSettled(t, session, 30, idle.Run); settled.Outcome != string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("idle child outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeCompleted)
	}
	waitDelegationChildRecord(t, runningDir, "prompt-seen.json")
	var pid int
	if err := json.Unmarshal(waitDelegationChildRecord(t, idleDir, "peer-pid"), &pid); err != nil {
		t.Fatalf("idle child peer pid: %v", err)
	}
	idlePID.Store(int64(pid))

	shutdownDone := make(chan error, 1)
	go func() {
		var response appwire.EmptyResponse
		shutdownDone <- client.Request(f.ctx, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{
			Ref: entry.WorkspaceRef,
		}, &response)
	}()

	// Hold the drain inside a child close so the fence is observable while the
	// shutdown is in progress, rather than racing the worker teardown.
	select {
	case <-drainStarted:
	case err := <-shutdownDone:
		t.Fatalf("thread/shutdown finished before its delegate drain: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("thread/shutdown never reached its delegate drain")
	}
	startCtx, cancelStart := context.WithTimeout(f.ctx, 3*time.Second)
	var response appwire.TurnStartResponse
	err := racingClient.Request(startCtx, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "shutdown-racing-start",
		Input:              []appwire.InputItem{{Type: "text", Text: "race the shutdown"}},
	}, &response)
	cancelStart()
	if got := delegationRefusalInfo(err); got != "shutting_down" {
		releaseBarrier()
		t.Fatalf("concurrent turn/start during shutdown = %v (info %q), want typed shutting_down refusal", err, got)
	}
	releaseBarrier()

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("thread/shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("thread/shutdown did not answer")
	}

	// The shutdown answer lands after the drain, so the journal must already
	// record the closure the driver's own close confirmed.
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	for _, child := range []struct {
		receipt delegationStartResult
		label   string
	}{{running, "running"}, {idle, "idle"}} {
		if got := len(journalEventsOfKind(events, child.receipt.ChildID, "delegate_resumability_closed")); got != 1 {
			t.Fatalf("%s child has %d resumability closures after the shutdown, want 1", child.label, got)
		}
	}

	// The drain closes both children before the process ends.
	waitDelegationPeerExit(t, runningDir)
	waitDelegationPeerExit(t, idleDir)
}

// TestServeACPDelegationPeerCancelledReportsParentInterrupt pins the fold for a
// run the vendor ends itself with StopReasonCancelled: the delegate outcome is
// cancelled with the parent-interrupt reason, even though no control-plane stop
// asked for it.
func TestServeACPDelegationPeerCancelledReportsParentInterrupt(t *testing.T) {
	const harnessID = "child-cancelled"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "cancelled") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	_ = f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "peer-cancelled",
		"brief": "cancel yourself", "request_id": "req-peer-cancelled",
	})
	settled := waitDelegationSettled(t, session, 20, child.Run)
	if settled.Outcome != string(appwire.DelegateOutcomeCancelled) || settled.Reason != "parent_interrupt" {
		t.Fatalf("peer-cancelled run = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	finished := journalEventsOfKind(events, child.ChildID, "delegate_run_finished")
	if len(finished) != 1 {
		t.Fatalf("%d run_finished events after the peer cancellation, want 1", len(finished))
	}
	outcome := journalObject(t, journalObject(t, finished[0], "run_finished"), "outcome")
	if got := journalString(t, outcome, "reason"); got != "parent_interrupt" {
		t.Fatalf("recorded cancellation reason = %q, want %q", got, "parent_interrupt")
	}
}

// TestACPDelegateRefusalShutdownFenceIsTyped pins the mapping every wire and
// MCP stop surface shares: the controller's shutdown refusal becomes the typed
// shutting_down code. The controller itself is covered verb by verb in
// agent/acpdelegate; this is the cmd/evener half of that contract.
func TestACPDelegateRefusalShutdownFenceIsTyped(t *testing.T) {
	err := acpDelegateRefusal(&acpdelegate.RefusalError{
		Code:    acpdelegate.RefusalShuttingDown,
		Message: "the worker is shutting down",
	})
	if got := delegationRefusalInfo(err); got != string(acpDelegationShuttingDown) {
		t.Fatalf("shutdown refusal code = %q (%v), want %q", got, err, string(acpDelegationShuttingDown))
	}
}

// TestServeACPDelegationFinalizeFailureReportsFailedRun pins the settlement of
// a child whose transcript could not be finished: the durable save failure
// reaches delegate_read as a failed run, never as a completed one, and the
// report its prompt captured survives.
func TestServeACPDelegationFinalizeFailureReportsFailedRun(t *testing.T) {
	const childHarness = "child-finalize-failure"
	childDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(childHarness, childDir, "report-then-hold") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", childHarness))
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": childHarness, "name": "finalize-failure",
		"brief": "report then fail its finish", "request_id": "req-finalize-failure",
	})
	waitDelegationChildRecord(t, childDir, "report-streamed.json")

	// The child's journal is already written; a directory where its next
	// rename lands rejects the settlement write without disk growth.
	childSessionID := strings.TrimPrefix(child.ThreadRef, "local:")
	dir, err := schema.SessionDir(f.state, childSessionID)
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, "acp.json")
	if err := os.Rename(journal, journal+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childDir, "finish-release"), nil, 0o600); err != nil {
		t.Fatalf("release the child finish: %v", err)
	}

	settled := waitDelegationSettled(t, session, 20, child.Run)
	if settled.Outcome != "failed" || settled.Reason != "unavailable" {
		t.Fatalf("unconfirmed transcript settlement = %q/%q, want failed/unavailable", settled.Outcome, settled.Reason)
	}
	if settled.Text != delegationChildTrailingText {
		t.Fatalf("failed settlement text = %q, want the captured report %q", settled.Text, delegationChildTrailingText)
	}
}

// waitDelegationCancelledPeer bounds how long a test waits for a child peer to
// record the session/cancel its parent's interrupt must deliver.
func waitDelegationCancelledPeer(t *testing.T, recordDir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(recordDir, "cancel-seen.json")); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("child peer %s never recorded its cancel after the parent turn interrupt", recordDir)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestServeACPDelegationInterruptCancelsTurnChildren pins the parent interrupt:
// interrupting a turn cancels every child admitted under that turn, settles
// each run cancelled/parent_interrupt, and leaves the surface able to admit a
// child on the next turn.
func TestServeACPDelegationInterruptCancelsTurnChildren(t *testing.T) {
	const (
		alphaHarness = "child-interrupt-alpha"
		betaHarness  = "child-interrupt-beta"
		gammaHarness = "child-interrupt-gamma"
	)
	alphaDir, betaDir, gammaDir := t.TempDir(), t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(alphaHarness, alphaDir, "block") +
		f.delegationChildHarness(betaHarness, betaDir, "block") +
		f.delegationChildHarness(gammaHarness, gammaDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q, %q]\n", alphaHarness, betaHarness, gammaHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	firstHeld := f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	alpha := startDelegation(t, session, 10, map[string]any{
		"harness": alphaHarness, "name": "alpha",
		"brief": "hold under the first turn", "request_id": "req-interrupt-1",
	})
	beta := startDelegation(t, session, 20, map[string]any{
		"harness": betaHarness, "name": "beta",
		"brief": "hold under the first turn", "request_id": "req-interrupt-2",
	})
	waitDelegationChildRecord(t, alphaDir, "prompt-seen.json")
	waitDelegationChildRecord(t, betaDir, "prompt-seen.json")

	var interrupted appwire.TurnInterruptResponse
	if err := client.Request(f.ctx, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "interrupt-turns-children",
	}, &interrupted); err != nil {
		t.Fatalf("interrupt the held turn: %v", err)
	}

	waitDelegationCancelledPeer(t, alphaDir)
	waitDelegationCancelledPeer(t, betaDir)

	for _, child := range []struct {
		receipt delegationStartResult
		label   string
	}{{alpha, "alpha"}, {beta, "beta"}} {
		settled := waitDelegationSettled(t, session, 30, child.receipt.Run)
		if settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
			t.Fatalf("%s interrupted run = %q/%q, want cancelled/parent_interrupt", child.label, settled.Outcome, settled.Reason)
		}
		events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
		finished := journalEventsOfKind(events, child.receipt.ChildID, "delegate_run_finished")
		if len(finished) != 1 {
			t.Fatalf("%s has %d run_finished events after the interrupt, want 1", child.label, len(finished))
		}
		outcome := journalObject(t, journalObject(t, finished[0], "run_finished"), "outcome")
		if got := journalString(t, outcome, "status"); got != "cancelled" {
			t.Fatalf("%s interrupted outcome status = %q, want %q", child.label, got, "cancelled")
		}
		if got := journalString(t, outcome, "reason"); got != "parent_interrupt" {
			t.Fatalf("%s interrupted outcome reason = %q, want %q", child.label, got, "parent_interrupt")
		}
	}

	// The interrupt must not wedge the surface: the next held turn admits a
	// fresh child through the same delegate_start mutator.
	f.waitTurnSettled(client, entry, firstHeld.Turn)
	next := f.startHeldTurnAs(client, entry, "mcp-hold-after-interrupt")
	defer f.cancelHeldTurnAs(client, entry, next.Turn, "mcp-hold-after-interrupt")
	gamma := startDelegation(t, session, 40, map[string]any{
		"harness": gammaHarness, "name": "gamma",
		"brief": "admit after the interrupt", "request_id": "req-interrupt-3",
	})
	waitDelegationChildRecord(t, gammaDir, "prompt-seen.json")
	if gamma.ChildID == alpha.ChildID || gamma.ChildID == beta.ChildID {
		t.Fatalf("post-interrupt child reused a cancelled identity %q", gamma.ChildID)
	}
}

// TestServeACPDelegationInterruptSignalsParentBeforeChildDrain pins the
// interrupt's ordering: the parent turn's cancel reaches its harness while the
// child that will not answer its own cancel is still inside its stop budget.
func TestServeACPDelegationInterruptSignalsParentBeforeChildDrain(t *testing.T) {
	const childHarness = "child-interrupt-slow-cancel"
	childDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(childHarness, childDir, "slow-cancel") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", childHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": childHarness, "name": "slow-cancel",
		"brief": "hold the cancel until released", "request_id": "req-interrupt-parent-first",
	})
	waitDelegationChildRecord(t, childDir, "prompt-seen.json")

	interrupted := make(chan error, 1)
	go func() {
		var response appwire.TurnInterruptResponse
		interrupted <- client.Request(f.ctx, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
			Ref:                entry.WorkspaceRef,
			ExpectedInstanceID: entry.SessionID,
			ClientMutationID:   "interrupt-parent-first",
		}, &response)
	}()
	released := false
	defer func() {
		if !released {
			_ = os.WriteFile(filepath.Join(childDir, "cancel-release"), nil, 0o600)
		}
	}()
	// A connection holds its reads behind a mutation until the mutation answers,
	// so only another connection can see the turn while the child is draining.
	f.waitTurnSettled(connectOwner(t, entry), entry, held.Turn)
	// The drain journals the child's end before it returns, so an interrupt that
	// drained first has already ended this run. The child itself answers its
	// cancel only once the test releases it.
	events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
	if finished := journalEventsOfKind(events, child.ChildID, "delegate_run_finished"); len(finished) != 0 {
		t.Fatal("the interrupt drained its child before it signalled the parent turn")
	}
	if err := os.WriteFile(filepath.Join(childDir, "cancel-release"), nil, 0o600); err != nil {
		t.Fatalf("release the child cancel: %v", err)
	}
	released = true
	select {
	case err := <-interrupted:
		if err != nil {
			t.Fatalf("interrupt the held turn: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupt never returned after the child answered its cancel")
	}
	stopped := waitDelegationSettled(t, session, 20, child.Run)
	if stopped.Outcome != "cancelled" || stopped.Reason != "parent_interrupt" {
		t.Fatalf("interrupted run = %q/%q, want cancelled/parent_interrupt", stopped.Outcome, stopped.Reason)
	}
}

// delegationRunStartedTurn returns the parent turn one child's initial run was
// admitted under, read from the durable delegate journal.
func delegationRunStartedTurn(t *testing.T, journalPath, childID string) string {
	t.Helper()
	events := readDelegationJournal(t, journalPath)
	started := journalEventsOfKind(events, childID, "delegate_run_started")
	if len(started) != 1 {
		t.Fatalf("child %s journaled %d run starts, want 1", childID, len(started))
	}
	return journalString(t, journalObject(t, started[0], "run_started"), "parent_turn_id")
}

// TestServeACPDelegationInterruptReplayTargetsItsOwnTurn pins the target a
// redelivered turn/interrupt keeps: the mutation binds to the turn that was
// running when it first arrived, so replaying it later cancels that turn's
// children and spares the children of the turn now running.
func TestServeACPDelegationInterruptReplayTargetsItsOwnTurn(t *testing.T) {
	const (
		alphaHarness = "child-interrupt-replay-alpha"
		betaHarness  = "child-interrupt-replay-beta"
	)
	alphaDir, betaDir := t.TempDir(), t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(alphaHarness, alphaDir, "block") +
		f.delegationChildHarness(betaHarness, betaDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q, %q]\n", alphaHarness, betaHarness))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	// The first turn is interrupted explicitly below, so it needs no cleanup
	// interrupt of its own.
	firstHeld := f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	alpha := startDelegation(t, session, 10, map[string]any{
		"harness": alphaHarness, "name": "alpha",
		"brief": "hold under the first turn", "request_id": "req-interrupt-replay-1",
	})
	waitDelegationChildRecord(t, alphaDir, "prompt-seen.json")

	interrupt := appwire.TurnInterruptParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "interrupt-replay-target",
	}
	var first appwire.TurnInterruptResponse
	if err := client.Request(f.ctx, appwire.MethodTurnInterrupt, interrupt, &first); err != nil {
		t.Fatalf("interrupt the first held turn: %v", err)
	}
	waitDelegationCancelledPeer(t, alphaDir)
	if settled := waitDelegationSettled(t, session, 20, alpha.Run); settled.Outcome != "cancelled" || settled.Reason != "parent_interrupt" {
		t.Fatalf("first interrupted child = %q/%q, want cancelled/parent_interrupt", settled.Outcome, settled.Reason)
	}
	// The interrupt signals the parent before draining its children, so the
	// second turn may only start once the first parent has settled.
	f.waitTurnSettled(client, entry, firstHeld.Turn)

	// A second turn runs with its own children under a different parent turn.
	second := f.startHeldTurnAs(client, entry, "mcp-hold-second")
	defer f.cancelHeldTurnAs(client, entry, second.Turn, "mcp-hold-second")
	beta := startDelegation(t, session, 30, map[string]any{
		"harness": betaHarness, "name": "beta",
		"brief": "hold under the second turn", "request_id": "req-interrupt-replay-2",
	})
	waitDelegationChildRecord(t, betaDir, "prompt-seen.json")

	journalPath := schema.SessionDelegateJournalPath(f.state, entry.SessionID)
	alphaTurn := delegationRunStartedTurn(t, journalPath, alpha.ChildID)
	betaTurn := delegationRunStartedTurn(t, journalPath, beta.ChildID)
	if alphaTurn == "" || betaTurn == "" || alphaTurn == betaTurn {
		t.Fatalf("interrupt replay setup parent turns = %q/%q, want two distinct turns", alphaTurn, betaTurn)
	}

	// Redeliver the first interrupt's mutation while the second turn runs.
	var replay appwire.TurnInterruptResponse
	if err := client.Request(f.ctx, appwire.MethodTurnInterrupt, interrupt, &replay); err != nil {
		t.Fatalf("replay the first interrupt: %v", err)
	}

	// The replay keeps its original target: the first turn's child stays a
	// single cancelled finish, and the second turn's child is untouched. The
	// controller settles a targeted run inside the interrupt call, so this
	// journal snapshot is the answer for the redelivered mutation itself.
	events := readDelegationJournal(t, journalPath)
	alphaFinished := journalEventsOfKind(events, alpha.ChildID, "delegate_run_finished")
	if len(alphaFinished) != 1 {
		t.Fatalf("replayed interrupt left %d finishes for the first turn's child, want 1", len(alphaFinished))
	}
	alphaOutcome := journalObject(t, journalObject(t, alphaFinished[0], "run_finished"), "outcome")
	if got := journalString(t, alphaOutcome, "status"); got != "cancelled" {
		t.Fatalf("first turn's child outcome = %q, want cancelled", got)
	}
	if got := journalString(t, alphaOutcome, "reason"); got != "parent_interrupt" {
		t.Fatalf("first turn's child reason = %q, want parent_interrupt", got)
	}
	if got := len(journalEventsOfKind(events, beta.ChildID, "delegate_run_finished")); got != 0 {
		t.Fatalf("replaying an earlier interrupt settled the current turn's child (%d finishes), want 0", got)
	}
	report := readDelegationRun(t, session, 40, beta.Run, "", 0)
	if report.Phase != string(appwire.DelegatePhaseRunning) || report.Outcome != "" {
		t.Fatalf("current turn's child after the replay = phase %q outcome %q, want a running unsettled child", report.Phase, report.Outcome)
	}
}

// delegationDeadlinePartialText is the partial report a child streams before
// the run deadline cancels it.
const delegationDeadlinePartialText = "deadline-partial-report"

// withACPDelegateRunLimits shrinks the run deadline and cancel grace for one
// test and restores the production values afterwards. The driver reads both
// when a run begins, so a test sets them before admitting the child.
func withACPDelegateRunLimits(t *testing.T, deadline, grace time.Duration) {
	t.Helper()
	previousDeadline, previousGrace := acpDelegateRunDeadline, acpDelegateCancelGrace
	acpDelegateRunDeadline, acpDelegateCancelGrace = deadline, grace
	t.Cleanup(func() {
		acpDelegateRunDeadline, acpDelegateCancelGrace = previousDeadline, previousGrace
	})
}

// TestServeACPDelegationDeadlineSettlesCancelledWithPartialText pins the run
// deadline's settlement: the expired run settles cancelled with acp_deadline
// and carries the text the child streamed before the deadline, whether the
// grace cancel is answered or lapses. A breach ending carries its capture too.
func TestServeACPDelegationDeadlineSettlesCancelledWithPartialText(t *testing.T) {
	t.Run("grace cancel answered", func(t *testing.T) {
		withACPDelegateRunLimits(t, 1500*time.Millisecond, 3*time.Second)
		const harnessID = "child-deadline-answered"
		recordDir := t.TempDir()
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") +
			f.delegationChildHarness(harnessID, recordDir, "deadline-partial") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
		_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
		defer closeDelegationRoot()

		child := startDelegation(t, session, 10, map[string]any{
			"harness": harnessID, "name": "deadline-answered",
			"brief": "report, then outlive the deadline", "request_id": "req-deadline-answered-1",
		})
		waitDelegationChildRecord(t, recordDir, "partial-streamed.json")
		settled := waitDelegationSettledWithin(t, session, 20, child.Run, 20*time.Second)
		if settled.Outcome != string(appwire.DelegateOutcomeCancelled) {
			t.Fatalf("deadline outcome = %q/%q, want %q (report %+v)",
				settled.Outcome, settled.Reason, appwire.DelegateOutcomeCancelled, settled)
		}
		if settled.Reason != "acp_deadline" {
			t.Fatalf("deadline reason = %q, want %q", settled.Reason, "acp_deadline")
		}
		if settled.Text != delegationDeadlinePartialText {
			t.Fatalf("deadline report text = %q, want the partial capture %q", settled.Text, delegationDeadlinePartialText)
		}
		if settled.Truncated {
			t.Fatalf("deadline report truncated = true for a %d-byte capture", len(settled.Text))
		}
	})

	t.Run("grace expires", func(t *testing.T) {
		withACPDelegateRunLimits(t, 1500*time.Millisecond, 150*time.Millisecond)
		const harnessID = "child-deadline-silent"
		recordDir := t.TempDir()
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") +
			f.delegationChildHarness(harnessID, recordDir, "deadline-partial-silent") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
		_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
		defer closeDelegationRoot()

		child := startDelegation(t, session, 10, map[string]any{
			"harness": harnessID, "name": "deadline-silent",
			"brief": "report, then ignore the cancel", "request_id": "req-deadline-silent-1",
		})
		waitDelegationChildRecord(t, recordDir, "partial-streamed.json")
		settled := waitDelegationSettledWithin(t, session, 20, child.Run, 20*time.Second)
		if settled.Outcome != string(appwire.DelegateOutcomeCancelled) {
			t.Fatalf("expired-grace outcome = %q/%q, want %q (report %+v)",
				settled.Outcome, settled.Reason, appwire.DelegateOutcomeCancelled, settled)
		}
		if settled.Reason != "acp_deadline" {
			t.Fatalf("expired-grace reason = %q, want %q", settled.Reason, "acp_deadline")
		}
		if settled.Text != delegationDeadlinePartialText {
			t.Fatalf("expired-grace report text = %q, want the partial capture %q", settled.Text, delegationDeadlinePartialText)
		}
		if settled.Truncated {
			t.Fatalf("expired-grace report truncated = true for a %d-byte capture", len(settled.Text))
		}
		childSessionID := strings.TrimPrefix(child.ThreadRef, "local:")
		rawJournal, err := os.ReadFile(filepath.Join(f.state, "sessions", childSessionID, "acp.json"))
		if err != nil {
			t.Fatalf("read escalated child acp.json: %v", err)
		}
		var disk struct {
			Active string `json:"active"`
		}
		if err := json.Unmarshal(rawJournal, &disk); err != nil {
			t.Fatalf("decode escalated child acp.json: %v", err)
		}
		if disk.Active != "" {
			t.Fatalf("escalated child acp.json left active turn %q (raw=%s), want turn settled before store close", disk.Active, rawJournal)
		}
	})

	t.Run("breach carries the capture", func(t *testing.T) {
		const harnessID = "child-item-breach-after-text"
		f := newACPMCPFixture(t)
		f.writeHarnesses(f.wireHarness("acp-wire-peer") +
			f.delegationChildHarness(harnessID, t.TempDir(), "item-limit-breach-after-text") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
		_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
		defer closeDelegationRoot()

		child := startDelegation(t, session, 10, map[string]any{
			"harness": harnessID, "name": "item-breach-after-text",
			"brief": "report a long answer, then breach", "request_id": "req-item-breach-text-1",
		})
		settled := waitDelegationSettledWithin(t, session, 20, child.Run, 20*time.Second)
		if settled.Outcome != string(appwire.DelegateOutcomeFailed) || settled.Reason != "unavailable" {
			t.Fatalf("item-limit breach outcome = %q/%q, want failed/unavailable (report %+v)",
				settled.Outcome, settled.Reason, settled)
		}
		if !settled.Truncated {
			t.Fatalf("item-limit breach report truncated = false, want the capped capture's true")
		}
		if len(settled.Text) != delegationReportPageBytes {
			t.Fatalf("item-limit breach first page is %d bytes, want the %d-byte page of the capped capture",
				len(settled.Text), delegationReportPageBytes)
		}
		emitted := delegationChildBigText()
		if !strings.HasPrefix(emitted, settled.Text) {
			t.Fatalf("item-limit breach report is not a prefix of the %d bytes the child emitted: %q",
				len(emitted), settled.Text)
		}
		if settled.NextCursor == "" {
			t.Fatalf("item-limit breach report carries no next_cursor for a %d-byte capture", len(settled.Text))
		}
	})
}
