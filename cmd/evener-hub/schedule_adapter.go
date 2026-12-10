package hub

import (
	"cmp"
	"context"
	"encoding/json"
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

// hubScheduleAdapter implements internal/schedule.Adapter over the hub's real
// session creation, turn dispatch, target read, history poll, interrupt, and
// CreationStore paths. All scheduling policy stays inside internal/schedule.
type hubScheduleAdapter struct {
	cfg        hubcore.WebConfig
	sources    *appsource.Registry
	relays     *hubRelay
	operations *sessionOperations
	now        func() time.Time
	// readSavedOwned defaults to pastEntryItemReadResponseOwned; tests override
	// it to deterministically inject retryable transcript-index errors.
	readSavedOwned func(context.Context, hubcore.WebConfig, appwire.ThreadReadParams, hubcore.PastEntry, func(*transcriptWindowPackOptions)) (appwire.ThreadReadResponse, bool, error)
}

var _ schedule.Adapter = (*hubScheduleAdapter)(nil)

func newHubScheduleAdapter(
	cfg hubcore.WebConfig,
	sources *appsource.Registry,
	relays *hubRelay,
	operations *sessionOperations,
	now func() time.Time,
) *hubScheduleAdapter {
	return &hubScheduleAdapter{
		cfg:        cfg,
		sources:    sources,
		relays:     relays,
		operations: operations,
		now:        now,
	}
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
	if strings.TrimSpace(ref) == "" {
		return schedule.Target{Exists: false}, nil
	}
	isLocal := isLocalScheduleRef(ref)
	var resp appwire.ThreadReadResponse
	var err error
	if isLocal {
		// Always probe live-only for local targets so a transient live-read error
		// never serves readCore's saved-history fallback as Busy: false / idle.
		resp, err = a.operations.readCore(ctx, appwire.ThreadReadParams{
			Ref:          ref,
			IncludeTurns: false,
			Subscribe:    false,
			LiveOnly:     true,
		}, false, true)
	} else {
		// Probe remote targets through source.ReadThread with HistoryServingFacts
		// (instead of directSnapshot's metadata read) so a remote live-read
		// failure fallback reports ServingFacts.FallbackReason and defers rather
		// than masquerading as an idle cold target.
		source, srcErr := sourceForThreadWithDeletionFence(ctx, a.cfg, a.sources, ref, "")
		if srcErr != nil {
			err = srcErr
		} else {
			resp, err = source.ReadThread(appwire.WithHistoryServingFacts(ctx), appwire.ThreadReadParams{
				Ref:          ref,
				IncludeTurns: false,
				Subscribe:    false,
			})
		}
	}
	if err != nil {
		if isScheduleDeadSessionError(err) {
			if isLocalDeadSessionUnconfirmed(ctx, a.cfg, ref) {
				return schedule.Target{}, err
			}
			if isLocal {
				savedParams := appwire.ThreadReadParams{
					Ref:          ref,
					IncludeTurns: false,
					Subscribe:    false,
					LiveOnly:     false,
				}
				if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && parsed.ThreadID != "" {
					if resolved, resolveErr := resolveMutationStatusTarget(a.cfg, parsed.ThreadID); resolveErr == nil && resolved != "" && resolved != parsed.ThreadID {
						savedParams.ThreadID = resolved
					}
				}
				savedResp, savedErr := a.operations.readCore(ctx, savedParams, false, true)
				if savedErr == nil {
					if isColdThreadRead(savedResp) && isLocalDeadSessionUnconfirmed(ctx, a.cfg, ref) {
						return schedule.Target{}, appwire.RetryableSessionUnavailable("local session absence unconfirmed")
					}
					return targetFromThreadRead(savedResp), nil
				}
				err = savedErr
			}
			if isScheduleDeadSessionError(err) {
				if isLocal && (isLocalSessionKnownInPast(a.cfg, ref) || isLocalDeadSessionUnconfirmed(ctx, a.cfg, ref)) {
					return schedule.Target{}, err
				}
				// A non-LiveOnly ReadTarget (local saved fallback or remote peer)
				// returning isDeadSessionError after absence confirmation means
				// neither live nor saved history holds this session.
				return schedule.Target{Exists: false}, nil
			}
		}
		if isScheduleTargetMissingError(a.cfg, ref, err) {
			return schedule.Target{Exists: false}, nil
		}
		return schedule.Target{}, err
	}
	if !isLocal {
		if resp.Thread.Status.Type == appwire.ThreadStatusRestartRequired ||
			(resp.ServingFacts != nil && strings.TrimSpace(resp.ServingFacts.FallbackReason) != "") {
			return schedule.Target{}, appwire.RetryableSessionUnavailable("remote target read fell back or requires restart")
		}
	}
	return targetFromThreadRead(resp), nil
}

func isLocalScheduleRef(ref string) bool {
	if parsed, err := appwire.ParseRef(ref); err == nil && parsed.SourceID != appwire.LocalSourceID {
		return false
	}
	return true
}

type pollReadConfirmation int

const (
	pollReadConfirmed pollReadConfirmation = iota
	pollReadUnconfirmedTransient
	pollReadOlderSourceCold
)

func classifyPollRead(resp appwire.ThreadReadResponse) pollReadConfirmation {
	if resp.Thread.Status.Type == appwire.ThreadStatusRestartRequired {
		return pollReadUnconfirmedTransient
	}
	if resp.ServingFacts != nil {
		if resp.ServingFacts.FallbackReason != "" {
			return pollReadUnconfirmedTransient
		}
		if resp.ServingFacts.ServingFactsUnavailableReason != "" &&
			(isColdThreadRead(resp) || resp.BootGeneration == appwire.UnknownOwnerBootGeneration) {
			return pollReadOlderSourceCold
		}
	}
	return pollReadConfirmed
}

func unconfirmedPollError(state pollReadConfirmation) error {
	err := appwire.RetryableSessionUnavailable("remote thread liveness unconfirmed")
	if state == pollReadOlderSourceCold {
		return fmt.Errorf("%w: %w", schedule.ErrLivenessUnconfirmed, err)
	}
	return err
}

func isColdThreadRead(resp appwire.ThreadReadResponse) bool {
	return resp.BootGeneration == appwire.DaemonlessBootGeneration ||
		resp.Thread.Status.Type == appwire.ThreadStatusClosed ||
		resp.Thread.Status.Type == appwire.ThreadStatusNotLoaded
}

func targetFromThreadRead(resp appwire.ThreadReadResponse) schedule.Target {
	instanceID := strings.TrimSpace(resp.Thread.Evener.InstanceID)
	if instanceID == "" {
		instanceID = strings.TrimSpace(cmp.Or(resp.Thread.SessionID, resp.Thread.ID))
	}
	return schedule.Target{
		InstanceID:     instanceID,
		Busy:           isScheduleThreadBusy(resp.Thread),
		Exists:         true,
		Cwd:            resp.Thread.CWD,
		Model:          resp.Thread.ModelProvider,
		ActiveTurnID:   strings.TrimSpace(resp.Thread.Evener.ActiveTurnID),
		ResumeRequired: resp.Thread.Evener.ResumeRequired,
	}
}

func (a *hubScheduleAdapter) CreateSession(ctx context.Context, in schedule.LaunchInput) (schedule.LaunchResult, error) {
	nonInteractive := true
	params := appwire.ThreadStartParams{
		CWD:              in.CWD,
		Model:            in.Model,
		ReasoningEffort:  in.Effort,
		NonInteractive:   &nonInteractive,
		ClientMutationID: in.ClientMutationID,
	}
	if in.Input != "" {
		params.Input = []appwire.InputItem{{Type: "text", Text: in.Input}}
	}
	// Only populate LaunchOverrides when the job sets sandbox; leaving it nil
	// inherits the user's launch.toml layers (spec §9).
	if sandbox := strings.TrimSpace(in.Sandbox); sandbox != "" {
		params.LaunchOverrides = &appwire.LaunchConfigLayer{Sandbox: sandbox}
	}

	resp, err := hubThreadStart(ctx, a.cfg, a.sources, params)
	if err != nil {
		return schedule.LaunchResult{}, classifyScheduleCreateError(err)
	}
	if a.relays != nil {
		_ = a.relays.startRelayForThread(appserver.WithoutConnection(ctx), resp.Thread)
	}

	sessionID := strings.TrimSpace(cmp.Or(resp.Thread.SessionID, resp.Thread.ID))
	ref := strings.TrimSpace(resp.Thread.Evener.Ref)
	if ref == "" && sessionID != "" {
		ref = appwire.LocalRef(sessionID).String()
	}
	instanceID := strings.TrimSpace(cmp.Or(resp.Thread.Evener.InstanceID, sessionID))
	return schedule.LaunchResult{
		Ref:        ref,
		SessionID:  sessionID,
		InstanceID: instanceID,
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
		Ref:                in.Ref,
		ExpectedInstanceID: expectedInstanceID,
		ClientMutationID:   in.ClientMutationID,
		Input:              []appwire.InputItem{{Type: "text", Text: in.Input}},
		ManagerProof:       nil,
		RequireIdle:        true,
	}

	// Delegate to sessionOperations.Start with RequireIdle: true so the owning
	// hub (local or remote) and target daemon enforce Force-Stop/ACP fences,
	// automatic cold/retiring resume without input, and atomic idle/ask/queue/
	// steering/escalation/ACP-permission checks in one authoritative path.
	resp, err := a.operations.Start(ctx, params)
	if err != nil && isStaleInstanceError(err) {
		target, readErr := a.ReadTarget(ctx, in.Ref)
		if readErr != nil {
			return schedule.TurnResult{}, readErr
		}
		if !target.Exists {
			return schedule.TurnResult{}, schedule.ErrTargetMissing
		}
		if target.ResumeRequired {
			return schedule.TurnResult{}, fmt.Errorf("%w: target session requires explicit user resume", schedule.ErrLaunchRejected)
		}
		if target.Busy {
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
		return schedule.TurnResult{}, classifyScheduleStartTurnError(a.cfg, in.Ref, err)
	}

	sessionID := strings.TrimSpace(resp.Receipt.ThreadID)
	if sessionID == "" {
		if parsed, parseErr := appwire.ParseRef(in.Ref); parseErr == nil {
			sessionID = parsed.ThreadID
		}
	}
	instanceID := strings.TrimSpace(cmp.Or(resp.Receipt.InstanceID, params.ExpectedInstanceID))
	return schedule.TurnResult{
		SessionID:  sessionID,
		InstanceID: instanceID,
		TurnID:     strings.TrimSpace(resp.Turn.ID),
	}, nil
}

func (a *hubScheduleAdapter) PollTurn(ctx context.Context, ref, sessionID, turnID string) (schedule.RunStatus, error) {
	if err := deletionFenceError(a.cfg, ref, sessionID, ""); err != nil {
		return schedule.RunStatus{}, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}

	source, srcErr := sourceForThread(a.sources, ref, "")
	var liveResp appwire.ThreadReadResponse
	var liveErr error
	useOutline := true
	pollCtx := ctx
	if srcErr != nil {
		liveErr = srcErr
	} else {
		if source.ID() != appwire.LocalSourceID {
			pollCtx = appwire.WithHistoryServingFacts(ctx)
		}
		liveResp, liveErr = source.ReadThread(pollCtx, appwire.ThreadReadParams{
			Ref:          ref,
			IncludeTurns: true,
			ItemsView:    appwire.ItemsViewOutline,
			ItemLimit:    appwire.OutlineTranscriptItemPageLimit,
			Subscribe:    false,
		})
		if appwire.IsOutlineUnsupported(liveErr) {
			useOutline = false
			liveResp, liveErr = source.ReadThread(pollCtx, appwire.ThreadReadParams{
				Ref:          ref,
				IncludeTurns: true,
				Subscribe:    false,
			})
		}
	}

	if liveErr == nil {
		liveSessionID := strings.TrimSpace(cmp.Or(liveResp.Thread.SessionID, liveResp.Thread.ID))
		readState := classifyPollRead(liveResp)
		unconfirmed := readState != pollReadConfirmed
		// thread/clear keeps the workspace ref while replacing the session ID
		// behind it: resolve the original session's saved history instead of
		// reading the replacement session's turns (spec §9).
		if sessionID != "" && liveSessionID != "" && liveSessionID != sessionID {
			rs, found, _, savedErr := a.pollSavedTurn(ctx, ref, sessionID, turnID)
			if savedErr != nil {
				return schedule.RunStatus{}, savedErr
			}
			if found {
				if !unconfirmed || isTerminalRunStatus(rs.Status) {
					rs.DaemonDead = true
					return rs, nil
				}
				return schedule.RunStatus{}, unconfirmedPollError(readState)
			}
			if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && parsed.SourceID != appwire.LocalSourceID {
				altUseOutline := useOutline
				altReadParams := appwire.ThreadReadParams{
					ThreadID:     sessionID,
					IncludeTurns: true,
					Subscribe:    false,
				}
				if altUseOutline {
					altReadParams.ItemsView = appwire.ItemsViewOutline
					altReadParams.ItemLimit = appwire.OutlineTranscriptItemPageLimit
				}
				altResp, altErr := source.ReadThread(pollCtx, altReadParams)
				if altUseOutline && appwire.IsOutlineUnsupported(altErr) {
					altUseOutline = false
					altReadParams.ItemsView = ""
					altReadParams.ItemLimit = 0
					altResp, altErr = source.ReadThread(pollCtx, altReadParams)
				}
				if altErr == nil {
					altDead := isColdThreadRead(altResp)
					altReadState := classifyPollRead(altResp)
					altUnconfirmed := altReadState != pollReadConfirmed
					if status, errMsg, found := findTurnStatus(altResp.Thread.Turns, turnID); found {
						if !altUnconfirmed || isTerminalRunStatus(status) {
							return schedule.RunStatus{Status: status, Error: errMsg, DaemonDead: altDead}, nil
						}
						return schedule.RunStatus{}, unconfirmedPollError(altReadState)
					}
					if !altDead && turnID != "" && (altResp.Thread.Evener.ActiveTurnID == turnID || hasPendingTurnMutation(altResp.Thread.Evener.PendingMutations, turnID)) {
						return schedule.RunStatus{Status: schedule.StatusRunning, DaemonDead: false}, nil
					}
					if cursor := altResp.OlderCursor; cursor != "" {
						for page := 0; page < maxSavedTurnPollPages && cursor != ""; page++ {
							listParams := appwire.ThreadTurnsListParams{
								ThreadID: sessionID,
								Cursor:   cursor,
							}
							if altUseOutline {
								listParams.ItemsView = appwire.ItemsViewOutline
								listParams.ItemLimit = appwire.OutlineTranscriptItemPageLimit
							}
							listed, listErr := source.ListTurns(pollCtx, listParams)
							if altUseOutline && appwire.IsOutlineUnsupported(listErr) {
								altUseOutline = false
								listParams.ItemsView = ""
								listParams.ItemLimit = 0
								listed, listErr = source.ListTurns(pollCtx, listParams)
							}
							if listErr != nil {
								return schedule.RunStatus{}, listErr
							}
							if status, errMsg, found := findTurnStatus(listed.Data, turnID); found {
								if !altUnconfirmed || isTerminalRunStatus(status) {
									return schedule.RunStatus{Status: status, Error: errMsg, DaemonDead: altDead}, nil
								}
								return schedule.RunStatus{}, unconfirmedPollError(altReadState)
							}
							if listed.NextCursor == "" || listed.NextCursor == cursor {
								cursor = ""
								break
							}
							cursor = listed.NextCursor
						}
						if cursor != "" && turnID != "" {
							if status, errMsg, found := pollTurnByWindow(pollCtx, source, "", sessionID, turnID); found {
								if !altUnconfirmed || isTerminalRunStatus(status) {
									return schedule.RunStatus{Status: status, Error: errMsg, DaemonDead: altDead}, nil
								}
								return schedule.RunStatus{}, unconfirmedPollError(altReadState)
							}
						}
					}
					if altUnconfirmed {
						return schedule.RunStatus{}, unconfirmedPollError(altReadState)
					}
				} else if !isScheduleTargetMissingError(a.cfg, ref, altErr) && !isScheduleDeadSessionError(altErr) {
					return schedule.RunStatus{}, altErr
				}
			}
			if unconfirmed {
				return schedule.RunStatus{}, unconfirmedPollError(readState)
			}
			return schedule.RunStatus{DaemonDead: true}, nil
		}

		daemonDead := liveResp.BootGeneration == appwire.DaemonlessBootGeneration ||
			liveResp.Thread.Status.Type == appwire.ThreadStatusClosed ||
			liveResp.Thread.Status.Type == appwire.ThreadStatusNotLoaded
		if status, errMsg, found := findTurnStatus(liveResp.Thread.Turns, turnID); found {
			if !unconfirmed || isTerminalRunStatus(status) {
				return schedule.RunStatus{
					Status:     status,
					Error:      errMsg,
					DaemonDead: daemonDead,
				}, nil
			}
			return schedule.RunStatus{}, unconfirmedPollError(readState)
		}
		if !daemonDead && turnID != "" && (liveResp.Thread.Evener.ActiveTurnID == turnID || hasPendingTurnMutation(liveResp.Thread.Evener.PendingMutations, turnID)) {
			return schedule.RunStatus{Status: schedule.StatusRunning, DaemonDead: false}, nil
		}
		if cursor := liveResp.OlderCursor; cursor != "" {
			for page := 0; page < maxSavedTurnPollPages && cursor != ""; page++ {
				listParams := appwire.ThreadTurnsListParams{
					Ref:    ref,
					Cursor: cursor,
				}
				if useOutline {
					listParams.ItemsView = appwire.ItemsViewOutline
					listParams.ItemLimit = appwire.OutlineTranscriptItemPageLimit
				}
				listed, listErr := source.ListTurns(pollCtx, listParams)
				if useOutline && appwire.IsOutlineUnsupported(listErr) {
					useOutline = false
					listParams.ItemsView = ""
					listParams.ItemLimit = 0
					listed, listErr = source.ListTurns(pollCtx, listParams)
				}
				if listErr != nil {
					if rs, found, _, savedErr := a.pollSavedTurn(ctx, ref, cmp.Or(sessionID, liveSessionID), turnID); savedErr == nil && found {
						if !unconfirmed || isTerminalRunStatus(rs.Status) {
							rs.DaemonDead = daemonDead
							return rs, nil
						}
					}
					return schedule.RunStatus{}, listErr
				}
				if status, errMsg, found := findTurnStatus(listed.Data, turnID); found {
					if !unconfirmed || isTerminalRunStatus(status) {
						return schedule.RunStatus{
							Status:     status,
							Error:      errMsg,
							DaemonDead: daemonDead,
						}, nil
					}
					return schedule.RunStatus{}, unconfirmedPollError(readState)
				}
				if listed.NextCursor == "" || listed.NextCursor == cursor {
					cursor = ""
					break
				}
				cursor = listed.NextCursor
			}
			if cursor != "" && turnID != "" {
				if status, errMsg, found := pollTurnByWindow(pollCtx, source, ref, "", turnID); found {
					if !unconfirmed || isTerminalRunStatus(status) {
						return schedule.RunStatus{
							Status:     status,
							Error:      errMsg,
							DaemonDead: daemonDead,
						}, nil
					}
					return schedule.RunStatus{}, unconfirmedPollError(readState)
				}
			}
		}
		rs, found, _, savedErr := a.pollSavedTurn(ctx, ref, cmp.Or(sessionID, liveSessionID), turnID)
		if savedErr != nil {
			return schedule.RunStatus{}, savedErr
		}
		if found {
			if !unconfirmed || isTerminalRunStatus(rs.Status) {
				rs.DaemonDead = daemonDead
				return rs, nil
			}
			return schedule.RunStatus{}, unconfirmedPollError(readState)
		}
		if unconfirmed {
			return schedule.RunStatus{}, unconfirmedPollError(readState)
		}
		if daemonDead {
			return schedule.RunStatus{DaemonDead: true}, nil
		}
		// The live daemon proved turnID is neither active nor pending, and the
		// bounded history scan did not find it: settle instead of wedging
		// ActiveRun in StatusRunning past max_run.
		return schedule.RunStatus{Status: schedule.StatusInterrupted, DaemonDead: false}, nil
	}

	if isTargetDeletedError(liveErr) {
		return schedule.RunStatus{}, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, liveErr)
	}
	if errors.Is(liveErr, context.Canceled) || errors.Is(liveErr, context.DeadlineExceeded) {
		return schedule.RunStatus{}, liveErr
	}

	// On a live-read error, settle only on saved terminal evidence (spec §14).
	// A non-terminal saved entry or a mere past-store hit is not proof that a
	// live daemon died; only a local route miss confirmed absent by the roster
	// establishes DaemonDead.
	rs, turnFound, sessionFound, savedErr := a.pollSavedTurn(ctx, ref, sessionID, turnID)
	if savedErr == nil && turnFound && isTerminalRunStatus(rs.Status) {
		return rs, nil
	}
	if isScheduleDeadSessionError(liveErr) {
		if savedErr != nil {
			return schedule.RunStatus{}, savedErr
		}
		isLocal := true
		if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && parsed.SourceID != appwire.LocalSourceID {
			isLocal = false
		}
		if isLocal && a.cfg.Roster != nil && !rosterEstablishesAbsence(ctx, a.cfg, appwire.ThreadReadParams{Ref: ref, ThreadID: sessionID}) {
			return schedule.RunStatus{}, liveErr
		}
		if sessionFound {
			return schedule.RunStatus{DaemonDead: true}, nil
		}
		return schedule.RunStatus{}, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, liveErr)
	}

	if isScheduleTargetMissingError(a.cfg, ref, liveErr) {
		return schedule.RunStatus{}, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, liveErr)
	}
	return schedule.RunStatus{}, liveErr
}

