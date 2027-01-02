package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestEventWatchFiresAndNotifiesCaller(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"communicate"}})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"assistant.tool"},
		EventFilter: &watch.EventFilter{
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"*"}})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	if _, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}}); err != nil {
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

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

	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"job.notification"}})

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

	byJobID := map[string]delivery.JobNotification{}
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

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

	if _, err := jm.configureWatch(watch.Request{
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	if _, err := jm.configureWatch(watch.Request{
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
	jm.enqueue = func(delivery.JobNotification) { fires++ }

	installWatchBelowValidation(t, jm, watch.Request{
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
	jm.enqueue = func(delivery.JobNotification) { fires++ }
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"communicate"}})
	onSessionEventKD(jm, events.EventToolCallEnd, nil)
	if fires != 0 {
		t.Errorf("an unwatched event kind must not fire; fires = %d", fires)
	}
}

func TestConcreteJobEventWatchSendsFrame(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	_, err := jm.configureWatch(watch.Request{
		Target: rec.JobID,
		Events: []string{"assistant.tool"},
		Note:   "observe",
		Send:   &watch.Send{To: watch.Caller},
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
	if state.Key.ResolvedSendTo != watch.Caller {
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("booting\nserver READY\n")); err != nil {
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: ""})
	if cfg == nil || cfg.outputMatcher == nil {
		t.Fatal("output_match watch not installed")
	}

	// Mark the first 100 lifetime bytes as covered by an attach-time scan.
	const scanOffset = 100
	cfg.outputMatcher.SetScanOffset(scanOffset)

	// A chunk whose end offset is at or below the scan offset is already covered:
	// it must not fire.
	below := []byte("server ready\n")
	jm.feedJobOutputWithProvenance(rec.JobID, below, scanOffset, nil)
	if len(notified) != 0 {
		t.Fatalf("a chunk ending at the scan offset must not fire; got %d", len(notified))
	}

	// A later chunk whose end offset is past the scan offset must fire.
	above := []byte("server ready\n")
	jm.feedJobOutputWithProvenance(rec.JobID, above, scanOffset+int64(len(above)), nil)
	if len(notified) != 1 {
		t.Fatalf("a post-scan chunk must fire once; got %d", len(notified))
	}
}

// TestOutputMatchEndToEndOffsetThreadsFromStore reproduces the T2 attach flow that
// the store-derived end offset exists to make correct: a running job's output store
// already holds bytes the matcher was never fed (the watch did not exist while they
// were produced), attach sets the scan offset to that lifetime length, and live
// output is then appended via the real appendJobOutput -> feedJobOutputWithProvenance path.
//
// The byte counts are chosen so the two feed strategies diverge: the matcher-local
// 0-based counter the old Feed wrapper maintained would compute an end offset at or
// below the scan offset for the first live chunk and SILENTLY DISCARD it, never
// firing on live output; the store's lifetime Len() is already past the scan offset,
// so the production FeedAt path fires. Reverting feedJobOutputWithProvenance's FeedAt(chunk,
// endOffset) call to Feed(chunk) makes this test fail at the "first live chunk must
// fire" assertion.
func TestOutputMatchEndToEndOffsetThreadsFromStore(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	run, _, _ := jm.recordForRead(rec.JobID)
	output := run.Output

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
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: ""})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	// First feed at offset 200 fires and arms the last-seen offset.
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("server ready\n"), 200, nil)
	if len(notified) != 1 {
		t.Fatalf("first feed must fire once; got %d", len(notified))
	}
	notified = notified[:0]

	// A regressed end offset (100 < 200) must drop the chunk before the matcher
	// and raise exactly one warning notification.
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("server ready\n"), 100, nil)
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	// Three matching lines retained BEFORE the watch is configured. No watch exists,
	// so appendJobOutput advances the store but fires nothing.
	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("ready\nready\nready\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}
	if len(notified) != 0 {
		t.Fatalf("pre-watch output must not fire (no watch installed); got %d", len(notified))
	}

	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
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
	jm.enqueue = func(delivery.JobNotification) {}

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("ready one\nready two\nready three\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}

	res, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if !res.Fired {
		t.Fatal("create result must report fired=true for a sidecar attach-scan match")
	}

	jm.mu.Lock()
	cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: watch.Caller})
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
// token arrives via the real appendJobOutput->feedJobOutputWithProvenance path. The token must
// fire EXACTLY once — the attach scan sees no complete matching line, and the
// live FeedAt completes the seeded carry into one match.
func TestAttachScanTokenStraddlingBoundaryFiresOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	run, _, _ := jm.recordForRead(rec.JobID)
	output := run.Output
	// Partial token with no newline retained before attach.
	if _, err := jm.appendJobOutput(rec.JobID, output, []byte("rea")); err != nil {
		t.Fatalf("partial append: %v", err)
	}

	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	run, _, _ := jm.recordForRead(rec.JobID)
	output := run.Output

	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("ready\n")); err != nil {
		t.Fatalf("pre-watch append: %v", err)
	}

	first, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure first: %v", err)
	}
	if !first.Fired || len(notified) != 1 {
		t.Fatalf("first install must fire once; fired=%v notifications=%d", first.Fired, len(notified))
	}

	// Identical re-install is a no-op: it must not scan again.
	second, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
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
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	_, _ = jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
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
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"communicate"}})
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
	jm.enqueue = func(n delivery.JobNotification) {
		if n.Status == delivery.JobNotificationEventWatch {
			order = append(order, "watch")
		} else {
			order = append(order, "terminal")
		}
	}

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("server ready")); err != nil {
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
	jm.enqueue = func(delivery.JobNotification) { fired <- struct{}{} }

	// A repeating timer, not a concrete-job progress watch: this test pins that
	// the ticker itself is periodic, and a timer's cadence is time rather than
	// output, so every tick delivers. A concrete-job progress tick with no new
	// output deliberately coalesces (see watch_progress_coalesce_test.go), so it
	// could not prove periodicity through delivered notifications.
	res, err := jm.configureWatch(watch.Request{Target: "caller", Source: "self", RepeatSeconds: 60})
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
	// headroom and fails fast on a genuine hang.
	for fire := 1; fire <= 3; fire++ {
		select {
		case <-fired:
		case <-time.After(2 * time.Second):
			t.Fatalf("progress timer fire %d/3 did not arrive within 2s", fire)
		}
	}
}

func TestProgressTimerStopsOnClose(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	fired := make(chan delivery.JobNotification, 16)
	jm.enqueue = func(n delivery.JobNotification) { fired <- n }

	if _, err := jm.configureWatch(watch.Request{Target: "caller", ProgressIntervalMS: watch.MinProgressIntervalMS}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	// Swap the timer to 10 ms so the test does not depend on wall-clock seconds.
	// configureWatch clamps progress_interval_ms to minWatchProgressIntervalMS (1 s);
	// restart the goroutine directly at 10 ms after installation.
	key := watchKey{VisibleSessionID: jm.sessionID, Target: "caller"}
	jm.mu.Lock()
	cfg := jm.watches.Get(key)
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
	case <-time.After(30 * time.Second):
		t.Fatal("close() did not close progressStop channel; goroutine would leak")
	}
	if count := jm.watchCount(); count != 0 {
		t.Fatalf("close must remove watches; count = %d", count)
	}
	select {
	case <-fired:
		t.Fatal("progress timer fired after close")
	// Negative wait: asserts the stopped timer does NOT fire
	// again. There is no completion signal to await instead; kept short by
	// design since lengthening it only slows the suite without proving more.
	case <-time.After(50 * time.Millisecond):
	}
}

