package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

type queuedInputDrainContextKey struct{}
type queuedClientMutationContextKey struct{}

type queuedClientMutationIdentity struct {
	VoicePresentation *appwire.VoicePresentationContext
	ClientMutationID  string
	StableTurnID      string
	QueueEntryID      string
	// Files are the attachments this input materialized. Every consumer that
	// builds the recorded user or steering turn copies them onto it.
	Files []schema.AttachedFile
	// SteeringCarrier marks the synthetic entry claimSteeringCarrierInput
	// builds for pending user steering: ClientMutationID is the steer's,
	// StableTurnID the id it reserved, and there is no content of its own.
	SteeringCarrier bool
}

func withQueuedClientMutation(ctx context.Context, queued queuedInput) context.Context {
	return context.WithValue(ctx, queuedClientMutationContextKey{}, queuedClientMutationIdentityOf(queued))
}

// claimedInputContext is the context a claimed input runs under: its durable
// identity, plus its skill and command selection prepared at actual
// consumption as one atomic group tied to that identity, all-or-nothing before
// any dependent work dispatches.
func (s *Session) claimedInputContext(ctx context.Context, claimed queuedInput) context.Context {
	return s.contextWithSelectedSkills(withQueuedClientMutation(ctx, claimed), claimed)
}

// announceClaimedInput publishes a committed claim under the transcript's
// write door. A poisoning append records the poison while holding that door,
// so the announce is ordered against every poisoning: either the poison is
// already visible and nothing is announced, or it lands after the announce and
// the turn meets the ordinary mid-run refusal. On refusal the claim goes back
// through giveBack, whose own failure rides along with the refusal.
func (s *Session) announceClaimedInput(announce func(), giveBack func() error) error {
	refusal := s.attachedTranscript().WhileHealthy(announce)
	if refusal == nil {
		return nil
	}
	if giveBackErr := giveBack(); giveBackErr != nil {
		return errors.Join(errWhileHealthyRefuses(refusal), fmt.Errorf("return claimed input: %w", giveBackErr))
	}
	return errWhileHealthyRefuses(refusal)
}

// queuedClientMutationIdentityOf is withQueuedClientMutation's identity for a
// queued input, for a caller that holds the input rather than the context.
func queuedClientMutationIdentityOf(queued queuedInput) queuedClientMutationIdentity {
	return queuedClientMutationIdentity{
		VoicePresentation: appwire.CloneVoicePresentation(queued.VoicePresentation),
		ClientMutationID:  queued.ClientMutationID,
		StableTurnID:      queued.StableTurnID,
		QueueEntryID:      queued.ID,
		Files:             cloneAttachedFiles(queued.Files),
		SteeringCarrier:   queued.SteeringCarrier,
	}
}

func queuedClientMutationFromContext(ctx context.Context) queuedClientMutationIdentity {
	identity, _ := ctx.Value(queuedClientMutationContextKey{}).(queuedClientMutationIdentity)
	return identity
}

type queuedInputDrainConfig struct {
	rootCtx context.Context
	nextCtx func(context.Context) (context.Context, context.CancelFunc)
}

// WithQueuedInputDrainOnInterruptHandler marks ctx like
// WithQueuedInputDrainOnInterrupt and lets callers install a fresh cancelable
// context when queued input is drained after an interrupt.
//
// A nil nextCtx, or one that returns a nil context, means the drained turn runs
// under rootCtx — the same as installing no handler at all. It does NOT mean
// "do not drain": the recovery classifies the interrupt before it claims the
// queue head, so by the time this factory is consulted the entry is already
// claimed and refusing would strand it. A host that needs its own cancelation
// registered for the drained turn must return a context here; under rootCtx no
// per-turn cancel is registered, so an out-of-band interrupt will not reach it.
func WithQueuedInputDrainOnInterruptHandler(ctx context.Context, rootCtx context.Context, nextCtx func(context.Context) (context.Context, context.CancelFunc)) context.Context {
	if rootCtx == nil {
		rootCtx = context.Background()
	}
	return context.WithValue(ctx, queuedInputDrainContextKey{}, queuedInputDrainConfig{
		rootCtx: rootCtx,
		nextCtx: nextCtx,
	})
}

// steeringMessage is one entry on the steering queue. Text carries the
// system-reminder body; Images optionally carries attachments that flow
// alongside the text as additional ContentImage parts when the steering
// turn is appended to history (kata t5j6). Provenance carries the causal
// watch origin (nil for human/system-authored steering) so consuming the
// message folds its watch keys into the turn's active provenance.
type steeringMessage struct {
	VoicePresentation *appwire.VoicePresentationContext `json:"voice_presentation,omitempty"`
	Actor             schema.SessionActor               `json:"actor,omitzero"`
	Text              string                            `json:"text,omitempty"`
	Images            []ImageAttachment                 `json:"images,omitempty"`
	// Files are the steering input's materialized attachments, carried so a
	// steering turn records them beside its text.
	Files []schema.AttachedFile `json:"files,omitempty"`
	// SkillNames carries the canonical skill identities a durable client
	// steering input selected. Identities only, never bodies: the complete
	// instructions load from the recorded sources at consumption.
	SkillNames       []string           `json:"skill_names,omitempty"`
	CommandNames     []string           `json:"command_names,omitempty"`
	Provenance       *provenance.Causal `json:"provenance,omitempty"`
	ClientMutationID string             `json:"client_mutation_id,omitempty"`
	StableTurnID     string             `json:"stable_turn_id,omitempty"`
	// Source marks who sent the steering: events.SteeringSourceUser for
	// human-sent steering (the UI steer action, or queued user input
	// drained as steering), empty for daemon/system nudges. Surfaced on the
	// SteeringInjectedData event and persisted on the transcript turn so
	// UIs render user steering as a user message (issue #24).
	Source string `json:"source,omitempty"`
	// Kind names what the daemon injected (events.SteeringKind*), empty when
	// the caller did not say. Surfaced on SteeringInjectedData and persisted on
	// the turn so reload labels a steer the way the live path did.
	Kind string `json:"kind,omitempty"`
	// TaskCompletion carries typed dependency state for tasks-done steering so
	// consumers do not need to parse the system-reminder prose.
	TaskCompletion *events.TaskCompletionSteeringData `json:"task_completion,omitempty"`
	// SchemaDisclosureKeys identifies the complete deferred-tool schema items
	// this daemon steering carries. It rides the queue snapshot so a restart
	// does not enqueue the same definition twice, and moves onto the steering
	// turn when the entry reaches model history.
	SchemaDisclosureKeys []string          `json:"schema_disclosure_keys,omitempty"`
	turnOwner            *struct{ _ byte } `json:"-"`
}

func (s *Session) removeAllTurnOwnedSteering() {
	s.mu.Lock()
	if len(s.visionTurnOwners) == 0 {
		s.mu.Unlock()
		return
	}
	owners := make(map[*struct{ _ byte }]struct{}, len(s.visionTurnOwners))
	for _, owner := range s.visionTurnOwners {
		owners[owner] = struct{}{}
	}
	filtered := s.steeringQueue[:0]
	for _, entry := range s.steeringQueue {
		if _, ok := owners[entry.turnOwner]; !ok {
			filtered = append(filtered, entry)
		}
	}
	s.steeringQueue = filtered
	s.visionTurnOwners = nil
	s.mu.Unlock()
	s.persistQueuesSnapshot()
}

func (s *Session) finishTurnOwnedSteering() {
	s.mu.Lock()
	s.visionTurnOwners = nil
	s.mu.Unlock()
}

func (s *Session) trySteerTurnOwnedMessage(entry steeringMessage, owner *struct{ _ byte }) bool {
	release, admissionErr := s.beginRetirementMutation("input")
	if admissionErr != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("input admission failed: %v", admissionErr)})
		return false
	}
	defer release()
	entry.turnOwner = owner
	s.mu.Lock()
	if s.closingOrClosedLocked() || !inputHasContent(entry.Text, entry.Images, entry.Files, entry.SkillNames, entry.CommandNames) {
		s.mu.Unlock()
		return false
	}
	s.steeringQueue = append(s.steeringQueue, entry)
	s.visionTurnOwners = append(s.visionTurnOwners, owner)
	s.mu.Unlock()
	s.persistQueuesSnapshot()
	return true
}

func steeringInjectedDataFromMessage(msg steeringMessage) events.SteeringInjectedData {
	return events.SteeringInjectedData{
		Text:             msg.Text,
		Images:           userInputImagesFromAttachments(msg.Images),
		Files:            userInputFilesFromAttachments(msg.Files),
		ClientMutationID: msg.ClientMutationID,
		StableTurnID:     msg.StableTurnID,
		Source:           msg.Source,
		Kind:             msg.Kind,
		TaskCompletion:   cloneTaskCompletionSteeringData(msg.TaskCompletion),
	}
}

func cloneTaskCompletionSteeringData(data *events.TaskCompletionSteeringData) *events.TaskCompletionSteeringData {
	if data == nil {
		return nil
	}
	return &events.TaskCompletionSteeringData{
		CompletionState:     data.CompletionState,
		BlockingDelegateIDs: append([]string{}, data.BlockingDelegateIDs...),
	}
}

