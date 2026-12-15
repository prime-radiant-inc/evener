package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
)

func TestEventWatchFiresAndNotifiesCaller(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watchArgs{Target: "caller", Events: []string{"communicate"}})
	onSessionEventKD(jm, events.EventCommunicate, nil)

	if len(notified) != 1 {
		t.Fatalf("a communicate event must notify the caller once, got %d", len(notified))
	}
	if notified[0].JobID != "" {
		t.Fatalf("session event notification job_id = %q, want empty", notified[0].JobID)
	}
}

func TestEventWatchFiltersAssistantToolByNameAndStatus(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watchArgs{
		Target: runtimeMessageAliasCaller,
		Events: []string{"assistant.tool"},
		EventFilter: &watchEventFilter{
			ToolName: "read_file",
			Status:   "ok",
		},
	})
	onSessionEventKD(jm, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "job_list", Output: "{}"})
	onSessionEventKD(jm, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "read_file", Error: "failed"})
	if len(notified) != 0 {
		t.Fatalf("non-matching tool events fired watch: %+v", notified)
	}

	onSessionEventKD(jm, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "read_file", Output: "ok"})
	if len(notified) != 1 {
		t.Fatalf("matching assistant.tool event fired %d notifications, want 1", len(notified))
	}
}

func TestWildcardEventWatchOnlyFiresSupportedEvents(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watchArgs{Target: "caller", Events: []string{"*"}})
	onSessionEventKD(jm, events.EventSteeringInjected, events.SteeringInjectedData{Text: "internal"})
	if len(notified) != 0 {
		t.Fatalf("internal event fired wildcard watch: %+v", notified)
	}

	onSessionEventKD(jm, events.EventAssistantTextEnd, nil)
	if len(notified) != 0 {
		t.Fatalf("assistant text event fired wildcard watch after assistant.message removal: %+v", notified)
	}

	onSessionEventKD(jm, events.EventCommunicate, nil)
	if len(notified) != 1 {
		t.Fatalf("supported event fires = %d, want 1", len(notified))
	}
}

func TestWildcardJobEventWatchNotifiesConcreteJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	if _, err := jm.configureWatch(watchArgs{Target: "*", Events: []string{"job.notification"}}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: "job_worker", JobType: "delegate", Status: "completed"})

	if len(notified) != 1 {
		t.Fatalf("job.notification event must notify the caller once, got %d", len(notified))
	}
	if notified[0].JobID != "job_worker" {
		t.Fatalf("job event notification job_id = %q, want concrete triggering job", notified[0].JobID)
	}
}

// TestSelfWatchJobFinishedIdentifiesOwnJobConcurrently is kata 673k: a
// self-target ("caller") job.notification watch with two jobs running
// concurrently must deliver a JOB_FINISHED notification that carries the
// concrete completed job's own job_id/job_type/status/transcript_ref — never
// job_id="" and never another job's identity — so no job_list/job_status
// round-trip is needed to disambiguate which job finished.
func TestSelfWatchJobFinishedIdentifiesOwnJobConcurrently(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	first, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create first shell: %v", err)
	}
	second, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create second shell: %v", err)
	}
	t.Cleanup(func() {
		finishRunningTestJob(t, jm, first.JobID)
		finishRunningTestJob(t, jm, second.JobID)
	})

	installWatchBelowValidation(t, jm, watchArgs{Target: "caller", Events: []string{"job.notification"}})

	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{
		JobID:         first.JobID,
		JobType:       "shell",
		Status:        "completed",
		TranscriptRef: "job:" + first.JobID,
	})
	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{
		JobID:         second.JobID,
		JobType:       "shell",
		Status:        "failed",
		TranscriptRef: "job:" + second.JobID,
	})

	if len(notified) != 2 {
		t.Fatalf("job.notification events must notify the self watch twice, got %d", len(notified))
	}

	byJobID := map[string]jobNotification{}
	for _, n := range notified {
		byJobID[n.JobID] = n
	}

	n1, ok := byJobID[first.JobID]
	if !ok {
		t.Fatalf("no notification carries job_id %q (notifications: %+v)", first.JobID, notified)
	}
	if n1.JobType != "shell" || n1.Status != "completed" || n1.TranscriptRef != "job:"+first.JobID {
		t.Fatalf("first job notification = %+v, want job_type=shell status=completed transcript_ref=job:%s", n1, first.JobID)
	}

	n2, ok := byJobID[second.JobID]
	if !ok {
		t.Fatalf("no notification carries job_id %q (notifications: %+v)", second.JobID, notified)
	}
	if n2.JobType != "shell" || n2.Status != "failed" || n2.TranscriptRef != "job:"+second.JobID {
		t.Fatalf("second job notification = %+v, want job_type=shell status=failed transcript_ref=job:%s", n2, second.JobID)
	}
}

func TestConcreteJobEventWatchIgnoresOtherJobsBeforeEveryCount(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	watched, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create watched shell: %v", err)
	}
	other, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create other shell: %v", err)
	}
	t.Cleanup(func() {
		finishRunningTestJob(t, jm, watched.JobID)
		finishRunningTestJob(t, jm, other.JobID)
	})

	if _, err := jm.configureWatch(watchArgs{
		Target: watched.JobID,
		Events: []string{"job.notification"},
		Every:  2,
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)

	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: other.JobID, JobType: "shell", Status: "completed"})
	if cfg.eventCount != 0 {
		t.Fatalf("unrelated job eventCount = %d, want 0", cfg.eventCount)
	}
	if len(notified) != 0 {
		t.Fatalf("unrelated job event notified: %+v", notified)
	}

	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: watched.JobID, JobType: "shell", Status: "completed"})
	if cfg.eventCount != 1 {
		t.Fatalf("first watched job eventCount = %d, want 1", cfg.eventCount)
	}
	if len(notified) != 0 {
		t.Fatalf("first watched event with every=2 notified: %+v", notified)
	}

	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: watched.JobID, JobType: "shell", Status: "failed"})
	if len(notified) != 1 {
		t.Fatalf("second watched event notifications = %d, want 1", len(notified))
	}
	if notified[0].JobID != watched.JobID {
		t.Fatalf("notification job_id = %q, want %q", notified[0].JobID, watched.JobID)
	}
}

