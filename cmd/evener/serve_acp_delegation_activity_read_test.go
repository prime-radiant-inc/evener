//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/reviewmcp"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// activityNotificationBudget bounds how long a test waits for the frames one
// child transition must publish.
const activityNotificationBudget = 30 * time.Second

// delegationChildStopWaitMS outlasts one running child's stop: the ACP stop
// budget its cancel answer may consume plus the teardown that follows. A
// shorter wait answers the stopping phase while the close is still executing.
const delegationChildStopWaitMS = 15000

// stopDelegationChild stops one running child and requires the settled close,
// so a stop that times out fails here instead of surfacing later as an
// unsettled activity summary.
func stopDelegationChild(t *testing.T, f *acpMCPFixture, client *appwire.Client, ref, childID string) {
	t.Helper()
	stop, err := delegationJobsStop(t, f, client, ref, childID, delegationChildStopWaitMS)
	if err != nil {
		t.Fatalf("stop child: %v", err)
	}
	if stop.Job == nil || stop.Job.Status != "closed" || stop.Job.Outcome != "stopped" {
		t.Fatalf("stop receipt = %+v, want closed/stopped", stop.Job)
	}
}

// openDelegationActivityRoot boots one ACP delegation root that hosts
// child-alpha in the named child peer mode, holds its turn open, and returns
// the fixture, the opened wire client, the root entry and a bound MCP helper.
// Every activity route on an ACP root is served through this real worker.
func openDelegationActivityRoot(t *testing.T, mode string) (*appwire.Client, rendezvous.Entry, *mcpSession, func()) {
	t.Helper()
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness("child-alpha", recordDir, mode) +
		"\n[mcp.fixture]\nchildren = [\"child-alpha\"]\n")
	client, entry, _ := f.boot("--acp-harness", "fixture")
	held := f.startHeldTurn(client, entry)
	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)
	return client, entry, session, func() {
		f.cancelHeldTurn(client, entry, held.Turn)
		session.close()
	}
}

// startActivityDelegation admits one child on the opened root and returns the
// receipt naming the child identity and its local: thread ref.
func startActivityDelegation(t *testing.T, session *mcpSession) delegationStartResult {
	t.Helper()
	return startDelegation(t, session, 10, map[string]any{
		"harness":    "child-alpha",
		"name":       "alpha",
		"brief":      "report the activity pins",
		"request_id": "req-activity-1",
	})
}

// wireErrorCode returns the JSON-RPC code of one wire failure, so a test can
// tell an unknown method from a served route that refused the read.
func wireErrorCode(t *testing.T, err error) int {
	t.Helper()
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("error %v is not a wire error", err)
	}
	return wire.Code
}

// awaitActivityNotifications reads the client's notification stream until every
// wanted method has arrived, returning the params carried by the last frame of
// each method.
func awaitActivityNotifications(t *testing.T, client *appwire.Client, want ...string) map[string]json.RawMessage {
	t.Helper()
	seen := make(map[string]json.RawMessage, len(want))
	deadline := time.After(activityNotificationBudget)
	for len(seen) < len(want) {
		select {
		case note := <-client.Notifications():
			if note.Method == "" {
				t.Fatalf("notification stream closed before %v arrived; saw %v", want, notificationMethods(seen))
			}
			if slices.Contains(want, note.Method) {
				seen[note.Method] = note.Params
			}
		case <-deadline:
			t.Fatalf("notifications %v did not arrive; saw %v", want, notificationMethods(seen))
		case <-t.Context().Done():
			t.Fatalf("notifications %v did not arrive before the test ended; saw %v", want, notificationMethods(seen))
		}
	}
	return seen
}

// notificationMethods lists the methods one collection already holds.
func notificationMethods(seen map[string]json.RawMessage) []string {
	methods := make([]string, 0, len(seen))
	for method := range seen {
		methods = append(methods, method)
	}
	return methods
}

