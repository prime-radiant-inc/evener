package hub

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// threadListSourceTimeout bounds one source's thread/list work. A local
// daemon's list is a loopback call whose failure is that daemon's own problem,
// so three seconds is enough to decide whether to wait for it.
const threadListSourceTimeout = 3 * time.Second

// threadListBudgetSource is a source whose ListThreads needs a deadline of its
// own instead of the local-daemon budget. A remote hub source is the case: its
// list resolves a client through the SSH manager, which attaches the host on
// first use — a spawn, an initialize handshake and a preflight that routinely
// outlive three seconds and can take the restart/deploy ladder.
//
// Budgeting only the local-daemon call is not merely impatient with such a
// source: the timeout that cuts a cold attach off is indistinguishable from a
// genuinely unavailable host, so an unfiltered list drops the whole host and
// still reports success — an entire machine's threads disappear from the
// sidebar with nothing to say anything failed. A source that reports a budget
// is given it, so the attach completes and the host is listed.
type threadListBudgetSource interface {
	// ThreadListBudget reports the deadline one ListThreads call needs. A
	// non-positive value means the source has no budget of its own and the
	// caller's default applies.
	ThreadListBudget() time.Duration
}

// attachErrorClassifier is a source that can classify one attach/connect
// failure into the same typed transport-unavailable error its own call path
// produces. The explicit thread/list fan-out attaches a host-targeted remote
// source before calling it, and routes that attach failure through this so it
// reaches the caller as the typed SessionUnavailable rather than the raw
// transport error. A source that does not implement it leaves the error raw,
// preserving every other source's behavior. *appsource.RemoteHubSource
// implements it.
type attachErrorClassifier interface {
	MapAttachError(err error) error
}

// threadListTimeoutFor returns the deadline one source's ListThreads runs
// under: the budget the source reports, or fallback (the local-daemon budget)
// for every source that reports none. Local daemons never attach, so their
// three-second budget is unchanged.
func threadListTimeoutFor(source appsource.Source, fallback time.Duration) time.Duration {
	if budgeted, ok := source.(threadListBudgetSource); ok {
		if budget := budgeted.ThreadListBudget(); budget > 0 {
			return budget
		}
	}
	return fallback
}

const threadListSourceWorkers = 4

func hubThreadList(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	return hubThreadListWithSourceTimeout(ctx, cfg, sources, params, threadListSourceTimeout)
}

// hubThreadListForDiscovery collects the whole discovery roster without
// filling saved rows' detail: discovery orders and pages the roster itself, so
// it must not decode a meta.json per saved session. The returned id set names
// the rows whose detail the caller owes the page it finally returns.
func hubThreadListForDiscovery(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadListParams) (appwire.ThreadListResponse, map[string]appwire.SessionSourceState, map[string]bool, *hubThreadFacts, error) {
	states := make(map[string]appwire.SessionSourceState)
	response, pending, facts, err := hubThreadListCore(ctx, cfg, sources, params, threadListSourceTimeout, states, false)
	return response, states, pending, facts, err
}

// hubThreadListWithSourceTimeout fans one list out across every allowed source.
// sourceTimeout is the budget for a source that reports none of its own (the
// local-daemon default in production); a threadListBudgetSource is given the
// deadline it reports instead.
func hubThreadListWithSourceTimeout(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadListParams, sourceTimeout time.Duration) (appwire.ThreadListResponse, error) {
	return hubThreadListWithSourceTimeoutAndStates(ctx, cfg, sources, params, sourceTimeout, nil)
}

func hubThreadListWithSourceTimeoutAndStates(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadListParams, sourceTimeout time.Duration, states map[string]appwire.SessionSourceState) (appwire.ThreadListResponse, error) {
	response, _, _, err := hubThreadListCore(ctx, cfg, sources, params, sourceTimeout, states, true)
	return response, err
}

// stampLocalThreadRoots resolves the hub-owned artifact and scratch directories
// for a returned page's local-source rows. It runs after paging: a retained
// row's roots read its saved metadata, so resolving a row the page omits would
// decode meta.json for a session the caller never sees. Past-entry skeletons
// resolve their roots with the detail fill, and a remote row keeps its serving
// host's answer.
func stampLocalThreadRoots(ctx context.Context, cfg hubcore.WebConfig, threads []appwire.Thread, pastPending map[string]bool) {
	for n := range threads {
		if pastPending[threadListSourceKey(appwire.LocalSourceID, threads[n].ID)] {
			continue
		}
		if ref, err := appwire.ParseRef(threads[n].Evener.Ref); err == nil && ref.SourceID != appwire.LocalSourceID && ref.SourceID == threads[n].Source {
			continue
		}
		threads[n].Evener.ArtifactsDir = sessionArtifactsRoot(ctx, cfg, threads[n].Evener.Ref)
		threads[n].Evener.ScratchDir = sessionScratchRoot(ctx, cfg, threads[n].Evener.Ref)
	}
}