func TestWatchEventKindNamesResolve(t *testing.T) {
	t.Parallel()
	if len(WatchEventKindNames) != len(watch.ModelEventKinds) {
		t.Fatalf("WatchEventKindNames has %d names, watch.ModelEventKinds has %d", len(WatchEventKindNames), len(watch.ModelEventKinds))
	}
	for _, name := range WatchEventKindNames {
		if _, ok := watch.ModelEventKinds[name]; !ok {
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watch.Request{Target: jobID, OutputMatch: "ready"})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watch.Request{Target: jobID, OutputMatch: "ready", Note: "deploy gate"})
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
	if block := delivery.FormatJobNotificationBlock(notified[0], delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent); !strings.Contains(block, "Note: deploy gate") {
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watch.Request{Target: jobID, OutputMatch: "ready"})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watch.Request{Target: jobID, OutputMatch: "ready"})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	jobID := terminalShellWithOutput(t, jm, "server ready\n")

	for _, tc := range []struct {
		name string
		args watch.Request
	}{
		{"events only", watch.Request{Target: jobID, Events: []string{"communicate"}}},
		{"output_match plus events", watch.Request{Target: jobID, OutputMatch: "ready", Events: []string{"communicate"}}},
		{"output_match plus progress", watch.Request{Target: jobID, OutputMatch: "ready", ProgressIntervalMS: 1000}},
		{"output_match plus after_seconds", watch.Request{Target: jobID, OutputMatch: "ready", AfterSeconds: 600}},
		{"output_match plus repeat_seconds", watch.Request{Target: jobID, OutputMatch: "ready", RepeatSeconds: 300}},
		{"progress plus events", watch.Request{Target: jobID, ProgressIntervalMS: 1000, Events: []string{"communicate"}}},
		{"progress plus every", watch.Request{Target: jobID, ProgressIntervalMS: 1000, Every: 2}},
		{"progress plus event_filter", watch.Request{Target: jobID, ProgressIntervalMS: 1000, EventFilter: &watch.EventFilter{ToolName: "read_file"}}},
		{"progress plus after_seconds", watch.Request{Target: jobID, ProgressIntervalMS: 1000, AfterSeconds: 600}},
		{"progress plus repeat_seconds", watch.Request{Target: jobID, ProgressIntervalMS: 1000, RepeatSeconds: 300}},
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
			var notified []delivery.JobNotification
			jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

			res, err := jm.configureWatch(watch.Request{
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
		res, err := jm.configureWatch(watch.Request{Target: jobID, ProgressIntervalMS: -1})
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
		res, err := jm.configureWatch(watch.Request{
			Target:             jobID,
			ProgressIntervalMS: 5000,
			Send:               &watch.Send{To: "job_not_a_delegate"},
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
		res, err := jm.configureWatch(watch.Request{Target: "job_missing", ProgressIntervalMS: 5000})
		if !errors.Is(err, watch.ErrTargetNotFound) {
			t.Fatalf("result %+v err %v, want watch.ErrTargetNotFound", res, err)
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
		run := jm.runs.Get(rec.JobID)
		run.Finalize = &job.FinalizeAttempt{Done: make(chan struct{})}
		jm.mu.Unlock()

		res, err := jm.configureWatch(watch.Request{Target: rec.JobID, ProgressIntervalMS: 5000})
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
		watch.Request{Target: jobID, ProgressIntervalMS: 180000},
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
	res, err := jm.configureWatch(watch.Request{Target: "job_missing", OutputMatch: "ready"})
	if err == nil || !strings.Contains(err.Error(), "target_not_found") {
		t.Fatalf("result %+v err %v, want target_not_found", res, err)
	}
	if res.TerminalCatchup {
		t.Fatalf("not-found must not report terminal_catchup: %+v", res)
	}
}

// TestOutputMatchFiresInsideOneEnormousLine is the incident this scanner exists
// to fix: a job whose output is one 10KB line with no newline in it. The old
// line-assembly matcher dropped any line over its cap, so the watch produced
// zero matches and the caller waited forever. Real store, real append path.
func TestOutputMatchFiresInsideOneEnormousLine(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "BUILD_DONE"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	output := run.Output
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
// skips any line over its line-byte cap, so the catch-up the docs point agents
// at was exactly as blind as the live watch used to be.
func TestTerminalCatchupFiresInsideOneEnormousLine(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	blob := strings.Repeat("=", 5000) + "BUILD_DONE" + strings.Repeat("=", 5000)
	jobID := terminalShellWithOutput(t, jm, blob)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	res, err := jm.configureWatch(watch.Request{Target: jobID, OutputMatch: "BUILD_DONE"})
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
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	run, _, _ := jm.recordForRead(rec.JobID)
	output := run.Output
	// Pre-watch output holding the match, inside a line longer than the window
	// and with no terminator — every trap at once.
	if _, err := jm.appendJobOutput(rec.JobID, output, []byte(strings.Repeat("=", 5000)+"BUILD_DONE")); err != nil {
		t.Fatalf("append pre-watch output: %v", err)
	}

	// Attach: the level scan sees the already-retained match and fires once.
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "BUILD_DONE"}); err != nil {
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
// so run.Output == nil is reachable — and it used to be a silent no-fire, leaving
// a watch that looks armed but can never see the output already produced. It now
// tells the caller.
func TestOutputMatchWatchOnJobWithNoOutputStoreIsLoud(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "sleep 30"})
	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	output := run.Output
	run.Output = nil
	jm.mu.Unlock()
	// Put the store back before teardown: the job still has to finalize normally.
	t.Cleanup(func() {
		jm.mu.Lock()
		if run := jm.runs.Get(rec.JobID); run != nil {
			run.Output = output
		}
		jm.mu.Unlock()
		finishRunningTestJob(t, jm, rec.JobID)
	})

	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "READY"})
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

// storeEventKinds returns the kinds of every event journaled in jm's store.
func storeEventKinds(t *testing.T, jm *jobManager) []jobstore.EventKind {
	t.Helper()
	stored, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]jobstore.EventKind, 0, len(stored))
	for _, event := range stored {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func countEventKind(kinds []jobstore.EventKind, want jobstore.EventKind) int {
	n := 0
	for _, kind := range kinds {
		if kind == want {
			n++
		}
	}
	return n
}

// An output_match watch on a running job whose retained output cannot be read
// still installs and stays live, because the live feed will see later output.
// Only the level check for output that already exists is lost, and the watcher
// is told once instead of seeing a watch that looks armed.
func TestOutputMatchWatchOnJobWithUnreadableOutputInstallsAndWarns(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	if err := os.Remove(rec.OutputPath); err != nil {
		t.Fatal(err)
	}

	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "hit"})
	if err != nil {
		t.Fatalf("configureWatch: %v, want the watch installed despite the unreadable output", err)
	}
	if !res.Watching || res.Fired {
		t.Fatalf("result = %+v, want a live watch that did not fire", res)
	}
	if jm.watchCount() != 1 {
		t.Fatalf("live watches = %d, want the one just installed", jm.watchCount())
	}
	if len(notified) != 1 || notified[0].JobID != rec.JobID {
		t.Fatalf("notifications = %+v, want exactly one warning about the watched job", notified)
	}
}

// A catch-up on an already-finished job that cannot be served reports the
// failure to the caller and leaves nothing behind: no watch is registered, no
// watch notice is raised.
func TestTerminalCatchupFaultRegistersNoWatchAndNotifiesNoOne(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args func(jobID string) watch.Request
		is   error
		code string
	}{
		{"retained output is gone", func(jobID string) watch.Request { return watch.Request{Target: jobID, OutputMatch: "hit"} }, fs.ErrNotExist, ""},
		{"invalid output_match pattern", func(jobID string) watch.Request { return watch.Request{Target: jobID, OutputMatch: "["} }, nil, "invalid_request:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			var notified []delivery.JobNotification
			jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
			const jobID = "job_finished_without_output"
			journalFinishedJob(t, jm, jobID, filepath.Join(t.TempDir(), "gone.log"), 3)

			res, err := jm.configureWatch(tc.args(jobID))
			if err == nil {
				t.Fatalf("configureWatch = %+v, want the catch-up failure", res)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("error = %v, want %v", err, tc.is)
			}
			if !strings.HasPrefix(err.Error(), tc.code) {
				t.Fatalf("error = %v, want code %q", err, tc.code)
			}
			if res.Watching || res.Fired || jm.watchCount() != 0 {
				t.Fatalf("result = %+v with %d live watches, want nothing installed", res, jm.watchCount())
			}
			if n := countEventKind(storeEventKinds(t, jm), jobstore.EventWatchRegistered); n != 0 {
				t.Fatalf("journaled %d watch registrations for a failed catch-up", n)
			}
			if len(notified) != 0 {
				t.Fatalf("notifications = %+v, want none", notified)
			}
		})
	}
}

// Completing the expiry of a finished job's watches only tears down the watch
// objects it was handed. When the key has meanwhile been taken over by a
// replacement watch, that watch stays installed and nothing is recorded or
// announced for it.
func TestCompleteExpiredJobWatchesLeavesAReplacementInstalled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: "job_x"}
	expired := &watchConfig{target: "job_x", watchID: "wch_expired"}
	replacement := &watchConfig{target: "job_x", watchID: "wch_replacement"}

	jm.mu.Lock()
	jm.watches.Put(key, replacement)
	notices, deliveries := jm.completeExpiredJobWatchesLocked("job_x", []expiredJobWatch{{key: key, cfg: expired}}, nil)
	live := jm.watches.Get(key)
	recorded := len(jm.watchHistory)
	jm.mu.Unlock()

	if live != replacement {
		t.Fatalf("watch at the key = %p, want the replacement %p to stay installed", live, replacement)
	}
	if len(notices) != 0 || len(deliveries) != 0 || recorded != 0 {
		t.Fatalf("replacement produced %d notices, %d deliveries, %d history entries, want none", len(notices), len(deliveries), recorded)
	}

	// The same call tears the watch down when it is still the one installed.
	jm.mu.Lock()
	jm.watches.Put(key, expired)
	notices, _ = jm.completeExpiredJobWatchesLocked("job_x", []expiredJobWatch{{key: key, cfg: expired}}, nil)
	live = jm.watches.Get(key)
	recorded = len(jm.watchHistory)
	jm.mu.Unlock()
	if live != nil || recorded != 1 || len(notices) != 1 {
		t.Fatalf("installed expired watch: live=%v history=%d notices=%d, want it removed, recorded and announced", live, recorded, len(notices))
	}
}

// A send watch whose attach scan finds the pattern already printed counts that
// as the watch's fire: it stays installed, and it no longer reads as a watch
// that has yet to see its condition.
func TestAttachScanSendFireCountsAsAFireAndKeepsTheWatchLive(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("ready\n")); err != nil {
		t.Fatal(err)
	}

	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: watch.Caller}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Watching || !res.Fired {
		t.Fatalf("result = %+v, want a live watch that fired", res)
	}
	if jm.watchCount() != 1 || jm.hasLiveUnfiredWatchOnTarget(rec.JobID) {
		t.Fatalf("live watches = %d, unfired = %v, want one live watch that has fired", jm.watchCount(), jm.hasLiveUnfiredWatchOnTarget(rec.JobID))
	}
}

// newOutputWatchManager returns a job manager whose shell records never launch
// a process: createShell journals the record and opens its output file, and
// the tests append the output they want watched.
func newOutputWatchManager(t *testing.T) *jobManager {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() {
		jm.abandonRunningJobs()
		_ = jm.close()
	})
	return jm
}

func createJobWithOutput(t *testing.T, jm *jobManager, output string) *jobstore.JobRecord {
	t.Helper()
	rec, err := jm.createShell(createShellOpts{Command: "watch attach fixture"})
	if err != nil {
		t.Fatalf("create fixture shell: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	if run == nil || run.Output == nil {
		t.Fatalf("fixture job %q has no running output", rec.JobID)
	}
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte(output)); err != nil {
		t.Fatalf("append fixture output: %v", err)
	}
	return rec
}

func countNotificationsMentioning(notifications []delivery.JobNotification, text string) int {
	count := 0
	for _, notification := range notifications {
		if strings.Contains(notification.Reason, text) {
			count++
		}
	}
	return count
}

// Attaching an output_match watch scans the output that already exists and
// fires once for the last match. It does not replay the earlier matches, and
// later output fires the watch again exactly once per new match.
func TestOutputMatchAttachFiresOnceForTheLastExistingMatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }

	rec := createJobWithOutput(t, jm, "noise\nneedle first\nneedle final\n")
	result, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure attach watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("attach result = %+v, want a live watch that fired", result)
	}
	if len(notifications) != 1 || countNotificationsMentioning(notifications, "needle final") != 1 {
		t.Fatalf("attach notifications = %+v, want one notification for the last match", notifications)
	}

	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("needle live\n")); err != nil {
		t.Fatalf("append live output: %v", err)
	}
	if len(notifications) != 2 || countNotificationsMentioning(notifications, "needle live") != 1 {
		t.Fatalf("live notifications = %+v, want exactly one new match", notifications)
	}
}

