package hubcore

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
)

// Tree is the navigation data model.
//
//   - NeedsYou is the cross-project triage tier the sidebar renders at the top:
//     every awaiting/warning/errored session, errors first then oldest-blocked
//     first, hidden when empty. Archived sessions are excluded even if live.
//   - Projects is the flat, name-ordered list of active projects (those with
//     at least one non-archived session and not manually archived). Each
//     project's sessions are split into Current / Recent / Archived tiers.
//   - ArchivedProjects is the collapsed group at the bottom: projects that are
//     manually archived or whose every session is archived.
//   - Live is the flat live list consumed by the navigation projection and
//     rendered as the rail's "Live" section. Archived sessions are excluded:
//     an archived-but-still-running session is reachable under its project's
//     Archived tier instead, because archive is a clearing verb.
type Tree struct {
	NeedsYou         []TreeNode
	Live             []TreeNode
	Projects         []TreeProject
	ArchivedProjects []TreeProject
	favoriteLive     []TreeNode
}

// Snapshot returns a deep immutable copy of a tree, including the uncapped
// private tier slices retained for pagination. Consumers that retain a tree
// beyond their input snapshot must use this instead of copying Tree values.
func (t Tree) Snapshot() Tree {
	out, _ := t.SnapshotContext(context.Background())
	return out
}

// SnapshotContext is Snapshot with cancellation checks at every collection and
// recursive node boundary. It lets bounded navigation builds stop before a
// large retained tree has been copied in full.
func (t Tree) SnapshotContext(ctx context.Context) (Tree, error) {
	needsYou, err := cloneTreeNodesContext(ctx, t.NeedsYou)
	if err != nil {
		return Tree{}, err
	}
	live, err := cloneTreeNodesContext(ctx, t.Live)
	if err != nil {
		return Tree{}, err
	}
	projects, err := cloneTreeProjectsContext(ctx, t.Projects)
	if err != nil {
		return Tree{}, err
	}
	archived, err := cloneTreeProjectsContext(ctx, t.ArchivedProjects)
	if err != nil {
		return Tree{}, err
	}
	favorites, err := cloneTreeNodesContext(ctx, t.favoriteLive)
	if err != nil {
		return Tree{}, err
	}
	return Tree{NeedsYou: needsYou, Live: live, Projects: projects, ArchivedProjects: archived, favoriteLive: favorites}, nil
}

func cloneTreeProjectsContext(ctx context.Context, projects []TreeProject) ([]TreeProject, error) {
	out := make([]TreeProject, len(projects))
	for index, project := range projects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out[index] = project
		var err error
		// Sources is a slice, so the shallow struct copy above would share
		// its backing array with the retained tree. Clone it, keeping a nil
		// source list nil and an empty one empty.
		if project.Sources != nil {
			sources := make([]string, len(project.Sources))
			copy(sources, project.Sources)
			out[index].Sources = sources
		}
		if out[index].Current, err = cloneTreeNodesContext(ctx, project.Current); err != nil {
			return nil, err
		}
		if out[index].Recent, err = cloneTreeNodesContext(ctx, project.Recent); err != nil {
			return nil, err
		}
		if out[index].Archived, err = cloneTreeNodesContext(ctx, project.Archived); err != nil {
			return nil, err
		}
		if out[index].allCurrent, err = cloneTreeNodesContext(ctx, project.allCurrent); err != nil {
			return nil, err
		}
		if out[index].allRecent, err = cloneTreeNodesContext(ctx, project.allRecent); err != nil {
			return nil, err
		}
		if out[index].allArchived, err = cloneTreeNodesContext(ctx, project.allArchived); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func cloneTreeNodesContext(ctx context.Context, nodes []TreeNode) ([]TreeNode, error) {
	if nodes == nil {
		return nil, ctx.Err()
	}
	out := make([]TreeNode, len(nodes))
	for index, node := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out[index] = node
		out[index].RunningJobs = appwire.CloneEvenerJobs(node.RunningJobs)
		out[index].CompletedJobs = appwire.CloneEvenerJobs(node.CompletedJobs)
		out[index].Watches = appwire.CloneEvenerWatches(node.Watches)
		out[index].Tasks = appwire.CloneTaskAggregate(node.Tasks)
		out[index].Question = appwire.ClonePendingQuestion(node.Question)
		out[index].Failure = appwire.CloneThreadFailure(node.Failure)
		children, err := cloneTreeNodesContext(ctx, node.Children)
		if err != nil {
			return nil, err
		}
		out[index].Children = children
	}
	return out, nil
}

// PinCandidates returns every uncapped, authoritative top-level session that
// may populate a named pin section. Named pins stay reachable when their
// session or whole project is archived. Fork rows are
// excluded.
func (t Tree) PinCandidates() []TreeNode {
	var out []TreeNode
	seen := make(map[string]struct{})
	appendNode := func(node TreeNode) {
		if node.ID == "" || node.Kind != "session" {
			return
		}
		if _, ok := seen[node.ID]; ok {
			return
		}
		seen[node.ID] = struct{}{}
		out = append(out, node)
	}
	appendRows := func(rows []TreeNode) {
		for _, node := range rows {
			appendNode(node)
		}
	}
	for _, node := range t.favoriteLive {
		appendNode(node)
	}
	appendProject := func(project TreeProject) {
		appendRows(project.allCurrent)
		appendRows(project.allRecent)
		appendRows(project.allArchived)
	}
	for _, project := range t.Projects {
		appendProject(project)
	}
	for _, project := range t.ArchivedProjects {
		appendProject(project)
	}
	return out
}

// TreeProjectMember is one host-local project folded into a project coalesced
// by git repository. Source is "" for the controller's own sessions and the
// configured host name for a remote one.
type TreeProjectMember struct {
	Key        string
	Source     string
	WorkingDir string
}

// TreeProject groups sessions by canonical project identity. Its sessions are
// split into activity tiers (Current / Recent / Archived) computed from each
// session's last activity and archive decision.
type TreeProject struct {
	Name string
	// Key is the canonical identifier.Project.ID (or "no-project" for pathless
	// sessions). Name stays the basename for display.
	Key        string
	WorkingDir string // absolute path of the project's working directory; used to prefill the spawn form
	// Repository is the normalized git origin remote shared by this project's
	// sessions, or "" when no session recorded one. Projects in different
	// directories on different hosts coalesce by this identity in navigation.
	// Each source's sessions decide their directory's repository among
	// themselves, and sources that share a project key join one row only when
	// they recorded the same origin: a directory neither loses its origin to
	// another host's conflict nor borrows that host's.
	Repository string
	// Members identifies each (source, project key, working directory) backing
	// a project coalesced across hosts by Repository. Uncoalesced tree projects
	// leave it nil.
	Members []TreeProjectMember
	// Sessions split by activity tier:
	//   - Current  – last activity ≤ 24h, not archived.
	//   - Recent   – last activity 24h–2wk, not archived.
	//   - Archived – effective-archived (auto >2wk, or manual decision).
	Current  []TreeNode
	Recent   []TreeNode
	Archived []TreeNode
	// IsArchived is true when the project lives in the bottom Archived-projects
	// group: manually archived, or no non-archived (Current/Recent) sessions.
	IsArchived bool
	// LastActivity is the most recent last-touched moment (max last-activity,
	// i.e. OrderUpdatedAt) across the project's top-level sessions. It drives
	// the project's age; the project list is ordered by name.
	LastActivity time.Time
	RollupState  string // highest-attention state across this project's live sessions; "" if none
	// Magnitude rollup: how many of the project's live sessions are working
	// (RollupLive) vs. awaiting input (RollupAttn). The header renders these as
	// "⟳N · ◆M" so "how many need me" is legible without expanding — the single
	// rollup dot couldn't say that. Idle/ended sessions count toward neither.
	RollupLive int
	RollupAttn int
	// Sources are the distinct owning sources of the project's sessions: "" for
	// controller-local sessions and the configured host name for remote ones,
	// sorted for determinism. A project whose sessions all come from one source
	// has a single entry; a project that merges the same path/ID across hosts
	// carries every contributing source. Archive and favorite decisions are
	// keyed by (source, project ID), so the read path must consult each of these
	// rather than the bare ID (which only ever matches the controller's own
	// decisions).
	Sources []string
	// Expanded is the sidebar's auto-open rule: a project's children render
	// inline (and its disclosure starts open) only when it has a live session —
	// RollupLive > 0 || RollupAttn > 0. Everything else starts collapsed and
	// lazy-loads its children on first expand, which keeps the default payload
	// small when hundreds of idle/archived projects exist.
	Expanded bool
	// More* hold the per-tier overflow beyond maxSidebarSessionsPerTier. The
	// kept rows are the newest-created N; the sidebar shows "+N older" for the
	// rest.
	MoreCurrent  int
	MoreRecent   int
	MoreArchived int
	// The uncapped tier slices remain available for an explicit page request.
	// They are intentionally private: the baseline tree only exposes the kept
	// rows and additive overflow counts, while Page is the controlled seam for
	// revealing older rows.
	allCurrent  []TreeNode
	allRecent   []TreeNode
	allArchived []TreeNode
	Age         string // pre-formatted relative age of LastActivity ("now", "2m", "3h", "5d")
	// Worktrees is the count of distinct non-empty WorktreePath values across
	// the project's sessions, surfaced in the delete confirmation.
	Worktrees int
}

