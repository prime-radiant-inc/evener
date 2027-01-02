package hub

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
)

// The resource limits are protocol limits, rather than UI preferences. Keeping
// them next to the projector makes every representation use the same guard.
const (
	maxNavigationSectionRows   = 50
	maxNavigationCatalogRows   = 100
	maxNavigationChildren      = 50
	maxNavigationNodes         = 2_000
	maxNavigationDepth         = 32
	maxNavigationResponseBytes = 2 * 1024 * 1024
	maxNavigationManifestBytes = 256 * 1024
	maxNavigationCatalogBytes  = 512 * 1024

	maxNavigationTitleRunes      = 200
	maxNavigationLabelRunes      = 512
	maxNavigationIdentityBytes   = 1_024
	maxNavigationWorkingDirBytes = 4_096
	// maxNavigationProjectSources bounds a project summary's owning-source
	// list: the navigation inputs already cap configured sources at 64, and the
	// controller's own source is the one extra entry a merged project adds.
	maxNavigationProjectSources = 65
	// maxNavigationProjectMembers bounds the per-source member list a project
	// coalesced across hosts by repository may carry. A repository with more
	// members stays as separate projects rather than truncating the owners a
	// mutation would have to address.
	maxNavigationProjectMembers = 256
)

type navigationResourceKind string

const (
	navigationResourceManifest         navigationResourceKind = "manifest"
	navigationResourceLive             navigationResourceKind = "live"
	navigationResourceNeedsYou         navigationResourceKind = "needs_you"
	navigationResourcePinCatalog       navigationResourceKind = "pin_catalog"
	navigationResourcePinSection       navigationResourceKind = "pin_section"
	navigationResourceProjects         navigationResourceKind = "projects"
	navigationResourceArchivedProjects navigationResourceKind = "archived_projects"
	navigationResourceTestRuns         navigationResourceKind = "test_runs"
	navigationResourceProject          navigationResourceKind = "project"
	navigationResourceProjectPage      navigationResourceKind = "project_page"
	navigationResourceLocation         navigationResourceKind = "location"
)

// navigationCatalogOrder is the order a key held by several catalogs resolves
// in: a read of the key names the first catalog holding it. Only an
// unresolved directory's "no-project" key can be in more than one. Each call
// returns a fresh slice, so no caller can change the order for another.
func navigationCatalogOrder() []navigationResourceKind {
	return []navigationResourceKind{navigationResourceProjects, navigationResourceArchivedProjects, navigationResourceTestRuns}
}

// navigationResourceKey describes one immutable navigation representation. It
// contains decoded, validated values only; HTTP parsing belongs to its handler.
type navigationResourceKey struct {
	Kind       navigationResourceKind
	ID         string
	SectionID  string
	ProjectKey string
	// Catalog narrows a project or project page read to one catalog's
	// project; empty reads the first catalog holding the key.
	Catalog navigationResourceKind
	Tier    string
	// SortKey orders a project or project page's sessions: "" is the default
	// newest-created order, and "lastActivity" orders by recent activity.
	SortKey    string
	Offset     uint32
	Limit      uint32
	Generation string
	Revision   uint64
}

// navigationFingerprint is the semantic content fingerprint used by the
// service/cache layer. It intentionally excludes no projection fields: it is
// computed from the exact resource payload returned by Resource.
type navigationFingerprint [sha256.Size]byte

// navigationBuildInputs is the complete immutable decoration boundary for the
// pure projector. Store reads, project resolution, clock reads, and WebServer
// methods must happen before this value is assembled.
type navigationBuildInputs struct {
	GenerationID string
	Revision     uint64
	Tree         hubcore.Tree
	LiveEntries  []hubcore.LiveEntry
	// SessionProjects maps each session to the project the tree files it under,
	// the identity a listing or a send keys the session by.
	SessionProjects map[string]identifier.Project
	// OrdinarySubagents confirms the role of children omitted from the tree.
	OrdinarySubagents map[string]bool
	Sources           []hubapi.Source
	AttentionSummary  hubapi.AttentionSummary

	// These maps are decorations captured with Tree. IDs may be a node ID or its
	// canonical ref; projection checks both without consulting a live roster.
	Live            map[string]bool
	Renameable      map[string]bool
	SessionFavorite map[string]bool
	ProjectFavorite map[string]bool
	// DeletesChildren names the ACP roots whose delete removes child transcripts.
	DeletesChildren map[string]bool
	// PinSections and PinAssignments are used when callers retain the durable
	// pin snapshot. PinAssignments is keyed by the (source, session id) pair a
	// pin is stored under, so one source's pin never decorates another source's
	// row that shares its bare ID.
	PinSections    []hubcore.PinSection
	PinAssignments map[hubcore.ArchiveKey]hubcore.SessionPin
	// SessionSeen is the hub's seen-through markers and their epoch, captured
	// with Tree. A live row's unseen flag is computed against it (S4).
	SessionSeen hubcore.SessionSeenSnapshot
}

type navigationProjection struct {
	inputs        navigationBuildInputs
	manifest      hubapi.NavigationManifest
	live          []hubcore.TreeNode
	needsYou      []hubcore.TreeNode
	pinCandidates []hubcore.TreeNode
	pinSections   []navigationPinSection
	pinSectionIDs map[string]bool
	projects      map[string]hubcore.TreeProject
	catalogs      map[navigationResourceKind][]hubcore.TreeProject
	locations     map[string]hubapi.NavigationSessionLocation
	// After Clear, the location follows the workspace ref while recorded
	// projects follow the answering session. Either ref can address that row.
	clearHolders map[string]navigationClearHolder
	// alias, when set on a per-request copy, is the location served for a ref
	// that is not an indexed row. See NavigationService.aliasProjectionLocked.
	alias *hubapi.NavigationSessionLocation
	// offlineSources is the set of manifest source IDs whose connection state
	// is down, indexed once per projection so every row can answer "is my
	// source unreachable?" from the same capture the manifest serves.
	offlineSources map[string]bool
	// archivedLists caches archive snapshots by catalog, project and order
	// key: the projection never changes once built, and paging a long list
	// would otherwise fingerprint the whole list on every page. It is lazy on
	// purpose: archived rows stay out of the build-time fingerprint pass, so a
	// build never hashes every archive. Nil (a projection not made by
	// buildNavigationProjection) caches nothing.
	archivedLists *sync.Map
}

type navigationPinSection struct {
	id          string
	name        string
	memberCount int
	rows        []hubcore.TreeNode
}

// buildNavigationProjection has no ambient dependencies and checks ctx across
// every potentially large collection and recursive walk. The supplied tree is
// already ordered and tiered by hubcore; this function only adds wire shaping,
// pin/favorite decorations, bounds, and indexes.
func buildNavigationProjection(ctx context.Context, inputs navigationBuildInputs) (navigationProjection, error) {
	if err := validateNavigationInputsContext(ctx, inputs); err != nil {
		return navigationProjection{}, err
	}
	cloned, err := cloneNavigationInputs(ctx, inputs)
	if err != nil {
		return navigationProjection{}, err
	}
	p := navigationProjection{inputs: cloned, pinSectionIDs: make(map[string]bool), projects: make(map[string]hubcore.TreeProject), catalogs: make(map[navigationResourceKind][]hubcore.TreeProject), locations: make(map[string]hubapi.NavigationSessionLocation), offlineSources: offlineSourceIDs(cloned.Sources), archivedLists: &sync.Map{}}
	p.live = p.prioritizeLiveProjectManagers(p.inputs.Tree.Live)
	p.needsYou = p.prioritizeLiveProjectManagers(p.inputs.Tree.NeedsYou)
	p.pinCandidates, err = navigationPinCandidatesContext(ctx, p.inputs.Tree)
	if err != nil {
		return navigationProjection{}, err
	}
	for _, section := range p.inputs.PinSections {
		if err := ctx.Err(); err != nil {
			return navigationProjection{}, err
		}
		p.pinSectionIDs[section.ID] = true
	}

	buckets, err := navigationMergeProjectBucketsWithFitContext(ctx, navigationProjectBuckets(p.inputs.Tree), func(catalog navigationResourceKind, project hubcore.TreeProject) bool {
		return navigationProjectRowFitsV3Snapshot(catalog, p.inputs.GenerationID, p.projectSummary(project))
	})
	if err != nil {
		return navigationProjection{}, err
	}
	p.catalogs[navigationResourceProjects] = append([]hubcore.TreeProject(nil), buckets.active...)
	p.catalogs[navigationResourceArchivedProjects] = append([]hubcore.TreeProject(nil), buckets.archived...)
	// test_runs stays present and empty for older clients until the next protocol break.
	p.catalogs[navigationResourceTestRuns] = []hubcore.TreeProject{}
	// A same-key project of a later catalog is shadowed: its sessions are
	// still located under the key, but a read of the key does not return them.
	for _, kind := range navigationCatalogOrder() {
		for _, project := range p.catalogs[kind] {
			if err := ctx.Err(); err != nil {
				return navigationProjection{}, err
			}
			if _, claimed := p.projects[project.Key]; !claimed {
				p.projects[project.Key] = project
			}
		}
	}
	p.pinSections, err = p.buildPinSectionsContext(ctx)
	if err != nil {
		return navigationProjection{}, err
	}
	p.manifest = hubapi.NavigationManifest{
		GenerationID:     p.inputs.GenerationID,
		Revision:         p.inputs.Revision,
		Sources:          navigationSources(p.inputs.Sources),
		AttentionSummary: p.inputs.AttentionSummary,
		Sections: hubapi.NavigationSections{
			Live:        hubapi.NavigationResourceDescriptor{Count: len(p.live)},
			NeedsYou:    hubapi.NavigationResourceDescriptor{Count: len(p.needsYou)},
			PinSections: hubapi.NavigationResourceDescriptor{Count: len(p.pinSections)},
		},
		Catalogs: hubapi.NavigationCatalogs{
			Projects:         hubapi.NavigationResourceDescriptor{Count: len(p.catalogs[navigationResourceProjects])},
			ArchivedProjects: hubapi.NavigationResourceDescriptor{Count: len(p.catalogs[navigationResourceArchivedProjects])},
			TestRuns:         hubapi.NavigationResourceDescriptor{Count: len(p.catalogs[navigationResourceTestRuns])},
		},
	}
	if err := navigationJSONWithin(p.manifest, maxNavigationManifestBytes); err != nil {
		return navigationProjection{}, fmt.Errorf("navigation manifest: %w", err)
	}
	p.clearHolders = make(map[string]navigationClearHolder)
	if err := p.indexLocationsContext(ctx); err != nil {
		return navigationProjection{}, err
	}
	return p, nil
}