// An attach-time match on a watch with a send sidecar leaves one pending
// delivery for the caller, carrying the matched output.
func TestOutputMatchAttachWithSendLeavesOnePendingDelivery(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec := createJobWithOutput(t, jm, "before\nneedle sidecar\n")
	result, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "needle",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure sidecar attach watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("sidecar attach result = %+v, want a live watch that fired", result)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].state.Key.ResolvedSendTo != watch.Caller || !strings.Contains(pending[0].state.TriggerReason, "needle sidecar") {
		t.Fatalf("pending deliveries = %+v, want one for the caller carrying the match", pending)
	}
}

// Watching a job that has already finished catches up once from its retained
// output and installs no live watch. With a send sidecar the catch-up leaves
// its delivery pending for the caller.
func TestOutputMatchOnAFinishedJobCatchesUpWithoutInstallingAWatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
	rec := createJobWithOutput(t, jm, "terminal needle-done")
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "fixture complete", nil); err != nil {
		t.Fatalf("finalize fixture: %v", err)
	}

	result, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure terminal catch-up: %v", err)
	}
	if result.Watching || !result.TerminalCatchup || !result.Fired || result.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("terminal catch-up result = %+v", result)
	}
	if len(notifications) == 0 || !strings.Contains(notifications[len(notifications)-1].Reason, "terminal needle-done") {
		t.Fatalf("terminal catch-up notifications = %+v, want the matched output", notifications)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("terminal catch-up left %d live watches", jm.watchCount())
	}

	sendResult, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "needle",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure terminal sidecar catch-up: %v", err)
	}
	if sendResult.Watching || !sendResult.TerminalCatchup || !sendResult.Fired {
		t.Fatalf("terminal sidecar catch-up result = %+v", sendResult)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].state.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("terminal sidecar pending = %+v, want one delivery for the caller", pending)
	}
}

// A match that is not newline-terminated still fires at attach time. When the
// job later finishes, the terminal flush does not deliver those bytes a second
// time, and the finished job keeps no live watch.
func TestOutputMatchWithoutNewlineFiresAtAttachAndIsNotReplayedAtFinish(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
	rec := createJobWithOutput(t, jm, "unterminated needle flush")

	result, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("unterminated attach result = %+v, want a live watch that fired", result)
	}
	if got := countNotificationsMentioning(notifications, "needle flush"); got != 1 {
		t.Fatalf("attach notifications = %+v, want one match", notifications)
	}

	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "fixture complete", nil); err != nil {
		t.Fatalf("finalize fixture: %v", err)
	}
	if got := countNotificationsMentioning(notifications, "needle flush"); got != 1 {
		t.Fatalf("notifications after finish = %+v, want no replay of the match", notifications)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("finished job retained %d live watches", jm.watchCount())
	}
}

// Each level needs a distinct valid session ID for job ID generation.
const (
	testRootSessionID        = "02wMz5Txv47YP64RR3B9YJ"
	testChildSessionID       = "02wMz5Txv2enqVTitaig6F"
	testCoordinatorSessionID = "02wMz5Txv5aIxgf9yVdd0N"
	testWorkerSessionID      = "02wMz5Txv733WHFsVy66SR"
)

// newWatchTreeSession builds one live session node for a descendant watch
// journey: a job manager with its own store and a subagent manager, closed at
// cleanup.
func newWatchTreeSession(t *testing.T, sessionID string) *Session {
	t.Helper()
	jm := newWalkJobManager(t, sessionID)
	t.Cleanup(func() { _ = jm.closeStoreOnly() })
	return &Session{id: sessionID, jobManager: jm, subagents: newSubagentManager(nil)}
}

// linkWatchDescendant attaches child below parent as a live subagent whose
// jobs forward to the parent, with parentJobID naming the parent delegate job.
func linkWatchDescendant(parent, child *Session, parentJobID string) {
	child.jobManager.forward = parent.jobManager.forwardEvent
	child.jobManager.parentJobID = parentJobID
	parent.subagents.track(&subagent{id: child.ID(), sess: child, status: SubagentRunning})
}

// startWatchTargetShell creates the running shell job a descendant watch
// targets, finishing it at cleanup before its owner's store closes.
func startWatchTargetShell(t *testing.T, s *Session, description string) string {
	t.Helper()
	rec, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: description})
	if err != nil {
		t.Fatalf("create %s shell: %v", description, err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, rec.JobID) })
	return rec.JobID
}

// loadWatchRecords reads the durable watch registry persisted in jm's job
// store.
func loadWatchRecords(t *testing.T, jm *jobManager) map[string]*jobstore.WatchRecord {
	t.Helper()
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	return watches
}

