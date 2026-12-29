package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// skillContentEnvelope builds one rendered skill-context carrier and the identity that
// names it, as the skill delivery path writes them.
func skillContentEnvelope(t *testing.T, name, source string) (string, schema.SkillContentIdentity) {
	t.Helper()
	envelope := "<skill-context>\n" + fmt.Sprintf(`{"name":%q,"source":%q}`, name, source) + "\n</skill-context>"
	digest := sha256.Sum256([]byte(envelope))
	return envelope, schema.SkillContentIdentity{
		Name:           name,
		Source:         source,
		RenderedDigest: hex.EncodeToString(digest[:]),
	}
}

// notificationSteeringTurn builds the runtime steering turn a delivered job
// notification leaves behind.
func notificationSteeringTurn(jobID string) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, llm.User(
		`<job-notification job_id="`+jobID+`" status="done">`+"\njob finished\n</job-notification>"))
	turn.SteeringKind = events.SteeringKindNotification
	return turn
}

// hookContextSteeringTurn builds the steering turn a delivered SubagentStart
// hook's context leaves behind.
func hookContextSteeringTurn(text string) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, llm.User(wrapHookContext(text)))
	turn.SteeringKind = events.SteeringKindHookContext
	return turn
}

// userFillerTurns builds n user-input text turns, so a test keeps its own
// assistant turn the newest one in the history.
func userFillerTurns(n int) []schema.Turn {
	turns := make([]schema.Turn, 0, n)
	for i := range n {
		turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User("filler "+string(rune('A'+i)))))
	}
	return turns
}

// TestSingleTurnReaders_HydrateThemselves drives every reader that answers from
// one turn's payload and asserts each still sees the bytes the turn carried
// before the sweep dropped them.
func TestSingleTurnReaders_HydrateThemselves(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	envelope, identity := skillContentEnvelope(t, "demo", "bundled")
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("the original request")),
		notificationSteeringTurn("job-42"),
		hookContextSteeringTurn("hook noticed something"),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("the assistant reply")),
		stringToolResultTurn("call-skill", envelope),
	}
	// User-input filler keeps every turn above inside the stubbed prefix and
	// leaves the assistant turn above as the newest, so its reader is exercised
	// against a stub rather than the resident tail.
	turns = append(turns, userFillerTurns(8)...)
	recordResidentTurns(t, s, turns...)
	sweepResidentHistory(t, s)

	resident := residentHistoryCopy(s)
	for i := range 5 {
		if resident[i].BodyStub == nil {
			t.Fatalf("turn %d stayed resident, so the reader has no stub to hydrate", i)
		}
	}
	if got := resident[0].Message.Text(); got != "" {
		t.Fatalf("stubbed user turn still holds %q", got)
	}

	if got, want := s.extractOriginalPrompt(), "the original request"; got != want {
		t.Fatalf("extractOriginalPrompt = %q, want %q", got, want)
	}
	if got := liveActivitySessionLabel(s); !strings.Contains(got, "the original request") {
		t.Fatalf("liveActivitySessionLabel = %q, want the user's prose", got)
	}
	if !s.jobNotificationAlreadyInjected("job-42") {
		t.Fatal("jobNotificationAlreadyInjected lost the delivered notification")
	}
	if !s.hookContextAlreadyPresent("hook noticed something") {
		t.Fatal("hookContextAlreadyPresent lost the delivered hook context")
	}
	if got, want := (&subagent{sess: s}).lastAssistantText(), "the assistant reply"; got != want {
		t.Fatalf("lastAssistantText = %q, want %q", got, want)
	}
	if !s.skillContentInLiveHistory(identity) {
		t.Fatal("skillContentInLiveHistory lost the retained envelope")
	}
}