func cloneNavigationInputs(ctx context.Context, in navigationBuildInputs) (navigationBuildInputs, error) {
	if err := ctx.Err(); err != nil {
		return navigationBuildInputs{}, err
	}
	out := in
	out.Sources = append([]hubapi.Source(nil), in.Sources...)
	out.LiveEntries = cloneNavigationLiveEntries(in.LiveEntries)
	out.SessionProjects = maps.Clone(in.SessionProjects)
	out.OrdinarySubagents = maps.Clone(in.OrdinarySubagents)
	cloneBool := func(values map[string]bool) (map[string]bool, error) {
		result := make(map[string]bool, len(values))
		for key, value := range values {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			result[key] = value
		}
		return result, nil
	}
	var err error
	if out.Live, err = cloneBool(in.Live); err != nil {
		return navigationBuildInputs{}, err
	}
	if out.Renameable, err = cloneBool(in.Renameable); err != nil {
		return navigationBuildInputs{}, err
	}
	if out.SessionFavorite, err = cloneBool(in.SessionFavorite); err != nil {
		return navigationBuildInputs{}, err
	}
	if out.ProjectFavorite, err = cloneBool(in.ProjectFavorite); err != nil {
		return navigationBuildInputs{}, err
	}
	if out.DeletesChildren, err = cloneBool(in.DeletesChildren); err != nil {
		return navigationBuildInputs{}, err
	}
	out.PinSections = append([]hubcore.PinSection(nil), in.PinSections...)
	out.PinAssignments = make(map[hubcore.ArchiveKey]hubcore.SessionPin, len(in.PinAssignments))
	for key, assignment := range in.PinAssignments {
		if err := ctx.Err(); err != nil {
			return navigationBuildInputs{}, err
		}
		out.PinAssignments[key] = assignment
	}
	out.SessionSeen = in.SessionSeen.Clone()
	out.Tree, err = in.Tree.SnapshotContext(ctx)
	if err != nil {
		return navigationBuildInputs{}, err
	}
	return out, nil
}

func cloneNavigationLiveEntries(in []hubcore.LiveEntry) []hubcore.LiveEntry {
	if in == nil {
		return nil
	}
	out := make([]hubcore.LiveEntry, len(in))
	for i, entry := range in {
		out[i] = hubcore.CloneLiveEntry(entry)
	}
	return out
}

// navigationMergeProjectBucketsContext collapses tree projects that present
// the same wire Key onto the single catalog entry that Key can address.
//
// A project's Key is its address on the wire: the client reads the project
// detail, and archives, favorites, or deletes the project, by (source, Key).
// The tree groups sessions by canonical project identity, but its Key is the
// canonical identifier.Project.ID only when the working directory resolved;
// sessions that resolve to no project all present the shared "no-project" key
// while keeping their own grouping path, so one tree can hand the catalogs
// several distinct projects that present one Key.
//
// The invariant is one entity key per catalog PAGE, not one per tree. Two rows
// in one page with one Key collapse onto a single entity key, and
// hubapi.NavigationSnapshot.Validate then rejects the graph with "duplicate
// navigation entity key" (the root container's repeated child would read as
// multiple parents next), which validateNavigationResourceSnapshot reports as
// the "graph" category. Live, that is what one attached host triggered: the
// host's threads live in directories the controller cannot resolve, each
// minting a "no-project" group, so the manifest read succeeded while
// archived_projects answered an internal error.
//
// The buckets are not merely a display list, and that is why the duplicate
// groups must be MERGED rather than discarded: they are the sole source of the
// catalog slices and manifest counts, of the p.projects map (all built in
// buildNavigationProjection), and of the location index that
// indexLocationsContext walks to mint a hubapi.NavigationSessionLocation per
// session. Dropping a duplicate group therefore does not just trim
// a row: its sessions vanish from the catalog and from their project entry, and
// a location lookup for one of them answers "not found" - a silent session loss
// that is worse than the visible error it replaces.
//
// Each Key is therefore merged within its own bucket, in the tree's own
// deterministic order (active, then archived): the first group
// keeps the row's identity and position, and every later group with that Key is
// folded into it, carrying every session from every group. Merging is per
// bucket, never across them, because each catalog page is validated on its own:
// a Key repeated in active and archived is two independent, individually valid
// pages, and collapsing across buckets would empty an unrelated catalog. The
// fold rule is documented on navigationMergeProjectContext; this is the
// general "one addressable project per Key per page" rule, not a branch on how
// many sources exist.
//
// This is the bounded form the projection build runs: every loop the merge
// walks checks ctx, so a canceled build stops inside the merge instead of
// folding a large duplicate-Key tree to completion.
func navigationMergeProjectBucketsContext(ctx context.Context, buckets navigationProjectBucket) (navigationProjectBucket, error) {
	return navigationMergeProjectBucketsWithFitContext(ctx, buckets, nil)
}

func navigationMergeProjectBucketsWithFitContext(ctx context.Context, buckets navigationProjectBucket, fits func(navigationResourceKind, hubcore.TreeProject) bool) (navigationProjectBucket, error) {
	if err := ctx.Err(); err != nil {
		return navigationProjectBucket{}, err
	}
	// A directory key is shared by the tree rows that hold it, in either
	// catalog, counted before any row coalesces: a row that coalesces into a
	// repository row takes that row's key and no longer holds its directory
	// key, so counting afterwards would let a host's row of that directory fall
	// back onto the controller's bare key once the controller's row of the same
	// directory coalesced away. Counted over the tree's rows, a split row's key
	// does not change when another row of its directory moves between catalogs
	// or into a repository row.
	rowsSharingKey := make(map[string]int, len(buckets.active)+len(buckets.archived))
	for _, project := range buckets.all() {
		if err := ctx.Err(); err != nil {
			return navigationProjectBucket{}, err
		}
		rowsSharingKey[project.Key]++
	}
	active, err := navigationCoalesceRepositoryProjectsContext(ctx, buckets.active, navigationResourceProjects, fits)
	if err != nil {
		return navigationProjectBucket{}, err
	}
	archived, err := navigationCoalesceRepositoryProjectsContext(ctx, buckets.archived, navigationResourceArchivedProjects, fits)
	if err != nil {
		return navigationProjectBucket{}, err
	}
	active, err = navigationFoldProjectRowsUnderDistinctKeysContext(ctx, active, navigationResourceProjects, rowsSharingKey)
	if err != nil {
		return navigationProjectBucket{}, err
	}
	archived, err = navigationFoldProjectRowsUnderDistinctKeysContext(ctx, archived, navigationResourceArchivedProjects, rowsSharingKey)
	if err != nil {
		return navigationProjectBucket{}, err
	}
	// Re-sort each bucket by name - hubcore's own project order - so a merged
	// row's position agrees with the sidebar's list.
	navigationSortProjectsByName(active)
	navigationSortProjectsByName(archived)
	return navigationProjectBucket{active: active, archived: archived}, nil
}

// navigationFoldProjectRowsUnderDistinctKeysContext turns one catalog's
// coalesced rows into the rows it serves, in two steps. The rows that remain
// after the rows sharing a repository across hosts have merged take a display
// key of their own wherever hosts recorded different repositories for one
// directory, so the fold by key that follows cannot merge them, and only then
// does the fold run. rowsSharingKey counts, per directory key, the tree rows
// that hold it across both catalogs, before any row coalesced.
func navigationFoldProjectRowsUnderDistinctKeysContext(ctx context.Context, rows []hubcore.TreeProject, catalog navigationResourceKind, rowsSharingKey map[string]int) ([]hubcore.TreeProject, error) {
	merged, err := navigationDistinctKeysForRepositorySplitRowsContext(ctx, rows, catalog, rowsSharingKey)
	if err != nil {
		return nil, err
	}
	return navigationMergeProjectGroupsContext(ctx, merged)
}

// navigationSortProjectsByName orders projects by name, matching hubcore's
// project order. The comparator is total over distinct projects.
func navigationSortProjectsByName(projects []hubcore.TreeProject) {
	slices.SortStableFunc(projects, hubcore.ProjectNameCompare)
}

// navigationMergeProjectGroupsContext merges the projects that share a Key
// inside one bucket, keeping the position of each Key's first appearance. A
// project whose Key is unique is returned unchanged, so the common case keeps
// the tree's own value - including the private uncapped tier slices that the
// merge below cannot carry across a rebuilt value.
//
// The fold is single-pass: all of a Key's colliding groups reach ONE
// navigationMergeProjectContext call, which unions each tier across every
// group at once. Folding pair by pair instead re-read, re-appended, and
// re-sorted the accumulated row's whole tier on every collision, so a Key
// with k groups paid k re-sorts of a tier that kept growing - quadratic in
// the colliding groups, which the live "no-project" shape makes unbounded.
// The two agree on the result: every merged field combines associatively in
// the tree's own group order, and the tier sort is stable (see
// navigationMergeProjectContext).
func navigationMergeProjectGroupsContext(ctx context.Context, projects []hubcore.TreeProject) ([]hubcore.TreeProject, error) {
	at := make(map[string]int, len(projects))
	var collisions map[int][]hubcore.TreeProject
	out := make([]hubcore.TreeProject, 0, len(projects))
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if index, ok := at[project.Key]; ok {
			if collisions == nil {
				collisions = make(map[int][]hubcore.TreeProject)
			}
			collisions[index] = append(collisions[index], project)
			continue
		}
		at[project.Key] = len(out)
		out = append(out, project)
	}
	for index, groups := range collisions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		merged, err := navigationMergeProjectContext(ctx, out[index], groups)
		if err != nil {
			return nil, err
		}
		out[index] = merged
	}
	return out, nil
}

