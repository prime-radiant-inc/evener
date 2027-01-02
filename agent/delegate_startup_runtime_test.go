package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	tool "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// A delegate works its seeded list in order, and a later step's instructions
// often decide what an earlier step must build. The child's first model request
// therefore carries every step's title and prompt, not only the first.
func TestDelegateStartupRequestCarriesTheWholePlan(t *testing.T) {
	t.Parallel()
	root, adapter := newDelegateStartupFixture(t)
	plan := []taskpkg.TaskTemplate{
		{Title: "First step", Prompt: "PROMPT_FIRST: implement the parser."},
		{Title: "Second step", Prompt: "PROMPT_SECOND: render the result."},
		{Title: "Third step", Prompt: "PROMPT_THIRD: document the format."},
	}
	spawnDelegateWithPlan(t, root, "do the plan", plan)

	first := messagesText(adapter.waitFirstRequest(t).Messages)
	for _, want := range []string{
		"First step", "Second step", "Third step",
		"PROMPT_FIRST", "PROMPT_SECOND", "PROMPT_THIRD",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("first child request is missing %q:\n%s", want, first)
		}
	}
}

// A delegate with no tasks is unaffected: no plan reminder is injected.
func TestDelegateStartupWithoutTasksHasNoPlanReminder(t *testing.T) {
	t.Parallel()
	empty := taskpkg.NewTaskStore(t.TempDir(), "empty")
	if got := taskReminderFullWithPrompts(empty.View()); got != "" {
		t.Fatalf("empty store rendered a plan: %s", got)
	}

	root, adapter := newDelegateStartupFixture(t)
	spawnDelegateWithPlan(t, root, "BRIEF_ONLY", nil)

	first := messagesText(adapter.waitFirstRequest(t).Messages)
	if !strings.Contains(first, "BRIEF_ONLY") {
		t.Fatalf("first child request is missing its brief:\n%s", first)
	}
	if countCurrentTaskElements(first) > 0 {
		t.Fatalf("a delegate with no tasks received a plan reminder:\n%s", first)
	}
}

// The production steering path queues ONE message carrying the whole plan and
// the step to work first. Splitting it into a plan message plus a current-task
// message would reopen the crash window: a crash between the two writes leaves
// the plan announced with no step to work.
func TestDelegatePlanIsOneQueuedMessage(t *testing.T) {
	t.Parallel()
	root, _ := newDelegateStartupFixture(t)
	store := taskpkg.NewTaskStore(t.TempDir(), "child")
	if err := store.PopulateFromTemplates([]taskpkg.TaskTemplate{
		{Title: "First step", Prompt: "PROMPT_FIRST"},
		{Title: "Second step", Prompt: "PROMPT_SECOND"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := steerDelegatePlan(root, store); err != nil {
		t.Fatalf("steerDelegatePlan: %v", err)
	}

	root.mu.Lock()
	queued := root.inbox.SteeringSnapshot()
	root.mu.Unlock()
	if len(queued) != 1 {
		t.Fatalf("startup steering = %d messages, want exactly one: %#v", len(queued), queued)
	}
	if queued[0].Kind != events.SteeringKindTaskList {
		t.Fatalf("startup steering kind = %q, want %q", queued[0].Kind, events.SteeringKindTaskList)
	}
	assertCurrentTaskElement(t, queued[0].Text, 1, "PROMPT_FIRST")
	if !strings.Contains(queued[0].Text, "PROMPT_SECOND") {
		t.Fatalf("startup steering omits a later step's prompt:\n%s", queued[0].Text)
	}
}

// A role's workflow can put its own steps before the parent_tasks slot, so the
// step to work first is the first in-progress task, not the first task.
func TestDelegatePlanNamesTheInProgressStep(t *testing.T) {
	t.Parallel()
	root, adapter := newDelegateStartupFixture(t)
	root.plugins.agents["prefix-role"] = plugin.Agent{
		Name:       "prefix-role",
		AllTools:   true,
		PluginName: "test",
		Tasks: []taskpkg.TaskTemplate{
			{Title: "Role intro", Prompt: "ROLE_INTRO"},
			{Title: "Insert the parent's steps", Prompt: "placeholder", Insert: "parent_tasks"},
		},
	}
	created := root.createDelegate(context.Background(), delegateArgs{
		Task:                "do the seeded step",
		AgentType:           "prefix-role",
		TaskList:            []taskpkg.TaskTemplate{{Title: "Seeded step", Prompt: "SEEDED_PROMPT"}},
		DelegationAllowance: new(0),
	})
	if created.Err != nil {
		t.Fatalf("createDelegate: %v", created.Err)
	}

	first := messagesText(adapter.waitFirstRequest(t).Messages)
	assertCurrentTaskElement(t, first, 1, "ROLE_INTRO")
	if got := countCurrentTaskElements(first); got != 1 {
		t.Fatalf("plan names %d current steps, want one:\n%s", got, first)
	}
}

// The startup message carries the current step's prompt once: in the
// CURRENT-TASK element. Repeating it in the plan list charges the delegate
// twice for the same text.
func TestDelegateStartupCarriesTheCurrentPromptOnce(t *testing.T) {
	t.Parallel()
	root, adapter := newDelegateStartupFixture(t)
	spawnDelegateWithPlan(t, root, "do one step", []taskpkg.TaskTemplate{
		{Title: "Only step", Prompt: "ONLY_PROMPT"},
	})

	first := messagesText(adapter.waitFirstRequest(t).Messages)
	if got := strings.Count(first, "ONLY_PROMPT"); got != 1 {
		t.Fatalf("current step's prompt appears %d times, want once:\n%s", got, first)
	}
	assertCurrentTaskElement(t, first, 1, "ONLY_PROMPT")
}

// A restored delegate whose task file survived is not announced to again: its
// queue still holds the spawn-time plan. Re-announcing would duplicate it.
func TestRestoreDoesNotRepeatPersistedPlanSteering(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.TaskTemplates = []taskpkg.TaskTemplate{{
			Title:  "Restored committed workflow",
			Prompt: "Resume the committed workflow.",
		}}
	})
	// A spawn always writes the child's task file, so a real restore finds the
	// tasks already there. Write it here too; otherwise the fixture restores a
	// state production never produces.
	childStore := taskpkg.NewTaskStore(fixture.stateDir, fixture.childID)
	if err := childStore.PopulateFromTemplates([]taskpkg.TaskTemplate{{
		Title:  "Restored committed workflow",
		Prompt: "Resume the committed workflow.",
	}}, nil); err != nil {
		t.Fatalf("seed child task file: %v", err)
	}
	// A spawn also persists its steering, which restore reloads. Without it the
	// restore would be the crash-window case, not the resumed-child case.
	if err := saveQueues(fixture.stateDir, fixture.childID, []steeringMessage{{
		Kind: events.SteeringKindTaskList,
		Text: "<SYSTEM-REMINDER>\nTask list:\n  [in_progress] #1: Restored committed workflow\n    prompt: Resume the committed workflow.\n</SYSTEM-REMINDER>",
	}}); err != nil {
		t.Fatalf("persist child plan steering: %v", err)
	}
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("restoreIdle unexpectedly reused a resident child")
	}
	defer func() {
		sub.sess.discardRestoredCandidate()
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	}()

	// The persisted plan is reloaded, so one is expected. A second copy would
	// mean restore announced again over steering that was already queued.
	if got := countPlanSteering(sub.sess); got != 1 {
		t.Fatalf("restore queued %d plan messages for a resumed child, want exactly the reloaded one", got)
	}
}

// A crash can land between the task store write and the steering write. The
// tasks survive, nothing is queued, and nothing was delivered; restore must
// announce the plan rather than treating the tasks as proof.
func TestRestoreAnnouncesAPlanThatWasNeverDelivered(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.TaskTemplates = []taskpkg.TaskTemplate{{
			Title:  "Crash-window workflow",
			Prompt: "CRASH_WINDOW_PROMPT",
		}}
	})
	// The tasks exist (the store write happened); the steering write did not.
	childStore := taskpkg.NewTaskStore(fixture.stateDir, fixture.childID)
	if err := childStore.PopulateFromTemplates([]taskpkg.TaskTemplate{{
		Title:  "Crash-window workflow",
		Prompt: "CRASH_WINDOW_PROMPT",
	}}, nil); err != nil {
		t.Fatalf("seed child task file: %v", err)
	}
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("restoreIdle unexpectedly reused a resident child")
	}
	defer func() {
		sub.sess.discardRestoredCandidate()
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	}()

	if got := countPlanSteering(sub.sess); got != 1 {
		t.Fatalf("restore queued %d plan messages for an undelivered plan, want 1", got)
	}
}

// Once the plan has been delivered, the queue is empty and the only evidence is
// the transcript. Restore must find it there and stay silent.
func TestRestoreSeesADeliveredPlanInTheTranscript(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.TaskTemplates = []taskpkg.TaskTemplate{{
			Title:  "Delivered workflow",
			Prompt: "DELIVERED_PROMPT",
		}}
	})
	childStore := taskpkg.NewTaskStore(fixture.stateDir, fixture.childID)
	if err := childStore.PopulateFromTemplates([]taskpkg.TaskTemplate{{
		Title:  "Delivered workflow",
		Prompt: "DELIVERED_PROMPT",
	}}, nil); err != nil {
		t.Fatalf("seed child task file: %v", err)
	}
	writeDeliveredPlanTranscript(t, fixture.stateDir, fixture.childID)

	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	t.Cleanup(root.Close)
	sub := restoreFixtureDelegate(t, root, fixture.delegateID)

	if got := countPlanSteering(sub.sess); got != 0 {
		t.Fatalf("restore queued %d plan messages for a plan already in the transcript, want 0", got)
	}
}

