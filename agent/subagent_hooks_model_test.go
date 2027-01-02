package agent

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/appprojector"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// subagentStartChildRequests counts the provider requests the child made. A
// stopped launch must never produce one.
func subagentStartChildRequests(adapter *agenttest.ScriptedAdapter, childID string) int {
	count := 0
	for _, request := range adapter.Requests() {
		if request.SessionID == childID {
			count++
		}
	}
	return count
}

// TestSubagentStart_ContinueFalseStopsTheChildRun proves Claude's
// "continue:false stops processing entirely": the child never launches, so it
// makes no model request; the run still settles once (done closes), the
// senders barrier is released, the delegate tool call returns normally, and the
// reason reaches the operator.
func TestSubagentStart_ContinueFalseStopsTheChildRun(t *testing.T) {
	const stopReason = "SUBAGENT-START-STOPPED-BY-HOOK"
	fixture := newSubagentStartFixture(t, subagentStartHookSpec{
		command: `printf '%s' '{"continue":false,"stopReason":"` + stopReason + `"}'`,
	})
	warnings := collectSubagentStartWarnings(fixture.root)

	created := fixture.createDelegateThroughTheTool(t)
	sub := fixture.waitForChildRunComplete(t, created.ChildSessionID)

	if got := subagentStartChildRequests(fixture.adapter, created.ChildSessionID); got != 0 {
		t.Fatalf("a continue:false launch made %d model requests, want zero", got)
	}
	sub.mu.Lock()
	status, result := sub.status, sub.result
	sub.mu.Unlock()
	if status != SubagentCompleted || result != stopReason {
		t.Fatalf("stopped child settled as %q/%q, want %q/%q", status, result, SubagentCompleted, stopReason)
	}
	testwait.Until(t, "the stopped reason to reach the operator", func() bool {
		for _, warning := range warnings.snapshot() {
			if strings.Contains(warning.Message, stopReason) {
				return true
			}
		}
		return false
	})
	// done is closed and the senders barrier is released; waiting on a closed
	// channel twice must not panic, and Close (registered by newSession) joins
	// the barrier. A second run on the settled child proves it is still usable.
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	default:
		t.Fatal("sub.done was not closed for a hook-stopped launch")
	}
	relaunchDelegateThroughSend(t, fixture.root, created.DelegateID, "assignment after a hook stop")
	fixture.waitForChildRunComplete(t, created.ChildSessionID)
}

// TestSubagentStart_FailedHookLeavesTheChildRunning proves a SubagentStart hook
// that exits 2 does not fail the spawn: the child's first request happens and
// the operator got its one summarized line.
func TestSubagentStart_FailedHookLeavesTheChildRunning(t *testing.T) {
	fixture := newSubagentStartFixture(t, subagentStartHookSpec{
		command: `echo "spawn warning" >&2; exit 2`,
	})
	warnings := collectSubagentStartWarnings(fixture.root)
	created := fixture.createDelegateThroughTheTool(t)

	firstRequestFor(t, fixture.adapter, created.ChildSessionID)
	testwait.Until(t, "the failed-hook warning", func() bool {
		for _, warning := range warnings.snapshot() {
			// The line names the event, the hook's configured identity, the exit
			// code, and the first line of its stderr — one operator line, never
			// the child's model context.
			message := warning.Message
			if strings.Contains(message, "SubagentStart") &&
				strings.Contains(message, "spawn warning") &&
				!strings.Contains(message, "\n") {
				return true
			}
		}
		return false
	})
	if got := subagentStartChildRequests(fixture.adapter, created.ChildSessionID); got == 0 {
		t.Fatal("an exit-2 SubagentStart hook stopped the child from running")
	}
}

// TestSubagentStart_DecisionBlockLeavesTheChildRunning pins Claude's contract
// that SubagentStart has no decision control: a decision:"block" has no meaning
// here and must not stop the child.
func TestSubagentStart_DecisionBlockLeavesTheChildRunning(t *testing.T) {
	fixture := newSubagentStartFixture(t, subagentStartHookSpec{
		command: `printf '%s' '{"decision":"block","reason":"no spawn"}'`,
	})
	created := fixture.createDelegateThroughTheTool(t)
	firstRequestFor(t, fixture.adapter, created.ChildSessionID)

	sub := fixture.waitForChildRunComplete(t, created.ChildSessionID)
	sub.mu.Lock()
	status := sub.status
	sub.mu.Unlock()
	if status != SubagentCompleted {
		t.Fatalf("child status = %q, want the block decision ignored", status)
	}
	if got := subagentStartChildRequests(fixture.adapter, created.ChildSessionID); got == 0 {
		t.Fatal("a decision:block SubagentStart hook stopped the child from running")
	}
}

// TestSubagentStart_TwoHooksInOneLaunchDeliverOneCopy proves the same-launch
// dedupe: two hooks returning identical additionalContext produce one steering
// turn, because neither is in history when the other delivers.
func TestSubagentStart_TwoHooksInOneLaunchDeliverOneCopy(t *testing.T) {
	fixture := newSubagentStartFixture(t, subagentStartHookSpec{}, subagentStartHookSpec{})
	created := fixture.createDelegateThroughTheTool(t)
	request := firstRequestFor(t, fixture.adapter, created.ChildSessionID)
	if !strings.Contains(requestText(request), subagentStartSentinel) {
		t.Fatal("the child's first request omitted the hook context")
	}
	fixture.waitForChildRunComplete(t, created.ChildSessionID)

	child := fixture.root.getSub(created.ChildSessionID)
	if child == nil || child.sess == nil {
		t.Fatalf("delegate child %q is not retained", created.ChildSessionID)
	}
	if count, wrapped := subagentStartHookContextTurns(child.sess); count != 1 || !wrapped {
		t.Fatalf("child hook-context turns = %d (wrapped=%v), want one copy for two identical hooks", count, wrapped)
	}
}

// TestSubagentStart_ReinjectsAfterTheCopyIsCompactedAway proves the dedupe's
// other half: a real compaction folds the child's history and drops the copy, so
// the next launch delivers it again.
func TestSubagentStart_ReinjectsAfterTheCopyIsCompactedAway(t *testing.T) {
	fixture := newSubagentStartFixture(t)
	created := fixture.createDelegateThroughTheTool(t)
	sub := fixture.waitForChildRunComplete(t, created.ChildSessionID)
	child := sub.sess

	if count, _ := subagentStartHookContextTurns(child); count != 1 {
		t.Fatalf("the child held %d hook-context copies before compaction, want one", count)
	}
	// A compaction preserves its most recent turns verbatim, so the steer must be
	// older than that tail for a real fold to drop it.
	for i := range 10 {
		child.appendTurn(schema.TurnUserInput, llm.User("filler assignment "+strconv.Itoa(i)))
	}
	if err := child.Compact(context.Background()); err != nil {
		t.Fatalf("compact the child: %v", err)
	}
	if count, _ := subagentStartHookContextTurns(child); count != 0 {
		t.Fatalf("the child still holds %d hook-context copies after compaction, want none", count)
	}

	relaunchDelegateThroughSend(t, fixture.root, created.DelegateID, "second assignment")
	fixture.waitForChildRunComplete(t, created.ChildSessionID)

	if count, wrapped := subagentStartHookContextTurns(child); count != 1 || !wrapped {
		t.Fatalf("child hook-context turns after re-injection = %d (wrapped=%v), want one re-delivered copy", count, wrapped)
	}
	// The re-delivered copy reached the model, not just history: the second run's
	// request carries the sentinel.
	requests := fixture.adapter.Requests()
	if got := requests[len(requests)-1]; !strings.Contains(requestText(got), subagentStartSentinel) {
		t.Fatalf("the post-compaction request omitted the re-injected context:\n%s", requestText(got))
	}
}

// TestSubagentStart_StoppedLaunchStillRearmsPendingAttention proves the stop
// path shares subagent.run's finalize tail: attention the child's transcript
// still owes is re-armed on the owning delegate's controller, so a hook-stopped
// launch cannot strand a wake the parent would never drive.
func TestSubagentStart_StoppedLaunchStillRearmsPendingAttention(t *testing.T) {
	const (
		stopReason = "SUBAGENT-START-STOPPED-WITH-ATTENTION"
		attention  = "watch:subagent-start-stop:1"
	)
	fixture := newSubagentStartFixture(t, subagentStartHookSpec{
		command: `printf '%s' '{"continue":false,"stopReason":"` + stopReason + `"}'`,
	})
	created := fixture.createDelegateThroughTheTool(t)
	sub := fixture.waitForChildRunComplete(t, created.ChildSessionID)
	child := sub.sess
	owner := child.owningDelegateID
	if owner == "" {
		t.Fatal("the delegate child carries no owning delegate id")
	}

	// The row must be pending while the stopped run finalizes. The launch is
	// hook-stopped, so it never reaches the model and cannot present the row;
	// appending it here is what the finalize tail then has to recover.
	appended, appendErr := child.appendDelegateNotificationDurably(attention, "owed attention content")
	if appendErr != nil || !appended {
		t.Fatalf("append pending attention = appended:%t err:%v", appended, appendErr)
	}
	if pending, err := child.pendingDelegateAttentionIDs(); err != nil || len(pending) == 0 {
		t.Fatalf("the appended row is not pending: %v err=%v", pending, err)
	}

	// delegate_send is the stable launch path: its run carries a lease, which is
	// what selects the controller-owning half of the finalize tail.
	outcome := (delegateRuntime{owner: fixture.root}).send(context.Background(), created.DelegateID, "assignment that the hook stops", 60_000)
	if outcome.result.Err != nil {
		t.Fatalf("stopped delegate_send: %v", outcome.result.Err)
	}
	if outcome.commit != nil {
		abortUnpersistedDelegateOutcome(t, outcome)
	}

	// finalizeRun re-arms the remaining attention and THEN closes done, so
	// waiting on done orders the assertion after the work instead of racing a
	// poll against a tail on a loaded host.
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for the hook-stopped run to finalize")
	}
	fixture.root.delegateController.mu.Lock()
	_, armed := fixture.root.delegateController.delegateAttentionWakeIDsLocked(owner)[attention]
	fixture.root.delegateController.mu.Unlock()
	if armed {
		return
	}
	// Not re-armed under the original identity. That is a legitimate outcome:
	// the tail may have reopened the row, which re-delivers it under a fresh
	// identity, or the stopped run may have presented it. What must hold either
	// way is that the report is not stranded: it is armed on the controller
	// under some identity, or a row for it is still pending for recovery.
	pend, pendErr := child.pendingDelegateAttentionIDs()
	if pendErr != nil {
		t.Fatalf("inspect the child's pending attention: %v", pendErr)
	}
	// Two outcomes are legitimate and which one occurs depends on whether the
	// stopped run presented the row before the tail ran: the row is presented
	// and gone, or it survives under a reopened identity for a later event.
	// Either way it must not be stranded, and the stopped child must never have
	// reached the model.
	presented := len(pend) == 0
	if presented {
		if got := subagentStartChildRequests(fixture.adapter, created.ChildSessionID); got != 0 {
			t.Fatalf("a hook-stopped child made %d model requests, want zero", got)
		}
		return
	}
	reopened := false
	for _, id := range pend {
		if strings.HasPrefix(id, attention+"/reopened/") {
			reopened = true
			break
		}
	}
	if !reopened {
		t.Fatalf("the row is neither re-armed nor presented: pending=%v", pend)
	}
	// The hook stops every launch, so the child never reached the model at all;
	// the re-arm above is the finalize tail's work on a run that did.
	if got := subagentStartChildRequests(fixture.adapter, created.ChildSessionID); got != 0 {
		t.Fatalf("a hook-stopped child made %d model requests, want zero", got)
	}
}

// settledDelegateAggregate returns a copy of the controller's durable record for
// one delegate, so a test can read the parent-visible outcome and packet without
// holding the controller lock.
func settledDelegateAggregate(t *testing.T, root *Session, delegateID string) delegatestore.Aggregate {
	t.Helper()
	if root.delegateController == nil {
		t.Fatal("the root has no delegate controller")
	}
	root.delegateController.mu.Lock()
	defer root.delegateController.mu.Unlock()
	aggregate := root.delegateController.durable[delegateID]
	if aggregate == nil {
		t.Fatalf("delegate %q has no durable aggregate", delegateID)
	}
	return *aggregate
}

// hookStopSpec is a SubagentStart hook that stops the launch with stopReason
// while marker exists. A test that needs an unstopped first run creates the
// marker afterwards.
func hookStopSpec(stopReason, marker string) subagentStartHookSpec {
	return subagentStartHookSpec{command: `if [ -e ` + shellquote.Literal(marker) + ` ]; then printf '%s' '{"continue":false,"stopReason":"` + stopReason + `"}'; fi`}
}

// TestSubagentStart_ContinueFalsePublishesACompletedResult proves the durable
// outcome and the parent-visible packet agree with the local status on a stopped
// first launch: Completed, and the packet's message is the hook's stop reason.
// Before the fix the packet was terminal_error/ended_without_report while the
// local status said SubagentCompleted.
func TestSubagentStart_ContinueFalsePublishesACompletedResult(t *testing.T) {
	const stopReason = "SUBAGENT-START-STOP-RESULT"
	fixture := newSubagentStartFixture(t, subagentStartHookSpec{
		command: `printf '%s' '{"continue":false,"stopReason":"` + stopReason + `"}'`,
	})
	created := fixture.createDelegateThroughTheTool(t)
	fixture.waitForChildRunComplete(t, created.ChildSessionID)

	aggregate := settledDelegateAggregate(t, fixture.root, created.DelegateID)
	if aggregate.LatestOutcome == nil {
		t.Fatal("the stopped run recorded no outcome")
	}
	if got := aggregate.LatestOutcome.Status; got != delegatestore.OutcomeCompleted {
		t.Errorf("durable outcome = %q, want %q: the local status says the run completed",
			got, delegatestore.OutcomeCompleted)
	}
	if got := aggregate.LatestOutcome.Reason; got != "" {
		t.Errorf("durable outcome reason = %q, want empty for a completed run", got)
	}
	if aggregate.LatestPacket == nil {
		t.Fatal("the stopped run recorded no terminal packet")
	}
	if got := aggregate.LatestPacket.Kind; got != delegatestore.PacketReported {
		t.Errorf("packet kind = %q, want %q", got, delegatestore.PacketReported)
	}
	var message string
	if err := json.Unmarshal(aggregate.LatestPacket.Message, &message); err != nil {
		t.Fatalf("decode packet message: %v (%s)", err, aggregate.LatestPacket.Message)
	}
	if message != stopReason {
		t.Errorf("packet message = %q, want the hook's stop reason %q", message, stopReason)
	}
}