func hubThreadListCore(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadListParams, sourceTimeout time.Duration, states map[string]appwire.SessionSourceState, fillDetail bool) (appwire.ThreadListResponse, map[string]bool, *hubThreadFacts, error) {
	threads := make([]appwire.Thread, 0)
	// Live local rows whose resident title misses the text filter; the index
	// still answers the query against the full prompt, so they resolve in one
	// batch after discovery.
	var liveTextMisses []appwire.Thread
	liveIDs := map[string]struct{}{}
	pastPending := map[string]bool{}
	allSources := sources.All()
	remoteHosts := remoteHostNames(cfg)
	explicit := len(params.SourceIDs) > 0
	type sourceResult struct {
		index int
		resp  appwire.ThreadListResponse
		err   error
	}
	allowed := make([]int, 0, len(allSources))
	for index, source := range allSources {
		if !sourceAllowedForList(source.ID(), params) {
			if states != nil {
				states[source.ID()] = appwire.SessionSourceNotSelected
			}
			continue
		}
		// A non-explicit (empty-filter) fan-out must not force attachment: a
		// remote host with no live channel is skipped without a call, so simply
		// opening the hub and listing the fleet cannot dial every configured host
		// (component 05, §"The same gate applies to the primary thread/list
		// fan-out"). A source named explicitly in SourceIDs is a deliberate,
		// host-targeted request and may attach (below).
		if !explicit && !remoteSourceAttached(cfg, remoteHosts, source.ID()) {
			if states != nil {
				states[source.ID()] = appwire.SessionSourceSkippedUnattached
			}
			continue
		}
		allowed = append(allowed, index)
	}
	results := make(chan sourceResult, len(allowed))
	jobs := make(chan int)
	workerCount := min(threadListSourceWorkers, len(allowed))
	for range workerCount {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case index, ok := <-jobs:
					if !ok {
						return
					}
					source := allSources[index]
					// One source's list may have to attach a transport first (a
					// remote host's cold SSH attach); such a source reports the
					// budget that call needs, and every other source keeps the
					// local-daemon deadline the caller passed.
					sourceCtx, cancel := context.WithTimeout(ctx, threadListTimeoutFor(source, sourceTimeout))
					// The explicit host-targeted request is one of the two intended
					// attach triggers: attach before calling the source, whose own
					// resolver is attached-only and so never dials. A non-explicit
					// request never reaches here for an unattached host.
					if _, isRemote := remoteHosts[source.ID()]; isRemote &&
						sourceExplicitlyRequestedForList(source.ID(), params) && cfg.RemoteHostClient != nil {
						// dialRemoteHost applies the shared host-routing origin
						// guard before the Ensure-backed dial: a remote-originated
						// request may not make this hub attach a host (component 07,
						// §"Host-routing origin guard").
						if _, err := dialRemoteHost(sourceCtx, cfg, source.ID()); err != nil {
							// Classify the attach failure through the source exactly as
							// its own call path classifies a connect failure: sshconn's
							// transient attach failures and transport losses become the
							// typed SessionUnavailable the auto-resume/refusal gates
							// match, instead of surfacing here as a raw transport error.
							// The caller's own context ending stays raw, matching
							// RemoteHubSource.call. A guard refusal is already a typed
							// WireError and must not be re-labelled.
							if cerr := ctx.Err(); cerr != nil {
								err = cerr
							} else if _, isWire := errors.AsType[appwire.WireError](err); !isWire {
								if classifier, ok := source.(attachErrorClassifier); ok {
									err = classifier.MapAttachError(err)
								}
							}
							results <- sourceResult{index: index, err: err}
							cancel()
							continue
						}
					}
					resp, err := source.ListThreads(sourceCtx, params)
					cancel()
					results <- sourceResult{index: index, resp: resp, err: err}
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, index := range allowed {
			select {
			case jobs <- index:
			case <-ctx.Done():
				return
			}
		}
	}()
	listed := make([]sourceResult, 0, len(allowed))
	for range allowed {
		select {
		case result := <-results:
			listed = append(listed, result)
		case <-ctx.Done():
			return appwire.ThreadListResponse{}, nil, nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return appwire.ThreadListResponse{}, nil, nil, err
	}
	slices.SortFunc(listed, func(a, b sourceResult) int { return a.index - b.index })
	// One roster publication answers every row this request stamps. Reading the
	// roster per row would make the request O(rows×roster); the facts resolve
	// the request's answers once and every row looks them up. This is a new
	// variable, not a reassignment of ctx: the source workers spawned above may
	// still read ctx, and writing the captured interface races them.
	facts := requestThreadFacts(cfg)
	rowCtx := withHubThreadFacts(ctx, facts)
	for _, result := range listed {
		source := allSources[result.index]
		resp, err := result.resp, result.err
		if err != nil {
			if sourceExplicitlyRequestedForList(source.ID(), params) {
				return appwire.ThreadListResponse{}, nil, nil, err
			}
			if states != nil {
				states[source.ID()] = appwire.SessionSourceAttemptedFailed
			}
			continue
		}
		if states != nil {
			states[source.ID()] = appwire.SessionSourceAnswered
		}
		_, searchesText := source.(appsource.ThreadSearchSource)
		for _, thread := range resp.Data {
			sourceID := threadListSourceID(source.ID(), thread)
			for _, id := range threadListIDs(sourceID, thread) {
				if key := threadListSourceKey(sourceID, id); key != "" {
					liveIDs[key] = struct{}{}
				}
			}
			var err error
			thread, err = mergePastMetadataForList(rowCtx, cfg, source.ID(), thread)
			if err != nil {
				return appwire.ThreadListResponse{}, nil, nil, err
			}
			// Capabilities and thread kind are resident-only and stamped for a row
			// that survives the filters. The artifact and scratch roots read saved
			// metadata, so they resolve after paging in stampLocalThreadRoots for
			// the page the caller actually receives.
			switch {
			case appThreadMatches(thread, params):
				threads = append(threads, applyHubThreadFacts(rowCtx, cfg, thread))
			case !appThreadFiltersMatch(thread, params):
				// The roster filters reject the row.
			case searchesText:
				// The source's own list applied the search term (a remote hub
				// matches it against the full prompt there), so its row is a
				// match even when the bounded title does not carry the text.
				threads = append(threads, applyHubThreadFacts(rowCtx, cfg, thread))
			case sourceID == appwire.LocalSourceID:
				liveTextMisses = append(liveTextMisses, thread)
			}
		}
	}
	if cfg.Past != nil {
		limit := params.Limit
		if limit <= 0 {
			limit = 100
		}
		// Search returns one ordered match sequence and is the text authority
		// for saved rows. Take that whole sequence once, so the roster filters
		// can stop at the caller's limit without a candidate being searched
		// twice; Search already materializes the whole sequence before slicing
		// a page from it, so this costs one search, not one per page.
		pastAdded := 0
		for _, entry := range cfg.Past.Search(params.SearchTerm, math.MaxInt, 0) {
			if pastAdded == limit {
				break
			}
			if _, ok := liveIDs[threadListSourceKey("local", entry.Row().ID)]; ok {
				continue
			}
			// The filters and both list orders read only resident row fields,
			// so the whole roster is projected without a detail load here;
			// the page that survives admission gets its detail filled below.
			thread, err := pastEntryThreadSkeleton(rowCtx, cfg, entry)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return appwire.ThreadListResponse{}, nil, nil, ctxErr
				}
				if _, unresolved := errors.AsType[listOwnershipError](err); !unresolved {
					return appwire.ThreadListResponse{}, nil, nil, err
				}
				// One row whose daemon ancestry no longer resolves must not
				// lose the page: a saved delegate whose parent was deleted
				// reads as a read-only row and keeps its roster place.
				thread.Evener.Capabilities = readablePastCapabilities()
			}
			// The index is the text authority for these candidates: it matched
			// the query against the full prompt, which the resident skeleton
			// cannot reproduce beyond the retained title prefix. Only the
			// roster filters still apply here.
			if appThreadFiltersMatch(thread, params) {
				threads = append(threads, thread)
				pastPending[threadListSourceKey(appwire.LocalSourceID, thread.ID)] = true
				pastAdded++
			}
		}
	}
	if len(liveTextMisses) > 0 {
		ids := make([]string, 0, len(liveTextMisses))
		for _, thread := range liveTextMisses {
			if thread.SessionID != "" {
				ids = append(ids, thread.SessionID)
			}
		}
		matched := cfg.Past.MatchIDs(ids, params.SearchTerm)
		for _, thread := range liveTextMisses {
			if matched[thread.SessionID] {
				threads = append(threads, applyHubThreadFacts(rowCtx, cfg, thread))
			}
		}
	}
	slices.SortStableFunc(threads, hubcore.AppwireThreadCompare)
	if params.Limit > 0 && len(threads) > params.Limit {
		threads = threads[:params.Limit]
	}
	if fillDetail {
		if err := fillPastThreadDetails(rowCtx, cfg, threads, pastPending); err != nil {
			return appwire.ThreadListResponse{}, nil, nil, err
		}
	}
	verifyThreadListGitOrigins(cfg, threads)
	annotateThreadProjectsForConfig(cfg, threads, threadProjectResolver(cfg))
	if fillDetail {
		stampLocalThreadRoots(rowCtx, cfg, threads, pastPending)
	}
	return appwire.ThreadListResponse{Data: threads}, pastPending, facts, nil
}