// writeDeliveredPlanTranscript appends a delivered task-list announcement to a
// child's existing transcript, which is what remains after the queue drains.
// The fixture already created that transcript; appending keeps one file and one
// header, as a real session keeps.
func writeDeliveredPlanTranscript(t *testing.T, stateDir, childID string) {
	t.Helper()
	path := transcriptPath(stateDir, childID)
	writer, _, err := transcript.OpenWriterForSession(path, childID)
	if err != nil {
		t.Fatalf("transcript writer: %v", err)
	}
	defer writer.Close()
	turn := schema.NewTurn(schema.TurnSteering, llm.System("<SYSTEM-REMINDER>\nTask list:\n</SYSTEM-REMINDER>"))
	turn.SteeringKind = events.SteeringKindTaskList
	if _, err := writer.Record(turn, transcript.RecordOptions{}); err != nil {
		t.Fatalf("record steering turn: %v", err)
	}
}

// restoreFixtureDelegate runs one cold restore of a committed delegate. Its
// cleanup fails the restored start, which must run before root closes, so the
// caller registers root's Close with t.Cleanup before calling it.
func restoreFixtureDelegate(t *testing.T, root *Session, delegateID string) *subagent {
	t.Helper()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("restoreIdle unexpectedly reused a resident child")
	}
	t.Cleanup(func() {
		sub.sess.discardRestoredCandidate()
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	})
	return sub
}

// countPlanSteering counts queued task-list announcements.
func countPlanSteering(sess *Session) int {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	count := 0
	for _, message := range sess.inbox.SteeringSnapshot() {
		if message.Kind == events.SteeringKindTaskList {
			count++
		}
	}
	return count
}

// currentTaskElement is the parsed CURRENT-TASK block a reminder carries.
type currentTaskElement struct {
	id     int
	title  string
	prompt string
}

// parseCurrentTaskElements parses every CURRENT-TASK block in text. Tests assert
// on these elements rather than on prose, so a wording change does not break
// them.
func parseCurrentTaskElements(text string) []currentTaskElement {
	var elements []currentTaskElement
	remaining := text
	for {
		start := strings.Index(remaining, "<CURRENT-TASK ")
		if start < 0 {
			return elements
		}
		block := remaining[start:]
		end := strings.Index(block, "</CURRENT-TASK>")
		if end < 0 {
			return elements
		}
		self := block[:end]
		block = block[:end]
		remaining = remaining[start+len(self):]

		idText, rest, ok := strings.Cut(block, ">")
		if !ok {
			continue
		}
		idText = strings.TrimPrefix(idText, "<CURRENT-TASK ")
		id, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(idText, "id=\""), "\""))
		if err != nil {
			continue
		}
		element := currentTaskElement{id: id}
		if title, after, ok := strings.Cut(rest, "</TITLE>"); ok {
			element.title = strings.TrimPrefix(title, "\n<TITLE>")
			if instructions, _, ok := strings.Cut(after, "</INSTRUCTIONS>"); ok {
				element.prompt = strings.TrimSpace(strings.TrimPrefix(instructions, "\n<INSTRUCTIONS>\n"))
			}
		}
		elements = append(elements, element)
	}
}

// countCurrentTaskElements reports how many CURRENT-TASK blocks text carries.
func countCurrentTaskElements(text string) int {
	return len(parseCurrentTaskElements(text))
}

// assertCurrentTaskElement requires exactly one CURRENT-TASK block naming id,
// carrying prompt, and titled with its task's description.
func assertCurrentTaskElement(t *testing.T, text string, id int, prompt string) {
	t.Helper()
	elements := parseCurrentTaskElements(text)
	if len(elements) != 1 {
		t.Fatalf("CURRENT-TASK elements = %d, want one:\n%s", len(elements), text)
	}
	if elements[0].id != id || elements[0].prompt != prompt || elements[0].title == "" {
		t.Fatalf("CURRENT-TASK element = %+v, want id %d with prompt %q", elements[0], id, prompt)
	}
}

// newDelegateStartupFixture builds a delegate-capable session whose scripted
// adapter answers one final report and keeps every request it saw, so a test
// can read the child's first turn.
func newDelegateStartupFixture(t *testing.T) (*Session, *fakeAdapter) {
	t.Helper()
	workspace := t.TempDir()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("child done") })
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, adapter
}

// waitFirstRequest waits for the first request the adapter answered.
func (a *fakeAdapter) waitFirstRequest(t *testing.T) llm.Request {
	t.Helper()
	var first llm.Request
	testwait.Until(t, "the child's first model request", func() bool {
		requests := a.Requests()
		if len(requests) == 0 {
			return false
		}
		first = requests[0]
		return true
	})
	return first
}

// spawnDelegateWithPlan starts one leaf delegate through the production path.
func spawnDelegateWithPlan(t *testing.T, root *Session, brief string, plan []taskpkg.TaskTemplate) string {
	t.Helper()
	created := root.createDelegate(context.Background(), delegateArgs{
		Task:                brief,
		TaskList:            plan,
		DelegationAllowance: new(0),
	})
	if created.Err != nil {
		t.Fatalf("createDelegate: %v", created.Err)
	}
	return created.ChildSessionID
}

// A delegate child starts with an empty history: the per-round disclosure
// triggers (skills, guides) have nothing to fire on, and nothing else scans
// the brief itself. These tests pin the fix: a delegate's first input
// preloads the schemas of the deferred tools its text names, plus the
// starter kit every delegate ends up needing (memory lookup and the status
// note), so the child's first calls need no tool_search. The notice rides as
// a machinery turn BEFORE the brief: the assignment must stay the newest
// user message a fresh delegate sees, or
// anything that dispatches on the trailing user text (titles, prefills,
// scripted providers) reads the schema dump instead of the assignment.

// starterDisclosureTurns returns the session's history turns carrying the
// starter-kit notice.
func starterDisclosureTurns(sess *Session) []schema.Turn {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var out []schema.Turn
	for _, t := range sess.history {
		if t.Kind == schema.TurnSteering && t.SteeringKind == events.SteeringKindNotification && strings.Contains(t.Message.Text(), "Preloaded ahead of your next call") {
			out = append(out, t)
		}
	}
	return out
}

func TestDelegateStarterKitDisclosurePreloadsBriefNamedAndKitTools(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir()), withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), spawn: spawnConfig{parentSessionID: "parent-session", depth: 1}}))
	brief := "Search the archive with memory_search, review old runs with read_transcript, and close with notes_agent_set."
	sess.appendDelegateStarterKitDisclosure(brief)
	turns := starterDisclosureTurns(sess)
	if len(turns) != 1 {
		t.Fatalf("appended %d disclosure turns, want 1", len(turns))
	}
	text := turns[0].Message.Text()
	// Brief-named tools and the whole starter kit are disclosed in one notice.
	for _, want := range []string{"memory_search", "read_transcript", "notes_agent_set", "memory_read"} {
		if !strings.Contains(text, `"name":"`+want+`"`) {
			t.Errorf("notice omits %s:\n%s", want, text)
		}
	}
	// Unmentioned tools outside the kit are not disclosed.
	for _, absent := range []string{"memory_write", "find_session_transcripts", "job_status"} {
		if strings.Contains(text, `"name":"`+absent+`"`) {
			t.Errorf("notice discloses unmentioned %s", absent)
		}
	}
	// A starter-kit tool named in the brief appears once, not twice.
	if got := strings.Count(text, `"name":"memory_search"`); got != 1 {
		t.Errorf("memory_search appears %d times, want 1", got)
	}
	// The lead frames the notice without naming tool categories the session
	// may not provide; the items carry the specifics.
	if !strings.Contains(text, "delegate starter kit") {
		t.Errorf("notice lacks the starter-kit framing:\n%s", text)
	}
	if strings.Contains(text, "memory and status") {
		t.Errorf("lead enumerates tool categories that may be absent:\n%s", text)
	}
}

// The brief scan matches whole tool names only: a plural or otherwise
// near-miss token must not pull in a schema the model never actually named.
func TestDelegateStarterKitDisclosureScansWordBoundaries(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir()))
	sess.appendDelegateStarterKitDisclosure("Summarize the read_transcripts index and job_lists state.")
	turns := starterDisclosureTurns(sess)
	if len(turns) != 1 {
		t.Fatalf("appended %d disclosure turns, want 1", len(turns))
	}
	if strings.Contains(turns[0].Message.Text(), `"name":"read_transcript"`) {
		t.Errorf("near-miss token disclosed read_transcript:\n%s", turns[0].Message.Text())
	}

	exact := newSession(t, withStateDir(t.TempDir()))
	exact.appendDelegateStarterKitDisclosure("Summarize the read_transcript index.")
	if turns := starterDisclosureTurns(exact); len(turns) != 1 || !strings.Contains(turns[0].Message.Text(), `"name":"read_transcript"`) {
		t.Fatalf("exact mention did not disclose read_transcript: %d turns", len(turns))
	}
}

// A revival or repeat preseed must not stack duplicate notices: the appended
// disclosure is already visible in retained context, so the same names
// disclose nothing new.
func TestDelegateStarterKitDisclosureIsIdempotent(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir()))
	const brief = "Review old runs with read_transcript, then file your status with notes_agent_set."
	sess.appendDelegateStarterKitDisclosure(brief)
	sess.appendDelegateStarterKitDisclosure(brief)
	if turns := starterDisclosureTurns(sess); len(turns) != 1 {
		t.Fatalf("repeat preseed left %d disclosure turns, want the original only", len(turns))
	}
}