func (a *hubScheduleAdapter) Interrupt(ctx context.Context, ref, instanceID, mutationID string) error {
	expectedInstanceID := strings.TrimSpace(instanceID)
	if expectedInstanceID == "" {
		return fmt.Errorf("%w: expectedInstanceId is required", schedule.ErrMutationRejected)
	}

	params := appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   mutationID,
		ExpectedInstanceID: expectedInstanceID,
	}
	_, err := relayOwnedMutation(ctx, a.cfg, a.sources, ref, "", mutationID, func(source appsource.Source) (appwire.TurnInterruptResponse, error) {
		return source.InterruptTurn(ctx, params)
	})
	if err == nil {
		return nil
	}
	// A typed target-deleted refusal is authoritative: never downgrade it to a
	// poll fallback.
	if isTargetDeletedError(err) {
		return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}
	// A stale-instance refusal (thread/clear), a dead remote daemon on a
	// reachable peer, or a dead local daemon whose session still exists in
	// Past means the turn already moved off this instance without the session
	// being proved deleted: map to ErrInterruptConflict so the loop polls
	// saved history instead of discarding the turn's outcome.
	if isStaleInstanceError(err) {
		return fmt.Errorf("%w: %w", schedule.ErrInterruptConflict, err)
	}
	if isScheduleDeadSessionError(err) {
		if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && parsed.SourceID != appwire.LocalSourceID {
			return fmt.Errorf("%w: %w", schedule.ErrInterruptConflict, err)
		}
		if isLocalSessionKnownInPast(a.cfg, ref) {
			return fmt.Errorf("%w: %w", schedule.ErrInterruptConflict, err)
		}
		if isLocalDeadSessionUnconfirmed(ctx, a.cfg, ref) {
			return err
		}
		return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}
	if isScheduleTargetMissingError(a.cfg, ref, err) {
		return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}
	if isInterruptPendingOrQuiescedError(err) {
		return fmt.Errorf("%w: %w", schedule.ErrInterruptConflict, err)
	}
	return err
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
	ref := strings.TrimSpace(rec.CreatedRef)
	sessionID := strings.TrimSpace(rec.CreatedSessionID)
	instanceID := strings.TrimSpace(rec.CreatedInstanceID)
	if rec.ThreadSnapshot != nil {
		ref = cmp.Or(ref, strings.TrimSpace(rec.ThreadSnapshot.Evener.Ref))
		sessionID = cmp.Or(sessionID, strings.TrimSpace(rec.ThreadSnapshot.SessionID), strings.TrimSpace(rec.ThreadSnapshot.ID))
		instanceID = cmp.Or(instanceID, strings.TrimSpace(rec.ThreadSnapshot.Evener.InstanceID))
	}
	if ref == "" && sessionID == "" {
		return schedule.Created{}, false, nil
	}
	turnID := ""
	if rec.TurnSnapshot != nil {
		turnID = strings.TrimSpace(rec.TurnSnapshot.ID)
	}
	if turnID == "" {
		if initMutID := strings.TrimSpace(rec.InitialTurnMutationID); initMutID != "" {
			targetRef := ref
			if targetRef == "" && sessionID != "" {
				targetRef = appwire.LocalRef(sessionID).String()
			}
			if targetRef != "" {
				res, found, lookupErr := a.LookupTurn(ctx, targetRef, initMutID)
				if lookupErr != nil && !errors.Is(lookupErr, schedule.ErrTargetMissing) {
					return schedule.Created{}, false, lookupErr
				}
				if lookupErr == nil && found && strings.TrimSpace(res.TurnID) != "" {
					turnID = strings.TrimSpace(res.TurnID)
					sessionID = cmp.Or(sessionID, res.SessionID)
					instanceID = cmp.Or(instanceID, res.InstanceID)
				}
			}
		}
	}
	return schedule.Created{
		Ref:        ref,
		SessionID:  sessionID,
		InstanceID: instanceID,
		TurnID:     turnID,
	}, true, nil
}

