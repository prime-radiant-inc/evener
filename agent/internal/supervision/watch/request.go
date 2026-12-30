package watch

import (
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/tool"
)

const (
	MinProgressIntervalMS = 1000
	maxProgressIntervalMS = 3600000
	FrameMaxChars         = 4096
	messageMaxChars       = 2048
	// eventExcerptMaxChars bounds an event-block excerpt in a frame: a
	// communicate message or a pending question's text. Tighter than the frame's
	// message cap because this is context for the wake, not the payload.
	eventExcerptMaxChars = 1000
	TriggerMaxChars      = 1024
	// MaxEvents bounds the events list ONE watch may carry, next to
	// maxLiveWatches' bound on how many watches a manager holds. The list is
	// copied into every projection of the watch (the diagnostics facet, the page
	// rows, the hub's navigation summary, the SPA payload) and each projection
	// clones it, so an unbounded list here is an unbounded payload everywhere.
	// The watchable kinds are a fixed handful, so this is generous.
	MaxEvents = 64
	// MaxConditionChars bounds the condition strings a watch may carry at
	// registration: output_match, event_filter.tool_name, and the filter as the
	// browser renders it (the name with its label and status beside it). It is the
	// hub's navigation label bound and the wire codec's own bound for these
	// fields: a longer value would be truncated on its way to the browser and then
	// shown as the condition the watch matches, which is a claim this daemon must
	// not make. Refused here, so the hub's truncation only ever sees a row from
	// some other producer. Counted in runes, like every other "...Chars" bound here.
	MaxConditionChars    = 512
	StableReceiverTarget = "stable_watch_receiver"
	Caller               = "caller"
	Watched              = "watched"
)

type Request struct {
	Operation          string
	WatchID            string
	Source             string
	Target             string
	ReceiverSessionID  string
	ReceiverDelegateID string
	ReceiverNotify     func(delivery.JobNotification)
	ReceiverHoldWake   func() func()
	OutputMatch        string
	ProgressIntervalMS int
	Events             []string
	Every              int
	EventFilter        *EventFilter
	// AfterSeconds and RepeatSeconds are the timer triggers (self only);
	// Note rides every fire of any watch. All three are create-only.
	AfterSeconds         int
	RepeatSeconds        int
	Note                 string
	Send                 *Send
	ReceiverSendInternal bool
	SourceDelegateID     string
	SourceGeneration     uint64
	StableReceiver       bool
	// ResultTool is the watcher session's result tool name, which validation
	// errors teach; empty means the default unless NoResultTool is set.
	ResultTool   string
	NoResultTool bool
}

type SourceKind int

const (
	ConcreteJob SourceKind = iota
	SelfSession
	ParentSession
	Delegate
)

type Source struct {
	Kind     SourceKind
	Public   string
	Internal string
}

func NormalizeSource(source string) (Source, error) {
	source = strings.TrimSpace(source)
	switch source {
	case "":
		return Source{}, errors.New("invalid_request: source is required")
	case "self":
		return Source{Kind: SelfSession, Public: "self", Internal: "self"}, nil
	case "parent":
		return Source{Kind: ParentSession, Public: "parent", Internal: Caller}, nil
	default:
		// Accept an optional "job:" prefix so both "job:job_123" and "job_123"
		// resolve to the same concrete job. The transcript_ref convention uses
		// the "job:" prefix; job_watch source should tolerate it for ergonomics.
		source = strings.TrimPrefix(source, "job:")
		if strings.HasPrefix(source, "job_") {
			return Source{Kind: ConcreteJob, Public: source, Internal: source}, nil
		}
		if strings.HasPrefix(source, "dlg_") {
			return Source{Kind: Delegate, Public: source, Internal: Caller}, nil
		}
		return Source{}, fmt.Errorf("source_not_watchable: %q is not self, parent, a concrete job_id, or a stable delegate_id", source)
	}
}

func PublicSource(source, target string) string {
	source = strings.TrimSpace(source)
	if source != "" {
		return source
	}
	if target == Caller || target == "self" {
		return "self"
	}
	return target
}

type EventFilter struct {
	ToolName string `json:"tool_name,omitempty"`
	Status   string `json:"status,omitempty"`
}

type Send struct {
	To string
}

