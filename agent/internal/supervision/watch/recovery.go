package watch

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// BootstrapSnapshot holds ordered source journals and receiver identities
// captured together before the tree admits live watches.
type BootstrapSnapshot struct {
	StateDir      string
	StorePaths    []string
	ReceiverByID  map[string]ReceiverSnapshot
	AttentionOpen delivery.AttentionWriterOpener
	Now           func() time.Time
}

type ReceiverSnapshot struct {
	SessionID     string
	TranscriptRef string
}

type deliveryIdentity struct {
	deliveryID string
	updateSeq  uint64
}

// exactUnacknowledgedStableWatchSends reconstructs exact crash-repair
// candidates from the existing source journal. A newer coalesced cursor does
// not erase an older identity here: the receiver transcript separately proves
// whether that older frame crossed its durability boundary.
func exactUnacknowledgedStableWatchSends(events []jobstore.Event) []jobstore.WatchSendState {
	terminal := make(map[deliveryIdentity]struct{})
	pending := make(map[deliveryIdentity]jobstore.WatchSendState)
	for _, event := range events {
		state := event.WatchSend
		if state == nil || state.DeliveryID == "" {
			continue
		}
		identity := deliveryIdentity{deliveryID: state.DeliveryID, updateSeq: state.UpdateSeq}
		switch event.Kind {
		case jobstore.EventWatchSendPending:
			if !state.StableReceiver {
				continue
			}
			if _, settled := terminal[identity]; settled {
				continue
			}
			pending[identity] = *state
		case jobstore.EventWatchSendDelivered, jobstore.EventWatchSendDropped, jobstore.EventWatchSendEvicted:
			terminal[identity] = struct{}{}
			delete(pending, identity)
		}
	}
	states := make([]jobstore.WatchSendState, 0, len(pending))
	for _, state := range pending {
		states = append(states, state)
	}
	slices.SortFunc(states, func(a, b jobstore.WatchSendState) int {
		if c := CompareState(&a, &b); c != 0 {
			return c
		}
		return cmp.Compare(a.DeliveryID, b.DeliveryID)
	})
	return states
}

