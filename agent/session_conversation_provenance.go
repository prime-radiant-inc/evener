package agent

import (
	"iter"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// conversationRequest is private to one actual provider attempt. Its inputs
// come from the final presented history, not from later admission or appends.
type conversationRequest struct {
	provenance schema.ConversationOutputProvenance
	inputs     []string
}

type conversationState struct {
	admitted           map[string]bool
	unknown            bool
	consumedFrontierID string
	generation         uint64
	preparedInputs     []string
	active             *schema.ConversationOutputProvenance
	frontierID         string
	inputs             []string
	frontiers          []schema.ConversationFrontier
	// retractedFrontierID names a frontier node in frontiers whose durable
	// carrier was not recorded: a fold whose transcript commit was withheld
	// minted the node and keeps it in the chain — the in-memory fold's live
	// marker references it for the folded inputs' coverage — but the frontier
	// ID and covered inputs did not advance, so no later record chains onto it.
	// The next node a record actually carries takes its place in the chain and
	// inherits its live references (replaceRetractedFrontier). Empty on
	// every durable rebuild: a resume replays the pre-compaction transcript,
	// where the node never existed.
	retractedFrontierID string
	revision            uint64
	snapshot            *appwire.ConversationProvenanceState
}

// frontierReplacement names the retracted live-only frontier node a durable
// node superseded and the durable node that inherits its references. Session
// rewrites retained history turns whose coverage references still name it.
type frontierReplacement struct {
	retracted string
	durable   string
}

func cloneFrontier(node schema.ConversationFrontier) schema.ConversationFrontier {
	node.AddedInputs = slices.Clone(node.AddedInputs)
	node.RemovedInputs = slices.Clone(node.RemovedInputs)
	return node
}

// restoreConversation replays canonical records, not their fold copies. The
// latest frontier is sufficient to continue the delta chain without rewriting
// every earlier input on the next request.
func (s *Session) restoreConversation(entries iter.Seq2[int, transcript.Entry]) {
	for _, entry := range entries {
		t := entry.Turn
		if t.OriginalOrdinal != nil {
			continue
		}
		s.noteConversationTurnLocked(t)
	}
	if s.conversation.frontierID != "" && !s.conversation.unknown {
		s.conversation.verifyRestoredFrontier(s.conversationSnapshot(mutationstore.Snapshot{}))
	}
	s.stageConversationInputs(s.history)
}

// ConversationTurnAffectsProvenance identifies records that require Session
// adoption before their byte boundary can be paired with a provenance snapshot.
// Fold copies retain their original coverage and do not create a new frontier.
func ConversationTurnAffectsProvenance(turn schema.Turn) bool {
	return turn.OriginalOrdinal == nil && (len(turn.ConversationInputIDs) != 0 || turn.Kind == schema.TurnUserInput || turn.ConversationProvenance != nil || turn.ConversationCoverageRef != "")
}

// noteConversationTurnLocked adopts one recorded turn and rewrites retained
// history references when it settles a retracted live frontier. Callers hold
// s.mu, except exclusive pre-publication restore in restoreConversation.
func (s *Session) noteConversationTurnLocked(turn schema.Turn) {
	s.rewriteRetractedFrontierLocked(s.conversation.noteTurn(turn, s.id))
}

func (s *Session) rewriteRetractedFrontierLocked(replacement frontierReplacement) {
	if replacement.retracted == "" {
		return
	}
	for j := range s.history {
		if s.history[j].ConversationCoverageRef == replacement.retracted {
			s.history[j].ConversationCoverageRef = replacement.durable
		}
	}
}

// noteTurn adopts one canonical recorded turn for sessionID. A record carrying
// a frontier node extends the chain and may settle a live-only retracted node.
func (c *conversationState) noteTurn(turn schema.Turn, sessionID string) frontierReplacement {
	if !ConversationTurnAffectsProvenance(turn) {
		return frontierReplacement{}
	}
	c.revision++
	if c.admitted == nil {
		c.admitted = make(map[string]bool)
	}
	for _, id := range turn.ConversationInputIDs {
		c.admitted[id] = true
	}
	if turn.Kind == schema.TurnUserInput && len(turn.ConversationInputIDs) == 0 {
		c.unknown = true
	}
	if turn.Kind == schema.TurnAssistant && turn.ConversationProvenance != nil {
		c.consumedFrontierID = turn.ConversationProvenance.FrontierID
	}
	p := turn.ConversationProvenance
	frontierID := turn.ConversationCoverageRef
	if p != nil && p.Version == 1 && p.InstanceID == sessionID {
		c.generation = max(c.generation, p.RunGeneration)
		frontierID = p.FrontierID
		if turn.Kind == schema.TurnAssistant {
			provenance := *p
			c.active = &provenance
		}
	}
	if frontierID == "" || (turn.Kind != schema.TurnAssistant && turn.Kind != schema.TurnSummary && turn.Kind != schema.TurnCheckpoint) {
		return frontierReplacement{}
	}
	node := turn.ConversationFrontier
	if node == nil {
		if frontierID != c.frontierID {
			c.unknown = true
		}
		return frontierReplacement{}
	}
	if node.BaseID != c.frontierID || node.ID != frontierID {
		c.unknown = true
		return frontierReplacement{}
	}
	for _, id := range node.RemovedInputs {
		if i, ok := slices.BinarySearch(c.inputs, id); ok {
			c.inputs = slices.Delete(c.inputs, i, i+1)
		}
	}
	c.inputs = append(c.inputs, node.AddedInputs...)
	slices.Sort(c.inputs)
	c.inputs = slices.Compact(c.inputs)
	c.frontiers = append(c.frontiers, cloneFrontier(*node))
	c.frontierID = node.ID
	return c.replaceRetractedFrontier(node.ID)
}

// replaceRetractedFrontier settles a retracted fold's live-only frontier node
// once a record carrying its own node lands: the incoming node extends the
// same predecessor and IS durably carried, so it takes the retracted node's
// place in the chain — which must stay strictly linear — and inherits the live
// turns that referenced the retracted one, whose claimed coverage resolves
// through the incoming node instead.
func (c *conversationState) replaceRetractedFrontier(newID string) frontierReplacement {
	retracted := c.retractedFrontierID
	if retracted == "" || retracted == newID {
		return frontierReplacement{}
	}
	i := len(c.frontiers) - 2
	if i < 0 || c.frontiers[i].ID != retracted ||
		c.frontiers[i].BaseID != c.frontiers[len(c.frontiers)-1].BaseID {
		return frontierReplacement{}
	}
	c.frontiers = slices.Delete(c.frontiers, i, i+1)
	c.retractedFrontierID = ""
	return frontierReplacement{retracted: retracted, durable: newID}
}

// retainRetractedFrontier keeps node, the frontier node of a fold whose
// transcript commit was not recorded, as a live-only head of the chain. The
// frontier ID and the covered inputs stay as they were, so no later record
// chains onto a node a resume never finds, but the fold stands in memory and its
// live marker references the node for the folded inputs' coverage. A nil node
// changes nothing: a head an earlier fold retained is still referenced.
func (c *conversationState) retainRetractedFrontier(node *schema.ConversationFrontier) frontierReplacement {
	if node == nil {
		return frontierReplacement{}
	}
	c.revision++
	c.frontiers = append(c.frontiers, cloneFrontier(*node))
	replacement := c.replaceRetractedFrontier(node.ID)
	c.retractedFrontierID = node.ID
	return replacement
}

// retainRetractedFrontierLocked keeps node as a live-only frontier head and
// applies its reference replacement to retained history. Callers hold s.mu.
func (s *Session) retainRetractedFrontierLocked(node *schema.ConversationFrontier) {
	s.rewriteRetractedFrontierLocked(s.conversation.retainRetractedFrontier(node))
}

// ConversationProvenance samples only in-memory published state. A revision
// check prevents mixed admission cuts without nesting the session and journal
// locks or waiting for the filesystem serializer.
func (s *Session) ConversationProvenance() *appwire.ConversationProvenanceState {
	for {
		var journal mutationstore.Snapshot
		if s.clientMutations != nil {
			journal = s.clientMutations.Committed()
		}
		state := s.conversationSnapshot(journal)
		if s.clientMutations == nil {
			return state
		}
		if journal.ConversationRevision == s.clientMutations.Committed().ConversationRevision {
			return state
		}
	}
}

func (s *Session) conversationSnapshot(journal mutationstore.Snapshot) *appwire.ConversationProvenanceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversation.snapshotState(s.id, journal)
}

