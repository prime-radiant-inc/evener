package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/identifier"
)

var marshalSessionMeta = json.Marshal

// sessionMetaFS is the filesystem session-meta persistence uses when a caller
// does not supply one. afero.OsFs delegates straight to os, so the exported
// non-FS entry points behave exactly as direct os calls; tests and fuzzers pass
// their own afero.Fs to the WithFS variants instead of swapping this out, which
// keeps them safe to run in parallel.
var sessionMetaFS = afero.NewOsFs()

// ErrInvalidSessionID reports a session ID that session-meta persistence
// refuses, because it is not safe to use as a filename component.
var ErrInvalidSessionID = errors.New("invalid session id")

// sessionIDMaxLen bounds an ID so that the longest name derived from it,
// <id>.meta.json.tmp, stays well inside the 255-byte filename limit.
const sessionIDMaxLen = 128

// windowsReservedSessionIDs are the DOS device names Windows resolves no matter
// what extension follows them: opening "NUL.meta.json" reaches the NUL device,
// not a file. evener builds for Windows (agent/internal/installid/
// lock_windows.go), and a state directory written on one platform can be read
// on another, so these are refused everywhere rather than under a GOOS guard.
// Dots are already banned, so the whole ID is the basename to compare.
var windowsReservedSessionIDs = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// ValidateSessionID accepts a session ID only when it is safe to use directly as
// a filename component: 1 to 128 bytes, each an ASCII letter, an ASCII digit,
// '-' or '_'. Everything else is refused, which is what makes the ID safe to
// join into a path and safe to key the write lock on:
//
//   - No '/', '\' or ':', so an ID cannot name a file in another directory.
//   - No '.', so no ID is "." or ".." or carries a traversal segment, and none
//     can impersonate the ".meta.json" or ".tmp" suffixes the layout uses.
//   - No spaces, control bytes or NUL, so an ID cannot be an unprintable
//     near-duplicate of another.
//   - No Windows reserved device name, which no extension makes safe.
//   - ASCII only, so case folding is exactly ASCII case folding. Two distinct
//     IDs can then only alias onto one file through case, which
//     sessionMetaWriteLock's strings.ToLower already accounts for — whereas
//     Unicode folding and NFC/NFD normalization vary by filesystem and are
//     beyond what any in-process canonicalization can predict.
//
// The rule is deliberately wider than identifier.ValidateSessionID's minted
// base62 shape: this is a safety boundary, not an authenticity check, and test
// fixtures across the repo legitimately persist terse IDs like "WORKER".
//
// A write is checked transitively anyway, since saveSessionMetaLocked loads the
// previous meta first and that load validates. Checking at each entry point
// buys the stronger property: a refused ID takes no write lock and creates no
// directory, so it leaves the filesystem untouched.
func ValidateSessionID(id string) error {
	if id == "" {
		return fmt.Errorf("session id is empty: %w", ErrInvalidSessionID)
	}
	if len(id) > sessionIDMaxLen {
		return fmt.Errorf("session id is %d bytes, limit is %d: %w", len(id), sessionIDMaxLen, ErrInvalidSessionID)
	}
	for i := 0; i < len(id); i++ {
		switch c := id[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return fmt.Errorf("session id %q has a disallowed byte %#x at offset %d: %w", id, c, i, ErrInvalidSessionID)
		}
	}
	if windowsReservedSessionIDs[strings.ToUpper(id)] {
		return fmt.Errorf("session id %q is a reserved device name: %w", id, ErrInvalidSessionID)
	}
	return nil
}

// sessionMetaWriteStripes is the number of locks session-meta writes are spread
// across. A fixed array rather than a per-session-ID map so a long-running
// daemon's lock table cannot grow with the number of sessions it has ever
// written; two session IDs that happen to share a stripe merely serialize.
const sessionMetaWriteStripes = 256

var sessionMetaWriteMus [sessionMetaWriteStripes]sync.Mutex

// sessionMetaWriteLock returns the lock guarding meta writes for one session.
//
// A session-meta write is a read-modify-write of that session's persisted
// ObservedBy set (load, union, store) followed by a non-atomic temp-file write
// and rename — and every path involved, target and temp alike, is derived from
// the session ID. So the exclusion the lock owes is per session: two writers for
// one ID would otherwise lose an observer to a stale read, or have one's rename
// fail on a temp file the other already renamed away. Writers for different IDs
// touch disjoint files and share only the sessions directory, whose MkdirAll is
// safe to race.
//
// The shard key is the session ID, deliberately not the resolved target path:
// two callers can spell the same state directory differently and must still
// land on the same lock. It is lowercased first, because a lock may only ever be
// coarser than the file it guards, and ValidateSessionID admits "ABC" and "abc"
// as distinct IDs that name one file on a case-insensitive filesystem. It needs
// no path canonicalization: every caller validates first, so no ID reaching here
// can carry a separator or a "." segment for filepath.Clean to collapse.
func sessionMetaWriteLock(sessionID string) *sync.Mutex {
	key := strings.ToLower(sessionID)
	// FNV-1a, inlined rather than via hash/fnv's interface-returning
	// constructor, which would escape to the heap on every write.
	const (
		fnvOffset32 = 2166136261
		fnvPrime32  = 16777619
	)
	hash := uint32(fnvOffset32)
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= fnvPrime32
	}
	return &sessionMetaWriteMus[hash%sessionMetaWriteStripes]
}

