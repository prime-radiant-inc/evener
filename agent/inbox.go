package agent

import (
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// sessionInbox holds a session's in-memory input and steering queues and what
// the session knows about them: which steers are in flight, whether a failed
// attempt parked pending steering, and the arrival marks a quota wait compares.
// Session.mu guards every field; Session owns admission, lock coordination,
// Stop, ordering, persistence and publication around these operations.
type sessionInbox struct {
	// steeringQueue holds daemon- and client-authored steering waiting for a
	// drain, in arrival order. Each entry's turnOwner, when set, is paired
	// with visionTurnOwners so the turn that added it can take it back.
	steeringQueue []steeringMessage
	// steeringInFlight holds the client steers popSteeringHead has taken out of
	// steeringQueue whose incorporation the store has not yet recorded
	// (consumeSteeringMessage finalizes it after the transcript append lands).
	// The store keeps such a steer accepted until then, so
	// reflectDurableClientSteering must not put it back in the queue. The value
	// is "" while the append is in flight, and the steer's terminal state --
	// "incorporated", or "failed" for a skill selection that could not be
	// prepared -- once the transcript holds it and only the store's write
	// failed: recorded, and marked by reconcileRecordedSteering at the input's
	// settle, the next wake, a Stop or restore. Guarded by Session.mu.
	steeringInFlight map[string]string
	// steeringParked is set when an attempt to run pending user steering failed
	// short of the model -- the append refused, the failure record refused,
	// the carrier claim's write refused -- and cleared by the next wake sender
	// (wakePendingUserInput: an accepted client mutation, attach, a store write
	// that landed). While set, a wake the daemon had already buffered before
	// the failure stands down instead of spending a second attempt on the same
	// steer, and no autonomous turn runs while the steer is queued -- the
	// drain ladder's notification and goal rungs, a deferred continuation,
	// the settle's goal kick and the entry gate for a daemon-started
	// notification or continuation all stand down (steeringParkedNow) -- so
	// nothing drains it under a turn id that is not its receipt's. Guarded by
	// Session.mu.
	steeringParked bool
	// visionTurnOwners lists the owners of turn-owned steering entries still
	// in steeringQueue; empty when none. Guarded by Session.mu.
	visionTurnOwners []*struct{ _ byte }
	// inputQueue holds messages submitted via Enqueue while a turn is in
	// flight. Kata 111a: text typed during a running turn returns to the
	// user immediately and is processed as a fresh user turn once the
	// active turn completes. DrainAsSteer (kata 0bq1) collapses any queued
	// messages into a single steering message sent to the in-flight turn.
	// Each entry carries text plus any attached images (kata t5j6) so the
	// composer can queue image-bearing messages alongside text.
	inputQueue []queuedInput
	// steerArrivals counts accepted user steering and steerArrivalsDrained is
	// its value as the latest steering drain began, so a wait can tell a
	// steer that may not be in its request. Guarded by Session.mu.
	steerArrivals        uint64
	steerArrivalsDrained uint64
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

func (in *sessionInbox) appendSteering(entry steeringMessage) {
	in.steeringQueue = append(in.steeringQueue, entry)
}

func (in *sessionInbox) appendTurnOwnedSteering(entry steeringMessage, owner *struct{ _ byte }) {
	in.steeringQueue = append(in.steeringQueue, entry)
	in.visionTurnOwners = append(in.visionTurnOwners, owner)
}

func (in *sessionInbox) prependSteering(entries []steeringMessage) {
	in.steeringQueue = append(append([]steeringMessage{}, entries...), in.steeringQueue...)
}

// removeTurnOwnedSteering removes the steering entries whose turnOwners a
// turn registered and clears that list. It reports whether it had owners to
// remove, which is when the caller owes the queue snapshot.
func (in *sessionInbox) removeTurnOwnedSteering() bool {
	if len(in.visionTurnOwners) == 0 {
		return false
	}
	owners := make(map[*struct{ _ byte }]struct{}, len(in.visionTurnOwners))
	for _, owner := range in.visionTurnOwners {
		owners[owner] = struct{}{}
	}
	filtered := in.steeringQueue[:0]
	for _, entry := range in.steeringQueue {
		if _, ok := owners[entry.turnOwner]; !ok {
			filtered = append(filtered, entry)
		}
	}
	in.steeringQueue = filtered
	in.visionTurnOwners = nil
	return true
}

func (in *sessionInbox) clearTurnOwnedSteering() {
	in.visionTurnOwners = nil
}

// drainSteering takes every queued steering entry and starts a new drain for
// the quota wait's arrival mark. The caller holds Session.mu.
func (in *sessionInbox) drainSteering() []steeringMessage {
	in.noteSteeringDrain()
	if len(in.steeringQueue) == 0 {
		return nil
	}
	out := append([]steeringMessage{}, in.steeringQueue...)
	in.steeringQueue = nil
	return out
}

// steeringSnapshot copies the steering queue for a caller that releases
// Session.mu before using it. The caller holds Session.mu.
func (in *sessionInbox) steeringSnapshot() []steeringMessage {
	return slices.Clone(in.steeringQueue)
}

// popSteering selects and removes the first queued steering entry that holds
// does not keep. A client steer is marked in flight before it is consumed.
// The caller holds queueEventsMu and Session.mu.
func (in *sessionInbox) popSteering(holds steeringHolds) (steeringMessage, bool) {
	head := slices.IndexFunc(in.steeringQueue, func(msg steeringMessage) bool { return !holds.keep(msg) })
	if head < 0 {
		return steeringMessage{}, false
	}
	entry := in.steeringQueue[head]
	if head == 0 {
		in.steeringQueue = in.steeringQueue[1:]
	} else {
		in.steeringQueue = slices.Delete(in.steeringQueue, head, head+1)
	}
	if entry.ClientMutationID != "" {
		if in.steeringInFlight == nil {
			in.steeringInFlight = map[string]string{}
		}
		in.steeringInFlight[entry.ClientMutationID] = ""
	}
	return entry, true
}

// steeringLanded ends a client steer's in-flight window. The caller holds
// Session.mu.
func (in *sessionInbox) steeringLanded(clientMutationID string) {
	delete(in.steeringInFlight, clientMutationID)
}

// markSteeringRecorded notes that an in-flight steer's transcript append
// landed and only the store's write did not. The caller holds Session.mu.
func (in *sessionInbox) markSteeringRecorded(clientMutationID, terminalState string) {
	in.steeringInFlight[clientMutationID] = terminalState
}

func (in *sessionInbox) parkSteering() {
	in.steeringParked = true
}

func (in *sessionInbox) unparkSteering() {
	in.steeringParked = false
}

// steeringParkedNow reports whether parked steering still waits in the queue.
// The caller holds Session.mu.
func (in *sessionInbox) steeringParkedNow(askPending bool) bool {
	return in.steeringParked && in.hasPendingUserSteering(askPending)
}

// recordedSteeringAwaitingMark samples the in-flight steers whose transcript
// append landed and whose terminal state awaits a store write. The caller
// holds Session.mu.
func (in *sessionInbox) recordedSteeringAwaitingMark() (ids []string, states map[string]string) {
	states = map[string]string{}
	for id, state := range in.steeringInFlight {
		if state != "" {
			states[id] = state
			ids = append(ids, id)
		}
	}
	return ids, states
}

// noteSteerArrival records one accepted user steer for a waiting quota call.
// The caller holds Session.mu.
func (in *sessionInbox) noteSteerArrival() {
	in.steerArrivals++
}

// noteSteeringDrain records that a steering drain begins: user steering
// accepted before now is in the drain, already delivered, or parked by a Stop.
// The caller holds Session.mu.
func (in *sessionInbox) noteSteeringDrain() {
	in.steerArrivalsDrained = in.steerArrivals
}

// steerArrivedSinceDrain reports whether user steering arrived after the
// latest steering drain began. The caller holds Session.mu.
func (in *sessionInbox) steerArrivedSinceDrain() bool {
	return in.steerArrivals != in.steerArrivalsDrained
}

// daemonSteeringPrefix snapshots the daemon-authored prefix of the steering
// queue. The caller holds Session.mu.
func (in *sessionInbox) daemonSteeringPrefix() []steeringMessage {
	daemon := make([]steeringMessage, 0, len(in.steeringQueue))
	for _, msg := range in.steeringQueue {
		if msg.ClientMutationID != "" {
			break
		}
		daemon = append(daemon, msg)
	}
	return daemon
}

// reflectClientSteering rebuilds the steering queue from daemon-authored
// entries and accepted client steers not in flight. The caller holds
// Session.mu.
func (in *sessionInbox) reflectClientSteering(client []steeringMessage) {
	daemon := in.steeringQueue[:0]
	for _, entry := range in.steeringQueue {
		if entry.ClientMutationID == "" {
			daemon = append(daemon, entry)
		}
	}
	for _, entry := range client {
		// A steer a turn has popped and is appending is accepted in the store
		// until its incorporation lands; it is not back in the queue.
		if _, inFlight := in.steeringInFlight[entry.ClientMutationID]; !inFlight {
			daemon = append(daemon, entry)
		}
	}
	in.steeringQueue = daemon
}

// prependInput puts entry at the head of the input queue. The caller holds
// Session.mu.
func (in *sessionInbox) prependInput(entry queuedInput) {
	in.inputQueue = append([]queuedInput{entry}, in.inputQueue...)
}

// queueChangedData builds a QueueChangedData snapshot from the current
// inputQueue. The caller holds Session.mu.
func (in *sessionInbox) queueChangedData() events.QueueChangedData {
	data := events.QueueChangedData{Depth: len(in.inputQueue)}
	if len(in.inputQueue) > 0 {
		data.Preview = make([]string, len(in.inputQueue))
		data.IDs = make([]string, len(in.inputQueue))
		data.Texts = make([]string, len(in.inputQueue))
		data.SkillNames = make([][]string, len(in.inputQueue))
		data.CommandNames = make([][]string, len(in.inputQueue))
		data.Mentions = make([][]appwire.InputMention, len(in.inputQueue))
		data.ImageCounts = make([]int, len(in.inputQueue))
		data.FileCounts = make([]int, len(in.inputQueue))
		for i, entry := range in.inputQueue {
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

// hasPendingUserSteering reports whether any queued steering came from the
// human rather than the daemon, or from another session while askPending is
// false. Only that kind justifies starting a turn to carry it. The caller
// holds Session.mu.
func (in *sessionInbox) hasPendingUserSteering(askPending bool) bool {
	for _, msg := range in.steeringQueue {
		if msg.Source == events.SteeringSourceUser {
			return true
		}
		if msg.Source == events.SteeringSourcePeer && !askPending {
			return true
		}
	}
	return false
}
