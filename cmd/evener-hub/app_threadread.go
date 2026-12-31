package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpdiag/diagwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm/registry"
)

// costFor is the $/Mtok cost the hub's registry resolves for instance/model
// (spec §7.5) — what every dollar figure a past thread reports is derived
// from. Nil when the hub holds no registry, the reference does not resolve, or
// the row carries no cost: the caller then renders nothing.
func costFor(reg *hubcore.ProviderRegistry, instance, model string) *registry.Cost {
	if reg == nil {
		return nil
	}
	r := reg.Get()
	if r == nil {
		return nil
	}
	// The cost is a fact of the row, not a credential: resolving at facts
	// depth prices the session without ever materializing one (spec §10.1).
	res, err := r.ResolveInstanceModelFacts(instance, model)
	if err != nil {
		return nil
	}
	return res.Caps.Cost
}

// evenerUsageFromCumulative maps a persisted SessionMeta.CumulativeUsage
// to the saved thread's AppWire token totals. Returns nil when every total
// (including CacheReadTokens) is zero: a session that never accumulated usage,
// or a meta written before WS2 (mirrors evenerUsageFromLLM in cmd/evener/serve.go).
func evenerUsageFromCumulative(u schema.CumulativeUsage) *appwire.EvenerUsage {
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheReadTokens == 0 && u.TotalTokens == 0 {
		return nil
	}
	return &appwire.EvenerUsage{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: u.CacheReadTokens,
		TotalTokens:     u.TotalTokens,
	}
}

// pastEntryCost is costFor over the instance and model a past session
// recorded, the pair every one of its persisted figures is priced at.
func pastEntryCost(cfg hubcore.WebConfig, entry hubcore.PastEntry) *registry.Cost {
	row := entry.Row()
	return costFor(cfg.Registry, row.ProfileID, row.Model)
}

// pastEntryReasoningFacts is the daemonless read's reasoning facts: the effort
// level the session's saved Config persisted (SetReasoningEffort flushes
// meta.json, and resume reads it back, so a cold read reporting it is the
// same fact the resumed daemon would serve), plus the ladder,
// supportsReasoning and the unset-effort default the session's own
// ProfileID/Model resolve to at facts depth — the depth the live envelope's
// Profile.ReasoningEffortLevels, SupportsReasoning and DefaultReasoningEffort
// already answer from, so both projections agree on them for the same row. A
// row the registry cannot resolve reports an empty ladder, no support claim
// and no default rather than a guess.
func pastEntryReasoningFacts(cfg hubcore.WebConfig, entry hubcore.PastEntry, meta schema.SessionMeta) (effort string, levels []string, supportsReasoning bool, defaultEffort string) {
	row := entry.Row()
	effort = meta.Config.ReasoningEffort
	if cfg.Registry == nil {
		return effort, nil, false, ""
	}
	r := cfg.Registry.Get()
	if r == nil {
		return effort, nil, false, ""
	}
	res, err := r.ResolveInstanceModelFacts(row.ProfileID, row.Model)
	if err != nil {
		return effort, nil, false, ""
	}
	// The live profile answers SupportsReasoning with !Caps.ReasoningDisabled()
	// (agent/provider/profile.go), so an unstated verdict is supported, not
	// unsupported: an uncatalogued row on a custom gateway keeps its picker.
	// The default goes through the same rule, over the same row facts, that the
	// live envelope applies.
	levels, supportsReasoning = res.Caps.EffortValues, !res.Caps.ReasoningDisabled()
	return effort, levels, supportsReasoning, agent.DefaultReasoningEffort(res)
}

func pastThreadForRead(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (appwire.Thread, bool, error) {
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		return appwire.Thread{}, false, nil
	}
	// One read, one revision: the summary projection, skill catalog, and
	// derived-totals cut all consume the meta decoded here instead of each
	// re-reading the same file mid-request.
	meta, err := entry.MetaFor()
	if err != nil {
		return appwire.Thread{}, true, err
	}
	thread, err := pastEntryThread(ctx, cfg, entry, meta, params.IncludeTurns)
	if err != nil {
		return thread, true, err
	}
	thread = attachPastThreadSkillCatalog(meta, thread)
	// One thread, one transcript: this path can afford the full-transcript
	// scans the per-entry list sweeps cannot (see stampDerivedTotals).
	// One combined scan answers both figures; two separate ones would read and
	// decode the same immutable bytes twice.
	return stampDerivedTotals(cfg, entry, meta, thread), true, nil
}

// afterSavedSubscriptionCapture lets tests hold a saved read between its
// ownership capture and disk projection. Production leaves it nil.
var afterSavedSubscriptionCapture func(appwire.ThreadReadParams)

// unavailableThreadReadResponse prefers saved turns, but a confirmed incompatible
// owner remains readable from roster metadata even before it has a past entry.
// It establishes nothing about the serving daemon, so a failed saved read
// underneath it stamps the owner as unknown.
func unavailableThreadReadResponse(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, bool, error) {
	return unavailableThreadReadResponseOwned(ctx, cfg, sources, params, unknownOwnerReadError, nil)
}

// unavailableThreadReadResponseOwned answers a read from the persisted
// transcript. stampReadError decides what a failure under it may claim: the
// caller passes daemonlessReadError only when it established that no daemon
// serves the thread, and unknownOwnerReadError otherwise.
func unavailableThreadReadResponseOwned(
	ctx context.Context,
	cfg hubcore.WebConfig,
	sources *appsource.Registry,
	params appwire.ThreadReadParams,
	stampReadError func(error) error,
	configureWindow func(*transcriptWindowPackOptions),
) (appwire.ThreadReadResponse, bool, error) {
	if params.LiveOnly {
		return appwire.ThreadReadResponse{}, false, nil
	}
	if err := params.ValidateAnswerContinuation(); err != nil {
		return appwire.ThreadReadResponse{}, false, err
	}
	appserver.MarkSlowRead(ctx, "fallback", appwire.Ref{})
	defer appserver.MarkSlowRead(ctx, "hub", appwire.Ref{})
	var entry hubcore.PastEntry
	var hasPast bool
	if params.Subscribe {
		knownTarget := false
		captured, err := withDeletionTargetOwnership(ctx, cfg, params.Ref, params.ThreadID, "", func() (bool, error) {
			delivery := ""
			// Use one retained candidate for delivery identity and disk projection.
			entry, hasPast = threadReadEntry(ctx, cfg, params)
			if hasPast && entry.Row().ID != "" {
				// The identity the request named, not the session that answers
				// for it: a relay delivers the conversation's live frames under
				// the former (threadRelayTarget).
				named, _ := localPastThreadID(params)
				delivery = localAppRef(named)
			} else if cfg.Roster != nil {
				if _, ok := cfg.Roster.RestartRequiredRootRef(normalizedAdmissionRef(params)); ok {
					delivery = normalizedAdmissionRef(params)
				}
			}
			if delivery == "" {
				return true, nil
			}
			knownTarget = true
			// Saved history has no live sequence cut. Buffer future relay frames
			// before reading disk, then release them after the successful response.
			// The ingress admission retains its lifecycle owner, which can differ
			// from a child's delivery identity. Failed hydration restores membership.
			return appserver.CaptureSubscriptionWithHandoff(
				ctx, params.ReplaceSubscription,
				func() string { return delivery },
				func() uint64 { return 0 },
				func() bool { return true },
				appserver.CaptureSubscriptionHandoff{},
			), nil
		})
		if err != nil {
			return appwire.ThreadReadResponse{}, false, err
		}
		if afterSavedSubscriptionCapture != nil {
			afterSavedSubscriptionCapture(params)
		}
		if !captured {
			return appwire.ThreadReadResponse{}, false, appwire.SessionUnavailable("thread subscription is unavailable")
		}
		if !knownTarget {
			return appwire.ThreadReadResponse{}, false, nil
		}
	} else {
		entry, hasPast = threadReadEntry(ctx, cfg, params)
	}
	if hasPast {
		response, ok, err := pastEntryItemReadResponseOwned(ctx, cfg, params, entry, configureWindow)
		return response, ok, stampReadError(err)
	}
	if _, required, err := restartRequiredDaemon(ctx, cfg, params.Ref, params.ThreadID); err != nil || !required {
		return appwire.ThreadReadResponse{}, false, err
	}
	source, ok := sources.Source(appwire.LocalSourceID)
	if !ok {
		return appwire.ThreadReadResponse{}, false, nil
	}
	listed, err := source.ListThreads(ctx, appwire.ThreadListParams{})
	if err != nil {
		return appwire.ThreadReadResponse{}, false, err
	}
	for _, thread := range listed.Data {
		matches := thread.ID == params.ThreadID || thread.Evener.Ref == localAppRef(params.ThreadID)
		if params.Ref != "" {
			matches = thread.Evener.Ref == params.Ref || localAppRef(thread.ID) == params.Ref
		}
		if matches && thread.Status.Type == appwire.ThreadStatusRestartRequired {
			thread = annotateThreadProject(thread)
			thread = applyHubCapabilities(cfg, thread)
			return appwire.ThreadReadResponse{Thread: thread}, true, nil
		}
	}
	return appwire.ThreadReadResponse{}, false, nil
}

// daemonlessReadError stamps a failed saved-history read's error with the
// daemonless generation and epoch 0, with no snapshot, and ATTESTING that the
// absence was established. Call it only where absence is established: a failed
// read must never claim a daemon is gone, because the only evidence it has is
// that it failed.
//
// The attestation is what a forwarding hub reads (appwire.NormalizeForwardedHistoryError):
// it must demote an UNQUALIFIED `daemonless` from a legacy peer, whose stamp
// says nothing about whether a daemon runs, and must preserve this one, which
// does say so. Without the distinction a controller would demote both, and a
// client holding a wait on a daemon that really exited would keep showing it
// until the saved history became readable again.
func daemonlessReadError(err error) error {
	if err == nil {
		return nil
	}
	return appwire.WithAttestedAbsence(appserver.WireError(err), 0)
}

// unknownOwnerReadError stamps a failed saved-history read's error with the
// generation and epoch it ran under when the serving daemon was never
// established: the fallback itself failed, and the live read that made the
// fallback necessary said nothing about who owned the thread.
func unknownOwnerReadError(err error) error {
	return stampSavedHistoryReadError(err, appwire.UnknownOwnerBootGeneration)
}

func stampSavedHistoryReadError(err error, bootGeneration string) error {
	if err == nil {
		return nil
	}
	return appwire.WithHistoryReadIdentity(appserver.WireError(err), bootGeneration, 0)
}

// savedHistoryStampFor picks the token for a saved read that answered another
// read's failure, given what that failure established about the owner.
//
// A local "thread not found" is not proof of absence: the local source's route
// lookup admits only daemons at this protocol whose status is not
// restartRequired, so an incompatible owner that the roster has confirmed is
// skipped and reads as a route miss. The roster therefore decides — it answered
// that nobody owns the thread, or it could not answer. ErrSourceNotFound is
// absence on its own, because a daemon the hub cannot route to by ref cannot be
// serving that thread. Everything else (a relay outage, a protocol refusal, a
// deadline) says the read failed, not that its owner is gone.
//
// The decision is deferred until the saved read actually fails. Only a failure
// is stamped, and asking the roster costs a snapshot and can walk persisted
// ancestry; a successful fallback needs neither. Deferring does not split the
// check across publications: rosterEstablishesAbsence takes its one snapshot at
// the moment the stamp is chosen, and the stamp runs at most once.
func savedHistoryStampFor(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams, readErr error) func(error) error {
	if errors.Is(readErr, appsource.ErrSourceNotFound) {
		// Absence on its own, so no roster question is needed even on failure.
		return daemonlessReadError
	}
	if !isDeadSessionError(readErr) && !daemonOwnershipMayHaveChanged(readErr) {
		return unknownOwnerReadError
	}
	return func(err error) error {
		if err == nil {
			// The fallback answered. Nothing failed, so nothing is stamped, and
			// in particular this pays for no roster snapshot or ancestry walk.
			return nil
		}
		if threadReadAbsence(ctx, cfg, params) {
			return daemonlessReadError(err)
		}
		return unknownOwnerReadError(err)
	}
}

// rosterEstablishesAbsence reports whether one roster publication established
// that no daemon owns the thread: the scan completed, the publication holds no
// unverified claim, and no live entry — root, workspace route, or delegate
// parent — owns it.
//
// Reading the three facts from one snapshot is the point. Separate calls read
// separate publications, and a refresh landing between them can show no claims
// in the older one and no live owner in the newer one, which reads as absence
// although neither publication established it. Delegate ancestry is part of the
// same question: a daemon skipped by the local route lookup because it is
// incompatible still owns its children, and only persisted ancestry can say so.
func rosterEstablishesAbsence(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) bool {
	return establishesAbsence(ctx, cfg, params, func(ctx context.Context, cfg hubcore.WebConfig, view rosterView, ref, threadID string) (hubcore.LiveEntry, bool, error) {
		return lookupDaemonOwnerIn(ctx, cfg, view, ref, threadID, false)
	})
}

// daemonOwnerLookup answers which live daemon owns a thread from one roster
// publication.
type daemonOwnerLookup func(ctx context.Context, cfg hubcore.WebConfig, view rosterView, ref, threadID string) (hubcore.LiveEntry, bool, error)

func establishesAbsence(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams, ownerOf daemonOwnerLookup) bool {
	if cfg.Roster == nil {
		return false
	}
	// The identity used to look the session up and the identity used to ask who
	// owns it must be the same string. localPastThreadID is what the saved
	// lookup resolves through, so it trims a padded ThreadID and parses a ref;
	// asking the roster about the raw value instead would match no owner for a
	// session the lookup had just found, and "unknown" would silently become
	// "absent". A non-local or unparseable target is not absence: nothing here
	// established who serves it.
	threadID, ok := localPastThreadID(params)
	if !ok || threadID == "" {
		return false
	}
	snapshot := rosterOwnershipSnapshot(cfg.Roster)
	if snapshot.OwnershipError != nil || len(snapshot.Unconfirmed) != 0 {
		return false
	}
	// A conversation that was cleared has two identities a daemon can serve it
	// under: the one its ref names and the session that answers for it now.
	if !snapshotOwnsNo(ctx, cfg, snapshot, threadID, ownerOf) {
		return false
	}
	current := savedSessionID(cfg, params.Ref, threadID)
	return current == threadID || snapshotOwnsNo(ctx, cfg, snapshot, current, ownerOf)
}

// snapshotOwnsNo reports whether a complete roster publication establishes that
// no daemon owns the session threadID names.
func snapshotOwnsNo(ctx context.Context, cfg hubcore.WebConfig, snapshot hubcore.OwnershipSnapshot, threadID string, ownerOf daemonOwnerLookup) bool {
	// Every confirmed process, not the per-session listing: two daemons can
	// overlap on one session, and the entry the listing drops may be the one
	// whose workspace ref or reported children name this thread. Absence is a
	// claim about all of them.
	for _, entry := range snapshot.Confirmed {
		if entry.Crashed {
			continue
		}
		if entry.SessionID == threadID || entry.ThreadID == threadID || localSpawnWorkspaceRef(entry.Entry) == localAppRef(threadID) {
			return false
		}
		// A daemon reports its in-process children, which have no route of
		// their own and so never appear as a root match above.
		if slices.Contains(entry.RunningSubagentIDs, threadID) {
			return false
		}
	}
	// Persisted ancestry covers the delegate whose parent the publication
	// cannot name. It is asked from the snapshot just taken, not from the
	// roster: the walk is part of this decision, so it must not answer from a
	// later publication that could have retracted an owner this one showed. A
	// populated owner means some live daemon serves this thread through its
	// ancestry and its second result only says whether that owner is
	// incompatible, so both cases leave ownership established, not absent. An
	// unverifiable chain or incomplete scan comes back as an error.
	if owner, _, err := ownerOf(ctx, cfg, rosterViewOf(snapshot.RosterSnapshot), localAppRef(threadID), threadID); err != nil || owner.SessionID != "" {
		return false
	}
	return true
}

func pastThreadReadResponse(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, bool, error) {
	return pastThreadItemReadResponse(ctx, cfg, params)
}

func pastThreadTurnsList(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, bool, error) {
	return pastThreadTurnsListOwned(ctx, cfg, params, nil)
}