// End to end through the real delegate tool: the child's FIRST model request
// already carries the schemas, so its first calls need no tool_search and no
// failed round-trip — and the brief is still the newest user message, with
// the notice ordered before it.
func TestSubagentStart_DelegateBriefPreloadsSchemasBeforeFirstChildCall(t *testing.T) {
	const brief = "Review old runs with read_transcript, then file your status with notes_agent_set."
	fixture := newSubagentStartFixture(t)
	created := createDelegateThroughTheToolWithPrompt(t, fixture, brief)
	sub := fixture.waitForChildRunComplete(t, created.ChildSessionID)
	reqs := fixture.adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("delegate child made no model requests")
	}
	first := reqs[0]
	for _, name := range []string{"read_transcript", "notes_agent_set"} {
		if got := len(requestNoticeSchemas(first, name)); got != 1 {
			t.Errorf("child's first request carries %d %s schema notices, want 1", got, name)
		}
	}
	if got := len(requestNoticeSchemas(first, "find_session_transcripts")); got != 0 {
		t.Errorf("unmentioned find_session_transcripts disclosed %d times, want 0", got)
	}
	// The notice must never displace the assignment as the trailing user
	// message (a start hook may legitimately follow the brief; the schema
	// dump must not become what the model reads as its newest instruction).
	if got := intentRequestLastUserText(first); strings.Contains(got, "Preloaded ahead of your next call") {
		t.Errorf("child's newest user message is the schema notice, not the assignment: %q", got)
	}
	// In the request itself the notice precedes the brief.
	noticeIdx, briefIdx := -1, -1
	for i, message := range first.Messages {
		text := message.Text()
		if strings.Contains(text, "Preloaded ahead of your next call") {
			noticeIdx = i
		}
		if text == brief {
			briefIdx = i
		}
	}
	if noticeIdx == -1 || briefIdx == -1 || noticeIdx > briefIdx {
		t.Errorf("request order: notice at %d, brief at %d (want notice before brief)", noticeIdx, briefIdx)
	}
	sub.sess.mu.Lock()
	var disclosure, assignment int
	found := 0
	for i, turn := range sub.sess.history {
		switch {
		case turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindNotification && strings.Contains(turn.Message.Text(), "Preloaded ahead of your next call"):
			disclosure = i
			found++
		case turn.Kind == schema.TurnUserInput && turn.Message.Text() == brief:
			assignment = i
		}
	}
	sub.sess.mu.Unlock()
	if found != 1 {
		t.Fatalf("child history carries %d starter disclosures, want 1", found)
	}
	if disclosure > assignment {
		t.Errorf("starter disclosure at history %d follows the brief at %d, want it to precede the assignment", disclosure, assignment)
	}
}

// The lead must describe the notice that actually rides with it: a session
// that provides no memory tools lists only the status and brief-named tools,
// and the notice must not claim memory tools were preloaded.
func TestDelegateStarterKitLeadDescribesOnlyDisclosedTools(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir())) // no MemoryStateRoot: no memory tools
	sess.appendDelegateStarterKitDisclosure("Review old runs with read_transcript.")
	turns := starterDisclosureTurns(sess)
	if len(turns) != 1 {
		t.Fatalf("appended %d disclosure turns, want 1", len(turns))
	}
	text := turns[0].Message.Text()
	if !strings.Contains(text, `"name":"read_transcript"`) {
		t.Fatalf("notice omits the brief-named tool:\n%s", text)
	}
	if strings.Contains(text, `"name":"memory_read"`) || strings.Contains(text, `"name":"memory_search"`) {
		t.Errorf("notice discloses memory tools this session does not have:\n%s", text)
	}
	if strings.Contains(text, "memory and status") {
		t.Errorf("lead claims memory tools are preloaded, but this session has none:\n%s", text)
	}
}

// End to end through the delegate_send revival path: a sent message naming a
// deferred tool the child never loaded gets its schema preloaded ahead of the
// message, the message stays the trailing user text, and the boot disclosure
// is not re-appended.
func TestDelegateSendPreseedDisclosesNewlyNamedToolsBeforeTheMessage(t *testing.T) {
	fixture := newSubagentStartFixture(t)
	created := createDelegateThroughTheToolWithPrompt(t, fixture, "Report when done using notes_agent_set.")
	fixture.waitForChildRunComplete(t, created.ChildSessionID)
	before := len(fixture.adapter.Requests())

	const followup = "Also inventory old runs with find_session_transcripts and report the count."
	outcome := (delegateRuntime{owner: fixture.root}).send(context.Background(), created.DelegateID, followup, 60_000)
	if outcome.result.Err != nil {
		t.Fatalf("delegate_send: %v", outcome.result.Err)
	}
	if outcome.commit != nil {
		abortUnpersistedStableDelegateOutcome(t, outcome)
	}
	fixture.waitForChildRunComplete(t, created.ChildSessionID)

	reqs := fixture.adapter.Requests()
	if len(reqs) <= before {
		t.Fatalf("the send drove %d new requests, want at least one", len(reqs)-before)
	}
	run2 := reqs[before]
	if got := len(requestNoticeSchemas(run2, "find_session_transcripts")); got != 1 {
		t.Errorf("revival request carries %d find_session_transcripts schema notices, want 1", got)
	}
	if got := len(requestNoticeSchemas(run2, "notes_agent_set")); got != 1 {
		t.Errorf("revival request carries %d notes_agent_set notices, want the boot copy only, no re-disclosure", got)
	}
	if got := intentRequestLastUserText(run2); got != followup {
		t.Errorf("revival request's newest user message is %q, want the sent message", got)
	}
	sub := fixture.root.getSub(created.ChildSessionID)
	if sub == nil || sub.sess == nil {
		t.Fatal("delegate child is not retained after the send")
	}
	sub.sess.mu.Lock()
	var disclosure, message int
	var revivalNotice string
	for i, turn := range sub.sess.history {
		switch {
		case turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindNotification && strings.Contains(turn.Message.Text(), `"name":"find_session_transcripts"`):
			disclosure = i
			revivalNotice = turn.Message.Text()
		case turn.Kind == schema.TurnUserInput && turn.Message.Text() == followup:
			message = i
		}
	}
	sub.sess.mu.Unlock()
	if disclosure > message {
		t.Errorf("send-path disclosure at history %d follows the message at %d, want it to precede the message", disclosure, message)
	}
	// A revival's notice carries only the newly named tools — the starter kit
	// is already retained — so it must not claim the kit a second time.
	if !strings.Contains(revivalNotice, "the deferred tools your input names.") || strings.Contains(revivalNotice, "delegate starter kit") {
		t.Errorf("revival notice misdescribes its contents:\n%s", revivalNotice)
	}
}

// createDelegateThroughTheToolWithPrompt is the start fixture's delegate
// creation with the brief text chosen by the test.
func createDelegateThroughTheToolWithPrompt(t *testing.T, f subagentStartFixture, prompt string) delegateCreateResult {
	t.Helper()
	args, err := json.Marshal(map[string]any{"prompt": prompt, "delegation_allowance": 0})
	if err != nil {
		t.Fatal(err)
	}
	res := f.root.execTool(context.Background(), llm.ToolCallData{
		ID:        "delegate-starter-disclosure-create",
		Name:      "delegate",
		Arguments: json.RawMessage(args),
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

func TestDelegatePermanentStartFailure(t *testing.T) {
	t.Parallel()
	// With an error, the packet message is the error text.
	finish := delegatePermanentStartFailure(errors.New("boom"), "construction_failed")
	if finish.outcome != delegatestore.OutcomeFailed || finish.disposition != delegatestore.DispositionTerminalError || finish.reason != "construction_failed" {
		t.Fatalf("finish = %+v", finish)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("packet = %+v", finish.packet)
	}
	var msg string
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg != "boom" {
		t.Fatalf("packet message = %q, want boom", msg)
	}
	// Nil error uses default message.
	finish = delegatePermanentStartFailure(nil, "construction_failed")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg != "delegate start failed" {
		t.Fatalf("packet message = %q, want default", msg)
	}
	// Long error is truncated to 512 bytes.
	longErr := errors.New(strings.Repeat("x", 600))
	finish = delegatePermanentStartFailure(longErr, "construction_failed")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg) > 512 {
		t.Fatalf("message len = %d, want <= 512", len(msg))
	}
	// A multibyte error crossing the byte cap keeps whole runes and its
	// retained prefix through the persisted JSON round-trip.
	prefix := strings.Repeat("a", 511)
	finish = delegatePermanentStartFailure(errors.New(prefix+"é"), "construction_failed")
	if !utf8.Valid(finish.packet.Message) {
		t.Fatalf("packet message JSON is not valid UTF-8: %q", finish.packet.Message)
	}
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(msg) || msg != prefix {
		t.Fatalf("packet message len = %d, valid = %v, want retained prefix len = %d", len(msg), utf8.ValidString(msg), len(prefix))
	}
	// An exactly 512-byte message is kept whole without truncation.
	exact := strings.Repeat("a", 509) + "世"
	finish = delegatePermanentStartFailure(errors.New(exact), "construction_failed")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg != exact {
		t.Fatalf("exact-fit packet message = %d bytes, want %d bytes unchanged", len(msg), len(exact))
	}
}

// TestCovDelegatePermanentStartFailurePacket pins the direct packet-construction
// contract used by committed delegate start failure paths.
func TestCovDelegatePermanentStartFailurePacket(t *testing.T) {
	t.Parallel()
	finish := delegatePermanentStartFailure(nil, "test_reason")
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want %v", finish.outcome, delegatestore.OutcomeFailed)
	}
	if finish.reason != "test_reason" {
		t.Fatalf("reason = %q, want test_reason", finish.reason)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatal("packet should be TerminalError")
	}

	// With error.
	finish = delegatePermanentStartFailure(errors.New("boom"), "construction_failed")
	if finish.reason != "construction_failed" {
		t.Fatalf("reason = %q", finish.reason)
	}
	// Verify message is the error text.
	var msg string
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal message: %v", err)
	}
	if msg != "boom" {
		t.Fatalf("message = %q, want boom", msg)
	}

	// Long error gets truncated.
	longErr := strings.Repeat("x", 600)
	finish = delegatePermanentStartFailure(errors.New(longErr), "too_long")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != strings.Repeat("x", 512) {
		t.Fatalf("truncated message = %q, want exactly 512 x characters", msg)
	}
}

