package agent

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// validateWatchConfig runs the target-independent validation a watch install must
// pass — condition presence, send target, and config build — and returns the built
// config. configureWatch routes install validation through it.
// Event-arg shape (validateWatchEventArgs) and session-target shape are validated by
// the caller.
func (jm *jobManager) validateWatchConfig(a watch.Request, slot string) (*watchConfig, error) {
	if !watch.HasCondition(a) {
		return nil, errors.New("invalid_request: nothing to watch")
	}
	if err := watch.ValidateSend(a); err != nil {
		return nil, err
	}
	cfg, err := newWatchConfig(a, jm.now(), slot)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

type watchConfigureHooks struct {
	beforeTargetRevalidate func(string)
	afterDetachedTeardown  func(watchKey)
}

func (jm *jobManager) configureWatch(a watch.Request) (watch.Result, error) {
	return jm.configureWatchWithHooks(a, watchConfigureHooks{})
}

func (jm *jobManager) configureWatchWithHooks(a watch.Request, hooks watchConfigureHooks) (watch.Result, error) {
	defer jm.publishWatchActivity()
	release, err := jm.beginRetirementMutation("watch")
	if err != nil {
		return watch.Result{}, err
	}
	defer release()
	if a.Target == "" {
		return watch.Result{}, errors.New("invalid_request: target is required")
	}
	if err := watch.Normalize(&a); err != nil {
		return watch.Result{}, err
	}
	watch.ApplyStableReceiverSend(&a)
	sendTo := ""
	if a.Send != nil && !a.ReceiverSendInternal {
		a.Send.To = strings.TrimSpace(a.Send.To)
		sendTo = a.Send.To
	}
	if a.Send != nil && a.ReceiverSendInternal {
		sendTo = strings.TrimSpace(a.Send.To)
	}
	// The Slot is filled in below, once the request has earned an id. Terminal
	// catch-up never carries a slot (timers are excluded by watchArgsSupportsTerminalCatchup).
	key := watchKey{
		VisibleSessionID:   jm.sessionID,
		Target:             a.Target,
		SendTo:             sendTo,
		ReceiverSessionID:  strings.TrimSpace(a.ReceiverSessionID),
		ReceiverDelegateID: strings.TrimSpace(a.ReceiverDelegateID),
	}
	if result, done, err := jm.validateWatchRequest(a, key); done {
		return result, err
	}
	// A timer's id is minted here, after the target, event, and shape checks
	// that reject most creates. The live-timer cap check below can still
	// reject after the mint; ids are stateless, so nothing is burned. The id
	// goes into the key's Slot and through validateWatchConfig into the
	// config, so the key's Slot, the config's slot, and the config's watchID
	// are all the same id.
	if watch.IsTimer(a) {
		key.Slot = jobstore.NewWatchID()
	}
	cfg, err := jm.validateWatchConfig(a, key.Slot)
	if err != nil {
		return watch.Result{}, err
	}
	admission, err := jm.admitWatchProducer(cfg)
	if err != nil {
		return watch.Result{}, err
	}
	if admission != nil {
		defer admission.Abort()
	}
	return jm.installWatch(a, key, cfg, hooks)
}

// validateWatchRequest runs the checks a request must pass before it is
// entitled to an id. done reports that the request was answered here, as a
// terminal catch-up or a rejection, and result and err are its answer;
// otherwise the request is a valid install.
func (jm *jobManager) validateWatchRequest(a watch.Request, key watchKey) (result watch.Result, done bool, err error) {
	if err := jm.validateWatchTarget(a.Target); err != nil {
		if result, handled, catchupErr := jm.tryTerminalCatchup(a, key); handled {
			return result, true, catchupErr
		}
		return watch.Result{}, true, err
	}
	if err := watch.ValidateEvents(a); err != nil {
		return watch.Result{}, true, err
	}
	if err := watch.ValidateTrigger(a); err != nil {
		return watch.Result{}, true, err
	}
	// Session-target shape checks are specific to configureWatch's session targets
	// (caller, *); a concrete launch target never reaches them, so they stay here
	// rather than in the shared install validator.
	if a.OutputMatch != "" && watch.IsSessionTarget(a.Target) {
		if len(a.Events) == 1 && a.Events[0] == "communicate" {
			return watch.Result{}, true, errors.New("invalid_request: output_match watches concrete job output" + watch.ParentObserverRepair(a.ResultTool, a.NoResultTool))
		}
		return watch.Result{}, true, errors.New(`invalid_request: output_match watches concrete job output; session-source watches use events and, for assistant.tool, event_filter`)
	}
	return watch.Result{}, false, nil
}

// installWatch registers cfg under key, replacing an existing watch or reviving
// a detached one, and runs the level-trigger attach scan. It takes jm.mu itself.
func (jm *jobManager) installWatch(a watch.Request, key watchKey, cfg *watchConfig, hooks watchConfigureHooks) (watch.Result, error) {
	jm.mu.Lock()
	run := jm.runs.Get(key.Target)
	if !watch.IsSessionTarget(key.Target) && !isWatchableConcreteJobLocked(run) {
		jm.mu.Unlock()
		if hooks.beforeTargetRevalidate != nil {
			hooks.beforeTargetRevalidate(key.Target)
		}
		if err := jm.validateWatchTarget(key.Target); err != nil {
			if result, handled, catchupErr := jm.tryTerminalCatchup(a, key); handled {
				return result, catchupErr
			}
			return watch.Result{}, err
		}
		jm.mu.Lock()
		run = jm.runs.Get(key.Target)
		if !isWatchableConcreteJobLocked(run) {
			jm.mu.Unlock()
			return watch.Result{}, watch.TargetNotFoundError(key.Target)
		}
	}
	if cfg.timer && jm.liveTimerCountLocked() >= maxLiveTimers {
		jm.mu.Unlock()
		return watch.Result{}, fmt.Errorf("invalid_request: too many timers (%d live); clear one first", maxLiveTimers)
	}
	existing := jm.watches.Get(key)
	// Only a fresh key grows the set: re-registering or replacing one the
	// manager already holds is refused by neither this guard nor the cap's
	// intent. See maxLiveWatches.
	if existing == nil && jm.watches.Len() >= maxLiveWatches {
		jm.mu.Unlock()
		return watch.Result{}, fmt.Errorf("invalid_request: too many watches (%d live); clear one first", maxLiveWatches)
	}
	if existing != nil {
		return jm.replaceWatch(key, existing, cfg)
	}

	detachedCfgs, detached := jm.detachedWatchSendTerminalSnapshotsLocked(key, jobstore.EventWatchSendDropped, "watch replaced", jm.now())
	if len(detachedCfgs) != 0 {
		markWatchConfigsRejectingLocked(detachedCfgs)
		jm.mu.Unlock()
		applied, err := jm.appendWatchSendTerminalSnapshots(detached)
		if err != nil {
			jm.removeWatchSendTerminalSnapshots(applied)
			jm.rollbackWatchConfigsRejecting(detachedCfgs)
			return watch.Result{}, err
		}
		if hooks.afterDetachedTeardown != nil {
			hooks.afterDetachedTeardown(key)
		}
		jm.mu.Lock()
		if current := jm.watches.Get(key); current != nil {
			jm.mu.Unlock()
			jm.removeWatchSendTerminalSnapshots(applied)
			jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
			return watchResultFromConfig(current, false), nil
		}
		jm.mu.Unlock()
		jm.removeWatchSendTerminalSnapshots(applied)
		jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
		jm.mu.Lock()
	}
	if err := jm.appendWatchRegisteredEvent(cfg); err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	stop := cfg.initProgressStop()
	jm.watches.Put(key, cfg)
	jm.holdRuntimeForTimerLocked(cfg)
	result := watchResultFromConfig(cfg, false)
	run = jm.runs.Get(key.Target)
	scanData, scan, prepErr := jm.prepareAttachScanLocked(cfg, run)
	jm.mu.Unlock()
	jm.startProgressTimer(key, cfg, stop)
	result.Fired = jm.completeAttachScan(cfg, key.Target, scanData, scan, prepErr)
	return result, nil
}

// replaceWatch handles a key that already holds a watch: an identical
// config is a no-op that only settles detached frames, a different one replaces
// it. The caller holds jm.mu and it is released before this returns.
func (jm *jobManager) replaceWatch(key watchKey, existing, cfg *watchConfig) (watch.Result, error) {
	equal, detachedCfgs, dropped, err := jm.persistWatchReplacementLocked(key, cfg)
	if err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	if equal {
		result := watchResultFromConfig(existing, false)
		jm.mu.Unlock()
		jm.removeWatchSendTerminalSnapshots(dropped)
		jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
		return result, nil
	}
	jm.recordWatchEndedLocked(key, existing, "replaced")
	closeWatchConfig(existing)
	stop := cfg.initProgressStop()
	jm.watches.Put(key, cfg)
	result := watchResultFromConfig(cfg, true)
	run := jm.runs.Get(key.Target)
	scanData, scan, prepErr := jm.prepareAttachScanLocked(cfg, run)
	jm.mu.Unlock()
	jm.removeWatchSendTerminalSnapshots(dropped)
	jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
	jm.startProgressTimer(key, cfg, stop)
	result.Fired = jm.completeAttachScan(cfg, key.Target, scanData, scan, prepErr)
	return result, nil
}

// persistWatchReplacementLocked is the shared ordinary/hub replacement
// transaction. The caller holds jm.mu, installs the chosen config only after
// success, and removes returned dropped sends after unlocking. Ordinary timer
// and attach-scan hooks stay with their caller.
func (jm *jobManager) persistWatchReplacementLocked(key watchKey, cfg *watchConfig) (equal bool, detachedCfgs []*watchConfig, dropped []watchSendTerminalSnapshot, err error) {
	existing := jm.watches.Get(key)
	detachedCfgs, detached := jm.detachedWatchSendTerminalSnapshotsLocked(key, jobstore.EventWatchSendDropped, "watch replaced", jm.now())
	equal = existing != nil && existing.configHash == cfg.configHash
	if equal && len(detachedCfgs) == 0 {
		return equal, nil, nil, nil
	}
	var targets []watchConfigTerminalSnapshot
	if existing != nil && !equal {
		targets = append(targets, watchConfigTerminalSnapshot{
			key: key, cfg: existing,
			terminal:   watchSendTerminalSnapshotsLocked(existing, jobstore.EventWatchSendDropped, "watch replaced", jm.now()),
			endReason:  "replaced",
			deliveries: existing.accounting.Deliveries(),
		})
	}
	teardown := watchTeardown{targets: targets, detachedCfgs: detachedCfgs}
	teardown.markRejectingLocked()
	dropped = append(terminalSnapshots(targets), detached...)
	if equal {
		err = jm.appendWatchTeardownBatch(detached, nil)
	} else {
		err = jm.appendWatchReplacementBatch(cfg, targets, dropped)
	}
	if err != nil {
		teardown.rollbackLocked(jm)
	}
	return equal, detachedCfgs, dropped, err
}

// tryTerminalCatchup serves an output_match-only or progress_interval_ms-only
// watch on an already-terminal owned concrete job as a one-shot catch-up.
// Finalizing jobs, missing targets, nested-owned targets, and ineligible
// trigger shapes return handled=false so the caller preserves its target error.
func (jm *jobManager) tryTerminalCatchup(a watch.Request, key watchKey) (watch.Result, bool, error) {
	if !watch.SupportsTerminalCatchup(a) {
		return watch.Result{}, false, nil
	}
	status, reason, terminal, statusErr := jm.terminalWatchTargetStatus(a.Target)
	if statusErr != nil {
		return watch.Result{}, true, statusErr
	}
	if !terminal {
		return watch.Result{}, false, nil
	}
	if sendErr := watch.ValidateSend(a); sendErr != nil {
		return watch.Result{}, true, sendErr
	}
	result, err := jm.runTerminalCatchup(a, key, status, reason)
	return result, true, err
}

func (jm *jobManager) validateWatchTarget(target string) error {
	if watch.IsSessionTarget(target) {
		return nil
	}

	jm.mu.Lock()
	run := jm.runs.Get(target)
	if isWatchableConcreteJobLocked(run) {
		jm.mu.Unlock()
		return nil
	}
	if run != nil && run.Terminal != nil {
		jm.mu.Unlock()
		return watch.TargetTerminalError(target, string(run.Terminal.Status))
	}
	if run != nil && run.Finalize != nil {
		jm.mu.Unlock()
		return watch.TargetTerminalError(target, "finalizing")
	}
	jm.mu.Unlock()

	rec, err := jm.store.LoadJob(target)
	if err != nil {
		return err
	}
	if rec == nil {
		return watch.TargetNotFoundError(target)
	}
	if rec.Status.IsTerminal() {
		return watch.TargetTerminalError(target, string(rec.Status))
	}
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
		return fmt.Errorf("target_not_watchable: job %q is owned by nested session %q; watches must be attached from the owning session", target, rec.OwnerSessionID)
	}

	// Cross-session watch authorization (spec §5.9 target_not_watchable) is
	// settled, in two places, and neither of them is here. Nested-job
	// visibility landed: a forwarded record for a job a descendant owns is in
	// this store, so it reaches the ownership rejection above and is refused.
	// A caller entitled to that job never arrives here at all — the tool routes
	// it first, installing the watch on the OWNER's manager with this session
	// as receiver (session_tools_jobs.go's configureDescendantReceiverWatch),
	// and the authorization is the reachability walk it depends on:
	// resolveDescendantJobOwner (jobs_nested.go) descends only this session's
	// OWN live subtree, so a job owned outside it is never resolved and falls
	// through to the rejection above.
	//
	// So a target that reaches this line is either this manager's own or one
	// already authorized upstream.
	//
	// The guard on the rejection above is TestConfigureWatchRejectsForwardedNestedTarget,
	// and it is the ONLY one: terminalWatchTargetStatus carries its own
	// independent copy of the same ownership check, so
	// TestTerminalCatchupRejectsForwardedNestedTarget stays green if this one is
	// deleted. Two checks, two tests, one each -- do not read either test as
	// cover for the other rule.
	return nil
}