func pastThreadTurnsListOwned(
	ctx context.Context,
	cfg hubcore.WebConfig,
	params appwire.ThreadTurnsListParams,
	configureWindow func(*transcriptWindowPackOptions),
) (appwire.ThreadTurnsListResponse, bool, error) {
	readParams := appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID, IncludeTurns: true}
	itemLimit, err := normalizeTranscriptWindowItemLimit(params.TurnWindow, params.ItemLimit, params.ItemsView)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, true, err
	}
	entry, ok := threadReadEntry(ctx, cfg, readParams)
	if !ok {
		return appwire.ThreadTurnsListResponse{}, false, nil
	}
	if params.TurnWindow != nil {
		loaded, _, err := resolveTranscriptWindowContinuation(ctx, params, itemLimit, func(ctx context.Context, selector *appwire.ThreadTurnWindow) (transcriptWindowLoadedRange, error) {
			page, loadErr := pastEntryTurnWindowItems(ctx, entry, *selector, false, 0, params.Ref)
			if loadErr != nil {
				return transcriptWindowLoadedRange{}, loadErr
			}
			result := page.candidateResult()
			result.History = page.history()
			return transcriptWindowLoadedRange{Result: result, Thread: transcriptWindowThreadFromResult(result)}, nil
		})
		if err != nil {
			return appwire.ThreadTurnsListResponse{}, true, err
		}
		candidates := loaded.Result
		row := entry.Row()
		base := appwire.Thread{ID: row.ID, SessionID: row.ID, CWD: row.WorkingDir}
		options := transcriptWindowOptionsFor(
			candidates, params.ThreadWindowParams, itemLimit,
			transcriptWindowAppliedBySavedIndex, appitempaging.FetchCursorOriginSavedIndex,
		)
		options.JournalTarget = entry.Row().ID
		options.CanonicalizeCandidates = func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
			return canonicalizeTranscriptItemCandidatesWith(base, candidates, func(thread appwire.Thread) appwire.Thread {
				return stampItemPageTurns(cfg, entry, thread)
			})
		}
		if configureWindow != nil {
			configureWindow(&options)
		}
		configureTranscriptWindowResponseFit(&options, params)
		packed, err := packThreadTurnsWindowItemCandidates(candidates, func(response appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error) {
			stampPastTurnCosts(pastEntryCost(cfg, entry), response.Data)
			return response, nil
		}, options)
		if err != nil {
			return appwire.ThreadTurnsListResponse{}, true, err
		}
		return candidates.History.StampPage(packed), true, nil
	}
	page, err := pastEntryPageItems(ctx, entry, params, itemLimit)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, true, err
	}
	row := entry.Row()
	base := appwire.Thread{ID: row.ID, SessionID: row.ID, CWD: row.WorkingDir}
	packed, packErr := packThreadTurnsItemCandidatesWithOptions(page.candidateResult(), func(response appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error) {
		return response, nil
	}, packItemCandidatesOptions{
		requestedLimit: itemLimit,
		itemsView:      params.ItemsView,
		canonicalizeCandidates: func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
			return canonicalizeTranscriptItemCandidatesWith(base, candidates, func(thread appwire.Thread) appwire.Thread {
				return stampItemPageTurns(cfg, entry, thread)
			})
		},
	})
	if packErr != nil {
		return appwire.ThreadTurnsListResponse{}, true, packErr
	}
	return page.history().StampPage(packed), true, nil
}

func pastThreadItemReadResponse(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, bool, error) {
	return pastThreadItemReadResponseOwned(ctx, cfg, params, nil)
}

func pastThreadItemReadResponseOwned(
	ctx context.Context,
	cfg hubcore.WebConfig,
	params appwire.ThreadReadParams,
	configureWindow func(*transcriptWindowPackOptions),
) (appwire.ThreadReadResponse, bool, error) {
	appserver.MarkSlowRead(ctx, "fallback", appwire.Ref{})
	defer appserver.MarkSlowRead(ctx, "hub", appwire.Ref{})
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		entry, ok = derivedEntryForRead(ctx, cfg, params)
	}
	if !ok {
		return appwire.ThreadReadResponse{}, false, nil
	}
	return pastEntryItemReadResponseOwned(ctx, cfg, params, entry, configureWindow)
}

func pastEntryItemReadResponseOwned(
	ctx context.Context,
	cfg hubcore.WebConfig,
	params appwire.ThreadReadParams,
	entry hubcore.PastEntry,
	configureWindow func(*transcriptWindowPackOptions),
) (appwire.ThreadReadResponse, bool, error) {
	appserver.MarkSlowRead(ctx, "saved", appwire.Ref{})
	if err := params.ValidateAnswerContinuation(); err != nil {
		return appwire.ThreadReadResponse{}, true, err
	}
	wantDiagnostics := params.Selection().Diagnostics()
	fullDiagnostics := wantDiagnostics && params.ItemsView != appwire.ItemsViewOutline
	// One read, one revision: the projection, skill catalog, page totals, and
	// derived stamps all consume the meta decoded here. The metadata file is a
	// detail read, though: the roster offers this session from its resident row
	// when the file cannot be read, so the read degrades to that same row
	// projection — the transcript and its targets stay readable from the index,
	// and only the fields and totals the metadata carried are omitted.
	meta, metaErr := entry.MetaFor()
	degraded := metaErr != nil
	// A derived entry does not know where a delegate's own history begins after
	// context copied from its parent, so it cannot tell whose usage and failures
	// a total would count.
	includeTotals := !degraded && !entry.Derived()
	divergenceTurn := 0
	if !degraded {
		divergenceTurn = meta.DivergenceTurn
	}
	var thread appwire.Thread
	if degraded {
		degradedThread, err := pastEntryThreadForDegradedRead(ctx, cfg, entry)
		if err != nil {
			return appwire.ThreadReadResponse{}, true, err
		}
		thread = degradedThread
	} else {
		projected, err := projectPastEntryThread(ctx, cfg, entry, meta, pastEntryThreadProjection{
			turns:          false,
			tasks:          true,
			diagnostics:    fullDiagnostics,
			projects:       true,
			harnessFailure: !isMetadataRead(ctx),
		})
		if err != nil {
			return appwire.ThreadReadResponse{}, true, err
		}
		thread = projected
		if wantDiagnostics {
			thread = attachPastThreadSkills(meta, thread, fullDiagnostics)
		}
	}
	if !isMetadataRead(ctx) {
		thread = stampUnfinishedInput(ctx, cfg, entry, thread)
	}
	if query := params.AnswerContinuation; query != nil {
		verdict := appwire.AnswerContinuationVerdict{AncestorTurnID: query.AncestorTurnID, CandidateTurnID: query.CandidateTurnID}
		var snapshot appwire.SnapshotIdentity
		var servingFacts *appwire.HistoryServingFacts
		var frontier string
		err := withPastServingView(ctx, entry, func(index pastTranscriptView, asOf string) error {
			var err error
			verdict.Matches, snapshot, err = index.AnswerContinuation(ctx, query.AncestorTurnID, query.CandidateTurnID, params.HeldSnapshot)
			if err == nil && asOf != "" {
				var window transcriptindex.Window
				window, err = index.Latest(1)
				frontier = window.LatestExecutionTurnID
				servingFacts = savedServingFacts(asOf)
			}
			return err
		})
		if err != nil {
			return appwire.ThreadReadResponse{}, true, err
		}
		return appwire.ThreadReadResponse{Thread: thread, RequestGeneration: params.RequestGeneration, BootGeneration: appwire.DaemonlessBootGeneration, Snapshot: &snapshot, Authoritative: true, AnswerContinuation: &verdict, ServingFacts: servingFacts, LatestExecutionTurnID: frontier}, true, nil
	}
	if !params.IncludeTurns {
		if appwire.HistoryServingFactsRequested(ctx) {
			page, err := pastEntryLatestItems(ctx, entry, "", 1, nil, false, 0, params.Ref)
			if err != nil {
				return appwire.ThreadReadResponse{}, true, err
			}
			thread.Evener.LatestExecutionTurnID = page.LatestExecutionTurnID
			if includeTotals {
				thread = stampDerivedTotals(cfg, entry, meta, thread)
			}
			return appwire.ThreadReadResponse{Thread: thread, RequestGeneration: params.RequestGeneration, BootGeneration: appwire.DaemonlessBootGeneration, ServingFacts: savedServingFacts(page.AsOf)}, true, nil
		}
		if includeTotals {
			thread = stampDerivedTotals(cfg, entry, meta, thread)
		}
		return appwire.ThreadReadResponse{
			Thread:            thread,
			RequestGeneration: params.RequestGeneration,
			BootGeneration:    appwire.DaemonlessBootGeneration,
		}, true, nil
	}
	// The hub's saved index serves bounded turn reads without a daemon. A
	// delegated ACP child's transcript belongs to its owning root, so its saved
	// row keeps the fixed saved-ACP set instead of claiming a hub window.
	if !meta.IsSubagent || thread.Evener.Harness == "" {
		thread.Evener.Capabilities.WindowRead = true
	}
	itemLimit, err := normalizeTranscriptWindowItemLimit(params.TurnWindow, params.ItemLimit, params.ItemsView)
	if err != nil {
		return appwire.ThreadReadResponse{}, true, err
	}
	if params.ItemsView == appwire.ItemsViewOutline {
		return pastEntryOutlineReadResponse(ctx, cfg, params, entry, meta, thread, itemLimit, includeTotals)
	}
	var page pastItemPage
	if params.TurnWindow != nil {
		page, err = pastEntryTurnWindowItems(ctx, entry, *params.TurnWindow, includeTotals, divergenceTurn, params.Ref)
	} else {
		page, err = pastEntryLatestItems(ctx, entry, params.ItemsView, itemLimit, params.HeldSnapshot, includeTotals, divergenceTurn, params.Ref)
	}
	if err != nil {
		return appwire.ThreadReadResponse{}, true, err
	}
	pack := func(candidates transcriptItemCandidateResult, enrich func(appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error)) (appwire.ThreadReadResponse, error) {
		if params.TurnWindow != nil {
			options := transcriptWindowOptionsFor(
				candidates, params.ThreadWindowParams, itemLimit,
				transcriptWindowAppliedBySavedIndex, appitempaging.FetchCursorOriginSavedIndex,
			)
			options.JournalTarget = entry.Row().ID
			options.CanonicalizeCandidates = func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
				return canonicalizeTranscriptItemCandidatesWith(thread, candidates, func(candidateThread appwire.Thread) appwire.Thread {
					return stampItemPageTurns(cfg, entry, candidateThread)
				})
			}
			if configureWindow != nil {
				configureWindow(&options)
			}
			configureTranscriptWindowResponseFit(&options, transcriptTurnsListParamsFromRead(params))
			return packThreadReadWindowItemCandidates(candidates, func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
				thread.Turns = response.Thread.Turns
				stampPastTurnCosts(pastEntryCost(cfg, entry), thread.Turns)
				if includeTotals {
					thread = stampDerivedTotalsWith(cfg, entry, meta, thread, page.Derived)
				}
				response.Thread = thread
				response.LatestExecutionTurnID = page.LatestExecutionTurnID
				return response, nil
			}, options)
		}
		return packThreadReadItemCandidatesWithOptions(candidates, enrich, packItemCandidatesOptions{
			requestedLimit: itemLimit,
			itemsView:      params.ItemsView,
			canonicalizeCandidates: func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
				return canonicalizeTranscriptItemCandidatesWith(thread, candidates, func(candidateThread appwire.Thread) appwire.Thread {
					return stampItemPageTurns(cfg, entry, candidateThread)
				})
			},
		})
	}
	packed, packErr := pack(page.candidateResult(), func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		thread.Turns = response.Thread.Turns
		if includeTotals {
			thread = stampDerivedTotalsWith(cfg, entry, meta, thread, page.Derived)
		}
		response.Thread = thread
		response.LatestExecutionTurnID = page.LatestExecutionTurnID
		return response, nil
	})
	if packErr != nil {
		return appwire.ThreadReadResponse{}, true, packErr
	}
	packed.RequestGeneration = params.RequestGeneration
	packed.BootGeneration = appwire.DaemonlessBootGeneration
	packed.Snapshot = &page.Snapshot
	packed.Authoritative = true
	packed.Changes = pastHistoryChanges(cfg, entry, page.Changes, packed.Thread.Turns)
	packed.ServingFacts = savedServingFacts(page.AsOf)
	return packed, true, nil
}

// pastEntryOutlineReadResponse answers an outline read from the saved index.
// A resumable held snapshot returns only its delta, with no turns; everything
// else returns a newest outline window marked as replacing the held history.
func pastEntryOutlineReadResponse(
	ctx context.Context,
	cfg hubcore.WebConfig,
	params appwire.ThreadReadParams,
	entry hubcore.PastEntry,
	meta schema.SessionMeta,
	thread appwire.Thread,
	itemLimit int,
	includeTotals bool,
) (appwire.ThreadReadResponse, bool, error) {
	divergenceTurn := 0
	if includeTotals {
		divergenceTurn = meta.DivergenceTurn
	}
	page, err := pastEntryOutlineItems(ctx, entry, itemLimit, params.HeldSnapshot, includeTotals, divergenceTurn, params.Ref)
	if err != nil {
		return appwire.ThreadReadResponse{}, true, err
	}
	thread.Turns = nil
	if includeTotals {
		thread = stampDerivedTotalsWith(cfg, entry, meta, thread, page.Derived)
	}
	if page.DeltaOnly {
		response := stampSavedOutlineRead(appwire.ThreadReadResponse{Thread: thread}, page, params)
		response.Changes = pastHistoryChanges(cfg, entry, page.Changes, nil)
		return response, true, nil
	}
	packed, packErr := packThreadReadItemCandidatesWithOptions(page.candidateResult(), func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) {
		thread.Turns = response.Thread.Turns
		if includeTotals {
			thread = stampDerivedTotalsWith(cfg, entry, meta, thread, page.Derived)
		}
		response.Thread = thread
		response.LatestExecutionTurnID = page.LatestExecutionTurnID
		return response, nil
	}, packItemCandidatesOptions{
		requestedLimit: itemLimit,
		itemsView:      appwire.ItemsViewOutline,
		canonicalizeCandidates: func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
			return canonicalizeTranscriptItemCandidatesWith(thread, candidates, func(candidateThread appwire.Thread) appwire.Thread {
				return stampItemPageTurns(cfg, entry, candidateThread)
			})
		},
	})
	if packErr != nil {
		return appwire.ThreadReadResponse{}, true, packErr
	}
	return stampSavedOutlineRead(packed, page, params), true, nil
}

// stampSavedOutlineRead applies a saved outline page's serving identity to a
// delta reply or a packed page.
func stampSavedOutlineRead(response appwire.ThreadReadResponse, page pastItemPage, params appwire.ThreadReadParams) appwire.ThreadReadResponse {
	response.RequestGeneration = params.RequestGeneration
	response.BootGeneration = appwire.DaemonlessBootGeneration
	response.Snapshot = &page.Snapshot
	response.Authoritative = true
	response.LatestExecutionTurnID = page.LatestExecutionTurnID
	response.ServingFacts = savedServingFacts(page.AsOf)
	response.DeltaOnly = page.DeltaOnly
	response.ReplacedHeldHistory = page.ReplacedHeldHistory
	return response
}