func TestDelegateResult(t *testing.T) {
	t.Parallel()
	descriptor := delegatestore.Descriptor{
		ChildSessionID:    "child",
		TranscriptRef:     "local:child",
		ResolvedModel:     "gpt-5.2",
		ResolvedProfileID: "openai",
	}
	committed := delegateUpdatePlan{rows: []delegateSnapshot{
		{id: "dlg_1", lifecycle: delegateLifecycleIdle, resumable: true},
	}}
	result := startedDelegateResult(descriptor, "dlg_1", committed, delegateMutationPlans{}, nil)
	if result.DelegateID != "dlg_1" || result.ChildSessionID != "child" || result.Type != jobstore.DelegateResourceType {
		t.Fatalf("result = %+v", result)
	}
	if result.Status != "idle" {
		t.Errorf("status = %q, want idle for idle lifecycle", result.Status)
	}
	if result.Resumable == nil || !*result.Resumable {
		t.Errorf("resumable = %v, want true", result.Resumable)
	}
	if result.Model != "openai/gpt-5.2" {
		t.Errorf("model = %q", result.Model)
	}
	if result.TranscriptRef != "local:child" {
		t.Errorf("transcriptRef = %q", result.TranscriptRef)
	}
	// With a last outcome, Reason is populated.
	outcome := &delegatestore.Outcome{Status: delegatestore.OutcomeFailed, Reason: "timeout"}
	committedWithOutcome := delegateUpdatePlan{rows: []delegateSnapshot{
		{id: "dlg_1", lifecycle: delegateLifecycleIdle, lastOutcome: outcome},
	}}
	result2 := startedDelegateResult(descriptor, "dlg_1", committedWithOutcome, delegateMutationPlans{}, errors.New("err"))
	if result2.Reason != "timeout" {
		t.Errorf("reason = %q, want timeout", result2.Reason)
	}
	if result2.Err == nil {
		t.Error("err should be propagated")
	}
	// Sandbox descriptor produces a sandbox report.
	network := false
	descriptorWithSandbox := descriptor
	descriptorWithSandbox.Sandbox = &delegatestore.SandboxSnapshot{Mode: "off", Network: &network}
	result3 := startedDelegateResult(descriptorWithSandbox, "dlg_1", committed, delegateMutationPlans{}, nil)
	if result3.Sandbox == nil || result3.Sandbox.Mode != "off" || result3.Sandbox.Network {
		t.Fatalf("sandbox = %+v", result3.Sandbox)
	}
	// Sandbox with nil network defaults to true.
	descriptorWithSandbox2 := descriptor
	descriptorWithSandbox2.Sandbox = &delegatestore.SandboxSnapshot{Mode: "workspace-write"}
	result4 := startedDelegateResult(descriptorWithSandbox2, "dlg_1", committed, delegateMutationPlans{}, nil)
	if result4.Sandbox == nil || !result4.Sandbox.Network {
		t.Fatalf("sandbox = %+v, want network=true default", result4.Sandbox)
	}
	// Empty lifecycle maps to StatusRunning.
	emptyCommitted := delegateUpdatePlan{}
	result5 := startedDelegateResult(descriptor, "dlg_1", emptyCommitted, delegateMutationPlans{}, nil)
	if result5.Status != jobstore.StatusRunning {
		t.Errorf("status = %q, want running for empty snapshot", result5.Status)
	}
	// Plan updates override committed rows when the result is built.
	committedRunning := delegateUpdatePlan{rows: []delegateSnapshot{
		{id: "dlg_1", lifecycle: delegateLifecycleRunning, resumable: false},
	}}
	plans := delegateMutationPlans{updates: []delegateUpdatePlan{{rows: []delegateSnapshot{{
		id:          "dlg_1",
		lifecycle:   delegateLifecycleIdle,
		resumable:   true,
		lastOutcome: &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, Reason: "reported_result"},
	}}}}}
	fromPlans := startedDelegateResult(descriptor, "dlg_1", committedRunning, plans, nil)
	if fromPlans.Status != jobstore.Status(delegateLifecycleIdle) ||
		fromPlans.Resumable == nil || !*fromPlans.Resumable ||
		fromPlans.Reason != "reported_result" ||
		!fromPlans.RunningInBackground ||
		fromPlans.Sandbox != nil {
		t.Errorf("result from plan update = %+v", fromPlans)
	}
	// The error is returned as the exact object passed in.
	wantErr := errors.New("fail")
	if got := startedDelegateResult(descriptor, "dlg_1", committed, delegateMutationPlans{}, wantErr); !reflect.ValueOf(got.Err).Equal(reflect.ValueOf(wantErr)) {
		t.Errorf("err = %v, want the exact input object %v", got.Err, wantErr)
	}
}

func TestLatestDelegateMutationSnapshot(t *testing.T) {
	t.Parallel()
	// Finds the matching delegate ID in committed rows.
	committed := delegateUpdatePlan{rows: []delegateSnapshot{
		{id: "dlg_other"},
		{id: "dlg_1", lifecycle: delegateLifecycleRunning},
	}}
	got := latestDelegateMutationSnapshot("dlg_1", committed, delegateMutationPlans{})
	if got.id != "dlg_1" || got.lifecycle != delegateLifecycleRunning {
		t.Fatalf("snapshot = %+v", got)
	}
	// Falls back to last committed row when ID not found.
	got = latestDelegateMutationSnapshot("dlg_missing", committed, delegateMutationPlans{})
	if got.id != "dlg_1" {
		t.Fatalf("fallback snapshot = %+v, want last row", got)
	}
	// Plans updates override committed.
	plans := delegateMutationPlans{
		updates: []delegateUpdatePlan{{rows: []delegateSnapshot{{id: "dlg_1", lifecycle: delegateLifecycleIdle}}}},
	}
	got = latestDelegateMutationSnapshot("dlg_1", committed, plans)
	if got.lifecycle != delegateLifecycleIdle {
		t.Fatalf("snapshot from plans = %+v, want idle", got)
	}
	// Empty everything returns zero.
	got = latestDelegateMutationSnapshot("dlg_1", delegateUpdatePlan{}, delegateMutationPlans{})
	if got.id != "" {
		t.Fatalf("snapshot = %+v, want zero", got)
	}
}

func TestDelegateInputWasPreseeded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// No preseeded input in context.
	if delegateInputWasPreseeded(ctx, "s1", "hello") {
		t.Error("empty context should not have preseeded input")
	}
	// With preseeded input matching.
	ctxWithInput := context.WithValue(ctx, delegatePreseededInputContextKey{}, delegatePreseededInput{sessionID: "s1", input: "hello"})
	if !delegateInputWasPreseeded(ctxWithInput, "s1", "hello") {
		t.Error("matching preseeded input should return true")
	}
	// Non-matching session.
	if delegateInputWasPreseeded(ctxWithInput, "s2", "hello") {
		t.Error("non-matching session should return false")
	}
	// Non-matching input.
	if delegateInputWasPreseeded(ctxWithInput, "s1", "world") {
		t.Error("non-matching input should return false")
	}
}

func TestDelegateRole(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "", 1)
	// Custom agent with system prompt takes priority.
	agent := &plugin.Agent{Name: "custom", SystemPrompt: "custom instructions"}
	selection := subagentModelSelection{agent: agent}
	name, prompt := delegateRole(selection, false, s)
	if name != "custom" || prompt != "custom instructions" {
		t.Fatalf("name=%q prompt=%q, want custom agent", name, prompt)
	}
	// No agent but child can delegate -> delegating instructions.
	name, prompt = delegateRole(subagentModelSelection{}, true, s)
	if name != "subagent" || prompt != defaultDelegatingSubagentInstructions {
		t.Fatalf("name=%q prompt=%q, want delegating subagent", name, prompt)
	}
	// No agent, no delegation, with pluginAgents["subagent"] entry -> plugin's
	// system prompt (the test session registers a "subagent" plugin agent).
	name, prompt = delegateRole(subagentModelSelection{}, false, s)
	if name != "subagent" {
		t.Fatalf("name=%q, want subagent", name)
	}
	if prompt == defaultSubagentInstructions {
		t.Error("prompt should be the plugin agent's instructions, not the default")
	}
	if prompt == "" {
		t.Error("prompt should not be empty")
	}
	// Agent with empty system prompt falls through.
	emptyAgent := &plugin.Agent{Name: "empty", SystemPrompt: "  "}
	selection = subagentModelSelection{agent: emptyAgent}
	name, _ = delegateRole(selection, false, s)
	if name == "empty" {
		t.Fatalf("name=%q, should fall through empty-prompt agent", name)
	}
}

// TestRolePreload_OperationIdentitySaveFailureFailsSpawn pins the fail-soft
// boundary for role preloads. A real skill-RESOLUTION failure stays fail-soft —
// the delegate runs without that preload — but a failure to PERSIST the
// operation identity must fail the spawn: continuing there starts the delegate
// silently without the preloads its role configured, which is a different fact
// from "that skill is not available".
func TestRolePreload_OperationIdentitySaveFailureFailsSpawn(t *testing.T) {
	root := t.TempDir()
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_role_preload")
	stateDir := t.TempDir()
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	repair := breakSessionMetaPath(t, s)
	defer repair()

	selection := subagentModelSelection{agent: &plugin.Agent{Name: "probe", Skills: []string{"opaque"}}}
	_, err := s.prepareSubagentRunFromSelection(
		context.Background(), "preload task", root, 0, "probe", "", nil, nil, selection, nil, nil,
	)
	if err == nil {
		t.Fatal("a failed skill operation identity save must fail the spawn, not start a delegate without its configured preloads")
	}
	if !strings.Contains(err.Error(), "skill operation identity") {
		t.Fatalf("error = %v, want the operation-identity persistence failure", err)
	}
}

// TestRolePreload_OperationIdentitySaveFailureFailsDescribe pins the same
// boundary on the committed-descriptor path.
func TestRolePreload_OperationIdentitySaveFailureFailsDescribe(t *testing.T) {
	root := t.TempDir()
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_role_describe")
	stateDir := t.TempDir()
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	repair := breakSessionMetaPath(t, s)
	defer repair()

	runtime := delegateRuntime{owner: s}
	selection := subagentModelSelection{agent: &plugin.Agent{Name: "probe", Skills: []string{"opaque"}}}
	_, _, err := runtime.describe(context.Background(), delegateArgs{}, "preload brief", "", nil, selection, nil)
	if err == nil {
		t.Fatal("a failed skill operation identity save must fail the descriptor, not commit one without its configured preloads")
	}
	if !strings.Contains(err.Error(), "skill operation identity") {
		t.Fatalf("error = %v, want the operation-identity persistence failure", err)
	}
}