// fillPastThreadDetails replaces each saved row on a returned page with its full
// summary, loading one meta.json per row the page carries. pending names the
// rows the caller projected as skeletons, keyed by their local source ref: a
// live row that merged past metadata, and a row another source labels with the
// same id, are not in it and keep their own fields. A degraded ownership row
// keeps its filled projection but advertises only the read-only capabilities.
func fillPastThreadDetails(ctx context.Context, cfg hubcore.WebConfig, threads []appwire.Thread, pending map[string]bool) error {
	if cfg.Past == nil || len(pending) == 0 {
		return nil
	}
	for n := range threads {
		if threadListSourceID(appwire.LocalSourceID, threads[n]) != appwire.LocalSourceID {
			continue
		}
		if !pending[threadListSourceKey(appwire.LocalSourceID, threads[n].ID)] {
			continue
		}
		entry, ok := cfg.Past.FindIndexed(threads[n].ID)
		if !ok {
			continue
		}
		filled, err := pastEntryThreadForList(ctx, cfg, entry)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if _, unresolved := errors.AsType[listOwnershipError](err); unresolved {
				filled.Evener.Capabilities = readablePastCapabilities()
				threads[n] = filled
				continue
			}
			// A meta.json that vanished or cannot be decoded degrades this row to
			// the skeleton the roster already ordered: one unreadable file must
			// not cost the caller every other row on the page. The artifacts root
			// and the client-mutation note resolve without the metadata, so they
			// survive.
			threads[n] = stampSavedArtifactsDir(ctx, cfg, entry, threads[n])
			threads[n] = stampPastHumanNote(entry, threads[n])
			continue
		}
		threads[n] = filled
	}
	return nil
}