// TestSubagentStart_ContinueFalseOnAResumedChildReportsTheStopReason proves a
// stopped SECOND launch reports the hook's reason, not the first run's reply. The
// child already communicated on run one, so a finish built from the child's
// communicate state would overwrite inputs.result with that stale reply.
func TestSubagentStart_ContinueFalseOnAResumedChildReportsTheStopReason(t *testing.T) {
	const (
		firstReply = "FIRST-RUN-REPLY"
		stopReason = "SECOND-LAUNCH-STOPPED"
	)
	marker := filepath.Join(t.TempDir(), "stop-second-launch")
	fixture := newSubagentStartFixtureWithResponder(t, func(llm.Request) llm.Response {
		return agenttest.CommunicateResponse(true, firstReply)
	}, hookStopSpec(stopReason, marker))

	created := fixture.createDelegateThroughTheTool(t)
	fixture.waitForChildRunComplete(t, created.ChildSessionID)
	first := settledDelegateAggregate(t, fixture.root, created.DelegateID)
	if first.LatestPacket == nil || first.LatestOutcome == nil {
		t.Fatal("setup: the first run recorded no outcome/packet")
	}
	var firstMessage string
	if err := json.Unmarshal(first.LatestPacket.Message, &firstMessage); err != nil {
		t.Fatalf("decode first packet message: %v", err)
	}
	if firstMessage != firstReply {
		t.Fatalf("setup: first run's packet = %q, want its communicate reply %q", firstMessage, firstReply)
	}
	// The child keeps comm.called set, which is what makes the stale report reach
	// the second launch's finish builder.
	if reply, called := fixture.root.getSub(created.ChildSessionID).sess.communicatedReply(); !called || reply != firstReply {
		t.Fatalf("setup: child communicate state = %q (called=%v), want the first run's report", reply, called)
	}

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatalf("write stop marker: %v", err)
	}
	outcome := (delegateRuntime{owner: fixture.root}).send(context.Background(), created.DelegateID, "second assignment", 60_000)
	if outcome.result.Err != nil {
		t.Fatalf("stopped delegate_send: %v", outcome.result.Err)
	}
	if outcome.commit != nil {
		abortUnpersistedDelegateOutcome(t, outcome)
	}

	if got := string(outcome.result.Status); got != "completed" {
		t.Errorf("parent's delegate result status = %q, want completed", got)
	}
	if outcome.result.Output != stopReason {
		t.Errorf("parent's delegate result = %q, want the hook's stop reason %q", outcome.result.Output, stopReason)
	}
	second := settledDelegateAggregate(t, fixture.root, created.DelegateID)
	if second.LatestPacket == nil || second.LatestOutcome == nil {
		t.Fatal("the second launch recorded no outcome/packet")
	}
	var secondMessage string
	if err := json.Unmarshal(second.LatestPacket.Message, &secondMessage); err != nil {
		t.Fatalf("decode second packet message: %v", err)
	}
	if secondMessage != stopReason {
		t.Errorf("durable packet message = %q, want the stop reason %q (not the first run's reply)", secondMessage, stopReason)
	}
	if got := second.LatestOutcome.Status; got != delegatestore.OutcomeCompleted {
		t.Errorf("durable outcome = %q, want completed", got)
	}
}

// relaunchDelegateThroughSend starts another run on a settled delegate through
// delegate_send and waits for that run's result, so the caller sees the hook
// side effects of a launch on a child that already ran once.
func relaunchDelegateThroughSend(t *testing.T, root *Session, delegateID, input string) {
	t.Helper()
	outcome := (delegateRuntime{owner: root}).send(context.Background(), delegateID, input, 60_000)
	if outcome.result.Err != nil {
		t.Fatalf("delegate_send relaunch: %v", outcome.result.Err)
	}
	if outcome.commit != nil {
		abortUnpersistedDelegateOutcome(t, outcome)
	}
}

// TestSubagentStop_HookStopDoesNotOutliveItsRun proves a hook stop is per run.
// A retained child resumed by a later send whose hook allows completion must
// drain like any other run: a hookStopped flag left set would make every later
// run skip its drain and omit the structured report capture.
func TestSubagentStop_HookStopDoesNotOutliveItsRun(t *testing.T) {
	t.Parallel()
	subSess := newSession(t, withSteps(func(llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	}))
	sub := &subagent{id: subSess.id, sess: subSess, status: SubagentRunning}
	sub.hookStopped = true

	cancel := func() {}
	sub.mu.Lock()
	resetSubagentForRunLocked(sub, cancel, subSess.sclock().Now())
	sub.mu.Unlock()

	if sub.hookStoppedRun() {
		t.Error("a new run inherited the previous run's hook stop; its drain and report capture would be skipped")
	}
}

// TestTypedSubagentPolicyKeepsCompactContext pins the policy half of the rule
// ruled 2026-08-06: every subagent can manage its own context-window headroom.
// A typed agent's tools: frontmatter is an allowlist handed to
// Restrict, so any tool it omits is DELETED from the child's
// registry — which used to strip compact_context from every shipped typed
// agent, leaving those children with no way to compact but the automatic one.
func TestTypedSubagentPolicyKeepsCompactContext(t *testing.T) {
	t.Parallel()
	_, allowed, _ := baseSubagentToolPolicy(&plugin.Agent{Tools: []string{"read_file"}}, false)
	if !slices.Contains(allowed, "compact_context") {
		t.Fatalf("typed agent allow-list = %v, want compact_context in it", allowed)
	}
}

// TestSubagentRegistryHasCompactContext is the behavioral half: a prepared
// child session's registry actually serves the tool, for both the untyped
// default surface and a typed agent whose frontmatter never mentions it.
func TestSubagentRegistryHasCompactContext(t *testing.T) {
	t.Parallel()
	for _, agentType := range []string{"", "subagent", "explorer"} {
		s := newMinimalSubagentSurfaceSession(t, bwrapCapableProber(t.TempDir()))
		s.delegationAllowance = 1
		child := prepareSubagentSurfaceSession(t, s, agentType)
		if child.reg.Get("compact_context") == nil {
			t.Errorf("agent_type=%q: child registry has no compact_context", agentType)
		}
		child.Close()
	}
}

// unsandboxedProber reports a host without a usable bwrap, so a child that runs
// a shell in these tests does not depend on the runner having a sandbox wrapper
// (the CI runners have none). home must be absolute: the credential denylist
// anchor needs a resolvable home. BwrapPath points nowhere so an accidental
// wrapper exec fails here too, not only in CI.
func unsandboxedProber(home string) sandbox.Prober {
	return sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/nonexistent/bwrap", BwrapCapable: false}}
}

// TestTypedSubagentPolicyKeepsIntrinsicTools pins the policy half of #2645: a
// typed role's tools: frontmatter is an allowlist handed to
// Restrict, which DELETES every registered tool the list omits.
// A role that never named the job tools (the bundled explorer, the
// coordinator-workflow implementer) used to lose them, so a long foreground
// command promoted to a background job became work the delegate could await
// with nothing, inspect with nothing, and stop with nothing. The intrinsic tools
// are not delegation: a leaf keeps them and gains no reach over its parent's
// jobs.
func TestTypedSubagentPolicyKeepsIntrinsicTools(t *testing.T) {
	t.Parallel()
	for _, canDelegate := range []bool{false, true} {
		_, allowed, _ := baseSubagentToolPolicy(&plugin.Agent{Tools: []string{"read_file"}}, canDelegate)
		for _, want := range intrinsicSubagentTools {
			if !slices.Contains(allowed, want) {
				t.Fatalf("typed agent allow-list (canDelegate=%v) = %v, want %q in it", canDelegate, allowed, want)
			}
		}
	}
}

// TestIntrinsicSubagentToolsAreNotRootOnly guards the two policy sets apart: an
// intrinsic tool that is also root-only would be stripped from a leaf, which is
// exactly the regression #2645 fixed.
func TestIntrinsicSubagentToolsAreNotRootOnly(t *testing.T) {
	t.Parallel()
	for _, name := range intrinsicSubagentTools {
		if slices.Contains(rootOnlySubagentTools(), name) {
			t.Errorf("intrinsic subagent tool %q is also root-only; the sets must be disjoint", name)
		}
	}
}

// TestSubagentRegistryHasIntrinsicTools is the behavioral half: a prepared
// child session's registry actually serves every intrinsic tool, for the
// untyped default surface and for the shaped typed roles from #2645 — the
// bundled explorer and the coordinator-workflow implementer — whose frontmatter
// never mentions the job tools.
func TestSubagentRegistryHasIntrinsicTools(t *testing.T) {
	t.Parallel()
	// Load coordinator-workflow once; only the implementer subtest needs it, but
	// loading per subtest re-parses the plugin from disk four times.
	coordinatorAgents := coordinatorWorkflowPublicAgentsForTest(t)
	for _, agentType := range []string{"", "subagent", "explorer", "implementer"} {
		t.Run(agentType+"/leaf", func(t *testing.T) {
			t.Parallel()
			s := newMinimalSubagentSurfaceSession(t, bwrapCapableProber(t.TempDir()))
			maps.Copy(s.plugins.agents, coordinatorAgents)
			s.delegationAllowance = 1 // child grant 0: a leaf
			child := prepareSubagentSurfaceSession(t, s, agentType)
			for _, want := range intrinsicSubagentTools {
				if child.reg.Get(want) == nil {
					t.Errorf("agent_type=%q: child registry has no %q — a session that can run jobs must be able to supervise its own jobs", agentType, want)
				}
			}
			// Literal, not read off intrinsicSubagentTools: the untyped surface
			// keeps job_list, so a typed leaf must be able to enumerate its own
			// jobs too, and this pin must fail if job_list leaves the set.
			if child.reg.Get("job_list") == nil {
				t.Errorf("agent_type=%q: child registry has no job_list to enumerate its own jobs", agentType)
			}
			child.Close()
		})
	}
}

// startBackgroundJob runs a background shell in s and returns its job id,
// stopping it at test cleanup.
func startBackgroundJob(t *testing.T, s *Session) string {
	t.Helper()
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID: "background-shell", Name: "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("background shell: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil || out.JobID == "" {
		t.Fatalf("background shell output has no job_id: %v (%s)", err, res.Output)
	}
	t.Cleanup(func() { _, _ = s.jobManager.stop(out.JobID) })
	return out.JobID
}

// assertCannotReachParentJobs asserts that child is refused every job tool
// against a job owned by another session: a source="parent" watch without the
// grant, and status/stop on the parent's job id, with job_list not exposing it.
// Holding the job tools for one's own jobs must not widen access to a parent's.
func assertCannotReachParentJobs(t *testing.T, child *Session, parentJobID string) {
	t.Helper()
	ctx := context.Background()
	if res := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "watch-parent", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"parent","events":["communicate"]}`),
	}); !res.IsError {
		t.Errorf("child watched a parent without the grant: %s", res.Output)
	}
	if res := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "status-parent", Name: "job_status",
		Arguments: json.RawMessage(`{"job_id":"` + parentJobID + `"}`),
	}); !res.IsError {
		t.Errorf("child read a parent-owned job: %s", res.Output)
	}
	if res := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "stop-parent", Name: "job_stop",
		Arguments: json.RawMessage(`{"job_id":"` + parentJobID + `","max_wait_ms":0}`),
	}); !res.IsError {
		t.Errorf("child stopped a parent-owned job: %s", res.Output)
	}
	list := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "list-own", Name: "job_list", Arguments: json.RawMessage(`{}`),
	})
	if list.IsError {
		t.Errorf("child job_list failed: %s", list.Output)
	} else if strings.Contains(list.Output, parentJobID) {
		t.Errorf("child job_list exposed a parent-owned job:\n%s", list.Output)
	}
}

// TestTypedLeafCannotReachParentJobs is the isolation half of #2645: granting
// the own-job supervision tools to a typed leaf must not let it watch, read,
// list, or stop a job it does not own. Each tool authorizes its own target, so
// this pins the boundary for a typed role rather than only the untyped default
// (TestLeafDelegateWatchesItsOwnJobsOnly).
func TestTypedLeafCannotReachParentJobs(t *testing.T) {
	t.Parallel()
	s := newMinimalSubagentSurfaceSession(t, bwrapCapableProber(t.TempDir()))
	parentJobID := startBackgroundJob(t, s)

	s.delegationAllowance = 1 // child grant 0: a leaf
	child := prepareSubagentSurfaceSession(t, s, "explorer")
	defer child.Close()

	assertCannotReachParentJobs(t, child, parentJobID)
}

// TestTypedLeafSupervisesItsOwnJobs is the positive half of #2645: a typed leaf
// that starts a background job must be able to enumerate, inspect, await, and
// stop it. Without this, an ownership check that also denied a leaf's own jobs
// would keep the denial tests green while leaving #2645 unfixed.
func TestTypedLeafSupervisesItsOwnJobs(t *testing.T) {
	t.Parallel()
	s := newMinimalSubagentSurfaceSession(t, unsandboxedProber(t.TempDir()))
	ctx := context.Background()
	s.delegationAllowance = 1 // child grant 0: a leaf
	child := prepareSubagentSurfaceSession(t, s, "explorer")
	defer child.Close()

	jobID := startBackgroundJob(t, child)
	list := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "list-own", Name: "job_list", Arguments: json.RawMessage(`{}`),
	})
	if list.IsError {
		t.Fatalf("job_list on the leaf's own job: %s", list.Output)
	}
	if !strings.Contains(list.Output, jobID) {
		t.Fatalf("job_list does not expose the leaf's own job %s:\n%s", jobID, list.Output)
	}
	if st := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "status-own", Name: "job_status",
		Arguments: json.RawMessage(`{"job_id":"` + jobID + `"}`),
	}); st.IsError {
		t.Fatalf("job_status on the leaf's own job: %s", st.Output)
	}
	if w := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "watch-own", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"` + jobID + `","progress_interval_ms":120000}`),
	}); w.IsError {
		t.Fatalf("job_watch on the leaf's own job: %s", w.Output)
	}
	if stop := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "stop-own", Name: "job_stop",
		Arguments: json.RawMessage(`{"job_id":"` + jobID + `","max_wait_ms":5000}`),
	}); stop.IsError {
		t.Fatalf("job_stop on the leaf's own job: %s", stop.Output)
	}
}

// TestTypedSubagentPolicyKeepsUseSkill pins the policy half of the rule that a
// delegate must be able to follow a skill-directed brief. A typed agent's
// tools: frontmatter is an allowlist handed to Restrict, so
// any tool it omits is DELETED from the child's registry — which strips
// use_skill from every shipped typed role (subagent, explorer, the
// coordinator-workflow roles) unless the policy re-adds it. Without the tool
// the child cannot activate a skill at all; its only recourse is the untracked
// read_file fallback, which the brief-stated skill step does not describe.
func TestTypedSubagentPolicyKeepsUseSkill(t *testing.T) {
	t.Parallel()
	_, allowed, _ := baseSubagentToolPolicy(&plugin.Agent{Tools: []string{"read_file"}}, false)
	if !slices.Contains(allowed, "use_skill") {
		t.Fatalf("typed agent allow-list = %v, want use_skill in it", allowed)
	}
}

func TestRootSystemPromptRetainsProjectDocsAndAvailableAgentsWithoutSkills(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	const docSentinel = "SENTINEL-ROOT-DOC-AGENTS-MD"
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), docSentinel+"\n")

	s := newSession(t,
		withDir(dir),
		withConfig(SessionConfig{
			MaxSubagentDepth: 2,
			StateDir:         t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot: true,
			},
		}),
	)
	s.delegationAllowance = 1
	// Zero skills: clear skill entries so data.Skills is empty.
	s.skills.SetDiscovery(skill.Catalog{}, nil)

	data, _ := s.buildPromptData(s.env)
	if data.IsSubagent {
		t.Fatal("expected root session to have IsSubagent=false")
	}
	if len(data.Skills) != 0 {
		t.Fatalf("expected 0 skills, got %d", len(data.Skills))
	}
	if len(data.AvailableAgents) == 0 {
		t.Fatal("expected AvailableAgents to be populated for root with delegationAllowance=1")
	}
	if len(data.ProjectDocs) == 0 {
		t.Fatal("expected ProjectDocs to be populated from AGENTS.md")
	}

	prompt, warning, _ := s.renderSystemPrompt(s.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt warning: %s", warning)
	}
	if strings.Contains(prompt, "<skill-catalog>") {
		t.Error("prompt unexpectedly contains <skill-catalog> when zero skills exist")
	}
	if !strings.Contains(prompt, "<available_agents>") || !strings.Contains(prompt, "</available_agents>") {
		t.Error("prompt missing <available_agents> when zero skills exist")
	}
	if !strings.Contains(prompt, docSentinel) {
		t.Error("prompt missing ProjectDocs sentinel when zero skills exist")
	}
}