func TestReceiverWatchNotificationWithoutCallbackDoesNotNotifyOwner(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	if _, err := jm.configureWatch(watchArgs{
		Source:            rec.JobID,
		Target:            rec.JobID,
		ReceiverSessionID: "ROOT",
		OutputMatch:       "READY",
	}); err != nil {
		t.Fatalf("configure receiver watch: %v", err)
	}

	feedJob(jm, rec.JobID, []byte("server READY\n"))
	if len(notified) != 0 {
		t.Fatalf("owner notifications = %+v, want no fallback delivery", notified)
	}
}

func TestEventWatchTriggerEveryNth(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var fires int
	jm.enqueue = func(jobNotification) { fires++ }

	installWatchBelowValidation(t, jm, watchArgs{
		Target: "caller",
		Events: []string{"communicate"},
		Every:  3,
	})
	for range 7 {
		onSessionEventKD(jm, events.EventCommunicate, nil)
	}
	if fires != 2 {
		t.Errorf("every=3 over 7 events should fire twice, got %d", fires)
	}
}

func TestEventWatchIgnoresUnwatchedKind(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var fires int
	jm.enqueue = func(jobNotification) { fires++ }
	installWatchBelowValidation(t, jm, watchArgs{Target: "caller", Events: []string{"communicate"}})
	onSessionEventKD(jm, events.EventToolCallEnd, nil)
	if fires != 0 {
		t.Errorf("an unwatched event kind must not fire; fires = %d", fires)
	}
}

func TestConcreteJobEventWatchSendsFrame(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	_, err := jm.configureWatch(watchArgs{
		Target: rec.JobID,
		Events: []string{"assistant.tool"},
		Note:   "observe",
		Send:   &watchSendArgs{To: runtimeMessageAliasCaller},
	})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	onSessionEventKD(jm, events.EventToolCallEnd, nil)

	// Observation records the send as pending (frame snapshot included); delivery
	// is the loop-owned drain's job.
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("concrete job event watch must record one pending send, got %d", len(pending))
	}
	var state *jobstore.WatchSendState
	for _, p := range pending {
		state = p
	}
	if state.Key.ResolvedSendTo != runtimeMessageAliasCaller {
		t.Fatalf("pending target = %q, want caller", state.Key.ResolvedSendTo)
	}
	if state.Key.WatchID == "" {
		t.Fatalf("pending watch_id is empty: %+v", state.Key)
	}
	if !strings.Contains(state.Frame, "observe") ||
		!strings.Contains(state.Frame, rec.JobID) ||
		!strings.Contains(state.Frame, "event: TOOL_CALL_END") {
		t.Fatalf("pending frame = %q, want configured note, job id, and trigger", state.Frame)
	}
}

func TestOutputMatchWatchFiresOnAppendedBytes(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, []byte("booting\nserver READY\n")); err != nil {
		t.Fatalf("append: %v", err)
	}

	if len(notified) != 1 {
		t.Fatalf("output_match must fire once on the matching appended line, got %d", len(notified))
	}
}

// TestOutputMatchHonorsScanOffsetThroughFeedPath proves the end offset threaded
// from the store reaches FeedAt in the matcher's lifetime-byte space: a chunk
// landing entirely below an attach-time scan offset must not fire, while a later
// chunk above it must. A stale matcher-local counter (the old Feed wrapper)
// would start at 0, sit below the scan offset, and silently drop both.
func TestOutputMatchHonorsScanOffsetThroughFeedPath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := jm.watches[watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: ""}]
	if cfg == nil || cfg.outputMatcher == nil {
		t.Fatal("output_match watch not installed")
	}

	// Mark the first 100 lifetime bytes as covered by an attach-time scan.
	const scanOffset = 100
	cfg.outputMatcher.SetScanOffset(scanOffset)

	// A chunk whose end offset is at or below the scan offset is already covered:
	// it must not fire.
	below := []byte("server ready\n")
	jm.feedJobOutput(rec.JobID, below, scanOffset)
	if len(notified) != 0 {
		t.Fatalf("a chunk ending at the scan offset must not fire; got %d", len(notified))
	}

	// A later chunk whose end offset is past the scan offset must fire.
	above := []byte("server ready\n")
	jm.feedJobOutput(rec.JobID, above, scanOffset+int64(len(above)))
	if len(notified) != 1 {
		t.Fatalf("a post-scan chunk must fire once; got %d", len(notified))
	}
}

// TestOutputMatchEndToEndOffsetThreadsFromStore reproduces the T2 attach flow that
// the store-derived end offset exists to make correct: a running job's output store
// already holds bytes the matcher was never fed (the watch did not exist while they
// were produced), attach sets the scan offset to that lifetime length, and live
// output is then appended via the real appendJobOutput -> feedJobOutput path.
//
// The byte counts are chosen so the two feed strategies diverge: the matcher-local
// 0-based counter the old Feed wrapper maintained would compute an end offset at or
// below the scan offset for the first live chunk and SILENTLY DISCARD it, never
// firing on live output; the store's lifetime Len() is already past the scan offset,
// so the production FeedAt path fires. Reverting feedJobOutput's FeedAt(chunk,
// endOffset) call to Feed(chunk) makes this test fail at the "first live chunk must
// fire" assertion.
func TestOutputMatchEndToEndOffsetThreadsFromStore(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	output := jm.running[rec.JobID].output

	// Pre-watch output: 100 lifetime bytes the matcher never sees. appendJobOutput
	// feeds only installed watches, and none exists yet, so the store advances while
	// any future matcher's internal counter stays at 0 -- the exact pre-attach state.
	preExisting := bytes.Repeat([]byte("x"), 100)
	if _, err := jm.appendJobOutput(rec.JobID, output, preExisting); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}
	if got := output.Len(); got != 100 {
		t.Fatalf("store lifetime length after pre-watch append = %d, want 100", got)
	}
	if len(notified) != 0 {
		t.Fatalf("pre-watch output must not fire (no watch installed); got %d", len(notified))
	}

	// Attach: install the watch (its matcher's feedOffset starts at 0, having seen
	// none of the 100 pre-existing bytes) and set the scan offset to the current
	// lifetime length, marking those 100 bytes as already covered.
	if _, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := jm.watches[watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: ""}]
	if cfg == nil || cfg.outputMatcher == nil {
		t.Fatal("output_match watch not installed")
	}
	const scanOffset = 100
	if output.Len() != scanOffset {
		t.Fatalf("scan offset must equal current lifetime length; Len()=%d, scanOffset=%d", output.Len(), scanOffset)
	}
	cfg.outputMatcher.SetScanOffset(scanOffset)

	// First live chunk (13 bytes). Its store lifetime end is 113 > scanOffset, so
	// FeedAt fires. The stale 0-based counter would put its end at 13 <= scanOffset
	// and discard it -- this assertion is what catches a Feed regression.
	live := []byte("server READY\n")
	if len(live) > scanOffset {
		t.Fatalf("test setup: live chunk (%d bytes) must be <= scanOffset (%d) so a stale 0-based counter would wrongly discard it", len(live), scanOffset)
	}
	if _, err := jm.appendJobOutput(rec.JobID, output, live); err != nil {
		t.Fatalf("live append: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("first live chunk past the scan offset must fire once via the real path; got %d", len(notified))
	}

	// A second live chunk fires again, confirming the offset keeps advancing with
	// the store across successive appends.
	if _, err := jm.appendJobOutput(rec.JobID, output, []byte("still READY\n")); err != nil {
		t.Fatalf("second live append: %v", err)
	}
	if len(notified) != 2 {
		t.Fatalf("second live chunk must fire again; got %d total", len(notified))
	}
}