// annotateThreadProjects carries the hub's canonical project identity across
// the appwire boundary. The TUI must consume these server keys; it must not
// derive an action key from a display name or basename. Resolve each distinct
// source path once because a list commonly contains many sessions per project;
// resolve is the request path's resolver, so a polling list can pass the
// server's cache while a one-shot annotation passes direct resolution.
func annotateThreadProjects(threads []appwire.Thread, resolve func(string) (identifier.Project, error)) {
	annotateThreadProjectsFor(threads, resolve, nil)
}

// annotateThreadProjectsForConfig resolves local project fields from a session's
// indexed recorded project evidence first, falling back to the runtime CWD.
func annotateThreadProjectsForConfig(cfg hubcore.WebConfig, threads []appwire.Thread, resolve func(string) (identifier.Project, error)) {
	annotateThreadProjectsFor(threads, resolve, func(thread appwire.Thread) (indexedThreadRecord, bool) {
		return indexedThreadRecordFor(cfg, thread)
	})
}

// indexedThreadRecord is the hub's recorded project evidence for a local
// session: its recorded home, saved worktree record, and state bucket ID.
type indexedThreadRecord struct {
	Home                string
	WorktreePath        string
	WorktreeManaged     bool
	WorktreeRestoreRoot string
	ProjectID           string
}

func (r indexedThreadRecord) hasProjectEvidence() bool {
	return strings.TrimSpace(r.Home) != "" || r.ProjectID != ""
}

// project resolves the recorded project identity. When the recorded home no
// longer resolves, the state bucket names the project and a surviving saved
// worktree that resolves to that bucket supplies the canonical checkout path.
func (r indexedThreadRecord) project(lookup func(string) (identifier.Project, bool)) (identifier.Project, bool) {
	if home := strings.TrimSpace(r.Home); home != "" {
		if project, ok := lookup(home); ok && project.ID != "" {
			return project, true
		}
	}
	if r.ProjectID == "" {
		return identifier.Project{}, false
	}
	if path := strings.TrimSpace(r.WorktreePath); path != "" {
		if project, ok := lookup(path); ok && project.ID == r.ProjectID {
			return project, true
		}
	}
	return identifier.Project{ID: r.ProjectID}, true
}

func (r indexedThreadRecord) originCheck(runtime string) recordedRuntimeOrigin {
	return recordedRuntimeOrigin{
		Home:                r.Home,
		Runtime:             runtime,
		WorktreePath:        r.WorktreePath,
		WorktreeManaged:     r.WorktreeManaged,
		WorktreeRestoreRoot: r.WorktreeRestoreRoot,
		ProjectID:           r.ProjectID,
	}
}

func indexedThreadRecordFor(cfg hubcore.WebConfig, thread appwire.Thread) (indexedThreadRecord, bool) {
	if cfg.Past == nil || threadListSourceID("local", thread) != "local" {
		return indexedThreadRecord{}, false
	}
	for _, id := range threadListIDs("local", thread) {
		if id == "" {
			continue
		}
		entry, ok := cfg.Past.Find(id)
		if !ok {
			continue
		}
		record := indexedThreadRecordFromMeta(entry.Row().Meta(), entry.StateDir)
		if record.hasProjectEvidence() {
			return record, true
		}
	}
	return indexedThreadRecord{}, false
}