// fetchHistoryItems hydrates full items at positions the client's outline page
// named. A live or remote source owns the answer when it is serving the thread;
// otherwise the saved index answers under its own incarnation and serving
// facts. The method never subscribes.
func (o *sessionOperations) fetchHistoryItems(ctx context.Context, params appwire.ThreadHistoryItemsFetchParams) (appwire.ThreadHistoryItemsFetchResponse, error) {
	ctx = appwire.WithHistoryServingFacts(ctx)
	if err := appwire.ValidateThreadHistoryItemsFetchParams(params); err != nil {
		return appwire.ThreadHistoryItemsFetchResponse{}, err
	}
	markHistoryTarget(ctx, params.Ref, params.ThreadID)
	if err := deletionFenceError(o.cfg, params.Ref, params.ThreadID, ""); err != nil {
		return appwire.ThreadHistoryItemsFetchResponse{}, err
	}
	source, srcErr := sourceForThreadWithDeletionFence(ctx, o.cfg, o.sources, params.Ref, params.ThreadID)
	if srcErr != nil {
		if isTargetDeletedError(srcErr) {
			return appwire.ThreadHistoryItemsFetchResponse{}, srcErr
		}
		saved, found, savedErr := fetchSavedHistoryItems(ctx, o.cfg, params)
		if savedErr != nil {
			return appwire.ThreadHistoryItemsFetchResponse{}, savedErr
		}
		if found {
			return saved, nil
		}
		return appwire.ThreadHistoryItemsFetchResponse{}, srcErr
	}
	fetcher, ok := source.(appsource.HistoryItemsFetcher)
	if !ok {
		return appwire.ThreadHistoryItemsFetchResponse{}, appwire.OutlineUnsupported()
	}
	response, err := fetcher.FetchHistoryItems(ctx, params)
	if err != nil {
		// A dead local route with the roster establishing absence is an
		// archived session: its saved index answers the same positions under
		// its own incarnation.
		if isDeadSessionError(err) && threadReadAbsence(ctx, o.cfg, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID}) {
			saved, found, savedErr := fetchSavedHistoryItems(ctx, o.cfg, params)
			if savedErr != nil {
				return appwire.ThreadHistoryItemsFetchResponse{}, savedErr
			}
			if found {
				return saved, nil
			}
		}
		return response, err
	}
	return enrichFetchedHistoryItems(ctx, source, params, response), nil
}

// enrichFetchedHistoryItems runs the source's image passes over the fetched
// bodies. The local passes need the session id and CWD, so they use one
// metadata read; a remote source only has its hub-relative routes stripped.
func enrichFetchedHistoryItems(
	ctx context.Context,
	source appsource.Source,
	params appwire.ThreadHistoryItemsFetchParams,
	response appwire.ThreadHistoryItemsFetchResponse,
) appwire.ThreadHistoryItemsFetchResponse {
	if len(response.Items) == 0 {
		return response
	}
	carrier := appwire.Thread{Turns: []appwire.Turn{{Items: response.Items}}}
	if threadImagesLocal(source) {
		meta, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID, IncludeTurns: false})
		if err != nil {
			return response
		}
		carrier.ID = meta.Thread.ID
		carrier.SessionID = meta.Thread.SessionID
		carrier.CWD = meta.Thread.CWD
	}
	carrier = enrichSourcedThreadImages(source, carrier)
	response.Items = carrier.Turns[0].Items
	if response.ServedFrom == "" && source.ID() == appwire.LocalSourceID {
		response.HistoryServingFacts = appwire.HistoryServingFacts{ServedFrom: "live-daemon", AsOf: time.Now().UTC().Format(time.RFC3339Nano)}
	}
	return response
}

// fetchSavedHistoryItems answers items/fetch from the saved index. Positions
// from another incarnation are stale, never a partial answer.
func fetchSavedHistoryItems(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadHistoryItemsFetchParams) (appwire.ThreadHistoryItemsFetchResponse, bool, error) {
	entry, ok := threadReadEntry(ctx, cfg, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID})
	if !ok {
		return appwire.ThreadHistoryItemsFetchResponse{}, false, nil
	}
	var response appwire.ThreadHistoryItemsFetchResponse
	err := withPastServingView(ctx, entry, func(index pastTranscriptView, asOf string) error {
		incarnation, err := index.Incarnation()
		if err != nil {
			return err
		}
		if incarnation != params.Incarnation {
			return appwire.TranscriptItemCursorStale()
		}
		latest, err := index.Latest(1)
		if err != nil {
			return err
		}
		candidates, missing, err := index.CandidatesAt(params.Positions)
		if err != nil {
			return err
		}
		items, remaining, err := appitempaging.BoundHistoryItems(candidates)
		if err != nil {
			return err
		}
		row := entry.Row()
		carrier := appwire.Thread{
			ID: row.ID, SessionID: row.ID, CWD: row.WorkingDir,
			Turns: []appwire.Turn{{Items: items}},
		}
		carrier = stampItemPageTurns(cfg, entry, carrier)
		response = appwire.ThreadHistoryItemsFetchResponse{
			Items:              carrier.Turns[0].Items,
			RemainingPositions: remaining,
			MissingPositions:   missing,
			Snapshot:           &appwire.SnapshotIdentity{Incarnation: latest.Incarnation, Length: latest.Length},
			BootGeneration:     appwire.DaemonlessBootGeneration,
		}
		if facts := savedServingFacts(asOf); facts != nil {
			response.HistoryServingFacts = *facts
		}
		return nil
	})
	return response, true, err
}

// pastTranscriptIndexes holds the hub's open transcript indexes, one per
// daemonless session read recently. They share each transcript's sidecar with
// the daemon that wrote it (transcriptindex.DirFor). The handles refuse
// rebuilds: a cache miss opens without catching up, and the read path maps
// the refusal onto one owned background repair (answerPastTranscriptIndexError),
// so no daemonless read ever runs a full rebuild inline or parks behind one.
var pastTranscriptIndexes = transcriptindex.NewCacheWithOpen(transcriptindex.DefaultCacheCapacity, transcriptindex.OpenRefusing)

// pastItemPage is one window of a daemonless session's history, read from its
// transcript index.
type pastItemPage struct {
	Candidates            []appitempaging.TranscriptItemCandidate
	TurnIDs               []string
	LatestExecutionTurnID string
	AsOf                  string
	Identity              appitempaging.CursorIdentity
	Exhausted             bool
	Snapshot              appwire.SnapshotIdentity
	// DeltaOnly marks an outline page that answers a held snapshot with the
	// changes since it instead of a full window; ReplacedHeldHistory marks an
	// outline window that replaces a held snapshot the index cannot resume.
	DeltaOnly           bool
	ReplacedHeldHistory bool
	// Changes is what changed since the client's held snapshot, when the
	// index could answer for it; nil sends the window as a full replacement.
	Changes *transcriptindex.Changes
	// Derived is the session's token total and failed-tool-call count read
	// from the index's records in the same pass, so a cold read need not
	// rescan the transcript. Nil when the index could not answer (see
	// transcriptindex.ErrDerivedTotalsUnavailable): the caller then falls back
	// to the transcript scan.
	Derived *pastDerivedTotals
}

// pastDerivedTotals is one index-derived answer for a session's own span.
type pastDerivedTotals struct {
	usage    *appwire.EvenerUsage
	failures int
}

func (p pastItemPage) candidateResult() transcriptItemCandidateResult {
	return transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: p.Candidates},
		TurnIDs:    p.TurnIDs,
		Identity:   p.Identity,
		Exhausted:  p.Exhausted,
	}
}

// history is what a daemonless page was read under: the daemonless
// generation, epoch 0, and the index snapshot, authoritative for its range.
func (p pastItemPage) history() appsource.HistoryIdentity {
	return appsource.HistoryIdentity{BootGeneration: appwire.DaemonlessBootGeneration, Snapshot: &p.Snapshot, Authoritative: true, ServingFacts: savedServingFacts(p.AsOf), LatestExecutionTurnID: p.LatestExecutionTurnID}
}

func pastItemPageFromWindow(entry hubcore.PastEntry, window transcriptindex.Window, requestRef string) pastItemPage {
	return pastItemPage{
		Candidates:            window.Candidates,
		LatestExecutionTurnID: window.LatestExecutionTurnID,
		Identity:              pastCursorIdentity(entry, window.Incarnation, requestRef),
		Exhausted:             !window.HasOlder,
		Snapshot:              appwire.SnapshotIdentity{Incarnation: window.Incarnation, Length: window.Length},
	}
}

// pastCursorIdentity names a daemonless page's cursors by the index
// incarnation they were read from, so a cursor minted before a rebuild is
// stale, and by the ref the request named, so minting and validation bind one
// ref even when the request also names a replacement threadId. A read with no
// usable ref of its own — a bare threadId, or a ref this hub cannot parse —
// binds the resolved journal instead.
func pastCursorIdentity(entry hubcore.PastEntry, incarnation, requestRef string) appitempaging.CursorIdentity {
	threadRef := appwire.LocalRef(entry.Row().ID).String()
	if ref, err := appwire.ParseRef(requestRef); err == nil && ref.SourceID == appwire.LocalSourceID {
		threadRef = requestRef
	}
	return appitempaging.CursorIdentity{
		ThreadRef:         threadRef,
		Incarnation:       incarnation,
		ProjectionVersion: appitempaging.TranscriptItemProjectionVersion,
	}
}

// withPastTranscriptIndex runs fn on the session's transcript index caught up
// to the end of the file. With no daemon writing the session, the file is the
// whole history: the index covers every complete line and drops an
// incomplete last one. The cached handle refuses full rebuilds and never
// blocks on the sidecar's lock; a refusal or lock contention is mapped onto
// the hub's read contract (answerPastTranscriptIndexError) instead of being
// waited on.
func withPastTranscriptIndex(ctx context.Context, entry hubcore.PastEntry, fn func(*transcriptindex.Index) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	index, err := pastTranscriptIndexes.Acquire(pastTranscriptPath(entry))
	if err != nil {
		return err
	}
	defer pastTranscriptIndexes.Release(index)
	err = index.CatchUp()
	if err == nil {
		err = fn(index)
	}
	return answerPastTranscriptIndexError(entry, err)
}

// answerPastTranscriptIndexError maps a refusing handle's answers onto the
// hub's read contract. A sidecar that needs a rebuild gets one owned
// background repair — registered or joined, never waited on — and the read
// answers the typed retryable rebuilding error while it runs; a transcript
// whose header cannot be this format can never be indexed and answers
// history-failed directly with no repair, while a header check that fails
// transiently answers its ordinary error; a path whose repair budget is
// exhausted re-arms exactly one repair and answers history-failed itself,
// naming the refusal's ordinal. Lock contention answers the rebuilding code
// when the registry's own repair holds the lock, and the typed locked answer
// otherwise — retryable, nothing registered — so a client with no
// ordinary-error retry (the TUI's paced entry) converges it too. Everything
// a rebuild cannot fix stays an ordinary error.
func answerPastTranscriptIndexError(entry hubcore.PastEntry, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, transcriptindex.ErrRebuildRequired):
		var refusal *transcriptindex.RebuildRequiredError
		errors.As(err, &refusal)
		last := uint64(0)
		refused := ""
		if refusal != nil {
			last = refusal.LastEntry
			refused = refusal.Build
		}
		path := pastTranscriptPath(entry)
		// The header gate first: a transcript whose header cannot be this
		// format can never be indexed — no false repair, no false status.
		// The check runs only on this refusal path; the healthy path never
		// pays it.
		if err := hubcore.CheckTranscriptHeader(path); err != nil {
			if errors.Is(err, transcript.ErrUnsupportedFormat) {
				return appwire.TranscriptHistoryFailed(0)
			}
			// The check could not diagnose the transcript — a transient
			// read failure such as unreadable permissions, not a verdict.
			// Answer the ordinary error so the client's retry converges; the
			// gate re-runs on the next read, and no repair is armed off a
			// read that could not see the transcript.
			return err
		}
		armed, exhausted := transcriptIndexRepairs.answerRead(path, refused)
		if armed && !exhausted {
			return appwire.TranscriptIndexRebuilding()
		}
		// The budget's answer — this read re-armed exactly one repair — or
		// nothing armed because the hub's background is done: either way
		// this read answers history-failed, naming the refusal's ordinal.
		return appwire.TranscriptHistoryFailed(last)
	case errors.Is(err, transcriptindex.ErrLockBusy):
		if transcriptIndexRepairs.inFlight(pastTranscriptPath(entry)) {
			return appwire.TranscriptIndexRebuilding()
		}
		// A writer mid-extension or a foreign rebuild: ordinary contention,
		// nothing registered. The typed answer says so — retryable, no
		// repair behind it — so a client with no ordinary-error retry (the
		// TUI's paced entry) converges it too.
		return appwire.TranscriptIndexLocked()
	}
	return err
}

// pastEntryLatestItems reads the latest window and, when the client holds a
// snapshot of the same incarnation, what changed since it. Only a caller that
// returns the session totals (thread/read) asks for them with includeTotals; a
// history page discards them and must not pay to derive them.
func pastEntryLatestItems(ctx context.Context, entry hubcore.PastEntry, itemsView string, limit int, held *appwire.SnapshotIdentity, includeTotals bool, divergenceTurn int, requestRef string) (pastItemPage, error) {
	var page pastItemPage
	err := withPastServingView(ctx, entry, func(index pastTranscriptView, asOf string) error {
		var window transcriptindex.Window
		var changes *transcriptindex.Changes
		if held == nil {
			var err error
			if window, err = index.LatestForView(limit, itemsView); err != nil {
				return err
			}
		} else {
			var err error
			window, changes, err = index.LatestSinceForView(limit, *held, itemsView)
			if errors.Is(err, transcriptindex.ErrUpdateLogTruncated) {
				return appwire.TranscriptItemCursorStale()
			}
			if err != nil {
				return err
			}
		}
		page = pastItemPageFromWindow(entry, window, requestRef)
		page.AsOf = asOf
		if includeTotals {
			page.Derived = pastIndexDerivedTotals(index, divergenceTurn)
		}
		page.Changes = changes
		return nil
	})
	return page, err
}

func pastEntryTurnWindowItems(ctx context.Context, entry hubcore.PastEntry, selector appwire.ThreadTurnWindow, includeTotals bool, divergenceTurn int, requestRef string) (pastItemPage, error) {
	var page pastItemPage
	err := withPastServingView(ctx, entry, func(index pastTranscriptView, asOf string) error {
		resolved, err := index.ResolveTurnWindow(selector)
		if err != nil {
			if missing, ok := errors.AsType[*transcriptindex.TurnNotFoundError](err); ok {
				return appwire.TranscriptTurnNotFound(missing.TurnID, missing.Frontier.OldestTurnID, missing.Frontier.NewestTurnID, missing.Frontier.TurnCount)
			}
			return err
		}
		page = pastItemPage{
			Candidates:            resolved.Candidates,
			TurnIDs:               resolved.TurnIDs,
			LatestExecutionTurnID: resolved.LatestExecutionTurnID,
			Identity:              pastCursorIdentity(entry, resolved.Incarnation, requestRef),
			Exhausted:             true,
			Snapshot:              appwire.SnapshotIdentity{Incarnation: resolved.Incarnation, Length: resolved.Length},
		}
		page.AsOf = asOf
		if includeTotals {
			page.Derived = pastIndexDerivedTotals(index, divergenceTurn)
		}
		return nil
	})
	return page, err
}

// pastEntryOutlineItems reads one outline page, or the delta since held when
// the index can still answer it. A held snapshot that cannot be resumed by the
// same incarnation yields a replacing window in the same round trip.
func pastEntryOutlineItems(ctx context.Context, entry hubcore.PastEntry, limit int, held *appwire.SnapshotIdentity, includeTotals bool, divergenceTurn int, requestRef string) (pastItemPage, error) {
	var page pastItemPage
	err := withPastServingView(ctx, entry, func(index pastTranscriptView, asOf string) error {
		latest, err := index.Latest(1)
		if err != nil {
			return err
		}
		page = pastItemPage{LatestExecutionTurnID: latest.LatestExecutionTurnID}
		if held != nil && held.Incarnation == latest.Incarnation && held.Length <= latest.Length {
			changes, fits, err := index.OutlineSince(held.Length, limit, transcriptRPCResultSoftLimit)
			if err != nil && !errors.Is(err, transcriptindex.ErrUpdateLogTruncated) {
				return err
			}
			if err == nil && fits {
				page.Snapshot = appwire.SnapshotIdentity{Incarnation: changes.Incarnation, Length: changes.Length}
				page.Changes = &changes
				page.DeltaOnly = true
				page.AsOf = asOf
				if includeTotals {
					page.Derived = pastIndexDerivedTotals(index, divergenceTurn)
				}
				return nil
			}
		}
		window, err := index.Outline(limit, transcriptRPCResultSoftLimit)
		if err != nil {
			return err
		}
		page = pastItemPageFromWindow(entry, window, requestRef)
		page.ReplacedHeldHistory = held != nil
		page.AsOf = asOf
		if includeTotals {
			page.Derived = pastIndexDerivedTotals(index, divergenceTurn)
		}
		return nil
	})
	return page, err
}

