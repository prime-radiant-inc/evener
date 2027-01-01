package admission_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/asktest"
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

func askStep(llm.Request) llm.Response {
	return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
}

// The second step traps an extra round before an exhausted script could
// obscure the boundary failure with an unrelated bare-text retry.
func TestAskUser_EarlyAskStillEndsTurn(t *testing.T) {
	t.Parallel()
	sess, f := newAdmissionSession(t, "", askStep, func(llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call: the model had a read_file call queued for round 2, but an early ask must still end the turn at its own round's boundary")
		return llm.Response{}
	})

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "which db should we use?", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (an early ask still ends the turn at its round's boundary)", got)
	}
	if got := sess.State(); got != agent.SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, agent.SessionAwaiting)
	}
}

// A terminal communicate delivers its message while the ask keeps the
// session awaiting input.
func TestAskUser_ComposesWithCommunicate(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	message := t.Name()
	comm := agenttest.CommunicateCall("c1", message)
	sess, f := newAdmissionSession(t, "", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask, comm)
	})

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if strings.TrimSpace(out) != message {
		t.Fatalf("ProcessInput returned %q, want the communicate message delivered", out)
	}
	if got := sess.State(); got != agent.SessionAwaiting {
		t.Fatalf("state = %q, want %q (the ask overrides communicate's idle boundary)", got, agent.SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

// The entry gate must refuse a continuation regardless of who offered it.
func TestAskUser_EntryGateRefusesContinuationWake(t *testing.T) {
	t.Parallel()
	sess, f := newAdmissionSession(t, "", askStep, func(llm.Request) llm.Response {
		t.Fatalf("should not reach a model call: the entry gate must refuse EntryContinuation while awaiting")
		return llm.Response{}
	})

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.State(); got != agent.SessionAwaiting {
		t.Fatalf("state before entry-gate probe = %q, want %q", got, agent.SessionAwaiting)
	}

	out, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, agent.EntryContinuation)
	if err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation) while awaiting returned an error: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("ProcessInputKind(EntryContinuation) while awaiting returned %q, want empty (no-op)", out)
	}
	if got := sess.State(); got != agent.SessionAwaiting {
		t.Fatalf("state after refused continuation wake = %q, want %q (must not flip)", got, agent.SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests after refused continuation wake = %d, want 1 (no model call)", got)
	}
}

func sessionAwaitingAnswer(t *testing.T) *agent.Session {
	t.Helper()
	s, _ := newAdmissionSession(t, t.TempDir(), askStep)
	if _, err := s.ProcessInput(tripwireCtx(t), "which db should we use?", nil); err != nil {
		t.Fatalf("initial ProcessInput: %v", err)
	}
	if question, _ := s.PendingAskSnapshot(); question == nil || question.Count != 1 {
		t.Fatalf("initial pending question = %+v, want one", question)
	}
	if got := s.State(); got != agent.SessionAwaiting {
		t.Fatalf("pre-restore state = %q, want %q", got, agent.SessionAwaiting)
	}
	return s
}

func TestAskUser_RestoreRederivesAwaiting(t *testing.T) {
	t.Parallel()
	sess := sessionAwaitingAnswer(t)
	meta, dir := sess.Meta(), sess.StateDir()
	sess.Close()

	restored, _ := restoreAdmissionSession(t, meta, dir)

	if got := restored.State(); got != agent.SessionAwaiting {
		t.Fatalf("restored state = %q, want %q", got, agent.SessionAwaiting)
	}
}

func TestAskFenceRestartRevisionCollisionRefused(t *testing.T) {
	t.Parallel()
	s := sessionAwaitingAnswer(t)
	dir := s.StateDir()
	generation, err := schema.NextBootGeneration(dir, s.ID(), 0)
	if err != nil {
		t.Fatal(err)
	}
	s.SetBootGeneration(appwire.BootGeneration(generation))
	_, before := s.PendingAskSnapshot()
	meta := s.Meta()
	s.Close()
	restored, _ := restoreAdmissionSession(t, meta, dir)
	generation, err = schema.NextBootGeneration(dir, restored.ID(), 0)
	if err != nil {
		t.Fatal(err)
	}
	restored.SetBootGeneration(appwire.BootGeneration(generation))
	_, after := restored.PendingAskSnapshot()
	if before.Revision != after.Revision || before.BootGeneration == after.BootGeneration || !reflect.DeepEqual(before.Calls, after.Calls) {
		t.Fatalf("collision scenario missing: before=%+v after=%+v", before, after)
	}
	_, err = restored.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "pre-restart-answer", Input: []appwire.InputItem{{Type: "text", Text: "answer"}},
		ExpectedAskRevision: &before.Revision, ExpectedAskBootGeneration: before.BootGeneration,
	})
	requireAskFenceError(t, err, appwire.ErrorAskFenceMismatch)
	question, state := restored.PendingAskSnapshot()
	if question == nil || question.Count != 1 || len(state.Calls) != 1 || state.Calls[0].CallID != "ask1" {
		t.Fatalf("survivors=%+v question=%+v", state, question)
	}
}

