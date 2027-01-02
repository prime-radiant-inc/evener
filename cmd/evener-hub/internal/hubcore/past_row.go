package hubcore

import (
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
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
	// WorkspaceRef is the conversation a thread/clear replacement answers for,
	// empty when the session answers for its own ref.
	WorkspaceRef string

	// Lineage and row facts.
	ParentSessionID      string
	JobTreeRootSessionID string
	Origin               string
	Model                string
	ProfileID            string
	ACPHarness           string
	Manager              bool
	ProjectManager       bool
	MCPToolsEnabled      bool
	LastMessage          string
	LastTurnEndedAt      time.Time
	TurnCount            int
	AcceptedInputTurns   int
	ObservedBy           []string

	// Project.
	WorkingDir          string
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
func rowFromMeta(meta schema.SessionMeta) *PastRow {
	return &PastRow{
		ID:                   meta.ID,
		CreatedAt:            meta.CreatedAt,
		UpdatedAt:            meta.UpdatedAt,
		NameUpdatedAt:        meta.NameUpdatedAt,
		Revision:             meta.Revision,
		Name:                 meta.Name,
		PromptPrefix:         truncateTitle(strings.TrimSpace(meta.OriginalPrompt)),
		ForkLabel:            meta.ForkLabel,
		IsSubagent:           meta.IsSubagent,
		WorkspaceRef:         meta.WorkspaceRef,
		ParentSessionID:      meta.ParentSessionID,
		JobTreeRootSessionID: meta.JobTreeRootSessionID,
		Origin:               meta.Origin,
		Model:                meta.Model,
		ProfileID:            meta.ProfileID,
		ACPHarness:           meta.ACPHarness,
		Manager:              meta.Manager,
		ProjectManager:       meta.ProjectManager,
		MCPToolsEnabled:      meta.MCPToolsEnabled,
		LastMessage:          meta.LastMessage,
		LastTurnEndedAt:      meta.LastTurnEndedAt,
		TurnCount:            meta.TurnCount,
		AcceptedInputTurns:   meta.AcceptedInputTurns,
		ObservedBy:           meta.ObservedBy,
		WorkingDir:           meta.EnvInfo.WorkingDir,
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
		WorkspaceRef:         r.WorkspaceRef,
		ParentSessionID:      r.ParentSessionID,
		JobTreeRootSessionID: r.JobTreeRootSessionID,
		Origin:               r.Origin,
		Model:                r.Model,
		ProfileID:            r.ProfileID,
		ACPHarness:           r.ACPHarness,
		Manager:              r.Manager,
		ProjectManager:       r.ProjectManager,
		MCPToolsEnabled:      r.MCPToolsEnabled,
		LastMessage:          r.LastMessage,
		LastTurnEndedAt:      r.LastTurnEndedAt,
		TurnCount:            r.TurnCount,
		AcceptedInputTurns:   r.AcceptedInputTurns,
		ObservedBy:           r.ObservedBy,
		EnvInfo:              schema.EnvironmentInfo{WorkingDir: r.WorkingDir, GitBranch: r.GitBranch, GitOriginURL: r.GitOriginURL},
		WorktreePath:         r.WorktreePath,
		WorktreeManaged:      r.WorktreeManaged,
		WorktreeRestoreRoot:  r.WorktreeRestoreRoot,
		ScratchTempDir:       r.ScratchTempDir,
		ScratchTreeRootID:    r.ScratchTreeRootID,
		ScratchDirSessionID:  r.ScratchDirSessionID,
	}
}

// Ref is the conversation the row's session answers for: its own, or the one it
// took over when a thread/clear installed it.
func (r PastRow) Ref() appwire.Ref {
	if ref, ok := takenOverRef(r.ID, r.WorkspaceRef); ok {
		return ref
	}
	return appwire.LocalRef(r.ID)
}

// Row returns the entry's resident row. It is the seam a reader that only
// needs row fields crosses: the index keeps the row, so the call copies a value
// instead of projecting a retained meta.
func (e PastEntry) Row() PastRow {
	if e.row == nil {
		return PastRow{}
	}
	return *e.row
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
		rows[n] = entries[n].Row()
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
// an error for the caller to surface, never as an empty meta. A derived entry
// answers with the metadata it was built from, because the file cannot.
func (e PastEntry) MetaFor() (schema.SessionMeta, error) {
	if e.derived != nil {
		return *e.derived, nil
	}
	return loadSessionMetaForIndex(e.StateDir, e.Row().ID)
}