// TestOutputMatchDropsOnEndOffsetRegression confirms the monotonicity guard: a
// chunk whose end offset regresses versus the last seen offset for the job is
// dropped (no match) and raises exactly one warning notification.
func TestOutputMatchDropsOnEndOffsetRegression(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	// First feed at offset 200 fires and arms the last-seen offset.
	jm.feedJobOutput(rec.JobID, []byte("server ready\n"), 200)
	if len(notified) != 1 {
		t.Fatalf("first feed must fire once; got %d", len(notified))
	}
	notified = notified[:0]

	// A regressed end offset (100 < 200) must drop the chunk before the matcher
	// and raise exactly one warning notification.
	jm.feedJobOutput(rec.JobID, []byte("server ready\n"), 100)
	if len(notified) != 1 {
		t.Fatalf("a regressed feed must enqueue exactly one warning; got %d: %+v", len(notified), notified)
	}
	if !strings.Contains(notified[0].Reason, "offset") {
		t.Fatalf("regression warning reason = %q, want it to mention the offset regression", notified[0].Reason)
	}
}

// TestAttachScanFiresOnceForAlreadyPrintedToken proves the level-trigger: a
// watch attached to a running job whose retained output ALREADY contains the
// pattern on several lines fires exactly once at attach (not once per matching
// line), the fire carries the LAST matching line, and the create result reports
// fired=true (spec §7.1 "Running target" + "Attach-scan fire cardinality").
func TestAttachScanFiresOnceForAlreadyPrintedToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	// Three matching lines retained BEFORE the watch is configured. No watch exists,
	// so appendJobOutput advances the store but fires nothing.
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, []byte("ready\nready\nready\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}
	if len(notified) != 0 {
		t.Fatalf("pre-watch output must not fire (no watch installed); got %d", len(notified))
	}

	res, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if !res.Fired {
		t.Fatal("create result must report fired=true when retained output already matches")
	}
	if len(notified) != 1 {
		t.Fatalf("attach scan must fire exactly once regardless of matching-line count; got %d", len(notified))
	}
	if notified[0].Reason != "output_match: ready" {
		t.Fatalf("attach fire reason = %q, want \"output_match: ready\" (the last matching line)", notified[0].Reason)
	}
}

// TestAttachScanSendArmFiresOnce is the send-arm counterpart: a sidecar watch
// (send.to=delegate) attached to a running job with already-printed output
// records exactly one pending send whose trigger carries the last matching line,
// and the create result reports fired=true.
func TestAttachScanSendArmFiresOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(jobNotification) {}

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, []byte("ready one\nready two\nready three\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}

	res, err := jm.configureWatch(watchArgs{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watchSendArgs{To: runtimeMessageAliasCaller},
	})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if !res.Fired {
		t.Fatal("create result must report fired=true for a sidecar attach-scan match")
	}

	jm.mu.Lock()
	cfg := jm.watches[watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: runtimeMessageAliasCaller}]
	var pendingCount int
	var lastReason string
	if cfg != nil {
		pendingCount = len(cfg.pending)
		for _, state := range cfg.pending {
			lastReason = state.TriggerReason
		}
	}
	jm.mu.Unlock()
	if pendingCount != 1 {
		t.Fatalf("attach scan must record exactly one pending send; got %d", pendingCount)
	}
	if lastReason != "output_match: ready three" {
		t.Fatalf("pending send trigger = %q, want \"output_match: ready three\" (the last matching line)", lastReason)
	}
}

// TestAttachScanTokenStraddlingBoundaryFiresOnce drives the no-double-fire-across
// -the-seam case under -race: a partial token is retained at attach (no newline),
// the watch attaches (seeding the carry + scan offset), then the rest of the
// token arrives via the real appendJobOutput->feedJobOutput path. The token must
// fire EXACTLY once — the attach scan sees no complete matching line, and the
// live FeedAt completes the seeded carry into one match.
func TestAttachScanTokenStraddlingBoundaryFiresOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	output := jm.running[rec.JobID].output
	// Partial token with no newline retained before attach.
	if _, err := jm.appendJobOutput(rec.JobID, output, []byte("rea")); err != nil {
		t.Fatalf("partial append: %v", err)
	}

	res, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	// The retained tail "rea" is not a complete matching line, so the attach scan
	// fires nothing; the carry seed carries "rea" forward.
	if res.Fired {
		t.Fatal("create result must report fired=false: no complete matching line at attach")
	}
	if len(notified) != 0 {
		t.Fatalf("attach scan must not fire on an unterminated partial token; got %d", len(notified))
	}

	// The rest of the token arrives through the real append path; the seeded carry
	// completes "ready" and fires exactly once.
	if _, err := jm.appendJobOutput(rec.JobID, output, []byte("dy\n")); err != nil {
		t.Fatalf("completion append: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("straddling token must fire exactly once via the carry+FeedAt seam; got %d", len(notified))
	}
	if notified[0].Reason != "output_match: ready" {
		t.Fatalf("seam fire reason = %q, want \"output_match: ready\"", notified[0].Reason)
	}
}