// snapshotState materializes the authoritative snapshot for sessionID from the
// in-memory state and immutable journal facts. Callers hold s.mu.
func (c *conversationState) snapshotState(sessionID string, journal mutationstore.Snapshot) *appwire.ConversationProvenanceState {
	if cached := c.snapshot; cached != nil && cached.Revision == c.revision+journal.ConversationRevision {
		return cached
	}
	state := &appwire.ConversationProvenanceState{Version: 1, Authoritative: !c.unknown, InstanceID: sessionID,
		Revision: c.revision + journal.ConversationRevision, ConsumedFrontierID: c.consumedFrontierID,
		AdmittedInputs: []string{}, RetiredInputs: []string{}, Frontiers: []appwire.ConversationFrontier{}}
	admitted := make(map[string]bool, len(c.admitted))
	retired := make(map[string]bool)
	for id := range c.admitted {
		admitted[id] = true
	}
	for _, entry := range journal.InputQueue {
		if len(journal.Journal[entry.ClientMutationID].ConversationInputIDs) == 0 {
			state.Authoritative = false
		}
	}
	for id, pending := range journal.PendingExecutions {
		if pending.Method != mutationstore.MethodSessionMessage && len(pending.Input) > 0 && len(journal.Journal[id].ConversationInputIDs) == 0 {
			state.Authoritative = false
		}
	}
	for _, record := range journal.Journal {
		if record.OperationState == mutationstore.OperationRejected || record.OperationState == mutationstore.OperationInFlight {
			continue
		}
		for _, id := range record.ConversationInputIDs {
			admitted[id] = true
			// Failed preparation and interruption can end an input before it
			// reaches canonical history. Only those terminal journal-only IDs
			// can no longer be consumed; recorded inputs still fence stale replies.
			unrecordedTerminal := record.OperationState == mutationstore.OperationTerminal &&
				(record.ExecutionState == "interrupted" || record.ExecutionState == "failed") && !c.admitted[id]
			if record.ExecutionState == "canceled" || unrecordedTerminal {
				retired[id] = true
			}
		}
	}
	for id := range admitted {
		state.AdmittedInputs = append(state.AdmittedInputs, id)
	}
	for id := range retired {
		state.RetiredInputs = append(state.RetiredInputs, id)
	}
	slices.Sort(state.AdmittedInputs)
	slices.Sort(state.RetiredInputs)
	for _, node := range c.frontiers {
		state.Frontiers = append(state.Frontiers, appwire.ConversationFrontier{ID: node.ID, BaseID: node.BaseID, AddedInputs: slices.Clone(node.AddedInputs), RemovedInputs: slices.Clone(node.RemovedInputs)})
	}
	c.snapshot = state
	return state
}

