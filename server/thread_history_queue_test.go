package server

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// smallQueueBytes is the queue bound these tests give a harness, so a few
// entries overflow it.
const smallQueueBytes = 1 << 10

// padded is a user input about a quarter of smallQueueBytes long, so five of
// them overflow the queue.
func padded(text string) string {
	return text + " " + strings.Repeat("x", smallQueueBytes/4)
}

// parkedPublishes parks the projection goroutine in its n'th publish (1-based)
// until release is called; parked is closed once it is there.
type parkedPublishes struct {
	parked  chan struct{}
	release func()
}

func parkPublish(t *testing.T, n int, fail func(call int) error) *parkedPublishes {
	t.Helper()
	p := &parkedPublishes{parked: make(chan struct{})}
	gate := make(chan struct{})
	p.release = sync.OnceFunc(func() { close(gate) })
	var calls int
	threadHistoryPublishHook = func(string) error {
		calls++
		if calls == n {
			close(p.parked)
			<-gate
		}
		if fail != nil {
			return fail(calls)
		}
		return nil
	}
	t.Cleanup(func() {
		p.release()
		threadHistoryPublishHook = nil
	})
	return p
}

func awaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(historyTestWait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// readKeys is every item key a latest-window read of the whole history
// returns.
func (hx *historyHarness) readKeys(t *testing.T) map[string]bool {
	t.Helper()
	keys := map[string]bool{}
	turns, cursor, _, _, _, err := hx.history.latest(hx.history.capture(), "local:th_history", 40, "")
	for {
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range turns {
			for _, item := range turn.Items {
				keys[item.TranscriptKey] = true
			}
		}
		if cursor == "" {
			return keys
		}
		turns, cursor, _, err = hx.history.before("local:th_history", appwire.ThreadTurnsListParams{Cursor: cursor, ItemLimit: 40})
	}
}

// publishedOnce fails if any item key was published twice across updates.
func publishedOnce(t *testing.T, updates []appwire.HistoryUpdatedParams) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	for _, params := range updates {
		for _, item := range params.Items {
			if seen[item.TranscriptKey] {
				t.Fatalf("item %s published twice", item.TranscriptKey)
			}
			seen[item.TranscriptKey] = true
		}
	}
	return seen
}

// The recorded hook takes the queue mutex and nothing else: it runs to the
// end while the appserver's commit lock and every other lock the server, the
// registry and the history own (the overlay's aside, which the hook no longer
// reaches) are held elsewhere.
func TestRecordedHookTakesOnlyTheQueueMutex(t *testing.T) {
	srv := NewServer(ServerConfig{})
	st := newServedTranscript(t, srv, "root")
	history := srv.appHistoryForID("root")
	if history == nil {
		t.Fatal("no history")
	}
	recorded := make(chan struct{})
	held := make(chan struct{})
	// Every lock in production order: the projection serialization, then the
	// commit lock (a projection commit), then the server's, the registry's
	// and the history's apply mutex, as the event path takes them.
	go func() {
		defer close(held)
		history.serial.Lock()
		defer history.serial.Unlock()
		srv.appServer.CommitProjection(func() []appserver.SequencedNotification {
			srv.mu.Lock()
			defer srv.mu.Unlock()
			srv.appHistories.mu.Lock()
			defer srv.appHistories.mu.Unlock()
			history.applyMu.Lock()
			defer history.applyMu.Unlock()
			go func() {
				defer close(recorded)
				st.record(t, schema.NewTurn(schema.TurnUserInput, llm.User("under every other lock")))
			}()
			select {
			case <-recorded:
			case <-time.After(historyTestWait):
				t.Error("the recorded hook blocked on a lock other than the queue mutex")
			}
			return nil
		})
	}()
	// A tripwire, not a wait: taking the locks must not hang either.
	select {
	case <-held:
	case <-time.After(2 * historyTestWait):
		t.Fatal("taking every other lock in production order hung")
	}
	<-recorded
	st.settle(t)
}

// A descendant record that finds no history is dropped: the hook never
// creates one (that happens on the event path).
func TestDescendantHookDropsARecordWithNoHistory(t *testing.T) {
	root := newServedTranscript(t, NewServer(ServerConfig{}), "root")
	srv := root.srv
	childPath := writeDelegateTranscript(t, "child", "child history")
	srv.SetDescendantTranscriptPathFunc(func(string) string { return childPath })
	srv.recordTranscriptEntry("child", transcript.Record{Recorded: true, Ordinal: 0, Offset: 1, Length: 1})
	if srv.appHistories.get("child") != nil {
		t.Fatal("the descendant hook created a history")
	}
}