// TestAttachScanNoMatchThenLiveFires proves the empty case and that the live path
// still works after a no-fire attach: a running job with NO output gets an
// output_match watch (fired=false, no notification), then matching output appended
// through the real path fires once.
func TestAttachScanNoMatchThenLiveFires(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	output := jm.running[rec.JobID].output

	res, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "(?i)ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if res.Fired {
		t.Fatal("create result must report fired=false when nothing is retained")
	}
	if len(notified) != 0 {
		t.Fatalf("attach scan on empty output must not fire; got %d", len(notified))
	}

	if _, err := jm.appendJobOutput(rec.JobID, output, []byte("server READY\n")); err != nil {
		t.Fatalf("live append: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("live matching output must fire once after a no-match attach; got %d", len(notified))
	}
}

// TestAttachScanIdempotentReinstallDoesNotRefire pins that re-installing the
// identical watch (the idempotent no-op path) does NOT re-scan or re-fire: only a
// FRESH concrete-running output_match install scans.
func TestAttachScanIdempotentReinstallDoesNotRefire(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, []byte("ready\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}

	first, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure first: %v", err)
	}
	if !first.Fired || len(notified) != 1 {
		t.Fatalf("first install must fire once; fired=%v notifications=%d", first.Fired, len(notified))
	}

	// Identical re-install is a no-op: it must not scan again.
	second, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure second: %v", err)
	}
	if second.Fired {
		t.Fatal("idempotent re-install must report fired=false (no fresh matcher installed)")
	}
	if len(notified) != 1 {
		t.Fatalf("idempotent re-install must not re-fire; total notifications = %d, want 1", len(notified))
	}
}

func TestConcreteWatchExpiresOnTerminal(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(jobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	_, _ = jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "ready"})
	if jm.watchCount() != 1 {
		t.Fatalf("watch not registered")
	}
	code := 0
	jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code)
	if jm.watchCount() != 0 {
		t.Errorf("a concrete-job watch must expire when the job goes terminal; count = %d", jm.watchCount())
	}
}

func TestSessionWatchSurvivesAJobTerminal(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(jobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	installWatchBelowValidation(t, jm, watchArgs{Target: "caller", Events: []string{"communicate"}})
	code := 0
	jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code)
	if jm.watchCount() != 1 {
		t.Errorf("a session-alias watch must survive a job going terminal; count = %d", jm.watchCount())
	}
}

func TestConcreteWatchFlushesBeforeTerminalNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var order []string
	jm.enqueue = func(n jobNotification) {
		if n.Status == jobNotificationEventWatch {
			order = append(order, "watch")
		} else {
			order = append(order, "terminal")
		}
	}

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, []byte("server ready")); err != nil {
		t.Fatalf("append: %v", err)
	}

	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if strings.Join(order, ",") != "watch,terminal" {
		t.Fatalf("notification order = %v, want watch before terminal", order)
	}
}

func TestProgressTimerFiresPeriodically(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	fired := make(chan struct{}, 16)
	jm.enqueue = func(jobNotification) { fired <- struct{}{} }

	// A repeating timer, not a concrete-job progress watch: this test pins that
	// the ticker itself is periodic, and a timer's cadence is time rather than
	// output, so every tick delivers. A concrete-job progress tick with no new
	// output deliberately coalesces (see watch_progress_coalesce_test.go), so it
	// could not prove periodicity through delivered notifications.
	res, err := jm.configureWatch(watchArgs{Target: "caller", Source: "self", RepeatSeconds: 60})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(res.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatalf("timer %s was not registered", res.WatchID)
	}
	// configureWatch enforces a 60 s repeat floor; bypass it by restarting the
	// goroutine directly at 10 ms so the test does not depend on wall-clock
	// seconds.
	closeWatchConfig(cfg)          // stop the slow goroutine; resets cfg.progressStop
	cfg.progressIntervalMS = 10    // 10 ms test-scoped interval
	stop := cfg.initProgressStop() // new stop channel
	jm.mu.Unlock()
	jm.startProgressTimer(key, cfg, stop)
	defer func() { close(stop) }() // ensure the timer goroutine exits

	// Collect 3 fires to prove the timer is periodic, not one-shot. The 10 ms
	// interval completes 3 ticks in ~30 ms; the 2 s per-fire bound gives ~66x
	// headroom and fails fast on a genuine hang. (Unrolled to three explicit
	// receives so a source-level guard can confirm the test reads `fired` at
	// least three times; a single loop body would read it once.)
	select {
	case <-fired:
		// periodic fire 1/3
	case <-time.After(2 * time.Second): // TRIPWIRE: 10ms interval × 3 ≈ 30ms; 2s only fires on a genuine hang.
		t.Fatal("progress timer fire 1/3 did not arrive within 2s")
	}
	select {
	case <-fired:
		// periodic fire 2/3
	case <-time.After(2 * time.Second): // TRIPWIRE: 10ms interval × 3 ≈ 30ms; 2s only fires on a genuine hang.
		t.Fatal("progress timer fire 2/3 did not arrive within 2s")
	}
	select {
	case <-fired:
		// periodic fire 3/3
	case <-time.After(2 * time.Second): // TRIPWIRE: 10ms interval × 3 ≈ 30ms; 2s only fires on a genuine hang.
		t.Fatal("progress timer fire 3/3 did not arrive within 2s")
	}
}

