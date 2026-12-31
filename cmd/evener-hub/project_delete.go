package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/htmlapps"
	agentsandbox "primeradiant.com/evener/agent/sandbox"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

type projectDeleteSkip = appwire.ProjectDeleteSkip

const childNotRemoved = "a child target was not removed"

func (s *WebServer) projectDeleteResult(ctx context.Context, deleted []string, skipped []projectDeleteSkip, changed bool, project string) (appwire.ProjectDeleteResponse, error) {
	navigation := s.emptyNavigationMutation()
	if changed {
		hint := navigationChangeHint{Projects: []string{project}}
		navigation = s.navigationAfterDeletion(ctx, hint)
	}
	return appwire.ProjectDeleteResponse{
		Deleted:    append([]string{}, deleted...),
		Skipped:    append([]projectDeleteSkip{}, skipped...),
		Navigation: navigation,
	}, nil
}

// Roster and navigation refreshes do not undo committed artifact removal.
// Keep discovery errors visible in the roster and log stale projections while
// returning the durable deletion outcome to the caller.
func (s *WebServer) refreshRosterAfterDeletion(ctx context.Context) {
	if s.cfg.Roster != nil {
		if err := hubRosterRefresh(ctx, s.cfg.Roster); err != nil {
			hubLogFor(s.cfg).Info(fmt.Sprintf("deletion completed with stale roster: %v", err))
		}
	}
}

func (s *WebServer) navigationAfterDeletion(ctx context.Context, hint navigationChangeHint) hubapi.NavigationMutation {
	navigation, err := s.navigation.Refresh(ctx, hint)
	if err != nil {
		hubLogFor(s.cfg).Info(fmt.Sprintf("deletion completed with stale navigation: %v", err))
		return s.emptyNavigationMutation()
	}
	return navigation
}

var (
	removeProjectSessionFile = os.Remove
	removeProjectSessionDir  = os.RemoveAll
	// removeProjectSessionRendezvousEntry deletes one matched session's
	// rendezvous file only while it still carries the exact identity that was
	// just read. Deleting by PID alone would destroy a live replacement's entry
	// if that PID were reused (or a respawn raced a slow exit) between the list
	// and the unlink, permanently losing Hub discovery for the replacement.
	removeProjectSessionRendezvousEntry = rendezvous.RemoveIfOwned
	rebuildProjectDeletionPast          = func(past *hubcore.PastIndex) (bool, error) { return past.Rebuild() }
	// projectSessionLive is the deletion-safety liveness predicate (kata
	// 8at6): a retained crash marker (LiveEntry.Crashed=true, written by
	// hubcore.Roster.Refresh only once a daemon's PID is confirmed gone) is
	// historical error state, not a live daemon, and must not block deletion.
	// Confirmed live daemons and unresolved live-process claims block it;
	// a failed first probe cannot authorize deletion. Used at both the
	// whole-project entry preflight and the per-session ownership re-check
	// below, so the TOCTOU protection applies the same rule at both sites.
	projectSessionLive = func(roster *hubcore.Roster, id string) bool {
		if unconfirmedDaemonForThread(roster, id) {
			return true
		}
		_, live := liveDaemonForThread(roster, id)
		return live
	}
)

// projectSessionOwnership checks direct ownership and persisted delegate
// ancestry. Independent forks do not inherit their ancestor's live ownership.
func projectSessionOwnership(ctx context.Context, cfg hubcore.WebConfig, id string) (bool, error) {
	if cfg.Roster == nil {
		return false, nil
	}
	if projectSessionLive(cfg.Roster, id) {
		return true, nil
	}
	// A claimed launch is restoring this session but has not registered yet.
	// Deletion must wait for it: removing the files under a restoring child
	// would let it publish into a project that no longer exists.
	if cfg.ResumeLocks != nil && cfg.ResumeLocks.HasPendingLaunch(id) {
		return true, nil
	}
	owner, _, err := lookupDaemonOwner(ctx, cfg, "", id, true)
	if err != nil {
		// A hosted ACP child that crashed before writing its metadata has no
		// meta.json for the ancestry walk to read. Its root's committed
		// delegate journal is the ownership evidence instead, provided neither
		// the child nor that root is held by any daemon.
		if _, ok, metaLessErr := metaLessACPChildStateDir(ctx, cfg, id); metaLessErr == nil && ok {
			return false, nil
		}
	}
	return owner.SessionID != "" || owner.ThreadID != "", err
}

