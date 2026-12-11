//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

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
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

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

	report := readDelegationRun(t, session, 20, child.Run, "")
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
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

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

	report := readDelegationRun(t, session, 30, child.Run, "")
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
	const harnessID = "child-delegate-stop"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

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
		"harness": harnessID, "name": "delegate-stop-wire",
		"brief": "stay inside the run", "request_id": "req-delegate-stop-5",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")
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
	wireSettled := waitDelegationSettled(t, session, 90, second.Run)
	if wireSettled.Outcome != "cancelled" || wireSettled.Reason != "parent_interrupt" {
		t.Fatalf("wire-stopped run = %q/%q, want cancelled/parent_interrupt", wireSettled.Outcome, wireSettled.Reason)
	}
}