// TestServeACPDelegationRootAnswersActivityLists pins that an opened delegation
// root serves the two collection routes and answers them with authoritative
// empty pages rather than an unknown method.
func TestServeACPDelegationRootAnswersActivityLists(t *testing.T) {
	client, entry, session, cancelHeld := openDelegationActivityRoot(t, "echo-brief")
	defer cancelHeld()
	receipt := startActivityDelegation(t, session)
	waitDelegationSettled(t, session, 20, receipt.Run)
	ctx := t.Context()

	jobs, err := client.ThreadJobsList(ctx, appwire.SessionActivityListParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("evener/thread/jobs/list on an ACP delegation root: %v (code %d)", err, wireErrorCode(t, err))
	}
	if len(jobs.Jobs) != 0 {
		t.Fatalf("jobs list answered %d row(s), want none: %+v", len(jobs.Jobs), jobs.Jobs)
	}
	if !jobs.Page.Complete {
		t.Fatalf("jobs page is not authoritative: %+v", jobs.Page)
	}
	if len(jobs.Page.Issues) != 0 {
		t.Fatalf("jobs page reported issues: %+v", jobs.Page.Issues)
	}
	if jobs.Context.Ref != entry.WorkspaceRef || jobs.Context.SessionID != entry.SessionID {
		t.Fatalf("jobs list context = %+v, want the root %q", jobs.Context, entry.WorkspaceRef)
	}

	watches, err := client.ThreadWatchesList(ctx, appwire.SessionActivityListParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("evener/thread/watches/list on an ACP delegation root: %v (code %d)", err, wireErrorCode(t, err))
	}
	if len(watches.Watches) != 0 {
		t.Fatalf("watches list answered %d row(s), want none: %+v", len(watches.Watches), watches.Watches)
	}
	if !watches.Page.Complete || len(watches.Page.Issues) != 0 {
		t.Fatalf("watches page is not authoritative: %+v", watches.Page)
	}

	summary, err := client.ThreadActivityRead(ctx, appwire.SessionActivityReadParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("evener/thread/activity/read on an ACP delegation root: %v (code %d)", err, wireErrorCode(t, err))
	}
	if !summary.Jobs.Known || summary.Jobs.Total != 0 {
		t.Fatalf("root summary jobs counts = %+v, want known empty", summary.Jobs)
	}
	if !summary.Watches.Known || summary.Watches.Total != 0 {
		t.Fatalf("root summary watches counts = %+v, want known empty", summary.Watches)
	}
	if !summary.Context.AncestryKnown || summary.Context.RootRef != entry.WorkspaceRef {
		t.Fatalf("root summary context = %+v, want known ancestry rooted at %q", summary.Context, entry.WorkspaceRef)
	}
}

// TestServeACPDelegationChildRefActivityRead pins that the root resolves a
// child ref (local:<childSessionID>) to proven ancestry, so a manager can
// address the child without reading a sibling.
func TestServeACPDelegationChildRefActivityRead(t *testing.T) {
	client, entry, session, cancelHeld := openDelegationActivityRoot(t, "echo-brief")
	defer cancelHeld()
	receipt := startActivityDelegation(t, session)
	waitDelegationSettled(t, session, 20, receipt.Run)
	childRef := "local:" + delegationChildSessionID(t, receipt)
	if receipt.ThreadRef != childRef {
		t.Fatalf("receipt thread ref = %q, want %q", receipt.ThreadRef, childRef)
	}

	summary, err := client.ThreadActivityRead(t.Context(), appwire.SessionActivityReadParams{Ref: childRef})
	if err != nil {
		t.Fatalf("evener/thread/activity/read on child ref %q: %v (code %d)", childRef, err, wireErrorCode(t, err))
	}
	context := summary.Context
	if !context.AncestryKnown {
		t.Fatalf("child ref context reports unproven ancestry: %+v", context)
	}
	if context.Ref != childRef {
		t.Fatalf("child ref context = %+v, want the addressed ref %q", context, childRef)
	}
	if context.RootRef != entry.WorkspaceRef {
		t.Fatalf("child ref root = %q, want the owning root %q", context.RootRef, entry.WorkspaceRef)
	}
	if context.DelegateID != receipt.ChildID {
		t.Fatalf("child ref delegate id = %q, want %q", context.DelegateID, receipt.ChildID)
	}
	if context.ParentRef != entry.WorkspaceRef {
		t.Fatalf("child ref parent = %q, want the root %q", context.ParentRef, entry.WorkspaceRef)
	}
	if len(context.Ancestors) == 0 {
		t.Fatalf("child ref context carries no ancestors: %+v", context)
	}
	if !slices.ContainsFunc(context.Ancestors, func(ancestor appwire.SessionActivityAncestor) bool {
		return ancestor.Ref == entry.WorkspaceRef
	}) {
		t.Fatalf("child ref ancestors = %+v, want the root %q", context.Ancestors, entry.WorkspaceRef)
	}
}