// TotalSessionCount returns the authoritative number of top-level rows in a
// project. It uses the uncapped tier slices retained for pagination rather
// than adding the capped-away counts, which are pagination metadata.
func (p TreeProject) TotalSessionCount() int {
	if p.allCurrent != nil || p.allRecent != nil || p.allArchived != nil {
		return len(p.allCurrent) + len(p.allRecent) + len(p.allArchived)
	}
	return len(p.Current) + len(p.Recent) + len(p.Archived)
}

const (
	currentWindow = 24 * time.Hour
	archiveWindow = 14 * 24 * time.Hour
	// maxSidebarSessionsPerTier caps how many session rows each tier
	// (Current/Recent/Archived) emits in the sidebar. A project with hundreds
	// of one-shot runs would otherwise bloat the partial; the kept rows are the
	// newest-created N and the overflow is summarised as a quiet "+N older"
	// note. A long-lived active session older than those rows can be capped
	// away here; Live and Needs you still carry it.
	maxSidebarSessionsPerTier = 50
	// SidebarSessionPageSize is the maximum number of capped-away rows a
	// single rail pagination request may reveal.
	SidebarSessionPageSize = maxSidebarSessionsPerTier
)

// capTier keeps the first n rows (the input is already most-recent first) and
// returns the kept slice plus the overflow count.
func capTier(rows []TreeNode, n int) ([]TreeNode, int) {
	if len(rows) <= n {
		return rows, 0
	}
	return rows[:n], len(rows) - n
}

// Page returns one bounded, ordered slice from a project's uncapped tier and
// the number still beyond the returned end. The baseline tree keeps only the
// newest 50 rows, so callers use the same offset to reveal the next page
// without changing the tier's ordering contract.
func (p TreeProject) Page(tier string, offset, limit int) ([]TreeNode, int, bool) {
	if offset < 0 || limit <= 0 {
		return nil, 0, false
	}
	rows, ok := p.TierRows(tier)
	if !ok {
		return nil, 0, false
	}
	if offset >= len(rows) {
		return []TreeNode{}, 0, true
	}
	end := offset + limit
	end = min(end, len(rows))
	return rows[offset:end], len(rows) - end, true
}

// TierRows returns a project's authoritative, ordered tier rows. It exposes
// the retained uncapped slices to immutable snapshot consumers without making
// them reconstruct a page by scanning or using an artificial offset.
func (p TreeProject) TierRows(tier string) ([]TreeNode, bool) {
	switch tier {
	case "current":
		if p.allCurrent != nil {
			return p.allCurrent, true
		}
		return p.Current, true
	case "recent":
		if p.allRecent != nil {
			return p.allRecent, true
		}
		return p.Recent, true
	case "archived":
		if p.allArchived != nil {
			return p.allArchived, true
		}
		return p.Archived, true
	default:
		return nil, false
	}
}

// SessionArchived reports whether the rail files a session as archived: the
// source that owns it archived its project, or its own decision archives it,
// or, with no decision, it has gone archiveWindow without activity. The Live
// band leaves such a session out, and search's archived flag reports it
// (S14). source is the project decision's owning source ("" for this hub's
// own); lastActivity is the session's last-activity time, now for a session
// with no meta, which age never archives.
func SessionArchived(decisions map[ArchiveKey]bool, sessionID, projectID, source string, lastActivity, now time.Time) bool {
	return projectArchivedDecision(decisions, projectID, []string{source}) ||
		classifySession(decisionFor(decisions, sessionID), lastActivity, now) == "archived"
}

// LiveSessionArchived is SessionArchived for a live entry, consulting only the
// project decision of the source that owns it: a project can merge the same
// ID/path across hosts, so a different host archiving the shared project ID
// does not archive this host's still-live session.
func LiveSessionArchived(decisions map[ArchiveKey]bool, entry LiveEntry, lastActivity, now time.Time) bool {
	return SessionArchived(decisions, SessionDecisionID(decisions, entry.SessionID, entry.WorkspaceRef), entry.Project.ID, liveEntrySource(entry), lastActivity, now)
}

// classifySession returns a session's sidebar tier from its last activity and
// archive decision. A user decision (archive/unarchive) overrides the auto rule;
// otherwise inactivity older than archiveWindow auto-archives.
func classifySession(decision *bool, lastActivity, now time.Time) string {
	archived := now.Sub(lastActivity) > archiveWindow
	if decision != nil {
		archived = *decision
	}
	if archived {
		return "archived"
	}
	if now.Sub(lastActivity) <= currentWindow {
		return "current"
	}
	return "recent"
}

// TreeNode represents a row in the sidebar.
//
// Kind:
//   - "session"  – top-level session
//   - "fork"     – branched session (⎇ glyph, same indent as session, dim)
type TreeNode struct {
	ID string
	// Ref is the canonical navigation identity advertised by a live daemon. It
	// is empty when the metadata ID is already the canonical navigation identity.
	Ref        string
	Title      string
	Project    string
	Branch     string // git branch at session start; empty when unknown
	State      string // "errored" | "awaiting" | "active" | "warning" | "idle" | "ended"
	AskPending bool   // true while the daemon reports an unanswered ask_user question
	// AwaitingAnswer is true while the daemon reports a send_and_await_answer
	// raise whose human reply has not resumed the session.
	AwaitingAnswer bool
	// ApprovalPending is true while the daemon reports a blocked
	// sandbox-exemption escalation (LiveEntry.PendingEscalation), the reason
	// promotedAttentionLevel puts an active session in NeedsYou. The node
	// keeps its real State.
	ApprovalPending bool
	// ApprovalTool and ApprovalTarget say what the oldest pending escalation
	// asks for: the tool that was denied and the full literal path it was
	// denied (LiveEntry.PendingEscalations[0]). Both are empty whenever
	// ApprovalPending is false. The path is shown for informed consent, so it
	// reaches human clients only, as thread/read's cards already do.
	ApprovalTool   string
	ApprovalTarget string
	// Question is the first question of the session's pending ask
	// (LiveEntry.PendingQuestion, S1b). Like the approval detail, every
	// builder sets it from one closure and only while AskPending is set, so a
	// row always names the question it says is pending.
	Question *appwire.PendingQuestion
	// Failure says why a Failed row failed (LiveEntry.Failure, S1c): its
	// daemon's summary, or the hub's own crashed cause for a crash-retained
	// entry. Every builder sets it from one closure, and only on a row whose
	// session is failed itself: a coordinator's row never names a subagent's
	// failure.
	Failure *appwire.ThreadFailure
	// Dormant is true for a session that has never run: no model response and
	// no accepted user input. An empty-prompt spawn creates one, and it reports
	// State "idle" — the same word a session that ran and finished reports — so
	// without this fact the two are indistinguishable to every consumer.
	//
	// It sits BESIDE State rather than inside that vocabulary because the two
	// answer independent questions: a session prompted a moment ago is
	// legitimately "active" with nothing in its history yet. Keeping them apart
	// is also what leaves rollup state, AttentionRank and NeedsYouBand
	// untouched — none of them gains a case to learn.
	Dormant bool
	// WakePending is true while the session's live entry owns anything that
	// can wake it: wakeSourceArmed, the one predicate the waiting attention
	// level reads. It is the raw fact beside State — a working session
	// carries it too — so clients derive their resting presentation from the
	// flag without re-deriving the sources. Every builder sets it from
	// fieldsFor, so a session's rows agree.
	WakePending bool
	// Archived is true when the rail files the session as archived: the
	// decision SessionArchived makes for the source that owns the row — its own
	// archive decision, its project's, or the two-week age rule (S14). It rides
	// the row so a consumer that shows an archived-but-still-running session (a
	// pin keeps one reachable) can tell it is archived (#4199).
	Archived bool
	Kind     string // "session" | "fork"
	// RunningJobs and CompletedJobs are the non-delegate jobs owned by this
	// session. Delegates are counted in Subagents, never listed as rows.
	RunningJobs   []appwire.EvenerJobInfo
	CompletedJobs []appwire.EvenerJobInfo
	// Watches are this session's own live watches, carried from its daemon's
	// diagnostics. Rows are never aggregated across sessions, so a receiver
	// watch that two sessions can see is counted once per owning summary.
	Watches []appwire.EvenerWatchInfo
	// TurnEndedAt is when a live session's last turn ended (LiveEntry.
	// LastTurnEndedAt, S4). Every builder sets it from one closure so a
	// session's rows agree; an ended session has none.
	TurnEndedAt time.Time
	// LastMessage is the opening of the session's last agent message (S1d): a
	// live session's from its probe, an ended one's from its meta. Every
	// builder sets it from one closure; subagent rows have none.
	LastMessage string
	// Model is the id of the model the session runs (S17): a live session's
	// current model from its probe, an ended one's from its meta. Every
	// builder sets it from one closure; subagent rows have none.
	Model string
	// Manager is the session's immutable start-time Manager property (S06):
	// a live session's from its daemon's probe, an ended one's from its meta,
	// so every row of one session agrees. A fresh root and a fork start with
	// false; Clear preserves the bit on the replacement session.
	Manager        bool
	ProjectManager bool
	// Tasks is this session's own task-list progress, carried from its live
	// entry; nil for a session with no live entry, which includes every
	// in-process child.
	Tasks *appwire.TaskAggregate
	// Subagents is a live root's whole-tree subagent tally (LiveEntry.Subagents,
	// S3). Every builder sets it from one closure; subagent rows, ended sessions
	// and a crashed daemon's rows have none.
	Subagents appwire.SubagentTally
	CreatedAt time.Time
	UpdatedAt time.Time
	Age       string // pre-formatted "now", "2m", "3h", "5d"
	Children  []TreeNode
}