func indexedThreadRecordFromMeta(meta schema.SessionMeta, stateDir string) indexedThreadRecord {
	projectID, _ := stateDirProjectID(stateDir)
	return indexedThreadRecord{
		Home:                strings.TrimSpace(meta.HomeDir()),
		WorktreePath:        meta.WorktreePath,
		WorktreeManaged:     meta.WorktreeManaged,
		WorktreeRestoreRoot: meta.WorktreeRestoreRoot,
		ProjectID:           projectID,
	}
}

func annotateThreadProjectsFor(threads []appwire.Thread, resolve func(string) (identifier.Project, error), recordFor func(appwire.Thread) (indexedThreadRecord, bool)) {
	projects := make(map[string]identifier.Project)
	failed := make(map[string]bool)
	lookup := func(path string) (identifier.Project, bool) {
		path = strings.TrimSpace(path)
		if path == "" {
			return identifier.Project{}, false
		}
		if project, ok := projects[path]; ok {
			return project, project.ID != ""
		}
		if failed[path] {
			return identifier.Project{}, false
		}
		project, err := resolve(path)
		if err != nil || project.ID == "" {
			failed[path] = true
			return identifier.Project{}, false
		}
		projects[path] = project
		return project, true
	}
	for i := range threads {
		// A remote hub source's threads name another machine's filesystem. Using
		// this hub's ResolveProject on that CWD would stamp a controller-local
		// project identity over the one the remote hub already computed, grouping
		// the thread under the wrong project and aiming project-scoped actions at a
		// controller-local path. Only a local thread's CWD describes a path this
		// hub can resolve; a remote thread keeps the remote's ProjectID/ProjectPath.
		// This mirrors the locality gate on past metadata (mergePastMetadataForList)
		// and file-backed image enrichment (EnrichThreadFileBackedImages).
		if threadListSourceID("local", threads[i]) != "local" {
			continue
		}
		var project identifier.Project
		annotated := false
		if recordFor != nil {
			if record, ok := recordFor(threads[i]); ok {
				project, annotated = record.project(lookup)
			}
		}
		if !annotated {
			project, annotated = lookup(threads[i].CWD)
		}
		if !annotated || project.ID == "" {
			continue
		}
		threads[i].ProjectID = project.ID
		threads[i].ProjectPath = project.CanonicalPath
	}
}

// verifyThreadListGitOrigins omits a local row's runtime Git origin from the
// thread list used for fleet grouping when the runtime working directory does
// not resolve to the recorded home project. Thread reads keep the runtime Git
// details; the list keeps the branch and other non-origin facts.
func verifyThreadListGitOrigins(cfg hubcore.WebConfig, threads []appwire.Thread) {
	resolve := threadProjectResolver(cfg)
	for i := range threads {
		thread := &threads[i]
		if threadListSourceID("local", *thread) != "local" ||
			thread.GitInfo == nil ||
			strings.TrimSpace(thread.GitInfo.OriginURL) == "" {
			continue
		}
		record, _ := indexedThreadRecordFor(cfg, *thread)
		if record.originCheck(thread.CWD).runtimeBelongsToHome(resolve) {
			continue
		}
		thread.GitInfo.OriginURL = ""
		if thread.GitInfo.Branch == "" && thread.GitInfo.SHA == "" {
			thread.GitInfo = nil
		}
	}
}

// recordedRuntimeOrigin is the home-vs-runtime evidence shared by thread-list
// and navigation origin verification.
type recordedRuntimeOrigin struct {
	Home                string
	Runtime             string
	WorktreePath        string
	WorktreeManaged     bool
	WorktreeRestoreRoot string
	ProjectID           string
}

func recordedRuntimeOriginForMeta(meta schema.SessionMeta) recordedRuntimeOrigin {
	return recordedRuntimeOrigin{
		Home:                meta.HomeDir(),
		Runtime:             meta.EnvInfo.WorkingDir,
		WorktreePath:        meta.WorktreePath,
		WorktreeManaged:     meta.WorktreeManaged,
		WorktreeRestoreRoot: meta.WorktreeRestoreRoot,
	}
}

