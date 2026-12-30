package admission

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/appwire"
)

// PrepareStart reserves a place in acceptance order. The caller samples the
// live question before serialization. Only eligible inputs need a budget check.
func PrepareStart(snapshot *mutationstore.Snapshot, record *mutationstore.Record, params appwire.TurnStartParams, questionOpen bool, checkBudget func(*mutationstore.Snapshot) error) error {
	if len(params.Input) == 0 {
		mutationstore.Reject(record, appwire.InvalidParams("input is required"))
		return nil
	}
	if params.RequireIdle {
		if snapshot.ActiveTurnID != "" || len(snapshot.InputQueue) > 0 || hasPendingClientExecution(snapshot) {
			return appwire.TargetBusy("target session is busy").NotAccepted(record.ClientMutationID)
		}
	}
	// A start that meets a running turn, or work accepted before it, waits
	// behind it: the turn began in the moment the person sent, and the
	// message runs in its accepted order. The reply to a question is the
	// exception. A question takes one reply, so a second one, from a client
	// that has not seen the first, goes back instead of running as a message
	// about a question nobody asks any more.
	if answersQuestion(params) && (startWaitsToRun(snapshot) || snapshot.ActiveTurnID != "" && !questionOpen) {
		mutationstore.Reject(record, appwire.Conflict("turn is already active"))
		return nil
	}
	if checkBudget != nil {
		if err := checkBudget(snapshot); err != nil {
			mutationstore.Reject(record, appwire.Conflict(err.Error()))
			return nil
		}
	}
	ReserveTurnID(snapshot, record)
	if !params.RequireIdle {
		// The user is speaking again, so the wait a Stop started is over. Their
		// new turn runs first and the drain loop takes the parked messages after
		// it, which is the ordinary queue behaviour they were promised (wms7).
		// A user-initiated run releases the parked steer too: the opening turn
		// will drain the steering queue at its boundary, so the steer the Stop
		// parked is delivered into it (issue #174).
		releaseHoldsBehindStart(snapshot)
	}
	record.ExecutionState = "accepted"
	snapshot.BudgetReservations[record.ClientMutationID] = mutationstore.BudgetReservation{
		TurnID: record.StableTurnID,
		Slots:  1,
	}
	return nil
}

// ApplyStart is the shared effect of a turn/start acceptance.
func ApplyStart(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnStartParams,
	response *appwire.TurnStartResponse,
) error {
	*response = appwire.TurnStartResponse{
		Turn: appwire.Turn{
			ID:     record.StableTurnID,
			Status: appwire.TurnStatusInProgress,
		},
		Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method)),
	}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	// Name the new turn only when the slot is free. The slot names the turn
	// that is RUNNING, and a running turn keeps its name: an accepted reply or
	// follow-up admitted beside it has not run yet, so repointing the slot at
	// it would aim a Stop at the wrong turn and clear the guard it was admitted
	// through. ClaimStart names the pending turn when it is
	// claimed, and there it is authoritative.
	if snapshot.ActiveTurnID == "" {
		snapshot.ActiveTurnID = record.StableTurnID
	}
	snapshot.PendingExecutions[record.ClientMutationID] = appwire.PendingMutation{
		Actor:            WireActor(record.Actor),
		ClientMutationID: record.ClientMutationID,
		Method:           record.Method,
		Input:            mutationstore.CloneInput(params.Input),
		ExecutionState:   "accepted",
		TurnID:           record.StableTurnID,
		ProjectionState:  mutationstore.AcceptedProjection(record.Method),
	}
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func hasPendingClientExecution(snapshot *mutationstore.Snapshot) bool {
	for _, pending := range snapshot.PendingExecutions {
		switch pending.Method {
		case mutationstore.MethodStart, mutationstore.MethodQueue, appwire.MethodTurnSteer, appwire.MethodTurnPromoteQueuedAsSteer, appwire.MethodTurnDrainAsSteer, appwire.MethodNotesHumanSet:
			if pending.ExecutionState != "incorporated" {
				return true
			}
		}
	}
	return false
}