// projectDelete removes every session file under a project and scrubs only the
// decision rows for artifacts it removed. It validates both the project key
// and working directory and refuses the whole operation when anything is live
// at entry.
func (s *WebServer) projectDelete(ctx context.Context, params appwire.ProjectDeleteParams) (appwire.ProjectDeleteResponse, error) {
	if params.Key == "" || params.WorkingDir == "" {
		return appwire.ProjectDeleteResponse{}, appwire.InvalidParams("key and workingDir are required")
	}
	// Deletion is local-only: v1 has no remote deletion, and this handler only
	// ever removes the controller's own sessions. A request that names a host is
	// refused before any resolution or removal — a remote row must never be
	// answered with a controller-local delete, and a remote project that merely
	// shares an ID or path with a local one must not take the local project's
	// sessions with it. "local" (and an absent field) is the controller's own
	// source, the same normalization archive and favorite use.
	if source := hubcore.NormalizeDecisionSource(params.Source); source != "" {
		if err := validateDecisionSource(s.cfg, source); err != nil {
			return appwire.ProjectDeleteResponse{}, err
		}
		return appwire.ProjectDeleteResponse{}, appwire.InvalidParams("project delete is local-only; " + source + " is not this hub")
	}
	if params.Key == "no-project" {
		return appwire.ProjectDeleteResponse{}, appwire.InvalidParams("no-project is not a local project")
	}
	if err := identifier.ValidateProjectID(params.Key); err != nil {
		return appwire.ProjectDeleteResponse{}, appwire.InvalidParams("invalid project ID: " + err.Error())
	}
	project, err := identifier.ResolveProject(params.WorkingDir)
	if err != nil {
		return appwire.ProjectDeleteResponse{}, appwire.InvalidParams("resolve project: " + err.Error())
	}
	if project.ID != params.Key {
		return appwire.ProjectDeleteResponse{}, appwire.InvalidParams("project ID does not match workingDir")
	}
	if s.cfg.Past == nil {
		return appwire.ProjectDeleteResponse{}, appwire.InternalError("past index not configured")
	}
	if s.deletionStoreErr != nil {
		return appwire.ProjectDeleteResponse{}, appwire.InternalError("load deletion state: " + s.deletionStoreErr.Error())
	}
resolve:
	if record, ok := s.cfg.DeletionStore.DeletingProject(project.ID); ok {
		releaseOwnership, ownerErr := s.acquireProjectDeletionOwnership(ctx, record, nil)
		if ownerErr != nil {
			// Cancellation while acquiring a later target is not a skipped
			// target: the resume never ran, so it must not be reported as a
			// successful deletion outcome.
			if err := ctx.Err(); err != nil {
				return appwire.ProjectDeleteResponse{}, err
			}
			return s.projectDeleteResult(ctx, []string{}, []projectDeleteSkip{ownershipSkip(ownerErr.ThreadID, ownerErr)}, false, project.ID)
		}
		defer func() {
			if releaseOwnership != nil {
				releaseOwnership()
			}
		}()
		// Ownership is held but the request may have been abandoned while it
		// waited; fail before the destructive cleanup, as the fresh path and
		// sessionDelete already do.
		if err := ctx.Err(); err != nil {
			return appwire.ProjectDeleteResponse{}, err
		}
		result := s.cleanupProjectDeletion(ctx, record, nil)
		if len(result.DecisionErrors) > 0 {
			return appwire.ProjectDeleteResponse{}, appwire.InternalError(strings.Join(result.DecisionErrors, "; "))
		}
		releaseOwnership()
		releaseOwnership = nil
		return s.projectDeleteResult(ctx, result.Deleted, result.Skipped, len(result.Deleted) > 0, project.ID)
	}
	// The request is validated against the project's own facts, not a full
	// tree: the working directory resolved to the requested key above, and the
	// remote threads say whether a host shares the project (round-2 A11: never
	// invert the lossy slug on a destructive path).
	//
	// A merged project — the controller's own rows plus a host's under one
	// repository — is not deletable here. The rail refuses it before the
	// confirmation dialog opens, and the wire must refuse it too: a request
	// that named no source would otherwise remove the controller's sessions of
	// a project a host also holds, leaving one project half-deleted and the UI
	// and the API disagreeing about the same row. Which hosts share the row is
	// decided below, after the controller's sessions of the project are known.

	// Resolve every distinct candidate path before deleting anything. This uses
	// the same canonical identity map as tree building, but fails closed on any
	// resolution error other than a path that no longer exists. A missing home
	// resolves to no project and is attributed to the project state directory
	// that holds it, so one stale path cannot block deletion.
	all := s.cfg.Past.All()
	metas := make([]schema.SessionMeta, 0, len(all))
	for _, e := range all {
		metas = append(metas, e.Row().Meta())
	}
	projects, err := hubcore.ResolveProjectMapSkippingMissing(metas, nil)
	if err != nil {
		return appwire.ProjectDeleteResponse{}, appwire.InternalError("resolve project membership: " + err.Error())
	}
	entries, err := projectDeleteEntries(ctx, all, func(e hubcore.PastEntry) bool {
		project, ok := pastEntryProject(e, projects)
		return ok && project.ID == params.Key
	})
	if err != nil {
		return appwire.ProjectDeleteResponse{}, appwire.InternalError("expand project deletion set: " + err.Error())
	}
	hosts, err := s.remoteProjectHosts(ctx, project)
	if err != nil {
		return appwire.ProjectDeleteResponse{}, appwire.InternalError("decide project ownership: " + err.Error())
	}
	if len(hosts) > 0 {
		return appwire.ProjectDeleteResponse{}, appwire.InvalidParams(
			"project delete is local-only; this project also belongs to " + strings.Join(hosts, ", "))
	}

	// Whole-project fast path: refuse when anything is live at entry.
	if s.cfg.Roster != nil {
		if err := s.cfg.Roster.OwnershipError(); err != nil {
			return appwire.ProjectDeleteResponse{}, appwire.Unavailable(err.Error())
		}
		var liveNames []string
		for _, e := range entries {
			live, err := projectSessionOwnership(ctx, s.cfg, e.Row().ID)
			if err != nil {
				return appwire.ProjectDeleteResponse{}, appwire.Unavailable(err.Error())
			}
			if live {
				liveNames = append(liveNames, hubcore.ShortID(e.Row().ID))
			}
		}
		if len(liveNames) > 0 {
			return appwire.ProjectDeleteResponse{}, appwire.WireError{
				Code:    appwire.CodeConflict,
				Message: "project has live sessions",
				Data: appwire.ProjectDeleteConflictData{
					ErrorData: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorConflict},
					Live:      liveNames,
				},
			}
		}
	}

	if len(entries) == 0 {
		return s.projectDeleteResult(ctx, []string{}, []projectDeleteSkip{}, false, project.ID)
	}
	targets := make([]hubcore.DeletionTarget, 0, len(entries))
	stateDirs := make(map[string]string, len(entries))
	for _, entry := range entries {
		target := hubcore.DeletionTarget{
			Ref:      localAppRef(entry.Row().ID),
			ThreadID: entry.Row().ID,
		}
		if owner, ok := stateDirProjectID(entry.StateDir); ok && owner != project.ID {
			target.StateProjectID = owner
		}
		targets = append(targets, target)
		stateDirs[entry.Row().ID] = entry.StateDir
	}
	admissionFailures := make(map[string]*projectDeletionOwnershipError)
	releaseAdmission, waited, admissionErr := admitDeletion(ctx, stateDirs, admissionFailures)
	if admissionErr != nil {
		return appwire.ProjectDeleteResponse{}, admissionErr.Err
	}
	if waited {
		releaseAdmission()
		goto resolve
	}
	defer releaseAdmission()
	ownedTargets, skipped, releaseOwnership := s.acquireProjectDeletionCandidates(ctx, targets, stateDirs, admissionFailures)
	defer func() {
		if releaseOwnership != nil {
			releaseOwnership()
		}
	}()
	if len(skipped) > 0 && len(ownedTargets) > 0 {
		ownedTargets, skipped = deferSkippedChildOwners(entries, ownedTargets, skipped)
	}
	if err := ctx.Err(); err != nil {
		return appwire.ProjectDeleteResponse{}, err
	}
	if len(ownedTargets) == 0 {
		return s.projectDeleteResult(ctx, []string{}, skipped, false, project.ID)
	}

	record, err := s.cfg.DeletionStore.BeginProject(project.ID, ownedTargets, len(skipped) == 0)
	if err != nil {
		return appwire.ProjectDeleteResponse{}, appwire.InternalError("commit deletion fence: " + err.Error())
	}
	result := s.cleanupProjectDeletion(ctx, record, stateDirs)
	result.Skipped = append(skipped, result.Skipped...)
	if len(result.DecisionErrors) > 0 {
		return appwire.ProjectDeleteResponse{}, appwire.InternalError(strings.Join(result.DecisionErrors, "; "))
	}
	releaseOwnership()
	releaseOwnership = nil
	return s.projectDeleteResult(ctx, result.Deleted, result.Skipped, len(result.Deleted) > 0, project.ID)
}