func TestJobWatchAllowsDirectChildConcreteJobSourceAndManagesIt(t *testing.T) {
	t.Parallel()
	root := newWatchTreeSession(t, testRootSessionID)
	child := newWatchTreeSession(t, testChildSessionID)
	linkWatchDescendant(root, child, "job_root_delegate_child")

	childJobID := startWatchTargetShell(t, child, "child job")

	out, err := jobWatchTool(root, map[string]any{
		"operation":    "create",
		"source":       childJobID,
		"output_match": "READY",
	}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool create: %v", err)
	}
	state := out.(tooldefs.StateResult).State.(watch.ToolResult)
	if state.Source != childJobID || !state.Watching || state.Send != nil {
		t.Fatalf("watch state = %+v, want direct child source watching without public send", state)
	}

	listOut, err := jobWatchTool(root, map[string]any{"operation": "list"}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool list: %v", err)
	}
	list := listOut.(tooldefs.StateResult).State.(watch.ListResult)
	if list.Count != 1 || len(list.Watches) != 1 {
		t.Fatalf("watch list = %+v, want one forwarded watch", list)
	}
	if list.Watches[0].WatchID != state.WatchID || list.Watches[0].Source != childJobID || !list.Watches[0].Watching {
		t.Fatalf("watch list row = %+v, want forwarded watch %s on %s", list.Watches[0], state.WatchID, childJobID)
	}

	inspectOut, err := jobWatchTool(root, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool inspect: %v", err)
	}
	inspect := inspectOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if inspect.WatchID != state.WatchID || inspect.Source != childJobID || !inspect.Watching {
		t.Fatalf("watch inspect = %+v, want forwarded watch", inspect)
	}

	childWatches := loadWatchRecords(t, child.jobManager)
	record := childWatches[state.WatchID]
	if len(childWatches) != 1 || record == nil || !record.Active {
		t.Fatalf("child owner watch records = %+v, want the active ancestor-owned watch", childWatches)
	}
	if record.Target != childJobID || record.OwnerSessionID != child.ID() || record.VisibleSessionID != child.ID() ||
		record.ReceiverSessionID != root.ID() || record.ReceiverDelegateID != "" {
		t.Fatalf("child owner watch record = %+v, want target %q owned by %q and received by %q with no delegate",
			record, childJobID, child.ID(), root.ID())
	}

	childListOut, err := jobWatchTool(child, map[string]any{"operation": "list"}, 20000)
	if err != nil {
		t.Fatalf("child jobWatchTool list: %v", err)
	}
	childList := childListOut.(tooldefs.StateResult).State.(watch.ListResult)
	if childList.Count != 0 || len(childList.Watches) != 0 || len(childList.RecentWatches) != 0 {
		t.Fatalf("child owner watch list = %+v, want no ancestor-owned watch", childList)
	}
	childJobListOut, err := jobListTool(child, map[string]any{}, 20000)
	if err != nil {
		t.Fatalf("child jobListTool: %v", err)
	}
	childJobList := childJobListOut.(tooldefs.StateResult).State.(jobListResult)
	if len(childJobList.Watches) != 0 || len(childJobList.RecentWatches) != 0 {
		t.Fatalf("child owner job_list watches = %+v recent=%+v, want no ancestor-owned watch", childJobList.Watches, childJobList.RecentWatches)
	}
	childInspectOut, err := jobWatchTool(child, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("child jobWatchTool inspect: %v", err)
	}
	childInspect := childInspectOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if childInspect.Watching || childInspect.Source != "" {
		t.Fatalf("child owner inspect = %+v, want not found", childInspect)
	}
	// The child may NOT clear the root's ancestor-owned watch: the clear is
	// refused with an explicit error (not a success-shaped no-op) and the
	// watch stays armed for its owner.
	_, err = jobWatchTool(child, map[string]any{"operation": "clear", "watch_id": state.WatchID}, 20000)
	if err == nil {
		t.Fatal("child cleared an ancestor-owned watch")
	}
	code, detail, _ := strings.Cut(err.Error(), ":")
	if code != "invalid_request" || !strings.Contains(detail, state.WatchID) || !strings.Contains(detail, root.ID()) {
		t.Fatalf("clear refusal = %v, want invalid_request identifying watch %s and receiver %s", err, state.WatchID, root.ID())
	}
	childWatches = loadWatchRecords(t, child.jobManager)
	if len(childWatches) != 1 || childWatches[state.WatchID] == nil || !childWatches[state.WatchID].Active {
		t.Fatalf("child owner watch records after refused clear = %+v, want ancestor-owned watch intact", childWatches)
	}
	inspectOut, err = jobWatchTool(root, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("root inspect after child clear: %v", err)
	}
	inspect = inspectOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if inspect.WatchID != state.WatchID || inspect.Source != childJobID || !inspect.Watching {
		t.Fatalf("root inspect after child clear = %+v, want forwarded watch still active", inspect)
	}

	feedJob(child.jobManager, childJobID, []byte("server READY\n"))
	if got := root.drainJobNotifications(); len(got) != 1 || got[0].JobID != childJobID {
		t.Fatalf("root notifications after match = %+v, want one child job watch notification", got)
	}

	clearOut, err := jobWatchTool(root, map[string]any{"operation": "clear", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool clear: %v", err)
	}
	clearState := clearOut.(tooldefs.StateResult).State.(watch.ToolResult)
	if clearState.Watching || clearState.Source != childJobID {
		t.Fatalf("clear state = %+v, want cleared forwarded watch", clearState)
	}
	childWatches = loadWatchRecords(t, child.jobManager)
	record = childWatches[state.WatchID]
	if len(childWatches) != 1 || record == nil || record.Active || record.EndReason != "cleared" {
		t.Fatalf("child owner watch records after clear = %+v, want receiver-owned cleared history", childWatches)
	}
	recentOut, err := jobWatchTool(root, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("root inspect recent: %v", err)
	}
	recent := recentOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if recent.Watching || recent.Source != childJobID || recent.EndReason != "cleared" {
		t.Fatalf("root recent inspect = %+v, want receiver-owned cleared history", recent)
	}
	childListOut, err = jobWatchTool(child, map[string]any{"operation": "list"}, 20000)
	if err != nil {
		t.Fatalf("child list after clear: %v", err)
	}
	childList = childListOut.(tooldefs.StateResult).State.(watch.ListResult)
	if childList.Count != 0 || len(childList.Watches) != 0 || len(childList.RecentWatches) != 0 {
		t.Fatalf("child owner watch list after clear = %+v, want no receiver-owned history", childList)
	}
	childJobListOut, err = jobListTool(child, map[string]any{}, 20000)
	if err != nil {
		t.Fatalf("child jobListTool after clear: %v", err)
	}
	childJobList = childJobListOut.(tooldefs.StateResult).State.(jobListResult)
	if len(childJobList.Watches) != 0 || len(childJobList.RecentWatches) != 0 {
		t.Fatalf("child owner job_list watches after clear = %+v recent=%+v, want no receiver-owned history", childJobList.Watches, childJobList.RecentWatches)
	}
	childInspectOut, err = jobWatchTool(child, map[string]any{"operation": "inspect", "watch_id": state.WatchID}, 20000)
	if err != nil {
		t.Fatalf("child inspect after clear: %v", err)
	}
	childInspect = childInspectOut.(tooldefs.StateResult).State.(watch.InspectResult)
	if childInspect.Watching || childInspect.Source != "" || childInspect.EndReason != "" {
		t.Fatalf("child owner inspect after clear = %+v, want not found", childInspect)
	}

	feedJob(child.jobManager, childJobID, []byte("server READY again\n"))
	if got := root.drainJobNotifications(); len(got) != 0 {
		t.Fatalf("root notifications after clear = %+v, want none", got)
	}
}

func TestJobWatchAllowsDescendantConcreteJobSource(t *testing.T) {
	t.Parallel()
	root := newWatchTreeSession(t, testRootSessionID)
	coordinator := newWatchTreeSession(t, testCoordinatorSessionID)
	worker := newWatchTreeSession(t, testWorkerSessionID)
	linkWatchDescendant(root, coordinator, "job_root_delegate_coord")
	linkWatchDescendant(coordinator, worker, "job_coord_delegate_worker")

	workerJobID := startWatchTargetShell(t, worker, "worker job")

	const match = "READY"
	out, err := jobWatchTool(root, map[string]any{
		"operation":    "create",
		"source":       workerJobID,
		"output_match": match,
	}, 20000)
	if err != nil {
		t.Fatalf("jobWatchTool: %v", err)
	}
	state := out.(tooldefs.StateResult).State.(watch.ToolResult)
	if state.Source != workerJobID || !state.Watching {
		t.Fatalf("watch state = %+v, want descendant concrete source watching", state)
	}
	if state.Send != nil {
		t.Fatalf("watch state exposed send routing: %+v", state.Send)
	}
	workerWatches := loadWatchRecords(t, worker.jobManager)
	record := workerWatches[state.WatchID]
	if len(workerWatches) != 1 || record == nil || !record.Active {
		t.Fatalf("worker owner watch records = %+v, want the active ancestor-owned watch", workerWatches)
	}
	if record.Target != workerJobID || record.OwnerSessionID != worker.ID() || record.VisibleSessionID != worker.ID() ||
		record.ReceiverSessionID != root.ID() || record.ReceiverDelegateID != "" {
		t.Fatalf("worker owner watch record = %+v, want target %q owned by %q and received by %q with no delegate",
			record, workerJobID, worker.ID(), root.ID())
	}

	feedJob(worker.jobManager, workerJobID, []byte("worker "+match+"\n"))
	rootNotified := root.drainJobNotifications()
	if len(rootNotified) != 1 {
		t.Fatalf("root notifications = %+v, want one output-match notification", rootNotified)
	}
	if rootNotified[0].JobID != workerJobID {
		t.Fatalf("notification job_id = %q, want %q", rootNotified[0].JobID, workerJobID)
	}
	if rootNotified[0].OriginWatchID != state.WatchID || !strings.Contains(rootNotified[0].Reason, match) {
		t.Fatalf("notification = %+v, want output match from watch %s", rootNotified[0], state.WatchID)
	}
	if len(worker.drainJobNotifications()) != 0 {
		t.Fatal("descendant owner received the watcher notification; want ancestor watcher only")
	}

	// A genuinely unknown job_id keeps the bare target_not_found (the guidance is
	// precise — it does not over-broaden to every miss).
	_, err = jobWatchTool(root, map[string]any{
		"operation": "create",
		"source":    "job_does_not_exist_anywhere",
		"events":    []any{"job.notification"},
	}, 20000)
	if !errors.Is(err, watch.ErrTargetNotFound) {
		t.Fatalf("unknown job_id error = %v, want bare target_not_found", err)
	}
}

// watchChannelNotices filters the owner queue down to the frames a watch put on
// the watch channel; the target's own terminal job notification rides the same
// queue but is a different channel (and does not exist for a cross-session
// watcher at all).
func watchChannelNotices(notified []delivery.JobNotification) []delivery.JobNotification {
	var out []delivery.JobNotification
	for _, n := range notified {
		if n.Status == delivery.JobNotificationEventWatch {
			out = append(out, n)
		}
	}
	return out
}

// A watch whose condition never matched must not end in silence. The watching
// session has nothing else to wake on, so it reads as quiesced while it waits
// for a match that can no longer happen.
func TestWatchEndNoticeOnTerminalTargetForNeverFiredWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, _ := jm.createShell(createShellOpts{Command: "go test ./..."})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"}); err != nil {
		t.Fatalf("install: %v", err)
	}

	exit := -1
	if err := jm.finalize(rec.JobID, jobstore.StatusStopped, "run_timeout", &exit); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	notices := watchChannelNotices(notified)
	if len(notices) != 1 {
		t.Fatalf("watch-channel notices = %d (%+v), want exactly one end notice", len(notices), notices)
	}
	if notices[0].JobID != rec.JobID {
		t.Errorf("end notice job_id = %q, want %q", notices[0].JobID, rec.JobID)
	}
	for _, want := range []string{"watch ended", "status=stopped", "reason=run_timeout", "output_bytes=0", "condition never matched"} {
		if !strings.Contains(notices[0].Reason, want) {
			t.Errorf("end notice missing %q; got %q", want, notices[0].Reason)
		}
	}
}

// The cross-session shape the public job_watch tool actually produces: watching
// a descendant's job installs on the OWNER's manager with the requesting session
// as receiver (configureDescendantReceiverWatch). The target's job-stopped
// notification goes to the owner, never to that receiver, so the end notice is
// the only thing the watcher can ever hear — and it must land on the receiver's
// queue rather than the owner's.
func TestWatchEndNoticeRoutesToCrossSessionReceiver(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var ownerQueue, receiverQueue []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { ownerQueue = append(ownerQueue, n) }
	rec, _ := jm.createShell(createShellOpts{Command: "go test ./..."})
	if _, err := jm.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "(FAIL|ok  |PASS)",
		ReceiverSessionID: "S-observer",
		ReceiverNotify:    func(n delivery.JobNotification) { receiverQueue = append(receiverQueue, n) },
	}); err != nil {
		t.Fatalf("install: %v", err)
	}

	exit := -1
	if err := jm.finalize(rec.JobID, jobstore.StatusStopped, "run_timeout", &exit); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	notices := watchChannelNotices(receiverQueue)
	if len(notices) != 1 {
		t.Fatalf("receiver watch-channel notices = %d (%+v), want exactly one end notice", len(notices), notices)
	}
	for _, want := range []string{"watch ended", "status=stopped", "reason=run_timeout", "output_bytes=0", "condition never matched"} {
		if !strings.Contains(notices[0].Reason, want) {
			t.Errorf("end notice missing %q; got %q", want, notices[0].Reason)
		}
	}
	if owner := watchChannelNotices(ownerQueue); len(owner) != 0 {
		t.Errorf("owner watch-channel notices = %+v, want none (the notice belongs to the receiver)", owner)
	}
	// The owner's own job-stopped notification proves the queue was live, so the
	// assertion above is about routing rather than an empty run.
	if len(ownerQueue) == 0 {
		t.Error("owner queue is empty; it should still carry the target's own job-stopped notification")
	}
}

// TestDescendantReceiverWatchSurvivesJobManagerClose investigates issue #695's
// adversarial-review Finding 1: does a configureDescendantReceiverWatch-shaped
// watch (ReceiverSessionID set, ReceiverDelegateID empty) still deliver to its
// receiverNotify closure after its OWN job manager has gone through the close
// teardown Session.close() runs on every subagent in a dispose cascade
// (jobManager.closeRuntimeState)? If it does, a delegate that installed this
// watch on a descendant, then got disposed, remains a live receiver after
// dispose. If closeRuntimeState already tears the watch down, the hazard
// cannot reproduce this way.
//
// "armed" is the control: the identical watch, fired with no close in
// between, must reach the receiver -- proving the installed shape and the
// synthetic event actually exercise onSessionEvent's notify branch, so an
// empty queue in "after_close" is attributable to the close, not a setup
// mistake. Target is the session pseudo-target ("caller"), not a real shell
// job, so closeRuntimeState's running-job wait has nothing to wait for.
func TestDescendantReceiverWatchSurvivesJobManagerClose(t *testing.T) {
	t.Parallel()
	install := func(t *testing.T, jm *jobManager, receiverQueue *[]delivery.JobNotification) {
		t.Helper()
		if _, err := jm.configureWatch(watch.Request{
			Target:            watch.Caller,
			Events:            []string{"communicate"},
			ReceiverSessionID: "S-observer",
			ReceiverNotify:    func(n delivery.JobNotification) { *receiverQueue = append(*receiverQueue, n) },
		}); err != nil {
			t.Fatalf("install: %v", err)
		}
	}

	t.Run("armed", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var receiverQueue []delivery.JobNotification
		install(t, jm, &receiverQueue)

		jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate})

		if len(receiverQueue) == 0 {
			t.Fatal("receiver got no notification for a live watch -- setup does not exercise the notify branch, so the after_close case proves nothing")
		}
	})

	t.Run("after_close", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var receiverQueue []delivery.JobNotification
		install(t, jm, &receiverQueue)

		// Simulate the watch's own job manager closing as part of a dispose
		// cascade: Session.close() calls jobManager.closeRuntimeState(budgetCtx) on
		// every subagent it drains, including a descendant whose job manager
		// holds a watch keyed to some other (possibly disposed) session as
		// receiver.
		if err := jm.closeRuntimeState(context.Background()); err != nil {
			t.Fatalf("closeRuntimeState: %v", err)
		}

		jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate})

		if len(receiverQueue) != 0 {
			t.Fatalf("receiver got %d notification(s) after its watch's job manager closed: %+v -- the watch survived teardown and can still deliver to a torn-down receiver", len(receiverQueue), receiverQueue)
		}
	})
}