// Steer queues a text-only message to inject after the current tool round
// completes.
func (s *Session) Steer(msg string) error {
	_, err := s.trySteerWithImagesAndProvenance(msg, nil, nil, "")
	return err
}

// steerKind queues a text-only steering message naming what it is
// (events.SteeringKind*). Prefer it over Steer at every daemon injection site:
// the kind is what a reader's label is built from, and only the site knows it.
func (s *Session) steerKind(msg, kind string) error {
	return s.steerKindWithSchemaKeys(msg, kind, nil)
}

// steerKindWithSchemaKeys queues daemon steering that carries complete
// deferred-tool schema items. The keys ride the queue entry until delivery
// puts them on the steering turn; an entry that is never accepted, or is
// abandoned before delivery, contributes no keys.
func (s *Session) steerKindWithSchemaKeys(msg, kind string, keys []string) error {
	_, err := s.trySteerMessage(steeringMessage{Text: msg, Kind: kind, SchemaDisclosureKeys: slices.Clone(keys)})
	return err
}

// steerTaskCompletion queues tasks-done steering with its blocking delegate
// dependencies available as typed data as well as rendered model context.
func (s *Session) steerTaskCompletion(msg string, blockingDelegateIDs []string) error {
	completion := taskCompletionSteeringData(blockingDelegateIDs)
	_, err := s.trySteerMessage(steeringMessage{
		Text:           msg,
		Kind:           events.SteeringKindTasksDone,
		TaskCompletion: &completion,
	})
	return err
}

// routeSystemNotification delivers a daemon-authored system notification to
// another session in the live session tree. Most callback receivers are the
// session that installed the watch, so routing moves upward toward an
// ancestor; a source:"parent" (or other descendant-receiver) watch installs on
// an ANCESTOR's job manager with a descendant recorded as receiver instead
// (40ea153b9), so routing also checks the live subtree before giving up.
func (s *Session) routeSystemNotification(receiverSessionID, message string) bool {
	if s == nil || strings.TrimSpace(receiverSessionID) == "" {
		return false
	}
	if s.id == receiverSessionID {
		return s.enqueueSystemNotification(message)
	}
	for _, descendant := range s.liveDescendantSessions() {
		if descendant.id == receiverSessionID {
			return descendant.enqueueSystemNotification(message)
		}
	}
	if parent := s.cfg.spawn.parentSystemNotification; parent != nil {
		return parent(receiverSessionID, message)
	}
	return false
}

func (s *Session) enqueueSystemNotification(message string) bool {
	return s.trySteerWithProvenanceAndNotify(message, nil, events.SteeringKindNotification)
}

// routeStableWatchAttention mirrors routeSystemNotification for a notice that
// must reach a STABLE delegate receiver as durable typed watch attention. It
// reports false when the receiver is not a live stable delegate, so the caller
// keeps the steering fallback that a plain session's wake can carry.
//
// A stable delegate's watch notice cannot ride its steering queue: only a leased
// generation presents a watch notice, and an unleased turn that carried one
// would misreport it and leave the durable row pending. Appending under a
// watch-row identity gives the unleased projection something to withhold and the
// arm gives the generation its wake.
//
// The content is the frame WITHOUT its delivery_id lines, exactly as the send
// rail delivers a stable frame, because the notice carries no delivery of its
// own.
func (s *Session) routeStableWatchAttention(receiverSessionID, attentionID, content string) bool {
	if s == nil || strings.TrimSpace(receiverSessionID) == "" || attentionID == "" {
		return false
	}
	receiver := s.stableDelegateReceiver(receiverSessionID)
	if receiver == nil {
		return false
	}
	if _, err := receiver.appendDelegateNotificationDurably(attentionID, stableWatchNotificationContent(content)); err != nil {
		receiver.emit(warningDataFromError("record restart watch cancellation attention", err))
		return false
	}
	if err := receiver.armDelegateAttention(attentionID); err != nil {
		receiver.emit(warningDataFromError("arm restart watch cancellation attention", err))
		// The row is durable and the arm's own retry owns it, so the notice is
		// delivered; reporting false here would also steer, presenting it twice.
	}
	return true
}

// stableDelegateReceiver resolves receiverSessionID to a live STABLE delegate
// session, or nil. The controller's watch sources are the authority for "live
// delegate runtime", not this session's own subtree: a watch on a descendant's
// shell job is held in the DESCENDANT's job manager and names the ancestor as
// its receiver, so an ancestor is a receiver this session may have to resolve
// from below.
func (s *Session) stableDelegateReceiver(receiverSessionID string) *Session {
	if s == nil || receiverSessionID == "" || s.delegateController == nil {
		return nil
	}
	for _, receiver := range s.delegateController.watchSourceSessions() {
		if receiver.id == receiverSessionID && stableDelegateChild(receiver) {
			return receiver
		}
	}
	return nil
}

// steerWithProvenance queues a text-only steering message carrying the causal
// watch provenance that produced it (nil for human/system-authored steering).
// kind names what was injected (events.SteeringKind*), "" when the caller did
// not say.
func (s *Session) steerWithProvenance(msg string, p *provenance.Causal, kind string) error {
	_, err := s.trySteerWithProvenance(msg, p, kind)
	return err
}

func (s *Session) trySteerWithProvenance(msg string, p *provenance.Causal, kind string) (bool, error) {
	return s.trySteerWithImagesAndProvenance(msg, nil, p, kind)
}

func (s *Session) trySteerWithProvenanceAndNotify(msg string, p *provenance.Causal, kind string) bool {
	ok, err := s.trySteerWithProvenance(msg, p, kind)
	if err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering admission failed: %v", err)})
		return false
	}
	if !ok {
		return false
	}
	s.notify()
	return true
}

func (s *Session) trySteerWithImagesAndProvenance(msg string, images []ImageAttachment, p *provenance.Causal, kind string) (bool, error) {
	return s.trySteerEnqueue(msg, images, p, "", kind)
}

// trySteerEnqueue is the steering-queue append primitive. source carries the
// steering provenance marker stored on the entry (events.SteeringSourceUser
// for human-sent steering, "" for daemon/system steering). kind names what the
// daemon injected (events.SteeringKind*), "" when the caller did not say.
func (s *Session) trySteerEnqueue(msg string, images []ImageAttachment, p *provenance.Causal, source string, kind string) (bool, error) {
	entry := steeringMessage{Text: msg, Provenance: provenance.Clone(p), Source: source, Kind: kind}
	if len(images) > 0 {
		entry.Images = append([]ImageAttachment(nil), images...)
	}
	return s.trySteerMessage(entry)
}

func (s *Session) trySteerMessage(entry steeringMessage) (bool, error) {
	return s.trySteerMessageUnlessSuperseded(entry, ungatedFoldRevision)
}

// steerKindForFold is steerKind for a fold flush's last-write-wins steering
// (the task-list and transcript reminders): the steering is refused, at the
// moment it would be enqueued, once a newer fold has published.
func (s *Session) steerKindForFold(msg, kind string, publishedRevision int) error {
	_, err := s.trySteerMessageUnlessSuperseded(steeringMessage{Text: msg, Kind: kind}, publishedRevision)
	return err
}

// trySteerMessageUnlessSuperseded enqueues entry unless publishedRevision
// (a fold's publication revision, or ungatedFoldRevision for steering that
// is not tied to a fold) is older than the newest published fold. The
// publication-order check runs under the SAME s.mu hold that appends to the
// queue, so a newer publication cannot slip in between the check and the
// enqueue: a stale fold's steering is refused rather than landing after
// the newer fold's own.
func (s *Session) trySteerMessageUnlessSuperseded(entry steeringMessage, publishedRevision int) (bool, error) {
	release, err := s.beginRetirementMutation("input")
	if err != nil {
		return false, err
	}
	defer release()
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return false, nil
	}
	if !inputHasContent(entry.Text, entry.Images, entry.Files, entry.SkillNames, entry.CommandNames) {
		s.mu.Unlock()
		return false, nil
	}
	if publishedRevision != ungatedFoldRevision && publishedRevision < s.newestPublishedFoldRevision {
		s.mu.Unlock()
		return false, nil
	}
	s.steeringQueue = append(s.steeringQueue, entry)
	s.mu.Unlock()
	// Client-authored steering is persisted by the mutation store. The legacy
	// snapshot has one remaining authority: daemon-authored steering.
	if entry.Source != events.SteeringSourceUser {
		s.persistQueuesSnapshot()
	}
	if s.cfg.ToolsOnly {
		s.notify()
	}
	return true, nil
}

// wrapHookContext frames hook-provided model context as a system reminder so the
// model treats it as context, not as user speech (matches Claude's "wrapped in a
// system reminder" delivery of additionalContext).
func wrapHookContext(text string) string {
	return "<SYSTEM-REMINDER>" + text + "</SYSTEM-REMINDER>"
}

// deliverHookContext enqueues hook model-context as a steering turn (survives to
// the next model turn for Stop/SubagentStop).
func (s *Session) deliverHookContext(text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return s.steerKind(wrapHookContext(text), events.SteeringKindHookContext)
}