// TestW3Init_DelegateCreate_ChildSessionError covers the arm where building
// the child Session fails: the injected child-client factory yields a nil client,
// so NewSession rejects it.
func TestW3Init_DelegateCreate_ChildSessionError(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         t.TempDir(),
		testOnly:         testConfig{childClientFactory: func() *llm.Client { return nil }},
	}
	s := newSession(t, withConfig(cfg))

	result := s.createDelegate(context.Background(), delegateArgs{Task: "task", DelegationAllowance: new(0)})
	if result.Err == nil {
		t.Fatalf("createDelegate succeeded with a nil child client: %+v", result)
	}
}

// TestW3Init_DelegateCreate_SkillResolveSkipped covers the arm where a named
// agent references a skill that cannot be resolved: the unresolved skill is
// skipped and the spawn still prepares.
func TestW3Init_DelegateCreate_SkillResolveSkipped(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.plugins.agents["w3agent"] = plugin.Agent{
		Name:         "w3agent",
		PluginName:   "test",
		SystemPrompt: "you are a w3 test agent",
		Skills:       []string{"w3-nonexistent-skill"},
	}

	prepared := prepareStableChild(t, s, delegateArgs{Task: "task", AgentType: "w3agent"})
	if prepared == nil || prepared.sub == nil || prepared.sub.sess == nil {
		t.Fatal("expected a prepared subagent run")
	}
	if len(prepared.frozenSkillNames) != 0 {
		t.Fatalf("frozenSkillNames = %v, want none (unresolved skill skipped)", prepared.frozenSkillNames)
	}
	prepared.sub.sess.Close()
}

// TestCovDecodeDelegateArgs covers decodeDelegateArgs error paths.
func TestCovDecodeDelegateArgs(t *testing.T) {
	t.Parallel()
	// sandbox_net non-bool.
	_, err := decodeDelegateArgs(map[string]any{"prompt": "p", "sandbox_net": "yes"})
	if err == nil || !strings.Contains(err.Error(), "sandbox_net must be a JSON boolean") {
		t.Fatalf("expected sandbox_net error, got %v", err)
	}

	// Negative delegation_allowance.
	_, err = decodeDelegateArgs(map[string]any{"prompt": "p", "delegation_allowance": -1})
	if err == nil || !strings.Contains(err.Error(), "delegation_allowance must be non-negative") {
		t.Fatalf("expected delegation_allowance error, got %v", err)
	}

	// Valid args.
	args, err := decodeDelegateArgs(map[string]any{
		"prompt":               "do stuff",
		"agent_type":           "coder",
		"model":                "gpt-5",
		"reasoning_effort":     "high",
		"watch_parent":         true,
		"isolation":            "worktree",
		"sandbox":              "off",
		"sandbox_net":          true,
		"delegation_allowance": 3,
		"result_schema":        map[string]any{"type": "object"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if args.Task != "do stuff" || args.AgentType != "coder" || args.Model != "gpt-5" ||
		args.ReasoningEffort != "high" || !args.WatchParent || args.Isolation != "worktree" ||
		args.Sandbox != "off" || args.SandboxNet == nil || !*args.SandboxNet ||
		args.DelegationAllowance == nil || *args.DelegationAllowance != 3 || args.ResultSchema == nil {
		t.Fatalf("args = %+v", args)
	}

	// sandbox_net = false explicitly.
	args, err = decodeDelegateArgs(map[string]any{"prompt": "p", "sandbox_net": false})
	if err != nil || args.SandboxNet == nil || *args.SandboxNet {
		t.Fatalf("sandbox_net=false: args=%+v, err=%v", args, err)
	}

	// sandbox_net omitted → nil (inherit).
	args, err = decodeDelegateArgs(map[string]any{"prompt": "p"})
	if err != nil || args.SandboxNet != nil {
		t.Fatalf("sandbox_net omitted: args=%+v, err=%v", args, err)
	}

	// delegation_allowance = 0 → an explicit leaf, distinct from absent.
	args, err = decodeDelegateArgs(map[string]any{"prompt": "p", "delegation_allowance": 0})
	if err != nil || args.DelegationAllowance == nil || *args.DelegationAllowance != 0 {
		t.Fatalf("delegation_allowance=0: args=%+v, err=%v", args, err)
	}
}

func TestDelegateOutcomeJobStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome delegatestore.OutcomeStatus
		want    jobstore.Status
	}{
		{delegatestore.OutcomeCompleted, jobstore.StatusCompleted},
		{delegatestore.OutcomeCancelled, jobstore.StatusCancelled},
		{delegatestore.OutcomeStopped, jobstore.StatusStopped},
		{delegatestore.OutcomeExhausted, jobstore.StatusExhausted},
		{delegatestore.OutcomeFailed, jobstore.StatusFailed},
		{"unknown", jobstore.StatusFailed},
	} {
		if got := delegateOutcomeJobStatus(tc.outcome); got != tc.want {
			t.Errorf("delegateOutcomeJobStatus(%q) = %q, want %q", tc.outcome, got, tc.want)
		}
	}
}

func TestPopulateDelegateSendResult(t *testing.T) {
	t.Parallel()
	// Nil result is a no-op.
	populateDelegateSendResult(nil, delegatestore.TerminalPacket{})
	// Full packet populates all fields.
	resumable := false
	valid := true
	metadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Task:                "inspect",
		Description:         "desc",
		AgentType:           "general",
		RequestedModel:      "gpt-5.2",
		ResolvedProfileID:   "openai",
		ResolvedModel:       "gpt-5.2",
		ReasoningEffort:     "high",
		RunStartedAt:        "2026-01-01T00:00:00Z",
		RunEndedAt:          "2026-01-01T00:10:00Z",
		LatestActivityAt:    "2026-01-01T00:09:00Z",
		CumulativeUsage:     &schema.CumulativeUsage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150},
		Worktree:            &delegateTerminalWorktreeReport{Path: "/wt", Branch: "br", HeadSHA: "abc", Ahead: 2, Dirty: true},
		ExhaustionBudget:    delegatestore.ExhaustionBudgetTurns,
		ExhaustionLimit:     5,
		ExhaustionResumable: &resumable,
	})
	packet := delegatestore.TerminalPacket{
		Kind:                   delegatestore.PacketReported,
		Message:                json.RawMessage(`"output text"`),
		StructuredResult:       json.RawMessage(`{"ok":true}`),
		StructuredResultValid:  &valid,
		StructuredResultReason: "validated",
		Warnings:               []string{"w1", "w2"},
		Metadata:               metadata,
	}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	if result.Task != "inspect" || result.Description != "desc" || result.AgentType != "general" {
		t.Fatalf("task/desc/agent = %q/%q/%q", result.Task, result.Description, result.AgentType)
	}
	if result.RequestedModel != "gpt-5.2" || result.ResolvedProfileID != "openai" || result.ResolvedModel != "gpt-5.2" {
		t.Fatalf("model fields = %q/%q/%q", result.RequestedModel, result.ResolvedProfileID, result.ResolvedModel)
	}
	if result.ReasoningEffort != "high" {
		t.Errorf("reasoningEffort = %q", result.ReasoningEffort)
	}
	if result.RunStartedAt != "2026-01-01T00:00:00Z" || result.RunEndedAt != "2026-01-01T00:10:00Z" {
		t.Errorf("run timestamps = %q/%q", result.RunStartedAt, result.RunEndedAt)
	}
	if result.Output != "output text" {
		t.Errorf("output = %q", result.Output)
	}
	if result.StructuredResultValidSet != true || !result.StructuredResultValid {
		t.Errorf("structuredValid = %v/%v", result.StructuredResultValidSet, result.StructuredResultValid)
	}
	if result.StructuredResultReason != "validated" {
		t.Errorf("structuredResultReason = %q", result.StructuredResultReason)
	}
	if len(result.Warnings) != 2 || result.Warnings[0] != "w1" {
		t.Errorf("warnings = %v", result.Warnings)
	}
	if result.CumulativeUsage == nil || result.CumulativeUsage.InputTokens != 100 {
		t.Errorf("cumulativeUsage = %+v", result.CumulativeUsage)
	}
	if result.Worktree == nil || result.Worktree.Path != "/wt" || result.Worktree.Ahead != 2 {
		t.Errorf("worktree = %+v", result.Worktree)
	}
	// Exhaustion fields are populated by delegatePreparedFinish only for
	// non-reported (exhausted) packets; for PacketReported the finish
	// returns before the exhaustion branch, so they stay zero here.
	// Status should be Completed for a reported packet.
	if result.Status != jobstore.StatusCompleted {
		t.Errorf("status = %q, want completed", result.Status)
	}
}

func TestPopulateDelegateSendResult_InvalidMetadata(t *testing.T) {
	t.Parallel()
	packet := delegatestore.TerminalPacket{
		Kind:     delegatestore.PacketTerminalError,
		Metadata: json.RawMessage(`{invalid`),
	}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	// With invalid metadata, metadata-derived fields stay zero.
	if result.Task != "" || result.Worktree != nil {
		t.Fatalf("invalid metadata should leave fields empty: task=%q worktree=%v", result.Task, result.Worktree)
	}
	// Status should be Failed for terminal error.
	if result.Status != jobstore.StatusFailed {
		t.Errorf("status = %q, want failed", result.Status)
	}
}

func TestPopulateDelegateSendResult_NoMetadata(t *testing.T) {
	t.Parallel()
	// Packet with no metadata: finish comes from delegatePreparedFinish with
	// default outcome.
	packet := delegatestore.TerminalPacket{
		Kind:    delegatestore.PacketReported,
		Message: json.RawMessage(`"done"`),
	}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	if result.Status != jobstore.StatusCompleted {
		t.Errorf("status = %q, want completed", result.Status)
	}
	if result.Output != "done" {
		t.Errorf("output = %q", result.Output)
	}
}

