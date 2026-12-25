package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent"
	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/fspaths"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

// threadStartDetachedTimeout bounds thread/start's admitted sequence once it
// detaches from the connection context: it must comfortably cover the spawn's
// rendezvous wait (30s default) plus the ReadThread and initial StartTurn
// RPCs, while guaranteeing a wedged daemon cannot park the worker forever.
// Var, not const, so tests can shrink the bound.
var threadStartDetachedTimeout = 2 * time.Minute

var (
	hubCanonicalizeDir = fspaths.CanonicalizeDir
	hubResolveLaunch   = launchconfig.Resolve
	hubParseModelRef   = cmdutil.ParseModelRef
	hubRosterRefresh   = func(ctx context.Context, r *hubcore.Roster) error { return r.RefreshAndWait(ctx) }
	hubRosterList      = func(r *hubcore.Roster) []hubcore.LiveEntry { return r.Listing() }
	// rosterOwnershipSnapshot reads ownership error, unconfirmed claims, live
	// entries and the per-PID projection from ONE roster publication. A caller
	// deciding whether a daemon owns a thread — "did the roster establish
	// absence?" — must use this rather than several accessors, because a refresh
	// landing between them can show no claims in the older publication and no
	// live owner in the newer one. It carries the projection because Live dedupes
	// by session; navigation reads Roster.Snapshot directly and needs neither.
	// Tests replace it to drive that interleaving deterministically.
	rosterOwnershipSnapshot = func(r *hubcore.Roster) hubcore.OwnershipSnapshot { return r.OwnershipSnapshot() }
	hubForkSession          = agent.ForkSession
	hubForkSessionAt        = agent.ForkSessionAtUserTurn
	hubAsideSession         = agent.AsideSession
	// hubResolvePlugins resolves a launch's plugin inventory. mgr is the
	// caller's cfg.PluginManager (hubcore.WebConfig): when set, resolution
	// reaches the hub's own already-wired *plugins.Manager — the same one
	// evener/plugin/* and evener/marketplace/* mutations use — instead of a
	// second, unwired Manager. nil falls back to a fresh
	// plugins.NewManager(pluginRoot); every caller that never builds a server
	// (most tests) passes nil and gets that fallback.
	hubResolvePlugins = func(ctx context.Context, pluginRoot string, dirs []string, enabled *[]string, mgr *plugins.Manager) (plugins.LaunchPluginResolution, error) {
		if mgr == nil {
			mgr = plugins.NewManager(pluginRoot)
		}
		return mgr.ResolveForLaunch(ctx, dirs, enabled)
	}
)

// startRefused is a thread/start refusal that came before the hub spawned
// anything: no session exists, so it says the start was not accepted and a
// client may let the person start that draft again (#3184). Like any refusal
// marked so, it asks for no automatic retry: the same start would be refused
// the same way. err stays in the chain behind the wire refusal.
func startRefused(err error, clientMutationID string) (appwire.ThreadStartResponse, error) {
	return appwire.ThreadStartResponse{}, causedWireError{wire: appserver.WireError(err).NotAccepted(clientMutationID), cause: err}
}

func hubThreadStart(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadStartParams) (response appwire.ThreadStartResponse, startErr error) {
	if err := appwire.ValidateOptionalClientMutationID(params.ClientMutationID); err != nil {
		return appwire.ThreadStartResponse{}, err
	}
	remote, forward, err := routeThreadStart(ctx, sources, params)
	if err != nil {
		return startRefused(err, params.ClientMutationID)
	}
	if remote != nil {
		if params.ClientMutationID != "" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, threadStartDetachedTimeout)
			defer cancel()
		}
		return remote.StartThread(ctx, forward)
	}
	return localThreadStart(ctx, cfg, sources, params)
}

func spawnRequestForPlan(cfg hubcore.WebConfig, params appwire.ThreadStartParams, plan localSpawnPlan) hubcore.SpawnRequest {
	return hubcore.SpawnRequest{
		ACPHarness:    plan.acpHarness,
		ConfigOptions: plan.configOptions,
		Project:       plan.resolved.Project,
		Resolved:      plan.resolved,
		WorkingDir:    plan.workingDir,
		PluginRoot:    cfg.PluginRoot,
		AgentsDocPath: hubAgentsDocPath(cfg),
		Provider:      plan.modelRef.Provider,
		Manager:       params.Manager,
	}
}

// creationAcquireError marks a creation record that could not be written: no
// session exists for it, so the request was not accepted. The store's own
// verdicts and the caller's own context ending pass unchanged.
func creationAcquireError(id string, err error) error {
	if _, isWire := errors.AsType[appwire.WireError](err); isWire || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return causedWireError{wire: appserver.WireError(err).NotAccepted(id), cause: err}
}

func acquireCreation(ctx context.Context, cfg hubcore.WebConfig, id, payloadHash string, params appwire.ThreadStartParams, initialTurnMutationID, sessionID string) (hubcore.CreationAcquireResult, error) {
	acq, err := cfg.CreationStore.Acquire(ctx, id, payloadHash, len(params.Input) > 0, initialTurnMutationID, sessionID)
	if err != nil {
		return hubcore.CreationAcquireResult{}, creationAcquireError(id, err)
	}
	return acq, nil
}

func commitKeyedCompleted(store *hubcore.CreationStore, id string, resp appwire.ThreadStartResponse) (appwire.ThreadStartResponse, error) {
	resp.ClientMutationID = id
	resp.Disposition = appwire.MutationDispositionApplied
	if err := store.CommitCompleted(id, resp); err != nil {
		return appwire.ThreadStartResponse{}, err
	}
	return resp, nil
}

func localThreadStart(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadStartParams) (response appwire.ThreadStartResponse, startErr error) {
	id := params.ClientMutationID
	var plan localSpawnPlan
	// sessionID is the ID this launch gives its session, empty when the session
	// program picks its own.
	var initialTurnMutationID, sessionID string
	var acq hubcore.CreationAcquireResult
	if id != "" {
		if !cfg.CreationIdempotencyAvailable() {
			return appwire.ThreadStartResponse{}, appwire.MutationUnknown(id, "creation store is unavailable")
		}
		payloadHash, err := hubcore.CreationPayloadHash(params)
		if err != nil {
			return startRefused(err, id)
		}
		var found bool
		acq, found, err = cfg.CreationStore.LookupExisting(ctx, id, payloadHash)
		if err != nil {
			return appwire.ThreadStartResponse{}, err
		}
		if !found {
			if plan, err = prepareLocalSpawn(ctx, cfg, params); err != nil {
				return startRefused(err, id)
			}
			if len(params.Input) > 0 {
				if initialTurnMutationID, err = identifier.NewClientMutationID(); err != nil {
					return startRefused(appwire.InternalError("create initial turn mutation id: "+err.Error()), id)
				}
			}
			// An ACP harness opens its own conversation before the session is
			// saved, so an absent session would not show that nothing started.
			if plan.acpHarness == "" {
				if sessionID, err = identifier.NewSessionID(); err != nil {
					return startRefused(appwire.InternalError("create session id: "+err.Error()), id)
				}
			}
			if acq, err = acquireCreation(ctx, cfg, id, payloadHash, params, initialTurnMutationID, sessionID); err != nil {
				return appwire.ThreadStartResponse{}, err
			}
		}
		if acq.Response != nil {
			if err := deletionFenceError(cfg, acq.Response.Thread.Evener.Ref, cmp.Or(acq.Response.Thread.SessionID, acq.Response.Thread.ID), id); err != nil {
				return appwire.ThreadStartResponse{}, err
			}
			return *acq.Response, nil
		}
	} else {
		var err error
		if plan, err = prepareLocalSpawn(ctx, cfg, params); err != nil {
			return startRefused(err, "")
		}
	}
	// The mutation is admitted here: every validation has passed and the spawn
	// is about to happen. From this point the outcome must not depend on the
	// connection's fate — a disconnecting client still gets a fully-formed
	// thread (spawn + read + optional initial turn) that reconnect resync
	// discovers via thread/list — so shed PEER-lifetime cancellation, but pair
	// it with an explicit deadline: a wedged sequence may not park the worker
	// with no cancel path (threadStartDetachedTimeout's doc covers sizing).
	// The spawned child is already detached (spawnDaemon uses exec.Command);
	// this shields only the handler's own awaits.
	ctx, cancelDetached := context.WithTimeout(context.WithoutCancel(ctx), threadStartDetachedTimeout)
	defer cancelDetached()
	var createdRef, createdInstanceID string
	var attachPartial bool
	defer func() {
		if startErr != nil && attachPartial && createdRef != "" {
			if id != "" {
				startErr = keyedThreadStartPartialError(startErr, id, createdRef, createdInstanceID)
			} else {
				wire := appserver.WireError(startErr).WithThreadStartPartial(createdRef, createdInstanceID)
				startErr = causedWireError{wire: wire, cause: startErr}
			}
		}
		if id != "" {
			cfg.CreationStore.ReleaseOwner(acq.Owner, response, startErr)
		}
	}()
	if id != "" && acq.Record.State == hubcore.CreationStateSpawned {
		createdRef = acq.Record.CreatedRef
		createdInstanceID = acq.Record.CreatedInstanceID
		attachPartial = true
		resp, err := finishSpawnedLocalCreation(ctx, cfg, sources, params, *acq.Record)
		if err != nil {
			return appwire.ThreadStartResponse{}, err
		}
		return commitKeyedCompleted(cfg.CreationStore, id, resp)
	}
	// settleFromSession answers from the session the record names. It reports
	// false when that session was never started.
	settleFromSession := func() (appwire.ThreadStartResponse, bool, error) {
		resp, started, err := answerStartedSession(ctx, cfg, sources, params, *acq.Record)
		if started {
			createdRef, attachPartial = acq.Record.CreatedRef, true
		}
		if err != nil || !started {
			return appwire.ThreadStartResponse{}, err != nil, err
		}
		resp, err = commitKeyedCompleted(cfg.CreationStore, id, resp)
		return resp, true, err
	}
	// While the program of an earlier launch may still be coming up, a refusal
	// leaves the record as it is: it alone names the session that program saves.
	earlierLaunchOpen := false
	if id != "" && acq.Record.CreatedSessionID != sessionID {
		// The record is of an earlier launch, which may have started its session.
		if resp, settled, err := settleFromSession(); settled {
			return resp, err
		}
		earlierLaunchOpen = time.Since(acq.Record.UpdatedAt).Abs() < evenerLaunchCheckTimeout+registrationTimeout(cfg)
		var err error
		if plan, err = prepareLocalSpawn(ctx, cfg, params); err != nil {
			if earlierLaunchOpen {
				return appwire.ThreadStartResponse{}, creationOutcomeUnknown(err, id)
			}
			_ = cfg.CreationStore.RollbackSpawning(id)
			return startRefused(err, id)
		}
		sessionID, initialTurnMutationID = acq.Record.CreatedSessionID, acq.Record.InitialTurnMutationID
	}
	spawn := spawnRequestForPlan(cfg, params, plan)
	spawn.SessionID = sessionID
	spawn.ForgetSessionID = func() error {
		if earlierLaunchOpen {
			return errors.New("an earlier launch of this session may still be coming up")
		}
		sessionID = ""
		return cfg.CreationStore.ForgetSessionName(id)
	}
	entry, err := cfg.Spawner.Spawn(ctx, spawn)
	if err != nil {
		// A refusal that names an absent program keeps that fact as data.
		wire := appwire.HubLaunchError(err.Error())
		if typed, ok := missingHarnessWire(err); ok {
			wire = typed
		}
		diagnostic, hasDiagnostic := acplaunch.DiagnosticOf(err)
		if id == "" {
			return appwire.ThreadStartResponse{}, withWireDiagnostic(wire, diagnostic, hasDiagnostic)
		}
		refused := spawnRefusedBeforeCreation(err, plan.acpHarness)
		if !refused && sessionID != "" {
			if launchRefusalIsOwnership(err) && !awaitSessionRegistration(ctx, cfg, *acq.Record) {
				return appwire.ThreadStartResponse{}, creationOutcomeUnknown(err, id)
			}
			if resp, settled, err := settleFromSession(); settled {
				return resp, err
			}
			// The program has ended and saved nothing.
			refused = true
		}
		if refused && earlierLaunchOpen {
			return appwire.ThreadStartResponse{}, creationOutcomeUnknown(err, id)
		}
		if refused {
			_ = cfg.CreationStore.RollbackSpawning(id)
			return appwire.ThreadStartResponse{}, causedWireError{wire: withWireDiagnostic(wire.NotAccepted(id), diagnostic, hasDiagnostic), cause: err}
		}
		_ = cfg.CreationStore.MarkUncertain(id)
		return appwire.ThreadStartResponse{}, withWireDiagnostic(appwire.MutationUnknown(id, err.Error()), diagnostic, hasDiagnostic)
	}
	rosterRefreshed := false
	if id != "" {
		if entry.ThreadID == "" && entry.SessionID == "" && cfg.Roster != nil {
			rosterRefreshed = refreshSpawnedEntryIdentity(ctx, cfg.Roster, &entry) == nil
		}
		if entry.ThreadID == "" && entry.SessionID == "" {
			_ = cfg.CreationStore.MarkUncertain(id)
			return appwire.ThreadStartResponse{}, appwire.MutationUnknown(id, "spawned daemon reported no thread identity")
		}
		createdRef = localSpawnWorkspaceRef(entry)
		createdInstanceID = localSpawnInstanceID(entry, appwire.Thread{})
		published, err := cfg.CreationStore.CommitSpawned(id, createdRef, cmp.Or(entry.SessionID, entry.ThreadID), createdInstanceID)
		if err != nil {
			if published {
				attachPartial = true
				return appwire.ThreadStartResponse{}, causedWireError{wire: appwire.Unavailable(err.Error()), cause: err}
			}
			_ = cfg.CreationStore.MarkUncertain(id)
			return appwire.ThreadStartResponse{}, appwire.MutationUnknown(id, err.Error()).WithThreadStartPartial(createdRef, createdInstanceID)
		}
		attachPartial = true
	} else if entry.ThreadID != "" || entry.SessionID != "" {
		createdRef = localSpawnWorkspaceRef(entry)
		createdInstanceID = localSpawnInstanceID(entry, appwire.Thread{})
		attachPartial = true
	}
	resp, err := finishLocalThreadStart(ctx, cfg, sources, params, plan, entry, initialTurnMutationID, &createdInstanceID, rosterRefreshed)
	if err != nil {
		return appwire.ThreadStartResponse{}, err
	}
	if id == "" {
		return resp, nil
	}
	return commitKeyedCompleted(cfg.CreationStore, id, resp)
}

func keyedThreadStartPartialError(err error, clientMutationID, ref, instanceID string) error {
	wire := appserver.WireError(err).WithThreadStartPartial(ref, instanceID)
	if data, ok := wire.Data.(appwire.ThreadStartPartialErrorData); ok {
		data.ClientMutationID = clientMutationID
		if !isTargetDeletedError(err) && !isSessionRecoveryAdmissionError(err) && data.RetryDisposition == appwire.RetryDispositionBlocked {
			data.RetryDisposition = ""
		}
		wire.Data = data
	}
	return causedWireError{wire: wire, cause: err}
}

// answerStartedSession answers for a keyed start from the session its record
// names, and reports false when that session was never started. A session whose
// program died before it saved anything a resume can read was never started.
func answerStartedSession(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadStartParams, rec hubcore.CreationRecord) (response appwire.ThreadStartResponse, started bool, err error) {
	id := params.ClientMutationID
	if err := deletionFenceError(cfg, rec.CreatedRef, rec.CreatedSessionID, id); err != nil {
		return appwire.ThreadStartResponse{}, true, err
	}
	if !sessionRegistered(cfg, rec) {
		_, saved, err := savedSession(ctx, cfg, rec.CreatedSessionID)
		if err != nil {
			return appwire.ThreadStartResponse{}, false, creationOutcomeUnknown(err, id)
		}
		if !saved {
			return appwire.ThreadStartResponse{}, false, nil
		}
	}
	// From here on only this session answers the request, even once its files
	// are gone. A record that cannot be written still names it.
	_, _ = cfg.CreationStore.CommitSpawned(id, rec.CreatedRef, rec.CreatedSessionID, "")
	response, err = finishSpawnedLocalCreation(ctx, cfg, sources, params, rec)
	if launchRefusalIsOwnership(err) {
		// The session's program saved it and has yet to register.
		if !awaitSessionRegistration(ctx, cfg, rec) {
			return appwire.ThreadStartResponse{}, true, creationOutcomeUnknown(err, id)
		}
		response, err = finishSpawnedLocalCreation(ctx, cfg, sources, params, rec)
	}
	return response, true, err
}

