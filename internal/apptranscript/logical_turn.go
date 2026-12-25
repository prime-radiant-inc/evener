package apptranscript

import (
	"encoding/json"
	"slices"
	"sort"

	"primeradiant.com/evener/agent/argrepair"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// Logical-turn grouping.
//
// The live snapshot allocates ONE entry ordinal per logical turn and numbers
// that turn's items across the whole turn (appTurnSnapshot semantics), but a
// session persists each logical turn as SEVERAL transcript entries: the user
// input, then assistant, tool-call, and tool-result entries as the turn runs.
// Re-projecting those entries one-per-turn drifts the file keys away from the
// live keys — a live-rendered item then changes identity on reload and the
// frontend, which reconciles by transcriptKey, duplicates it (PR #822 F3).
//
// The grouping rule reproduces the live allocation from the file alone:
//
//   - USER_INPUT and typed goal-continuation STEERING open a logical turn.
//     Ordinary STEERING follows its explicit OwningTurnID when present;
//     otherwise it joins the open turn because live steering attaches there.
//   - CONTINUATIONS extend the open logical turn: ASSISTANT, TOOL,
//     TOOL_RESULTS, and TURN_FAILURE (a failure closes nothing — the daemon
//     may retry after a failure, and grouping it into the opener's turn keeps
//     StampTurnFailure applied to that turn). A continuation with no open
//     group (a transcript that starts mid-turn) starts its own group.
//   - Every other kind (SYSTEM, ENVIRONMENT, CHECKPOINT, SUMMARY,
//     MODEL_SWITCH, HOOK_COMPLETED, ATTENTION_RESOLUTION) is its own logical
//     turn, grouped with nothing, and CLOSES the open group. This matches live
//     gap-turn semantics.
//
// Turn ids are exact for client-mutation and goal turns (the opener's persisted
// StableTurnID or its entry-index fallback) and stable-but-not-live-identical
// for other daemon-minted turns.

// opensLogicalTurn distinguishes top-level goal input from ordinary steering.
func opensLogicalTurn(kind schema.TurnKind, goalContinuation bool) bool {
	return kind == schema.TurnUserInput || kind == schema.TurnSteering && goalContinuation
}

// continuesLogicalTurn reports whether a turn kind extends the open logical
// turn (the entry the group's opener started).
func continuesLogicalTurn(kind schema.TurnKind) bool {
	switch kind {
	case schema.TurnAssistant, schema.TurnTool, schema.TurnToolResults, schema.TurnFailure, schema.TurnSteering:
		return true
	default:
		return false
	}
}

// groupedTurn is one logical turn: the group's first entry's identity plus
// every projected item of the group, in arrival order, before call-id merge.
type groupedTurn struct {
	// turnID is the logical turn's id: the group's first entry's
	// persistedTurnID.
	turnID string
	// stamped is true when the group was opened by an identity-format
	// entry's own TurnID rather than by the legacy kind-and-owner rules.
	stamped bool
	// entries are the group's decoded entries in arrival order, including
	// entries whose projector emitted no items (they still carry stamps).
	entries []schema.Turn
	// entryIndexes is each entry's global 1-based index, parallel to entries,
	// so the walk can consult an entry by its position in the file.
	entryIndexes []int
	// items are the group's projected items in arrival order, before merge.
	items []appwire.ThreadItem
	// itemEntries is each item's originating entry's global index, parallel to
	// items. A result settles the call of the LATEST assistant entry that
	// announced it, which needs both the entry a call was announced in and the
	// entry a result was recorded in.
	itemEntries []int
}

// logicalTurnAccumulator buffers entries across a scan and emits grouped
// logical turns. It is the two-phase engine of the full read
// (ItemTurnsFromFile/itemTurnsFromEntries): entries are appended in file order,
// then groupedAppTurns produces the logical turns. The bounded index build
// mirrors this state machine over persisted records
// (TurnKind/GroupItems/GroupCalls) so both paths agree by construction.
type logicalTurnAccumulator struct {
	turns   []groupedTurn
	grouper TurnGrouper
	// stampedStatus holds, per stamped turn id, the completion state the
	// file's transcript-only completion and reopen records fold in file order,
	// the same fold the index makes: a completion sets the status and its
	// duration and completion time, a reopen clears them to in progress, and
	// the last record wins. They join no group, but the state belongs to the
	// turn they name.
	stampedStatus map[string]stampedState
	// stampedFailure holds, per stamped turn id, the file's latest
	// TURN_FAILURE entry. The index keeps one diagnostic per execution, so a
	// failed stamped turn reports it on every visible fragment, not only on
	// the fragment whose entries carry it.
	stampedFailure map[string]schema.Turn
	// stampedKind holds, per stamped turn id, the span kind its opener
	// recorded. The opener can be a transcript-only record (a gap's notice),
	// which joins no group, so the group's own first entry may carry no kind;
	// the index still classifies the turn by its opener (build.go's
	// turnKindOf).
	stampedKind map[string]schema.TurnSpanKind
	// stampedRunEndAt holds, per stamped turn id, the entry indexes in file
	// order of the records that end a run of the execution: its completions,
	// and its reopens, which follow a run whose completion a crash may have
	// cut off. The end of a run interrupts every call the turn announced
	// before it and left unanswered (build.go's interruptAwaitedCalls).
	stampedRunEndAt map[string][]int
	// opened holds the stamped turn ids whose first entry was read.
	opened map[string]bool
	// waitEndedAt is the entry index of the latest entry that ended the wait
	// for the results of the calls before it (EndsWaitForResults).
	waitEndedAt int
}

// stampedState is one stamped turn's folded completion state: the status the
// file's completion and reopen records give it, and the completion figures the
// index keeps alongside the status (build.go's stampFold).
type stampedState struct {
	status string
	// hasCompletion is true once a completion recorded an end cap. A
	// completion with a zero duration still sets it, so the duration survives
	// as a zero rather than being dropped.
	hasCompletion bool
	durationMS    int64
	// completedAt is the recorded completion time in Unix milliseconds, or
	// zero when the record carried none.
	completedAt int64
}

// foldStampedStatus folds a transcript-only TURN_COMPLETION or TURN_REOPEN
// into its stamped turn's completion state, in file order. Only an
// identity-format record carries a turn id to fold the state into.
func (a *logicalTurnAccumulator) foldStampedStatus(turn *schema.Turn) {
	if turn.Format != schema.TurnFormatIdentity || turn.TurnID == "" {
		return
	}
	var state stampedState
	switch turn.Kind {
	case schema.TurnCompletion:
		state.status = appwire.TurnStatusCompleted
		state.hasCompletion = true
		if turn.Completion != nil {
			switch turn.Completion.Status {
			case schema.TurnFailed:
				state.status = appwire.TurnStatusFailed
			case schema.TurnInterrupted:
				state.status = appwire.TurnStatusInterrupted
			}
			state.durationMS = turn.Completion.DurationMS
			if !turn.Completion.CompletedAt.IsZero() {
				state.completedAt = turn.Completion.CompletedAt.UnixMilli()
			}
		}
	case schema.TurnReopen:
		state.status = appwire.TurnStatusInProgress
	default:
		return
	}
	if a.stampedStatus == nil {
		a.stampedStatus = map[string]stampedState{}
	}
	a.stampedStatus[turn.TurnID] = state
}

// foldStampedFailure records the file's latest TURN_FAILURE for a stamped
// turn. The index overwrites one diagnostic per execution in entry order
// (build.go's stampFold), and window.go surfaces it only while the folded
// status is failed.
func (a *logicalTurnAccumulator) foldStampedFailure(turn *schema.Turn) {
	if turn.Kind != schema.TurnFailure || turn.Format != schema.TurnFormatIdentity || turn.TurnID == "" {
		return
	}
	if a.stampedFailure == nil {
		a.stampedFailure = map[string]schema.Turn{}
	}
	a.stampedFailure[turn.TurnID] = *turn
}

// stampedExecution reports whether a stamped turn is an execution. The index
// opens every identity span as an execution unless its opener records a
// prelude, gap or delivery (build.go's turnKindOf), and only an execution
// starts in progress.
func (a *logicalTurnAccumulator) stampedExecution(turnID string) bool {
	switch a.stampedKind[turnID] {
	case schema.TurnSpanGap, schema.TurnSpanDelivery, schema.TurnSpanPrelude:
		return false
	}
	return true
}

// TurnGrouper applies the logical-turn grouping rule to entries in file order.
// Its zero value is the state before the first entry.
//
// A matching stamp extends only the current stamped run, and projection
// associates a turn's separate runs by its id. The transcript index restores
// just Open and TurnID (index.go's Open/OpenTurnID) because it calls Place for
// legacy entries only.
type TurnGrouper struct {
	// Open reports whether continuations join the latest group.
	Open bool
	// TurnID is the latest group's turn id.
	TurnID string
	// Stamped reports whether the latest group was opened by an
	// identity-format entry. A stamped entry joins a group by its id, but ONLY
	// a group that is itself stamped: the index gives an identity entry its own
	// summary regardless of the legacy group before it (build.go's
	// applyIdentity resets the grouper), so an id shared with a legacy group
	// must not make the two one turn (#1166 review).
	Stamped bool
}

// Place reports the turn the entry belongs to and whether it starts a new
// logical turn. entryIndex is the entry's 1-based index (its ordinal + 1).
func (g *TurnGrouper) Place(entry *schema.Turn, entryIndex int) (turnID string, newTurn bool) {
	if entry.Format == schema.TurnFormatIdentity && entry.TurnID != "" {
		// A stamp extends the current run only if the run is stamped with
		// the same turn ID. Projection associates separate runs by turn ID.
		// The whole-file scanner skips TURN_REOPEN before grouping.
		if g.TurnID == entry.TurnID && g.Stamped {
			g.Open = false
			return g.TurnID, false
		}
		g.TurnID, g.Open, g.Stamped = entry.TurnID, false, true
		return g.TurnID, true
	}
	kind, owner := entry.Kind, entry.OwningTurnID
	switch {
	case opensLogicalTurn(kind, entry.GoalContinuation != nil):
		g.TurnID, g.Open, g.Stamped = persistedTurnID(*entry, entryIndex), true, false
		return g.TurnID, true
	case kind == schema.TurnSteering && owner != "":
		if g.Open && g.TurnID == owner {
			return g.TurnID, false
		}
		g.TurnID, g.Open, g.Stamped = owner, true, false
		return g.TurnID, true
	case continuesLogicalTurn(kind) && g.Open:
		return g.TurnID, false
	default:
		// Standalone kind, or a continuation with no open group: its own
		// group. A standalone closes it; a stray continuation stays open for
		// later continuations.
		g.TurnID, g.Open, g.Stamped = persistedTurnID(*entry, entryIndex), continuesLogicalTurn(kind), false
		return g.TurnID, true
	}
}

// appendEntry buffers one scanned entry with its projected items (which may
// be empty: the entry still carries failure/usage/timestamp stamps into its
// group).
func (a *logicalTurnAccumulator) appendEntry(entry schema.Turn, entryIndex int, items []appwire.ThreadItem) {
	if turnID, newTurn := a.grouper.Place(&entry, entryIndex); newTurn {
		a.turns = append(a.turns, groupedTurn{turnID: turnID, stamped: entry.Format == schema.TurnFormatIdentity && entry.TurnID != ""})
	}
	last := &a.turns[len(a.turns)-1]
	last.entries = append(last.entries, entry)
	last.entryIndexes = append(last.entryIndexes, entryIndex)
	if len(items) > 0 {
		last.items = append(last.items, items...)
		for range items {
			last.itemEntries = append(last.itemEntries, entryIndex)
		}
	}
}

// settleEarlier moves the leading items that name the turn of a group before
// turnID's (see SettlingUnpaired) to the end of that turn's latest group, and
// returns the rest.
func (a *logicalTurnAccumulator) settleEarlier(items []appwire.ThreadItem, turnID string) []appwire.ThreadItem {
	for len(items) > 0 && items[0].TurnID != turnID {
		at := len(a.turns) - 1
		for at >= 0 && a.turns[at].turnID != items[0].TurnID {
			at--
		}
		if at < 0 {
			break
		}
		group := &a.turns[at]
		group.items = append(group.items, items[0])
		group.itemEntries = append(group.itemEntries, group.entryIndexes[len(group.entryIndexes)-1])
		items = items[1:]
	}
	return items
}

// appendProjectedEntry projects one entry through the EntryProjector under
// its logical-turn id (the group's turn id, matching the bounded read's
// group.turnID and the live projector's activeTurnID) and buffers the
// result for grouping. Using the group's turn id — not the per-entry
// persistedTurnID — keeps LastAssistantTurnID consistent across entries
// in the same logical turn, so the healed-communicate echo check scopes
// correctly on the full read (where per-entry IDs differ within a group).
func appendProjectedEntry(acc *logicalTurnAccumulator, project EntryProjector, turn schema.Turn, entryIndex int) {
	if turn.OriginalOrdinal != nil {
		// A compaction fold copy is model history for resume; its original
		// already projects and already contributes its usage, so buffering the
		// copy would double a turn's usage (and a session's derived total). It
		// joins no group, matching the reference projector and the index, and
		// it must not re-fold a status or failure the original already folded.
		return
	}
	// A span records its kind on its opener, and the opener can be a
	// transcript-only record that joins no group; keep it for the group the
	// span's later entries open. Fold copies are history for resume and are
	// skipped above, like the index skips them.
	if turn.Format == schema.TurnFormatIdentity && turn.TurnID != "" && turn.TurnKind != "" {
		if acc.stampedKind == nil {
			acc.stampedKind = map[string]schema.TurnSpanKind{}
		}
		if _, ok := acc.stampedKind[turn.TurnID]; !ok {
			acc.stampedKind[turn.TurnID] = turn.TurnKind
		}
	}
	identity := turn.Format == schema.TurnFormatIdentity
	if (!identity || !acc.opened[turn.TurnID]) && EndsWaitForResults(&turn) {
		acc.waitEndedAt = entryIndex
	}
	if identity {
		if acc.opened == nil {
			acc.opened = map[string]bool{}
		}
		acc.opened[turn.TurnID] = true
	}
	if turn.Kind.TranscriptOnly() {
		// Written for the history projection phase 3 introduces. Today's
		// projection passes over it as an item: it joins no group and closes
		// none, though its line still takes an entry index. A visible record
		// still names its turn's item — the index lists a COMMUNICATE delivery
		// and a NOTICE there — so project it and attach what it shows to the
		// turn it names. A completion or reopen names its turn's status.
		if project != nil && turn.TurnID != "" {
			items := acc.settleEarlier(project(turn, turn.TurnID, entryIndex), turn.TurnID)
			for i := len(acc.turns) - 1; i >= 0; i-- {
				if acc.turns[i].turnID != turn.TurnID {
					continue
				}
				if len(items) > 0 {
					acc.turns[i].items = append(acc.turns[i].items, items...)
					for range items {
						acc.turns[i].itemEntries = append(acc.turns[i].itemEntries, entryIndex)
					}
				}
				break
			}
		}
		if (turn.Kind == schema.TurnCompletion || turn.Kind == schema.TurnReopen) && turn.Format == schema.TurnFormatIdentity && turn.TurnID != "" {
			if acc.stampedRunEndAt == nil {
				acc.stampedRunEndAt = map[string][]int{}
			}
			acc.stampedRunEndAt[turn.TurnID] = append(acc.stampedRunEndAt[turn.TurnID], entryIndex)
		}
		acc.foldStampedStatus(&turn)
		return
	}
	acc.foldStampedFailure(&turn)
	// Project under the id of the group appendEntry will buffer the entry
	// into: the same grouping decision, made on a copy so appendEntry still
	// places the entry itself. A steering opener takes its own group's id,
	// not the previously open group's (#2432).
	probe := acc.grouper
	turnID, _ := probe.Place(&turn, entryIndex)
	var items []appwire.ThreadItem
	if project != nil {
		items = acc.settleEarlier(project(turn, turnID, entryIndex), turnID)
	}
	acc.appendEntry(turn, entryIndex, items)
}

// settleLegacyCalls settles the calls of the legacy groups across them, as the
// index does (build.go's legacyCalls). A result of a later group than its call
// moves to the latest call of its id that still misses one, which it completes.
// A call left without a result was interrupted once the session moved on; until
// then a daemon that writes such entries may still be running it.
func (a *logicalTurnAccumulator) settleLegacyCalls() {
	// legacyCall is a call without a result so far: the group, the item in it
	// and the entry that announced it last.
	type legacyCall struct {
		id                 string
		group, item, entry int
	}
	var unanswered []legacyCall
	shown := map[string]bool{} // the call ids with an item in the group
	for g := range a.turns {
		group := &a.turns[g]
		if group.stamped {
			continue
		}
		clear(shown)
		items, itemEntries := group.items[:0], group.itemEntries[:0]
		for j, item := range group.items {
			entry := group.itemEntries[j]
			if MergesByCallID(item) {
				isResult := group.holdsResults(entry)
				at := -1
				for k, call := range unanswered {
					if call.id == item.CallID && (call.group == g || isResult && !shown[item.CallID]) {
						at = k
					}
				}
				if at >= 0 {
					call := unanswered[at]
					unanswered = slices.Delete(unanswered, at, at+1)
					if call.group != g {
						// mergeGroupedItems folds it into its call's item.
						earlier := &a.turns[call.group]
						earlier.items, earlier.itemEntries = append(earlier.items, item), append(earlier.itemEntries, entry)
						continue
					}
				}
				shown[item.CallID] = true
				if !isResult {
					unanswered = append(unanswered, legacyCall{id: item.CallID, group: g, item: len(items), entry: entry})
				}
			}
			items, itemEntries = append(items, item), append(itemEntries, entry)
		}
		group.items, group.itemEntries = items, itemEntries
	}
	for _, call := range unanswered {
		if call.entry < a.waitEndedAt {
			a.turns[call.group].items[call.item].Status = appwire.TurnStatusInterrupted
		}
	}
}

// holdsResults reports whether the group's entry at entryIndex records tool
// results.
func (g *groupedTurn) holdsResults(entryIndex int) bool {
	at, ok := slices.BinarySearch(g.entryIndexes, entryIndex)
	return ok && (g.entries[at].Kind == schema.TurnTool || g.entries[at].Kind == schema.TurnToolResults)
}

// groupedAppTurnProjection flushes the accumulator into AppWire turns under
// the logical-turn ordinals: with no prelude the first group is entry ordinal
// 0; a prelude turn occupies ordinal 0 and shifts every group by one. Every
// group consumes an ordinal even when it emits no visible turn, matching the
// live snapshot's turn-start allocation.
//
// Items get their Position/TranscriptKey here — the full item read, the
// bounded readers, and the item-window path must all agree on these keys (PR
// #822 F3).
func groupedAppTurnProjection(acc *logicalTurnAccumulator, header transcript.Header, launchPrompt string) (ItemTurnProjection, error) {
	turns := []appwire.Turn{}
	entryOrdinal := uint64(0)
	var prelude *appwire.Turn
	if p := PreludeTurn(header, launchPrompt); p != nil {
		positioned, err := positionPreludeItems(p.Items)
		if err != nil {
			return ItemTurnProjection{}, err
		}
		p.Items = positioned
		prelude = p
		entryOrdinal = 1
	}
	acc.settleLegacyCalls()
	// runsByTurn are, per stamped turn id, the groups the file recorded under
	// it, in file order. A RUN is a window onto the turn, not a turn: a
	// standalone delivery can land between two runs of one execution, and both
	// the call-id merge and the turn's metadata belong to the turn, not to the
	// window (#1166 review).
	runsByTurn := map[string][]int{}
	for i := range acc.turns {
		if group := &acc.turns[i]; group.stamped {
			runsByTurn[group.turnID] = append(runsByTurn[group.turnID], i)
		}
	}
	runItems := make(map[string]map[int][]appwire.ThreadItem, len(runsByTurn))
	runStamps := make(map[string]executionStamp, len(runsByTurn))
	for turnID, runs := range runsByTurn {
		runItems[turnID] = executionItems(acc, turnID, runs, acc.turns)
		runStamps[turnID] = stampOfRuns(runs, acc.turns)
	}
	// visibleRuns are, per stamped turn id, the runs that still emit items
	// AFTER the turn-wide merge: a run whose items all settled into an earlier
	// one is not a fragment, so its neighbour must not claim a continuation it
	// does not have. A stamped turn the file records in more than one visible
	// run must say so — each is a FRAGMENT of one turn, not a whole turn of its
	// own, or a client keyed by turn id holds two complete turns the index
	// reports as one (#1166).
	//
	// The list is in FILE order and the fragment block below reads it by
	// position: both properties are load-bearing.
	visibleRuns := map[string][]int{}
	for turnID, runs := range runsByTurn {
		for _, run := range runs {
			if len(runItems[turnID][run]) > 0 {
				visibleRuns[turnID] = append(visibleRuns[turnID], run)
			}
		}
	}
	emittedAny := false
	preludeEmitted := false
	// headerStandalone is true once the header was emitted WITHOUT merging
	// into a leading prelude run. It is then its own visible fragment of the
	// prelude turn, and the runs after it must count it as one.
	headerStandalone := false
	for i := range acc.turns {
		group := &acc.turns[i]
		groupOrdinal := entryOrdinal
		entryOrdinal++
		// A stamped run's items are the turn's, already merged across every run
		// of it; a legacy group's are its own.
		var items []appwire.ThreadItem
		if group.stamped {
			items = runItems[group.turnID][i]
		} else {
			items = mergeGroupedItems(group.items)
		}
		if len(items) == 0 {
			continue
		}
		// Every item of the logical turn carries the turn's id — the
		// per-entry EntryProjector contract let a continuation entry answer
		// under its own fallback id, which the live model never does.
		for j := range items {
			items[j].TurnID = group.turnID
		}
		positioned, err := positionProjectedItemsAt(items, group.turnID, groupOrdinal)
		if err != nil {
			return ItemTurnProjection{}, err
		}
		turn := appwire.Turn{ID: group.turnID, Items: positioned, ItemsView: appwire.TurnItemsViewFull, Status: appwire.TurnStatusCompleted}
		if group.stamped {
			// The turn's start and usage are the EXECUTION's, so every fragment
			// reports the same whole-turn figures. A fragment that reported only
			// its own run left a client reconciling turn metadata by id with the
			// later fragment's partial total, and the saved turn underreported
			// tokens and cost against the index (#1166 review).
			runStamps[group.turnID].apply(&turn)
			if acc.stampedExecution(group.turnID) {
				// A stamped execution's status comes only from its completion
				// and reopen records: the index opens it at in progress and
				// leaves it there until one arrives, so a bare TURN_FAILURE is
				// only a diagnostic for a later failed completion, not a
				// terminal state. The index surfaces the failure diagnostic
				// only while the folded status is failed.
				turn.Status = appwire.TurnStatusInProgress
				turn.Error = nil
				if state, ok := acc.stampedStatus[group.turnID]; ok {
					turn.Status = state.status
					if state.hasCompletion {
						turn.DurationMS = &state.durationMS
						if state.completedAt != 0 {
							turn.CompletedAt = &state.completedAt
						}
					}
					if state.status == appwire.TurnStatusFailed {
						if failure, ok := acc.stampedFailure[group.turnID]; ok {
							StampTurnFailure(&turn, failure)
						}
					}
				}
			} else {
				// Only a legacy turn latches a failure or an interrupted
				// steering marker; a stamped gap, prelude or delivery is
				// completed, and a completion record never ends one.
				turn.Status = appwire.TurnStatusCompleted
				turn.Error = nil
			}
		} else {
			StampGroupedTurn(&turn, group.entries)
		}
		if prelude != nil && !preludeEmitted {
			// The header's items and a LEADING prelude run are ONE turn: the
			// writer stamps a fresh transcript's pre-execution entries with
			// the same id the header content is projected under. They merge
			// only when the prelude run is the first thing the read emits;
			// otherwise the header stands alone at position 0.
			if group.turnID == appwire.SystemPreludeTurnID && !emittedAny {
				merged := make([]appwire.ThreadItem, 0, len(prelude.Items)+len(turn.Items))
				merged = append(merged, prelude.Items...)
				turn.Items = append(merged, turn.Items...)
				preludeEmitted = true
			} else {
				// The header stands alone at position 0, but a stamped run of
				// the prelude turn still follows it: the prompt and that run
				// are two fragments of ONE turn. Emitted as a whole turn the
				// header claimed the prelude ended, so a client keyed by turn
				// id saw two "turn_system" turns where the index keeps one.
				if len(visibleRuns[appwire.SystemPreludeTurnID]) > 0 {
					prelude.ItemsView = appwire.TurnItemsViewFragment
					prelude.HasLaterItems = true
					prelude.HasEarlierItems = false
				}
				turns = append(turns, *prelude)
				preludeEmitted = true
				headerStandalone = true
			}
		}
		// Every visible run of a turn the file records in more than one span is
		// a FRAGMENT, and the flags come from the runs that still have items:
		// an itemless run is not a boundary, so its neighbour must not claim a
		// continuation it does not have. A turn the file records in one span
		// keeps "full".
		//
		// A header emitted on its own is one of those visible fragments: the
		// prompt and the stamped prelude items are ONE turn, so a run that
		// follows the header has an earlier fragment even when it is the only
		// stamped run of its id.
		if runs := visibleRuns[group.turnID]; group.stamped {
			// This run emits items, so it is in runs.
			first, last := i != runs[0], i != runs[len(runs)-1]
			visible, earlier := len(runs), first
			if headerStandalone && group.turnID == appwire.SystemPreludeTurnID {
				visible++
				earlier = true
			}
			if visible > 1 {
				turn.ItemsView = appwire.TurnItemsViewFragment
				turn.HasEarlierItems = earlier
				turn.HasLaterItems = last
			}
		}
		turns = append(turns, turn)
		emittedAny = true
	}
	if prelude != nil && !preludeEmitted {
		// No visible run claimed the prelude id: the header items are the turn.
		turns = append([]appwire.Turn{*prelude}, turns...)
	}
	return ItemTurnProjection{Turns: turns, NextEntry: entryOrdinal}, nil
}

// executionStamp is one stamped turn's whole-turn metadata: the earliest
// recorded start and the usage summed across every run of it.
type executionStamp struct {
	startedAt *int64
	usage     llm.Usage
}

// apply writes the turn's whole-turn metadata onto one of its fragments.
func (s executionStamp) apply(turn *appwire.Turn) {
	turn.StartedAt = s.startedAt
	if u := appwire.EvenerUsageFromLLM(s.usage); u != nil {
		turn.Usage = u
	}
}

// stampOfRuns folds the whole-turn metadata of one stamped turn from every run
// of it, in file order.
func stampOfRuns(runs []int, groups []groupedTurn) executionStamp {
	var stamp executionStamp
	for _, run := range runs {
		for _, entry := range groups[run].entries {
			if stamp.startedAt == nil && !entry.Timestamp.IsZero() {
				ms := entry.Timestamp.UnixMilli()
				stamp.startedAt = &ms
			}
			stamp.usage = stamp.usage.Add(entry.Usage)
		}
	}
	return stamp
}

// executionItems settles one stamped turn's items ACROSS its runs and returns,
// per run, the items that run emits.
//
// The unit is the turn, not the run, and the unit of a CALL is the assistant
// entry that announced it, not the call id: a provider may reuse a call id in a
// later round, and the index keeps those as two calls. A result settles the
// announcement of its call in the LATEST assistant entry at or before the
// result's own entry — build.go's applyResults matches against the turn's
// awaiting entry — so a delivery between an announcement and its result leaves
// the match intact, and a reused id across a delivery keeps both rows.
func executionItems(acc *logicalTurnAccumulator, turnID string, runs []int, groups []groupedTurn) map[int][]appwire.ThreadItem {
	// announcement is one item that OPENED a call: where it sits, and the entry
	// that announced it.
	type announcement struct {
		run, at, entry int
	}
	// entryKind is, per entry index, its kind: the index decides what a result
	// is from the entry's KIND (build.go's applyResults runs for TOOL_RESULTS
	// and TOOL entries, never for an announcement), not from the item's status,
	// so this asks the same question.
	entryKind := map[int]schema.TurnKind{}
	for _, run := range runs {
		for k, entryIndex := range groups[run].entryIndexes {
			if k < len(groups[run].entries) {
				entryKind[entryIndex] = groups[run].entries[k].Kind
			}
		}
	}
	isResult := func(entryIndex int) bool {
		kind := entryKind[entryIndex]
		return kind == schema.TurnToolResults || kind == schema.TurnTool
	}
	// announcingRounds is, per entry index, whether that entry announced any
	// tool call at all and the round it recorded. A call can be announced and
	// still project no row — a communicate call renders only when its result
	// arrives — so the ROW a result may settle is decided by the entry, not by
	// which rows exist. The round rides along because a projector that does not
	// apply the identity read model leaves it off the item, while the entry that
	// announced the call still recorded it.
	announcingRounds := map[int]string{}
	for _, run := range runs {
		for k, entryIndex := range groups[run].entryIndexes {
			if k >= len(groups[run].entries) || isResult(entryIndex) {
				continue
			}
			for _, part := range groups[run].entries[k].Message.Content {
				if part.Kind == llm.ContentToolCall && part.ToolCall != nil {
					announcingRounds[entryIndex] = groups[run].entries[k].RoundID
					break
				}
			}
		}
	}

	out := make(map[int][]appwire.ThreadItem, len(runs))
	announcements := map[string][]announcement{}
	// settled marks the result items that merged into an announcement, by their
	// position in the run's own item list, so they are dropped at the end
	// without shifting any index that was already recorded.
	settled := map[[2]int]bool{}
	// answered marks the announcement rows a result merged into, so the
	// completion that ends the execution leaves them alone.
	answered := map[[2]int]bool{}
	// cutOff marks the announcement rows whose run ended before any result.
	cutOff := map[[2]int]bool{}
	for _, run := range runs {
		out[run] = make([]appwire.ThreadItem, 0, len(groups[run].items))
		for j, item := range groups[run].items {
			entry := groups[run].itemEntries[j]
			if MergesByCallID(item) && !isResult(entry) {
				announcements[item.CallID] = append(announcements[item.CallID], announcement{run: run, at: len(out[run]), entry: entry})
			}
			out[run] = append(out[run], item)
		}
	}
	// A result settles the announcement it answers: the latest ASSISTANT entry
	// at or before the result's own entry that announced a tool call, which is
	// how build.go's applyResults picks the turn's awaiting entry. That entry
	// may sit in an EARLIER run, which is exactly how a delivery between a call
	// and its result leaves one settled row rather than two. A reused call id
	// keeps both rows, each settled by the result that answers it.
	//
	// The row must belong to the SAME entry. When that entry announced the call
	// but projected no row for it — a rejected communicate renders only its
	// result — there is nothing to settle into, and folding the result into an
	// earlier row of the same call id would delete that row and move the
	// rejection ahead of the delivery. The result then keeps its own position.
	announcing := make([]int, 0, len(announcingRounds))
	for entryIndex := range announcingRounds {
		announcing = append(announcing, entryIndex)
	}
	slices.Sort(announcing)
	for _, run := range runs {
		for j, item := range groups[run].items {
			entry := groups[run].itemEntries[j]
			if !MergesByCallID(item) || !isResult(entry) {
				continue
			}
			latest := sort.Search(len(announcing), func(k int) bool { return announcing[k] > entry })
			if latest == 0 {
				continue // no announcement at or before this result
			}
			calls := announcements[item.CallID]
			at := sort.Search(len(calls), func(k int) bool { return calls[k].entry > announcing[latest-1] })
			if at == 0 || calls[at-1].entry != announcing[latest-1] {
				continue // that entry opened no row for this call: keep the position
			}
			target := calls[at-1]
			// The index addresses a call by its first content part in the
			// announcing entry, so a duplicated id settles that row.
			for k := at - 1; k > 0 && calls[k-1].entry == calls[k].entry; k-- {
				target = calls[k-1]
			}
			// Keep the opener's item and round identity while merging the
			// result's payload and status. The merge derives conversation
			// provenance from the incoming item ID. The projected opener may
			// carry no round (a projector that does not apply the identity read
			// model leaves it off), and the round the entry recorded is still
			// the identity a client reconciles by.
			opener := out[target.run][target.at]
			round := opener.RoundID
			if round == "" {
				round = announcingRounds[target.entry]
			}
			item.ID, item.RoundID = opener.ID, round
			merged := MergeThreadItems(opener, item)
			merged.TurnID = opener.TurnID
			row := [2]int{target.run, target.at}
			// A result recorded once the call's run had ended says why the
			// call has no outcome of its own. It does not change how it ended.
			if !answered[row] && slices.ContainsFunc(acc.stampedRunEndAt[turnID], func(endAt int) bool { return target.entry < endAt && endAt < entry }) {
				cutOff[row] = true
			}
			if cutOff[row] {
				merged.Status = appwire.TurnStatusInterrupted
			}
			out[target.run][target.at] = merged
			settled[[2]int{run, j}] = true
			answered[row] = true
		}
	}
	// A completion and a reopen each end a run for the calls it left
	// unanswered, whichever entry announced them (build.go's
	// interruptAwaitedCalls). A call announced after the last of them still
	// runs.
	if ends := acc.stampedRunEndAt[turnID]; len(ends) > 0 {
		for _, calls := range announcements {
			for _, call := range calls {
				if call.entry < ends[len(ends)-1] && !answered[[2]int{call.run, call.at}] {
					out[call.run][call.at].Status = appwire.TurnStatusInterrupted
				}
			}
		}
	}
	for _, run := range runs {
		if len(settled) == 0 {
			break
		}
		kept := make([]appwire.ThreadItem, 0, len(out[run]))
		for j := range out[run] {
			if settled[[2]int{run, j}] {
				continue
			}
			kept = append(kept, out[run][j])
		}
		out[run] = kept
	}
	return out
}

// StampGroupedTurn applies a group's terminal stamps: failure
// status from any TURN_FAILURE entry in the group, the earliest timestamp as
// the turn's start, and usage summed across the group's entries (the live
// projector accumulates a turn's usage the same way).
func StampGroupedTurn(turn *appwire.Turn, entries []schema.Turn) {
	var startedAt *int64
	var usage llm.Usage
	interrupted := false
	for _, entry := range entries {
		StampTurnFailure(turn, entry)
		if entry.Kind == schema.TurnSteering && entry.SteeringKind == events.SteeringKindInterrupted {
			interrupted = true
		}
		if startedAt == nil && !entry.Timestamp.IsZero() {
			ms := entry.Timestamp.UnixMilli()
			startedAt = &ms
		}
		usage = usage.Add(entry.Usage)
	}
	turn.StartedAt = startedAt
	if interrupted && turn.Status != appwire.TurnStatusFailed {
		turn.Status = appwire.TurnStatusInterrupted
	}
	if u := appwire.EvenerUsageFromLLM(usage); u != nil {
		turn.Usage = u
	}
}

// MergesByCallID reports whether a logical turn folds item with its later
// items of the same call: every commandExecution item that carries a call id.
func MergesByCallID(item appwire.ThreadItem) bool {
	return item.Type == "commandExecution" && item.CallID != ""
}

// mergeGroupedItems folds a group's items into one item per call id: a later
// commandExecution item whose CallID was already introduced merges into the
// earlier one (the file counterpart of the live snapshot's call/result
// upsert). Ordinals are assigned AFTER merging, across the whole logical
// turn; items that do not merge keep arrival order.
func mergeGroupedItems(items []appwire.ThreadItem) []appwire.ThreadItem {
	merged := make([]appwire.ThreadItem, 0, len(items))
	callIndex := map[string]int{}
	for _, item := range items {
		if MergesByCallID(item) {
			if at, ok := callIndex[item.CallID]; ok {
				merged[at] = MergeThreadItems(merged[at], item)
				continue
			}
			callIndex[item.CallID] = len(merged)
		}
		merged = append(merged, item)
	}
	return merged
}

// MergeThreadItems merges a later projected item into an earlier one of
// the same call: absent fields fall back to the earlier item's values. This
// mirrors server mergeAppThreadItem's field precedence; apptranscript cannot
// import server, so the merge is local.
func MergeThreadItems(existing, incoming appwire.ThreadItem) appwire.ThreadItem {
	if incoming.Type == "" {
		incoming.Type = existing.Type
	}
	if incoming.TurnID == "" {
		incoming.TurnID = existing.TurnID
	}
	if incoming.Authorship == nil {
		incoming.Authorship = existing.Authorship
	}
	if incoming.CallID == "" {
		incoming.CallID = existing.CallID
	}
	if incoming.ToolName == "" {
		incoming.ToolName = existing.ToolName
	}
	if incoming.ArgumentsJSON == "" {
		incoming.ArgumentsJSON = existing.ArgumentsJSON
	}
	// The model's bytes stay on the durable record; the settled item carries
	// the display form of a successful write_file.
	incoming.ArgumentsJSON = SettledToolArguments(incoming.ToolName, incoming.Status, incoming.Error, incoming.ArgumentsJSON)
	if incoming.Description == "" {
		incoming.Description = existing.Description
	}
	if incoming.Output == "" {
		incoming.Output = existing.Output
	}
	if incoming.Error == "" {
		incoming.Error = existing.Error
	}
	if incoming.Status == "" {
		incoming.Status = existing.Status
	}
	if incoming.StartedAt == nil {
		incoming.StartedAt = existing.StartedAt
	}
	if incoming.CompletedAt == nil {
		incoming.CompletedAt = existing.CompletedAt
	}
	if len(incoming.Raw) == 0 {
		incoming.Raw = existing.Raw
	}
	if incoming.ExitCode == nil {
		incoming.ExitCode = existing.ExitCode
	}
	// Output images, input images, and input files each have one rule: see
	// appwire.MergeOutputImages, appwire.MergeInputImages, and
	// appwire.MergeInputFiles.
	incoming.OutputImages = appwire.MergeOutputImages(existing.OutputImages, incoming.OutputImages)
	incoming.Images = appwire.MergeInputImages(existing.Images, incoming.Images)
	incoming.Files = appwire.MergeInputFiles(existing.Files, incoming.Files)
	if incoming.Text == "" {
		incoming.Text = existing.Text
	}
	if incoming.ID == "" {
		incoming.ID = existing.ID
	}
	if incoming.ConversationProvenance == nil {
		incoming.ConversationProvenance = existing.ConversationProvenance
	}
	if incoming.ConversationProvenance != nil {
		incoming.ConversationProvenance = appwire.ClonePointer(incoming.ConversationProvenance)
		incoming.ConversationProvenance.SourceItemID = incoming.ID
	}
	return incoming
}

// writtenSourceArguments returns a successful write_file's display arguments
// when they name a content string; every other case keeps the recorded bytes.
func writtenSourceArguments(raw string) string {
	if argrepair.ValidateRawArguments([]byte(raw)) != nil {
		return raw
	}
	repaired := argrepair.NormalizeWriteArguments([]byte(raw))
	var source struct {
		Content *string `json:"content"`
	}
	if err := json.Unmarshal(repaired, &source); err != nil || source.Content == nil {
		return raw
	}
	return string(repaired)
}

// SettledToolArguments returns the arguments a settled tool item displays. A
// completed, successful write_file carries the literal source argrepair
// recovered from the recorded bytes; every other call keeps those bytes.
func SettledToolArguments(toolName, status, errText, argumentsJSON string) string {
	if toolName != "write_file" || status != appwire.TurnStatusCompleted || errText != "" {
		return argumentsJSON
	}
	return writtenSourceArguments(argumentsJSON)
}