// TestRound_StubbedHistorySendsIdenticalRequest proves the sweep is invisible to
// the request: the messages built from the stubbed history equal the messages
// built from the same history while its payloads were still resident.
func TestRound_StubbedHistorySendsIdenticalRequest(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	turns := plainTurns(10)
	turns = append(turns, stringToolResultTurn("call-1", "tool output"))
	recordResidentTurns(t, s, turns...)

	prepared, err := s.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	fullHistory, fullReq := prepared.history, prepared.request
	if err != nil {
		t.Fatalf("prepare the full request: %v", err)
	}
	if n := sweepResidentHistory(t, s); n == 0 {
		t.Fatal("the sweep stubbed nothing, so there is nothing to compare")
	}
	prepared, err = s.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	stubbedHistory, stubbedReq := prepared.history, prepared.request
	if err != nil {
		t.Fatalf("prepare the stubbed request: %v", err)
	}
	if !reflect.DeepEqual(fullReq.Messages, stubbedReq.Messages) {
		t.Fatalf("the stubbed history sent a different request:\nfull:    %#v\nstubbed: %#v", fullReq.Messages, stubbedReq.Messages)
	}
	if !reflect.DeepEqual(fullHistory, stubbedHistory) {
		t.Fatalf("the stubbed history projected differently:\nfull:    %#v\nstubbed: %#v", fullHistory, stubbedHistory)
	}
}

// historyCaptureStrategy records the turns AfterAction is handed.
type historyCaptureStrategy struct {
	spyStrategy
	mu  sync.Mutex
	got []schema.Turn
}

func (h *historyCaptureStrategy) AfterAction(_ context.Context, history []schema.Turn, _ *llm.Client) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append([]schema.Turn(nil), history...)
	return nil
}

// TestAfterAction_StubbedHistoryReceivesFullTurns proves the strategy reasons
// over the same payloads as every other reader: a stubbed history must reach it
// hydrated.
func TestAfterAction_StubbedHistoryReceivesFullTurns(t *testing.T) {
	t.Parallel()
	strategy := &historyCaptureStrategy{}
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{contextStrategyOverride: strategy},
	}), withDir(t.TempDir()), withStateDir(t.TempDir()))
	turns := plainTurns(12)
	recordResidentTurns(t, s, turns...)
	sweepResidentHistory(t, s)

	if err := s.notifyStrategyAfterAction(context.Background()); err != nil {
		t.Fatalf("notifyStrategyAfterAction: %v", err)
	}
	if len(strategy.got) != len(turns) {
		t.Fatalf("AfterAction received %d turns, want %d", len(strategy.got), len(turns))
	}
	var width int
	for _, turn := range strategy.got {
		width += len(turn.Message.Text())
	}
	var want int
	for _, turn := range turns {
		want += len(turn.Message.Text())
	}
	if width != want {
		t.Fatalf("AfterAction read %d payload bytes, want %d", width, want)
	}
}

// TestDelegateAutomaticAttention_HydratesTheProjection proves the automatic
// attention drive presents the payloads its stubbed resident history dropped.
func TestDelegateAutomaticAttention_HydratesTheProjection(t *testing.T) {
	t.Parallel()
	profile := namedInstanceProfile("ant", "anthropic", "claude-sonnet-4-5")
	runtime := newSession(t, withAdapter(&fakeAdapter{name: "ant"}), withProfile(profile),
		withDir(t.TempDir()), withStateDir(t.TempDir()))
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].runtime = runtime
	c.live[lease.delegateID].binding.runtime = runtime
	c.mu.Unlock()

	turns := plainTurns(10)
	recordResidentTurns(t, runtime, turns...)
	sweepResidentHistory(t, runtime)
	if resident := residentHistoryCopy(runtime); resident[0].Message.Text() != "" {
		t.Fatalf("the drive's history was not stubbed: %q", resident[0].Message.Text())
	}

	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	ctx = context.WithValue(ctx, delegateAttentionRunContextKey{}, struct{}{})
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, new(events.RoundTimings))
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare the attention drive's request: %v", err)
	}
	if !messageTextPresent(history, turns[0].Message.Text()) {
		t.Fatalf("the drive presented %#v, want the stubbed turn's payload", history)
	}
}