// sessionRegistered reports whether a program registered itself for the session
// rec names.
func sessionRegistered(cfg hubcore.WebConfig, rec hubcore.CreationRecord) bool {
	entries, err := rendezvous.List(cfg.RunDir)
	return err == nil && slices.ContainsFunc(entries, func(e rendezvous.Entry) bool { return entryServesCreation(e, rec) })
}

func entryServesCreation(e rendezvous.Entry, rec hubcore.CreationRecord) bool {
	return e.SessionID == rec.CreatedSessionID || e.ThreadID == rec.CreatedSessionID || localSpawnWorkspaceRef(e) == rec.CreatedRef
}

// registrationTimeout is how long a session program may take to register itself.
func registrationTimeout(cfg hubcore.WebConfig) time.Duration {
	return cmp.Or(cfg.SpawnTimeout, 30*time.Second)
}

// awaitSessionRegistration waits, as long as a launch may take, for the program
// that holds the session rec names to register itself.
func awaitSessionRegistration(ctx context.Context, cfg hubcore.WebConfig, rec hubcore.CreationRecord) bool {
	ctx, cancel := context.WithTimeout(ctx, registrationTimeout(cfg))
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for !sessionRegistered(cfg, rec) {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
	return true
}

func finishSpawnedLocalCreation(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadStartParams, rec hubcore.CreationRecord) (appwire.ThreadStartResponse, error) {
	if err := deletionFenceError(cfg, rec.CreatedRef, rec.CreatedSessionID, params.ClientMutationID); err != nil {
		return appwire.ThreadStartResponse{}, err
	}
	var thread appwire.Thread
	var source appsource.Source
	var liveEntry *rendezvous.Entry
	live := false
	if cfg.Roster != nil {
		_ = hubRosterRefresh(ctx, cfg.Roster)
		_, live = liveDaemonForThread(cfg.Roster, rec.CreatedSessionID)
	}
	if cfg.Roster == nil || live {
		if s, err := sourceForThread(sources, rec.CreatedRef, rec.CreatedSessionID); err == nil {
			readResp, readErr := s.ReadThread(ctx, appwire.ThreadReadParams{Ref: rec.CreatedRef})
			if readErr == nil {
				thread = annotateThreadProject(applyHubCapabilities(cfg, readResp.Thread))
				source = s
			} else if live || !isDeadSessionError(readErr) {
				return appwire.ThreadStartResponse{}, readErr
			}
		}
	}
	if source == nil && cfg.RunDir != "" {
		if entries, listErr := rendezvous.List(cfg.RunDir); listErr == nil {
			for _, e := range entries {
				if e.Protocol != appwire.ProtocolVersion || e.Endpoint == "" {
					continue
				}
				if !entryServesCreation(e, rec) {
					continue
				}
				read := func(ctx context.Context) (appwire.ThreadReadResponse, error) {
					return readSpawnedLocalThread(ctx, sources, e)
				}
				var readResp appwire.ThreadReadResponse
				var readErr error
				if cfg.Roster != nil && !cfg.Roster.HasConfirmedEntry(e) {
					readResp, readErr = cfg.Roster.ReadSpawnedThread(ctx, e, read)
				} else {
					readResp, readErr = read(ctx)
				}
				if readErr == nil {
					if local, err := spawnedLocalDaemonSource(sources); err == nil {
						thread = annotateThreadProject(applyHubCapabilities(cfg, readResp.Thread))
						source = local
						entryCopy := e
						liveEntry = &entryCopy
					}
				} else if !isDeadSessionError(readErr) && !isSessionUnavailableError(readErr) {
					return appwire.ThreadStartResponse{}, readErr
				}
				break
			}
		}
	}
	if source == nil {
		if cfg.Past != nil {
			if _, ok := cfg.Past.Find(rec.CreatedSessionID); !ok {
				_, _ = cfg.Past.Rebuild()
			}
		}
		if !rec.HasInitialInput {
			pastResp, ok, pastErr := pastThreadReadResponse(ctx, cfg, appwire.ThreadReadParams{Ref: rec.CreatedRef, ThreadID: rec.CreatedSessionID})
			if pastErr != nil {
				return appwire.ThreadStartResponse{}, pastErr
			}
			if !ok {
				return appwire.ThreadStartResponse{}, appwire.Unavailable("spawned session is not available: " + rec.CreatedRef)
			}
			return appwire.ThreadStartResponse{Thread: annotateThreadProject(applyHubCapabilities(cfg, pastResp.Thread))}, nil
		}
		resumed, resumeErr := hubThreadAutoResume(ctx, cfg, sources, appwire.ThreadResumeParams{Ref: rec.CreatedRef, Session: rec.CreatedSessionID})
		if resumeErr != nil {
			return appwire.ThreadStartResponse{}, resumeErr
		}
		thread = resumed.Thread
		var err error
		source, err = sourceForThread(sources, rec.CreatedRef, rec.CreatedSessionID)
		if err != nil {
			return appwire.ThreadStartResponse{}, err
		}
	}
	if !rec.HasInitialInput {
		return appwire.ThreadStartResponse{Thread: thread}, nil
	}
	expectedInstanceID := cmp.Or(rec.CreatedInstanceID, thread.Evener.InstanceID, rec.CreatedSessionID)
	startEpoch := sessionRecoveryState(cfg, rec.CreatedRef, rec.CreatedSessionID).Epoch
	turn, err := startInitialThreadTurn(ctx, cfg, source, rec.CreatedRef, rec.CreatedSessionID, expectedInstanceID, rec.InitialTurnMutationID, startEpoch, thread, liveEntry, params.Input)
	if err != nil {
		return appwire.ThreadStartResponse{}, err
	}
	return appwire.ThreadStartResponse{Thread: thread, Turn: turn}, nil
}

func startInitialThreadTurn(
	ctx context.Context,
	cfg hubcore.WebConfig,
	source appsource.Source,
	ref, sessionID, expectedInstanceID, clientMutationID string,
	startEpoch uint64,
	thread appwire.Thread,
	liveEntry *rendezvous.Entry,
	input []appwire.InputItem,
) (appwire.Turn, error) {
	if err := appwire.ValidateSkillInputSupport(input, thread.Evener.Capabilities.SkillInput); err != nil {
		return appwire.Turn{}, appwire.InvalidParams(err.Error())
	}
	if err := appwire.ValidateCommandInputSupport(input, thread.Evener.Capabilities.CommandInput); err != nil {
		return appwire.Turn{}, appwire.InvalidParams(err.Error())
	}
	if err := appwire.ValidateFileInputSupport(input, thread.Evener.Capabilities.FileInput); err != nil {
		return appwire.Turn{}, appwire.InvalidParams(err.Error())
	}
	turnParams := appwire.TurnStartParams{
		Ref: ref, ClientMutationID: clientMutationID, ExpectedInstanceID: expectedInstanceID, Input: input,
	}
	turnResp, err := withDeletionTargetOwnership(ctx, cfg, ref, sessionID, clientMutationID, func() (appwire.TurnStartResponse, error) {
		if err := sessionActionRecoveryError(ctx, cfg, ref, sessionID, startEpoch); err != nil {
			return appwire.TurnStartResponse{}, err
		}
		if liveEntry != nil {
			if local, ok := source.(*appsource.LocalDaemonSource); ok {
				return local.StartTurnAtEntry(ctx, *liveEntry, turnParams)
			}
		}
		return source.StartTurn(ctx, turnParams)
	})
	return turnResp.Turn, err
}

func refreshSpawnedEntryIdentity(ctx context.Context, roster *hubcore.Roster, entry *rendezvous.Entry) error {
	if err := hubRosterRefresh(ctx, roster); err != nil {
		return err
	}
	if entry.ThreadID != "" && entry.SessionID != "" {
		return nil
	}
	for _, live := range hubRosterList(roster) {
		if live.PID != entry.PID {
			continue
		}
		if entry.ThreadID == "" {
			entry.ThreadID = live.SessionID
		}
		if entry.SessionID == "" {
			entry.SessionID = live.SessionID
		}
		break
	}
	return nil
}

func finishLocalThreadStart(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadStartParams, plan localSpawnPlan, entry rendezvous.Entry, initialTurnMutationID string, createdInstanceID *string, rosterRefreshed bool) (appwire.ThreadStartResponse, error) {
	var err error
	canUseSpawnEntry := entry.Protocol == appwire.ProtocolVersion && entry.Endpoint != "" && entry.ThreadID != ""
	if cfg.Roster != nil && !rosterRefreshed {
		if err := refreshSpawnedEntryIdentity(ctx, cfg.Roster, &entry); err != nil {
			if !canUseSpawnEntry {
				return appwire.ThreadStartResponse{}, appwire.Unavailable(err.Error())
			}
			// Spawning already established this daemon's identity. An unrelated
			// discovery failure must not hide its identity or discard initial input.
			componentlog.NewWriter("hub", hubDiagnosticOutput()).Info(fmt.Sprintf(
				"spawned session %s; roster refresh failed: %v", entry.ThreadID, err))
		}
	}
	ref := localSpawnWorkspaceRef(entry)
	var source appsource.Source
	if canUseSpawnEntry {
		// Exact-entry RPCs share the persistent source's recovery cancellation.
		source, err = spawnedLocalDaemonSource(sources)
	} else {
		source, err = sourceForThread(sources, ref, "")
	}
	if err != nil {
		if entry.ThreadID == "" {
			return appwire.ThreadStartResponse{}, err
		}
		thread := appwire.Thread{
			ID:            entry.ThreadID,
			SessionID:     entry.SessionID,
			Preview:       entry.SessionID,
			ModelProvider: plan.modelRef.Provider,
			CWD:           plan.workingDir,
			Source:        "local",
			Status:        appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener:        appwire.EvenerThread{Ref: ref, InstanceID: localSpawnInstanceID(entry, appwire.Thread{})},
		}
		thread = applyHubCapabilities(cfg, thread)
		thread = annotateThreadProject(thread)
		return appwire.ThreadStartResponse{Thread: thread}, nil
	}
	startEpoch := sessionRecoveryState(cfg, ref, "").Epoch
	read := func(ctx context.Context) (appwire.ThreadReadResponse, error) {
		if canUseSpawnEntry {
			return readSpawnedLocalThread(ctx, sources, entry)
		}
		return source.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref})
	}
	var threadResp appwire.ThreadReadResponse
	if cfg.Roster != nil && canUseSpawnEntry {
		if !cfg.Roster.HasConfirmedEntry(entry) {
			threadResp, err = cfg.Roster.ReadSpawnedThread(ctx, entry, read)
			if err != nil && threadResp.Thread.ID != "" {
				return appwire.ThreadStartResponse{}, appwire.Unavailable(err.Error())
			}
		} else {
			threadResp, err = read(ctx)
		}
	} else {
		threadResp, err = read(ctx)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || isSessionRecoveryAdmissionError(err) {
		return appwire.ThreadStartResponse{}, err
	}
	if err != nil {
		threadResp.Thread = appwire.Thread{
			ID: entry.ThreadID, SessionID: entry.SessionID, CWD: plan.workingDir,
			Source: "local", Evener: appwire.EvenerThread{Ref: ref, InstanceID: localSpawnInstanceID(entry, appwire.Thread{})},
		}
	}
	expectedInstanceID := localSpawnInstanceID(entry, threadResp.Thread)
	*createdInstanceID = expectedInstanceID
	threadResp.Thread = applyHubCapabilities(cfg, threadResp.Thread)
	threadResp.Thread = annotateThreadProject(threadResp.Thread)
	if len(params.Input) == 0 {
		return appwire.ThreadStartResponse{Thread: threadResp.Thread}, nil
	}
	clientMutationID := initialTurnMutationID
	if clientMutationID == "" {
		clientMutationID, err = identifier.NewClientMutationID()
		if err != nil {
			return appwire.ThreadStartResponse{}, appwire.InternalError("create initial turn mutation id: " + err.Error())
		}
	}
	var liveEntry *rendezvous.Entry
	if canUseSpawnEntry {
		source, err = spawnedLocalDaemonSource(sources)
		if err != nil {
			return appwire.ThreadStartResponse{}, err
		}
		liveEntry = &entry
	}
	turn, err := startInitialThreadTurn(ctx, cfg, source, ref, "", expectedInstanceID, clientMutationID, startEpoch, threadResp.Thread, liveEntry, params.Input)
	if err == nil {
		threadResp.Thread = restampStartedThreadScratch(cfg, threadResp.Thread)
	}
	return appwire.ThreadStartResponse{Thread: threadResp.Thread, Turn: turn}, err
}

// restampStartedThreadScratch re-reads the session's fresh meta after its
// initial turn. An unsandboxed turn-1 file upload creates the scratch
// directory while the turn runs, after the pre-turn read already answered the
// capabilities; the start response must announce the same root the /doc/file
// route then serves.
func restampStartedThreadScratch(cfg hubcore.WebConfig, thread appwire.Thread) appwire.Thread {
	if scratch := hubScratchDir(cfg, thread.Evener.Ref); scratch != "" {
		thread.Evener.ScratchDir = scratch
	}
	return thread
}

// routeThreadStart checks a thread/start's input and routing, and names the
// source it goes to: another host's (with the params to forward), or nil for
// this hub's own spawner. Everything it refuses, it refuses before any session
// exists.
func routeThreadStart(ctx context.Context, sources *appsource.Registry, params appwire.ThreadStartParams) (appsource.Source, appwire.ThreadStartParams, error) {
	if err := validateAppWireInputItems(params.Input); err != nil {
		return nil, appwire.ThreadStartParams{}, appwire.InvalidParams(err.Error())
	}
	if containsFileInputItem(params.Input) {
		if _, err := appwire.NormalizeMutationInput(params.Input); err != nil {
			return nil, appwire.ThreadStartParams{}, appwire.InvalidParams(err.Error())
		}
	}
	sourceID := launchSourceID(params)
	forward := params
	forward.Source = sourceID
	if err := checkHarnessInput(params); err != nil {
		return nil, appwire.ThreadStartParams{}, err
	}
	if err := guardRemoteSpawnSource(ctx, sourceID); err != nil {
		return nil, appwire.ThreadStartParams{}, err
	}
	if sourceID != "" && sourceID != "local" {
		source, ok := sources.Source(sourceID)
		if !ok || source == nil {
			return nil, appwire.ThreadStartParams{}, appwire.Unavailable("spawn source is not available: " + sourceID)
		}
		if containsFileInputItem(params.Input) && !sourceFileInputSupported(source) {
			return nil, appwire.ThreadStartParams{}, appwire.InvalidParams("file input is unsupported on source " + sourceID)
		}
		return source, forward, nil
	}
	return nil, appwire.ThreadStartParams{}, nil
}

func checkHarnessInput(params appwire.ThreadStartParams) error {
	if foreignHarness(params.Harness) {
		for _, item := range params.Input {
			if item.Type != "text" {
				return appwire.InvalidParams("ACP harnesses accept only text input")
			}
		}
	}
	return nil
}

type fileInputSupportSource interface {
	FileInputSupportedIfAttached() bool
}

func sourceFileInputSupported(source appsource.Source) bool {
	support, ok := source.(fileInputSupportSource)
	return ok && support.FileInputSupportedIfAttached()
}

// localSpawnPlan is what a local thread/start spawns with, once every check
// before the spawn has passed.
type localSpawnPlan struct {
	acpHarness    string
	workingDir    string
	resolved      launchconfig.Resolved
	modelRef      cmdutil.ModelRef
	configOptions []appwire.HarnessConfigOptionChoice
}