// pastIndexDerivedTotals reads the session's own-span totals from the index, or
// nil when the index cannot answer them (a quarantined line), leaving the
// caller to fall back to the transcript scan. The divergence cut comes from
// the revision the calling read already decoded, so the totals answer the
// same revision the summary and skills served.
func pastIndexDerivedTotals(index pastTranscriptView, divergenceTurn int) *pastDerivedTotals {
	usage, failures, err := index.DerivedTotals(divergenceTurn)
	if err != nil {
		return nil
	}
	return &pastDerivedTotals{usage: usage, failures: failures}
}

// pastEntryPageItems reads the page before the request's cursor, or before
// its Before boundary with no cursor (appitempaging.Boundary), or the latest
// window when it names neither. A cursor from another incarnation is stale:
// the client re-reads the latest window. Outline pages read through the
// outline projection, which applies the transcript RPC soft budget.
func pastEntryPageItems(ctx context.Context, entry hubcore.PastEntry, params appwire.ThreadTurnsListParams, limit int) (pastItemPage, error) {
	if params.Cursor == "" && params.Before == nil {
		if params.ItemsView != appwire.ItemsViewOutline {
			return pastEntryLatestItems(ctx, entry, params.ItemsView, limit, nil, false, 0, params.Ref)
		}
		var page pastItemPage
		err := withPastServingView(ctx, entry, func(index pastTranscriptView, asOf string) error {
			window, err := index.Outline(limit, transcriptRPCResultSoftLimit)
			if err != nil {
				return err
			}
			page = pastItemPageFromWindow(entry, window, params.Ref)
			page.AsOf = asOf
			return nil
		})
		return page, err
	}
	var page pastItemPage
	err := withPastServingView(ctx, entry, func(index pastTranscriptView, asOf string) error {
		incarnation, err := index.Incarnation()
		if err != nil {
			return err
		}
		before, err := appitempaging.Boundary(params, pastCursorIdentity(entry, incarnation, params.Ref))
		if err != nil {
			return err
		}
		var window transcriptindex.Window
		if params.ItemsView == appwire.ItemsViewOutline {
			window, err = index.OutlineBefore(before, limit, transcriptRPCResultSoftLimit)
		} else {
			window, err = index.BeforeForView(before, limit, params.ItemsView)
		}
		if err != nil {
			return err
		}
		// Another handle may rebuild between the two reads.
		if window.Incarnation != incarnation {
			return appwire.TranscriptItemCursorStale()
		}
		page = pastItemPageFromWindow(entry, window, params.Ref)
		page.AsOf = asOf
		return nil
	})
	return page, err
}

// pastHistoryChanges is the part of changes the returned window does not
// already carry, stamped the way the window's own items and turns are.
func pastHistoryChanges(cfg hubcore.WebConfig, entry hubcore.PastEntry, changes *transcriptindex.Changes, window []appwire.Turn) *appwire.HistoryChanges {
	if changes == nil {
		return nil
	}
	inWindow := map[string]bool{}
	for _, turn := range window {
		inWindow[turn.ID] = true
		for _, item := range turn.Items {
			inWindow[item.TranscriptKey] = true
		}
	}
	var items []appwire.ThreadItem
	for _, candidate := range changes.Items {
		if !inWindow[candidate.Item.TranscriptKey] {
			// Changes ride the same bounded read as the window, so their call
			// lists take the same per-item bound: a reply recorded after the
			// latest window arrives here, not in it, and an 8 KiB+ list would
			// otherwise inflate the read the bound exists to keep small. The
			// rows are copied by the bound, so canonical evidence keeps the
			// full stamp.
			items = append(items, boundTranscriptItemStamp(candidate.Item, transcriptReadStampLimitBytes))
		}
	}
	var turns []appwire.Turn
	for _, turn := range changes.Turns {
		if !inWindow[turn.ID] {
			turns = append(turns, turn)
		}
	}
	stampPastTurnCosts(pastEntryCost(cfg, entry), turns)
	// The image passes work on a thread's turns; the changed items ride in
	// one carrier turn through them.
	row := entry.Row()
	carrier := appwire.Thread{
		ID: row.ID, SessionID: row.ID, CWD: row.WorkingDir,
		Turns: []appwire.Turn{{Items: items}},
	}
	stampSessionImageURLs(row.ID, carrier.Turns)
	carrier = reconcileAndEnrichPastThread(entry, carrier)
	return &appwire.HistoryChanges{Turns: turns, Items: carrier.Turns[0].Items}
}

func stampItemPageTurns(cfg hubcore.WebConfig, entry hubcore.PastEntry, thread appwire.Thread) appwire.Thread {
	stampSessionImageURLs(entry.Row().ID, thread.Turns)
	stampPastTurnCosts(pastEntryCost(cfg, entry), thread.Turns)
	return reconcileAndEnrichPastThread(entry, thread)
}

func pastEntryForRead(cfg hubcore.WebConfig, params appwire.ThreadReadParams) (hubcore.PastEntry, bool) {
	if cfg.Past == nil {
		return hubcore.PastEntry{}, false
	}
	threadID, ok := localPastThreadID(params)
	if !ok {
		return hubcore.PastEntry{}, false
	}
	return cfg.Past.FindForRead(savedSessionID(cfg, params.Ref, threadID))
}

// savedSessionID is the session whose saved record answers for a local ref. The
// conversation a ref opened moves to a new session at every Clear, and the ref's
// own thread ID keeps naming the session that was cleared: a thread ID that only
// repeats it asks for the conversation, one that differs names a session.
func savedSessionID(cfg hubcore.WebConfig, ref, threadID string) string {
	if ref != localAppRef(threadID) {
		return threadID
	}
	return cmp.Or(clearedInto(cfg, threadID), threadID)
}

// namedSessionParams addresses a saved lookup to the session params.ThreadID
// names, for a caller that asks about something that session itself recorded: a
// message it accepted, a run it executed. The local ref beside it would follow
// the conversation to a replacement whose journal knows neither.
func namedSessionParams(params appwire.ThreadReadParams) appwire.ThreadReadParams {
	if strings.TrimSpace(params.ThreadID) == "" {
		return params
	}
	if _, local := localPastThreadID(params); local {
		params.Ref = ""
	}
	return params
}

// localPastThreadID names the session whose persisted journal answers a saved
// read, and whether this hub's own index answers at all. An explicit ThreadID
// names that session, because a ref can outlive the session it was minted for:
// Clear keeps the client's workspace ref while the replacement session gets a
// new ID, so the ref's own thread ID is then the pre-Clear session. The ref
// still decides whether this hub's saved index answers at all — a remote ref
// leaves that to its owning hub, and an unparseable one leaves it to ordinary
// source routing — and it names the session when no ThreadID is given.
func localPastThreadID(params appwire.ThreadReadParams) (string, bool) {
	threadID := strings.TrimSpace(params.ThreadID)
	if params.Ref != "" {
		ref, err := appwire.ParseRef(params.Ref)
		if err != nil || ref.SourceID != appwire.LocalSourceID {
			return "", false
		}
		if threadID == "" {
			threadID = ref.ThreadID
		}
	}
	if threadID == "" {
		return "", false
	}
	return threadID, true
}

// liveDiagnosticsArePartial reports whether a live thread's diagnostics block
// comes from a descendant's event-shaped projection. Such a projection can
// carry the child's own tools, but not the hub-discovered skill catalog or the
// saved delegate journal the saved projection contributes.
func liveDiagnosticsArePartial(live appwire.Thread) bool {
	return live.Evener.Kind == "subagent" && live.Evener.ParentRef != ""
}

func liveThreadCanMergeLocalPast(live appwire.Thread) bool {
	if live.Evener.Ref != "" {
		ref, err := appwire.ParseRef(live.Evener.Ref)
		return err == nil && ref.SourceID == appwire.LocalSourceID
	}
	if live.Source != "" {
		return live.Source == "local"
	}
	return true
}

// slimOutlineDiagnostics trims a live source's diagnostics block for an outline
// thread/read so older attached daemons (such as across a hub upgrade) also
// return slim outline responses, including deltaOnly confirmations. Nil and
// non-nil empty Commands and Plugins slices stay distinct.
func slimOutlineDiagnostics(diag *appwire.EvenerDiagnostics) *appwire.EvenerDiagnostics {
	if diag == nil {
		return nil
	}
	out := &appwire.EvenerDiagnostics{
		Commands:  diag.Commands,
		Tools:     diag.Tools,
		Plugins:   diag.Plugins,
		Skills:    diag.Skills,
		TurnSlots: diag.TurnSlots,
	}
	for _, delegate := range diag.Delegates {
		if delegate.Terminal {
			continue
		}
		out.Delegates = append(out.Delegates, appwire.SlimDelegateForRoster(delegate))
	}
	return out
}

// mergePastThreadForRead merges a saved session's metadata (and, when
// includePastTurns asks for it, its full turns projection) into a live read's
// thread. The thread/read handler owns the includePastTurns decision because
// only it knows whether the windowed past item page will supply the turns
// instead — passing false there is what keeps a past session's click off the
// O(transcript) full-turn projection (see registerThreadHandlers).
func mergePastThreadForRead(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams, live appwire.Thread, includePastTurns bool) (appwire.Thread, error) {
	if !liveThreadCanMergeLocalPast(live) {
		return live, nil
	}
	if params.ThreadID == "" && params.Ref == "" {
		switch {
		case live.Evener.Ref != "":
			params.Ref = live.Evener.Ref
		case live.ID != "":
			params.Ref = appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: live.ID}.String()
		case live.SessionID != "":
			params.Ref = appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: live.SessionID}.String()
		}
	}
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		return live, nil
	}
	// A live window is authoritative. Read saved turns only as the compatibility
	// fallback for a live source that returned none; the metadata merged below
	// does not use pastThreadForRead's full-transcript usage or failure scans.
	fullDiagnostics := params.ItemsView != appwire.ItemsViewOutline
	needsSavedDiagnostics := params.Selection().Diagnostics() && (live.Evener.Diagnostics == nil || liveDiagnosticsArePartial(live))
	meta, err := entry.MetaFor()
	if err != nil {
		// The live window is the whole answer; saved metadata only enriches it.
		// An unreadable saved meta must not discard the response a healthy
		// daemon supplied (and roll back the subscription it established).
		if includePastTurns {
			return appwire.Thread{}, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return appwire.Thread{}, ctxErr
		}
		return live, nil
	}
	past, err := projectPastEntryThread(ctx, cfg, entry, meta, pastEntryThreadProjection{
		turns:       includePastTurns,
		tasks:       live.Evener.Tasks == nil,
		diagnostics: needsSavedDiagnostics && fullDiagnostics,
	})
	if err != nil {
		return appwire.Thread{}, err
	}
	if needsSavedDiagnostics {
		past = attachPastThreadSkills(meta, past, fullDiagnostics)
	}
	return fillLiveWindowFromPast(live, past, includePastTurns), nil
}

// mergeSavedPastThreadForRead fills a live read's missing fields from the saved
// item page the same request already projected, instead of re-reading the
// session's metadata: one read, one decode. The saved page's roots describe the
// same session, so the live thread inherits them where it names none.
func mergeSavedPastThreadForRead(live appwire.Thread, saved appwire.ThreadReadResponse, includePastTurns bool) appwire.Thread {
	if !liveThreadCanMergeLocalPast(live) {
		return live
	}
	return fillLiveWindowFromPast(live, saved.Thread, includePastTurns)
}

// fillLiveWindowFromPast fills a live window's missing fields from a saved
// projection of the same session.
func fillLiveWindowFromPast(live, past appwire.Thread, includePastTurns bool) appwire.Thread {
	partialLiveDiagnostics := live.Evener.Diagnostics != nil && liveDiagnosticsArePartial(live)
	if live.ID == "" {
		live.ID = past.ID
	}
	if live.SessionID == "" {
		live.SessionID = past.SessionID
	}
	if live.Preview == "" || live.Preview == live.ID || live.Preview == live.SessionID {
		live.Preview = past.Preview
	}
	if live.Name == "" {
		live.Name = past.Name
	}
	if live.ModelProvider == "" {
		live.ModelProvider = past.ModelProvider
	}
	if live.CreatedAt == 0 {
		live.CreatedAt = past.CreatedAt
	}
	if live.UpdatedAt == 0 {
		live.UpdatedAt = past.UpdatedAt
	}
	if live.Path == "" {
		live.Path = past.Path
	}
	if live.CWD == "" {
		live.CWD = past.CWD
	}
	// A daemon can move to another worktree before its next metadata save.
	if live.GitInfo == nil && live.CWD == past.CWD {
		live.GitInfo = past.GitInfo
	}
	if live.Source == "" {
		live.Source = past.Source
	}
	if live.Evener.Ref == "" {
		live.Evener.Ref = past.Evener.Ref
	}
	if live.Evener.ParentRef == "" {
		live.Evener.ParentRef = past.Evener.ParentRef
	}
	if live.Evener.Kind == "" {
		live.Evener.Kind = past.Evener.Kind
	}
	if live.Evener.Profile == "" {
		live.Evener.Profile = past.Evener.Profile
	}
	if live.Evener.Harness == "" {
		live.Evener.Harness = past.Evener.Harness
	}
	if live.Evener.ForkLabel == "" {
		live.Evener.ForkLabel = past.Evener.ForkLabel
	}
	if live.Evener.Tasks == nil {
		live.Evener.Tasks = past.Evener.Tasks
	}
	if live.Evener.Diagnostics == nil {
		live.Evener.Diagnostics = past.Evener.Diagnostics
	} else if partialLiveDiagnostics {
		live.Evener.Diagnostics = mergePartialLiveDiagnostics(live.Evener.Diagnostics, past.Evener.Diagnostics)
	}
	if live.Evener.ArtifactsDir == "" {
		live.Evener.ArtifactsDir = past.Evener.ArtifactsDir
	}
	if live.Evener.ScratchDir == "" {
		live.Evener.ScratchDir = past.Evener.ScratchDir
	}
	if includePastTurns && len(live.Turns) == 0 {
		live.Turns = past.Turns
	}
	return live
}

// mergePartialLiveDiagnostics fills a live descendant projection's diagnostics
// with the saved fields its event-shaped projection cannot carry. Live fields
// win; only fields the live block leaves unset are filled.
func mergePartialLiveDiagnostics(live, saved *appwire.EvenerDiagnostics) *appwire.EvenerDiagnostics {
	if live == nil {
		return saved
	}
	if saved == nil {
		return live
	}
	merged := *live
	if merged.Skills == nil {
		merged.Skills = saved.Skills
	}
	if merged.SkillDiagnostics == nil {
		merged.SkillDiagnostics = saved.SkillDiagnostics
	}
	if merged.Delegates == nil {
		merged.Delegates = saved.Delegates
	}
	if merged.DelegateDiagnostics == nil {
		merged.DelegateDiagnostics = saved.DelegateDiagnostics
	}
	return &merged
}

// discoverPastThreadSkillCatalog discovers the current user advertisement view
// without activating any skill bodies. It shares session startup's portable
// discovery and filtering policy. Plugin directories use the shared
// first-manifest-wins selection policy; a later duplicate is skipped even if
// the selected plugin fails component loading.
//
// This function is intentionally behind a package variable. Thread-list,
// transcript-list, and turn-page sweeps must remain metadata-only and cheap;
// their tests replace the seam to prove they never invoke cold discovery.
var discoverPastThreadSkillCatalog = discoverPastThreadSkills

// pastThreadSkillCatalog is the past-thread discovery view: the user
// advertisement plus the Stage 1 discovery diagnostics (collisions,
// unreadable sources, invalid metadata or controls) as the explicit
// source-detail view.
type pastThreadSkillCatalog struct {
	Skills      []appwire.EvenerSkillInfo
	Diagnostics []appwire.EvenerSkillDiagnostic
}