// projectDeleteEntries is the set a project delete removes: every entry whose
// own working directory belongs to the project (inProject), plus every subagent
// reachable from one of those through parent or job-tree-root links at any
// depth, plus every session an ACP root's committed delegate journal owns. The
// reach keeps a subagent that ran from another directory (an isolated worktree,
// say) from being leaked; the own-directory rule keeps an orphan subagent whose
// parent is gone. The journal names a hosted child that crashed before writing
// its own metadata, which no index link can reach. Fork continuations are
// independent roots and are not followed: one that ran elsewhere belongs to
// that project.
func projectDeleteEntries(ctx context.Context, all []hubcore.PastEntry, inProject func(hubcore.PastEntry) bool) ([]hubcore.PastEntry, error) {
	subagentsUnder := make(map[string][]int)
	for i, e := range all {
		row := e.Row()
		if !row.IsSubagent {
			continue
		}
		for _, owner := range []string{row.ParentSessionID, row.JobTreeRootSessionID} {
			if owner != "" {
				subagentsUnder[owner] = append(subagentsUnder[owner], i)
			}
		}
	}
	selected := make(map[int]bool)
	var pending []int
	for i, e := range all {
		if inProject(e) {
			selected[i] = true
			pending = append(pending, i)
		}
	}
	for len(pending) > 0 {
		i := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, child := range subagentsUnder[all[i].Row().ID] {
			if !selected[child] {
				selected[child] = true
				pending = append(pending, child)
			}
		}
	}
	entries := make([]hubcore.PastEntry, 0, len(selected))
	for i, e := range all {
		if selected[i] {
			entries = append(entries, e)
		}
	}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		seen[entry.Row().ID] = true
	}
	for _, entry := range entries {
		row := entry.Row()
		if row.ACPHarness == "" || row.IsSubagent {
			continue
		}
		owned, err := agent.SessionOwnedDelegateIDs(ctx, entry.StateDir, row.ID)
		if err != nil {
			return nil, err
		}
		for _, childID := range owned {
			if seen[childID] {
				continue
			}
			seen[childID] = true
			child := schema.SessionMeta{ID: childID, ParentSessionID: row.ID}
			entries = append(entries, hubcore.NewPastEntryFromMeta(child, entry.StateDir))
		}
	}
	return entries, nil
}

// A skipped child never reaches cleanup. Keep its ACP owners out of the
// deletion fence too: their journals may be the only way to find it on retry.
func deferSkippedChildOwners(entries []hubcore.PastEntry, owned []hubcore.DeletionTarget, skipped []projectDeleteSkip) ([]hubcore.DeletionTarget, []projectDeleteSkip) {
	metas := make(map[string]schema.SessionMeta, len(entries))
	for _, entry := range entries {
		row := entry.Row()
		metas[row.ID] = row.Meta()
	}
	blocked := make(map[string]bool)
	for _, skip := range skipped {
		blockDeletionAncestors(metas, hubcore.DeletionRecord{}, skip.ID, blocked)
	}
	ready := owned[:0]
	for _, target := range owned {
		if blocked[target.ThreadID] {
			skipped = append(skipped, projectDeleteSkip{ID: target.ThreadID, Reason: childNotRemoved})
			continue
		}
		ready = append(ready, target)
	}
	return ready, skipped
}

// remoteProjectHosts names the hosts navigation lists among the owners of the
// row that holds the controller's sessions of project, sorted; the
// controller's own rows are not listed. The row is the one the tree groups
// those sessions into, coalesced within its catalog under the rail's response
// budget:
// a host's sessions join it only when they share its repository within that
// catalog. A clone of the repository that has aged into the archived catalog
// is a row of its own, and a delegate joins no row, so neither makes the
// controller's project shared. A host whose sessions in the same directory
// record another repository keep a row of their own as well. When the
// controller has no sessions in the project, a host's row of that directory
// is the project, whether the row is keyed by the directory or coalesced by
// repository with a clone of it elsewhere.
func (s *WebServer) remoteProjectHosts(ctx context.Context, project identifier.Project) ([]string, error) {
	snapshot := s.navigationSnapshot(ctx)
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, s.archiveDecisions(), snapshot.sessionProjects())
	// Rows coalesce under the same catalog budget the rail applies, so a
	// repository the rail keeps in separate rows is separate here too.
	fits := navigationProjectRowFitsCatalog
	active, err := navigationCoalesceRepositoryProjectsContext(ctx, tree.Projects, navigationResourceProjects, fits)
	if err != nil {
		return nil, err
	}
	archived, err := navigationCoalesceRepositoryProjectsContext(ctx, tree.ArchivedProjects, navigationResourceArchivedProjects, fits)
	if err != nil {
		return nil, err
	}
	rows := append(slices.Clone(active), archived...)
	var local, foreign []string
	held := false
	for _, row := range rows {
		if !namesProject(row, project) {
			continue
		}
		hosts := remoteProjectSources(row.Sources)
		if !navigationProjectHasLocalOwner(row) {
			foreign = append(foreign, hosts...)
			continue
		}
		local, held = hosts, true
	}
	if !held {
		local = foreign
	}
	slices.Sort(local)
	return slices.Compact(local), nil
}

// namesProject reports whether a project row stands for the directory
// project: keyed by it; listing the controller's sessions of it as a member
// of a row coalesced by repository; or listing a host's sessions of that same
// directory as such a member, by the directory's key and path as the host
// reported them.
func namesProject(row hubcore.TreeProject, project identifier.Project) bool {
	if row.Key == project.ID {
		return true
	}
	return slices.ContainsFunc(row.Members, func(member hubcore.TreeProjectMember) bool {
		if member.Key != project.ID {
			return false
		}
		return member.Source == "" || member.WorkingDir == project.CanonicalPath
	})
}

