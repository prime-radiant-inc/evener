package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

func registerArchiveHandler(server *appserver.Server, cfg hubcore.WebConfig, sources *appsource.Registry, navigation func() *NavigationService) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerArchiveSet, func(ctx context.Context, params appwire.ArchiveParams) (appwire.ArchiveResponse, error) {
		return archiveSet(ctx, cfg, sources, navigation(), params)
	})
}

func archiveSet(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, navigation *NavigationService, params appwire.ArchiveParams) (appwire.ArchiveResponse, error) {
	switch params.Kind {
	case appwire.ArchiveTargetSession, appwire.ArchiveTargetProject:
	default:
		return appwire.ArchiveResponse{}, appwire.InvalidParams(`kind must be "session" or "project"`)
	}
	if params.ID == "" {
		return appwire.ArchiveResponse{}, appwire.InvalidParams("id is required")
	}
	// The owning source qualifies a project decision: two hosts' projects share
	// a project ID (and often a path), so keying by (source, id) keeps their
	// archive decisions distinct. A session's ID is already its host-qualified
	// ref, so it stays unqualified — but it is normalized to the identity its
	// row is read under: a remote row's canonical ref is kept as sent, while a
	// "local:thread" ref collapses to the bare session ID the controller's rows
	// (and every existing local decision) use.
	projectSource := ""
	decisionID := params.ID
	if params.Kind == appwire.ArchiveTargetProject {
		if params.ID == "no-project" {
			return appwire.ArchiveResponse{}, appwire.InvalidParams("no-project is not a local project")
		}
		if err := identifier.ValidateProjectID(params.ID); err != nil {
			return appwire.ArchiveResponse{}, appwire.InvalidParams("invalid project ID: " + err.Error())
		}
		projectSource = hubcore.NormalizeDecisionSource(params.Source)
		if err := validateDecisionSource(cfg, projectSource); err != nil {
			return appwire.ArchiveResponse{}, err
		}
		if projectSource == "" {
			if params.WorkingDir == "" {
				return appwire.ArchiveResponse{}, appwire.InvalidParams("workingDir is required for project archive")
			}
			project, err := identifier.ResolveProject(params.WorkingDir)
			if err != nil {
				return appwire.ArchiveResponse{}, appwire.InvalidParams("resolve project: " + err.Error())
			}
			if project.ID != params.ID {
				return appwire.ArchiveResponse{}, appwire.InvalidParams("project ID does not match workingDir")
			}
		} else if err := validateHostProjectArchive(cfg, projectSource, params.ID, params.WorkingDir); err != nil {
			return appwire.ArchiveResponse{}, err
		}
	} else {
		// A session's ID is already its host-qualified ref, so the session
		// decision is keyed on the controller source. A non-local source here
		// would address a row no read path consults; reject it instead of
		// silently persisting an inert decision.
		if sessionSource := hubcore.NormalizeDecisionSource(params.Source); sessionSource != "" {
			return appwire.ArchiveResponse{}, appwire.InvalidParams("source is not supported for session archive")
		}
		decisionID = hubcore.NormalizeDecisionSessionID(params.ID)
	}
	if cfg.Archive == nil {
		return appwire.ArchiveResponse{}, appwire.InternalError("archive store not configured")
	}
	// persistNudge lands the durable decision and, once it persisted, pushes
	// a session decision to that session's resident daemon: the decision is
	// the durable fact, the daemon deadline beneath it best-effort.
	persistNudge := func() error {
		if err := cfg.Archive.Set(projectSource, string(params.Kind), decisionID, params.Archived, time.Now()); err != nil {
			return appwire.InternalError("archive store error: " + err.Error())
		}
		if params.Kind == appwire.ArchiveTargetSession {
			nudgeResidentDaemonIdleTimeout(ctx, cfg, sources, decisionID, params.Archived)
		}
		return nil
	}
	if params.Kind == appwire.ArchiveTargetSession && cfg.ResumeLocks != nil {
		// The session lock covers exactly the durable write and its daemon
		// nudge: requests on different connections run handlers concurrently,
		// and two archive toggles racing on one session must land their nudges
		// in the order the decisions persisted, so the last durable decision is
		// also the last deadline the daemon applied. The navigation refresh and
		// attention poke below run outside it, so a wedged nudge delays only
		// this session's decisions and fences, never the tree rebuild.
		lock := cfg.ResumeLocks.For(decisionID)
		if err := lock.LockContext(ctx); err != nil {
			return appwire.ArchiveResponse{}, err
		}
		err := persistNudge()
		lock.Unlock()
		if err != nil {
			return appwire.ArchiveResponse{}, err
		}
	} else if err := persistNudge(); err != nil {
		return appwire.ArchiveResponse{}, err
	}
	// The reconcile removes the newly archived sessions' scratch off the request
	// path, and leaves a session whose daemon still runs until that daemon exits.
	if params.Archived && cfg.ScratchReconcile != nil {
		cfg.ScratchReconcile()
	}

	// The store hook already armed the rebuild. The receipt may join that
	// build or publish first, so both use the same session placement rule.
	hint := navigationChangeHint{SessionArchive: params.Kind == appwire.ArchiveTargetSession}
	hint.AllLoadedProjects = hint.SessionArchive && !navigation.hasSessionProject(decisionID)
	navigationMutation, err := commitNavigationChange(ctx, cfg, navigation, true, hint)
	if err != nil {
		return appwire.ArchiveResponse{}, err
	}
	return appwire.ArchiveResponse{OK: true, Navigation: navigationMutation, NavigationDeferred: navigationMutation.Deferred}, nil
}

