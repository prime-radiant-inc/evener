package admission_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestMain(m *testing.M) {
	sessiontest.Main(m)
}

func tripwireCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func newAdmissionSession(t *testing.T, stateDir string, steps ...func(llm.Request) llm.Response) (*agent.Session, *agenttest.FakeAdapter) {
	t.Helper()
	client, model := agenttest.OpenAIClient(steps...)
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), agenttest.RegisterSessionNamer(client))
	dir := stateDir
	cfg := agent.SessionConfig{StateDir: stateDir}
	if dir == "" {
		dir = t.TempDir()
		cfg.MaxSubagentDepth = 1
		cfg.AgentsDocPath = filepath.Join(dir, "no-personal-AGENTS.md")
	}
	s, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, model
}

func restoreAdmissionSession(t *testing.T, meta schema.SessionMeta, dir string, steps ...func(llm.Request) llm.Response) (*agent.Session, *agenttest.FakeAdapter) {
	t.Helper()
	client, model := agenttest.OpenAIClient(steps...)
	s, err := agent.RestoreSessionFromMetaWithConfig(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, agent.RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, model
}

// A daemon that is shutting down keeps answering its open connections for a
// moment after its session closed. A message accepted then is saved, and the
// next resume runs it, so the user loses nothing and the order holds.
func TestInputAcceptedByAClosedSessionReachesTheModelInOrderAfterResume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess, _ := newAdmissionSession(t, dir)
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
	reply := func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.CommunicateCallArgs("communicate_test_call", map[string]any{
			"content": "ok", "output": map[string]any{"message": "ok"},
		}))
	}
	resumed, model := restoreAdmissionSession(t, meta, dir, slices.Repeat([]func(llm.Request) llm.Response{reply}, 8)...)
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

// The turn ID returned to a client must never alias a transcript entry ID.
func TestClientMutation_StartReceiptTurnIDIsOutsideTheEntryIndexNamespace(t *testing.T) {
	t.Parallel()
	sess, _ := newAdmissionSession(t, "")
	sess.SetClientMutationStartWakeFunc(func() {})

	response, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "namespace-check",
		Input:            []appwire.InputItem{{Type: "text", Text: "answer"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if response.Receipt.TurnID == "" {
		t.Fatal("start receipt carried no turn id")
	}
	for entryIndex := 1; entryIndex <= 500; entryIndex++ {
		if response.Receipt.TurnID == fmt.Sprintf("turn_%d", entryIndex) {
			t.Fatalf("start receipt turn id %q is the id transcript entry %d carries", response.Receipt.TurnID, entryIndex)
		}
	}
}

// Unfenced queue and steer accept ordinary input even when no question is
// pending. Only a caller supplying the question fence asks for a comparison
// against the observed set (docs/internals/managers.md#question-fences).
func TestAskFenceEmptySetArrivalAdmitsUnbranched(t *testing.T) {
	t.Parallel()
	sess, model := newAdmissionSession(t, "")
	// Admit both arrivals while the first model request is in flight, so the
	// steer targets an active turn with no intervening interrupt.
	model.SetSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			checkEmptySetArrivals(t, sess)
			return agenttest.FinalResponse("done")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	})
	_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "turn-1", Input: []appwire.InputItem{{Type: "text", Text: "start"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ran, err := sess.ProcessClientMutationStart(tripwireCtx(t), nil); err != nil || !ran || len(model.Requests()) == 0 {
		t.Fatalf("start did not reach the model: ran=%v err=%v", ran, err)
	}
}

func checkEmptySetArrivals(t *testing.T, sess *agent.Session) {
	t.Helper()
	if sess.HasPendingAsk() {
		t.Fatal("test setup broken: session must start with an empty pending set")
	}

	// A queued answer-shaped arrival against the empty set: admitted, applied.
	queue, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mutation-empty-set-queue",
		Input:            []appwire.InputItem{{Type: "text", Text: "delayed answer"}},
	})
	if err != nil {
		t.Fatalf("queue against empty pending set: %v", err)
	}
	if queue.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("queue disposition = %q, want applied (today's unbranched admission)", queue.Receipt.Disposition)
	}

	// A user steer against the empty set: admitted, applied.
	steer, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "mutation-empty-set-steer",
		Input:            []appwire.InputItem{{Type: "text", Text: "delayed answer"}},
	})
	if err != nil {
		t.Fatalf("steer against empty pending set: %v", err)
	}
	if steer.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("steer disposition = %q, want applied (today's unbranched admission)", steer.Receipt.Disposition)
	}

	// Admitting plain input leaves the pending set empty.
	if _, got := sess.PendingAskSnapshot(); got == nil || len(got.Calls) != 0 {
		t.Fatalf("pending set after empty-set arrivals = %+v, want authoritative absence", got)
	}
}

func requireAskFenceError(t *testing.T, err error, info appwire.ErrorInfo) {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error=%v, want typed %s", err, info)
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok || data.EvenerErrorInfo != info {
		t.Fatalf("error data=%+v, want %s", data, info)
	}
}

func TestAskFencePairShapeValidatedAtAllAdmissions(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"start", "queue", "steer"} {
		for _, shape := range []string{"revision-only", "generation-only", "blank-generation"} {
			t.Run(mode+"/"+shape, func(t *testing.T) {
				s, _ := newAdmissionSession(t, "")
				input := []appwire.InputItem{{Type: "text", Text: "input"}}
				revision := new(uint64(0))
				generation := "current"
				switch shape {
				case "revision-only":
					generation = ""
				case "generation-only":
					revision = nil
				case "blank-generation":
					generation = " "
				}
				var err error
				switch mode {
				case "start":
					_, err = s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "invalid-pair", Input: input, ExpectedAskRevision: revision, ExpectedAskBootGeneration: generation})
				case "queue":
					_, err = s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "invalid-pair", Input: input, ExpectedAskRevision: revision, ExpectedAskBootGeneration: generation})
				default:
					_, err = s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "invalid-pair", Input: input, ExpectedAskRevision: revision, ExpectedAskBootGeneration: generation})
				}
				requireAskFenceError(t, err, appwire.ErrorInvalidParams)
			})
		}
	}
}

func TestClientMutationPersist_RestoreRejectsMalformedSnapshot(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess, _ := newAdmissionSession(t, stateDir)
	sessionID := sess.ID()
	sess.Close()

	path := filepath.Join(stateDir, "mutations", sessionID+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"journal":`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	client, _ := agenttest.OpenAIClient()
	restored, err := agent.RestoreSessionFromMetaWithConfig(
		client,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		meta,
		agent.RestoreSessionConfig{StateDir: stateDir},
	)
	if restored != nil {
		restored.Close()
		t.Fatal("RestoreSessionFromMetaWithConfig returned a session for a malformed mutation snapshot")
	}
	if err == nil {
		t.Fatal("RestoreSessionFromMetaWithConfig accepted a malformed mutation snapshot")
	}
}