func (a *hubScheduleAdapter) LookupTurn(ctx context.Context, ref, mutationID string) (schedule.TurnResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return schedule.TurnResult{}, false, err
	}
	ref = strings.TrimSpace(ref)
	mutationID = strings.TrimSpace(mutationID)
	if ref == "" || mutationID == "" {
		return schedule.TurnResult{}, false, nil
	}
	if err := deletionFenceError(a.cfg, ref, "", ""); err != nil {
		return schedule.TurnResult{}, false, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}
	resp, err := hubMutationStatus(ctx, a.cfg, a.sources, appwire.MutationStatusParams{
		Ref:               ref,
		ClientMutationIDs: []string{mutationID},
	})
	if err != nil {
		if isScheduleTargetMissingError(a.cfg, ref, err) {
			return schedule.TurnResult{}, false, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
		}
		if isScheduleDeadSessionError(err) && (!isLocalScheduleRef(ref) || (!isLocalSessionKnownInPast(a.cfg, ref) && !isLocalDeadSessionUnconfirmed(ctx, a.cfg, ref))) {
			return schedule.TurnResult{}, false, fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
		}
		return schedule.TurnResult{}, false, err
	}
	for _, receipt := range resp.Receipts {
		if receipt.ClientMutationID != mutationID {
			continue
		}
		if receipt.Disposition != appwire.MutationDispositionApplied && receipt.Disposition != appwire.MutationDispositionReplayed {
			continue
		}
		turnID := strings.TrimSpace(receipt.TurnID)
		if turnID == "" {
			continue
		}
		sessionID := strings.TrimSpace(receipt.ThreadID)
		if sessionID == "" {
			if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil {
				sessionID = parsed.ThreadID
			}
		}
		return schedule.TurnResult{
			SessionID:  sessionID,
			InstanceID: strings.TrimSpace(receipt.InstanceID),
			TurnID:     turnID,
		}, true, nil
	}
	return schedule.TurnResult{}, false, nil
}