// messageTextPresent reports whether any message carries text.
func messageTextPresent(history []llm.Message, text string) bool {
	for _, msg := range history {
		if msg.Text() == text {
			return true
		}
	}
	return false
}

// TestHydration_DoesNotTakeTheSessionLock proves a stub's transcript read holds
// no session lock: an append that lands while the read is in flight completes.
func TestHydration_DoesNotTakeTheSessionLock(t *testing.T) {
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, plainTurns(8)...)
	sweepResidentHistory(t, s)

	var once sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	originalOpen := transcriptview.OpenTranscriptFile
	transcriptview.OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
		once.Do(func() { close(entered) })
		<-release
		return originalOpen(path, root)
	}
	t.Cleanup(func() { transcriptview.OpenTranscriptFile = originalOpen })

	read := make(chan schema.Turn, 1)
	go func() {
		turn, _ := s.hydrateResidentTurn(false, func(t schema.Turn) bool { return t.Kind == schema.TurnUserInput })
		read <- turn
	}()
	<-entered

	appended := make(chan struct{})
	go func() {
		s.recordTurn(schema.NewTurn(schema.TurnAssistant, llm.Assistant("appended while reading")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("appended while reading")))
		close(appended)
	}()
	select {
	case <-appended:
	// TRIPWIRE: the append is a few memory writes once the reader releases the
	// lock, so ten seconds only expires when the reader still holds it.
	case <-time.After(10 * time.Second):
		t.Fatal("a stub's transcript read held the session lock across its IO")
	}
	close(release)
	if turn := <-read; turn.Message.Text() != "turn text a" {
		t.Fatalf("hydrated turn text = %q, want the recorded payload", turn.Message.Text())
	}
}

// TestIdentityReaders_NeedNoBodies proves the readers that answer from a turn's
// identity keep answering after the sweep drops its payloads.
func TestIdentityReaders_NeedNoBodies(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	mutation := schema.NewTurn(schema.TurnUserInput, llm.User("mutation input"))
	mutation.ClientMutationID = "mut-1"
	mutation.StableTurnID = "stable-1"
	conversation := schema.NewTurn(schema.TurnUserInput, llm.User("conversation input"))
	conversation.ConversationCoverageRef = "conv-1"
	conversation.ConversationInputIDs = []string{"input-1"}
	failure := schema.NewTurn(schema.TurnFailure, llm.User("boom"))
	attention := schema.NewTurn(schema.TurnSteering, llm.User("resident attention"))
	attention.AttentionID = "att-1"

	// The failure sits inside the stubbed prefix with only bookkeeping turns
	// after it: historyTurnFailure walks backward past those, so the sweep is
	// visible to it without a payload reader standing in the way.
	turns := []schema.Turn{mutation, conversation, attention, failure}
	for i := range 6 {
		turns = append(turns, schema.NewTurn(schema.TurnSystem, llm.User("bookkeeping "+string(rune('A'+i)))))
	}
	recordResidentTurns(t, s, turns...)
	full := residentHistoryCopy(s)

	s.attentionMu.Lock()
	attentionBefore := s.residentAttentionTurnIDsLocked()
	s.attentionMu.Unlock()
	mutationBefore := s.clientMutationTranscriptItems("mut-1", "stable-1")
	foldableBefore := s.hasFoldableHistory()

	sweepResidentHistory(t, s)
	stubbed := residentHistoryCopy(s)
	for i := range 4 {
		if stubbed[i].BodyStub == nil {
			t.Fatalf("turn %d stayed resident, so the identity reader has no stub to answer from", i)
		}
	}

	stubbedFailure, stubbedOK := historyTurnFailure(stubbed)
	fullFailure, fullOK := historyTurnFailure(full)
	if !stubbedOK || !fullOK {
		t.Fatalf("historyTurnFailure found the failure: stubbed %v, full %v", stubbedOK, fullOK)
	}
	if stubbedFailure.Kind != fullFailure.Kind || stubbedFailure.StableTurnID != fullFailure.StableTurnID {
		t.Fatalf("historyTurnFailure answered %#v, want %#v", stubbedFailure, fullFailure)
	}
	if got, want := s.conversationInputsLocked(stubbed), s.conversationInputsLocked(full); !reflect.DeepEqual(got, want) {
		t.Fatalf("conversationInputsLocked = %v, want %v", got, want)
	}
	if got, want := s.snapshotConversationCoverageLocked(stubbed), s.snapshotConversationCoverageLocked(full); !reflect.DeepEqual(got, want) {
		t.Fatalf("conversation coverage = %v, want %v", got, want)
	}
	s.attentionMu.Lock()
	attentionAfter := s.residentAttentionTurnIDsLocked()
	s.attentionMu.Unlock()
	if !reflect.DeepEqual(attentionBefore, attentionAfter) {
		t.Fatalf("residentAttentionTurnIDsLocked = %v, want %v", attentionAfter, attentionBefore)
	}
	if _, ok := attentionAfter["att-1"]; !ok {
		t.Fatalf("residentAttentionTurnIDsLocked = %v, want the resident attention id", attentionAfter)
	}
	if got := s.clientMutationTranscriptItems("mut-1", "stable-1"); !reflect.DeepEqual(got, mutationBefore) {
		t.Fatalf("clientMutationTranscriptItems = %#v, want %#v", got, mutationBefore)
	}
	if got := s.hasFoldableHistory(); got != foldableBefore {
		t.Fatalf("hasFoldableHistory = %v, want %v", got, foldableBefore)
	}
}

