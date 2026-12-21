package hubcore

import (
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
)

// PastRow is one indexed past session as a resident row: the fields every
// non-detail reader serves without decoding the session's meta.json. The
// entry's StateDir locates the session so a detail read can load the full meta
// on demand.
//
// The row is the index's public projection; a reader that needs a field listed
// in the loaded-on-demand set asks PastEntry.MetaFor instead, which keeps the
// split between what the hub retains and what it reads per request explicit.
type PastRow struct {
	// Identity and ordering.
	ID            string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	NameUpdatedAt time.Time
	Revision      uint64
	Name          string
	// PromptPrefix is the title projection of the session's prompt: the text
	// nodeTitle would show, capped at maxTitleRunes. The full prompt is not
	// resident; MetaFor reads it on demand and the FTS mirror keeps it
	// searchable.
	PromptPrefix string
	ForkLabel    string
	IsSubagent   bool

	// Lineage and row facts.
	ParentSessionID      string
	JobTreeRootSessionID string
	Origin               string
	Model                string
	ProfileID            string
	ACPHarness           string
	Manager              bool
	MCPToolsEnabled      bool
	LastMessage          string
	LastTurnEndedAt      time.Time
	TurnCount            int
	AcceptedInputTurns   int
	ObservedBy           []string

	// Project.
	WorkingDir          string
	ProjectDir          string
	ProjectGitOriginURL string
	GitBranch           string
	GitOriginURL        string
	WorktreePath        string
	WorktreeManaged     bool
	WorktreeRestoreRoot string
	ScratchTempDir      string
	// ScratchTreeRootID and ScratchDirSessionID name the scratch tree and the
	// session whose directory this one occupies. The doc route resolves a
	// stopped session's scratch from these facts, so they stay resident beside
	// the scratch base; a metadata file that cannot be read must not cost a
	// retained scratch directory its document links.
	ScratchTreeRootID   string
	ScratchDirSessionID string
}

// rowFromMeta projects a session's metadata onto its resident row.
func rowFromMeta(meta schema.SessionMeta) PastRow {
	return PastRow{
		ID:                   meta.ID,
		CreatedAt:            meta.CreatedAt,
		UpdatedAt:            meta.UpdatedAt,
		NameUpdatedAt:        meta.NameUpdatedAt,
		Revision:             meta.Revision,
		Name:                 meta.Name,
		PromptPrefix:         truncateTitle(strings.TrimSpace(meta.OriginalPrompt)),
		ForkLabel:            meta.ForkLabel,
		IsSubagent:           meta.IsSubagent,
		ParentSessionID:      meta.ParentSessionID,
		JobTreeRootSessionID: meta.JobTreeRootSessionID,
		Origin:               meta.Origin,
		Model:                meta.Model,
		ProfileID:            meta.ProfileID,
		ACPHarness:           meta.ACPHarness,
		Manager:              meta.Manager,
		MCPToolsEnabled:      meta.MCPToolsEnabled,
		LastMessage:          meta.LastMessage,
		LastTurnEndedAt:      meta.LastTurnEndedAt,
		TurnCount:            meta.TurnCount,
		AcceptedInputTurns:   meta.AcceptedInputTurns,
		ObservedBy:           meta.ObservedBy,
		WorkingDir:           meta.EnvInfo.WorkingDir,
		ProjectDir:           meta.ProjectDir,
		ProjectGitOriginURL:  meta.ProjectGitOriginURL,
		GitBranch:            meta.EnvInfo.GitBranch,
		GitOriginURL:         meta.EnvInfo.GitOriginURL,
		WorktreePath:         meta.WorktreePath,
		WorktreeManaged:      meta.WorktreeManaged,
		WorktreeRestoreRoot:  meta.WorktreeRestoreRoot,
		ScratchTempDir:       meta.ScratchTempDir,
		ScratchTreeRootID:    meta.ScratchTreeRootID,
		ScratchDirSessionID:  meta.ScratchDirSessionID,
	}
}