func isScheduleThreadBusy(thread appwire.Thread) bool {
	if thread.Status.Type == appwire.ThreadStatusActive || thread.Status.Type == appwire.ThreadStatusAwaiting {
		return true
	}
	ev := thread.Evener
	if strings.TrimSpace(ev.ActiveTurnID) != "" {
		return true
	}
	if ev.AskPending || ev.PendingQuestion != nil {
		return true
	}
	if ev.PendingAsk != nil && (ev.PendingAsk.CompositeTotal > 0 || len(ev.PendingAsk.Calls) > 0) {
		return true
	}
	if ev.AwaitingAnswer || strings.TrimSpace(ev.AwaitingAnswerTurnID) != "" {
		return true
	}
	if ev.Queue.Depth > 0 {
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

func isScheduleTargetMissingError(cfg hubcore.WebConfig, ref string, err error) bool {
	if err == nil {
		return false
	}
	if isTargetDeletedError(err) {
		return true
	}
	if errors.Is(err, appsource.ErrSourceNotFound) {
		if parsed, parseErr := appwire.ParseRef(ref); parseErr == nil && isConfiguredRemoteHost(cfg, parsed.SourceID) {
			return false
		}
		return true
	}
	if data, ok := typedWireErrorData(err); ok && data.EvenerErrorInfo == appwire.ErrorResourceNotFound {
		return true
	}
	return false
}

func isConfiguredRemoteHost(cfg hubcore.WebConfig, sourceID string) bool {
	if sourceID == "" || sourceID == appwire.LocalSourceID {
		return false
	}
	if cfg.RemoteHostRegistry != nil {
		_, ok := cfg.RemoteHostRegistry.Get(sourceID)
		return ok
	}
	for _, host := range cfg.RemoteHosts {
		if host.Name == sourceID {
			return true
		}
	}
	return false
}

func isLocalSessionKnownInPast(cfg hubcore.WebConfig, ref string) bool {
	parsed, err := appwire.ParseRef(ref)
	if err != nil || parsed.SourceID != appwire.LocalSourceID {
		return false
	}
	if hubKnowsRef(cfg, ref) {
		return true
	}
	if cfg.Past != nil && parsed.ThreadID != "" {
		cfg.Past.RefreshOne(parsed.ThreadID)
		if hubKnowsRef(cfg, ref) {
			return true
		}
	}
	if parsed.ThreadID != "" {
		if resolved, resolveErr := resolveMutationStatusTarget(cfg, parsed.ThreadID); resolveErr == nil && resolved != "" && resolved != parsed.ThreadID {
			resolvedRef := appwire.LocalRef(resolved).String()
			if hubKnowsRef(cfg, resolvedRef) {
				return true
			}
			if cfg.Past != nil {
				cfg.Past.RefreshOne(resolved)
				return hubKnowsRef(cfg, resolvedRef)
			}
		}
	}
	return false
}

func pollTurnByWindow(ctx context.Context, source appsource.Source, ref, threadID, turnID string) (status, errMsg string, found bool) {
	listed, err := source.ListTurns(ctx, appwire.ThreadTurnsListParams{
		Ref:        ref,
		ThreadID:   threadID,
		TurnWindow: &appwire.ThreadTurnWindow{Turn: turnID},
	})
	if err != nil {
		return "", "", false
	}
	return findTurnStatus(listed.Data, turnID)
}

func isLocalDeadSessionUnconfirmed(ctx context.Context, cfg hubcore.WebConfig, ref string) bool {
	parsed, err := appwire.ParseRef(ref)
	if err != nil || parsed.SourceID != appwire.LocalSourceID {
		return false
	}
	return cfg.Roster != nil && !rosterEstablishesAbsence(ctx, cfg, appwire.ThreadReadParams{Ref: ref})
}

// isScheduleDeadSessionError matches both local thread-not-found errors and the
// same SessionUnavailable error forwarded over a remote hub RPC (whose wire
// message appwire.Client prefixes with "appwire <method>: ").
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
		idx := strings.Index(msg, ": ")
		if idx < 0 {
			break
		}
		msg = msg[idx+2:]
	}
	return strings.HasPrefix(msg, threadNotFoundMessagePrefix)
}