// verifyRestoredFrontier marks the restored frontier unknown when snapshot,
// taken by conversationSnapshot, cannot resolve it. Restore runs exclusively
// before publication, so this verification holds no lock.
func (c *conversationState) verifyRestoredFrontier(snapshot *appwire.ConversationProvenanceState) {
	if _, ok := appwire.ResolveConversationFrontier(snapshot, c.frontierID); !ok {
		c.unknown = true
		c.revision++
	}
}

// SetTranscriptPublishedFunc installs the completed-publication handoff and
// seeds it at one canonical boundary. The snapshot is immutable. fn may take
// only its owner's leaf lock, never call Session or enter a projection gate.
// The raw SetTranscriptRecordedFunc hook retains its append-lock contract.
func (s *Session) SetTranscriptPublishedFunc(fn func(int64, *appwire.ConversationProvenanceState)) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	s.mu.Lock()
	s.transcriptPublished = fn
	s.mu.Unlock()
	s.publishTranscriptLocked(s.TranscriptRecordedLength())
}

func (s *Session) publishTranscriptLocked(length int64) {
	s.mu.Lock()
	fn := s.transcriptPublished
	s.mu.Unlock()
	if fn != nil {
		fn(length, s.ConversationProvenance())
	}
	// The readable boundary now covers what was just recorded, so the recorded
	// executions may be announced (#6816).
	if wake, turnID, ok := s.announcements.advanceReadable(); ok {
		s.announceFrontier(wake, turnID)
	}
}