// AgeString formats a duration since t as a human-readable string.
func AgeString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// EffectiveWorkingDir returns the directory the hub should treat as a
// session's home for grouping, spawn prefill, and resume. When the session
// is actively inside a worktree (managed or path-entered — native worktree
// tools spec §7 "Hub consumers of the persisted working dir must migrate"),
// that's the restore root the worktree was entered from, not the worktree
// path itself: grouping/prefilling/resuming by the worktree path would land
// on a phantom project named after the worktree leaf (e.g. "dlg_01H...") or
// hub-driven `--dir` the session straight into the worktree, bypassing the
// lock and validation rules Task 18's resume re-entry applies. Otherwise
// it's just the session's persisted working directory.
func EffectiveWorkingDir(m schema.SessionMeta) string {
	return m.HomeDir()
}

// projectDisplayName returns the sidebar project label for a working
// directory, preferring the resolved checkout root over the selected
// directory's own leaf.
func projectDisplayName(workingDir string, project identifier.Project) string {
	if project.CanonicalPath != "" {
		workingDir = project.CanonicalPath
	}
	if workingDir == "" {
		return "(no project)"
	}
	return filepath.Base(workingDir)
}

// projectName returns the sidebar project label for a session meta.
func projectName(m schema.SessionMeta) string {
	return projectDisplayName(EffectiveWorkingDir(m), identifier.Project{})
}

// nodeTitle computes the display title for a tree node.
//
// A session with neither a generated name nor a prompt falls back to a short,
// human-friendlier rendering of its ID rather than the full 22-character
// UUIDv7 base62 payload, which clutters the sidebar. Older sessions persisted
// before OriginalPrompt was captured are one such case; an empty-prompt spawn
// (kata ytpa), which starts a session dormant and unnamed, is the ordinary one.
//
// The fallback triggers on SessionDisplayName having nothing better to offer
// than the ID itself, not on it returning "" — returning the bare ID IS its
// documented last resort, so an emptiness check could only ever fire for a
// session with no ID at all. Live and indexed rows use the same fallback.
func nodeTitle(m schema.SessionMeta, kind string) string {
	base := truncateTitle(schema.SessionDisplayName(m))
	if base == "" || base == strings.TrimSpace(m.ID) {
		base = ShortID(strings.TrimSpace(m.ID))
	}
	if kind == "fork" && m.ForkLabel != "" {
		return base + " · " + m.ForkLabel
	}
	return base
}

// maxTitleRunes caps sidebar node titles. Titles fall back to the session's
// full OriginalPrompt, which can run to tens of kilobytes; a one-line sidebar
// row only ever shows the first couple hundred characters, and shipping the
// full prompt for every archived session made the navigation payload
// megabytes heavier than it needed to be. The full prompt remains available
// from the session detail endpoints.
const maxTitleRunes = 200

// truncateTitle caps s at maxTitleRunes runes, appending an ellipsis when it
// truncates. Rune-safe: never splits a multi-byte character.
//
// A title is usually far longer than the cap, and this runs once per sort key
// and once per row, so it walks the string's runes in place rather than
// materializing a rune slice of the whole title. Text that is not valid UTF-8
// takes the rune-slice path, because converting its bytes to runes is what
// renders the replacement characters the row shows.
func truncateTitle(s string) string {
	if !utf8.ValidString(s) {
		r := []rune(s)
		if len(r) <= maxTitleRunes {
			return s
		}
		return string(r[:maxTitleRunes-1]) + "…"
	}
	if utf8.RuneCountInString(s) <= maxTitleRunes {
		return s
	}
	offset := 0
	for range maxTitleRunes - 1 {
		_, size := utf8.DecodeRuneInString(s[offset:])
		offset += size
	}
	return s[:offset] + "…"
}

// ShortID renders an unnamed session ID compactly. Clients know a title of this
// form as a stand-in and show any other title they have for the session instead
// (sessionTitle in appwire-client/typescript, SessionTitle in EvenerCore).
func ShortID(id string) string {
	if len(id) <= 14 {
		return id
	}
	return "session " + id[len(id)-6:]
}

// NormalizeState accepts Codex thread status terms and maps them to hub UI
// display states.
func NormalizeState(s string) string {
	switch s {
	case "":
		return "idle"
	case appwire.ThreadStatusAwaiting:
		return "awaiting"
	case appwire.ThreadStatusActive:
		return "active"
	case appwire.ThreadStatusSystemError:
		return "errored" // first-class red error lane (spec v5) — no longer grouped with awaiting
	case appwire.ThreadStatusRestartRequired:
		return appwire.ThreadStatusRestartRequired
	case appwire.ThreadStatusWarning:
		return "warning"
	case appwire.ThreadStatusIdle:
		return "idle"
	case appwire.ThreadStatusClosed, "ended":
		return "ended"
	case "errored":
		return "errored"
	case appwire.ThreadStatusNotLoaded:
		return "notLoaded"
	default:
		return "notLoaded"
	}
}

// nodeKind returns "fork", "subagent", or "session" for a meta.
//
// A "fork" is the *snapshotted original* of an edit — the older branch that
// was preserved when the user edited a prior message. It carries the
// user-supplied ForkLabel.  The newer (active) branch carries
// ParentSessionID but no ForkLabel and renders as a normal session.
func nodeKind(m schema.SessionMeta) string {
	if m.IsSubagent {
		return "subagent"
	}
	if m.ForkLabel != "" {
		return "fork"
	}
	return "session"
}

// nestedSessionIDs computes, from metas alone (no project resolution, no
// disk I/O), which session IDs render nested under another top-level row
// instead of getting one of their own: subagents (nested under their
// parent) and fork-superseded parents (ForkLabel set — the snapshotted
// original of an edited message, see nodeKind's doc — nested under the
// active branch that superseded it). forkChildren (origin_id -> latest
// non-subagent child ID) is also returned since assembling the tree needs
// it again to find which top-level row a fork-superseded parent attaches
// under.
//
// RootIndex (and through it BuildTree's project/tier assembly, tierEligible)
// calls this one function, so a session can never be
// top-level to one and nested (hence excluded) to another.
func nestedSessionIDs(metas []schema.SessionMeta) (nested map[string]struct{}, forkChildren map[string]string) {
	forkChildren = make(map[string]string)
	for _, m := range metas {
		if m.ParentSessionID != "" && !m.IsSubagent {
			forkChildren[m.ParentSessionID] = m.ID
		}
	}
	nested = make(map[string]struct{})
	for _, m := range metas {
		switch {
		case m.IsSubagent && m.ParentSessionID != "":
			nested[m.ID] = struct{}{}
		case m.ForkLabel != "":
			if _, ok := forkChildren[m.ID]; ok {
				nested[m.ID] = struct{}{}
			}
		}
	}
	return nested, forkChildren
}

// pruneLiveSubtree keeps only live descendants of node (present in liveMap).
// The node itself is always kept: the Live tier calls this only on live
// top-level rows, whose children are fork originals.
func pruneLiveSubtree(node TreeNode, liveMap map[string]LiveEntry) TreeNode {
	kept := make([]TreeNode, 0, len(node.Children))
	for _, child := range node.Children {
		if _, ok := liveMap[child.ID]; !ok {
			continue
		}
		kept = append(kept, pruneLiveSubtree(child, liveMap))
	}
	node.Children = kept
	return node
}

// BuildTree assembles the sidebar Tree from all session metas, the
// currently-live set, explicit archive decisions, and the project identities
// sessions may take (SessionProjects), using the current wall clock for tier
// classification. Grouping and ordering do not perform filesystem or Git
// resolution.
func BuildTree(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool, projects SessionProjects) Tree {
	return buildTreeAtWith(metas, live, decisions, time.Now(), projects)
}

// buildTreeAtWith is the one assembly every entry point shares: the live-only
// sessions gain their temporary rows, then the tree is grouped and built.
func buildTreeAtWith(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool, now time.Time, projects SessionProjects) Tree {
	effectiveMetas, sessionIsIndexed := treeMetasWithLive(metas, live, now, projects.ByPath)
	return buildTreeAt(effectiveMetas, live, decisions, now, projects, sessionIsIndexed)
}

// ResolveProjectMap resolves every distinct live/past working directory once
// at the tree ingestion boundary. Failed resolutions are intentionally absent;
// pathless entries remain in the presentation-only no-project bucket.
func ResolveProjectMap(metas []schema.SessionMeta, live []LiveEntry) map[string]identifier.Project {
	projects, _ := resolveProjectMap(nil, metas, live, false)
	return projects
}

// ResolveProjectMapSkippingMissing resolves the same working-directory
// identities as ResolveProjectMap, but returns an error if a non-empty path
// fails to resolve for any reason other than the path itself being absent
// (fs.ErrNotExist from lstat). An absent path names no project and is omitted
// from the map; a dangling symlink or an existing worktree whose gitdir target
// is missing stays fatal.
func ResolveProjectMapSkippingMissing(metas []schema.SessionMeta, live []LiveEntry) (map[string]identifier.Project, error) {
	return resolveProjectMap(nil, metas, live, true)
}

func resolveProjectMap(cache *ProjectMapCache, metas []schema.SessionMeta, live []LiveEntry, skipMissing bool) (map[string]identifier.Project, error) {
	return resolveProjectMapInputs(cache, ProjectMapInputsFor(metas, live), skipMissing)
}