func TestSubagentSystemPromptIncludesSkillCatalogWhenSkillsPresent(t *testing.T) {
	t.Parallel()
	skillsDir := t.TempDir()
	writeSkillDirect(t, skillsDir, "scout-skill", "---\nname: scout-skill\ndescription: Scout the workspace\n---\nBody.\n")

	for _, agentType := range []string{"default", "subagent", "explorer"} {
		t.Run(agentType, func(t *testing.T) {
			t.Parallel()
			agentArg := agentType
			if agentArg == "default" {
				agentArg = ""
			}
			parent := newSubagentSurfaceParent(t, []string{skillsDir}, testConfig{
				skipGitSnapshot: true,
				sandboxProber:   bwrapCapableProber(t.TempDir()),
			})
			parent.delegationAllowance = 1

			child := prepareSubagentSurfaceSession(t, parent, agentArg)
			defer child.Close()

			data, _ := child.buildPromptData(child.env)
			if !data.IsSubagent {
				t.Fatalf("agent_type=%q: expected IsSubagent=true", agentType)
			}
			if !data.HasUseSkill {
				t.Fatalf("agent_type=%q: expected HasUseSkill=true", agentType)
			}
			if len(data.Skills) == 0 {
				t.Fatalf("agent_type=%q: expected non-empty child.Skills", agentType)
			}
			var foundScout bool
			for _, sk := range data.Skills {
				if sk.CatalogName == "scout-skill" {
					foundScout = true
					break
				}
			}
			if !foundScout {
				t.Fatalf("agent_type=%q: expected scout-skill in child.Skills: %+v", agentType, data.Skills)
			}

			prompt, warning, _ := child.renderSystemPrompt(child.env)
			if warning != "" {
				t.Fatalf("agent_type=%q: renderSystemPrompt warning: %s", agentType, warning)
			}
			if !strings.Contains(prompt, "<skill-catalog>") || !strings.Contains(prompt, "</skill-catalog>") {
				t.Fatalf("agent_type=%q: rendered prompt missing structural <skill-catalog> tags", agentType)
			}

			call := child.reg.ExecuteCall(context.Background(), child.currentEnv(), llm.ToolCallData{
				ID:        "activate-scout",
				Name:      "use_skill",
				Arguments: json.RawMessage(`{"skill_name": "scout-skill"}`),
			})
			if call.IsError {
				t.Fatalf("agent_type=%q: use_skill call failed: %s", agentType, call.Output)
			}
		})
	}
}

// TestSubagentRegistryHasUseSkill is the behavioral half: a prepared child
// session's registry actually serves use_skill, for both the untyped default
// surface and a typed agent whose frontmatter never mentions it (subagent and
// explorer are the shipped built-ins the issue names).
func TestSubagentRegistryHasUseSkill(t *testing.T) {
	t.Parallel()
	for _, agentType := range []string{"", "subagent", "explorer"} {
		s := newMinimalSubagentSurfaceSession(t, bwrapCapableProber(t.TempDir()))
		s.delegationAllowance = 1
		child := prepareSubagentSurfaceSession(t, s, agentType)
		if child.reg.Get("use_skill") == nil {
			t.Errorf("agent_type=%q: child registry has no use_skill", agentType)
		}
		child.Close()
	}
}

// newSubagentSurfaceParent builds a parent session with the subagent depth and
// test configuration shared by the tool surface cases.
func newSubagentSurfaceParent(t *testing.T, skillsDirs []string, testCfg testConfig) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 3,
		StateDir:         t.TempDir(),
		SkillsDirs:       skillsDirs,
		testOnly:         testCfg,
	}))
}

// newMinimalSubagentSurfaceSession builds a parent with the minimal test
// configuration used by the registry surface cases.
func newMinimalSubagentSurfaceSession(t *testing.T, prober sandbox.Prober) *Session {
	t.Helper()
	return newSubagentSurfaceParent(t, nil, testConfig{
		skipGitSnapshot:     true,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
		sandboxProber:       prober,
	})
}

// prepareSubagentSurfaceSession prepares a stable child for a tool surface
// case and returns its session.
func prepareSubagentSurfaceSession(t *testing.T, parent *Session, agentType string) *Session {
	t.Helper()
	return prepareStableChild(t, parent, delegateArgs{Task: "task", AgentType: agentType}).sub.sess
}

// The child side of the intent channel (docs/specs/2026-10-11-delegate-latest-
// intent-design.md, "Capture" and "Clear"): a running child reports each
// started tool call's stated intent to its own delegate row through the parent
// binding, a call stating none reports nothing, and the child clears its line
// at its execution start. The tests drive real child sessions end to end on a
// scripted provider, so the capture goes through the real tool-call start path
// and the fence (a grandchild never lands on its parent's row) through the
// real per-child binding.

// intentReportFixture is a parent session whose children run a scripted
// provider, with note.txt available for read_file calls.
type intentReportFixture struct {
	parent   *Session
	adapter  llm.ProviderAdapter
	recorder sessionEventRecorder
	stop     chan struct{}
}

// newIntentReportFixtureWithAdapter builds the parent around the adapter and
// collects the parent's own authoritative event stream — the stream a pushed
// delegate/updated frame reaches, the way the daemon's clients do.
func newIntentReportFixtureWithAdapter(t *testing.T, workspace string, adapter llm.ProviderAdapter) *intentReportFixture {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(parent.Close)
	f := &intentReportFixture{parent: parent, adapter: adapter, stop: make(chan struct{})}
	stream := parent.Events()
	go func() {
		for {
			select {
			case ev, ok := <-stream:
				if !ok {
					return
				}
				f.recorder.record(ev)
			case <-f.stop:
				// Events already buffered when stop closes are drained here;
				// select picks at random among ready cases.
				for {
					select {
					case ev, ok := <-stream:
						if !ok {
							return
						}
						f.recorder.record(ev)
					default:
						return
					}
				}
			}
		}
	}()
	t.Cleanup(func() { close(f.stop) })
	return f
}

// newIntentReportFixture scripts the provider by position, for runs whose every
// request comes from one session.
func newIntentReportFixture(t *testing.T, steps ...func(llm.Request) llm.Response) *intentReportFixture {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("hello world"), 0o644); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	return newIntentReportFixtureWithAdapter(t, workspace, newFakeAdapter("openai", steps...))
}

// newIntentReportDispatchFixture serves the provider from a responder that
// dispatches on request content rather than position: the delegate tool call
// is detached, so a spawning child's continuation rounds interleave racily
// with the spawned child's rounds and a positional script cannot tell the
// sessions apart.
func newIntentReportDispatchFixture(t *testing.T, responder func(llm.Request) llm.Response) *intentReportFixture {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("hello world"), 0o644); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	return newIntentReportFixtureWithAdapter(t, workspace, &agenttest.ScriptedAdapter{Provider: "openai", Responder: responder})
}

// spawn spawns the scripted child and returns its delegate id and the
// subagent.
func (f *intentReportFixture) spawn(t *testing.T) (string, *subagent) {
	t.Helper()
	result := f.parent.createDelegate(context.Background(), delegateArgs{Task: "run the scripted steps"})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", result.TranscriptRef, err)
	}
	child := f.parent.subagents.get(childID)
	if child == nil || child.sess == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	return result.DelegateID, child
}

func waitSubagentRun(t *testing.T, child *subagent) {
	t.Helper()
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the scripted delegate run did not finish")
	}
}

// blockStep builds a scripted step that signals it was entered and then holds
// the run until released, so mid-run assertions see a live child.
func blockStep(entered, release chan struct{}, after func() llm.Response) func(llm.Request) llm.Response {
	return func(llm.Request) llm.Response {
		close(entered)
		<-release
		return after()
	}
}

func readFileCall(id, intent string) llm.ToolCallData {
	args := map[string]any{"file_path": "note.txt"}
	if intent != "" {
		args["intent"] = intent
	}
	raw, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return llm.ToolCallData{ID: id, Name: "read_file", Type: "function", Arguments: raw}
}

func applyPatchCall(id, intent, file string) llm.ToolCallData {
	raw, err := json.Marshal(map[string]any{
		"intent": intent,
		"patch":  "*** Begin Patch\n*** Add File: " + file + "\n+" + file + " content\n*** End Patch",
	})
	if err != nil {
		panic(err)
	}
	return llm.ToolCallData{ID: id, Name: "apply_patch", Type: "function", Arguments: raw}
}

// recordedIntentFrames returns the DelegateUpdatedData frames the parent's
// event stream carried for delegateID.
func recordedIntentFrames(f *intentReportFixture, delegateID string) []events.DelegateUpdatedData {
	var out []events.DelegateUpdatedData
	for _, event := range f.recorder.snapshot() {
		if event.Kind != events.EventDelegateUpdated {
			continue
		}
		data, ok := event.Data.(events.DelegateUpdatedData)
		if !ok || data.DelegateID != delegateID {
			continue
		}
		out = append(out, data)
	}
	return out
}

// intentRequestHasToolCall reports whether the request's history already
// contains a call to the named tool.
func intentRequestHasToolCall(req llm.Request, name string) bool {
	for _, message := range req.Messages {
		for _, part := range message.Content {
			if part.ToolCall != nil && part.ToolCall.Name == name {
				return true
			}
		}
	}
	return false
}

// intentRequestLastUserText is the newest non-empty user message's text, the
// spawned child's assignment.
func intentRequestLastUserText(req llm.Request) string {
	for _, message := range slices.Backward(req.Messages) {
		if message.Role == llm.RoleUser {
			if text := message.Text(); text != "" {
				return text
			}
		}
	}
	return ""
}

// TestChildReportsStatedIntentToTheController drives a real child through a
// tool call that states an intent and pins the whole journey: the line reaches
// the controller's journal and live state, and the next publication of any
// kind carries it in a pushed frame — held long enough that the ride is not a
// coincidence of the coalescing window.
func TestChildReportsStatedIntentToTheController(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	f := newIntentReportFixture(t,
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(readFileCall("r1", "Reading the board's row tests."))
		},
		blockStep(entered, release, func() llm.Response { return agenttest.FinalResponse("done") }),
	)
	delegateID, child := f.spawn(t)

	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the child never reached its second round")
	}
	if got := durableIntentState(t, f.parent.delegateController, delegateID).LatestIntent; got != "Reading the board's row tests." {
		t.Fatalf("mid-run the folded line = %q, want the stated intent", got)
	}
	if got := liveIntentState(t, f.parent.delegateController, delegateID).intent; got != "Reading the board's row tests." {
		t.Fatalf("mid-run the live line = %q, want the stated intent", got)
	}
	// Hold past the activity publication window so the pending intent's ride
	// on the next publication is the deterministic outcome, not a race.
	time.Sleep(1200 * time.Millisecond)
	close(release)
	waitSubagentRun(t, child)

	var published, settled bool
	// The recorder consumes the parent's buffered event channel
	// asynchronously, so run completion only queues the settled frame: wait
	// for the recorder to have taken in both frames the assertions read.
	testwait.Until(t, "the recorder to take in the published and settled frames", func() bool {
		published, settled = false, false
		for _, frame := range recordedIntentFrames(f, delegateID) {
			if frame.LatestIntent == "Reading the board's row tests." {
				published = true
			}
			// The clear must be settlement's own frame: the run's initial
			// frame also carries an empty line, so any empty frame proves
			// nothing.
			if frame.LatestIntent == "" && frame.Terminal {
				settled = true
			}
		}
		return published && settled
	})
	if !published {
		t.Fatal("no pushed frame carried the stated intent")
	}
	if !settled {
		t.Fatal("no settled frame carried the cleared line")
	}
}

// TestChildNoIntentCallLeavesThePreviousLineStanding pins the meter's
// precedent on the child: a call that states no intent reports nothing, so the
// previous line keeps standing while the run stays open.
func TestChildNoIntentCallLeavesThePreviousLineStanding(t *testing.T) {
	firstEntered := make(chan struct{})
	firstRelease := make(chan struct{})
	secondEntered := make(chan struct{})
	secondRelease := make(chan struct{})
	f := newIntentReportFixture(t,
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(readFileCall("r1", "Reading the board's row tests."))
		},
		blockStep(firstEntered, firstRelease, func() llm.Response {
			return agenttest.ToolCallResponse(readFileCall("r2", ""))
		}),
		blockStep(secondEntered, secondRelease, func() llm.Response { return agenttest.FinalResponse("done") }),
	)
	delegateID, child := f.spawn(t)

	<-firstEntered
	close(firstRelease)
	<-secondEntered
	// The no-intent call has started and finished inside this round; the line
	// from the first call must still be standing.
	if got := durableIntentState(t, f.parent.delegateController, delegateID).LatestIntent; got != "Reading the board's row tests." {
		t.Fatalf("a call stating no intent changed the standing line to %q", got)
	}
	close(secondRelease)
	waitSubagentRun(t, child)
}

// TestChildBlankIntentCallLeavesThePreviousLineStanding pins the meter's
// precedent on a whitespace-only intent: such a line's excerpt is empty, and
// an empty report is the execution-start clear's word, so a call stating only
// whitespace reports nothing and the previous line keeps standing.
func TestChildBlankIntentCallLeavesThePreviousLineStanding(t *testing.T) {
	firstEntered := make(chan struct{})
	firstRelease := make(chan struct{})
	secondEntered := make(chan struct{})
	secondRelease := make(chan struct{})
	f := newIntentReportFixture(t,
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(readFileCall("r1", "Reading the board's row tests."))
		},
		blockStep(firstEntered, firstRelease, func() llm.Response {
			return agenttest.ToolCallResponse(readFileCall("r2", "  "))
		}),
		blockStep(secondEntered, secondRelease, func() llm.Response { return agenttest.FinalResponse("done") }),
	)
	delegateID, child := f.spawn(t)

	<-firstEntered
	close(firstRelease)
	<-secondEntered
	// The blank call has started and finished inside this round; its excerpt
	// is the empty clear word, which no tool call states — the line from the
	// first call must still be standing.
	if got := durableIntentState(t, f.parent.delegateController, delegateID).LatestIntent; got != "Reading the board's row tests." {
		t.Fatalf("a call stating only whitespace changed the standing line to %q", got)
	}
	close(secondRelease)
	waitSubagentRun(t, child)
}

// TestNewestStartedCallWinsWithinOneBatch pins the batch rule: within one
// batch, the newest started call's intent is the line the row keeps. The two
// calls are apply_patch calls, which the ordered-group algorithm serializes in
// content order, so the second call's start is deterministically the newest.
func TestNewestStartedCallWinsWithinOneBatch(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	f := newIntentReportFixture(t,
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(
				applyPatchCall("p1", "Adding the alpha notes.", "alpha.txt"),
				applyPatchCall("p2", "Fixing the beta parser.", "beta.txt"),
			)
		},
		blockStep(entered, release, func() llm.Response { return agenttest.FinalResponse("done") }),
	)
	delegateID, child := f.spawn(t)

	<-entered
	if got := durableIntentState(t, f.parent.delegateController, delegateID).LatestIntent; got != "Fixing the beta parser." {
		t.Fatalf("the row kept %q, want the newest started call's intent", got)
	}
	close(release)
	waitSubagentRun(t, child)
}