// TestServeACPDelegationRootPublishesChildActivity pins that a child state
// transition reaches subscribers of the parent root as both a delegate
// projection update and a scoped activity invalidation, and that the child's
// own live history streams through the same root.
func TestServeACPDelegationRootPublishesChildActivity(t *testing.T) {
	client, entry, session, cancelHeld := openDelegationActivityRoot(t, "echo-brief")
	defer cancelHeld()
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef, Subscribe: true}); err != nil {
		t.Fatalf("subscribe the delegation root: %v", err)
	}
	receipt := startActivityDelegation(t, session)
	waitDelegationSettled(t, session, 20, receipt.Run)

	seen := awaitActivityNotifications(t, client, appwire.NotifyEvenerDelegateUpdated, appwire.NotifyEvenerThreadActivityChanged)

	var delegate appwire.EvenerDelegateParams
	if err := json.Unmarshal(seen[appwire.NotifyEvenerDelegateUpdated], &delegate); err != nil {
		t.Fatalf("decode %s: %v", appwire.NotifyEvenerDelegateUpdated, err)
	}
	if delegate.Ref != entry.WorkspaceRef || delegate.ThreadID != entry.SessionID {
		t.Fatalf("delegate update addressed to %+v, want the root %q", delegate, entry.WorkspaceRef)
	}
	if delegate.Delegate.DelegateID != receipt.ChildID {
		t.Fatalf("delegate update names %q, want %q", delegate.Delegate.DelegateID, receipt.ChildID)
	}

	var changed appwire.SessionActivityChangedParams
	if err := json.Unmarshal(seen[appwire.NotifyEvenerThreadActivityChanged], &changed); err != nil {
		t.Fatalf("decode %s: %v", appwire.NotifyEvenerThreadActivityChanged, err)
	}
	if changed.Ref != entry.WorkspaceRef || changed.ThreadID != entry.SessionID {
		t.Fatalf("activity invalidation addressed to %+v, want the root %q", changed, entry.WorkspaceRef)
	}
	if len(changed.Resources) != 2 ||
		!slices.Contains(changed.Resources, appwire.SessionActivityResourceSummary) ||
		!slices.Contains(changed.Resources, appwire.SessionActivityResourceDelegates) {
		t.Fatalf("activity invalidation resources = %v, want summary and delegates", changed.Resources)
	}
}

// TestServeACPDelegationRootStreamsChildHistory pins that a subscriber of the
// child's ref receives the child's live history updates after a follow-up run.
func TestServeACPDelegationRootStreamsChildHistory(t *testing.T) {
	client, _, session, cancelHeld := openDelegationActivityRoot(t, "echo-brief")
	defer cancelHeld()
	receipt := startActivityDelegation(t, session)
	waitDelegationSettled(t, session, 20, receipt.Run)
	childRef := "local:" + delegationChildSessionID(t, receipt)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: childRef, Subscribe: true}); err != nil {
		t.Fatalf("subscribe child ref %q: %v (code %d)", childRef, err, wireErrorCode(t, err))
	}

	sendDelegation(t, session, 30, map[string]any{
		"child_id":   receipt.ChildID,
		"after_run":  receipt.Run,
		"brief":      "follow the activity pins",
		"request_id": "req-activity-2",
	})

	seen := awaitActivityNotifications(t, client, appwire.NotifyHistoryUpdated)
	var updated appwire.HistoryUpdatedParams
	if err := json.Unmarshal(seen[appwire.NotifyHistoryUpdated], &updated); err != nil {
		t.Fatalf("decode %s: %v", appwire.NotifyHistoryUpdated, err)
	}
	if updated.Ref != childRef {
		t.Fatalf("child history update ref = %q, want %q", updated.Ref, childRef)
	}
	if updated.ThreadID != delegationChildSessionID(t, receipt) {
		t.Fatalf("child history update thread = %q, want the child session", updated.ThreadID)
	}
}