// Meta renders the row as a SessionMeta carrying only the resident fields. It
// lets a meta-shaped caller (BuildTree, EffectiveWorkingDir, rootFingerprint,
// ProfileForSession) keep its signature over the row; the fields it leaves zero
// are exactly the ones a detail read must load.
func (r PastRow) Meta() schema.SessionMeta {
	return schema.SessionMeta{
		ID:                   r.ID,
		CreatedAt:            r.CreatedAt,
		UpdatedAt:            r.UpdatedAt,
		NameUpdatedAt:        r.NameUpdatedAt,
		Revision:             r.Revision,
		Name:                 r.Name,
		OriginalPrompt:       r.PromptPrefix,
		ForkLabel:            r.ForkLabel,
		IsSubagent:           r.IsSubagent,
		ParentSessionID:      r.ParentSessionID,
		JobTreeRootSessionID: r.JobTreeRootSessionID,
		Origin:               r.Origin,
		Model:                r.Model,
		ProfileID:            r.ProfileID,
		ACPHarness:           r.ACPHarness,
		Manager:              r.Manager,
		MCPToolsEnabled:      r.MCPToolsEnabled,
		LastMessage:          r.LastMessage,
		LastTurnEndedAt:      r.LastTurnEndedAt,
		TurnCount:            r.TurnCount,
		AcceptedInputTurns:   r.AcceptedInputTurns,
		ObservedBy:           r.ObservedBy,
		EnvInfo:              schema.EnvironmentInfo{WorkingDir: r.WorkingDir, GitBranch: r.GitBranch, GitOriginURL: r.GitOriginURL},
		ProjectDir:           r.ProjectDir,
		ProjectGitOriginURL:  r.ProjectGitOriginURL,
		WorktreePath:         r.WorktreePath,
		WorktreeManaged:      r.WorktreeManaged,
		WorktreeRestoreRoot:  r.WorktreeRestoreRoot,
		ScratchTempDir:       r.ScratchTempDir,
		ScratchTreeRootID:    r.ScratchTreeRootID,
		ScratchDirSessionID:  r.ScratchDirSessionID,
	}
}

// effectiveWorkingDir is the project home this row searches and labels under,
// matching the navigation tree's grouping path.
func (r PastRow) effectiveWorkingDir() string {
	if r.ProjectDir != "" {
		return r.ProjectDir
	}
	if r.WorktreePath != "" && r.WorktreeRestoreRoot != "" {
		return r.WorktreeRestoreRoot
	}
	return r.WorkingDir
}

// ProjectHomeDir returns the trimmed project home this row groups and labels
// under, falling back to its runtime working directory when no home is known.
func (r PastRow) ProjectHomeDir() string {
	return strings.TrimSpace(envvars.FirstNonEmpty(r.effectiveWorkingDir(), r.WorkingDir))
}

// Row returns the entry's resident row. It is the seam a reader that only
// needs row fields crosses: the index keeps the row, so the call copies a value
// instead of projecting a retained meta.
func (e PastEntry) Row() PastRow {
	return e.row
}

// Rows returns the resident row of every indexed session, in the Hub session
// ordering. The slice is a snapshot: mutating it does not affect the index.
func (i *PastIndex) Rows() []PastRow {
	return pastRows(i.All())
}

// pastRows projects entries onto their rows, preserving order.
func pastRows(entries []PastEntry) []PastRow {
	rows := make([]PastRow, len(entries))
	for n := range entries {
		rows[n] = entries[n].row
	}
	return rows
}

// Len returns the number of indexed sessions.
func (i *PastIndex) Len() int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return len(i.all)
}

// loadSessionMetaForIndex reads one session's full metadata for MetaFor. It is
// a variable only so a test can hold a detail load open; production uses
// schema.LoadSessionMeta.
var loadSessionMetaForIndex = schema.LoadSessionMeta

// SetSessionMetaLoaderForTest replaces the loader MetaFor uses and returns a
// function that restores the production loader. It is a test-only seam for
// pinning that a detail read happens outside the index lock and only for the
// rows a request returns; nil is not accepted.
func SetSessionMetaLoaderForTest(fn func(stateDir, id string) (schema.SessionMeta, error)) (restore func()) {
	previous := loadSessionMetaForIndex
	loadSessionMetaForIndex = fn
	return func() { loadSessionMetaForIndex = previous }
}

// MetaFor returns the full metadata of the session this entry names, read from
// the state directory the index recorded. The read runs on the caller's
// goroutine and never takes the index lock: a detail read may block on disk
// without stalling Rows, Rebuild, or a fold. An unreadable meta is returned as
// an error for the caller to surface, never as an empty meta.
func (e PastEntry) MetaFor() (schema.SessionMeta, error) {
	return loadSessionMetaForIndex(e.StateDir, e.row.ID)
}