func TestProgressTimerStopsOnClose(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	fired := make(chan jobNotification, 16)
	jm.enqueue = func(n jobNotification) { fired <- n }

	if _, err := jm.configureWatch(watchArgs{Target: "caller", ProgressIntervalMS: minWatchProgressIntervalMS}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	// Swap the timer to 10 ms so the test does not depend on wall-clock seconds.
	// configureWatch clamps progress_interval_ms to minWatchProgressIntervalMS (1 s);
	// restart the goroutine directly at 10 ms after installation.
	key := watchKey{VisibleSessionID: jm.sessionID, Target: "caller"}
	jm.mu.Lock()
	cfg := jm.watches[key]
	closeWatchConfig(cfg)          // stop the slow goroutine; resets cfg.progressStop
	cfg.progressIntervalMS = 10    // 10 ms test-scoped interval
	stop := cfg.initProgressStop() // close() will close this via closeWatchConfig
	jm.mu.Unlock()
	jm.startProgressTimer(key, cfg, stop)
	select {
	case n := <-fired:
		if n.JobID != "" {
			t.Fatalf("session progress notification job_id = %q, want empty", n.JobID)
		}
	// TRIPWIRE: the timer is set to a 10ms interval above; this only fires on
	// a genuine hang, not a slow machine.
	case <-time.After(30 * time.Second):
		t.Fatal("progress timer did not fire before close")
	}
	if err := jm.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	for {
		select {
		case <-fired:
		default:
			goto drained
		}
	}

drained:
	// close() must invoke closeWatchConfig which closes the stop channel, signalling
	// the goroutine to exit. If close(cfg.progressStop) were removed from
	// closeWatchConfig the channel would never close and this select would time out,
	// catching the goroutine-leak mutation.
	select {
	case <-stop:
	// TRIPWIRE: close() closes progressStop synchronously as part of
	// closeWatchConfig; this only fires on a genuine hang (the leak this test
	// guards against).
	case <-time.After(30 * time.Second):
		t.Fatal("close() did not close progressStop channel; goroutine would leak")
	}
	if count := jm.watchCount(); count != 0 {
		t.Fatalf("close must remove watches; count = %d", count)
	}
	select {
	case <-fired:
		t.Fatal("progress timer fired after close")
	// TRIPWIRE: negative wait -- asserts the stopped timer does NOT fire
	// again. There is no completion signal to await instead; kept short by
	// design since lengthening it only slows the suite without proving more.
	case <-time.After(50 * time.Millisecond):
	}
}

func TestWatchEventKindNamesResolve(t *testing.T) {
	t.Parallel()
	if len(WatchEventKindNames) != len(modelEventKinds) {
		t.Fatalf("WatchEventKindNames has %d names, modelEventKinds has %d", len(WatchEventKindNames), len(modelEventKinds))
	}
	for _, name := range WatchEventKindNames {
		if _, ok := modelEventKinds[name]; !ok {
			t.Errorf("WatchEventKindNames includes unresolved event kind %q", name)
		}
	}
}

func TestTerminalCatchupNoSendFiresNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\nline three\n")
	// Capture only post-finalize notifications: the job-completion notification
	// finalize enqueues is pre-existing and unrelated to catch-up.
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watchArgs{Target: jobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up: %v", err)
	}
	if res.Watching {
		t.Fatalf("terminal catch-up must not install a live watch: %+v", res)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup", res)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q", res.Status, jobstore.StatusCompleted)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count after catch-up = %d, want 0", jm.watchCount())
	}
	if len(notified) != 1 {
		t.Fatalf("catch-up notifications = %d, want exactly 1: %+v", len(notified), notified)
	}
	// The frame carries the LAST matching line.
	if !strings.Contains(notified[0].Reason, "output_match: server ready") {
		t.Fatalf("notification reason = %q, want last matching line", notified[0].Reason)
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("a no-send catch-up must enqueue no watch-send pending; got %+v", pending)
	}
}

// TestTerminalCatchupCarriesTheNote pins that a note does not disqualify a
// request from catch-up: a note is the watch's prose payload, not a trigger, so
// a noted output_match create on a terminal job is served the same scan and the
// note rides the notification that scan enqueues.
func TestTerminalCatchupCarriesTheNote(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\n")
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watchArgs{Target: jobID, OutputMatch: "ready", Note: "deploy gate"})
	if err != nil {
		t.Fatalf("configureWatch noted terminal catch-up: %v", err)
	}
	if !res.Fired || !res.TerminalCatchup || res.Watching {
		t.Fatalf("result = %+v, want fired+terminal_catchup without a live watch", res)
	}
	if len(notified) != 1 {
		t.Fatalf("catch-up notifications = %d, want exactly 1: %+v", len(notified), notified)
	}
	if notified[0].Note != "deploy gate" {
		t.Fatalf("notification note = %q, want %q", notified[0].Note, "deploy gate")
	}
	if block := formatJobNotificationBlock(notified[0], notificationExcerpt{}, transcriptReaderAbsent); !strings.Contains(block, "Note: deploy gate") {
		t.Fatalf("catch-up block lacks the note:\n%s", block)
	}
}

// TestTerminalCatchupNoMatchReportsTerminalCatchup covers spec §7.1: a terminal
// output_match-only watch whose retained output does NOT match reports
// terminal_catchup with fired=false and enqueues nothing.
func TestTerminalCatchupNoMatchReportsTerminalCatchup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "nothing interesting here\n")
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watchArgs{Target: jobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up: %v", err)
	}
	if res.Watching || res.Fired {
		t.Fatalf("result = %+v, want watching=false fired=false", res)
	}
	if !res.TerminalCatchup {
		t.Fatalf("result = %+v, want terminal_catchup=true", res)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q", res.Status, jobstore.StatusCompleted)
	}
	if len(notified) != 0 {
		t.Fatalf("a no-match catch-up must enqueue nothing; got %+v", notified)
	}
}

// TestTerminalCatchupFinalUnterminatedLineFires covers spec §7.1's terminal
// catch-up on output with no trailing newline: the job is dead and nothing will
// ever complete the tail, so a match in it must still count. The windowed scanner
// has no notion of an unterminated line, so catch-up and the attach scan agree
// here rather than diverging as they once did.
func TestTerminalCatchupFinalUnterminatedLineFires(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	// Note: NO trailing newline on the matching final line.
	jobID := terminalShellWithOutput(t, jm, "warming up\nserver ready")
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watchArgs{Target: jobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up: %v", err)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup for unterminated final matching line", res)
	}
	if len(notified) != 1 || !strings.Contains(notified[0].Reason, "output_match: server ready") {
		t.Fatalf("notifications = %+v, want one final-line match", notified)
	}
}