// TestServeACPDelegationActivitySummaryReflectsSettlement pins that a live ACP
// root's evener/thread/activity/read updates its delegate counts after a child
// transitions from running to settled even when the retained activity index
// was warmed while the child was running.
func TestServeACPDelegationActivitySummaryReflectsSettlement(t *testing.T) {
	const harnessID = "child-activity-settle"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "summary-child",
		"brief": "hold until stopped", "request_id": "req-summary-settle-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	// Warm the retained activity index while the child is still running.
	if _, err := client.ThreadDelegatesList(f.ctx, appwire.SessionActivityListParams{Ref: entry.WorkspaceRef}); err != nil {
		t.Fatalf("warm delegates/list while running: %v", err)
	}
	runningSummary, err := client.ThreadActivityRead(f.ctx, appwire.SessionActivityReadParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("activity/read while running: %v", err)
	}
	if !runningSummary.Delegates.Known || runningSummary.Delegates.Total != 1 || runningSummary.Delegates.Active != 1 {
		t.Fatalf("running summary delegates = %+v, want known total=1 active=1", runningSummary.Delegates)
	}
	if prefix := runningSummary.ActiveDelegatePrefix; prefix != nil {
		t.Errorf("live ACP counts carry a retained active prefix of %d", *prefix)
	}

	// Stop the child so its run settles on disk, then read activity/read
	// BEFORE any new delegates/list call.
	stopDelegationChild(t, f, client, entry.WorkspaceRef, child.ChildID)
	settledSummary, err := client.ThreadActivityRead(f.ctx, appwire.SessionActivityReadParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatalf("activity/read after settlement: %v", err)
	}
	if !settledSummary.Delegates.Known || settledSummary.Delegates.Total != 1 || settledSummary.Delegates.Active != 0 {
		t.Fatalf("settled summary delegates = %+v, want known total=1 active=0", settledSummary.Delegates)
	}
	if prefix := settledSummary.ActiveDelegatePrefix; prefix == nil || *prefix != 0 {
		t.Fatal("settled ACP summary must report an empty active prefix")
	}
}

// threadListRootTally returns the root row's subagent tally as thread/list
// publishes it, asserting the root is the row being read.
func threadListRootTally(t *testing.T, client *appwire.Client, ref string) *appwire.SubagentTally {
	t.Helper()
	list, err := client.ThreadList(t.Context(), appwire.ThreadListParams{StatusOnly: true})
	if err != nil {
		t.Fatalf("thread/list on an ACP delegation root: %v (code %d)", err, wireErrorCode(t, err))
	}
	if len(list.Data) == 0 || list.Data[0].Evener.Ref != ref {
		t.Fatalf("thread/list rows = %+v, want the root %q first", list.Data, ref)
	}
	return list.Data[0].Evener.Subagents
}

