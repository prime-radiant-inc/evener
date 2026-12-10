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

const maxSavedTurnPollPages = 20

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
func (a *hubScheduleAdapter) ReadTarget(ctx context.Context, ref string) (schedule.Target, error) {
	if a.operations == nil {
		return schedule.Target{}, appwire.Unavailable("session operations unavailable")
	}
	if ref = strings.TrimSpace(ref); ref == "" {
		return schedule.Target{Exists: false}, nil
	}
	isLocal := isLocalScheduleRef(ref)
	var resp appwire.ThreadReadResponse
	var err error
	switch {
	case isLocal:
		// LiveOnly: a transient live-read error must never serve saved history as idle.
		resp, err = a.operations.readCore(ctx, appwire.ThreadReadParams{Ref: ref, LiveOnly: true}, false, true)
	default:
		if source, srcErr := sourceForThreadWithDeletionFence(ctx, a.cfg, a.sources, ref, ""); srcErr != nil {
			err = srcErr
		} else {
			resp, err = source.ReadThread(appwire.WithHistoryServingFacts(ctx), appwire.ThreadReadParams{Ref: ref})
		}
	}
	if err != nil {
		if isScheduleDeadSessionError(err) && isLocal {
			params := appwire.ThreadReadParams{Ref: ref}
			if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && parsed.ThreadID != "" {
				if resolved, resolveErr := resolveMutationStatusTarget(a.cfg, parsed.ThreadID); resolveErr == nil && resolved != "" {
					params.ThreadID = resolved
				}
			}
			resp, err = a.operations.readCore(ctx, params, false, true)
		}
		if err == nil {
			return targetFromThreadRead(resp), nil
		}
		if isScheduleDeadSessionError(err) || isScheduleTargetMissingError(err) {
			return schedule.Target{Exists: false}, nil
		}
		return schedule.Target{}, err
	}
	if !isLocal && (resp.Thread.Status.Type == appwire.ThreadStatusRestartRequired ||
		(resp.ServingFacts != nil && strings.TrimSpace(resp.ServingFacts.FallbackReason) != "")) {
		return schedule.Target{}, appwire.RetryableSessionUnavailable("remote target read fell back or requires restart")
	}
	return targetFromThreadRead(resp), nil
}
func isLocalScheduleRef(ref string) bool {
	parsed, err := appwire.ParseRef(ref)
	return err != nil || parsed.SourceID == appwire.LocalSourceID
}
func isColdThreadRead(resp appwire.ThreadReadResponse) bool {
	return resp.BootGeneration == appwire.DaemonlessBootGeneration ||
		resp.Thread.Status.Type == appwire.ThreadStatusClosed ||
		resp.Thread.Status.Type == appwire.ThreadStatusNotLoaded
}
func targetFromThreadRead(resp appwire.ThreadReadResponse) schedule.Target {
	instanceID := strings.TrimSpace(cmp.Or(resp.Thread.Evener.InstanceID, resp.Thread.SessionID, resp.Thread.ID))
	return schedule.Target{
		InstanceID: instanceID, Busy: isScheduleThreadBusy(resp.Thread), Exists: true,
		Cwd: resp.Thread.CWD, Model: resp.Thread.ModelProvider,
		ActiveTurnID:   strings.TrimSpace(resp.Thread.Evener.ActiveTurnID),
		ResumeRequired: resp.Thread.Evener.ResumeRequired,
	}
}
func (a *hubScheduleAdapter) CreateSession(ctx context.Context, in schedule.LaunchInput) (schedule.LaunchResult, error) {
	nonInteractive := true
	params := appwire.ThreadStartParams{
		CWD: in.CWD, Model: in.Model, ReasoningEffort: in.Effort,
		NonInteractive: &nonInteractive, ClientMutationID: in.ClientMutationID,
	}
	if in.Input != "" {
		params.Input = []appwire.InputItem{{Type: "text", Text: in.Input}}
	}
	if sandbox := strings.TrimSpace(in.Sandbox); sandbox != "" { // nil inherits launch.toml
		params.LaunchOverrides = &appwire.LaunchConfigLayer{Sandbox: sandbox}
	}
	resp, err := hubThreadStart(ctx, a.cfg, a.sources, params)
	if err != nil {
		return schedule.LaunchResult{}, classifyScheduleTurnError(err, true)
	}
	if a.relays != nil { // never subscribe the caller's WebSocket
		_ = a.relays.startRelayForThread(appserver.WithoutConnection(ctx), resp.Thread)
	}
	sessionID := strings.TrimSpace(cmp.Or(resp.Thread.SessionID, resp.Thread.ID))
	ref := strings.TrimSpace(resp.Thread.Evener.Ref)
	if ref == "" && sessionID != "" {
		ref = appwire.LocalRef(sessionID).String()
	}
	return schedule.LaunchResult{
		Ref: ref, SessionID: sessionID,
		InstanceID: strings.TrimSpace(cmp.Or(resp.Thread.Evener.InstanceID, sessionID)),
		TurnID:     strings.TrimSpace(resp.Turn.ID),
	}, nil
}
func (a *hubScheduleAdapter) StartTurn(ctx context.Context, in schedule.TurnInput) (schedule.TurnResult, error) {
	if a.operations == nil {
		return schedule.TurnResult{}, appwire.Unavailable("session operations unavailable")
	}
	ctx = appserver.WithoutConnection(appsource.WithManagerInputCaller(ctx, ""))
	expectedInstanceID := strings.TrimSpace(in.ExpectedInstanceID)
	if expectedInstanceID == "" {
		return schedule.TurnResult{}, fmt.Errorf("%w: expectedInstanceId is required", schedule.ErrMutationRejected)
	}
	params := appwire.TurnStartParams{
		Ref: in.Ref, ExpectedInstanceID: expectedInstanceID, ClientMutationID: in.ClientMutationID,
		Input: []appwire.InputItem{{Type: "text", Text: in.Input}}, RequireIdle: true,
	}
	// sessionOperations.Start enforces Force-Stop/ACP, resume, and idle/queue fences.
	resp, err := a.operations.Start(ctx, params)
	if err != nil && isStaleInstanceError(err) {
		target, readErr := a.ReadTarget(ctx, in.Ref)
		switch {
		case readErr != nil:
			return schedule.TurnResult{}, readErr
		case !target.Exists:
			return schedule.TurnResult{}, schedule.ErrTargetMissing
		case target.ResumeRequired:
			return schedule.TurnResult{}, fmt.Errorf("%w: target session requires explicit user resume", schedule.ErrLaunchRejected)
		case target.Busy:
			return schedule.TurnResult{}, schedule.ErrTargetBusy
		}
		refreshed := strings.TrimSpace(target.InstanceID)
		if refreshed == "" || refreshed == params.ExpectedInstanceID {
			return schedule.TurnResult{}, fmt.Errorf("%w: %w", schedule.ErrMutationRejected, err)
		}
		params.ExpectedInstanceID = refreshed
		resp, err = a.operations.Start(ctx, params)
	}
	if err != nil {
		return schedule.TurnResult{}, classifyScheduleTurnError(err, false)
	}
	return schedule.TurnResult{
		SessionID:  strings.TrimSpace(resp.Receipt.ThreadID),
		InstanceID: strings.TrimSpace(cmp.Or(resp.Receipt.InstanceID, params.ExpectedInstanceID)),
		TurnID:     strings.TrimSpace(resp.Turn.ID),
	}, nil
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
	liveResp, useOutline, liveErr := readOutlineThread(pollCtx, source, appwire.ThreadReadParams{Ref: ref})
	if liveErr != nil {
		return a.pollTurnWithoutLive(ctx, ref, sessionID, turnID, liveErr)
	}
	if liveResp.Thread.Status.Type == appwire.ThreadStatusRestartRequired ||
		(liveResp.ServingFacts != nil && strings.TrimSpace(liveResp.ServingFacts.FallbackReason) != "") {
		return schedule.RunStatus{}, appwire.RetryableSessionUnavailable("remote thread liveness unconfirmed")
	}
	liveSessionID := strings.TrimSpace(cmp.Or(liveResp.Thread.SessionID, liveResp.Thread.ID))
	if sessionID != "" && liveSessionID != "" && liveSessionID != sessionID {
		// thread/clear keeps the ref but replaces the session: resolve the original.
		if rs, found, _, err := a.pollSavedTurn(ctx, ref, sessionID, turnID); err != nil {
			return schedule.RunStatus{}, err
		} else if found {
			rs.DaemonDead = true
			return rs, nil
		}
		if isLocalScheduleRef(ref) {
			return schedule.RunStatus{DaemonDead: true}, nil
		}
		altResp, altOutline, altErr := readOutlineThread(pollCtx, source, appwire.ThreadReadParams{ThreadID: sessionID})
		if altErr != nil {
			if isScheduleTargetMissingError(altErr) || isScheduleDeadSessionError(altErr) {
				return schedule.RunStatus{DaemonDead: true}, nil
			}
			return schedule.RunStatus{}, altErr
		}
		if isColdThreadRead(altResp) {
			return schedule.RunStatus{DaemonDead: true}, nil
		}
		status, errMsg, found, findErr := findTurnInTurnsOrWindow(ctx, source, "", sessionID, altResp, &altOutline, turnID)
		if findErr != nil {
			return schedule.RunStatus{}, findErr
		}
		if found {
			return schedule.RunStatus{Status: status, Error: errMsg}, nil
		}
		return schedule.RunStatus{DaemonDead: true}, nil
	}
	daemonDead := isColdThreadRead(liveResp)
	status, errMsg, found, findErr := findTurnInTurnsOrWindow(ctx, source, ref, "", liveResp, &useOutline, turnID)
	if findErr != nil {
		return schedule.RunStatus{}, findErr
	}
	if found {
		return schedule.RunStatus{Status: status, Error: errMsg, DaemonDead: daemonDead}, nil
	}
	rs, savedFound, _, savedErr := a.pollSavedTurn(ctx, ref, cmp.Or(sessionID, liveSessionID), turnID)
	if savedErr != nil {
		return schedule.RunStatus{}, savedErr
	}
	if savedFound {
		rs.DaemonDead = daemonDead
		return rs, nil
	}
	if daemonDead {
		return schedule.RunStatus{DaemonDead: true}, nil
	}
	// A live miss past the bounded scan settles instead of wedging past max_run.
	return schedule.RunStatus{Status: schedule.StatusInterrupted}, nil
}
func (a *hubScheduleAdapter) pollTurnWithoutLive(ctx context.Context, ref, sessionID, turnID string, liveErr error) (schedule.RunStatus, error) {
	rs, turnFound, sessionFound, savedErr := a.pollSavedTurn(ctx, ref, sessionID, turnID)
	if savedErr == nil && turnFound &&
		(rs.Status == schedule.StatusSucceeded || rs.Status == schedule.StatusFailed || rs.Status == schedule.StatusInterrupted) {
		return rs, nil
	}
	if isScheduleDeadSessionError(liveErr) && sessionFound {
		return schedule.RunStatus{DaemonDead: true}, nil
	}
	if isTargetDeletedError(liveErr) || isScheduleDeadSessionError(liveErr) || isScheduleTargetMissingError(liveErr) {
		return schedule.RunStatus{}, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, liveErr)
	}
	return schedule.RunStatus{}, liveErr
}
func readOutlineThread(ctx context.Context, source appsource.Source, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, bool, error) {
	params.IncludeTurns, params.Subscribe = true, false
	params.ItemsView, params.ItemLimit = appwire.ItemsViewOutline, appwire.OutlineTranscriptItemPageLimit
	resp, err := source.ReadThread(ctx, params)
	if appwire.IsOutlineUnsupported(err) {
		params.ItemsView, params.ItemLimit = "", 0
		resp, err = source.ReadThread(ctx, params)
		return resp, false, err
	}
	return resp, true, err
}
func listTurnPage(ctx context.Context, source appsource.Source, params appwire.ThreadTurnsListParams, useOutline *bool) (appwire.ThreadTurnsListResponse, error) {
	if *useOutline {
		params.ItemsView, params.ItemLimit = appwire.ItemsViewOutline, appwire.OutlineTranscriptItemPageLimit
	}
	resp, err := source.ListTurns(ctx, params)
	if *useOutline && appwire.IsOutlineUnsupported(err) {
		*useOutline = false
		params.ItemsView, params.ItemLimit = "", 0
		return source.ListTurns(ctx, params)
	}
	return resp, err
}
func findTurnInTurnsOrWindow(ctx context.Context, source appsource.Source, ref, threadID string, resp appwire.ThreadReadResponse, useOutline *bool, turnID string) (status, errMsg string, found bool, err error) {
	if status, errMsg, found = findTurnStatus(resp.Thread.Turns, turnID); found {
		return status, errMsg, true, nil
	}
	active := turnID != "" && (resp.Thread.Evener.ActiveTurnID == turnID ||
		slices.ContainsFunc(resp.Thread.Evener.PendingMutations, func(m appwire.PendingMutation) bool { return m.TurnID == turnID }))
	if !isColdThreadRead(resp) && active {
		return schedule.StatusRunning, "", true, nil
	}
	cursor := resp.OlderCursor
	for page := 0; cursor != "" && page < maxSavedTurnPollPages; page++ {
		listed, listErr := listTurnPage(ctx, source, appwire.ThreadTurnsListParams{Ref: ref, ThreadID: threadID, Cursor: cursor}, useOutline)
		if listErr != nil {
			return "", "", false, listErr
		}
		if status, errMsg, found = findTurnStatus(listed.Data, turnID); found {
			return status, errMsg, true, nil
		}
		if listed.NextCursor == "" || listed.NextCursor == cursor {
			return "", "", false, nil
		}
		cursor = listed.NextCursor
	}
	if cursor != "" && turnID != "" {
		listed, listErr := source.ListTurns(ctx, appwire.ThreadTurnsListParams{Ref: ref, ThreadID: threadID, TurnWindow: &appwire.ThreadTurnWindow{Turn: turnID}})
		if listErr == nil {
			if status, errMsg, found = findTurnStatus(listed.Data, turnID); found {
				return status, errMsg, true, nil
			}
		}
	}
	return "", "", false, nil
}
func (a *hubScheduleAdapter) Interrupt(ctx context.Context, ref, instanceID, mutationID string) error {
	if instanceID = strings.TrimSpace(instanceID); instanceID == "" {
		return fmt.Errorf("%w: expectedInstanceId is required", schedule.ErrMutationRejected)
	}
	_, err := relayOwnedMutation(ctx, a.cfg, a.sources, ref, "", mutationID, func(source appsource.Source) (appwire.TurnInterruptResponse, error) {
		return source.InterruptTurn(ctx, appwire.TurnInterruptParams{Ref: ref, ClientMutationID: mutationID, ExpectedInstanceID: instanceID})
	})
	switch {
	case err == nil:
		return nil
	case isScheduleTargetMissingError(err):
		return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	case isScheduleDeadSessionError(err):
		if isLocalScheduleRef(ref) && !hubSessionSaved(a.cfg, ref) {
			return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
		}
		return fmt.Errorf("%w: %w", schedule.ErrInterruptConflict, err)
	case isStaleInstanceError(err), isInterruptPendingOrQuiescedError(err):
		return fmt.Errorf("%w: %w", schedule.ErrInterruptConflict, err)
	default:
		return err
	}
}
func (a *hubScheduleAdapter) LookupCreated(ctx context.Context, mutationID string) (schedule.Created, bool, error) {
	if err := ctx.Err(); err != nil {
		return schedule.Created{}, false, err
	}
	mutationID = strings.TrimSpace(mutationID)
	if a.cfg.CreationStore == nil || mutationID == "" {
		return schedule.Created{}, false, nil
	}
	rec, ok := a.cfg.CreationStore.LookupRecord(mutationID)
	if !ok {
		return schedule.Created{}, false, nil
	}
	ref, sessionID := strings.TrimSpace(rec.CreatedRef), strings.TrimSpace(rec.CreatedSessionID)
	instanceID := strings.TrimSpace(rec.CreatedInstanceID)
	if rec.ThreadSnapshot != nil {
		if sessionID == "" {
			sessionID = strings.TrimSpace(cmp.Or(rec.ThreadSnapshot.SessionID, rec.ThreadSnapshot.ID))
		}
		if ref == "" {
			ref = strings.TrimSpace(rec.ThreadSnapshot.Evener.Ref)
		}
		if instanceID == "" {
			instanceID = strings.TrimSpace(rec.ThreadSnapshot.Evener.InstanceID)
		}
	}
	if ref == "" && sessionID == "" {
		return schedule.Created{}, false, nil
	}
	if ref == "" && sessionID != "" {
		ref = appwire.LocalRef(sessionID).String()
	}
	created := schedule.Created{Ref: ref, SessionID: sessionID, InstanceID: instanceID}
	if rec.TurnSnapshot != nil {
		created.TurnID = strings.TrimSpace(rec.TurnSnapshot.ID)
	}
	if created.TurnID == "" && strings.TrimSpace(rec.InitialTurnMutationID) != "" && ref != "" {
		res, found, err := a.LookupTurn(ctx, ref, strings.TrimSpace(rec.InitialTurnMutationID))
		if err != nil && !errors.Is(err, schedule.ErrTargetMissing) {
			return schedule.Created{}, false, err
		}
		if err == nil && found && strings.TrimSpace(res.TurnID) != "" {
			created.TurnID = strings.TrimSpace(res.TurnID)
			if created.InstanceID == "" {
				created.InstanceID = strings.TrimSpace(res.InstanceID)
			}
			if created.SessionID == "" {
				created.SessionID = strings.TrimSpace(res.SessionID)
			}
		}
	}
	return created, true, nil
}
func (a *hubScheduleAdapter) LookupTurn(ctx context.Context, ref, mutationID string) (schedule.TurnResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return schedule.TurnResult{}, false, err
	}
	ref, mutationID = strings.TrimSpace(ref), strings.TrimSpace(mutationID)
	if ref == "" || mutationID == "" {
		return schedule.TurnResult{}, false, nil
	}
	if err := deletionFenceError(a.cfg, ref, "", ""); err != nil {
		return schedule.TurnResult{}, false, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}
	resp, err := hubMutationStatus(ctx, a.cfg, a.sources, appwire.MutationStatusParams{Ref: ref, ClientMutationIDs: []string{mutationID}})
	if err != nil {
		if isScheduleTargetMissingError(err) ||
			(isScheduleDeadSessionError(err) && (!isLocalScheduleRef(ref) || !hubSessionSaved(a.cfg, ref))) {
			return schedule.TurnResult{}, false, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
		}
		return schedule.TurnResult{}, false, err
	}
	for _, receipt := range resp.Receipts {
		if receipt.ClientMutationID != mutationID || (receipt.Disposition != appwire.MutationDispositionApplied && receipt.Disposition != appwire.MutationDispositionReplayed) || strings.TrimSpace(receipt.TurnID) == "" {
			continue
		}
		return schedule.TurnResult{SessionID: strings.TrimSpace(receipt.ThreadID), InstanceID: strings.TrimSpace(receipt.InstanceID), TurnID: strings.TrimSpace(receipt.TurnID)}, true, nil
	}
	return schedule.TurnResult{}, false, nil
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
	for _, pending := range ev.PendingMutations {
		switch pending.Method {
		case appwire.MethodTurnStart, appwire.MethodTurnQueue, appwire.MethodTurnSteer, appwire.MethodTurnPromoteQueuedAsSteer, appwire.MethodTurnDrainAsSteer, appwire.MethodNotesHumanSet:
			if pending.ExecutionState != "incorporated" {
				return true
			}
		}
	}
	return len(ev.PendingEscalations) > 0 || len(ev.PendingACPPermissions) > 0
}
func isScheduleTargetMissingError(err error) bool {
	if err == nil {
		return false
	}
	if isTargetDeletedError(err) || errors.Is(err, appsource.ErrSourceNotFound) {
		return true
	}
	data, ok := typedWireErrorData(err)
	return ok && data.EvenerErrorInfo == appwire.ErrorResourceNotFound
}
func hubSessionSaved(cfg hubcore.WebConfig, ref string) bool {
	if hubKnowsRef(cfg, ref) {
		return true
	}
	if cfg.Past != nil {
		if parsed, err := appwire.ParseRef(ref); err == nil && parsed.ThreadID != "" {
			cfg.Past.RefreshOne(parsed.ThreadID)
		}
	}
	return hubKnowsRef(cfg, ref)
}