// Entries recorded while a rebuild is parked come after its boundary, which
// was captured when the rebuild started: each is published exactly once, after
// the rebuild.
func TestThreadHistoryEntriesDuringARebuildPublishOnce(t *testing.T) {
	var publishes atomic.Int32
	threadHistoryPublishHook = func(string) error {
		if publishes.Add(1) == 2 {
			return errors.New("injected publish failure")
		}
		return nil
	}
	t.Cleanup(func() { threadHistoryPublishHook = nil })
	parked, release := make(chan struct{}), make(chan struct{})
	var rebuilds int
	threadHistoryRebuildHook = func(string) error {
		rebuilds++
		if rebuilds == 1 {
			close(parked)
			<-release
		}
		return nil
	}
	t.Cleanup(func() { threadHistoryRebuildHook = nil })
	hx := newHistoryHarness(t)
	first := hx.record(t, "first")
	updates := hx.updatesThrough(t, first.Offset+first.Length)
	hx.record(t, "second") // its publish fails: resync, then the parked rebuild
	if epoch := hx.nextResync(t); epoch != 1 {
		t.Fatalf("resync epoch = %d, want 1", epoch)
	}
	awaitClosed(t, parked, "the rebuild to park")
	var during []transcript.Record
	for i := range 3 {
		during = append(during, hx.record(t, fmt.Sprintf("during %d", i)))
	}
	close(release)
	last := during[len(during)-1]
	updates = append(updates, hx.updatesThrough(t, last.Offset+last.Length)...)
	seen := publishedOnce(t, updates)
	for _, rec := range during {
		found := false
		for key := range seen {
			found = found || strings.Contains(key, fmt.Sprintf(":%d:", rec.Ordinal))
		}
		if !found {
			t.Fatalf("entry %d recorded during the rebuild was not published", rec.Ordinal)
		}
	}
	hx.expectQuiet(t)
}

// A failed thread drops its queue and stops enqueueing: later appends leave
// it empty.
func TestThreadHistoryFailedThreadQueuesNothing(t *testing.T) {
	hx := newHistoryHarness(t)
	first := hx.record(t, "first")
	hx.updatesThrough(t, first.Offset+first.Length)
	breakProjection(t, nil)
	hx.record(t, "fails to project")
	hx.nextResync(t)
	hx.nextResync(t)
	if hx.history.Failed() == nil {
		t.Fatal("history not failed")
	}
	for i := range 3 {
		hx.record(t, fmt.Sprintf("after the failure %d", i))
	}
	hx.history.mu.Lock()
	queued, bytes := len(hx.history.queue), hx.history.queuedBytes
	hx.history.mu.Unlock()
	if queued != 0 || bytes != 0 {
		t.Fatalf("failed thread queued %d entries (%d bytes)", queued, bytes)
	}
}

// A queue that overflows while the projection goroutine is parked is dropped
// without blocking the append lock; after release exactly one resync goes
// out, the rebuild covers every entry (no item is published twice, and a
// read holds them all), the overlay has seen every entry, and later entries
// publish under the new epoch.
func TestThreadHistoryQueueOverflowResyncsOnce(t *testing.T) {
	park := parkPublish(t, 1, nil)
	hx := newHistoryHarnessWith(t, smallQueueBytes)
	first := hx.record(t, "first")
	awaitClosed(t, park.parked, "the first publish to park")
	var last transcript.Record
	for i := range 6 {
		last = hx.record(t, padded(fmt.Sprintf("overflowing %d", i)))
	}
	hx.history.mu.Lock()
	queued := hx.history.queuedBytes
	hx.history.mu.Unlock()
	if queued > smallQueueBytes {
		t.Fatalf("queue holds %d bytes past its %d bound", queued, smallQueueBytes)
	}
	park.release()
	updates := hx.updatesThrough(t, first.Offset+first.Length)
	if epoch := hx.nextResync(t); epoch != 1 {
		t.Fatalf("resync epoch = %d, want 1", epoch)
	}
	hx.awaitPublished(t, last.Offset+last.Length)
	after := hx.record(t, "after the resync")
	later := hx.updatesThrough(t, after.Offset+after.Length)
	if later[len(later)-1].Epoch != 1 {
		t.Fatalf("update after the resync at epoch %d, want 1", later[len(later)-1].Epoch)
	}
	publishedOnce(t, append(updates, later...))
	if keys := hx.readKeys(t); len(keys) != int(after.Ordinal)+1 {
		t.Fatalf("read after the overflow holds %d items, want %d", len(keys), after.Ordinal+1)
	}
	hx.history.overlayEvent(events.New(events.LoopDetectionData{Message: "loop"}))
	snapshot := hx.overlay.Snapshot()
	if len(snapshot) != 1 || snapshot[0].Anchor == nil || snapshot[0].Anchor.Entry != after.Ordinal+1 {
		t.Fatalf("overlay anchored %+v, want past every entry (%d); last overflowing entry %d", snapshot, after.Ordinal+1, last.Ordinal)
	}
	hx.expectQuiet(t)
}

