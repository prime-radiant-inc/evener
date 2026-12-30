package watch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
)

func ApplyStableReceiverSend(a *Request) {
	if a == nil || a.Send != nil {
		return
	}
	if a.StableReceiver {
		a.Send = &Send{To: StableReceiverTarget}
		a.ReceiverSendInternal = true
	}
}

func ConfigHash(a Request) string {
	ApplyStableReceiverSend(&a)
	snapshot := jobstore.WatchConfigSnapshot{
		Target:                   a.Target,
		OutputMatch:              a.OutputMatch,
		ProgressIntervalMS:       a.ProgressIntervalMS,
		Events:                   CanonicalEvents(a.Events),
		Every:                    a.Every,
		EventFilter:              EventFilterSnapshot(a.EventFilter),
		ReceiverSessionID:        strings.TrimSpace(a.ReceiverSessionID),
		ReceiverDelegateID:       strings.TrimSpace(a.ReceiverDelegateID),
		Source:                   stableWatchSourceSnapshot(a),
		SourceDelegateID:         StableSourceID(a),
		SourceDelegateGeneration: a.SourceGeneration,
		StableReceiver:           a.StableReceiver,
		// The timer's own fields, not the interval they derive: a one-shot and a
		// repeating timer that fire the same number of seconds apart are still
		// two different watches, and so are two repeats with different notes.
		AfterSeconds:  a.AfterSeconds,
		RepeatSeconds: a.RepeatSeconds,
		Note:          a.Note,
	}
	if a.Send != nil {
		snapshot.SendTo = a.Send.To
	}
	// snapshot contains only strings, ints, bools, and slices of strings, so the
	// standard encoder cannot fail. The receiver fields are hashed in place rather
	// than beside the snapshot: they are part of the same configured identity, and
	// because they sit last in the struct the encoding is byte-identical to the
	// wrapper form, so hashes already written to jobs.jsonl still match.
	b, _ := json.Marshal(snapshot)
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func stableWatchSourceSnapshot(a Request) string {
	if StableSourceID(a) == "" && !a.StableReceiver {
		return ""
	}
	return strings.TrimSpace(a.Source)
}

func StableSourceID(a Request) string {
	if id := strings.TrimSpace(a.SourceDelegateID); id != "" {
		return id
	}
	source := strings.TrimSpace(a.Source)
	if strings.HasPrefix(source, "dlg_") {
		return source
	}
	return ""
}

func ResolveEventKinds(names []string) (map[events.EventKind]bool, bool) {
	resolved := make(map[events.EventKind]bool)
	wildcard := false
	for _, name := range names {
		if name == "*" {
			wildcard = true
			continue
		}
		kind, ok := ModelEventKinds[name]
		if !ok {
			continue
		}
		resolved[kind] = true
	}
	return resolved, wildcard
}

func CanonicalEvents(events []string) []string {
	if len(events) == 0 {
		return nil
	}
	out := append([]string(nil), events...)
	slices.Sort(out)
	// Duplicates collapse: matching is by kind, so a repeated name would add
	// nothing but payload to every projection of the watch. This runs after
	// validation, so the single-concrete-kind rules still read the caller's own
	// list.
	return slices.Compact(out)
}

func CloneEventFilter(filter *EventFilter) *EventFilter {
	if filter == nil {
		return nil
	}
	clone := *filter
	return &clone
}

func EventFilterSnapshot(filter *EventFilter) *jobstore.WatchEventFilterSnapshot {
	if filter == nil {
		return nil
	}
	return &jobstore.WatchEventFilterSnapshot{
		ToolName: filter.ToolName,
		Status:   filter.Status,
	}
}

func CloneSend(send *Send) *Send {
	if send == nil {
		return nil
	}
	return &Send{To: send.To}
}

// SendAttentionPrefix marks the durable attention rows the send rail
// writes for the receiver of a watch frame.
const SendAttentionPrefix = "watch:"

func StableAttentionID(state jobstore.WatchSendState) string {
	return SendAttentionPrefix + state.DeliveryID + ":" + strconv.FormatUint(state.UpdateSeq, 10)
}

// NotificationContent is the attention content a stable receiver
// gets for frame: the frame without its delivery_id lines.
func NotificationContent(frame string) string {
	lines := strings.Split(frame, "\n")
	out := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "delivery_id:") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}