// admitACPLaunch reads launch layers only to detect isolation the owner cannot
// enforce. A checkout cannot change the profile, its process env, or its state root.
func admitACPLaunch(cfg hubcore.WebConfig, workingDir string) (identifier.Project, error) {
	return launchconfig.AdmitACPLaunch(hubLaunchConfigRoot(cfg), workingDir)
}

// validateHarnessConfigOptions normalizes the client's chosen config option
// values. The harness ignores choices it does not recognize; the hub only
// rejects structurally empty entries that could never name a value.
func validateHarnessConfigOptions(choices []appwire.HarnessConfigOptionChoice) ([]appwire.HarnessConfigOptionChoice, error) {
	if len(choices) == 0 {
		return nil, nil
	}
	out := make([]appwire.HarnessConfigOptionChoice, 0, len(choices))
	for _, choice := range choices {
		if strings.TrimSpace(choice.ConfigID) == "" || strings.TrimSpace(choice.Value) == "" {
			return nil, appwire.InvalidParams("config options need an option id and a value")
		}
		out = append(out, appwire.HarnessConfigOptionChoice{ConfigID: strings.TrimSpace(choice.ConfigID), Value: strings.TrimSpace(choice.Value)})
	}
	return out, nil
}

// enforceHostSandboxFloor refuses a native thread/start whose per-launch
// sandbox is weaker than the host's global launch layer. thread/start carries
// no caller identity, so the global layer is the only host-wide floor a
// sandboxed session cannot waive with launchOverrides.
func enforceHostSandboxFloor(resolved launchconfig.Resolved) error {
	hostName := strings.TrimSpace(resolved.Layers[launchconfig.LayerGlobal].Sandbox)
	launchRaw := resolved.Layers[launchconfig.LayerLaunch].Sandbox
	if launchRaw == "" || launchconfig.SandboxIsOff(hostName) {
		return nil
	}
	launchName := strings.TrimSpace(launchRaw)
	host, hostOK := parseHostSandboxFloorMode(hostName)
	if !hostOK {
		// The host's own launch-config diagnostic reports a bad global mode.
		return nil
	}
	launch, err := agentsandbox.ParseMode(launchName)
	if err != nil {
		return appwire.InvalidParams("launchOverrides.sandbox is not a known sandbox mode")
	}
	if launch.AtLeastAsConfining(host) {
		return nil
	}
	return appwire.InvalidParams("launchOverrides.sandbox may not weaken the host sandbox")
}

// parseHostSandboxFloorMode parses the host operand. The boolean is false
// for a mode the floor cannot compare; host misconfiguration has its own
// launch-config diagnostic, so the caller deliberately skips the floor.
func parseHostSandboxFloorMode(name string) (agentsandbox.Mode, bool) {
	mode, err := agentsandbox.ParseMode(name)
	if err != nil {
		return agentsandbox.ModeOff, false
	}
	return mode, true
}

// hubModelInstanceDisabled reports only a known hub-off provider. Invalid or
// unqualified refs remain for the launch config's existing validation paths;
// a full model id the primary instance serves stays on that instance even when
// its prefix names a hub-off provider.
func hubModelInstanceDisabled(cfg hubcore.WebConfig, primaryInstance, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || cfg.Registry == nil {
		return false
	}
	reg := cfg.Registry.Get()
	if reg == nil {
		return false
	}
	if primaryInstance != "" && reg.ServesModel(primaryInstance, raw) {
		return false
	}
	ref, err := hubParseModelRef(raw)
	if err != nil || ref.Provider == "" {
		return false
	}
	disabled, ok := reg.InstanceDisabled(ref.Provider)
	return ok && disabled
}

// hubQualifyFastCheapModel keeps an inherited fast-cheap ref on the primary
// instance when its disabled provider prefix is bypassed by a full model ID
// the primary serves. Genuine cross-instance refs keep their provider; disabled
// refs the primary does not serve are cleared.
func hubQualifyFastCheapModel(cfg hubcore.WebConfig, primaryInstance, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || cfg.Registry == nil {
		return raw
	}
	reg := cfg.Registry.Get()
	if reg == nil {
		return raw
	}
	ref, err := hubParseModelRef(raw)
	if err != nil || ref.Provider == "" {
		return raw
	}
	disabled, ok := reg.InstanceDisabled(ref.Provider)
	if !ok || !disabled {
		return raw
	}
	if primaryInstance != "" && reg.ServesModel(primaryInstance, raw) {
		return primaryInstance + "/" + raw
	}
	return ""
}

// prepareLocalSpawn runs every check a local thread/start makes before it
// spawns: the working directory, the launch config, the model and plugins, and
// a caller still waiting. Everything it refuses, it refuses before any session
// exists.
func prepareLocalSpawn(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadStartParams) (localSpawnPlan, error) {
	if err := checkHarnessInput(params); err != nil {
		return localSpawnPlan{}, err
	}
	if cfg.Spawner == nil {
		return localSpawnPlan{}, wireRefusal(appwire.Unavailable, errSpawnerNotConfigured)
	}
	workingDir := params.CWD
	if workingDir != "" {
		resolved, err := hubCanonicalizeDir(workingDir)
		if err != nil {
			return localSpawnPlan{}, appwire.InvalidParams("cwd: " + err.Error())
		}
		workingDir = resolved
	}
	if id := strings.TrimSpace(params.Harness); foreignHarness(id) {
		if params.Model != "" || params.ModelProvider != "" || params.Profile != "" || params.ReasoningEffort != "" || params.NonInteractive != nil || params.Manager || (params.LaunchOverrides != nil && !reflect.ValueOf(*params.LaunchOverrides).IsZero()) {
			return localSpawnPlan{}, appwire.InvalidParams("ACP harnesses do not accept native launch options")
		}
		configOptions, err := validateHarnessConfigOptions(params.ConfigOptions)
		if err != nil {
			return localSpawnPlan{}, err
		}
		if _, err := lookupACPProfile(id); err != nil {
			d, ok := hubRefusalDiagnostic(ctx, id, acpdiag.LauncherSession, workingDir, err, false)
			return localSpawnPlan{}, withWireDiagnostic(harnessLaunchRefusal(err), d, ok)
		}
		project, err := admitACPLaunch(cfg, workingDir)
		if err != nil {
			return localSpawnPlan{}, admissionRefusal(ctx, id, acpdiag.LauncherSession, workingDir, err)
		}
		if err := ctx.Err(); err != nil {
			return localSpawnPlan{}, launchRefusal(err)
		}
		return localSpawnPlan{acpHarness: id, workingDir: workingDir, resolved: launchconfig.Resolved{Project: project}, configOptions: configOptions}, nil
	}
	if len(params.ConfigOptions) > 0 {
		return localSpawnPlan{}, appwire.InvalidParams("config options belong to an ACP harness launch")
	}
	var overrides launchconfig.Layer
	if params.LaunchOverrides != nil {
		overrides = launchconfig.FromWire(*params.LaunchOverrides)
	}
	explicitModel := strings.TrimSpace(overrides.Model) != "" || strings.TrimSpace(params.Model) != ""
	// Legacy scalar fields win over launchOverrides (per spec §5.4).
	if params.Model != "" {
		model := params.Model
		if params.ModelProvider != "" && !strings.HasPrefix(params.Model, params.ModelProvider+"/") {
			model = params.ModelProvider + "/" + params.Model
		}
		modelRef, err := hubParseModelRef(model)
		if err != nil {
			return localSpawnPlan{}, appwire.InvalidParams(err.Error())
		}
		overrides.Model = modelRef.Qualified()
	}
	if params.Profile != "" {
		overrides.Agent = params.Profile
	}
	if params.ReasoningEffort != "" {
		overrides.ReasoningEffort = params.ReasoningEffort
	}
	if params.NonInteractive != nil {
		v := *params.NonInteractive
		overrides.NonInteractive = &v
	}
	// launch.toml is user-editable configuration (Hub UI's Launch settings
	// tab, or hand-edited), so its root is the config root, not
	// cfg.HubStateRoot (machine-generated state: auth-token, index.db,
	// deletions/).
	spawnResolved, resolveErr := hubResolveLaunch(hubLaunchConfigRoot(cfg), workingDir, overrides)
	if resolveErr != nil {
		return localSpawnPlan{}, resolveErr
	}
	if err := enforceHostSandboxFloor(spawnResolved); err != nil {
		return localSpawnPlan{}, err
	}
	// The env floor (EVENER_MODEL etc.) applies to the spawn decision too,
	// matching the agent's own flag > env fallback: a session started now
	// would run with the env model, so the required-model gate must accept
	// it and the spawned child must receive it. Layers and per-launch
	// overrides still win — the floor only fills what nothing else set.
	// Env only, deliberately NOT the builtin floor: the agent applies its
	// own builtins, and pinning them in the hub's argv would skew across
	// versions (ApplyEnvDefaults' doc comment).
	spawnResolved = launchconfig.ApplyEnvDefaults(spawnResolved, os.Getenv, launchconfig.LaunchOptionSchema())
	resolvedModel := strings.TrimSpace(spawnResolved.Effective.Model)
	if resolvedModel == "" {
		return localSpawnPlan{}, appwire.InvalidParams("model is required")
	}
	modelRef, err := hubParseModelRef(resolvedModel)
	if err != nil {
		return localSpawnPlan{}, appwire.InvalidParams(err.Error())
	}
	// With no explicit draft model, an ambient default from launch config or
	// the environment must not opt into a hub-off instance. Explicit choices
	// remain valid, and saved-session resume does not pass through this path.
	if !explicitModel && cfg.Registry != nil {
		if disabled, ok := cfg.Registry.Get().InstanceDisabled(modelRef.Provider); ok && disabled {
			return localSpawnPlan{}, appwire.InvalidParams("the ambient default instance is disabled; choose a model explicitly")
		}
	}
	// Inherited secondary models follow the same availability boundary. Explicit
	// per-launch secondary choices are intentional opt-ins and stay untouched.
	if cfg.Registry != nil {
		if overrides.FastCheapModel == "" {
			spawnResolved.Effective.FastCheapModel = hubQualifyFastCheapModel(cfg, modelRef.Provider, spawnResolved.Effective.FastCheapModel)
		}
		if overrides.ModelFallbacks == nil && spawnResolved.Effective.ModelFallbacks != nil {
			filtered := make([]string, 0, len(*spawnResolved.Effective.ModelFallbacks))
			for _, fallback := range *spawnResolved.Effective.ModelFallbacks {
				if !hubModelInstanceDisabled(cfg, modelRef.Provider, fallback) {
					filtered = append(filtered, fallback)
				}
			}
			spawnResolved.Effective.ModelFallbacks = &filtered
		}
	}
	modelErr := validateEvenerLaunchModel(ctx, cfg, modelRef, workingDir)
	if err := modelErr; err != nil {
		return localSpawnPlan{}, err
	}
	pluginResolution, pluginErr := hubResolvePlugins(ctx, cfg.PluginRoot, spawnResolved.Effective.PluginDirs, spawnResolved.Effective.EnabledPlugins, cfg.PluginManager)
	if pluginErr != nil {
		// A resolver failure is fatal when a selection has to be honoured, and
		// always when the failure IS the caller leaving: the next thing this
		// handler does is detach from the request context and spawn, so a
		// cancellation walked past here becomes a session started for a client
		// that has gone. Everything else falls through to a launch with
		// whatever the resolver could list.
		if spawnResolved.Effective.EnabledPlugins != nil ||
			errors.Is(pluginErr, context.Canceled) || errors.Is(pluginErr, context.DeadlineExceeded) {
			return localSpawnPlan{}, launchRefusal(pluginErr)
		}
	} else if err := pluginResolution.ValidateSelection(); err != nil {
		return localSpawnPlan{}, invalidParamsFor(err)
	}
	// One last look at the connection before the handler stops listening to
	// it. Everything above is validation, and a request the caller abandoned
	// while it ran must not become a session: past the detach below, nothing
	// asks about the caller again.
	if err := ctx.Err(); err != nil {
		return localSpawnPlan{}, launchRefusal(err)
	}
	return localSpawnPlan{workingDir: workingDir, resolved: spawnResolved, modelRef: modelRef}, nil
}

func localSpawnWorkspaceRef(entry rendezvous.Entry) string {
	threadID := strings.TrimSpace(entry.ThreadID)
	if threadID == "" {
		threadID = strings.TrimSpace(entry.SessionID)
	}
	return appsource.LocalDaemonWorkspaceRef(appwire.LocalSourceID, entry, threadID)
}

func localSpawnInstanceID(entry rendezvous.Entry, thread appwire.Thread) string {
	for _, candidate := range []string{
		entry.InstanceID,
		entry.SessionID,
		thread.Evener.InstanceID,
		entry.ThreadID,
	} {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			return candidate
		}
	}
	return ""
}

func launchSourceID(params appwire.ThreadStartParams) string { return strings.TrimSpace(params.Source) }

func foreignHarness(id string) bool {
	id = strings.TrimSpace(id)
	return id != "" && id != "evener" && id != "local"
}

// errResumeOwnerExitUnconfirmed refuses a recovery resume while the previous
// owner's exit is not proven, so no replacement launches beside it.
var errResumeOwnerExitUnconfirmed = errors.New("resume owner exit is unconfirmed; verify the existing process before launching a replacement")

// errSpawnerNotConfigured refuses a local launch on a hub with no spawner.
var errSpawnerNotConfigured = errors.New("spawner not configured")

// modelPickNeedsStartError refuses a model-carrying resume that finds the
// session already served by a live daemon that can actually serve its read.
// The pick is a start-time property: a resume that starts no session has no
// session start to apply the model at, and silently resuming on the old model
// is exactly the cold-pick failure the fold exists to remove. Callers run it
// only after the owner's read succeeds, so an owner that appears in discovery
// but cannot serve the read still reaches the replacement path. The live
// session takes the pick through thread/model/set's direct path instead.
func modelPickNeedsStartError(modelOverride string, sessionID string) error {
	if modelOverride == "" {
		return nil
	}
	return appwire.Conflict("session " + localAppRef(sessionID) + " is already running; pick the model on the live session")
}

type resumeReason uint8

const (
	automaticResume resumeReason = iota
	explicitResume
	resumeBeforeSend
)

func hubThreadResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	return resumeThread(ctx, cfg, sources, params, explicitResume, "")
}

func hubThreadAutoResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	return resumeThread(ctx, cfg, sources, params, automaticResume, "")
}

// hubThreadAutoResumeWithModel is the cold model/set fold's entry: the
// automatic resume that starts the session already on the picked model. The
// pick stays hub-internal — recovery auto-resume and every other programmatic
// resume carry no model.
func hubThreadAutoResumeWithModel(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams, modelOverride string) (appwire.ThreadResumeResponse, error) {
	return resumeThread(ctx, cfg, sources, params, automaticResume, modelOverride)
}