// resolveProjectMapInputs is the one resolution walk every form shares.
func resolveProjectMapInputs(cache *ProjectMapCache, inputs ProjectMapInputs, skipMissing bool) (map[string]identifier.Project, error) {
	projects := make(map[string]identifier.Project)
	var memo *projectMapLookupMemo
	if cache != nil {
		memo = newProjectMapLookupMemo()
	}
	// failedPaths records paths whose resolution failed and was tolerated
	// earlier in this call, so a missing path repeated across many entries
	// costs one resolution attempt. Successful paths are already represented
	// by projects.
	// The set lives here, not in a package-level cache, so a directory recreated
	// between captures resolves on the next capture; a nil cache keeps that
	// freshness for every capture, and a ProjectMapCache preserves it by
	// re-validating each answer's stat guards on every hit.
	var failedPaths map[string]struct{}
	resolve := func(path string) error {
		if _, ok := projects[path]; ok {
			return nil
		}
		if _, ok := failedPaths[path]; ok {
			return nil
		}
		project, err := resolveProjectForMap(cache, path, memo)
		if err != nil {
			if skipMissing && !pathAbsentFailure(path, err) {
				return fmt.Errorf("resolve project %q: %w", path, err)
			}
			if failedPaths == nil {
				failedPaths = make(map[string]struct{})
			}
			failedPaths[path] = struct{}{}
			return nil
		}
		projects[path] = project
		return nil
	}
	for _, path := range inputs.Dirs {
		if err := resolve(path); err != nil {
			return nil, err
		}
	}
	for _, le := range inputs.Live {
		path := le.WorkingDir
		if path == "" {
			continue
		}
		if _, ok := projects[path]; ok {
			continue
		}
		if le.Project.ID != "" {
			projects[path] = le.Project
			continue
		}
		if err := resolve(path); err != nil {
			return nil, err
		}
	}
	return projects, nil
}

// resolveProjectForMap resolves one working directory, through cache when one
// is threaded and a guarded answer is stored.
func resolveProjectForMap(cache *ProjectMapCache, path string, memo *projectMapLookupMemo) (identifier.Project, error) {
	if cache == nil {
		return identifier.ResolveProject(path)
	}
	return cache.resolveProjectWithMemo(path, memo)
}

// treeMetasWithLive combines indexed metadata with live-only project sessions.
func treeMetasWithLive(metas []schema.SessionMeta, live []LiveEntry, now time.Time, resolvedProjects map[string]identifier.Project) ([]schema.SessionMeta, map[string]bool) {
	superseded := conversationSessions(metas, live)
	replacementSources := replacementMetadataSources(metas, live)
	effectiveMetas := make([]schema.SessionMeta, 0, len(metas))
	sessionIsIndexed := make(map[string]bool, len(metas))
	for _, m := range metas {
		if _, replaced := superseded[m.ID]; replaced {
			continue
		}
		effectiveMetas = append(effectiveMetas, m)
		if m.ID == "" {
			continue
		}
		sessionIsIndexed[m.ID] = true
	}
	// A newly-created daemon can appear in the roster before the past index's
	// next rebuild. Give live sessions with a resolved project identity a
	// temporary metadata record so they still populate that project's catalog.
	// Pathless and unresolved live sessions remain in the flat Live tier until
	// they acquire metadata or a project identity, except for a replacement
	// whose retired metadata can provide the same temporary project anchor.
	for _, le := range live {
		if le.SessionID == "" || le.WorkingDir == "" {
			continue
		}
		_, replacement := replacementSources[le.SessionID]
		if _, resolved := resolvedProjects[le.WorkingDir]; !resolved && !replacement {
			continue
		}
		if _, exists := sessionIsIndexed[le.SessionID]; exists {
			continue
		}
		startedAt := le.StartedAt
		if startedAt.IsZero() {
			startedAt = now
		}
		meta := schema.SessionMeta{
			ID:        le.SessionID,
			Name:      le.probedName,
			CreatedAt: startedAt,
			UpdatedAt: startedAt,
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: le.WorkingDir},
		}
		if source, ok := replacementSources[le.SessionID]; ok {
			// The replacement is a new thread instance. Carry only the
			// environment/project identity needed to keep it catalogued while
			// its own metadata lands; its title, prompt, and lineage belong to
			// the retired instance and must not be copied into the new row.
			meta.EnvInfo = source.EnvInfo
			meta.Origin = source.Origin
			meta.WorktreePath = source.WorktreePath
			meta.WorktreeManaged = source.WorktreeManaged
			meta.WorktreeRestoreRoot = source.WorktreeRestoreRoot
			if le.WorkingDir != "" {
				meta.EnvInfo.WorkingDir = le.WorkingDir
			}
		}
		effectiveMetas = append(effectiveMetas, meta)
		sessionIsIndexed[le.SessionID] = false
	}
	return effectiveMetas, sessionIsIndexed
}

func liveWorkspaceIdentity(entry LiveEntry) (string, appwire.Ref, bool) {
	currentID := strings.TrimSpace(entry.SessionID)
	ref, err := appwire.ParseRef(strings.TrimSpace(entry.WorkspaceRef))
	if err != nil || currentID == "" || (entry.SourceID != "" && ref.SourceID != entry.SourceID) {
		return "", appwire.Ref{}, false
	}
	return currentID, ref, true
}

// LiveRowRef is the ref a live root's Live row carries (treeLive.refs in
// buildTreeAt): the workspace ref its daemon advertises when that
// ref is valid for the daemon's own source, else the session's local ref. A
// client joining per-session data to Board rows by ref, as it does with
// evener/activity/read, needs this exact spelling.
func LiveRowRef(entry LiveEntry) string {
	if _, ref, ok := liveWorkspaceIdentity(entry); ok {
		return ref.String()
	}
	return appwire.LocalRef(entry.SessionID).String()
}

// takenOverRef is the conversation a saved session answers for beyond its own.
func takenOverRef(sessionID, workspaceRef string) (appwire.Ref, bool) {
	if workspaceRef == "" {
		return appwire.Ref{}, false
	}
	ref, err := appwire.ParseRef(workspaceRef)
	if err != nil || ref.SourceID != appwire.LocalSourceID || ref.ThreadID == sessionID {
		return appwire.Ref{}, false
	}
	return ref, true
}

// conversationSessions names, for every session that no longer answers for its
// conversation, the session that does. A conversation keeps the ID of the
// session that opened it, and every thread/clear replacement keeps its claim on
// it, so all but one of them would show the same conversation again. A live
// daemon's claim outranks the saved record; among saved records the claim that
// schema.ConversationClaimOutranks puts first stands. A session with a daemon of
// its own answers for itself unless the conversation it opened moved on.
func conversationSessions(metas []schema.SessionMeta, live []LiveEntry) map[string]string {
	answering := make(map[string]string)
	served := make(map[string]bool)
	for _, entry := range live {
		id, ref, ok := liveWorkspaceIdentity(entry)
		if !ok {
			continue
		}
		served[id] = true
		if held := answering[ref.ThreadID]; held == "" || ref.ThreadID != id {
			answering[ref.ThreadID] = id
		}
	}
	claims := make(map[string][]schema.SessionMeta)
	for _, m := range metas {
		if ref, ok := takenOverRef(m.ID, m.WorkspaceRef); ok {
			claims[ref.ThreadID] = append(claims[ref.ThreadID], m)
		}
	}
	current := make(map[string]string)
	for conversation, claimants := range claims {
		if answering[conversation] == "" {
			first := claimants[0]
			for _, m := range claimants[1:] {
				if schema.ConversationClaimOutranks(m, first) {
					first = m
				}
			}
			answering[conversation] = first.ID
		}
		for _, m := range claimants {
			if id := answering[conversation]; m.ID != id && !served[m.ID] {
				current[m.ID] = id
			}
		}
	}
	for conversation, id := range answering {
		if id != conversation {
			current[conversation] = id
		}
	}
	return current
}

func replacementMetadataSources(metas []schema.SessionMeta, live []LiveEntry) map[string]schema.SessionMeta {
	sources := make(map[string]schema.SessionMeta)
	// Only a live entry that supersedes another thread's session needs the
	// retired metadata, so the by-ID index is built on the first such entry
	// rather than for every capture.
	var byID map[string]schema.SessionMeta
	for _, entry := range live {
		currentID, ref, ok := liveWorkspaceIdentity(entry)
		if !ok || ref.ThreadID == currentID {
			continue
		}
		if byID == nil {
			byID = make(map[string]schema.SessionMeta, len(metas))
			for _, meta := range metas {
				if meta.ID == "" {
					continue
				}
				current, exists := byID[meta.ID]
				if !exists || sessionMetaLess(meta, current) {
					byID[meta.ID] = meta
				}
			}
		}
		if source, ok := byID[ref.ThreadID]; ok {
			sources[currentID] = source
		}
	}
	return sources
}

func projectKeyForPath(path string, resolvedProjects map[string]identifier.Project) string {
	if project := resolvedProjects[path]; project.ID != "" {
		return project.ID
	}
	return "no-project"
}