// answersQuestion reports whether a start is a reply to the questions that are
// open: it names their revision, or a question form composed its text.
func answersQuestion(params appwire.TurnStartParams) bool {
	return params.ExpectedAskRevision != nil || slices.ContainsFunc(params.Input, func(item appwire.InputItem) bool {
		firstLine, _, _ := strings.Cut(item.Text, "\n")
		return item.Type == "text" && firstLine == sysmsg.AnswersMarker
	})
}

// startWaitsToRun reports whether an accepted turn/start has not recorded its
// message yet.
func startWaitsToRun(snapshot *mutationstore.Snapshot) bool {
	for _, pending := range snapshot.PendingExecutions {
		if pending.Method == mutationstore.MethodStart &&
			(pending.ExecutionState == "accepted" || pending.ExecutionState == "claimed") {
			return true
		}
	}
	return false
}

// StartParked reports whether a Stop's hold keeps a waiting start: a message or
// a person's steer it parked was accepted first, so the start waits behind it
// until the hold is released.
func StartParked(snapshot *mutationstore.Snapshot, pending appwire.PendingMutation) bool {
	place, ordered := StartSequence(pending.TurnID)
	if !ordered || pending.ExecutionState != "accepted" {
		return false
	}
	ahead := func(id string) bool {
		parked, ordered := StartSequence(snapshot.Journal[id].StableTurnID)
		return ordered && parked < place
	}
	return snapshot.QueueHeld && slices.ContainsFunc(QueueMutationIDs(snapshot.InputQueue), ahead) ||
		snapshot.SteeringHeld && slices.ContainsFunc(snapshot.SteeringOrder, func(id string) bool {
			return IsSentSteering(snapshot.PendingExecutions[id].Method) && ahead(id)
		})
}

// StartSequence parses the reserved turn sequence out of
// appwire.ClientMutationTurnID's "turn_m<N>" spelling, so accepted starts can
// be claimed in the order they were reserved. It reports false for any id that
// is not one of these, which callers order last rather than treat as sequence 0.
func StartSequence(turnID string) (uint64, bool) {
	digits, ok := strings.CutPrefix(turnID, "turn_m")
	if !ok || digits == "" {
		return 0, false
	}
	sequence, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	return sequence, true
}

// ActiveSlotFree reports whether no turn holds the active slot. A start
// accepted into a free slot names it before it runs, which holds nothing: the
// order of acceptance says what runs first.
func ActiveSlotFree(snapshot *mutationstore.Snapshot) bool {
	if snapshot.ActiveTurnID == "" {
		return true
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.Method == mutationstore.MethodStart && pending.TurnID == snapshot.ActiveTurnID {
			return pending.ExecutionState == "accepted"
		}
	}
	return false
}

// releaseHoldsBehindStart lets go of what a Stop parked. The start that ends
// the wait, just accepted, runs ahead of all of it, so the parked messages, steers
// and starts get new places behind it, in the order they had.
func releaseHoldsBehindStart(snapshot *mutationstore.Snapshot) {
	var parked []string
	if snapshot.SteeringHeld {
		parked = append(parked, snapshot.SteeringOrder...)
	}
	if snapshot.QueueHeld {
		parked = append(parked, QueueMutationIDs(snapshot.InputQueue)...)
	}
	for id, pending := range snapshot.PendingExecutions {
		if pending.Method == mutationstore.MethodStart && StartParked(snapshot, pending) {
			parked = append(parked, id)
		}
	}
	place := func(id string) uint64 {
		sequence, _ := StartSequence(snapshot.Journal[id].StableTurnID)
		return sequence
	}
	slices.SortStableFunc(parked, func(a, b string) int { return cmp.Compare(place(a), place(b)) })
	for _, id := range parked {
		record, ok := snapshot.Journal[id]
		if !ok {
			continue
		}
		ReserveTurnID(snapshot, &record)
		snapshot.Journal[id] = record
		if pending, ok := snapshot.PendingExecutions[id]; ok {
			pending.TurnID = record.StableTurnID
			snapshot.PendingExecutions[id] = pending
		}
		if reservation, ok := snapshot.BudgetReservations[id]; ok && reservation.TurnID != "" {
			reservation.TurnID = record.StableTurnID
			snapshot.BudgetReservations[id] = reservation
		}
	}
	snapshot.QueueHeld = false
	snapshot.SteeringHeld = false
}
