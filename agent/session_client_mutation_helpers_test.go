package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// Live sessions and headless stores exercise the same durable mutation journal.
// The input wrappers mint mutation IDs and call the production handlers.

// SteerWithImages queues a steering message that carries optional image
// attachments alongside the text. The combined message is appended to
// session history as a TurnSteering with text + ContentImage parts when
// the steering queue is drained (kata t5j6).
func (s *Session) SteerWithImages(msg string, images []ImageAttachment) error {
	_, err := s.trySteerWithImages(msg, images)
	return err
}

func (s *Session) trySteerWithImages(msg string, images []ImageAttachment) (bool, error) {
	return s.trySteerWithImagesAndProvenance(msg, images, nil, "")
}

// SteerFromUser queues a text-only steering message sent by the human user
// mid-turn (the UI steer action). Unlike daemon/system nudges queued via
// Steer, it is marked Source "user" so UIs render it as a user message
// rather than a system steering divider (issue #24).
func (s *Session) SteerFromUser(msg string) error {
	return s.SteerFromUserWithImages(msg, nil)
}

// SteerFromUserWithImages is SteerFromUser with optional image attachments,
// mirroring SteerWithImages for the human-sent path.
func (s *Session) SteerFromUserWithImages(msg string, images []ImageAttachment) error {
	if strings.TrimSpace(msg) == "" && len(images) == 0 {
		return nil
	}
	_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		Ref:              s.ID(),
		ClientMutationID: "legacy_" + delivery.NewQueueEntryID(),
		Input:            clientMutationInput(msg, images, nil),
	})
	return err
}

// Enqueue appends a text-only user message to the per-session input queue
// through AcceptClientMutationQueue. See EnqueueWithImages for the variant that
// carries image attachments alongside the text. The context is unused: the
// handler takes none.
func (s *Session) Enqueue(ctx context.Context, text string) error {
	return s.EnqueueWithImages(ctx, text, nil)
}

// EnqueueWithImages appends a user message (text + optional images) to the
// per-session input queue through AcceptClientMutationQueue, so every refusal
// is the handler's own.
func (s *Session) EnqueueWithImages(_ context.Context, text string, images []ImageAttachment) error {
	_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		Ref:              s.ID(),
		ClientMutationID: "legacy_" + delivery.NewQueueEntryID(),
		Input:            clientMutationInput(text, images, nil),
	})
	return err
}

// DrainAsSteer drains the whole queue into one steering message through
// AcceptClientMutationDrainAsSteer, naming the queue revision it read.
func (s *Session) DrainAsSteer(ctx context.Context) error {
	return s.DrainAsSteerWithInput(ctx, "", nil)
}

// DrainAsSteerWithInput is DrainAsSteer with a composer payload the handler
// appends to the queue before draining it.
func (s *Session) DrainAsSteerWithInput(_ context.Context, text string, images []ImageAttachment) error {
	if err := s.ensureClientMutationStore(); err != nil {
		return err
	}
	_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		Ref:                   s.ID(),
		ClientMutationID:      "legacy_" + delivery.NewQueueEntryID(),
		ExpectedQueueRevision: s.clientMutations.Snapshot().QueueRevision,
		Input:                 clientMutationInput(text, images, nil),
	})
	return err
}

// PromoteQueuedAsSteer promotes the queued message at index, or the one named
// by a non-empty expectedID, through AcceptClientMutationPromoteQueuedAsSteer.
func (s *Session) PromoteQueuedAsSteer(_ context.Context, index int, expectedID string) error {
	_, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		Ref:              s.ID(),
		Index:            index,
		ClientMutationID: "legacy_" + delivery.NewQueueEntryID(),
		ExpectedEntryID:  expectedID,
	})
	return err
}

