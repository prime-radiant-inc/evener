package appserver

import (
	"sync"

	"primeradiant.com/evener/appwire"
)

type SequencedNotification struct {
	Seq          uint64               `json:"seq"`
	ThreadID     string               `json:"threadId,omitempty"`
	Notification appwire.Notification `json:"notification"`
}

type Notifier struct {
	mu      sync.RWMutex
	nextSeq uint64
	limit   int
	history []SequencedNotification
	head    int
}

func NewNotifier(limit int) *Notifier {
	if limit <= 0 {
		limit = 1000
	}
	return &Notifier{limit: limit}
}

// Callers must route the returned record under the same projectionMu hold
// that allocated it (return it from a CommitProjection commit closure).
// Broadcast's routedSeq high-water mark assumes every allocated sequence is
// already routed; one dropped before routing would let a later Broadcast
// land at or below an already-issued cut.
func (n *Notifier) Record(threadID, method string, params any) SequencedNotification {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.nextSeq++
	msg := appwire.NotificationMessage(method, params)
	record := SequencedNotification{
		Seq:          n.nextSeq,
		ThreadID:     threadID,
		Notification: *msg.Notification,
	}
	if len(n.history) < n.limit {
		if len(n.history) == cap(n.history) {
			nextCap := min(max(1, cap(n.history)*2), n.limit)
			grown := make([]SequencedNotification, len(n.history), nextCap)
			copy(grown, n.history)
			n.history = grown
		}
		n.history = append(n.history, record)
	} else {
		// Overwriting the oldest ring slot immediately drops references to the
		// evicted notification payload while keeping capacity bounded at limit.
		n.history[n.head] = record
		n.head = (n.head + 1) % n.limit
	}
	return record
}

func (n *Notifier) CurrentSequence() uint64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.nextSeq
}

func (n *Notifier) ReplayAfter(cursor uint64, threadID string) []SequencedNotification {
	n.mu.RLock()
	defer n.mu.RUnlock()
	out := make([]SequencedNotification, 0, len(n.history))
	for i := range len(n.history) {
		record := n.history[(n.head+i)%len(n.history)]
		if record.Seq <= cursor {
			continue
		}
		if threadID != "" && record.ThreadID != threadID {
			continue
		}
		out = append(out, record)
	}
	return out
}