// remoteProjectSources lists the hosts among a row's owning sources, the way
// the rail reads them: the controller's own source, however spelled, is left
// out.
func remoteProjectSources(sources []string) []string {
	var hosts []string
	for _, source := range sources {
		if host := hubcore.NormalizeDecisionSource(source); host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

type projectDeletionOwnershipError struct {
	ThreadID string
	Live     bool
	Err      error
}

func (e projectDeletionOwnershipError) Error() string {
	if e.Live {
		return "resumed live"
	}
	return e.Err.Error()
}

func (e projectDeletionOwnershipError) Unwrap() error {
	return e.Err
}

type projectDeletionCleanupResult struct {
	Deleted        []string
	Skipped        []projectDeleteSkip
	DecisionErrors []string
}

// A publisher claims every member, including the root. Admission for the
// entire deletion must precede even the first resume mutex or API reservation.
// Only a committed generation can reuse its fixed bindings after a wait.
// Only fresh project deletion supplies failures to skip individual candidates.
func admitDeletion(ctx context.Context, dirs map[string]string, failures map[string]*projectDeletionOwnershipError) (func(), bool, *projectDeletionOwnershipError) {
	ids := make([]string, 0, len(dirs))
	for id, dir := range dirs {
		if dir != "" {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(dirs[a], dirs[b]), cmp.Compare(a, b))
	})
	var releases []func()
	release := func() {
		for _, fn := range slices.Backward(releases) {
			fn()
		}
	}
	var waited bool
	for _, id := range ids {
		unlock, blocked, err := schema.AdmitTranscript(ctx, dirs[id], id)
		waited = waited || blocked
		if errors.Is(err, os.ErrNotExist) {
			// A missing sessions directory has no publishable history.
			continue
		}
		if err != nil {
			failure := &projectDeletionOwnershipError{ThreadID: id, Err: err}
			if failures != nil && ctx.Err() == nil {
				failures[id] = failure
				continue
			}
			release()
			return nil, false, failure
		}
		releases = append(releases, unlock)
	}
	return release, waited, nil
}

func (s *WebServer) acquireProjectDeletionCandidates(
	ctx context.Context,
	targets []hubcore.DeletionTarget,
	stateDirs map[string]string,
	admissionFailures map[string]*projectDeletionOwnershipError,
) ([]hubcore.DeletionTarget, []projectDeleteSkip, func()) {
	targets = append([]hubcore.DeletionTarget(nil), targets...)
	slices.SortFunc(targets, func(a, b hubcore.DeletionTarget) int { return cmp.Compare(a.ThreadID, b.ThreadID) })
	var owned []hubcore.DeletionTarget
	var skipped []projectDeleteSkip
	var releases []func()
	release := func() {
		for _, fn := range slices.Backward(releases) {
			fn()
		}
	}
	for _, target := range targets {
		if err := admissionFailures[target.ThreadID]; err != nil {
			skipped = append(skipped, ownershipSkip(target.ThreadID, err))
			continue
		}
		record := hubcore.DeletionRecord{ProjectID: "", Targets: []hubcore.DeletionTarget{target}}
		releaseTarget, err := s.acquireAdmittedDeletionOwnership(ctx, record, stateDirs, stateDirs)
		if err == nil {
			owned = append(owned, target)
			releases = append(releases, releaseTarget)
			continue
		}
		skipped = append(skipped, ownershipSkip(target.ThreadID, err))
	}
	return owned, skipped, release
}

func (s *WebServer) resumeProjectDeletions() error {
	if s.cfg.DeletionStore == nil {
		return nil
	}
	var firstErr error
	for _, record := range s.cfg.DeletionStore.Deleting() {
		release, err := s.acquireProjectDeletionOwnership(context.Background(), record, nil)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		result := s.cleanupProjectDeletion(context.Background(), record, nil)
		release()
		if len(result.Skipped) > 0 || len(result.DecisionErrors) > 0 {
			if firstErr == nil {
				firstErr = fmt.Errorf("resume deletion %s/%d incomplete", record.ProjectID, record.Generation)
			}
		}
	}
	return firstErr
}

var errRefreshDeletion = errors.New("deletion bindings need refresh")

func (s *WebServer) acquireProjectDeletionOwnership(
	ctx context.Context,
	record hubcore.DeletionRecord,
	stateDirs map[string]string,
) (func(), *projectDeletionOwnershipError) {
	dirs := make(map[string]string, len(record.Targets))
	for _, target := range record.Targets {
		id := target.ThreadID
		dir := s.projectDeletionStateDir(target.StateProjectID, record.ProjectID, id, stateDirs)
		if stateDirs[id] == "" && target.StateProjectID == "" && record.ProjectID == "" {
			var err error
			dir, _, err = s.missingSessionDeletionStateDir(id)
			if err != nil {
				return nil, &projectDeletionOwnershipError{ThreadID: id, Err: err}
			}
		}
		dirs[id] = dir
	}
	releaseAdmission, waited, err := admitDeletion(ctx, dirs, nil)
	if err != nil {
		return nil, err
	}
	if waited && stateDirs != nil {
		releaseAdmission()
		return nil, &projectDeletionOwnershipError{Err: errRefreshDeletion}
	}
	release, err := s.acquireAdmittedDeletionOwnership(ctx, record, stateDirs, dirs)
	if err != nil {
		releaseAdmission()
		return nil, err
	}
	return func() { release(); releaseAdmission() }, nil
}

func (s *WebServer) acquireAdmittedDeletionOwnership(
	ctx context.Context,
	record hubcore.DeletionRecord,
	stateDirs, admitted map[string]string,
) (func(), *projectDeletionOwnershipError) {
	targets := append([]hubcore.DeletionTarget(nil), record.Targets...)
	slices.SortFunc(targets, func(a, b hubcore.DeletionTarget) int { return cmp.Compare(a.ThreadID, b.ThreadID) })
	var locks []*hubcore.ResumeMutex
	var owners []*llm.APILogger
	release := func() {
		for _, owner := range slices.Backward(owners) {
			_ = owner.Close()
		}
		for _, lock := range slices.Backward(locks) {
			lock.Unlock()
		}
	}
	for _, target := range targets {
		lock := s.lockForSession(target.ThreadID)
		if err := lock.LockContext(ctx); err != nil {
			release()
			return nil, &projectDeletionOwnershipError{ThreadID: target.ThreadID, Err: err}
		}
		locks = append(locks, lock)
		if s.cfg.Roster != nil {
			if err := s.cfg.Roster.OwnershipError(); err != nil {
				release()
				return nil, &projectDeletionOwnershipError{ThreadID: target.ThreadID, Err: err}
			}
		}
		live, ownershipErr := projectSessionOwnership(ctx, s.cfg, target.ThreadID)
		if live || ownershipErr != nil {
			release()
			return nil, &projectDeletionOwnershipError{ThreadID: target.ThreadID, Live: live, Err: ownershipErr}
		}
		if stateDirs != nil && stateDirs[target.ThreadID] == "" {
			dir, ok, err := metaLessACPChildStateDir(ctx, s.cfg, target.ThreadID)
			if err != nil {
				release()
				return nil, &projectDeletionOwnershipError{ThreadID: target.ThreadID, Err: err}
			}
			if ok {
				stateDirs[target.ThreadID] = dir
			}
		}
		stateDir := s.projectDeletionStateDir(target.StateProjectID, record.ProjectID, target.ThreadID, stateDirs)
		missingHistory := stateDirs[target.ThreadID] == "" && target.StateProjectID == "" && record.ProjectID == ""
		deleted := false
		if missingHistory {
			var err error
			stateDir, deleted, err = s.missingSessionDeletionStateDir(target.ThreadID)
			if err != nil {
				release()
				return nil, &projectDeletionOwnershipError{ThreadID: target.ThreadID, Err: err}
			}
			if stateDir == "" {
				// No metadata or artifacts remain anywhere the index owns.
				continue
			}
		}
		if stateDir == "" {
			release()
			return nil, &projectDeletionOwnershipError{
				ThreadID: target.ThreadID,
				Err:      errors.New("session state directory is not resolvable"),
			}
		}
		if admitted[target.ThreadID] != stateDir {
			release()
			return nil, &projectDeletionOwnershipError{ThreadID: target.ThreadID, Err: errRefreshDeletion}
		}
		owner, err := llm.NewSessionAPILogger(stateDir)
		if err == nil {
			err = owner.ReserveSession(target.ThreadID)
		}
		if err != nil {
			if owner != nil {
				_ = owner.Close()
			}
			release()
			return nil, &projectDeletionOwnershipError{ThreadID: target.ThreadID, Err: err}
		}
		owners = append(owners, owner)
		if missingHistory {
			if !deleted {
				release()
				return nil, &projectDeletionOwnershipError{ThreadID: target.ThreadID, Err: errors.New("session artifacts remain without a deletion tombstone")}
			}
			stateDirs[target.ThreadID] = stateDir
		}
	}
	return release, nil
}

// missingSessionDeletionStateDir distinguishes a completed deletion from lost
// metadata using the existing tombstone. The index's configured roots, not an
// empty project ID, locate the API-log reservation even before metadata exists.
func (s *WebServer) missingSessionDeletionStateDir(threadID string) (string, bool, error) {
	if s.cfg.Past == nil || !s.cfg.Past.ConfirmAbsent(threadID) {
		return "", false, errors.New("session metadata absence is not confirmed")
	}
	projects, err := filepath.Glob(s.cfg.Past.StateGlob())
	if err != nil {
		return "", false, err
	}
	var stateDir string
	var deleted bool
	for _, project := range projects {
		entries, err := os.ReadDir(schema.SessionsDir(project))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		for _, entry := range entries {
			if entry.Name() != threadID && !strings.HasPrefix(entry.Name(), threadID+".") {
				continue
			}
			if stateDir != "" && stateDir != project {
				return "", false, errors.New("session artifacts span multiple state directories")
			}
			stateDir = project
			if entry.Name() == threadID+schema.SessionMetaTombstoneSuffix {
				deleted = true
			}
		}
	}
	return stateDir, deleted, nil
}

// cleanupProjectDeletionTargetAndDecisions removes one target's artifacts via
// cleanupProjectDeletionTarget, then scrubs its session decisions and voice
// journal on success. A failed artifact removal reports skip (with a reason)
// and leaves both intact for a retried delete.
// Shared by whole-project deletion (cleanupProjectDeletion, below) and
// single-session deletion (sessionDelete) so both apply the exact
// same per-target contract instead of two copies of it.
func (s *WebServer) cleanupProjectDeletionTargetAndDecisions(stateDir, threadID string) (deleted bool, skip *projectDeleteSkip, decisionErrors []string) {
	if err := s.cleanupProjectDeletionTarget(stateDir, threadID); err != nil {
		return false, &projectDeleteSkip{ID: threadID, Reason: err.Error()}, decisionErrors
	}
	return true, nil, append(decisionErrors, s.scrubSessionDecisions(threadID)...)
}

func (s *WebServer) scrubSessionDecisions(threadID string) (decisionErrors []string) {
	authority := s.sessionDecisionAuthority(threadID)
	aliases := hubcore.LocalSessionDecisionAliases(threadID, authority)
	if s.cfg.Archive != nil {
		for _, id := range aliases {
			if err := s.cfg.Archive.Delete("", "session", id); err != nil {
				decisionErrors = append(decisionErrors, fmt.Sprintf("archive store error: %v", err))
			}
		}
	}
	if s.cfg.Favorite != nil {
		for _, id := range aliases {
			if err := s.cfg.Favorite.Delete("", "session", id); err != nil {
				decisionErrors = append(decisionErrors, fmt.Sprintf("favorite store error: %v", err))
			}
		}
	}
	if s.cfg.PinSections != nil {
		if _, err := s.cfg.PinSections.DeleteSession("", threadID); err != nil {
			decisionErrors = append(decisionErrors, fmt.Sprintf("pin section store error: %v", err))
		}
	}
	if s.cfg.SessionSeen != nil {
		if _, err := s.cfg.SessionSeen.Delete("", threadID); err != nil {
			decisionErrors = append(decisionErrors, fmt.Sprintf("seen marker store error: %v", err))
		}
	}
	// A deleted session's words leave search now, not at the next refresh.
	if s.cfg.MessageSearch != nil {
		if err := s.cfg.MessageSearch.Forget(context.Background(), threadID); err != nil {
			decisionErrors = append(decisionErrors, fmt.Sprintf("message search index error: %v", err))
		}
	}
	if s.voice != nil {
		if err := s.voice.deleteSession(context.Background(), localAppRef(threadID)); err != nil {
			decisionErrors = append(decisionErrors, fmt.Sprintf("voice journal error: %v", err))
		}
	}
	return decisionErrors
}

// sessionDecisionAuthority is the referenced-ID authority for the one session
// being scrubbed: the same collection navigation runs for the ids the stores
// refer to, with no tree behind it. The deleted session has no live or remote
// facts of its own to add, so the snapshot is empty.
func (s *WebServer) sessionDecisionAuthority(threadID string) hubcore.FavoriteAuthority {
	sessions, _ := referencedSessionAuthorities([]string{threadID}, navigationSnapshot{}, s.localSessionIndex())
	return hubcore.FavoriteAuthority{Sessions: sessions}
}

// cleanupProjectDeletion performs the destructive half of a committed deletion
// generation. It ends every target's claimed ACP vendor process group before
// any target's files are unlinked, then removes the targets children-first so a
// partially completed delete never strands a child behind a removed parent. A
// failure leaves the generation in progress for a retry to finish, except that
// a session deletion no target of which was touched is abandoned: its fence
// existed only across the destructive window.
func (s *WebServer) cleanupProjectDeletion(
	ctx context.Context,
	record hubcore.DeletionRecord,
	stateDirs map[string]string,
) projectDeletionCleanupResult {
	result := projectDeletionCleanupResult{}
	if targetID, err := s.reapDeletionVendorGroups(record, stateDirs); err != nil {
		result.Skipped = append(result.Skipped, projectDeleteSkip{ID: targetID, Reason: err.Error()})
		s.abandonUntouchedDeletionFence(ctx, record, stateDirs, &result)
		return result
	}
	order, metas := s.deletionTargetOrder(record)
	blocked := make(map[string]bool)
	for _, target := range order {
		if blocked[target.ThreadID] {
			result.Skipped = append(result.Skipped, projectDeleteSkip{ID: target.ThreadID, Reason: childNotRemoved})
			continue
		}
		stateDir := s.projectDeletionStateDir(target.StateProjectID, record.ProjectID, target.ThreadID, stateDirs)
		deleted, skip, decisionErrors := s.cleanupProjectDeletionTargetAndDecisions(stateDir, target.ThreadID)
		result.DecisionErrors = append(result.DecisionErrors, decisionErrors...)
		if !deleted {
			result.Skipped = append(result.Skipped, *skip)
			blockDeletionAncestors(metas, record, target.ThreadID, blocked)
			continue
		}
		result.Deleted = append(result.Deleted, target.ThreadID)
	}
	if len(result.Skipped) == 0 && record.WholeProject {
		if s.cfg.Archive != nil {
			if err := s.cfg.Archive.Delete("", "project", record.ProjectID); err != nil {
				result.DecisionErrors = append(result.DecisionErrors, fmt.Sprintf("archive store error: %v", err))
			}
		}
		if s.cfg.Favorite != nil {
			if err := s.cfg.Favorite.Delete("", "project", record.ProjectID); err != nil {
				result.DecisionErrors = append(result.DecisionErrors, fmt.Sprintf("favorite store error: %v", err))
			}
		}
	}
	rebuilt := false
	if s.cfg.Past != nil {
		var err error
		rebuilt, err = rebuildProjectDeletionPast(s.cfg.Past)
		if err != nil {
			result.DecisionErrors = append(result.DecisionErrors, "past index rebuild error: "+err.Error())
		}
	}
	if len(result.Deleted) > 0 {
		// Refresh the roster before the bump and broadcast below, so the
		// UI's immediate follow-up navigation read is built from a roster that
		// already dropped the deleted sessions (their rendezvous files were
		// just unlinked) instead of showing ghost rows until the 5s tick.
		s.refreshRosterAfterDeletion(ctx)
		// Bust the tree memo unconditionally: a no-delta past rebuild plus a
		// nil PokeAttention would otherwise leave InputsVersion unmoved and
		// navigation serving the memoized pre-delete snapshot for its bucket.
		if s.cfg.Inputs != nil {
			s.cfg.Inputs.Bump()
		}
		if s.cfg.PokeAttention != nil {
			s.cfg.PokeAttention()
		}
		if !rebuilt {
			s.navigation.Invalidate(navigationChangeHint{})
		}
	}
	if len(result.Skipped) == 0 && len(result.DecisionErrors) == 0 {
		if err := s.cfg.DeletionStore.MarkDeleted(record.ProjectID, record.Generation); err != nil {
			result.DecisionErrors = append(result.DecisionErrors, "commit deleted state: "+err.Error())
		}
	} else if record.SessionOnly && len(result.Deleted) == 0 {
		s.abandonUntouchedDeletionFence(ctx, record, stateDirs, &result)
	}
	return result
}

// reapDeletionVendorGroups ends every target's claimed ACP vendor process group
// before any target's files are unlinked. It names the first target whose claim
// could not be confirmed ended.
func (s *WebServer) reapDeletionVendorGroups(record hubcore.DeletionRecord, stateDirs map[string]string) (string, error) {
	for _, target := range record.Targets {
		stateDir := s.projectDeletionStateDir(target.StateProjectID, record.ProjectID, target.ThreadID, stateDirs)
		if stateDir == "" {
			return target.ThreadID, errors.New("session state directory is not resolvable")
		}
		if err := acpbridge.ReapVendorGroupStrict(stateDir, target.ThreadID); err != nil {
			return target.ThreadID, err
		}
	}
	return "", nil
}

// abandonUntouchedDeletionFence releases a fence whose destructive window never
// opened: every target's artifacts are still on disk, so the session stays
// resumable instead of reading as a terminal deletion forever.
func (s *WebServer) abandonUntouchedDeletionFence(ctx context.Context, record hubcore.DeletionRecord, stateDirs map[string]string, result *projectDeletionCleanupResult) {
	if s.cfg.DeletionStore == nil || !s.deletionTargetsIntact(ctx, record, stateDirs) {
		return
	}
	if err := s.cfg.DeletionStore.Abandon(record.ProjectID, record.Generation); err != nil {
		result.DecisionErrors = append(result.DecisionErrors, "abandon deletion fence: "+err.Error())
	}
}

// deletionTargetsIntact reports whether every target's artifacts are still on
// disk: no target of this generation was unlinked by an earlier attempt.
func (s *WebServer) deletionTargetsIntact(ctx context.Context, record hubcore.DeletionRecord, stateDirs map[string]string) bool {
	for _, target := range record.Targets {
		stateDir := s.projectDeletionStateDir(target.StateProjectID, record.ProjectID, target.ThreadID, stateDirs)
		if stateDir == "" || !sessionArtifactsOnDisk(stateDir, target.ThreadID) {
			return false
		}
		if sessionMetaFilePresent(stateDir, target.ThreadID) {
			continue
		}
		// A child that crashed before writing its metadata never had one; its
		// committed descriptor is the evidence that nothing was unlinked yet.
		if _, ok, err := metaLessACPChildStateDir(ctx, s.cfg, target.ThreadID); err != nil || !ok {
			return false
		}
	}
	return true
}

// sessionArtifactsPresent reports whether any of a session's artifacts survive
// in stateDir, whether as its own session directory or as flat session files.
// Missing session directories report false, nil; other read errors propagate.
func sessionArtifactsPresent(stateDir, sessionID string) (bool, error) {
	sessionsDir := schema.SessionsDir(stateDir)
	if _, err := os.Stat(filepath.Join(sessionsDir, sessionID)); err == nil {
		return true, nil
	}
	entries, err := os.ReadDir(sessionsDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() == sessionID || strings.HasPrefix(entry.Name(), sessionID+".") {
			return true, nil
		}
	}
	return false, nil
}

// sessionArtifactsOnDisk reports whether any of a session's artifacts survive in
// stateDir, treating unreadable directories as absent.
func sessionArtifactsOnDisk(stateDir, sessionID string) bool {
	found, err := sessionArtifactsPresent(stateDir, sessionID)
	return err == nil && found
}

// deletionParent returns the next owning ancestor of id recorded in metas,
// stopping at a missing entry or a self-reference.
func deletionParent(metas map[string]schema.SessionMeta, id string) (string, bool) {
	meta, ok := metas[id]
	if !ok {
		return "", false
	}
	switch {
	case meta.ParentSessionID != "" && meta.ParentSessionID != id:
		return meta.ParentSessionID, true
	case meta.JobTreeRootSessionID != "" && meta.JobTreeRootSessionID != id:
		return meta.JobTreeRootSessionID, true
	default:
		return "", false
	}
}

// blockDeletionAncestors keeps every owning ACP ancestor and any session-tree
// record's root out of the unlink order whenever a child target fails to
// delete. Native whole-project deletes keep their existing independent-target
// cleanup contract.
func blockDeletionAncestors(metas map[string]schema.SessionMeta, record hubcore.DeletionRecord, failedID string, blocked map[string]bool) {
	if record.RootThreadID != "" {
		blocked[record.RootThreadID] = true
	}
	for steps, id := 0, failedID; steps <= len(metas); steps++ {
		parent, ok := deletionParent(metas, id)
		if !ok {
			return
		}
		if record.RootThreadID == "" && metas[id].ACPHarness == "" && metas[parent].ACPHarness == "" {
			return
		}
		id = parent
		blocked[id] = true
	}
}

// deletionTargetOrder lists the record's targets in removal order: every
// session before the sessions that own it, so a partially completed delete
// never strands a child behind a removed parent. A session-tree record's root
// is always last regardless of the metadata still on disk.
func (s *WebServer) deletionTargetOrder(record hubcore.DeletionRecord) ([]hubcore.DeletionTarget, map[string]schema.SessionMeta) {
	metas := make(map[string]schema.SessionMeta, len(record.Targets))
	if s.cfg.Past != nil {
		for _, target := range record.Targets {
			entry, ok := s.cfg.Past.Find(target.ThreadID)
			if !ok {
				continue
			}
			row := entry.Row()
			metas[target.ThreadID] = row.Meta()
			// A child whose metadata a failed attempt removed is still its owner's child.
			if row.ACPHarness == "" {
				continue
			}
			if owned, err := agent.SessionOwnedDelegateIDs(context.Background(), entry.StateDir, target.ThreadID); err == nil {
				for _, childID := range owned {
					if _, ok := metas[childID]; !ok {
						metas[childID] = schema.SessionMeta{ID: childID, ParentSessionID: target.ThreadID}
					}
				}
			}
		}
	}
	order := make([]hubcore.DeletionTarget, 0, len(record.Targets))
	var root hubcore.DeletionTarget
	hasRoot := false
	for _, target := range record.Targets {
		if record.RootThreadID != "" && target.ThreadID == record.RootThreadID {
			root, hasRoot = target, true
			continue
		}
		order = append(order, target)
	}
	depths := make(map[string]int, len(order))
	for _, target := range order {
		depths[target.ThreadID] = deletionTargetDepth(metas, target.ThreadID)
	}
	slices.SortStableFunc(order, func(a, b hubcore.DeletionTarget) int {
		return depths[b.ThreadID] - depths[a.ThreadID]
	})
	if hasRoot {
		order = append(order, root)
	}
	return order, metas
}

// deletionTargetDepth counts how far a target sits below the deepest ancestor
// still named by the record's metadata; a deeper target is unlinked first.
func deletionTargetDepth(metas map[string]schema.SessionMeta, id string) int {
	depth := 0
	for steps := 0; steps <= len(metas); steps++ {
		parent, ok := deletionParent(metas, id)
		if !ok {
			return depth
		}
		id = parent
		depth++
	}
	return depth
}

func (s *WebServer) cleanupProjectDeletionTarget(stateDir, sessionID string) error {
	stateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	// Tombstone first, under the metadata writers' lock: an in-flight
	// out-of-process autosave holding or waiting on that lock would otherwise
	// recreate the meta after the sweep. The tombstone makes every later write
	// refuse. The sweep still removes the meta itself, so a removal failure
	// leaves the metadata in place for a resume.
	var release func()
	err = schema.TombstoneSessionMeta(stateDir, sessionID, func() error {
		var err error
		release, err = transcript.GuardRemoval(schema.SessionTranscriptPath(stateDir, sessionID))
		return err
	})
	if release == nil && err == nil {
		// The sessions directory was already gone. A later directory at
		// the same path is outside the scope of this removal.
		return s.removeProjectDeletionRemainder(stateDir, sessionID)
	}
	if err != nil {
		if release != nil {
			release()
		}
		return err
	}
	err = removeFlatProjectSessionArtifacts(schema.SessionsDir(stateDir), sessionID)
	release()
	if err == nil {
		err = s.removeProjectDeletionArtifacts(stateDir, sessionID)
	}
	if err != nil {
		// The sweep failed. While the metadata still exists the session is
		// resumable and must stay writable, so roll the tombstone back; otherwise a
		// transient IO or permission error would fence a live session's autosave,
		// rename, and observer appends with ErrSessionDeleted until the deletion is
		// retried to completion, which may never happen. Once the sweep has removed
		// the metadata the deletion is effectively done and the marker stays as the
		// resurrection fence. Best-effort: a failed rollback leaves the session
		// fenced, and the deletion's retry clears it.
		if sessionMetaFilePresent(stateDir, sessionID) {
			_ = schema.UntombstoneSessionMeta(stateDir, sessionID)
		}
		return err
	}
	// The metadata is durably gone and the tombstone now fences any writer, so
	// the lock inode has no further role: a writer that opens a fresh lock still
	// re-checks the tombstone under it, and every later write is refused. Drop it
	// so a completed deletion does not leave a dead lock file per session. This
	// is best-effort: the deletion has already succeeded, and failing here would
	// report a session whose metadata and transcript are gone as "skipped",
	// retain its archive/favorite/pin decisions, and leave the deletion record
	// disagreeing with the tree. Log and continue.
	lockPath := filepath.Join(stateDir, "sessions", sessionID+".meta.json.lock")
	if err := removeProjectSessionFile(lockPath); err != nil && !os.IsNotExist(err) {
		hubLogFor(s.cfg).Info(fmt.Sprintf(
			"cleanupProjectDeletionTarget(%s): remove stale meta lock: %v", sessionID, err))
	}
	return nil
}

// The guarded flat sweep removes the metadata before the API log so a
// scheduled contender cannot re-reserve a session without metadata.
func (s *WebServer) removeProjectDeletionArtifacts(stateDir, sessionID string) error {
	sessionsDir := schema.SessionsDir(stateDir)
	if err := removeProjectSessionDir(filepath.Join(sessionsDir, sessionID)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return s.removeProjectDeletionRemainder(stateDir, sessionID)
}

func (s *WebServer) removeProjectDeletionRemainder(stateDir, sessionID string) error {
	// The transcript's index sidecar is derived from it and goes with it; the
	// hub's cached handle on it is closed first, so nothing keeps the deleted
	// files open.
	transcriptPath := schema.SessionTranscriptPath(stateDir, sessionID)
	pastTranscriptIndexes.Forget(transcriptPath)
	transcriptIndexRepairs.forget(transcriptPath)
	sidecars, err := transcriptindex.SidecarDirs(transcriptPath)
	if err != nil {
		return err
	}
	for _, sidecar := range sidecars {
		if err := removeProjectSessionDir(sidecar); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, store := range []string{"mutations", "queues", "tasks"} {
		if err := removeProjectSessionStoreFiles(filepath.Join(stateDir, store), sessionID); err != nil {
			return err
		}
	}
	if err := removeProjectSessionRendezvous(s.cfg.RunDir, sessionID); err != nil {
		return err
	}
	if err := removeProjectSessionDaemonLog(s.cfg.RunDir, sessionID); err != nil {
		return err
	}
	apiLogPath := schema.SessionAPILogPath(stateDir, sessionID)
	if err := removeProjectSessionFile(apiLogPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := htmlapps.ReleaseSession(context.Background(), stateDir, sessionID); err != nil {
		// Pin cleanup is retryable startup maintenance, not part of the
		// committed removal: the metadata is already gone, so reporting the
		// session skipped would leave a completed deletion reading as
		// in-progress forever. The startup collection releases these refs
		// once the tombstoned session's store is readable again.
		hubLogFor(s.cfg).Info(fmt.Sprintf(
			"removeProjectDeletionArtifacts(%s): defer preview pin release: %v", sessionID, err))
	}
	// Last and best-effort, as on archive: the session is already gone, and an
	// entry the scratch removal cannot take must not leave it half-deleted.
	_ = agentsandbox.RemoveSessionScratchTree(sessionID, recordedScratchTempDirs(s.cfg.Past)...)
	return nil
}

// sessionMetaFilePresent reports whether the session's metadata still exists on
// disk, used to decide whether a failed deletion sweep must roll its tombstone
// back (see cleanupProjectDeletionTarget). Only a confirmed absence counts as
// absent: a transient stat error (EACCES, EIO) must read as present, so a failed
// sweep still rolls the tombstone back and cannot fence a live, resumable
// session with ErrSessionDeleted.
func sessionMetaFilePresent(stateDir, sessionID string) bool {
	_, err := os.Stat(schema.SessionMetaPath(stateDir, sessionID))
	return !os.IsNotExist(err)
}

// projectDeletionStateDir locates a target's state directory: the caller's
// live index entry when it has one, else the project directory the target was
// recorded under (stateProjectID), else the deleted project's own.
func (s *WebServer) projectDeletionStateDir(stateProjectID, projectID, threadID string, stateDirs map[string]string) string {
	if stateProjectID != "" {
		projectID = stateProjectID
	}
	if stateDir := stateDirs[threadID]; stateDir != "" {
		return stateDir
	}
	if s.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.StateDir, "projects", projectID)
}

func removeProjectSessionRendezvous(runDir, sessionID string) error {
	if runDir == "" {
		return nil
	}
	entries, err := rendezvous.List(runDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.SessionID != sessionID && entry.ThreadID != sessionID {
			continue
		}
		if err := removeProjectSessionRendezvousEntry(runDir, entry); err != nil {
			return err
		}
	}
	return nil
}

// removeProjectSessionDaemonLog deletes the per-daemon log this session wrote
// under <run-dir>/logs (spawn_daemonlog.go). Nothing else ever removes one:
// rendezvous.List skips that subdirectory and hubcore.Roster prunes rendezvous
// entries only, so a machine that has spawned sessions for months keeps every
// daemon log it ever wrote (kata dd8d).
//
// Deletion is the one moment the hub knows for certain that nobody owns the
// file, which is why the reaping lives here and not behind an age or size
// policy: an operator reads these logs after a crash, sometimes days later,
// and a session that still exists is a session whose log still has a reader.
//
// Same run-dir boundary the rendezvous removal above already crosses, and
// sessionID has been through identifier.ValidateSessionID by the time this
// runs (removeFlatProjectSessionArtifacts, at the top of the caller);
// daemonLogName folds anything else away regardless.
func removeProjectSessionDaemonLog(runDir, sessionID string) error {
	if runDir == "" {
		return nil
	}
	path := filepath.Join(runDir, daemonLogDirName, daemonLogName(sessionID))
	if err := removeProjectSessionFile(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func removeFlatProjectSessionArtifacts(sessionsDir, sessionID string) error {
	if err := identifier.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID: %w", err)
	}
	entries, err := os.ReadDir(sessionsDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read sessions directory: %w", err)
	}
	prefix := sessionID + "."
	apiLogName := sessionID + schema.SessionAPILogSuffix
	// Leave the cross-process meta lock file in place: deleting its inode while a
	// writer (the daemon) still holds it would let that writer recreate the meta
	// through the old inode while a new writer locks a fresh one, defeating the
	// serialization and resurrecting a deleted session.
	metaLockName := sessionID + schema.SessionMetaLockSuffix
	// The tombstone must outlive the sweep: it is what stops a writer from
	// recreating the meta after deletion.
	tombstoneName := sessionID + schema.SessionMetaTombstoneSuffix
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == apiLogName || entry.Name() == metaLockName || entry.Name() == tombstoneName || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		if err := removeProjectSessionFile(filepath.Join(sessionsDir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	// A reader of the transcript may have left a checkpoint after the listing.
	// The transcript is gone by now, so one written later removes itself.
	checkpoint := filepath.Join(sessionsDir, sessionID+schema.SessionTranscriptSuffix+schema.SessionAttentionCheckpointSuffix)
	if err := removeProjectSessionFile(checkpoint); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// removeProjectSessionStoreFiles removes the file sessionID keeps in a store
// that holds one file per session, and the temporary files that saves of it left
// when the process died before renaming them: they hold the same text.
func removeProjectSessionStoreFiles(storeDir, sessionID string) error {
	entries, err := os.ReadDir(storeDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read session store %s: %w", filepath.Base(storeDir), err)
	}
	name := sessionID + ".json"
	for _, entry := range entries {
		if entry.Name() != name && !strings.HasPrefix(entry.Name(), name+".tmp") {
			continue
		}
		if err := removeProjectSessionFile(filepath.Join(storeDir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// ownershipSkip reports the session id whose deletion err refused. A live
// owner, or another process holding the session's API log, is a live skip;
// any other ownership failure is skipped with that failure as its reason.
func ownershipSkip(id string, err *projectDeletionOwnershipError) projectDeleteSkip {
	if errors.Is(err.Err, llm.ErrAPILogTargetLocked) || err.Live {
		return projectDeleteSkip{ID: id, Reason: "resumed live", Kind: appwire.SkipKindLive}
	}
	return projectDeleteSkip{ID: id, Reason: err.Error()}
}
