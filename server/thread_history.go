package server

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appoverlay"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/invariant"
	"primeradiant.com/evener/llm/registry"
)

// The test seams below are package-level and read by the projection
// goroutine without synchronization: tests that set them must not run in
// parallel.

// threadHistoryPublishHook, when set, runs just before each history/updated
// publish; an error it returns fails that publish. Test seam only; nil in
// production.
var threadHistoryPublishHook func(threadID string) error

// threadHistoryRebuildHook, when set, runs just before each rebuild attempt,
// after the attempt captured its boundary; an error it returns fails that
// attempt. Test seam only; nil in production.
var threadHistoryRebuildHook func(threadID string) error

// threadHistoryPublishedHook, when set, runs after each projection or
// recovery that advanced what clients hold history through, with the new
// length. Test seam only; unset in production. It is atomic, unlike the
// seams above, because tests install it while histories of servers they
// share a package with may still be projecting.
var threadHistoryPublishedHook atomic.Pointer[func(threadID string, length int64)]

// threadHistoryFillGapHook, when set, runs inside fillOverlayGap's loop once
// per iteration, after that iteration's read has been applied to the overlay
// but before the loop decides whether the gap closed. It lets a test land a
// deterministic "another overflow landed during replay" without a real race:
// the loop's own re-check of gapEndLocked sees whatever the hook just did.
// Test seam only; nil in production.
var threadHistoryFillGapHook func(threadID string)

// threadHistoryMaxRebuilds is how many rebuilds in a row may fail, or be
// overrun by a queue overflow before they catch up, before the thread's
// history enters its failed state (spec: "If the rebuild itself fails three
// times in a row").
const threadHistoryMaxRebuilds = 3

// threadHistoryMaxQueuedBytes bounds one thread's projection queue: the
// summed Record.Length of the entries it holds (spec: "bounded to 4 MB of
// queued entries per thread").
const threadHistoryMaxQueuedBytes = 4 << 20

// errIncarnationRotated reports an index another handle rebuilt under a new
// incarnation: the history clients merged no longer describes it.
var errIncarnationRotated = errors.New("transcript index incarnation changed")

// errOverrunByOverflow reports a rebuild the projection queue overflowed
// before it finished: its boundary no longer covers the dropped entries.
var errOverrunByOverflow = errors.New("the projection queue overflowed during the rebuild")

// errThreadHistoryClosed refuses a read that starts after its history began
// closing: the thread is no longer served here.
var errThreadHistoryClosed = appwire.SessionUnavailable("thread history is closed")

// threadHistoryConfig is what one thread's history projection needs.
type threadHistoryConfig struct {
	threadID, ref, path string
	cache               *transcriptindex.Cache
	overlay             *appoverlay.Overlay
	publish             func(appwire.HistoryUpdatedParams) error // commits one history/updated
	resync              func(epoch uint64)                       // commits one evener/thread/resync
	// cost prices a turn's usage at the model its entries recorded; nil
	// reports usage without cost.
	cost func(model string) *registry.Cost
	// recordedLength seeds recordedLength and published: the length already
	// recorded before any entry reaches this history's hook (a
	// transcript.Writer's in-memory RecordedLength(), never a stat). Zero
	// for a history whose hook is wired from the start, matching the
	// existing behavior where the first hooked entry sets published.
	recordedLength int64
	// epoch is the resync epoch the history starts at.
	epoch uint64
	// bootGeneration is the daemon's boot generation, stamped on every
	// history/updated.
	bootGeneration string
	// previous, when set, is the thread's history before this one, which the
	// new one continues.
	previous *retiredHistory
	// onClosed, when set, runs once, the first time a close of the history
	// finishes: its registry waits on it before closing the shared cache.
	onClosed func()
	// maxQueuedBytes bounds the projection queue; 0 is
	// threadHistoryMaxQueuedBytes.
	maxQueuedBytes int64
	publication    *historyPublication
}