// TestTerminalCatchupRejectsEventsCondition covers spec §7.1: catch-up applies
// ONLY to pure output_match-only and pure progress_interval_ms requests.
// A terminal target carrying events or mixed trigger shapes still fails
// target_terminal (nothing can ever fire) and installs no watch and no
// catch-up. A time field is the same story: catch-up must not swallow a
// request the timer rules would reject, or the model gets a terminal_catchup
// result instead of a correction. A note is NOT a trigger, so it does not
// disqualify a request; see TestTerminalCatchupCarriesTheNote.
func TestTerminalCatchupRejectsEventsCondition(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }
	jobID := terminalShellWithOutput(t, jm, "server ready\n")

	for _, tc := range []struct {
		name string
		args watchArgs
	}{
		{"events only", watchArgs{Target: jobID, Events: []string{"communicate"}}},
		{"output_match plus events", watchArgs{Target: jobID, OutputMatch: "ready", Events: []string{"communicate"}}},
		{"output_match plus progress", watchArgs{Target: jobID, OutputMatch: "ready", ProgressIntervalMS: 1000}},
		{"output_match plus after_seconds", watchArgs{Target: jobID, OutputMatch: "ready", AfterSeconds: 600}},
		{"output_match plus repeat_seconds", watchArgs{Target: jobID, OutputMatch: "ready", RepeatSeconds: 300}},
		{"progress plus events", watchArgs{Target: jobID, ProgressIntervalMS: 1000, Events: []string{"communicate"}}},
		{"progress plus every", watchArgs{Target: jobID, ProgressIntervalMS: 1000, Every: 2}},
		{"progress plus event_filter", watchArgs{Target: jobID, ProgressIntervalMS: 1000, EventFilter: &watchEventFilter{ToolName: "read_file"}}},
		{"progress plus after_seconds", watchArgs{Target: jobID, ProgressIntervalMS: 1000, AfterSeconds: 600}},
		{"progress plus repeat_seconds", watchArgs{Target: jobID, ProgressIntervalMS: 1000, RepeatSeconds: 300}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(notified)
			res, err := jm.configureWatch(tc.args)
			if err == nil || !strings.Contains(err.Error(), "target_terminal") {
				t.Fatalf("result %+v err %v, want target_terminal", res, err)
			}
			if res.TerminalCatchup || res.Fired {
				t.Fatalf("ineligible terminal request must not catch-up: %+v", res)
			}
			if len(notified) != before {
				t.Fatalf("ineligible terminal request must enqueue nothing; new = %d", len(notified)-before)
			}
		})
	}
}

func TestTerminalCatchupProgressOnlyReturnsTerminalStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		status   jobstore.Status
		reason   string
		exitCode int
		note     string
	}{
		{name: "completed", status: jobstore.StatusCompleted, reason: "exit_zero", exitCode: 0},
		{name: "nonzero", status: jobstore.StatusCommandExitedNonzero, reason: "exit_nonzero", exitCode: 2},
		{name: "completed with note", status: jobstore.StatusCompleted, reason: "exit_zero", exitCode: 0, note: "build check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			rec, err := jm.createShell(createShellOpts{Command: "cargo test"})
			if err != nil {
				t.Fatalf("createShell: %v", err)
			}
			code := tc.exitCode
			if err := jm.finalize(rec.JobID, tc.status, tc.reason, &code); err != nil {
				t.Fatalf("finalize: %v", err)
			}
			var notified []jobNotification
			jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

			res, err := jm.configureWatch(watchArgs{
				Target:             rec.JobID,
				ProgressIntervalMS: 180000,
				Note:               tc.note,
			})
			if err != nil {
				t.Fatalf("configureWatch progress terminal catch-up: %v", err)
			}
			if res.Watching || res.Fired || !res.TerminalCatchup {
				t.Fatalf("result = %+v, want watching=false fired=false terminal_catchup=true", res)
			}
			if res.WatchID == "" {
				t.Fatalf("result = %+v, want non-empty watch_id", res)
			}
			if res.Status != string(tc.status) || res.Reason != tc.reason {
				t.Fatalf("status/reason = (%q, %q), want (%q, %q)", res.Status, res.Reason, tc.status, tc.reason)
			}
			if jm.watchCount() != 0 {
				t.Fatalf("watch count after catch-up = %d, want 0", jm.watchCount())
			}
			if len(notified) != 0 {
				t.Fatalf("progress terminal catch-up must enqueue no ticks or notifications; got %+v", notified)
			}
			if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
				t.Fatalf("progress terminal catch-up must enqueue no watch sends; got %+v", pending)
			}
		})
	}
}

func TestTerminalCatchupProgressOnlyRespectsValidationBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("negative progress interval", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		jobID := terminalShellWithOutput(t, jm, "done\n")
		res, err := jm.configureWatch(watchArgs{Target: jobID, ProgressIntervalMS: -1})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("result %+v err %v, want invalid_request", res, err)
		}
		if res.TerminalCatchup || jm.watchCount() != 0 {
			t.Fatalf("invalid negative interval must not catch up or install watch: %+v", res)
		}
	})

	t.Run("invalid send target", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		jobID := terminalShellWithOutput(t, jm, "done\n")
		res, err := jm.configureWatch(watchArgs{
			Target:             jobID,
			ProgressIntervalMS: 5000,
			Send:               &watchSendArgs{To: "job_not_a_delegate"},
		})
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("result %+v err %v, want invalid_request", res, err)
		}
		if res.TerminalCatchup || jm.watchCount() != 0 {
			t.Fatalf("invalid send target must not catch up or install watch: %+v", res)
		}
	})

	t.Run("missing job", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		res, err := jm.configureWatch(watchArgs{Target: "job_missing", ProgressIntervalMS: 5000})
		if !errors.Is(err, errWatchTargetNotFound) {
			t.Fatalf("result %+v err %v, want errWatchTargetNotFound", res, err)
		}
		if res.TerminalCatchup || jm.watchCount() != 0 {
			t.Fatalf("missing job must not catch up or install watch: %+v", res)
		}
	})

	t.Run("finalizing job stays target_terminal", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		rec, err := jm.createShell(createShellOpts{Command: "sleep 1"})
		if err != nil {
			t.Fatalf("createShell: %v", err)
		}
		jm.mu.Lock()
		jm.running[rec.JobID].finalize = &finalizeAttempt{done: make(chan struct{})}
		jm.mu.Unlock()

		res, err := jm.configureWatch(watchArgs{Target: rec.JobID, ProgressIntervalMS: 5000})
		if err == nil || !strings.HasPrefix(err.Error(), "target_terminal:") {
			t.Fatalf("result %+v err %v, want target_terminal", res, err)
		}
		if res.TerminalCatchup || jm.watchCount() != 0 {
			t.Fatalf("finalizing job must not catch up or install watch: %+v", res)
		}
	})
}