// CancelQueued removes the queued message at index, or the one named by a
// non-empty expectedID, through AcceptClientMutationCancelQueued. On success it
// returns the removed text and image count.
func (s *Session) CancelQueued(_ context.Context, index int, expectedID string) (string, int, error) {
	response, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
		Ref:              s.ID(),
		Index:            index,
		ClientMutationID: "legacy_" + delivery.NewQueueEntryID(),
		ExpectedEntryID:  expectedID,
	})
	if err != nil {
		return "", 0, err
	}
	return response.RemovedText, response.RemovedImages, nil
}

// QueuePreview returns a copy of the queued messages in FIFO order with
// each entry collapsed to its first line and trimmed of trailing CR. The
// output is the user-facing preview shape consumed by both UIs via the
// appwire QueueState (kata r80p); callers that need the raw text should
// reach into the queue mutators directly. Image-only queue entries surface
// as a synthetic "[image]" placeholder so the preview row still renders a
// non-empty line.
func (s *Session) QueuePreview() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inbox.QueueChangedData().Preview
}

// QueueIDs returns the stable per-entry ids of the queued messages in FIFO
// order, aligned with QueuePreview. Callers promoting a queued message by
// index should read the id from the same snapshot and pass it back as the
// expected identity so a shifted queue is rejected instead of promoting the
// wrong entry (review F1, issue #22).
func (s *Session) QueueIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inbox.QueueChangedData().IDs
}

// QueueTexts returns the full untruncated text of the queued messages in
// FIFO order, aligned with QueuePreview and QueueIDs. It backs the edit
// affordance (issue #23): the client restores the full text into the
// composer before asking the daemon to remove the entry, so the text is
// never lost when the removal loses a race against consumption.
func (s *Session) QueueTexts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inbox.QueueChangedData().Texts
}

// WithQueuedInputDrainOnInterrupt marks ctx as a per-turn interrupt context
// whose queued input may continue under rootCtx after ctx is canceled.
func WithQueuedInputDrainOnInterrupt(ctx context.Context, rootCtx context.Context) context.Context {
	return WithQueuedInputDrainOnInterruptHandler(ctx, rootCtx, nil)
}

// DroppedModelFallbacksFromLastSwitch returns the cfg.ModelFallbacks entries
// dropped by the most recent SetModel call's post-switch revalidation (nil if
// none were dropped, or no switch has occurred yet). A later marker (Task 5)
// surfaces this as a warning line; this method only exposes the names.
func (s *Session) DroppedModelFallbacksFromLastSwitch() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastDroppedModelFallbacks
}

// RestoreSessionFromMeta creates a Session from a SessionMeta, recovering
// history exclusively from the transcript JSONL. If no transcript exists,
// the session starts with empty history (no snapshot fallback).
func RestoreSessionFromMeta(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, stateDir string) (*Session, error) {
	return RestoreSessionFromMetaWithConfig(client, profile, env, meta, RestoreSessionConfig{StateDir: stateDir, testOnly: sharingHostProbe(testConfig{})})
}

func clientMutationInput(text string, images []ImageAttachment, skillNames []string, commandNames ...[]string) []appwire.InputItem {
	return clientMutationInputWithMentions(text, images, skillNames, nil, commandNames...)
}

// SteeringEntry is a read-only snapshot of one entry on the in-memory
// steering queue. Text, Images and the selection names are copies.
type SteeringEntry struct {
	Text         string            // the steering message text
	Images       []ImageAttachment // any images attached to the steering message
	SkillNames   []string          // canonical skill identities selected with the steering
	CommandNames []string          // canonical command identities selected with the steering
}

// SteeringQueueSnapshot returns a copy of the session's current steering
// queue.
func (s *Session) SteeringQueueSnapshot() []SteeringEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := s.inbox.SteeringSnapshot()
	if len(entries) == 0 {
		return nil
	}
	out := make([]SteeringEntry, len(entries))
	for i, entry := range entries {
		copyImages := append([]ImageAttachment(nil), entry.Images...)
		out[i] = SteeringEntry{Text: entry.Text, Images: copyImages, SkillNames: append([]string(nil), entry.SkillNames...), CommandNames: append([]string(nil), entry.CommandNames...)}
	}
	return out
}