// settleParentTurnThroughPermission resolves the fixture's pending vendor
// permission so the named parent turn finishes normally, leaving any child it
// admitted running.
func settleParentTurnThroughPermission(t *testing.T, client *appwire.Client, entry rendezvous.Entry, turnID string) {
	t.Helper()
	var card appwire.ACPPermission
	testwait.Until(t, "the vendor's permission request", func() bool {
		page, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
		if err != nil || len(page.Thread.Evener.PendingACPPermissions) != 1 {
			return false
		}
		card = page.Thread.Evener.PendingACPPermissions[0]
		return true
	})
	var allow appwire.ACPPermissionOption
	for _, option := range card.Options {
		if option.Kind == "allow_once" {
			allow = option
		}
	}
	if allow.OptionID == "" {
		t.Fatalf("the parent permission offers no allow_once option: %+v", card.Options)
	}
	if err := client.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve, appwire.ACPPermissionResolveParams{
		Ref: entry.WorkspaceRef, RequestID: card.RequestID, OptionID: allow.OptionID,
	}, &appwire.EmptyResponse{}); err != nil {
		t.Fatalf("resolve the parent permission: %v", err)
	}
	testwait.Until(t, "the parent turn to finish", func() bool {
		page, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
			Ref:          entry.WorkspaceRef,
			IncludeTurns: true,
			ItemsView:    string(appwire.TurnItemsViewFull),
		})
		if err != nil {
			return false
		}
		for _, turn := range page.Thread.Turns {
			if turn.ID == turnID && turn.Status == appwire.TurnStatusCompleted {
				return true
			}
		}
		return false
	})
}

// TestServeACPDelegationActivityListReportsRunningChild pins that thread/list
// publishes the root's running child after the parent's own turn ends: the
// rail row must not look idle for the rest of a delegated run.
func TestServeACPDelegationActivityListReportsRunningChild(t *testing.T) {
	const harnessID = "child-tally-live"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	parentTurn, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "tally-permission-parent",
		Input:              []appwire.InputItem{{Type: "text", Text: "permission"}},
	})
	if err != nil {
		t.Fatalf("start the parent turn: %v", err)
	}

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "tally-child",
		"brief": "hold until stopped", "request_id": "req-tally-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	// Finish an ordinary parent turn while the child keeps working, so the
	// root row is idle and only the tally can say a child is still running.
	settleParentTurnThroughPermission(t, client, entry, parentTurn.Turn.ID)
	if running := threadListRootTally(t, client, entry.WorkspaceRef); running == nil ||
		running.Running != 1 || running.Failed != 0 || running.Done != 0 {
		t.Fatalf("root subagents tally while the parent is idle and the child runs = %+v, want running=1", running)
	}

	stopDelegationChild(t, f, client, entry.WorkspaceRef, child.ChildID)
	if settled := threadListRootTally(t, client, entry.WorkspaceRef); settled == nil ||
		settled.Running != 0 || settled.Failed != 0 || settled.Done != 1 {
		t.Fatalf("root subagents tally after the child settled = %+v, want done=1", settled)
	}
}

// TestServeACPDelegationRunningReadOmitsUnsettledFields pins the running read's
// wire shape: outcome, reason, text, truncated and next_cursor are omitted
// until the run settles, so a running report never carries zero-valued fields.
func TestServeACPDelegationRunningReadOmitsUnsettledFields(t *testing.T) {
	const harnessID = "child-read-shape"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "block") +
		fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "read-shape",
		"brief": "stay inside the run", "request_id": "req-read-shape-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	raw := delegationToolCall(t, session, 20, "delegate_read", map[string]any{"run": child.Run})
	var result struct {
		StructuredContent map[string]json.RawMessage `json:"structuredContent"` //nolint:tagliatelle // the MCP tool result wire field is camelCase
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("delegate_read result does not decode: %v (raw %s)", err, raw)
	}
	for _, key := range []string{"outcome", "reason", "text", "truncated", "next_cursor"} {
		if _, present := result.StructuredContent[key]; present {
			t.Fatalf("running delegate_read answer carries the unsettled field %q (answer %s)", key, raw)
		}
	}
	var phase string
	if err := json.Unmarshal(result.StructuredContent["phase"], &phase); err != nil {
		t.Fatalf("running delegate_read answer has no phase: %v (raw %s)", err, raw)
	}
	if phase != string(appwire.DelegatePhaseRunning) {
		t.Fatalf("running delegate_read phase = %q, want %q", phase, appwire.DelegatePhaseRunning)
	}
}