func TestAskFenceSnapshotRestoreOmitsLiveOnlyTruthFlags(t *testing.T) {
	t.Parallel()
	s := sessionAwaitingAnswer(t)
	live, _ := s.PendingAskSnapshot()
	if live.Complete == nil || live.Truncated == nil {
		t.Fatal("live flags absent")
	}
	meta, dir := s.Meta(), s.StateDir()
	s.Close()
	restored, _ := restoreAdmissionSession(t, meta, dir)
	question, state := restored.PendingAskSnapshot()
	if question == nil || question.Complete != nil || question.Truncated != nil || question.TurnID != live.TurnID || question.CallID != live.CallID || state.CompositeTotal != 1 {
		t.Fatalf("restored truth flags fabricated question=%+v state=%+v", question, state)
	}
}

// Closing and joining the reader makes even transient queue changes observable.
func interruptClaimSession(t *testing.T) (*agent.Session, func() [][]string) {
	t.Helper()
	sess, _ := newAdmissionSession(t, t.TempDir())
	var published [][]string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			if data, ok := ev.Data.(events.QueueChangedData); ok {
				published = append(published, slices.Clone(data.Preview))
			}
		}
	}()
	closeSession := sync.OnceFunc(func() {
		sess.Close()
		<-done
	})
	t.Cleanup(closeSession)
	for _, text := range []string{"alpha", "bravo"} {
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "queue-" + text,
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return sess, func() [][]string {
		closeSession()
		return published
	}
}

// interruptedTurnContext returns the context an interrupted turn runs under,
// wired the way cmd/evener serve wires it (a marked turn context with a
// next-turn factory). rootLive=false cancels the root as well, which is what
// makes the drain unavailable: interruptDrainConfig refuses a root that is
// already done, and that refusal is the branch that used to restore the head.
func interruptedTurnContext(t *testing.T, rootLive bool) context.Context {
	t.Helper()
	root, cancelRoot := context.WithCancel(context.Background())
	t.Cleanup(cancelRoot)
	turnCtx, cancelTurn := context.WithCancel(root)
	t.Cleanup(cancelTurn)
	var nextCtx func(context.Context) (context.Context, context.CancelFunc)
	nextCtx = func(parent context.Context) (context.Context, context.CancelFunc) {
		next, cancel := context.WithCancel(parent)
		t.Cleanup(cancel)
		return agent.WithQueuedInputDrainOnInterruptHandler(next, root, nextCtx), cancel
	}
	marked := agent.WithQueuedInputDrainOnInterruptHandler(turnCtx, root, nextCtx)
	cancelTurn()
	if !rootLive {
		cancelRoot()
	}
	return marked
}

// An interrupted turn that cannot run the head must leave the durable queue
// untouched, so a racing compare-and-commit cannot see a transient claim.
func TestUndrainableInterruptMakesNoDurableQueueTransition(t *testing.T) {
	t.Parallel()
	sess, publishedQueues := interruptClaimSession(t)

	before, _ := sess.ClientMutationProjection()
	if before.Depth != 2 {
		t.Fatalf("durable queue depth before the interrupt = %d, want 2; this test is not in the state it means to be", before.Depth)
	}

	// The drain is unavailable (dead root), so the recovery reaches the branch
	// that used to pop the head and push it back.
	_, _ = sess.ProcessInput(interruptedTurnContext(t, false), "interrupted turn", nil)

	after, _ := sess.ClientMutationProjection()
	if len(after.IDs) != 2 || after.IDs[0] != before.IDs[0] || after.IDs[1] != before.IDs[1] {
		t.Fatalf("durable queue after the interrupt = %#v, want %#v unchanged", after.IDs, before.IDs)
	}
	if after.Revision != before.Revision {
		t.Errorf("the queue revision moved from %d to %d across an interrupt that consumed nothing",
			before.Revision, after.Revision)
	}

	// The revision assertion proves no phantom state was durably committed;
	// this proves no client was told one existed. "bravo alone" is the phantom
	// by name: it is the queue with the head claimed and not yet returned, and
	// it is the state a turn/promoteQueuedAsSteer naming index 0 would land on.
	for _, preview := range publishedQueues() {
		if len(preview) == 1 && preview[0] == "bravo" {
			t.Errorf("the queue state %#v reached clients during the interrupt: a promote naming index 0 against it steers \"bravo\", which no client ever saw at index 0", preview)
		}
	}
}

