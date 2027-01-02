package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/schedule"
)

type hubScheduleAdapter struct {
	cfg        hubcore.WebConfig
	sources    *appsource.Registry
	relays     *hubRelay
	operations *sessionOperations
	now        func() time.Time
}

var _ schedule.Adapter = (*hubScheduleAdapter)(nil)

func newHubScheduleAdapter(cfg hubcore.WebConfig, sources *appsource.Registry, relays *hubRelay, operations *sessionOperations, now func() time.Time) *hubScheduleAdapter {
	return &hubScheduleAdapter{cfg: cfg, sources: sources, relays: relays, operations: operations, now: now}
}

func (a *hubScheduleAdapter) Now() time.Time {
	if a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

func (a *hubScheduleAdapter) TargetProject(ctx context.Context, ref, cwd string) (appwire.SessionCallerScope, bool, error) {
	if a.operations == nil {
		return appwire.SessionCallerScope{}, false, appwire.Unavailable("session operations unavailable")
	}
	if ref == "" {
		project, err := a.operations.launchProject(ctx, cwd)
		return project, false, err
	}
	project, manager, err := a.operations.sessionProject(ctx, ref)
	if isTargetDeletedError(err) || (isSessionUnavailableError(err) && a.operations.ownerConfirmsDeletion(ctx, ref)) {
		return appwire.SessionCallerScope{}, false, schedule.ErrTargetMissing
	}
	return project, manager, err
}

func (a *hubScheduleAdapter) ReadTarget(ctx context.Context, ref string, projectScoped bool) (schedule.Target, error) {
	if a.operations == nil {
		return schedule.Target{}, appwire.Unavailable("session operations unavailable")
	}
	if ref = strings.TrimSpace(ref); ref == "" {
		return schedule.Target{Exists: false}, nil
	}
	isLocal := isLocalScheduleRef(ref)
	var resp appwire.ThreadReadResponse
	var err error
	if isLocal {
		// LiveOnly: a transient live-read error must never serve saved history as idle.
		resp, err = a.operations.readCore(appwire.WithHistoryServingFacts(ctx), appwire.ThreadReadParams{Ref: ref, LiveOnly: true}, false, readDirectSnapshot)
	} else if source, srcErr := sourceForThreadWithDeletionFence(ctx, a.cfg, a.sources, ref, ""); srcErr != nil {
		err = srcErr
	} else {
		resp, err = source.ReadThread(appwire.WithHistoryServingFacts(ctx), appwire.ThreadReadParams{Ref: ref})
	}
	if err != nil && isScheduleDeadSessionError(err) && isLocal {
		// thread/clear keeps the ref but replaces the session: read the alias.
		params := appwire.ThreadReadParams{Ref: ref}
		if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && parsed.ThreadID != "" {
			if resolved, resolveErr := resolveMutationStatusTarget(a.cfg, parsed.ThreadID); resolveErr == nil && resolved != "" {
				params.ThreadID = resolved
			}
		}
		resp, err = a.operations.readCore(appwire.WithHistoryServingFacts(ctx), params, false, readDirectSnapshot)
	}
	if err != nil {
		if errors.Is(err, appsource.ErrSourceNotFound) {
			if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && remoteHostKnown(a.cfg, parsed.SourceID) {
				return schedule.Target{}, appwire.Unavailable(fmt.Sprintf("remote host %q is not attached; attach the host to run schedules targeting it", parsed.SourceID))
			}
		}
		if !isLocal && isSessionUnavailableError(err) {
			if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && remoteHostKnown(a.cfg, parsed.SourceID) {
				if wire, ok := wireErrorFromError(err); ok && (wire.Message == "remote hub unavailable: "+parsed.SourceID || strings.Contains(wire.Message, "is not attached")) {
					return schedule.Target{}, appwire.Unavailable(fmt.Sprintf("remote host %q is not attached; attach the host to run schedules targeting it", parsed.SourceID))
				}
			}
		}
		if isScheduleDeadSessionError(err) || isScheduleTargetMissingError(err) {
			if projectScoped && !isTargetDeletedError(err) && !a.operations.ownerConfirmsDeletion(ctx, ref) {
				return schedule.Target{}, err
			}
			return schedule.Target{Exists: false}, nil
		}
		return schedule.Target{}, err
	}
	// A remote read that fell back to saved history or needs a restart cannot
	// confirm liveness; defer and retry instead of dispatching against it.
	if !isLocal && (resp.Thread.Status.Type == appwire.ThreadStatusRestartRequired || (resp.ServingFacts != nil && strings.TrimSpace(resp.ServingFacts.FallbackReason) != "")) {
		return schedule.Target{}, appwire.RetryableSessionUnavailable("remote target read fell back or requires restart")
	}
	return targetFromThreadRead(resp), nil
}

func isLocalScheduleRef(ref string) bool {
	parsed, err := appwire.ParseRef(ref)
	return err != nil || parsed.SourceID == appwire.LocalSourceID
}

func targetFromThreadRead(resp appwire.ThreadReadResponse) schedule.Target {
	thread := resp.Thread
	if status := thread.Status.Type; status == appwire.ThreadStatusNotLoaded || status == appwire.ThreadStatusClosed {
		// No daemon runs this session, so its unfinished input holds no turn: it
		// runs when a turn starts the daemon, which then refuses that turn as busy.
		thread.Evener.Queue, thread.Evener.PendingMutations = appwire.QueueState{}, nil
	}
	var pending []string
	for _, m := range thread.Evener.PendingMutations {
		if id := strings.TrimSpace(m.TurnID); id != "" {
			pending = append(pending, id)
		}
	}
	busy, awaitingHuman, activeTurn := scheduleThreadSignals(thread)
	return schedule.Target{
		InstanceID: strings.TrimSpace(cmp.Or(thread.Evener.InstanceID, thread.SessionID, thread.ID)), Busy: busy, Exists: true,
		ActiveTurnID: strings.TrimSpace(thread.Evener.ActiveTurnID), PendingTurnIDs: pending, ResumeRequired: thread.Evener.ResumeRequired,
		AwaitingHuman: awaitingHuman, ActiveTurn: activeTurn,
	}
}

func (a *hubScheduleAdapter) LookupLaunch(key string) (schedule.LaunchResult, string, error) {
	if !a.cfg.CreationIdempotencyAvailable() {
		return schedule.LaunchResult{}, "", appwire.Unavailable("creation store is unavailable")
	}
	rec, err := a.cfg.CreationStore.LookupStart(key)
	if err != nil {
		return schedule.LaunchResult{}, "", err
	}
	launch := schedule.LaunchResult{Ref: rec.CreatedRef, SessionID: rec.CreatedSessionID, InstanceID: rec.CreatedInstanceID}
	if rec.TurnSnapshot != nil {
		launch.TurnID = rec.TurnSnapshot.ID
	}
	return launch, rec.InitialTurnMutationID, nil
}

func (a *hubScheduleAdapter) LookupAcceptedStart(ctx context.Context, ref string, mutationIDs []string) (schedule.TurnResult, bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || len(mutationIDs) == 0 {
		return schedule.TurnResult{}, false, nil
	}
	resp, err := hubMutationStatus(ctx, a.cfg, a.sources, appwire.MutationStatusParams{Ref: ref, ClientMutationIDs: mutationIDs})
	if err != nil {
		if isScheduleTargetMissingError(err) {
			return schedule.TurnResult{}, false, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
		}
		return schedule.TurnResult{}, false, err
	}
	byID := make(map[string]appwire.MutationReceipt, len(resp.Receipts))
	for _, receipt := range resp.Receipts {
		byID[strings.TrimSpace(receipt.ClientMutationID)] = receipt
	}
	for _, id := range mutationIDs {
		receipt, ok := byID[strings.TrimSpace(id)]
		if !ok {
			continue
		}
		if turnID := strings.TrimSpace(receipt.TurnID); turnID != "" {
			return schedule.TurnResult{
				SessionID:  strings.TrimSpace(receipt.ThreadID),
				InstanceID: strings.TrimSpace(receipt.InstanceID),
				TurnID:     turnID,
			}, true, nil
		}
	}
	return schedule.TurnResult{}, false, nil
}

func (a *hubScheduleAdapter) CreateSession(ctx context.Context, in schedule.LaunchInput) (schedule.LaunchResult, error) {
	nonInteractive := true
	params := appwire.ThreadStartParams{CWD: in.CWD, Model: in.Model, ReasoningEffort: in.Effort, NonInteractive: &nonInteractive, ClientMutationID: in.ClientMutationID}
	if in.Input != "" {
		params.Input = []appwire.InputItem{{Type: "text", Text: in.Input}}
	}
	if sandbox := strings.TrimSpace(in.Sandbox); sandbox != "" { // nil inherits launch.toml
		params.LaunchOverrides = &appwire.LaunchConfigLayer{Sandbox: sandbox}
	}
	resp, err := hubThreadStart(ctx, a.cfg, a.sources, params)
	if err != nil {
		return schedule.LaunchResult{}, classifyScheduleTurnError(err)
	}
	if a.relays != nil { // never subscribe the caller's WebSocket
		_ = a.relays.startRelayForThread(appserver.WithoutConnection(ctx), resp.Thread)
	}
	sessionID := strings.TrimSpace(cmp.Or(resp.Thread.SessionID, resp.Thread.ID))
	ref := strings.TrimSpace(resp.Thread.Evener.Ref)
	if ref == "" && sessionID != "" {
		ref = appwire.LocalRef(sessionID).String()
	}
	return schedule.LaunchResult{Ref: ref, SessionID: sessionID, InstanceID: strings.TrimSpace(cmp.Or(resp.Thread.Evener.InstanceID, sessionID)), TurnID: strings.TrimSpace(resp.Turn.ID)}, nil
}

func (a *hubScheduleAdapter) StartTurn(ctx context.Context, in schedule.TurnInput) (schedule.TurnResult, error) {
	if a.operations == nil {
		return schedule.TurnResult{}, appwire.Unavailable("session operations unavailable")
	}
	ctx = appserver.WithoutConnection(appsource.WithManagerInputCaller(ctx, appwire.ManagerView{}))
	expectedInstanceID := strings.TrimSpace(in.ExpectedInstanceID)
	if expectedInstanceID == "" {
		return schedule.TurnResult{}, fmt.Errorf("%w: expectedInstanceId is required", schedule.ErrLaunchRejected)
	}
	params := appwire.TurnStartParams{Ref: in.Ref, ExpectedInstanceID: expectedInstanceID, ClientMutationID: in.ClientMutationID, Input: []appwire.InputItem{{Type: "text", Text: in.Input}}, RequireIdle: true}
	// sessionOperations.Start enforces Force-Stop/ACP, resume, and idle/queue fences.
	resp, err := a.operations.Start(ctx, params)
	if err != nil {
		return schedule.TurnResult{}, classifyScheduleTurnError(err)
	}
	return schedule.TurnResult{SessionID: strings.TrimSpace(resp.Receipt.ThreadID), InstanceID: strings.TrimSpace(cmp.Or(resp.Receipt.InstanceID, params.ExpectedInstanceID)), TurnID: strings.TrimSpace(resp.Turn.ID)}, nil
}

func (a *hubScheduleAdapter) PollTurn(ctx context.Context, ref, sessionID, turnID string) (schedule.RunStatus, error) {
	ref = strings.TrimSpace(ref)
	if err := deletionFenceError(a.cfg, ref, sessionID, ""); err != nil {
		return schedule.RunStatus{}, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}
	source, srcErr := sourceForThread(a.sources, ref, "")
	if srcErr != nil {
		return a.pollTurnWithoutLive(ctx, ref, sessionID, turnID, srcErr)
	}
	pollCtx := ctx
	if source.ID() != appwire.LocalSourceID {
		pollCtx = appwire.WithHistoryServingFacts(ctx)
	}
	liveResp, liveErr := readOutlineThread(pollCtx, source, appwire.ThreadReadParams{Ref: ref})
	if liveErr != nil {
		return a.pollTurnWithoutLive(ctx, ref, sessionID, turnID, liveErr)
	}
	if liveResp.Thread.Status.Type == appwire.ThreadStatusRestartRequired || (liveResp.ServingFacts != nil && strings.TrimSpace(liveResp.ServingFacts.FallbackReason) != "") {
		return schedule.RunStatus{}, appwire.RetryableSessionUnavailable("remote thread liveness unconfirmed")
	}
	liveSessionID := strings.TrimSpace(cmp.Or(liveResp.Thread.SessionID, liveResp.Thread.ID))
	if sessionID != "" && liveSessionID != "" && liveSessionID != sessionID {
		// A mid-run thread/clear replaced the session behind the ref; the run
		// cannot be tracked through the new instance.
		return schedule.RunStatus{DaemonDead: true}, nil
	}
	cold := liveResp.BootGeneration == appwire.DaemonlessBootGeneration ||
		liveResp.Thread.Status.Type == appwire.ThreadStatusClosed ||
		liveResp.Thread.Status.Type == appwire.ThreadStatusNotLoaded
	if status, errMsg, found := findTurnStatus(liveResp.Thread.Turns, turnID); found {
		if cold && status == schedule.StatusRunning {
			return schedule.RunStatus{DaemonDead: true}, nil
		}
		return schedule.RunStatus{Status: status, Error: errMsg, DaemonDead: cold}, nil
	}
	active := !cold && turnID != "" && (strings.TrimSpace(liveResp.Thread.Evener.ActiveTurnID) == turnID ||
		slices.ContainsFunc(liveResp.Thread.Evener.PendingMutations, func(m appwire.PendingMutation) bool { return m.TurnID == turnID }))
	if active {
		return schedule.RunStatus{Status: schedule.StatusRunning}, nil
	}
	if liveResp.OlderCursor != "" && turnID != "" {
		// One O(1) window lookup reaches a turn that fell out of the latest page.
		listed, listErr := source.ListTurns(pollCtx, appwire.ThreadTurnsListParams{Ref: ref, ThreadID: cmp.Or(sessionID, liveSessionID), TurnWindow: &appwire.ThreadTurnWindow{Turn: turnID}})
		if listErr == nil {
			if status, errMsg, found := findTurnStatus(listed.Data, turnID); found {
				if cold && status == schedule.StatusRunning {
					return schedule.RunStatus{DaemonDead: true}, nil
				}
				return schedule.RunStatus{Status: status, Error: errMsg, DaemonDead: cold}, nil
			}
		}
	}
	if cold {
		return schedule.RunStatus{DaemonDead: true}, nil
	}
	// A live miss past the bounded scan settles instead of wedging past max_run.
	return schedule.RunStatus{Status: schedule.StatusInterrupted}, nil
}

func (a *hubScheduleAdapter) pollTurnWithoutLive(ctx context.Context, ref, sessionID, turnID string, liveErr error) (schedule.RunStatus, error) {
	rs, turnFound, sessionFound, savedErr := a.pollSavedTurn(ctx, ref, sessionID, turnID)
	if savedErr == nil && turnFound && rs.Status != schedule.StatusRunning {
		return rs, nil
	}
	if isScheduleDeadSessionError(liveErr) && sessionFound {
		return schedule.RunStatus{DaemonDead: true}, nil
	}
	if isTargetDeletedError(liveErr) || isScheduleTargetMissingError(liveErr) || (isLocalScheduleRef(ref) && isScheduleDeadSessionError(liveErr)) {
		return schedule.RunStatus{}, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, liveErr)
	}
	return schedule.RunStatus{}, liveErr
}