// A queue that overflows while a rebuild is parked restarts the rebuild
// through a new boundary: one resync, and every entry reaches the client
// once.
func TestThreadHistoryOverflowDuringARebuildRestartsIt(t *testing.T) {
	var publishes atomic.Int32
	threadHistoryPublishHook = func(string) error {
		if publishes.Add(1) == 2 {
			return errors.New("injected publish failure")
		}
		return nil
	}
	t.Cleanup(func() { threadHistoryPublishHook = nil })
	parked, release := make(chan struct{}), make(chan struct{})
	var rebuilds int
	threadHistoryRebuildHook = func(string) error {
		rebuilds++
		if rebuilds == 1 {
			close(parked)
			<-release
		}
		return nil
	}
	t.Cleanup(func() { threadHistoryRebuildHook = nil })
	hx := newHistoryHarnessWith(t, smallQueueBytes)
	first := hx.record(t, "first")
	updates := hx.updatesThrough(t, first.Offset+first.Length)
	hx.record(t, "second")
	if epoch := hx.nextResync(t); epoch != 1 {
		t.Fatalf("resync epoch = %d, want 1", epoch)
	}
	awaitClosed(t, parked, "the rebuild to park")
	var last transcript.Record
	for i := range 6 {
		last = hx.record(t, padded(fmt.Sprintf("overflowing %d", i)))
	}
	close(release)
	hx.awaitPublished(t, last.Offset+last.Length)
	after := hx.record(t, "after")
	updates = append(updates, hx.updatesThrough(t, after.Offset+after.Length)...)
	if rebuilds != 2 {
		t.Fatalf("rebuilds = %d, want the parked one and one restart", rebuilds)
	}
	publishedOnce(t, updates)
	if keys := hx.readKeys(t); len(keys) != int(after.Ordinal)+1 {
		t.Fatalf("read holds %d items, want %d", len(keys), after.Ordinal+1)
	}
	hx.expectQuiet(t)
}

// Rebuilds that the queue overflows every time fail the thread after the
// third, instead of rebuilding forever; a later read that succeeds recovers
// it, and live updates resume.
func TestThreadHistoryOverflowingEveryRebuildFailsThenAReadRecovers(t *testing.T) {
	var publishes atomic.Int32
	threadHistoryPublishHook = func(string) error {
		if publishes.Add(1) == 2 {
			return errors.New("injected publish failure")
		}
		return nil
	}
	t.Cleanup(func() { threadHistoryPublishHook = nil })
	var hx *historyHarness
	var rebuilds int
	overflowing := true
	threadHistoryRebuildHook = func(string) error {
		rebuilds++
		if overflowing {
			for i := range 6 {
				hx.record(t, padded(fmt.Sprintf("rebuild %d overflow %d", rebuilds, i)))
			}
		}
		return nil
	}
	t.Cleanup(func() { threadHistoryRebuildHook = nil })
	hx = newHistoryHarnessWith(t, smallQueueBytes)
	first := hx.record(t, "first")
	hx.updatesThrough(t, first.Offset+first.Length)
	hx.record(t, "second")
	if epoch := hx.nextResync(t); epoch != 1 {
		t.Fatalf("resync epoch = %d, want 1", epoch)
	}
	if epoch := hx.nextResync(t); epoch != 2 {
		t.Fatalf("failed-state resync epoch = %d, want 2", epoch)
	}
	if rebuilds != threadHistoryMaxRebuilds || hx.history.Failed() == nil {
		t.Fatalf("rebuilds = %d, failed = %v; want the thread failed after %d", rebuilds, hx.history.Failed(), threadHistoryMaxRebuilds)
	}

	overflowing = false
	keys := hx.readKeys(t)
	if epoch := hx.nextResync(t); epoch != 3 {
		t.Fatalf("recovery resync epoch = %d, want 3", epoch)
	}
	if len(keys) == 0 {
		t.Fatal("the recovering read returned nothing")
	}
	hx.awaitPublished(t, hx.writer.RecordedLength())
	after := hx.record(t, "after recovery")
	updates := hx.updatesThrough(t, after.Offset+after.Length)
	if updates[len(updates)-1].Epoch != 3 || hx.history.Failed() != nil {
		t.Fatalf("after recovery: epoch %d, failed %v", updates[len(updates)-1].Epoch, hx.history.Failed())
	}
}