// SessionMeta holds session metadata without the full conversation history.
// The history is always recovered from the transcript JSONL file.
type SessionMeta struct {
	ID         string `json:"id"`                    // session identifier
	ProfileID  string `json:"profile_id"`            // ID of the provider profile in use
	ACPHarness string `json:"acp_harness,omitempty"` // foreign owner, independent of its receipt journal
	// MCPToolsEnabled is a nonsecret marker recording that this ACP session
	// started with its MCP surface tools opted in. It is set once at session
	// start and persists so a resume keeps the session's surfaces.
	MCPToolsEnabled bool `json:"mcp_tools_enabled,omitempty"`
	// MCPChildrenEnabled is a nonsecret marker recording the harness ids whose
	// MCP child surfaces this ACP session supplied. It is set once at session
	// start and persists so a resume keeps the same curated child set.
	MCPChildrenEnabled []string `json:"mcp_children_enabled,omitempty"`
	Model              string   `json:"model"` // model name the session is driving
	// CheapModel is the configured cheap/fast model for side calls, as a
	// WithCheapModel ref ("provider/model" when cross-provider, else bare model).
	// Empty when none is configured. Persisted so the cheap routing survives
	// resume — launch args alone do not carry it across restart.
	CheapModel  string `json:"cheap_model,omitempty"`
	VisionModel string `json:"vision_model,omitempty"`
	// Manager records that this session was started as a Manager. It is a
	// launch property the daemon owns, persisted here so a resume keeps it: the
	// hub never re-asserts it, and nothing disables it.
	Manager bool            `json:"manager,omitempty"`
	Config  ConfigSnapshot  `json:"config"`   // the session's configuration
	EnvInfo EnvironmentInfo `json:"env_info"` // captured environment description
	// ProjectDir is the session's original project/home directory, distinct
	// from EnvInfo.WorkingDir (the runtime tools working directory). It is
	// persisted at session start and preserved across a resume with --dir so
	// the hub groups and labels the session by its project while tools run in
	// the chosen directory. Empty on metas written before it existed; HomeDir
	// falls back to the worktree restore root, then EnvInfo.WorkingDir.
	ProjectDir string `json:"project_dir,omitempty"`
	// ProjectGitOriginURL is the git origin URL of the session's original
	// project home, recorded alongside ProjectDir so repository identity stays
	// consistent when a resumed session runs in another checkout. Empty on
	// metas written before it existed; HomeGitOriginURL falls back to
	// EnvInfo.GitOriginURL when the recorded home and runtime agree.
	ProjectGitOriginURL string    `json:"project_git_origin_url,omitempty"`
	CreatedAt           time.Time `json:"created_at"` // when the session was first created
	UpdatedAt           time.Time `json:"updated_at"` // last time the meta was written
	// Revision is a monotonic per-session counter bumped on every save, so two
	// revisions that share a timestamp (a fork tag or an ObservedBy append
	// re-saves without advancing UpdatedAt) can still be ordered. Zero on metas
	// written before it existed.
	Revision                 uint64 `json:"revision,omitempty"`
	TurnCount                int    `json:"turn_count"` // number of model responses processed
	AcceptedInputTurns       int    `json:"accepted_input_turns,omitempty"`
	TurnBudgetWarningEmitted bool   `json:"turn_budget_warning_emitted,omitempty"`
	// LastInputTokens is the prompt-token count from the most recent LLM call,
	// used to display context-window pressure on resume.
	LastInputTokens int `json:"last_input_tokens,omitempty"`
	// LastInputMeasuredLen is the history length LastInputTokens was measured at,
	// LastInputAnchor fingerprints the turn at that index, and LastInputTarget names
	// the producer. A restore seeds the count only when all three still describe
	// this session, a nil length marking a meta written before it existed.
	LastInputMeasuredLen *int   `json:"last_input_measured_len,omitempty"`
	LastInputAnchor      string `json:"last_input_anchor,omitempty"`
	LastInputTarget      string `json:"last_input_target,omitempty"`
	// ContextWindow is the window the session budgets against, and
	// ContextWindowSource where it came from ("live", "overlay", "config",
	// "snapshot", or "assumed"). They are rewritten on every save, so a resumed
	// session records what its restore resolved.
	ContextWindow       int    `json:"context_window,omitempty"`
	ContextWindowSource string `json:"context_window_source,omitempty"`
	// Name is the generated human-readable session title, if one has been
	// produced (see SessionDisplayName).
	Name string `json:"name,omitempty"`
	// NameSource records how Name was derived: "prompt" (from the first user
	// input) or "compaction" (from a context-compaction summary).
	NameSource string `json:"name_source,omitempty"`
	// NameUpdatedAt is when Name was last (re)generated.
	NameUpdatedAt time.Time `json:"name_updated_at,omitzero"`
	// OriginalPrompt is the first user input, kept as the fallback display name
	// for sessions written before naming existed.
	OriginalPrompt string `json:"original_prompt,omitempty"`
	// ParentSessionID, DivergenceTurn, and ForkLabel are non-empty on sessions
	// that branched from another via the fork operation. ParentSessionID names
	// the original session (the one whose transcript prefix this session shares);
	// DivergenceTurn is the turn index immediately after the shared prefix
	// (the first turn unique to this branch). ForkLabel, if set, is the
	// user-supplied display name for the original branch.
	ParentSessionID string `json:"parent_session_id,omitempty"`
	DivergenceTurn  int    `json:"divergence_turn,omitempty"`
	ForkLabel       string `json:"fork_label,omitempty"`
	// IsSubagent is true on sessions spawned as a subagent (i.e. the session
	// has a parent spawn). Written by the spawn path at session initialisation.
	IsSubagent bool `json:"is_subagent,omitempty"`
	// MemorySaveUnavailable records that this session's registry cannot serve
	// the memory save tools, so a skill advertisement omits gardening-memory
	// even when the source catalog offers it. It is recomputed on every meta
	// save. False is the backward-compatible value for every meta written
	// before the field existed; a delegate or disabled session is still
	// identified by IsSubagent and Config.DisableMemory.
	MemorySaveUnavailable bool `json:"memory_save_unavailable,omitempty"`
	DisplayHTMLAvailable  bool `json:"display_html_available,omitempty"`
	// Origin is saved legacy launch metadata, kept readable; it no longer classifies projects.
	Origin string `json:"origin,omitempty"`
	// Goal holds the persisted goal state so the objective survives daemon
	// restart and evener resume. It is nil when no goal is active or has been set.
	Goal *GoalSnapshot `json:"goal,omitempty"`
	// PinnedNote is the agent's self-compaction note_to_self, persisted so it
	// survives daemon restart and evener resume (mirrors Goal).
	PinnedNote string `json:"pinned_note,omitempty"`
	// Skills contains future-only activation metadata, never ordinary bodies.
	Skills *SkillLifecycleSnapshot `json:"skills,omitempty"`
	// HumanNote is a projection of the canonical client-mutation snapshot.
	// It is not imported as human-note authority when restoring a session.
	HumanNote string `json:"human_note,omitempty"`
	// AgentNote is the agent's session whiteboard (a short capsule in lines),
	// persisted like HumanNote. Empty means unset.
	AgentNote string `json:"agent_note,omitempty"`
	// SessionURLs is the agent-curated session URL list, persisted so it
	// survives daemon restart and evener resume. Empty/nil means no links.
	SessionURLs []SessionURL `json:"session_urls,omitempty"`
	// EnvContext is the environment-context tracker state (last emitted
	// snapshot), persisted so resume stays silent when nothing changed.
	EnvContext *envctx.State `json:"env_context,omitempty"`
	// LaunchEnvBaseline is what the launch prompt stated, seeded before any replay.
	LaunchEnvBaseline  envctx.Snapshot `json:"launch_env_baseline,omitzero"`
	LaunchSystemPrompt string          `json:"launch_system_prompt,omitempty"` // when the transcript header has none
	// ObservedBy records append-only observer UI relationships. It grants no
	// access and lets the hub auto-open an observer beside this worker.
	ObservedBy []string `json:"observed_by,omitempty"`
	// WorktreePath is the absolute path of the managed or path-entered
	// worktree the session's env is currently rooted in via manage_worktree,
	// empty when the session is at its main/restore root. Both switch modes —
	// managed and non-managed by-path — swap the env, so both must be
	// persisted here (native worktree tools spec §7 "Persistence and
	// resume": "managed or path-entered; both switch modes swap the env, so
	// both must survive resume").
	WorktreePath string `json:"worktree_path,omitempty"`
	// WorktreeManaged is true when WorktreePath is a evener-managed worktree
	// (entered via create, or switch by name/managed path) — the idempotent
	// occupancy-lock rule applies to it on resume re-entry. False for a
	// non-managed worktree entered by path, which carries no evener lock.
	WorktreeManaged bool `json:"worktree_managed,omitempty"`
	// WorktreeRestoreRoot is the root of the env saved the first time the
	// session entered WorktreePath (native worktree tools spec §7
	// "env-restore model"). On resume, a foreign lock or a worktree that no
	// longer exists lands the session here instead, with a notice.
	WorktreeRestoreRoot string `json:"worktree_restore_root,omitempty"`
	// CumulativeUsage carries the session's running self-only token totals so
	// they survive restart/resume.
	CumulativeUsage CumulativeUsage `json:"cumulative_usage,omitzero"`
	// WorkMillis is the accumulated wall-clock work time (sum of every turn's
	// duration, interrupted and failed included), persisted so the total
	// survives restart/resume.
	WorkMillis int64 `json:"work_millis,omitzero"`
	// LastTurnEndedAt is when the session's last turn ended, stamped at the
	// processing boundary, or by a Close that cuts the turn short (S4). The
	// hub's Finished band measures from it: unlike UpdatedAt it never moves on
	// a rename or a mid-turn meta write. Zero until a turn has ended, and on
	// metas written before the field existed.
	LastTurnEndedAt time.Time `json:"last_turn_ended_at,omitzero"`
	// LastMessage is the opening of the session's last agent message (S1d):
	// one line cut to the wire's bound, recorded whenever the session writes
	// an agent message and persisted with the next meta save, so an ended
	// session's row and a restarted daemon still have it. Empty until the
	// session has written one, and on metas written before the field existed.
	LastMessage string `json:"last_message,omitempty"`
	// JobTreeRootSessionID identifies the root session whose shared job/activity
	// lifecycle revision this session participates in. For standalone/root
	// sessions it is the session's own ID; descendants persist the inherited root
	// ID so durable activity-tree responses can preserve the same root-scoped
	// revision envelope after exit.
	JobTreeRootSessionID string `json:"job_tree_root_session_id,omitempty"`
	// ScratchTempDir is the scratch base the session's scratch tree was
	// allocated in, which a hub serving the session's documents and the archive
	// removal path search before their own defaults; before any scratch exists
	// it is the temp dir of the process running the session. The hub removes
	// an archived session's tree from its own temp dir and from this one, which
	// differs when the daemon was started with another TMPDIR. Empty on metas
	// written before it existed.
	ScratchTempDir string `json:"scratch_temp_dir,omitempty"`
	// ScratchTreeRootID names the root session whose scratch tree this
	// session's scratch lives in, when that is not the session itself: a
	// delegate's root, kept when the delegate is resumed on its own. Once a
	// scratch exists it is derived from the directory the session's
	// environment actually writes into, so a child spawned by a resumed
	// delegate records the original root's tree, not the resumed delegate's
	// delegate-tree root.
	ScratchTreeRootID string `json:"scratch_tree_root_id,omitempty"`
	// ScratchDirSessionID names the session whose directory in the scratch
	// tree this session's scratch actually occupies, when that is not the
	// session itself: a delegate that shares its parent's environment, or one
	// that re-roots its parent's sandbox wrapper, writes into the parent's
	// scratch, while a delegate that provisions its own sandbox owns its own
	// directory. Empty on metas written before it existed and for every
	// session that owns its scratch.
	ScratchDirSessionID string `json:"scratch_dir_session_id,omitempty"`
	// JobTreeRevision is the latest authoritative root-scoped job/activity tree
	// revision observed by this session's shared lifecycle clock. Persisted so
	// exited activity-tree responses can report the same authoritative revision
	// without inventing a synthetic counter from durable job records.
	JobTreeRevision uint64 `json:"job_tree_revision,omitzero"`
}