// isScheduleDeadSessionError also matches "appwire <method>: thread not found: ...".
func isScheduleDeadSessionError(err error) bool {
	if isDeadSessionError(err) {
		return true
	}
	if !isSessionUnavailableError(err) {
		return false
	}
	wire, ok := wireErrorFromError(err)
	if !ok {
		return false
	}
	msg := wire.Message
	for strings.HasPrefix(msg, "appwire ") {
		if idx := strings.Index(msg, ": "); idx >= 0 {
			msg = msg[idx+2:]
		} else {
			break
		}
	}
	return strings.HasPrefix(msg, threadNotFoundMessagePrefix)
}
func isStaleInstanceError(err error) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Code != appwire.CodeConflict {
		return false
	}
	data, ok := typedWireErrorData(err)
	return ok && data.MutationOutcome == appwire.MutationOutcomeNotAccepted &&
		data.Cause != appwire.JournaledRejectionCause && strings.Contains(wire.Message, "thread instance is stale")
}
func isResumeRequiredWireError(err error) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Code != appwire.CodeUnavailable {
		return false
	}
	msg := strings.ToLower(wire.Message)
	return strings.Contains(msg, "resume") || strings.Contains(msg, "acp harness is unavailable")
}
func isInterruptPendingOrQuiescedError(err error) bool {
	wire, ok := wireErrorFromError(err)
	return ok && wire.Code == appwire.CodeConflict &&
		(strings.Contains(wire.Message, "turn interrupt is already pending") || strings.Contains(wire.Message, "session is not processing"))
}
func classifyScheduleTurnError(err error, isCreate bool) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if isScheduleTargetMissingError(err) {
		return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}
	if isSessionRecoveryAdmissionError(err) || isResumeRequiredWireError(err) {
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	}
	wire, hasWire := wireErrorFromError(err)
	data, hasData := typedWireErrorData(err)
	if hasData && (data.RetryDisposition == appwire.RetryDispositionAutomatic || data.EvenerErrorInfo == appwire.ErrorConnectionBackpressure) {
		return err
	}
	switch {
	case hasData && data.MutationOutcome == appwire.MutationOutcomeUnknown:
		if isCreate && data.RetryDisposition == appwire.RetryDispositionBlocked {
			return fmt.Errorf("%w: %w", schedule.ErrMutationUnknown, err)
		}
		return err
	case hasData && (data.EvenerErrorInfo == appwire.ErrorTargetBusy || data.EvenerErrorInfo == appwire.ErrorAskFenceMismatch):
		return fmt.Errorf("%w: %w", schedule.ErrTargetBusy, err)
	case isDaemonRestartRequiredError(err):
		return err
	case hasWire && wire.Code == appwire.CodeConflict &&
		(strings.Contains(wire.Message, "turn is already active") || strings.Contains(wire.Message, "turn interrupt is pending")):
		return fmt.Errorf("%w: %w", schedule.ErrTargetBusy, err)
	case hasData && (data.Cause == appwire.JournaledRejectionCause || data.MutationOutcome == appwire.MutationOutcomeNotAccepted):
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	case hasWire && wire.Code == appwire.CodeConflict:
		return fmt.Errorf("%w: %w", schedule.ErrMutationRejected, err)
	case hasWire && (wire.Code == appwire.CodeInvalidParams || wire.Code == appwire.CodeInvalidRequest):
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	case hasWire && wire.Code == appwire.CodeUnavailable && data.MutationOutcome == "" &&
		(data.EvenerErrorInfo == appwire.ErrorHubLaunch || data.EvenerErrorInfo == appwire.ErrorProviderUnavailable):
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	}
	return err
}