// TranscriptPublicationHooks binds publication and frontier registration to one
// producer lifetime. Recorded retains Writer.OnRecorded's leaf-lock contract.
// Published runs after adoption with the immutable snapshot and byte boundary.
// RegisterFrontier runs at attach, outside Session.mu. A nil register means no
// registration and no release. PublishFrontier and ReleaseFrontier retain this
// runtime's identity, so neither can alter a replacement's registration.
type TranscriptPublicationHooks struct {
	Recorded         func(transcript.Record)
	Published        func(int64, *appwire.ConversationProvenanceState)
	RegisterFrontier func(func() events.ExecutionFrontier)
	PublishFrontier  func(string)
	ReleaseFrontier  func()
}

// SetDescendantTranscriptPublicationFunc installs a factory invoked once per
// new or restored descendant, before its writer attaches. Each invocation
// binds fresh hooks, so a retired producer cannot publish into its replacement.
func (s *Session) SetDescendantTranscriptPublicationFunc(fn func(string) TranscriptPublicationHooks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.spawn.descendantPublication = fn
}

func (s *Session) bindDescendantTranscriptPublication() {
	if fn := s.cfg.spawn.descendantPublication; fn != nil {
		hooks := fn(s.id)
		s.transcriptRecorded, s.transcriptPublished = hooks.Recorded, hooks.Published
		if hooks.RegisterFrontier != nil {
			s.transcriptFrontier = transcriptFrontierBinding{hooks.RegisterFrontier, hooks.PublishFrontier, hooks.ReleaseFrontier}
		}
	}
}

func (s *Session) stageConversationInputs(turns []schema.Turn) {
	s.stageConversationInputsWithCoverage(turns, nil)
}