func TestTerminalCatchupInstallWatchRaceReturnsCatchup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	startedAt := jm.now()
	const jobID = "job_race_terminal"
	if err := jm.appendEvent(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   jm.sessionID,
		VisibleToSession: jm.sessionID,
		StartedAt:        &startedAt,
	}); err != nil {
		t.Fatalf("append start: %v", err)
	}

	res, err := jm.configureWatchWithHooks(
		watchArgs{Target: jobID, ProgressIntervalMS: 180000},
		watchConfigureHooks{
			beforeTargetRevalidate: func(string) {
				endedAt := jm.now()
				if finishErr := jm.appendEvent(jobstore.Event{
					Kind:    jobstore.EventJobFinished,
					TS:      endedAt,
					JobID:   jobID,
					Status:  jobstore.StatusCommandExitedNonzero,
					Reason:  "exit_nonzero",
					EndedAt: &endedAt,
				}); finishErr != nil {
					t.Fatalf("append finish during race: %v", finishErr)
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("configureWatchWithHooks race: %v", err)
	}
	if res.Watching || res.Fired || !res.TerminalCatchup {
		t.Fatalf("race result = %+v, want watching=false fired=false terminal_catchup=true", res)
	}
	if res.Status != string(jobstore.StatusCommandExitedNonzero) || res.Reason != "exit_nonzero" {
		t.Fatalf("race status/reason = (%q, %q), want (%q, %q)", res.Status, res.Reason, jobstore.StatusCommandExitedNonzero, "exit_nonzero")
	}
	if jm.watchCount() != 0 {
		t.Fatalf("watch count after race catch-up = %d, want 0", jm.watchCount())
	}
}

// TestTerminalCatchupNotFoundStillErrors covers spec §7.1: catch-up does not
// swallow target_not_found. An unknown target still fails target_not_found.
func TestTerminalCatchupNotFoundStillErrors(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.configureWatch(watchArgs{Target: "job_missing", OutputMatch: "ready"})
	if err == nil || !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("result %+v err %v, want target_not_found", res, err)
	}
	if res.TerminalCatchup {
		t.Fatalf("not-found must not report terminal_catchup: %+v", res)
	}
}

// TestMarshalWatchResultTerminalCatchupProjection covers spec §7.1: the new
// terminal_catchup/status/fired fields surface through the tool JSON projection
// for both the fired and not-fired arms.
func TestMarshalWatchResultTerminalCatchupProjection(t *testing.T) {
	t.Parallel()
	fired, err := marshalWatchResult(watchResult{
		Target:          "job_A",
		Watching:        false,
		Fired:           true,
		TerminalCatchup: true,
		Status:          "completed",
	}, 4096)
	if err != nil {
		t.Fatalf("marshal fired: %v", err)
	}
	var firedOut struct {
		Watching        bool   `json:"watching"`
		Fired           bool   `json:"fired"`
		TerminalCatchup bool   `json:"terminal_catchup"`
		Status          string `json:"status"`
		TranscriptRef   string `json:"transcript_ref"`
	}
	if err := json.Unmarshal(handlerJSON(t, fired), &firedOut); err != nil {
		t.Fatalf("unmarshal fired: %v (%s)", err, fired)
	}
	if firedOut.Watching || !firedOut.Fired || !firedOut.TerminalCatchup || firedOut.Status != "completed" || firedOut.TranscriptRef != "job:job_A" {
		t.Fatalf("fired projection = %+v, want fired+terminal_catchup+completed+job:job_A", firedOut)
	}
	firedState, ok := fired.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("fired result type = %T, want StateResult", fired)
	}
	for _, want := range []string{"terminal catch-up", "fired", "completed", "job:job_A"} {
		if !strings.Contains(firedState.Output, want) {
			t.Fatalf("fired model output missing %q: %s", want, firedState.Output)
		}
	}

	notFired, err := marshalWatchResult(watchResult{
		Target:          "job_A",
		Watching:        false,
		Fired:           false,
		TerminalCatchup: true,
		Status:          "failed",
		Reason:          "exit_nonzero",
	}, 4096)
	if err != nil {
		t.Fatalf("marshal not-fired: %v", err)
	}
	if !strings.Contains(string(handlerJSON(t, notFired)), `"terminal_catchup":true`) ||
		!strings.Contains(string(handlerJSON(t, notFired)), `"status":"failed"`) ||
		!strings.Contains(string(handlerJSON(t, notFired)), `"transcript_ref":"job:job_A"`) {
		t.Fatalf("not-fired projection = %s, want terminal_catchup+status+transcript_ref", notFired)
	}
	// Contract §7.1 promises "fired=false on none" — explicit, not omitted.
	if !strings.Contains(string(handlerJSON(t, notFired)), `"fired":false`) {
		t.Fatalf("not-fired projection must report explicit fired:false: %s", notFired)
	}
	notFiredState, ok := notFired.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("not-fired result type = %T, want StateResult", notFired)
	}
	for _, want := range []string{"terminal catch-up", "not fired", "failed", "exit_nonzero", "job:job_A"} {
		if !strings.Contains(notFiredState.Output, want) {
			t.Fatalf("not-fired model output missing %q: %s", want, notFiredState.Output)
		}
	}
}