var scheduleTurnStatuses = map[string]string{
	appwire.TurnStatusCompleted:   schedule.StatusSucceeded,
	appwire.TurnStatusFailed:      schedule.StatusFailed,
	appwire.TurnStatusInterrupted: schedule.StatusInterrupted,
	appwire.TurnStatusInProgress:  schedule.StatusRunning,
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
func (a *hubScheduleAdapter) pollSavedTurn(ctx context.Context, ref, sessionID, turnID string) (status schedule.RunStatus, turnFound, sessionFound bool, err error) {
	params := appwire.ThreadReadParams{
		Ref:          ref,
		ThreadID:     sessionID,
		IncludeTurns: true,
		ItemsView:    appwire.ItemsViewOutline,
		ItemLimit:    appwire.OutlineTranscriptItemPageLimit,
	}
	resp, ok, readErr := pastThreadReadResponse(ctx, a.cfg, params)
	if !ok && readErr == nil && a.cfg.Past != nil {
		if targetID, local := localPastThreadID(params); local && targetID != "" {
			a.cfg.Past.RefreshOne(targetID)
			resp, ok, readErr = pastThreadReadResponse(ctx, a.cfg, params)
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
		winParams := appwire.ThreadTurnsListParams{
			Ref:        ref,
			ThreadID:   sessionID,
			TurnWindow: &appwire.ThreadTurnWindow{Turn: turnID},
		}
		if listed, listOK, listErr := pastThreadTurnsList(ctx, a.cfg, winParams); listErr == nil && listOK {
			if mapped, errMsg, found := findTurnStatus(listed.Data, turnID); found {
				return schedule.RunStatus{Status: mapped, Error: errMsg}, true, true, nil
			}
		}
	}
	return schedule.RunStatus{}, false, true, nil
}