func markProcessing(sess *Session) {
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()
}

func setTestClientMutationActiveTurn(t *testing.T, sess *Session, turnID string) {
	t.Helper()
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.ActiveTurnID = turnID
		return nil
	}); err != nil {
		t.Fatalf("set active turn: %v", err)
	}
}

func assertClientMutationConflict(t *testing.T, err error) appwire.WireError {
	t.Helper()
	return requireWireCode(t, err, appwire.CodeConflict)
}

func requireWireCode(t *testing.T, err error, code int) appwire.WireError {
	t.Helper()
	wireErr, ok := errors.AsType[appwire.WireError](err)
	if !ok || wireErr.Code != code {
		t.Fatalf("err = %T (%v), want WireError code %d", err, err, code)
	}
	return wireErr
}

// armTestInterruptFence puts the session in the state a Stop leaves behind
// between acceptance and cancellation. It is the queue's surviving rejection
// now that control mutations name no turn, and it is reachable: the user
// presses Stop and sends the next message before the cancel lands.
func armTestInterruptFence(t *testing.T, sess *Session, clientMutationID string) {
	t.Helper()
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: clientMutationID}
		return nil
	}); err != nil {
		t.Fatalf("arm interrupt fence: %v", err)
	}
}

// disarmTestInterruptFence clears the fence armed by armTestInterruptFence, so a
// replay assertion can tell a stored rejection from a live one: with the fence
// still armed the precondition would refuse the retry too, and the test would
// pass whether the record replayed or was re-evaluated.
func disarmTestInterruptFence(t *testing.T, sess *Session) {
	t.Helper()
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = nil
		return nil
	}); err != nil {
		t.Fatalf("disarm interrupt fence: %v", err)
	}
}

func projectedClientMutation(sess *Session, clientMutationID string) (appwire.PendingMutation, bool) {
	_, pending := sess.ClientMutationProjection()
	for _, mutation := range pending {
		if mutation.ClientMutationID == clientMutationID {
			return mutation, true
		}
	}
	return appwire.PendingMutation{}, false
}

// fileInputMutation builds the input of one text+file mutation.
func fileInputMutation(text, name string, data []byte, marker string) []appwire.InputItem {
	return []appwire.InputItem{
		{Type: "text", Text: text},
		{Type: "file", Name: name, MediaType: "text/csv", Data: data, Metadata: map[string]string{"marker": marker}},
	}
}

// projectedPendingFiles returns the pending projection's {type:"file"} items
// for one mutation, keyed by name, failing when an expected name is absent.
func projectedPendingFiles(t *testing.T, s *Session, clientMutationID string, want ...string) map[string]appwire.InputItem {
	t.Helper()
	mutation, ok := projectedClientMutation(s, clientMutationID)
	if !ok {
		t.Fatalf("no pending projection for %q", clientMutationID)
	}
	files := make(map[string]appwire.InputItem)
	for _, item := range mutation.Input {
		if item.Type == "file" {
			files[item.Name] = item
		}
	}
	for _, name := range want {
		if _, ok := files[name]; !ok {
			t.Fatalf("pending input carries no %s item: %+v", name, files)
		}
	}
	return files
}

func assertUserInputEventIdentity(t *testing.T, sess *Session, mutationID, stableTurnID string) {
	t.Helper()
	for {
		select {
		case event := <-sess.Events():
			if event.Kind != events.EventUserInput {
				continue
			}
			data, ok := event.Data.(events.UserInputData)
			if !ok {
				t.Fatalf("user input event data = %T", event.Data)
			}
			if data.ClientMutationID != mutationID || data.StableTurnID != stableTurnID {
				t.Fatalf("user input event identity = (%q,%q)", data.ClientMutationID, data.StableTurnID)
			}
			return
		default:
			t.Fatal("user input event was not emitted")
		}
	}
}