// pastThreadSkillAvailability projects the owning session's persisted
// memory-save verdict onto skill advertisement. New metas persist the exact
// verdict; an older meta still identifies a delegate or a --disable-memory
// session through its own fields, and a missing verdict stays advertised for a
// memory-capable root.
func pastThreadSkillAvailability(meta schema.SessionMeta) skill.SessionAvailability {
	return skill.SessionAvailability{
		DisplayHTMLAvailable: meta.DisplayHTMLAvailable,
		MemorySaveAvailable:  !meta.MemorySaveUnavailable && !meta.IsSubagent && !meta.Config.DisableMemory,
	}
}

func discoverPastThreadSkills(meta schema.SessionMeta) pastThreadSkillCatalog {
	home, _ := userdirs.HomeDir()
	sources, pluginDiagnostics := plugin.SkillSources(meta.Config.PluginDirs)
	var env execenv.ExecutionEnvironment
	if cwd := strings.TrimSpace(meta.EnvInfo.WorkingDir); cwd != "" {
		env = execenv.NewLocalExecutionEnvironment(cwd)
	}
	catalog := skill.Discover(env, skill.DiscoverOptions{
		HomeDir:       home,
		UserSkillsDir: userdirs.UserSkills(userdirs.DefaultConfigRoot()),
		ExtraDirs:     meta.Config.SkillsDirs,
		Plugins:       sources,
	})
	entries := catalog.UserEntriesForSession(pastThreadSkillAvailability(meta))
	result := make([]appwire.EvenerSkillInfo, 0, len(entries))
	for _, entry := range entries {
		result = append(result, appwire.EvenerSkillInfo{
			Name:        entry.CatalogName,
			Description: entry.Meta.Description,
			// Stage 1's discovery view copied verbatim: the invocation
			// controls and availability verdict are the catalog's own, and
			// AllowedTools rides as metadata only. The completion identity
			// stays path-free; discovery-source detail belongs to
			// EvenerDiagnostics.SkillDiagnostics, not to this catalog.
			DisableModelInvocation: entry.Controls.DisableModelInvocation,
			UserInvocable:          entry.Controls.UserInvocable,
			Available:              !entry.Unavailable,
			AllowedTools:           append([]string(nil), entry.Meta.AllowedTools...),
		})
	}
	// Plugin-manifest diagnostics precede the catalog's own, matching session
	// startup's ordering (session_init.go appends catalog diagnostics after the
	// plugin ones), so the past-thread view reports the same source detail.
	var diagnostics []appwire.EvenerSkillDiagnostic
	for _, d := range pluginDiagnostics {
		diagnostics = append(diagnostics, pastThreadSkillDiagnostic(d))
	}
	for _, d := range catalog.Diagnostics {
		diagnostics = append(diagnostics, pastThreadSkillDiagnostic(d))
	}
	return pastThreadSkillCatalog{Skills: result, Diagnostics: diagnostics}
}

func pastThreadSkillDiagnostic(d skill.Diagnostic) appwire.EvenerSkillDiagnostic {
	return appwire.EvenerSkillDiagnostic{
		Category:    d.Category,
		Name:        d.Name,
		Source:      d.Source,
		OtherSource: d.OtherSource,
		Field:       d.Field,
		Message:     d.Message,
	}
}

func attachPastThreadSkillCatalog(meta schema.SessionMeta, thread appwire.Thread) appwire.Thread {
	return attachPastThreadSkills(meta, thread, true)
}

func attachPastThreadSkills(meta schema.SessionMeta, thread appwire.Thread, includeDiagnostics bool) appwire.Thread {
	if thread.Evener.Harness != "" {
		return thread
	}
	catalog := discoverPastThreadSkillCatalog(meta)
	var diagnostics []appwire.EvenerSkillDiagnostic
	if includeDiagnostics {
		diagnostics = catalog.Diagnostics
	}
	if len(catalog.Skills) == 0 && len(diagnostics) == 0 {
		return thread
	}
	if thread.Evener.Diagnostics == nil {
		thread.Evener.Diagnostics = &appwire.EvenerDiagnostics{}
	}
	thread.Evener.Diagnostics.Skills = catalog.Skills
	thread.Evener.Diagnostics.SkillDiagnostics = diagnostics
	return thread
}

// hubCanForkThread fences the alias the client is holding against a live
// delegate. Its counterpart for the session that alias resolves to is
// hubForkResolvedSessionFenced: a fence added here is owed there too, or a
// stable-ref client is advertised a fork the RPC refuses.
func hubCanForkThread(f *hubThreadFacts, thread appwire.Thread) bool {
	ref, err := appwire.ParseRef(thread.Evener.Ref)
	if err != nil || ref.SourceID != appwire.LocalSourceID {
		return false
	}
	return !hubForkLiveDelegateFencedFrom(f, ref.ThreadID)
}

// hubForkLiveDelegateFenced reports whether a live parent daemon is currently
// running this session as an in-process child. Such a delegate remains
// daemon-owned and read-only. Once its daemon has stopped, the persisted
// delegate is hub-owned like any other saved local session and may be forked.
//
// The capability projection and the fork RPC both decide on this one signal:
// the persisted IsSubagent flag and the projected wire kind each describe only
// part of the live alias population, so either alone lets the advertised
// capability and the RPC's answer diverge.
func hubForkLiveDelegateFenced(cfg hubcore.WebConfig, threadID string) bool {
	return hubForkLiveDelegateFencedFrom(liveThreadFacts(cfg), threadID)
}

func hubForkLiveDelegateFencedFrom(f *hubThreadFacts, threadID string) bool {
	return f.subagentActive(threadID)
}

// hubForkRecoveryFenced reads the recovery signals that have a producer: the
// hub's own Evener.ResumeRequired stamp and the restart-required status a
// daemon publishes when it cannot serve. ThreadStatus.ActiveFlags carries no
// recovery entry from any daemon in the tree, so it is not a fence.
func hubForkRecoveryFenced(thread appwire.Thread) bool {
	return thread.Evener.ResumeRequired || hubForkStatusFenced(thread.Status)
}

// hubForkStatusFenced is the status half of the fence, shared with callers
// that hold a status without a whole thread.
func hubForkStatusFenced(status appwire.ThreadStatus) bool {
	return status.Type == appwire.ThreadStatusRestartRequired
}

// hubForkRecoveryFencedNow fences the alias the client is holding against
// recovery. Its counterpart for the session that alias resolves to is
// hubForkResolvedSessionFenced: a fence added here is owed there too, or a
// stable-ref client is advertised a fork the RPC refuses.
// The owner is the caller's — one projection resolves the roster once and hands
// the same answer to every fence that needs it.
func hubForkRecoveryFencedNow(cfg hubcore.WebConfig, thread appwire.Thread, owner forkThreadOwner) bool {
	if hubForkRecoveryFenced(thread) {
		return true
	}
	ref, err := appwire.ParseRef(thread.Evener.Ref)
	if err != nil || ref.SourceID != appwire.LocalSourceID {
		return false
	}
	return hubForkIdentityFenced(cfg, ref.ThreadID, owner)
}

// hubForkIdentityFenced reports whether one identity a fork touches is fenced
// by the recovery signals the hub reads directly for it: a daemon announcing
// recovery in the roster, and the hub's own recovery locks. The capability
// projection and the fork RPC both decide these per identity, so one predicate
// keeps them from describing the same identity differently. The live-delegate
// signal stays its own shared predicate, hubForkLiveDelegateFenced, because an
// explicit thread/resume cannot clear it and so it carries its own refusal.
//
// A daemon's recovery status is on the wire thread whenever the projection
// reads one, but a fork also touches identities that are not in that
// projection: the alias a client named and the session it resolves to. The
// roster is the hub's one answer for those identities, so admission asks it
// the same question the projection does. owner is the roster's answer for
// threadID, resolved by the caller so a pass that needs it more than once asks
// the roster once; the predicate itself never probes a daemon.
func hubForkIdentityFenced(cfg hubcore.WebConfig, threadID string, owner forkThreadOwner) bool {
	if owner.statusFenced() {
		return true
	}
	if cfg.ResumeLocks == nil {
		return false
	}
	state := cfg.ResumeLocks.RecoveryState(threadID)
	return state.ResumeRequired || state.Stopping > 0
}

// applyHubThreadFacts stamps the capability verdicts and kind a thread carries
// whatever its source, without resolving the artifact and scratch roots, which
// a saved row answers only once its detail is loaded.
func applyHubThreadFacts(ctx context.Context, cfg hubcore.WebConfig, thread appwire.Thread) appwire.Thread {
	return applyHubThreadFactsFrom(hubThreadFactsFor(ctx, cfg), thread)
}

// applyHubThreadFactsFrom is applyHubThreadFacts over facts the caller already
// holds: a list request stamps every row from one publication, a single-thread
// read from the live roster.
func applyHubThreadFactsFrom(f *hubThreadFacts, thread appwire.Thread) appwire.Thread {
	thread = applyHubForkCapabilityFrom(f, thread)
	thread = stampHubThreadKind(f.cfg, thread)
	thread.Evener.Capabilities.PageBefore = hubPagesBeforeFrom(f, thread.Evener.Ref)
	thread.Evener.Capabilities.VoiceArm = hubVoiceArmFrom(f, thread)
	return thread
}

// applyHubCapabilities stamps the capability bits the hub owns, not the
// daemon, on a thread it serves: fork (applyHubForkCapability), pageBefore
// (hubPagesBefore), and the session's retained artifacts and scratch
// directories. Every live path that serves a thread applies it, so a session
// reads the same from thread/list and thread/read (#1840). A saved row's roots
// come from its own state directory and meta instead (pastEntryThreadSummary).
func applyHubCapabilities(cfg hubcore.WebConfig, thread appwire.Thread) appwire.Thread {
	thread = applyHubThreadFactsFrom(liveThreadFacts(cfg), thread)
	// The roots of a remote thread live on the host that serves it, so this
	// hub cannot resolve them. Keep the owning source's answer when the thread's
	// own source is the ref's host; any other value names no path this hub can
	// stand behind and stays empty.
	if ref, err := appwire.ParseRef(thread.Evener.Ref); err != nil || ref.SourceID == appwire.LocalSourceID || ref.SourceID != thread.Source {
		thread.Evener.ArtifactsDir = hubArtifactsDir(cfg, thread.Evener.Ref)
		thread.Evener.ScratchDir = hubScratchDir(cfg, thread.Evener.Ref)
	}
	return thread
}

// stampHubThreadKind names a live fork child or subagent from the hub's own
// session metadata when the serving daemon's projection omits the kind. A
// fork child's transcript opens with a verbatim copy of the parent's prefix,
// so clients need the kind to avoid charging that inherited spend to the
// child. Saved reads already name it (pastEntryThread); this is the live-path
// counterpart, applied at the one seam every hub-served read passes through.
func stampHubThreadKind(cfg hubcore.WebConfig, thread appwire.Thread) appwire.Thread {
	if thread.Evener.Kind != "" || cfg.Past == nil {
		return thread
	}
	ref, err := appwire.ParseRef(thread.Evener.Ref)
	if err != nil || ref.SourceID != appwire.LocalSourceID {
		return thread
	}
	entry, ok := cfg.Past.FindForRead(cfg.Past.CurrentSession(ref.ThreadID))
	if !ok {
		return thread
	}
	switch row := entry.Row(); {
	case row.IsSubagent:
		thread.Evener.Kind = "subagent"
	case row.ParentSessionID != "":
		thread.Evener.Kind = "fork"
	}
	return thread
}

// hubVoiceArm is the hub's answer to ThreadCapabilities.VoiceArm. It combines
// the admission Arm applies to a session with this hub's OpenAI voice instance,
// so every read carries the verdict a client would otherwise have to ask for
// with a separate preflight. The provider list is only consulted once a session
// passes admission, so the saved rows of a list pay one predicate walk.
func hubVoiceArm(cfg hubcore.WebConfig, thread appwire.Thread) bool {
	return hubVoiceArmFrom(liveThreadFacts(cfg), thread)
}

func hubVoiceArmFrom(f *hubThreadFacts, thread appwire.Thread) bool {
	return voiceSessionRefusal(thread.Evener, thread.Evener.InstanceID) == "" && f.voiceAvailable()
}

// hubHasOpenAIVoice reports whether this hub has an OpenAI voice instance that
// can reach the Realtime endpoint.
func hubHasOpenAIVoice(cfg hubcore.WebConfig) bool {
	if cfg.Registry == nil {
		return false
	}
	r := cfg.Registry.Get()
	if r == nil {
		return false
	}
	defaultName, _, _ := r.DefaultInstance()
	_, err := pickOpenAIVoiceProvider(defaultName, r.Instances())
	return err == nil
}

// hubArtifactsDir is the session's retained artifacts directory, announced on
// the thread so a client can tell an openable file:// link from one this hub
// would refuse. It answers from sessionArtifactsRoot (doc_serve.go), the same
// resolver the doc routes serve from, so the advertised directory and the
// served one cannot drift apart. A remote or unparseable ref names nothing on
// this hub and stays empty.
func hubArtifactsDir(cfg hubcore.WebConfig, ref string) string {
	return sessionArtifactsRoot(context.Background(), cfg, ref)
}

// stampSavedArtifactsDir stamps the artifacts root a saved session's document
// route serves. It resolves from the indexed session and its state directory,
// never from the metadata file, so a row whose metadata cannot be read still
// advertises the directory its retained artifacts live in.
func stampSavedArtifactsDir(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry, thread appwire.Thread) appwire.Thread {
	thread.Evener.ArtifactsDir = sessionArtifactsRoot(ctx, cfg, thread.Evener.Ref)
	if thread.Evener.ArtifactsDir == "" {
		// An incompatible daemon is not in the roster's live set, so resolving
		// the stable ref finds nothing. The saved entry's own state directory
		// is the same root the document route serves these files from.
		if dir, dirErr := schema.SessionArtifactsDir(entry.StateDir, entry.Row().ID); dirErr == nil {
			thread.Evener.ArtifactsDir = dir
		}
	}
	return thread
}

// hubScratchDir is the session's named scratch directory, announced on the
// thread beside ArtifactsDir. It answers from sessionScratchRoot
// (scratch_serve.go), the same resolver the doc routes serve from, so the
// advertised directory and the served one cannot drift apart. A remote or
// unparseable ref names nothing on this hub and stays empty.
func hubScratchDir(cfg hubcore.WebConfig, ref string) string {
	return sessionScratchRoot(context.Background(), cfg, ref)
}

// hubScratchDirForSavedEntry is hubScratchDir for a saved thread whose scratch
// answer the caller already resolved from the session's own recorded facts:
// its meta, or the resident row when the metadata file cannot be read. When
// the stable ref still names that session in the same state directory, that
// answer is the fresh read the resolver would perform — a roster-live session
// keeps the fresh read only because a resume may have rewritten its recorded
// scratch base — so it answers directly. A ref that followed a Clear to
// another session keeps the resolver.
func hubScratchDirForSavedEntry(ctx context.Context, cfg hubcore.WebConfig, ref, session, stateDir, saved string) string {
	resolvedStateDir, resolvedSession, ok := docSessionScope(ctx, cfg, ref)
	if ok && resolvedSession == session && resolvedStateDir == stateDir {
		return saved
	}
	return hubScratchDir(cfg, ref)
}

// stampSavedScratchDir stamps the scratch directory a saved session's document
// route serves: the caller's resolution from the session's own recorded facts
// when it names one, else the resolver's answer.
func stampSavedScratchDir(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry, thread appwire.Thread, saved string) appwire.Thread {
	thread.Evener.ScratchDir = hubScratchDirForSavedEntry(ctx, cfg, thread.Evener.Ref, entry.Row().ID, entry.StateDir, saved)
	if thread.Evener.ScratchDir == "" {
		thread.Evener.ScratchDir = saved
	}
	return thread
}

// hubPagesBefore is the hub's answer to ThreadCapabilities.PageBefore: whether
// thread/turns/list pages a thread from a before position, with or without a
// cursor. This hub mints such pages for its local and saved threads. A thread
// on another host stays masked: the controller can now join such a page to its
// remote paging window (#3176), but this hub cannot yet tell a remote that
// answers for a before from one that predates the field, so it does not
// advertise one. A live delegate is a read-only alias its parent daemon owns
// (the same signal fork is fenced on).
func hubPagesBefore(cfg hubcore.WebConfig, ref string) bool {
	return hubPagesBeforeFrom(liveThreadFacts(cfg), ref)
}