// archivedSessionIdleTimeout is the automatic idle-retirement deadline the Hub
// pushes to a resident daemon when its session is archived.
const archivedSessionIdleTimeout = time.Minute

// archivedDaemonNudgeTimeout bounds the best-effort idle-deadline nudge so a
// wedged daemon cannot hang the archive response behind an unanswered loopback
// RPC. It is a wedge bound for an unresponsive peer, never the mechanism: the
// dial + initialize + set sequence completes in single-digit milliseconds on
// any healthy daemon.
var archivedDaemonNudgeTimeout = 5 * time.Second

// archiveDecisionDaemon is the live daemon an archive decision on sessionID is
// about. A row keeps the ID of the session that opened its conversation, so that
// is the daemon serving the conversation, whichever session answers for it now.
// One whose session was replaced since is not: it still claims the conversation
// while it ends. A decision on a replacement's own ID is about the daemon that
// serves that session.
func archiveDecisionDaemon(cfg hubcore.WebConfig, sessionID string) (hubcore.LiveEntry, bool) {
	for _, entry := range cfg.Roster.Listing() {
		if entry.Crashed {
			continue
		}
		served := cmp.Or(entry.SessionID, entry.Entry.SessionID, entry.ThreadID)
		about := served == sessionID
		if localSpawnWorkspaceRef(entry.Entry) == localAppRef(sessionID) {
			about = cfg.Past == nil || cfg.Past.CurrentSession(served) == served
		}
		if about {
			return hubcore.CloneLiveEntry(entry), true
		}
	}
	return hubcore.LiveEntry{}, false
}

// nudgeResidentDaemonIdleTimeout pushes a session archive decision to its
// resident daemon as a deadline change: archiving shortens the
// daemon's automatic idle retirement to archivedSessionIdleTimeout (an idle
// daemon stops within a minute; a busy one retires once its work settles), and
// unarchiving restores the Hub's configured timeout. Deliberately silent and
// best-effort: no resident daemon (the common archived session), an
// older-protocol peer, or a raced exit all leave the daemon on its configured
// deadline — which the resident list already publishes — and none of them may
// fail the archive decision itself. Reading the roster's published snapshot
// (not refreshing it) keeps this action from probing any daemon, exactly like
// the resident list it complements.
func nudgeResidentDaemonIdleTimeout(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, sessionID string, archived bool) {
	if cfg.Roster == nil || sources == nil || sessionID == "" {
		return
	}
	entry, ok := archiveDecisionDaemon(cfg, sessionID)
	if ok {
		applyDaemonIdlePolicy(ctx, cfg, sources, entry.Entry, archived)
	}
}