// Normalize validates and normalizes the input-shape fields a watch install
// depends on, before any other validation: progress_interval_ms (reject negative,
// clamp to bounds) and every (1 reads as the unset default).
func Normalize(a *Request) error {
	if a.ProgressIntervalMS < 0 {
		return errors.New("invalid_request: progress_interval_ms must be non-negative")
	}
	if a.ProgressIntervalMS > 0 && a.ProgressIntervalMS < MinProgressIntervalMS {
		a.ProgressIntervalMS = MinProgressIntervalMS
	}
	if a.ProgressIntervalMS > maxProgressIntervalMS {
		a.ProgressIntervalMS = maxProgressIntervalMS
	}
	if a.AfterSeconds != 0 && (a.AfterSeconds < 60 || a.AfterSeconds > 86400) {
		return errors.New("invalid_request: after_seconds must be between 60 and 86400")
	}
	if a.RepeatSeconds != 0 && (a.RepeatSeconds < 60 || a.RepeatSeconds > 3600) {
		return errors.New("invalid_request: repeat_seconds must be between 60 and 3600")
	}
	// A negative every is not "no throttle": it asks for a throttle the daemon
	// cannot honour, and installing an unthrottled watch in its place would
	// deliver every matching event to a caller who asked for one in N. Refuse it
	// here, before the every>0 branches below treat it as absent everywhere.
	if a.Every < 0 {
		return fmt.Errorf("invalid_request: every must be a positive count (it fires on each Nth matching event), got %d", a.Every)
	}
	a.Note = delivery.LimitWatchText(a.Note, messageMaxChars)
	// The payload bounds: a watch whose trigger arguments are unbounded makes
	// every projection of it unbounded too, so they are refused here rather than
	// truncated (a cut regex or a cut tool name would silently change what the
	// watch matches).
	if len(a.Events) > MaxEvents {
		return fmt.Errorf("invalid_request: events names at most %d kinds, got %d", MaxEvents, len(a.Events))
	}
	if runes := len([]rune(a.OutputMatch)); runes > MaxConditionChars {
		return fmt.Errorf("invalid_request: output_match must be at most %d characters, got %d", MaxConditionChars, runes)
	}
	// every:1 is the semantic default (fire on each occurrence), so it reads as
	// unset everywhere downstream; the single-concrete-kind requirement applies
	// only to every>1, which actually throttles.
	if a.Every == 1 {
		a.Every = 0
	}
	if a.EventFilter != nil {
		a.EventFilter.ToolName = strings.TrimSpace(a.EventFilter.ToolName)
		a.EventFilter.Status = strings.ToLower(strings.TrimSpace(a.EventFilter.Status))
		if runes := len([]rune(a.EventFilter.ToolName)); runes > MaxConditionChars {
			return fmt.Errorf("invalid_request: event_filter.tool_name must be at most %d characters, got %d", MaxConditionChars, runes)
		}
		// The hub renders the filter as ONE label ("tool_name=…, status=…") and
		// bounds that label, so the field's own bound is not enough: a name at the
		// bound plus the decoration around it was cut on its way to the browser,
		// which then showed a shortened tool name as the one being matched. Bound
		// the rendered label with the very function that renders it, so the two
		// cannot drift apart.
		if summary := EventFilterSummary(a.EventFilter); len([]rune(summary)) > MaxConditionChars {
			return fmt.Errorf("invalid_request: event_filter must render to at most %d characters, got %d (tool_name shares the bound with its label and status)", MaxConditionChars, len([]rune(summary)))
		}
		if a.EventFilter.ToolName == "" && a.EventFilter.Status == "" {
			a.EventFilter = nil
		}
	}
	return nil
}

func HasCondition(a Request) bool {
	if strings.TrimSpace(a.ReceiverSessionID) != "" && a.ReceiverSessionID != a.Target && IsSessionTarget(a.Target) {
		return true
	}
	return a.OutputMatch != "" || a.ProgressIntervalMS > 0 || len(a.Events) > 0 || IsTimer(a)
}

// IsTimer reports whether the request is a timer create: either time
// field present and nonzero. Timers are ordinary self watches whose progress
// interval is set from seconds and which carry a note. A negative value is a
// timer too, so the source still defaults to self and the request reaches
// Normalize' bounds check, which names the field the caller got wrong
// instead of reporting a missing source. A present zero reads as absent:
// providers materialize every optional property, and a zero arms nothing.
func IsTimer(a Request) bool {
	return a.AfterSeconds != 0 || a.RepeatSeconds != 0
}

