//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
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
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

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
	params := appwire.ACPPermissionResolveParams{Ref: entry.WorkspaceRef, RequestID: card.RequestID, OptionID: allow.OptionID}
	if err := client.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve, params, &appwire.EmptyResponse{}); err == nil {
		t.Fatal("parent permission resolved without human proof")
	}
	pendingPage, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
	if err != nil || len(pendingPage.Thread.Evener.PendingACPPermissions) != 1 || pendingPage.Thread.Evener.PendingACPPermissions[0].RequestID != card.RequestID {
		t.Fatalf("no-proof decision did not leave the same parent permission pending: %+v, %v", pendingPage.Thread.Evener.PendingACPPermissions, err)
	}
	params.ActorProof = bindVerifiedHuman(t.Context(), t, client, entry)
	if err := client.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve, params, &appwire.EmptyResponse{}); err != nil {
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
