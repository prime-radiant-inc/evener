package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// The 72h fleet audit (~/tool-failure-audit) found 446 calls to deferred
// tools that delegate children never loaded: a fresh child's history is
// empty, so the per-round disclosure triggers (skills, guides) have nothing
// to fire on, and nothing scans the brief itself. These tests pin the fix:
// a delegate's first input preloads the schemas of the deferred tools its
// text names, plus the starter kit every delegate ends up needing (memory
// lookup and the status note), so the child's first calls need no
// tool_search. The notice rides as a machinery turn BEFORE the brief: the
// assignment must stay the newest user message a fresh delegate sees, or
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
	sess := newSession(t, withStateDir(t.TempDir()), withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))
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