// watchArgsIsOutputMatchOnly reports whether a watch request carries an
// output_match condition and no other trigger source. Combined with
// watchArgsIsProgressOnly, these are the only shapes eligible for terminal
// catch-up. A time field is excluded because catch-up runs before
// ValidateTrigger, so admitting that shape would serve a scan instead
// of the timer rules' correction. A note is not a trigger (it is the watch's
// prose payload), so it rides the scan's notification like any other.
func watchArgsIsOutputMatchOnly(a Request) bool {
	return a.OutputMatch != "" &&
		len(a.Events) == 0 &&
		a.Every == 0 &&
		a.ProgressIntervalMS == 0 &&
		!IsTimer(a)
}

// watchArgsIsProgressOnly reports whether a watch request carries a
// progress_interval_ms trigger and no other trigger source. Like
// watchArgsIsOutputMatchOnly, it is eligible for terminal catch-up on an
// already-terminal owned concrete shell job, returning the terminal status
// without installing a live watch or emitting a progress tick.
func watchArgsIsProgressOnly(a Request) bool {
	return a.ProgressIntervalMS > 0 &&
		a.OutputMatch == "" &&
		len(a.Events) == 0 &&
		a.Every == 0 &&
		a.EventFilter == nil &&
		!IsTimer(a)
}

func SupportsTerminalCatchup(a Request) bool {
	return watchArgsIsOutputMatchOnly(a) || watchArgsIsProgressOnly(a)
}

// ParentObserverRepair is the repair shape appended to a validation error when
// a watch asks for the parent's communicate events the wrong way. The events
// token "communicate" is the event kind; resultTool is the tool the watcher
// calls, and empty means the default.
func ParentObserverRepair(resultTool string, noResultTool bool) string {
	if noResultTool {
		return `; parent observers that need communicate messages use source="parent" with events ["communicate"], and read delivered event.message in the frame. ` + tool.ObserverReporting("")
	}
	if resultTool == "" {
		resultTool = tool.DefaultResultToolName
	}
	return `; parent observers that need communicate messages use source="parent" with events ["communicate"], and read delivered event.message in the frame. ` + tool.ObserverReporting(resultTool)
}

func ValidateEvents(a Request) error {
	for _, name := range a.Events {
		if name == "*" {
			continue
		}
		if name == "assistant.message" {
			return errors.New("invalid_request: assistant.message is not watchable; use communicate for result messages, assistant.tool for tool calls, or job.notification for job lifecycle events")
		}
		if _, ok := ModelEventKinds[name]; !ok {
			return fmt.Errorf("invalid_request: unknown event kind %q", name)
		}
	}
	if a.Every > 0 {
		if len(a.Events) != 1 {
			if len(a.Events) == 0 {
				return errors.New(`invalid_request: every requires events naming exactly one kind (e.g. events ["communicate"], every 3); every with no events has nothing to fire on`)
			}
			return errors.New(`invalid_request: every requires events naming exactly one kind, not several (e.g. events ["communicate"], every 3)`)
		}
		if a.Events[0] == "*" {
			return errors.New(`invalid_request: every requires a single concrete event kind, not "*"`)
		}
	}
	if a.EventFilter != nil {
		if len(a.Events) == 0 {
			return errors.New(`invalid_request: event_filter requires events naming assistant.tool (e.g. events ["assistant.tool"], event_filter {"tool_name":"read_file","status":"ok"}); event_filter with no events has nothing to filter`)
		}
		if len(a.Events) != 1 || a.Events[0] != "assistant.tool" {
			if len(a.Events) == 1 && a.Events[0] == "communicate" {
				return errors.New("invalid_request: event_filter matches assistant.tool events" + ParentObserverRepair(a.ResultTool, a.NoResultTool))
			}
			return errors.New(`invalid_request: event_filter matches assistant.tool events; use events ["assistant.tool"] with event_filter {"tool_name":"read_file","status":"ok"}`)
		}
		switch a.EventFilter.Status {
		case "", "ok", "error":
		default:
			return errors.New(`invalid_request: event_filter.status must be "ok" or "error"`)
		}
	}
	return nil
}