// navigationMergeProjectContext folds the groups in next - every one of which
// presents first.Key - into first, and returns the single row they collapse to.
//
// The first group owns the row's rendered identity - Name, WorkingDir, Key, and
// the IsArchived flag - so a merged row keeps one stable label and address.
// Everything else is combined the way the projection's consumers read the
// struct:
//
//   - Current / Recent / Archived are the union of every group's rows, ordered
//     the way hubcore orders its own tiers (newest created first: CreatedAt
//     desc, then title, then ID - ProjectSessionOrderLess).
//     The per-tier overflow counts (MoreCurrent / MoreRecent / MoreArchived)
//     are recomputed against maxSidebarSessionsPerTier rather than summed:
//     More* is how many rows of the union lie beyond the cap a tree-built
//     project keeps public, so a merged row states the same overflow a
//     tree-built project holding the same sessions would. Summing the groups'
//     counts was wrong because a group's own More* is zero whenever that group
//     fits the cap, even when the merged union does not - the counts then
//     described rows already present in the very slice they claimed to be
//     beyond.
//   - Each tier is read through TierRows, so a group whose private uncapped
//     slice holds more than maxSidebarSessionsPerTier rows contributes all of
//     them, and the union is kept whole in the rebuilt value's public tier:
//     the merge must not cap it away. TierRows falls back to the public tier
//     once the merge cannot carry the private slices forward, and both the
//     project detail's paging and the service's logical fingerprints read
//     TierRows, so a capped public tier would drop every row past the cap from
//     paging and from change detection - the silent session loss this merge
//     exists to prevent.
//   - LastActivity takes the later moment, and Age comes with it.
//   - RollupState takes the higher hubapi.RollupRank, and RollupLive / RollupAttn
//     add, so the merged header still counts every working and awaiting session.
//   - Sources is the distinct union, sorted like hubcore's own
//     sortedDecisionSources, because archive and favorite decisions are keyed by
//     (source, Key) and the read path must consult every contributing source.
//   - Repository is the one origin every group recorded, and "" once any group
//     recorded none or a different one. The tree decides a directory's
//     repository among its own host's sessions only, so a merged row speaks for
//     every host only when they agree; otherwise it carries none, and nothing
//     coalesces the directory by an origin one host lent the other. Rows the
//     tree kept apart at a shared directory key never reach this fold:
//     navigationDistinctKeysForRepositorySplitRowsContext keys apart every
//     such row except the controller's own, which is alone under the bare key.
//     The rule therefore folds the "no-project" rows, whose directories were
//     never resolved.
//   - Expanded is the OR, matching its own "RollupLive > 0 || RollupAttn > 0"
//     rule.
//   - Worktrees adds: the delete confirmation's distinct-worktree count can only
//     grow when more sessions join the project. It is a distinct-PATH count and
//     the struct carries the count alone, not the paths, so a worktree path two
//     merged groups share is counted once per group: the merged value is an
//     upper bound on the distinct paths, not the exact count.
//
// The scalar folds and the tier unions are computed in one pass over the
// groups, in the tree's own order; folding the same groups pair by pair
// produces the same value, because every field combines associatively and the
// tier comparator is a total order.
func navigationMergeProjectContext(ctx context.Context, first hubcore.TreeProject, next []hubcore.TreeProject) (hubcore.TreeProject, error) {
	lastActivity, age := first.LastActivity, first.Age
	rollupState := first.RollupState
	rollupLive, rollupAttn := first.RollupLive, first.RollupAttn
	worktrees, expanded, sources := first.Worktrees, first.Expanded, first.Sources
	repository := first.Repository
	for _, group := range next {
		if err := ctx.Err(); err != nil {
			return hubcore.TreeProject{}, err
		}
		if group.LastActivity.After(lastActivity) {
			lastActivity, age = group.LastActivity, group.Age
		}
		if hubapi.RollupRankWord(group.RollupState) > hubapi.RollupRankWord(rollupState) {
			rollupState = group.RollupState
		}
		rollupLive += group.RollupLive
		rollupAttn += group.RollupAttn
		worktrees += group.Worktrees
		expanded = expanded || group.Expanded
		sources = navigationMergeProjectSources(sources, group.Sources)
		if group.Repository != first.Repository {
			repository = ""
		}
	}
	current, err := navigationMergeProjectTierContext(ctx, first, next, "current")
	if err != nil {
		return hubcore.TreeProject{}, err
	}
	recent, err := navigationMergeProjectTierContext(ctx, first, next, "recent")
	if err != nil {
		return hubcore.TreeProject{}, err
	}
	archived, err := navigationMergeProjectTierContext(ctx, first, next, "archived")
	if err != nil {
		return hubcore.TreeProject{}, err
	}
	return hubcore.TreeProject{
		Name:         first.Name,
		Key:          first.Key,
		WorkingDir:   first.WorkingDir,
		Repository:   repository,
		Current:      current,
		Recent:       recent,
		Archived:     archived,
		IsArchived:   first.IsArchived,
		LastActivity: lastActivity,
		RollupState:  rollupState,
		RollupLive:   rollupLive,
		RollupAttn:   rollupAttn,
		Sources:      sources,
		Expanded:     expanded,
		// The overflow is derived from the merged tiers, not per group: More*
		// must describe the rows the tier actually holds.
		MoreCurrent:  navigationTierOverflow(len(current), hubcore.SidebarSessionPageSize),
		MoreRecent:   navigationTierOverflow(len(recent), hubcore.SidebarSessionPageSize),
		MoreArchived: navigationTierOverflow(len(archived), hubcore.SidebarSessionPageSize),
		Age:          age,
		Worktrees:    worktrees,
	}, nil
}

// navigationMergeProjectTierContext returns one tier across every group that
// shares a Key: the full union in the tree's own order.
//
// It reads TierRows rather than the public slice because a tree-built project
// keeps its overflow in the private uncapped tier, and the merged project must
// carry that overflow too. The union must then be re-ordered: each group is
// internally newest-created-first, but appending one group after the other is
// not globally ordered, so the merge sorts by the field and tie-break the tree
// and capTier rely on (hubcore.ProjectTreeNodeLess). Sorting the concatenated
// union once - rather than re-sorting the accumulated rows after each group
// folds in - keeps the tier linear in its rows, and matches what folding pair
// by pair produces, because the sort is stable and the groups concatenate in
// the tree's own order. The rows are returned whole - the caller keeps every one
// in the public tier, which is what TierRows falls back to - so the caller
// derives the tier's overflow with navigationTierOverflow.
func navigationMergeProjectTierContext(ctx context.Context, first hubcore.TreeProject, next []hubcore.TreeProject, tier string) ([]hubcore.TreeNode, error) {
	firstRows, _ := first.TierRows(tier)
	size := len(firstRows)
	for _, group := range next {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rows, _ := group.TierRows(tier)
		size += len(rows)
	}
	rows := make([]hubcore.TreeNode, 0, size)
	rows = append(rows, firstRows...)
	for _, group := range next {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		groupRows, _ := group.TierRows(tier)
		rows = append(rows, groupRows...)
	}
	// The sort below is the tier's dominant step and cannot observe ctx, so
	// surface a cancellation that arrived during the concatenation before
	// starting it, the way the entry checks of the bounded forms do.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, hubcore.ProjectTreeNodeCompare)
	return rows, nil
}

// navigationTierOverflow is the per-tier overflow a tree-built project reports
// for n rows: how many lie beyond the cap it keeps public. It mirrors hubcore's
// capTier overflow return (capTier is unexported) without slicing the rows
// away, because a merged tier must keep every row for TierRows.
func navigationTierOverflow(n, capacity int) int {
	if n <= capacity {
		return 0
	}
	return n - capacity
}

// navigationProjectRowFitsV3Snapshot reports whether one project summary fits
// alone in the full v3 snapshot response for its catalog, including the
// normalized graph and response envelope the wire carries.
func navigationProjectRowFitsV3Snapshot(catalog navigationResourceKind, generationID string, summary hubapi.NavigationProjectSummary) bool {
	// Probe with the largest valid wire revision so the temporary snapshot
	// validates and conservatively includes the longest metadata digits, even
	// while the projection itself is built at revision 0.
	probeRevision := maxNavigationSafeInteger
	key := navigationResourceKey{Kind: catalog, Offset: 0, Limit: maxNavigationCatalogRows}
	page := hubapi.NavigationProjectCatalog{
		GenerationID: generationID, Revision: probeRevision,
		Projects: hubapi.NavigationArray[hubapi.NavigationProjectSummary]{summary}, Remaining: 0,
	}
	snapshot, err := normalizeNavigationResource(key, page)
	if err != nil {
		return false
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return false
	}
	response := appwire.NavigationReadResponse{
		Status: "ok", Representation: appwire.NavigationRepresentationSnapshot,
		GenerationID: generationID, Revision: probeRevision, ETag: navigationETag(key, generationID, probeRevision),
		Data: data,
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return false
	}
	return len(encoded) <= navigationV3ResponseLimit(catalog)
}

// navigationProjectRowFitsCatalog reports whether one project row fits alone
// in its catalog's v3 snapshot response: the budget the rail applies before
// it coalesces rows across hosts, probed with a generation of its own so a
// caller without a projection (project delete) applies the same budget.
func navigationProjectRowFitsCatalog(catalog navigationResourceKind, project hubcore.TreeProject) bool {
	const probeGeneration = "00112233445566778899aabbccddeeff"
	probe := navigationProjection{inputs: navigationBuildInputs{GenerationID: probeGeneration}}
	return navigationProjectRowFitsV3Snapshot(catalog, probeGeneration, probe.projectSummary(project))
}

// navigationCoalesceRepositoryProjectsContext merges projects in one bucket
// whose sessions recorded the same normalized git repository when their owners
// span more than one host. It runs on the rows the tree emits, each still
// holding only its own sources' sessions, and takes each repository's members
// from hubcore.BuildRepositoryIndex built from those same rows, so a merged row
// lists exactly the members a project action addresses. Projects in one
// directory already share a canonical key and were folded by the tree;
// different paths on different hosts arrive as separate keys and become one
// repository row. A repository that one row already holds is left alone, as is
// one whose member list would exceed maxNavigationProjectMembers. The
// unresolved "no-project" catch-all is never coalesced: its key cannot address
// a project mutation, so it stays browseable under its existing row.
func navigationCoalesceRepositoryProjectsContext(ctx context.Context, projects []hubcore.TreeProject, catalog navigationResourceKind, fits func(navigationResourceKind, hubcore.TreeProject) bool) ([]hubcore.TreeProject, error) {
	index := hubcore.BuildRepositoryIndex(projects)
	rowsByRepository := make(map[string][]int, len(index))
	for at, project := range projects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if repository := project.Repository; repository != "" && project.Key != "no-project" {
			rowsByRepository[repository] = append(rowsByRepository[repository], at)
		}
	}
	if len(rowsByRepository) == 0 {
		return projects, nil
	}
	replaced := make(map[int]hubcore.TreeProject)
	skipped := make(map[int]bool)
	for repository, indices := range rowsByRepository {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(indices) < 2 {
			continue
		}
		members := index[repository]
		if len(members) > maxNavigationProjectMembers || !navigationMembersSpanHosts(members) {
			continue
		}
		group := make([]hubcore.TreeProject, 0, len(indices))
		for _, at := range indices {
			group = append(group, projects[at])
		}
		merged, err := navigationMergeProjectContext(ctx, group[0], group[1:])
		if err != nil {
			return nil, err
		}
		key := identifier.RepositoryProjectIDForScope(repository, string(catalog))
		if key == "" {
			continue
		}
		identity := group[0]
		for _, candidate := range group {
			if navigationProjectHasLocalOwner(candidate) {
				identity = candidate
				break
			}
		}
		merged.Key = key
		merged.Repository = repository
		merged.Name = identity.Name
		merged.WorkingDir = identity.WorkingDir
		merged.Members = members
		if fits != nil && !fits(catalog, merged) {
			continue
		}
		replaced[indices[0]] = merged
		for _, other := range indices[1:] {
			skipped[other] = true
		}
	}
	out := make([]hubcore.TreeProject, 0, len(projects))
	for at, project := range projects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if skipped[at] {
			continue
		}
		if merged, ok := replaced[at]; ok {
			out = append(out, merged)
			continue
		}
		out = append(out, project)
	}
	return out, nil
}

// navigationDistinctKeysForRepositorySplitRowsContext gives a row that
// shares its key with another row a display key of its own, so the fold by
// key cannot merge them. The tree keeps such rows apart because the hosts
// sharing that directory recorded different repositories for it, or none at
// all, and has already folded the rows that share a key and recorded equal
// repositories, so no two rows reach this step with the same repository and
// the same original directory key. A row of another host takes a key scoped by
// its repository, the catalog and the directory, and lists one member per
// source it holds, so a project action still addresses its source and
// directory key. The controller's own row keeps its directory key untouched:
// a client holding the bare key, such as a saved location or per-key UI state,
// must still find the controller's own project there, and a bare key cannot
// address a remote row. A row that recorded no repository has none to scope
// by, so its key is scoped by the catalog, its directory key and its sources
// instead. The "no-project" rows are left alone: their key addresses no
// project, so nothing could address them apart, and they fold into one row
// as before.
//
// rowsSharingKey counts, per directory key, the tree rows that hold it across
// both catalogs, before any row coalesced, so a row takes a key of its own
// whenever another tree row shares its directory key, even one that later
// coalesces into a repository row.
func navigationDistinctKeysForRepositorySplitRowsContext(ctx context.Context, projects []hubcore.TreeProject, catalog navigationResourceKind, rowsSharingKey map[string]int) ([]hubcore.TreeProject, error) {
	out := slices.Clone(projects)
	for at, project := range out {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if project.Key == "no-project" || rowsSharingKey[project.Key] < 2 || navigationProjectHasLocalOwner(project) {
			continue
		}
		// Sources is sorted and distinct, as the tree and the merge leave it,
		// so the members come out in the index's source, key, directory order.
		members := make([]hubcore.TreeProjectMember, 0, len(project.Sources))
		for _, source := range project.Sources {
			members = append(members, hubcore.TreeProjectMember{Key: project.Key, Source: source, WorkingDir: project.WorkingDir})
		}
		project.Members = members
		if project.Repository == "" {
			project.Key = identifier.SourceProjectIDForScope(project.Key, project.Sources, string(catalog))
		} else {
			project.Key = identifier.RepositoryProjectIDForScope(project.Repository, string(catalog)+"\x00"+project.Key)
		}
		out[at] = project
	}
	return out, nil
}