func TestPopulateDelegateSendResult_StructuredResultOnly(t *testing.T) {
	t.Parallel()
	// StructuredResult present but StructuredResultValid nil.
	packet := delegatestore.TerminalPacket{
		Kind:             delegatestore.PacketReported,
		StructuredResult: json.RawMessage(`{"result":"data"}`),
	}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	if !result.StructuredResultValidSet {
		t.Error("StructuredResultValidSet should be true when StructuredResult is present")
	}
	if result.StructuredResultValid {
		t.Error("StructuredResultValid should be false (default) when packet value is nil")
	}
}

func TestCovDescriptorProvenance(t *testing.T) {
	t.Parallel()
	// nil provenance — returns nil (Clone nil-safety).
	desc := delegatestore.Descriptor{}
	if descriptorProvenance(desc) != nil {
		t.Fatal("nil provenance should return nil")
	}

	// Non-nil provenance — returns a deep clone of every mutable field.
	desc.Provenance = &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_original", WatchGeneration: "generation_original"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_original"}},
		ChainTruncated: true,
	}
	got := descriptorProvenance(desc)
	if got == nil || !reflect.DeepEqual(got, desc.Provenance) {
		t.Fatalf("cloned provenance = %#v, want %#v", got, desc.Provenance)
	}
	got.WatchKeys[0].WatchID = "watch_mutated"
	got.Chain[0].DeliveryID = "delivery_mutated"
	got.ChainTruncated = false
	if desc.Provenance.WatchKeys[0].WatchID != "watch_original" || desc.Provenance.Chain[0].DeliveryID != "delivery_original" || !desc.Provenance.ChainTruncated {
		t.Fatalf("mutating cloned provenance changed descriptor: %#v", desc.Provenance)
	}
}

// TestCovEmitDelegateUpdate_WithRows covers forwarding a stable update
// to the root callback when the delegate owner runtime is not resident.
func TestCovEmitDelegateUpdate_WithRows(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 24, 20, 30, 0, 0, time.UTC)
	var forwarded []events.SessionEvent
	s := &Session{
		clock:              agenttest.NewFakeClockAt(now),
		delegateController: &delegateTreeController{rootSessionID: "root-session"},
		cfg: SessionConfig{spawn: spawnConfig{
			descendantEvent: func(event events.SessionEvent) { forwarded = append(forwarded, event) },
		}},
	}
	originalProvenance := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch_1", WatchGeneration: "wg_1"}},
		Chain:     []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_1"}},
	}
	s.emitDelegateUpdate(delegateUpdatePlan{
		rows: []delegateSnapshot{
			{
				id:        "dlg_remote",
				lifecycle: delegateLifecycleIdle,
				phase:     delegatestore.PhaseClosed,
				resumable: true,
				revision:  9,
				lastOutcome: &delegatestore.Outcome{
					Status: delegatestore.OutcomeCompleted,
					Reason: "reported_result",
				},
				descriptor: delegatestore.Descriptor{
					OwnerSessionID:    "owner-remote",
					ChildSessionID:    "child-remote",
					TranscriptRef:     "local:child-remote",
					Task:              "inspect remote state",
					Description:       "remote delegate",
					AgentType:         "reviewer",
					ResolvedProfileID: "openai",
					ResolvedModel:     "gpt-5",
					Provenance:        originalProvenance,
				},
			},
		},
	})
	if len(forwarded) != 1 {
		t.Fatalf("forwarded events = %d, want 1", len(forwarded))
	}
	event := forwarded[0]
	if event.Kind != events.EventDelegateUpdated || event.SessionID != "owner-remote" || !event.Timestamp.Equal(now) {
		t.Fatalf("forwarded envelope = kind:%q session:%q timestamp:%v", event.Kind, event.SessionID, event.Timestamp)
	}
	wantData := events.DelegateUpdatedData{
		DelegateID: "dlg_remote", OwnerSessionID: "owner-remote", RootSessionID: "root-session",
		ChildSessionID: "child-remote", ChildRef: "local:child-remote", TranscriptRef: "local:child-remote", Type: "delegate",
		Lifecycle: "idle", Phase: "closed", Status: "idle", Outcome: "completed", Reason: "reported_result",
		Terminal: true, Resumable: true, ProjectionRevision: 9, Task: "inspect remote state",
		Description: "remote delegate", AgentType: "reviewer", ResolvedProfileID: "openai", ResolvedModel: "gpt-5", Model: "gpt-5",
	}
	gotData, ok := event.Data.(events.DelegateUpdatedData)
	if !ok || !reflect.DeepEqual(gotData, wantData) {
		t.Fatalf("forwarded data = %#v (%T), want %#v", event.Data, event.Data, wantData)
	}
	if event.Provenance == originalProvenance || !reflect.DeepEqual(event.Provenance, originalProvenance) {
		t.Fatalf("forwarded provenance = %#v, want independent clone of %#v", event.Provenance, originalProvenance)
	}
	event.Provenance.WatchKeys[0].WatchID = "mutated"
	event.Provenance.Chain[0].DeliveryID = "mutated"
	if originalProvenance.WatchKeys[0].WatchID != "watch_1" || originalProvenance.Chain[0].DeliveryID != "delivery_1" {
		t.Fatalf("forwarded provenance shares storage with descriptor: %#v", originalProvenance)
	}
}

// A committed start that fails settles as failed and its report reaches the
// delegate's owner once, wherever the start fails.
func TestDelegateFailedStart_ReportReachesOwnerOnce(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"construction", "first input"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			root, _, _ := newDelegateResourceBootstrapSession(t)
			failDelegateStart(t, root, point)

			result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
			if result.Err == nil || result.DelegateID == "" {
				t.Fatalf("create = %#v, want a committed start that failed", result)
			}
			requireFailedStartReportedOnce(t, root, result.DelegateID)
		})
	}
}

// A failure the journal refuses is settled by a retry once the journal takes
// writes again, without a restart, and its report reaches the owner once.
func TestDelegateFailedStart_SettlesOnceJournalTakesWrites(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"construction", "first input"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			root, _, _ := newDelegateResourceBootstrapSession(t)
			clk := agenttest.NewFakeClock()
			root.clock = clk
			failDelegateStart(t, root, point)
			heal := refuseDelegateFinishes(root)

			result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
			if !errors.Is(result.Err, syscall.ENOSPC) {
				t.Fatalf("create error = %v, want the refused journal write", result.Err)
			}
			for range 3 {
				runFailedStartRetry(clk)
			}
			if aggregate := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID); !aggregate.CurrentRunOpen {
				t.Fatalf("aggregate = %#v, want the generation open while the journal refuses its end", aggregate)
			}

			heal()
			runFailedStartRetry(clk)
			requireFailedStartReportedOnce(t, root, result.DelegateID)
			runFailedStartRetry(clk)
			requireFailedStartReportedOnce(t, root, result.DelegateID)
			if in := root.delegateController.turnsInUse; in != 0 {
				t.Fatalf("turn capacity in use = %d, want the failed start's released", in)
			}
		})
	}
}

// A resumed delegate whose start fails settles the same way, though the send
// that started it was waiting for its report.
func TestDelegateFailedStart_SendSettlesOnceJournalTakesWrites(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	clk := agenttest.NewFakeClock()
	root := restoreSupervisionRoot(t, fixture, clk)
	defer root.Close()
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return syscall.ENOSPC
		}
		return nil
	}
	heal := refuseDelegateFinishes(root)

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resume", 1000)
	if !errors.Is(outcome.result.Err, syscall.ENOSPC) || outcome.commit != nil {
		t.Fatalf("send = %#v, want the refused start and no report", outcome)
	}
	heal()
	runFailedStartRetry(clk)
	requireFailedStartReportedOnce(t, root, fixture.delegateID)
}

// A stop admitted before the retry owns the generation: it ends stopped, and
// the failure is never reported.
func TestDelegateFailedStart_StopWinsOverRetry(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	clk := agenttest.NewFakeClock()
	root.clock = clk
	failDelegateStart(t, root, "construction")
	heal := refuseDelegateFinishes(root)
	result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
	heal()

	c := root.delegateController
	if _, _, _, err := c.StopSubtree(rootDelegateActor(root.ID()), result.DelegateID); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	runFailedStartRetry(clk)
	if aggregate := delegateAggregateSnapshot(t, c, result.DelegateID); aggregate.Phase != delegatestore.PhaseStopping {
		t.Fatalf("aggregate = %#v, want the stop to keep the generation", aggregate)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("reconcile stop: %v", err)
	}
	runFailedStartRetry(clk)
	aggregate := delegateAggregateSnapshot(t, c, result.DelegateID)
	if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("aggregate = %#v, want a stopped generation", aggregate)
	}
}

// What a start kept while the journal refused its failure is taken back once the
// failure is settled: its child and its worktree lane.
func TestDelegateFailedStart_RetrySettlementDiscardsWhatStartKept(t *testing.T) {
	t.Parallel()
	t.Run("child", func(t *testing.T) {
		t.Parallel()
		root, _, _ := newDelegateResourceBootstrapSession(t)
		clk := agenttest.NewFakeClock()
		root.clock = clk
		runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "never starts")
		heal := refuseDelegateFinishes(root)
		runtime.failCommittedStart(started, isolation, prepared, true, syscall.ENOSPC, "construction_failed")
		if root.subagents.get(prepared.sub.id) != prepared.sub {
			t.Fatal("the child was dropped before its failure was settled")
		}
		heal()
		runFailedStartRetry(clk)
		requireFailedStartReportedOnce(t, root, started.lease.delegateID)
		if root.subagents.get(prepared.sub.id) != nil || prepared.sub.sess.State() != SessionClosed {
			t.Fatalf("child state = %q, want it closed and dropped", prepared.sub.sess.State())
		}
	})
	t.Run("lane", func(t *testing.T) {
		t.Parallel()
		root := newWorktreeRepo(t).s
		clk := agenttest.NewFakeClock()
		root.clock = clk
		runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "never starts")
		isolation, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
		if err != nil {
			t.Fatalf("prepareIsolation: %v", err)
		}
		started, err := root.delegateController.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		heal := refuseDelegateFinishes(root)
		runtime.failCommittedStart(started, isolation, nil, false, syscall.ENOSPC, "construction_failed")
		if !worktree.CheckoutPresent(isolation.worktreePath) {
			t.Fatal("the lane was removed before its failure was settled")
		}
		heal()
		runFailedStartRetry(clk)
		if delegateAggregateSnapshot(t, root.delegateController, started.lease.delegateID).CurrentRunOpen {
			t.Fatal("the failed start was not settled")
		}
		if worktree.CheckoutPresent(isolation.worktreePath) {
			t.Fatalf("the lane %s outlived its failed start", isolation.worktreePath)
		}
	})
}