// The end notice is for watches that ended unheard. A watch that already
// delivered has told its watcher everything it promised, so a trailing notice
// would be pure noise.
func TestWatchThatFiredGetsNoEndNoticeOnTerminalTarget(t *testing.T) {
	t.Parallel()
	t.Run("notification watch", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		var notified []delivery.JobNotification
		jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
		rec, _ := jm.createShell(createShellOpts{Command: "x"})
		if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
			t.Fatalf("install: %v", err)
		}
		feedJob(jm, rec.JobID, []byte("server ready\n"))
		code := 0
		if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
			t.Fatalf("finalize: %v", err)
		}

		notices := watchChannelNotices(notified)
		if len(notices) != 1 {
			t.Fatalf("watch-channel notices = %d (%+v), want only the match", len(notices), notices)
		}
		if !strings.HasPrefix(notices[0].Reason, "output_match: ") {
			t.Errorf("notice = %q, want only the output_match fire", notices[0].Reason)
		}
	})

}

// The end notice is teardown, not a condition fire. recent_watches deliveries
// answers "did this watch's condition ever produce anything", which is exactly
// the zero the notice exists to explain; counting the notice would erase it.
func TestWatchEndNoticeIsNotCountedAsADelivery(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	hist := jm.recentWatchSummaries()
	if len(hist) != 1 {
		t.Fatalf("recent_watches = %+v, want one entry", hist)
	}
	if hist[0].Deliveries != 0 {
		t.Errorf("recent_watches deliveries = %d, want 0 (the end notice is not a condition fire)", hist[0].Deliveries)
	}
}

// When a job ends under a watch that never saw its condition, the watch's end
// notice is queued before the job's own terminal notice, so the watcher reads
// why the wait is over and then the outcome.
func TestJobFinishQueuesTheWatchEndNoticeBeforeTheTerminalNotice(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var order []bool
	jm.enqueue = func(n delivery.JobNotification) {
		order = append(order, n.Status == delivery.JobNotificationEventWatch)
	}
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "never printed"}); err != nil {
		t.Fatal(err)
	}

	code := 1
	if err := jm.finalize(rec.JobID, jobstore.StatusFailed, "exit_nonzero", &code); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || !order[0] || order[1] {
		t.Fatalf("queued notices (true = watch) = %v, want the watch end notice and then the terminal notice", order)
	}
}

func TestRestartParentWatchRetriesFirstPendingWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		intervening jobstore.EventKind
		restore     bool
		stop        bool
	}{
		{name: "journal recovers"},
		{name: "another receiver owns the head", intervening: jobstore.EventWatchSendPending},
		{name: "already dropped", intervening: jobstore.EventWatchSendDropped},
		{name: "restored head dropped", intervening: jobstore.EventWatchSendDropped, restore: true},
		{name: "receiver stopping", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStableWatchRuntimeBase(t, nil)
			path := transcriptPath(f.controller.stateDir, f.source.ID())
			writer, err := transcript.NewWriter(path, transcript.Header{SessionID: f.source.ID()})
			if err != nil {
				t.Fatal(err)
			}
			f.source.attachTranscript(writer, nil)
			t.Cleanup(func() { _ = f.source.closeAttachedTranscript() })
			parent, err := f.source.configureStableWatchOnSource("parent", delegateWatchSourceBinding{runtime: f.root}, requireDelegateWatchArgs(t))
			if err != nil {
				t.Fatal(err)
			}
			crashJobManager(t, f.rootJM)
			var diagnostics []delivery.JobNotification
			reopen := func() *jobManager {
				t.Helper()
				jm, err := newJobManagerNoSync(f.controller.stateDir, f.root.ID(), func(n delivery.JobNotification) { diagnostics = append(diagnostics, n) })
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = jm.closeStoreOnly() })
				jm.watchTree = f.controller
				return jm
			}
			jm := reopen()
			attempts := failAppendN(jm, jobstore.EventWatchSendPending, 1)
			if err := jm.noticeUnrestoredWatchEnds(); err != nil {
				t.Fatal(err)
			}
			if attempts.Load() != 1 || len(diagnostics) != 1 || diagnostics[0].OriginWatchID != parent.WatchID {
				t.Fatalf("first write: attempts=%d diagnostics=%+v", attempts.Load(), diagnostics)
			}
			pending := jm.pendingWatchSendDeliveries()
			if len(pending) != 1 || len(loadWatchSendRecord(t, jm).Pending) != 0 {
				t.Fatalf("want only an in-memory notice, got %+v", pending)
			}
			state := pending[0].state
			if !state.EndNotice || !state.StableReceiver || state.SourceDelegateID != "" || state.Key.WatchID != parent.WatchID {
				t.Fatalf("restart notice: %+v", state)
			}
			if tc.restore {
				if err := jm.store.Append(jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: jm.now(), WatchSend: &state}); err != nil {
					t.Fatal(err)
				}
				crashJobManager(t, jm)
				jm = reopen()
			}
			if tc.stop {
				if _, _, _, err := f.controller.StopSubtree(rootDelegateActor(f.root.ID()), state.ReceiverDelegateID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.intervening != "" {
				other := state
				if tc.intervening == jobstore.EventWatchSendPending {
					other.ReceiverSessionID = f.root.ID()
				}
				if err := jm.store.Append(jobstore.Event{Kind: tc.intervening, TS: jm.now(), WatchSend: &other}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.intervening != "" || tc.stop {
				before := len(loadJobStoreEvents(t, jm))
				if _, err := jm.drainWatchSends(""); (err != nil) == tc.stop {
					t.Fatalf("drain with stop=%t: %v", tc.stop, err)
				}
				if len(loadJobStoreEvents(t, jm)) != before || len(readAttentionTranscriptEntries(t, path)) != 0 || len(readAttentionTranscriptEntries(t, f.rootTranscriptPath)) != 0 {
					t.Fatal("stale drain wrote a frame or receiver attention")
				}
				return
			}
			for range 2 {
				if _, err := jm.drainWatchSends(""); err != nil {
					t.Fatal(err)
				}
			}
			entries := readAttentionTranscriptEntries(t, path)
			if len(entries) != 1 || entries[0].Turn.AttentionID != watch.StableAttentionID(state) || len(readAttentionTranscriptEntries(t, f.rootTranscriptPath)) != 0 {
				t.Fatal("expected exactly one restart attention at the receiver only")
			}
			log := loadJobStoreEvents(t, jm)
			if countExactWatchSendEvents(log, jobstore.EventWatchSendDelivered, state) != 1 || len(jobstore.FoldWatchSends(log).Pending) != 0 || jm.hasPendingWatchSends() {
				t.Fatal("restart notice did not settle exactly once")
			}
		})
	}
}

func TestRestartEndsWatchesRuntimeLostBeforeReconcileCanSeeThem(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	installed, err := original.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}
	crashJobManager(t, original)

	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	watches, err := restarted.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[installed.WatchID]
	if watch == nil {
		t.Fatalf("watch %q missing from durable registry after restart", installed.WatchID)
	}
	if watch.Active || watch.EndReason != "runtime_lost" {
		t.Errorf("watch after restart = %+v, want inactive runtime_lost", watch)
	}
}

func TestRestartSendsSystemNotificationForNoSendWatch(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := original.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"}); err != nil {
		t.Fatalf("install watch: %v", err)
	}
	crashJobManager(t, original)

	var notified []delivery.JobNotification
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) { notified = append(notified, n) })
	if notices := watchChannelNotices(notified); len(notices) != 1 || notices[0].Reason != callbackWatchesCancelledAtRestartMessage {
		t.Errorf("watch-channel notices after restart = %+v, want one callback-cancellation system notification", notices)
	}
	if pending := loadWatchSendRecord(t, restarted).Pending; len(pending) != 0 {
		t.Errorf("pending watch sends = %+v, want none for a no-send watch", pending)
	}
	if len(notified) != 2 || notified[0].JobID != rec.JobID {
		t.Fatalf("owner queue = %+v, want the target's job-stopped notification and cancellation notice", notified)
	}
}

// No-send watch delivery remains live-only by design. The durable registry names
// the receiver so restore can cancel the lost callback and route one explicit
// system notification to that agent; it does not reconstruct individual fires.
func TestNoSendReceiverWatchFiresWithoutLeavingDurableEvidence(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "npm run dev"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	var received []delivery.JobNotification
	installed, err := jm.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "ready",
		ReceiverSessionID: "S-parent",
		ReceiverNotify:    func(n delivery.JobNotification) { received = append(received, n) },
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	feedJob(jm, rec.JobID, []byte("server ready\n"))

	// It matched, and only the live callback knows.
	if len(watchChannelNotices(received)) != 1 {
		t.Fatalf("receiver notifications = %+v, want the one output_match fire", received)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[installed.WatchID]
	if watch == nil {
		t.Fatalf("watch %q missing from the durable registry", installed.WatchID)
	}
	// The registry names the receiver, so a restart can ask "whose watch was
	// this".
	if watch.ReceiverSessionID != "S-parent" {
		t.Errorf("registry receiver = %q, want S-parent", watch.ReceiverSessionID)
	}
	// No durable trace of the fire exists. The registry rows are the only events
	// this watch ever wrote.
	registryRows := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchID != installed.WatchID {
			continue
		}
		switch event.Kind {
		case jobstore.EventWatchRegistered, jobstore.EventWatchCleared:
			registryRows++
		default:
			t.Errorf("unexpected durable event %q for a no-send watch — callback cancellation does not reconstruct individual fires", event.Kind)
		}
	}
	// Guards the guard: a scan that matched nothing would pass the loop above
	// while proving nothing at all.
	if registryRows == 0 {
		t.Fatalf("scanned no events for watch %q; the evidence check above is vacuous", installed.WatchID)
	}
}