// Appends from several goroutines while the projection rebuilds over and over,
// with reads and the event path running alongside, never deadlock, and the
// thread ends up holding every entry.
func TestThreadHistoryAppendsDuringRepeatedRebuilds(t *testing.T) {
	var publishes atomic.Int32
	var failing atomic.Bool
	failing.Store(true)
	threadHistoryPublishHook = func(string) error {
		if publishes.Add(1)%2 == 0 && failing.Load() {
			return errors.New("injected publish failure")
		}
		return nil
	}
	t.Cleanup(func() { threadHistoryPublishHook = nil })
	hx := newHistoryHarnessWith(t, smallQueueBytes)
	hx.commits = appserver.NewServer(appserver.ServerConfig{})
	// Consume what the history publishes, so a full channel never holds the
	// projection goroutine.
	consumed := make(chan struct{})
	t.Cleanup(func() { close(consumed) })
	go func() {
		for {
			select {
			case <-hx.updates:
			case <-hx.resyncs:
			case <-consumed:
				return
			}
		}
	}()
	done := make(chan struct{})
	appended := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		// Reads and overlay events until the appends end: a read applies
		// the queue and takes the index; an event applies it before the
		// overlay. Neither may deadlock with the hook or a rebuild.
		for range 2 {
			wg.Go(func() {
				for {
					select {
					case <-appended:
						return
					default:
					}
					if _, _, _, _, _, err := hx.history.latest(hx.history.capture(), "local:th_history", 10, ""); err != nil {
						t.Errorf("read during rebuilds: %v", err)
						return
					}
				}
			})
		}
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-appended:
					return
				default:
				}
				// Through a projection commit, as the event path runs.
				hx.commits.CommitProjection(func() []appserver.SequencedNotification {
					hx.history.overlayEvent(events.New(events.LoopDetectionData{Message: fmt.Sprintf("loop %d", i)}))
					return nil
				})
			}
		})
		var appenders sync.WaitGroup
		for g := range 4 {
			appenders.Go(func() {
				for i := range 25 {
					text := fmt.Sprintf("goroutine %d entry %d", g, i)
					if i%5 == 0 {
						text = padded(text)
					}
					hx.record(t, text)
				}
			})
		}
		appenders.Wait()
		close(appended)
		wg.Wait()
	}()
	// A tripwire, not a wait: a deadlock between the append lock, the queue
	// mutex and the projection would hold the appenders forever.
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("appends deadlocked against the rebuilding projection")
	}
	failing.Store(false)
	final := hx.record(t, "final")
	// The readers stop with the appends, so the thread may end failed; a failed
	// thread resumes publishing when a read recovers it, never before.
	if _, _, _, _, _, err := hx.history.latest(hx.history.capture(), "local:th_history", 10, ""); err != nil {
		t.Fatalf("recovering read: %v", err)
	}
	hx.awaitPublished(t, final.Offset+final.Length)
	if err := hx.history.Failed(); err != nil {
		t.Fatalf("history failed: %v", err)
	}
	if keys := hx.readKeys(t); len(keys) != int(final.Ordinal)+1 {
		t.Fatalf("read holds %d items, want %d", len(keys), final.Ordinal+1)
	}
}

// Closing a history first projects and publishes every entry recorded up to
// its recorded length, then stops.
func TestThreadHistoryClosePublishesWhatItHas(t *testing.T) {
	park := parkPublish(t, 1, nil)
	hx := newHistoryHarness(t)
	first := hx.record(t, "first")
	awaitClosed(t, park.parked, "the first publish to park")
	hx.record(t, "second")
	last := hx.record(t, "last before close")
	closed := make(chan struct{})
	go func() {
		hx.history.close()
		close(closed)
	}()
	<-hx.history.stop
	park.release()
	awaitClosed(t, closed, "close")
	var got []appwire.HistoryUpdatedParams
	for len(hx.updates) > 0 {
		got = append(got, <-hx.updates)
	}
	if len(got) == 0 || got[0].Snapshot.Length != first.Offset+first.Length || got[len(got)-1].Snapshot.Length != last.Offset+last.Length {
		t.Fatalf("updates before close covered %v, want through %d", snapshotLengths(got), last.Offset+last.Length)
	}
}