// skillSelectionFixtureBody returns a sentinel body too large to confuse with
// any prompt prose, so envelope assertions prove delivery of the complete
// fixture bytes and never match incidental text.
func skillSelectionFixtureBody(marker string) string {
	return strings.Repeat(marker+"\n", 64)
}

func newServedMutationSession(t *testing.T) *Session {
	t.Helper()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	return s
}

// newSkillSelectionDiskSession is newQueuePersistTestSession with a scripted
// adapter, for tests that restart the session from the real on-disk state.
func newSkillSelectionDiskSession(t *testing.T, dir string, adapter llm.ProviderAdapter) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(adapter)
	sess, err := NewSession(c, newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// restoreSkillSelectionDiskSession reconstructs the session the way a real
// daemon resume does, keeping the same adapter so captured requests survive.
func restoreSkillSelectionDiskSession(t *testing.T, dir, id string, adapter llm.ProviderAdapter) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := llm.NewClient()
	c.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(c, newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return restored
}

// findClientMutationTurn copies the first history turn carrying the mutation
// identity and kind, or nil.
func findClientMutationTurn(s *Session, mutationID string, kind schema.TurnKind) *schema.Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.history {
		if s.history[i].ClientMutationID == mutationID && s.history[i].Kind == kind {
			found := s.history[i]
			return &found
		}
	}
	return nil
}

func countClientMutationTranscriptTurns(t *testing.T, sess *Session, clientMutationID string) int {
	t.Helper()
	var count int
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, turn := range sess.history {
		if turn.ClientMutationID == clientMutationID {
			count++
		}
	}
	return count
}

func testClientMutationRequest(t *testing.T, method, id string, payload any) mutationstore.Request {
	t.Helper()
	request, err := mutationstore.NewRequest(method, id, payload)
	if err != nil {
		t.Fatalf("new mutation request: %v", err)
	}
	return request
}

const headlessSessionID = "02wMz5TxvEMoJEDTDGOTil"

func newHeadlessStoreForTest(t *testing.T, cfg HeadlessClientMutationConfig) (*HeadlessClientMutationStore, string) {
	t.Helper()
	stateDir := t.TempDir()
	store, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, cfg)
	if err != nil {
		t.Fatalf("NewHeadlessClientMutationStore: %v", err)
	}
	return store, stateDir
}

func reopenHeadlessStore(t *testing.T, stateDir string) *HeadlessClientMutationStore {
	t.Helper()
	store, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatalf("reopen headless store: %v", err)
	}
	return store
}

func loadHeadlessSnapshot(t *testing.T, stateDir string) mutationstore.Snapshot {
	t.Helper()
	snapshot, err := mutationstore.Load(afero.NewOsFs(), stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load client mutation snapshot: %v", err)
	}
	return snapshot
}

func headlessTextInput(text string) []appwire.InputItem {
	return []appwire.InputItem{{Type: "text", Text: text}}
}

func acceptHeadlessStart(t *testing.T, store *HeadlessClientMutationStore, id, text string, requireIdle bool) appwire.TurnStartResponse {
	t.Helper()
	response, err := store.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   id,
		ExpectedInstanceID: headlessSessionID,
		RequireIdle:        requireIdle,
		Input:              headlessTextInput(text),
	}, schema.SessionActor{Kind: "human"}, false)
	if err != nil {
		t.Fatalf("AcceptTurnStart(%s): %v", id, err)
	}
	return response
}

// runAcceptedInput runs every accepted start and queued message, as the serve
// loop does after a wake, and returns the refusal that stopped it, if any.
func runAcceptedInput(s *Session) error {
	for {
		_, ran, err := s.ProcessClientMutationStart(context.Background(), nil)
		if !ran && err == nil {
			_, ran, err = s.ProcessPendingUserInput(context.Background(), nil)
		}
		if err != nil || !ran {
			return err
		}
	}
}