func TestRestartCancelsNoSendReceiverWatchWithSystemNotification(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "npm run dev"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	installed, err := original.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "ready",
		ReceiverSessionID: "S-parent",
		ReceiverNotify:    func(delivery.JobNotification) {},
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}
	crashJobManager(t, original)

	var received []delivery.JobNotification
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		received = append(received, n)
	})

	notices := watchChannelNotices(received)
	if len(notices) != 1 {
		t.Fatalf("restart cancellation notices = %+v, want exactly one", received)
	}
	reason := strings.TrimSpace(notices[0].Reason)
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(reason, llm.SystemNotificationOpenTag), llm.SystemNotificationCloseTag))
	if !llm.IsMachineryNotificationText(reason) || body == "" {
		t.Fatalf("restart cancellation notice = %q, want a system notification with a nonempty body", notices[0].Reason)
	}
	watches, err := restarted.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	if watch := watches[installed.WatchID]; watch == nil || watch.Active || watch.EndReason != "runtime_lost" || watch.ReceiverSessionID != "S-parent" {
		t.Fatalf("watch after restart = %+v, want inactive runtime_lost receiver S-parent", watch)
	}
}

// TestCovWaitForJobDone_ContextCancel covers the context cancellation path.
func TestCovWaitForJobDone_ContextCancel(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	// Create a running job that never finalizes.
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() {
		// Clean up the job so it doesn't hang test teardown.
		code := 0
		jm.finalize(rec.JobID, jobstore.StatusCompleted, "cleanup", &code)
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	// With a canceled context, waitForJobDone should return false (context done).
	if jm.waitForJobDone(ctx, rec.JobID, 5*time.Second) {
		// The done channel may or may not have closed depending on timing,
		// but with a canceled context it should return false.
		// If the job finalized first, true is also acceptable — but it shouldn't.
		// The job is still running, so this should be false.
		t.Fatal("running job with canceled context should return false")
	}
}

// ---------------------------------------------------------------------------
// watchEndedUnfiredMessage
// ---------------------------------------------------------------------------

func TestWatchEndedUnfiredMessage(t *testing.T) {
	t.Parallel()
	msg := watchEndedUnfiredMessage("job_123", "completed", "exit 0", 5000)
	if !strings.Contains(msg, "job_123") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "completed") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "exit 0") {
		t.Fatalf("expected reason in message: %q", msg)
	}
	if !strings.Contains(msg, "5000") {
		t.Fatalf("expected output_bytes in message: %q", msg)
	}
	if !strings.Contains(msg, "never matched") {
		t.Fatalf("expected 'never matched' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartMessage("job_456", "running")
	if !strings.Contains(msg, "job_456") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "running") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartSessionMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartSessionMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartSessionMessage()
	if !strings.Contains(msg, "session restarted") {
		t.Fatalf("expected 'session restarted' in message: %q", msg)
	}
	if !strings.Contains(msg, "re-arm") {
		t.Fatalf("expected 're-arm' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartDelegateMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartDelegateMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartDelegateMessage("dlg_abc")
	if !strings.Contains(msg, "dlg_abc") {
		t.Fatalf("expected source in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchSendStateLess
// ---------------------------------------------------------------------------

func TestWatchSendStateLess(t *testing.T) {
	t.Parallel()
	t1 := time.Now()
	t2 := t1.Add(time.Second)
	a := &jobstore.WatchSendState{CreatedAt: t1, UpdatedAt: t1, UpdateSeq: 1, Key: jobstore.WatchSendKey{VisibleSessionID: "a"}}
	b := &jobstore.WatchSendState{CreatedAt: t2, UpdatedAt: t2, UpdateSeq: 2, Key: jobstore.WatchSendKey{VisibleSessionID: "b"}}
	if !watchSendStateLess(a, b) {
		t.Fatalf("expected a < b")
	}
	if watchSendStateLess(b, a) {
		t.Fatalf("expected b >= a")
	}
}

// s1cov_baseKey is a fully-populated key whose fields tests mutate one at a time
// to walk every tie-break branch of watchSendKeyLess.
func s1cov_baseKey() jobstore.WatchSendKey {
	return jobstore.WatchSendKey{
		VisibleSessionID:        "sess",
		WatchTarget:             "target",
		ResolvedWatchedIdentity: "ident",
		ResolvedSendTo:          "sendto",
		WatchID:                 "watch",
		WatchGeneration:         "gen",
	}
}

func TestS1Cov_watchSendKeyLess(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mut  func(k *jobstore.WatchSendKey)
	}{
		{"visible_session", func(k *jobstore.WatchSendKey) { k.VisibleSessionID = "zzz" }},
		{"watch_target", func(k *jobstore.WatchSendKey) { k.WatchTarget = "zzz" }},
		{"watched_identity", func(k *jobstore.WatchSendKey) { k.ResolvedWatchedIdentity = "zzz" }},
		{"send_to", func(k *jobstore.WatchSendKey) { k.ResolvedSendTo = "zzz" }},
		{"watch_id", func(k *jobstore.WatchSendKey) { k.WatchID = "zzz" }},
		{"generation", func(k *jobstore.WatchSendKey) { k.WatchGeneration = "zzz" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := s1cov_baseKey()
			b := s1cov_baseKey()
			tc.mut(&b)
			if !watchSendKeyLess(a, b) {
				t.Fatalf("watchSendKeyLess(a,b) expected true when b's %s is larger", tc.name)
			}
			if watchSendKeyLess(b, a) {
				t.Fatalf("watchSendKeyLess(b,a) expected false when b's %s is larger", tc.name)
			}
		})
	}
	// Fully equal keys tie-break to the final generation compare returning false.
	if watchSendKeyLess(s1cov_baseKey(), s1cov_baseKey()) {
		t.Fatal("equal keys must not be less")
	}
}

func TestS1Cov_watchSendStateLess(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1000, 0).UTC()
	t1 := t0.Add(time.Second)
	mk := func(created, updated time.Time, seq uint64, k jobstore.WatchSendKey) *jobstore.WatchSendState {
		return &jobstore.WatchSendState{CreatedAt: created, UpdatedAt: updated, UpdateSeq: seq, Key: k}
	}
	key := s1cov_baseKey()

	// CreatedAt differs.
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t1, t0, 0, key)) {
		t.Fatal("earlier CreatedAt must be less")
	}
	// CreatedAt equal, UpdatedAt differs.
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t1, 0, key)) {
		t.Fatal("earlier UpdatedAt must be less")
	}
	// CreatedAt/UpdatedAt equal, UpdateSeq differs.
	if !watchSendStateLess(mk(t0, t0, 1, key), mk(t0, t0, 2, key)) {
		t.Fatal("lower UpdateSeq must be less")
	}
	// All equal but key differs → delegates to watchSendKeyLess.
	bigKey := s1cov_baseKey()
	bigKey.WatchGeneration = "zzz"
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t0, 0, bigKey)) {
		t.Fatal("must delegate to key compare")
	}
	// Fully equal → false.
	if watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t0, 0, key)) {
		t.Fatal("equal states must not be less")
	}
}

// TestTerminalCatchupWithSendCoversSendPath covers the send branch of
// runTerminalCatchup: a terminal output_match-only
// watch with a Send field carries the match through the durable watch-send rail
// as a one-shot detached delivery rather than just enqueuing a notification.
func TestTerminalCatchupWithSendCoversSendPath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\nline three\n")

	res, err := jm.configureWatch(watch.Request{
		Target:      jobID,
		OutputMatch: "ready",
		Note:        "observe",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up with send: %v", err)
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
	// The send path records a pending watch-send delivery in the durable store.
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("send catch-up must record one pending send, got %d: %+v", len(pending), pending)
	}
	var state *jobstore.WatchSendState
	for _, p := range pending {
		state = p
	}
	if state == nil {
		t.Fatal("nil pending state")
	}
	if state.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("pending send target = %q, want caller", state.Key.ResolvedSendTo)
	}
	if !strings.Contains(state.Frame, "observe") {
		t.Fatalf("pending frame = %q, want configured note", state.Frame)
	}
	if !strings.Contains(state.TriggerReason, "output_match: server ready") {
		t.Fatalf("trigger reason = %q, want last matching line", state.TriggerReason)
	}
}

// TestClearReceiverWatchByIDTerminalFlushLookup covers the terminalFlush
// lookup branch in clearReceiverWatchByID which
// finds a watch config in the terminalFlush set when it's not in jm.watches.
func TestClearReceiverWatchByIDTerminalFlushLookup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Create a watch config that lives only in terminalFlush (not jm.watches).
	cfg, err := newWatchConfig(watch.Request{
		Target:             "job_term",
		Events:             []string{"assistant.tool"},
		ReceiverSessionID:  "recv_session",
		ReceiverDelegateID: "dlg_recv",
		Send:               &watch.Send{To: watch.Caller},
	}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}

	jm.mu.Lock()
	jm.watches.MarkDetached(cfg)
	jm.mu.Unlock()

	// Clearing with matching receiver should find it in terminalFlush and
	// return a non-watching result.
	res, err := jm.clearReceiverWatchByID(cfg.watchID, "recv_session", "dlg_recv")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID: %v", err)
	}
	if res.Watching {
		t.Fatalf("result should not be watching: %+v", res)
	}

	// Non-matching receiver should not find it.
	res2, err := jm.clearReceiverWatchByID(cfg.watchID, "other", "other")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID non-match: %v", err)
	}
	if res2.Watching {
		t.Fatalf("non-matching result should not be watching: %+v", res2)
	}
}