// deliverHookUserMessage surfaces a hook's user-visible message via the
// diagnostic-warning channel (CLI/TUI/hub), WITHOUT firing the Notification hook
// (plain emit would re-enter it and recurse).
func (s *Session) deliverHookUserMessage(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	s.emitDiagnosticWarning(events.WarningData{Source: string(diagnostic.SourceHook), Message: text})
}

// deliverHookUserMessageContext is deliverHookUserMessage on a caller's bound:
// a close drain's hook output must not outlive the drain. The warning is still
// never a Notification-hook trigger, on either path.
func (s *Session) deliverHookUserMessageContext(ctx context.Context, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	s.emitDiagnosticWarningContext(ctx, events.WarningData{Source: string(diagnostic.SourceHook), Message: text})
}

// hookStopText trims a hook's stop reason and supplies the event's fallback when
// it is empty, so every site that ends an action on continue:false reports it
// the same way. It does not deliver: the call sites need the text as well as the
// warning.
func (s *Session) hookStopText(reason, fallback string) string {
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		return trimmed
	}
	return fallback
}

// queuedInput is one entry on the per-session input queue. Text and Images
// are forwarded together when the entry is drained as a fresh user turn.
// Provenance carries the causal watch origin (nil for human-typed input) so a
// DrainAsSteer collapse can fold it into the steering message it injects.
// ID is a stable per-entry identifier minted at enqueue time; it rides the
// queue snapshot so a promote-by-index request can verify the entry it meant
// is still the entry at that index (review F1, issue #22).
type queuedInput struct {
	VoicePresentation *appwire.VoicePresentationContext `json:"voice_presentation,omitempty"`
	ID                string                            `json:"id"`
	ClientMutationID  string                            `json:"client_mutation_id,omitempty"`
	StableTurnID      string                            `json:"stable_turn_id,omitempty"`
	Text              string                            `json:"text,omitempty"`
	Images            []ImageAttachment                 `json:"images,omitempty"`
	// Files are this input's materialized attachments. Images ride the model
	// request inline; files are read back from their Path.
	Files []schema.AttachedFile `json:"files,omitempty"`
	// SkillNames carries the canonical skill identities this durable input
	// selected. Identities only, never bodies: the complete instructions load
	// from the recorded sources at actual consumption.
	SkillNames   []string               `json:"skill_names,omitempty"`
	CommandNames []string               `json:"command_names,omitempty"`
	Mentions     []appwire.InputMention `json:"mentions,omitempty"`
	Provenance   *provenance.Causal     `json:"provenance,omitempty"`
	// SteeringCarrier marks the entry claimSteeringCarrierInput synthesizes
	// to run pending user steering as a turn of its own: never queued, never
	// persisted, and carrying no content -- the steering it exists for is
	// drained at the turn's acceptance like any queued message's.
	SteeringCarrier bool `json:"-"`
}

// queueEntrySeq guarantees queue-entry id uniqueness by construction,
// mirroring escalationSeq: a process-monotonic counter plus a random suffix.
var queueEntrySeq atomic.Uint64

// newQueueEntryID mints a unique opaque handle for one queued input entry.
func newQueueEntryID() string {
	seq := queueEntrySeq.Add(1)
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("q_%d_%s", seq, hex.EncodeToString(b[:]))
}

// queueDepth returns the number of messages currently in the input queue.
func (s *Session) queueDepth() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inputQueue)
}

// pendingQueueDepth is queueDepth for the purpose of "is this session
// working": it reports zero for a queue parked by a Stop, because parked
// messages are not work in progress -- nothing will run them until the user
// asks.
//
// queueDepth itself still counts them. The messages ARE there and the queue
// strip must keep showing them; what changes is only whether their presence
// makes the session claim to be busy (kata wms7).
func (s *Session) pendingQueueDepth() int {
	if s.clientMutations != nil && s.clientMutations.queueHeld() {
		return 0
	}
	return s.queueDepth()
}

// firstQueueLine returns the first newline-terminated line of msg with a
// trailing CR trimmed. It does not bound the line length — clients are
// expected to apply their own visual truncation when rendering.
func firstQueueLine(msg string) string {
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		msg = msg[:idx]
	}
	return strings.TrimRight(msg, "\r")
}

// queuedEntryPreviewLine returns the preview-line representation of a
// queue entry. Text wins when present; otherwise we surface a synthetic
// "[image]" placeholder (count-prefixed when more than one) so consumers
// don't render an empty row for an image-only queued message.
func queuedEntryPreviewLine(entry queuedInput) string {
	if line := firstQueueLine(entry.Text); strings.TrimSpace(line) != "" {
		return line
	}
	if len(entry.Images) == 1 {
		return "[image]"
	}
	if len(entry.Images) > 1 {
		return fmt.Sprintf("[%d images]", len(entry.Images))
	}
	if len(entry.Files) == 1 {
		return "[file]"
	}
	if len(entry.Files) > 1 {
		return fmt.Sprintf("[%d files]", len(entry.Files))
	}
	if len(entry.SkillNames) == 1 {
		return "[skill]"
	}
	if len(entry.SkillNames) > 1 {
		return fmt.Sprintf("[%d skills]", len(entry.SkillNames))
	}
	if len(entry.CommandNames) == 1 {
		return "[command]"
	}
	if len(entry.CommandNames) > 1 {
		return fmt.Sprintf("[%d commands]", len(entry.CommandNames))
	}
	return ""
}

// popQueueHead removes and returns the next queued entry. Returns a zero
// value when the queue is empty.
//
// The claim refuses a poisoned transcript on the same store generation it
// claims on (popQueueHeadRefusingPoison); this form drops that refusal, which
// claims nothing and leaves the head queued. A caller that would announce the
// turn it claimed -- the wake and the drain loop -- reads the refusing form
// instead, so no call can announce a turn the transcript cannot record.
func (s *Session) popQueueHead() queuedInput {
	queued, _ := s.popQueueHeadRefusingPoison()
	return queued
}

// popQueueHeadRefusingPoison is the queue head's claim: it returns the entry it
// took, or the poisoned-transcript refusal that stopped it, or neither when the
// head is not claimable at all. The refusal is decided on the same clone the
// claim acts on, not on a snapshot the caller read a step earlier, so a Stop,
// a poisoning, or a queue change that lands between the caller's view of the
// work and this claim cannot make the refusal and the claim disagree: whenever
// this would claim, it also refuses a poisoned transcript, and a claimable
// state that never materializes is quiet rather than an error.
func (s *Session) popQueueHeadRefusingPoison() (queuedInput, error) {
	release, admissionErr := s.beginRetirementMutation("input")
	if admissionErr != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("input admission failed: %v", admissionErr)})
		return queuedInput{}, nil
	}
	defer release()
	if err := s.ensureClientMutationStore(); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("open client mutation store: %v", err)})
		return queuedInput{}, nil
	}
	// The writer is sampled under s.mu here, before the serializer takes
	// clientMutations.mu; the claim reads only the writer's own lock inside, so
	// the serializer never waits on s.mu.
	writer := s.attachedTranscript()
	if s.cfg.testOnly.queueHeadClaimSampled != nil {
		s.cfg.testOnly.queueHeadClaimSampled()
	}
	steering := s.sampleSteering()
	var queued queuedInput
	err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		if s.cfg.testOnly.queueHeadClaimInSerializer != nil {
			s.cfg.testOnly.queueHeadClaimInSerializer()
		}
		if !queueHeadClaimable(snapshot, steering) {
			return nil
		}
		// The transcript's refusal is part of the claim decision, read on the
		// generation this claim commits against. Returning it from the mutation
		// is what keeps the refusal from committing anything -- a nil return
		// would save the generation the claim then declined to change.
		if refusal := s.refuseOnUnhealthyTranscript(writer); refusal != nil {
			return refusal
		}
		entry, record, ok := claimQueueHeadInput(snapshot, queueHeadClaimOptions{reserveTurnID: true, setActiveTurnID: true})
		if !ok {
			return nil
		}
		queued = queuedInputFromClientMutation(entry)
		queued.ClientMutationID = entry.ClientMutationID
		queued.StableTurnID = record.StableTurnID
		return nil
	})
	// A refusal is the transcript's, not the store's: distinguish it from a
	// claim write that failed, which stands down with a warning instead.
	if transcriptRefusedClaim(err) {
		return queuedInput{}, err
	}
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("claim queued input failed: %v", err)})
		// Only a message the claim would have taken waits for the disk.
		if queued.ClientMutationID != "" {
			s.waitForDisk()
		}
		return queuedInput{}, nil
	}
	if queued.ClientMutationID != "" {
		s.reflectDurableInputQueue()
	}
	return queued, nil
}

// queueHeadClaimOptions selects the caller-owned policy around claiming the
// queue head: whether a missing stable turn ID is reserved and whether this
// claim installs the active turn slot.
type queueHeadClaimOptions struct {
	reserveTurnID   bool
	setActiveTurnID bool
}

