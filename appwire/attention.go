package appwire

import "slices"

// AttentionEntry is one live session's derived attention level plus the
// labels notification clients need. Levels: "working" | "needs_you" |
// "error" | "waiting" | "idle" (spec v5 semantics table). "waiting" is the
// ended-turn rest with a wake source armed — a job the session owns, a
// live child, or an armed watch will wake it — so it outranks "idle"
// while asking nothing of a person. Computed by
// cmd/evener-hub/internal/hubcore.DeriveAttention from hub-internal inputs
// (archive decisions, live roster entries) that hubcore must not expose to
// appwire — only this plain-data result crosses the boundary, in the
// direction hubcore already imports (kata 4j2t).
type AttentionEntry struct {
	Ref string `json:"ref,omitempty"`
	// RosterInstanceID identifies the session occupying Ref in roster updates.
	// Clear changes it without changing the workspace ref or threadId.
	RosterInstanceID string `json:"rosterInstanceId,omitempty"`
	ID               string `json:"threadId"`
	Title            string `json:"title"`
	Project          string `json:"project"`
	Level            string `json:"level"`
	AskPending       bool   `json:"askPending,omitempty"`
	// ApprovalPending means a native sandbox escalation or an ACP permission
	// needs a decision. AskPending marks an unanswered question.
	ApprovalPending bool `json:"approvalPending,omitempty"`
	// NeedsResponse is true while the session rests awaiting with no pending
	// question: the shape an older daemon reported for a turn that ended
	// asking for a reply. The rest is informative rather than actionable — a
	// plain reply and a finished turn both rest idle, and neither makes the
	// session needs_you (#2629). Additive: an older hub omits it, decoding as
	// false.
	NeedsResponse bool `json:"needsResponse,omitempty"`
	// AwaitingAnswer is true while the agent rests awaiting the human's reply
	// to a send_and_await_answer raise. It needs a person like a question, yet
	// it is not a pending ask: NeedsResponse stays false. Additive: an older
	// hub omits it, decoding as false.
	AwaitingAnswer    bool             `json:"awaitingAnswer,omitempty"`
	PendingQuestion   *PendingQuestion `json:"pendingQuestion,omitempty"`
	AskBootGeneration string           `json:"askBootGeneration,omitempty"`
	AskRevision       uint64           `json:"askRevision,omitempty"`
	CompositeList     []PendingAskCall `json:"compositeList,omitempty"`
	CompositeTotal    int              `json:"compositeTotal,omitempty"`
	CalllessCount     int              `json:"calllessCount,omitempty"`
	AskPageable       bool             `json:"askPageable,omitempty"`
	// PublishedAt is the derivation moment, in Unix milliseconds.
	PublishedAt int64 `json:"publishedAt,omitempty"`
}

// EqualAttentionEntry compares values, treating absent and empty lists alike.
func EqualAttentionEntry(a, b AttentionEntry) bool {
	if a.Ref != b.Ref || a.RosterInstanceID != b.RosterInstanceID || a.ID != b.ID ||
		a.Title != b.Title || a.Project != b.Project || a.Level != b.Level ||
		a.AskPending != b.AskPending || a.ApprovalPending != b.ApprovalPending || a.NeedsResponse != b.NeedsResponse ||
		a.AwaitingAnswer != b.AwaitingAnswer ||
		a.AskBootGeneration != b.AskBootGeneration || a.AskRevision != b.AskRevision ||
		a.CompositeTotal != b.CompositeTotal || a.CalllessCount != b.CalllessCount ||
		a.AskPageable != b.AskPageable || a.PublishedAt != b.PublishedAt || !slices.Equal(a.CompositeList, b.CompositeList) {
		return false
	}
	if a.PendingQuestion == nil || b.PendingQuestion == nil {
		return a.PendingQuestion == b.PendingQuestion
	}
	x, y := a.PendingQuestion, b.PendingQuestion
	return x.Question == y.Question && x.Count == y.Count && x.TurnID == y.TurnID && x.CallID == y.CallID &&
		slices.Equal(x.Options, y.Options) && equalAttentionFlag(x.Complete, y.Complete) && equalAttentionFlag(x.Truncated, y.Truncated)
}

func equalAttentionFlag(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// AttentionSummary is the authoritative badge count set, computed over the
// tier-eligible population (hubcore.DeriveAttention's doc has the full
// definition). camelCase: see AttentionEntry.
type AttentionSummary struct {
	NeedsYou int `json:"needsYou"`
	Error    int `json:"error"`
	Working  int `json:"working"`
	// Waiting counts the level-"waiting" sessions (AttentionEntry). It is
	// optional on the wire so a summary with none stays byte-identical to
	// an older hub's.
	Waiting int `json:"waiting,omitempty"`
}

// AttentionChanged is one session's level transition. camelCase: see
// AttentionEntry.
type AttentionChanged struct {
	AttentionEntry
	PrevLevel string `json:"prevLevel"`
}

// AttentionChangedPayload is the evener/attention/changed notification body,
// emitted by hubcore.AttentionWatcher.Tick.
type AttentionChangedPayload struct {
	Changed []AttentionChanged `json:"changed"`
	Summary AttentionSummary   `json:"summary"`
}