func resumeThread(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams, reason resumeReason, modelOverride string) (response appwire.ThreadResumeResponse, resumeErr error) {
	automatic := reason == automaticResume
	// Runs after every other defer, so a client's re-read finds the session's
	// ownership released and its recovery fence cleared.
	defer func() {
		if resumeErr == nil {
			if reason == explicitResume {
				cfg.ResumeLocks.EndResumePause(deletionThreadID(params.Ref, params.Session))
			}
			sessionResumed(cfg, sources, currentSessionID(cfg, params.Ref, params.Session), response.Thread, reason == explicitResume)
		}
	}()
	callerCtx := ctx
	var cleanupErr error
	var activeResume *hubcore.ActiveResume
	requestedRefID := ""
	if params.Ref != "" {
		ref, err := appwire.ParseRef(params.Ref)
		if err != nil {
			return appwire.ThreadResumeResponse{}, err
		}
		requestedRefID = ref.ThreadID
		if ref.SourceID != appwire.LocalSourceID {
			source, err := sourceForThread(sources, params.Ref, "")
			if err != nil {
				return appwire.ThreadResumeResponse{}, err
			}
			if automatic {
				params.Automatic = true
			}
			return source.ResumeThread(ctx, params)
		}
	}
	sessionID := strings.TrimSpace(params.Session)
	if sessionID == "" && params.Ref != "" {
		// A non-empty ref was parsed at function entry, so this cannot fail.
		ref, _ := appwire.ParseRef(params.Ref)
		sessionID = ref.ThreadID
	}
	if sessionID == "" {
		return appwire.ThreadResumeResponse{}, appwire.InvalidParams("sessionId or ref is required")
	}
	requestedID := sessionID
	var ownershipAliases []string
	if cfg.ResumeLocks != nil {
		epoch := sessionRequestRecoveryEpoch(ctx, cfg, "", requestedID)
		if err := sessionConnectionRecoveryError(ctx, cfg, "", requestedID); err != nil {
			return appwire.ThreadResumeResponse{}, err
		}
		target, aliases, err := resumeOwnership(cfg, requestedID, requestedRefID)
		if err != nil {
			return appwire.ThreadResumeResponse{}, wireRefusal(appwire.Unavailable, err)
		}
		ownershipAliases = aliases
		if err := cfg.ResumeLocks.ResumeCleanupError(aliases); err != nil {
			return appwire.ThreadResumeResponse{}, appwire.Unavailable(err.Error())
		}
		epochs := make(map[string]uint64, len(aliases))
		for _, id := range aliases {
			epochs[id] = sessionRequestRecoveryEpoch(ctx, cfg, "", id)
		}
		epochs[requestedID] = epoch
		// Registration now takes the same per-alias ownership tokens as the
		// confirmed-stopped no-op, so the wait for those tokens can start here.
		active, err := cfg.ResumeLocks.RegisterResume(ctx, target, aliases, epochs)
		if err != nil {
			if errors.Is(err, hubcore.ErrResumeInvalidated) {
				return appwire.ThreadResumeResponse{}, sessionRecoveryAdmissionError{appwire.Unavailable(err.Error())}
			}
			return appwire.ThreadResumeResponse{}, err
		}
		activeResume = active
		ctx = active.Context()
		// Register before waiting for ownership; complete after every subsequent
		// defer has released ownership and the launcher has confirmed cleanup.
		defer func() { active.Complete(cleanupErr) }()
		defer func() {
			// AcquireOwnership and ReleaseOwnership bracket the same span the
			// reacquire loop used to, in the registration's sorted ownership
			// order, and hubcore records the hold so a concurrent force stop
			// can tell this launch's reservation from an unrelated action's.
			active.ReleaseOwnership()
		}()
		if err := active.AcquireOwnership(ctx); err != nil {
			return appwire.ThreadResumeResponse{}, err
		}
		// A deletion record may name any alias in the resolved ownership
		// group, so the whole group is fenced here, under the locks that make
		// the check final, before live-owner reuse or launching below.
		if err := deletionFenceErrorForGroup(cfg, aliases); err != nil {
			return appwire.ThreadResumeResponse{}, err
		}
		for _, id := range aliases {
			if err := sessionConnectionRecoveryError(ctx, cfg, "", id); err != nil {
				return appwire.ThreadResumeResponse{}, err
			}
			state := cfg.ResumeLocks.RecoveryState(id)
			// An in-flight launch is already serving the explicit resume that
			// clears this fence, so an automatic caller joins it instead of
			// being refused and respawning the restore.
			if state.Epoch != epochs[id] || state.Stopping > 0 || (automatic && state.ResumeRequired && !cfg.ResumeLocks.HasPendingLaunch(id)) {
				return appwire.ThreadResumeResponse{}, sessionRecoveryAdmissionError{appwire.Unavailable("session recovery requires a fresh explicit thread/resume request")}
			}
		}
		currentTarget, currentAliases, err := resumeOwnership(cfg, requestedID, requestedRefID)
		if err != nil {
			return appwire.ThreadResumeResponse{}, wireRefusal(appwire.Unavailable, err)
		}
		if currentTarget != target || !slices.Equal(currentAliases, aliases) {
			return appwire.ThreadResumeResponse{}, appwire.Unavailable("session ownership changed; refresh before resuming")
		}
		sessionID = target
		defer func() {
			if resumeErr != nil {
				return
			}
			if !automatic {
				if err := cfg.ResumeLocks.ExplicitResumeCompleted(requestedID, epoch); err != nil {
					response = appwire.ThreadResumeResponse{}
					resumeErr = appwire.Unavailable("persist completed session recovery: " + err.Error())
					return
				}
				// The response was projected while this resume still held the
				// recovery fence. Re-project so it reports the fork authority a
				// read issued after the clear reports.
				response.Thread = applyHubCapabilities(cfg, response.Thread)
			}
			cfg.ResumeLocks.RecordResolvedSession(requestedID, sessionID, epoch)
		}()
	}

	lockedParams := params
	lockedParams.Session = sessionID
	launch := resumeLaunch{caller: callerCtx, active: activeResume, reason: reason, aliases: ownershipAliases}
	launched, launchErr := resumeThreadLockedLaunch(ctx, cfg, sources, lockedParams, &launch, modelOverride)
	cleanupErr = launch.cleanupErr
	return launched, launchErr
}

// sessionResumed is what every resume ends in once a daemon serves sessionID:
// the hub no longer holds it stopped, and the clients that have it open hear of
// the daemon. The caller has released the session's ownership.
func sessionResumed(cfg hubcore.WebConfig, sources *appsource.Registry, sessionID string, thread appwire.Thread, byPerson bool) {
	cfg.ResumeLocks.NoteSessionResumed(sessionID, byPerson)
	sources.AnnounceSessionResumed(thread)
}

// finishAbandonedResume ends the resume behind claim for a caller that left
// before it saw the daemon. The daemon comes up without that caller, and nobody
// else is sure to ask for it.
func finishAbandonedResume(cfg hubcore.WebConfig, sources *appsource.Registry, sessionID string, claim *hubcore.PendingLaunch) {
	// Every launch settles its claim, at the latest when the hub shuts down.
	entry, err := claim.Await(context.Background())
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), resumeRendezvousTimeout)
	defer cancel()
	// The caller holds the session's ownership until it has returned.
	ownership := cfg.ResumeLocks.For(sessionID)
	if err := ownership.LockContext(ctx); err != nil {
		return
	}
	ownership.Unlock()
	if response, err := confirmResumedThread(ctx, cfg, sources, sessionID, entry, nil); err == nil {
		sessionResumed(cfg, sources, sessionID, response.Thread, false)
	}
}

// resumeThreadLocked runs the discovery-and-spawn half of resumeThread with
// the caller's per-session ownership serialization already held (the public
// wrapper's alias locks, or the retirement path's). The resolved ownership
// target arrives as params.Session; the session is re-derived from params the
// same way the wrapper resolves it, without re-walking ownership aliases.
//
// The retirement path holds no explicit Resume to own: it launches with no
// active resume lifetime and the configured startup budget, exactly as an
// automatic resume does.
func resumeThreadLocked(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	return resumeThreadLockedLaunch(ctx, cfg, sources, params, &resumeLaunch{}, "")
}

// resumeLaunch is the explicit Resume's registered launch lifetime, threaded
// from the wrapper that registered it to the locked half that launches the
// child. The launcher writes its cleanup classification back through cleanupErr
// so the registering wrapper can report it to ActiveResume.Complete, which must
// run only after every defer has released ownership and the single child waiter
// has confirmed cleanup.
type resumeLaunch struct {
	active     *hubcore.ActiveResume
	reason     resumeReason
	cleanupErr error
	// caller is the request context exactly as it arrived, before registration
	// replaced ctx with the launch's own cancellable context. A child may be
	// kept alive only when THIS context ended: Force Stop cancels the launch
	// context too, and a deliberate stop must still kill its child.
	caller context.Context
	// aliases is the caller's resolved ownership group when it holds one (the
	// explicit Resume wrapper); the retirement wrapper holds no group and
	// leaves it nil, and the launcher falls back to the requested/resolved
	// pair its caller always has.
	aliases []string
}

// resumeThreadLockedLaunch is resumeThreadLocked for a caller that holds a
// launch lifetime in hand.
func resumeThreadLockedLaunch(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams, launch *resumeLaunch, modelOverride string) (appwire.ThreadResumeResponse, error) {
	sessionID := strings.TrimSpace(params.Session)
	if sessionID == "" && params.Ref != "" {
		ref, err := appwire.ParseRef(params.Ref)
		if err != nil {
			return appwire.ThreadResumeResponse{}, err
		}
		sessionID = ref.ThreadID
	}
	if sessionID == "" {
		return appwire.ThreadResumeResponse{}, appwire.InvalidParams("sessionId or ref is required")
	}
	requestedID := sessionID

	if err := deletionFenceError(cfg, params.Ref, requestedID, ""); err != nil {
		return appwire.ThreadResumeResponse{}, err
	}
	group := launch.aliases
	if len(group) == 0 {
		group = []string{requestedID, sessionID}
	}
	if err := deletionFenceErrorForGroup(cfg, group); err != nil {
		return appwire.ThreadResumeResponse{}, err
	}
	resumeReq, archiveErr := savedACPResume(ctx, cfg, sessionID)
	// A mutation must not join an explicit restore or resend its input after
	// a lost acknowledgement. Only thread/resume may replace an ACP owner.
	if launch.reason != explicitResume {
		if archiveErr != nil {
			return appwire.ThreadResumeResponse{}, archiveResumeRefusal(archiveErr, appwire.Unavailable)
		}
		if resumeReq.ACPHarness != "" {
			return appwire.ThreadResumeResponse{}, sessionRecoveryAdmissionError{appwire.Unavailable("ACP owner disconnected; resume the thread explicitly")}
		}
	}
	// Join a launch already restoring this session before discovery or any
	// fence consults the roster: its child is alive, so a second spawn would
	// restart the restore from zero and race the first daemon's reservation.
	if cfg.ResumeLocks != nil {
		if pending, ok := cfg.ResumeLocks.PendingLaunch(sessionID); ok {
			return joinPendingResume(ctx, cfg, sources, sessionID, pending, modelOverride)
		}
	}

	var discoveryErr error
	if cfg.Roster != nil {
		discoveryErr = hubRosterRefresh(ctx, cfg.Roster)
	}
	if cfg.Roster != nil && cfg.ResumeLocks != nil {
		// The protocol check below calls lookupDaemonOwner, which refuses an
		// unconfirmed claim. Confirm a recorded replacement through its direct
		// read first, while a status probe may still be missing it.
		retryPendingReplacementConfirmation(ctx, cfg, sources, sessionID)
	}
	if err := daemonRestartRequiredError(ctx, cfg, "", sessionID, ""); err != nil {
		return appwire.ThreadResumeResponse{}, err
	}
	if discoveryErr != nil {
		// Incomplete discovery cannot authorize a replacement, but a direct
		// probe can establish that a previously confirmed owner still serves
		// this session. Keep the global discovery failure for other owners.
		if owner, ok := liveDaemonForThread(cfg.Roster, sessionID); ok && owner.Protocol == appwire.ProtocolVersion {
			if err := cfg.Roster.RefreshEntry(ctx, owner.Entry); err != nil {
				return appwire.ThreadResumeResponse{}, appwire.Unavailable(errors.Join(discoveryErr, err).Error())
			}
			response, readErr := hubResumedThreadResponse(ctx, cfg, sources, owner.SessionID, owner.ThreadID)
			if readErr != nil {
				return appwire.ThreadResumeResponse{}, readErr
			}
			if err := modelPickNeedsStartError(modelOverride, owner.SessionID); err != nil {
				return appwire.ThreadResumeResponse{}, err
			}
			return response, nil
		}
		return appwire.ThreadResumeResponse{}, appwire.Unavailable(discoveryErr.Error())
	}
	owner, _, err := lookupDaemonOwner(ctx, cfg, "", sessionID, true)
	if err != nil {
		return appwire.ThreadResumeResponse{}, appwire.Unavailable(err.Error())
	}
	if owner.SessionID != "" {
		if _, directlyOwned := liveDaemonForThread(cfg.Roster, sessionID); !directlyOwned {
			return appwire.ThreadResumeResponse{}, appwire.Unavailable("session is retained by " + localAppRef(owner.SessionID) + "; open the owning session or refresh after it stops")
		}
	}
	if cfg.Spawner == nil {
		return appwire.ThreadResumeResponse{}, wireRefusal(appwire.Unavailable, errSpawnerNotConfigured)
	}
	if resumeReq.ACPHarness == "" && archiveErr == nil {
		resumeReq, err = resumeRequestForConfig(cfg, sessionID)
		if err != nil {
			return appwire.ThreadResumeResponse{}, appwire.HubLaunchError(err.Error())
		}
	}
	if modelOverride != "" {
		// The fold is the pick: the launch names the chosen model, so the
		// credential gate in the spawner judges exactly the model the resumed
		// session runs and an invalid pick refuses the whole resume before any
		// child starts.
		pick, err := hubParseModelRef(modelOverride)
		if err != nil {
			return appwire.ThreadResumeResponse{}, appwire.InvalidParams(err.Error())
		}
		resumeReq.Provider = pick.Provider
		resumeReq.ModelOverride = pick.Qualified()
		resumeReq.Resolved.Effective.Model = resumeReq.ModelOverride
	}
	// supersededOwner is the exact roster entry whose read failed and which this
	// resume replaced. Its rendezvous record is retired only after the
	// replacement is confirmed, so a failed launch leaves the old record alone.
	var supersededOwner *rendezvous.Entry
	// supersededReadErr is the read failure that sent this resume to a
	// replacement. It is reported alongside a refused launch: the launch error
	// alone ("already running") sends an operator to a session that cannot be
	// read.
	var supersededReadErr error
	// Serialize concurrent resumes of the same session behind a per-session
	// lock shared with the REST send path (kata sm1a). While one resume holds
	// the lock, another RPC mutation that also decided to resume waits here
	// rather than spawning a second daemon for the same exited session.
	if cfg.ResumeLocks != nil {
		// Double-check under the lock: a resume that completed while we waited
		// has already put the session in the roster, so reuse it instead of
		// spawning again. Only this Hub's exact flag-day protocol establishes
		// ownership; an older daemon can be healthy while remaining unroutable
		// through the current local source. A dead daemon may remain as a
		// crash marker and must fall through to spawning. Every serving
		// configuration builds its Roster unconditionally (the single
		// newWebServer call in main.go), so in production this re-check always
		// runs and a resume that queued behind a completed one reuses its
		// daemon instead of spawning a replacement; the nil guard is for tests
		// that construct a WebConfig without discovery.
		if cfg.Roster != nil {
			if le, ok := liveDaemonForThread(cfg.Roster, sessionID); ok &&
				le.Protocol == appwire.ProtocolVersion {
				response, readErr := hubResumedThreadResponse(ctx, cfg, sources, le.SessionID, le.ThreadID)
				if readErr == nil {
					if err := modelPickNeedsStartError(modelOverride, le.SessionID); err != nil {
						return appwire.ThreadResumeResponse{}, err
					}
					completeSupersededRetirement(ctx, cfg, sources, sessionID, nil)
					cfg.ResumeLocks.ClearReplacementFailure(sessionID)
					return response, nil
				}
				if ctx.Err() != nil {
					return appwire.ThreadResumeResponse{}, readErr
				}
				if ok, recordedErr := cfg.ResumeLocks.ReplacementFailure(sessionID, rendezvous.OwnershipFingerprint(le.Entry)); ok {
					// The same unreadable owner still names the session, and a
					// replacement for it was already refused. Report both causes
					// instead of launching another child per client retry.
					return appwire.ThreadResumeResponse{}, appwire.HubLaunchError(errors.Join(
						fmt.Errorf("registered owner could not serve the session: %w", readErr),
						recordedErr,
					).Error())
				}
				// The entry is live enough for discovery but cannot serve this
				// read, so reusing it again is the fail-loop from #5530. Fall
				// through to one replacement spawn instead. A daemon that still
				// owns the session refuses the child at its API-log reservation,
				// so the attempt cannot take the session from a healthy owner.
				owner := le.Entry
				supersededOwner = &owner
				supersededReadErr = readErr
			}
		}
		if state := cfg.ResumeLocks.RecoveryState(sessionID); state.ResumeRequired && !state.ExitConfirmed {
			// A hub death between PersistForceStop and ConfirmForceStop leaves
			// the requirement set with the exit unconfirmed, and Resume is the
			// only action that clears ResumeRequired — refusing unconditionally
			// strands the session. Discovery was refreshed above, before this
			// lock: a live or unverified claim on any recovery alias keeps the
			// refusal. Marker absence alone is still not exit proof — a denied
			// signal or a failed wait can leave the owner running markerless —
			// so the escape holds the authority to the Stop route's own proof
			// class: the process controller's verified ErrExited against the
			// identity the force stop persisted. Only then is the exit
			// confirmed durably and the launch allowed.
			if cfg.Roster == nil || recoveryGroupClaimExists(cfg.Roster, cfg.ResumeLocks.RecoveryAliases(sessionID)) {
				return appwire.ThreadResumeResponse{}, wireRefusal(appwire.Unavailable, errResumeOwnerExitUnconfirmed)
			}
			owner, ok := cfg.ResumeLocks.RecoveryOwner(sessionID)
			if !ok {
				return appwire.ThreadResumeResponse{}, wireRefusal(appwire.Unavailable, errResumeOwnerExitUnconfirmed)
			}
			controller := cfg.DaemonProcesses
			if controller == nil {
				controller = daemonprocess.NewController()
			}
			process, err := controller.Open(owner)
			if process != nil {
				// The refusal case is exactly the one where Open returns a
				// live process handle (a pidfd on Linux); the caller owns it.
				defer func() { _ = process.Close() }()
			}
			if !errors.Is(err, daemonprocess.ErrExited) {
				return appwire.ThreadResumeResponse{}, wireRefusal(appwire.Unavailable, errResumeOwnerExitUnconfirmed)
			}
			if err := cfg.ResumeLocks.ConfirmForceStop(state.ResumeSessionID); err != nil {
				return appwire.ThreadResumeResponse{}, appwire.Unavailable("confirm recovery exit: " + err.Error())
			}
		}
	}
	if archiveErr != nil {
		return appwire.ThreadResumeResponse{}, archiveResumeRefusal(archiveErr, appwire.HubLaunchError)
	}
	if resumeReq.ACPHarness != "" {
		if _, err := admitACPLaunch(cfg, resumeReq.WorkingDir); err != nil {
			return appwire.ThreadResumeResponse{}, admissionRefusal(ctx, resumeReq.ACPHarness, acpdiag.LauncherResume, resumeReq.WorkingDir, err)
		}
	}
	resumeReq.CompletionOwned = launch.reason != automaticResume
	resumeReq.ActiveResume = launch.active
	resumeReq.Caller = launch.caller
	var entry rendezvous.Entry
	var claim *hubcore.PendingLaunch
	if cfg.ResumeLocks != nil {
		var created bool
		claim, created = cfg.ResumeLocks.ClaimPendingLaunch(sessionID, resumeRendezvousTimeout)
		if !created {
			return joinPendingResume(ctx, cfg, sources, sessionID, claim, modelOverride)
		}
		resumeReq.PendingLaunch = claim
		// A stop ends ctx, too, but not the caller; it wants no daemon.
		caller := launch.caller
		if caller == nil {
			caller = ctx
		}
		defer func() {
			if caller.Err() != nil {
				go finishAbandonedResume(cfg, sources, sessionID, claim)
			}
		}()
		// A spawner that returns without settling - one that refuses before
		// starting a child - must not strand the claim: a stranded claim would
		// park every later resume for this session until its budget expired.
		defer func() {
			if !claim.Detached() {
				claim.Settle(entry, err)
			}
		}()
	}
	entry, err = cfg.Spawner.Resume(ctx, resumeReq)
	if err != nil {
		if cleanup, ok := errors.AsType[*resumeCleanupError](err); ok {
			launch.cleanupErr = cleanup
		}
		// A still-starting departure already names the live child's state; the
		// roster refresh resumeFailureError runs only adds a canceled-context
		// failure on top of it.
		launchErr := err
		if !errors.Is(err, errResumeStillStarting) {
			launchErr = resumeFailureError(ctx, cfg, sessionID, err)
		}
		if supersededOwner != nil && cfg.ResumeLocks != nil && launchRefusalIsOwnership(err) {
			cfg.ResumeLocks.NoteReplacementFailure(sessionID, rendezvous.OwnershipFingerprint(*supersededOwner), launchErr)
		}
		if supersededReadErr != nil {
			launchErr = errors.Join(fmt.Errorf("registered owner could not serve the session: %w", supersededReadErr), launchErr)
		}
		wire := appwire.HubLaunchError(launchErr.Error())
		if typed, ok := missingHarnessWire(launchErr); ok {
			wire = typed
		}
		d, ok := acplaunch.DiagnosticOf(launchErr)
		return appwire.ThreadResumeResponse{}, withWireDiagnostic(wire, d, ok)
	}
	if supersededOwner != nil && cfg.ResumeLocks != nil {
		// The replacement reached rendezvous, but its post-launch confirmation
		// may still fail. Keep the exact replacement and superseded identity
		// until the replacement is confirmed, so a later request can retry the
		// direct confirmation and finish the retirement this one cannot.
		cfg.ResumeLocks.NotePendingReplacement(sessionID, entry, *supersededOwner)
	}
	return confirmResumedThread(ctx, cfg, sources, sessionID, entry, supersededOwner)
}