func snapshotLengths(updates []appwire.HistoryUpdatedParams) []int64 {
	var lengths []int64
	for _, params := range updates {
		lengths = append(lengths, params.Snapshot.Length)
	}
	return lengths
}

// delegateRun is one in-process run of the delegate "child": a producer bound
// to its thread, which owns the history's publication boundary.
type delegateRun struct {
	srv    *Server
	writer *transcript.Writer
	hooks  agent.TranscriptPublicationHooks
}

func startDelegateRun(t *testing.T, srv *Server, path string) *delegateRun {
	t.Helper()
	run := loadDelegateRun(t, srv, path)
	srv.RecordDescendantAppEvent("root", threadEvent("child", events.SessionStartData{}))
	return run
}

// loadDelegateRun is startDelegateRun before the run's first event reaches the
// server.
func loadDelegateRun(t *testing.T, srv *Server, path string) *delegateRun {
	t.Helper()
	writer, _, err := transcript.OpenWriterForSession(path, "child")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	run := &delegateRun{srv: srv, writer: writer, hooks: srv.TranscriptHistoryHooks("child")}
	writer.OnRecorded(run.hooks.Recorded)
	run.hooks.Published(writer.RecordedLength(), nil)
	return run
}

func (d *delegateRun) record(t *testing.T, text string) {
	t.Helper()
	rec, err := d.writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User(text)), transcript.RecordOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d.hooks.Published(rec.Offset+rec.Length, nil)
}

// end releases the delegate and returns once its history has begun closing;
// the channel closes when the release is done.
func (d *delegateRun) end(t *testing.T) <-chan struct{} {
	t.Helper()
	history := d.srv.appHistories.get("child")
	released := make(chan struct{})
	go func() {
		defer close(released)
		d.srv.RecordDescendantAppEvent("root", threadEvent("child", events.SessionEndData{Reason: "shutdown", State: appwire.ThreadStatusClosed}))
	}()
	awaitClosed(t, history.stop, "the delegate's history to begin closing")
	return released
}

// delegateClosingBehindAPublish is a delegate being released while its first
// publish is parked and its last entry, "last words", is unannounced.
func delegateClosingBehindAPublish(t *testing.T) (srv *Server, path string, park *parkedPublishes, released <-chan struct{}, announced func() []string) {
	t.Helper()
	srv = newServedTranscript(t, NewServer(ServerConfig{}), "root").srv
	path = writeDelegateTranscript(t, "child", "child history")
	srv.SetDescendantTranscriptPathFunc(func(string) string { return path })
	run := startDelegateRun(t, srv, path)
	park = parkPublish(t, 1, nil)
	cursor := srv.appNotifier.CurrentSequence()
	run.record(t, "parked")
	awaitClosed(t, park.parked, "the delegate's publish to park")
	run.record(t, "last words")
	released = run.end(t)
	return srv, path, park, released, func() []string {
		var texts []string
		var length int64
		for _, n := range srv.AppNotificationsAfter(cursor, "child") {
			if n.Notification.Method != appwire.NotifyHistoryUpdated {
				continue
			}
			params := notificationParams[appwire.HistoryUpdatedParams](t, n)
			if params.Snapshot.Length < length {
				t.Errorf("an update through %d followed one through %d", params.Snapshot.Length, length)
			}
			length = params.Snapshot.Length
			for _, item := range params.Items {
				texts = append(texts, item.Text)
			}
		}
		return texts
	}
}

// A delegate's entries recorded just before its closing SESSION_END reach
// clients as history/updated: the release publishes them before it stops.
func TestAClosingDelegatePublishesItsLastEntries(t *testing.T) {
	_, _, park, released, announced := delegateClosingBehindAPublish(t)
	park.release()
	awaitClosed(t, released, "the release")
	if got, want := announced(), []string{"parked", "last words"}; !slices.Equal(got, want) {
		t.Fatalf("the closing delegate announced %q, want %q", got, want)
	}
}