// BuildTreeAt is BuildTree with an injected clock so tier classification
// (Current/Recent/Archived, by last-activity age) is deterministic in tests.
// resolvedProjects is keyed by EffectiveWorkingDir so grouping and sorting
// helpers perform no filesystem or Git resolution.
func BuildTreeAt(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool, now time.Time, resolvedProjects map[string]identifier.Project) Tree {
	return BuildTreeAtWithReportedProjects(metas, live, decisions, now, resolvedProjects, nil)
}

// BuildTreeAtWithReportedProjects is BuildTreeAt with each remote thread's
// own project identity, keyed by session ID. resolvedProjects was resolved on
// the controller's filesystem and serves as every path's candidate, so it says
// which project a path names here, not on the host that reported the session.
func BuildTreeAtWithReportedProjects(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool, now time.Time, resolvedProjects, reportedProjects map[string]identifier.Project) Tree {
	projects := SessionProjects{Local: resolvedProjects, ByPath: resolvedProjects, Reported: reportedProjects}
	return buildTreeAtWith(metas, live, decisions, now, projects)
}

func buildTreeAt(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool, now time.Time, projects SessionProjects, sessionIsIndexed map[string]bool) Tree {
	sortSessionMetas(metas, SessionOrderLess)
	metas = dedupeMetasByID(metas)

	// roots: the shared lineage nesting (subagents, plus fork-superseded
	// parents) attention.go's tierEligible also draws from — see
	// nestedSessionIDs — so a session can't be top-level here and
	// tier-eligible there, or vice versa.
	roots := NewRootIndex(metas)
	b := &treeBuilder{
		live:      live,
		decisions: decisions,
		now:       now,
		lv:        newTreeLive(metas, live, sessionIsIndexed, projects),
		roots:     roots,
		// At most one entry per fork continuation, which is how many parents
		// groupTopLevel can nest children under.
		childrenByParent: make(map[string][]schema.SessionMeta, len(roots.forkChildren)),
	}
	accums := b.groupTopLevel(metas)
	workingRoots := b.lv.workingRoots(metas, b.roots, b.isSubagent)

	treeProjects := make([]TreeProject, 0, len(accums))
	for _, acc := range accums {
		treeProjects = append(treeProjects, b.buildProject(acc, workingRoots))
	}
	activeProjects, archivedProjects := splitProjectsByArchive(treeProjects)

	liveNodes := b.liveTier()
	needsYou := b.needsYouTier()

	return Tree{
		NeedsYou:         needsYou,
		Live:             liveNodes,
		Projects:         activeProjects,
		ArchivedProjects: archivedProjects,
		// Live already excludes archived sessions, which is exactly the
		// candidate rule the pinned tier wants — one shared result, not a
		// second copy of the rule.
		favoriteLive: liveNodes,
	}
}

// treeBuilder holds the inputs and shared indexes the navigation tree is
// assembled from; each tier of the tree is one method.
type treeBuilder struct {
	live      []LiveEntry
	decisions map[ArchiveKey]bool
	now       time.Time
	lv        *treeLive
	roots     *RootIndex
	// childrenByParent maps a new active fork branch to the snapshotted
	// originals nested under it; groupTopLevel fills it.
	childrenByParent map[string][]schema.SessionMeta
}

// sourceProjectKey identifies one source's sessions of one project: the
// controller's own, keyed by its path resolution, or one connected host's,
// keyed by the identity that host's hub reported for the session. The same
// directory path on two hosts can name two different projects, so gathering
// each source's sessions apart lets each decide its directory's repository
// among its own.
type sourceProjectKey struct {
	source string
	key    string
}

// repositoryProjectKey identifies the row that the groups sharing a project
// key fold into: the ones whose sessions recorded one repository. A
// directory without an origin is a project of each host that runs sessions
// there, so groups that recorded no repository fold only within their own
// source; a directory that recorded one stays apart from another host's that
// recorded none or another.
type repositoryProjectKey struct {
	repository string
	key        string
	// source is set only when repository is "", keeping the repositoryless
	// groups of different sources apart.
	source string
}

// projectAccum gathers the sessions of one project while the tree is grouped.
type projectAccum struct {
	name       string // basename for display
	topLevel   []schema.SessionMeta
	workingDir string          // the full grouping path ("" for no-project)
	worktrees  map[string]bool // distinct WorktreePath set
	project    identifier.Project
	path       string
	// key is the canonical project ID, or the presentation path of sessions
	// that resolved to none: what the groups folded into this row share.
	key string
	// sources is the set of owning sources of this project's sessions, used
	// to resolve (source, project ID)-keyed archive decisions.
	sources map[string]bool
	// repository is the normalized git origin remote recorded by this
	// project's sessions, used to coalesce cross-host duplicates. Sessions in
	// one directory that report conflicting origins clear it so mixed histories
	// never absorb another host's matching checkout.
	repository         string
	repositoryConflict bool
	// source is the one owning source of the group while it is gathered, before
	// any fold; a merged row carries the union in sources.
	source string
}

// merge folds the group of another source that shares this row's project key
// and repository into this one: its sessions, worktrees and sources join, so
// the row's tiers, archive vote and live filter read every source it holds.
// A group that knows the project's canonical path hands the row its name and
// working directory when this group's own identity carried only the ID.
func (a *projectAccum) merge(other *projectAccum) {
	a.topLevel = append(a.topLevel, other.topLevel...)
	for worktree := range other.worktrees {
		a.worktrees[worktree] = true
	}
	for source := range other.sources {
		a.sources[source] = true
	}
	if other.project.ID != "" && other.project.CanonicalPath != "" && a.project.CanonicalPath == "" {
		a.project, a.name, a.workingDir = other.project, other.name, other.workingDir
	}
}

// Navigation lists top-level sessions only. A subagent is one its meta
// says so or one a live entry reports as its running child, whether or not
// its parent resolves: it has no row of its own, and an orphan vanishes.
// Its activity still reaches its root through the rollup.
func (b *treeBuilder) isSubagent(id string) bool {
	return b.roots.IsSubagent(id) || b.lv.runningSubagentIDs[id]
}

// markArchivedTree sets the archived fact on a node tree (#4199): every row
// and every nested fork original, each from its own session identity, its
// owning source and its last activity. A session with no meta has none to
// age, so now stands in, the way the Live filter reads it. A nested row is
// served in its own right — a location summary and the archived list both
// carry it — so it must carry the fact too. projectKeyFor gives a row its
// canonical project identity.
func (b *treeBuilder) markArchivedTree(nodes []TreeNode, projectKeyFor func(TreeNode) string) {
	var walk func([]TreeNode)
	walk = func(rows []TreeNode) {
		for index := range rows {
			node := &rows[index]
			source := sessionSourceFromID(node.ID)
			if entry, live := b.lv.liveMap[node.ID]; live {
				source = liveEntrySource(entry)
			}
			lastActivity := b.now
			if _, hasMeta := b.lv.metaMap[node.ID]; hasMeta {
				lastActivity = node.UpdatedAt
			}
			node.Archived = SessionArchived(b.decisions, SessionDecisionID(b.decisions, node.ID, node.Ref), projectKeyFor(*node), source, lastActivity, b.now)
			walk(node.Children)
		}
	}
	walk(nodes)
}

// nodeProjectKey is a row's own project identity, for the sections that are
// not grouped under one project: Live and Needs you. It is the identity the
// row's project group would be keyed by, so a project archive decision stored
// under the row's owning source and that identity marks the flat row too.
func (b *treeBuilder) nodeProjectKey(node TreeNode) string {
	workingDir := ""
	if m, ok := b.lv.metaMap[node.ID]; ok {
		workingDir = EffectiveWorkingDir(*m)
	} else if entry, ok := b.lv.liveMap[node.ID]; ok {
		workingDir = entry.WorkingDir
	} else {
		return "no-project"
	}
	if project := b.lv.sessionProject(node.ID, workingDir); project.ID != "" {
		return project.ID
	}
	return "no-project"
}

