package watch

import (
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

// ModelEventKinds maps the model-facing event-kind names that job_watch accepts
// (and DefJobWatch enumerates) to the internal events.EventKind taxonomy. This is
// the discoverable vocabulary of spec §5.9; it is intentionally a small, stable
// subset of the full event stream, not every internal kind.
var ModelEventKinds = map[string]events.EventKind{
	"assistant.tool":   events.EventToolCallEnd,
	"communicate":      events.EventCommunicate,
	"job.notification": events.EventJobFinished,
}

// EventSnapshot is a read-only copy of the per-watch fields that decide
// whether a session event fires a watch, taken under jm.mu so EvaluateEvent
// can run as a pure function of (snapshot, event). eventKinds is aliased, not
// deep-copied — the evaluator only reads it.
type EventSnapshot struct {
	Target         string
	TargetActive   bool
	WildcardEvents bool
	EventKinds     map[events.EventKind]bool
	EventFilter    *EventFilter
	WatchID        string
	Generation     string
	TriggerKind    events.EventKind
	TriggerEvery   int
	EventCount     int
	HasSend        bool
	SendTo         string
}

// EventDecision is what EvaluateEvent returns for one watch: whether it
// fires, how it routes, and the throttle counter the wrapper must store back.
// eventCount is always the post-evaluation counter (unchanged when this watch has
// no every-Nth throttle for the event kind), so the wrapper can assign it
// unconditionally.
type EventDecision struct {
	Matched         bool
	Send            bool
	WatchedIdentity string
	NotifyJobID     string
	EventCount      int
}

// EvaluateEvent is the pure decision core lifted out of onSessionEvent: it
// applies the target/kind/target-match/filter/throttle gates to a snapshot and
// reports the routing decision plus the advanced throttle counter. Self-influence
// (the event carrying this watch's own provenance key) does NOT gate matching —
// under the inform+breaker policy the echo is delivered and classified at the
// observation site; the runaway fuse in recordWatchSend bounds the loop.
// It locks nothing, mutates nothing, and emits nothing; the caller performs the
// effects (snapshot deliveries, notifications, over-budget clears).
func EvaluateEvent(snap EventSnapshot, ev events.SessionEvent) EventDecision {
	kind := ev.Kind
	data := ev.Data
	miss := EventDecision{EventCount: snap.EventCount}
	if !snap.TargetActive {
		return miss
	}
	if kind == events.EventToolCallEnd {
		if call, ok := data.(events.ToolCallEndData); ok && call.Error == "" && schema.IsQuietCommunicateState(call.ToolState) {
			return miss
		}
	}
	if snap.WildcardEvents {
		if !isSupportedWatchEventKind(kind) {
			return miss
		}
	} else if !snap.EventKinds[kind] {
		return miss
	}
	if !watchEventMatchesTarget(snap.Target, data) {
		return miss
	}
	if !watchEventFilterMatches(snap.EventFilter, ev) {
		return miss
	}
	eventCount := snap.EventCount
	if snap.TriggerEvery > 0 && snap.TriggerKind == kind {
		eventCount++
		if eventCount%snap.TriggerEvery != 0 {
			return EventDecision{EventCount: eventCount}
		}
	}
	watchedIdentity := watchEventWatchedIdentity(snap.Target, data)
	if snap.HasSend {
		if snap.SendTo == Watched && IsSessionTarget(watchedIdentity) {
			return EventDecision{EventCount: eventCount}
		}
		return EventDecision{Matched: true, Send: true, WatchedIdentity: watchedIdentity, EventCount: eventCount}
	}
	notifyJobID := watchedIdentity
	if IsSessionTarget(notifyJobID) {
		notifyJobID = ""
	}
	return EventDecision{Matched: true, WatchedIdentity: watchedIdentity, NotifyJobID: notifyJobID, EventCount: eventCount}
}

func watchEventFilterMatches(filter *EventFilter, ev events.SessionEvent) bool {
	if filter == nil {
		return true
	}
	if ev.Kind != events.EventToolCallEnd {
		return false
	}
	var data events.ToolCallEndData
	switch d := ev.Data.(type) {
	case events.ToolCallEndData:
		data = d
	default:
		return false
	}
	if filter.ToolName != "" && data.ToolName != filter.ToolName {
		return false
	}
	if filter.Status != "" && toolCallStatus(data) != filter.Status {
		return false
	}
	return true
}

func toolCallStatus(data events.ToolCallEndData) string {
	if data.Error != "" {
		return "error"
	}
	return "ok"
}

func watchEventWatchedIdentity(target string, data events.EventData) string {
	if !IsSessionTarget(target) {
		return target
	}
	if target != "*" {
		return target
	}
	switch d := data.(type) {
	case events.JobStartedData:
		return d.JobID
	case events.JobFinishedData:
		return d.JobID
	default:
		return target
	}
}

func watchEventMatchesTarget(target string, data events.EventData) bool {
	if IsSessionTarget(target) {
		return true
	}
	switch d := data.(type) {
	case events.JobStartedData:
		return d.JobID == target
	case events.JobFinishedData:
		return d.JobID == target
	default:
		return true
	}
}