// TestGrandchildIntentNeverLandsOnItsParentRow pins ruling 1's own-session
// fence through a real grandchild: the child spawns a delegate, the grandchild
// states an intent on its own tool call, and the words land only on the
// grandchild's own row — never on the child's, whose only call stated none.
// The provider dispatches on request content because the delegate tool call
// is detached: the child's continuation rounds interleave with the
// grandchild's rounds.
func TestGrandchildIntentNeverLandsOnItsParentRow(t *testing.T) {
	const grandchildPrompt = "read the notes and report"
	childEntered := make(chan struct{})
	childRelease := make(chan struct{})
	var childEnteredOnce sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	f := newIntentReportDispatchFixture(t, func(req llm.Request) llm.Response {
		switch {
		case intentRequestHasToolCall(req, "delegate"):
			// The spawning child's continuation round: hold it open so the
			// fence assertion sees a LIVE child row while the grandchild
			// states its intent — a settled row would reject a misbound
			// report as stale and the test would pass vacuously.
			childEnteredOnce.Do(func() { close(childEntered) })
			<-childRelease
			return agenttest.FinalResponse("child done")
		case intentRequestLastUserText(req) == grandchildPrompt && intentRequestHasToolCall(req, "read_file"):
			// The grandchild's second round: hold it so mid-run assertions see
			// the tree live, then let it report.
			enteredOnce.Do(func() { close(entered) })
			<-release
			return agenttest.FinalResponse("grandchild done")
		case intentRequestLastUserText(req) == grandchildPrompt:
			return agenttest.ToolCallResponse(readFileCall("g1", "Inspecting the grandchild's own notes."))
		default:
			// The child's first round: spawn the grandchild without stating
			// an intent of its own.
			raw, _ := json.Marshal(map[string]any{"prompt": grandchildPrompt})
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "spawn", Name: "delegate", Type: "function", Arguments: raw})
		}
	})
	childDelegateID, child := f.spawn(t)

	select {
	case <-childEntered:
	case <-time.After(30 * time.Second):
		t.Fatal("the child never reached its continuation round")
	}
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the grandchild never reached its second round")
	}
	controller := f.parent.delegateController
	if got := durableIntentState(t, controller, childDelegateID).LatestIntent; got != "" {
		t.Fatalf("the child's row carries %q, want nothing: the child's own call stated no intent", got)
	}
	var grandchildID string
	controller.mu.Lock()
	for id, aggregate := range controller.durable {
		if id != childDelegateID && aggregate != nil && aggregate.Descriptor.ChildSessionID != child.sess.id {
			if grandchildID != "" {
				t.Fatalf("more than one non-child delegate row: %s and %s", grandchildID, id)
			}
			grandchildID = id
		}
	}
	controller.mu.Unlock()
	if grandchildID == "" {
		t.Fatal("the grandchild never got its own delegate row")
	}
	if got := durableIntentState(t, controller, grandchildID).LatestIntent; got != "Inspecting the grandchild's own notes." {
		t.Fatalf("the grandchild's own row carries %q, want its stated intent", got)
	}
	if got := durableIntentState(t, controller, childDelegateID).Phase; got != delegatestore.PhaseRunning {
		t.Fatalf("the child's row is %s, want running: the fence must be judged against a live row", got)
	}
	close(release)
	close(childRelease)
	waitSubagentRun(t, child)

	// Settlement retires the grandchild's line through the real run finish.
	testwait.Until(t, "the grandchild's row to settle with an empty line", func() bool {
		return durableIntentState(t, controller, grandchildID).LatestIntent == ""
	})
}

// TestSessionExecutionStartClearsTheReportedIntent pins both child-side sites
// in one real session: a tool call's stated intent reaches the report
// callback Excerpt-bounded, and the session's next execution start clears the
// reported line — the root meter's own boundary.
func TestSessionExecutionStartClearsTheReportedIntent(t *testing.T) {
	long := "Reading "
	for len(long) < 4*appwire.MaxIntentRunes {
		long += "the very long board's row tests "
	}
	want := appwire.Excerpt(long, appwire.MaxIntentRunes)
	f := newIntentReportFixture(t,
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(readFileCall("r1", long))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	)
	sess := f.parent
	var reported []string
	sess.parentReports.Store(&parentReportBinding{
		activity: func(string) {},
		intent:   func(intent string) { reported = append(reported, intent) },
	})

	if _, err := sess.ProcessInput(context.Background(), "do the reading", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if len(reported) != 2 || reported[0] != "" || reported[1] != want {
		t.Fatalf("the turn reported %q, want the execution-start clear then the bounded intent", reported)
	}
	sess.beginExecution("")
	if len(reported) != 3 || reported[2] != "" {
		t.Fatalf("after the next execution start the reports are %q, want a trailing clear", reported)
	}
}

// A nil session and one with no parent report nothing, and a bound one reports
// the line it was given.
func TestNoteParentJobIntentGuards(t *testing.T) {
	var s *Session
	s.noteParentJobIntent("stated") // must not panic
	bound := newTestSession(t)
	bound.noteParentJobIntent("before any binding") // must not panic

	var got []string
	bound.parentReports.Store(&parentReportBinding{
		activity: func(string) { t.Error("an intent reached the activity channel") },
		intent:   func(intent string) { got = append(got, intent) },
	})
	bound.noteParentJobIntent("stated")
	if !slices.Equal(got, []string{"stated"}) {
		t.Fatalf("reported intents = %q, want the stated one", got)
	}
}

// cleanupCountingEnv wraps an ExecutionEnvironment and counts Cleanup() calls. A
// session calls env.Cleanup() exactly once when it Closes, so this lets a test prove
// a session was Closed without holding a reference to it.
type cleanupCountingEnv struct {
	execenv.ExecutionEnvironment
	cleanups atomic.Int32
}

func (e *cleanupCountingEnv) Cleanup() {
	e.cleanups.Add(1)
	e.ExecutionEnvironment.Cleanup()
}

func (e *cleanupCountingEnv) count() int32 { return e.cleanups.Load() }

// spawnCompletedChild spawns a non-blocking child that completes immediately and
// waits for its result, returning the child's agent_id. The session's adapter must
// supply a finalResponse step for the child's single run.
func spawnCompletedChild(t *testing.T, sess *Session, callPrefix, task string) string {
	t.Helper()
	_ = callPrefix
	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: task})
	waitForRuntimeSubagent(t, sess, agentID)
	return agentID
}

// countTracked returns how many child records the manager currently holds.
func countTracked(m *subagentManager) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.Len()
}

// trackSyntheticChild tracks a hand-built child record. status is always a run
// outcome (running|completed|failed|cancelled); closed/closeTimedOut are the close
// flags. A closed record keeps the outcome it finished with.
func trackSyntheticChild(t *testing.T, sess *Session, id string, status SubagentStatus, closed, consumed bool, endedAt time.Time, closeTimedOut bool) {
	t.Helper()
	child, err := NewSession(sess.client, NewOpenAIProfile("gpt-5.2"), sess.env, SessionConfig{MaxSubagentDepth: 1})
	if err != nil {
		t.Fatalf("trackSyntheticChild NewSession: %v", err)
	}
	ended := endedAt
	sub := &subagent{
		id:             id,
		sess:           child,
		status:         status,
		closed:         closed,
		resultConsumed: consumed,
		closeTimedOut:  closeTimedOut,
	}
	if !endedAt.IsZero() {
		sub.endedAt = &ended
	}
	sess.subagents.track(sub)
}

// TestParentClose_DrainsAll asserts the parent Session.Close path drains and closes
// every child — including a retained closed record — clearing the map. drainForClose
// collects under the manager mutex and the caller closes children OUTSIDE it; this
// test verifies that path still works with retained closed records present.
//
// Load-bearing: if drainForClose left retained records behind, the post-close map
// would be non-empty.
func TestParentClose_DrainsAll(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("drained child") }))
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	// A real child plus a hand-built closed record.
	agentID := spawnCompletedChild(t, sess, "c1", "do work")
	if got := sess.getSub(agentID); got == nil {
		t.Fatal("precondition: completed child must be retained before parent close")
	}
	trackSyntheticChild(t, sess, "closed-retained", SubagentCompleted, true, false, time.Now().UTC(), false)
	if got := sess.getSub("closed-retained"); got == nil {
		t.Fatal("precondition: closed child record must be retained before parent close")
	}

	sess.Close()

	if n := countTracked(sess.subagents); n != 0 {
		t.Errorf("parent close must drain all records (incl. retained closed); %d remain", n)
	}
	if got := sess.getSub(agentID); got != nil {
		t.Errorf("retained closed record must be drained on parent close; still present: %+v", got)
	}
	if got := sess.getSub("closed-retained"); got != nil {
		t.Errorf("synthetic closed record must be drained on parent close; still present: %+v", got)
	}
}

// TestNewSubagentManagerCapPinsDefault2048 pins the retained-terminal default at
// 2048 and the explicit override in the session configuration.
func TestNewSubagentManagerCapPinsDefault2048(t *testing.T) {
	t.Parallel()
	var cfg SessionConfig
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != 2048 {
		t.Fatalf("default cap = %d, want 2048", cfg.MaxRetainedTerminal)
	}
	cfg = SessionConfig{MaxRetainedTerminal: 7}
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != 7 {
		t.Fatalf("explicit cap = %d, want 7", cfg.MaxRetainedTerminal)
	}
}

// terminalStatus reports whether a status is a finished run outcome
// (completed|failed|cancelled|exhausted) — one with a result to surface.
func terminalStatus(status SubagentStatus) bool {
	return status.IsTerminal()
}

// Parent close joins in-flight child reconstructions through
// waitForReconstructions. Other joins in the close path also hold Close open for
// as long as a restore runs, so only a direct call shows whether this one waits.
func TestSubagentManagerWaitForReconstructionsBlocksUntilPendingFinishes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newSubagentManager(nil)
		_, pending, leader, err := m.beginReconstruction("child")
		if err != nil || !leader {
			t.Fatalf("beginReconstruction = leader:%v err:%v, want leader", leader, err)
		}

		m.drainForClose()
		var returned atomic.Bool
		go func() {
			m.waitForReconstructions()
			returned.Store(true)
		}()
		// Every goroutine in the bubble is blocked: the waiter can only be
		// parked on the pending reconstruction.
		synctest.Wait()
		if returned.Load() {
			t.Fatal("waitForReconstructions returned while a reconstruction was pending")
		}

		m.finishReconstruction("child", pending, nil, nil)
		synctest.Wait()
		if !returned.Load() {
			t.Fatal("waitForReconstructions did not return after the reconstruction finished")
		}
	})
}

func TestSubagentManagerWaitForReconstructionsReturnsWhenNothingPending(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(nil)
	m.waitForReconstructions()

	_, pending, _, err := m.beginReconstruction("child")
	if err != nil {
		t.Fatalf("beginReconstruction: %v", err)
	}
	m.finishReconstruction("child", pending, nil, nil)
	m.waitForReconstructions()
}

// TestNewSubagentManager_DefaultLimit covers the default limit.
func TestNewSubagentManager_DefaultLimit(t *testing.T) {
	t.Parallel()
	var cfg SessionConfig
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != defaultMaxRetainedTerminal {
		t.Fatalf("limit = %d, want %d", cfg.MaxRetainedTerminal, defaultMaxRetainedTerminal)
	}
}

// TestNewSubagentManager_CustomLimit covers the custom limit.
func TestNewSubagentManager_CustomLimit(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{MaxRetainedTerminal: 100}
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != 100 {
		t.Fatalf("limit = %d, want 100", cfg.MaxRetainedTerminal)
	}
}

// TestSubagentManager_HasRunningChildren covers every liveness state the
// idle-release pre-gate probes: a restored-idle record has no runner channel
// and must read as quiet (nil done is the steady state, not liveness), an
// open runner is busy, a closed runner is quiet, the running/driving/finalizing
// flags are busy even with a closed channel, and a pending reconstruction is
// busy even with no records at all.
func TestSubagentManager_HasRunningChildren(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(nil)
	if m.hasRunningChildren() {
		t.Fatal("empty manager reported busy")
	}

	// A restored-idle record: no runner channel ever assigned.
	m.track(&subagent{id: "restored-idle"})
	if m.hasRunningChildren() {
		t.Fatal("restored-idle record (nil done) reported busy; nil done is the steady state, not liveness")
	}

	// A finished runner reads quiet.
	closed := make(chan struct{})
	close(closed)
	m.track(&subagent{id: "finished", done: closed})
	if m.hasRunningChildren() {
		t.Fatal("closed runner reported busy")
	}

	// An executing runner reads busy.
	m.track(&subagent{id: "running", done: make(chan struct{})})
	if !m.hasRunningChildren() {
		t.Fatal("open runner reported quiet")
	}
	m.remove("running")

	// Drive and finalization flags read busy even with the runner closed.
	m.track(&subagent{id: "driving", done: closed, driving: true})
	if !m.hasRunningChildren() {
		t.Fatal("driving record reported quiet")
	}
	m.remove("driving")
	m.track(&subagent{id: "finalizing", done: closed, finalizing: true})
	if !m.hasRunningChildren() {
		t.Fatal("finalizing record reported quiet")
	}
	m.remove("finalizing")

	// A pending reconstruction reads busy even with no records at all.
	if _, _, leader, err := m.beginReconstruction("being-restored"); !leader || err != nil {
		t.Fatalf("beginReconstruction = leader:%v err:%v", leader, err)
	}
	if !m.hasRunningChildren() {
		t.Fatal("pending reconstruction reported quiet")
	}
}

// TestSubagentManager_Sessions covers the sessions accessor.
func TestSubagentManager_Sessions_Empty(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(nil)
	sessions := m.sessions()
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(sessions))
	}
}

// tallyAggregate is one folded delegate: its latest outcome ("" before any run
// ended) and whether a run is open after it.
func tallyAggregate(id string, status delegatestore.OutcomeStatus, runOpen bool) *delegatestore.Aggregate {
	aggregate := &delegatestore.Aggregate{DelegateID: id, Phase: delegatestore.PhaseIdle, Resumable: true, CurrentRunOpen: runOpen}
	if runOpen {
		aggregate.Phase = delegatestore.PhaseRunning
	}
	if status != "" {
		aggregate.LatestOutcome = &delegatestore.Outcome{Status: status}
	}
	return aggregate
}

// The row's tally counts every delegate in the tree, nested ones and ones past
// the row's children cap included, by how its latest run stands: running
// until a run has ended with none open after it, failed when that run ended
// failed or exhausted, done otherwise (spec 9, S3 ruling 21).
func TestSubagentTallyCountsEveryDelegateInTheTreeByState(t *testing.T) {
	controller := &delegateTreeController{durable: delegatestore.State{}}
	for _, aggregate := range []*delegatestore.Aggregate{
		tallyAggregate("d-first-run", "", true),
		tallyAggregate("d-created", "", false),
		tallyAggregate("d-resumed", delegatestore.OutcomeFailed, true),
		tallyAggregate("d-failed", delegatestore.OutcomeFailed, false),
		tallyAggregate("d-exhausted", delegatestore.OutcomeExhausted, false),
		tallyAggregate("d-nested-failed", delegatestore.OutcomeFailed, false),
		tallyAggregate("d-completed", delegatestore.OutcomeCompleted, false),
		tallyAggregate("d-cancelled", delegatestore.OutcomeCancelled, false),
		tallyAggregate("d-stopped", delegatestore.OutcomeStopped, false),
	} {
		controller.durable[aggregate.DelegateID] = aggregate
	}
	controller.durable["d-nested-failed"].Descriptor.ParentDelegateID = "d-completed"
	if got, want := controller.tally(), (appwire.SubagentTally{Running: 3, Failed: 3, Done: 3}); got != want {
		t.Fatalf("tally = %+v, want %+v", got, want)
	}
}

// Only the tree's root session owns the controller. A child session shares
// its root's controller and must not report the root's tree as its own; a
// session with no delegate tree reports none.
func TestSubagentTallyIsTheRootsAlone(t *testing.T) {
	controller := &delegateTreeController{durable: delegatestore.State{"d": tallyAggregate("d", "", true)}}
	for _, tc := range []struct {
		name    string
		session *Session
		want    bool
	}{
		{"the root", &Session{delegateController: controller, ownsDelegateController: true}, true},
		{"a child session", &Session{delegateController: controller}, false},
		{"no delegate tree", &Session{}, false},
	} {
		tally, ok := tc.session.SubagentTally()
		if ok != tc.want || (ok && tally.Running != 1) {
			t.Errorf("%s: SubagentTally = %+v, %v; want ok %v", tc.name, tally, ok, tc.want)
		}
	}
}