// A stop that settles the start takes back what the start kept as well, before
// the stop completes and the delegate can start again.
func TestDelegateFailedStart_StopDiscardsWhatStartKept(t *testing.T) {
	t.Parallel()
	stop := func(t *testing.T, c *delegateTreeController, delegateID string) {
		t.Helper()
		result, _, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor(c.rootSessionID), delegateID)
		if err != nil {
			t.Fatalf("StopSubtreeAndDrive: %v", err)
		}
		// The driver's own error may be the stopped report's, which a parent
		// without a transcript cannot take.
		if driver := stopDriverEnd(t, c); !supervision.ChannelClosed(result.done) {
			t.Fatalf("the stop did not complete: %v", driver.err)
		}
		aggregate := delegateAggregateSnapshot(t, c, delegateID)
		if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
			t.Fatalf("aggregate = %#v, want a stopped generation", aggregate)
		}
	}
	t.Run("child", func(t *testing.T) {
		t.Parallel()
		root, _, _ := newDelegateResourceBootstrapSession(t)
		root.clock = agenttest.NewFakeClock()
		runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "never starts")
		heal := refuseDelegateFinishes(root)
		runtime.failCommittedStart(started, isolation, prepared, true, syscall.ENOSPC, "construction_failed")
		heal()
		c := root.delegateController
		stop(t, c, started.lease.delegateID)
		if root.subagents.get(prepared.sub.id) != nil || prepared.sub.sess.State() != SessionClosed {
			t.Fatalf("child state = %q, want it closed and dropped", prepared.sub.sess.State())
		}
		c.mu.Lock()
		runtimeKept := c.live[started.lease.delegateID].runtime
		c.mu.Unlock()
		if runtimeKept != nil {
			t.Fatal("the stopped delegate still names the child that never ran")
		}
		assertStartAdmitted(t, c, started.lease.delegateID, "after its stop completed")
	})
	t.Run("lane", func(t *testing.T) {
		t.Parallel()
		root := newWorktreeRepo(t).s
		root.clock = agenttest.NewFakeClock()
		runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "never starts")
		isolation, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
		if err != nil {
			t.Fatalf("prepareIsolation: %v", err)
		}
		c := root.delegateController
		started, err := c.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		refuseDelegateFinishes(root)
		runtime.failCommittedStart(started, isolation, nil, false, syscall.ENOSPC, "construction_failed")
		laneAtCompletion := false
		c.mu.Lock()
		c.appendFault = func(events []delegatestore.Event) error {
			if slices.ContainsFunc(events, func(e delegatestore.Event) bool { return e.Kind == delegatestore.EventDelegateSubtreeStopCompleted }) {
				laneAtCompletion = worktree.CheckoutPresent(isolation.worktreePath)
			}
			return nil
		}
		c.mu.Unlock()
		stop(t, c, started.lease.delegateID)
		if laneAtCompletion || worktree.CheckoutPresent(isolation.worktreePath) {
			t.Fatalf("lane when the stop completed = %t, now = %t; want it removed before", laneAtCompletion, worktree.CheckoutPresent(isolation.worktreePath))
		}
	})
}

// A process lost while the journal still refuses the failure leaves the restore
// to settle the start, and the owner hears of it once.
func TestDelegateFailedStart_RestartSettlesOnce(t *testing.T) {
	t.Parallel()
	root, client, profile := newDelegateResourceBootstrapSession(t)
	failDelegateStart(t, root, "construction")
	refuseDelegateFinishes(root)
	result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
	meta, stateDir, workspace := root.Meta(), root.stateDir, root.currentEnv().WorkingDirectory()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	root.discardRestoredCandidate()

	for range 2 {
		restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		requireFailedStartReportedOnce(t, restored, result.DelegateID)
		restored.discardRestoredCandidate()
	}
}

// failDelegateStart makes root's next committed starts fail at point.
func failDelegateStart(t *testing.T, root *Session, point string) {
	t.Helper()
	switch point {
	case "construction":
		root.cfg.testOnly.subagentPrepareFault = func(at string) error {
			if at == "new_session" {
				return syscall.ENOSPC
			}
			return nil
		}
	case "first input":
		root.cfg.testOnly.delegateInitialInputAppend = func(child *Session) {
			child.mu.Lock()
			writer := child.transcript
			child.mu.Unlock()
			if err := writer.Close(); err != nil {
				t.Errorf("close child transcript: %v", err)
			}
		}
	default:
		t.Fatalf("unknown start failure %q", point)
	}
}

// runFailedStartRetry lets a retry that is due run to its end.
func runFailedStartRetry(clk *agenttest.FakeClock) {
	clk.Advance(backoff.MaxDelay)
	clk.Drain()
}

// refuseDelegateFinishes makes root's delegate journal refuse the end of every
// generation until the returned heal runs.
func refuseDelegateFinishes(root *Session) (heal func()) {
	set := func(fault func([]delegatestore.Event) error) {
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		root.delegateController.appendFault = fault
	}
	set(func(events []delegatestore.Event) error {
		if slices.ContainsFunc(events, func(event delegatestore.Event) bool { return event.RunFinished != nil }) {
			return syscall.ENOSPC
		}
		return nil
	})
	return func() { set(nil) }
}

// requireFailedStartReportedOnce checks that delegateID's first generation
// ended failed, and that its report is acknowledged and in root's transcript
// once.
func requireFailedStartReportedOnce(t *testing.T, root *Session, delegateID string) {
	t.Helper()
	aggregate := delegateAggregateSnapshot(t, root.delegateController, delegateID)
	if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("aggregate = %#v, want a settled failed generation", aggregate)
	}
	reportID := delegateAttentionID(delegatetree.DeliveryID(delegateID, 1))
	if got := countAttentionEntries(t, transcriptPath(root.stateDir, root.ID()), reportID); got != 1 {
		t.Fatalf("report %s is in the owner's transcript %d times, want once", reportID, got)
	}
	if len(aggregate.PendingDeliveries) != 0 {
		t.Fatalf("pending deliveries = %#v, want the report acknowledged", aggregate.PendingDeliveries)
	}
}

// unsettledDelegate is a delegate whose run ended with the report "done" while
// its journal refused the batches that settle a generation.
type unsettledDelegate struct {
	s          *Session
	clock      *agenttest.FakeClock
	delegateID string
	child      *Session
	// full keeps the journal refusing; refused counts the refusals.
	full    atomic.Bool
	refused atomic.Int32
}

// newUnsettledDelegate runs a delegate to its end against a journal that
// refuses every batch holding an event of one of kinds.
func newUnsettledDelegate(t *testing.T, kinds ...delegatestore.EventKind) *unsettledDelegate {
	t.Helper()
	u := &unsettledDelegate{clock: agenttest.NewFakeClock()}
	ended := make(chan *subagent, 1)
	s := newRealDelegateRoot(t, u.clock, func(cfg *SessionConfig) {
		cfg.testOnly.subagentAfterFinalStatePublish = func(a *subagent) { ended <- a }
	})
	u.s = s
	u.full.Store(true)
	s.delegateController.mu.Lock()
	s.delegateController.appendFault = func(events []delegatestore.Event) error {
		if u.full.Load() && slices.ContainsFunc(events, func(e delegatestore.Event) bool { return slices.Contains(kinds, e.Kind) }) {
			u.refused.Add(1)
			return syscall.ENOSPC
		}
		return nil
	}
	s.delegateController.mu.Unlock()
	receipt := createRealDelegate(t, s, "Find the race.", "unsettled")
	u.delegateID = receipt.DelegateID
	child := <-ended
	u.child = child.sess
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	<-done
	return u
}

// retry lets one longest retry delay pass and waits for what it started.
func (u *unsettledDelegate) retry() {
	u.clock.Advance(backoff.MaxDelay)
	u.clock.Drain()
}

// finishes returns the run-finished events the journal holds.
func (u *unsettledDelegate) finishes(t *testing.T) []delegatestore.RunFinished {
	t.Helper()
	events, err := delegatestore.ReadEvents(delegateResourceStorePath(u.s.stateDir, u.s.id))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	var finishes []delegatestore.RunFinished
	for _, event := range events {
		if event.RunFinished != nil {
			finishes = append(finishes, *event.RunFinished)
		}
	}
	return finishes
}

// reports counts the delegate's reports in the parent's transcript.
func (u *unsettledDelegate) reports(t *testing.T) int {
	t.Helper()
	fold, err := attentionfold.Read(transcriptPath(u.s.stateDir, u.s.id), u.s.id)
	if err != nil {
		t.Fatalf("read parent attention: %v", err)
	}
	return len(fold.Order)
}

