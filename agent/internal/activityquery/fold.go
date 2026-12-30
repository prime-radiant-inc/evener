package activityquery

import (
	"context"
	"slices"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

func (index *Index) JobSource(owner string, admission uint64) *JobIndex {
	if source := index.Jobs[owner]; source != nil {
		return source
	}
	source := &JobIndex{
		Admission:       admission,
		Jobs:            make(map[string]*jobstore.JobRecord),
		Watches:         make(map[string]*jobstore.WatchRecord),
		Configs:         make(map[string]*jobstore.WatchConfigSnapshot),
		Created:         make(map[string]time.Time),
		creationOffsets: make(map[string]int64),
		delivered:       make(map[string]bool),
		DeliveryTimes:   make(map[string][]string),
		DeliveryCounts:  make(map[string]int),
	}
	index.Jobs[owner] = source
	return source
}

// SummarySources returns all physical sources that can hold receiver watches
// and the admission cutoff for each new descendant eligible for a warm fold.
// The caller holds the controller lock while reading live admissions.
func (index *Index) SummarySources(rootID string, state delegatestore.State, admissionOf func(string) uint64) (map[string]bool, map[string]uint64) {
	type membership struct {
		parent    string
		admission uint64
	}
	owners := map[string]bool{rootID: true}
	members := make(map[string]membership, len(state))
	for id, row := range state {
		if row != nil {
			owner := row.Descriptor.ChildSessionID
			owners[owner] = true
			members[owner] = membership{parent: DelegateOwner(state, row), admission: admissionOf(id)}
		}
	}
	established := func(owner string) *JobIndex {
		if source := index.Jobs[owner]; source != nil && source.Established {
			return source
		}
		return nil
	}
	// Only a source opened before the branch was admitted can establish
	// that the whole descendant journal is new. Keep climbing past sources
	// opened later, bounding the walk even for cyclic persisted ancestry.
	found := make(map[string]uint64)
	for owner := range members {
		if established(owner) != nil {
			continue
		}
		current := owner
		for range members {
			member, ok := members[current]
			if !ok {
				break
			}
			if source := established(member.parent); source != nil && member.admission > source.Admission {
				found[owner] = source.Admission
				break
			}
			current = member.parent
		}
	}
	return owners, found
}

// A fresh scan has already reserved its events. A resumed fold charges only
// the pending events it visits in this request.
func (index *JobIndex) Fold(ctx context.Context, owner string, version uint64, budget *int, reserved bool, watchHistoryCap int) (bool, error) {
	for index.pendingPosition < len(index.Pending) {
		i := index.pendingPosition
		event := index.Pending[i]
		if !reserved {
			if *budget == 0 {
				return false, nil
			}
			*budget--
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		jobstore.Apply(index.Jobs, index.Watches, event)
		if event.Kind == jobstore.EventJobStarted {
			key := "job:" + event.JobID
			if _, exists := index.creationOffsets[key]; !exists {
				index.creationOffsets[key] = index.pendingEnds[i]
				at := event.TS
				if event.StartedAt != nil {
					at = *event.StartedAt
				}
				creationKey := CreationKey(at, event.JobID)
				creationKey.SourceSessionID = owner
				index.jobKeys = InsertKey(index.jobKeys, creationKey)
			}
		}
		if event.Kind == jobstore.EventWatchRegistered && index.Watches[event.WatchID] != nil {
			key := "watch:" + event.WatchID
			if _, exists := index.creationOffsets[key]; !exists {
				index.creationOffsets[key] = index.pendingEnds[i]
				index.Created[event.WatchID] = event.TS
				creationKey := CreationKey(event.TS, event.WatchID)
				creationKey.SourceSessionID = owner
				index.watchKeys = InsertKey(index.watchKeys, creationKey)
			}
			index.Configs[event.WatchID] = event.Watch.Config
		}
		if event.Kind == jobstore.EventWatchCleared {
			if record := index.Watches[event.WatchID]; record != nil && !record.Active {
				index.Ended = slices.DeleteFunc(index.Ended, func(id string) bool { return id == event.WatchID })
				index.Ended = append(index.Ended, event.WatchID)
				if len(index.Ended) > watchHistoryCap {
					index.Ended = index.Ended[len(index.Ended)-watchHistoryCap:]
				}
			}
		}
		if send := event.WatchSend; event.Kind == jobstore.EventWatchSendDelivered && send != nil && !send.EndNotice {
			identity := send.DeliveryID
			if identity == "" {
				identity = send.Key.WatchID + ":" + send.CreatedAt.Format(time.RFC3339Nano)
			}
			if !index.delivered[identity] {
				index.delivered[identity] = true
				id := send.Key.WatchID
				index.DeliveryCounts[id]++
				ring := index.DeliveryTimes[id]
				ring = append(ring, event.TS.UTC().Format(time.RFC3339Nano))
				if len(ring) > 16 {
					ring = ring[len(ring)-16:]
				}
				index.DeliveryTimes[id] = ring
			}
		}
		index.pendingPosition++
	}

	index.Complete = index.pendingComplete
	index.Established = index.Established || index.Complete
	index.Version = version
	index.Pending = nil
	index.pendingEnds = nil
	index.pendingPosition = 0
	return index.Complete, nil
}

func (root *Index) AcceptJobPage(path string, index *JobIndex, cursor jobstore.PageCursor, events []jobstore.Event, complete bool) error {
	// A failed fingerprint capture must leave the accepted scanner/fold boundary intact.
	if err := root.captureTail(path, &index.Source, cursor.Journal.Offset); err != nil {
		return err
	}
	index.Cursor = cursor
	index.Complete = false
	index.Pending = events
	index.pendingEnds = cursor.EventEnds
	index.pendingComplete = complete
	index.pendingPosition = 0
	return nil
}

func (index *Index) FoldDelegates(ctx context.Context, budget *int, reserved bool) (bool, error) {
	for index.delegatePendingPosition < len(index.DelegatePending) {
		i := index.delegatePendingPosition
		event := index.DelegatePending[i]
		if !reserved {
			if *budget == 0 {
				return false, nil
			}
			*budget--
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if event.Seq != index.delegateSequence+1 {
			return false, appwire.Unavailable("retained delegate sequence invalid")
		}
		if err := delegatestore.Apply(index.Delegates, event); err != nil {
			return false, appwire.Unavailable("retained delegate journal invalid")
		}
		if event.Created != nil {
			index.DelegateOffsets[event.DelegateID] = index.delegatePendingEnds[i]
			index.DelegateKeys = InsertKey(index.DelegateKeys, CreationKey(event.TS, event.DelegateID))
		}
		index.delegatePendingPosition++
		index.delegateSequence++
	}

	index.DelegateComplete = index.delegatePendingComplete
	index.DelegatePending = nil
	index.delegatePendingEnds = nil
	index.delegatePendingPosition = 0
	return index.DelegateComplete, nil
}

func (index *Index) AcceptDelegatePage(path string, cursor delegatestore.PageCursor, events []delegatestore.Event, complete bool) error {
	// Capture the candidate fingerprint before accepting its cursor and buffered events.
	if err := index.captureTail(path, &index.DelegateSource, cursor.Journal.Offset); err != nil {
		return err
	}
	index.DelegateCursor = cursor
	index.DelegateComplete = false
	index.DelegatePending = events
	index.delegatePendingEnds = cursor.EventEnds
	index.delegatePendingPosition = 0
	index.delegatePendingComplete = complete
	return nil
}