// TestOutputMatchFiresInsideOneEnormousLine is the incident this scanner exists
// to fix: a job whose output is one 10KB line with no newline in it. The old
// line-assembly matcher dropped any line over its cap, so the watch produced
// zero matches and the caller waited forever. Real store, real append path.
func TestOutputMatchFiresInsideOneEnormousLine(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "BUILD_DONE"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	output := jm.running[rec.JobID].output
	blob := strings.Repeat("=", 5000) + "BUILD_DONE" + strings.Repeat("=", 5000)
	for off := 0; off < len(blob); off += 1024 {
		end := min(off+1024, len(blob))
		if _, err := jm.appendJobOutput(rec.JobID, output, []byte(blob[off:end])); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	if len(notified) != 1 {
		t.Fatalf("a token inside a 10KB single line fired %d notifications, want 1", len(notified))
	}
	if !strings.Contains(notified[0].Reason, "BUILD_DONE") {
		t.Fatalf("notification reason = %q, want it to carry the match", notified[0].Reason)
	}
}

// TestTerminalCatchupFiresInsideOneEnormousLine is the incident on the TERMINAL
// path: a job that has already finished, whose output is one >4KB line with the
// token buried in it. Catch-up used to scan through the line-based grep, which
// skips any line over maxJobGrepLineBytes, so the catch-up the docs point agents
// at was exactly as blind as the live watch used to be.
func TestTerminalCatchupFiresInsideOneEnormousLine(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	blob := strings.Repeat("=", 5000) + "BUILD_DONE" + strings.Repeat("=", 5000)
	jobID := terminalShellWithOutput(t, jm, blob)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watchArgs{Target: jobID, OutputMatch: "BUILD_DONE"})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up: %v", err)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup for a token inside a 10KB single line", res)
	}
	if len(notified) != 1 {
		t.Fatalf("terminal catch-up fired %d notifications, want exactly 1", len(notified))
	}
	if !strings.Contains(notified[0].Reason, "BUILD_DONE") {
		t.Fatalf("notification reason = %q, want it to carry the match", notified[0].Reason)
	}
}

// TestOutputMatchFiresOnceAcrossAttachStreamAndTerminal pins that the offset
// dedup holds across all three scan paths for the SAME match: the attach-time
// level scan, the live feed that re-scans those bytes inside its window, and the
// job going terminal. One match, one notification, whichever path saw it first.
func TestOutputMatchFiresOnceAcrossAttachStreamAndTerminal(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	output := jm.running[rec.JobID].output
	// Pre-watch output holding the match, inside a line longer than the window
	// and with no terminator — every trap at once.
	if _, err := jm.appendJobOutput(rec.JobID, output, []byte(strings.Repeat("=", 5000)+"BUILD_DONE")); err != nil {
		t.Fatalf("append pre-watch output: %v", err)
	}

	// Attach: the level scan sees the already-retained match and fires once.
	if _, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "BUILD_DONE"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("attach scan fired %d notifications, want 1", len(notified))
	}

	// Live: more output arrives on the same never-terminated line, so the window
	// re-scans the already-fired bytes. It must not fire again.
	if _, err := jm.appendJobOutput(rec.JobID, output, []byte(strings.Repeat("=", 100))); err != nil {
		t.Fatalf("append live output: %v", err)
	}
	if len(notified) != 1 {
		t.Fatalf("live feed re-fired the attach-scanned match: %+v", notified)
	}

	// Terminal: the watch expires. The match must not be replayed.
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	for _, n := range notified[1:] {
		if strings.Contains(n.Reason, "BUILD_DONE") {
			t.Fatalf("terminal path replayed the match: %+v", notified)
		}
	}
}

// TestOutputMatchWatchOnJobWithNoOutputStoreIsLoud covers Step 3: a watchable
// running job whose output store is missing cannot be level-checked at all.
// isWatchableConcreteJobLocked only requires the job to be live and non-terminal,
// so run.output == nil is reachable — and it used to be a silent no-fire, leaving
// a watch that looks armed but can never see the output already produced. It now
// tells the caller.
func TestOutputMatchWatchOnJobWithNoOutputStoreIsLoud(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "sleep 30"})
	jm.mu.Lock()
	output := jm.running[rec.JobID].output
	jm.running[rec.JobID].output = nil
	jm.mu.Unlock()
	// Put the store back before teardown: the job still has to finalize normally.
	t.Cleanup(func() {
		jm.mu.Lock()
		if run := jm.running[rec.JobID]; run != nil {
			run.output = output
		}
		jm.mu.Unlock()
		finishRunningTestJob(t, jm, rec.JobID)
	})

	res, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "READY"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	// The watch still installs and stays live — only the level-trigger is lost.
	if !res.Watching {
		t.Fatalf("result = %+v, want the watch installed despite the unscannable target", res)
	}
	if res.Fired {
		t.Fatalf("result = %+v, want fired=false when the attach scan could not run", res)
	}
	if len(notified) != 1 || !strings.Contains(notified[0].Reason, "output_match attach scan skipped") {
		t.Fatalf("notifications = %+v, want one attach-scan-skipped warning", notified)
	}
}

func TestWatchQuietCommunicateDoesNotMatch(t *testing.T) {
	for _, wildcard := range []bool{false, true} {
		snap := watchEventSnapshot{
			targetActive: true, wildcardEvents: wildcard, eventKinds: map[events.EventKind]bool{events.EventToolCallEnd: true},
			triggerKind: events.EventToolCallEnd, triggerEvery: 2, eventCount: 1,
		}
		data := events.ToolCallEndData{ToolName: "communicate", ToolState: json.RawMessage(`{"communicate_quiet":true}`)}
		if got := evaluateWatchEvent(snap, events.SessionEvent{Kind: events.EventToolCallEnd, Data: data}); got.matched || got.eventCount != 1 {
			t.Errorf("wildcard=%v: successful quiet result matched or changed count: %+v", wildcard, got)
		}
		data.Error = "test failure"
		if got := evaluateWatchEvent(snap, events.SessionEvent{Kind: events.EventToolCallEnd, Data: data}); !got.matched || got.eventCount != 2 {
			t.Errorf("wildcard=%v: failed call did not match: %+v", wildcard, got)
		}
	}
}