// claimQueueHeadInput performs the shared queue-head transition: it marks the
// head's journal record and pending execution claimed, removes the head, and
// advances the queue revision and accepted-turn count. Callers own eligibility
// checks, transcript refusals, active-slot policy and steering attachment.
func claimQueueHeadInput(snapshot *clientMutationSnapshot, opts queueHeadClaimOptions) (clientMutationQueueEntry, clientMutationRecord, bool) {
	if len(snapshot.InputQueue) == 0 {
		return clientMutationQueueEntry{}, clientMutationRecord{}, false
	}
	entry := snapshot.InputQueue[0]
	record := snapshot.Journal[entry.ClientMutationID]
	if opts.reserveTurnID && record.StableTurnID == "" {
		reserveClientMutationTurnID(snapshot, &record)
	}
	record.ExecutionState = "claimed"
	record.ProjectionState = acceptedClientMutationProjection(record.Method)
	snapshot.Journal[entry.ClientMutationID] = record
	snapshot.PendingExecutions[entry.ClientMutationID] = appwire.PendingMutation{
		ClientMutationID: entry.ClientMutationID,
		Method:           record.Method,
		Input:            cloneClientMutationInput(entry.Input),
		ExecutionState:   "claimed",
		TurnID:           record.StableTurnID,
		QueueEntryIDs:    []string{entry.ID},
		ProjectionState:  record.ProjectionState,
	}
	snapshot.InputQueue = snapshot.InputQueue[1:]
	snapshot.QueueRevision++
	delete(snapshot.BudgetReservations, entry.ClientMutationID)
	snapshot.AcceptedTurns++
	if opts.setActiveTurnID {
		snapshot.ActiveTurnID = record.StableTurnID
	}
	return entry, record, true
}

// queueHeadClaimable reports whether the queue head is one popQueueHead may
// take. It is the whole of that decision, so every caller that needs to know
// whether this session has a queued message it could actually run asks the same
// question the pop asks -- a wake that answered it differently would act on work
// the pop would refuse.
//
// A Stop is accepted before it is finalized, and the runner is being cancelled
// for the whole of that window. Claiming the queue head there hands the message
// to a turn that is already dying, so it is refused -- the same rule
// AcceptClientMutationStart and claimClientMutationStart hold at the other two
// claim sites. QueueHeld is the same refusal held past the fence's finalize: a
// Stop parks the queue until the user asks for something to run, and this is the
// single gate both restart rails claim through -- the drain loop and
// ProcessPendingUserInput behind the wake (kata wms7).
//
// Accepted input runs in the order it was accepted, so a turn/start or a
// leftover steer accepted before the head also refuses it: the start path or a
// steering carrier runs first. So does a turn that waits to go on.
func queueHeadClaimable(snapshot *clientMutationSnapshot, steering steeringSample) bool {
	if len(snapshot.InputQueue) == 0 || snapshot.InterruptFence != nil || snapshot.QueueHeld || steering.turnWaits {
		return false
	}
	if _, _, unfinished := activeIncorporatedQueueMutation(snapshot); unfinished {
		// A queued message whose turn was cut short runs again first.
		return false
	}
	head := snapshot.InputQueue[0]
	turnID := snapshot.Journal[head.ClientMutationID].StableTurnID
	return !clientMutationQueueEntryReserved(snapshot, head.ID) &&
		(steering.noStartRunner || !startWaitsAheadOf(snapshot, turnID)) &&
		!steeringWaitsAheadOf(snapshot, steering, turnID)
}

// startWaitsAheadOf reports whether a turn/start waiting to be claimed goes
// before the queued message that reserved queuedTurnID. Every acceptance
// reserves the next turn id, so the ids hold the order of acceptance. A start
// the transcript already holds is a turn to finish and goes first, and so does
// any start when one of the two ids carries no place in that order: a legacy
// inherited turn, or a message queued by a daemon that reserved none.
func startWaitsAheadOf(snapshot *clientMutationSnapshot, queuedTurnID string) bool {
	queued, queuedOrdered := clientMutationStartSequence(queuedTurnID)
	for _, pending := range snapshot.PendingExecutions {
		if !isClaimableStartPending(pending) {
			continue
		}
		start, startOrdered := clientMutationStartSequence(pending.TurnID)
		if pending.ExecutionState == "incorporated" || !queuedOrdered || !startOrdered || start < queued {
			return true
		}
	}
	return false
}

// steeringWaitsAheadOf reports whether steering a person sent goes before the
// start or queued message that reserved turnID: no turn took it, it was
// accepted first, and a carrier can run it now. Everything else on the steering
// rail -- a note, another session's message, the daemon's own reminders --
// rides in whichever turn runs next. So does a steer a failed attempt parked:
// the messages behind it do not wait for the wake it needs. One the disk refused
// keeps its place, as a queued message does, since the session itself tries it
// again. An id that carries no place in the order of acceptance, from a daemon
// that reserved none, waits for no steer.
func steeringWaitsAheadOf(snapshot *clientMutationSnapshot, steering steeringSample, turnID string) bool {
	place, ordered := clientMutationStartSequence(turnID)
	if !ordered || steering.parked && !steering.waitsForDisk || !steeringCarrierRailOpen(snapshot) {
		return false
	}
	return slices.ContainsFunc(snapshot.SteeringOrder, func(id string) bool {
		pending := snapshot.PendingExecutions[id]
		steer, ordered := clientMutationStartSequence(pending.TurnID)
		_, inFlight := steering.inFlight[id]
		return ordered && steer < place && !inFlight && pending.ExecutionState == "accepted" && isSentSteering(pending.Method)
	})
}

// steeringWaitsAheadOfStart is steeringWaitsAheadOf for a waiting start. One
// the transcript already holds is a turn to finish and goes first.
func steeringWaitsAheadOfStart(snapshot *clientMutationSnapshot, steering steeringSample, start appwire.PendingMutation) bool {
	return start.ExecutionState != "incorporated" && steeringWaitsAheadOf(snapshot, steering, start.TurnID)
}

// isSentSteering reports whether a mutation puts words a person sent on the
// steering rail.
func isSentSteering(method string) bool {
	return method == clientMutationMethodSteer || method == clientMutationMethodDrain || method == clientMutationMethodPromote
}

func (s *Session) pushQueueHead(entry queuedInput) error {
	if !inputHasContent(entry.Text, entry.Images, entry.Files, entry.SkillNames, entry.CommandNames) {
		return nil
	}
	if entry.ClientMutationID != "" {
		err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
			pending, ok := snapshot.PendingExecutions[entry.ClientMutationID]
			if !ok || pending.ExecutionState != "claimed" {
				return nil
			}
			record := snapshot.Journal[entry.ClientMutationID]
			record.ExecutionState = "accepted"
			// This moves the mutation BACKWARD to queued state -- no
			// transcript item describes it, so it must report pending, not
			// reflected. Unlike claimClientMutationStart's start-claim branch,
			// no conditional gating is needed here: the guard above already
			// restricts this whole function body to ExecutionState=="claimed"
			// (never "incorporated"), so there is no already-correctly-
			// reflected case sharing this path that a blind swap could
			// downgrade.
			record.ProjectionState = acceptedClientMutationProjection(record.Method)
			snapshot.Journal[entry.ClientMutationID] = record
			delete(snapshot.PendingExecutions, entry.ClientMutationID)
			input := clientMutationInputWithMentions(entry.Text, entry.Images, entry.SkillNames, entry.Mentions, entry.CommandNames)
			input = append(input, clientMutationFileInputItems(record.Files)...)
			snapshot.InputQueue = append([]clientMutationQueueEntry{{
				// Promotion reads the queue entry's author, so a claim
				// returned to the queue must keep it (journal record is the
				// durable source, as in returnClaimedQueuedMutation).
				Actor:            record.Actor,
				ID:               entry.ID,
				ClientMutationID: entry.ClientMutationID,
				Input:            input,
				Files:            cloneAttachedFiles(record.Files),
			}}, snapshot.InputQueue...)
			snapshot.QueueRevision++
			if snapshot.AcceptedTurns > 0 {
				snapshot.AcceptedTurns--
			}
			snapshot.BudgetReservations[entry.ClientMutationID] = clientMutationBudgetReservation{TurnID: entry.StableTurnID, Slots: 1}
			return nil
		})
		if err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("return claimed input failed: %v", err)})
			return err
		}
		s.reflectDurableInputQueue()
		return nil
	}
	s.mu.Lock()
	s.inputQueue = append([]queuedInput{entry}, s.inputQueue...)
	data := s.queueChangedDataLocked()
	s.mu.Unlock()
	s.persistQueuesSnapshot()
	s.emit(data)
	return nil
}

// queueChangedDataLocked builds a QueueChangedData snapshot from the
// current inputQueue. The caller must hold s.mu.
func (s *Session) queueChangedDataLocked() events.QueueChangedData {
	data := events.QueueChangedData{Depth: len(s.inputQueue)}
	if len(s.inputQueue) > 0 {
		data.Preview = make([]string, len(s.inputQueue))
		data.IDs = make([]string, len(s.inputQueue))
		data.Texts = make([]string, len(s.inputQueue))
		data.SkillNames = make([][]string, len(s.inputQueue))
		data.CommandNames = make([][]string, len(s.inputQueue))
		data.Mentions = make([][]appwire.InputMention, len(s.inputQueue))
		data.ImageCounts = make([]int, len(s.inputQueue))
		data.FileCounts = make([]int, len(s.inputQueue))
		for i, entry := range s.inputQueue {
			data.Preview[i] = queuedEntryPreviewLine(entry)
			data.IDs[i] = entry.ID
			data.Texts[i] = entry.Text
			data.SkillNames[i] = slices.Clone(entry.SkillNames)
			data.CommandNames[i] = slices.Clone(entry.CommandNames)
			data.Mentions[i] = slices.Clone(entry.Mentions)
			data.ImageCounts[i] = len(entry.Images)
			data.FileCounts[i] = len(entry.Files)
		}
		data.FileCounts = nonZeroFileCounts(data.FileCounts)
	}
	return data
}

