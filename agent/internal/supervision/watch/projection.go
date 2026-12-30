package watch

import (
	"slices"
	"strings"
	"time"
)

// Receiver is the key shared by a live watch and its history entry. Only
// queries are normalized, never the stored identity.
type Receiver struct {
	SessionID  string
	DelegateID string
}

func NewReceiver(sessionID, delegateID string) Receiver {
	return Receiver{SessionID: strings.TrimSpace(sessionID), DelegateID: strings.TrimSpace(delegateID)}
}

func (r Receiver) Matches(other Receiver) bool { return r == other }

// Includes selects both the delegate key and its session-only key in one
// walk, preserving the interleaved order of those watches in the history ring.
func (r Receiver) Includes(other Receiver) bool {
	return r.SessionID == other.SessionID && (r.DelegateID == other.DelegateID || other.DelegateID == "")
}

// Row assigns a keyless watch to its own manager, never to an ancestor.
func (r Receiver) Row(manager string) string {
	if r.SessionID != "" {
		return r.SessionID
	}
	return manager
}

func VisibleTo(sessionID string) func(Receiver) bool {
	return func(r Receiver) bool { return r.Row(sessionID) == sessionID }
}

// Snapshot contains only the facts needed to project an installed watch.
// Condition is immutable after installation. A snapshot that outlives the
// manager lock needs a detached Accounting timeline.
type Snapshot struct {
	Condition
	ID         string
	Source     string
	Target     string
	SendTo     string
	CreatedAt  time.Time
	Clock      Clock
	Accounting Accounting
	Detached   bool
}

// History carries the final condition recorded at teardown.
type History struct {
	ID         string
	Source     string
	Target     string
	Condition  string
	Note       string
	Deliveries int
	EndReason  string
	EndedAt    time.Time
}

// Match represents one lookup, either an installed or detached watch, or
// the newest matching history entry.
type Match struct {
	Snapshot
	History *History
}

func (m *Match) Inspect() InspectResult {
	if m.History != nil {
		return m.History.Inspect()
	}
	return m.Snapshot.Inspect()
}

func (s *Snapshot) Inspect() InspectResult {
	row := s.summary()
	return InspectResult{
		WatchID: row.ID, Source: row.Source, Watching: !s.Detached, Condition: row.Condition,
		Note: s.Note, Deliveries: row.Deliveries, CreatedAt: row.CreatedAt,
	}
}

func (h *History) Inspect() InspectResult {
	row := h.summary()
	return InspectResult{
		WatchID: row.ID, Source: row.Source, Condition: row.Condition, Note: h.Note,
		Deliveries: row.Deliveries, EndReason: row.EndReason, EndedAt: row.EndedAt,
	}
}

// List keeps history in the latest-first order from the ring. Both arrays
// remain non-nil for an empty result.
func List(pending []Snapshot, history []History) ListResult {
	watches := make([]InspectResult, len(pending))
	for i := range pending {
		watches[i] = pending[i].Inspect()
	}
	slices.SortStableFunc(watches, CompareRows)
	recent := make([]InspectResult, len(history))
	for i := range history {
		recent[i] = history[i].Inspect()
	}
	return ListResult{Watches: watches, RecentWatches: recent, Count: len(watches)}
}

// Summary is one active watch in job_list and job_stop results.
type Summary struct {
	ID         string `json:"id"`
	Source     string `json:"source"`
	Condition  string `json:"condition"`
	Deliveries int    `json:"deliveries"`
	CreatedAt  string `json:"created_at"`
}

func (s *Snapshot) summary() Summary {
	return Summary{
		ID: s.ID, Source: PublicSource(s.Source, s.Target), Condition: ConditionSummary(&s.Condition),
		Deliveries: s.Accounting.Deliveries(), CreatedAt: s.CreatedAt.Format(time.RFC3339Nano),
	}
}

func Summaries(watches []Snapshot) []Summary {
	entries := make([]Summary, len(watches))
	for i := range watches {
		entries[i] = watches[i].summary()
	}
	slices.SortStableFunc(entries, CompareSummaries)
	return entries
}

func CompareSummaries(a, b Summary) int {
	return Compare(a.Source, a.ID, b.Source, b.ID)
}

// RecentSummary represents the bounded in-memory ring in job_list. Watches
// lost during restart end in the store before this ring exists.
type RecentSummary struct {
	ID         string `json:"id"`
	Source     string `json:"source"`
	Condition  string `json:"condition"`
	Deliveries int    `json:"deliveries"`
	EndReason  string `json:"end_reason"`
	EndedAt    string `json:"ended_at"`
}

func (h *History) summary() RecentSummary {
	return RecentSummary{
		ID: h.ID, Source: PublicSource(h.Source, h.Target), Condition: h.Condition,
		Deliveries: h.Deliveries, EndReason: h.EndReason, EndedAt: h.EndedAt.Format(time.RFC3339Nano),
	}
}

func RecentSummaries(history []History) []RecentSummary {
	entries := make([]RecentSummary, len(history))
	for i := range history {
		entries[i] = history[i].summary()
	}
	return entries
}