// The status row's Terminal field follows delegateRunTerminal, the same rule
// the row tally and the Subagents list projection share, over all four
// combinations of outcome presence and run-open state.
func TestDelegateStatusInfoTerminalFollowsTheSharedRule(t *testing.T) {
	outcome := &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted}
	for _, tc := range []struct {
		name           string
		lastOutcome    *delegatestore.Outcome
		currentRunOpen bool
		want           bool
	}{
		{"no outcome, run open", nil, true, false},
		{"no outcome, run not open", nil, false, false},
		{"outcome present, run open", outcome, true, false},
		{"outcome present, run not open", outcome, false, true},
	} {
		row := delegateSnapshot{id: "d1", lastOutcome: tc.lastOutcome, currentRunOpen: tc.currentRunOpen}
		got := delegateStatusInfoFromSnapshot(time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC), "root", row).Terminal
		if shared := delegateRunTerminal(row.lastOutcome, row.currentRunOpen); got != shared {
			t.Errorf("%s: Terminal = %v, delegateRunTerminal = %v; want them equal", tc.name, got, shared)
		}
		if got != tc.want {
			t.Errorf("%s: Terminal = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The stop gate fires only for a delegate whose latest run ended terminal
// (delegateRunTerminal) with a stopped_by_parent outcome; every other
// combination of outcome and run-open state refuses it.
func TestDelegateRowStopGatedFollowsTheSharedTerminalRule(t *testing.T) {
	stoppedByParent := &delegatestore.Outcome{Status: delegatestore.OutcomeStopped, Reason: "stopped_by_parent"}
	for _, tc := range []struct {
		name           string
		lastOutcome    *delegatestore.Outcome
		currentRunOpen bool
		want           bool
	}{
		{"no outcome, no open run", nil, false, false},
		{"stopped by parent, run open", stoppedByParent, true, false},
		{"stopped by parent, no open run", stoppedByParent, false, true},
		{"stopped for another reason, no open run", &delegatestore.Outcome{Status: delegatestore.OutcomeStopped, Reason: "other"}, false, false},
		{"failed, no open run", &delegatestore.Outcome{Status: delegatestore.OutcomeFailed}, false, false},
	} {
		row := delegateSnapshot{id: "d1", lastOutcome: tc.lastOutcome, currentRunOpen: tc.currentRunOpen}
		if got := delegateRowStopGated(row); got != tc.want {
			t.Errorf("%s: delegateRowStopGated = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// pluginModelListAdapter is an override that serves a scripted live listing
// and counts the listing calls. Its rows settle membership; the model facts a
// selected profile carries come from the registry (spec §5).
type pluginModelListAdapter struct {
	fakeAdapter

	mu     sync.Mutex
	models []registry.Model
	err    error
	calls  int
}

func (a *pluginModelListAdapter) LiveModels(context.Context) ([]registry.Model, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return append([]registry.Model(nil), a.models...), a.err
}

// listedModels builds a scripted listing from bare model ids.
func listedModels(ids ...string) []registry.Model {
	models := make([]registry.Model, len(ids))
	for i, id := range ids {
		models[i] = registry.Model{ID: id}
	}
	return models
}

// modelRows declares instance rows for the hermetic test registry, so
// Registry.FindModel can find the ids a plugin agent asks for.
func modelRows(ids ...string) map[string]registry.Model {
	rows := make(map[string]registry.Model, len(ids))
	for _, id := range ids {
		rows[id] = registry.Model{}
	}
	return rows
}

func (a *pluginModelListAdapter) listCalls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *pluginModelListAdapter) resetListCalls() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = 0
}

func TestSelectSubagentModel_BuiltinExplorerUsesSelectedModel(t *testing.T) {
	t.Parallel()

	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.6-luna", "gpt-5.6-sol", "gpt-5.4-mini")}
	adapter.name = "openai"
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.6-luna")),
		withAdapter(adapter),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	sess.plugins.agents = agents

	tests := []struct {
		name          string
		explicitModel string
		wantModel     string
	}{
		{name: "inherits parent", wantModel: "gpt-5.6-luna"},
		{name: "honors explicit model", explicitModel: "gpt-5.6-sol", wantModel: "gpt-5.6-sol"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			selected, err := sess.selectSubagentModel(context.Background(), tc.explicitModel, "explorer")
			if err != nil {
				t.Fatalf("selectSubagentModel: %v", err)
			}
			if selected.profile.Model() != tc.wantModel {
				t.Errorf("selected model = %q, want %q", selected.profile.Model(), tc.wantModel)
			}
			if selected.warning != nil {
				t.Errorf("unexpected model selection warning: %#v", selected.warning)
			}
		})
	}
}

func TestSelectSubagentModel_PluginAvailabilityPrecedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		parentModel        string
		pluginModel        string
		explicitModel      string
		initialLiveModels  []registry.Model
		liveModels         []registry.Model
		listErr            error
		wantRequestedModel string
		wantProfileID      string
		wantModel          string
		wantWarning        bool
		wantReason         string
		wantResolverCalls  int
		wantListCalls      int
	}{
		{
			name:               "available exact plugin model wins",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-5.3",
			explicitModel:      "anthropic/boom",
			liveModels:         listedModels("gpt-5.2", "gpt-5.3"),
			wantRequestedModel: "gpt-5.3",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.3",
			wantWarning:        false,
			wantResolverCalls:  0,
			wantListCalls:      1,
		},
		{
			name:               "unusable listing cannot reject plugin model",
			parentModel:        "gpt-5.2",
			pluginModel:        "openai/company-special-v9",
			initialLiveModels:  listedModels("gpt-5.2"),
			liveModels:         listedModels("text-embedding-3-small"),
			wantRequestedModel: "openai/company-special-v9",
			wantProfileID:      "openai",
			wantModel:          "company-special-v9",
			wantResolverCalls:  0,
			wantListCalls:      1,
		},
		{
			// gpt-4.1-nano is a catalog row the instance serves, so the ref
			// resolves and only the live listing can rule it out. The explicit
			// fallback model must itself pass membership, so gpt-5.3 is
			// included alongside gpt-5.2 here.
			name:               "unavailable plugin model uses explicit fallback",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-4.1-nano",
			explicitModel:      "gpt-5.3",
			liveModels:         listedModels("gpt-5.2", "gpt-5.3"),
			wantRequestedModel: "gpt-5.3",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.3",
			wantWarning:        true,
			wantReason:         "unavailable",
			wantResolverCalls:  0,
			wantListCalls:      2,
		},
		{
			// A model no instance serves is refused by the registry alone, so
			// nothing is listed for it at all.
			name:               "unservable plugin model is refused without listing",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-9.9-does-not-exist",
			liveModels:         listedModels("gpt-5.2"),
			wantRequestedModel: "",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.2",
			wantWarning:        true,
			wantReason:         "unavailable",
			wantResolverCalls:  0,
			wantListCalls:      0,
		},
		{
			name:               "unenumerable plugin model inherits parent",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-5.3",
			listErr:            errors.New("models endpoint disabled"),
			wantRequestedModel: "",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.2",
			wantWarning:        true,
			wantReason:         "unverified",
			wantResolverCalls:  0,
			wantListCalls:      1,
		},
		{
			// Both the launch profile's own model (validated at NewSession)
			// and the explicit override must pass membership here.
			name:               "inherit uses explicit model",
			parentModel:        "gpt-5.2",
			pluginModel:        "inherit",
			explicitModel:      "gpt-5.3",
			liveModels:         listedModels("gpt-5.2", "gpt-5.3"),
			wantRequestedModel: "gpt-5.3",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.3",
			wantResolverCalls:  0,
			wantListCalls:      1,
		},
		{
			name:               "inherit without explicit model uses parent",
			parentModel:        "gpt-5.2",
			pluginModel:        "inherit",
			liveModels:         listedModels("gpt-5.2"),
			wantRequestedModel: "",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.2",
			wantResolverCalls:  0,
			wantListCalls:      0,
		},
		{
			name:               "plugin model identical to parent skips enumeration",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-5.2",
			liveModels:         listedModels("gpt-5.2"),
			wantRequestedModel: "gpt-5.2",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.2",
			wantResolverCalls:  0,
			wantListCalls:      0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			initialLiveModels := tc.liveModels
			if tc.initialLiveModels != nil {
				initialLiveModels = tc.initialLiveModels
			}
			adapter := &pluginModelListAdapter{models: initialLiveModels, err: tc.listErr}
			adapter.name = "openai"
			client := registryClient(t, map[string]registry.Provider{
				"openai": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{
					"gpt-5.3": {Caps: registry.Caps{ContextWindow: new(753_001)}},
				}},
			}, adapter)
			resolverCalls := 0
			sess := newSession(t,
				withProfile(NewOpenAIProfile(tc.parentModel)),
				withClient(client),
				withConfig(SessionConfig{
					MaxSubagentDepth: 1,
					ResolveProfile: func(string) (*provider.Profile, error) {
						resolverCalls++
						return nil, errors.New("explicit fallback must not be resolved")
					},
					testOnly: testConfig{skipGitSnapshot: true},
				}),
			)
			adapter.mu.Lock()
			adapter.models = tc.liveModels
			adapter.mu.Unlock()
			adapter.resetListCalls()
			sess.plugins.agents = map[string]plugin.Agent{
				"reviewer": {
					Name:       "reviewer",
					Model:      tc.pluginModel,
					PluginName: "test-plugin",
				},
			}

			got, err := sess.selectSubagentModel(context.Background(), tc.explicitModel, "reviewer")
			if err != nil {
				t.Fatalf("selectSubagentModel: %v", err)
			}
			if got.requestedModel != tc.wantRequestedModel {
				t.Errorf("requestedModel = %q, want %q", got.requestedModel, tc.wantRequestedModel)
			}
			if got.profile.ID() != tc.wantProfileID {
				t.Errorf("profile ID = %q, want %q", got.profile.ID(), tc.wantProfileID)
			}
			if got.profile.Model() != tc.wantModel {
				t.Errorf("profile model = %q, want %q", got.profile.Model(), tc.wantModel)
			}
			if (got.warning != nil) != tc.wantWarning {
				t.Fatalf("warning present = %t, want %t", got.warning != nil, tc.wantWarning)
			}
			if got.warning != nil {
				if got.warning.Source != "plugin" ||
					got.warning.Title != "plugin agent model unavailable" ||
					got.warning.PluginName != "test-plugin" {
					t.Errorf("warning = %#v, want plugin fallback warning", got.warning)
				}
				if !strings.Contains(got.warning.Message, tc.wantReason) {
					t.Errorf("warning message = %q, want reason %q", got.warning.Message, tc.wantReason)
				}
			}
			if resolverCalls != tc.wantResolverCalls {
				t.Errorf("resolver calls = %d, want %d", resolverCalls, tc.wantResolverCalls)
			}
			if adapter.listCalls() != tc.wantListCalls {
				t.Errorf("listing calls = %d, want %d", adapter.listCalls(), tc.wantListCalls)
			}
			if tc.name == "available exact plugin model wins" && got.profile.ContextWindowSize() != 753_001 {
				t.Errorf("profile context window = %d, want the registry's 753001", got.profile.ContextWindowSize())
			}
		})
	}
}

// TestSelectSubagentModel_BareIDPrefersTheSessionInstance pins spec §7.5's
// ranking rule: an id the session's own instance serves stays there even when
// a higher-ranked instance serves it too, and the selected profile carries
// that instance's registry facts.
func TestSelectSubagentModel_BareIDPrefersTheSessionInstance(t *testing.T) {
	t.Parallel()

	base := namedInstanceProfile("work", "anthropic", "claude-opus-4-6")
	adapter := &pluginModelListAdapter{models: listedModels("claude-opus-4-6", "claude-sonnet-4-6")}
	adapter.name = "work"
	client := registryClient(t, map[string]registry.Provider{
		// "elsewhere" outranks "work" by name and serves the same id; the
		// session's own instance must still win.
		"elsewhere": {Base: "anthropic", APIKey: "k", Models: modelRows("claude-sonnet-4-6")},
		"work": {Base: "anthropic", APIKey: "k", Models: map[string]registry.Model{
			"claude-opus-4-6":   {},
			"claude-sonnet-4-6": {Caps: registry.Caps{ContextWindow: new(764_002), EffortValues: []string{"low", "high"}, Reasoning: new(true)}},
		}},
	}, adapter)
	sess := newPluginModelSelectionSession(t, base, client, adapter, "claude-sonnet-4-6", nil)

	got, err := sess.selectSubagentModel(context.Background(), "", "reviewer")
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	assertSelectedPluginModel(t, got, "claude-sonnet-4-6", "work", "claude-sonnet-4-6", 764_002)
	if got.profile.Surface() != registry.SurfaceAnthropic {
		t.Errorf("surface = %q, want anthropic", got.profile.Surface())
	}
	if levels := strings.Join(got.profile.ReasoningEffortLevels(), ","); levels != "low,high" {
		t.Errorf("reasoning effort levels = %q, want the registry's low,high", levels)
	}
	if adapter.listCalls() != 1 {
		t.Errorf("listing calls = %d, want 1", adapter.listCalls())
	}
}

// TestSelectSubagentModel_UnservedIDIsUnavailableWithoutListing pins that a
// model no instance serves costs no provider round trip: the registry alone
// refuses it.
func TestSelectSubagentModel_UnservedIDIsUnavailableWithoutListing(t *testing.T) {
	t.Parallel()

	adapter := &pluginModelListAdapter{models: listedModels("k3")}
	adapter.name = "kimi-anthropic"
	client := registryClient(t, map[string]registry.Provider{
		"kimi-anthropic": {Base: "moonshotai", APIKey: "k", Models: modelRows("k3")},
	}, adapter)
	base := resolveTestProfile("kimi-anthropic", map[string]registry.Provider{
		"kimi-anthropic": {Base: "moonshotai", APIKey: "k", Models: modelRows("k3")},
	}, "k3")
	sess := newPluginModelSelectionSession(t, base, client, adapter, "sonnet", nil)

	got, err := sess.selectSubagentModel(context.Background(), "k3", "reviewer")
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	assertPluginFallback(t, got, "k3", "kimi-anthropic", "k3", "unavailable")
	// The plugin model ("sonnet") is refused by the registry without any
	// listing; the one call here is the explicit override "k3"'s membership
	// validation (resolveModelSwitchTarget).
	if adapter.listCalls() != 1 {
		t.Errorf("listing calls = %d, want 1", adapter.listCalls())
	}
}

// TestSelectSubagentModel_QualifiedPluginRefUsesTheSessionResolver pins spec
// §7.5: a plugin ref naming another instance resolves through the session's
// resolver, and the cross-instance profile keeps the parent's communicate
// override.
func TestSelectSubagentModel_QualifiedPluginRefUsesTheSessionResolver(t *testing.T) {
	t.Parallel()

	resolverCalls := 0
	base := WithAllowedDecisions(newKimiAnthropicProfile("k3"), []string{"keep_config"})
	wantCommunicate := subagentModelCommunicateDefinition(t, base)
	kimi := &pluginModelListAdapter{models: listedModels("k3")}
	kimi.name = "kimi-anthropic"
	anthropic := &pluginModelListAdapter{models: listedModels("claude-sonnet-4-6")}
	anthropic.name = "anthropic"
	client := registryClient(t, map[string]registry.Provider{
		"kimi-anthropic": {Base: "moonshotai", APIKey: "k", Models: modelRows("k3")},
		"anthropic": {Base: "anthropic", APIKey: "k", Models: map[string]registry.Model{
			"claude-sonnet-4-6": {Caps: registry.Caps{ContextWindow: new(775_003)}},
		}},
	}, kimi, anthropic)
	sess := newPluginModelSelectionSession(
		t,
		base,
		client,
		kimi,
		"anthropic/claude-sonnet-4-6",
		func(string) (*provider.Profile, error) {
			resolverCalls++
			return newAnthropicProfile("claude-sonnet-4-6"), nil
		},
	)
	// The startup snapshot lists every instance; count only what the plugin
	// selection itself asks the target for.
	anthropic.resetListCalls()

	got, err := sess.selectSubagentModel(context.Background(), "", "reviewer")
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	assertSelectedPluginModel(t, got, "anthropic/claude-sonnet-4-6", "anthropic", "claude-sonnet-4-6", 775_003)
	if resolverCalls != 1 {
		t.Errorf("resolver calls = %d, want 1", resolverCalls)
	}
	if gotCommunicate := subagentModelCommunicateDefinition(t, got.profile); !reflect.DeepEqual(gotCommunicate, wantCommunicate) {
		t.Error("cross-instance selection dropped the parent's communicate override")
	}
	if anthropic.listCalls() != 1 {
		t.Errorf("target instance listing calls = %d, want 1", anthropic.listCalls())
	}
}