// readOutlineThread reads a thread's latest turns in the outline view, falling
// back to the full item view on daemons that do not support outlines.
func readOutlineThread(ctx context.Context, source appsource.Source, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	params.IncludeTurns, params.Subscribe = true, false
	params.ItemsView, params.ItemLimit = appwire.ItemsViewOutline, appwire.OutlineTranscriptItemPageLimit
	resp, err := source.ReadThread(ctx, params)
	if appwire.IsOutlineUnsupported(err) {
		params.ItemsView, params.ItemLimit = "", 0
		return source.ReadThread(ctx, params)
	}
	return resp, err
}

func (a *hubScheduleAdapter) Interrupt(ctx context.Context, ref, instanceID, mutationID string) error {
	if instanceID = strings.TrimSpace(instanceID); instanceID == "" {
		return fmt.Errorf("%w: expectedInstanceId is required", schedule.ErrLaunchRejected)
	}
	_, err := relayOwnedMutation(ctx, a.cfg, a.sources, ref, "", mutationID, func(source appsource.Source) (appwire.TurnInterruptResponse, error) {
		return source.InterruptTurn(ctx, appwire.TurnInterruptParams{Ref: ref, ClientMutationID: mutationID, ExpectedInstanceID: instanceID})
	})
	wire, hasWire := wireErrorFromError(err)
	switch {
	case err == nil:
		return nil
	case isScheduleTargetMissingError(err):
		return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	case hasWire && wire.Code == appwire.CodeConflict:
		return fmt.Errorf("%w: %w", schedule.ErrInterruptConflict, err)
	case isScheduleDeadSessionError(err):
		// A local session still saved in Past can be resumed; a remote daemon
		// dying mid-run leaves the turn unverifiable.
		if isLocalScheduleRef(ref) && !hubKnowsRef(a.cfg, ref) {
			return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
		}
		return fmt.Errorf("%w: %w", schedule.ErrInterruptConflict, err)
	default:
		return err
	}
}