// TestCovRememberUnpersistedTerminalPendingWatchSend covers
// rememberUnpersistedTerminalPendingWatchSend.
func TestCovRememberUnpersistedTerminalPendingWatchSend(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// nil cfg — no-op.
	jm.rememberUnpersistedTerminalPendingWatchSend(nil, jobstore.WatchSendState{})
	// Should not panic.

	// cfg with rejectingDelivery — no-op.
	cfg := &watchConfig{rejectingDelivery: true}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg, jobstore.WatchSendState{})
	if len(cfg.pending) != 0 {
		t.Fatal("rejecting delivery should not add pending")
	}

	// closing manager — no-op.
	jm.closing = true
	cfg2 := &watchConfig{target: "job_x"}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg2, jobstore.WatchSendState{Key: jobstore.WatchSendKey{WatchTarget: "job_x"}})
	if len(cfg2.pending) != 0 {
		t.Fatal("closing manager should not add pending")
	}
	jm.closing = false

	// Normal path — adds pending entry.
	key := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             "job_test",
		ResolvedWatchedIdentity: "job_test",
		ResolvedSendTo:          "caller",
	}
	state := jobstore.WatchSendState{
		Key:        key,
		DeliveryID: "delivery_1",
		UpdateSeq:  1,
		Frame:      "test frame",
	}
	cfg3 := &watchConfig{target: "job_test"}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg3, state)
	if cfg3.pending[key] == nil {
		t.Fatal("pending entry should be created")
	}
	if cfg3.pending[key].DeliveryID != "delivery_1" {
		t.Fatalf("delivery id = %q, want delivery_1", cfg3.pending[key].DeliveryID)
	}
	if len(cfg3.pendingOrder) != 1 || cfg3.pendingOrder[0] != key {
		t.Fatalf("pendingOrder = %+v, want [%+v]", cfg3.pendingOrder, key)
	}

	// Re-adding same key should not duplicate in pendingOrder.
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg3, state)
	if len(cfg3.pendingOrder) != 1 {
		t.Fatalf("pendingOrder len = %d, want 1", len(cfg3.pendingOrder))
	}
}

// TestCovRecordWatchSendPending covers recordWatchSendPending: the retained runtime-state transition.
func TestCovRecordWatchSendPending(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Install a live watch so we can record a pending send against it.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	key := watchKey{
		VisibleSessionID: jm.sessionID,
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil {
		t.Fatal("watch config not installed")
	}

	// Build a delivery and record the pending state.
	wsKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             watch.Caller,
		ResolvedWatchedIdentity: watch.Caller,
		ResolvedSendTo:          watch.Caller,
		WatchGeneration:         cfg.generation,
	}
	state := jobstore.WatchSendState{
		Key:        wsKey,
		DeliveryID: "delivery_test",
		UpdateSeq:  1,
		Frame:      "test frame",
	}
	d := watchSendDelivery{
		cfg:        cfg,
		key:        key,
		generation: cfg.generation,
		send:       cfg.send,
	}
	record := jm.recordWatchSendPending(state, d)
	if record.cfg == nil {
		t.Fatal("record cfg should not be nil")
	}
	// The pending entry should be in cfg.pending.
	if cfg.pending[wsKey] == nil {
		t.Fatal("pending entry should be recorded")
	}
}

// TestCovRemoveRuntimePendingWatchSend covers removeRuntimePendingWatchSend.
func TestCovRemoveRuntimePendingWatchSend(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — should be a no-op.
	jm.removeRuntimePendingWatchSend(jobstore.WatchSendState{Key: jobstore.WatchSendKey{}})

	// Install a watch with pending, then remove.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	onSessionEventKD(jm, events.EventCommunicate, nil)
	key := watchKey{
		VisibleSessionID: jm.sessionID,
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil || len(cfg.pendingOrder) == 0 {
		t.Fatal("watch with pending not set up")
	}
	pendingKey := cfg.pendingOrder[0]
	pending := cfg.pending[pendingKey]
	jm.removeRuntimePendingWatchSend(*pending)
	if cfg.pending[pendingKey] != nil {
		t.Fatal("pending entry should be removed")
	}
}

// TestCovChildResumable covers childResumable
// and directDelegateForChildSession (lines 4411-4421).
func TestCovChildResumable(t *testing.T) {
	t.Parallel()
	// nil session / no controller — returns false.
	s := &Session{}
	if s.childResumable("child_1") {
		t.Fatal("nil controller should return false")
	}
	// Empty child session ID.
	if s.childResumable("") {
		t.Fatal("empty child ID should return false")
	}

	// A settled direct delegate whose durable descriptor is resumable is found
	// by child session ID, not by delegate ID.
	s = newSession(t)
	now := s.clock.Now()
	seedStableToolDelegate(t, s, "dlg_resumable", "", now.Add(-time.Second), now)
	if !s.childResumable("child-dlg_resumable") {
		t.Fatal("resumable direct child should return true")
	}
	if s.childResumable("dlg_resumable") {
		t.Fatal("delegate ID should not be accepted as a child session ID")
	}
}

// TestCovPruneWatchedTargetWatchesLocked covers pruneWatchedTargetWatchesLocked.
func TestCovPruneWatchedTargetWatchesLocked(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — returns nil.
	now := jm.now()
	snapshots := jm.pruneWatchedTargetWatchesLocked("job_nonexistent", "pruned", now)
	if snapshots != nil {
		t.Fatalf("no watches should return nil, got %+v", snapshots)
	}

	// Install a watch targeting a concrete job.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_target1",
		Events: []string{"communicate"},
	})
	// Install a different watch on a different target.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_target2",
		Events: []string{"communicate"},
	})

	snapshots = jm.pruneWatchedTargetWatchesLocked("job_target1", "test_prune", now)
	if len(snapshots) != 1 {
		t.Fatalf("want 1 pruned snapshot, got %d", len(snapshots))
	}
	if snapshots[0].key.Target != "job_target1" {
		t.Fatalf("pruned target = %q, want job_target1", snapshots[0].key.Target)
	}
	if snapshots[0].endReason != "" {
		t.Fatalf("endReason should be empty, got %q", snapshots[0].endReason)
	}
	// Verify the pruned config is now rejecting delivery.
	if !snapshots[0].cfg.rejectingDelivery {
		t.Fatal("pruned config should be rejecting delivery")
	}

	// job_target2 should still be in watches.
	found := false
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == "job_target2" {
			found = true
		}
	}
	if !found {
		t.Fatal("job_target2 watch should still be in watches")
	}
}

// TestCovInspectWatchByID covers inspectWatchByID.
func TestCovInspectWatchByID(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Not found.
	result := jm.inspectWatchByID("watch_nonexistent")
	if result.Watching || result.Source != "" {
		t.Fatalf("not found should be zero result, got %+v", result)
	}
	if result.WatchID != "watch_nonexistent" {
		t.Fatalf("watch_id = %q, want watch_nonexistent", result.WatchID)
	}

	// Install a watch.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_inspect",
		Events: []string{"communicate"},
	})
	// Find its watchID.
	var watchID string
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == "job_inspect" {
			watchID = row.cfg.ID
			break
		}
	}
	if watchID == "" {
		t.Fatal("could not find installed watch ID")
	}

	result = jm.inspectWatchByID(watchID)
	if !result.Watching {
		t.Fatal("installed watch should be watching")
	}
	if result.Source == "" {
		t.Fatal("source should be non-empty for a live watch")
	}

	// Clear the watch so the live entry cannot mask the history lookup.
	if _, err := jm.clearWatchByID(watchID); err != nil {
		t.Fatalf("clearWatchByID: %v", err)
	}

	result = jm.inspectWatchByID(watchID)
	if result.WatchID != watchID || result.Watching || result.Source != "job_inspect" || result.EndReason != "cleared" {
		t.Fatalf("historical watch = %+v, want cleared job_inspect watch", result)
	}
}

// TestCovLiveWatchSummaries covers liveWatchSummaries.
func TestCovLiveWatchSummaries(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — empty result.
	entries := jm.liveWatchSummaries()
	if len(entries) != 0 {
		t.Fatalf("no watches should yield empty, got %d", len(entries))
	}

	createdA := time.Date(2026, 8, 24, 10, 0, 0, 0, time.UTC)
	createdB := createdA.Add(time.Second)
	jm.mu.Lock()
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_b"}, &watchConfig{
		watchID: "watch_b", target: "job_b", sourcePublic: "job_b", progressIntervalMS: 5000,
		accounting: watchAccounting(2), createdAt: createdB,
	})
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_a"}, &watchConfig{
		watchID: "watch_a", target: "job_a", sourcePublic: "job_a", outputMatch: "READY",
		accounting: watchAccounting(1), createdAt: createdA,
	})
	jm.mu.Unlock()
	entries = jm.liveWatchSummaries()
	want := []watch.Summary{
		{ID: "watch_a", Source: "job_a", Condition: "output_match: READY", Deliveries: 1, CreatedAt: createdA.Format(time.RFC3339Nano)},
		{ID: "watch_b", Source: "job_b", Condition: "progress_interval_ms: 5000", Deliveries: 2, CreatedAt: createdB.Format(time.RFC3339Nano)},
	}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("live summaries = %+v, want %+v", entries, want)
	}

	// A receiver-scoped watch (not visible to this session) should be excluded.
	recvKey := watchKey{
		VisibleSessionID:  jm.sessionID,
		Target:            "job_c",
		ReceiverSessionID: "other_session",
	}
	recvCfg := &watchConfig{
		watchID:           "watch_recv",
		target:            "job_c",
		sourcePublic:      "job_c",
		receiverSessionID: "other_session",
	}
	jm.mu.Lock()
	jm.watches.Put(recvKey, recvCfg)
	jm.mu.Unlock()

	entries = jm.liveWatchSummaries()
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("hidden receiver changed visible summaries: got %+v, want %+v", entries, want)
	}
}

// TestCovSettleWatchSendLocked covers settleWatchSendLocked: settling a key, settling with higher seq,
// and the settled-order cap eviction.
func TestCovSettleWatchSendLocked(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{}

	// Settle key with seq 1.
	key1 := jobstore.WatchSendKey{WatchTarget: "job_1"}
	settleWatchSendLocked(cfg, key1, 1)
	if cfg.settledUpdateSeq[key1] != 1 {
		t.Fatalf("settled seq = %d, want 1", cfg.settledUpdateSeq[key1])
	}
	if len(cfg.settledOrder) != 1 {
		t.Fatalf("settledOrder len = %d, want 1", len(cfg.settledOrder))
	}

	// Settle same key with lower seq — should not update.
	settleWatchSendLocked(cfg, key1, 0)
	if cfg.settledUpdateSeq[key1] != 1 {
		t.Fatalf("settled seq should remain 1, got %d", cfg.settledUpdateSeq[key1])
	}

	// Settle same key with higher seq — should update.
	settleWatchSendLocked(cfg, key1, 5)
	if cfg.settledUpdateSeq[key1] != 5 {
		t.Fatalf("settled seq = %d, want 5", cfg.settledUpdateSeq[key1])
	}

	// Settle a new key.
	key2 := jobstore.WatchSendKey{WatchTarget: "job_2"}
	settleWatchSendLocked(cfg, key2, 1)
	if len(cfg.settledOrder) != 2 {
		t.Fatalf("settledOrder len = %d, want 2", len(cfg.settledOrder))
	}

	// Fill beyond the cap with distinct keys to test actual eviction.
	for i := range defaultWatchSendPendingCap + 5 {
		k := jobstore.WatchSendKey{WatchTarget: fmt.Sprintf("job_overflow_%d", i)}
		settleWatchSendLocked(cfg, k, uint64(i))
	}
	if len(cfg.settledOrder) != defaultWatchSendPendingCap || len(cfg.settledUpdateSeq) != defaultWatchSendPendingCap {
		t.Fatalf("settled state sizes = (%d, %d), want (%d, %d)", len(cfg.settledOrder), len(cfg.settledUpdateSeq), defaultWatchSendPendingCap, defaultWatchSendPendingCap)
	}
	if _, ok := cfg.settledUpdateSeq[key1]; ok {
		t.Fatal("oldest settled key was not evicted")
	}
	if _, ok := cfg.settledUpdateSeq[key2]; ok {
		t.Fatal("second-oldest settled key was not evicted")
	}
	wantFirst := jobstore.WatchSendKey{WatchTarget: "job_overflow_5"}
	wantLast := jobstore.WatchSendKey{WatchTarget: fmt.Sprintf("job_overflow_%d", defaultWatchSendPendingCap+4)}
	if cfg.settledOrder[0] != wantFirst || cfg.settledOrder[len(cfg.settledOrder)-1] != wantLast {
		t.Fatalf("retained settled range = (%+v, %+v), want (%+v, %+v)", cfg.settledOrder[0], cfg.settledOrder[len(cfg.settledOrder)-1], wantFirst, wantLast)
	}
}

