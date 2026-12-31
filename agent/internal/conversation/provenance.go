package conversation

import (
	"slices"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// Request is private to one actual provider attempt. Its inputs
// come from the final presented history, not from later admission or appends.
type Request struct {
	provenance schema.ConversationOutputProvenance
	inputs     []string
}

type State struct {
	admitted           map[string]bool
	Unknown            bool
	consumedFrontierID string
	generation         uint64
	PreparedInputs     []string
	active             *schema.ConversationOutputProvenance
	FrontierID         string
	Inputs             []string
	frontiers          []schema.ConversationFrontier
	// RetractedFrontierID names a frontier node in frontiers whose durable
	// carrier was not recorded: a fold whose transcript commit was withheld
	// minted the node and keeps it in the chain — the in-memory fold's live
	// marker references it for the folded inputs' coverage — but the frontier
	// ID and covered inputs did not advance, so no later record chains onto it.
	// The next node a record actually carries takes its place in the chain and
	// inherits its live references (replaceRetractedFrontier). Empty on
	// every durable rebuild: a resume replays the pre-compaction transcript,
	// where the node never existed.
	RetractedFrontierID string
	revision            uint64
	snapshot            *appwire.ConversationProvenanceState
}

// FrontierReplacement names the retracted live-only frontier node a durable
// node superseded and the durable node that inherits its references. Session
// rewrites retained history turns whose coverage references still name it.
type FrontierReplacement struct {
	Retracted string
	Durable   string
}

// turnAffectsProvenance identifies records that require Session
// adoption before their byte boundary can be paired with a provenance snapshot.
// Fold copies retain their original coverage and do not create a new frontier.
func turnAffectsProvenance(turn schema.Turn) bool {
	return turn.OriginalOrdinal == nil && (len(turn.ConversationInputIDs) != 0 || turn.Kind == schema.TurnUserInput || turn.ConversationProvenance != nil || turn.ConversationCoverageRef != "")
}

// NoteTurn adopts one canonical recorded turn for sessionID. A record carrying
// a frontier node extends the chain and may settle a live-only retracted node.
func (c *State) NoteTurn(turn schema.Turn, sessionID string) FrontierReplacement {
	if !turnAffectsProvenance(turn) {
		return FrontierReplacement{}
	}
	c.revision++
	if c.admitted == nil {
		c.admitted = make(map[string]bool)
	}
	for _, id := range turn.ConversationInputIDs {
		c.admitted[id] = true
	}
	if turn.Kind == schema.TurnUserInput && len(turn.ConversationInputIDs) == 0 {
		c.Unknown = true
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
		return FrontierReplacement{}
	}
	node := turn.ConversationFrontier
	if node == nil {
		if frontierID != c.FrontierID {
			c.Unknown = true
		}
		return FrontierReplacement{}
	}
	if node.BaseID != c.FrontierID || node.ID != frontierID {
		c.Unknown = true
		return FrontierReplacement{}
	}
	for _, id := range node.RemovedInputs {
		if i, ok := slices.BinarySearch(c.Inputs, id); ok {
			c.Inputs = slices.Delete(c.Inputs, i, i+1)
		}
	}
	c.Inputs = append(c.Inputs, node.AddedInputs...)
	slices.Sort(c.Inputs)
	c.Inputs = slices.Compact(c.Inputs)
	c.frontiers = append(c.frontiers, *node)
	c.FrontierID = node.ID
	return c.replaceRetractedFrontier(node.ID)
}

// replaceRetractedFrontier settles a retracted fold's live-only frontier node
// once a record carrying its own node lands: the incoming node extends the
// same predecessor and IS durably carried, so it takes the retracted node's
// place in the chain — which must stay strictly linear — and inherits the live
// turns that referenced the retracted one, whose claimed coverage resolves
// through the incoming node instead.
func (c *State) replaceRetractedFrontier(newID string) FrontierReplacement {
	retracted := c.RetractedFrontierID
	if retracted == "" || retracted == newID {
		return FrontierReplacement{}
	}
	i := len(c.frontiers) - 2
	if i < 0 || c.frontiers[i].ID != retracted ||
		c.frontiers[i].BaseID != c.frontiers[len(c.frontiers)-1].BaseID {
		return FrontierReplacement{}
	}
	c.frontiers = slices.Delete(c.frontiers, i, i+1)
	c.RetractedFrontierID = ""
	return FrontierReplacement{Retracted: retracted, Durable: newID}
}

// RetainRetractedFrontier keeps node, the frontier node of a fold whose
// transcript commit was not recorded, as a live-only head of the chain. The
// frontier ID and the covered inputs stay as they were, so no later record
// chains onto a node a resume never finds, but the fold stands in memory and its
// live marker references the node for the folded inputs' coverage. A nil node
// changes nothing: a head an earlier fold retained is still referenced.
func (c *State) RetainRetractedFrontier(node *schema.ConversationFrontier) FrontierReplacement {
	if node == nil {
		return FrontierReplacement{}
	}
	c.revision++
	c.frontiers = append(c.frontiers, *node)
	replacement := c.replaceRetractedFrontier(node.ID)
	c.RetractedFrontierID = node.ID
	return replacement
}

// SnapshotState materializes the authoritative snapshot for sessionID from the
// in-memory state and immutable journal facts. Callers hold s.mu.
func (c *State) SnapshotState(sessionID string, journal mutationstore.Snapshot) *appwire.ConversationProvenanceState {
	if cached := c.snapshot; cached != nil && cached.Revision == c.revision+journal.ConversationRevision {
		return cached
	}
	state := &appwire.ConversationProvenanceState{Version: 1, Authoritative: !c.Unknown, InstanceID: sessionID,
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

// VerifyRestoredFrontier marks the restored frontier unknown when snapshot,
// taken by conversationSnapshot, cannot resolve it. Restore runs exclusively
// before publication, so this verification holds no lock.
func (c *State) VerifyRestoredFrontier(snapshot *appwire.ConversationProvenanceState) {
	if _, ok := appwire.ResolveConversationFrontier(snapshot, c.FrontierID); !ok {
		c.Unknown = true
		c.revision++
	}
}

// StageInputs records the inputs the next provider attempt presents. Resolving
// a coverage reference from the live chain can mark the conversation unknown,
// which advances the snapshot revision once.
func (c *State) StageInputs(turns []schema.Turn, coverage map[string][]string) {
	wasUnknown := c.Unknown
	for _, turn := range turns {
		if turn.Kind.IsCompaction() && turn.ConversationCoverageRef == "" {
			c.Unknown = true
		}
	}
	c.PreparedInputs = c.InputsForTurns(turns, coverage)
	if c.Unknown && !wasUnknown {
		c.revision++
	}
}

// SnapshotCoverage pairs coverage with the copied history while both are
// protected by s.mu. A later fold can retire a frontier ID without changing
// what this request's copied turn presented.
func (c *State) SnapshotCoverage(turns []schema.Turn) map[string][]string {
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

func (c *State) InputsForTurns(turns []schema.Turn, coverage map[string][]string) []string {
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

func (c *State) resolveFrontier(id string) []string {
	var chain []schema.ConversationFrontier
	for i := len(c.frontiers) - 1; i >= 0 && id != ""; i-- {
		node := c.frontiers[i]
		if node.ID == id {
			chain = append(chain, node)
			id = node.BaseID
		}
	}
	if id != "" {
		c.Unknown = true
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

func (c *State) FreezeRequest(sessionID string) *Request {
	return &Request{inputs: slices.Clone(c.PreparedInputs), provenance: schema.ConversationOutputProvenance{
		Version: 1, InstanceID: sessionID, RunGeneration: c.generation,
		RequestID: identifier.MustNewTurnID(),
	}}
}

func (c *State) delta(id string, ids []string) *schema.ConversationFrontier {
	if c.FrontierID == "" || !slices.Equal(ids, c.Inputs) {
		node := &schema.ConversationFrontier{ID: id, BaseID: c.FrontierID}
		for _, id := range ids {
			if _, found := slices.BinarySearch(c.Inputs, id); !found {
				node.AddedInputs = append(node.AddedInputs, id)
			}
		}
		for _, id := range c.Inputs {
			if _, found := slices.BinarySearch(ids, id); !found {
				node.RemovedInputs = append(node.RemovedInputs, id)
			}
		}
		return node
	}
	return nil
}

// OutputForRequest pairs a completed provider attempt with the current
// canonical frontier. Compaction may publish while the provider runs, so the
// delta is based on the current frontier but keeps exactly the inputs that
// attempt actually presented.
func (c *State) OutputForRequest(request *Request) (*schema.ConversationFrontier, *schema.ConversationOutputProvenance) {
	provenance := request.provenance
	provenance.FrontierID = c.FrontierID
	node := c.delta(provenance.RequestID, request.inputs)
	if node != nil {
		provenance.FrontierID = node.ID
	}
	return node, &provenance
}

// FoldTransition computes the frontier node and coverage reference a fold
// marker records for inputs no published turn still carries. It returns a nil
// node when the folded inputs already match the current canonical coverage, so
// the marker reuses the current frontier ID.
func (c *State) FoldTransition(before []string, published []schema.Turn) (*schema.ConversationFrontier, string) {
	retained := c.InputsForTurns(published, nil)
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
	return nil, c.FrontierID
}

// BeginRun starts a new execution's provenance generation and clears the
// previous execution's output provenance. Callers hold s.mu.
func (c *State) BeginRun() {
	c.generation++
	c.active = nil
}

func (c *State) ActiveOutput() *schema.ConversationOutputProvenance {
	if c.active == nil {
		return nil
	}
	provenance := *c.active
	return &provenance
}