func (s *Session) stageConversationInputsWithCoverage(turns []schema.Turn, coverage map[string][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conversation.stageInputs(turns, coverage)
}

// stageInputs records the inputs the next provider attempt presents. Resolving
// a coverage reference from the live chain can mark the conversation unknown,
// which advances the snapshot revision once.
func (c *conversationState) stageInputs(turns []schema.Turn, coverage map[string][]string) {
	wasUnknown := c.unknown
	for _, turn := range turns {
		if turn.Kind.IsCompaction() && turn.ConversationCoverageRef == "" {
			c.unknown = true
		}
	}
	c.preparedInputs = c.inputsForTurns(turns, coverage)
	if c.unknown && !wasUnknown {
		c.revision++
	}
}

// snapshotCoverage pairs coverage with the copied history while both are
// protected by s.mu. A later fold can retire a frontier ID without changing
// what this request's copied turn presented.
func (c *conversationState) snapshotCoverage(turns []schema.Turn) map[string][]string {
	coverage := make(map[string][]string)
	for _, turn := range turns {
		id := turn.ConversationCoverageRef
		if id == "" {
			continue
		}
		if _, ok := coverage[id]; !ok {
			coverage[id] = c.resolveFrontier(id)
		}
	}
	return coverage
}

func (c *conversationState) inputsForTurns(turns []schema.Turn, coverage map[string][]string) []string {
	var ids []string
	for _, turn := range turns {
		ids = append(ids, turn.ConversationInputIDs...)
		if turn.ConversationCoverageRef != "" {
			covered, ok := coverage[turn.ConversationCoverageRef]
			if !ok {
				covered = c.resolveFrontier(turn.ConversationCoverageRef)
			}
			ids = append(ids, covered...)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (c *conversationState) resolveFrontier(id string) []string {
	var chain []schema.ConversationFrontier
	for i := len(c.frontiers) - 1; i >= 0 && id != ""; i-- {
		node := c.frontiers[i]
		if node.ID == id {
			chain = append(chain, node)
			id = node.BaseID
		}
	}
	if id != "" {
		c.unknown = true
		return nil
	}
	set := make(map[string]bool)
	for _, node := range slices.Backward(chain) {
		for _, input := range node.RemovedInputs {
			delete(set, input)
		}
		for _, input := range node.AddedInputs {
			set[input] = true
		}
	}
	ids := make([]string, 0, len(set))
	for input := range set {
		ids = append(ids, input)
	}
	slices.Sort(ids)
	return ids
}

func (s *Session) freezeConversationRequest() *conversationRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversation.freezeRequest(s.id)
}

func (c *conversationState) freezeRequest(sessionID string) *conversationRequest {
	return &conversationRequest{inputs: slices.Clone(c.preparedInputs), provenance: schema.ConversationOutputProvenance{
		Version: 1, InstanceID: sessionID, RunGeneration: c.generation,
		RequestID: identifier.MustNewTurnID(),
	}}
}

func (c *conversationState) delta(id string, ids []string) *schema.ConversationFrontier {
	if c.frontierID == "" || !slices.Equal(ids, c.inputs) {
		node := &schema.ConversationFrontier{ID: id, BaseID: c.frontierID}
		for _, id := range ids {
			if _, found := slices.BinarySearch(c.inputs, id); !found {
				node.AddedInputs = append(node.AddedInputs, id)
			}
		}
		for _, id := range c.inputs {
			if _, found := slices.BinarySearch(ids, id); !found {
				node.RemovedInputs = append(node.RemovedInputs, id)
			}
		}
		return node
	}
	return nil
}

// outputForRequest pairs a completed provider attempt with the current
// canonical frontier. Compaction may publish while the provider runs, so the
// delta is based on the current frontier but keeps exactly the inputs that
// attempt actually presented.
func (c *conversationState) outputForRequest(request *conversationRequest) (*schema.ConversationFrontier, *schema.ConversationOutputProvenance) {
	provenance := request.provenance
	provenance.FrontierID = c.frontierID
	node := c.delta(provenance.RequestID, request.inputs)
	if node != nil {
		provenance.FrontierID = node.ID
	}
	return node, &provenance
}

// foldTransition computes the frontier node and coverage reference a fold
// marker records for inputs no published turn still carries. It returns a nil
// node when the folded inputs already match the current canonical coverage, so
// the marker reuses the current frontier ID.
func (c *conversationState) foldTransition(before []string, published []schema.Turn) (*schema.ConversationFrontier, string) {
	retained := c.inputsForTurns(published, nil)
	var folded []string
	for _, id := range before {
		if _, ok := slices.BinarySearch(retained, id); !ok {
			folded = append(folded, id)
		}
	}
	node := c.delta(identifier.MustNewTurnID(), folded)
	if node != nil {
		return node, node.ID
	}
	return nil, c.frontierID
}

// beginRun starts a new execution's provenance generation and clears the
// previous execution's output provenance. Callers hold s.mu.
func (c *conversationState) beginRun() {
	c.generation++
	c.active = nil
}

func (s *Session) activeConversationProvenance() *schema.ConversationOutputProvenance {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversation.activeOutput()
}

func (c *conversationState) activeOutput() *schema.ConversationOutputProvenance {
	if c.active == nil {
		return nil
	}
	provenance := *c.active
	return &provenance
}

func (s *Session) conversationInputIDs(mutationID string) []string {
	if mutationID != "" {
		if s.clientMutations == nil {
			return nil
		}
		return s.clientMutations.ConversationInputIDs(mutationID)
	}
	return []string{identifier.MustNewTurnID()}
}