// retiredHistory is where a detached history left its thread, for the thread's
// next history to continue.
type retiredHistory struct {
	// epoch is the resync epoch it ended at. The next history starts there, so
	// a thread's epochs never go backwards within this boot generation (one
	// per process; a thread/clear replaces the served root, whose new session
	// is another thread).
	epoch uint64
	// done closes once it has announced its last entry. The next history
	// announces nothing before that, so one history at a time speaks for a
	// thread, in order.
	done <-chan struct{}
	// published is the length it published history through, set when done
	// closes. Entries recorded between two histories reach no hook, so the
	// next one publishes everything past this length.
	published int64
}

// threadHistory is one thread's history projection. The transcript's
// recorded-entry hook hands it each recorded entry, in ordinal order, while
// the append lock is held; the history queues it and wakes its projection
// goroutine, which projects by extending the transcript index to the recorded
// length and publishes what changed as history/updated. It holds no history.
//
// Lock order: serial (the thread's projection serialization, held by the
// goroutine's steps and by a read recovering a failed thread) is outermost,
// then the transcript's append lock, then mu, the queue's mutex, a leaf. The
// hook takes only mu. A rebuild captures its boundary by taking the append
// lock and then mu (transcript.AtRecordedBoundary), so the boundary and the
// queue are one snapshot. Nothing takes serial under the append lock or the
// append lock while holding mu, and neither mu nor applyMu is held across
// I/O; serial is held across the projection's own index reads.
//
// The queue holds the entries the overlay has not yet applied (overlay
// coverage never runs under the append lock): the goroutine, every read
// (after taking its recorded length) and the event path (before
// overlay.Event) first apply what is queued, in ordinal order, under applyMu.
// Projection itself needs only lengths, so a queue that overflows its bound
// is dropped: the thread is marked for resync, and the goroutine rebuilds
// through a new boundary and replays the dropped entries into the overlay
// from the file (the overlay gap).
type threadHistory struct {
	threadID, ref, path string
	cache               *transcriptindex.Cache
	overlay             *appoverlay.Overlay
	publish             func(appwire.HistoryUpdatedParams) error
	resync              func(epoch uint64)
	cost                func(model string) *registry.Cost
	bootGeneration      string
	maxQueuedBytes      int64

	// The publication and projection queue share one owner leaf mutex.
	*historyPublication
	// queue is the recorded entries the overlay has not applied, in ordinal
	// order, and queuedBytes their summed length.
	queue       []transcript.Record
	queuedBytes int64
	// recordedLength is the latest recorded length the hook saw, 0 before
	// any, and ordinal the entry ordinal that ended there (hooked reports
	// whether there is one). The goroutine projects up to recordedLength.
	recordedLength int64
	ordinal        uint64
	hooked         bool
	// published is the length clients hold history through: at first where the
	// thread's previous history stopped or, without one, what was recorded
	// before this history or the first hooked entry's offset (reads cover
	// everything before it). Each projection advances it.
	published int64
	following []followingPublication
	epoch     uint64
	failed    *transcriptindex.EntryError
	// overflowed reports a queue dropped since the goroutine last captured a
	// boundary: the thread resyncs.
	overflowed bool
	// gap is the first entry the overlay has not applied that the queue no
	// longer holds: the overlay misses every entry from it up to the queue's
	// head (or the recorded length). Only a recovery closes it.
	gap    *overlayGap
	closed bool
	// left is what the registry keeps of this history once it is retired.
	left *retiredHistory
	// recovering reports a failed thread a read is rebuilding: it stays
	// failed (so concurrent reads wait on serial for the outcome), while the
	// hook queues again so nothing after the rebuild's boundary is lost.
	recovering bool

	// serial is the thread's projection serialization: the goroutine holds it
	// for each step, and a read that recovers a failed thread for its
	// rebuild. It is the outermost lock of the history (see threadHistory).
	serial sync.Mutex

	// applyMu serializes applying queued entries to the overlay, so they
	// apply in ordinal order. It is never taken under the append lock.
	applyMu sync.Mutex

	// incarnation is the index incarnation published history belongs to;
	// only the projection goroutine touches it.
	incarnation string

	wake      chan struct{} // 1-buffered
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once

	// reads counts the reads in flight, which close waits for: a read's
	// index writes (an open building it, a catch-up) then land before close
	// returns, never after (#4013). A read is admitted under mu only while
	// stop is open, and close closes stop under mu, so no read is added
	// once close begins waiting.
	reads sync.WaitGroup

	// onClosed runs once, after the first close finishes.
	onClosed func()
}