func isScheduleThreadBusy(thread appwire.Thread) bool {
	if thread.Status.Type == appwire.ThreadStatusActive || thread.Status.Type == appwire.ThreadStatusAwaiting {
		return true
	}
	ev := thread.Evener
	if strings.TrimSpace(ev.ActiveTurnID) != "" || ev.AskPending || ev.PendingQuestion != nil ||
		(ev.PendingAsk != nil && (ev.PendingAsk.CompositeTotal > 0 || len(ev.PendingAsk.Calls) > 0)) ||
		ev.AwaitingAnswer || strings.TrimSpace(ev.AwaitingAnswerTurnID) != "" || ev.Queue.Depth > 0 {
		return true
	}
	if hasPendingScheduleMutation(ev.PendingMutations) {
		return true
	}
	return len(ev.PendingEscalations) > 0 || len(ev.PendingACPPermissions) > 0
}

func scheduleThreadSignals(thread appwire.Thread) (busy, awaitingHuman, activeTurn bool) {
	busy = isScheduleThreadBusy(thread)
	ev := thread.Evener
	awaitingHuman = thread.Status.Type == appwire.ThreadStatusAwaiting ||
		ev.AskPending || ev.PendingQuestion != nil ||
		(ev.PendingAsk != nil && (ev.PendingAsk.CompositeTotal > 0 || len(ev.PendingAsk.Calls) > 0)) ||
		ev.AwaitingAnswer || strings.TrimSpace(ev.AwaitingAnswerTurnID) != ""
	activeTurn = !awaitingHuman && scheduleThreadInterruptible(thread)
	return busy, awaitingHuman, activeTurn
}

