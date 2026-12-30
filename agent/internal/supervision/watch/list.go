package watch

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
)

func MergeRows(local ListResult, watchHistoryCap int) ListResult {
	// local already carries this session's own manager's rows, and a holder can
	// share that manager, so the merge can duplicate a watch. Collapse by
	// WatchID (a watch has one ID across every projection).
	local.Watches = dedupeWatchRowsByID(local.Watches)
	slices.SortStableFunc(local.Watches, CompareRows)
	// The recent-watch rows come from several managers, each with its own
	// latest-first, capped ring; merge them into one latest-first, capped list so
	// the aggregate keeps the single-manager contract.
	local.RecentWatches = dedupeWatchRowsByID(local.RecentWatches)
	sortWatchHistoryLatestFirst(local.RecentWatches)
	if len(local.RecentWatches) > watchHistoryCap {
		local.RecentWatches = local.RecentWatches[:watchHistoryCap]
	}
	local.Count = len(local.Watches)
	return local
}

// dedupeWatchRowsByID removes later rows sharing a non-empty WatchID with an
// earlier row, preserving the first occurrence's position. Rows with an empty
// WatchID are never treated as duplicates.
func dedupeWatchRowsByID(rows []InspectResult) []InspectResult {
	seen := make(map[string]struct{}, len(rows))
	out := make([]InspectResult, 0, len(rows))
	for _, row := range rows {
		if row.WatchID != "" {
			if _, dup := seen[row.WatchID]; dup {
				continue
			}
			seen[row.WatchID] = struct{}{}
		}
		out = append(out, row)
	}
	return out
}

// sortWatchHistoryLatestFirst orders recent-watch rows by EndedAt descending,
// with WatchID as a deterministic tie-breaker. A row whose EndedAt does not
// parse sorts after every parseable one.
func sortWatchHistoryLatestFirst(rows []InspectResult) {
	slices.SortStableFunc(rows, func(a, b InspectResult) int {
		left, leftErr := time.Parse(time.RFC3339Nano, a.EndedAt)
		right, rightErr := time.Parse(time.RFC3339Nano, b.EndedAt)
		switch {
		case leftErr == nil && rightErr == nil:
			if c := right.Compare(left); c != 0 {
				return c
			}
		case leftErr == nil:
			return -1
		case rightErr == nil:
			return 1
		}
		return cmp.Compare(a.WatchID, b.WatchID)
	})
}

// CompareRows orders inspect-shaped watch rows by (Source, WatchID).
func CompareRows(a, b InspectResult) int {
	return Compare(a.Source, a.WatchID, b.Source, b.WatchID)
}

// Compare gives every live watch projection the same (source, ID) order.
func Compare(sourceA, idA, sourceB, idB string) int {
	if c := cmp.Compare(sourceA, sourceB); c != 0 {
		return c
	}
	return cmp.Compare(idA, idB)
}

type Condition struct {
	OutputMatch        string
	Timer              bool
	OneShot            bool
	TimerSeconds       int
	ProgressIntervalMS int
	Note               string
	WildcardEvents     bool
	Events             []string
	TriggerEvery       int
	EventFilter        *EventFilter
}

// ConditionSummary renders a watch config's trigger condition as a single
// compact line for job_list (spec §4 F2). Trigger sources are orthogonal, so a
// config with more than one set condition joins them with "; ". The pattern is
// bounded because output_match is caller-supplied.
func ConditionSummary(cfg *Condition) string {
	var parts []string
	if cfg.OutputMatch != "" {
		parts = append(parts, "output_match: "+delivery.LimitWatchText(cfg.OutputMatch, TriggerMaxChars))
	}
	switch {
	case cfg.Timer && cfg.OneShot:
		parts = append(parts, fmt.Sprintf("after_seconds: %d", cfg.TimerSeconds))
	case cfg.Timer:
		parts = append(parts, fmt.Sprintf("repeat_seconds: %d", cfg.TimerSeconds))
	case cfg.ProgressIntervalMS > 0:
		parts = append(parts, fmt.Sprintf("progress_interval_ms: %d", cfg.ProgressIntervalMS))
	}
	// The note is bounded where it is stored, not at the tighter output_match
	// bound: job_list, FormatResult, and the tool description's verbatim claim
	// must agree on what the model gets back.
	if cfg.Note != "" {
		parts = append(parts, "note: "+delivery.LimitWatchText(cfg.Note, messageMaxChars))
	}
	if cfg.WildcardEvents {
		parts = append(parts, "events: [*]")
	} else if len(cfg.Events) > 0 {
		summary := "events: [" + strings.Join(cfg.Events, ", ") + "]"
		if cfg.TriggerEvery > 0 {
			summary += fmt.Sprintf(" every %d", cfg.TriggerEvery)
		}
		if filterSummary := EventFilterSummary(cfg.EventFilter); filterSummary != "" {
			summary += " where " + filterSummary
		}
		parts = append(parts, summary)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "; ")
}

func EventFilterSummary(filter *EventFilter) string {
	if filter == nil {
		return ""
	}
	var parts []string
	if filter.ToolName != "" {
		parts = append(parts, "tool_name="+filter.ToolName)
	}
	if filter.Status != "" {
		parts = append(parts, "status="+filter.Status)
	}
	return strings.Join(parts, ", ")
}