// A delegate resumed while its previous run is still closing announces
// nothing before that run has announced its last entries, even when the
// resumed run ends first.
func TestAResumedDelegateAnnouncesAfterItsPreviousRun(t *testing.T) {
	for name, endsFirst := range map[string]bool{"resumed run outlives the close": false, "resumed run ends first": true} {
		t.Run(name, func(t *testing.T) {
			srv, path, park, released, announced := delegateClosingBehindAPublish(t)
			resumed := startDelegateRun(t, srv, path)
			resumed.record(t, "second run")
			var ended <-chan struct{}
			if endsFirst {
				ended = resumed.end(t)
			}
			park.release()
			awaitClosed(t, released, "the first release")
			if !endsFirst {
				ended = resumed.end(t)
			}
			awaitClosed(t, ended, "the resumed run's release")
			if got, want := announced(), []string{"parked", "last words", "second run"}; !slices.Equal(got, want) {
				t.Fatalf("the delegate announced %q, want %q", got, want)
			}
		})
	}
}

// A read recovers a failed delegate and bumps its epoch; the delegate's
// release then wins the projection gate before the read's resync commits. The
// thread's epoch moved, so its subscribers must hear of it.
func TestARecoveredDelegatesResyncSurvivesItsRelease(t *testing.T) {
	srv := newServedTranscript(t, NewServer(ServerConfig{}), "root").srv
	path := writeDelegateTranscript(t, "child", "child history")
	srv.SetDescendantTranscriptPathFunc(func(string) string { return path })
	run := startDelegateRun(t, srv, path)
	history := srv.appHistories.get("child")
	repair := breakProjection(t, nil)
	run.record(t, "fails to project")
	testwait.Until(t, "the history to fail", func() bool { return history.Failed() != nil })
	history.serial.Lock() // the goroutine has announced its failure
	repair()
	commit := history.resync
	var released <-chan struct{}
	history.resync = func(epoch uint64) {
		released = run.end(t)
		commit(epoch)
	}
	history.serial.Unlock()
	cursor := srv.appNotifier.CurrentSequence()
	if _, _, _, _, _, err := history.latest(history.capture(), "local:child", 10, ""); err != nil {
		t.Fatal(err)
	}
	awaitClosed(t, released, "the release")
	var resyncs []uint64
	for _, n := range srv.AppNotificationsAfter(cursor, "child") {
		if n.Notification.Method == appwire.NotifyEvenerThreadResync {
			resyncs = append(resyncs, notificationParams[appwire.ThreadResyncParams](t, n).Epoch)
		}
	}
	if final := srv.appHistories.last["child"].epoch; !slices.Contains(resyncs, final) {
		t.Fatalf("the thread's epoch is %d, but its subscribers were sent resyncs %v", final, resyncs)
	}
}

// A delegate used again records its message before its first event reaches the
// server, so no hook takes that entry. Whoever has the delegate open receives
// it all the same, at every use, whether the server still holds the previous
// run's history or released it when that run closed.
func TestADelegateUsedAgainAnnouncesItsFirstEntries(t *testing.T) {
	for name, closes := range map[string]bool{"unloaded while idle": false, "closed": true} {
		t.Run(name, func(t *testing.T) {
			root := newServedTranscript(t, NewServer(ServerConfig{}), "root")
			srv := root.srv
			path := writeDelegateTranscript(t, "child", "child history")
			srv.SetDescendantTranscriptPathFunc(func(string) string { return path })
			child := &servedTranscript{srv: srv, threadID: "child", path: path, published: root.published}
			run := startDelegateRun(t, srv, path)
			client := newHistoryClient(child.read(t))
			cursor := srv.appNotifier.CurrentSequence()
			run.record(t, "use 1")
			for use := 2; use <= 3; use++ {
				child.writer = run.writer
				child.settle(t)
				previous := srv.appHistories.get("child")
				if closes {
					awaitClosed(t, run.end(t), "the release")
				}
				if err := run.writer.Close(); err != nil {
					t.Fatal(err)
				}

				run = loadDelegateRun(t, srv, path)
				run.record(t, fmt.Sprintf("use %d", use))
				// The history before this run's is still closing when the run
				// records on, so both entries wait for one projection. The last
				// use records nothing more: its first entry goes out by itself.
				previous.serial.Lock()
				srv.RecordDescendantAppEvent("root", threadEvent("child", events.SessionStartData{}))
				if !closes && !liveEndWaits(srv.appHistories.get("child")) {
					t.Error("what follows the run's first entry does not wait for it")
				}
				if use == 2 {
					run.record(t, "use 2 goes on")
				}
				previous.serial.Unlock()
			}
			child.writer = run.writer
			child.settle(t)
			for _, n := range srv.AppNotificationsAfter(cursor, "child") {
				switch n.Notification.Method {
				case appwire.NotifyHistoryUpdated:
					client.apply(t, notificationParams[appwire.HistoryUpdatedParams](t, n))
				case appwire.NotifyEvenerThreadResync:
					t.Error("the delegate's next use had its clients read it again")
				}
			}
			held, served := client.turnsInOrder(), newHistoryClient(child.read(t)).turnsInOrder()
			if !reflect.DeepEqual(held, served) {
				t.Fatalf("an open client holds %q, a read serves %q", turnTexts(held), turnTexts(served))
			}
		})
	}
}