// scheduleThreadInterruptible classifies interrupt eligibility once from the
// published thread projection. A live or active turn is interruptable only
// when no human decision, queued or claimed input, or unincorporated pending
// mutation is waiting to drain.
func scheduleThreadInterruptible(thread appwire.Thread) bool {
	ev := thread.Evener
	if scheduleThreadApprovalPending(thread) || ev.Queue.Depth > 0 || hasPendingScheduleMutation(ev.PendingMutations) {
		return false
	}
	return strings.TrimSpace(ev.ActiveTurnID) != "" || thread.Status.Type == appwire.ThreadStatusActive
}

func scheduleThreadApprovalPending(thread appwire.Thread) bool {
	return len(thread.Evener.PendingEscalations) > 0 || len(thread.Evener.PendingACPPermissions) > 0
}

func hasPendingScheduleMutation(pending []appwire.PendingMutation) bool {
	for _, mutation := range pending {
		if mutation.ExecutionState == "incorporated" {
			continue
		}
		switch mutation.Method {
		case appwire.MethodTurnStart, appwire.MethodTurnQueue, appwire.MethodTurnSteer, appwire.MethodTurnPromoteQueuedAsSteer, appwire.MethodTurnDrainAsSteer, appwire.MethodNotesHumanSet:
			return true
		}
		if len(mutation.QueueEntryIDs) > 0 {
			return true
		}
	}
	return false
}

