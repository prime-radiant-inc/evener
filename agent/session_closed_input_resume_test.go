package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// A daemon that is shutting down keeps answering its open connections for a
// moment after its session closed. A message accepted then is saved, and the
// next resume runs it, so the user loses nothing and the order holds.
func TestInputAcceptedByAClosedSessionReachesTheModelInOrderAfterResume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	sess.Close()

	text := func(s string) []appwire.InputItem { return []appwire.InputItem{{Type: "text", Text: s}} }
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "late-start", Input: text("first message")})
	if err != nil {
		t.Fatalf("start on the closed session: %v", err)
	}
	if started.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("start receipt = %+v, want applied", started.Receipt)
	}
	queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "late-queue", Input: text("second message")})
	if err != nil {
		t.Fatalf("queue on the closed session: %v", err)
	}
	if queued.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("queue receipt = %+v, want applied", queued.Receipt)
	}

	meta, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatal(err)
	}
	// Every call gets the same turn-ending reply, because the session also asks
	// the model for a title at a time of its own.
	reply := func(llm.Request) llm.Response { return communicateWithDefaultOutput("ok") }
	model := newFakeAdapter("openai", slices.Repeat([]func(llm.Request) llm.Response{reply}, 8)...)
	client := llm.NewClient()
	client.Register(model)
	resumed, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta,
		RestoreSessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	// The daemon probes for saved work in this order when it starts.
	if _, _, err := resumed.ProcessClientMutationStart(t.Context(), nil); err != nil {
		t.Fatalf("run the saved start: %v", err)
	}
	if _, _, err := resumed.ProcessPendingUserInput(t.Context(), nil); err != nil {
		t.Fatalf("run the saved queue: %v", err)
	}

	// Turn requests offer tools and title requests do not. The last turn request
	// carries the whole conversation.
	turns := slices.DeleteFunc(model.Requests(), func(r llm.Request) bool { return len(r.Tools) == 0 })
	if len(turns) != 2 {
		t.Fatalf("the resumed session ran %d turns, want one for each message", len(turns))
	}
	var seen []string
	for _, message := range turns[1].Messages {
		if s := message.Text(); message.Role == llm.RoleUser && slices.Contains([]string{"first message", "second message"}, s) {
			seen = append(seen, s)
		}
	}
	if want := []string{"first message", "second message"}; !slices.Equal(seen, want) {
		t.Fatalf("the model saw %q, want %q", seen, want)
	}
}