// liveEndWaits reports whether the end of a live reply, sent now, would wait for
// a recorded entry that h has yet to publish.
func liveEndWaits(h *threadHistory) bool {
	h.mu.Lock()
	recorded := h.recordedLength
	h.mu.Unlock()
	return h.deferRoundEnd(recorded, func() {})
}

func turnTexts(turns []appwire.Turn) []string {
	return readTexts(appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: turns}})
}

// A tree's replacement ends what its delegates' histories may announce, even
// for a delegate the new tree serves under the same thread ID.
func TestAReplacedTreesClosingDelegateAnnouncesNothing(t *testing.T) {
	srv, path, park, released, announced := delegateClosingBehindAPublish(t)
	newServedTranscriptAt(t, srv, "root2", "2")
	srv.SetDescendantTranscriptPathFunc(func(string) string { return path })
	srv.RecordDescendantAppEvent("root2", threadEvent("child", events.SessionStartData{}))
	park.release()
	awaitClosed(t, released, "the release")
	if got := announced(); len(got) != 0 {
		t.Fatalf("a replaced tree's delegate announced %q", got)
	}
}

// A resume that binds its producer and then fails leaves the closing run to
// announce its last entries.
func TestAFailedResumeKeepsTheClosingDelegatesLastEntries(t *testing.T) {
	srv, _, park, released, announced := delegateClosingBehindAPublish(t)
	srv.TranscriptHistoryHooks("child")
	park.release()
	awaitClosed(t, released, "the release")
	if got, want := announced(), []string{"parked", "last words"}; !slices.Equal(got, want) {
		t.Fatalf("the closing delegate announced %q, want %q", got, want)
	}
}

// A read of a failed thread whose rebuild still fails returns
// transcriptHistoryFailed and pushes nothing: any number of such reads send
// no resync.
func TestThreadHistoryReadsOfAStillBrokenThreadPushNothing(t *testing.T) {
	hx := newHistoryHarness(t)
	first := hx.record(t, "first")
	hx.updatesThrough(t, first.Offset+first.Length)
	breakProjection(t, nil)
	bad := hx.record(t, "fails to project")
	hx.nextResync(t)
	hx.nextResync(t)
	for range 5 {
		_, _, _, _, _, err := hx.history.latest(hx.history.capture(), "local:th_history", 10, "")
		var wireErr appwire.WireError
		if !errors.As(err, &wireErr) || wireErr.Data.(appwire.ErrorData).EvenerErrorInfo != appwire.ErrorTranscriptHistoryFailed {
			t.Fatalf("read of a still-broken thread = %v, want transcriptHistoryFailed", err)
		}
		if !strings.Contains(wireErr.Message, strconv.FormatUint(bad.Ordinal, 10)) {
			t.Fatalf("error %q does not name entry %d", wireErr.Message, bad.Ordinal)
		}
	}
	hx.expectQuiet(t)
	if hx.history.Failed() == nil {
		t.Fatal("the thread recovered while its rebuild still fails")
	}
}

// A read of a failed thread rebuilds first; when that succeeds it un-fails
// the thread, bumps the epoch, pushes exactly one resync and returns the
// history. Live updates resume at the new epoch.
func TestThreadHistoryAReadRebuildsAFailedThread(t *testing.T) {
	hx := newHistoryHarness(t)
	first := hx.record(t, "first")
	hx.updatesThrough(t, first.Offset+first.Length)
	repair := breakProjection(t, nil)
	hx.record(t, "fails to project")
	hx.nextResync(t)
	if epoch := hx.nextResync(t); epoch != 2 {
		t.Fatalf("failed-state resync epoch = %d, want 2", epoch)
	}
	repair()
	keys := hx.readKeys(t)
	if len(keys) != 2 {
		t.Fatalf("recovering read holds %d items, want 2", len(keys))
	}
	if epoch := hx.nextResync(t); epoch != 3 {
		t.Fatalf("recovery resync epoch = %d, want 3", epoch)
	}
	if hx.history.Failed() != nil {
		t.Fatal("the thread is still failed after a read rebuilt it")
	}
	after := hx.record(t, "after recovery")
	updates := hx.updatesThrough(t, after.Offset+after.Length)
	if updates[len(updates)-1].Epoch != 3 {
		t.Fatalf("update after recovery at epoch %d, want 3", updates[len(updates)-1].Epoch)
	}
	hx.expectQuiet(t)
}

