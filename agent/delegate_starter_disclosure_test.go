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
		if t.Kind == schema.TurnSteering && t.SteeringKind == events.SteeringKindNotification && strings.Contains(t.Message.Text(), "Preloaded for your first turn") {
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
	if got := intentRequestLastUserText(first); strings.Contains(got, "Preloaded for your first turn") {
		t.Errorf("child's newest user message is the schema notice, not the assignment: %q", got)
	}
	// In the request itself the notice precedes the brief.
	noticeIdx, briefIdx := -1, -1
	for i, message := range first.Messages {
		text := message.Text()
		if strings.Contains(text, "Preloaded for your first turn") {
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
		case turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindNotification && strings.Contains(turn.Message.Text(), "Preloaded for your first turn"):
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