// TestSelectSubagentModel_UpstreamNamespaceRefKeepsItsSlash pins that a
// slashed id whose prefix is not an instance stays a model id: an
// OpenRouter-style upstream namespace reaches the provider verbatim.
func TestSelectSubagentModel_UpstreamNamespaceRefKeepsItsSlash(t *testing.T) {
	t.Parallel()

	orInstance := map[string]registry.Provider{
		"openrouter-anthropic": {Base: "openrouter", Protocol: registry.ProtocolAnthropic, Surface: registry.SurfaceAnthropic, APIKey: "k", Models: map[string]registry.Model{
			"anthropic/claude-opus-4-6":   {},
			"anthropic/claude-sonnet-4-6": {Caps: registry.Caps{ContextWindow: new(775_003)}},
		}},
	}
	base := resolveTestProfile("openrouter-anthropic", orInstance, "anthropic/claude-opus-4-6")
	adapter := &pluginModelListAdapter{models: listedModels("anthropic/claude-opus-4-6", "anthropic/claude-sonnet-4-6")}
	adapter.name = "openrouter-anthropic"
	client := registryClient(t, orInstance, adapter)
	sess := newPluginModelSelectionSession(t, base, client, adapter, "anthropic/claude-sonnet-4-6", nil)

	got, err := sess.selectSubagentModel(context.Background(), "", "reviewer")
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	assertSelectedPluginModel(
		t,
		got,
		"anthropic/claude-sonnet-4-6",
		"openrouter-anthropic",
		"anthropic/claude-sonnet-4-6",
		775_003,
	)
}

func TestResolvePluginAgentModel_CustomAndExactMembership(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		requested  string
		rows       map[string]registry.Model
		models     []registry.Model
		wantModel  string
		wantCtx    int
		wantReason string
	}{
		{
			name:      "an instance's own custom row is accepted when advertised",
			requested: "company-special-v9",
			rows: map[string]registry.Model{
				"claude-opus-4-6":    {},
				"company-special-v9": {Caps: registry.Caps{ContextWindow: new(786_004)}},
			},
			// The launch profile's own model (claude-opus-4-6) must also pass
			// membership: NewSession validates it.
			models:    listedModels("claude-opus-4-6", "company-special-v9"),
			wantModel: "company-special-v9",
			wantCtx:   786_004,
		},
		{
			name:       "dated exact ID does not match undated family",
			requested:  "claude-sonnet-4-6-20260729",
			rows:       modelRows("claude-opus-4-6", "claude-sonnet-4-6"),
			models:     listedModels("claude-opus-4-6", "claude-sonnet-4-6"),
			wantReason: "unavailable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			adapter := &pluginModelListAdapter{models: tc.models}
			adapter.name = "anthropic"
			client := registryClient(t, map[string]registry.Provider{
				"anthropic": {Base: "anthropic", APIKey: "k", Models: tc.rows},
			}, adapter)
			sess := newPluginModelSelectionSession(
				t,
				newAnthropicProfile("claude-opus-4-6"),
				client,
				adapter,
				"",
				nil,
			)

			got := sess.resolvePluginAgentModel(context.Background(), sess.currentProfile(), tc.requested)
			if got.reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", got.reason, tc.wantReason)
			}
			if tc.wantReason != "" {
				if got.profile != nil {
					t.Errorf("profile = %#v, want nil on failed membership", got.profile)
				}
				return
			}
			if got.profile == nil {
				t.Fatal("profile = nil, want successful custom model")
			}
			if got.profile.Model() != tc.wantModel {
				t.Errorf("model = %q, want %q", got.profile.Model(), tc.wantModel)
			}
			if got.profile.ContextWindowSize() != tc.wantCtx {
				t.Errorf("context window = %d, want the registry's %d", got.profile.ContextWindowSize(), tc.wantCtx)
			}
		})
	}
}

// TestResolvePluginAgentModel_CarriesRegistryFactsAndKeepsCommunicateOverride
// pins the overlay half of the plugin path: the selected profile takes the
// registry's caps for the chosen row — including a reasoning = false that
// clears the effort ladder — while the parent's communicate override survives.
func TestResolvePluginAgentModel_CarriesRegistryFactsAndKeepsCommunicateOverride(t *testing.T) {
	t.Parallel()

	base := WithAllowedDecisions(namedInstanceProfile("work", "openai", "gpt-5.2"), []string{"keep_config"})
	wantCommunicate := subagentModelCommunicateDefinition(t, base)
	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.2", "gpt-5.3")}
	adapter.name = "work"
	client := registryClient(t, map[string]registry.Provider{
		"work": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{
			"gpt-5.3": {Caps: registry.Caps{ContextWindow: new(654_321), Reasoning: new(false)}},
		}},
	}, adapter)
	sess := newPluginModelSelectionSession(t, base, client, adapter, "", nil)

	got := sess.resolvePluginAgentModel(context.Background(), sess.currentProfile(), "gpt-5.3")
	if got.reason != "" {
		t.Fatalf("reason = %q, want success", got.reason)
	}
	if got.profile == nil {
		t.Fatal("profile = nil, want the selected row")
	}
	if got.profile.ID() != "work" || got.profile.Model() != "gpt-5.3" {
		t.Errorf("profile = %q/%q, want work/gpt-5.3", got.profile.ID(), got.profile.Model())
	}
	if got.profile.ContextWindowSize() != 654_321 {
		t.Errorf("context window = %d, want the registry's 654321", got.profile.ContextWindowSize())
	}
	if got.profile.SupportsReasoning() {
		t.Error("SupportsReasoning = true, want the registry's reasoning = false")
	}
	if levels := got.profile.ReasoningEffortLevels(); len(levels) != 0 {
		t.Errorf("reasoning effort levels = %v, want none for reasoning = false", levels)
	}
	if gotCommunicate := subagentModelCommunicateDefinition(t, got.profile); !reflect.DeepEqual(gotCommunicate, wantCommunicate) {
		t.Error("communicate override changed after the plugin selection")
	}
	if adapter.listCalls() != 1 {
		t.Errorf("listing calls = %d, want 1", adapter.listCalls())
	}
}

func TestSelectSubagentModel_AllowanceGuardPrecedesEnumeration(t *testing.T) {
	t.Parallel()

	// The launch profile's own model (gpt-5.2) must also pass membership.
	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.2", "gpt-5.3")}
	adapter.name = "openai"
	client := registryClient(t, map[string]registry.Provider{
		"openai": {Base: "openai", APIKey: "k", Models: modelRows("gpt-5.3")},
	}, adapter)
	sess := newPluginModelSelectionSession(t, NewOpenAIProfile("gpt-5.2"), client, adapter, "gpt-5.3", nil)
	sess.mu.Lock()
	sess.delegationAllowance = 0
	sess.mu.Unlock()

	_, err := sess.selectSubagentModel(context.Background(), "", "reviewer")
	if err == nil || err.Error() != "delegation not permitted: your delegation_allowance is 0" {
		t.Fatalf("selectSubagentModel error = %v, want allowance guard error", err)
	}
	if adapter.listCalls() != 0 {
		t.Errorf("listing calls = %d, want 0", adapter.listCalls())
	}
}

// TestSelectSubagentModel_ExplicitModelRejectedWhenAbsentFromLiveList verifies
// the delegate-dispatch wiring: an explicit delegate model override that a
// successfully-fetched live listing doesn't contain fails the model selection
// (not just a warn-and-fallback), naming the requested model and a live
// alternative.
func TestSelectSubagentModel_ExplicitModelRejectedWhenAbsentFromLiveList(t *testing.T) {
	t.Parallel()

	// The launch profile's own model (gpt-5.2) must pass membership; the
	// requested override (gpt-9.9-does-not-exist) is deliberately absent.
	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.2", "gpt-5.3")}
	adapter.name = "openai"
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.2")),
		withAdapter(adapter),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)

	_, err := sess.selectSubagentModel(context.Background(), "gpt-9.9-does-not-exist", "")
	if err == nil {
		t.Fatal("selectSubagentModel with an unavailable explicit model = nil error, want non-nil")
	}
	if !strings.Contains(err.Error(), "gpt-9.9-does-not-exist") {
		t.Fatalf("error = %q, want it to name the requested model", err.Error())
	}
	if !strings.Contains(err.Error(), "gpt-5.3") {
		t.Fatalf("error = %q, want it to name a live alternative %q", err.Error(), "gpt-5.3")
	}
}

// TestSelectSubagentModel_ExplicitModelEnumerationFailure_FailsOpen verifies
// that an explicit delegate model override still succeeds unvalidated when the
// instance can't be listed (fail-open, matching resolveModelSwitchTarget's
// SetModel behavior).
func TestSelectSubagentModel_ExplicitModelEnumerationFailure_FailsOpen(t *testing.T) {
	t.Parallel()

	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.2")}
	adapter.name = "openai"
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.2")),
		withAdapter(adapter),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)
	adapter.err = errors.New("models endpoint disabled")

	got, err := sess.selectSubagentModel(context.Background(), "gpt-9.9-unverifiable", "")
	if err != nil {
		t.Fatalf("selectSubagentModel with an unlistable instance should fail open, got error: %v", err)
	}
	if got.profile.Model() != "gpt-9.9-unverifiable" {
		t.Fatalf("profile model = %q, want unverified override %q", got.profile.Model(), "gpt-9.9-unverifiable")
	}
}

func newPluginModelSelectionSession(
	t *testing.T,
	base *provider.Profile,
	client *llm.Client,
	adapter *pluginModelListAdapter,
	pluginModel string,
	resolver func(string) (*provider.Profile, error),
) *Session {
	t.Helper()
	sess := newSession(t,
		withProfile(base),
		withClient(client),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			ResolveProfile:   resolver,
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)
	adapter.resetListCalls()
	sess.plugins.agents = map[string]plugin.Agent{
		"reviewer": {
			Name:       "reviewer",
			Model:      pluginModel,
			PluginName: "test-plugin",
		},
	}
	return sess
}

func assertSelectedPluginModel(
	t *testing.T,
	got subagentModelSelection,
	wantRequested string,
	wantProfileID string,
	wantModel string,
	wantContextWindow int,
) {
	t.Helper()
	if got.requestedModel != wantRequested {
		t.Errorf("requestedModel = %q, want %q", got.requestedModel, wantRequested)
	}
	if got.profile == nil {
		t.Fatal("profile = nil")
	}
	if got.profile.ID() != wantProfileID || got.profile.Model() != wantModel {
		t.Errorf(
			"profile = %q/%q, want %q/%q",
			got.profile.ID(),
			got.profile.Model(),
			wantProfileID,
			wantModel,
		)
	}
	if got.profile.ContextWindowSize() != wantContextWindow {
		t.Errorf(
			"context window = %d, want the registry's %d",
			got.profile.ContextWindowSize(),
			wantContextWindow,
		)
	}
	if got.warning != nil {
		t.Errorf("warning = %#v, want nil", got.warning)
	}
}

func assertPluginFallback(
	t *testing.T,
	got subagentModelSelection,
	wantRequested string,
	wantProfileID string,
	wantModel string,
	wantReason string,
) {
	t.Helper()
	if got.requestedModel != wantRequested {
		t.Errorf("requestedModel = %q, want %q", got.requestedModel, wantRequested)
	}
	if got.profile == nil {
		t.Fatal("profile = nil")
	}
	if got.profile.ID() != wantProfileID || got.profile.Model() != wantModel {
		t.Errorf(
			"profile = %q/%q, want %q/%q",
			got.profile.ID(),
			got.profile.Model(),
			wantProfileID,
			wantModel,
		)
	}
	if got.warning == nil {
		t.Fatal("warning = nil, want plugin fallback warning")
	}
	if !strings.Contains(got.warning.Message, wantReason) {
		t.Errorf("warning message = %q, want reason %q", got.warning.Message, wantReason)
	}
}

func subagentModelCommunicateDefinition(t *testing.T, profile *provider.Profile) llm.ToolDefinition {
	t.Helper()
	for _, def := range profile.ToolDefinitions() {
		if def.Name == "communicate" {
			return def
		}
	}
	t.Fatal("profile has no communicate definition")
	return llm.ToolDefinition{}
}

// A subagent reaches the transcript first as the coordinator's `delegate` tool
// call: a commandExecution item whose callId is the one the subagent's own
// record names as originToolCallId, whose description is the call's intent,
// and whose output is the launch receipt, settled as soon as the receipt
// returns. A client that loses that callId, or reads a settled call as a
// finished subagent, shows every running subagent as "done"; a hand-built item
// can't catch that, because it only carries the fields its author thought of.
//
// This test is the corpus for those rows. It announces the calls and returns
// their results the way a session records them (one ASSISTANT entry, one
// TOOL_RESULTS entry) and projects both turns through apptranscript the way
// history reaches the wire. The delegate and both delegate_send calls run for
// real, on a session whose child blocks in its first model call until the
// recording lets it answer. The first send waits for the child to reach that
// call, so it always steers a running delegate. The second waits for the
// delegate's reply: it is sent once the delegate has gone idle, and returns
// the reply the child's next generation gives it. The shell and task_list
// outputs are hand-written text, since those rows read only their calls'
// intents and states. The phone's transcript row tests read the file this
// test pins.
//
// Regenerate after an intentional change with `make fuzz-goldens`
// (wire_fixture_test.go).

// subagentWireFixturePath is the committed corpus the phone reads.
const subagentWireFixturePath = "testdata/subagentwire/calls.json"

type subagentWireCall struct {
	id     string
	tool   string
	args   map[string]any
	output string
	state  json.RawMessage
}

// The delegate's id, its child session's id and the session's state
// directory are minted per run; the corpus records each as one of these.
const (
	subagentWireDelegateID   = "dlg_02wMz5TxvSettleRace001"
	subagentWireChildSession = "02wMz5TxvChildSession1"
	subagentWireStateDir     = "/home/jesse/.local/state/evener"
)

// The waiting send's question, and the reply the delegate gives it.
const (
	subagentWireQuestion = "Is drain ordering safe now?"
	subagentWireReply    = "Yes: tree settle now waits for the drain, and a test pins the order."
)

// subagentWireSession is a session that can delegate, whose children block
// in their first model call until the returned answer func is called (or the
// test ends): a delegate it starts stays running until the recording lets it
// answer. The channel it returns closes when a child reaches that call. A
// child answers through its result tool, and answers the waiting send's
// question with subagentWireReply.
func subagentWireSession(t *testing.T) (*Session, string, <-chan struct{}, func()) {
	t.Helper()
	stateDir := realTempDirForTest(t)
	reached := make(chan struct{})
	var reachedOnce, releaseOnce sync.Once
	release := make(chan struct{})
	answer := func() { releaseOnce.Do(func() { close(release) }) }
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
		reachedOnce.Do(func() { close(reached) })
		<-release
		// The request carries the whole history, so only the generation the
		// question started sees it.
		if requestContainsText(req, subagentWireQuestion) {
			return agenttest.FinalResponse(subagentWireReply)
		}
		return agenttest.FinalResponse("Fixed the race between tree settle and the drain.")
	}})
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	workspace := realTempDirForTest(t)
	s, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		// The host's sandbox facts fixed, so the receipt is the same on every
		// machine.
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(workspace)},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// Cleanups run last-registered first: the child's model call returns
	// before the session closes.
	t.Cleanup(s.Close)
	t.Cleanup(answer)
	return s, stateDir, reached, answer
}

// arguments is the call's arguments as the model sends them.
func (c subagentWireCall) arguments(t *testing.T) json.RawMessage {
	t.Helper()
	args, err := json.Marshal(c.args)
	if err != nil {
		t.Fatalf("%s arguments: %v", c.id, err)
	}
	return args
}