// runtimeBelongsToHome reports whether runtime resolves to the same project as
// the recorded home. Differing resolved project identities are not evidence
// that a runtime origin describes the recorded home. When a saved managed
// worktree has been removed, its lane path's project segment is fallback
// evidence only if the saved CWD names that lane and the segment matches the
// resolved home project.
func (e recordedRuntimeOrigin) runtimeBelongsToHome(resolve func(string) (identifier.Project, error)) bool {
	if e.sameRecordedPath() {
		return true
	}
	home := strings.TrimSpace(e.Home)
	runtime := strings.TrimSpace(e.Runtime)
	homeProject, err := resolve(home)
	if err != nil || homeProject.ID == "" {
		if e.ProjectID == "" {
			return false
		}
		homeProject = identifier.Project{ID: e.ProjectID}
	}
	runtimeProject, err := resolve(runtime)
	if err == nil {
		return runtimeProject.ID == homeProject.ID
	}
	return missingManagedWorktreeMatchesHome(e.WorktreePath, e.WorktreeManaged, runtime, homeProject.ID)
}

func (e recordedRuntimeOrigin) sameRecordedPath() bool {
	home := strings.TrimSpace(e.Home)
	runtime := strings.TrimSpace(e.Runtime)
	return home == "" || runtime == "" || filepath.Clean(home) == filepath.Clean(runtime)
}

// runtimeOriginAgreesWithoutRuntimeProbe verifies the saved runtime origin
// from recorded metadata and local home/restore-root paths when probing the
// runtime directory itself would risk blocking on an unavailable mount.
func (e recordedRuntimeOrigin) runtimeOriginAgreesWithoutRuntimeProbe(resolve func(string) (identifier.Project, error)) bool {
	if e.sameRecordedPath() {
		return true
	}
	homeID := e.ProjectID
	if home := strings.TrimSpace(e.Home); home != "" {
		if project, err := resolve(home); err == nil && project.ID != "" {
			homeID = project.ID
		}
	}
	if homeID == "" {
		return false
	}
	runtime := strings.TrimSpace(e.Runtime)
	if missingManagedWorktreeMatchesHome(e.WorktreePath, e.WorktreeManaged, runtime, homeID) {
		return true
	}
	lane := strings.TrimSpace(e.WorktreePath)
	if lane == "" || !identifier.PathUnder(runtime, lane) {
		return false
	}
	restoreRoot := strings.TrimSpace(e.WorktreeRestoreRoot)
	if restoreRoot == "" {
		return false
	}
	restoreProject, err := resolve(restoreRoot)
	return err == nil && restoreProject.ID != "" && restoreProject.ID == homeID
}

func missingManagedWorktreeMatchesHome(worktreePath string, worktreeManaged bool, runtime, homeProjectID string) bool {
	if !worktreeManaged || homeProjectID == "" {
		return false
	}
	lane := strings.TrimSpace(worktreePath)
	if lane == "" || !identifier.PathUnder(runtime, lane) {
		return false
	}
	return managedLaneProjectID(lane) == homeProjectID
}

// managedLaneProjectID extracts the project segment from a managed lane path
// laid out as <stateDir>/worktrees/<projectID>/<lane>.
func managedLaneProjectID(lanePath string) string {
	parts := strings.Split(filepath.Clean(strings.TrimSpace(lanePath)), string(filepath.Separator))
	for i := len(parts) - 1; i >= 1; i-- {
		if parts[i] != "worktrees" || i+2 >= len(parts) {
			continue
		}
		if identifier.ValidateProjectID(parts[i+1]) == nil {
			return parts[i+1]
		}
	}
	return ""
}

// annotateThreadProjectForConfig applies the hub's canonical project identity
// using the session's indexed recorded home when present.
func annotateThreadProjectForConfig(cfg hubcore.WebConfig, thread appwire.Thread) appwire.Thread {
	threads := []appwire.Thread{thread}
	annotateThreadProjectsForConfig(cfg, threads, resolveThreadProject)
	return threads[0]
}

// annotateThreadProjectFromMeta applies the hub's canonical project identity
// from an already-decoded saved session and its state bucket.
func annotateThreadProjectFromMeta(thread appwire.Thread, meta schema.SessionMeta, stateDir string) appwire.Thread {
	threads := []appwire.Thread{thread}
	record := indexedThreadRecordFromMeta(meta, stateDir)
	annotateThreadProjectsFor(threads, resolveThreadProject, func(appwire.Thread) (indexedThreadRecord, bool) {
		return record, record.hasProjectEvidence()
	})
	return threads[0]
}

// threadProjectResolver returns the resolver a request path uses for local
// working directories: the server's cache when the request's config carries
// one, and the package's direct-resolution seam otherwise. Production
// configs always carry the cache; the seam remains for tests that replace
// resolution wholesale (the merge path that must not resolve, #4692) and for
// one-shot annotations, which resolve a single directory per response.
func threadProjectResolver(cfg hubcore.WebConfig) func(string) (identifier.Project, error) {
	if cfg.ProjectMapCache != nil {
		return cfg.ProjectMapCache.ResolveProject
	}
	return resolveThreadProject
}

// resolveThreadProject is annotateThreadProjects' resolution seam. A hook that
// reconstructs a past entry's metadata for a live merge must not pay for
// project identity the merge cannot use (#4692); tests replace this to prove
// the merge path never resolves.
var resolveThreadProject = identifier.ResolveProject