func navigationMembersSpanHosts(members []hubcore.TreeProjectMember) bool {
	sources := make(map[string]bool)
	for _, member := range members {
		sources[member.Source] = true
	}
	return len(sources) > 1
}

// navigationProjectHasLocalOwner reports whether the controller's own sessions
// own a share of the project: a row the tree built names the controller among
// its sources as "", and a row built without sources is the controller's own.
func navigationProjectHasLocalOwner(project hubcore.TreeProject) bool {
	return len(project.Sources) == 0 || slices.Contains(project.Sources, "")
}

// navigationMergeProjectSources is the distinct, sorted union of two projects'
// owning sources. The result is nil when neither group names a source, so a
// controller-local project keeps the zero value that navigationProjectSources
// spells as "no sources".
func navigationMergeProjectSources(first, next []string) []string {
	if len(first) == 0 && len(next) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(first)+len(next))
	out := make([]string, 0, len(first)+len(next))
	for _, sources := range [][]string{first, next} {
		for _, source := range sources {
			if seen[source] {
				continue
			}
			seen[source] = true
			out = append(out, source)
		}
	}
	slices.Sort(out)
	return out
}

func cloneNavigationNodesContext(ctx context.Context, nodes []hubcore.TreeNode) ([]hubcore.TreeNode, error) {
	out := make([]hubcore.TreeNode, len(nodes))
	for index, node := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out[index] = node
		children, err := cloneNavigationNodesContext(ctx, node.Children)
		if err != nil {
			return nil, err
		}
		out[index].Children = children
	}
	return out, nil
}

func navigationPinCandidatesContext(ctx context.Context, tree hubcore.Tree) ([]hubcore.TreeNode, error) {
	// Tree.PinCandidates reads hubcore's retained uncapped slices. Snapshot
	// fixtures and deserialized trees may only have exported tier fields, so use
	// TierRows and retain the same session eligibility here.
	seen := make(map[string]bool)
	out := make([]hubcore.TreeNode, 0)
	appendNode := func(node hubcore.TreeNode) {
		if node.ID == "" || node.Kind != "session" || seen[node.ID] {
			return
		}
		seen[node.ID] = true
		out = append(out, node)
	}
	appendRows := func(rows []hubcore.TreeNode) error {
		for _, node := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			appendNode(node)
		}
		return nil
	}
	if err := appendRows(tree.PinCandidates()); err != nil {
		return nil, err
	}
	for _, project := range append(append([]hubcore.TreeProject(nil), tree.Projects...), tree.ArchivedProjects...) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, tier := range []string{"current", "recent", "archived"} {
			rows, _ := project.TierRows(tier)
			if err := appendRows(rows); err != nil {
				return nil, err
			}
		}
	}
	cloned, err := cloneNavigationNodesContext(ctx, out)
	return cloned, err
}

func validateNavigationInputsContext(ctx context.Context, inputs navigationBuildInputs) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateNavigationIdentity("generation", inputs.GenerationID, false); err != nil {
		return err
	}
	if len(inputs.Sources) > 64 {
		return fmt.Errorf("navigation has %d sources, maximum is 64", len(inputs.Sources))
	}
	for _, source := range inputs.Sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := validateNavigationIdentity("source ID", source.ID, false); err != nil {
			return err
		}
		if err := validateNavigationIdentity("source kind", source.Kind, false); err != nil {
			return err
		}
	}
	for _, section := range inputs.PinSections {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := validateNavigationIdentity("pin section ID", section.ID, false); err != nil {
			return err
		}
	}
	for _, project := range append(append([]hubcore.TreeProject(nil), inputs.Tree.Projects...), inputs.Tree.ArchivedProjects...) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := validateNavigationIdentity("project key", project.Key, false); err != nil {
			return err
		}
		for _, tier := range []string{"current", "recent", "archived"} {
			rows, ok := project.TierRows(tier)
			if !ok {
				return fmt.Errorf("project %q has invalid %s tier", project.Key, tier)
			}
			if err := validateNavigationNodesContext(ctx, rows); err != nil {
				return err
			}
		}
	}
	if err := validateNavigationNodesContext(ctx, inputs.Tree.Live); err != nil {
		return err
	}
	return validateNavigationNodesContext(ctx, inputs.Tree.NeedsYou)
}

func navigationSources(sources []hubapi.Source) hubapi.NavigationArray[hubapi.Source] {
	out := make(hubapi.NavigationArray[hubapi.Source], 0, len(sources))
	for _, source := range sources {
		source.Label = truncateNavigationRunes(source.Label, maxNavigationLabelRunes)
		out = append(out, source)
	}
	return out
}

func validateNavigationNodesContext(ctx context.Context, rows []hubcore.TreeNode) error {
	for _, node := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := navigationNodeRef(node); err != nil {
			return err
		}
		if err := validateNavigationNodesContext(ctx, node.Children); err != nil {
			return err
		}
	}
	return nil
}

func validateNavigationIdentity(kind, value string, allowEmpty bool) error {
	if value == "" && allowEmpty {
		return nil
	}
	if value == "" {
		return fmt.Errorf("navigation %s is empty", kind)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("navigation %s is not valid UTF-8", kind)
	}
	if len(value) > maxNavigationIdentityBytes {
		return fmt.Errorf("navigation %s exceeds %d bytes", kind, maxNavigationIdentityBytes)
	}
	return nil
}
func navigationRef(id string) (appwire.Ref, error) {
	if err := validateNavigationIdentity("session ID", id, false); err != nil {
		return appwire.Ref{}, err
	}
	refText := id
	if !strings.Contains(id, ":") {
		refText = appwire.LocalRef(id).String()
	}
	ref, err := appwire.ParseRef(refText)
	if err != nil {
		return appwire.Ref{}, fmt.Errorf("malformed navigation session identity %q: %w", id, err)
	}
	if len(ref.String()) > maxNavigationIdentityBytes {
		return appwire.Ref{}, fmt.Errorf("navigation ref exceeds %d bytes", maxNavigationIdentityBytes)
	}
	return ref, nil
}

func navigationNodeRef(node hubcore.TreeNode) (appwire.Ref, error) {
	if node.Ref != "" {
		return navigationRef(node.Ref)
	}
	return navigationRef(node.ID)
}

func (p navigationProjection) Manifest() hubapi.NavigationManifest {
	manifest := p.manifest
	manifest.Sources = append(hubapi.NavigationArray[hubapi.Source](nil), p.manifest.Sources...)
	return manifest
}

func (p navigationProjection) LivePage(offset uint32, limit int) hubapi.NavigationSectionResource {
	return p.sectionPage(p.live, offset, limit)
}
func (p navigationProjection) NeedsYouPage(offset uint32, limit int) hubapi.NavigationSectionResource {
	return p.sectionPage(p.needsYou, offset, limit)
}
func (p navigationProjection) PinSectionPage(id string, offset uint32, limit int) (hubapi.NavigationSectionResource, bool) {
	for _, section := range p.pinSections {
		if section.id == id {
			return p.sectionPage(section.rows, offset, limit), true
		}
	}
	return hubapi.NavigationSectionResource{}, false
}

func (p navigationProjection) sectionPage(rows []hubcore.TreeNode, offset uint32, limit int) hubapi.NavigationSectionResource {
	page, sourceRemaining := navigationPage(rows, offset, limit, maxNavigationSectionRows)
	projector := navigationProjector{projection: p}
	sessions := projector.projectNodes(page, maxNavigationSectionRows)
	remaining := sourceRemaining + len(page) - len(sessions)
	resource := hubapi.NavigationSectionResource{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, Sessions: sessions, Remaining: remaining, Truncated: projector.truncated}
	fitNavigationSection(&resource)
	return resource
}

func (p navigationProjection) PinCatalogPage(offset uint32, limit int) hubapi.NavigationPinSectionCatalog {
	limit = navigationLimit(limit, maxNavigationCatalogRows)
	start, end := navigationRange(len(p.pinSections), offset, limit)
	rows := make(hubapi.NavigationArray[hubapi.NavigationPinSectionDescriptor], 0, end-start)
	for _, section := range p.pinSections[start:end] {
		rows = append(rows, hubapi.NavigationPinSectionDescriptor{ID: section.id, Name: truncateNavigationRunes(section.name, maxNavigationLabelRunes), Count: section.memberCount})
	}
	rows = rows[:navigationCatalogRowsThatFit(rows, func(kept int) any {
		return hubapi.NavigationPinSectionCatalog{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, PinSections: hubapi.NavigationArray[hubapi.NavigationPinSectionDescriptor]{}, Remaining: len(p.pinSections) - start - kept}
	})]
	return hubapi.NavigationPinSectionCatalog{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, PinSections: rows, Remaining: len(p.pinSections) - start - len(rows)}
}

func (p navigationProjection) CatalogPage(kind navigationResourceKind, offset uint32, limit int) (hubapi.NavigationProjectCatalog, error) {
	projects, ok := p.catalogs[kind]
	if !ok {
		return hubapi.NavigationProjectCatalog{}, fmt.Errorf("unknown navigation catalog %q", kind)
	}
	limit = navigationLimit(limit, maxNavigationCatalogRows)
	start, end := navigationRange(len(projects), offset, limit)
	rows := make(hubapi.NavigationArray[hubapi.NavigationProjectSummary], 0, end-start)
	for _, project := range projects[start:end] {
		rows = append(rows, p.projectSummary(project))
	}
	rows = rows[:navigationCatalogRowsThatFit(rows, func(kept int) any {
		return hubapi.NavigationProjectCatalog{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, Projects: hubapi.NavigationArray[hubapi.NavigationProjectSummary]{}, Remaining: len(projects) - start - kept}
	})]
	remaining := len(projects) - start - len(rows)
	return hubapi.NavigationProjectCatalog{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, Projects: rows, Remaining: remaining}, nil
}

// navigationCatalogRowsThatFit returns how many leading rows a catalog page
// keeps: the page takes rows in order until the next one would carry it past
// maxNavigationCatalogBytes. emptyPage returns the page with no rows and the
// remaining count for kept rows.
//
// A page's encoding is its empty page with the rows spliced into the empty
// array: encoding/json encodes each slice element on its own and joins them
// with commas, and the NavigationArray wrapper's own json.Marshal output passes
// through the outer encode byte for byte. So a page with kept rows is exactly
// len(empty page) + the rows' encoded lengths + kept-1 commas, and each row is
// encoded once rather than once per page it appears in.
func navigationCatalogRowsThatFit[T any](rows []T, emptyPage func(kept int) any) int {
	rowBytes := 0
	for index, row := range rows {
		kept := index + 1
		// A row or page that cannot be encoded fits no budget
		// (navigationEncodedSize is math.MaxInt). Each size is checked against
		// the room left before it is added, so rowBytes and pageBytes stay
		// within the budget and no sum below can wrap.
		size := navigationEncodedSize(row)
		if size > maxNavigationCatalogBytes-rowBytes {
			return index
		}
		rowBytes += size
		pageBytes := navigationEncodedSize(emptyPage(kept))
		if pageBytes > maxNavigationCatalogBytes || pageBytes+rowBytes+kept-1 > maxNavigationCatalogBytes {
			return index
		}
	}
	return len(rows)
}