// overlayGap names an entry by its ordinal and offset.
type overlayGap struct {
	ordinal uint64
	offset  int64
}

// threadHistoryRequireBootGeneration makes a history created without a boot
// generation panic, so a caller that forgot one fails loudly instead of
// publishing "bootGeneration":"". The server's tests set it; fuzz builds
// check the same invariant.
var threadHistoryRequireBootGeneration bool

func newThreadHistory(cfg threadHistoryConfig) *threadHistory {
	invariant.Hold(cfg.bootGeneration != "", "thread history %s created with no boot generation", cfg.threadID)
	if threadHistoryRequireBootGeneration && cfg.bootGeneration == "" {
		panic(fmt.Sprintf("thread history %s created with no boot generation", cfg.threadID))
	}
	maxQueuedBytes := cfg.maxQueuedBytes
	if maxQueuedBytes == 0 {
		maxQueuedBytes = threadHistoryMaxQueuedBytes
	}
	publication := cfg.publication
	if publication == nil {
		publication = &historyPublication{}
	}
	h := &threadHistory{
		historyPublication: publication,
		threadID:           cfg.threadID,
		ref:                cfg.ref,
		path:               cfg.path,
		cache:              cfg.cache,
		overlay:            cfg.overlay,
		publish:            cfg.publish,
		resync:             cfg.resync,
		cost:               cfg.cost,
		bootGeneration:     cfg.bootGeneration,
		onClosed:           cfg.onClosed,
		maxQueuedBytes:     maxQueuedBytes,
		recordedLength:     cfg.recordedLength,
		published:          cfg.recordedLength,
		epoch:              cfg.epoch,
		wake:               make(chan struct{}, 1),
		stop:               make(chan struct{}),
		done:               make(chan struct{}),
	}
	publication.mu.Lock()
	publication.history = h
	if publication.paired {
		h.recordedLength = max(h.recordedLength, publication.completeLength)
		h.published = publication.completeLength
	}
	if cfg.previous != nil {
		h.epoch = max(h.epoch, cfg.previous.epoch)
		h.published = 0 // until run knows where the previous history stopped
	}
	publication.mu.Unlock()
	go h.run(cfg.previous)
	return h
}

// recorded is the append hook: it runs under the transcript append lock, so
// it takes only the queue's mutex, never blocks and does no I/O. A failed or
// closed history takes nothing.
func (h *threadHistory) recorded(rec transcript.Record) {
	if !rec.Recorded {
		return
	}
	h.mu.Lock()
	if h.paired && !h.closed {
		h.stageLocked(rec)
	}
	if (h.failed != nil && !h.recovering) || h.closed {
		if h.paired && !h.closed {
			h.recordedLength, h.ordinal, h.hooked = rec.Offset+rec.Length, rec.Ordinal, true
		}
		h.mu.Unlock()
		return
	}
	if h.recordedLength == 0 {
		h.published = rec.Offset
	}
	if len(h.queue) > 0 && h.queuedBytes+rec.Length > h.maxQueuedBytes {
		h.dropQueueLocked()
		h.overflowed = true
	} else {
		h.queue = append(h.queue, rec)
		h.queuedBytes += rec.Length
	}
	h.recordedLength, h.ordinal, h.hooked = rec.Offset+rec.Length, rec.Ordinal, true
	h.mu.Unlock()
	h.wakeUp()
}