func hubPagesBeforeFrom(f *hubThreadFacts, ref string) bool {
	parsed, err := appwire.ParseRef(ref)
	return err == nil && parsed.SourceID == appwire.LocalSourceID && !f.subagentActive(parsed.ThreadID)
}

// applyHubForkCapability projects the hub's fork authority after the common
// recovery fence has been applied. A daemon's capability set is not an
// authority grant for persisted local forks, and a session needing recovery
// cannot accept a fork until that fence clears.
//
// Three gaps are deliberate, and in every one the fork RPC is the stricter
// side, so what they cost is an offered action that is then refused — never a
// fork that should not have happened.
//
// It stops short of the ownership resolution hubThreadFork performs, so a
// session whose metadata is missing, unreadable, or claimed by two project
// directories is advertised as forkable here and refused by the fork RPC with a
// structured unavailable. Resolving it would put ownershipEntry's scan of every
// project directory on the read path, which runs this projection once per
// thread on every thread/list and once per relayed status notification; the
// fork RPC stays the authority for a mutation this rare error path blocks.
//
// And it answers for a session, not for a connection. The relay stamps one
// answer onto a notification and broadcasts it to every subscriber
// (app_relay.go's publishTarget), while sessionConnectionRecoveryError refuses
// a mutation per connection: a connection established before a recovery
// completed keeps being refused for that session until it reads that session
// again or reconnects, even once the recovery has cleared and this projection
// says the session is forkable again. Projecting per connection would mean per-connection state on
// a shared broadcast, which is a larger design question than this fence. The
// refusal that connection meets is sessionConnectionRecoveryError's stale
// branch, which sessionActionRecoveryError reaches before any session-level
// fence. It is retryable, and its window closes by itself: the hub tells every
// client that has the session open to read it again (resyncResumedThread).
//
// And it never opens a process. The fork RPC verifies the daemon behind a
// rendezvous claim before resolving through it (forkClaimIsLiveOwner) and
// refuses when it cannot; this projection reads the roster, which asks only
// whether the PID exists. On a host where process handles cannot be opened at
// all — a permission or sandbox problem — every thread with a live claim is
// advertised as forkable and every fork of one is refused as unverifiable. The
// refusal is retryable and carries the reason, and the hub logs the claim it
// could not verify.
func applyHubForkCapability(cfg hubcore.WebConfig, thread appwire.Thread) appwire.Thread {
	return applyHubForkCapabilityFrom(liveThreadFacts(cfg), thread)
}

func applyHubForkCapabilityFrom(f *hubThreadFacts, thread appwire.Thread) appwire.Thread {
	cfg := f.cfg
	if thread.Evener.Harness != "" {
		thread.Evener.Capabilities.ForkFromTurn = false
		return thread
	}
	ref, err := appwire.ParseRef(thread.Evener.Ref)
	if err != nil || ref.SourceID != appwire.LocalSourceID {
		if err != nil {
			// An invalid ref cannot establish hub ownership. Never preserve a
			// source-provided action for an identity the hub cannot parse.
			thread.Evener.Capabilities.ForkFromTurn = false
		}
		return thread
	}
	if cfg.Roster != nil && (f.ownershipError() != nil || f.unconfirmed(ref.ThreadID)) {
		thread.Evener.Capabilities.ForkFromTurn = false
		return thread
	}
	storageAvailable := strings.TrimSpace(cfg.StateDir) != ""
	if !storageAvailable && cfg.Past != nil {
		if entry, ok := cfg.Past.Find(ref.ThreadID); ok {
			storageAvailable = strings.TrimSpace(entry.StateDir) != ""
		}
	}
	// The fences that read the thread in hand first: storage, the live-delegate
	// check (a scan of the roster's byPID map, no snapshot) and the recovery
	// signals the thread already carries. They are cheap next to what follows
	// and they settle most threads on their own.
	if !storageAvailable || !hubCanForkThread(f, thread) || hubForkRecoveryFenced(thread) {
		thread.Evener.Capabilities.ForkFromTurn = false
		return thread
	}
	// One roster resolution for this whole projection. Both the recovery fence
	// and the target resolution below need the same answer, and asking twice
	// means two full roster snapshot clone-and-sorts for every saved session in
	// a list response. Nothing above it pays that, so a thread already fenced
	// never reaches it.
	owner := f.owner(ref.ThreadID)
	if hubForkRecoveryFencedNow(cfg, thread, owner) {
		thread.Evener.Capabilities.ForkFromTurn = false
		return thread
	}
	// A fork touches two identities: the alias the client is holding and the
	// session it currently names. hubThreadFork fences both, so the capability
	// answers for both — otherwise a stable-ref client is offered a fork of a
	// session the RPC will refuse.
	//
	// Resolving costs a roster lookup that falls through to a full snapshot scan
	// whenever the thread is not itself a live daemon's current session, and
	// this runs once per thread on every thread/list and once per relayed status
	// notification. So it happens once, after the fences above have already
	// rejected everything they can, and the one result serves both fences below.
	sessionID := forkTargetSessionIDFor(cfg, ref.ThreadID, owner)
	thread.Evener.Capabilities.ForkFromTurn =
		!hubForkDeletionFenced(cfg, thread.Evener.Ref, ref.ThreadID, sessionID) &&
			!hubForkResolvedSessionFenced(f, ref.ThreadID, sessionID)
	return thread
}

// hubForkResolvedSessionFenced answers for the second identity: when a stable
// workspace ref resolves to a different current session, that session is the
// transcript a fork would branch and hubThreadFork fences it as a live
// delegate, as a daemon announcing recovery in its status, and against the
// hub's recovery locks — the RPC over forkFenceTargets, this over the one
// resolution the projection already made. The alias's own copies of those checks are
// hubCanForkThread's and hubForkRecoveryFencedNow's; this covers the session
// neither of them sees. Deletion is the same question for the same pair and is
// hubForkDeletionFenced's, which takes the same resolution.
func hubForkResolvedSessionFenced(f *hubThreadFacts, threadID, sessionID string) bool {
	if sessionID == "" || sessionID == threadID {
		return false
	}
	if hubForkLiveDelegateFencedFrom(f, sessionID) {
		return true
	}
	return hubForkIdentityFenced(f.cfg, sessionID, f.owner(sessionID))
}

// hubForkDeletionFenced reports whether the thread a client is holding, or the
// session a fork of it would actually branch, is durably fenced for deletion.
// It is the same unlocked deletion read hubThreadFork performs ahead of
// everything else, so the capability cannot offer an action that refusal is
// already waiting for.
//
// The resolved session is consulted second: a client holding a stable workspace
// ref whose daemon has moved on would otherwise be told it can fork a session
// that is on its way out. sessionID is the caller's single resolution, shared
// with the other fences rather than repeated here.
func hubForkDeletionFenced(cfg hubcore.WebConfig, ref, threadID, sessionID string) bool {
	if cfg.DeletionStore == nil {
		return false
	}
	if deletionFenceError(cfg, ref, threadID, "") != nil {
		return true
	}
	return sessionID != "" && sessionID != threadID && deletionFenceError(cfg, "", sessionID, "") != nil
}

// pastThreadCapabilities is what the hub can carry out for a thread with no
// daemon behind it: the resume-and-retry session mutations (compact, clear,
// change model, shutdown, and the two the user speaks through — send and
// queue) plus the always-available ones (fork, goal, rename), all of them
// landing once qp94's auto-resume runs. Steer and Interrupt stay false because
// the hub cannot carry them out for a thread with no daemon: they need a turn
// that is already running, and a cold session has none, so a cold set that
// advertised them would promise a turn action nothing is there to take (kata
// xr4x trues this up to qp94's wiring). Queue is advertised because the hub now
// resumes behind it the same way it does for send.
//
// It is the hub's answer to "what can still be done with this thread", which is
// why the relay hands the same set to a client at the moment a session closes
// (stampStatusCapabilities' closed branch) rather than leaving it to read a set the
// departing daemon cut for a turn that is over. One definition, so the pushed
// set and the read that follows it cannot drift.
func pastThreadCapabilities() appwire.ThreadCapabilities {
	caps := appwire.ThreadCapabilities{
		Send:         true,
		Queue:        true,
		ForkFromTurn: true,
		Compact:      true,
		Clear:        true,
		ChangeModel:  true,
		Shutdown:     true,
		Goal:         true,
		SharedNotes:  true,
		Rename:       true,
		// SkillInput is the same resume story Send tells: a resumed daemon runs
		// current code, wires all four input-bearing turn mutations, and consumes
		// skill selections. Withholding it while the same read attaches the
		// session's skill catalog (attachPastThreadSkillCatalog) made the web
		// composer offer those skills and then refuse them. The advertisement is
		// harness-support truth only: every input-bearing mutation re-verifies
		// against the live daemon (ensureSkillInputSupported, the relay's
		// prepareRelay recheck, and thread/start's spawn-read gate), so a daemon
		// that genuinely lacks the support still refuses each selection.
		SkillInput:   true,
		CommandInput: true,
		// FileInput follows the same resume story: a resumed daemon runs
		// current code and consumes file attachments. Every input-bearing
		// mutation re-verifies the capability against the live daemon, so a
		// target that genuinely lacks it still refuses each attachment.
		FileInput: true,
		// The hub pages a saved transcript from a before position itself
		// (pastEntryPageItems), so the answer is its own (hubPagesBefore).
		PageBefore: true,
	}
	caps.ChangeVisionModel = caps.ChangeModel
	return caps
}

// readablePastCapabilities advertises what a session whose daemon is not
// answering can still do: nothing mutating, but its saved shared notes stay
// readable, and its saved transcript pages from a before position. The web
// derives editability from the store's write gate and the daemon fences writes
// by admission, so advertising the read capabilities cannot enable an edit.
func readablePastCapabilities() appwire.ThreadCapabilities {
	return appwire.ThreadCapabilities{SharedNotes: true, PageBefore: true}
}

// listOwnershipError marks a saved roster row whose daemon ancestry no
// longer resolves, for example a delegate whose parent session was deleted.
// The roster projection keeps such a row read-only; strict reads still report
// the wrapped error.
type listOwnershipError struct{ err error }

func (e listOwnershipError) Error() string { return e.err.Error() }

func (e listOwnershipError) Unwrap() error { return e.err }

// pastRowThreadTitle is the pane title and the wire Name a saved row serves.
// title is the display name (generated name, else prompt, else the id). name,
// the wire Name field, feeds the pane header and browser tab title (kata b309)
// as well as the TUI's tree title: unlike title, a session with neither a
// generated name nor a prompt gets the same short form the rail row already
// renders (kspb's nodeTitle), rather than SessionDisplayName's bare-ID last
// resort, which is unreadable in a one-line title.
func pastRowThreadTitle(row hubcore.PastRow) (title, name string) {
	return pastThreadTitleFromMeta(row, row.Meta())
}

// pastThreadTitleFromMeta is pastRowThreadTitle over metadata the caller has
// already decoded. A retained row carries only the prompt's title projection,
// so a healthy full read takes the title from its meta; the list and degraded
// paths keep the row's bounded prefix.
func pastThreadTitleFromMeta(row hubcore.PastRow, meta schema.SessionMeta) (title, name string) {
	title = schema.SessionDisplayName(meta)
	name = title
	if name == "" || name == strings.TrimSpace(row.ID) {
		name = hubcore.ShortID(strings.TrimSpace(row.ID))
	}
	return title, name
}

// pastRowRef is the ref a saved row's session is served under. A replacement
// that a later thread/clear replaced no longer answers for the conversation it
// took over; what is left of it is its own history under its own ref.
func pastRowRef(cfg hubcore.WebConfig, row hubcore.PastRow) string {
	if cfg.Past != nil && cfg.Past.CurrentSession(row.ID) != row.ID {
		return localAppRef(row.ID)
	}
	return row.Ref().String()
}

// pastRowThreadIdentity derives a saved row's local ref, parent ref and kind.
// The list projection and the full saved-row construction must answer these
// identically, so both derive them here.
func pastRowThreadIdentity(row hubcore.PastRow) (ref, parentRef, kind string) {
	ref = row.Ref().String()
	if row.ParentSessionID != "" {
		parentRef = appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: row.ParentSessionID}.String()
	}
	kind = "session"
	if row.IsSubagent {
		kind = "subagent"
	} else if row.ParentSessionID != "" {
		kind = "fork"
	}
	return ref, parentRef, kind
}

// pastRowInstanceID names the serving instance a saved row advertises. A
// standalone past session has no live instance of its own, so it falls back to
// its thread id. A parent-managed delegate whose owner still lists it uses the
// owner's serving instance, matching the live alias and keeping the parent
// handoff distinct from an own-daemon delegate.
func pastRowInstanceID(ctx context.Context, cfg hubcore.WebConfig, row hubcore.PastRow) string {
	if owner, ok := hubThreadFactsFor(ctx, cfg).subagentOwner(row.ID); ok {
		for _, candidate := range []string{
			owner.InstanceID,
			owner.SessionID,
			owner.Entry.SessionID,
			owner.ThreadID,
		} {
			if candidate = strings.TrimSpace(candidate); candidate != "" {
				return candidate
			}
		}
	}
	return row.ID
}

// pastRowThreadBase is the saved row's merge-visible projection: identity,
// title, ordering timestamps, turn-history evidence, and project fields.
// pastEntryThreadSummary builds the served row on top of it (status, notes,
// usage, capabilities, roots), and the live-row merge of a thread list copies
// from it directly —
// the fields a merge consumes are the ones this constructor owns, so the two
// paths cannot drift. Status, notes, cost, reasoning, resume requirements,
// roots, and capabilities stay with their own paths, as does the harness
// label, whose read-only effects each path applies through
// applyArchiveHarnessIdentity.
func pastRowThreadBase(row hubcore.PastRow) appwire.Thread {
	title, name := pastRowThreadTitle(row)
	ref, parentRef, kind := pastRowThreadIdentity(row)
	cwd := row.WorkingDir
	thread := appwire.Thread{
		ID:            row.ID,
		SessionID:     row.ID,
		Preview:       title,
		Name:          name,
		ModelProvider: row.Model,
		CreatedAt:     hubcore.UnixSeconds(hubcore.OrderCreatedAt(row.CreatedAt, row.UpdatedAt)),
		UpdatedAt:     hubcore.UnixSeconds(hubcore.OrderUpdatedAt(row.UpdatedAt, row.CreatedAt)),
		Path:          filepath.Base(cwd),
		CWD:           cwd,
		Source:        "local",
		Evener: appwire.EvenerThread{
			Ref:                ref,
			ParentRef:          parentRef,
			Kind:               kind,
			Profile:            row.ProfileID,
			ForkLabel:          row.ForkLabel,
			TurnCount:          row.TurnCount,
			AcceptedInputTurns: row.AcceptedInputTurns,
		},
	}
	branch, origin := row.GitBranch, sanitizeGitRemote(row.GitOriginURL)
	repository := identifier.NormalizeRepository(row.GitOriginURL)
	if branch != "" || origin != "" || repository != "" {
		thread.GitInfo = &appwire.GitInfo{Branch: branch, OriginURL: origin, Repository: repository}
	}
	return thread
}

// applyArchiveHarnessIdentity carries the ACP-harness arm's read-only
// effects onto a saved row's identity: a labeled archive — or even an
// unreadably marked one — must not reach a client as a native identity, so
// the label lands and the profile and model it would contradict clear. Both
// saved-row paths (the full construction and the live-row merge) apply it.
func applyArchiveHarnessIdentity(harness string, markerErr error, thread *appwire.Thread) {
	if harness != "" || markerErr != nil {
		thread.Evener.Harness = harness
		thread.Evener.Profile = ""
		thread.ModelProvider = ""
	}
}