func isStaleInstanceError(err error) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Code != appwire.CodeConflict {
		return false
	}
	data, ok := typedWireErrorData(err)
	if !ok || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.Cause == appwire.JournaledRejectionCause {
		return false
	}
	return strings.Contains(wire.Message, "thread instance is stale")
}

func isResumeRequiredWireError(err error) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Code != appwire.CodeUnavailable {
		return false
	}
	return strings.Contains(wire.Message, "explicit thread/resume") ||
		strings.Contains(wire.Message, "session recovery requires Resume on a fresh connection") ||
		strings.Contains(wire.Message, "ACP owner disconnected; resume the thread explicitly") ||
		strings.Contains(wire.Message, "saved ACP history is read-only; explicitly resume the owning harness to continue") ||
		strings.Contains(wire.Message, "the ACP harness is unavailable")
}

func isInterruptPendingOrQuiescedError(err error) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Code != appwire.CodeConflict {
		return false
	}
	return strings.Contains(wire.Message, "turn interrupt is already pending") ||
		strings.Contains(wire.Message, "session is not processing")
}

func classifyScheduleCreateError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if isTargetDeletedError(err) {
		return fmt.Errorf("%w: %w", schedule.ErrTargetMissing, err)
	}
	wire, hasWire := wireErrorFromError(err)
	data, hasData := typedWireErrorData(err)
	if hasData && (data.RetryDisposition == appwire.RetryDispositionAutomatic || data.EvenerErrorInfo == appwire.ErrorConnectionBackpressure) {
		return err
	}
	if hasData && data.MutationOutcome == appwire.MutationOutcomeUnknown {
		// Only blocked-disposition unknowns (such as CreationStore uncertain
		// pre-spawn failures) map to ErrMutationUnknown; spawned-state partial
		// errors clear RetryDispositionBlocked so same-ID replay finishes Turn 1.
		if data.RetryDisposition == appwire.RetryDispositionBlocked {
			return fmt.Errorf("%w: %w", schedule.ErrMutationUnknown, err)
		}
		return err
	}
	// A post-spawn partial error carrying CreatedRef names a session already
	// committed to CreationStore: reconcile via LookupCreated so the spawned
	// session is adopted instead of advancing Attempt or failing bare.
	if hasThreadStartPartialCreatedRef(err) {
		return fmt.Errorf("%w: %w", schedule.ErrMutationUnknown, err)
	}
	// Conflict (such as a payload-hash collision on a reused ClientMutationID)
	// stays retryable with a new attempt id; all other definitive launch or
	// parameter refusals fail the run immediately.
	if hasWire && wire.Code == appwire.CodeConflict {
		return fmt.Errorf("%w: %w", schedule.ErrMutationRejected, err)
	}
	if (hasData && data.MutationOutcome == appwire.MutationOutcomeNotAccepted) ||
		(hasWire && (wire.Code == appwire.CodeInvalidParams || wire.Code == appwire.CodeInvalidRequest)) {
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	}
	return err
}