func acceptStart(t *testing.T, s *Session, id string) {
	t.Helper()
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: id, ExpectedInstanceID: s.ID(),
		Input: []appwire.InputItem{{Type: "text", Text: id}},
	}); err != nil {
		t.Fatal(err)
	}
}

// Callers control Close: crash recovery can restore while the original
// session still holds an unincorporated queue entry.
func newQueueSession(t *testing.T, dir string, cfg SessionConfig) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func enqueueTexts(t *testing.T, sess *Session, messages ...string) {
	t.Helper()
	for _, msg := range messages {
		if err := sess.Enqueue(context.Background(), msg); err != nil {
			t.Fatalf("Enqueue %s: %v", msg, err)
		}
	}
}

func newQueuePersistTestSession(t *testing.T, dir string) *Session {
	t.Helper()
	return newQueueSession(t, dir, SessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
}

// restoreQueuePersistTestSession reconstructs the session with id from dir the
// way a real daemon resume does: load the persisted SessionMeta, then call
// RestoreSessionFromMetaWithConfig (agent/session_restore.go), the exact function
// `evener serve --resume` uses.
func restoreQueuePersistTestSession(t *testing.T, dir, id string) *Session {
	t.Helper()
	return restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
}

// restoreQueuePersistTestSessionWith is restoreQueuePersistTestSession with
// restoreCfg; it supplies StateDir.
func restoreQueuePersistTestSessionWith(t *testing.T, dir, id string, restoreCfg RestoreSessionConfig) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	restoreCfg.StateDir = dir
	restoreCfg.testOnly = sharingHostProbe(restoreCfg.testOnly)
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, restoreCfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return restored
}

func queueWatchProvenance() *provenance.Causal {
	return &provenance.Causal{WatchKeys: []provenance.WatchKey{{WatchID: "queue-watch", WatchGeneration: "1"}}}
}

// claimSteeringCarrierTurn is the tests' shorthand for claimSteeringCarrierInput
// when only the reserved turn id the claim published matters.
func (s *Session) claimSteeringCarrierTurn() (turnID string, ok bool) {
	carrier, _ := s.claimSteeringCarrierInput()
	return carrier.StableTurnID, carrier.SteeringCarrier
}

const parkedSteerText = "actually do it this way"

// steerThenStop leaves s as a person leaves it who steers a running turn and
// stops it before the turn takes the steer: at rest, with "steer-parked" held.
// Messages in queued wait in the queue since before the Stop.
func steerThenStop(t *testing.T, s *Session, queued ...string) {
	t.Helper()
	runningStartTurn(t, s, "running-turn", "do the thing")
	for _, id := range queued {
		queueOneMutation(t, s, id, "text of "+id)
	}
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-parked",
		Input:            []appwire.InputItem{{Type: "text", Text: parkedSteerText}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !s.clientMutations.Committed().SteeringHeld {
		t.Fatal("precondition: the Stop did not hold the steer")
	}
}

func requireSteerParked(t *testing.T, s *Session) {
	t.Helper()
	if owner, delivered := steeringTurnOwner(s, "steer-parked"); delivered {
		t.Fatalf("turn %q took the parked steer", owner)
	}
	if !s.clientMutations.Committed().SteeringHeld {
		t.Fatal("the Stop's hold is gone although the person has not written again")
	}
	_, pending := s.ClientMutationProjection()
	shown := 0
	for _, p := range pending {
		if p.ClientMutationID == "steer-parked" && p.ExecutionState == "accepted" {
			shown++
		}
	}
	if shown != 1 {
		t.Fatalf("clients are shown the parked steer %d times, want once: %+v", shown, pending)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := 0
	for _, msg := range s.inbox.SteeringSnapshot() {
		if msg.ClientMutationID == "steer-parked" {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("the parked steer is queued %d times, want once", queued)
	}
}

// deliveredSteers lists the client steers the history holds, in order.
func deliveredSteers(s *Session) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && turn.ClientMutationID != "" {
			ids = append(ids, turn.ClientMutationID)
		}
	}
	return ids
}