// HomeDir is the directory the session calls home: its recorded project
// directory; for legacy metas written before ProjectDir existed, the root it
// entered a worktree from; otherwise its persisted working directory.
func (m SessionMeta) HomeDir() string {
	if m.ProjectDir != "" {
		return m.ProjectDir
	}
	if m.WorktreePath != "" && m.WorktreeRestoreRoot != "" {
		return m.WorktreeRestoreRoot
	}
	return m.EnvInfo.WorkingDir
}

// ResumeWorkingDir returns the runtime directory a resume should launch in.
// An active worktree resumes at its restore root so worktree re-entry can
// apply its lock and validation rules; otherwise the saved runtime working
// directory is kept while it exists, falling back to the project home.
func (m SessionMeta) ResumeWorkingDir() string {
	if m.WorktreePath != "" {
		if root := strings.TrimSpace(m.WorktreeRestoreRoot); root != "" {
			return root
		}
		return m.HomeDir()
	}
	if runtimeDir := strings.TrimSpace(m.EnvInfo.WorkingDir); runtimeDir != "" && filepath.IsAbs(runtimeDir) {
		if identifier.ExistingDirectory(runtimeDir) == nil {
			return runtimeDir
		}
	}
	return m.HomeDir()
}

// HomeGitOriginURL is the git origin URL of the session's project home. A
// recorded value wins so a resume with --dir keeps the original project's
// repository identity. Legacy metas without ProjectDir fall back to
// EnvInfo.GitOriginURL, and a home recorded equal to the runtime directory or
// worktree restore root can share the runtime snapshot's origin. A divergent
// runtime directory whose home origin was never recorded returns "" rather
// than claiming the runtime checkout's repository.
func (m SessionMeta) HomeGitOriginURL() string {
	if origin := strings.TrimSpace(m.ProjectGitOriginURL); origin != "" {
		return origin
	}
	if m.ProjectDir == "" || m.runtimeDirMatchesHome() {
		return m.EnvInfo.GitOriginURL
	}
	return ""
}