// TestCovResolveWatchSendTarget covers watch.ResolveSendTarget.
func TestCovResolveWatchSendTarget(t *testing.T) {
	t.Parallel()
	// Non-watched alias — returned as-is.
	got, err := watch.ResolveSendTarget("caller", "job_1")
	if err != nil || got != "caller" {
		t.Fatalf("watch.ResolveSendTarget(caller) = (%q, %v), want (caller, nil)", got, err)
	}

	// Watched alias with concrete job — resolves to watched job.
	got, err = watch.ResolveSendTarget(watch.Watched, "job_42")
	if err != nil || got != "job_42" {
		t.Fatalf("watch.ResolveSendTarget(watched, job_42) = (%q, %v), want (job_42, nil)", got, err)
	}

	// Watched alias with empty jobID — error.
	got, err = watch.ResolveSendTarget(watch.Watched, "")
	if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
		t.Fatalf("watch.ResolveSendTarget(watched, empty) = (%q, %v), want error", got, err)
	}

	// Watched alias with session target (caller) — error.
	got, err = watch.ResolveSendTarget(watch.Watched, watch.Caller)
	if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
		t.Fatalf("watch.ResolveSendTarget(watched, caller) = (%q, %v), want error", got, err)
	}
}

// TestCovHasPendingWatchSends covers hasPendingWatchSends.
func TestCovHasPendingWatchSends(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches, no terminal flush — false.
	if jm.hasPendingWatchSends() {
		t.Fatal("empty jm should have no pending watch sends")
	}

	// Install a watch with no pending — still false.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	if jm.hasPendingWatchSends() {
		t.Fatal("watch with no pending should return false")
	}

	// Fire the watch to create pending state.
	onSessionEventKD(jm, events.EventCommunicate, nil)
	if !jm.hasPendingWatchSends() {
		t.Fatal("watch with pending should return true")
	}
}

// TestZeroManagerWatchReads covers watch reads on a zero job manager: with no
// watches installed they report empty state instead of requiring construction.
func TestZeroManagerWatchReads(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	if jm.hasArmedWatch() {
		t.Fatal("zero manager reports an armed watch")
	}
	if jm.hasLiveUnfiredWatchOnTarget("job_1") {
		t.Fatal("zero manager reports a live unfired watch on a target")
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("zero manager reports pending watch sends")
	}
	if jm.watchesTargeting("dlg_1", "") {
		t.Fatal("zero manager reports a watch targeting a delegate")
	}
	if got := jm.watchStatusSnapshots(); len(got) != 0 {
		t.Fatalf("zero manager watch snapshots = %v, want empty", got)
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if key, cfg, ok := jm.watchConfigByIDLocked("watch_1"); ok || cfg != nil || key != (watchKey{}) {
		t.Fatalf("zero manager watchConfigByIDLocked = (%v, %v, %t), want absent", key, cfg, ok)
	}
	if got := jm.watchConfigForKeyLocked(jobstore.WatchSendKey{}); got != nil {
		t.Fatalf("zero manager watchConfigForKeyLocked = %v, want nil", got)
	}
}

// TestCovWatchSendTokenNotification covers delivery.WatchSendTokenNotification.
func TestCovWatchSendTokenNotification(t *testing.T) {
	t.Parallel()
	state := jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{
			ResolvedWatchedIdentity: "job_watched",
		},
		UpdateSeq:     3,
		DeliveryID:    "delivery_42",
		TriggerReason: "output_match: ready",
		Provenance:    &provenance.Causal{ChainTruncated: true},
	}
	notif := delivery.WatchSendTokenNotification("child_session_1", state)
	if notif.Kind != delivery.JobNotificationKindWatch {
		t.Fatalf("kind = %v, want watch", notif.Kind)
	}
	if notif.JobID != "job_watched" {
		t.Fatalf("jobID = %q, want job_watched", notif.JobID)
	}
	if notif.Status != delivery.JobNotificationEventWatch {
		t.Fatalf("status = %q, want %q", notif.Status, delivery.JobNotificationEventWatch)
	}
	if notif.Reason != "output_match: ready" {
		t.Fatalf("reason = %q", notif.Reason)
	}
	if notif.WatchSend == nil {
		t.Fatal("WatchSend token should be set")
	}
	if notif.WatchSend.ChildSessionID != "child_session_1" {
		t.Fatalf("childSessionID = %q, want child_session_1", notif.WatchSend.ChildSessionID)
	}
	if notif.WatchSend.UpdateSeq != 3 {
		t.Fatalf("updateSeq = %d, want 3", notif.WatchSend.UpdateSeq)
	}
	if notif.WatchSend.DeliveryID != "delivery_42" {
		t.Fatalf("deliveryID = %q, want delivery_42", notif.WatchSend.DeliveryID)
	}
}

// TestCovResolveWatchSendToken covers resolveWatchSendToken.
func TestCovResolveWatchSendToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if _, ok := jm.resolveWatchSendToken(nil); ok {
		t.Fatal("nil token should return ok=false")
	}

	// Token for non-existent config — returns ok=false.
	tok := &delivery.WatchSendToken{
		ChildSessionID: "",
		Key:            jobstore.WatchSendKey{WatchTarget: "job_none"},
		UpdateSeq:      1,
	}
	if _, ok := jm.resolveWatchSendToken(tok); ok {
		t.Fatal("non-existent config should return ok=false")
	}
}

// A watch that is mid-teardown (its final frames still flushing) is still a
// watch the owner can look up and clear by id, but only for the sessions it is
// visible to.
func TestHasWatchIDSeesAWatchWhoseFinalFramesAreStillFlushing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		receiver string
		want     bool
	}{
		{"watch with no receiver session", "", true},
		{"watch received by this session", jobtest.OwnerSessionID, true},
		{"watch received by another session", "other-session", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			cfg := &watchConfig{
				watchID:           "watch-flushing",
				sourcePublic:      "self",
				target:            "job_history",
				receiverSessionID: tc.receiver,
				createdAt:         agenttest.ClockStart(),
			}
			jm.mu.Lock()
			jm.watches.MarkDetached(cfg)
			jm.mu.Unlock()

			got, err := jm.hasWatchID(cfg.watchID)
			if err != nil || got != tc.want {
				t.Fatalf("hasWatchID = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
		})
	}
}

// Clearing a watch that is not live reads the durable record. When the store
// cannot be read the clear fails with the store's error and nothing is cleared.
func TestClearWatchByIDReportsAStoreThatCannotBeRead(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	_, err := jm.clearWatchByID("watch-missing-from-runtime")
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("clearWatchByID error = %v, want ErrStoreClosed", err)
	}
}

func TestW2Watch_clearWatchByIDDurableLoadError(t *testing.T) {
	t.Parallel()
	jm := newWatchManagerWithCorruptJournal(t)
	_, err := jm.clearWatchByID("w_unknown")
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("clearWatchByID error = %v, want the journal parse failure", err)
	}
}

// Clearing an inactive watch is an idempotent no-op.
func TestS1Cov_clearWatchByID_NoActiveWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.clearWatchByID("wch_missing")
	if err != nil {
		t.Fatalf("clear missing watch: %v", err)
	}
	if res.Watching {
		t.Fatalf("cleared watch must report Watching=false; got %+v", res)
	}
}

// Clearing a live watch appends its WatchCleared teardown durably. When that
// append fails the clear returns the error and the watch config stays reachable
// (the rejecting mark is rolled back), so the model can retry.
func TestW2Watch_clearWatchByIDMatchingTeardownAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	watchID := res.WatchID
	if watchID == "" {
		t.Fatal("install produced no watch id")
	}

	appendErr := errors.New("teardown append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchCleared, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the teardown append failure", err)
	}

	jm.mu.Lock()
	key, cfg, found := jm.watchConfigByIDLocked(watchID)
	live := jm.watches.Get(key)
	stillLive := found && live == cfg
	rejecting := stillLive && cfg.rejectingDelivery
	jm.mu.Unlock()
	if !stillLive {
		t.Fatal("watch config was torn down after a failed teardown append")
	}
	if rejecting {
		t.Fatal("watch config stayed rejecting after a failed teardown append")
	}
}

// Clearing a watch id that has no live config but does have a detached pending
// drains that pending durably; when the drain append fails the clear returns the
// error and leaves the detached config reachable for retry (rejecting rolled back).
func TestW2Watch_clearWatchByIDMatchingDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const watchID = "w_detached"
	detached := w2watch_seedDetachedPending(t, jm, watchID, "job_x", "dlg_obs")

	appendErr := errors.New("detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the detached drain append failure", err)
	}

	jm.mu.Lock()
	reachable := jm.watches.IsDetached(detached)
	rejecting := detached.rejectingDelivery
	jm.mu.Unlock()
	if !reachable {
		t.Fatal("detached config forgotten after a failed drain append")
	}
	if rejecting {
		t.Fatal("detached config stayed rejecting after a failed drain append")
	}
}