// projectIn finds key's project in catalog, or, with no catalog, in the first
// catalog holding it (p.projects). A key can be in several catalogs, and a
// session's location names the one whose project holds it.
func (p navigationProjection) projectIn(catalog navigationResourceKind, key string) (hubcore.TreeProject, bool) {
	if catalog == "" {
		project, ok := p.projects[key]
		return project, ok
	}
	for _, project := range p.catalogs[catalog] {
		if project.Key == key {
			return project, true
		}
	}
	return hubcore.TreeProject{}, false
}

// Project is the project resource for key in catalog, or in the first
// catalog holding it when catalog is empty, under the named session order:
// "lastActivity" orders the rows by recent activity, and the empty key keeps
// the default newest-created order.
func (p navigationProjection) Project(catalog navigationResourceKind, key, sortKey string) (hubapi.NavigationProjectResource, bool) {
	project, ok := p.projectIn(catalog, key)
	if !ok {
		return hubapi.NavigationProjectResource{}, false
	}
	projector := navigationProjector{projection: p}
	current, currentRemaining := projector.projectTier(project, "current", 0, maxNavigationSectionRows, sortKey)
	recent, recentRemaining := projector.projectTier(project, "recent", 0, maxNavigationSectionRows, sortKey)
	resource := hubapi.NavigationProjectResource{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, Key: key, Current: hubapi.NavigationTier{Sessions: current, Remaining: currentRemaining}, Recent: hubapi.NavigationTier{Sessions: recent, Remaining: recentRemaining}, Archived: hubapi.NavigationTier{Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}}, Truncated: projector.truncated}
	fitNavigationProject(&resource)
	return resource, true
}

// ProjectPage is one tier page of key's project in catalog, or in the first
// catalog holding it when catalog is empty, under the same session order, so a
// large project's overflow pages continue the order its root started.
func (p navigationProjection) ProjectPage(catalog navigationResourceKind, key, tier string, offset uint32, limit int, sortKey string) (hubapi.NavigationProjectPage, error) {
	project, ok := p.projectIn(catalog, key)
	if !ok {
		return hubapi.NavigationProjectPage{}, fmt.Errorf("navigation project %q not found", key)
	}
	if tier != "current" && tier != "recent" && tier != "archived" {
		return hubapi.NavigationProjectPage{}, fmt.Errorf("invalid navigation tier %q", tier)
	}
	// Archived rows are read through evener/archived/list; navigation carries
	// only their count (the summary's more_archived).
	if tier == "archived" {
		return hubapi.NavigationProjectPage{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, Key: key, Tier: tier, Offset: offset, Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}}, nil
	}
	projector := navigationProjector{projection: p}
	sessions, remaining := projector.projectTier(project, tier, offset, limit, sortKey)
	resource := hubapi.NavigationProjectPage{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, Key: key, Tier: tier, Offset: offset, Sessions: sessions, Remaining: remaining, Truncated: projector.truncated}
	fitNavigationProjectPage(&resource)
	return resource, nil
}

// navigationEnvelopeMarshal is a test seam for counting complete candidate
// probes. Production always uses encoding/json.Marshal.
var navigationEnvelopeMarshal = json.Marshal

// The fitters marshal complete candidate envelopes. When a resource is too
// large, they retain the largest deterministic left-to-right node prefix that
// fits (navigationFittingBudget); that is equivalent to pruning rightmost
// branches first but needs a few full-envelope probes rather than one marshal
// per removed node.
func fitNavigationSection(resource *hubapi.NavigationSectionResource) {
	fullBytes := navigationEncodedSize(*resource)
	if fullBytes <= maxNavigationResponseBytes {
		return
	}
	original := cloneNavigationSummaries(resource.Sessions)
	baseRemaining := resource.Remaining
	budget := navigationFittingChoice(navigationSummaryNodes(original), fullBytes, func(budget int) int {
		rows, dropped := limitNavigationSummaries(original, budget)
		candidate := *resource
		candidate.Sessions = rows
		candidate.Remaining = baseRemaining + dropped
		candidate.Truncated = true
		return navigationEncodedSize(candidate)
	})
	resource.Sessions, _ = limitNavigationSummaries(original, budget)
	resource.Remaining = baseRemaining + len(original) - len(resource.Sessions)
	resource.Truncated = true
}

func fitNavigationProjectPage(resource *hubapi.NavigationProjectPage) {
	fullBytes := navigationEncodedSize(*resource)
	if fullBytes <= maxNavigationResponseBytes {
		return
	}
	original := cloneNavigationSummaries(resource.Sessions)
	baseRemaining := resource.Remaining
	budget := navigationFittingChoice(navigationSummaryNodes(original), fullBytes, func(budget int) int {
		rows, dropped := limitNavigationSummaries(original, budget)
		candidate := *resource
		candidate.Sessions = rows
		candidate.Remaining = baseRemaining + dropped
		candidate.Truncated = true
		return navigationEncodedSize(candidate)
	})
	resource.Sessions, _ = limitNavigationSummaries(original, budget)
	resource.Remaining = baseRemaining + len(original) - len(resource.Sessions)
	resource.Truncated = true
}

func fitNavigationProject(resource *hubapi.NavigationProjectResource) {
	fullBytes := navigationEncodedSize(*resource)
	if fullBytes <= maxNavigationResponseBytes {
		return
	}
	original := cloneNavigationProjectResource(*resource)
	nodes := navigationSummaryNodes(original.Current.Sessions) + navigationSummaryNodes(original.Recent.Sessions) + navigationSummaryNodes(original.Archived.Sessions)
	budget := navigationFittingChoice(nodes, fullBytes, func(budget int) int {
		candidate := limitNavigationProject(original, budget)
		return navigationEncodedSize(candidate)
	})
	limited := limitNavigationProject(original, budget)
	*resource = limited
}

// navigationFittingChoice retains the largest deterministic session prefix that fits.
func navigationFittingChoice(nodes, fullBytes int, size func(int) int) int {
	budget, _ := navigationFittingBudget(nodes, maxNavigationResponseBytes, fullBytes, func(budget int) (int, error) { return size(budget), nil })
	return budget
}

func navigationFittingBudget(nodes, maxBytes, fullBytes int, size func(budget int) (int, error)) (int, error) {
	if nodes <= 0 {
		return 0, nil
	}
	guess := nodes
	if fullBytes > 0 {
		guess = int(int64(nodes) * int64(maxBytes) / int64(fullBytes))
	}
	guess = min(max(guess, 1), nodes)
	fits := func(budget int) (bool, error) {
		bytes, err := size(budget)
		return err == nil && bytes <= maxBytes, err
	}
	// low always fits and high never does; nodes+1 stands for past the end.
	low, high := 0, nodes+1
	fit, err := fits(guess)
	if err != nil {
		return 0, err
	}
	if fit {
		low = guess
		for step := 1; low+step < high; step *= 2 {
			fit, err := fits(low + step)
			if err != nil {
				return 0, err
			}
			if !fit {
				high = low + step
				break
			}
			low += step
		}
	} else {
		high = guess
		for step := 1; high-step > low; step *= 2 {
			fit, err := fits(high - step)
			if err != nil {
				return 0, err
			}
			if fit {
				low = high - step
				break
			}
			high -= step
		}
	}
	for high-low > 1 {
		middle := low + (high-low)/2
		fit, err := fits(middle)
		if err != nil {
			return 0, err
		}
		if fit {
			low = middle
		} else {
			high = middle
		}
	}
	return low, nil
}

func navigationSummaryWeight(summary hubapi.NavigationSessionSummary) int {
	weight := 1 + summary.OmittedDescendants
	for _, child := range summary.Children {
		weight += navigationSummaryWeight(child)
	}
	return weight
}

// navigationSummarySubagentWeight is the subagent-kind share of a shed
// subtree's weight - the MoreSubagents counterpart of
// navigationSummaryWeight, already-accounted MoreSubagents included so
// sheds-of-sheds never double count.
func navigationSummarySubagentWeight(summary hubapi.NavigationSessionSummary) int {
	weight := summary.MoreSubagents
	if summary.Kind == "subagent" {
		weight++
	}
	for _, child := range summary.Children {
		weight += navigationSummarySubagentWeight(child)
	}
	return weight
}

// navigationEncodedSize is the length of value's JSON encoding. A value that
// cannot be encoded fits no budget.
func navigationEncodedSize(value any) int {
	encoded, err := navigationEnvelopeMarshal(value)
	if err != nil {
		return math.MaxInt
	}
	return len(encoded)
}

func navigationSummaryNodes(rows []hubapi.NavigationSessionSummary) int {
	count := 0
	for _, row := range rows {
		count++
		count += navigationSummaryNodes(row.Children)
	}
	return count
}

func cloneNavigationSummaries(rows []hubapi.NavigationSessionSummary) hubapi.NavigationArray[hubapi.NavigationSessionSummary] {
	clone := make(hubapi.NavigationArray[hubapi.NavigationSessionSummary], len(rows))
	for index, row := range rows {
		clone[index] = cloneNavigationSummary(row)
	}
	return clone
}

func limitNavigationSummaries(rows []hubapi.NavigationSessionSummary, budget int) (hubapi.NavigationArray[hubapi.NavigationSessionSummary], int) {
	remaining := budget
	limited := make(hubapi.NavigationArray[hubapi.NavigationSessionSummary], 0, len(rows))
	for index, row := range rows {
		candidate, included, complete := limitNavigationSummary(row, &remaining)
		if !included {
			return limited, len(rows) - index
		}
		limited = append(limited, candidate)
		if !complete {
			return limited, len(rows) - index - 1
		}
	}
	return limited, 0
}

func limitNavigationSummary(row hubapi.NavigationSessionSummary, budget *int) (hubapi.NavigationSessionSummary, bool, bool) {
	if *budget == 0 {
		return hubapi.NavigationSessionSummary{}, false, false
	}
	*budget--
	limited := cloneNavigationSummary(row)
	limited.Children = hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}
	for index, child := range row.Children {
		candidate, included, complete := limitNavigationSummary(child, budget)
		if !included {
			for _, omitted := range row.Children[index:] {
				limited.OmittedDescendants += navigationSummaryWeight(omitted)
				limited.MoreSubagents += navigationSummarySubagentWeight(omitted)
			}
			return limited, true, false
		}
		limited.Children = append(limited.Children, candidate)
		if !complete {
			for _, omitted := range row.Children[index+1:] {
				limited.OmittedDescendants += navigationSummaryWeight(omitted)
				limited.MoreSubagents += navigationSummarySubagentWeight(omitted)
			}
			return limited, true, false
		}
	}
	return limited, true, true
}

func cloneNavigationProjectResource(resource hubapi.NavigationProjectResource) hubapi.NavigationProjectResource {
	clone := resource
	clone.Current.Sessions = cloneNavigationSummaries(resource.Current.Sessions)
	clone.Recent.Sessions = cloneNavigationSummaries(resource.Recent.Sessions)
	clone.Archived.Sessions = cloneNavigationSummaries(resource.Archived.Sessions)
	return clone
}