// runtimeDirMatchesHome reports whether the saved runtime checkout is the
// session's home checkout itself or the worktree rooted at that home.
func (m SessionMeta) runtimeDirMatchesHome() bool {
	homeDir := strings.TrimSpace(m.HomeDir())
	runtimeDir := strings.TrimSpace(m.EnvInfo.WorkingDir)
	return homeDir == runtimeDir ||
		(m.WorktreePath != "" &&
			homeDir == strings.TrimSpace(m.WorktreeRestoreRoot) &&
			runtimeDir == strings.TrimSpace(m.WorktreePath))
}

// HomeGitBranch returns the runtime checkout branch to pair with
// HomeGitOriginURL. The branch is published only when the saved paths show
// the runtime directory is the home checkout (or its worktree), or matching
// normalized origins show both directories are the same repository. A
// different checkout (for example a separate local repository with no origin)
// cannot attribute its branch to the home repository, so it is omitted.
func (m SessionMeta) HomeGitBranch() string {
	branch := m.EnvInfo.GitBranch
	if strings.TrimSpace(branch) == "" {
		return ""
	}
	if m.runtimeDirMatchesHome() {
		return branch
	}
	homeOrigin := identifier.NormalizeRepository(m.HomeGitOriginURL())
	runtimeOrigin := identifier.NormalizeRepository(m.EnvInfo.GitOriginURL)
	if homeOrigin != "" && homeOrigin == runtimeOrigin {
		return branch
	}
	return ""
}

// RestoredScratchTreeRoot is the root session whose scratch tree this
// session's scratch lives in: the tree its meta names for a delegate — kept
// when the delegate is resumed on its own (`serve --resume <delegate>`) — or
// the session itself. A caller that must reconstruct a session's scratch
// directory from its meta (the daemon reopening its scratch, the hub serving
// one) reads this, so both name the same tree.
func (m SessionMeta) RestoredScratchTreeRoot() string {
	for _, root := range []string{m.ScratchTreeRootID, m.JobTreeRootSessionID} {
		if root = strings.TrimSpace(root); m.IsSubagent && ValidateSessionID(root) == nil {
			return root
		}
	}
	return m.ID
}

// RestoredScratchDirSession is the session whose directory in the scratch tree
// this session's scratch occupies: the owner its meta records for a delegate
// that shares its parent's environment, or the session itself. A caller that
// must reconstruct a session's scratch directory from its meta (the hub
// serving one) reads this beside RestoredScratchTreeRoot, so both name the
// same directory the session's daemon writes into. The field has no lineage
// gate: a session records an owner exactly when its environment names one,
// and an unparsable owner is ignored, like an unparsable tree root.
func (m SessionMeta) RestoredScratchDirSession() string {
	if owner := strings.TrimSpace(m.ScratchDirSessionID); ValidateSessionID(owner) == nil {
		return owner
	}
	return m.ID
}

// CumulativeUsage is a deliberately lossy snapshot of an llm.Usage kept in
// SessionMeta so per-session token totals survive daemon restart and resume.
// Conversion from llm.Usage drops Raw and the reasoning/cache-write pointers;
// nil pointers map to 0.
type CumulativeUsage struct {
	InputTokens     int64 `json:"input_tokens,omitzero"`
	OutputTokens    int64 `json:"output_tokens,omitzero"`
	CacheReadTokens int64 `json:"cache_read_tokens,omitzero"`
	TotalTokens     int64 `json:"total_tokens,omitzero"`
}

// GoalStallIntervention is the wire form of a goal.StallIntervention persisted
// inside GoalSnapshot so a pending stall intervention survives restart.
type GoalStallIntervention struct {
	Evidence      string `json:"evidence,omitempty"`
	NextStep      string `json:"next_step,omitempty"`
	ImpedimentKey string `json:"impediment_key,omitempty"`
	IterationAt   int    `json:"iteration_at,omitempty"`
	Count         int    `json:"count,omitempty"`
}

// GoalSnapshot is the wire form of a goal.Goal persisted inside SessionMeta.
// It captures full fidelity (including progress evaluation cadence state, any
// pending stall intervention, and timestamps) so a restored session can
// continue exactly where it left off. MadeProgressOnce is retained as a retired
// wire field so older meta.json files deserialize cleanly. The "reported" flag
// is intentionally omitted — it is runtime-only and always starts false on load.
type GoalSnapshot struct {
	Objective         string                 `json:"objective"`
	Status            string                 `json:"status"`
	Iterations        int                    `json:"iterations,omitempty"`
	NoProgressStreak  int                    `json:"no_progress_streak,omitempty"`
	TurnsSinceEval    int                    `json:"turns_since_eval,omitempty"`
	EvalDue           bool                   `json:"eval_due,omitempty"`
	EvalLoopDetected  bool                   `json:"eval_loop_detected,omitempty"`
	MadeProgressOnce  bool                   `json:"made_progress_once,omitempty"`
	StallIntervention *GoalStallIntervention `json:"stall_intervention,omitempty"`
	StopReason        string                 `json:"stop_reason,omitempty"`
	CreatedAt         time.Time              `json:"created_at,omitzero"`
	UpdatedAt         time.Time              `json:"updated_at,omitzero"`
}

// SessionURL is one entry in a session's shared-notes URL list.
type SessionURL struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Label   string `json:"label,omitempty"`
	AddedBy string `json:"added_by,omitempty"`
	AddedAt int64  `json:"added_at,omitempty"`
}

// SessionDisplayName returns the best available human-readable title for a
// session: the generated name if set, otherwise the original prompt, falling
// back to the session ID.
func SessionDisplayName(meta SessionMeta) string {
	if name := strings.TrimSpace(meta.Name); name != "" {
		return name
	}
	if prompt := strings.TrimSpace(meta.OriginalPrompt); prompt != "" {
		return prompt
	}
	return strings.TrimSpace(meta.ID)
}

// SessionDir returns a session's own state directory,
// <stateDir>/sessions/<sessionID>. The session ID is validated before it is
// joined to any path, so a malformed id never reaches the filesystem.
func SessionDir(stateDir, sessionID string) (string, error) {
	if strings.TrimSpace(stateDir) == "" {
		return "", errors.New("session directory requires a durable state directory")
	}
	if err := ValidateSessionID(sessionID); err != nil {
		return "", err
	}
	return SessionWorkDir(stateDir, sessionID), nil
}

// SessionArtifactsDir returns the directory a session's retained artifacts
// live in, <stateDir>/sessions/<sessionID>/artifacts. It is the one place the
// layout is spelled: the delegate runtime creates it, the hub serves it as a
// document root, the thread snapshot advertises it, and agent URL validation
// checks links against it. The state directory is resolved through symlinks
// before the layout is appended so every caller and client agrees on the one
// physical root.
func SessionArtifactsDir(stateDir, sessionID string) (string, error) {
	if strings.TrimSpace(stateDir) != "" {
		stateDir = identifier.ResolveClean(stateDir)
	}
	dir, err := SessionDir(stateDir, sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "artifacts"), nil
}