func threadListSourceID(defaultSourceID string, thread appwire.Thread) string {
	if thread.Source != "" {
		return thread.Source
	}
	if ref, err := appwire.ParseRef(thread.Evener.Ref); err == nil && ref.SourceID != "" {
		return ref.SourceID
	}
	return defaultSourceID
}

func threadListIDs(sourceID string, thread appwire.Thread) []string {
	ids := []string{thread.ID, thread.SessionID}
	if ref, err := appwire.ParseRef(thread.Evener.Ref); err == nil && ref.SourceID == sourceID {
		ids = append(ids, ref.ThreadID)
	}
	return ids
}

func threadListSourceKey(sourceID, threadID string) string {
	return appwire.Ref{SourceID: sourceID, ThreadID: threadID}.String()
}

func sourceAllowedForList(sourceID string, params appwire.ThreadListParams) bool {
	if len(params.SourceIDs) == 0 {
		return true
	}
	return slices.Contains(params.SourceIDs, sourceID)
}

func sourceExplicitlyRequestedForList(sourceID string, params appwire.ThreadListParams) bool {
	return slices.Contains(params.SourceIDs, sourceID)
}

// remoteHostKnown reports whether name names a remote host this hub knows:
// one the configured entries carry (cfg.RemoteHosts is the configured truth)
// or one the live registry holds — a registry only holds validated entries,
// while the config carries whatever the operator declared. It is the one
// configured∪registry membership rule, shared by
// validateDecisionSource's per-name probe and by remoteHostNames' whole-set
// build below, so a decision source and a fan-out gate can never disagree
// about which names count as remote.
func remoteHostKnown(cfg hubcore.WebConfig, name string) bool {
	if cfg.RemoteHostRegistry != nil {
		if _, ok := cfg.RemoteHostRegistry.Get(name); ok {
			return true
		}
	}
	for _, host := range cfg.RemoteHosts {
		if host.Name == name {
			return true
		}
	}
	return false
}