// groupTopLevel groups the top-level metas by canonical project identity while
// preserving each record's explicit parent lineage, in first-seen order. The
// controller's sessions take the identity its path resolution gave their
// directory; another host's sessions take the identity that host's hub
// reported for them. Each source's sessions of a project are gathered on their
// own first, so a directory's repository is decided among one host's sessions
// only; the groups that share a project key then fold into one row when they
// recorded the same repository. It also records, in childrenByParent, which
// fork originals nest under their new active branch (forkChildren maps
// origin_id -> latest_child_id). Per spec: the new active branch is top-level;
// the original is the dim sibling.
func (b *treeBuilder) groupTopLevel(metas []schema.SessionMeta) []*projectAccum {
	forkChildren := b.roots.forkChildren
	groups := make(map[sourceProjectKey]*projectAccum) // keyed by source and canonical project ID or presentation path
	var bySource []*projectAccum                       // insertion order for stable output

	for _, m := range metas {
		if b.isSubagent(m.ID) {
			continue
		}
		path := EffectiveWorkingDir(m)
		source := sessionSourceFromID(m.ID)
		project := b.lv.sessionProject(m.ID, path)
		groupKey := path
		if project.ID != "" {
			groupKey = project.ID
		}
		acc := groups[sourceProjectKey{source: source, key: groupKey}]
		if acc == nil {
			acc = &projectAccum{name: projectDisplayName(path, project), worktrees: map[string]bool{}, project: project, path: path, key: groupKey, sources: map[string]bool{}, source: source}
			groups[sourceProjectKey{source: source, key: groupKey}] = acc
			bySource = append(bySource, acc)
		}
		// A carried fallback identity can know the project's ID without its
		// canonical path (the recorded working directory no longer resolves —
		// e.g. a deleted worktree). When a sibling session's identity for the
		// same project does carry the canonical path, adopt it: the group takes
		// the resolved checkout's name and working directory, not the dead
		// directory's leaf.
		if project.ID != "" && project.CanonicalPath != "" &&
			(acc.project.ID == "" || (acc.project.ID == project.ID && acc.project.CanonicalPath == "")) {
			acc.project = project
			acc.name = filepath.Base(project.CanonicalPath)
			acc.workingDir = project.CanonicalPath
		}
		if acc.project.ID == "" && project.ID != "" {
			acc.project = project
		}
		if acc.workingDir == "" && project.CanonicalPath != "" {
			acc.workingDir = project.CanonicalPath
		} else if acc.workingDir == "" && acc.path != "" {
			acc.workingDir = acc.path
		}
		if m.WorktreePath != "" {
			acc.worktrees[m.WorktreePath] = true
		}
		// The owning hub is the only source of a remote row's repository: it
		// normalizes its own session's origin and sends the value on the row, and
		// a host that sent none has a row with no repository until that hub is
		// upgraded. This hub normalizes only its own sessions' raw origins. A
		// remote row's sanitized origin is never normalized here: the sanitizer
		// keeps a transport helper's arguments, which the owning hub refused to
		// identify for exactly that reason.
		repository := m.EnvInfo.GitRepository
		if repository == "" && source == "" {
			repository = identifier.NormalizeRepository(m.EnvInfo.GitOriginURL)
		}
		if repository != "" && !acc.repositoryConflict {
			switch {
			case acc.repository == "":
				acc.repository = repository
			case acc.repository != repository:
				acc.repository = ""
				acc.repositoryConflict = true
			}
		}
		acc.sources[source] = true
		switch {
		case m.ForkLabel != "":
			// This meta is the snapshotted original of a fork. The active
			// branch (the meta whose ParentSessionID == m.ID) is top-level;
			// this one becomes the dim child of that active branch (membership:
			// nestedSessionIDs).
			if newID, ok := forkChildren[m.ID]; ok {
				b.childrenByParent[newID] = append(b.childrenByParent[newID], m)
			} else {
				// No active branch references this — keep top-level.
				acc.topLevel = append(acc.topLevel, m)
			}
		default:
			// Top-level: either no parent, or the active branch of a fork
			// (parent set but no ForkLabel of its own).
			acc.topLevel = append(acc.topLevel, m)
		}
	}

	// The groups that share a project key fold into one row when their sessions
	// recorded the same repository. A directory that recorded no origin is a
	// project of each host that runs sessions there: its groups stay apart
	// across sources, and apart from a directory that recorded an origin.
	rows := make(map[repositoryProjectKey]*projectAccum, len(groups))
	projectOrder := make([]*projectAccum, 0, len(groups))
	for _, acc := range bySource {
		key := repositoryProjectKey{repository: acc.repository, key: acc.key}
		if acc.repository == "" {
			key.source = acc.source
		}
		if into := rows[key]; into != nil {
			into.merge(acc)
			continue
		}
		rows[key] = acc
		projectOrder = append(projectOrder, acc)
	}
	return projectOrder
}

// buildNode is the single recursive path for top-level rows and their
// children. The path-local visited set prevents malformed lineage cycles
// from recursing forever or hoisting a cycle member elsewhere.
func (b *treeBuilder) buildNode(m schema.SessionMeta, kind string, acc *projectAccum, path map[string]bool) TreeNode {
	path[m.ID] = true
	defer delete(path, m.ID)

	// Start from the one helper that fills every live-derived field, then
	// overlay this node's meta-derived and node-specific ones.
	node := b.lv.fieldsFor(m.ID)
	node.ID = m.ID
	node.Title = nodeTitle(m, kind)
	node.Project = acc.name
	node.Branch = m.EnvInfo.GitBranch
	node.Kind = kind
	node.CreatedAt = OrderCreatedAt(m.CreatedAt, m.UpdatedAt)
	node.UpdatedAt = OrderUpdatedAt(m.UpdatedAt, m.CreatedAt)
	node.Age = AgeString(OrderUpdatedAt(m.UpdatedAt, m.CreatedAt))

	// Children are fork originals only; a subagent has no row.
	forks := slices.Clone(b.childrenByParent[m.ID])
	sortSessionMetas(forks, SessionOrderLess)
	seenChildren := make(map[string]struct{}, len(forks))
	for _, c := range forks {
		if path[c.ID] {
			continue
		}
		if _, seen := seenChildren[c.ID]; seen {
			continue
		}
		seenChildren[c.ID] = struct{}{}
		node.Children = append(node.Children, b.buildNode(c, "fork", acc, path))
	}
	return node
}

// rollupSessions returns the project's highest-attention state (for the dot
// fallback) plus the magnitude counts the header renders. Each top-level
// session, its fork originals and its subagents form one task tree:
// descendant activity keeps the project working, but cannot inflate the count
// beyond one for that task tree. A descendant (any depth) can only ever raise
// the task tree's state to "active"; only the top-level session's own state can
// raise the rollup into an attention state (#2557). That state is read
// through hubapi.AttentionState, so a session blocked on an approval
// needs you rather than reading as working. Subagent failures still show
// in the session's own Subagents chip and list. A session on a host out of
// reach adds nothing: nobody knows what it does now, or can answer it.
func rollupSessions(sessions []TreeNode, workingRoots map[string]bool, live map[string]LiveEntry) (rollup string, rollupLive, rollupAttn int) {
	bestRank := 0
	activeRank := hubapi.RollupRank("active", false, false, false)
	for _, s := range sessions {
		if live[s.ID].HostOffline {
			continue
		}
		taskState := s.State
		// The root's own pending facts decide its attention; a descendant can
		// only raise the task tree to "active", never invent a question or
		// approval.
		var includeDescendants func(TreeNode)
		includeDescendants = func(node TreeNode) {
			if (node.State == "active" || len(node.RunningJobs) > 0) &&
				activeRank > hubapi.RollupRank(taskState, s.AskPending, s.ApprovalPending, s.AwaitingAnswer) {
				taskState = "active"
			}
			for _, child := range node.Children {
				includeDescendants(child)
			}
		}
		includeDescendants(s)
		if workingRoots[s.ID] && activeRank > hubapi.RollupRank(taskState, s.AskPending, s.ApprovalPending, s.AwaitingAnswer) {
			taskState = "active"
		}
		if rank := hubapi.RollupRank(taskState, s.AskPending, s.ApprovalPending, s.AwaitingAnswer); rank > bestRank {
			bestRank = rank
			rollup = reportedRollupState(taskState, s.AskPending, s.ApprovalPending, s.AwaitingAnswer)
		}
		switch level := promotedAttentionLevel(taskState, s.AskPending, s.ApprovalPending, s.AwaitingAnswer); {
		case level == "needs_you" || level == "error":
			rollupAttn++
		case taskState == "active":
			rollupLive++
		}
	}
	return rollup, rollupLive, rollupAttn
}

// reportedRollupState is the state word a project reports for one task tree.
// An approval-promoted active turn reads "awaiting", and a turn that merely
// finished collapses to "idle" instead of raising the project's dot (#2629).
// An awaited answer is not a finished turn: it keeps the awaiting word.
func reportedRollupState(state string, askPending, approvalPending, awaitingAnswer bool) string {
	reported := hubapi.AttentionState(state, approvalPending)
	if reported == "awaiting" && !askPending && !approvalPending && !awaitingAnswer {
		return "idle"
	}
	return reported
}