// SessionMetaTombstoneSuffix names the marker TombstoneSessionMeta leaves beside
// a removed session so a writer that acquires the meta lock afterwards refuses
// to recreate it. It is deliberately not a *.meta.json suffix, so the directory
// scanners ignore it.
const SessionMetaTombstoneSuffix = SessionMetaSuffix + ".deleted"

// ErrSessionDeleted reports a write attempted against a session that has been
// deleted (tombstoned). The write is dropped, not retried: the session no longer
// exists, so the metadata change is intentionally lost. Callers own the policy
// for surfacing it — the hub warns on an autosave and maps it to an internal
// error on a rename — but none may retry the save, because a retry is refused
// again by the same marker.
var ErrSessionDeleted = errors.New("session meta deleted")

// SessionMetaTombstoned reports whether a session under dir carries a durable
// deletion marker. A caller that would otherwise reopen and repair a session's
// archive checks this first, so reconciliation never resurrects a deleted
// session's directory or metadata.
func SessionMetaTombstoned(dir, id string) (bool, error) {
	if err := ValidateSessionID(id); err != nil {
		return false, err
	}
	return afero.Exists(sessionMetaFS, filepath.Join(dir, SessionsSubdir, id+SessionMetaTombstoneSuffix))
}

// TombstoneSessionMeta writes a session's deletion marker while holding the same
// in-process and cross-process locks every writer takes. A writer that acquires
// the lock afterwards observes the tombstone and refuses to recreate the meta, so
// an in-flight out-of-process autosave cannot resurrect a session the hub is
// deleting. It does not remove the meta itself: the caller's artifact sweep owns
// that, so a failed sweep still leaves the metadata for a resume. The tombstone
// must be left in place by the caller once the metadata is durably removed;
// UntombstoneSessionMeta reverses it when the sweep fails first.
//
// When the sessions dir is already gone there is nothing to fence, so the
// tombstone is skipped rather than creating the directory: a marker write must
// never resurrect a deleted project's state dir, which the PastIndex projects/*
// glob would then surface as a live project. A daemon that recreates the dir
// after the deletion is handled by the durable deletion record, not this marker.
func TombstoneSessionMeta(dir, id string) error {
	if err := ValidateSessionID(id); err != nil {
		return err
	}
	lock := sessionMetaWriteLock(id)
	lock.Lock()
	defer lock.Unlock()
	err := withExistingSessionsDirLock(sessionMetaFS, dir, id, func() error {
		tombstone := filepath.Join(dir, SessionsSubdir, id+SessionMetaTombstoneSuffix)
		if err := afero.WriteFile(sessionMetaFS, tombstone, nil, 0o600); err != nil {
			if os.IsNotExist(err) {
				return errSessionsDirAbsent
			}
			return fmt.Errorf("write session tombstone: %w", err)
		}
		return nil
	})
	if errors.Is(err, errSessionsDirAbsent) {
		return nil
	}
	return err
}

// UntombstoneSessionMeta removes a session's deletion marker under the same
// in-process and cross-process locks TombstoneSessionMeta takes. A caller rolls
// the marker back when a deletion fails before the metadata is durably removed:
// while the meta still exists the session is still resumable and must stay
// writable, whereas leaving the marker would make every later save — autosave,
// rename, observer append — fail with ErrSessionDeleted for a session that was
// never actually deleted. Removing an absent marker is a no-op.
func UntombstoneSessionMeta(dir, id string) error {
	if err := ValidateSessionID(id); err != nil {
		return err
	}
	lock := sessionMetaWriteLock(id)
	lock.Lock()
	defer lock.Unlock()
	err := withExistingSessionsDirLock(sessionMetaFS, dir, id, func() error {
		tombstone := filepath.Join(dir, SessionsSubdir, id+SessionMetaTombstoneSuffix)
		if err := sessionMetaFS.Remove(tombstone); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove session tombstone: %w", err)
		}
		return nil
	})
	if errors.Is(err, errSessionsDirAbsent) {
		return nil
	}
	return err
}

// SessionsDirListable reports whether dir's sessions subdirectory can be
// listed — the same gate ListSessionMetas applies before reading any metas
// (a missing directory counts as listable: the list is simply empty). A
// caller deciding whether a session EXISTS under dir via a targeted read
// (rather than the full list) uses this to skip the same projects the list
// path skips, so the two paths cannot disagree about which projects hold
// sessions.
//
// The check opens the directory rather than listing it: opening fails with
// the same permission error a full listing would fail on, at O(1) instead
// of O(entries). A caller only needs the boolean; the one observable
// divergence — a readable regular file named "sessions", which opens fine
// but lists as ENOTDIR — yields "no session here" on both paths anyway.
func SessionsDirListable(fs afero.Fs, dir string) bool {
	f, err := fs.Open(SessionsDir(dir))
	if err == nil {
		_ = f.Close()
		return true
	}
	return os.IsNotExist(err)
}

// SaveSessionMeta writes a SessionMeta to <dir>/sessions/<id>.meta.json using
// atomic rename and compact JSON (no indentation).
func SaveSessionMeta(dir string, meta SessionMeta) error {
	return SaveSessionMetaWithFS(sessionMetaFS, dir, meta)
}

// SaveSessionMetaWithFS writes a SessionMeta through fs using the same atomic
// temp-file and rename sequence as SaveSessionMeta: mkdir plus a temp write and
// rename, all through the injected filesystem. Tests and fuzzers inject an
// in-memory or sandboxed filesystem to exercise persistence without touching
// real disk.
func SaveSessionMetaWithFS(fs afero.Fs, dir string, meta SessionMeta) error {
	if err := ValidateSessionID(meta.ID); err != nil {
		return err
	}
	lock := sessionMetaWriteLock(meta.ID)
	lock.Lock()
	defer lock.Unlock()
	return saveSessionMetaLocked(fs, dir, meta)
}

// WithSessionMetaWriteLock runs fn while holding the same in-process and
// cross-process locks TombstoneSessionMeta and SaveSessionMeta take. It is for
// a caller that must check the deletion marker and create the session's
// directory as one step against a concurrent tombstone. fn must not call a
// session-meta write entry point for the same session.
func WithSessionMetaWriteLock(dir, id string, fn func() error) error {
	if err := ValidateSessionID(id); err != nil {
		return err
	}
	lock := sessionMetaWriteLock(id)
	lock.Lock()
	defer lock.Unlock()
	return withSessionMetaCrossProcessLock(sessionMetaFS, dir, id, fn)
}

