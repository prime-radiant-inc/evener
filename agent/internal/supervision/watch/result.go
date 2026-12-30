package watch

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
)

type Result struct {
	WatchID            string
	Source             string
	Target             string
	Watching           bool
	OutputMatch        string
	Events             []string
	Every              int
	EventFilter        *EventFilter
	ProgressIntervalMS int
	// TimerSeconds and OneShot describe a timer watch; a timer reports its
	// interval in seconds and leaves ProgressIntervalMS zero so the result
	// speaks in the units the model asked in. Note labels any watch.
	TimerSeconds     int
	OneShot          bool
	Note             string
	Send             *Send
	ReplacedExisting bool
	// Fired reports that an output_match attach scan found a level match in the
	// running target's already-retained output and fired once at attach (spec
	// §7.1). Only a fresh concrete-running output_match install can set this;
	// idempotent/replace-no-op/session-target installs leave it false. A terminal
	// catch-up that matched also sets it.
	Fired bool
	// TerminalCatchup reports that the request was an output_match-only or
	// progress_interval_ms-only watch on an already-terminal owned concrete job,
	// served as a one-shot terminal catch-up rather than a live watch. Watching
	// is always false when this is set; Fired is true only when an output_match
	// catch-up matched retained output. Status carries the target's terminal status.
	TerminalCatchup bool
	// Status carries the watched job's terminal status for a terminal catch-up
	// (spec §7.1). Empty for live installs. Reason carries the producer's
	// terminal reason beside it, so display surfaces can join the card's
	// command-outcome words for legacy pre-split records.
	Reason string
	Status string
}

func InspectFound(inspect InspectResult) bool {
	return inspect.Watching || inspect.Source != "" || inspect.EndReason != ""
}

type ToolResult struct {
	WatchID            string           `json:"watch_id,omitempty"`
	Source             string           `json:"source"`
	Watching           bool             `json:"watching"`
	OutputMatch        string           `json:"output_match,omitempty"`
	Events             []string         `json:"events,omitempty"`
	Every              int              `json:"every,omitempty"`
	EventFilter        *ToolEventFilter `json:"event_filter,omitempty"`
	ProgressIntervalMS int              `json:"progress_interval_ms,omitempty"`
	AfterSeconds       int              `json:"after_seconds,omitempty"`
	RepeatSeconds      int              `json:"repeat_seconds,omitempty"`
	Note               string           `json:"note,omitempty"`
	Send               *ToolSend        `json:"send,omitempty"`
	// replaced_existing and fired serialize explicitly even when false: the
	// contract's install example shows replaced_existing:false, and §7.1
	// promises "fired=false on none" for terminal catch-up.
	ReplacedExisting bool   `json:"replaced_existing"`
	Fired            bool   `json:"fired"`
	TerminalCatchup  bool   `json:"terminal_catchup,omitempty"`
	Status           string `json:"status,omitempty"`
	Reason           string `json:"reason,omitempty"`
	TranscriptRef    string `json:"transcript_ref,omitempty"`
}

type ToolEventFilter struct {
	ToolName string `json:"tool_name,omitempty"`
	Status   string `json:"status,omitempty"`
}

type ListResult struct {
	Watches       []InspectResult `json:"watches"`
	RecentWatches []InspectResult `json:"recent_watches,omitempty"`
	Count         int             `json:"count"`
}