// nonZeroFileCounts preserves counts when any queued entry carries files and
// omits the slice (nil) when all counts are zero so fileless queues stay
// wire-compatible with older clients running strict queue validators.
func nonZeroFileCounts(counts []int) []int {
	if slices.ContainsFunc(counts, func(n int) bool { return n > 0 }) {
		return counts
	}
	return nil
}

// interruptDrainConfig reports whether an interrupted turn may consume the
// queue head, and hands back the drain handler to run it under.
//
// It is a pure function of THIS turn's context and error: it reads no queue
// state, and it commits nothing. That is what lets the interrupted-turn
// recovery settle the question before it claims. Claiming first and asking
// afterwards costs a durable commit to remove the head and a second to put it
// back, and between them the durable queue is observably missing an entry that
// is about to return -- which a turn/promoteQueuedAsSteer can sample and commit
// against (kata 9f5x).
func interruptDrainConfig(ctx context.Context, err error) (queuedInputDrainConfig, bool) {
	cfg, ok := ctx.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok || cfg.rootCtx == nil {
		return queuedInputDrainConfig{}, false
	}
	isAbort := isAbortError(err)
	// A bare context.Canceled is this turn's own cancellation and always drains.
	// An *AbortError wraps a cancellation that may have come from a sub-operation,
	// so it drains only when THIS turn's context was the one canceled. Post
	// honest-Unwrap an *AbortError satisfies errors.Is(_, context.Canceled), so
	// the abort case is discriminated explicitly to preserve that distinction.
	bareCanceled := errors.Is(err, context.Canceled) && !isAbort
	drainable := bareCanceled || (isAbort && errors.Is(ctx.Err(), context.Canceled))
	if !drainable || errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return queuedInputDrainConfig{}, false
	}
	if cfg.rootCtx.Err() != nil {
		return queuedInputDrainConfig{}, false
	}
	return cfg, true
}

// nextTurnContext returns the context the drained queue head runs under. It
// carries the side effect of announcing the new turn to the host (cmd/evener's
// handler publishes processing state and registers the turn's cancel), so it
// runs only once the head is really claimed.
//
// It is total, and the totality is load-bearing: the head is already claimed
// when this is called, so a failure here would have to put the entry back, and
// that restore is the second durable commit this path exists to avoid. A
// handler that installs no factory already drained under the root context
// (WithQueuedInputDrainOnInterrupt); a factory that declines to build one now
// does the same, which is the only answer that keeps the claim honest.
func (cfg queuedInputDrainConfig) nextTurnContext() context.Context {
	if cfg.nextCtx == nil {
		return cfg.rootCtx
	}
	next, _ := cfg.nextCtx(cfg.rootCtx)
	if next == nil {
		return cfg.rootCtx
	}
	return next
}
func (s *Session) drainSteering() []steeringMessage {
	s.mu.Lock()
	s.noteSteeringDrainLocked()
	if len(s.steeringQueue) == 0 {
		s.mu.Unlock()
		return nil
	}
	out := append([]steeringMessage{}, s.steeringQueue...)
	s.steeringQueue = nil
	s.mu.Unlock()
	s.persistQueuesSnapshot()
	return out
}

// popSteeringHead removes and returns the next steering message. The second
// result is false when the queue is empty. Daemon steering persists the shrunk
// queue before returning, mirroring popQueueHead (input queue):
// injectDrainedSteering consumes the steering batch one message at a time so
// the persisted queue shrinks as each message is durably recorded, bounding a
// mid-drain crash's loss to the single in-flight message rather than the whole
// batch.
//
// A client steer writes nothing here: the store keeps it accepted until its
// transcript append lands and consumeSteeringMessage finalizes it, so the
// transcript is the only record of whether it was delivered. Between the pop
// and that finalization the steer is in flight (steeringInFlight), which is
// what keeps reflectDurableClientSteering from putting it back in the queue.
func (s *Session) popSteeringHead() (steeringMessage, bool) {
	return s.popSteering(steeringHolds{})
}

// steeringHolds names the queued steering that waits for the user. A drain
// takes everything else and leaves the held entries queued in their order.
type steeringHolds struct {
	// peers: other sessions' messages wait (holdsPeerMessages).
	peers bool
	// sent: a Stop parked the steers a person sent (userSteeringHeld).
	sent bool
}

// keep reports whether msg stays queued. The daemon's own steering and
// human-note edits always go with the turn that runs.
func (h steeringHolds) keep(msg steeringMessage) bool {
	if msg.Source == events.SteeringSourcePeer {
		return h.peers
	}
	return h.sent && msg.ClientMutationID != "" && msg.Kind != events.SteeringKindHumanNote
}

// withoutHeldSteering takes out of msgs, a copy of the steering queue, what
// waits for the user, and returns the holds it applied. It is the one place
// that decides what a drain delivers. The holds are read after the queue: an
// entry is queued only once the store has settled its hold, so a held one
// cannot be in msgs unseen.
func (s *Session) withoutHeldSteering(msgs []steeringMessage) ([]steeringMessage, steeringHolds) {
	holds := steeringHolds{peers: s.holdsPeerMessages(), sent: s.userSteeringHeld()}
	return slices.DeleteFunc(msgs, holds.keep), holds
}

// popSteering is popSteeringHead for a drain that leaves held entries queued.
func (s *Session) popSteering(holds steeringHolds) (steeringMessage, bool) {
	s.queueEventsMu.Lock()
	defer s.queueEventsMu.Unlock()
	s.mu.Lock()
	head := slices.IndexFunc(s.steeringQueue, func(msg steeringMessage) bool { return !holds.keep(msg) })
	if head < 0 {
		s.mu.Unlock()
		return steeringMessage{}, false
	}
	entry := s.steeringQueue[head]
	if head == 0 {
		s.steeringQueue = s.steeringQueue[1:]
	} else {
		s.steeringQueue = slices.Delete(s.steeringQueue, head, head+1)
	}
	if entry.ClientMutationID != "" {
		if s.steeringInFlight == nil {
			s.steeringInFlight = map[string]string{}
		}
		s.steeringInFlight[entry.ClientMutationID] = ""
		s.mu.Unlock()
		return entry, true
	}
	s.mu.Unlock()
	s.persistQueuesSnapshot()
	return entry, true
}

// steeringLanded ends a client steer's in-flight window: it is either
// incorporated (gone from the store) or, when its append failed, still
// accepted there, and the reflect that follows puts an accepted steer back in
// the queue at its place in the order.
func (s *Session) steeringLanded(clientMutationID string) {
	s.mu.Lock()
	delete(s.steeringInFlight, clientMutationID)
	s.mu.Unlock()
	s.reflectDurableClientSteering()
}

// markSteeringRecorded notes that an in-flight steer's transcript append landed
// and only the store's write did not: recorded, awaiting its mark, which is
// the terminal state the transcript entry stands for ("incorporated" for a
// steering turn, "failed" for a selection failure).
func (s *Session) markSteeringRecorded(clientMutationID, terminalState string) {
	s.mu.Lock()
	s.steeringInFlight[clientMutationID] = terminalState
	s.mu.Unlock()
}

// reconcileRecordedSteering writes the store marks recorded in-flight steers
// are waiting for, through the steering table (rule 0), and ends their
// in-flight windows. A no-op, and no store write, when none is waiting.
func (s *Session) reconcileRecordedSteering() {
	ids, recorded := s.recordedSteeringAwaitingMark()
	if len(ids) == 0 || s.clientMutations == nil {
		return
	}
	if err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		reconcileClientSteering(snapshot, recorded, false)
		return nil
	}); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("mark recorded steering incorporated: %v; the transcript holds it", err)})
		return
	}
	s.steeringMarked(ids)
}

// parkSteering records a failed attempt at running pending user steering (see
// Session.steeringParked) that no disk refused; the next wake sender unparks.
func (s *Session) parkSteering() {
	s.mu.Lock()
	s.steeringParked = true
	s.steeringWaitsForDisk = false
	s.mu.Unlock()
}

// unparkSteering clears Session.steeringParked: an attempt at running user
// steering succeeded (whatever turn made it), so the park is over.
func (s *Session) unparkSteering() {
	s.mu.Lock()
	s.steeringParked = false
	s.steeringWaitsForDisk = false
	s.mu.Unlock()
}

// parkSteeringForDisk is parkSteering for an attempt that a disk refused which
// may take it later. The caller has put the steer back in the queue: the retry
// that ends the park wakes the session only for a queued steer.
func (s *Session) parkSteeringForDisk() {
	s.mu.Lock()
	s.steeringParked = true
	s.steeringWaitsForDisk = true
	s.mu.Unlock()
	s.waitForDisk()
}

