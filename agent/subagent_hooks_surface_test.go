package agent

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// subagentStartSentinel is the only text the fixture hook injects, so a
// request that carries it carries the hook's additionalContext and nothing the
// model or the test itself wrote.
const subagentStartSentinel = "SUBAGENT-START-SENTINEL"

// subagentStartFixture is a root session whose plugin declares a SubagentStart
// command hook matching the default child ("subagent"), the hook appending each
// run and its stdin to files so the test can count runs and read the identity
// the hook saw.
type subagentStartFixture struct {
	root    *Session
	adapter *agenttest.ScriptedAdapter
	marker  string
	stdin   string
}

// newSubagentStartFixture builds the root with one command hook per spec. A
// spec with an empty marker is the plain context hook; any spec may carry its
// own script.
func newSubagentStartFixture(t *testing.T, specs ...subagentStartHookSpec) subagentStartFixture {
	t.Helper()
	return newSubagentStartFixtureWithResponder(t, func(llm.Request) llm.Response {
		return agenttest.FinalResponse("child done")
	}, specs...)
}

// newSubagentStartFixtureWithResponder is newSubagentStartFixture with the
// child's scripted model reply chosen by the test: a run that must count as
// "already communicated" has to answer with the communicate tool, not bare text.
func newSubagentStartFixtureWithResponder(t *testing.T, respond func(llm.Request) llm.Response, specs ...subagentStartHookSpec) subagentStartFixture {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "subagent-start-runs")
	stdinPath := filepath.Join(dir, "subagent-start-input.jsonl")
	if len(specs) == 0 {
		specs = []subagentStartHookSpec{{}}
	}
	hooks := make([]any, 0, len(specs))
	for _, spec := range specs {
		hooks = append(hooks, map[string]any{"type": "command", "command": spec.script(marker, stdinPath)})
	}
	hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{"SubagentStart": []any{
		map[string]any{"matcher": "subagent", "hooks": hooks},
	}}})
	if err != nil {
		t.Fatalf("encode hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, "toolsmith", string(hooksJSON))

	client := llm.NewClient()
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: respond}
	client.Register(adapter)
	root := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		PluginDirs:       []string{pluginDir},
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly: testConfig{
			skipGitSnapshot:            true,
			minimalSystemPrompt:        true,
			sandboxProber:              bwrapCapableProber(t.TempDir()),
			disableDelegateIdleRelease: true,
		},
	}))
	return subagentStartFixture{root: root, adapter: adapter, marker: marker, stdin: stdinPath}
}

// subagentStartHookSpec is one SubagentStart command hook. When command is set
// it is used verbatim; otherwise the hook is the plain sentinel-context hook and
// output is printed after the run marker.
type subagentStartHookSpec struct {
	command string
}

func (spec subagentStartHookSpec) script(marker, stdinPath string) string {
	if spec.command != "" {
		return spec.command
	}
	output := `{"hookSpecificOutput":{"hookEventName":"SubagentStart","additionalContext":"` + subagentStartSentinel + `"}}`
	return "cat >> " + shellquote.Literal(stdinPath) +
		"; printf 'run\\n' >> " + shellquote.Literal(marker) +
		"; printf '%s' " + shellquote.Literal(output)
}

// subagentStartWarnings collects the root's warnings while the session runs,
// so a test can assert on the operator-facing lines without closing the root.
type subagentStartWarnings struct {
	mu   sync.Mutex
	seen []events.WarningData
}

func collectSubagentStartWarnings(sess *Session) *subagentStartWarnings {
	collected := &subagentStartWarnings{}
	go func() {
		for ev := range sess.Events() {
			if warning, ok := ev.Data.(events.WarningData); ok {
				collected.mu.Lock()
				collected.seen = append(collected.seen, warning)
				collected.mu.Unlock()
			}
		}
	}()
	return collected
}

func (c *subagentStartWarnings) snapshot() []events.WarningData {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]events.WarningData(nil), c.seen...)
}