// joinPendingResume attaches a caller to a launch already restoring this
// session. It never spawns: the claim's outcome is either the published daemon
// or the launch's failure, and a caller that walks away from this wait only
// stops waiting — the child keeps restoring for the next caller.
func joinPendingResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, sessionID string, pending *hubcore.PendingLaunch, modelOverride string) (appwire.ThreadResumeResponse, error) {
	if err := modelPickNeedsStartError(modelOverride, sessionID); err != nil {
		return appwire.ThreadResumeResponse{}, err
	}
	entry, err := pending.Await(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return appwire.ThreadResumeResponse{}, err
		}
		wire := appwire.HubLaunchError(launchFailureError(launchFailurePrefix("resume", err), err, "").Error())
		d, ok := acplaunch.DiagnosticOf(err)
		return appwire.ThreadResumeResponse{}, withWireDiagnostic(wire, d, ok)
	}
	return confirmResumedThread(ctx, cfg, sources, sessionID, entry, nil)
}

// confirmResumedThread publishes a launched (or joined) daemon through
// discovery and returns the resumed thread projection. supersededOwner is
// non-nil only for a replacement this caller spawned, and retirement uses it
// only after the replacement is confirmed.
func confirmResumedThread(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, sessionID string, entry rendezvous.Entry, supersededOwner *rendezvous.Entry) (appwire.ThreadResumeResponse, error) {
	replacementConfirmed := false
	if cfg.Roster != nil {
		refreshErr := hubRosterRefresh(ctx, cfg.Roster)
		replacementConfirmed = cfg.Roster.HasConfirmedEntry(entry)
		if entry.Protocol == appwire.ProtocolVersion && entry.Endpoint != "" && entry.ThreadID != "" && !replacementConfirmed {
			// A successful scan can still miss an owner whose status probe
			// failed. Confirm the exact spawned endpoint through its read before
			// relying on the shared roster for subsequent requests.
			read, err := cfg.Roster.ReadSpawnedThread(ctx, entry, func(ctx context.Context) (appwire.ThreadReadResponse, error) {
				return readSpawnedLocalThread(ctx, sources, entry)
			})
			if err != nil {
				return appwire.ThreadResumeResponse{}, appwire.Unavailable(errors.Join(refreshErr, err).Error())
			}
			read.Thread = annotateThreadProject(read.Thread)
			read.Thread = applyHubCapabilities(cfg, read.Thread)
			completeSupersededRetirement(ctx, cfg, sources, sessionID, supersededOwner)
			cfg.ResumeLocks.ClearReplacementFailure(sessionID)
			return appwire.ThreadResumeResponse{Thread: read.Thread}, nil
		}
		if refreshErr != nil && !replacementConfirmed {
			return appwire.ThreadResumeResponse{}, appwire.Unavailable(refreshErr.Error())
		}
	}
	if replacementConfirmed {
		completeSupersededRetirement(ctx, cfg, sources, sessionID, supersededOwner)
		cfg.ResumeLocks.ClearReplacementFailure(sessionID)
	}
	return hubResumedThreadResponse(ctx, cfg, sources, entry.SessionID, entry.ThreadID)
}

// completeSupersededRetirement retires the owner a replacement superseded,
// including one recorded by an earlier request whose post-launch confirmation
// failed. A retry that reuses the now-confirmed replacement has no superseded
// entry of its own, so the exact identity survives in ResumeLocks until the
// retirement finishes.
func completeSupersededRetirement(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, sessionID string, fallback *rendezvous.Entry) {
	entry := fallback
	if cfg.ResumeLocks != nil {
		if _, pending, ok := cfg.ResumeLocks.PendingReplacement(sessionID); ok {
			entry = &pending
		}
	}
	if entry == nil {
		return
	}
	retireSupersededOwner(ctx, cfg, sources, entry)
	if cfg.ResumeLocks != nil {
		cfg.ResumeLocks.ClearPendingReplacement(sessionID)
	}
}

// retryPendingReplacementConfirmation tries the exact replacement entry a
// failed post-launch confirmation left behind. Discovery's status probe can
// keep missing while the daemon serves a direct read; without this retry the
// replacement's unconfirmed claim makes lookupDaemonOwner refuse every later
// resume before the pending retirement can run.
func retryPendingReplacementConfirmation(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, sessionID string) {
	entry, _, ok := cfg.ResumeLocks.PendingReplacement(sessionID)
	if !ok {
		return
	}
	if entry.Protocol != appwire.ProtocolVersion || entry.Endpoint == "" || entry.ThreadID == "" {
		return
	}
	if cfg.Roster.HasConfirmedEntry(entry) {
		return
	}
	_, _ = cfg.Roster.ReadSpawnedThread(ctx, entry, func(ctx context.Context) (appwire.ThreadReadResponse, error) {
		return readSpawnedLocalThread(ctx, sources, entry)
	})
}

// launchRefusalIsOwnership reports whether a refused launch failed because the
// session's live owner still holds its API-log reservation. The daemon runs in
// another process, so the refusal crosses the boundary as the child's stderr
// text; an in-process spawner may wrap the sentinel directly. Only this refusal
// means replaying the same launch cannot help until the owner releases the
// session — credential and preparation failures stay retryable.
func launchRefusalIsOwnership(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, llm.ErrAPILogTargetLocked) ||
		strings.Contains(err.Error(), llm.ErrAPILogTargetLocked.Error())
}

// relayConnectionInvalidator is the local source's seam for dropping the
// canonical relay connection whose daemon a resume replaced. A remote source
// has no local relay to invalidate.
type relayConnectionInvalidator interface {
	InvalidateDaemonRelay(rendezvous.Entry)
}

// retireSupersededOwner removes the exact rendezvous record of the owner this
// resume replaced, after the replacement is confirmed. A record left behind for
// an alive-but-unprobeable PID becomes an unconfirmed claim when a new hub
// constructs its roster from the run directory, and lookupDaemonOwner checks
// unconfirmed claims before the healthy replacement, so the leftover would
// block every later resume (#5530). The canonical relay is invalidated for the
// same reason: its session is keyed by the shared ref, so it would otherwise
// keep the superseded daemon's socket and every later subscribed read and send
// would fail. Both steps are exact-owned and best-effort: the replacement is
// already serving, and a lost race with the old daemon's own cleanup leaves a
// working session.
func retireSupersededOwner(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, entry *rendezvous.Entry) {
	if entry == nil || cfg.Roster == nil || cfg.RunDir == "" {
		return
	}
	_ = rendezvous.RemoveIfOwned(cfg.RunDir, *entry)
	_ = hubRosterRefresh(ctx, cfg.Roster)
	if sources != nil {
		if source, ok := sources.Source(appwire.LocalSourceID); ok {
			if invalidator, ok := source.(relayConnectionInvalidator); ok {
				invalidator.InvalidateDaemonRelay(*entry)
			}
		}
	}
}

// resumeOwnership keeps the verified stopped transcript authoritative even when
// roster cleanup removes its marker, and reserves every retained ownership alias.
func resumeOwnership(cfg hubcore.WebConfig, requestedID, requestedRefID string) (string, []string, error) {
	var aliases []string
	visited := make(map[string]bool)
	current := requestedID
	for {
		if cfg.ResumeLocks.HasSeparatePendingRecovery(requestedID, current) {
			return "", nil, sessionRecoveryAdmissionError{appwire.Unavailable("resume target has a newer pending recovery; resume the current owning session")}
		}
		if visited[current] {
			return "", nil, errors.New("completed session aliases contain a cycle; refresh session ownership before resuming")
		}
		visited[current] = true
		target, groupAliases, err := resumeOwnershipStep(cfg, current)
		if err != nil {
			return "", nil, err
		}
		aliases = append(aliases, groupAliases...)
		if target == current {
			break
		}
		current = target
	}
	if requestedRefID != "" {
		aliases = append(aliases, requestedRefID)
	}
	slices.Sort(aliases)
	return current, slices.Compact(aliases), nil
}

// clearedInto names the session a thread/clear moved the conversation id opened
// to, as the replacement's own metadata records it, or "" when a ref with id
// stands for the session itself (PastIndex.RefSession). It is the one answer left once no daemon serves the conversation:
// the rendezvous marker leaves with the daemon, and this hub's redirects leave
// with the hub.
func clearedInto(cfg hubcore.WebConfig, id string) string {
	if cfg.Past == nil {
		return ""
	}
	if current := cfg.Past.RefSession(id); current != id {
		return current
	}
	return ""
}

// Each completed group can lead to a newer group after daemon clear. Keep every
// hop's ownership aliases so one reservation covers the complete resolved path.
func resumeOwnershipStep(cfg hubcore.WebConfig, requestedID string) (string, []string, error) {
	aliases := cfg.ResumeLocks.RecoveryAliases(requestedID)
	durableTarget := cfg.ResumeLocks.RecoveryState(requestedID).ResumeSessionID
	target := durableTarget
	found := target != ""
	resolvedTarget := cfg.ResumeLocks.ResolvedSessionID(requestedID)
	referenceTarget := durableTarget
	if referenceTarget == "" {
		referenceTarget = resolvedTarget
	}
	var entries []rendezvous.Entry
	if cfg.RunDir != "" {
		var err error
		entries, err = rendezvous.ListStrict(cfg.RunDir)
		if err != nil {
			// Preserve normal discovery's partial-failure recording and direct probe.
			if cfg.Roster == nil {
				return "", nil, err
			}
			if owner, ok := liveDaemonForThread(cfg.Roster, requestedID); ok {
				entries = []rendezvous.Entry{owner.Entry}
			}
		}
	}
	var claims []rendezvous.Entry
	for _, entry := range entries {
		if !slices.Contains(forceStopAliases(entry), requestedID) && (referenceTarget == "" || !slices.Contains(forceStopAliases(entry), referenceTarget)) {
			continue
		}
		if entry.SourceID != "" && entry.SourceID != appwire.LocalSourceID {
			return "", nil, errors.New("daemon claims a foreign session source")
		}
		claims = append(claims, entry)
		aliases = append(aliases, forceStopAliases(entry)...)
	}
	if len(claims) > 0 {
		// A completed self-target cannot settle a conflicting exited successor.
		// Only a redirect can advance traversal toward a separately resolved group.
		completedRedirect := resolvedTarget
		if completedRedirect == requestedID {
			completedRedirect = ""
		}
		current, err := resumeClaimTarget(cfg, claims, durableTarget, completedRedirect)
		if err != nil {
			return "", nil, err
		}
		target, found = current, true
	}
	// A clear after the last completed resume moved the conversation past the
	// session that resume settled on. Resuming any session it left, a replaced
	// replacement included, would take the conversation back from the newest.
	if !found {
		if cfg.Past != nil {
			if current := cfg.Past.CurrentSession(requestedID); current != requestedID {
				target = current
			}
		}
		if target = cmp.Or(target, resolvedTarget); target != "" {
			found = true
		}
	}
	if !found {
		if len(aliases) > 1 {
			return "", nil, errors.New("current session identity is missing for this recovery group; restore its daemon rendezvous marker before resuming")
		}
		target = requestedID
	}
	// An older partially overlapping group cannot revive a transcript redirected
	// by a newer stop. Its obligation remains until its own recovery is resolved.
	if state := cfg.ResumeLocks.RecoveryState(target); state.ResumeRequired && state.ResumeSessionID != "" && state.ResumeSessionID != target {
		return "", nil, sessionRecoveryAdmissionError{appwire.Unavailable("resume target belongs to a newer recovery; resume the current owning session")}
	}
	aliases = append(aliases, requestedID, target)
	return target, aliases, nil
}