// parkRefusedSteering parks the steering whose entry the transcript refused with
// err. An entry that can never be recorded is no matter of the disk.
func (s *Session) parkRefusedSteering(err error) {
	if _, disk := errors.AsType[refusedEntryError](err); disk {
		s.parkSteeringForDisk()
		return
	}
	s.parkSteering()
}

// steeringWaitsForDiskNow reports whether the parked steering waits for the
// session's retry of the disk.
func (s *Session) steeringWaitsForDiskNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steeringWaitsForDisk
}

// steeringParkedNow reports whether user steering is parked: a failed attempt
// left Session.steeringParked set and the steer is still queued. Every
// autonomous path -- the drain ladder's notification and goal rungs, the
// deferred continuation, the settle's goal kick, the entry gate for a
// daemon-started notification or continuation -- asks this and stands down.
func (s *Session) steeringParkedNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steeringParked && s.hasPendingUserSteeringLocked()
}

// steeringSample is what the session alone knows about the work its store calls
// accepted: the steers a turn took (steeringInFlight), whether a failed attempt
// parked the rest (steeringParked) and whether they wait for the disk
// (steeringWaitsForDisk), whether a turn waits to go on ahead of all of
// it (turnToGoOn), and whether nothing here claims a start. A
// session no serve loop drives, as in `evener run --resume`, leaves a start for
// the next daemon, so the start holds up nothing that can run now.
type steeringSample struct {
	inFlight      map[string]string
	parked        bool
	waitsForDisk  bool
	turnWaits     bool
	noStartRunner bool
}

// sampleSteering reads steeringSample under s.mu, for a caller about to decide
// what runs next inside the store's serializer (which must never wait on s.mu).
func (s *Session) sampleSteering() steeringSample {
	return steeringSample{inFlight: s.steeringInFlightSample(), parked: s.steeringParkedNow(), waitsForDisk: s.steeringWaitsForDiskNow(), turnWaits: s.turnToGoOn() != nil, noStartRunner: !s.hasStartRunner()}
}

// hasStartRunner reports whether a serve loop claims this session's starts.
func (s *Session) hasStartRunner() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clientMutationStartWake != nil
}

// steeringInFlightSample copies the in-flight set under s.mu.
func (s *Session) steeringInFlightSample() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.steeringInFlight)
}

// steeringMarked ends the in-flight window of steers a Stop's finalization
// just marked incorporated (recordedSteeringAwaitingMark's sample).
func (s *Session) steeringMarked(ids []string) {
	for _, id := range ids {
		s.steeringLanded(id)
	}
}