func hasThreadStartPartialCreatedRef(err error) bool {
	wire, ok := wireErrorFromError(err)
	if !ok || wire.Data == nil {
		return false
	}
	switch d := wire.Data.(type) {
	case appwire.ThreadStartPartialErrorData:
		return strings.TrimSpace(d.CreatedRef) != ""
	case *appwire.ThreadStartPartialErrorData:
		return d != nil && strings.TrimSpace(d.CreatedRef) != ""
	}
	raw, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil {
		return false
	}
	var partial appwire.ThreadStartPartialErrorData
	if err := json.Unmarshal(raw, &partial); err != nil {
		return false
	}
	return strings.TrimSpace(partial.CreatedRef) != ""
}

func classifyScheduleStartTurnError(cfg hubcore.WebConfig, ref string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if isScheduleTargetMissingError(cfg, ref, err) {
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
	if hasData && data.MutationOutcome == appwire.MutationOutcomeUnknown {
		return err
	}
	if hasWire && wire.Code == appwire.CodeConflict {
		if hasData && (data.EvenerErrorInfo == appwire.ErrorTargetBusy || data.EvenerErrorInfo == appwire.ErrorAskFenceMismatch) {
			return fmt.Errorf("%w: %w", schedule.ErrTargetBusy, err)
		}
		if hasData && data.EvenerErrorInfo == appwire.ErrorBudgetExhausted {
			return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
		}
		if isDaemonRestartRequiredError(err) {
			return err
		}
		// Fallback string checks for synthetic tests or older daemons predating
		// ErrorTargetBusy / ErrorBudgetExhausted.
		if strings.Contains(wire.Message, "turn is already active") ||
			strings.Contains(wire.Message, "turn interrupt is pending") {
			return fmt.Errorf("%w: %w", schedule.ErrTargetBusy, err)
		}
		if strings.Contains(wire.Message, "max_turns exhausted at limit") {
			return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
		}
		return fmt.Errorf("%w: %w", schedule.ErrMutationRejected, err)
	}
	if hasData && (data.Cause == appwire.JournaledRejectionCause || data.MutationOutcome == appwire.MutationOutcomeNotAccepted) {
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	}
	if hasWire && (wire.Code == appwire.CodeInvalidParams || wire.Code == appwire.CodeInvalidRequest) {
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	}
	if hasWire && wire.Code == appwire.CodeUnavailable && data.MutationOutcome == "" &&
		(data.EvenerErrorInfo == appwire.ErrorHubLaunch || data.EvenerErrorInfo == appwire.ErrorProviderUnavailable) {
		return fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, err)
	}
	return err
}