// createDelegateThroughTheTool drives the `delegate` tool the model calls, not
// the legacy spawnAgent path, and returns the tool's decoded creation result.
func (f subagentStartFixture) createDelegateThroughTheTool(t *testing.T) delegateCreateResult {
	t.Helper()
	res := f.root.execTool(context.Background(), llm.ToolCallData{
		ID:        "subagent-start-create",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"harness task","delegation_allowance":0}`),
	}, "")
	if res.IsError {
		t.Fatalf("delegate tool failed: %s", res.Output)
	}
	var created delegateCreateResult
	if err := json.Unmarshal([]byte(res.Output), &created); err != nil {
		t.Fatalf("decode delegate tool result: %v (%s)", err, res.Output)
	}
	if created.ChildSessionID == "" || created.DelegateID == "" {
		t.Fatalf("delegate tool returned no ids: %s", res.Output)
	}
	return created
}

// waitForChildRunComplete waits for the child's current run to finish. The
// session reaches SessionIdle inside the run's settle, before the run's finalize
// tail clears sub.running, and a launch that lands in that window is steered
// into the run instead of starting a new one — so the test waits on the run
// itself.
func (f subagentStartFixture) waitForChildRunComplete(t *testing.T, childID string) *subagent {
	t.Helper()
	sub := f.root.getSub(childID)
	if sub == nil {
		t.Fatalf("delegate child %q is not retained", childID)
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for delegate child %q to finish its run", childID)
	}
	return sub
}

// firstRequestFor returns the first provider request the child made.
func firstRequestFor(t *testing.T, adapter *agenttest.ScriptedAdapter, childID string) llm.Request {
	t.Helper()
	var request llm.Request
	testwait.Until(t, "the child's first provider request", func() bool {
		for _, candidate := range adapter.Requests() {
			if candidate.SessionID == childID {
				request = candidate
				return true
			}
		}
		return false
	})
	return request
}

// subagentStartRunCount counts the runs the fixture hook recorded.
func subagentStartRunCount(t *testing.T, marker string) int {
	t.Helper()
	raw, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read hook marker: %v", err)
	}
	return len(strings.Fields(string(raw)))
}

// subagentStartHookContextTurns counts the child's hook-context steering turns
// that carry the sentinel, and reports whether each one is the wrapped text
// deliverHookContext queues.
func subagentStartHookContextTurns(child *Session) (int, bool) {
	count := 0
	wrapped := true
	// Older turns may be stubbed out of resident history, so read them hydrated.
	for _, turn := range child.hydrateResidentTurns(func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHookContext
	}) {
		if !strings.Contains(turn.Message.Text(), subagentStartSentinel) {
			continue
		}
		count++
		if turn.Message.Text() != wrapHookContext(subagentStartSentinel) {
			wrapped = false
		}
	}
	return count, wrapped
}

// TestSubagentStart_FiresOnceForADelegateToolSpawn proves the hook fires for a
// delegate the model created through the delegate tool, not only the legacy
// spawnAgent path, and that its context reaches the child's first request.
func TestSubagentStart_FiresOnceForADelegateToolSpawn(t *testing.T) {
	fixture := newSubagentStartFixture(t)
	created := fixture.createDelegateThroughTheTool(t)

	request := firstRequestFor(t, fixture.adapter, created.ChildSessionID)
	if got := requestText(request); !strings.Contains(got, subagentStartSentinel) {
		t.Fatalf("the child's first request omitted the SubagentStart context:\n%s", got)
	}

	if got := subagentStartRunCount(t, fixture.marker); got != 1 {
		t.Fatalf("SubagentStart hook runs = %d, want exactly one for one delegate", got)
	}

	child := fixture.root.getSub(created.ChildSessionID)
	if child == nil || child.sess == nil {
		t.Fatalf("delegate child %q is not retained", created.ChildSessionID)
	}
	if count, wrapped := subagentStartHookContextTurns(child.sess); count != 1 || !wrapped {
		t.Fatalf("child hook-context turns = %d (wrapped=%v), want exactly one wrapped copy", count, wrapped)
	}

	// The hook runs on the parent's runner but must see the CHILD's identity:
	// the agent type a matcher targets, and the child session id.
	raw, err := os.ReadFile(fixture.stdin)
	if err != nil {
		t.Fatalf("read hook input: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var in struct {
		AgentID   string `json:"agent_id"`
		AgentType string `json:"agent_type"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &in); err != nil {
		t.Fatalf("decode hook input: %v (%s)", err, lines[len(lines)-1])
	}
	if in.AgentID != created.ChildSessionID {
		t.Errorf("hook agent_id = %q, want the child session id %q", in.AgentID, created.ChildSessionID)
	}
	if in.AgentType != "subagent" {
		t.Errorf("hook agent_type = %q, want subagent", in.AgentType)
	}
}

// TestSubagentStart_SecondLaunchDoesNotDuplicateContext proves the delivery
// dedupe: the hook fires again for a second run on the same child, but a child
// that already holds its context receives no copy.
func TestSubagentStart_SecondLaunchDoesNotDuplicateContext(t *testing.T) {
	fixture := newSubagentStartFixture(t)
	created := fixture.createDelegateThroughTheTool(t)
	sub := fixture.waitForChildRunComplete(t, created.ChildSessionID)
	child := sub.sess

	relaunchDelegateThroughSend(t, fixture.root, created.DelegateID, "second assignment")
	fixture.waitForChildRunComplete(t, created.ChildSessionID)

	if got := subagentStartRunCount(t, fixture.marker); got != 2 {
		t.Fatalf("SubagentStart hook runs = %d, want one per launch (2)", got)
	}
	if count, wrapped := subagentStartHookContextTurns(child); count != 1 || !wrapped {
		t.Fatalf("child hook-context turns after the second launch = %d (wrapped=%v), want the single copy it already held", count, wrapped)
	}
}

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
		abortUnpersistedStableDelegateOutcome(t, outcome)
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
		abortUnpersistedStableDelegateOutcome(t, outcome)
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
		abortUnpersistedStableDelegateOutcome(t, outcome)
	}
}

// abortUnpersistedStableDelegateOutcome releases the delivery commit of a
// terminal inline delegate outcome the test only inspected, so the send path's
// durable state does not leak into the next test.
func abortUnpersistedStableDelegateOutcome(t *testing.T, outcome delegateSendOutcome) {
	t.Helper()
	if outcome.commit == nil {
		t.Fatal("terminal inline delegate outcome has no delivery commit")
	}
	if _, err := outcome.commit.Complete(false); err != nil {
		t.Fatalf("abort unpersisted inline delegate outcome: %v", err)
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