// Distinct retained transcripts need process evidence: old crash markers are
// not live owners, and an unverified process is never proof that a target is free.
func resumeClaimTarget(cfg hubcore.WebConfig, claims []rendezvous.Entry, durableTarget, resolvedTarget string) (string, error) {
	target := durableTarget
	conflict := false
	for _, entry := range claims {
		current := entry.SessionID
		if current == "" {
			current = entry.ThreadID
		}
		if current == "" {
			return "", errors.New("retained daemon has no current session identity")
		}
		if target != "" && target != current {
			conflict = true
		}
		if target == "" {
			target = current
		}
	}
	if !conflict {
		return target, nil
	}
	controller := cfg.DaemonProcesses
	if controller == nil {
		controller = daemonprocess.NewController()
	}
	liveTarget := ""
	for _, entry := range claims {
		target := daemonprocess.DaemonTarget(entry)
		process, err := controller.Open(target)
		if errors.Is(err, daemonprocess.ErrExited) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("cannot verify retained daemon ownership: %w", err)
		}
		if err := process.Close(); err != nil {
			return "", fmt.Errorf("close retained daemon ownership: %w", err)
		}
		if liveTarget != "" && liveTarget != target.SessionID {
			return "", errors.New("multiple live daemons claim different current sessions")
		}
		liveTarget = target.SessionID
	}
	if liveTarget != "" {
		if durableTarget != "" && durableTarget != liveTarget {
			return "", errors.New("live daemon conflicts with the persisted recovery target")
		}
		return liveTarget, nil
	}
	if durableTarget != "" {
		return durableTarget, nil
	}
	// Completed aliases guide the next hop only after all competing claims are
	// verified exited. A live or unverified process never loses to this fallback.
	if resolvedTarget != "" {
		return resolvedTarget, nil
	}

	return "", errors.New("retained exited daemons have ambiguous current sessions and no persisted recovery target")
}

// resumeFailureError explains a failed replacement spawn when the daemon this
// hub refused to reuse is STILL running. That daemon holds the session's
// exclusive API-log reservation, so no replacement can start until it stops,
// and the spawn failure that comes back names only the locked file — it is
// raised inside the child process, which has no idea a hub is replacing an
// incompatible daemon, and its stock advice ("send work to the live session")
// is the one thing that cannot work here. The hub is the only party holding
// the blocking daemon's pid and address, so it owes the operator both plus the
// command that releases the session (kata ew86).
//
// Every hub path that resumes a local session runs into the same wedge, so
// they all report it through here: hubThreadResume above, which serves both
// /rpc thread/resume and the turn/start auto-resume. The original failure stays wrapped so a
// caller that inspects the error, rather than its text, still sees what the
// spawner returned.
//
// The roster is re-read rather than reused from the pre-spawn check: the spawn
// attempt takes seconds, and naming a pid that has since exited would send the
// operator after a process that is not there.
func resumeFailureError(ctx context.Context, cfg hubcore.WebConfig, sessionID string, err error) error {
	if cfg.Roster == nil {
		return err
	}
	if refreshErr := hubRosterRefresh(ctx, cfg.Roster); refreshErr != nil {
		return errors.Join(err, refreshErr)
	}
	blocker, ok := cfg.Roster.Find(sessionID)
	if !ok || blocker.Crashed || blocker.Protocol == appwire.ProtocolVersion {
		return err
	}
	remedy := fmt.Sprintf("kill %d", blocker.PID)
	return fmt.Errorf(
		"session %s is still held by live daemon pid %d (AppWire protocol %q; this hub speaks %q), which the hub can neither route to nor replace. Stop it and resume again: %s. Replacement spawn failed: %w",
		sessionID, blocker.PID, blocker.Protocol, appwire.ProtocolVersion, remedy, err)
}

// hubResumedThreadResponse reads the freshly-resumed local thread back and
// wraps it in a ThreadResumeResponse. It is the shared tail of hubThreadResume:
// both a fresh spawn and the double-check reuse of an already-resumed daemon
// resolve the thread the same way. threadID falls back to sessionID when the
// rendezvous entry omitted it.
func hubResumedThreadResponse(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, sessionID, threadID string) (response appwire.ThreadResumeResponse, readErr error) {
	if threadID == "" {
		threadID = sessionID
	}
	ref := appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: threadID}.String()
	source, err := sourceForThread(sources, ref, "")
	if err != nil {
		return appwire.ThreadResumeResponse{}, err
	}
	threadResp, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		return appwire.ThreadResumeResponse{}, err
	}
	threadResp.Thread = annotateThreadProject(threadResp.Thread)
	threadResp.Thread = applyHubCapabilities(cfg, threadResp.Thread)
	return appwire.ThreadResumeResponse{Thread: threadResp.Thread}, nil
}

func resumeRequestForConfig(cfg hubcore.WebConfig, id string) (hubcore.ResumeRequest, error) {
	req := hubcore.ResumeRequest{SessionID: id, AgentsDocPath: hubAgentsDocPath(cfg)}
	if cfg.Past != nil {
		if pe, ok := cfg.Past.Find(id); ok {
			// Restore root, not the live working dir: a session actively
			// inside a worktree must resume at its pre-worktree home so
			// Task 18's resume re-entry (not this `--dir`) takes it back
			// into the worktree, honoring the lock/validation rules there
			// (native worktree tools spec §7 "Hub consumers").
			row := pe.Row()
			req.WorkingDir = hubcore.EffectiveWorkingDir(row.Meta())
			req.StateDir = pe.StateDir
			provider := strings.TrimSpace(row.ProfileID)
			if provider == "" {
				return hubcore.ResumeRequest{}, fmt.Errorf("session %s has no provider profile: cannot resume", id)
			}
			project, projectErr := identifier.ResolveProject(req.WorkingDir)
			if projectErr != nil {
				return hubcore.ResumeRequest{}, fmt.Errorf("resolve resume project: %w", projectErr)
			}
			req.Project = project
			if row.Model != "" {
				req.Provider = provider
				req.Resolved = launchconfig.Resolved{Effective: launchconfig.Layer{
					Model: provider + "/" + row.Model,
				}}
			}
			// The resumed daemon still honors the api_log launch option
			// (buildResumeArgs passes it through), so the session's launch
			// layers must be consulted here or an explicit choice is
			// silently dropped and the hub floor fills the gap. The MCP
			// config files are carried too: the session keeps its saved
			// ones, and learns which of them the user names themselves.
			// Nothing else is: the persisted session meta governs model
			// and provider on resume. A resolve failure is swallowed — a
			// broken launch.toml must not block resume; the unset value
			// then falls through to the hub floor and the daemon's own
			// default.
			if resolved, resolveErr := hubResolveLaunch(hubLaunchConfigRoot(cfg), req.WorkingDir, launchconfig.Layer{}); resolveErr == nil {
				req.Resolved.Effective.APILog = resolved.Effective.APILog
				req.Resolved.Effective.MCPConfigs = resolved.Effective.MCPConfigs
				req.Resolved.ProjectMCPConfigs = resolved.ProjectMCPConfigs
			}
		}
	}
	return req, nil
}

func hubThreadFork(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadForkParams) (appwire.ThreadForkResponse, error) {
	id := params.ClientMutationID
	if err := appwire.ValidateOptionalClientMutationID(id); err != nil {
		return appwire.ThreadForkResponse{}, err
	}
	ref, err := appwire.ParseRef(params.Ref)
	if err != nil {
		return appwire.ThreadForkResponse{}, forkRefused(err, id)
	}
	if ref.SourceID != appwire.LocalSourceID {
		return forkRemoteThread(ctx, cfg, sources, params)
	}
	// A request that cannot be carried out however it is routed is answered
	// first, ahead of every fence and lookup below. None of them belongs on the
	// path of a malformed call, and the recovery fence in particular reaches
	// ownershipEntry's scan of every project directory while a recovery is
	// unconfirmed — so a bad parameter combination would otherwise be reported
	// as an unavailable session, after that scan.
	turn, modelOverride, err := validateThreadForkParams(params)
	if err != nil {
		return appwire.ThreadForkResponse{}, forkRefused(err, id)
	}
	fork := forkRequest{cfg: cfg, params: params, ref: ref, modelOverride: modelOverride, turn: turn}
	if id != "" {
		return fork.once(ctx)
	}
	return fork.run(ctx)
}

// forkRefused marks a refusal that came before the hub made any session. A
// request without an ID keeps the refusal as it is, and a deleted target keeps
// its own terminal outcome.
func forkRefused(err error, clientMutationID string) error {
	if clientMutationID == "" || isTargetDeletedError(err) {
		return err
	}
	return causedWireError{wire: appserver.WireError(err).NotAccepted(clientMutationID), cause: err}
}

// savedSession finds the saved session named sessionID. An error means that
// this cannot be told now.
func savedSession(ctx context.Context, cfg hubcore.WebConfig, sessionID string) (hubcore.PastEntry, bool, error) {
	entry, ok, err := persistedEntry(ctx, cfg, sessionID)
	// With a state directory a miss comes from reading every project. The index
	// alone also misses metadata that exists but could not be read.
	if err == nil && !ok && cfg.StateDir == "" && cfg.Past != nil && !cfg.Past.ConfirmAbsent(sessionID) {
		err = errors.New("cannot verify whether the session exists")
	}
	return entry, ok, err
}

// creationOutcomeUnknown reports a keyed start or fork whose session may exist
// but could not be read. The record that names it stays, so the same request
// asked again settles it.
func creationOutcomeUnknown(err error, clientMutationID string) error {
	return causedWireError{wire: appwire.WireError{
		Code:    appwire.CodeInternalError,
		Message: err.Error(),
		Data: appwire.ErrorData{
			EvenerErrorInfo:  appwire.ErrorMutationOutcomeUnknown,
			ClientMutationID: clientMutationID,
			MutationOutcome:  appwire.MutationOutcomeUnknown,
			RetryDisposition: appwire.RetryDispositionAutomatic,
		},
	}, cause: err}
}

// once carries out a fork that names itself: however often it is asked, and
// whenever the hub stopped in between, at most one session comes of it.
//
// The creation store names the child before any of its files are written, and
// the child's meta is the last file a fork writes, so the meta alone decides
// whether an earlier attempt finished. That is read before the parent's fences:
// a fork that exists is the answer even when its parent could not be
// forked now.
func (f forkRequest) once(ctx context.Context) (response appwire.ThreadForkResponse, forkErr error) {
	id := f.params.ClientMutationID
	if !f.cfg.CreationIdempotencyAvailable() {
		return appwire.ThreadForkResponse{}, appwire.MutationUnknown(id, "creation store is unavailable")
	}
	payloadHash, err := hubcore.ForkPayloadHash(f.params)
	if err != nil {
		return appwire.ThreadForkResponse{}, forkRefused(err, id)
	}
	mintedID, err := identifier.NewSessionID()
	if err != nil {
		return appwire.ThreadForkResponse{}, forkRefused(err, id)
	}
	acq, err := f.cfg.CreationStore.AcquireFork(ctx, id, payloadHash, localAppRef(mintedID), mintedID)
	if err != nil {
		return appwire.ThreadForkResponse{}, creationAcquireError(id, err)
	}
	if acq.Response != nil {
		childID := acq.Response.Thread.ID
		resp, found, err := f.finished(ctx, childID)
		if err == nil && !found {
			err = targetDeletedError(localAppRef(childID), id)
		}
		return resp, err
	}
	// Later duplicates wait on this owner, so its work must not end with the
	// connection that happened to ask first.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), threadStartDetachedTimeout)
	defer cancel()
	defer func() {
		f.cfg.CreationStore.ReleaseOwner(acq.Owner, appwire.ThreadStartResponse{Thread: response.Thread}, forkErr)
	}()

	f.childID = acq.Record.CreatedSessionID
	var resp appwire.ThreadForkResponse
	found := false
	if f.childID != mintedID {
		if resp, found, err = f.finished(ctx, f.childID); err != nil {
			return appwire.ThreadForkResponse{}, err
		}
	}
	if !found {
		var runErr error
		if resp, runErr = f.run(ctx); runErr != nil {
			// A failure after the child was finished still leaves a whole fork.
			if resp, found, err = f.finished(ctx, f.childID); err != nil {
				return appwire.ThreadForkResponse{}, err
			}
			if !found {
				_ = f.cfg.CreationStore.RollbackFork(id)
				return appwire.ThreadForkResponse{}, forkRefused(runErr, id)
			}
		}
	}
	// The record already names a finished child, so one that cannot be marked
	// completed answers the next request the same way.
	if err := f.cfg.CreationStore.CommitCompleted(id, appwire.ThreadStartResponse{Thread: resp.Thread}); err != nil {
		hubLogFor(f.cfg).Warn(fmt.Sprintf("fork %s: record completion: %v", resp.Thread.Evener.Ref, err))
	}
	return resp, nil
}

// finished answers for the fork named childID if an earlier attempt finished
// it, and reports false when no such session exists. A deleted fork is refused
// as deleted.
func (f forkRequest) finished(ctx context.Context, childID string) (appwire.ThreadForkResponse, bool, error) {
	id := f.params.ClientMutationID
	if err := deletionFenceError(f.cfg, localAppRef(childID), childID, id); err != nil {
		return appwire.ThreadForkResponse{}, false, err
	}
	entry, ok, err := savedSession(ctx, f.cfg, childID)
	if err != nil {
		return appwire.ThreadForkResponse{}, false, creationOutcomeUnknown(err, id)
	}
	if !ok {
		return appwire.ThreadForkResponse{}, false, nil
	}
	stateDir, err := forkStateDir(f.cfg, entry)
	if err != nil {
		return appwire.ThreadForkResponse{}, false, creationOutcomeUnknown(err, id)
	}
	meta, err := schema.LoadSessionMeta(stateDir, childID)
	if errors.Is(err, os.ErrNotExist) {
		return appwire.ThreadForkResponse{}, false, nil
	}
	if err != nil {
		return appwire.ThreadForkResponse{}, false, creationOutcomeUnknown(err, id)
	}
	originalInput := ""
	if f.params.DeferInput {
		// The parent may be gone by now. Its fork is still the answer.
		if originalInput, err = agent.ForkOriginalInput(stateDir, meta.ParentSessionID, meta.DivergenceTurn); err != nil {
			hubLogFor(f.cfg).Warn(fmt.Sprintf("fork %s: read original input: %v", childID, err))
		}
	}
	return f.buildForkResponse(childID, originalInput), true, nil
}

// run makes the fork.
func (f forkRequest) run(ctx context.Context) (appwire.ThreadForkResponse, error) {
	if err := f.refuseDeletedTarget(); err != nil {
		return appwire.ThreadForkResponse{}, err
	}
	locked, err := f.lockTargets(ctx)
	if err != nil {
		return appwire.ThreadForkResponse{}, err
	}
	defer locked.unlock()
	entry, err := f.verifyLocked(ctx, locked)
	if err != nil {
		return appwire.ThreadForkResponse{}, err
	}
	if f.params.Aside {
		return f.forkAside(entry, locked.sessionID)
	}
	return f.forkBranch(entry, locked.sessionID, f.turn)
}