func (h *threadHistory) wakeUp() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// dropQueueLocked empties the queue, opening the overlay gap at its head (or
// at the next entry) unless one is already open. Callers hold mu.
func (h *threadHistory) dropQueueLocked() {
	if h.gap == nil {
		switch {
		case len(h.queue) > 0:
			h.gap = &overlayGap{ordinal: h.queue[0].Ordinal, offset: h.queue[0].Offset}
		case h.hooked:
			h.gap = &overlayGap{ordinal: h.ordinal + 1, offset: h.recordedLength}
		}
	}
	h.queue, h.queuedBytes = nil, 0
}

// gapEndLocked is where the overlay gap ends: the queue's head, or the
// recorded length. Callers hold mu.
func (h *threadHistory) gapEndLocked() int64 {
	if len(h.queue) > 0 {
		return h.queue[0].Offset
	}
	return h.recordedLength
}

// applyQueued applies to the overlay, in ordinal order, every queued entry
// that ends at or before through. While the overlay gap is open nothing
// applies: the entries in it come first, and only the goroutine replays them.
func (h *threadHistory) applyQueued(through int64) {
	h.applyMu.Lock()
	defer h.applyMu.Unlock()
	h.mu.Lock()
	if h.paired {
		through = min(through, h.completeLength)
	}
	if h.gap != nil {
		h.mu.Unlock()
		return
	}
	n := 0
	for n < len(h.queue) && h.queue[n].Offset+h.queue[n].Length <= through {
		h.queuedBytes -= h.queue[n].Length
		n++
	}
	batch := slices.Clone(h.queue[:n])
	h.queue = slices.Delete(h.queue, 0, n)
	h.mu.Unlock()
	for _, rec := range batch {
		h.overlay.Recorded(rec)
	}
}

// overlayEvent applies one session event to the overlay, after every entry
// recorded before it.
func (h *threadHistory) overlayEvent(ev events.SessionEvent) []appoverlay.Change {
	h.applyQueued(math.MaxInt64)
	return h.overlay.Event(ev)
}

// followingPublication is a frame that takes something off a client's screen
// which the history published through that length puts back as recorded.
type followingPublication struct {
	through int64
	publish func()
}

// publishAfter holds publish until history is published through that length:
// a round's end removes the client's preview, so history has to replace it
// first. It never waits for the index, since callers can hold the server's
// projection commit. It reports false when there is nothing to wait for.
func (h *threadHistory) publishAfter(through int64, publish func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.publishAfterLocked(through, publish)
}

// publishAfterRecorded is publishAfter through every entry recorded so far.
func (h *threadHistory) publishAfterRecorded(publish func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.publishAfterLocked(h.recordedLength, publish)
}

func (h *threadHistory) publishAfterLocked(through int64, publish func()) bool {
	if through <= h.published || h.closed || h.failed != nil {
		return false
	}
	at := len(h.following)
	for at > 0 && h.following[at-1].through > through {
		at--
	}
	h.following = slices.Insert(h.following, at, followingPublication{through, publish})
	return true
}

// The projection owns serial. following is ordered by length, and one can be
// added while the publisher has released mu to commit another.
func (h *threadHistory) advancePublishedLocked(length int64) {
	for len(h.following) > 0 && h.following[0].through <= length {
		next := h.following[0]
		h.following[0] = followingPublication{}
		h.following = h.following[1:]
		if len(h.following) == 0 {
			h.following = nil
		}
		h.mu.Unlock()
		next.publish()
		h.mu.Lock()
	}
	h.published = length
}

// RecordedLength is the length reads project to: the hook's latest, or the
// file's size when no entry was recorded in this process.
func (h *threadHistory) RecordedLength() (int64, error) {
	h.mu.Lock()
	recorded := h.readableLengthLocked()
	paired := h.paired
	h.mu.Unlock()
	if paired || recorded > 0 {
		return recorded, nil
	}
	info, err := transcript.StatHistory(h.path)
	if err != nil {
		return 0, fmt.Errorf("stat transcript: %w", err)
	}
	return info.Size(), nil
}