type InspectResult struct {
	WatchID   string `json:"watch_id"`
	Source    string `json:"source,omitempty"`
	Watching  bool   `json:"watching"`
	Condition string `json:"condition,omitempty"`
	// Note rides beside the Condition string: note text is free prose that
	// may itself contain delimiter-looking text ("; events: [...]"), which
	// the flattened Condition grammar cannot carry unambiguously. Readers prefer this field and fall back to the note: clause.
	Note       string `json:"note,omitempty"`
	Deliveries int    `json:"deliveries,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
	EndReason  string `json:"end_reason,omitempty"`
	EndedAt    string `json:"ended_at,omitempty"`
}

type ToolSend struct {
	To string `json:"to"`
}

func MarshalResult(res Result, maxChars int) (any, error) {
	_ = maxChars
	out := ToolResult{
		WatchID:            res.WatchID,
		Source:             PublicSource(res.Source, res.Target),
		Watching:           res.Watching,
		OutputMatch:        res.OutputMatch,
		Events:             res.Events,
		Every:              res.Every,
		ProgressIntervalMS: res.ProgressIntervalMS,
		Note:               res.Note,
		ReplacedExisting:   res.ReplacedExisting,
		Fired:              res.Fired,
		TerminalCatchup:    res.TerminalCatchup,
		Status:             res.Status,
		Reason:             res.Reason,
	}
	if out.TerminalCatchup && strings.HasPrefix(out.Source, "job_") {
		out.TranscriptRef = jobstore.ShellTranscriptRef(out.Source)
	}
	if res.OneShot {
		out.AfterSeconds = res.TimerSeconds
	} else {
		out.RepeatSeconds = res.TimerSeconds
	}
	if res.EventFilter != nil {
		out.EventFilter = &ToolEventFilter{
			ToolName: res.EventFilter.ToolName,
			Status:   res.EventFilter.Status,
		}
	}
	if res.Send != nil {
		out.Send = &ToolSend{
			To: res.Send.To,
		}
	}
	return tool.StateResult{Output: FormatResult(out), State: out}, nil
}

func MarshalListResult(res ListResult, maxChars int) (any, error) {
	_ = maxChars
	return tool.StateResult{Output: formatJobWatchList(res), State: res}, nil
}

func MarshalInspectResult(res InspectResult, maxChars int) (any, error) {
	_ = maxChars
	return tool.StateResult{Output: formatJobWatchInspect(res), State: res}, nil
}

// FormatResult renders a job_watch result as a one-line footer summarizing the
// watch's source, trigger condition, and disposition.
func FormatResult(out ToolResult) string {
	if out.TerminalCatchup {
		parts := []string{"watch on " + out.Source, "terminal catch-up"}
		if out.WatchID != "" {
			parts = append(parts, "watch_id "+out.WatchID)
		}
		if out.Fired {
			parts = append(parts, "fired")
		} else {
			parts = append(parts, "not fired")
		}
		if out.Status != "" {
			parts = append(parts, out.Status)
		}
		if out.Reason != "" && out.Reason != out.Status {
			parts = append(parts, out.Reason)
		}
		if out.TranscriptRef != "" {
			parts = append(parts, fmt.Sprintf("read_transcript(transcript_ref=%q)", out.TranscriptRef))
		}
		return "[" + strings.Join(parts, " · ") + "]"
	}
	if !out.Watching {
		if out.Source == "" && out.WatchID != "" {
			return fmt.Sprintf("[watch_id %s cleared]", out.WatchID)
		}
		parts := []string{"watch on " + out.Source + " cleared"}
		if out.WatchID != "" {
			parts = append(parts, "watch_id "+out.WatchID)
		}
		return "[" + strings.Join(parts, " · ") + "]"
	}
	parts := []string{"watching " + out.Source}
	if out.WatchID != "" {
		parts = append(parts, "watch_id "+out.WatchID)
	}
	var cond []string
	if out.OutputMatch != "" {
		cond = append(cond, "output_match: "+out.OutputMatch)
	}
	if len(out.Events) > 0 {
		events := "events: " + strings.Join(out.Events, ",")
		if out.Every > 0 {
			events += fmt.Sprintf(" every %d", out.Every)
		}
		if filter := formatJobWatchEventFilter(out.EventFilter); filter != "" {
			events += " " + filter
		}
		cond = append(cond, events)
	}
	switch {
	case out.AfterSeconds > 0:
		cond = append(cond, fmt.Sprintf("after %ds", out.AfterSeconds))
	case out.RepeatSeconds > 0:
		cond = append(cond, fmt.Sprintf("every %ds", out.RepeatSeconds))
	case out.ProgressIntervalMS > 0:
		cond = append(cond, fmt.Sprintf("progress_interval_ms %dms", out.ProgressIntervalMS))
	}
	// The note labels any watch, not just a timer: it is the prose payload the
	// fire shows back, so it renders after whatever the watch triggers on.
	if out.Note != "" {
		cond = append(cond, "note: "+out.Note)
	}
	if len(cond) > 0 {
		parts = append(parts, strings.Join(cond, " "))
	}
	if out.Send != nil && out.Send.To != "" {
		parts = append(parts, "→ "+out.Send.To)
	}
	if out.ReplacedExisting {
		parts = append(parts, "replaced existing")
	}
	if out.Fired {
		parts = append(parts, "fired")
	}
	if out.Status != "" {
		parts = append(parts, out.Status)
	}
	return "[" + strings.Join(parts, " · ") + "]"
}

func formatJobWatchEventFilter(filter *ToolEventFilter) string {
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
	if len(parts) == 0 {
		return ""
	}
	return "where " + strings.Join(parts, ",")
}

func formatJobWatchList(out ListResult) string {
	if len(out.Watches) == 0 && len(out.RecentWatches) == 0 {
		return "no watches"
	}
	var b strings.Builder
	for _, w := range out.Watches {
		status := "watching"
		if !w.Watching {
			status = "pending"
		}
		fmt.Fprintf(&b, "%s  %s  %s", w.WatchID, status, w.Source)
		if w.Condition != "" {
			fmt.Fprintf(&b, "  %s", w.Condition)
		}
		b.WriteByte('\n')
	}
	for _, w := range out.RecentWatches {
		fmt.Fprintf(&b, "%s  %s  %s", w.WatchID, w.EndReason, w.Source)
		if w.Condition != "" {
			fmt.Fprintf(&b, "  %s", w.Condition)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatJobWatchInspect(out InspectResult) string {
	if out.Watching {
		parts := []string{"watching " + out.Source}
		if out.Condition != "" {
			parts = append(parts, out.Condition)
		}
		return out.WatchID + "  " + strings.Join(parts, "  ")
	}
	if out.EndReason != "" {
		return fmt.Sprintf("%s  %s  %s", out.WatchID, out.EndReason, out.Source)
	}
	if out.Source != "" {
		parts := []string{"pending", out.Source}
		if out.Condition != "" {
			parts = append(parts, out.Condition)
		}
		return out.WatchID + "  " + strings.Join(parts, "  ")
	}
	return out.WatchID + "  not found"
}