// forkRequest is one local thread/fork call.
type forkRequest struct {
	cfg           hubcore.WebConfig
	params        appwire.ThreadForkParams
	ref           appwire.Ref
	modelOverride cmdutil.ModelRef
	// turn is the source turn a divergent fork branches from.
	turn int
	// childID is the session ID the child must take, or empty for a new one.
	childID string
}

// forkLocked is the state a fork holds once its per-session locks are taken:
// the session the branch reads, every identity the fork fences with the
// recovery epoch sampled for it, and the release for the locks.
type forkLocked struct {
	sessionID string
	targets   []string
	epochs    map[string]uint64
	unlock    func()
}

// refFor is the ref the client addressed when id is the requested thread, else
// none: the session it resolves to was not named by the request.
func (f forkRequest) refFor(id string) string {
	if id == f.ref.ThreadID {
		return f.params.Ref
	}
	return ""
}

// refuseDeletedTarget answers a fork whose target the hub already knows is gone.
func (f forkRequest) refuseDeletedTarget() error {
	// A target the hub already knows is gone is answered before daemon
	// discovery, which is the one fence below that can fail for its own
	// reasons: deletion is terminal and tells the client to stop, a discovery
	// failure is transient and tells it to retry, so letting the transient
	// answer mask the terminal one keeps a client retrying a fork that can
	// never succeed.
	//
	// Both identities, for the same reason the locked pass covers both: a
	// stable alias resolves to the session a fork would branch, and a deletion
	// fence on that session is every bit as terminal as one on the alias. The
	// resolution here is the roster as it stands, which may be a scan old —
	// acceptable for an answer that is terminal whichever way it lands, and
	// re-derived below once the refresh has run. These reads take no lock; the
	// locked pass still re-reads both identities under theirs. With no deletion
	// store there is nothing to read, and resolving for it would be a roster
	// lookup per fork for an answer that cannot exist.
	if f.cfg.DeletionStore != nil {
		for _, id := range forkFenceTargets(f.ref.ThreadID, forkTargetSessionID(f.cfg, f.ref.ThreadID)) {
			if err := deletionFenceErrorNaming(f.cfg, f.refFor(id), id, f.params.Ref, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// lockTargets refreshes the roster, resolves the session the fork would branch
// and takes the per-session deletion locks of every identity the fork fences.
// The caller releases them with unlock.
func (f forkRequest) lockTargets(ctx context.Context) (forkLocked, error) {
	// One roster refresh serves every fence below, and it has to land before
	// them: a live-delegate fence read off the previous scan admits a delegate
	// the parent daemon picked up since, and this is also the scan that resolves
	// the session the branch will actually read — which the recovery and
	// deletion fences have to reserve alongside the alias the client asked
	// about, and cannot if they run first.
	if err := refreshDaemonRestartRequiredError(ctx, f.cfg, f.params.Ref, f.ref.ThreadID, ""); err != nil {
		return forkLocked{}, err
	}
	sessionID := forkTargetSessionID(f.cfg, f.ref.ThreadID)
	// Sample every epoch, then take every lock, then check: an epoch read after
	// its own lock cannot see a recovery that began while this request waited
	// for that lock, and acquiring in sorted order is the convention
	// resumeThread and forceStopThread already follow, so two requests holding
	// these per-session locks cannot deadlock against each other.
	targets := forkFenceTargets(f.ref.ThreadID, sessionID)
	epochs := make(map[string]uint64, len(targets))
	for _, id := range targets {
		epochs[id] = sessionRequestRecoveryEpoch(ctx, f.cfg, f.refFor(id), id)
	}
	var unlockTargets []func()
	unlock := func() {
		for _, unlock := range slices.Backward(unlockTargets) {
			unlock()
		}
	}
	lockOrder := slices.Clone(targets)
	slices.Sort(lockOrder)
	for _, id := range lockOrder {
		unlockTarget, err := lockDeletionTarget(ctx, f.cfg, f.refFor(id), id)
		if err != nil {
			unlock()
			return forkLocked{}, err
		}
		unlockTargets = append(unlockTargets, unlockTarget)
	}
	return forkLocked{sessionID: sessionID, targets: targets, epochs: epochs, unlock: unlock}, nil
}

// verifyLocked checks, under the held locks, that the session the fork would
// branch is still the one resolved before them and that no deletion, recovery
// or live delegate refuses it, and returns the daemon's ownership entry.
func (f forkRequest) verifyLocked(ctx context.Context, locked forkLocked) (hubcore.PastEntry, error) {
	sessionID := locked.sessionID
	// The target had to be resolved before the locks, so that both identities
	// could be taken in one sorted pass. A thread/clear landing while this
	// request waited for them moves the session the ref names, and the fences
	// below would then reserve one session while the branch read another. Refuse
	// instead, the same recheck resumeThread performs after acquiring these
	// mutexes; the client re-reads and asks again.
	//
	// Both sources the hub can read cheaply under the locks have to still agree
	// with the pre-lock answer. The rendezvous is the one that catches a clear:
	// the roster learns of it only when its watcher next re-lists, so asking the
	// roster alone would compare the pre-lock reading to the same stale reading.
	// Refreshing the roster here is not the alternative — that probes daemons
	// while two per-session mutexes are held. The roster is still asked because
	// a snapshot that HAS caught up has to agree too: a move the roster already
	// knows about is refused by this same recheck rather than waiting for the
	// rendezvous read to notice it independently. In a configuration that gives
	// the hub only one of the two sources, both readings reach that one source
	// and the comparison is a re-read rather than a second opinion.
	current, rendezvousErr := forkTargetSessionIDUnderLock(f.cfg, f.ref.ThreadID)
	if rendezvousErr != nil {
		// The client's refusal is retryable and says nothing an operator can
		// act on. A hub whose process handles cannot be opened at all — a
		// permission or sandbox problem, not a per-fork one — would otherwise
		// refuse every fork with no server-side trace, so the one refusal that
		// reaches the client is traced here and only here.
		hubLogFor(f.cfg).Warn(fmt.Sprintf("fork refused: cannot verify session ownership for %s: %v", f.params.Ref, rendezvousErr))
		return hubcore.PastEntry{}, appwire.Unavailable("cannot verify session ownership: " + rendezvousErr.Error())
	}
	if current != sessionID || forkTargetSessionID(f.cfg, f.ref.ThreadID) != sessionID {
		return hubcore.PastEntry{}, appwire.Unavailable("session ownership changed; refresh before forking")
	}
	// Deletion across every identity first, then recovery across every
	// identity: the two refusals differ in kind — a deleted target is terminal
	// and carries MutationOutcomeTargetDeleted, a recovery fence is retryable
	// once the session is resumed — so which one a client is told about must
	// not depend on the order the locks above happened to need.
	for _, id := range locked.targets {
		if err := deletionFenceErrorNaming(f.cfg, f.refFor(id), id, f.params.Ref, ""); err != nil {
			return hubcore.PastEntry{}, err
		}
	}
	for _, id := range locked.targets {
		if err := sessionActionRecoveryError(ctx, f.cfg, f.refFor(id), id, locked.epochs[id]); err != nil {
			return hubcore.PastEntry{}, err
		}
	}
	// Over the same targets as the two passes above, and for the same reason:
	// the capability projection fences both identities on the recovery signals
	// with this one predicate (hubForkRecoveryFencedNow for the alias,
	// hubForkResolvedSessionFenced for the session it resolves to), so the RPC
	// states the rule the same way rather than a second time in a second shape.
	// Both identities land on one roster entry whenever a daemon is live, so the
	// status conjunct costs a Find for the resolved id and adds no refusal there.
	// The recovery locks are keyed by id, so that conjunct stays per-identity and
	// is deliberately stricter over both.
	for _, id := range locked.targets {
		if hubForkIdentityFenced(f.cfg, id, forkThreadOwnerFor(f.cfg, id)) {
			return hubcore.PastEntry{}, sessionResumeRequiredError()
		}
	}
	entry, ok, entryErr := ownershipEntry(ctx, f.cfg, sessionID)
	if entryErr != nil {
		return hubcore.PastEntry{}, appwire.Unavailable(entryErr.Error())
	}
	if !ok {
		return hubcore.PastEntry{}, appwire.Unavailable("local thread ownership is not available")
	}
	if err := refuseACPArchiveMutation(entry); err != nil {
		return hubcore.PastEntry{}, err
	}
	// Both identities are fenced: the transcript about to be branched, and the
	// one the capability projection answered for, so the RPC stays at least as
	// strict as the action it advertised. A live delegate is not a recovery
	// fence — an explicit resume cannot clear it — so it keeps its own refusal
	// rather than the shared recovery predicate's.
	if hubForkLiveDelegateFenced(f.cfg, f.ref.ThreadID) || hubForkLiveDelegateFenced(f.cfg, sessionID) {
		return hubcore.PastEntry{}, appwire.Unavailable("a delegate running inside a live daemon cannot be forked")
	}
	return entry, nil
}

// forkStateDir is the state directory the parent session's transcript lives in.
func forkStateDir(cfg hubcore.WebConfig, entry hubcore.PastEntry) (string, error) {
	stateDir := entry.StateDir
	if stateDir == "" {
		stateDir = cfg.StateDir
	}
	if stateDir == "" {
		return "", appwire.Unavailable("state dir not resolvable for parent thread")
	}
	return filepath.Abs(stateDir)
}

// forkThreadResponse is the response naming the new child thread.
func forkThreadResponse(childID, originalInput string) appwire.ThreadForkResponse {
	childRef := appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: childID}.String()
	return appwire.ThreadForkResponse{
		Thread: appwire.Thread{
			ID:        childID,
			SessionID: childID,
			Source:    "local",
			Evener:    appwire.EvenerThread{Ref: childRef},
		},
		OriginalInput: originalInput,
	}
}

func (f forkRequest) buildForkResponse(childID, originalInput string) appwire.ThreadForkResponse {
	resp := forkThreadResponse(childID, originalInput)
	model := f.modelOverride.Model
	profile := f.modelOverride.Provider
	if (model == "" || profile == "") && f.cfg.Past != nil {
		if pe, ok := f.cfg.Past.Find(childID); ok {
			row := pe.Row()
			model = cmp.Or(model, row.Model)
			profile = cmp.Or(profile, row.ProfileID)
		}
	}
	resp.Thread.ModelProvider = model
	resp.Thread.Evener.Profile = profile
	return resp
}

func (f forkRequest) forkOptions() []agent.ForkOption {
	var opts []agent.ForkOption
	if f.modelOverride.Model != "" {
		opts = append(opts, agent.WithForkModel(f.modelOverride.Provider, f.modelOverride.Model))
	}
	if f.childID != "" {
		opts = append(opts, agent.WithForkChildID(f.childID))
	}
	return opts
}

// forkAside starts an aside session beside the parent.
func (f forkRequest) forkAside(entry hubcore.PastEntry, sessionID string) (appwire.ThreadForkResponse, error) {
	stateDir, err := forkStateDir(f.cfg, entry)
	if err != nil {
		return appwire.ThreadForkResponse{}, err
	}
	childID, err := hubAsideSession(stateDir, sessionID, f.forkOptions()...)
	if err != nil {
		return appwire.ThreadForkResponse{}, err
	}
	if f.cfg.Past != nil {
		_, _ = f.cfg.Past.Rebuild()
	}
	return f.buildForkResponse(childID, ""), nil
}

// forkBranch branches the parent session at the divergence turn.
func (f forkRequest) forkBranch(entry hubcore.PastEntry, sessionID string, turn int) (appwire.ThreadForkResponse, error) {
	stateDir, err := forkStateDir(f.cfg, entry)
	if err != nil {
		return appwire.ThreadForkResponse{}, err
	}
	var childID, originalInput string
	if f.params.DeferInput {
		childID, originalInput, err = hubForkSessionAt(stateDir, sessionID, turn, f.params.Label, f.forkOptions()...)
	} else {
		childID, err = hubForkSession(stateDir, sessionID, turn, f.params.EditedInput, f.params.Label, f.forkOptions()...)
	}
	if err != nil {
		return appwire.ThreadForkResponse{}, forkDivergencePositionWireError(err)
	}
	if f.cfg.Past != nil {
		_, _ = f.cfg.Past.Rebuild()
	}
	return f.buildForkResponse(childID, originalInput), nil
}

// forkRemoteThread forks a thread owned by another host through its source.
func forkRemoteThread(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadForkParams) (appwire.ThreadForkResponse, error) {
	if params.Aside {
		return appwire.ThreadForkResponse{}, forkRefused(appwire.Unavailable("aside is only supported for local evener threads"), params.ClientMutationID)
	}
	return withDeletionTargetOwnership(ctx, cfg, params.Ref, "", "", func() (appwire.ThreadForkResponse, error) {
		source, err := sourceForThread(sources, params.Ref, "")
		if err != nil {
			return appwire.ThreadForkResponse{}, err
		}
		if threadForkRequiresTurnCapability(params) {
			if err := ensureThreadActionAvailable(ctx, source, params.Ref, params.ClientMutationID, "fork"); err != nil {
				return appwire.ThreadForkResponse{}, err
			}
		}
		return source.ForkThread(ctx, params)
	})
}

// validateThreadForkParams rejects the parameter combinations no fork can carry
// out, and returns the source turn a divergent fork branches from. It reads only
// the request, so the handler can answer a malformed one without refreshing
// daemon ownership or resolving the target's transcript.
func validateThreadForkParams(params appwire.ThreadForkParams) (int, cmdutil.ModelRef, error) {
	modelOverride, err := parseForkModelOverride(params.ModelProvider, params.Model)
	if err != nil {
		return 0, cmdutil.ModelRef{}, appwire.InvalidParams(err.Error())
	}
	if params.Aside {
		if strings.TrimSpace(params.SourceItemKey) != "" || strings.TrimSpace(params.EditedInput) != "" || strings.TrimSpace(params.Label) != "" || params.DeferInput {
			return 0, cmdutil.ModelRef{}, appwire.InvalidParams("aside does not accept sourceItemKey, editedInput, deferInput, or label")
		}
		return 0, modelOverride, nil
	}
	turn, err := parseSourceItemKey(params.SourceItemKey)
	if err != nil {
		return 0, cmdutil.ModelRef{}, appwire.InvalidParams(err.Error())
	}
	if params.DeferInput && strings.TrimSpace(params.EditedInput) != "" {
		return 0, cmdutil.ModelRef{}, appwire.InvalidParams("editedInput and deferInput are mutually exclusive")
	}
	if !params.DeferInput && strings.TrimSpace(params.EditedInput) == "" {
		return 0, cmdutil.ModelRef{}, appwire.InvalidParams("editedInput is required")
	}
	return turn, modelOverride, nil
}

func parseForkModelOverride(modelProvider, model string) (cmdutil.ModelRef, error) {
	provider := strings.TrimSpace(modelProvider)
	rawModel := strings.TrimSpace(model)
	if provider != "" && rawModel == "" {
		return cmdutil.ModelRef{}, errors.New("model is required when modelProvider is set")
	}
	if rawModel == "" {
		return cmdutil.ModelRef{}, nil
	}
	if provider != "" {
		if strings.HasPrefix(rawModel, "/") {
			return cmdutil.ModelRef{}, fmt.Errorf("model %q must use provider/model", rawModel)
		}
		if !strings.HasPrefix(strings.ToLower(rawModel), strings.ToLower(provider)+"/") {
			rawModel = provider + "/" + rawModel
		}
	}
	return hubParseModelRef(rawModel)
}

// forkThreadOwner is the roster's answer about one thread. liveDaemonForThread
// is a map lookup that falls through to a full roster snapshot clone-and-sort
// for any thread that is not a live daemon's current session — the bulk of a
// list response — so a caller that needs the answer more than once resolves it
// into this and hands it on rather than asking again.
type forkThreadOwner struct {
	entry hubcore.LiveEntry
	live  bool
}

func forkThreadOwnerFor(cfg hubcore.WebConfig, threadID string) forkThreadOwner {
	if cfg.Roster == nil {
		return forkThreadOwner{}
	}
	entry, live := liveDaemonForThread(cfg.Roster, threadID)
	return forkThreadOwner{entry: entry, live: live}
}

// statusFenced reports whether this daemon is announcing a recovery fence in
// the status it reports.
func (o forkThreadOwner) statusFenced() bool {
	if !o.live {
		return false
	}
	return hubForkStatusFenced(appwire.ThreadStatus{Type: o.entry.Status})
}

// sessionID is the session this daemon is running, with the fallback order
// liveDaemonForSession uses: a probe that answered without naming its session
// leaves LiveEntry.SessionID empty, and the rendezvous entry it carries still
// names the daemon's current one. A live owner that names no session at all
// answers the requested id — the claim path under the locks answers the same,
// and a resolver that fell through to the recovery redirect here could disagree
// with it and refuse a fork for an ownership change that did not happen.
//
// It answers "" only when no daemon owns the thread.
func (o forkThreadOwner) sessionID(threadID string) string {
	if !o.live {
		return ""
	}
	return cmp.Or(o.entry.SessionID, o.entry.Entry.SessionID, o.entry.ThreadID, threadID)
}

// forkSource names which of the hub's two ownership sources answers a fork
// resolution, and so which one a caller trusts.
type forkSource int

const (
	// forkSourceRoster reads the roster, the source the pre-lock (advisory)
	// caller consults because it can be read without probing a daemon under a
	// per-session lock.
	forkSourceRoster forkSource = iota
	// forkSourceRendezvous reads the run dir's rendezvous entries, the source a
	// clear updates synchronously and so the source the under-lock
	// (authoritative) caller trusts.
	forkSourceRendezvous
)

// resolveForkTarget is the one source-deciding fork resolver: it reads the
// configured ownership source once and answers the session the requested thread
// names. The pre-lock and under-lock callers are thin wrappers that re-establish
// their own error contracts over this one decision.
//
// authoritative names the source the caller trusts. The two callers differ only
// in that choice and in how they treat a source they cannot read: the under-lock
// caller reads the rendezvous, which a clear updates synchronously, and reports
// the source's refusal; the pre-lock caller reads the roster and replaces the
// refusal with the shared redirect tail. When the trusted source is not
// configured the other one answers, and when neither is the redirect tail does —
// so a hub given only one source cannot make the two callers disagree about an
// alias nothing has touched and refuse a valid fork as an ownership change, and
// neither fallback recurses into the other resolver.
//
// With both sources configured, which production always is (main.go builds the
// roster from the run dir that becomes WebConfig.RunDir), the rendezvous stays
// authoritative under the locks and the roster ahead of them.
func resolveForkTarget(cfg hubcore.WebConfig, threadID string, authoritative forkSource) (string, error) {
	switch {
	case authoritative == forkSourceRoster && cfg.Roster != nil:
		return forkTargetFromRoster(cfg, threadID), nil
	case authoritative == forkSourceRendezvous && cfg.RunDir != "":
		return forkTargetFromRendezvous(cfg, threadID)
	case cfg.Roster != nil:
		return forkTargetFromRoster(cfg, threadID), nil
	case cfg.RunDir != "":
		return forkTargetFromRendezvous(cfg, threadID)
	default:
		return forkRedirectSessionID(cfg, threadID), nil
	}
}

// forkTargetFromRoster resolves through the roster: the live owner it names, or
// the shared redirect tail when no daemon owns the thread. It never reports an
// error; a roster the hub holds is always answerable.
func forkTargetFromRoster(cfg hubcore.WebConfig, threadID string) string {
	return forkTargetSessionIDFor(cfg, threadID, forkThreadOwnerFor(cfg, threadID))
}

// forkTargetFromRendezvous resolves through the run dir's rendezvous entries,
// the source a clear updates synchronously: a daemon rewrites its entry as it
// swaps sessions (cmd/evener/serve.go's clear hook writes it through
// rvreg.UpdateSessionID, before the replacement session goes live, so the file
// is never behind the daemon). That is why resumeThread's recheck is not fooled
// by a roster that has not caught up, and why the fork rechecks here.
//
// Every local claim on the alias that forkClaimIsLiveOwner admits is collected,
// not just the first the directory listed: two daemons can claim one stable
// workspace ref, and nothing downstream catches that — ownershipEntry refuses a
// session id found in two project directories, never a second daemon claiming
// the same alias. So the claims go through resumeClaimTarget, the conflict
// check the resume path already uses for this shape, which settles them by
// liveness and refuses when it cannot.
//
// It diverges from resumeOwnershipStep in one deliberate way: a ListStrict
// failure refuses the fork as unverifiable, where resumeOwnershipStep degrades
// to the roster. A caller that must not resolve through a source it could not
// read gets that refusal, and a retryable one is the safe direction for a
// mutation. A claim whose own process cannot be verified is refused the same
// way, and for the same reason.
//
// For a thread nothing currently claims it answers the requested id's redirect,
// the same tail the roster-backed resolution reaches when no live daemon owns
// the thread.
func forkTargetFromRendezvous(cfg hubcore.WebConfig, threadID string) (string, error) {
	entries, err := rendezvous.ListStrict(cfg.RunDir)
	if err != nil {
		return "", err
	}
	controller := cfg.DaemonProcesses
	if controller == nil {
		controller = daemonprocess.NewController()
	}
	var claims []rendezvous.Entry
	for _, entry := range entries {
		if entry.SourceID != "" && entry.SourceID != appwire.LocalSourceID {
			continue
		}
		if !slices.Contains(forceStopAliases(entry), threadID) {
			continue
		}
		live, verifyErr := forkClaimIsLiveOwner(controller, entry)
		if verifyErr != nil {
			// Which entry could not be verified rides on the error rather than
			// being logged here: the pre-lock caller swallows the error, so
			// logging at the failure would trace forks that were never refused.
			// The refusing call site logs it once.
			return "", fmt.Errorf("daemon claiming %s (pid %d): %w", localAppRef(threadID), entry.PID, verifyErr)
		}
		if live {
			claims = append(claims, entry)
		}
	}
	if len(claims) > 0 {
		// The claims are the authority when any exist; the recovery redirect
		// below is the fallback for an alias nothing claims, so neither target
		// is passed in here.
		return resumeClaimTarget(cfg, claims, "", "")
	}
	return forkRedirectSessionID(cfg, threadID), nil
}

// forkRedirectSessionID is what a thread no live daemon owns resolves to: the
// session a recovery redirected it onto, the one a thread/clear moved the
// conversation to, else the thread itself. A completed
// explicit resume records that redirect and never clears it
// (ResumeLocks.RecordResolvedSession), so an alias whose daemon has since
// stopped still names the session the resume settled on. Both resolvers end
// here, which is what keeps them from disagreeing while nothing is changing:
// one that stopped at the alias would read "ownership changed" off a redirect
// that has been stable since before the request started.
// Redirects chain. PersistForceStop rewrites only the aliases of the group it
// is handed and RecordResolvedSession writes onto whichever group an alias
// currently points at, so resuming A onto B and later B onto C leaves both
// records standing: one hop would branch B, a session already retired.
// resumeOwnership traverses the same chains for the same reason, which is why
// its loop and cycle guard exist.
//
// A cycle stops rather than refusing. Both resolvers share this tail, so
// whatever a corrupted chain answers they answer alike and no fork is refused
// for an ownership change that did not happen; whether that id can be forked at
// all is still ownershipEntry's to decide.
//
// A completed redirect is followed only while the session it names has not
// durably ended. RecordResolvedSession writes it once and never clears it, so
// once that session has itself ended and awaits an explicit resume, following
// the hop would route every fork into the ended session's recovery fence
// forever. The alias falls back to itself there; whether the alias can be
// forked is still the fence and ownership checks' to decide. A merely temporary
// stop fence is not an ending — a refused force stop gives it back — so the
// redirect still resolves and the target's own fence refuses the fork. A
// durable, still-pending recovery target (ResumeSessionID) is likewise not
// retired: it is the live obligation, and the fork is refused through the
// target's own fence until that resume completes.
func forkRedirectSessionID(cfg hubcore.WebConfig, threadID string) string {
	if cfg.ResumeLocks == nil {
		return cmp.Or(clearedInto(cfg, threadID), threadID)
	}
	current := threadID
	seen := map[string]bool{current: true}
	for {
		next := cmp.Or(cfg.ResumeLocks.RecoveryState(current).ResumeSessionID, clearedInto(cfg, current))
		if next == "" {
			next = cfg.ResumeLocks.ResolvedSessionID(current)
			if next != "" && cfg.ResumeLocks.RecoveryEnded(next) {
				return current
			}
		}
		if next == "" || next == current || seen[next] {
			return current
		}
		seen[next] = true
		current = next
	}
}

// forkFenceTargets is every identity one fork has to reserve, in request order:
// the alias the client asked about, then the session the branch actually reads
// when the two differ. Fences are checked in this order so a refusal reports
// the identity the client named whenever both are fenced the same way; the
// locks are taken over a sorted copy, which is a separate concern.
func forkFenceTargets(requestedID, sessionID string) []string {
	targets := []string{requestedID}
	if sessionID != "" && sessionID != requestedID {
		targets = append(targets, sessionID)
	}
	return targets
}

// forkTargetSessionID resolves the transcript a fork request names. A daemon
// keeps its stable workspace ref across thread/clear while its session id moves
// on (cmd/evener/serve.go's clear hook writes the replacement id into the
// rendezvous entry and leaves WorkspaceRef alone), and both the live read and
// the capability projection answer that stable ref with the CURRENT session. A
// fork has to branch the transcript the client was reading; the requested ref
// stays the identity for recovery and deletion fencing, which reserve the
// alias the client asked about.
//
// It is the pre-lock caller of resolveForkTarget: the roster answers it, and a
// source it cannot read has no refusal to make, so it falls back to the shared
// redirect tail. The under-lock pass reaches the same source again and refuses
// with the reason.
func forkTargetSessionID(cfg hubcore.WebConfig, threadID string) string {
	sessionID, err := resolveForkTarget(cfg, threadID, forkSourceRoster)
	if err != nil {
		return forkRedirectSessionID(cfg, threadID)
	}
	return sessionID
}

// forkTargetSessionIDUnderLock is the under-lock caller of resolveForkTarget:
// the rendezvous answers it and its refusal is reported, so fork admission can
// refuse a target it cannot verify rather than resolve through it.
func forkTargetSessionIDUnderLock(cfg hubcore.WebConfig, threadID string) (string, error) {
	return resolveForkTarget(cfg, threadID, forkSourceRendezvous)
}

// forkTargetSessionIDFor is forkTargetSessionID with the roster already asked,
// for a caller that needs the same answer more than once in one pass.
func forkTargetSessionIDFor(cfg hubcore.WebConfig, threadID string, owner forkThreadOwner) string {
	if sessionID := owner.sessionID(threadID); sessionID != "" {
		return sessionID
	}
	// No live daemon owns the thread, so the recovery redirect answers — the
	// same tail forkTargetSessionIDUnderLock reaches, so the pre-lock reading
	// and the recheck cannot disagree while nothing is moving. The roster has
	// already applied forkClaimIsLiveOwner's rule for this reading: a marker
	// whose process is gone is retained as crashed and liveDaemonForThread
	// skips it.
	return forkRedirectSessionID(cfg, threadID)
}

// forkClaimIsLiveOwner reports whether a rendezvous claim still has a daemon
// behind it. This is the single liveness rule both fork resolutions answer
// from. The pre-lock one gets it from the roster, which marks an entry whose
// PID is confirmed gone as Crashed and retains it only for crash reporting, so
// liveDaemonForThread never returns one; the under-lock collection applies it
// here. Without that, a daemon that cleared to a new session and then crashed
// would leave a marker the two readings disagreed about, and every fork through
// its alias would be refused for an ownership change that never happened.
//
// The two sides reach that rule through different mechanisms and neither should
// be "simplified" into the other: the roster asks whether the PID exists at all
// (processAlive's signal 0, internal/hubcore/roster_unix.go), while this probe
// binds the process and verifies it is still the generation the rendezvous
// describes (daemonprocess's pidfd on Linux, an O_NOFOLLOW handle plus verify()
// on Darwin). They agree on the case that decides this — a PID confirmed gone
// is dead to both — and the stricter one only ever withholds liveness from a
// PID that has been reused, which is not an owner either.
//
// There are three outcomes, not two, and the third is why this returns an
// error. A claim whose process verifies is live. A claim whose process has
// exited is gone and is dropped. A claim whose verification fails for any other
// reason — a malformed entry, a stale one, a PID since reused — is
// UNVERIFIABLE, and the caller refuses the fork rather than resolving through
// it: with a single claim resumeClaimTarget returns it without opening
// anything, so calling an unverifiable claim live would let a file alone
// authorize a fork with ownership never established.
//
// The caller stops at the first unverifiable claim, so an alias carrying one
// unverifiable entry and one that verifies refuses as unverifiable without
// reaching the ambiguity path — the conservative reading: a set the hub cannot
// fully account for is not a set it should pick a winner from.
//
// An ambiguous alias is therefore probed twice, here and again in
// resumeClaimTarget's conflict branch; that is accepted rather than threaded
// through, since only a contested alias pays it.
func forkClaimIsLiveOwner(controller daemonprocess.Controller, entry rendezvous.Entry) (bool, error) {
	process, err := controller.Open(daemonprocess.DaemonTarget(entry))
	if errors.Is(err, daemonprocess.ErrExited) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The daemon answered, which is the whole question here; the probe handle
	// is released immediately and a close failure does not change that answer.
	_ = process.Close()
	return true, nil
}

func threadForkRequiresTurnCapability(params appwire.ThreadForkParams) bool {
	return strings.TrimSpace(params.SourceItemKey) != "" ||
		strings.TrimSpace(params.EditedInput) != "" ||
		strings.TrimSpace(params.Label) != "" ||
		params.DeferInput
}

// parseSourceItemKey resolves a transcriptKey (transcriptindex.ItemKey) to the
// 1-based transcript entry index agent.ForkSessionAtUserTurn and
// agent.ForkSession divergence on. The key's turn id is not otherwise
// validated here: whether the named entry exists, and whether it is a
// USER_INPUT entry, is answered downstream when the fork actually reads the
// parent transcript.
func parseSourceItemKey(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, errors.New("sourceItemKey is required")
	}
	_, position, err := transcriptindex.ParseItemKey(raw)
	if err != nil {
		return 0, fmt.Errorf("sourceItemKey is not a valid transcript item key: %w", err)
	}
	if position.Entry == 0 {
		return 0, errors.New("sourceItemKey names the transcript header, which is not a turn")
	}
	return int(position.Entry), nil
}

// forkDivergencePositionWireError maps agent.ErrDivergencePositionOutOfRange
// and agent.ErrDivergencePositionNotUserInput to appwire.InvalidParams: the
// sourceItemKey named an entry the parent transcript doesn't have, or one
// that isn't a USER_INPUT entry. Both are refusals of the client's chosen
// item, not a hub failure, so they must not fall through to InternalError.
// Any other error (a missing parent, an I/O failure, ...) is returned
// unchanged.
func forkDivergencePositionWireError(err error) error {
	if errors.Is(err, agent.ErrDivergencePositionOutOfRange) || errors.Is(err, agent.ErrDivergencePositionNotUserInput) {
		return appwire.InvalidParams(err.Error())
	}
	return err
}

// readSpawnedLocalThread keeps pre-admission reads in the same recovery scope
// as ordinary calls so a stalled read cannot retain resume ownership forever.
func readSpawnedLocalThread(ctx context.Context, sources *appsource.Registry, entry rendezvous.Entry) (appwire.ThreadReadResponse, error) {
	local, err := spawnedLocalDaemonSource(sources)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	return local.ReadThreadAtEntry(ctx, entry, appwire.ThreadReadParams{Ref: localSpawnWorkspaceRef(entry)})
}

func spawnedLocalDaemonSource(sources *appsource.Registry) (*appsource.LocalDaemonSource, error) {
	source, ok := sources.Source(appwire.LocalSourceID)
	if ok {
		if local, ok := source.(*appsource.LocalDaemonSource); ok {
			return local, nil
		}
	}
	return nil, appwire.Unavailable("local daemon source is not configured")
}