// terminalWatchTargetStatus reports the terminal status of a concrete job
// target, or terminal=false if the target is running, not found, or not
// readable. It mirrors validateWatchTarget's terminal detection but returns the
// raw status for catch-up rather than a formatted error.
//
// A job that is mid-finalize (run.Finalize != nil, run.Terminal still nil) is
// deliberately NOT catch-up-eligible: its output is still settling and its store
// status is still running, so it falls through to terminal=false and the caller
// returns the transient target_terminal "finalizing" error — the model can retry
// once finalize completes. Only a job whose runtime terminal frame is set
// (run.Terminal != nil) or whose store record is terminal (rec.Status.IsTerminal,
// the common post-finalize case after the job is removed from jm.runs) is
// catch-up-eligible, because only then is the retained output final.
//
// A nested-session-owned target is NOT catch-up-eligible regardless of its
// terminal state: validateWatchTarget rejects it with target_not_watchable
// ("watches must be attached from the owning session"), but checks terminality
// before ownership, so a terminal nested-owned job surfaces as target_terminal
// here. Mirroring that ownership rejection keeps catch-up from scanning or firing
// on a job the caller is forbidden to watch.
func (jm *jobManager) terminalWatchTargetStatus(target string) (status jobstore.Status, reason string, terminal bool, err error) {
	if watch.IsSessionTarget(target) {
		return "", "", false, nil
	}
	jm.mu.Lock()
	run := jm.runs.Get(target)
	if run != nil && run.Terminal != nil {
		s := run.Terminal.Status
		jm.mu.Unlock()
		return s, run.Terminal.Reason, true, nil
	}
	if run != nil {
		// Running or finalizing: not catch-up-eligible (see doc comment).
		jm.mu.Unlock()
		return "", "", false, nil
	}
	jm.mu.Unlock()

	rec, err := jm.store.LoadJob(target)
	if err != nil {
		return "", "", false, err
	}
	if rec == nil {
		return "", "", false, nil
	}
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
		// Owned by a nested session: not watchable from here, so not catch-up-
		// eligible. Fall through to the original validateWatchTarget error.
		return "", "", false, nil
	}
	if rec.Status.IsTerminal() {
		return rec.Status, rec.Reason, true, nil
	}
	return "", "", false, nil
}