// A read that recovers a failed thread adopts the boundary's last ordinal
// with its length: entries recorded while the thread was failed reached no
// hook, so the history would otherwise name a stale entry in its next
// failure and number a later overlay gap from it.
func TestThreadHistoryRecoveryAdoptsTheBoundarysOrdinal(t *testing.T) {
	hx := newHistoryHarness(t)
	first := hx.record(t, "first")
	hx.updatesThrough(t, first.Offset+first.Length)
	repair := breakProjection(t, nil)
	hx.record(t, "fails to project")
	hx.nextResync(t)
	hx.nextResync(t)
	var last transcript.Record
	for i := range 3 {
		last = hx.record(t, fmt.Sprintf("while failed %d", i))
	}
	repair()
	hx.readKeys(t)
	hx.history.mu.Lock()
	ordinal := hx.history.ordinal
	hx.history.mu.Unlock()
	if ordinal != last.Ordinal {
		t.Fatalf("history ordinal after recovery = %d, want the boundary's %d", ordinal, last.Ordinal)
	}
}

// A read that arrives while another read's rebuild of a failed thread runs
// sees the thread failed until the outcome is known: it waits, and when the
// rebuild fails it gets the error too, never data from a thread that then
// stays failed with nothing pushed.
func TestThreadHistoryAReadDuringAFailingReadRecoveryGetsTheError(t *testing.T) {
	hx := newHistoryHarness(t)
	first := hx.record(t, "first")
	hx.updatesThrough(t, first.Offset+first.Length)
	parked, release := make(chan struct{}), make(chan struct{})
	rebuilds := 0
	breakProjection(t, func() {
		rebuilds++
		if rebuilds == threadHistoryMaxRebuilds+1 { // the first read's rebuild
			close(parked)
			<-release
		}
	})
	hx.record(t, "fails to project")
	hx.nextResync(t)
	hx.nextResync(t)
	read := func(results chan<- error) {
		_, _, _, _, _, err := hx.history.latest(hx.history.capture(), "local:th_history", 10, "")
		results <- err
	}
	firstRead, secondRead := make(chan error, 1), make(chan error, 1)
	go read(firstRead)
	awaitClosed(t, parked, "the first read's rebuild to park")
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce) // a failure below must not leave the rebuild parked
	// Deterministically: while the outcome is unknown the thread reads as
	// failed, which is what sends a concurrent read to wait for it.
	if hx.history.Failed() == nil {
		t.Fatal("the thread reads as recovered before its rebuild's outcome is known")
	}
	go read(secondRead)
	releaseOnce()
	for label, results := range map[string]chan error{"first": firstRead, "second": secondRead} {
		var wireErr appwire.WireError
		if err := <-results; !errors.As(err, &wireErr) || wireErr.Data.(appwire.ErrorData).EvenerErrorInfo != appwire.ErrorTranscriptHistoryFailed {
			t.Fatalf("%s read = %v, want transcriptHistoryFailed", label, err)
		}
	}
	hx.expectQuiet(t)
}

// A queue overflow during a read's rebuild restarts it, as it does the
// goroutine's: the read recovers the thread rather than failing it after one
// overrun attempt.
func TestThreadHistoryAReadRecoveryRetriesAnOverrunRebuild(t *testing.T) {
	var hx *historyHarness
	rebuilds := 0
	var repair func()
	repair = breakProjection(t, func() {
		rebuilds++
		if rebuilds == threadHistoryMaxRebuilds+1 { // the read's first attempt
			repair()
			for i := range 6 {
				hx.record(t, padded(fmt.Sprintf("overflow %d", i)))
			}
		}
	})
	hx = newHistoryHarnessWith(t, smallQueueBytes)
	hx.record(t, "fails to project")
	hx.nextResync(t)
	hx.nextResync(t)
	if _, _, _, _, _, err := hx.history.latest(hx.history.capture(), "local:th_history", 10, ""); err != nil {
		t.Fatalf("read whose rebuild was overrun once = %v, want the recovered history", err)
	}
	if rebuilds != threadHistoryMaxRebuilds+2 {
		t.Fatalf("rebuild attempts = %d, want the overrun one and a restart", rebuilds)
	}
	if epoch := hx.nextResync(t); epoch != 3 {
		t.Fatalf("recovery resync epoch = %d, want 3", epoch)
	}
}