func ValidateTrigger(a Request) error {
	// The timer rules run first. A request that named a timer field is answered
	// in its own terms: told which OTHER field it conflicts with, rather than
	// pointed at the timer field it already used by the progress-trigger hint
	// below, which exists for requests that named no timer field at all.
	if IsTimer(a) {
		if a.Source != "self" {
			return errors.New("invalid_request: timers apply to source self; delegates and jobs wake you when they finish")
		}
		if a.AfterSeconds > 0 && a.RepeatSeconds > 0 {
			return errors.New("invalid_request: after_seconds and repeat_seconds are mutually exclusive")
		}
		name := "after_seconds"
		if a.RepeatSeconds > 0 {
			name = "repeat_seconds"
		}
		for _, other := range []struct {
			set  bool
			name string
		}{
			{a.ProgressIntervalMS > 0, "progress_interval_ms"},
			{a.OutputMatch != "", "output_match"},
			{len(a.Events) > 0, "events"},
			{a.Every > 0, "every"},
			{a.EventFilter != nil, "event_filter"},
			// A timer has no send rail: watchSendSnapshot and
			// isCurrentPendingWatchSendLocked rebuild the watch key without the
			// slot, so a timer's sends would be silently dropped as stale.
			{a.Send != nil, "send"},
		} {
			if other.set {
				return fmt.Errorf("invalid_request: %s and %s are mutually exclusive", name, other.name)
			}
		}
	}
	if a.Operation == "create" && a.ProgressIntervalMS > 0 && a.Source != "" && IsSessionTarget(a.Target) {
		return errors.New("invalid_request: progress_interval_ms is a job progress trigger; for a timer use repeat_seconds")
	}
	if a.ProgressIntervalMS > 0 && len(a.Events) > 0 && IsSessionTarget(a.Target) {
		return errors.New("invalid_request: session event watches use events/event_filter/every; progress_interval_ms is for periodic progress watches")
	}
	// Internal watch machinery retains concrete-job event predicates for
	// coalescing and delivery bookkeeping. The public job_watch create surface is
	// narrower: a shell process cannot originate assistant/communicate events, and
	// its terminal notification is delivered automatically.
	if a.Operation == "create" && strings.HasPrefix(a.Target, "job_") {
		if len(a.Events) > 0 {
			return fmt.Errorf("invalid_request: concrete shell job %q cannot use events %s; its terminal notification is automatic, so end its turn and await completion, or use output_match for its output or progress_interval_ms for periodic progress", a.Target, strings.Join(a.Events, ", "))
		}
	}
	return nil
}

func isSupportedWatchEventKind(kind events.EventKind) bool {
	for _, supported := range ModelEventKinds {
		if supported == kind {
			return true
		}
	}
	return false
}

// ValidateSend checks a watch's delivery target. A watch with no send,
// or one whose send is the receiver's own internal rail, has no target to check.
func ValidateSend(a Request) error {
	if a.Send == nil || a.ReceiverSendInternal {
		return nil
	}
	return validateWatchSendDeliveryTarget(a.Send.To)
}

func validateWatchSendDeliveryTarget(target string) error {
	if target == "" {
		return errors.New("invalid_request: internal watch delivery target is required")
	}
	switch target {
	case Caller:
		return nil
	case Watched:
		return errors.New("invalid_request: watched is not a v1 delivery target")
	case "main", "*":
		return TargetNotFoundError(target)
	}
	if strings.HasPrefix(target, "job_") {
		return errors.New("invalid_request: job_id is a job/turn handle; internal watch delivery targets delegate_id")
	}
	return TargetNotFoundError(target)
}

// ErrTargetNotFound distinguishes an unknown target from an invalid request.
var ErrTargetNotFound = errors.New("target_not_found")

func TargetNotFoundError(target string) error {
	return fmt.Errorf("%w: job %q not found", ErrTargetNotFound, target)
}

func TargetTerminalError(target, status string) error {
	return fmt.Errorf("target_terminal: job %q is %s; watches can only attach to running jobs", target, status)
}

func IsSessionTarget(target string) bool {
	switch target {
	case Caller, "self", "*":
		return true
	default:
		return false
	}
}