// TestFoldForceCompact_StubbedHistoryReachesTheSummarizer proves the fold hands
// the summarizer the payloads the sweep dropped: a forced fold's prompt carries
// text that only the transcript still holds.
func TestFoldForceCompact_StubbedHistoryReachesTheSummarizer(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var prompts []string
	record := func(req llm.Request) llm.Response {
		var joined strings.Builder
		for _, msg := range req.Messages {
			joined.WriteString(msg.Text())
			joined.WriteString("\n")
		}
		mu.Lock()
		prompts = append(prompts, joined.String())
		mu.Unlock()
		return llm.Response{Message: llm.Assistant("## Summary\nfolded")}
	}
	s := newSession(t,
		withAdapter(newFakeAdapter("ant", record)),
		withProfile(WithCheapModel(withContextWindow(namedInstanceProfile("ant", "anthropic", "claude-sonnet-4-5"), 200_000), "claude-sonnet-4-5")),
		withDir(t.TempDir()), withStateDir(t.TempDir()))
	// Bulky turns: a fold only summarizes history whose payload is worth
	// replacing, and the summarizer must see the stubbed turn's own text.
	body := strings.Repeat("payload ", 300)
	turns := make([]schema.Turn, 0, 14)
	for i := range 14 {
		text := body
		if i == 0 {
			text = "turn text a " + body
		}
		if i%2 == 0 {
			turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		} else {
			turns = append(turns, schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)))
		}
	}
	recordResidentTurns(t, s, turns...)
	sweepResidentHistory(t, s)
	if resident := residentHistoryCopy(s); resident[0].Message.Text() != "" {
		t.Fatalf("the folded history was not stubbed: %q", resident[0].Message.Text())
	}
	if err := s.requestForceCompact("summarize the completed work"); err != nil {
		t.Fatalf("requestForceCompact: %v", err)
	}
	s.applyPendingForceCompact(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(prompts) == 0 {
		t.Fatal("the fold never asked a summarizer")
	}
	for _, prompt := range prompts {
		if strings.Contains(prompt, "turn text a") {
			return
		}
	}
	t.Fatalf("no summarizer prompt carried the stubbed turn's text (%d prompts)", len(prompts))
}