// TestDrainableInterruptClaimsQueueHeadInOneDurableTransition is the other half
// of the contract, and guards the obvious wrong fix: a recovery that closes the
// window by never draining at all. A live root means the head runs, and it must
// cost exactly one durable commit.
func TestDrainableInterruptClaimsQueueHeadInOneDurableTransition(t *testing.T) {
	t.Parallel()
	sess, _ := interruptClaimSession(t)

	before, _ := sess.ClientMutationProjection()
	if before.Depth != 2 {
		t.Fatalf("durable queue depth before the interrupt = %d, want 2", before.Depth)
	}

	_, _ = sess.ProcessInput(interruptedTurnContext(t, true), "interrupted turn", nil)

	after, _ := sess.ClientMutationProjection()
	if len(after.IDs) != 1 || after.IDs[0] != before.IDs[1] {
		t.Fatalf("durable queue after the drain = %#v, want only %q: the interrupted turn must run the head it claimed", after.IDs, before.IDs[1])
	}
	if after.Revision != before.Revision+1 {
		t.Fatalf("the drain cost %d durable queue transitions (revision %d -> %d), want exactly 1: claiming the head is one commit, and any second commit is a state a racing promote can sample",
			after.Revision-before.Revision, before.Revision, after.Revision)
	}
}

func TestAskFenceRestoreSubtractsCapturedCompositesAndLegacyCount(t *testing.T) {
	t.Parallel()
	for _, tail := range []string{"answer", "assistant_final", "generic_result", "new_ask_round"} {
		t.Run(tail, func(t *testing.T) {
			history := []schema.Turn{{Kind: schema.TurnUserInput}}
			history = append(history, asktest.FenceAskRound(t, "ask-turn", true, "first", "second")...)
			history = append(history, schema.Turn{Kind: schema.TurnUserInput, AskResolution: &schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: "ask-turn", CallID: "first"}}}})
			switch tail {
			case "assistant_final":
				history = append(history, schema.Turn{Kind: schema.TurnAssistant})
			case "generic_result":
				history = append(history, schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "other"}}}}})
			case "new_ask_round":
				history = append(history, asktest.FenceAskRound(t, "answer-turn", true, "third")...)
			}
			state, pending, found := admission.DeriveRestoredState(history, 0, nil)
			want := 1
			if tail == "new_ask_round" {
				want = 2
			}
			if !found || len(pending) != want || pending[0].CallID != "second" {
				t.Fatalf("pending=%+v found=%v", pending, found)
			}
			if state != appwire.SessionStateAwaiting {
				t.Fatalf("state=%s", state)
			}
		})
	}
	for _, mixed := range []bool{false, true} {
		history := []schema.Turn{{Kind: schema.TurnUserInput}}
		history = append(history, asktest.FenceAskRound(t, "legacy", false, "legacy-call")...)
		if mixed {
			history = append(history, schema.Turn{Kind: schema.TurnSteering, SteeringSource: events.SteeringSourceUser, SteeringKind: events.SteeringKindHumanNote})
			history = append(history, asktest.FenceAskRound(t, "named", true, "named-call", "survivor")...)
		}
		resolution := &schema.AskResolution{LegacyCount: 1}
		if mixed {
			resolution.Calls = []appwire.PendingAskCall{{TurnID: "named", CallID: "named-call"}}
		}
		history = append(history, schema.Turn{Kind: schema.TurnUserInput, AskResolution: resolution})
		_, pending, found := admission.DeriveRestoredState(history, 0, nil)
		if mixed {
			if !found || len(pending) != 1 || pending[0].CallID != "survivor" {
				t.Fatalf("mixed pending=%+v found=%v", pending, found)
			}
		} else if found || len(pending) != 0 {
			t.Fatalf("legacy pending=%+v found=%v", pending, found)
		}
	}
}