// waitDelegationSettledWithin polls one run until it settles or the budget
// expires, so a breach case that never settles fails with its last phase rather
// than hanging the suite.
func waitDelegationSettledWithin(t *testing.T, session *mcpSession, id int, run string, budget time.Duration) delegationReadResult {
	t.Helper()
	deadline := time.Now().Add(budget)
	next := id
	seen := ""
	for {
		next++
		read := readDelegationRun(t, session, next, run, "", 5000)
		if read.Outcome != "" {
			return read
		}
		seen = fmt.Sprintf("phase %q outcome %q", read.Phase, read.Outcome)
		if time.Now().After(deadline) {
			t.Fatalf("the run %s never settled within %s: %s", run, budget, seen)
		}
	}
}

// TestServeACPDelegationObservedActivityBreachCancels pins the observed-activity
// ceiling: a child that emits one tool call past the cap is cancelled through
// the grace path (the child sees session/cancel and answers), and the run
// settles cancelled with observed_activity_limit.
func TestServeACPDelegationObservedActivityBreachCancels(t *testing.T) {
	const harnessID = "child-tool-breach"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, recordDir, "tool-call-breach") +
		"\n[mcp.fixture]\nchildren = [\"" + harnessID + "\"]\n")
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "breach",
		"brief": "emit one tool call too many", "request_id": "req-tool-breach-1",
	})
	// The child observes the cancel notification and answers it: a SIGKILL
	// would leave neither record.
	waitDelegationChildRecord(t, recordDir, "cancel-seen.json")

	settled := waitDelegationSettledWithin(t, session, 20, receipt.Run, 20*time.Second)
	if settled.Outcome != string(appwire.DelegateOutcomeCancelled) {
		t.Fatalf("observed-activity breach outcome = %q, want %q (report %+v)",
			settled.Outcome, appwire.DelegateOutcomeCancelled, settled)
	}
	if settled.Reason != "observed_activity_limit" {
		t.Fatalf("observed-activity breach reason = %q, want %q", settled.Reason, "observed_activity_limit")
	}
	if settled.Outcome == string(appwire.DelegateOutcomeCompleted) {
		t.Fatalf("observed-activity breach settled completed, want a cancelled run")
	}
}

// TestServeACPDelegationItemLimitBreachFails pins the item-size ceiling: one
// observation past the limit settles the run failed/unavailable, never
// cancelled and never completed.
func TestServeACPDelegationItemLimitBreachFails(t *testing.T) {
	const harnessID = "child-item-breach"
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer") +
		f.delegationChildHarness(harnessID, t.TempDir(), "item-limit-breach") +
		"\n[mcp.fixture]\nchildren = [\"" + harnessID + "\"]\n")
	_, _, session, closeDelegationRoot := bootDelegationRoot(t, f)
	defer closeDelegationRoot()

	receipt := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "item-breach",
		"brief": "emit one observation too large", "request_id": "req-item-breach-1",
	})
	settled := waitDelegationSettledWithin(t, session, 20, receipt.Run, 20*time.Second)
	if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
		t.Fatalf("item-limit breach outcome = %q, want %q (report %+v)",
			settled.Outcome, appwire.DelegateOutcomeFailed, settled)
	}
	if settled.Reason != "unavailable" {
		t.Fatalf("item-limit breach reason = %q, want %q", settled.Reason, "unavailable")
	}
	for _, forbidden := range []appwire.DelegateOutcome{appwire.DelegateOutcomeCancelled, appwire.DelegateOutcomeCompleted} {
		if settled.Outcome == string(forbidden) {
			t.Fatalf("item-limit breach settled %q, want failed/unavailable", settled.Outcome)
		}
	}
}