// pastRowThreadStatus is the status a saved row reports: the roster's live
// subagent state when it has one, else not-loaded, with the restart-required
// ownership walk overriding it. The walk's discovery failure is reported apart
// from other errors so a caller can degrade the row to read-only; any other
// failure must reach the caller.
func pastRowThreadStatus(ctx context.Context, cfg hubcore.WebConfig, row hubcore.PastRow) (status string, discoveryFailure bool, err error) {
	status = appwire.ThreadStatusNotLoaded
	if subState, live := hubThreadFactsFor(ctx, cfg).subagentState(row.ID); live {
		// subState is already AppWire vocabulary (the daemon's projected
		// thread status); "" means an old daemon carried no per-descendant
		// states, so keep the historical listed-means-working fallback.
		subState = strings.TrimSpace(subState)
		if subState == "" {
			subState = appwire.ThreadStatusActive
		}
		status = subState
	}
	_, required, err := threadReadOwner(ctx, cfg, localAppRef(row.ID), row.ID)
	if err != nil {
		return status, isDaemonDiscoveryError(err), err
	}
	if required {
		status = appwire.ThreadStatusRestartRequired
	}
	return status, false, nil
}

// pastEntryThreadSkeleton is the roster projection the resident row fields
// answer: identity, title, project, lifecycle status, and the capability
// verdicts. A list filters and orders the whole roster on it, so the page that
// survives paging is selected without decoding a meta.json per saved session;
// that page's detail is filled afterwards (fillPastThreadDetails), and the
// roots and counters it adds are the only fields a skeleton lacks.
func pastEntryThreadSkeleton(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry) (appwire.Thread, error) {
	if err := ctx.Err(); err != nil {
		return appwire.Thread{}, err
	}
	row := entry.Row()
	status, discoveryFailure, statusErr := pastRowThreadStatus(ctx, cfg, row)
	thread := pastRowThreadBase(row)
	thread.Evener.Ref = pastRowRef(cfg, row)
	thread.Status = appwire.ThreadStatus{Type: status}
	// A past session has no live daemon, so it names its thread id; a live
	// parent-managed delegate names its owner's serving instance instead.
	thread.Evener.InstanceID = pastRowInstanceID(ctx, cfg, row)
	thread.Evener.Capabilities = pastThreadCapabilities()
	harness, markerErr := listedACPHarnessForRow(row, entry)
	applyArchiveHarnessIdentity(harness, markerErr, &thread)
	thread = applyHubThreadFacts(ctx, cfg, thread)
	if harness != "" || markerErr != nil {
		requireArchiveResume(&thread, row.IsSubagent)
	}
	if statusErr != nil {
		if !discoveryFailure {
			// The projected row rides beside the error so the roster can answer
			// it read-only; every strict read returns the error.
			return thread, listOwnershipError{err: statusErr}
		}
		thread.Evener.Capabilities = readablePastCapabilities()
	} else if status == appwire.ThreadStatusRestartRequired {
		thread.Evener.Capabilities = readablePastCapabilities()
	}
	return thread, nil
}

func pastEntryThreadForDegradedRead(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry) (appwire.Thread, error) {
	thread, err := pastEntryThreadSkeleton(ctx, cfg, entry)
	if err != nil {
		return appwire.Thread{}, err
	}
	thread.Evener.Tasks = persistedTaskAggregate(entry.StateDir, entry.Row().ID)
	thread = stampSavedArtifactsDir(ctx, cfg, entry, thread)
	// The scratch identity is resident (ScratchTempDir, tree, owner), so the
	// degraded read answers the same directory the unreadable metadata would
	// have. A ref that followed a Clear keeps the resolver, as on a healthy
	// read.
	thread = stampSavedScratchDir(ctx, cfg, entry, thread, scratchDirFromMeta(entry.Row().Meta()))
	thread = stampPastHumanNote(entry, thread)
	if !isMetadataRead(ctx) {
		thread = stampSavedHarnessFailure(entry, thread)
	}
	return annotateThreadProject(thread), nil
}

func pastEntryThreadForList(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry) (appwire.Thread, error) {
	meta, err := entry.MetaFor()
	if err != nil {
		return appwire.Thread{}, err
	}
	return pastEntryThreadSummary(ctx, cfg, entry, meta, listedACPHarness)
}

// readPersistedHumanNote is pastEntryThreadSummary's note seam. It exists as
// a var so tests can prove the live-row merge of a thread list never pays for
// the saved row's construction (the #4692 discipline: swap the disk-backed
// leg, count, and assert the cheap path never reaches it).
var readPersistedHumanNote = agent.ReadPersistedHumanNote

// stampPastHumanNote stamps the canonical human note from the session's
// client mutation snapshot. A single unreadable or undecodable snapshot must
// not fail the whole roster: every sibling per-entry read degrades instead,
// and a corrupt journal reads as "no canonical note". The read is the
// lightweight top-level projection, not the strict authority decode: it runs
// once per past entry, only displays the note, and must not decode a
// journal-sized snapshot.
func stampPastHumanNote(entry hubcore.PastEntry, thread appwire.Thread) appwire.Thread {
	note, _, err := readPersistedHumanNote(entry.StateDir, entry.Row().ID)
	if err != nil {
		thread.Evener.HumanNote = ""
		return thread
	}
	thread.Evener.HumanNote = note
	return thread
}

// stampUnfinishedInput stamps the input a stopped session accepted and never
// recorded, which only its journal still holds, so a client shows it as waiting
// instead of losing it. A running daemon is the only authority over its own
// queue: the journal is read first and the roster asked second, so a daemon
// that started in between leaves the stamp off rather than have its input
// reported from the file it is changing. That answer, and the one for a journal
// that cannot be read, says that it does not know what waits; the read still
// serves the history.
func stampUnfinishedInput(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry, thread appwire.Thread) appwire.Thread {
	sessionID := entry.Row().ID
	queue, pending, err := agent.ReadPersistedClientMutationProjection(ctx, entry.StateDir, sessionID)
	if err == nil && queue.Depth == 0 && len(pending) == 0 {
		return thread
	}
	if err != nil || (cfg.Roster != nil && !threadReadAbsence(ctx, cfg, appwire.ThreadReadParams{Ref: localAppRef(sessionID)})) {
		thread.Evener.WaitingInputUnknown = true
		return thread
	}
	thread.Evener.Queue = queue
	thread.Evener.PendingMutations = pending
	return thread
}

// stampSavedHarnessFailure stamps the thread's saved harness failure and its
// rendered text. An unreadable file leaves the thread without the diagnostic:
// the read still serves the history and offers Resume.
func stampSavedHarnessFailure(entry hubcore.PastEntry, thread appwire.Thread) appwire.Thread {
	if thread.Evener.Harness == "" {
		return thread
	}
	d, found, err := acpbridge.LoadHarnessFailure(entry.StateDir, entry.Row().ID)
	if err != nil || !found {
		return thread
	}
	wire := diagwire.Wire(d)
	thread.Evener.HarnessFailure = &wire
	thread.Evener.HarnessFailureText = acpdiag.Render(d)
	return thread
}

func pastEntryThreadSummary(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry, meta schema.SessionMeta, archiveHarness func(hubcore.PastEntry) (string, error)) (appwire.Thread, error) {
	if err := ctx.Err(); err != nil {
		return appwire.Thread{}, err
	}
	row := entry.Row()
	status, discoveryFailure, statusErr := pastRowThreadStatus(ctx, cfg, row)
	// cumulativeUsage is the persisted full-session token total; the cost stamp
	// derives its "~$X.XX" from it at the session model's price (empty when
	// there is no usage or the model is uncataloged), mirroring the per-turn
	// cost stamp in pastEntryTurns and the live producer in server's appThread.
	//
	// A meta without it leaves both absent HERE, because this function also
	// runs once per entry on the list and transcript-target sweeps. The
	// single-thread read paths recover the figure from the transcript instead —
	// see stampDerivedTotals.
	cumulativeUsage := evenerUsageFromCumulative(meta.CumulativeUsage)
	// The reasoning facts mirror the live envelope (cmd/evener/serve.go's
	// liveThreadEnvelopeSource.ReasoningInfo): the current effort is the
	// session's own persisted setting (Config.ReasoningEffort, written by
	// Session.SetReasoningEffort and read back on resume), and the ladder,
	// supportsReasoning and the unset-effort default resolve at facts depth
	// from the row the session's own ProfileID/Model name — the same
	// no-credential read costFor prices through (spec §10.1), so the web
	// footer's effort control renders beside the model picker on a cold
	// session too. A row the registry cannot resolve stays honestly absent: no
	// fabricated ladder, no invented capability, no guessed default.
	reasoningEffort, reasoningEffortLevels, supportsReasoning, defaultReasoningEffort := pastEntryReasoningFacts(cfg, entry, meta)
	thread := pastRowThreadBase(row)
	thread.Evener.Ref = pastRowRef(cfg, row)
	thread.Status = appwire.ThreadStatus{Type: status}
	// A standalone past session names its thread id; a parent-managed delegate
	// still listed by a live owner names that owner's serving instance. Frontends
	// key their fork/queue affordances on instanceId, and the hub advertises
	// forkFromTurn on these sessions, so the wire must carry one. AskPending
	// stays false: a past session has no live ask to be pending.
	thread.Evener.InstanceID = pastRowInstanceID(ctx, cfg, row)
	thread.Evener.Manager = row.Manager
	thread.Evener.Goal = persistedGoalState(meta.Goal)
	thread = stampPastHumanNote(entry, thread)
	thread.Evener.AgentNote = agent.SanitizeNoteTextForDisplay(meta.AgentNote)
	thread.Evener.SessionURLs = persistedSessionURLs(meta.SessionURLs)
	thread.Evener.Capabilities = pastThreadCapabilities()
	thread.Evener.WorkMillis = meta.WorkMillis
	thread.Evener.Usage = cumulativeUsage
	thread.Evener.Cost = appwire.EstimateCost(pastEntryCost(cfg, entry), cumulativeUsage)
	thread.Evener.ReasoningEffort = reasoningEffort
	thread.Evener.ReasoningEffortLevels = reasoningEffortLevels
	thread.Evener.SupportsReasoning = supportsReasoning
	thread.Evener.DefaultReasoningEffort = defaultReasoningEffort
	// ActiveTurnStartedAt stays 0 because the parent status payload does not
	// expose the in-process child's turn start time.
	harness, markerErr := archiveHarness(entry)
	applyArchiveHarnessIdentity(harness, markerErr, &thread)
	thread = applyThreadResumeRequirement(ctx, cfg, thread.Evener.Ref, row.ID, thread)
	if statusErr != nil {
		if !discoveryFailure {
			// The filled row rides beside the error so the roster projection can
			// answer it read-only; every strict read returns the error.
			return thread, listOwnershipError{err: statusErr}
		}
		thread.Evener.Capabilities = readablePastCapabilities()
	} else if status == appwire.ThreadStatusRestartRequired {
		thread.Evener.Capabilities = readablePastCapabilities()
	} else {
		// The roots are stamped below from the meta this caller already
		// decoded; applyHubCapabilities would resolve them through
		// sessionScratchRoot and decode the same meta.json again.
		thread = applyHubThreadFacts(ctx, cfg, thread)
	}
	if harness != "" || markerErr != nil {
		// A child a live root still runs is that root's live alias, not an
		// archive: its capabilities stay what the owner negotiates.
		if archiveOwnedByLiveChild(cfg, meta.ID) {
			thread.Evener.Capabilities = appwire.ThreadCapabilities{}
			thread.Evener.ResumeRequired = false
			thread.Evener.ResumeOnlyFoldable = false
		} else {
			requireArchiveResume(&thread, meta.IsSubagent)
			thread.Evener.Capabilities.SharedNotes = archiveSharedNotes(meta.MCPToolsEnabled, false)
		}
	}
	// The artifacts directory is a place the hub serves, not a capability of
	// the daemon: a saved read whose daemon is unavailable or on an older build
	// still names the root the document routes serve from, so its links work.
	thread = stampSavedArtifactsDir(ctx, cfg, entry, thread)
	// The scratch directory is the same kind of place, and its recorded facts —
	// from the metadata on a healthy read — resolve it without a second decode.
	thread = stampSavedScratchDir(ctx, cfg, entry, thread, scratchDirFromMeta(meta))
	thread.Evener.VisionModel = meta.VisionModel
	thread.Evener.Access = appwire.SessionAccess(meta.Config.Sandbox, meta.Config.SandboxNet)
	if entry.Derived() {
		// Every action refuses a delegate without its metadata file, and no
		// surviving record holds its sandbox.
		requireArchiveResume(&thread, true)
		thread.Evener.Access = nil
	}
	return thread, nil
}

func pastEntryThread(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry, meta schema.SessionMeta, includeTurns bool) (appwire.Thread, error) {
	return projectPastEntryThread(ctx, cfg, entry, meta, pastEntryThreadProjection{turns: includeTurns, tasks: true, diagnostics: true, projects: true, harnessFailure: true})
}

// A live merge requests only missing fields. In particular, reconstructing
// discarded diagnostics would read the root delegate journal and eligible child
// attention transcripts even when the daemon already supplied the authority.
type pastEntryThreadProjection struct {
	turns       bool
	tasks       bool
	diagnostics bool
	// projects asks for the hub's canonical project identity. It is an axis
	// beside the others because only a caller that hands the thread to a client
	// can use it: the live merge (mergePastThreadForRead) never copies
	// ProjectID/ProjectPath, so resolving it there was work whose answer was
	// discarded (#4692).
	projects bool
	// harnessFailure asks for the saved harness failure record. Only a caller
	// that serves the field needs it; the live merge and transcript-target
	// resolution discard it.
	harnessFailure bool
}

func projectPastEntryThread(ctx context.Context, cfg hubcore.WebConfig, entry hubcore.PastEntry, meta schema.SessionMeta, projection pastEntryThreadProjection) (appwire.Thread, error) {
	thread, err := pastEntryThreadSummary(ctx, cfg, entry, meta, savedACPHarness)
	if err != nil {
		return appwire.Thread{}, err
	}
	row := entry.Row()
	thread.Preview, thread.Name = pastThreadTitleFromMeta(row, meta)
	branch, origin := row.GitBranch, sanitizeGitRemote(meta.EnvInfo.GitOriginURL)
	repository := identifier.NormalizeRepository(meta.EnvInfo.GitOriginURL)
	if branch != "" || origin != "" || repository != "" {
		thread.GitInfo = &appwire.GitInfo{Branch: branch, OriginURL: origin, Repository: repository}
	}
	if projection.tasks {
		thread.Evener.Tasks = persistedTaskAggregate(entry.StateDir, row.ID)
	}
	if projection.harnessFailure {
		thread = stampSavedHarnessFailure(entry, thread)
	}
	if projection.diagnostics {
		delegates, delegateDiagnostics, err := pastEntryDelegateStatus(ctx, entry, meta)
		if err != nil {
			return appwire.Thread{}, err
		}
		if len(delegates) != 0 || len(delegateDiagnostics) != 0 {
			if thread.Evener.Diagnostics == nil {
				thread.Evener.Diagnostics = &appwire.EvenerDiagnostics{}
			}
			for _, delegate := range delegates {
				projected := appwire.SlimDelegateForRoster(delegate.AppwireInfo())
				projected.Diagnostics = append(projected.Diagnostics, delegateDiagnostics...)
				thread.Evener.Diagnostics.Delegates = append(thread.Evener.Diagnostics.Delegates, projected)
			}
			// delegateDiagnostics must reach the wire independently of whether
			// any delegate exists to also carry a copy on its own Diagnostics
			// above: a diagnostic about the shared delegates.jsonl itself (e.g.
			// delegatestore.ErrLineTooLong, which degrades to zero delegates)
			// has no delegate to attach to, so
			// appwire.EvenerDiagnostics.DelegateDiagnostics is the only vessel
			// that can still carry it to the wire.
			thread.Evener.Diagnostics.DelegateDiagnostics = append(thread.Evener.Diagnostics.DelegateDiagnostics, delegateDiagnostics...)
		}
	}
	if projection.turns {
		thread.Turns, err = pastEntryTurns(cfg, entry)
		if err != nil {
			return appwire.Thread{}, err
		}
		thread = reconcileAndEnrichPastThread(entry, thread)
	}
	if projection.projects {
		thread = annotateThreadProject(thread)
	}
	return thread, nil
}