func mapWireTurnStatus(status string) string {
	switch status {
	case appwire.TurnStatusCompleted:
		return schedule.StatusSucceeded
	case appwire.TurnStatusFailed:
		return schedule.StatusFailed
	case appwire.TurnStatusInterrupted:
		return schedule.StatusInterrupted
	case appwire.TurnStatusInProgress:
		return schedule.StatusRunning
	default:
		return status
	}
}

func isTerminalRunStatus(status string) bool {
	switch status {
	case schedule.StatusSucceeded, schedule.StatusFailed, schedule.StatusInterrupted:
		return true
	default:
		return false
	}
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
		return mapWireTurnStatus(turn.Status), errMsg, true
	}
	return "", "", false
}

func hasPendingTurnMutation(pending []appwire.PendingMutation, turnID string) bool {
	if turnID == "" {
		return false
	}
	for _, m := range pending {
		if m.TurnID == turnID {
			return true
		}
	}
	return false
}

func isPermanentSavedHistoryFailure(err error) bool {
	if err == nil {
		return false
	}
	data, ok := typedWireErrorData(err)
	return ok && data.EvenerErrorInfo == appwire.ErrorTranscriptHistoryFailed
}

func (a *hubScheduleAdapter) pollSavedTurn(ctx context.Context, ref, sessionID, turnID string) (status schedule.RunStatus, turnFound, sessionFound bool, err error) {
	cfg := a.cfg
	readParams := appwire.ThreadReadParams{
		Ref:          ref,
		ThreadID:     sessionID,
		IncludeTurns: true,
		ItemsView:    appwire.ItemsViewOutline,
		ItemLimit:    appwire.OutlineTranscriptItemPageLimit,
	}
	entry, ok := savedEntryForRead(ctx, cfg, readParams)
	if !ok && cfg.Past != nil {
		if targetID, local := localPastThreadID(readParams); local && targetID != "" {
			cfg.Past.RefreshOne(targetID)
			entry, ok = savedEntryForRead(ctx, cfg, readParams)
		}
	}
	if !ok {
		return schedule.RunStatus{}, false, false, nil
	}
	readOwned := a.readSavedOwned
	if readOwned == nil {
		readOwned = pastEntryItemReadResponseOwned
	}
	resp, ok, readErr := readOwned(ctx, cfg, readParams, entry, nil)
	if readErr != nil {
		if isPermanentSavedHistoryFailure(readErr) {
			return schedule.RunStatus{}, false, true, nil
		}
		return schedule.RunStatus{}, false, true, readErr
	}
	if !ok {
		return schedule.RunStatus{}, false, true, nil
	}
	if mapped, errMsg, found := findTurnStatus(resp.Thread.Turns, turnID); found {
		return schedule.RunStatus{Status: mapped, Error: errMsg}, true, true, nil
	}
	cursor := resp.OlderCursor
	for page := 0; page < maxSavedTurnPollPages && cursor != ""; page++ {
		listed, listedOK, listErr := pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{
			Ref:       ref,
			ThreadID:  sessionID,
			Cursor:    cursor,
			ItemsView: appwire.ItemsViewOutline,
			ItemLimit: appwire.OutlineTranscriptItemPageLimit,
		})
		if listErr != nil {
			if isPermanentSavedHistoryFailure(listErr) {
				break
			}
			return schedule.RunStatus{}, false, true, listErr
		}
		if !listedOK {
			break
		}
		if mapped, errMsg, found := findTurnStatus(listed.Data, turnID); found {
			return schedule.RunStatus{Status: mapped, Error: errMsg}, true, true, nil
		}
		if listed.NextCursor == "" || listed.NextCursor == cursor {
			break
		}
		cursor = listed.NextCursor
	}
	return schedule.RunStatus{}, false, true, nil
}
