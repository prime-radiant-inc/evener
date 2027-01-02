// Package retirement checks live and durable work that can block session retirement.
package retirement

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
)

// JobObservation captures the manager's live counters separately from its
// journal. Busy means the counters could not be read without waiting.
type JobObservation struct {
	Dir          string
	Running      bool
	WatchPending bool
	Busy         bool
	// A non-nil list belongs to a parent-driven child. Only the next explicit
	// run can deliver its completion notices, even while it remains resident.
	ChildCompletions []delivery.AwaitedNotificationKey
}

func (jobs JobObservation) liveBlockers(sessionID string, reportUnreadable bool) []Blocker {
	var blockers []Blocker
	if jobs.Running || (reportUnreadable && jobs.Busy) {
		blockers = append(blockers, Blocker{Category: "job", SessionID: sessionID})
	}
	if jobs.WatchPending {
		blockers = append(blockers, Blocker{Category: "watch", SessionID: sessionID})
	}
	return blockers
}

// Evidence always checks the required journal. A pending notification can
// survive only on disk, absent from the live inbox.
func (jobs JobObservation) Evidence(sessionID string) ([]Blocker, error) {
	blockers := jobs.liveBlockers(sessionID, true)
	events, err := readJobJournal(filepath.Join(jobs.Dir, "jobs.jsonl"), 0)
	if err != nil {
		return append(blockers, Blocker{Category: "unsupported", SessionID: sessionID}), err
	}
	if jobs.ChildCompletions != nil {
		records := jobstore.Fold(events)
		for _, key := range jobs.ChildCompletions {
			record := records[key.JobID]
			if record != nil && record.TerminalGen == key.TerminalGen {
				if rearm, _ := job.RearmTerminalNotification(record, sessionID); rearm {
					continue
				}
			}
			return append(blockers, Blocker{Category: "notification", SessionID: sessionID}), nil
		}
	} else if hasPendingNotification(events, sessionID) {
		blockers = append(blockers, Blocker{Category: "notification", SessionID: sessionID})
	}
	return blockers, nil
}

// NonBlockingEvidence skips the journal once the wait pre-check has positive
// evidence. Diagnostics include every source and a job caution for busy counters.
func (jobs JobObservation) NonBlockingEvidence(sessionID string, diagnostic bool) []Blocker {
	blockers := jobs.liveBlockers(sessionID, diagnostic)
	if (diagnostic || len(blockers) == 0) && boundedPendingNotification(jobs.Dir, sessionID) {
		blockers = append(blockers, Blocker{Category: "notification", SessionID: sessionID})
	}
	return blockers
}

const boundedJournalMaxBytes = 4 << 20

// boundedPendingNotification supplies positive evidence for the manual
// retirement wait pre-check without taking the store lock. Unreadable or
// oversized journals leave the wait in place. The full check still decides.
func boundedPendingNotification(dir, sessionID string) bool {
	if dir == "" {
		return false
	}
	events, err := readJobJournal(filepath.Join(dir, "jobs.jsonl"), boundedJournalMaxBytes)
	return err == nil && hasPendingNotification(events, sessionID)
}

func hasPendingNotification(events []jobstore.Event, sessionID string) bool {
	for _, record := range jobstore.Fold(events) {
		if record.OwnerSessionID == sessionID && record.NotifyState == jobstore.NotifyPending {
			return true
		}
	}
	return false
}

// readJobJournal requires a complete, unchanged journal. Store.Load repairs
// partial tails, so evidence must use the read-only decoder instead. A zero
// maxBytes requests the full scan, including the checks on an empty journal.
func readJobJournal(path string, maxBytes int64) ([]jobstore.Event, error) {
	before, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("retirement job evidence: %w", err)
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("retirement job evidence is not a regular journal")
	}
	if maxBytes > 0 {
		if before.Size() > maxBytes {
			return nil, jobstore.ErrScanLimitExceeded
		}
		if before.Size() == 0 {
			return nil, nil
		}
	}
	// The scanner checks MaxBytes after decoding each line. Bound the line
	// too, so a concurrent append cannot force an unbounded allocation.
	events, offset, err := jobstore.ScanEventsFrom(context.Background(), path, 0, jobstore.ScanLimits{
		MaxBytes:     maxBytes,
		MaxLineBytes: maxBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("retirement job evidence: %w", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("retirement job evidence: %w", err)
	}
	if !filecheck.JournalUnchangedAtEOF(before, after, offset) {
		return nil, errors.New("retirement job evidence is incomplete or changed during collection")
	}
	return events, nil
}

// A cold member that never materialized a job manager can lack a journal.
// The manager creates the jobs output directory alongside the journal, so
// a surviving output directory makes a missing journal lost evidence.
func coldJobJournal(dir string) ([]jobstore.Event, error) {
	path := filepath.Join(dir, "jobs.jsonl")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if _, outputErr := os.Stat(filepath.Join(dir, "jobs")); errors.Is(outputErr, os.ErrNotExist) {
			return nil, nil
		}
	}
	return readJobJournal(path, 0)
}

// Blocker identifies one obligation or unreadable source of a live or cold member.
type Blocker struct {
	Category   string
	SessionID  string
	DelegateID string
}

// ColdEvidence checks what restore would resurrect for one already-enumerated
// member without opening a runtime or an append-capable store.
func ColdEvidence(stateDir, sessionID, delegateID string) ([]Blocker, error) {
	unsupported := Blocker{Category: "unsupported", SessionID: sessionID, DelegateID: delegateID}
	events, err := coldJobJournal(schema.SessionWorkDir(stateDir, sessionID))
	if err != nil {
		return []Blocker{unsupported}, err
	}
	var blockers []Blocker
	for _, record := range jobstore.Fold(events) {
		if record.OwnerSessionID != "" && record.OwnerSessionID != sessionID {
			continue
		}
		if !record.Status.IsTerminal() {
			blockers = append(blockers, Blocker{Category: "job", SessionID: sessionID, DelegateID: delegateID})
			continue
		}
		if record.NotifyState == jobstore.NotifyPending {
			blockers = append(blockers, Blocker{Category: "notification", SessionID: sessionID, DelegateID: delegateID})
		}
	}
	watchPending := len(jobstore.FoldWatchSends(events).Pending) != 0
	for _, watch := range jobstore.FoldWatches(events) {
		if !watch.Active || watch.OwnerSessionID != "" && watch.OwnerSessionID != sessionID {
			continue
		}
		// A released delegate has no event source or timer goroutine. Restore
		// ends these registrations rather than rearming them. Any unsettled
		// send still blocks independently of the registration that produced it.
		if watch.StableReceiver && watch.SourceDelegateID == delegateID && delegateID != "" {
			continue
		}
		if watch.Source == "self" && !watch.OneShotDeadline.IsZero() && !time.Now().Before(watch.OneShotDeadline) {
			continue
		}
		watchPending = true
		break
	}
	if watchPending {
		blockers = append(blockers, Blocker{Category: "watch", SessionID: sessionID, DelegateID: delegateID})
	}
	// Restore also needs the primary mutation and task stores. Their readers
	// accept absent snapshots and report corrupt ones without repairing them.
	if _, err := mutationstore.Load(afero.NewOsFs(), stateDir, sessionID); err != nil {
		return append(blockers, unsupported), fmt.Errorf("retirement cold evidence: client mutation snapshot: %w", err)
	}
	if err := task.NewTaskStore(stateDir, sessionID).Load(); err != nil {
		return append(blockers, unsupported), fmt.Errorf("retirement cold evidence: task store: %w", err)
	}
	return blockers, nil
}