func pastEntryDelegateStatus(ctx context.Context, entry hubcore.PastEntry, meta schema.SessionMeta) ([]agent.DelegateStatusInfo, []string, error) {
	row := entry.Row()
	sessionID := strings.TrimSpace(row.ID)
	if schema.ValidateSessionID(sessionID) != nil {
		return nil, nil, nil //nolint:nilerr // malformed stored metadata has no safe delegate projection; the thread itself remains readable
	}
	rootID := strings.TrimSpace(row.JobTreeRootSessionID)
	if rootID == "" {
		rootID = sessionID
	}
	if schema.ValidateSessionID(rootID) != nil {
		return nil, nil, nil //nolint:nilerr // malformed stored metadata has no safe delegate projection; the thread itself remains readable
	}
	path := schema.SessionDelegateJournalPath(entry.StateDir, rootID)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	return agent.LoadSessionDelegateStatus(ctx, entry.StateDir, sessionID, meta)
}

// persistedTaskAggregate returns a task count only when the session has a
// persisted task file. TaskStore.Load treats a missing file as an empty store,
// which is correct for evener/tasks/list but would turn an unsupported or old
// session into a false authoritative zero in a thread snapshot. Check presence
// first, then reuse TaskStore.Load and View for the actual data semantics.
func persistedTaskAggregate(stateDir, sessionID string) *appwire.TaskAggregate {
	path := filepath.Join(stateDir, "tasks", sessionID+".json")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	tasks := taskpkg.NewTaskStore(stateDir, sessionID)
	if err := tasks.Load(); err != nil {
		return nil
	}
	summary := taskpkg.Summarize(tasks.View())
	aggregate := &appwire.TaskAggregate{
		Total:     summary.Total,
		Done:      summary.Done,
		Cancelled: summary.Cancelled,
		Remaining: summary.Remaining,
	}
	if summary.Current != nil {
		aggregate.Current = &appwire.TaskSummary{ID: summary.Current.ID, Description: summary.Current.Description}
	}
	return aggregate
}

func persistedGoalState(goal *schema.GoalSnapshot) *appwire.GoalState {
	if goal == nil {
		return nil
	}
	return &appwire.GoalState{Objective: goal.Objective, Status: goal.Status, Iterations: goal.Iterations}
}

// persistedSessionURLs projects a past session's stored shared-notes URL list
// onto the wire, mirroring persistedGoalState's stored-state rule: nil/empty
// stored state reads as an absent list, never as an invented empty one. The
// copy keeps the past index's SessionMeta from aliasing the served snapshot
// (appwire/clone.go's URL-slice deep copy covers the live clone path; this
// covers the past projection path, which builds its own thread).
func persistedSessionURLs(urls []schema.SessionURL) []appwire.SessionURL {
	if len(urls) == 0 {
		return nil
	}
	out := make([]appwire.SessionURL, 0, len(urls))
	for _, u := range urls {
		// The hub's metadata can predate the write-path strip, and this payload
		// is printed by the TUI, so the projected values are sanitized here.
		out = append(out, appwire.SessionURL{
			ID:      agent.SanitizeURLValueForDisplay(u.ID),
			URL:     agent.SanitizeURLValueForDisplay(u.URL),
			Label:   agent.SanitizeNoteTextForDisplay(u.Label),
			AddedBy: u.AddedBy,
			AddedAt: u.AddedAt,
		})
	}
	return out
}

// pastTranscriptCache memoizes saved-transcript parsing by file identity. Past
// transcripts are immutable, so lazy paging back through one (a fresh
// thread/turns/list file read per page) reuses one parse instead of re-reading
// the whole transcript each page.
var pastTranscriptCache = apptranscript.NewTurnCache()

// stampDerivedTotals fills in a session token total the meta does not carry,
// and the session's failed-tool-call count, by scanning the session's own span
// of its FULL transcript ONCE.
//
// In agent/internal/conversation/branch/fork.go, writeChildWithConfig builds
// the child SessionMeta without CumulativeUsage. Every fork child therefore
// arrives with the field unset, and evener.usage and
// evener.cost both empty. The client can then only sum the turns it happens to
// hold, which it must honestly label "tokens (loaded turns)". The transcript
// records per-turn usage regardless, so summing it recovers the full-session
// figure — and because it reads the whole file rather than the loaded window,
// the total does not shrink with thread/read's turnLimit.
//
// The failure count is derived server-side because the client cannot derive it
// honestly. A windowed thread/read hands the client a suffix of the session —
// measured at about 47% of a long real session's document at load (kata hw2n) —
// and a count over that suffix is a partial figure wearing a full-session
// label. For failures that is worse than saying nothing: the harm the count
// exists to fix is a reader concluding a run was clean because they had not yet
// scrolled to the failure, and a "0 failed" computed from the loaded window
// states exactly that conclusion in the session's own chrome.
//
// A fork child's transcript OPENS with a verbatim copy of the parent's prefix,
// whose tokens the PARENT spent and whose failures the PARENT made.
// DivergenceTurn marks where the child's own history begins, and only that span
// counts toward either figure: charging the parent's spend or failures to the
// child would be fabrication.
//
// A present usage total is left alone: it is the daemon's own running count, and
// re-deriving would invite a second, disagreeing figure (the failure count is
// still owed, so that case scans for failures alone).
//
// Applied only on the single-thread read paths. pastEntryThread also runs once
// per entry on the thread-list and transcript-target sweeps, where a scan per
// session would cost a read of every transcript in the state dir.
//
// A read error (a legacy format_version 1 transcript, a missing file) leaves
// both figures absent. "Unknown" is the honest report, the client already
// renders an absent total as nothing rather than "↑0 ↓0" and an absent count as
// nothing rather than "clean", and a missing figure is no reason to fail the
// whole thread projection.
func stampDerivedTotals(cfg hubcore.WebConfig, entry hubcore.PastEntry, meta schema.SessionMeta, thread appwire.Thread) appwire.Thread {
	return stampDerivedTotalsWith(cfg, entry, meta, thread, nil)
}

// pastDerivedTotalsScan is the transcript-scan fallback for a read that holds no
// index, or an index that cannot answer the totals. A package variable so a test
// can prove a read against a current sidecar does not scan at all.
var pastDerivedTotalsScan = func(path string, fromEntryOrdinal int) (*appwire.EvenerUsage, int, error) {
	return pastTranscriptCache.DerivedTotalsFromFile(path, transcript.DefaultMaxLineBytes, fromEntryOrdinal)
}

// stampDerivedTotalsWith stamps a past thread's token total and failed-tool-call
// count. When derived is non-nil the index answered them and no transcript scan
// runs; the precedence is the one the scan path has always held — a meta
// cumulative usage wins over a derived one, and the failure count is always
// stamped. With no derived answer it falls back to the transcript scan exactly
// as before. The meta (and its divergence cut) is the revision the calling read
// already decoded, so every figure answers the same revision.
func stampDerivedTotalsWith(cfg hubcore.WebConfig, entry hubcore.PastEntry, meta schema.SessionMeta, thread appwire.Thread, derived *pastDerivedTotals) appwire.Thread {
	if derived != nil {
		return stampTotals(cfg, entry, thread, derived.usage, derived.failures)
	}
	if thread.Evener.Usage != nil {
		return stampDerivedFailureCount(entry, meta, thread)
	}
	total, failures, err := pastDerivedTotalsScan(pastTranscriptPath(entry), meta.DivergenceTurn)
	if err != nil {
		return thread
	}
	return stampTotals(cfg, entry, thread, total, failures)
}

// stampTotals stamps a derived token total and failure count under the
// precedence the scan path has always held: the meta cumulative usage wins, so
// a derived usage fills in only when it is absent, while the failure count is
// always stamped.
func stampTotals(cfg hubcore.WebConfig, entry hubcore.PastEntry, thread appwire.Thread, total *appwire.EvenerUsage, failures int) appwire.Thread {
	if thread.Evener.Usage == nil && total != nil {
		thread.Evener.Usage = total
		thread.Evener.Cost = appwire.EstimateCost(pastEntryCost(cfg, entry), total)
	}
	thread.Evener.FailedToolCalls = &failures
	return thread
}

// stampDerivedFailureCount is stampDerivedTotals's failure-only half, for a
// thread whose usage total the meta already carried: it scans the session's own
// span for the failure count alone. The full rationale — why the count is
// derived server-side, the divergence cut, error-means-absent — is stamped above
// stampDerivedTotals.
func stampDerivedFailureCount(entry hubcore.PastEntry, meta schema.SessionMeta, thread appwire.Thread) appwire.Thread {
	count, err := pastTranscriptCache.FailedToolCallsFromFile(pastTranscriptPath(entry), transcript.DefaultMaxLineBytes, meta.DivergenceTurn)
	if err != nil {
		return thread
	}
	thread.Evener.FailedToolCalls = &count
	return thread
}

// pastTranscriptPath is where a saved session's transcript lives.
func pastTranscriptPath(entry hubcore.PastEntry) string {
	return schema.SessionTranscriptPath(entry.StateDir, entry.Row().ID)
}

// computePastEntryTurns projects a saved session's whole transcript into full
// wire turns.
func computePastEntryTurns(cfg hubcore.WebConfig, entry hubcore.PastEntry) ([]appwire.Turn, error) {
	transcriptPath := pastTranscriptPath(entry)
	reg := apptranscript.NewToolCallRegistry()
	projection, err := apptranscript.ItemTurnProjectionFromFile(transcriptPath, transcript.DefaultMaxLineBytes, apptranscript.SettlingUnpaired(reg, func(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
		return appItemsFromReplayTurn(turnID, entryIndex, turn, reg)
	}))
	if err != nil {
		return nil, err
	}
	turns := projection.Turns
	// Flush unpaired communicates the way the server's full read does
	// (server/appwire_turns.go): a session whose last assistant turn issues a
	// communicate call with no paired result turn must render the trailing
	// agentMessage. The paged read (pastEntryLatestItems) flushes internally via
	// the item-window path; the full read must flush explicitly so both agree.
	apptranscript.FlushUnpairedCommunicates(&turns, reg)
	stampSessionImageURLs(entry.Row().ID, turns)
	// ItemTurnProjectionFromFile only has the per-round usage persisted in the
	// transcript; it doesn't know the session's instance and model, so the cost
	// estimate is stamped here as a post-pass against the row those resolve to.
	stampPastTurnCosts(pastEntryCost(cfg, entry), turns)
	return turns, nil
}

// This function is intentionally behind a package variable, like
// discoverPastThreadSkillCatalog above, so tests can observe (and pin the
// absence of) the O(transcript) projection on read paths that must not pay it.
var pastEntryTurns = computePastEntryTurns

// decodeTranscriptTurn reads one saved transcript line into the turn the daemon
// wrote, using the daemon's own type. It is the hub's only entry point from
// transcript bytes to a turn, so every field schema.Turn carries reaches the
// reload path by construction (kata kq8c).
func decodeTranscriptTurn(raw json.RawMessage) (schema.Turn, bool) {
	var entryRec transcript.Entry
	if err := json.Unmarshal(raw, &entryRec); err != nil {
		return schema.Turn{}, false
	}
	return entryRec.Turn, true
}

func stampPastTurnCosts(cost *registry.Cost, turns []appwire.Turn) {
	for i := range turns {
		if turns[i].Usage != nil {
			turns[i].Cost = appwire.EstimateCost(cost, turns[i].Usage)
		}
	}
}

func reconcileAndEnrichPastThread(entry hubcore.PastEntry, thread appwire.Thread) appwire.Thread {
	return enrichThreadFileBackedOutputImages(thread)
}

func appItemsFromReplayTurn(turnID string, turnIndex int, turn schema.Turn, reg *apptranscript.ToolCallRegistry) []appwire.ThreadItem {
	// The replay must list the same items as the index, so it projects under
	// the transcript read model's entry rules: a new-format entry shows its
	// COMMUNICATE delivery and NOTICE, hides its status records, and a fold copy
	// projects nothing. ProjectTurn is the legacy projector and renders none of
	// those (#6819).
	items, _ := apptranscript.ProjectEntryParts(turnID, turnIndex, turn, reg, apptranscript.AddressedImageProjector, apptranscript.ToolResultOutputImages)
	return items
}

func enrichThreadFileBackedOutputImages(thread appwire.Thread) appwire.Thread {
	sessionID := strings.TrimSpace(thread.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(thread.ID)
	}
	cwd := strings.TrimSpace(thread.CWD)
	if sessionID == "" || cwd == "" || len(thread.Turns) == 0 {
		return thread
	}
	argsByCallID := map[string]string{}
	for ti := range thread.Turns {
		for ii := range thread.Turns[ti].Items {
			item := thread.Turns[ti].Items[ii]
			if item.Type != "commandExecution" {
				continue
			}
			if item.CallID != "" && item.ArgumentsJSON != "" {
				argsByCallID[item.CallID] = item.ArgumentsJSON
			}
			if clearNonProducingOutlineImagePaths(&item) {
				thread.Turns[ti].Items[ii] = item
			}
			if item.Status != appwire.TurnStatusCompleted {
				continue
			}
			argsJSON := item.ArgumentsJSON
			if argsJSON == "" && item.CallID != "" {
				argsJSON = argsByCallID[item.CallID]
			}
			fileBacked := outputImagesForOutlineItem(sessionID, cwd, item.ToolName, argsJSON, item.Output, item.OutlineMeta)
			if len(fileBacked) == 0 {
				continue
			}
			item.OutputImages = appendOutputImagesUnique(item.OutputImages, fileBacked)
			thread.Turns[ti].Items[ii] = item
		}
	}
	return thread
}

func appendOutputImagesUnique(existing, extra []appwire.OutputImage) []appwire.OutputImage {
	if len(extra) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(extra))
	for _, img := range existing {
		key := outputImageDescriptorKey(img)
		if key == "" {
			continue
		}
		seen[key] = struct{}{}
	}
	out := existing
	for _, img := range extra {
		key := outputImageDescriptorKey(img)
		if key != "" {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
		}
		out = append(out, img)
	}
	return out
}

// outputImageDescriptorKey prefers SHA over URL: two descriptors for the same
// content can legitimately carry different URLs (a past-thread read's
// sha-addressed /s/.../images/ route vs. the file-backed mechanism's
// /doc/image?... route for the same call, e.g. a read_file image - kata
// 1nr4), and SHA is the real content identity there, not the route that
// happened to serve it. Falls back to URL, then Path, for a descriptor that
// carries no SHA at all.
func outputImageDescriptorKey(img appwire.OutputImage) string {
	if img.SHA != "" {
		return "sha:" + img.SHA
	}
	if img.URL != "" {
		return img.URL
	}
	if img.Path != "" {
		return "path:" + img.Path
	}
	return ""
}

// applyThreadResumeRequirement projects the hub-owned action fence on both
// saved snapshots and daemons started by another controller.
func applyThreadResumeRequirement(ctx context.Context, cfg hubcore.WebConfig, ref, threadID string, thread appwire.Thread) appwire.Thread {
	recovery := sessionRecoveryState(cfg, ref, threadID)
	if recovery.ResumeRequired || recovery.Stopping > 0 || sessionConnectionRecoveryError(ctx, cfg, ref, threadID) != nil {
		thread.Evener.ResumeRequired = true
		thread.Evener.Capabilities.Send = false
		thread.Evener.ResumeOnlyFoldable = resumeOnlyFoldable(ctx, cfg, ref, threadID)
	}
	return thread
}

// resumeOnlyFoldable reports whether a turn/start on this connection would be
// admitted under the resume-only carve-out - the shape
// sessionAdmitsResumeRequired admits for a request, read without one: the
// requirement is set, no Stop is draining, the exit is confirmed, the
// connection fence does not apply, and no incompatible-protocol daemon refuses
// the turn/start outright.
func resumeOnlyFoldable(ctx context.Context, cfg hubcore.WebConfig, ref, threadID string) bool {
	state := sessionRecoveryState(cfg, ref, threadID)
	if !state.ResumeRequired || state.Stopping > 0 || !state.ExitConfirmed {
		return false
	}
	// A daemon on an incompatible protocol refuses every turn/start
	// (daemonRestartRequiredError), so the bit must not claim otherwise. The
	// caller's restart-required override runs after this overlay, so the
	// question is asked here rather than read off the status stamped later.
	if _, required, err := restartRequiredDaemon(ctx, cfg, ref, threadID); err != nil || required {
		return false
	}
	return sessionConnectionRecoveryError(ctx, cfg, ref, threadID) == nil
}