// Repair acknowledges each exact delivery only after its receiver notice is durable.
func (snapshot BootstrapSnapshot) Repair() error {
	for _, storePath := range snapshot.StorePaths {
		info, err := os.Stat(storePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("stat stable watch source journal: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("stable watch source journal %s is not a regular file", storePath)
		}
		if err := snapshot.repairStore(storePath); err != nil {
			return err
		}
	}
	return nil
}

func (snapshot BootstrapSnapshot) repairStore(storePath string) (err error) {
	// Read before opening: opening a store decodes its whole journal, and is
	// needed only to acknowledge a watch send or to cut a torn tail.
	eventsLog, diagnostics, err := jobstore.ReadEventsWhere(storePath, func(event *jobstore.Event) bool { return event.WatchSend != nil })
	if err != nil {
		return err
	}
	if len(eventsLog) == 0 && !diagnostics.TornTail {
		return nil
	}
	store, err := jobstore.Open(storePath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	folded := jobstore.FoldWatchSends(eventsLog)
	pending := make([]jobstore.WatchSendState, 0, len(folded.Pending))
	current := make(map[deliveryIdentity]struct{}, len(folded.Pending))
	for _, state := range folded.Pending {
		if state != nil && state.StableReceiver {
			pending = append(pending, *state)
			current[deliveryIdentity{deliveryID: state.DeliveryID, updateSeq: state.UpdateSeq}] = struct{}{}
		}
	}
	slices.SortFunc(pending, func(a, b jobstore.WatchSendState) int {
		if c := cmp.Compare(a.DeliveryID, b.DeliveryID); c != 0 {
			return c
		}
		return cmp.Compare(a.UpdateSeq, b.UpdateSeq)
	})
	for _, state := range exactUnacknowledgedStableWatchSends(eventsLog) {
		identity := deliveryIdentity{deliveryID: state.DeliveryID, updateSeq: state.UpdateSeq}
		if _, isCurrent := current[identity]; isCurrent {
			continue
		}
		receiver, ok := snapshot.ReceiverByID[state.ReceiverDelegateID]
		if !ok || receiver.SessionID == "" || receiver.TranscriptRef == "" || receiver.SessionID != state.ReceiverSessionID {
			continue
		}
		path, sessionID, err := delivery.DelegateTranscriptPathFromRef(snapshot.StateDir, receiver.TranscriptRef)
		if err != nil {
			return err
		}
		if sessionID != receiver.SessionID {
			return fmt.Errorf("stable watch receiver transcript session %q does not match %q", sessionID, receiver.SessionID)
		}
		fold, err := attentionfold.Read(path, sessionID)
		if err != nil {
			return err
		}
		if _, exists := fold.Content[StableAttentionID(state)]; !exists {
			continue
		}
		now := time.Now().UTC()
		if snapshot.Now != nil {
			now = snapshot.Now()
		}
		acknowledged := state
		if err := store.Append(jobstore.Event{
			Kind:      jobstore.EventWatchSendDelivered,
			TS:        now,
			WatchSend: &acknowledged,
		}); err != nil {
			return err
		}
	}
	for _, state := range pending {
		current, err := store.LoadWatchSends()
		if err != nil {
			return err
		}
		exact := current.Pending[state.Key]
		if exact == nil || exact.DeliveryID != state.DeliveryID || exact.UpdateSeq != state.UpdateSeq {
			continue
		}
		receiver, ok := snapshot.ReceiverByID[state.ReceiverDelegateID]
		if !ok || receiver.SessionID == "" || receiver.TranscriptRef == "" || receiver.SessionID != state.ReceiverSessionID {
			return fmt.Errorf("stable watch receiver %q is unavailable", state.ReceiverDelegateID)
		}
		path, sessionID, err := delivery.DelegateTranscriptPathFromRef(snapshot.StateDir, receiver.TranscriptRef)
		if err != nil {
			return err
		}
		if sessionID != receiver.SessionID {
			return fmt.Errorf("stable watch receiver transcript session %q does not match %q", sessionID, receiver.SessionID)
		}
		now := time.Now().UTC()
		if snapshot.Now != nil {
			now = snapshot.Now()
		}
		open := snapshot.AttentionOpen.OrDefault()
		if _, err := delivery.AppendColdNotification(path, sessionID, StableAttentionID(state), NotificationContent(state.Frame), now, open); err != nil {
			return err
		}
		if err := store.Append(jobstore.Event{
			Kind:      jobstore.EventWatchSendDelivered,
			TS:        now,
			WatchSend: exact,
		}); err != nil {
			return err
		}
	}
	return nil
}

// FrameOrigin identifies the watch config a durable watch-send frame came
// from. The generation is part of it because a replaced watch reuses neither id
// nor generation, and a frame from a predecessor says nothing about its successor.
type FrameOrigin struct {
	WatchID    string
	Generation string
}

// GenerationsThatSpoke folds the durable evidence that a watch put a frame on
// its own channel: every persisted watch-send frame, pending or settled.
func GenerationsThatSpoke(stored []jobstore.Event) map[FrameOrigin]bool {
	spoke := make(map[FrameOrigin]bool)
	for _, event := range stored {
		if event.WatchSend == nil {
			continue
		}
		spoke[FrameOrigin{WatchID: event.WatchSend.Key.WatchID, Generation: event.WatchSend.Key.WatchGeneration}] = true
	}
	return spoke
}

// ClearEventsForRecords builds sorted watch-cleared events for every active
// watch record accepted by include.
func ClearEventsForRecords(watches map[string]*jobstore.WatchRecord, ts time.Time, endReason string, include func(*jobstore.WatchRecord) bool) []jobstore.Event {
	if len(watches) == 0 {
		return nil
	}
	var watchIDs []string
	for watchID, watch := range watches {
		if watch == nil || !watch.Active || watch.Generation == "" || !include(watch) {
			continue
		}
		watchIDs = append(watchIDs, watchID)
	}
	slices.Sort(watchIDs)
	events := make([]jobstore.Event, 0, len(watchIDs))
	for _, watchID := range watchIDs {
		watch := watches[watchID]
		events = append(events, jobstore.Event{
			Kind:    jobstore.EventWatchCleared,
			TS:      ts,
			WatchID: watchID,
			Watch: &jobstore.WatchEvent{
				Generation: watch.Generation,
				EndReason:  endReason,
			},
		})
	}
	return events
}

// ResolveSendTarget resolves the legacy watched send alias to the concrete job
// identity so historical pending sends can still be folded, drained, or cleared.
func ResolveSendTarget(target, watchedJobID string) (string, error) {
	if target != Watched {
		return target, nil
	}
	if watchedJobID == "" || IsSessionTarget(watchedJobID) {
		return "", errors.New("watched_unresolved")
	}
	return watchedJobID, nil
}