// TestACPUpdatesBreachLatchFreezesObservation pins the latch the child observer
// shares: a breach short-circuits later observations to nil, the rows captured
// before it still reach the store through Flush, and an injected store failure
// is returned as itself instead of being masked by the latch.
func TestACPUpdatesBreachLatchFreezesObservation(t *testing.T) {
	var rows []schema.Turn
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(_ string, row schema.Turn) error {
		rows = append(rows, row)
		return nil
	})
	for n := range acpPendingCalls - 1 {
		if err := p.Apply(acp.StartToolCall(acp.ToolCallId(fmt.Sprintf("held-%d", n)), "read")); err != nil {
			t.Fatalf("pre-breach call %d: %v", n, err)
		}
	}
	if err := p.Apply(acp.StartToolCall("kept-before-breach", "read")); err != nil {
		t.Fatalf("the call before the breach: %v", err)
	}
	if err := p.Apply(acp.StartToolCall("overflow-latch", "read")); !errors.Is(err, errACPItemLimit) {
		t.Fatalf("the breaching call error = %v, want errACPItemLimit", err)
	}
	if err := p.Apply(acp.StartToolCall("after-breach", "read")); err != nil {
		t.Fatalf("observations after the breach = %v, want the latch to drop them", err)
	}
	if err := p.Apply(acp.UpdateAgentMessageText("after-breach-text")); err != nil {
		t.Fatalf("text after the breach = %v, want the latch to drop it", err)
	}
	if err := p.Flush(); err != nil {
		t.Fatalf("Flush after the breach = %v, want the captured rows preserved", err)
	}
	if len(rows) == 0 {
		t.Fatalf("Flush handed the store no rows captured before the breach")
	}
	kept := false
	for _, row := range rows {
		if tool := row.Message.Content[0].ToolCall; tool != nil {
			if tool.ID == "kept-before-breach" {
				kept = true
			}
			if tool.ID == "after-breach" || tool.ID == "overflow-latch" {
				t.Fatalf("a post-breach tool call reached the store: %+v", tool)
			}
		}
		if strings.Contains(row.Message.Text(), "after-breach-text") {
			t.Fatalf("post-breach text reached the store: %q", row.Message.Text())
		}
	}
	if !kept {
		t.Fatalf("the call captured before the breach never reached the store through Flush")
	}
}

// TestACPUpdatesStoreFailureStaysLoud pins that the latch never swallows an
// injected store failure: the error returned is the store's own cause.
func TestACPUpdatesStoreFailureStaysLoud(t *testing.T) {
	cause := errors.New("store write failed")
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(string, schema.Turn) error { return cause })
	if err := p.Apply(acp.UpdateAgentMessageText("partial")); err != nil {
		t.Fatalf("the first segment: %v", err)
	}
	err := p.Apply(acp.UpdateAgentMessageText(strings.Repeat("a", 4<<20)))
	if !errors.Is(err, cause) {
		t.Fatalf("segment write error = %v, want the injected store failure", err)
	}
	if errors.Is(err, errACPItemLimit) {
		t.Fatalf("the latch masked the store failure as errACPItemLimit")
	}
	if err := p.Flush(); !errors.Is(err, cause) {
		t.Fatalf("flush error = %v, want the injected store failure", err)
	}
}

// TestACPDelegateObserverSynchronizesUpdateAndFlush pins that concurrent
// session notifications arriving on the ACP reader goroutine do not race with
// the run goroutine detaching and flushing acpUpdates at settlement.
func TestACPDelegateObserverSynchronizesUpdateAndFlush(t *testing.T) {
	t.Parallel()
	var (
		mu   sync.Mutex
		rows int
	)
	updates := newACPUpdates("turn-race", func(events.SessionEvent) {}, func(string, schema.Turn) error {
		mu.Lock()
		rows++
		mu.Unlock()
		return nil
	})
	capture := newACPTrailingText()
	breach := make(chan acpBreach, 1)
	observer := &acpDelegateObserver{}
	observer.begin(capture, updates, breach)

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 200 {
			_ = observer.Update(context.Background(), acp.SessionNotification{
				Update: acp.UpdateAgentMessageText("chunk"),
			})
			if i == 10 {
				close(done)
			}
		}
	})
	<-done
	if err := updates.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	wg.Wait()
}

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