// AppendSessionObservedBy records a deduplicated observer UI relationship
// without changing other persisted session metadata.
func AppendSessionObservedBy(dir, workerSessionID, observerSessionID string) error {
	return appendSessionObservedByWithFS(sessionMetaFS, dir, workerSessionID, observerSessionID)
}

func appendSessionObservedByWithFS(fs afero.Fs, dir, workerSessionID, observerSessionID string) error {
	if err := ValidateSessionID(workerSessionID); err != nil {
		return err
	}
	lock := sessionMetaWriteLock(workerSessionID)
	lock.Lock()
	defer lock.Unlock()
	// The load must happen under the cross-process lock too: loading first and
	// saving later would write this process's stale copy of every other field
	// over a concurrent writer's newer one.
	return withSessionMetaCrossProcessLock(fs, dir, workerSessionID, func() error {
		meta, err := loadSessionMetaFS(fs, dir, workerSessionID)
		if err != nil {
			return err
		}
		// Only workerSessionID is validated: it names the file being written, while
		// observerSessionID is persisted as data and never joined into a path here.
		meta.ObservedBy = stableUnion(meta.ObservedBy, []string{observerSessionID})
		return writeSessionMetaLocked(fs, dir, meta)
	})
}

// LoadSessionMeta reads a SessionMeta from <dir>/sessions/<id>.meta.json.
func LoadSessionMeta(dir, id string) (SessionMeta, error) {
	return LoadSessionMetaWithFS(sessionMetaFS, dir, id)
}

// LoadSessionMetaWithFS reads a SessionMeta through fs using the same path and
// decoding behavior as LoadSessionMeta.
func LoadSessionMetaWithFS(fs afero.Fs, dir, id string) (SessionMeta, error) {
	return loadSessionMetaFS(fs, dir, id)
}

// SessionMetaLoadError is one *.meta.json file whose filename names a valid
// session id but whose contents could not be loaded. It carries the identity
// recovered from the filename — the only identity a corrupt file offers — so a
// forensic sweep can report the session by name instead of dropping it.
type SessionMetaLoadError struct {
	ID    string
	Error error
}

// ListSessionMetasWithErrors returns every valid session meta, sorted by
// UpdatedAt descending, together with the load failures for metadata files
// whose filename names a valid session id but whose path is not a regular file
// or whose bytes could not be loaded.
//
// ListSessionMetas tolerates corrupt metadata by dropping it, which is the
// right call for a UI listing that must survive one bad record. A forensic
// sweep that promises to report unreadable sessions cannot use that tolerant
// view: it needs the per-file failure so the session is named rather than
// silently absent. This is that enumeration; callers that want the tolerant
// listing keep using ListSessionMetas.
func ListSessionMetasWithErrors(ctx context.Context, dir string) ([]SessionMeta, []SessionMetaLoadError, error) {
	return listSessionMetasFSWithErrors(ctx, sessionMetaFS, dir)
}

// ListSessionMetas returns all valid session metas sorted by UpdatedAt descending.
// Scans for .meta.json files. Corrupt files are silently skipped.
func ListSessionMetas(dir string) ([]SessionMeta, error) {
	metas, _, err := listSessionMetasFSWithErrors(context.Background(), sessionMetaFS, dir)
	return metas, err
}

// SessionMetaFile is one meta-suffixed, non-directory entry in a sessions
// directory: the id its filename names, the directory listing's FileInfo
// (Lstat-based on the OS filesystem, so a symlink is never followed), and
// whether the entry is eligible to decode.
type SessionMetaFile struct {
	ID       string
	Info     os.FileInfo
	Eligible bool
}

// ListSessionMetaFiles lists dir's session meta entries with the directory
// listing's FileInfo, without reading or decoding any meta. Eligible is the
// same filter ListSessionMetas applies, so decoding exactly the eligible
// entries yields the sessions that listing returns; the refused entries stay
// listed so a caller can name the paths the listing dropped. A directory
// named like a meta is not a discovery entry: the file listing leaves it out.
func ListSessionMetaFiles(dir string) ([]SessionMetaFile, error) {
	return listSessionMetaFilesFS(sessionMetaFS, dir)
}

