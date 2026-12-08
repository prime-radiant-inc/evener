package hubcore

import (
	"time"

	"primeradiant.com/evener/agent/schema"
)

// PastRow is one indexed past session as a resident row: the fields every
// non-detail reader serves without decoding the session's meta.json. StateDir
// locates the session so a detail read can load the full meta on demand.
//
// The row is the index's public projection; a reader that needs a field listed
// in the loaded-on-demand set asks PastIndex.MetaFor instead, which keeps the
// split between what the hub retains and what it reads per request explicit.
type PastRow struct {
	// Identity and ordering.
	ID             string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	NameUpdatedAt  time.Time
	Revision       uint64
	Name           string
	OriginalPrompt string
	ForkLabel      string
	IsSubagent     bool

	// Lineage and row facts.
	ParentSessionID      string
	JobTreeRootSessionID string
	Origin               string
	Model                string
	ProfileID            string
	ACPHarness           string
	Manager              bool
	LastMessage          string
	LastTurnEndedAt      time.Time
	TurnCount            int
	AcceptedInputTurns   int
	ObservedBy           []string

	// Project.
	WorkingDir          string
	GitBranch           string
	WorktreePath        string
	WorktreeManaged     bool
	WorktreeRestoreRoot string
	ScratchTempDir      string

	// StateDir is the project's state-dir root (parent of `sessions/`).
	StateDir string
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
		OriginalPrompt:       meta.OriginalPrompt,
		ForkLabel:            meta.ForkLabel,
		IsSubagent:           meta.IsSubagent,
		ParentSessionID:      meta.ParentSessionID,
		JobTreeRootSessionID: meta.JobTreeRootSessionID,
		Origin:               meta.Origin,
		Model:                meta.Model,
		ProfileID:            meta.ProfileID,
		ACPHarness:           meta.ACPHarness,
		Manager:              meta.Manager,
		LastMessage:          meta.LastMessage,
		LastTurnEndedAt:      meta.LastTurnEndedAt,
		TurnCount:            meta.TurnCount,
		AcceptedInputTurns:   meta.AcceptedInputTurns,
		ObservedBy:           meta.ObservedBy,
		WorkingDir:           meta.EnvInfo.WorkingDir,
		GitBranch:            meta.EnvInfo.GitBranch,
		WorktreePath:         meta.WorktreePath,
		WorktreeManaged:      meta.WorktreeManaged,
		WorktreeRestoreRoot:  meta.WorktreeRestoreRoot,
		ScratchTempDir:       meta.ScratchTempDir,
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
		OriginalPrompt:       r.OriginalPrompt,
		ForkLabel:            r.ForkLabel,
		IsSubagent:           r.IsSubagent,
		ParentSessionID:      r.ParentSessionID,
		JobTreeRootSessionID: r.JobTreeRootSessionID,
		Origin:               r.Origin,
		Model:                r.Model,
		ProfileID:            r.ProfileID,
		ACPHarness:           r.ACPHarness,
		Manager:              r.Manager,
		LastMessage:          r.LastMessage,
		LastTurnEndedAt:      r.LastTurnEndedAt,
		TurnCount:            r.TurnCount,
		AcceptedInputTurns:   r.AcceptedInputTurns,
		ObservedBy:           r.ObservedBy,
		EnvInfo:              schema.EnvironmentInfo{WorkingDir: r.WorkingDir, GitBranch: r.GitBranch},
		WorktreePath:         r.WorktreePath,
		WorktreeManaged:      r.WorktreeManaged,
		WorktreeRestoreRoot:  r.WorktreeRestoreRoot,
		ScratchTempDir:       r.ScratchTempDir,
	}
}

// Row returns the entry's resident row. It is the seam a reader that only needs
// row fields crosses: the same call costs nothing once the index stores rows.
func (e PastEntry) Row() PastRow {
	row := rowFromMeta(e.Meta)
	row.StateDir = e.StateDir
	return row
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

// MetaFor returns the full metadata the index holds for entry. A caller that
// reaches a field outside the resident row set goes through it, so the fields a
// detail read needs are declared in one place instead of read off PastEntry.
func (i *PastIndex) MetaFor(entry PastEntry) (schema.SessionMeta, error) {
	return entry.MetaFor()
}

// MetaFor returns the full metadata of the session this entry names. Detail
// readers that hold only an entry (a transcript read, a resume payload) call it
// without the index; the index method above is the same seam at the index level.
func (e PastEntry) MetaFor() (schema.SessionMeta, error) {
	return e.Meta, nil
}
