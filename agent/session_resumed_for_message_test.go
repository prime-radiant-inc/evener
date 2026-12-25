package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// resumeForMessage restores the session a dead daemon left in dir, launched for
// the message "woke". The model runs first on its first request.
func resumeForMessage(t *testing.T, dir, id string, first func(sess *Session)) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("load the session: %v", err)
	}
	var restored *Session
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", answers(func(llm.Request) llm.Response {
		first(restored)
		return agenttest.FinalResponse("done")
	})...))
	restored, err = RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta,
		RestoreSessionConfig{StateDir: dir, ResumedForMutation: "cm-woke", testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("restore the session: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}

// The person who wakes a session sends a message to a session at rest. The
// daemon may first take what the last one left, and the message waits for that
// instead of coming back to the person.
func TestTheMessageADaemonWasStartedForRunsBehindTheWorkItFound(t *testing.T) {
	t.Parallel()

	t.Run("messages that waited in the queue", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		queueOneMutation(t, crashed, "cm-waiting", "waiting")
		queueOneMutation(t, crashed, "cm-next", "next")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(sess *Session) {
			startMutation(t, sess, "woke")
			// Its answer was lost, so the client sends it again.
			startMutation(t, sess, "woke")
		})
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "waiting", "next", "woke")
	})

	t.Run("a queued message the last daemon was running, with one more behind it", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		queueOneMutation(t, crashed, "cm-running", "running")
		claimed := crashed.popQueueHead()
		if claimed.ClientMutationID != "cm-running" {
			t.Fatalf("claimed %q, want the queued message", claimed.ClientMutationID)
		}
		crashed.beginExecution(claimed.StableTurnID)
		if err := crashed.acceptUserInput(withQueuedClientMutation(tripwireCtx(t), claimed), claimed.Text, nil, nil, true); err != nil {
			t.Fatalf("leave the turn running: %v", err)
		}
		queueOneMutation(t, crashed, "cm-behind", "behind")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(sess *Session) { startMutation(t, sess, "woke") })
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "running", "behind", "woke")
	})

	t.Run("a queued message the last daemon had only taken", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		queueOneMutation(t, crashed, "cm-taken", "taken")
		if claimed := crashed.popQueueHead(); claimed.ClientMutationID != "cm-taken" {
			t.Fatalf("claimed %q, want the queued message", claimed.ClientMutationID)
		}
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(sess *Session) { startMutation(t, sess, "woke") })
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "taken", "woke")
	})

	t.Run("a start this daemon has not taken yet", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		startMutation(t, crashed, "waiting")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(*Session) {})
		startMutation(t, restored, "woke")
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "waiting", "woke")
	})

	t.Run("a Stop of the work it found", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		startMutation(t, crashed, "stopped")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(*Session) {})
		startMutation(t, restored, "woke")
		stopped, err := restored.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {})
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
		if got := restored.clientMutations.snapshot().Journal["cm-stopped"].StableTurnID; stopped.Receipt.TurnID != got {
			t.Fatalf("Stop ended turn %q, want the message that was waiting first, %q", stopped.Receipt.TurnID, got)
		}
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "woke")
	})
}

func TestAnotherMessageIsRefusedWhileTheDaemonRunsTheWorkItFound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	crashed := newOrderTestSession(t, dir, nil)
	queueOneMutation(t, crashed, "cm-waiting", "waiting")
	crashed.Close()

	var refused error
	restored := resumeForMessage(t, dir, crashed.ID(), func(sess *Session) {
		_, refused = sess.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "cm-other",
			Input:            []appwire.InputItem{{Type: "text", Text: "other"}},
		})
	})
	runServeProbes(t, restored)
	if !isClientMutationConflict(refused) {
		t.Fatalf("another start while the queued message runs = %v, want a conflict", refused)
	}
	assertRanInOrder(t, restored, "waiting")
}