// Epoch is the thread's resync epoch.
func (h *threadHistory) Epoch() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.epoch
}

// Failed is non-nil once the thread's history has failed: it names the entry
// ordinal that fails to project.
func (h *threadHistory) Failed() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failed == nil {
		return nil
	}
	return h.failed
}

// recoverForRead is a read's attempt to recover a failed thread, inside the
// thread's projection serialization and outside the read's cut: a rebuild
// through a boundary, first (restarted if a queue overflow overruns it).
// The thread stays failed until the outcome is known, so a concurrent read
// waits for it on serial. On success the thread is no longer failed, its
// epoch is bumped and exactly one resync goes out, unless the history was
// retired meanwhile. On failure the thread stays failed, nothing is pushed,
// and the read gets appwire.TranscriptHistoryFailed. A thread that is not
// failed returns nil at once.
func (h *threadHistory) recoverForRead() error {
	h.mu.Lock()
	failed := h.failed
	h.mu.Unlock()
	if failed == nil {
		return nil
	}
	h.serial.Lock()
	defer h.serial.Unlock()
	h.mu.Lock()
	failed, closed := h.failed, h.closed
	h.mu.Unlock()
	switch {
	case failed == nil:
		return nil // another read recovered it meanwhile
	case closed:
		return appwire.TranscriptHistoryFailed(failed.Ordinal)
	}
	h.mu.Lock()
	h.recovering = true
	h.mu.Unlock()
	// A queue overflow during the rebuild restarts it through a new
	// boundary, up to threadHistoryMaxRebuilds, as the goroutine's recovery
	// does; any other failure ends the attempt.
	var err error
	for attempt := range threadHistoryMaxRebuilds {
		if attempt > 0 && (h.stopping() || h.retired()) {
			break
		}
		if err = h.rebuildThroughBoundary(); err == nil || !errors.Is(err, errOverrunByOverflow) {
			break
		}
	}
	h.mu.Lock()
	h.recovering = false
	if err != nil {
		// Still failed: what the hook queued meanwhile goes too.
		h.dropQueueLocked()
		h.overflowed = false
		h.mu.Unlock()
		return appwire.TranscriptHistoryFailed(failed.Ordinal)
	}
	h.failed = nil
	if h.closed {
		// Retired while rebuilding: its epoch is final (see recover). The
		// data is still good for this read.
		h.mu.Unlock()
		return nil
	}
	h.epoch++
	epoch := h.epoch
	h.mu.Unlock()
	h.resync(epoch)
	h.wakeUp()
	return nil
}

// retire stops the history taking entries and starting a recovery, so its
// epoch is final, and returns where it leaves the thread. A retired history
// still publishes what it has when it closes.
func (h *threadHistory) retire() *retiredHistory {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	h.left = &retiredHistory{epoch: h.epoch, done: h.done}
	return h.left
}

// retired reports whether the history was retired (or closed).
func (h *threadHistory) retired() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// close publishes every entry recorded so far, then stops the projection
// goroutine and waits for it, refuses new reads and waits for those in
// flight. Idempotent: a later or concurrent call returns once the first has
// finished.
func (h *threadHistory) close() {
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		close(h.stop)
		h.mu.Unlock()
		<-h.done
		h.reads.Wait()
		if h.onClosed != nil {
			h.onClosed()
		}
	})
}

// beginRead admits a read, refusing it once close has begun. The caller
// calls h.reads.Done when the read is done.
func (h *threadHistory) beginRead() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopping() {
		return errThreadHistoryClosed
	}
	h.reads.Add(1)
	return nil
}