func isScheduleTargetMissingError(err error) bool {
	if err == nil {
		return false
	}
	data, ok := typedWireErrorData(err)
	return isTargetDeletedError(err) || errors.Is(err, appsource.ErrSourceNotFound) || (ok && data.EvenerErrorInfo == appwire.ErrorResourceNotFound)
}

// isScheduleDeadSessionError also matches "appwire <method>: thread not found: ...".
func isScheduleDeadSessionError(err error) bool {
	if isDeadSessionError(err) {
		return true
	}
	return err != nil && isSessionUnavailableError(err) && strings.Contains(err.Error(), threadNotFoundMessagePrefix)
}

func isResumeRequiredWireError(err error) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Code != appwire.CodeUnavailable {
		return false
	}
	msg := strings.ToLower(wire.Message)
	return strings.Contains(msg, "resume") || strings.Contains(msg, "acp harness is unavailable")
}

func classifyScheduleTurnError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	wire, hasWire := wireErrorFromError(err)
	data, hasData := typedWireErrorData(err)
	switch {
	case isScheduleTargetMissingError(err):
		return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	case hasData && (data.RetryDisposition == appwire.RetryDispositionAutomatic || data.EvenerErrorInfo == appwire.ErrorConnectionBackpressure):
		return err
	case isSessionRecoveryAdmissionError(err) || isResumeRequiredWireError(err):
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	case hasData && (data.EvenerErrorInfo == appwire.ErrorTargetBusy || data.EvenerErrorInfo == appwire.ErrorAskFenceMismatch):
		return fmt.Errorf("%w: %w", schedule.ErrTargetBusy, err)
	case isDaemonRestartRequiredError(err):
		return err
	case hasWire && wire.Code == appwire.CodeConflict && (strings.Contains(wire.Message, "turn is already active") || strings.Contains(wire.Message, "turn interrupt is pending")):
		return fmt.Errorf("%w: %w", schedule.ErrTargetBusy, err)
	case hasData && (data.Cause == appwire.JournaledRejectionCause || data.MutationOutcome == appwire.MutationOutcomeNotAccepted):
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	case hasWire && (wire.Code == appwire.CodeInvalidParams || wire.Code == appwire.CodeInvalidRequest):
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	case hasWire && wire.Code == appwire.CodeUnavailable && data.MutationOutcome == "" && (data.EvenerErrorInfo == appwire.ErrorHubLaunch || data.EvenerErrorInfo == appwire.ErrorProviderUnavailable):
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	}
	return err
}