// remoteHostNames is the set of remote host names — the enumeration half of
// the same configured∪registry rule remoteHostKnown probes per name — so the
// fan-out can tell a remote source (which must gate on attachment) from the
// local one. The live registry is the authority for hosts that exist past
// boot: it carries every host the management surface added at runtime, so a
// UI-added host is classified remote by the same gates a configured one is —
// an explicit thread/list attaches it, and the background refresh gates it on
// attachment instead of treating it as local. The configured entries stay in
// the set alongside it, so the union — not the registry alone — is the set of
// names these gates treat as remote.
func remoteHostNames(cfg hubcore.WebConfig) map[string]struct{} {
	names := make(map[string]struct{}, len(cfg.RemoteHosts))
	for _, host := range cfg.RemoteHosts {
		names[host.Name] = struct{}{}
	}
	if cfg.RemoteHostRegistry != nil {
		// Names() is the name set of All() without the entry copies: this
		// runs per thread/list request, and only membership is needed here.
		for _, name := range cfg.RemoteHostRegistry.Names() {
			names[name] = struct{}{}
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// remoteSourceAttached reports whether a source is safe for a non-explicit
// fan-out to call: a local source always is, and a remote source only while the
// attached-only lookup finds a live channel. It is a skip, never a dial: the
// lookup is Manager.ClientIfAttached, so an unattached host is skipped without a
// call and a host that drops between this check and the source's own
// (attached-only) resolution is reported unavailable rather than re-attached.
// With no lookup wired (tests) it reports attached, preserving the pre-gate
// behavior.
func remoteSourceAttached(cfg hubcore.WebConfig, remoteHosts map[string]struct{}, sourceID string) bool {
	if _, isRemote := remoteHosts[sourceID]; !isRemote {
		return true
	}
	if cfg.RemoteHostClientIfAttached == nil {
		return true
	}
	_, ok := cfg.RemoteHostClientIfAttached(sourceID)
	return ok
}

// mergePastMetadataForList enriches live with its past-persisted metadata.
// The fields merged are the resident row's, so a live row on an indexed
// session costs no meta.json decode, even when a later filter drops it. The
// returned error is non-nil ONLY for ctx cancellation/deadline: every
// OTHER failure reading past data (no matching entry, a corrupt journal, …)
// still degrades to the unenriched live thread — only cancellation must
// stop the caller's sweep instead of being treated the same way.
func mergePastMetadataForList(ctx context.Context, cfg hubcore.WebConfig, sourceID string, live appwire.Thread) (appwire.Thread, error) {
	if threadListSourceID(sourceID, live) != "local" {
		return live, nil
	}
	var entry hubcore.PastEntry
	var ok bool
	for _, id := range threadListIDs("local", live) {
		if cfg.Past == nil || id == "" {
			continue
		}
		entry, ok = cfg.Past.Find(id)
		if ok {
			break
		}
	}
	if !ok && live.Evener.Crashed {
		var err error
		entry, ok, err = unindexedEntry(ctx, cfg, live.SessionID)
		if err != nil {
			// No single entry names this owner, so the live row's own
			// answer is the only per-thread state left to keep.
			sharedNotes := archiveSharedNotes(live.Evener.Capabilities.SharedNotes, false)
			requireArchiveResume(&live, false)
			live.Evener.Capabilities.SharedNotes = sharedNotes
			return live, ctx.Err()
		}
	}
	if !ok {
		return live, nil
	}
	if err := ctx.Err(); err != nil {
		return appwire.Thread{}, err
	}
	// The merge copies only identity, title, timestamps, paths, turn history,
	// and the harness label — everything pastRowThreadBase derives from the
	// resident row. The
	// full construction (persisted-note read, roster ownership walk, cost and
	// reasoning facts, resume requirement, roots, capabilities) pays for fields
	// the merge discards — the list-path twin of the read path's #4692
	// projection — so the merge reads the base and only the saved-only leg
	// keeps the full row.
	row := entry.Row()
	past := pastRowThreadBase(row)
	// The label's error rides along as data — an unreadable marker still
	// distinguishes a foreign archive, so the harness arm treats it like a
	// label — exactly as the full construction does.
	harness, markerErr := listedACPHarnessForRow(row, entry)
	applyArchiveHarnessIdentity(harness, markerErr, &past)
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
	if past.CreatedAt != 0 {
		live.CreatedAt = past.CreatedAt
	}
	if past.UpdatedAt != 0 {
		live.UpdatedAt = past.UpdatedAt
	}
	if live.Path == "" || live.Path == "." {
		live.Path = past.Path
	}
	if live.CWD == "" {
		live.CWD = past.CWD
	}
	if live.GitInfo == nil && past.GitInfo != nil && live.CWD == past.CWD {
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
	if live.Evener.TurnCount == 0 {
		live.Evener.TurnCount = past.Evener.TurnCount
	}
	if live.Evener.AcceptedInputTurns == 0 {
		live.Evener.AcceptedInputTurns = past.Evener.AcceptedInputTurns
	}
	if harness := past.Evener.Harness; harness != "" {
		live.Evener.Harness = harness
		// An unprobed roster row approximates native controls. Only the
		// owner's negotiated answer authorizes mutations for an ACP row.
		// The row's own publication answers whether its owner negotiated
		// capabilities; asking the live roster could authorize mutations from a
		// publication the rest of the row did not come from. A child the root
		// still runs stays live and keeps the alias capabilities its owner
		// already negotiates.
		facts := hubThreadFactsFor(ctx, cfg)
		var probed bool
		if _, owned := facts.subagentOwner(live.SessionID); owned {
			probed = true
		} else if owner, ok := facts.find(live.SessionID); ok {
			probed = owner.CapabilitiesKnown && !owner.Crashed
		}
		if !probed {
			requireArchiveResume(&live, entry.Row().IsSubagent)
			live.Evener.Capabilities.SharedNotes = archiveSharedNotes(entry.Row().MCPToolsEnabled, false)
		}
	}
	if live.Evener.ForkLabel == "" {
		live.Evener.ForkLabel = past.Evener.ForkLabel
	}
	return live, nil
}

// appThreadFiltersMatch applies the roster filters a list request carries,
// independent of its search text.
func appThreadFiltersMatch(thread appwire.Thread, params appwire.ThreadListParams) bool {
	if len(params.Statuses) > 0 {
		status := strings.ToLower(thread.Status.Type)
		found := false
		for _, want := range params.Statuses {
			if strings.EqualFold(normalizeThreadListStatusFilter(want), status) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if len(params.SourceIDs) > 0 && !slices.Contains(params.SourceIDs, thread.Source) {
		return false
	}
	return true
}

func appThreadMatches(thread appwire.Thread, params appwire.ThreadListParams) bool {
	if !appThreadFiltersMatch(thread, params) {
		return false
	}
	q := strings.ToLower(strings.TrimSpace(params.SearchTerm))
	if q == "" {
		return true
	}
	haystack := strings.ToLower(strings.Join([]string{
		thread.ID,
		thread.SessionID,
		thread.Name,
		thread.Preview,
		thread.CWD,
		thread.Path,
		thread.ModelProvider,
		thread.Evener.Profile,
	}, " "))
	return strings.Contains(haystack, q)
}

func normalizeThreadListStatusFilter(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "active":
		return appwire.ThreadStatusActive
	case "notloaded":
		return appwire.ThreadStatusNotLoaded
	case "systemerror":
		return appwire.ThreadStatusSystemError
	default:
		return strings.ToLower(strings.TrimSpace(status))
	}
}