func isWatchableConcreteJobLocked(run *job.Run) bool {
	return run != nil && run.Terminal == nil && run.Finalize == nil
}

func newWatchConfig(a watch.Request, createdAt time.Time, slot string) (*watchConfig, error) {
	watch.ApplyStableReceiverSend(&a)
	sourceDelegateID := watch.StableSourceID(a)
	eventKinds, wildcardEvents := watch.ResolveEventKinds(a.Events)
	watchID := slot
	if watchID == "" {
		watchID = jobstore.NewWatchID()
	}
	cfg := &watchConfig{
		watchID:            watchID,
		configHash:         watch.ConfigHash(a),
		sourcePublic:       watch.PublicSource(a.Source, a.Target),
		receiverSessionID:  strings.TrimSpace(a.ReceiverSessionID),
		receiverDelegateID: strings.TrimSpace(a.ReceiverDelegateID),
		receiverNotify:     a.ReceiverNotify,
		receiverHoldWake:   a.ReceiverHoldWake,
		target:             a.Target,
		outputMatch:        a.OutputMatch,
		progressIntervalMS: a.ProgressIntervalMS,
		slot:               slot,
		timer:              watch.IsTimer(a),
		oneShot:            a.AfterSeconds > 0,
		timerSeconds:       max(a.AfterSeconds, a.RepeatSeconds),
		note:               a.Note,
		events:             watch.CanonicalEvents(a.Events),
		eventKinds:         eventKinds,
		wildcardEvents:     wildcardEvents,
		eventFilter:        watch.CloneEventFilter(a.EventFilter),
		send:               watch.CloneSend(a.Send),
		generation:         jobstore.NewWatchGeneration(),
		createdAt:          createdAt,
		sourceDelegateID:   sourceDelegateID,
		sourceGeneration:   a.SourceGeneration,
		stableReceiver:     a.StableReceiver,
	}
	if cfg.timer {
		cfg.progressIntervalMS = cfg.timerSeconds * 1000
	}
	// every is valid only with exactly one event kind (enforced by validation).
	if a.Every > 0 && len(a.Events) == 1 {
		cfg.triggerKind = watch.ModelEventKinds[a.Events[0]]
		cfg.triggerEvery = a.Every
	}
	if a.OutputMatch != "" {
		re, err := jobstore.CompileOutputMatch(a.OutputMatch)
		if err != nil {
			return nil, fmt.Errorf("invalid_request: output_match: %w", err)
		}
		cfg.outputMatcher = jobstore.NewOutputMatcher(re)
	}
	return cfg, nil
}