var scheduleTurnStatuses = map[string]string{
	appwire.TurnStatusCompleted: schedule.StatusSucceeded, appwire.TurnStatusFailed: schedule.StatusFailed,
	appwire.TurnStatusInterrupted: schedule.StatusInterrupted, appwire.TurnStatusInProgress: schedule.StatusRunning,
}

func findTurnStatus(turns []appwire.Turn, turnID string) (status, errMsg string, found bool) {
	if turnID == "" {
		return "", "", false
	}
	for _, turn := range slices.Backward(turns) {
		if turn.ID != turnID {
			continue
		}
		if turn.Error != nil {
			errMsg = turn.Error.Message
		}
		return cmp.Or(scheduleTurnStatuses[turn.Status], turn.Status), errMsg, true
	}
	return "", "", false
}

// pollSavedTurn answers from the Past index when the live daemon cannot. It
// reads the outline view plus one turn-window page for turns behind the cursor.
func (a *hubScheduleAdapter) pollSavedTurn(ctx context.Context, ref, sessionID, turnID string) (status schedule.RunStatus, turnFound, sessionFound bool, err error) {
	params := namedSessionParams(appwire.ThreadReadParams{Ref: ref, ThreadID: sessionID, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline, ItemLimit: appwire.OutlineTranscriptItemPageLimit})
	// A schedule acts on its target, so one whose metadata cannot be read is
	// missing here although its history still reads.
	read := func() (appwire.ThreadReadResponse, bool, error) {
		if _, known := pastEntryForRead(a.cfg, params); !known {
			return appwire.ThreadReadResponse{}, false, nil
		}
		return pastThreadReadResponse(ctx, a.cfg, params)
	}
	resp, ok, readErr := read()
	if !ok && readErr == nil && a.cfg.Past != nil {
		if targetID, local := localPastThreadID(params); local && targetID != "" {
			a.cfg.Past.RefreshOne(targetID)
			resp, ok, readErr = read()
		}
	}
	if readErr != nil {
		if data, isWire := typedWireErrorData(readErr); isWire && data.EvenerErrorInfo == appwire.ErrorTranscriptHistoryFailed {
			return schedule.RunStatus{}, false, true, nil
		}
		return schedule.RunStatus{}, false, true, readErr
	}
	if !ok {
		return schedule.RunStatus{}, false, false, nil
	}
	if mapped, errMsg, found := findTurnStatus(resp.Thread.Turns, turnID); found {
		return schedule.RunStatus{Status: mapped, Error: errMsg}, true, true, nil
	}
	if resp.OlderCursor != "" && turnID != "" {
		winParams := appwire.ThreadTurnsListParams{Ref: params.Ref, ThreadID: sessionID, TurnWindow: &appwire.ThreadTurnWindow{Turn: turnID}}
		if listed, listOK, listErr := pastThreadTurnsList(ctx, a.cfg, winParams); listErr == nil && listOK {
			if mapped, errMsg, found := findTurnStatus(listed.Data, turnID); found {
				return schedule.RunStatus{Status: mapped, Error: errMsg}, true, true, nil
			}
		}
	}
	return schedule.RunStatus{}, false, true, nil
}
