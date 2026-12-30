package agent

// Test-only entry points over the client-mutation handlers. Production input
// arrives through the AcceptClientMutation* methods; these wrappers mint a
// client mutation id and drive the same handlers so tests can queue, steer,
// promote and cancel without building wire params by hand.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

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
		ClientMutationID: "legacy_" + newQueueEntryID(),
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
		ClientMutationID: "legacy_" + newQueueEntryID(),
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
		ClientMutationID:      "legacy_" + newQueueEntryID(),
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
		ClientMutationID: "legacy_" + newQueueEntryID(),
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
		ClientMutationID: "legacy_" + newQueueEntryID(),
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
	wireErr, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("error = %v, want appwire conflict", err)
	}
	if wireErr.Code != appwire.CodeConflict {
		t.Fatalf("error code = %d, want %d", wireErr.Code, appwire.CodeConflict)
	}
	return wireErr
}