// run executes one call on the session the way its tool round does, failing
// the test on an error result.
func (c subagentWireCall) run(t *testing.T, s *Session) subagentWireCall {
	t.Helper()
	res := executeDelegateTool(context.Background(), s, c.id, c.tool, c.args)
	if res.IsError {
		t.Fatalf("%s: the %s call failed: %s", c.id, c.tool, res.Output)
	}
	c.output, c.state = res.Output, res.ToolState
	return c
}

func TestSubagentCallWireFixtures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, stateDir, childRunning, answer := subagentWireSession(t)
		delegate := subagentWireCall{
			id:   "call_delegate_1",
			tool: "delegate",
			args: map[string]any{
				"prompt": "Find and fix the race between tree settle and the drain.",
				"name":   "settle-race",
				"intent": "Fix race in tree settle",
			},
		}.run(t, s)
		var receipt delegateCreateResult
		if err := json.Unmarshal([]byte(delegate.output), &receipt); err != nil || receipt.DelegateID == "" {
			t.Fatalf("delegate receipt %q names no delegate: %v", delegate.output, err)
		}
		// The send steers the delegate only once its child is in its model call,
		// so it always finds the delegate running.
		select {
		case <-childRunning:
		case <-time.After(30 * time.Second):
			t.Fatal("the delegate's child never reached its first model call")
		}
		steer := subagentWireCall{
			id:   "call_send_1",
			tool: "delegate_send",
			args: map[string]any{"to": receipt.DelegateID, "content": "Also check drain ordering.", "intent": "Tell it to check drain ordering"},
		}.run(t, s)
		// Let the child answer, and send the question once the delegate is idle.
		answer()
		requireDelegateIdle(t, s, receipt.DelegateID)
		waiting := subagentWireCall{
			id:   "call_send_2",
			tool: "delegate_send",
			args: map[string]any{"to": receipt.DelegateID, "content": subagentWireQuestion, "max_wait_ms": 60000, "intent": "Ask whether drain ordering is safe"},
		}.run(t, s)
		calls := []subagentWireCall{
			delegate,
			steer,
			waiting,
			{
				id:     "call_shell_1",
				tool:   "shell",
				args:   map[string]any{"command": "go test ./agent/...", "intent": "Run the agent tests"},
				output: "ok  \tprimeradiant.com/evener/agent\t12.3s",
			},
			{
				id:     "call_tasks_1",
				tool:   "task_list",
				args:   map[string]any{"operation": "update", "id": 3, "status": "done"},
				output: `{"tasks":[{"id":3,"status":"done"}]}`,
			},
		}

		announce := llm.Message{Role: llm.RoleAssistant}
		results := llm.Message{Role: llm.RoleTool}
		for _, call := range calls {
			announce.Content = append(announce.Content, llm.ContentPart{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: call.id, Name: call.tool, Arguments: call.arguments(t)},
			})
			results.Content = append(results.Content, llm.ContentPart{
				Kind:       llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{ToolCallID: call.id, Name: call.tool, Content: call.output, ToolState: call.state},
			})
		}
		reg := apptranscript.NewToolCallRegistry()
		items, _ := apptranscript.ProjectTurnParts("turn_1", 1, schema.Turn{Kind: schema.TurnAssistant, Message: announce, Timestamp: wireFixtureStart}, reg, nil, nil)
		resultItems, _ := apptranscript.ProjectTurnParts("turn_1", 2, schema.Turn{Kind: schema.TurnToolResults, Message: results, Timestamp: wireFixtureStart.Add(2 * time.Second)}, reg, nil, nil)
		items = append(items, resultItems...)

		relocate := strings.NewReplacer(
			receipt.DelegateID, subagentWireDelegateID,
			receipt.ChildSessionID, subagentWireChildSession,
			stateDir, subagentWireStateDir,
		)
		checkWireFixture(t, subagentWireFixturePath, struct {
			Note  string               `json:"note"`
			Items []appwire.ThreadItem `json:"items"`
		}{
			Note:  "One ASSISTANT entry announcing delegate, two delegate_sends, shell (with an intent) and task_list (without one), and the TOOL_RESULTS entry answering them, projected through apptranscript. The delegate and delegate_send calls ran for real (the delegate's id, its child session's id and the state directory fixed): the first send steered the running delegate, and the second, sent once it was idle, waited for and returned its reply (its run times fixed too). The shell and task_list outputs are hand-written text.",
			Items: toolWireRelocated(t, items, func(encoded string) string { return subagentWireRunTimesFixed(t, relocate.Replace(encoded)) }),
		}, "the AppWire package, frontend and iPhone tests that read it")
	})
}

// requireDelegateIdle waits until every other goroutine in the test's synctest
// bubble is blocked, then asserts delegateID's generation has finished and the
// delegate reads idle. It reads the controller's own state: the session's
// event stream is best effort and could drop the idle event.
func requireDelegateIdle(t *testing.T, s *Session, delegateID string) {
	t.Helper()
	synctest.Wait()
	aggregate := delegateAggregateSnapshot(t, s.delegateController, delegateID)
	if aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
		t.Fatalf("the quiet delegate reads phase %v with run open %v, want idle with no run open", aggregate.Phase, aggregate.CurrentRunOpen)
	}
}

// subagentWireRunTimes are the run times a delegate_send result carries,
// which are the clock's, in the order a run's times must fall, each with the
// time after the fixture's start the fixture records it at.
var subagentWireRunTimes = []struct {
	field string
	after time.Duration
}{
	{"run_started_at", time.Second},
	{"latest_activity_at", 1500 * time.Millisecond},
	{"run_ended_at", 2 * time.Second},
}

// subagentWireRunTimesFixed records each run time as a fixed time after the
// fixture's start, by field, so two equal times can't swap places. It first
// checks the recorded times are real and in order (started, then latest
// activity, then ended), and that none appears escaped inside a string the
// replacement can't reach.
func subagentWireRunTimesFixed(t *testing.T, encoded string) string {
	t.Helper()
	var previous time.Time
	for i, run := range subagentWireRunTimes {
		if strings.Contains(encoded, `\"`+run.field+`\"`) {
			t.Fatalf("a %s appears escaped inside a string, where the fixture can't fix it", run.field)
		}
		pattern := regexp.MustCompile(`"` + run.field + `":"([^"]*)"`)
		matches := pattern.FindAllStringSubmatch(encoded, -1)
		if len(matches) == 0 {
			t.Fatalf("the waiting send's result carries no %s", run.field)
		}
		var recorded time.Time
		for _, match := range matches {
			at, err := time.Parse(time.RFC3339Nano, match[1])
			if err != nil {
				t.Fatalf("%s %q isn't a time: %v", run.field, match[1], err)
			}
			recorded = at
		}
		if i > 0 && recorded.Before(previous) {
			t.Fatalf("%s %v is before %s %v", run.field, recorded, subagentWireRunTimes[i-1].field, previous)
		}
		previous = recorded
		encoded = pattern.ReplaceAllLiteralString(encoded, `"`+run.field+`":"`+wireFixtureStart.Add(run.after).Format(time.RFC3339Nano)+`"`)
	}
	return encoded
}

// A finished subagent's outcome reaches the phone through delegates/list.
// This corpus records the compact domain response and a resumed run with
// identical timestamps, so clients must join reports by run generation.
// The legacy tree response remains recorded for consumers of that fixture:
// the thread/read roster drops the report (appwire.SlimDelegateForRoster), so
// the transcript's subagent row reads it from the same tree the Subagents list
// does. The row picks its line from the delegate's outcome, packet kind and
// message, and a hand-built tree carries only the fields its author thought
// of — a report the hub sends JSON-encoded, or a stop that arrives as a
// cancelled outcome with the stop message, would pass a hand-built test and
// fail on the wire.
//
// This test is the corpus for those rows. It finishes three subagents the way
// a run does (delegateFinishFromRun, the journal events the controller
// appends) — one that reported, one the user stopped, one that failed — and
// reads the session's activity tree as evener/jobs/list answers it.
//
// Regenerate after an intentional change with `make fuzz-goldens`
// (wire_fixture_test.go).

// subagentOutcomeWireFixturePath is the committed corpus the phone reads.
const subagentOutcomeWireFixturePath = "testdata/subagentwire/outcomes.json"

func TestSubagentOutcomeWireFixtures(t *testing.T) {
	t.Parallel()
	stateDir := realTempDirForTest(t)
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	runs := []struct {
		id     string
		title  string
		inputs delegateTerminalRunInputs
	}{
		{
			id:    "dlg_reported",
			title: "Fix race in tree settle",
			inputs: delegateTerminalRunInputs{
				result:       "Fixed the race: settle now waits for the drain.\n\nThe new test covers both orders.",
				communicated: true,
			},
		},
		{
			id:     "dlg_stopped",
			title:  "Bisect the flaky test",
			inputs: delegateTerminalRunInputs{runErr: context.Canceled, stoppedByUser: true},
		},
		{
			id:     "dlg_failed",
			title:  "Update the lockfile",
			inputs: delegateTerminalRunInputs{runErr: errors.New("provider returned 500\nretry-after: 30")},
		},
	}
	for i, run := range runs {
		descriptor := stableReadonlyDescriptor(s, run.id)
		descriptor.Name = strings.TrimPrefix(run.id, "dlg_") + "-delegate"
		descriptor.Task = run.title
		descriptor.Description = run.title
		started := wireFixtureStart.Add(time.Duration(i) * time.Minute)
		inputs := run.inputs
		inputs.descriptor = descriptor
		inputs.startedAt = started
		inputs.latestActivityAt = started.Add(20 * time.Second)
		inputs.endedAt = started.Add(30 * time.Second)
		seedStableReadonlyFinish(t, s, run.id, descriptor, started, delegateFinishFromRun(inputs), true)
	}

	delegates, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	delegates.Context.Epoch = "fixture"
	delegateWire, err := json.Marshal(delegates)
	if err != nil {
		t.Fatal(err)
	}
	delegateWire = []byte(strings.ReplaceAll(string(delegateWire), s.ID(), "root"))

	tree, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("JobActivityTree: %v", err)
	}
	for _, run := range runs {
		stableReadonlyActivityRow(t, tree, run.id)
	}
	// A failed run's cause rides beside its reason code: the error's first
	// line, on the activity tree, the status roster and delegate/updated.
	if got := stableReadonlyActivityRow(t, tree, "dlg_failed"); got["reason"] != "run_error" || got["error"] != "provider returned 500" {
		t.Fatalf("failed row reason=%v error=%v, want reason run_error and error %q", got["reason"], got["error"], "provider returned 500")
	}
	if got := stableReadonlyActivityRow(t, tree, "dlg_reported"); got["error"] != nil {
		t.Fatalf("reported row error=%v, want none", got["error"])
	}
	var failedRow delegateSnapshot
	for _, row := range s.delegateController.Snapshot().rows {
		if row.id == "dlg_failed" {
			failedRow = row
		}
	}
	status := delegateStatusInfoFromSnapshot(wireFixtureStart, s.ID(), failedRow)
	if status.Error != "provider returned 500" {
		t.Fatalf("status error=%q, want %q", status.Error, "provider returned 500")
	}
	if updated := delegateUpdatedDataFromStatus(status); updated.Error != "provider returned 500" {
		t.Fatalf("delegate/updated error=%q, want %q", updated.Error, "provider returned 500")
	}
	// The session's id is minted per run; the corpus names it "root".
	encoded, err := json.Marshal(appwire.JobsListResponse{Data: tree})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var response json.RawMessage = []byte(strings.ReplaceAll(string(encoded), s.ID(), "root"))

	projectedNotification := func(row delegateSnapshot) (json.RawMessage, appwire.EvenerDelegateInfo) {
		t.Helper()
		data := delegateUpdatedDataFromStatus(delegateFrameStatusInfo(wireFixtureStart, s.ID(), row))
		projector := appprojector.NewAppEventProjector(s.ID(), bucketref.RefFor("", s.ID()))
		notifications := projector.Project(events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: s.ID(), Data: data})
		if len(notifications) != 1 {
			t.Fatalf("projected notifications = %+v, want one", notifications)
		}
		params, ok := notifications[0].Params.(appwire.EvenerDelegateParams)
		if !ok {
			t.Fatalf("projected params = %T, want appwire.EvenerDelegateParams", notifications[0].Params)
		}
		wire, err := json.Marshal(struct {
			Method string                       `json:"method"`
			Params appwire.EvenerDelegateParams `json:"params"`
		}{Method: notifications[0].Method, Params: params})
		if err != nil {
			t.Fatal(err)
		}
		wire = []byte(strings.ReplaceAll(string(wire), s.ID(), "root"))
		return wire, params.Delegate
	}
	snapshot := func(delegateID string) delegateSnapshot {
		t.Helper()
		for _, row := range s.delegateController.Snapshot().rows {
			if row.id == delegateID {
				return row
			}
		}
		t.Fatalf("controller snapshot missing %s", delegateID)
		return delegateSnapshot{}
	}
	delegateRow := func(page appwire.SessionDelegatesResponse, delegateID string) appwire.SessionDelegate {
		t.Helper()
		for _, row := range page.Delegates {
			if row.DelegateID == delegateID {
				return row
			}
		}
		t.Fatalf("delegates response missing %s", delegateID)
		return appwire.SessionDelegate{}
	}
	encodeDelegates := func(page appwire.SessionDelegatesResponse) json.RawMessage {
		t.Helper()
		page.Context.Epoch = "fixture"
		wire, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		return []byte(strings.ReplaceAll(string(wire), s.ID(), "root"))
	}

	// Same timestamps deliberately demonstrate that generation, not a clock,
	// distinguishes a resumed run's report from its predecessor.
	c := s.delegateController
	nextPacket := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"Second run report."`)}
	c.mu.Lock()
	_, err = c.appendLocked(
		delegateControllerRunStartedEvent("dlg_reported", 2, delegatestore.TriggerOwnerInput, wireFixtureStart),
		// An update the resumed run posted before reporting: delegates/list
		// and its reportPreview read only the report.
		delegatestore.Event{
			Kind:         delegatestore.EventDelegateUpdatePosted,
			DelegateID:   "dlg_reported",
			UpdatePosted: &delegatestore.UpdatePosted{Generation: 2, Message: "Need the schema before I continue."},
		},
	)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	resumedOpen, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	resumedOpenWire := encodeDelegates(resumedOpen)
	resumedOpenNotification, openFrame := projectedNotification(snapshot("dlg_reported"))
	openRow := delegateRow(resumedOpen, "dlg_reported")
	if openFrame.RunGeneration != openRow.RunGeneration || openFrame.ProjectionRevision != openRow.ProjectionRevision {
		t.Fatalf("resumed-open frame generation/revision=%d/%d, read=%d/%d", openFrame.RunGeneration, openFrame.ProjectionRevision, openRow.RunGeneration, openRow.ProjectionRevision)
	}
	if openFrame.Outcome != "" || openFrame.Reason != "" || openFrame.Error != "" || openFrame.RunEndedAt != "" || openFrame.Terminal || openFrame.ReportPreview != "" {
		t.Fatalf("resumed-open frame retained a prior ending: %+v", openFrame)
	}

	c.mu.Lock()
	_, err = c.appendLocked(delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: "dlg_reported", generation: 2}), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", wireFixtureStart.Add(30*time.Second), delegatetree.DeliveryID("dlg_reported", 2), &nextPacket))
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	resumedWire := encodeDelegates(resumed)
	resumedFinishedNotification, finishedFrame := projectedNotification(snapshot("dlg_reported"))
	finishedRow := delegateRow(resumed, "dlg_reported")
	if finishedFrame.RunGeneration != finishedRow.RunGeneration || finishedFrame.ProjectionRevision != finishedRow.ProjectionRevision || finishedFrame.Outcome != finishedRow.Outcome || finishedFrame.ReportPreview != finishedRow.ReportPreview {
		t.Fatalf("resumed-finished frame/read mismatch: frame=%+v read=%+v", finishedFrame, finishedRow)
	}
	checkWireFixture(t, subagentOutcomeWireFixturePath, struct {
		Note                         string          `json:"note"`
		Response                     json.RawMessage `json:"response"`
		DelegatesResponse            json.RawMessage `json:"delegatesResponse"`            //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
		ResumedDelegatesResponse     json.RawMessage `json:"resumedDelegatesResponse"`     //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
		ResumedOpenDelegatesResponse json.RawMessage `json:"resumedOpenDelegatesResponse"` //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
		ResumedOpenNotification      json.RawMessage `json:"resumedOpenNotification"`      //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
		ResumedFinishedNotification  json.RawMessage `json:"resumedFinishedNotification"`  //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
	}{
		Note:                         "evener/jobs/list's answer for a coordinator with three finished subagents: one that reported, one the user stopped, one whose provider failed. Each is finished through delegateFinishFromRun and the controller's journal events, and read through Session.JobActivityTree; the session id is written as root.",
		Response:                     response,
		DelegatesResponse:            delegateWire,
		ResumedDelegatesResponse:     resumedWire,
		ResumedOpenDelegatesResponse: resumedOpenWire,
		ResumedOpenNotification:      resumedOpenNotification,
		ResumedFinishedNotification:  resumedFinishedNotification,
	}, "the AppWire package, frontend and iPhone tests that read it")
}

// TestSubagentSeesFailingInputExcerpt drives the real delegate path with a
// scripted child whose first model turn emits a write_file call with truncated
// JSON arguments — the production failure mode behind "unexpected end of JSON
// input" — and asserts the subagent's NEXT model-facing request carries the
// failing-input excerpt in the error tool result. This proves the coaching a
// subagent actually receives quotes the bit of its own output that failed
// parsing, not just a bare parse error.
func TestSubagentSeesFailingInputExcerpt(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	env := &agenttest.DenyEnv{WorkDir: lifecycleWorkDir}
	stateDir := t.TempDir()

	parentClient := llm.NewClient()
	parentClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("parent")
	}})

	// The child's script: turn 1 emits a write_file call whose arguments are
	// truncated mid-string (unrepairable; RepairJSON only fixes escapes).
	const truncatedArgs = `{"content": "# Report\n\nall work so far...", "file_path": "/tmp/report.md`
	var childAdapter *agenttest.FakeAdapter
	var factoryCalls atomic.Int64
	factory := func() *llm.Client {
		factoryCalls.Add(1)
		childAdapter = &agenttest.FakeAdapter{Provider: "openai"}
		childAdapter.SetSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "call_truncated",
					Name:      "write_file",
					Arguments: []byte(truncatedArgs),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("child recovered and done")
			},
		})
		c := llm.NewClient()
		c.Register(childAdapter)
		registerTestSessionNamer(c)
		return c
	}

	cfg := SessionConfig{
		StateDir:              stateDir,
		clock:                 clk,
		MaxSubagentDepth:      1,
		MaxToolRoundsPerInput: 10,
		LLMSleep:              func(_ context.Context, d time.Duration) error { clk.Sleep(d); return nil },
	}
	cfg.testOnly.childClientFactory = factory

	sess, err := NewSession(parentClient, withTestSessionNamer(parentClient, NewOpenAIProfile("gpt-5.2")), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		for range sess.Events() {
		}
		close(drainDone)
	}()
	defer func() {
		sess.Close()
		<-drainDone
	}()

	ctx := tripwireCtx(t)
	res := sess.createDelegate(ctx, delegateArgs{Task: "write the report", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", res.TranscriptRef, err)
	}
	child := sess.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	<-done
	if factoryCalls.Load() != 1 {
		t.Fatalf("childClientFactory calls = %d, want 1", factoryCalls.Load())
	}
	if childAdapter == nil {
		t.Fatal("child adapter was never created")
	}

	reqs := childAdapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("child adapter requests = %d, want 2 (malformed turn + recovery turn)", len(reqs))
	}

	// The second request is what the subagent's model sees AFTER the failed
	// call: it must carry the error tool result quoting the failing input.
	recovery, err := json.Marshal(reqs[1])
	if err != nil {
		t.Fatalf("marshal recovery request: %v", err)
	}
	got := string(recovery)
	for _, want := range []string{
		"arguments were not valid JSON",
		"unexpected end of JSON input",
		"near byte",
		`\u003e\u003e\u003e`, // json.Marshal escapes ">" as \u003e
		"/tmp/report.md",
		"Send a single JSON object",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("subagent recovery request missing %q\nrequest: %s", want, got)
		}
	}
	packet := loadDelegateTerminalPacket(t, sess, res.DelegateID)
	var output string
	if err := json.Unmarshal(packet.Message, &output); err != nil {
		t.Fatalf("decode stable terminal message: %v", err)
	}
	if !strings.Contains(output, "child recovered") {
		t.Fatalf("subagent did not report recovery: output=%q", output)
	}

	// The child's durable transcript must preserve the model's raw argument
	// bytes verbatim — the post-mortem sees what the child actually sent,
	// not just the replay-safe empty object.
	childTranscriptPath := schema.SessionTranscriptPath(stateDir, childID)
	childLines := readTranscriptLines(t, childTranscriptPath)
	requireTranscriptRawArguments(t, childLines, truncatedArgs)
	_, childEntries, _, err := transcriptview.ReadTranscript(context.Background(), childTranscriptPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	childCall, ok := findToolCallInHistory(ResumeHistory(childEntries), "call_truncated")
	if !ok {
		t.Fatalf("child history missing the truncated call_truncated")
	}
	if got := string(childCall.Arguments); got != "{}" {
		t.Fatalf("child call_truncated arguments = %q, want the replay-safe {}", got)
	}
	if got := childCall.RawArguments; got != truncatedArgs {
		t.Fatalf("child call_truncated raw arguments = %q, want the truncated bytes verbatim %q", got, truncatedArgs)
	}
}

