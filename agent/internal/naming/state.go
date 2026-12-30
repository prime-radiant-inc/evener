// Package naming owns session titles, automatic naming attempts and inference.
package naming

import (
	"strings"
	"time"
)

const (
	SourcePrompt        = "prompt"
	SourceCompaction    = "compaction"
	SourceUser          = "user"
	sessionNameMaxRunes = 60
	Timeout             = 15 * time.Second
)

// State holds the session's display name and owns the decisions that gate
// automatic naming: source precedence, pending-attempt bookkeeping, fold
// publication staleness and the quota-exhaustion latch. The caller holds the
// session lock across every read, decision and mutation of live state.
type State struct {
	status         Status
	quotaExhausted bool
}

// Status is a snapshot for metadata, activity and retirement readers.
type Status struct {
	Name          string
	Source        string
	UpdatedAt     time.Time
	Assigned      bool
	PromptPending bool // sticky after a successful prompt attempt
	Pending       int  // registered attempts, including compaction refreshes
}

func (n *State) Status() Status { return n.status }

// Restore retains persisted title provenance and starts with no live attempts.
func Restore(name, source string, updated time.Time) State {
	return State{status: Status{Name: name, Source: source, UpdatedAt: updated, Assigned: strings.TrimSpace(name) != ""}}
}

// AcceptsSource reports whether a generated name from source may replace the
// current title. An untitled session accepts either source; a titled session
// accepts only a compaction refresh of a prompt- or compaction-derived title,
// never a user rename.
func (n *State) AcceptsSource(source string) bool {
	source = NormalizeSource(source)
	if strings.TrimSpace(n.status.Name) == "" {
		return true
	}
	currentSource := strings.TrimSpace(n.status.Source)
	return source == SourceCompaction &&
		(currentSource == SourcePrompt || currentSource == SourceCompaction)
}

// AcceptsGeneratedName reports whether a generated result from source may
// replace the current title: source precedence decides first, then a newer
// fold publication supersedes an older attempt, while an ungated attempt
// (initial prompt naming) passes the revision check.
func (n *State) AcceptsGeneratedName(source string, publishedRevision, newestPublishedFoldRevision int) bool {
	if !n.AcceptsSource(source) {
		return false
	}
	return publishedRevision == UngatedFoldRevision || publishedRevision >= newestPublishedFoldRevision
}

// ApplyGenerated installs an accepted generated title and its provenance.
// The caller has checked AcceptsGeneratedName under the same lock.
func (n *State) ApplyGenerated(result Result, now time.Time) {
	n.status.Name = result.Name
	n.status.Source = result.Source
	n.status.UpdatedAt = now
	n.status.Assigned = true
}

// ApplyUser installs a user-chosen title, which outranks every generated
// source.
func (n *State) ApplyUser(name string, now time.Time) {
	n.status.Name = name
	n.status.Source = SourceUser
	n.status.UpdatedAt = now
	n.status.Assigned = true
}

// BeginPromptAttempt reports whether an initial-prompt naming attempt may start
// and, when it may, flags it pending and registers it. An assigned title, a
// sticky prompt attempt or in-flight prompt naming refuses a new attempt.
func (n *State) BeginPromptAttempt() bool {
	if n.status.Assigned || n.status.PromptPending || strings.TrimSpace(n.status.Name) != "" {
		return false
	}
	n.status.PromptPending = true
	n.status.Pending++
	return true
}

// BeginAttempt registers a compaction naming attempt as pending.
func (n *State) BeginAttempt() {
	n.status.Pending++
}

// EndAttempt releases one registered naming attempt.
func (n *State) EndAttempt() {
	n.status.Pending--
}

// ClearPromptPendingAfterAttempt clears the sticky prompt-attempt flag when
// the attempt failed or left no title; a successful naming that assigned a
// title keeps it set.
func (n *State) ClearPromptPendingAfterAttempt(err error) {
	if err != nil || strings.TrimSpace(n.status.Name) == "" {
		n.status.PromptPending = false
	}
}

// QuotaAllowsAttempt reports whether naming can try the current allowance.
func (n *State) QuotaAllowsAttempt() bool {
	return !n.quotaExhausted
}

// SuppressQuotaExhausted latches a spent naming-model allowance and reports
// whether this attempt newly suppressed naming. The caller has
// classified the attempt error as quota exhaustion.
func (n *State) SuppressQuotaExhausted() bool {
	if n.quotaExhausted {
		return false
	}
	n.quotaExhausted = true
	return true
}

// ClearQuotaSuppression lets the namer try again after the session's model
// changes.
//
// The suppression latch records a fact about an allowance, not about the
// session: the exhausted allowance belongs to the account behind whichever
// provider the namer was calling. Switching providers is the very remedy the
// quota error pushes a user toward, so a latch that outlived the switch would
// leave naming dead on a provider with a perfectly good allowance.
//
// Any switch clears it, not just a cross-provider one. A same-provider switch
// usually shares the spent allowance, so clearing costs one round trip to
// relearn the fact -- cheaper than the alternative error of staying silent for
// a session that could have named itself, and it keeps the rule one sentence
// long instead of a per-provider special case.
func (n *State) ClearQuotaSuppression() {
	n.quotaExhausted = false
}

func NormalizeSource(source string) string {
	switch strings.TrimSpace(source) {
	case SourceCompaction:
		return SourceCompaction
	default:
		return SourcePrompt
	}
}

// UngatedFoldRevision skips only the fold-publication staleness check.
// Real publication revisions are always positive.
const UngatedFoldRevision = -1