// buildProject builds one project's row: its sessions split into activity
// tiers, capped, rolled up and placed active or archived.
func (b *treeBuilder) buildProject(acc *projectAccum, workingRoots map[string]bool) TreeProject {

	// Sort newest-created first.
	sortSessionMetas(acc.topLevel, ProjectSessionOrderLess)

	sessions := make([]TreeNode, 0, len(acc.topLevel))
	for _, m := range acc.topLevel {
		kind := nodeKind(m)
		sessions = append(sessions, b.buildNode(m, kind, acc, map[string]bool{}))
	}

	rollup, rollupLive, rollupAttn := rollupSessions(sessions, workingRoots, b.lv.liveMap)

	// lastActivity: the project's most recent last-touched moment (max
	// last-activity across its top-level sessions). s.UpdatedAt is already
	// the normalized last-activity value (OrderUpdatedAt(m.UpdatedAt,
	// m.CreatedAt), applied when each node was built above), so this just
	// takes the max of it. It feeds the project's age; its position comes
	// from its name.
	var lastActivity time.Time
	for _, s := range sessions {
		if s.UpdatedAt.After(lastActivity) {
			lastActivity = s.UpdatedAt
		}
	}

	// The project's wire key is its canonical ID, or the shared
	// "no-project" key for sessions that resolve to no project. It is
	// resolved here, before the tier split, because a row's own archived
	// flag consults its project decision.
	projectKey := acc.project.ID
	if projectKey == "" {
		projectKey = "no-project"
		acc.workingDir = ""
	}

	// Split the project's rows into activity tiers. A session's
	// tier is its effective-archived classification: a user decision overrides
	// the auto rule, otherwise inactivity > 2 weeks auto-archives.
	var current, recent, archived []TreeNode
	for _, row := range sessions {
		switch classifySession(decisionFor(b.decisions, SessionDecisionID(b.decisions, row.ID, row.Ref)), row.UpdatedAt, b.now) {
		case "current":
			current = append(current, row)
		case "recent":
			recent = append(recent, row)
		default:
			archived = append(archived, row)
		}
	}
	// Every row of a project shares the group's canonical key; the archived
	// fact is set on each row and every nested fork original (#4199).
	groupKeyFor := func(TreeNode) string { return projectKey }
	b.markArchivedTree(current, groupKeyFor)
	b.markArchivedTree(recent, groupKeyFor)
	b.markArchivedTree(archived, groupKeyFor)

	// Project placement: a project is archived when every source that owns
	// it archived it, or when it has no non-archived (Current/Recent)
	// sessions. The vote is taken per owning source to match the Live-tier
	// filter below: a source-qualified decision clears only that source's
	// own rows, so one host archiving a shared canonical ID/path must not
	// move the merged row — and the other host's still-live rows under it —
	// into the archived catalog.
	projectSources := sortedDecisionSources(acc.sources)
	isArchived := projectArchivedByEverySource(b.decisions, projectKey, projectSources) ||
		(len(current) == 0 && len(recent) == 0)

	// Cap each tier so a project with hundreds of runs can't bloat the
	// sidebar payload; the kept rows are the newest-created N (already
	// ordered).
	allCurrent, allRecent, allArchived := current, recent, archived
	current, moreCurrent := capTier(allCurrent, maxSidebarSessionsPerTier)
	recent, moreRecent := capTier(allRecent, maxSidebarSessionsPerTier)
	archived, moreArchived := capTier(allArchived, maxSidebarSessionsPerTier)

	return TreeProject{
		Name:         acc.name,
		Key:          projectKey,
		WorkingDir:   acc.workingDir,
		Repository:   acc.repository,
		Worktrees:    len(acc.worktrees),
		Current:      current,
		Recent:       recent,
		Archived:     archived,
		IsArchived:   isArchived,
		LastActivity: lastActivity,
		RollupState:  rollup,
		RollupLive:   rollupLive,
		RollupAttn:   rollupAttn,
		Sources:      projectSources,
		// Auto-open only live projects (a working or awaiting session).
		Expanded:     rollupLive > 0 || rollupAttn > 0,
		MoreCurrent:  moreCurrent,
		MoreRecent:   moreRecent,
		MoreArchived: moreArchived,
		allCurrent:   allCurrent,
		allRecent:    allRecent,
		allArchived:  allArchived,
		Age:          AgeString(lastActivity),
	}
}

// liveTier builds the Live slice: every live, top-level session, with its fork
// originals nested the same way the Projects tier builds them (buildNode),
// sorted by attention rank desc, then the Hub session ordering contract.
// Archived sessions are filtered out after the sort, below.
//
// Only top-level sessions get their own row. A subagent has none. A
// fork original that carries a ForkLabel (nested under its active
// continuation, per nestedSessionIDs) nests under the continuation's row
// when that is live, and keeps its own row otherwise. An unlabeled fork
// is two independent sessions: the original always keeps its own row,
// even while the continuation runs.
// This is the same membership rule the NeedsYou tier (tierEligible) and the
// project accumulator (topLevel) apply; all three read the one
// nestedSessionIDs/forkChildren result, so they can never disagree about
// which sessions are top-level.
func (b *treeBuilder) liveTier() []TreeNode {
	liveNodes := make([]TreeNode, 0, len(b.live))
	for _, le := range b.live {
		if le.SessionID == "" || b.isSubagent(le.SessionID) {
			continue
		}
		metaValue, hasMeta := b.lv.metaMap[le.SessionID]
		// nested's fork branch marks exactly the labeled originals and
		// requires their forkChildren entry, so an unlabeled fork original
		// keeps its own row here; only a labeled one can yield to a live
		// continuation.
		if b.roots.IsNested(le.SessionID) {
			if _, continuationLive := b.lv.liveMap[b.roots.forkChildren[le.SessionID]]; continuationLive {
				continue
			}
		}
		// A live-only session the past index has not caught up with has no
		// meta; build a flat leaf node the way the original loop did. buildNode
		// needs a meta to resolve kind/title/project, and a session with none
		// has no lineage to recurse into.
		if !hasMeta {
			liveNodes = append(liveNodes, b.lv.sessionNode(le, nil))
			continue
		}
		kind := nodeKind(*metaValue)
		node := b.buildNode(*metaValue, kind, &projectAccum{name: b.lv.projectName(*metaValue)}, map[string]bool{})
		// buildNode attaches every child the metadata knows about, including
		// non-live subagents and forks. The Live tier is only live sessions.
		node = pruneLiveSubtree(node, b.lv.liveMap)
		liveNodes = append(liveNodes, node)
	}
	sortLiveNodes(liveNodes, b.lv.metaMap, b.lv.liveMap)

	// Drop archived sessions from the Live tier: an explicit session
	// decision, age-based auto-archive, or a manually archived project all
	// clear the row. Archive is a clearing verb (spec v5, round-4 A4/B7), so
	// an archived-but-still-running session must not linger in the live
	// rail; it stays reachable under its project's Archived tier. This is
	// the one exclusion rule favorite candidates already applied, so
	// favoriteLive below is exactly the filtered Live slice.
	unarchivedLive := make([]TreeNode, 0, len(liveNodes))
	for _, node := range liveNodes {
		entry := b.lv.liveMap[node.ID]
		// A live session with no meta has no last activity to age: now.
		lastActivity := b.now
		if _, hasMeta := b.lv.metaMap[node.ID]; hasMeta {
			lastActivity = node.UpdatedAt
		}
		if LiveSessionArchived(b.decisions, entry, lastActivity, b.now) {
			continue
		}
		unarchivedLive = append(unarchivedLive, node)
	}
	liveNodes = unarchivedLive
	// Each remaining Live row is unarchived itself (the filter above dropped the
	// rest), but a nested fork original under it may not be, and a location
	// summary serves the nested row (#4199). The top-level row is left alone:
	// the Live filter, not this marker, decides its own archive status.
	for index := range liveNodes {
		b.markArchivedTree(liveNodes[index].Children, b.nodeProjectKey)
	}

	return liveNodes
}

// needsYouTier builds the NeedsYou triage tier.
// a pending sandbox-exemption escalation (M7), flat across all projects,
// errors first and then oldest-blocked first so the queue works top-down.
// Both "promoted" and "top-level" share their definition with
// attention.go's AttentionSummary — promotedAttentionLevel and
// tierEligible respectively — one function each, not a second,
// independently-maintained copy, so the tier and the badge can never
// drift apart again. Subagents and fork-superseded parents (nested under
// their live continuation) are excluded via tierEligible, along with
// plain working/idle sessions — this tier is strictly "what needs me
// right now." An archived session is suppressed even while live: archive
// is a clearing verb (spec v5, round-4 A4/B7), so an
// archived-but-still-awaiting session must not linger in the inbox. When
// nothing qualifies the tier is empty and the sidebar hides it entirely.
func (b *treeBuilder) needsYouTier() []TreeNode {
	needsYou := make([]TreeNode, 0, len(b.live))
	for _, le := range b.live {
		if le.SessionID == "" {
			continue
		}
		st := b.lv.stateFor(le.SessionID)
		// Membership mirrors attention.go's AttentionSummary exactly: one shared
		// call, not a second, independently-maintained copy of this rule. The
		// node keeps reporting st below — promotion changes membership, not the
		// node's own state.
		if lvl := promotedAttentionLevel(st, le.PendingAsk, le.PendingEscalation, le.AwaitingAnswer); lvl != "needs_you" && lvl != "error" {
			continue
		}
		meta := b.lv.metaMap[le.SessionID]
		// Same tierEligible call attention.go's AttentionSummary uses for its
		// own inclusion check: only top-level (not a subagent, not a
		// fork-superseded parent nested under its active continuation) and not
		// manually archived sessions — by their own decision or their project's
		// — surface in triage; a nested session's live continuation is the
		// actionable unit.
		if !tierEligible(le, b.roots, b.lv.runningSubagentIDs, b.decisions) {
			continue
		}
		needsYou = append(needsYou, b.lv.sessionNode(le, meta))
	}
	// An age-archived live session still reaches Needs you (tierEligible clears
	// only an explicit decision), so its row carries the archived fact too, and
	// the Board suppresses its unread dot (#4199).
	b.markArchivedTree(needsYou, b.nodeProjectKey)
	// Three bands, oldest-first inside each band (Track A §2 ask-tiering):
	// errored (broken beats blocked) > blocked on a person (a question, an
	// approval, #4093) > the rest of the tier (warnings and restarts).
	// hubapi.NeedsYouBand owns the bands.
	sortNeedsYou(needsYou)
	return needsYou
}

// Split active projects from archived ones; order each by name. Last activity
// deliberately does not participate, so a project keeps its position while its
// sessions run. The comparator is total over distinct projects.
func splitProjectsByArchive(treeProjects []TreeProject) (activeProjects, archivedProjects []TreeProject) {
	activeProjects = make([]TreeProject, 0, len(treeProjects))
	archivedProjects = make([]TreeProject, 0)
	for _, p := range treeProjects {
		if p.IsArchived {
			archivedProjects = append(archivedProjects, p)
		} else {
			activeProjects = append(activeProjects, p)
		}
	}
	slices.SortStableFunc(activeProjects, ProjectNameCompare)
	slices.SortStableFunc(archivedProjects, ProjectNameCompare)
	return activeProjects, archivedProjects
}