func applyDaemonIdlePolicy(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, entry rendezvous.Entry, archived bool) {
	if entry.Protocol != appwire.ProtocolVersion || entry.Endpoint == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, archivedDaemonNudgeTimeout)
	defer cancel()
	local, err := spawnedLocalDaemonSource(sources)
	if err != nil {
		return
	}
	timeout := cfg.DaemonIdleTimeout
	if archived {
		// The archived deadline is an upper bound, never an extension: a Hub
		// configured with a shorter idle timeout must not have its daemon's
		// retirement DELAYED by archiving. A disabled (zero) configuration
		// still shortens — the explicit archive decision outlives a Hub-wide
		// automatic-retirement disable.
		timeout = archivedSessionIdleTimeout
		if cfg.DaemonIdleTimeout > 0 && cfg.DaemonIdleTimeout < archivedSessionIdleTimeout {
			timeout = cfg.DaemonIdleTimeout
		}
	}
	_, _ = local.SetDaemonIdleTimeoutAtEntry(ctx, entry, appwire.DaemonIdleTimeoutSetParams{
		Identity:      daemonIdentity(entry),
		TimeoutMillis: appwire.DurationMillis(timeout),
		Archived:      archived,
	})
}

// validateHostProjectArchive cross-checks a non-local project archive against
// the identity the remote hub already reported for its row. The controller
// never resolves the host path against its own filesystem: params.WorkingDir is
// optional and, when present, must agree with the path the host reported for
// that project ID. A cold or absent remote cache has no reported rows to
// compare, so the ID's syntax is the only check — the (source, id) store key,
// not a controller-side resolution, is what makes the action unambiguous.
func validateHostProjectArchive(cfg hubcore.WebConfig, source, id, workingDir string) error {
	if cfg.RemoteThreadCache == nil {
		return nil
	}
	for _, thread := range cfg.RemoteThreadCache.Get() {
		if thread.Source != source {
			continue
		}
		if thread.ProjectID == id {
			if workingDir != "" && thread.ProjectPath != "" && thread.ProjectPath != workingDir {
				return appwire.InvalidParams("project ID does not match workingDir")
			}
			return nil
		}
		if workingDir != "" && thread.ProjectPath == workingDir {
			return appwire.InvalidParams("project ID does not match workingDir")
		}
	}
	return nil
}

// validateDecisionSource rejects a non-empty (already normalized) source that
// does not name a registered remote source. Without this check a typo or
// whitespace variant would persist a successful but permanently inert decision
// row: no read path ever addresses the misspelled source.
//
// A configured host is only a registered source when the hub wired a remote
// client — newHubSourceRegistry skips cfg.RemoteHosts entirely when
// RemoteHostClient is nil — so accepting its name here would persist a decision
// that no source, and no navigation row, can ever address.
// errUnknownDecisionSource refuses a decision naming a source this hub does
// not register.
var errUnknownDecisionSource = errors.New("unknown source")

func validateDecisionSource(cfg hubcore.WebConfig, source string) error {
	if source == "" {
		return nil
	}
	if cfg.RemoteHostClient == nil {
		return hubcore.InvalidParamsFor(fmt.Errorf("%w: %s", errUnknownDecisionSource, source))
	}
	// The live registry is the authority for hosts that exist past boot: it
	// carries every host the management surface added at runtime, so an
	// archive or favorite decision may name a UI-added host. The configured
	// entries stay accepted alongside it, so without a registry (tests,
	// embedders), or for a name only the config carries, the configured set
	// decides — remoteHostKnown (app_threadlist.go) is the one membership
	// rule this and the fan-out's remote gates share.
	if !remoteHostKnown(cfg, source) {
		return hubcore.InvalidParamsFor(fmt.Errorf("%w: %s", errUnknownDecisionSource, source))
	}
	return nil
}