// recordedSteeringAwaitingMark samples, under s.mu, the in-flight steers whose
// transcript append landed but whose incorporation write the store refused,
// and returns the question over that sample for reconcileClientSteering.
// Taken before a store mutate, never inside one.
func (s *Session) recordedSteeringAwaitingMark() (ids []string, recorded func(string) string) {
	states := map[string]string{}
	s.mu.Lock()
	for id, state := range s.steeringInFlight {
		if state != "" {
			states[id] = state
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	return ids, func(id string) string { return states[id] }
}

// injectDrainedSteering drains any pending steering messages at a turn
// boundary (or mid-turn injection point), records each as a steering turn in
// history and the transcript — preserving the message's provenance source so
// reload/hydration renders user-sent steering as user speech (issue #24) —
// and emits the steering-injected event. It is the single path every drain
// site uses so live and replayed steering stay consistent.
//
// Crash-window note (design review Important-1, kata 5em1): the steering batch
// is consumed pop-one/persist/consume per message — the persisted queue shrinks
// as each message is durably recorded — so a crash partway through this loop
// loses AT MOST the single message currently being consumed, matching
// popQueueHead's input-queue bound (loss, never duplication). Provenance is
// still folded into s.activeProvenance for the WHOLE batch UPFRONT
// (peekSteeringForTurn), before any message is consumed: interleaving the
// union with each per-message consume would reorder when a message's
// provenance lands relative to this loop's emit() calls (every emit stamps the
// CURRENT active provenance, session_events.go's emit/emitWithProvenance) — a
// change to the causal-provenance timeline the watch-loop-suppression
// machinery (agent/provenance) depends on. Peeking-then-popping preserves that
// timeline exactly while narrowing the crash window. The peeked count bounds
// how many messages this drain consumes, so a steering message appended
// concurrently at the tail is left for the next drain (and unioned then), not
// swept into this batch without its provenance. See
// TestQueuePersist_DrainSteering_CrashLosesAtMostInFlightItem for the pinned
// behavior.
//
// It reports whether this pass delivered anything: at least one steering turn
// is now in the transcript that no model request has read. A pass that only
// retired failed selections, or drained nothing, delivered nothing.
func (s *Session) injectDrainedSteering() (delivered bool) {
	batch, holds := s.peekSteeringForTurn()
	for range batch {
		msg, ok := s.popSteering(holds)
		if !ok {
			break
		}
		switch s.consumeSteeringMessage(msg) {
		case steeringAppendFailed:
			// The failed steer is back at the head of the queue; popping again
			// would take the same steer and fail the same way inside this
			// turn. The next wake (parkRefusedSteering) owns the next attempt,
			// for this steer and for everything queued behind it.
			return delivered
		case steeringDelivered:
			delivered = true
		}
	}
	return delivered
}

// steeringConsumption is what consumeSteeringMessage did with one message.
type steeringConsumption int

const (
	// steeringAppendFailed: the transcript refused the append; a client steer
	// is back in the queue, accepted, and the drain must stop here.
	steeringAppendFailed steeringConsumption = iota
	// steeringDelivered: a steering turn is in the transcript.
	steeringDelivered
	// steeringRetired: the steer's skill selection could not be prepared; the
	// failure is recorded and the steer retired. Nothing reached the model.
	steeringRetired
)

// consumeSteeringMessage durably records one drained steering message as a
// steering turn (history + transcript) and emits the steering-injected
// event. Factored out of injectDrainedSteering's loop body so a test can
// drive the exact per-message consumption step the production loop uses,
// rather than reimplementing it, when pinning the crash-window behavior
// documented above.
func (s *Session) consumeSteeringMessage(msg steeringMessage) steeringConsumption {
	// The store names the steer's turn: a start that ended a Stop's wait gives a
	// parked steer a new place, and restore finds the entry by the store's name.
	if s.clientMutations != nil && msg.ClientMutationID != "" {
		if pending, ok := s.clientMutations.committed().PendingExecutions[msg.ClientMutationID]; ok {
			msg.StableTurnID = pending.TurnID
		}
	}
	// The recorded attachments must still exist when the steer lands: a file
	// whose scratch entry vanished (a host reboot clears /tmp) would otherwise
	// be announced to the model as a readable path that nothing can read.
	// Retire the steer with a failure record instead of retrying forever.
	if err := missingScratchAttachment(msg.Files); err != nil {
		if !s.recordFailedSteeringSelection(msg, err) {
			return steeringAppendFailed
		}
		return steeringRetired
	}
	// A skill-bearing steering message is prepared at actual consumption, as
	// one atomic group tied to the steering's durable identity. A failed
	// preparation delivers NONE of the steering input to the in-flight turn --
	// not the bodies and not the prose -- and is never downgraded to text; a
	// prominent failure record persists before the pending execution clears.
	var selectionBatch *skillActivationBatch
	var selectionRecord *schema.SkillInputRecord
	var commandBodies []string
	commandInput := commandInputRecordFromQueued(queuedInputFromSteering(msg))
	if len(msg.SkillNames) > 0 || len(msg.CommandNames) > 0 {
		queued := queuedInputFromSteering(msg)
		if len(msg.SkillNames) > 0 {
			selectionRecord = skillInputRecordFromQueued(queued)
		}
		batch, prepareErr := s.prepareSelectedInput(context.Background(), queued, "user_selection")
		if prepareErr == nil {
			commandBodies, prepareErr = s.prepareSelectedCommands(withQueuedClientMutation(s.sessionCtx, queued), queued.CommandNames)
		}
		if prepareErr != nil {
			if !s.recordFailedSteeringSelection(msg, prepareErr) {
				return steeringAppendFailed
			}
			return steeringRetired
		}
		recordPreparedSelection(selectionRecord, batch)
		selectionBatch = batch
	}
	// Persist the steering's attachments before its turn is built so the
	// message can name their durable paths (agent/attachment_persist.go).
	msg.Images = s.persistInputImages(msg.Images)
	t := schema.NewTurn(schema.TurnSteering, s.steeringMessageToLLM(msg))
	t.CommandInput = commandInput
	t.Message = appendSelectedCommands(t.Message, commandInput, commandBodies)
	t.SteeringSource = msg.Source
	if msg.Source == events.SteeringSourceUser {
		t.Authorship = humanTranscriptAuthorship()
	}
	t.SteeringKind = msg.Kind
	t.ClientMutationID = msg.ClientMutationID
	t.Files = cloneAttachedFiles(msg.Files)
	attachVoicePresentation(&t, msg.VoicePresentation, msg.ClientMutationID)
	if msg.Source == events.SteeringSourceUser || (msg.ClientMutationID != "" && msg.Source != events.SteeringSourcePeer) {
		t.ConversationInputIDs = s.conversationInputIDs(msg.ClientMutationID)
	}
	t.Actor = msg.Actor
	t.StableTurnID = msg.StableTurnID
	if steeringAnswersAsk(msg.Source, steeringOrigin{kind: msg.Kind}, "") {
		t.AskResolution = s.clientMutationAskResolution(msg.ClientMutationID)
		// PlaceSession joins this steering entry to the current execution when
		// one is active. That execution cannot be its own predecessor.
		s.mu.Lock()
		activeExecution := s.execution.turnID
		s.mu.Unlock()
		if t.AskResolution != nil {
			t.AnswerToTurnIDs = askResolutionTurnIDs(t.AskResolution, activeExecution)
			if awaitID := s.awaitingAnswerTurnIDValue(); awaitID != "" && awaitID != activeExecution {
				t.AnswerToTurnIDs = appendAnswerTurnIDs(t.AnswerToTurnIDs, awaitID)
			}
		} else {
			t.AnswerToTurnIDs = s.pendingAnswerTurnIDs()
			if s.clientMutations != nil && msg.ClientMutationID != "" {
				record := s.clientMutations.committed().Journal[msg.ClientMutationID]
				t.AnswerToTurnIDs = appendAnswerTurnIDs(t.AnswerToTurnIDs, record.AnswerToTurnIDs...)
			}
			if activeExecution != "" {
				t.AnswerToTurnIDs = slices.DeleteFunc(t.AnswerToTurnIDs, func(id string) bool { return id == activeExecution })
			}
		}
	}
	if len(msg.SkillNames) > 0 {
		t.SkillState = &schema.SkillTurnState{Input: selectionRecord}
	}
	if s.clientMutations != nil {
		// Own by the execution that is actually running; see activeTurnOwner.
		t.OwningTurnID = s.activeTurnOwner()
	}
	if msg.ClientMutationID != "" {
		if err := s.appendTurnAfterTranscriptWrite(
			t,
			func() error { return s.appendClientMutationTranscriptLocked(t) },
			func() { s.history = append(s.history, t) },
		); err != nil {
			// The steer did not land. The store never left accepted, so ending
			// its in-flight window puts it back in the queue, parked runnable:
			// hasRunnableUserSteering keeps the session from resting. What the
			// disk refused is carried by the session's retry of the disk, which
			// paces the tries; anything else by the next external wake --
			// attach, or any accepted client mutation. Nothing here wakes the
			// session itself: a write that keeps failing would loop carrier
			// turns with no pause.
			s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
			s.steeringLanded(msg.ClientMutationID)
			s.parkRefusedSteering(err)
			return steeringAppendFailed
		}
		if err := s.finalizeIncorporatedSteering(msg.ClientMutationID); err != nil {
			// Recorded, so delivered: the transcript holds the steer and the
			// model reads it. Only the store's incorporation mark is missing;
			// the steer stays in flight, marked recorded, so no reflect
			// re-queues it and no carrier claims it, and the input's settle,
			// the next wake, a Stop or restore writes the mark through the
			// steering table (reconcileRecordedSteering).
			s.emit(events.WarningData{Message: fmt.Sprintf("steering incorporation failed: %v; the transcript holds the steer", err)})
			s.markSteeringRecorded(msg.ClientMutationID, "incorporated")
		} else {
			s.steeringLanded(msg.ClientMutationID)
		}
		// The clear must land before the event publishes: the server refreshes
		// its ask facet on EventSteeringInjected (server/thread_envelope.go),
		// so emitting first lets that refresh read a stale askPending=true
		// until the next ask change (RoboRev #1806 member-3 Medium). Only the
		// clear moves ahead of the emit -- admit/unpark stay after it, their
		// original order, so a skill-admission failure's own EventWarning
		// still publishes after EventSteeringInjected rather than before it.
		s.clearAskPendingForResolvingSteer(t)
		if hook := s.cfg.testOnly.beforeSteeringInjectedPublish; hook != nil {
			hook()
		}
		s.emit(steeringInjectedDataFromMessage(msg))
		s.admitPreparedSkillSelection(selectionBatch)
		s.unparkSteering()
		return steeringDelivered
	}
	s.recordTurn(t, t)
	// Same ordering requirement as the client-mutation branch above: clear
	// before the event that triggers the server's ask-facet refresh, admit
	// after it (unchanged order).
	s.clearAskPendingForResolvingSteer(t)
	if hook := s.cfg.testOnly.beforeSteeringInjectedPublish; hook != nil {
		hook()
	}
	s.emit(steeringInjectedDataFromMessage(msg))
	s.admitPreparedSkillSelection(selectionBatch)
	return steeringDelivered
}

// queuedInputFromSteering projects a steering message into the queuedInput
// shape prepareSelectedInput consumes, keeping the durable ownership identity.
func queuedInputFromSteering(msg steeringMessage) queuedInput {
	return queuedInput{
		VoicePresentation: appwire.CloneVoicePresentation(msg.VoicePresentation),
		ClientMutationID:  msg.ClientMutationID,
		StableTurnID:      msg.StableTurnID,
		Text:              msg.Text,
		Images:            msg.Images,
		Files:             cloneAttachedFiles(msg.Files),
		SkillNames:        msg.SkillNames,
		CommandNames:      msg.CommandNames,
	}
}

// setSteeringCarrierClaimDrain records which steer (by client mutation id) a
// claimed steering-carrier turn (acceptSteeringCarrierInput) is currently
// draining, for steeringSelectionFailureIsCarrierClaim below to read; ""
// clears it once the drain returns.
func (s *Session) setSteeringCarrierClaimDrain(clientMutationID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steeringCarrierClaimClientMutationID = clientMutationID
}

// steeringSelectionFailureIsCarrierClaim reports whether clientMutationID is
// the steer a claimed steering-carrier turn is currently draining
// (setSteeringCarrierClaimDrain above) — the turn whose mere acceptance
// cleared askPending before this selection failure ran, PROVIDED that steer
// itself answers the ask (steeringCarrierClaimAnswersAsk): the caller
// (recordFailedSteeringSelection) checks both before tagging the TurnFailure
// a resolution boundary (schema.TurnFailureInfo.SteeringCarrier) — a
// human-note carrier's entry clear left askPending set, so this alone is not
// sufficient.
func (s *Session) steeringSelectionFailureIsCarrierClaim(clientMutationID string) bool {
	if clientMutationID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steeringCarrierClaimClientMutationID == clientMutationID
}

// recordFailedSteeringSelection durably records a steering input whose skill
// selection failed preparation, then clears its pending execution. The
// prominent failure record lands BEFORE the clear, keeping both the names and
// the original prose for correction and an explicit new-intent retry; a crash
// between the two leaves the pending execution for restore to settle against
// the already-persisted failure turn. The in-flight turn keeps running and
// receives none of this steering input.
// recordFailedSteeringSelection records a steer whose skill selection could
// not be prepared as a failure turn and retires it from the store. It reports
// whether the failure landed: false means the record itself could not be
// appended, the steer is back in the queue for the next drain, and the caller
// must stop draining (popping again would take the same steer).
func (s *Session) recordFailedSteeringSelection(msg steeringMessage, cause error) bool {
	input := queuedInputFromSteering(msg)
	turn := schema.NewTurn(schema.TurnFailure, llm.System(cause.Error()))
	turn.ClientMutationID = msg.ClientMutationID
	turn.StableTurnID = msg.StableTurnID
	// Tagged only when this IS the claimed carrier's own steer (
	// steeringSelectionFailureIsCarrierClaim) AND that steer answers the ask
	// (steeringCarrierClaimAnswersAsk, the same journal-kind check the entry
	// clear uses): a human-note carrier's entry clear already left askPending
	// set, so its failure must not be a resolution boundary either.
	steeringCarrier := s.steeringSelectionFailureIsCarrierClaim(msg.ClientMutationID) &&
		s.steeringCarrierClaimAnswersAsk(queuedClientMutationIdentity{ClientMutationID: msg.ClientMutationID, SteeringCarrier: true})
	turn.Error = &schema.TurnFailureInfo{
		Message:         cause.Error(),
		SteeringCarrier: steeringCarrier,
	}
	if steeringCarrier {
		turn.AskResolution = s.clientMutationAskResolution(msg.ClientMutationID)
		if turn.AskResolution != nil {
			s.mu.Lock()
			activeExecution := s.execution.turnID
			s.mu.Unlock()
			turn.AnswerToTurnIDs = askResolutionTurnIDs(turn.AskResolution, activeExecution)
		}
	}
	if len(input.SkillNames) > 0 {
		turn.SkillState = &schema.SkillTurnState{Input: skillInputRecordFromQueued(input)}
	}
	turn.CommandInput = commandInputRecordFromQueued(input)
	if err := s.appendTurnAfterTranscriptWrite(
		turn,
		func() error { return s.appendClientMutationTranscriptLocked(turn) },
		func() { s.history = append(s.history, turn) },
	); err != nil {
		// The prominent record did not persist. Put the steering back so a
		// later drain retries the failure instead of silently dropping it: a
		// client steer lands like any failed append (still accepted in the
		// store, so the reflect re-queues it at its place in the order);
		// daemon steering has no store and goes back to the head directly.
		s.emit(events.WarningData{Message: fmt.Sprintf("persist failed steering selection: %v", err)})
		if msg.ClientMutationID != "" {
			s.steeringLanded(msg.ClientMutationID)
			s.parkRefusedSteering(err)
		} else {
			s.mu.Lock()
			s.steeringQueue = append([]steeringMessage{msg}, s.steeringQueue...)
			s.mu.Unlock()
		}
		return false
	}
	s.emit(errorDataFromError(cause))
	if msg.ClientMutationID == "" {
		return true
	}
	if err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		record, ok := snapshot.Journal[msg.ClientMutationID]
		if !ok {
			return nil
		}
		record.OperationState = clientMutationOperationTerminal
		record.ExecutionState = "failed"
		record.ProjectionState = appwire.MutationProjectionReflected
		record.Payload = nil
		snapshot.Journal[msg.ClientMutationID] = record
		delete(snapshot.PendingExecutions, msg.ClientMutationID)
		removeClientMutationSteeringOrder(snapshot, msg.ClientMutationID)
		return nil
	}); err != nil {
		// The failure is in the transcript and the retirement is not in the
		// store: recorded, unmarked, and reconciled like an incorporation
		// write the store refused.
		s.emit(events.WarningData{Message: fmt.Sprintf("clear failed steering execution: %v", err)})
		s.markSteeringRecorded(msg.ClientMutationID, "failed")
		return true
	}
	s.steeringLanded(msg.ClientMutationID)
	s.unparkSteering()
	return true
}