// TestSubagentUnquotedKeyToolCallRecoversAndExecutes drives the real delegate
// path with a scripted child whose first model turn emits a task_list call
// with a bare identifier object key — the observed session-034TMrIEL8VtHauQnvpW0I
// failure shape. The unquoted-key repair must recover the call inside the
// child so it executes, and the child's next model-facing request must not
// carry the invalid-JSON coaching at all.
func TestSubagentUnquotedKeyToolCallRecoversAndExecutes(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	env := &agenttest.DenyEnv{WorkDir: lifecycleWorkDir}
	stateDir := t.TempDir()

	parentClient := llm.NewClient()
	parentClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("parent")
	}})

	// The child's script: turn 1 emits a task_list add call whose top-level
	// key is unquoted (recoverable by the unquoted-key repair); turn 2 wraps up.
	const unquotedArgs = `{add: [{"type": "implement", "description": "child task", "prompt": "do the work"}]}`
	var childAdapter *agenttest.FakeAdapter
	factory := func() *llm.Client {
		childAdapter = &agenttest.FakeAdapter{Provider: "openai"}
		childAdapter.SetSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "call_unq",
					Name:      "task_list",
					Arguments: []byte(unquotedArgs),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("child recovered and done")
			},
		})
		c := llm.NewClient()
		c.Register(childAdapter)
		registerTestSessionNamer(c)
		return c
	}

	cfg := SessionConfig{
		StateDir:              stateDir,
		clock:                 clk,
		MaxSubagentDepth:      1,
		MaxToolRoundsPerInput: 10,
		LLMSleep:              func(_ context.Context, d time.Duration) error { clk.Sleep(d); return nil },
	}
	cfg.testOnly.childClientFactory = factory

	sess, err := NewSession(parentClient, withTestSessionNamer(parentClient, NewOpenAIProfile("gpt-5.2")), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		for range sess.Events() {
		}
		close(drainDone)
	}()
	defer func() {
		sess.Close()
		<-drainDone
	}()

	ctx := tripwireCtx(t)
	res := sess.createDelegate(ctx, delegateArgs{Task: "track the child task", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", res.TranscriptRef, err)
	}
	child := sess.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	<-done
	if childAdapter == nil {
		t.Fatal("child adapter was never created")
	}

	reqs := childAdapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("child adapter requests = %d, want 2 (recovered call turn + final turn)", len(reqs))
	}
	recovery, err := json.Marshal(reqs[1])
	if err != nil {
		t.Fatalf("marshal recovery request: %v", err)
	}
	got := string(recovery)
	if strings.Contains(got, "arguments were not valid JSON") {
		t.Fatalf("recovered call still surfaced the invalid-JSON coaching:\n%s", got)
	}
	if !strings.Contains(got, `"name":"task_list"`) && !strings.Contains(got, `"Name":"task_list"`) {
		t.Fatalf("recovery request missing the executed task_list call or result:\n%s", got)
	}
	// The recovered call executed: its tool result is present and is not an error.
	var sawTaskResult bool
	for _, msg := range reqs[1].Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.Name == "task_list" {
				sawTaskResult = true
				if part.ToolResult.IsError {
					t.Fatalf("recovered task_list result is an error: %+v", part.ToolResult)
				}
			}
		}
	}
	if !sawTaskResult {
		t.Fatalf("recovery request has no task_list tool result:\n%s", got)
	}

	packet := loadDelegateTerminalPacket(t, sess, res.DelegateID)
	var output string
	if err := json.Unmarshal(packet.Message, &output); err != nil {
		t.Fatalf("decode stable terminal message: %v", err)
	}
	if !strings.Contains(output, "child recovered") {
		t.Fatalf("subagent did not report recovery: output=%q", output)
	}

	// The child's durable transcript preserves the raw unquoted text verbatim.
	childTranscriptPath := schema.SessionTranscriptPath(stateDir, childID)
	childLines := readTranscriptLines(t, childTranscriptPath)
	requireTranscriptRawArguments(t, childLines, unquotedArgs)
	_, childEntries, _, err := transcriptview.ReadTranscript(context.Background(), childTranscriptPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	childCall, ok := findToolCallInHistory(ResumeHistory(childEntries), "call_unq")
	if !ok {
		t.Fatalf("child history missing the recovered call_unq")
	}
	if got := string(childCall.Arguments); got != "{}" {
		t.Fatalf("child call_unq arguments = %q, want the replay-safe {}", got)
	}
	if got := childCall.RawArguments; got != unquotedArgs {
		t.Fatalf("child call_unq raw arguments = %q, want the unquoted bytes verbatim %q", got, unquotedArgs)
	}
}

func TestDelegateControllerSteerAfterRequestBindWaitsForNextRequest(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "first"); err != nil {
		t.Fatalf("first Steer: %v", err)
	}
	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("first BeginModelRequest: %v", err)
	}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "next"); err != nil {
		t.Fatalf("second Steer: %v", err)
	}
	c.mu.Lock()
	pending := append([]delegateSteeringAdmission(nil), c.live["dlg_target"].pendingSteers...)
	c.mu.Unlock()
	if len(pending) != 1 || pending[0].entryID == "" {
		t.Fatalf("pending steers before next request = %#v", pending)
	}
	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("second BeginModelRequest: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.live["dlg_target"].pendingSteers) != 0 {
		t.Fatalf("next request did not bind later steer: %#v", c.live["dlg_target"].pendingSteers)
	}
}

func TestDelegateControllerLateSteeringEscalatesOnNextRequest(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	lease := startDelegateAttentionEvidenceGeneration(t, c, "dlg_target")
	attachDelegateSteerRuntime(t, c, lease.delegateID, afero.NewMemMapFs())

	first, err := c.BeginModelRequest(lease)
	if err != nil {
		t.Fatalf("BeginModelRequest first: %v", err)
	}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "late steering"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if _, _, err := c.CompleteModelRequest(first, first.runtime.delegateModelHistorySnapshot(), replay.Scope{}); err != nil {
		t.Fatalf("CompleteModelRequest first: %v", err)
	}
	before, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot before next request: %v", err)
	}
	if before.requirement != children.AttentionOnly {
		t.Fatalf("late steering escalated first request to %v, want attention-only", before.requirement)
	}

	if _, err := completeDelegateModelRequest(c, lease); err != nil {
		t.Fatalf("complete next model request: %v", err)
	}
	after, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("completionSnapshot after next request: %v", err)
	}
	if after.requirement != children.ReportRequired {
		t.Fatalf("next request requirement = %v, want report-required", after.requirement)
	}
}

func TestDelegateControllerModelSnapshotDefersUncompletedSteerUntilNextRequest(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	steerClaim, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("BeginSteerPersistence: %v", err)
	}
	entry, err := steerClaim.runtime.appendDelegateSteeringDurably("in-flight steer", steerClaim.entryID)
	if err != nil {
		t.Fatalf("append steering: %v", err)
	}

	current, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("current model request: %v", err)
	}
	if countMessageText(current, parentMessageAttribution+"in-flight steer") != 0 {
		t.Fatalf("uncompleted steer entered current request: %#v", current)
	}
	if _, err := c.CompleteSteerPersistence(steerClaim, entry); err != nil {
		t.Fatalf("CompleteSteerPersistence: %v", err)
	}
	next, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("next model request: %v", err)
	}
	if got := countMessageText(next, parentMessageAttribution+"in-flight steer"); got != 1 {
		t.Fatalf("next request contains in-flight steer %d times, want once: %#v", got, next)
	}
}

func TestDelegateControllerModelSnapshotDefersSteerAcceptedAfterRequestBind(t *testing.T) {
	c, runtime := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	modelClaim, err := c.BeginModelRequest(lease)
	if err != nil {
		t.Fatalf("BeginModelRequest: %v", err)
	}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, "late accepted steer"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	filtered, scope, err := c.CompleteModelRequest(modelClaim, runtime.delegateModelHistorySnapshot(), replay.Scope{})
	if err != nil {
		t.Fatalf("CompleteModelRequest: %v", err)
	}
	current := replay.Expand(filtered, scope)
	for _, turn := range filtered {
		if turn.Kind == schema.TurnSteering && turn.Message.Text() == parentMessageAttribution+"late accepted steer" {
			t.Fatalf("the controller's filtered turns retained the late accepted steer: %#v", filtered)
		}
	}
	if countMessageText(current, parentMessageAttribution+"late accepted steer") != 0 {
		t.Fatalf("late accepted steer entered already-bound request: %#v", current)
	}
	next, err := completeDelegateModelRequest(c, lease)
	if err != nil {
		t.Fatalf("next model request: %v", err)
	}
	if got := countMessageText(next, parentMessageAttribution+"late accepted steer"); got != 1 {
		t.Fatalf("next request contains late accepted steer %d times, want once: %#v", got, next)
	}
}

// The bound round records its unprojected fallback source from the controller's
// filtered turns, so a steer the controller defers cannot ride a failover:
// callModelWithFallback re-expands those same turns.
func TestDelegateFallbackSourceUsesControllerFilteredTurns(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	runtime := newSession(t, withStateDir(t.TempDir()), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		spawn:            spawnConfig{delegateController: c, delegateRootSessionID: "root-session"},
	}))
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	const input = "input before steering"
	runtime.appendTurn(schema.TurnUserInput, llm.User(input))
	// The steer's durable append lands while its persistence is in flight:
	// the turn a request bound before the append filters out.
	steerClaim, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("BeginSteerPersistence: %v", err)
	}
	const deferred = "deferred steer must wait for the next request"
	if _, err := steerClaim.runtime.appendDelegateSteeringDurably(deferred, steerClaim.entryID); err != nil {
		t.Fatalf("append steering: %v", err)
	}

	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	if got := countMessageText(history, parentMessageAttribution+deferred); got != 0 {
		t.Fatalf("the bound request presented the deferred steer %d times, want 0", got)
	}
	source := prepared.fallbackSource
	fallbackHistory := runtime.requestMessages(prepared.systemPrompt, replay.Expand(source.turns, source.scope))
	if got := countMessageText(fallbackHistory, input); got != 1 {
		t.Fatalf("the fallback source presented the initial input %d times, want 1", got)
	}
	if got := countMessageText(fallbackHistory, parentMessageAttribution+deferred); got != 0 {
		t.Fatalf("the fallback source presented the deferred steer %d times, want 0", got)
	}
}