// run projects each wake's recorded entries until close. It continues previous,
// if there is one, once that has closed. A closing history first projects what
// is recorded (finish).
func (h *threadHistory) run(previous *retiredHistory) {
	defer close(h.done)
	if previous != nil {
		<-previous.done
		h.serial.Lock()
		h.mu.Lock()
		h.advancePublishedLocked(previous.published)
		h.mu.Unlock()
		h.serial.Unlock()
		h.wakeUp()
	}
	healthy := true
	for {
		select {
		case <-h.stop:
			h.finish(healthy)
			return
		case <-h.wake:
		}
		// A wake and a close may both be ready; close wins.
		if h.stopping() {
			h.finish(healthy)
			return
		}
		h.serial.Lock()
		healthy = h.step()
		h.serial.Unlock()
	}
}

// step applies the queue to the overlay and projects what was recorded,
// recovering when that fails or the queue overflowed. It reports whether the
// projection is healthy: caught up to a boundary, not failed, not aborted.
func (h *threadHistory) step() bool {
	if err := h.fillOverlayGap(); err != nil {
		return h.recover()
	}
	h.applyQueued(math.MaxInt64)
	h.mu.Lock()
	failed, overflowed := h.failed != nil, h.overflowed
	target, published, epoch := h.readableLengthLocked(), h.published, h.epoch
	h.mu.Unlock()
	switch {
	case failed:
		return false // a read recovers it (recoverForRead)
	case overflowed:
		return h.recover()
	case target <= published:
		return true
	}
	if err := h.project(target, published, epoch); err != nil {
		return h.recover()
	}
	return true
}