func limitNavigationProject(resource hubapi.NavigationProjectResource, budget int) hubapi.NavigationProjectResource {
	resource.Truncated = true
	resource.Current.Sessions, resource.Current.Remaining = limitNavigationTier(resource.Current, budget)
	budget -= navigationSummaryNodes(resource.Current.Sessions)
	resource.Recent.Sessions, resource.Recent.Remaining = limitNavigationTier(resource.Recent, budget)
	budget -= navigationSummaryNodes(resource.Recent.Sessions)
	resource.Archived.Sessions, resource.Archived.Remaining = limitNavigationTier(resource.Archived, budget)
	return resource
}

func limitNavigationTier(tier hubapi.NavigationTier, budget int) (hubapi.NavigationArray[hubapi.NavigationSessionSummary], int) {
	rows, dropped := limitNavigationSummaries(tier.Sessions, budget)
	return rows, tier.Remaining + dropped
}

// navigationAliasLocation is the location of a ref that is not an indexed row,
// routed through its top-level row's indexed location. Nothing in it is read
// from anywhere but that location and the ref, so it is coherent with the core
// the root came from. Live state and the title are not carried: the pane gets
// them from thread/read.
func navigationAliasLocation(id, kind string, root hubapi.NavigationSessionLocation) (hubapi.NavigationSessionLocation, bool) {
	ref, err := navigationRef(id)
	if err != nil {
		return hubapi.NavigationSessionLocation{}, false
	}
	summary := hubapi.NavigationSessionSummary{
		Ref:       ref.String(),
		HostID:    ref.SourceID,
		SessionID: ref.ThreadID,
		State:     "ended",
		Kind:      kind,
		Children:  hubapi.NavigationArray[hubapi.NavigationSessionSummary]{},
	}
	if root.Session != nil {
		summary.Project = root.Session.Project
		summary.Offline = root.Session.Offline
	}
	return hubapi.NavigationSessionLocation{
		GenerationID: root.GenerationID,
		Revision:     root.Revision,
		Ref:          ref.String(),
		TopLevelRef:  root.TopLevelRef,
		TopLevel:     kind == "session",
		Catalog:      root.Catalog,
		ProjectKey:   root.ProjectKey,
		Tier:         root.Tier,
		Session:      &summary,
	}, true
}

func (p navigationProjection) Location(ref string) (hubapi.NavigationSessionLocation, bool) {
	if p.alias != nil && p.alias.Ref == ref {
		location := *p.alias
		summary := cloneNavigationSummary(*location.Session)
		location.Session = &summary
		return location, true
	}
	location, ok := p.locations[ref]
	if !ok {
		return hubapi.NavigationSessionLocation{}, false
	}
	if location.Session != nil {
		summary := cloneNavigationSummary(*location.Session)
		location.Session = &summary
	}
	return location, true
}

type navigationPageProgressInvariantError struct {
	kind navigationResourceKind
}

func (err navigationPageProgressInvariantError) Error() string {
	return fmt.Sprintf("navigation page progress invariant: %s returned no rows with remaining data", err.kind)
}

// navigationSessionLocationInvariantError reports a location fit that dropped the
// session the location exists to serve.
type navigationSessionLocationInvariantError struct {
	kind navigationResourceKind
}

func (err navigationSessionLocationInvariantError) Error() string {
	return fmt.Sprintf("navigation location invariant: %s was fitted without its session", err.kind)
}

func validateNavigationPageProgress(kind navigationResourceKind, resource any) error {
	var rows, remaining int
	switch value := resource.(type) {
	case hubapi.NavigationSectionResource:
		rows, remaining = len(value.Sessions), value.Remaining
	case hubapi.NavigationPinSectionCatalog:
		rows, remaining = len(value.PinSections), value.Remaining
	case hubapi.NavigationProjectCatalog:
		rows, remaining = len(value.Projects), value.Remaining
	case hubapi.NavigationProjectResource:
		rows = len(value.Current.Sessions) + len(value.Recent.Sessions) + len(value.Archived.Sessions)
		remaining = value.Current.Remaining + value.Recent.Remaining + value.Archived.Remaining
	case hubapi.NavigationProjectPage:
		rows, remaining = len(value.Sessions), value.Remaining
	case hubapi.NavigationSessionLocation:
		// A location IS its session: a deep link renders that summary and nothing
		// else. The fitter's last resort for this kind drops the session to keep the
		// envelope, which would answer 200 with nothing to render where an
		// irreducible overflow used to be reported, so a session-less location never
		// passes as a fit.
		if value.Session == nil {
			return navigationSessionLocationInvariantError{kind: kind}
		}
		return nil
	default:
		return nil
	}
	if rows == 0 && remaining > 0 {
		return navigationPageProgressInvariantError{kind: kind}
	}
	return nil
}

func (p navigationProjection) Resource(key navigationResourceKey) (any, navigationFingerprint, error) {
	var resource any
	var err error
	switch key.Kind {
	case navigationResourceManifest:
		resource = p.Manifest()
	case navigationResourceLive:
		resource = p.LivePage(key.Offset, int(key.Limit))
	case navigationResourceNeedsYou:
		resource = p.NeedsYouPage(key.Offset, int(key.Limit))
	case navigationResourcePinCatalog:
		resource = p.PinCatalogPage(key.Offset, int(key.Limit))
	case navigationResourcePinSection:
		var ok bool
		sectionID := key.SectionID
		if sectionID == "" {
			sectionID = key.ID
		}
		resource, ok = p.PinSectionPage(sectionID, key.Offset, int(key.Limit))
		if !ok {
			err = fmt.Errorf("navigation pin section %q not found", sectionID)
		}
	case navigationResourceProjects, navigationResourceArchivedProjects, navigationResourceTestRuns:
		resource, err = p.CatalogPage(key.Kind, key.Offset, int(key.Limit))
	case navigationResourceProject:
		var ok bool
		resource, ok = p.Project(key.Catalog, key.ProjectKey, key.SortKey)
		if !ok {
			err = fmt.Errorf("navigation project %q not found", key.ProjectKey)
		}
	case navigationResourceProjectPage:
		resource, err = p.ProjectPage(key.Catalog, key.ProjectKey, key.Tier, key.Offset, int(key.Limit), key.SortKey)
	case navigationResourceLocation:
		var ok bool
		resource, ok = p.Location(key.ID)
		if !ok {
			err = fmt.Errorf("navigation session %q not found", key.ID)
		}
	default:
		err = fmt.Errorf("unknown navigation resource %q", key.Kind)
	}
	if err != nil {
		return nil, navigationFingerprint{}, err
	}
	resource = navigationResourceWithRevision(resource, key.Revision)
	if err := validateNavigationPageProgress(key.Kind, resource); err != nil {
		return nil, navigationFingerprint{}, err
	}
	encoded, err := json.Marshal(resource)
	if err != nil {
		return nil, navigationFingerprint{}, fmt.Errorf("encode navigation resource: %w", err)
	}
	if key.Kind == navigationResourceManifest && len(encoded) > maxNavigationManifestBytes {
		return nil, navigationFingerprint{}, fmt.Errorf("navigation manifest exceeds %d bytes", maxNavigationManifestBytes)
	}
	return resource, sha256.Sum256(encoded), nil
}

// navigationResourceWithRevision stamps the service-owned semantic revision on
// a detached response value. A retained projection is built at revision zero
// for fingerprinting; rebuilding it for every cache miss would reopen the
// source/coherence boundary and is both wasteful and unsafe.
func navigationResourceWithRevision(resource any, revision uint64) any {
	switch value := resource.(type) {
	case hubapi.NavigationManifest:
		value.Revision = revision
		return value
	case hubapi.NavigationSectionResource:
		value.Revision = revision
		return value
	case hubapi.NavigationPinSectionCatalog:
		value.Revision = revision
		return value
	case hubapi.NavigationProjectCatalog:
		value.Revision = revision
		return value
	case hubapi.NavigationProjectResource:
		value.Revision = revision
		return value
	case hubapi.NavigationProjectPage:
		value.Revision = revision
		return value
	case hubapi.NavigationSessionLocation:
		value.Revision = revision
		return value
	default:
		return resource
	}
}

func (p navigationProjection) projectSummary(project hubcore.TreeProject) hubapi.NavigationProjectSummary {
	var members hubapi.NavigationArray[hubapi.NavigationProjectMember]
	if len(project.Members) > 0 {
		members = make(hubapi.NavigationArray[hubapi.NavigationProjectMember], 0, len(project.Members))
		for _, member := range project.Members {
			source := member.Source
			if source == "" {
				source = "local"
			}
			members = append(members, hubapi.NavigationProjectMember{
				Key:        member.Key,
				Source:     source,
				WorkingDir: truncateNavigationBytes(member.WorkingDir, maxNavigationWorkingDirBytes),
			})
		}
	}
	summary := hubapi.NavigationProjectSummary{Key: project.Key, Name: truncateNavigationRunes(project.Name, maxNavigationLabelRunes), WorkingDir: truncateNavigationBytes(project.WorkingDir, maxNavigationWorkingDirBytes), RollupState: project.RollupState, RollupLive: project.RollupLive, RollupAttn: project.RollupAttn, DefaultExpanded: project.Expanded, MoreCurrent: project.MoreCurrent, MoreRecent: project.MoreRecent, MoreArchived: archivedCount(project), Worktrees: project.Worktrees, IsArchived: project.IsArchived, Favorite: projectFavoriteForSources(p.inputs.ProjectFavorite, project), Sources: navigationProjectSources(project.Sources), Members: members, SessionCount: project.TotalSessionCount()}
	// A repository is an identity, so it is carried whole or not at all: one
	// beyond the identity bound is dropped here rather than failing the page
	// it would make invalid. The "no-project" catch-all never carries one: its
	// key addresses no project, so the origins its sessions recorded name no
	// project of its own.
	if project.Key != "no-project" && navigationSchemaIdentity(project.Repository, true) {
		summary.Repository = project.Repository
	}
	return summary
}

// navigationProjectSources spells a tree project's owning sources for the wire.
// The tree's own spelling uses "" for the controller's sessions (the decision
// store's key) and the configured host name for a remote host's; the wire says
// "local" for the controller so a client never has to interpret an empty
// string, matching the source vocabulary the mutation params accept. A project
// whose sessions all belong to the controller returns nil, so the common local
// catalog entry keeps the zero value and the field is omitted: the same "no
// sources means the controller" default the decision readers apply. A merged
// project (the same canonical ID and path owned by the controller and one or
// more hosts) therefore always carries "local" next to its host names, which is
// what lets a caller refuse a mutation that cannot name a single owner.
func navigationProjectSources(sources []string) hubapi.NavigationArray[string] {
	if len(sources) == 0 {
		return nil
	}
	out := make(hubapi.NavigationArray[string], 0, len(sources))
	remote := false
	for _, source := range sources {
		if source == "" {
			out = append(out, "local")
			continue
		}
		remote = true
		out = append(out, source)
	}
	if !remote {
		return nil
	}
	return out
}

