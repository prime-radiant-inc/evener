package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

// Only a delegate with a worktree of its own is told to clear it out before
// reporting: anywhere else those instructions would reach a checkout other
// people are using.

// scriptedChildren gives every child a scripted model. A child told to
// delegate does so once, then reports.
func scriptedChildren(t *testing.T, s *Session) {
	t.Helper()
	s.cfg.testOnly.childClientFactory = func() *llm.Client {
		client := llm.NewClient()
		client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
			if requestContainsText(req, delegateOnceTask) && toolResultTextForCall(req, "nest") == "" {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "nest", Name: "delegate", Arguments: []byte(`{"prompt":"share the lane"}`), Type: "function"})
			}
			return communicateWithDefaultOutput("done")
		}})
		registerTestSessionNamer(client)
		return client
	}
}

const delegateOnceTask = "coordinate one helper"

func spawnFinishedDelegate(t *testing.T, parent *Session, args delegateArgs) (string, *subagent) {
	t.Helper()
	created := parent.createDelegate(context.Background(), args)
	if created.Err != nil {
		t.Fatalf("create delegate: %v", created.Err)
	}
	child := parent.subagents.get(created.ChildSessionID)
	if child == nil || child.sess == nil {
		t.Fatalf("child session %q is missing", created.ChildSessionID)
	}
	waitSubagentRun(t, child)
	return created.DelegateID, child
}

func suppliedWorktree(s *Session) bool {
	data, _ := s.buildPromptData(s.env)
	return data.SuppliedWorktree
}

func TestSuppliedWorktreePrompt_OnlyForADelegatesOwnWorktree(t *testing.T) {
	t.Parallel()
	repo := newRetirementWorktreeRepo(t)
	scriptedChildren(t, repo.s)

	_, shared := spawnFinishedDelegate(t, repo.s, delegateArgs{Task: "write in the shared checkout"})
	_, reader := spawnFinishedDelegate(t, repo.s, delegateArgs{Task: "look around", AgentType: "explorer"})
	allowance := 1
	_, coordinator := spawnFinishedDelegate(t, repo.s, delegateArgs{Task: delegateOnceTask, Isolation: "worktree", DelegationAllowance: &allowance})
	helpers := coordinator.sess.subagents.directSubagents()
	if len(helpers) != 1 {
		t.Fatalf("coordinator has %d helpers, want 1", len(helpers))
	}
	nested := helpers[0]
	waitSubagentRun(t, nested)

	for _, tc := range []struct {
		name string
		sess *Session
		want bool
	}{
		{name: "root", sess: repo.s},
		{name: "shared checkout", sess: shared.sess},
		{name: "read only", sess: reader.sess},
		{name: "isolated", sess: coordinator.sess, want: true},
		{name: "sharing an isolated delegate's lane", sess: nested.sess},
	} {
		if got := suppliedWorktree(tc.sess); got != tc.want {
			t.Errorf("%s: SuppliedWorktree = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestSuppliedWorktreePrompt_OutsideGit(t *testing.T) {
	t.Parallel()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = t.TempDir()
	root := newSession(t, withConfig(cfg))
	scriptedChildren(t, root)
	_, child := spawnFinishedDelegate(t, root, delegateArgs{Task: "work without git"})
	if suppliedWorktree(child.sess) {
		t.Error("a delegate outside git was told it has a supplied worktree")
	}
}

func TestSuppliedWorktreePrompt_SurvivesColdRestore(t *testing.T) {
	t.Parallel()
	repo := newRetirementWorktreeRepo(t)
	root := repo.s
	scriptedChildren(t, root)
	id, child := spawnFinishedDelegate(t, root, delegateArgs{Task: "isolated work", Isolation: "worktree"})

	// Drop the resident child so the next run rebuilds it from the descriptor.
	teardownChildSession(context.Background(), child.sess)
	root.subagents.removeSession(child.sess.id, child.sess)
	root.delegateController.detachReleasedLaneRuntime(id, child.sess)

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), id)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	settleRestartBeforeClose(t, root, started.lease)
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil || !restored {
		t.Fatalf("restoreIdle: restored=%t err=%v", restored, err)
	}
	t.Cleanup(sub.sess.discardRestoredCandidate)
	if !suppliedWorktree(sub.sess) {
		t.Error("the restored delegate lost its supplied worktree")
	}
}

// The template gates on the field.
func TestSuppliedWorktreePrompt_FieldChangesThePrompt(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	data, _ := s.buildPromptData(s.env)
	data.IsSubagent = true
	render := func(supplied bool) string {
		data.SuppliedWorktree = supplied
		out, err := executeSystemPromptTemplate(data)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if render(true) == render(false) {
		t.Error("SuppliedWorktree does not change the prompt")
	}
}