// finish is a closing history's last projection: every entry recorded up to
// the recorded length is published before the goroutine stops. A history
// that is failed, resyncing or was stopped mid-recovery publishes nothing
// more; its clients re-read. Either way the thread's next history learns where
// this one stopped.
func (h *threadHistory) finish(healthy bool) {
	h.serial.Lock()
	defer h.serial.Unlock()
	h.mu.Lock()
	target, published, epoch := h.readableLengthLocked(), h.published, h.epoch
	healthy = healthy && h.failed == nil && !h.overflowed
	h.mu.Unlock()
	if healthy && target > published {
		_ = h.project(target, published, epoch)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.left != nil {
		h.left.published = h.published
	}
}

// stopping reports whether close has been called.
func (h *threadHistory) stopping() bool {
	select {
	case <-h.stop:
		return true
	default:
		return false
	}
}

// project extends the index to target and publishes what changed past
// published.
func (h *threadHistory) project(target, published int64, epoch uint64) error {
	idx, err := h.cache.Acquire(h.path)
	if err != nil {
		return err
	}
	defer h.cache.Release(idx)
	if err := idx.CatchUpTo(target); err != nil {
		return err
	}
	var changes transcriptindex.Changes
	err = idx.ReadAt(target, func(snapshot *transcriptindex.Snapshot) error {
		var err error
		changes, err = snapshot.ChangedSince(published)
		return err
	})
	if err != nil {
		return err
	}
	// The first projection has no earlier publication to compare with and
	// adopts the index's incarnation. A client whose read came from an
	// incarnation rotated since sees the new one in the update's snapshot
	// identity and re-reads, as it does after a rebuild.
	if h.incarnation != "" && changes.Incarnation != h.incarnation {
		return errIncarnationRotated
	}
	h.incarnation = changes.Incarnation
	if len(changes.Items) > 0 || len(changes.Turns) > 0 {
		params := appwire.HistoryUpdatedParams{
			ThreadID:       h.threadID,
			Ref:            h.ref,
			BootGeneration: h.bootGeneration,
			Epoch:          epoch,
			Snapshot:       appwire.SnapshotIdentity{Incarnation: changes.Incarnation, Length: changes.Length},
			Turns:          changes.Turns,
			Items:          make([]appwire.ThreadItem, 0, len(changes.Items)),
		}
		for _, candidate := range changes.Items {
			params.Items = append(params.Items, candidate.Item)
		}
		if threadHistoryPublishHook != nil {
			if err := threadHistoryPublishHook(h.threadID); err != nil {
				return err
			}
		}
		if err := h.publish(params); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.advancePublishedLocked(changes.Length)
	h.mu.Unlock()
	if hook := threadHistoryPublishedHook.Load(); hook != nil {
		(*hook)(h.threadID, changes.Length)
	}
	return nil
}

// recover handles a failed projection or publish, an overflowed queue, or a
// failed thread a read found readable: it bumps the epoch, pushes a resync
// carrying it, and rebuilds. Each attempt captures a boundary under the
// append lock (every entry up to it was handed to the hook, every later one
// will be), rebuilds the index through exactly that boundary under a new
// incarnation, and replays into the overlay the entries a dropped queue took
// from it. Entries after the boundary project on later wakes, so none is
// published twice and none is skipped; a client that re-read before the
// rebuild finished receives updates under an incarnation it does not hold,
// and re-reads on that change.
//
// An attempt that fails, or that the queue overflows before it finishes
// (the boundary no longer covers what was dropped), is retried through a new
// boundary unless the history is closing. After threadHistoryMaxRebuilds in
// a row the history is failed: its queue is dropped, the hook stops
// queueing, and one more resync goes out. recover reports whether the
// projection caught up.
func (h *threadHistory) recover() bool {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return false
	}
	h.epoch++
	h.following = nil // The resync has clients read the thread again.
	epoch, ordinal := h.epoch, h.ordinal
	h.mu.Unlock()
	h.resync(epoch)
	var err error
	for attempt := range threadHistoryMaxRebuilds {
		if attempt > 0 && (h.stopping() || h.retired()) {
			return false
		}
		if err = h.rebuildThroughBoundary(); err == nil {
			return true
		}
	}
	var entryErr *transcriptindex.EntryError
	if !errors.As(err, &entryErr) {
		entryErr = &transcriptindex.EntryError{Ordinal: ordinal, Err: err}
	}
	h.mu.Lock()
	if h.closed {
		// Retired mid-recovery: its epoch is final, recorded by the registry
		// for the thread's next history, and must not move past it.
		h.mu.Unlock()
		return false
	}
	h.failed = entryErr
	h.following = nil
	h.dropQueueLocked()
	h.overflowed = false
	h.epoch++
	epoch = h.epoch
	h.mu.Unlock()
	h.resync(epoch)
	return false
}

// rebuildThroughBoundary is one recovery attempt.
func (h *threadHistory) rebuildThroughBoundary() error {
	boundary, err := h.captureBoundary()
	if err != nil {
		return err
	}
	if threadHistoryRebuildHook != nil {
		if err := threadHistoryRebuildHook(h.threadID); err != nil {
			return err
		}
	}
	if err := h.rebuild(boundary); err != nil {
		return err
	}
	if err := h.fillOverlayGap(); err != nil {
		return err
	}
	h.mu.Lock()
	overrun := h.overflowed
	if !overrun {
		h.advancePublishedLocked(boundary)
	}
	h.mu.Unlock()
	if overrun {
		return errOverrunByOverflow
	}
	if hook := threadHistoryPublishedHook.Load(); hook != nil {
		(*hook)(h.threadID, boundary)
	}
	return nil
}

// captureBoundary takes the rebuild's boundary, the recorded length, under
// the transcript's append lock, so it and the queue are one snapshot. It
// clears the overflow it covers and adopts the length: entries a failed
// history's hook passed over (before its read set recovering) lie in the
// overlay gap up to it. A transcript no writer in this process has open
// cannot grow, and its size is the boundary. With an open writer it also
// adopts the boundary's last ordinal, which no hook reported while the
// thread was failed.
func (h *threadHistory) captureBoundary() (int64, error) {
	h.mu.Lock()
	if h.paired {
		boundary := h.completeLength
		h.overflowed = false
		h.mu.Unlock()
		return boundary, nil
	}
	h.mu.Unlock()
	var boundary int64
	adopt := func(recordedLength int64) {
		boundary = recordedLength
		h.overflowed = false
		h.recordedLength = max(h.recordedLength, recordedLength)
	}
	found, err := transcript.AtRecordedBoundary(h.path, func(recordedLength int64, nextOrdinal uint64) {
		h.mu.Lock()
		defer h.mu.Unlock()
		adopt(recordedLength)
		if nextOrdinal > 0 {
			h.ordinal, h.hooked = nextOrdinal-1, true
		}
	})
	if err != nil {
		return 0, err
	}
	if !found {
		info, err := transcript.StatHistory(h.path)
		if err != nil {
			return 0, fmt.Errorf("stat transcript: %w", err)
		}
		h.mu.Lock()
		adopt(info.Size())
		h.mu.Unlock()
	}
	return boundary, nil
}

// rebuild rebuilds the index up to target under a new incarnation, which
// published history then belongs to.
func (h *threadHistory) rebuild(target int64) error {
	idx, err := h.cache.Acquire(h.path)
	if err != nil {
		return err
	}
	defer h.cache.Release(idx)
	if err := idx.RebuildAtLeast(target); err != nil {
		return err
	}
	changes, err := idx.ChangedSince(target)
	if err != nil {
		return err
	}
	h.incarnation = changes.Incarnation
	return nil
}

// fillOverlayGap replays into the overlay, from the file, the entries a
// dropped queue took from it, then closes the gap so queued entries apply
// again. The file is read with no lock held; the gap can only grow at its
// end meanwhile (another overflow), and the loop reads on to its new end.
func (h *threadHistory) fillOverlayGap() error {
	for {
		h.mu.Lock()
		gap, end := h.gap, h.gapEndLocked()
		if h.paired {
			end = min(end, h.completeLength)
		}
		h.mu.Unlock()
		if gap == nil || gap.offset > end {
			return nil
		}
		records, nextOrdinal, err := readRecordedEntries(h.path, *gap, end)
		if err != nil {
			return err
		}
		h.applyMu.Lock()
		for _, rec := range records {
			h.overlay.Recorded(rec)
		}
		if threadHistoryFillGapHook != nil {
			threadHistoryFillGapHook(h.threadID)
		}
		h.mu.Lock()
		closed := h.gapEndLocked() == end
		if closed {
			h.gap = nil
		} else {
			h.gap = &overlayGap{ordinal: nextOrdinal, offset: end}
		}
		atPublication := h.paired && end == h.completeLength
		h.mu.Unlock()
		h.applyMu.Unlock()
		if closed || atPublication {
			return nil
		}
	}
}

// readRecordedEntries reads the recorded entry lines from from up to end as
// records, numbering them from from's ordinal. A line that does not decode
// takes its ordinal and nothing else: the overlay has nothing to learn from
// it, and the index reports it. nextOrdinal is the ordinal one past the last
// line consumed (decoded or not) -- what a gap reopened after this read must
// resume numbering from, since len(records) alone undercounts by however many
// lines in the range failed to decode.
func readRecordedEntries(path string, from overlayGap, end int64) (records []transcript.Record, nextOrdinal uint64, err error) {
	if end <= from.offset {
		return nil, from.ordinal, nil
	}
	f, err := transcript.OpenHistory(path)
	if err != nil {
		return nil, from.ordinal, fmt.Errorf("open transcript: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only
	reader := bufio.NewReaderSize(io.NewSectionReader(f, from.offset, end-from.offset), 64<<10)
	offset, ordinal := from.offset, from.ordinal
	for {
		line, complete, n, lineErr := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if lineErr != nil {
			return nil, ordinal, fmt.Errorf("read transcript: %w", lineErr)
		}
		if !complete {
			return records, ordinal, nil
		}
		start := offset
		offset += n
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if entry, decodeErr := transcript.DecodeEntry(trimmed); decodeErr == nil {
			records = append(records, transcript.Record{Recorded: true, Ordinal: ordinal, Seq: entry.Seq, Offset: start, Length: n, Turn: entry.Turn})
		}
		ordinal++
	}
}