// appendSteeringTurn records a daemon steering turn and announces it,
// keeping the persisted turn's kind and the emitted event's kind in step: a
// reader reloading the session sees the same label the live transcript
// showed. For the sites that reach history directly — loop detection, task
// reminders, hook context, the interrupt marker — rather than through the
// steering queue's steerKind/consumeSteeringMessage path, which already
// persists its own kind.
func (s *Session) appendSteeringTurn(text, kind string) {
	t := schema.NewTurn(schema.TurnSteering, llm.User(text))
	t.SteeringKind = kind
	t.OwningTurnID = s.activeTurnOwner()
	s.recordTurn(t, t)
	s.emit(events.SteeringInjectedData{Text: text, Kind: kind})
}

// activeTurnOwner names the turn that owns a steering entry recorded now.
//
// The running execution is authoritative: a goal continuation that could not
// mint a durable name still runs under a fresh execution id while the durable
// slot names another mutation's accepted-but-unrun turn (#4599), and an entry
// owned by that other turn would be grouped with a turn that is not running.
// While an execution runs, its id is the owner both for an inline steer (the
// already-running turn) and for a carrier (the carrier's reserved mutation
// turn); that id is durable, so replay can distinguish the boundaries. Only
// when no execution runs does the durable active turn answer.
func (s *Session) activeTurnOwner() string {
	// A session no daemon serves keeps the pre-existing ownerless steering
	// entries: its transcript has no client-mutation opener for a fresh
	// execution id to join, and inventing one changes cold-projection grouping.
	if s.clientMutations == nil {
		return ""
	}
	s.mu.Lock()
	execution := s.execution
	s.mu.Unlock()
	if execution.running {
		return execution.turnID
	}
	return s.clientMutations.committed().ActiveTurnID
}

// appendSteeringTurnDurably records a daemon steering turn through the synced
// door for the current active-turn owner: job notifications commit their
// delivery (markJobNotificationsDelivered) on the strength of this record, so
// it must be durable, not merely recorded, before that commit (spec §4.3). It
// therefore refuses a pre-attach held turn; its production caller
// (acceptNotificationInput) always runs after attach.
func (s *Session) appendSteeringTurnDurably(text, kind string) error {
	return s.appendSteeringTurnDurablyForOwner(text, kind, s.activeTurnOwner())
}

// kindedSteeringTurn is a daemon steering turn of one kind (a job
// notification reminder, a task-inactive reminder), owned by the turn it lands in.
func kindedSteeringTurn(text, kind, owningTurnID string) schema.Turn {
	t := schema.NewTurn(schema.TurnSteering, llm.User(text))
	t.SteeringKind = kind
	t.OwningTurnID = owningTurnID
	return t
}

// appendSteeringTurnDurablyForOwner durably records a daemon steering turn
// with the logical turn that owns it. Notification reminders use the caller's
// supplied turn id because client steering arriving during that notification
// turn is grouped by the same durable owner.
func (s *Session) appendSteeringTurnDurablyForOwner(text, kind, owningTurnID string) error {
	t := kindedSteeringTurn(text, kind, owningTurnID)
	err := s.appendTurnAfterTranscriptWrite(
		t,
		func() error { return s.writeTranscriptSyncedLocked(t) },
		func() { s.history = append(s.history, t) },
	)
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	return err
}

// interruptedTurnReminder tells the model, on its next request, that the user
// stopped the turn before.
func interruptedTurnReminder() string {
	return systemReminderBlock("The user interrupted the previous turn before it completed. Any partial tool output above is incomplete. Wait for the user's next message before continuing.")
}

// hasPendingSteering reports whether the next drain would deliver anything.
func (s *Session) hasPendingSteering() bool {
	s.mu.Lock()
	msgs := slices.Clone(s.steeringQueue)
	s.mu.Unlock()
	msgs, _ = s.withoutHeldSteering(msgs)
	return len(msgs) > 0
}

// hasRunnableUserSteering reports whether user steering is pending that the
// daemon will run on its own: a wake carries it, or the next turn drains it.
// A steer parked by a Stop (SteeringHeld) is not that -- it waits on the user
// (issue #174) -- so it counts neither as work to wake for nor as autonomy
// that keeps the session from resting awaiting.
func (s *Session) hasRunnableUserSteering() bool {
	held := s.userSteeringHeld()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runnableUserSteeringLocked(held)
}

// holdsPeerMessages reports whether other sessions' messages must wait for the
// user, who stopped this session or has a question to answer.
func (s *Session) holdsPeerMessages() bool {
	return s.clientMutations != nil && s.clientMutations.stoppedByUser() || s.HasPendingAsk()
}

// userSteeringHeld reads the Stop-parked steering flag. It lives in the client
// mutation store, so a caller reads it before taking s.mu.
func (s *Session) userSteeringHeld() bool {
	return s.clientMutations != nil && s.clientMutations.steeringHeld()
}

// runnableUserSteeringLocked is hasRunnableUserSteering for a caller holding
// s.mu, given the held flag it read before taking the lock.
func (s *Session) runnableUserSteeringLocked(steeringHeld bool) bool {
	return !steeringHeld && s.hasPendingUserSteeringLocked()
}

// hasPendingUserSteering reports whether any queued steering came from the
// human rather than the daemon. Only that kind justifies starting a turn to
// carry it: daemon-authored steering -- the current-task reminder, hook
// context, a transcript pointer -- is context for whatever turn happens next,
// and a turn started to deliver it would run before the user's own first
// message.
func (s *Session) hasPendingUserSteering() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasPendingUserSteeringLocked()
}

// hasPendingUserSteeringLocked is hasPendingUserSteering for a caller holding
// s.mu. Another session's message starts a turn too, except while a question to
// the user is pending: it then waits for the turn that carries their answer.
func (s *Session) hasPendingUserSteeringLocked() bool {
	for _, msg := range s.steeringQueue {
		if msg.Source == events.SteeringSourceUser {
			return true
		}
		if msg.Source == events.SteeringSourcePeer && len(s.askPending) == 0 {
			return true
		}
	}
	return false
}

func (s *Session) prependSteering(entries []steeringMessage) {
	if len(entries) == 0 {
		return
	}
	s.mu.Lock()
	s.steeringQueue = append(append([]steeringMessage{}, entries...), s.steeringQueue...)
	s.mu.Unlock()
	s.persistQueuesSnapshot()
}

// steeringMessageToLLM converts a steeringMessage to an llm.Message
// (User-role) suitable for appendTurn(TurnSteering, ...). Text-only
// entries become llm.User(text); image-bearing entries become a
// multi-part message via buildUserInputMessage. A selection-only entry
// renders the bracketed selection marker so the steering turn is never
// an empty user message.
func (s *Session) steeringMessageToLLM(entry steeringMessage) llm.Message {
	msg := buildSelectedUserInputMessage(entry.Text, entry.Images, s.modelFacingFiles(entry.Files), entry.SkillNames)
	if keys := schemaKeysForPart(entry.SchemaDisclosureKeys); keys != nil {
		msg.Content[0].SchemaDisclosureKeys = keys // keyed notices are text-only
	}
	if entry.Kind != events.SteeringKindNotification {
		return msg
	}
	// Notification-kind steering (e.g. the cancelled-callback-watches
	// restart notice) is session machinery: every text part is
	// session-authored, so flag them at construction for the display-side
	// filter.
	for i := range msg.Content {
		if msg.Content[i].Kind == llm.ContentText {
			msg.Content[i].Machinery = true
		}
	}
	return msg
}