// ProjectNameLess reports whether project a sorts before project b in the
// sidebar's project list. Name is case-folded with a raw-text tiebreak; the
// key keeps two same-named projects deterministic.
func ProjectNameLess(a, b TreeProject) bool {
	if cmp := compareOrderText(a.Name, b.Name); cmp != 0 {
		return cmp < 0
	}
	return compareOrderText(a.Key, b.Key) < 0
}

// ProjectNameCompare is the three-way form of ProjectNameLess for
// slices.SortFunc.
func ProjectNameCompare(a, b TreeProject) int { return compareFromLess(a, b, ProjectNameLess) }

// liveNodeAttentionRank ranks one Live row for the sidebar's order. A waiting
// rest is in flight, so it shares the working attention rank and pages
// alongside the rows whose own turn runs instead of falling into the idle tail.
func liveNodeAttentionRank(node TreeNode) int {
	level := attentionLevel(node.State, node.AskPending, node.ApprovalPending, node.AwaitingAnswer)
	if waitingRest(node.State, level, node.WakePending) {
		return hubapi.AttentionRank("active", false, false, false)
	}
	return hubapi.AttentionRank(node.State, node.AskPending, node.ApprovalPending, node.AwaitingAnswer)
}

// sortLiveNodes orders the Live tier by attention rank, highest first, then by
// the Hub session ordering contract.
func sortLiveNodes(liveNodes []TreeNode, metaMap map[string]*schema.SessionMeta, liveMap map[string]LiveEntry) {
	sort.SliceStable(liveNodes, func(i, j int) bool {
		a, b := &liveNodes[i], &liveNodes[j]
		ri, rj := liveNodeAttentionRank(*a), liveNodeAttentionRank(*b)
		if ri != rj {
			return ri > rj
		}
		return treeNodeLess(*a, *b, metaMap, liveMap)
	})
}

// sortNeedsYou orders the Needs-you tier by band, then oldest first.
func sortNeedsYou(needsYou []TreeNode) {
	slices.SortStableFunc(needsYou, func(a, b TreeNode) int {
		bi, bj := hubapi.NeedsYouBand(a.State, a.AskPending, a.ApprovalPending, a.AwaitingAnswer),
			hubapi.NeedsYouBand(b.State, b.AskPending, b.ApprovalPending, b.AwaitingAnswer)
		if c := cmp.Compare(bj, bi); c != 0 {
			return c
		}
		return a.UpdatedAt.Compare(b.UpdatedAt)
	})
}

// BuildProjectTreeAt is BuildProjectTree with an injected clock. It filters the
// effective metadata to the requested canonical project ID, runs the normal
// tree build on that subset, and returns the resulting TreeProject (searching
// both the active and archived lists). Explicit parent lineage determines a
// subagent's project, even when the subagent runs from another effective
// directory. A project with only a live session is also eligible before its
// metadata reaches the index. ok is false when no project with that ID exists.
func BuildProjectTreeAt(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool, now time.Time, projectID string) (TreeProject, bool) {
	resolvedProjects := ResolveProjectMap(metas, live)
	effectiveMetas, sessionIsIndexed := treeMetasWithLive(metas, live, now, resolvedProjects)
	metaByID := make(map[string]schema.SessionMeta, len(effectiveMetas))
	for _, m := range effectiveMetas {
		if m.ID != "" {
			metaByID[m.ID] = m
		}
	}
	belongsToProject := func(m schema.SessionMeta) bool {
		seen := map[string]bool{m.ID: true}
		for m.IsSubagent && m.ParentSessionID != "" {
			parent, ok := metaByID[m.ParentSessionID]
			if !ok || seen[parent.ID] {
				break
			}
			seen[parent.ID] = true
			m = parent
		}
		return projectKeyForPath(EffectiveWorkingDir(m), resolvedProjects) == projectID
	}
	subset := make([]schema.SessionMeta, 0, len(effectiveMetas))
	for _, m := range effectiveMetas {
		if belongsToProject(m) {
			subset = append(subset, m)
		}
	}
	if len(subset) == 0 {
		return TreeProject{}, false
	}
	tree := buildTreeAt(subset, live, decisions, now, SessionProjects{Local: resolvedProjects, ByPath: resolvedProjects}, sessionIsIndexed)
	for _, p := range tree.Projects {
		if p.Key == projectID {
			return p, true
		}
	}
	// A non-empty subset always produces at least one project with this ID.
	// If none is active, the first archived project has the same precedence the
	// original search loop provided.
	return tree.ArchivedProjects[0], true
}

// SessionDecisionID is the ID the archive decision on a session's row is stored
// under. A decision names the row it was made on, and a row keeps its
// conversation's ref across a thread/clear while the session behind it changes.
// A decision on the session itself, made while a hub listed the replacement as
// its own row, stands until the conversation has one.
func SessionDecisionID(decisions map[ArchiveKey]bool, sessionID, rowRef string) string {
	ref, err := appwire.ParseRef(rowRef)
	if err != nil || ref.SourceID != appwire.LocalSourceID {
		return sessionID
	}
	if _, decided := decisions[ArchiveKey{Kind: "session", ID: ref.ThreadID}]; !decided {
		return sessionID
	}
	return ref.ThreadID
}

// decisionFor returns the explicit archive decision for a session ID as a
// *bool (nil when there is no decision), the shape classifySession wants. An
// empty ID never has a decision.
func decisionFor(decisions map[ArchiveKey]bool, id string) *bool {
	if id == "" {
		return nil
	}
	if v, ok := decisions[ArchiveKey{Kind: "session", ID: id}]; ok {
		return &v
	}
	return nil
}

// projectArchivedDecision resolves a project's manual archive decision across
// the sources that own its sessions. Decisions are keyed by (source, project
// ID), so a bare-ID lookup never matches a remote host's decision; consulting
// each owning source makes a remote archive effective while keeping it distinct
// from the same project ID on another host. An empty source list is treated as
// the controller source so callers that do not track sources keep the legacy
// behavior. Returns true when any owning source's decision archives the project.
func projectArchivedDecision(decisions map[ArchiveKey]bool, projectID string, sources []string) bool {
	if projectID == "" {
		return false
	}
	if len(sources) == 0 {
		sources = []string{""}
	}
	for _, source := range sources {
		if v, ok := decisions[ProjectDecisionKey(source, projectID)]; ok && v {
			return true
		}
	}
	return false
}

// projectArchivedByEverySource reports whether every source that owns the
// project archived it. Project row placement uses this shape, not the
// any-source shape above, so placement agrees with the per-entry Live filter:
// a source-qualified decision only clears that source's own rows, so a merged
// project (the same canonical ID and path on two hosts) must not move to
// ArchivedProjects — carrying a source that never archived it, live rows
// included — on one source's decision. A single-source project is unaffected:
// its one owner is the only vote, so manual archive still moves the row. An
// empty source list is treated as the controller source, the same legacy shape
// projectArchivedDecision keeps.
func projectArchivedByEverySource(decisions map[ArchiveKey]bool, projectID string, sources []string) bool {
	if projectID == "" {
		return false
	}
	if len(sources) == 0 {
		sources = []string{""}
	}
	for _, source := range sources {
		if v, ok := decisions[ProjectDecisionKey(source, projectID)]; !ok || !v {
			return false
		}
	}
	return true
}

// sessionSourceFromID extracts the owning source from a canonical session
// identity. A remote identity is a source-qualified ref ("host:thread"); the
// controller's own sessions and the "local" ref host both normalize to the
// empty controller source.
func sessionSourceFromID(id string) string {
	ref, err := appwire.ParseRef(strings.TrimSpace(id))
	if err != nil {
		return ""
	}
	return NormalizeDecisionSource(ref.SourceID)
}

// SessionSourceFromID is sessionSourceFromID for callers outside this
// package: the source that owns a canonical session identity's decisions.
func SessionSourceFromID(id string) string { return sessionSourceFromID(id) }

// liveEntrySource returns a live entry's owning source, preferring the
// rendezvous ref source when present and falling back to the session identity.
func liveEntrySource(entry LiveEntry) string {
	if source := NormalizeDecisionSource(entry.SourceID); source != "" {
		return source
	}
	return sessionSourceFromID(entry.SessionID)
}

// LiveEntrySource is liveEntrySource for callers outside this package: the
// source that owns a live entry's decisions.
func LiveEntrySource(entry LiveEntry) string { return liveEntrySource(entry) }

// sortedDecisionSources returns a deterministic, source-only slice for a
// project's accumulated source set. A nil map yields nil so controller-local
// projects keep the zero value.
func sortedDecisionSources(sources map[string]bool) []string {
	if len(sources) == 0 {
		return nil
	}
	out := make([]string, 0, len(sources))
	for source := range sources {
		out = append(out, source)
	}
	slices.Sort(out)
	return out
}

func treeNodeLess(a, b TreeNode, metaMap map[string]*schema.SessionMeta, liveMap map[string]LiveEntry) bool {
	ma, aHasMeta := metaMap[a.ID]
	mb, bHasMeta := metaMap[b.ID]
	if aHasMeta && bHasMeta {
		return sessionMetaLess(*ma, *mb)
	}
	if !aHasMeta && !bHasMeta {
		la, aLive := liveMap[a.ID]
		lb, bLive := liveMap[b.ID]
		if aLive && bLive {
			return liveEntryLess(la, lb)
		}
	}
	return TreeNodeLess(a, b)
}