func TestDelegateFinalizationRetrySettlesOnceTheJournalTakesIt(t *testing.T) {
	t.Parallel()
	for _, kind := range []delegatestore.EventKind{
		delegatestore.EventDelegateTerminalPrepared,
		delegatestore.EventDelegateRunFinished,
	} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			u := newUnsettledDelegate(t, kind)
			for range 3 {
				before := u.refused.Load()
				u.retry()
				if got := u.refused.Load() - before; got != 1 {
					t.Fatalf("refused settlements in one longest retry delay = %d, want 1", got)
				}
			}
			if got := u.finishes(t); len(got) != 0 {
				t.Fatalf("finishes while the journal refuses = %#v, want none", got)
			}
			assertStartRefused(t, u.s.delegateController, u.delegateID, "before the predecessor's result")

			u.full.Store(false)
			u.retry()
			testwait.Until(t, "the report's acknowledgment", func() bool {
				return len(delegateAggregateSnapshot(t, u.s.delegateController, u.delegateID).PendingDeliveries) == 0
			})
			u.retry()
			finishes := u.finishes(t)
			if len(finishes) != 1 || finishes[0].Outcome.Status != delegatestore.OutcomeCompleted || finishes[0].Disposition != delegatestore.DispositionReported {
				t.Fatalf("finishes = %#v, want the run's own completed report once", finishes)
			}
			aggregate := delegateAggregateSnapshot(t, u.s.delegateController, u.delegateID)
			if aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
				t.Fatalf("aggregate = %#v, want the generation settled", aggregate)
			}
			if got := u.reports(t); got != 1 {
				t.Fatalf("reports in the parent's transcript = %d, want 1", got)
			}
			assertStartAdmitted(t, u.s.delegateController, u.delegateID, "after the retry settled its predecessor")
		})
	}
}

// However long the journal refuses the result, the run's end warns once, and
// with the refusal itself.
func TestDelegateFinalizationRetryWarnsOnceWithTheRefusal(t *testing.T) {
	t.Parallel()
	for _, kind := range []delegatestore.EventKind{
		delegatestore.EventDelegateTerminalPrepared,
		delegatestore.EventDelegateRunFinished,
	} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			u := newUnsettledDelegate(t, kind)
			for range 3 {
				u.retry()
			}
			warnings := drainWarningEvents(u.child.Events())
			if len(warnings) != 1 || !strings.Contains(warnings[0].Message, syscall.ENOSPC.Error()) {
				t.Fatalf("warnings = %+v, want one that carries %q", warnings, syscall.ENOSPC)
			}
		})
	}
}

// Attention the run left waits for the finish: while the journal refuses that,
// no retry tries to wake the delegate for it, and the retry that settles does.
func TestDelegateFinalizationRetryArmsRemainingAttentionOnceSettled(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared, delegatestore.EventDelegateAttentionQueued)
	// The attention reached the journal before the disk filled up; its wake did
	// not.
	const attentionID = "attention:waiting"
	u.full.Store(false)
	if appended, err := u.child.appendDelegateNotificationDurably(attentionID, "inspect"); err != nil || !appended {
		t.Fatalf("append attention = %t, %v", appended, err)
	}
	u.full.Store(true)
	drainWarningEvents(u.child.Events())
	for range 3 {
		before := u.refused.Load()
		u.retry()
		if got := u.refused.Load() - before; got != 1 {
			t.Fatalf("refused batches in one longest retry delay = %d, want the finish alone", got)
		}
	}
	if got := drainWarningEvents(u.child.Events()); len(got) != 0 {
		t.Fatalf("warnings over three retries = %+v, want none", got)
	}

	u.full.Store(false)
	u.retry()
	c := u.s.delegateController
	testwait.Until(t, "the remaining attention's wake", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, resolved := c.durable[u.delegateID].ResolvedAttention[attentionID]
		return resolved || c.delegateAttentionCommittedLocked(u.delegateID, attentionID)
	})
}

func TestDelegateFinalizationRetryYieldsToAStop(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
	u.full.Store(false)
	stop, _, plans, err := u.s.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(u.s.id), u.delegateID)
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	if err := u.s.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute the stop's plans: %v", err)
	}
	select {
	case <-stop.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the stop never completed")
	}
	u.retry()
	if got := u.finishes(t); len(got) != 1 || got[0].Outcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("finishes = %#v, want the stop's alone", got)
	}
}

func TestDelegateFinalizationRetryEndsWithItsSession(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
	u.s.Close()
	finishes, refused := u.finishes(t), u.refused.Load()
	u.full.Store(false)
	u.retry()
	if got := u.finishes(t); len(got) != len(finishes) || u.refused.Load() != refused {
		t.Fatalf("finishes after close = %#v, want the closed session's %#v", got, finishes)
	}
}

func TestDelegateFinalizationRetryKeepsAPrivateCompletionPrivate(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	clock := agenttest.NewFakeClock()
	root := restoreSupervisionRoot(t, fixture, clock)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	ended := make(chan struct{})
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentAfterFinalStatePublish = func(*subagent) { close(ended) }
	})
	c := root.delegateController
	var full atomic.Bool
	full.Store(true)
	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		if full.Load() && slices.ContainsFunc(events, func(e delegatestore.Event) bool { return e.Kind == delegatestore.EventDelegateRunFinished }) {
			return syscall.ENOSPC
		}
		return nil
	}
	c.mu.Unlock()
	armStableSupervisionAttention(t, sub, "attention:private", "inspect")
	<-ended
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	<-done
	before := delegateAggregateSnapshot(t, c, fixture.delegateID)
	if !before.CurrentRunOpen {
		t.Fatalf("aggregate = %#v, want the generation still open", before)
	}

	full.Store(false)
	clock.Advance(backoff.MaxDelay)
	clock.Drain()
	after := delegateAggregateSnapshot(t, c, fixture.delegateID)
	finished := latestDelegateControllerRunFinished(t, c, fixture.delegateID)
	if after.CurrentRunOpen || after.Generation != before.Generation || len(after.PendingAttention) != 0 ||
		finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("finished = %#v aggregate = %#v, want the private completion", finished, after)
	}
}

// A send issued the moment the parent is handed a finished generation's
// result, while the child's finalize tail is still announcing it, waits out
// the tail's release and is taken. Before, it was refused (target_busy), or
// earlier still recorded as a failed start, though the parent had just been
// told the delegate was done.
func TestDelegateSendAtTheResultIsTaken(t *testing.T) {
	t.Parallel()
	for _, wait := range []int{0, 60_000} {
		held := holdDelegateFinalizing(t)
		before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
		waiting := make(chan struct{})
		var waitingOnce sync.Once
		updateSessionTestConfig(held.s, func(cfg *testConfig) {
			cfg.delegateSendAwaitingFinalization = func() { waitingOnce.Do(func() { close(waiting) }) }
		})
		args := map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"}
		if wait > 0 {
			args["max_wait_ms"] = wait
		}
		result := make(chan tool.ExecResult, 1)
		go func() {
			result <- executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", args)
		}()
		select {
		case <-waiting:
			held.release()
		case res := <-result:
			t.Fatalf("max_wait_ms %d: the send returned %q (error %v) without waiting for the release", wait, res.Output, res.IsError)
		case <-time.After(30 * time.Second):
			t.Fatal("the send never reached its wait")
		}
		var res tool.ExecResult
		select {
		case res = <-result:
		case <-time.After(30 * time.Second):
			t.Fatal("the send never finished after the release")
		}
		if !sendTaken(res) {
			t.Fatalf("max_wait_ms %d: the send at the result = %q (error %v), want it taken", wait, res.Output, res.IsError)
		}
		if got := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID).Generation; got != before.Generation+1 {
			t.Fatalf("max_wait_ms %d: generation after the taken send = %d, want %d", wait, got, before.Generation+1)
		}
	}
}

// A tail that never releases can't hang a send: past the wait ceiling the
// send is refused cleanly, committing nothing and leaving the delegate's
// latest outcome as its run reported it.
func TestDelegateSendThatOutwaitsTheReleaseIsARefusal(t *testing.T) {
	t.Parallel()
	for _, wait := range []int{0, 60_000} {
		held := holdDelegateFinalizing(t)
		ceiling := 50 * time.Millisecond
		updateSessionTestConfig(held.s, func(cfg *testConfig) { cfg.delegateFinalizationWaitCeiling = &ceiling })
		before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
		args := map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"}
		if wait > 0 {
			args["max_wait_ms"] = wait
		}
		res := executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", args)
		if !res.IsError || !strings.Contains(res.Output, "target_busy") {
			t.Fatalf("max_wait_ms %d: a send past the ceiling = %q (error %v), want a target_busy refusal", wait, res.Output, res.IsError)
		}
		assertDelegateUnchanged(t, held.s.delegateController, held.delegateID, before, fmt.Sprintf("max_wait_ms %d: the refused send", wait))
		held.release()
	}
}

// A send waiting for the release gives up when its caller does, with the
// caller's own error, and commits nothing.
func TestDelegateSendWaitingForTheReleaseStopsWithItsContext(t *testing.T) {
	t.Parallel()
	held := holdDelegateFinalizing(t)
	defer held.release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updateSessionTestConfig(held.s, func(cfg *testConfig) { cfg.delegateSendAwaitingFinalization = cancel })
	before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
	res := executeDelegateTool(ctx, held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
	if !res.IsError || !strings.Contains(res.Output, context.Canceled.Error()) {
		t.Fatalf("a cancelled waiting send = %q (error %v), want the cancellation", res.Output, res.IsError)
	}
	assertDelegateUnchanged(t, held.s.delegateController, held.delegateID, before, "the cancelled send")
}

// A client that sends as soon as it sees the delegate go idle
// (DELEGATE_UPDATED, from the real finalize tail) is taken: the idle snapshot
// goes out as the tail announces the generation, and the send waits out the
// release that follows.
func TestDelegateSendOnTheIdleEventIsTaken(t *testing.T) {
	t.Parallel()
	held := holdDelegateFinalizing(t)
	before := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID)
	result := make(chan tool.ExecResult, 1)
	stream := held.s.Events()
	go func() {
		for ev := range stream {
			if data, ok := ev.Data.(events.DelegateUpdatedData); ok && data.DelegateID == held.delegateID && data.Lifecycle == string(delegateLifecycleIdle) {
				result <- executeDelegateTool(context.Background(), held.s, "call_send", "delegate_send", map[string]any{"to": held.delegateID, "content": "Is drain ordering fine?"})
				return
			}
		}
	}()
	held.release()
	var res tool.ExecResult
	select {
	case res = <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("no send followed the idle event")
	}
	if !sendTaken(res) {
		t.Fatalf("the send on the idle event = %q (error %v), want it taken", res.Output, res.IsError)
	}
	if got := delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID).Generation; got != before.Generation+1 {
		t.Fatalf("generation after the send = %d, want %d", got, before.Generation+1)
	}
}