func listSessionMetaFilesFS(fs afero.Fs, dir string) ([]SessionMetaFile, error) {
	entries, err := afero.ReadDir(fs, SessionsDir(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read sessions dir: %w", err)
	}
	files := make([]SessionMetaFile, 0, len(entries))
	for _, e := range entries {
		id, isMeta, eligible, _ := classifySessionMetaEntry(e)
		if !isMeta || e.IsDir() {
			continue
		}
		files = append(files, SessionMetaFile{ID: id, Info: e, Eligible: eligible})
	}
	return files, nil
}

// classifySessionMetaEntry is the one definition of a session meta entry both
// listings share: the meta suffix, a valid session id, and a regular file
// (a symlinked meta would be read through its link). nonRegular reports a
// valid-id entry refused only for its file type, including a directory, the
// refusal the forensic listing names instead of dropping the session silently.
func classifySessionMetaEntry(info os.FileInfo) (id string, isMeta, eligible, nonRegular bool) {
	name := info.Name()
	if !strings.HasSuffix(name, SessionMetaSuffix) {
		return "", false, false, false
	}
	id = strings.TrimSuffix(name, SessionMetaSuffix)
	if identifier.ValidateSessionID(id) != nil {
		return id, true, false, false
	}
	if !info.Mode().IsRegular() {
		return id, true, false, true
	}
	return id, true, true, false
}

// saveSessionMetaLocked performs the write with the session's write lock already
// held. Callers must not re-enter any of the session-meta write entry points
// from within it: re-entering for the same session self-deadlocks, and now that
// the lock is striped, re-entering for a different session self-deadlocks only
// on a stripe collision — a hang that would be rare enough to be untraceable.
func saveSessionMetaLocked(fs afero.Fs, dir string, meta SessionMeta) error {
	return withSessionMetaCrossProcessLock(fs, dir, meta.ID, func() error {
		return writeSessionMetaLocked(fs, dir, meta)
	})
}

// withSessionMetaCrossProcessLock runs fn with the session's cross-process meta
// lock held (and the sessions dir ensured). The caller must already hold the
// in-process striped lock. The lock covers fn's whole load/merge/increment/write
// so a caller that reads the current meta before mutating it cannot race a
// writer in another process.
func withSessionMetaCrossProcessLock(fs afero.Fs, dir, id string, fn func() error) error {
	sessDir := SessionsDir(dir)
	if err := fs.MkdirAll(sessDir, 0o755); err != nil {
		return fmt.Errorf("create sessions dir: %w", err)
	}
	return withExistingSessionsDirLock(fs, dir, id, fn)
}

// errSessionsDirAbsent reports that a marker-only lock path found the sessions
// dir already gone. Callers treat it as "nothing to fence" rather than a
// failure: there is no metadata to protect.
var errSessionsDirAbsent = errors.New("sessions dir absent")

// withExistingSessionsDirLock takes the same in-process and cross-process locks
// as withSessionMetaCrossProcessLock but never creates the sessions dir. The
// tombstone paths use it so deleting an already-removed session cannot recreate
// the deleted project's state directory — which the PastIndex projects/* glob
// would then surface as a live project. It reports errSessionsDirAbsent when
// that dir is missing.
func withExistingSessionsDirLock(fs afero.Fs, dir, id string, fn func() error) error {
	// The Revision increment is a read-modify-write, and the daemon rewrites the
	// same session's meta out of process, so the in-process striped lock alone
	// cannot serialize it. Hold a file lock across the load/increment/rename.
	release, _, err := lockSessionMetaCrossProcess(fs, dir, id)
	if err != nil {
		if os.IsNotExist(err) {
			return errSessionsDirAbsent
		}
		return fmt.Errorf("lock session meta: %w", err)
	}
	defer release()
	return fn()
}

// writeSessionMetaLocked loads the current meta, unions ObservedBy, bumps
// Revision, and writes atomically. It assumes the caller holds both locks, so
// the read-modify-write cannot interleave with another writer.
func writeSessionMetaLocked(fs afero.Fs, dir string, meta SessionMeta) error {
	// A deleted session's tombstone is written under this same lock; refuse to
	// recreate the metadata so an in-flight out-of-process autosave cannot
	// resurrect a session the hub just deleted.
	if exists, err := afero.Exists(fs, filepath.Join(dir, SessionsSubdir, meta.ID+SessionMetaTombstoneSuffix)); err != nil {
		return err
	} else if exists {
		return ErrSessionDeleted
	}
	previous, err := loadSessionMetaFS(fs, dir, meta.ID)
	if err == nil {
		meta.ObservedBy = stableUnion(previous.ObservedBy, meta.ObservedBy)
		if previous.Revision == math.MaxUint64 {
			return fmt.Errorf("session meta revision overflow for %s", meta.ID)
		}
		meta.Revision = previous.Revision + 1
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else {
		meta.Revision = 1
	}

	data, err := marshalSessionMeta(meta)
	if err != nil {
		return fmt.Errorf("marshal session meta: %w", err)
	}

	target := SessionMetaPath(dir, meta.ID)
	tmp := target + ".tmp"

	if err := afero.WriteFile(fs, tmp, data, 0o644); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := fs.Rename(tmp, target); err != nil {
		_ = fs.Remove(tmp)
		return fmt.Errorf("rename temp to target: %w", err)
	}
	return nil
}

func stableUnion(existing, added []string) []string {
	seen := make(map[string]bool, len(existing)+len(added))
	out := make([]string, 0, len(existing)+len(added))
	for _, values := range [][]string{existing, added} {
		for _, value := range values {
			if value == "" || seen[value] {
				continue
			}
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

// lstatIfPossible does Lstat when the fs implements afero.Lstater (OsFs returns
// symlink-aware info), and falls back to Stat otherwise. MemMapFs implements
// Lstater but LstatIfPossible does Stat internally (usedLstat=false) since it has
// no symlinks; either way the returned FileInfo is correct for IsRegular checks.
func lstatIfPossible(fs afero.Fs, path string) (os.FileInfo, error) {
	if lstater, ok := fs.(afero.Lstater); ok {
		info, _, err := lstater.LstatIfPossible(path)
		return info, err
	}
	return fs.Stat(path)
}

// loadSessionMetaFS is the filesystem seam beneath LoadSessionMeta.
func loadSessionMetaFS(fs afero.Fs, dir, id string) (SessionMeta, error) {
	if err := ValidateSessionID(id); err != nil {
		return SessionMeta{}, err
	}
	path := SessionMetaPath(dir, id)
	// Finding 3: validate intermediate path components (e.g. sessions/) for
	// symlinks. A symlinked sessions/ directory pointing outside the state
	// root would surface metadata from an untrusted location. The leaf
	// itself is NOT checked here — it is opened with O_NOFOLLOW by
	// readMetaFile below (finding 6), which atomically refuses a symlink at
	// the final component and closes the Lstat-then-open TOCTOU window the
	// previous leaf-only guard left.
	if err := metaComponentWalk(fs, path, dir); err != nil {
		return SessionMeta{}, fmt.Errorf("read session meta %s: %w", id, err)
	}
	// Finding 6: open through a single no-follow descriptor and read from it,
	// rather than Lstat-then-ReadFile. O_NOFOLLOW refuses a symlink at the
	// leaf atomically (ELOOP); the descriptor is then read directly, so
	// nothing can be swapped between the check and the bytes. Do NOT fstat
	// for regular or use O_NONBLOCK: a FIFO at this path is a deliberate
	// synchronization barrier in retirement tests and must be allowed to
	// block the open. O_NOFOLLOW is harmless for FIFOs and regular files —
	// it only refuses when the final component is a symlink.
	data, err := readMetaFile(fs, path)
	if err != nil {
		return SessionMeta{}, fmt.Errorf("read session meta %s: %w", id, err)
	}
	var meta SessionMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return SessionMeta{}, fmt.Errorf("unmarshal session meta %s: %w", id, err)
	}
	if meta.ID != id {
		return SessionMeta{}, fmt.Errorf("session meta ID %q does not match requested session ID %q", meta.ID, id)
	}
	return meta, nil
}

// metaComponentWalk Lstats each existing intermediate component of path between
// root (exclusive) and the leaf (exclusive), returning an error if any is a
// symlink. The leaf itself is NOT checked here — it is opened with O_NOFOLLOW
// by readMetaFile, which atomically refuses a symlink at the final component.
// Mirrors symlinkErrorDeep from package agent (transcript_lookup.go), scoped
// to intermediates only and using the injected afero.Fs so it works on both
// the real filesystem (Lstat detects symlinks) and in-memory test filesystems
// (Stat, which never reports symlinks).
func metaComponentWalk(fs afero.Fs, path, root string) error {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	for dir != root && dir != "" && dir != string(filepath.Separator) && dir != "." {
		info, _ := lstatIfPossible(fs, dir)
		if info != nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path %q traverses a symlink (%q): symlinks are not allowed on the meta read path", path, dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return nil
}

// readMetaFile reads the meta file through a no-follow descriptor when the
// underlying filesystem is the real OS filesystem, closing the leaf TOCTOU
// window (finding 6). The no-follow open must fire for every afero wrapper
// that ultimately delegates to the OS, not just bare *afero.OsFs: ReadOnlyFs
// and BasePathFs over OsFs pass reads through to os.Open (which follows leaf
// symlinks), so matching only *afero.OsFs lets a symlinked .meta.json leaf
// bypass the O_NOFOLLOW guard via any wrapper.
//
// The unwrap is conditional on the wrapped source being OS-backed. Both
// ReadOnlyFs and BasePathFs keep their backing in an unexported "source" Fs
// field with no public accessor, so the source is inspected via reflection
// (type-only: no pointer arithmetic, no unsafe). The pre-fix code unwrapped
// these wrappers unconditionally and called readFileNoFollowOS — the real OS
// filesystem — even when the source was an in-memory filesystem. For
// ReadOnlyFs(MemMapFs) or BasePathFs(MemMapFs) the identity/RealPath path is
// not a real OS path, so the read silently hit the OS filesystem instead of
// the in-memory FS, returning unrelated metadata or a spurious ENOENT.
//
// Routing:
//   - *afero.OsFs and afero.OsFs (value receiver): the real OS filesystem —
//     open the path directly with O_NOFOLLOW.
//   - *afero.ReadOnlyFs and *afero.BasePathFs: inspect the wrapped source.
//     OS-backed (an OsFs holds the source field) — the wrapper delegates to
//     the OS, so the no-follow open must fire to close the leaf-symlink
//     window (finding 1 of round 13): ReadOnlyFs passes paths through
//     unchanged, so readFileNoFollowOS(path) is correct; BasePathFs remaps
//     paths via RealPath, so resolve to the real OS path first. Non-OS-backed
//     (e.g. MemMapFs) or unknown source — fall back to afero.ReadFile, the
//     documented portable read, which reads the in-memory filesystem.
//   - any other afero.Fs (bare MemMapFs, unknown wrappers): afero.ReadFile.
//
// RealPath on BasePathFs can fail on paths outside the base (os.ErrNotExist);
// in that case the OS-backed branch falls back to afero.ReadFile so the caller
// sees the same error the wrapper would produce.
func readMetaFile(fs afero.Fs, path string) ([]byte, error) {
	switch t := fs.(type) {
	case *afero.OsFs, afero.OsFs:
		return readFileNoFollowOS(path)
	case *afero.ReadOnlyFs:
		// ReadOnlyFs passes paths through unchanged. Only route to the
		// no-follow OS open when the wrapped source is the real OS
		// filesystem; otherwise read through the wrapper itself so an
		// in-memory backing (MemMapFs) is read, not the OS filesystem.
		if wrapperSourceIsOS(t) {
			return readFileNoFollowOS(path)
		}
		return afero.ReadFile(fs, path)
	case *afero.BasePathFs:
		// BasePathFs remaps paths via RealPath. Only resolve to a real OS
		// path and no-follow open when the wrapped source is the real OS
		// filesystem; otherwise read through the wrapper itself.
		if wrapperSourceIsOS(t) {
			realPath, err := t.RealPath(path)
			if err != nil {
				// Path outside the base dir or other RealPath failure:
				// fall back to the wrapper's own read so the caller sees
				// the same error it would have gotten.
				return afero.ReadFile(fs, path)
			}
			return readFileNoFollowOS(realPath)
		}
		return afero.ReadFile(fs, path)
	default:
		return afero.ReadFile(fs, path)
	}
}

// wrapperSourceIsOS reports whether the afero wrapper's unexported "source" Fs
// field holds an OsFs (pointer or value receiver). It is used by readMetaFile
// to decide whether a wrapper delegates to the real OS filesystem — in which
// case the no-follow open must fire to close the leaf-symlink window (round 13
// finding 1) — or to an in-memory filesystem, in which case the read must go
// through afero.ReadFile so the in-memory content comes back.
//
// Both ReadOnlyFs and BasePathFs keep their backing in an unexported "source"
// field with no public accessor, so reflection is the only way to inspect it.
// The inspection is type-only (Kind and Type comparisons); it never calls
// Interface() on the unexported field, which would panic, and uses no unsafe.
// An unknown source (nil, or a non-struct wrapper without a "source" field)
// reports false, so the read falls back to the portable afero.ReadFile.
func wrapperSourceIsOS(w afero.Fs) bool {
	v := reflect.ValueOf(w)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return false
	}
	src := v.FieldByName("source")
	if !src.IsValid() || src.Kind() != reflect.Interface {
		return false
	}
	concrete := src.Elem()
	if !concrete.IsValid() {
		return false
	}
	ct := concrete.Type()
	return ct == reflect.TypeFor[*afero.OsFs]() || ct == reflect.TypeFor[afero.OsFs]()
}

// listSessionMetasFSWithErrors is the filesystem seam beneath ListSessionMetas
// and ListSessionMetasWithErrors.
func listSessionMetasFSWithErrors(ctx context.Context, fs afero.Fs, dir string) ([]SessionMeta, []SessionMetaLoadError, error) {
	sessDir := SessionsDir(dir)
	entries, err := afero.ReadDir(fs, sessDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("read sessions dir: %w", err)
	}

	var metas []SessionMeta
	var failures []SessionMetaLoadError
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		id, isMeta, eligible, nonRegular := classifySessionMetaEntry(e)
		if !isMeta {
			continue
		}
		// Reject non-regular files: a symlinked .meta.json pointing outside the
		// state root would otherwise be loaded via afero.ReadFile which follows
		// the link. afero.ReadDir on OsFs returns Lstat-based FileInfo, so
		// symlinks carry ModeSymlink and IsRegular returns false. Never open the
		// leaf here; record the refusal so the forensic sweep names the session
		// instead of silently dropping it.
		if nonRegular {
			failures = append(failures, SessionMetaLoadError{ID: id, Error: fmt.Errorf("session meta path %s is not a regular file", filepath.Join(sessDir, e.Name()))})
			continue
		}
		// A filename that is not a valid session identity is not a session this
		// sweep can name or address, so both listings skip it.
		if !eligible {
			continue
		}
		meta, err := loadSessionMetaFS(fs, dir, id)
		if err != nil {
			failures = append(failures, SessionMetaLoadError{ID: id, Error: err})
			continue
		}
		// loadSessionMetaFS has already validated the id and required
		// meta.ID == id, so a loaded meta is an eligible, matching identity.
		metas = append(metas, meta)
	}

	slices.SortFunc(metas, func(a, b SessionMeta) int { return b.UpdatedAt.Compare(a.UpdatedAt) })

	return metas, failures, nil
}