func (p navigationProjection) buildPinSectionsContext(ctx context.Context) ([]navigationPinSection, error) {
	byID := make(map[string]navigationPinSection, len(p.inputs.PinSections))
	for _, section := range p.inputs.PinSections {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		byID[section.ID] = navigationPinSection{id: section.ID, name: section.Name, memberCount: section.MemberCount}
	}
	for _, node := range p.pinCandidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ref, err := navigationNodeRef(node)
		if err != nil {
			continue
		}
		sectionID := p.pinSectionIDFor(ref)
		section, ok := byID[sectionID]
		if !ok || sectionID == "" {
			continue
		}
		section.rows = append(section.rows, node)
		byID[sectionID] = section
	}
	out := make([]navigationPinSection, 0, len(byID))
	for _, section := range byID {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out = append(out, section)
	}
	for index := range out {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		slices.SortStableFunc(out[index].rows, func(a, b hubcore.TreeNode) int {
			if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
				return c
			}
			aRef, _ := navigationNodeRef(a)
			bRef, _ := navigationNodeRef(b)
			if c := cmp.Compare(aRef.String(), bRef.String()); c != 0 {
				return c
			}
			return cmp.Compare(a.ID, b.ID)
		})
		out[index].rows = p.prioritizeLiveProjectManagers(out[index].rows)
	}
	slices.SortStableFunc(out, func(a, b navigationPinSection) int {
		if c := cmp.Compare(strings.ToLower(a.name), strings.ToLower(b.name)); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (p navigationProjection) indexLocationsContext(ctx context.Context) error {
	indexRows := func(rows []hubcore.TreeNode, catalog navigationResourceKind, projectKey, tier string) {
		for _, root := range rows {
			if ctx.Err() != nil {
				return
			}
			_ = p.indexLocationNodeContext(ctx, root, root, navigationLocationAt{catalog: catalog, projectKey: projectKey, tier: tier}, true)
		}
	}
	for _, kind := range navigationCatalogOrder() {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, project := range p.catalogs[kind] {
			if err := ctx.Err(); err != nil {
				return err
			}
			for _, tier := range []string{"current", "recent", "archived"} {
				rows, _ := project.TierRows(tier)
				indexRows(rows, kind, project.Key, tier)
			}
		}
	}
	indexRows(p.live, "", "", "live")
	if err := ctx.Err(); err != nil {
		return err
	}
	indexRows(p.needsYou, "", "", "needs_you")
	return ctx.Err()
}

// navigationLocationAt is where indexLocationsContext found a top-level row: its catalog
// and project key (both empty outside a project) and its tier.
type navigationLocationAt struct {
	catalog    navigationResourceKind
	projectKey string
	tier       string
}

type navigationClearHolder struct {
	workspace string
	session   appwire.Ref
}

func (p navigationProjection) indexLocationNodeContext(ctx context.Context, node, root hubcore.TreeNode, at navigationLocationAt, topLevel bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ref, err := navigationNodeRef(node)
	if err != nil {
		return err
	}
	rootRef, err := navigationNodeRef(root)
	if err != nil {
		return err
	}
	if _, exists := p.locations[ref.String()]; !exists {
		if node.Ref != "" {
			if session, err := navigationRef(node.ID); err == nil && session.SourceID == ref.SourceID && session != ref {
				holder := navigationClearHolder{workspace: ref.String(), session: session}
				p.clearHolders[ref.String()] = holder
				p.clearHolders[session.String()] = holder
			}
		}
		// Deep links carry only the selected session's compact summary.
		summary := navigationProjector{projection: p}.projectShallow(node)
		p.locations[ref.String()] = hubapi.NavigationSessionLocation{GenerationID: p.inputs.GenerationID, Revision: p.inputs.Revision, Ref: ref.String(), TopLevelRef: rootRef.String(), Catalog: string(at.catalog), ProjectKey: at.projectKey, TopLevel: topLevel, Tier: at.tier, PinSectionID: p.pinSectionIDFor(ref), Session: &summary}
	}
	for _, child := range node.Children {
		if err := p.indexLocationNodeContext(ctx, child, root, at, false); err != nil {
			return err
		}
	}
	return nil
}

// navigationTraversal is shared by every recursive row projection in a single
// resource. A project root deliberately uses one traversal across all tiers.
type navigationTraversal struct {
	nodes     int
	depth     int
	truncated bool
}

type navigationProjector struct {
	navigationTraversal
	projection navigationProjection
}

func (p *navigationProjector) projectNodes(rows []hubcore.TreeNode, limit int) hubapi.NavigationArray[hubapi.NavigationSessionSummary] {
	limit = navigationLimit(limit, maxNavigationSectionRows)
	out := make(hubapi.NavigationArray[hubapi.NavigationSessionSummary], 0, min(limit, len(rows)))
	for _, row := range rows {
		if len(out) >= limit {
			p.truncated = true
			break
		}
		node, ok := p.projectNode(row, 1)
		if !ok {
			break
		}
		out = append(out, node)
	}
	return out
}

func (p *navigationProjector) projectTier(project hubcore.TreeProject, tier string, offset uint32, limit int, sortKey string) (hubapi.NavigationArray[hubapi.NavigationSessionSummary], int) {
	rows, ok := project.TierRows(tier)
	if !ok {
		return hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}, 0
	}
	// The tier slice is shared with the tree every read draws from, so an
	// alternate order works on a copy. hubcore.TreeNodeLess orders by the most
	// recent activity - unlike the tree's own created-order comparator - so a
	// recent-activity page continues exactly where the previous one stopped.
	// Live Project Managers lead before paging; the chosen date order remains
	// effective within each class.
	if sortKey == "lastActivity" {
		rows = slices.Clone(rows)
		slices.SortStableFunc(rows, hubcore.TreeNodeCompare)
	}
	rows = p.projection.prioritizeLiveProjectManagers(rows)
	page, sourceRemaining := navigationPage(rows, offset, limit, maxNavigationSectionRows)
	sessions := p.projectNodes(page, maxNavigationSectionRows)
	return sessions, sourceRemaining + len(page) - len(sessions)
}

// projectNode projects one flat list row with its own activity counts and root tally.
func (p *navigationProjector) projectNode(node hubcore.TreeNode, depth int) (hubapi.NavigationSessionSummary, bool) {
	p.depth = max(p.depth, depth)
	if p.nodes >= maxNavigationNodes || depth > maxNavigationDepth {
		p.truncated = true
		return hubapi.NavigationSessionSummary{}, false
	}
	summary := p.projectShallow(node)
	p.nodes++
	return summary, true
}

// navigationModelName is the name a row shows for a session's model (S17):
// the name model/list gives a model the registry leaves unnamed
// (withDisplayNames), so a row and the model picker agree. An unknown model
// names nothing.
func navigationModelName(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	return truncateNavigationRunes(prettifyModelDisplayName(model), maxNavigationLabelRunes)
}

// runningJobFor picks the job a row speaks for: the command it shows and the
// intent it leads with come from ONE job, because pairing them across jobs
// would name one command's purpose beside another's command.
//
// Which job is a stated rule, not list order: the daemon's order is not
// semantic (rosterFingerprint sorts before hashing, SplitNonAgentJobs preserves
// what it was given), so order alone could make two probes of one job set name
// different work. Foreground work wins over background, then the lowest job ID
// breaks the tie, and a job that says neither a command nor an intent is
// skipped so a silent job cannot blank the row.
func runningJobFor(jobs []appwire.EvenerJobInfo) (appwire.EvenerJobInfo, bool) {
	var picked appwire.EvenerJobInfo
	found := false
	for _, job := range jobs {
		if job.Command == "" && job.Intent == "" {
			continue
		}
		if !found || runningJobBefore(job, picked) {
			picked, found = job, true
		}
	}
	return picked, found
}

// runningJobBefore orders two candidate jobs by the rule runningJobFor states.
func runningJobBefore(a, b appwire.EvenerJobInfo) bool {
	if a.Background != b.Background {
		return !a.Background
	}
	return a.JobID < b.JobID
}

func (p navigationProjector) projectShallow(node hubcore.TreeNode) hubapi.NavigationSessionSummary {
	ref, _ := navigationNodeRef(node)
	pinned := p.projection.pinSectionIDFor(ref) != ""
	armedWatchCount := 0
	for _, watch := range node.Watches {
		if watch.Active {
			armedWatchCount++
		}
	}
	runningCommand, runningIntent := "", ""
	if job, ok := runningJobFor(node.RunningJobs); ok {
		runningCommand = truncateNavigationRunes(job.Command, maxNavigationLabelRunes)
		runningIntent = appwire.Excerpt(job.Intent, appwire.MaxIntentRunes)
	}
	live := p.projection.isLive(node.ID, ref.String(), node.State)
	return hubapi.NavigationSessionSummary{
		Ref:       ref.String(),
		HostID:    ref.SourceID,
		SessionID: ref.ThreadID,
		Title:     truncateNavigationRunes(node.Title, maxNavigationTitleRunes),
		// project is an IDENTITY on the wire, not a rendered label: the web codec
		// validates it with identity(value.project, true) and the hub schema mirrors
		// that, both capping it at maxNavigationIdentityBytes BYTES. The rune-bounded
		// label helper capped it at 512 runes, which is up to ~2 KiB of multibyte
		// text -- a summary the codec rejects, failing the whole navigation response.
		// Bound it in bytes for the same limit.
		Project:           truncateNavigationBytes(node.Project, maxNavigationIdentityBytes),
		State:             node.State,
		Kind:              node.Kind,
		Manager:           node.Manager,
		ProjectManager:    node.ProjectManager,
		Branch:            truncateNavigationRunes(node.Branch, maxNavigationLabelRunes),
		Favorite:          !pinned && p.projection.sessionFavorite(node.ID, ref.String()),
		Rename:            p.projection.renameable(node.ID, ref.String()),
		Live:              live,
		AskPending:        node.AskPending,
		AwaitingAnswer:    node.AwaitingAnswer,
		ApprovalPending:   node.ApprovalPending,
		ApprovalTool:      truncateNavigationBytes(node.ApprovalTool, maxNavigationIdentityBytes),
		ApprovalTarget:    truncateNavigationRunes(node.ApprovalTarget, maxNavigationLabelRunes),
		WakePending:       node.WakePending,
		Question:          navigationQuestion(node.Question),
		Failure:           navigationFailure(node.Failure),
		LastMessage:       appwire.Excerpt(node.LastMessage, appwire.MaxMessageExcerptRunes),
		ModelName:         navigationModelName(node.Model),
		Dormant:           node.Dormant,
		Offline:           p.projection.sourceOffline(ref.SourceID),
		Archived:          node.Archived,
		DeletesChildren:   p.projection.inputs.DeletesChildren[ref.ThreadID],
		UpdatedAt:         optionalTime(node.UpdatedAt),
		CreatedAt:         optionalTime(node.CreatedAt),
		Subagents:         navigationSubagentTally(node.Subagents),
		TurnEndedAt:       optionalTime(node.TurnEndedAt),
		Unseen:            p.projection.unseen(ref, node.TurnEndedAt),
		SeenThrough:       p.projection.seenThrough(ref, live),
		RunningJobCount:   len(node.RunningJobs),
		RunningJobCommand: runningCommand,
		RunningJobIntent:  runningIntent,
		WatchCount:        len(node.Watches),
		ArmedWatchCount:   armedWatchCount,
		Tasks:             navigationTaskProgress(node.Tasks),
		Children:          hubapi.NavigationArray[hubapi.NavigationSessionSummary]{},
	}
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// navigationTaskProgress is the row's task line: a session's task-list progress
// when its list has at least one task, else nil. The current task's
// description is cut to the label bound. Progress the schema would refuse (a
// negative count, or more tasks done and cancelled than exist) is dropped:
// one invalid summary would make every row in the resource unreadable.
func navigationTaskProgress(tasks *appwire.TaskAggregate) *hubapi.NavigationTaskProgress {
	if tasks == nil || tasks.Total == 0 {
		return nil
	}
	progress := &hubapi.NavigationTaskProgress{Total: tasks.Total, Done: tasks.Done, Cancelled: tasks.Cancelled}
	if current := tasks.Current; current != nil {
		progress.CurrentID = current.ID
		progress.Current = truncateNavigationRunes(current.Description, maxNavigationLabelRunes)
	}
	if !navigationTaskProgressValid(*progress) {
		return nil
	}
	return progress
}

// navigationQuestion is a row's pending question on the wire: re-cut to the
// wire's bounds (appwire.BoundedPendingQuestion), so a remote host or an older
// daemon cannot widen a row, and dropped when the schema would refuse it (no
// text left, or no question counted), the way navigationTaskProgress drops bad
// progress rather than fail the resource.
func navigationQuestion(question *appwire.PendingQuestion) *hubapi.NavigationQuestion {
	if question == nil {
		return nil
	}
	bounded := appwire.BoundedPendingQuestion(question.Question, question.Options, question.Count)
	wire := hubapi.NavigationQuestion{Text: bounded.Question, Options: bounded.Options, Count: bounded.Count}
	if !navigationQuestionValid(wire) {
		return nil
	}
	return &wire
}

// navigationFailure is a Failed row's why on the wire (S1c): the failure's
// headline re-cut to the wire's bound, its cause's kind, provider and HTTP
// status, identities cut to the identity bound, and when a quota wait
// resumes. It is dropped when the schema
// would refuse it (nothing left to say), the way navigationTaskProgress drops
// bad progress rather than fail the resource.
func navigationFailure(failure *appwire.ThreadFailure) *hubapi.NavigationFailure {
	if failure == nil {
		return nil
	}
	wire := hubapi.NavigationFailure{Title: appwire.Excerpt(failure.Title, appwire.MaxFailureTitleRunes)}
	if cause := failure.Cause; cause != nil {
		wire.CauseKind = truncateNavigationBytes(cause.Kind, maxNavigationIdentityBytes)
		wire.Provider = truncateNavigationBytes(cause.Provider, maxNavigationIdentityBytes)
		wire.Status = cause.Status
	}
	if failure.ResumesAt > 0 {
		resumesAt := time.UnixMilli(failure.ResumesAt).UTC()
		wire.ResumesAt = &resumesAt
	}
	if !navigationFailureValid(wire) {
		return nil
	}
	return &wire
}

// navigationSubagentTally is a root row's tally on the wire: absent when the
// tree has no subagent, and dropped when the schema would refuse it (a
// negative count, which only a malformed daemon answer can carry), the way
// navigationTaskProgress drops bad progress rather than fail the resource.
func navigationSubagentTally(tally appwire.SubagentTally) *hubapi.NavigationSubagentTally {
	wire := hubapi.NavigationSubagentTally{Running: tally.Running, Failed: tally.Failed, Done: tally.Done}
	if wire == (hubapi.NavigationSubagentTally{}) || !navigationSubagentTallyValid(wire) {
		return nil
	}
	return &wire
}

// offlineSourceIDs indexes the manifest sources whose connection state is
// down, keyed by source ID so a row can ask "is my source unreachable?" from
// the same enumeration the manifest serves.
//
// A source absent from the manifest is not offline, matching sourceOnline's
// fail-open answer for an unregistered source.
func offlineSourceIDs(sources []hubapi.Source) map[string]bool {
	var offline map[string]bool
	for _, source := range sources {
		if source.ID == "" || source.Online {
			continue
		}
		if offline == nil {
			offline = make(map[string]bool)
		}
		offline[source.ID] = true
	}
	return offline
}

// sourceOffline reports whether the row's owning source is unreachable. It is
// a property of the source, not the row: a quiet row is as offline as an
// active one when its host is down.
//
// "Owning source" is the row's canonical source identity — the ref host that
// HostID carries to the frontend — so the marker and the row's host label
// always name the same source. A row whose advertised ref names a different
// source than the one that listed it is a conflicting row (the ingestion
// marks it incomplete); it still marks by the host it names.
func (p navigationProjection) sourceOffline(hostID string) bool {
	return p.offlineSources[hostID]
}

// navigationTimestampPattern matches exactly the grammar the web codec's
// rfc3339Timestamp accepts: a four-digit year, capital T, seconds, an optional
// 1-9 digit fraction, and Z or a numeric offset. The offset's hour and minute
// are captured so validNavigationTimestamp can bound them like the codec does.
// Go's time.Parse additionally enforces the calendar/clock ranges, so together
// they reject the truncated "…"-suffixed strings the label cap used to produce.
var navigationTimestampPattern = regexp.MustCompile(
	`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-](\d{2}):(\d{2}))$`,
)

func validNavigationTimestamp(value string) bool {
	match := navigationTimestampPattern.FindStringSubmatch(value)
	if match == nil {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
		return false
	}
	// The codec rejects an offset whose hour exceeds 23 or minute exceeds 59;
	// Go's time.Parse accepts e.g. +24:00, so parity needs this explicit bound.
	if match[1] != "" {
		hour := int(match[1][0]-'0')*10 + int(match[1][1]-'0')
		minute := int(match[2][0]-'0')*10 + int(match[2][1]-'0')
		if hour > 23 || minute > 59 {
			return false
		}
	}
	return true
}

// isLive reports whether a row is live: its ID or canonical ref is in the live
// set and its normalized state is not ended.
func (p navigationProjection) isLive(id, ref, state string) bool {
	return (p.inputs.Live[id] || p.inputs.Live[ref]) && hubcore.NormalizeState(state) != "ended"
}

// liveProjectManager reports whether a row is a live Project Manager: both
// the Manager role and Project Manager scope are set and the row is live.
// Past, ended and global Managers keep their ordinary order.
func (p navigationProjection) liveProjectManager(node hubcore.TreeNode) bool {
	if !node.Manager || !node.ProjectManager {
		return false
	}
	ref, _ := navigationNodeRef(node)
	return p.isLive(node.ID, ref.String(), node.State)
}

// prioritizeLiveProjectManagers returns rows with live Project Managers ahead
// of every other row, preserving the order within each class. Rows already in
// priority order are returned unchanged; otherwise a reordered copy leaves the
// shared source slice intact.
func (p navigationProjection) prioritizeLiveProjectManagers(rows []hubcore.TreeNode) []hubcore.TreeNode {
	leading, outOfOrder := 0, false
	for leading < len(rows) && p.liveProjectManager(rows[leading]) {
		leading++
	}
	for _, row := range rows[leading:] {
		if p.liveProjectManager(row) {
			outOfOrder = true
			break
		}
	}
	if !outOfOrder {
		return rows
	}
	out := make([]hubcore.TreeNode, 0, len(rows))
	for _, row := range rows {
		if p.liveProjectManager(row) {
			out = append(out, row)
		}
	}
	for _, row := range rows {
		if !p.liveProjectManager(row) {
			out = append(out, row)
		}
	}
	return out
}
func (p navigationProjection) renameable(id, ref string) bool {
	return p.inputs.Renameable[id] || p.inputs.Renameable[ref]
}
func (p navigationProjection) sessionFavorite(id, ref string) bool {
	return p.inputs.SessionFavorite[id] || p.inputs.SessionFavorite[ref]
}

// pinSectionIDFor is the one pin lookup every consumer shares: the section a
// row's own (source, session id) pair is assigned to, or "" when no durable
// section holds it. Callers pass the row's canonical ref, which already
// carries the source, so no lookup can fall back to a bare ID.
func (p navigationProjection) pinSectionIDFor(ref appwire.Ref) string {
	assignment, ok := p.inputs.PinAssignments[hubcore.SessionPinKey(ref.SourceID, ref.ThreadID)]
	if !ok || !p.pinSectionIDs[assignment.SectionID] {
		return ""
	}
	return assignment.SectionID
}

// unseen reports whether a row's last turn ended after the hub's seen-through
// marker for it (S4). The marker is keyed by the row's own ref, the one a
// client marks it by, so a live session's Live, project and pin rows, which
// share that ref, agree.
func (p navigationProjection) unseen(ref appwire.Ref, turnEndedAt time.Time) bool {
	return p.inputs.SessionSeen.Unseen(hubcore.SessionPinKey(ref.SourceID, ref.ThreadID), turnEndedAt)
}

// seenThrough is a live row's seen-through mark (hubcore
// SessionSeenSnapshot.SeenThrough), nil for a row that isn't live or with no
// seen store.
func (p navigationProjection) seenThrough(ref appwire.Ref, live bool) *time.Time {
	if !live {
		return nil
	}
	return optionalTime(p.inputs.SessionSeen.SeenThrough(hubcore.SessionPinKey(ref.SourceID, ref.ThreadID)))
}

func cloneNavigationSummary(summary hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
	clone := summary
	clone.UpdatedAt = appwire.ClonePointer(summary.UpdatedAt)
	clone.CreatedAt = appwire.ClonePointer(summary.CreatedAt)
	clone.TurnEndedAt = appwire.ClonePointer(summary.TurnEndedAt)
	clone.SeenThrough = appwire.ClonePointer(summary.SeenThrough)
	clone.Tasks = appwire.ClonePointer(summary.Tasks)
	clone.Subagents = appwire.ClonePointer(summary.Subagents)
	clone.Failure = appwire.ClonePointer(summary.Failure)
	if clone.Failure != nil {
		clone.Failure.ResumesAt = appwire.ClonePointer(summary.Failure.ResumesAt)
	}
	if summary.Question != nil {
		question := *summary.Question
		question.Options = append([]string(nil), summary.Question.Options...)
		clone.Question = &question
	}
	clone.Children = make(hubapi.NavigationArray[hubapi.NavigationSessionSummary], len(summary.Children))
	for index, child := range summary.Children {
		clone.Children[index] = cloneNavigationSummary(child)
	}
	return clone
}

func navigationPage[T any](rows []T, offset uint32, limit, maximum int) ([]T, int) {
	limit = navigationLimit(limit, maximum)
	start, end := navigationRange(len(rows), offset, limit)
	return rows[start:end], len(rows) - end
}
func navigationLimit(limit, maximum int) int {
	if limit < 1 {
		return maximum
	}
	return min(limit, maximum)
}
func navigationRange(length int, offset uint32, limit int) (int, int) {
	if uint64(offset) >= uint64(length) {
		return length, length
	}
	start := int(offset)
	return start, min(start+limit, length)
}

func navigationJSONWithin(value any, maxBytes int) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(encoded) > maxBytes {
		return fmt.Errorf("exceeds %d bytes", maxBytes)
	}
	return nil
}
func countTreeNodes(rows []hubcore.TreeNode) int {
	count := 0
	for _, row := range rows {
		count++
		count += countTreeNodes(row.Children)
	}
	return count
}
func truncateNavigationRunes(value string, limit int) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	if limit <= 0 {
		return ""
	}
	if len(value) <= limit {
		return value
	}
	cut := -1
	count := 0
	for index := range value {
		if count == limit-1 {
			cut = index
		}
		if count == limit {
			return value[:cut] + "…"
		}
		count++
	}
	return value
}
func truncateNavigationBytes(value string, limit int) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	if len(value) <= limit {
		return value
	}
	if limit <= len("…") {
		return ""
	}
	cut := value[:limit-len("…")]
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}
