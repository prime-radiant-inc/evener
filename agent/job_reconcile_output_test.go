package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// restoredJobFixture seeds a real session jobs journal, opens the manager
// over it so restore steps see the durable records, and captures every
// notification the manager enqueues.

// A restored manager owns the invalidations its restore owes: every lost
// watch's receiver is noted and published in one batch, already-pending
// receivers still flush when no watch was lost, and the lost records stay in
// place for the end notices later in the restore sequence.
func TestRestoredWatchInvalidationPublishesThroughManager(t *testing.T) {
	t.Parallel()
	t.Run("lost watches batch by receiver and remain for notices", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t, withStateDir(t.TempDir()))
		jm := sess.jobManager
		jm.TestSetWatchesLostAtRestore([]*jobstore.WatchRecord{
			{WatchID: "watch_one", Generation: "wg_one", Target: "job_one", ReceiverSessionID: "S_RECEIVER"},
			{WatchID: "watch_two", Generation: "wg_two", Target: "job_two", ReceiverSessionID: "S_RECEIVER"},
			{WatchID: "watch_three", Generation: "wg_three", Target: "job_three"},
		})
		jm.PublishRestoredWatchActivity()
		var owners []string
		for _, invalidation := range drainSessionWatchInvalidations(sess) {
			owners = append(owners, invalidation.SessionID)
		}
		slices.Sort(owners)
		wantOwners := []string{"S_RECEIVER", sess.ID()}
		slices.Sort(wantOwners)
		if !slices.Equal(owners, wantOwners) {
			t.Fatalf("published watch invalidation owners = %v, want one each for S_RECEIVER and %s", owners, sess.ID())
		}
		if got := jm.TestSnapshot().WatchesLostAtRestore; got != 3 {
			t.Fatalf("lost watches after publication = %d, want all 3 kept for notices", got)
		}
		var noticed []string
		jm.SetTestHooks(jobmgr.TestHooks{NotifySystem: func(receiver, _ string) bool {
			noticed = append(noticed, receiver)
			return true
		}})
		if err := jm.NoticeUnrestoredWatchEnds(); err != nil {
			t.Fatalf("notice unrestored watch ends: %v", err)
		}
		slices.Sort(noticed)
		wantNoticed := []string{"S_RECEIVER", sess.ID()}
		slices.Sort(wantNoticed)
		if !slices.Equal(noticed, wantNoticed) {
			t.Fatalf("notified receivers = %v, want one each for S_RECEIVER and %s", noticed, sess.ID())
		}
	})
	t.Run("empty lost set still publishes pending receivers", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t, withStateDir(t.TempDir()))
		sess.jobManager.TestNoteWatchActivity("S_PENDING")
		sess.jobManager.PublishRestoredWatchActivity()
		invalidations := drainSessionWatchInvalidations(sess)
		if len(invalidations) != 1 || invalidations[0].SessionID != "S_PENDING" {
			t.Fatalf("published watch invalidations = %+v, want one for S_PENDING", invalidations)
		}
	})
	t.Run("nil manager is inert", func(t *testing.T) {
		t.Parallel()
		var jm *jobmgr.Manager
		jm.PublishRestoredWatchActivity()
	})
}

// drainSessionWatchInvalidations removes the queued watches invalidations from
// this session's public event stream.
func drainSessionWatchInvalidations(sess *Session) []events.SessionActivityChangedData {
	var got []events.SessionActivityChangedData
	for {
		select {
		case event := <-sess.Events():
			payload, ok := event.Data.(events.SessionActivityChangedData)
			if ok && slices.Contains(payload.Resources, appwire.SessionActivityResourceWatches) {
				got = append(got, payload)
			}
		default:
			return got
		}
	}
}

func TestReconcileOnRestoreRequeuesTerminalNotifications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		alreadyPending bool
	}{
		{name: "not_armed"},
		{name: "pending", alreadyPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sessionID := "S1"
			start := time.Unix(1, 0).UTC()
			end := time.Unix(2, 0).UTC()
			events := []jobstore.Event{
				{Kind: jobstore.EventJobStarted, JobID: "job_done", Type: jobstore.JobShell, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &start},
				{Kind: jobstore.EventJobFinished, JobID: "job_done", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &end, OutputBytes: 12, TerminalGen: "GEN1"},
			}
			if tc.alreadyPending {
				events = append(events, jobstore.Event{Kind: jobstore.EventJobNotificationPending, JobID: "job_done", TerminalGen: "GEN1"})
			}
			s1cov_writeJobLog(t, dir, sessionID, events...)

			c := llm.NewClient()
			c.Register(&fakeAdapter{name: "openai"})
			meta := schema.SessionMeta{
				ID:        sessionID,
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    (SessionConfig{}).toSnapshot(),
				CreatedAt: start,
			}
			sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: dir})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer sess.Close()

			if got := sess.peekNotifications(); got != 1 {
				t.Fatalf("peekNotifications = %d, want 1", got)
			}
			var wakes int
			sess.SetNotifyFunc(func() { wakes++ })
			if wakes != 1 {
				t.Fatalf("late notify wakes = %d, want 1", wakes)
			}
			_, rec, err := sess.jobManager.RecordForRead("job_done")
			if err != nil {
				t.Fatalf("load jobs: %v", err)
			}
			if got := rec.NotifyState; got != jobstore.NotifyPending {
				t.Fatalf("notify state = %q, want pending", got)
			}
		})
	}
}

func TestJobManagerNotificationCallbackWakesSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	var wakes int
	sess.SetNotifyFunc(func() { wakes++ })
	sess.enqueueJobNotification(delivery.JobNotification{JobID: "job_done"})

	if got := sess.peekNotifications(); got != 1 {
		t.Fatalf("peekNotifications = %d, want 1", got)
	}
	if wakes != 1 {
		t.Fatalf("notify wakes = %d, want 1", wakes)
	}
}

func TestJobManagerNotificationCallbackRegistrationRace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			sess.SetNotifyFunc(func() {})
			sess.SetNotifyFunc(nil)
		}
	}()
	for range 100 {
		sess.enqueueJobNotificationAndNotify(delivery.JobNotification{JobID: "job_done"})
	}
	<-done

	// All 100 notifications must have been enqueued without corruption despite
	// concurrent SetNotifyFunc toggle (tests pendingJobNotifsMu correctness).
	if got := sess.peekNotifications(); got != 100 {
		t.Fatalf("peekNotifications = %d, want 100", got)
	}
	// A late-registered notifyFunc must fire immediately when notifications are
	// already pending (tests SetNotifyFunc immediate-wake contract).
	var wakes int
	sess.SetNotifyFunc(func() { wakes++ })
	if wakes != 1 {
		t.Fatalf("late-register wakes = %d, want 1", wakes)
	}
}

func TestSessionCloseClosesJobStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{}), withStateDir(dir))

	sess.Close()

	if _, err := loadStoredJobs(sess.jobManager); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("store load after Close err = %v, want ErrStoreClosed", err)
	}
}

// A forward that fails during recovery stops it and returns that failure, so
// the next restore tries again from the start; a closed store fails both
// recoveries; with no parent nothing is forwarded.
func TestRecoverForwardedJobEventsReturnFaults(t *testing.T) {
	t.Parallel()
	fault := errors.New("forward fault")
	for _, tc := range []struct {
		name       string
		failAt     int
		wantKinds  []jobstore.EventKind
		recoverFor func(*jobmgr.Manager) error
	}{
		{name: "start_forward", failAt: 1, recoverFor: (*jobmgr.Manager).RecoverForwardedTerminalEvents},
		{name: "finish_forward", failAt: 2, wantKinds: []jobstore.EventKind{jobstore.EventJobStarted}, recoverFor: (*jobmgr.Manager).RecoverForwardedTerminalEvents},
		{name: "pending_forward", failAt: 1, recoverFor: (*jobmgr.Manager).RecoverForwardedPendingNotifications},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent, child := forwardingChild(t)
			calls := 0
			child.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
				return func(e jobstore.Event) error {
					calls++
					if calls == tc.failAt {
						return fault
					}
					return parent.ForwardEvent(e)
				}
			}})
			finishChildJob(t, child, "job-a", "gen-a")
			if err := child.Store().Append(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: agenttest.ClockStart(), JobID: "job-a", TerminalGen: "gen-a"}); err != nil {
				t.Fatal(err)
			}
			if err := tc.recoverFor(child); !errors.Is(err, fault) {
				t.Fatalf("recovery = %v, want the forward fault", err)
			}
			events, err := parent.Store().LoadEvents()
			if err != nil {
				t.Fatal(err)
			}
			var kinds []jobstore.EventKind
			for _, e := range events {
				kinds = append(kinds, e.Kind)
			}
			if calls != tc.failAt || !slices.Equal(kinds, tc.wantKinds) {
				t.Fatalf("forwarded %v in %d calls, want %v in %d calls", kinds, calls, tc.wantKinds, tc.failAt)
			}
		})
	}

	t.Run("closed_store", func(t *testing.T) {
		t.Parallel()
		_, child := forwardingChild(t)
		if err := child.CloseStoreOnly(); err != nil {
			t.Fatal(err)
		}
		if err := child.RecoverForwardedTerminalEvents(); !errors.Is(err, jobstore.ErrStoreClosed) {
			t.Fatalf("terminal recovery on a closed store = %v, want ErrStoreClosed", err)
		}
		if err := child.RecoverForwardedPendingNotifications(); !errors.Is(err, jobstore.ErrStoreClosed) {
			t.Fatalf("pending recovery on a closed store = %v, want ErrStoreClosed", err)
		}
	})

	t.Run("no_parent", func(t *testing.T) {
		t.Parallel()
		orphan := newTestJM(t)
		orphan.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
			return func(e jobstore.Event) error {
				t.Errorf("forwarded %s without a parent", e.Kind)
				return fault
			}
		}})
		journalJobRecord(t, orphan, "job-a", orphan.SessionID(), "", jobstore.StatusCompleted, "exit_zero", "gen-a")
		if err := errors.Join(orphan.RecoverForwardedTerminalEvents(), orphan.RecoverForwardedPendingNotifications()); err != nil {
			t.Fatalf("recovery without a parent: %v", err)
		}
	})
}

// A tight character limit must leave the digest's omission marker and
// offset_bytes hint inside the registry's budget. A fixed-size digest lets the
// registry keep its own head and tail and cut the marker out of the middle.
func TestShellToolDigestFitsAConstrainedCharLimit(t *testing.T) {
	t.Parallel()
	const first = "STATUS FIRST: boot .\n"
	diagnostic := "FINAL DIAGNOSTIC: " + strings.Repeat("D", 251)
	var log strings.Builder
	log.WriteString(first)
	for i := 1; i < 450; i++ {
		fmt.Fprintf(&log, "status %03d ........\n", i)
	}
	log.WriteString(diagnostic + "\n")
	if got, want := len(diagnostic)+1, 270; got != want {
		t.Fatalf("diagnostic line is %d bytes, want %d", got, want)
	}
	full := log.String()
	path := filepath.Join(t.TempDir(), "big.log")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: 800, MaxLines: 512, Strategy: schema.TruncHeadTail},
	}
	s := newSession(t, withConfig(cfg))
	args, err := json.Marshal(map[string]string{"command": "cat -- " + shellSingleQuote(path)})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "digest-chars-800",
		Name:      "shell",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out shelltool.State
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if out.Output == nil {
		t.Fatal("large output result carries no inline digest")
	}
	if got := len([]rune(res.Output)); got > 800 {
		t.Fatalf("rendered result has %d characters, want at most 800", got)
	}
	if !strings.HasPrefix(*out.Output, "STATUS FIRST:") {
		t.Fatalf("digest dropped the first line under the 800-character limit:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, diagnostic) {
		t.Fatalf("digest dropped the 270-byte final diagnostic under the 800-character limit:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "offset_bytes=") {
		t.Fatalf("digest lost its offset_bytes hint under the 800-character limit:\n%s", *out.Output)
	}
	// The registry must not have re-truncated the digest.
	if res.Output != out.Format() {
		t.Fatalf("registry changed the rendered shell result:\nwant:\n%s\ngot:\n%s", out.Format(), res.Output)
	}
}

// A tight line limit must do the same: shrink the previews until the marker and
// footer fit, rather than let the registry cut the marker away.
func TestShellToolDigestFitsAConstrainedLineLimit(t *testing.T) {
	t.Parallel()
	// A build log of 43-byte lines: the 512-byte head alone is 11 lines, so a
	// one-sided shrink would satisfy the 10-line budget by dropping the tail and
	// its final diagnostic. Both ends must survive.
	const first = "BUILD FIRST: compiling package alpha .......\n"
	const last = "BUILD LAST: linking binary omega ..........\n"
	var log strings.Builder
	log.WriteString(first)
	for i := 1; i < 299; i++ {
		fmt.Fprintf(&log, "build step %03d: compiling package ..... ok\n", i)
	}
	log.WriteString(last)
	full := log.String()
	path := filepath.Join(t.TempDir(), "build.log")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: 100_000, MaxLines: 10, Strategy: schema.TruncHeadTail},
	}
	s := newSession(t, withConfig(cfg))
	if got := s.reg.Get("shell").Limit.MaxLines; got != 10 {
		t.Fatalf("shell line limit = %d, want 10", got)
	}
	args, err := json.Marshal(map[string]string{"command": "cat -- " + shellSingleQuote(path)})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "digest-lines-10",
		Name:      "shell",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out shelltool.State
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if out.Output == nil {
		t.Fatal("large output result carries no inline digest")
	}
	if got := strings.Count(res.Output, "\n") + 1; got > 10 {
		t.Fatalf("rendered result has %d lines, want at most 10", got)
	}
	if !strings.HasPrefix(*out.Output, "BUILD FIRST:") {
		t.Fatalf("digest dropped the first line:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "BUILD LAST:") {
		t.Fatalf("digest dropped the last diagnostic line:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "offset_bytes=") {
		t.Fatalf("digest lost its offset_bytes hint under the 10-line limit:\n%s", *out.Output)
	}
	// The registry must not have re-truncated the digest.
	if res.Output != out.Format() {
		t.Fatalf("registry changed the rendered shell result:\nwant:\n%s\ngot:\n%s", out.Format(), res.Output)
	}
}

// A line limit is a line budget, not a byte budget: short status lines must not
// crowd out a long final diagnostic line when the byte previews shrink.
func TestShellToolDigestLineLimitKeepsLongFinalDiagnostic(t *testing.T) {
	t.Parallel()
	// 20-byte status lines and a 180-byte newline-terminated diagnostic. At a
	// 10-line limit the old byte-halving loop dropped the tail at 128 bytes,
	// which discards a 180-byte line whole.
	diagnostic := "FINAL DIAGNOSTIC: " + strings.Repeat("E", 161)
	var log strings.Builder
	log.WriteString("STATUS FIRST: boot ........\n")
	for i := 1; i < 500; i++ {
		fmt.Fprintf(&log, "status %03d ........\n", i)
	}
	log.WriteString(diagnostic + "\n")
	if got, want := len(diagnostic)+1, 180; got != want {
		t.Fatalf("diagnostic line is %d bytes, want %d", got, want)
	}
	full := log.String()
	path := filepath.Join(t.TempDir(), "build.log")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: 100_000, MaxLines: 10, Strategy: schema.TruncHeadTail},
	}
	s := newSession(t, withConfig(cfg))
	args, err := json.Marshal(map[string]string{"command": "cat -- " + shellSingleQuote(path)})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "digest-long-final",
		Name:      "shell",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out shelltool.State
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if out.Output == nil {
		t.Fatal("large output result carries no inline digest")
	}
	if got := strings.Count(res.Output, "\n") + 1; got > 10 {
		t.Fatalf("rendered result has %d lines, want at most 10", got)
	}
	if !strings.HasPrefix(*out.Output, "STATUS FIRST:") {
		t.Fatalf("digest dropped the first line:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "FINAL DIAGNOSTIC:") {
		t.Fatalf("digest dropped the long final diagnostic line:\n%s", *out.Output)
	}
	if !strings.Contains(*out.Output, "offset_bytes=") {
		t.Fatalf("digest lost its offset_bytes hint under the 10-line limit:\n%s", *out.Output)
	}
	marker := regexp.MustCompile(`omitted \[(\d+),(\d+)\);.*read_transcript\([^)]*offset_bytes=(\d+)`).FindStringSubmatch(*out.Output)
	if marker == nil {
		t.Fatalf("digest marker lacks its omitted lifetime range:\n%s", *out.Output)
	}
	if marker[1] != marker[3] {
		t.Fatalf("offset_bytes=%s does not point at the first omitted byte %s:\n%s", marker[3], marker[1], *out.Output)
	}
	if marker[2] <= marker[1] {
		t.Fatalf("omitted range [%s,%s) is empty:\n%s", marker[1], marker[2], *out.Output)
	}
	if res.Output != out.Format() {
		t.Fatalf("registry changed the rendered shell result:\nwant:\n%s\ngot:\n%s", out.Format(), res.Output)
	}
}

// Under MaxLines: 1, the omission marker and job footer share one line so
// neither the continuation offset nor the exit/job footer is stripped.
func TestShellToolDigestOneLineLimitKeepsMarkerAndFooterTogether(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("line output ...........................\n", 300)
	path := filepath.Join(t.TempDir(), "big.log")
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: 800, MaxLines: 1, Strategy: schema.TruncHeadTail},
	}
	s := newSession(t, withConfig(cfg))
	args, err := json.Marshal(map[string]string{"command": "cat -- " + shellSingleQuote(path)})
	if err != nil {
		t.Fatalf("marshal shell args: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "digest-lines-1",
		Name:      "shell",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out shelltool.State
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if strings.Contains(res.Output, "\n") {
		t.Fatalf("one-line limit rendered multiple lines:\n%s", res.Output)
	}
	for _, want := range []string{"omitted [0,", "offset_bytes=0", "exit 0", "job:" + out.JobID} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("one-line result missing %q:\n%s", want, res.Output)
		}
	}
}

type liveJobTranscriptFixture struct {
	sess  *Session
	store *jobstore.OutputStore
	jobID string
}

// newLiveJobTranscriptFixture builds a running job whose live output store has
// one appended line the sidecar has not published. synctest holds the store's
// one-second publish clock while the handlers run, so "unpublished" does not
// depend on how long the machine takes between setup and the read.
func newLiveJobTranscriptFixture(t *testing.T) liveJobTranscriptFixture {
	t.Helper()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	logPath := filepath.Join(jobmgr.JobsDir(stateDir, owner), "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("create job output dir: %v", err)
	}
	store, err := jobstore.CreateOutput(logPath, job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedRunningJobJournal(t, stateDir, owner, jobID, logPath)
	if _, err := store.Append([]byte("live line\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	published, _, err := jobstore.OutputFileStats(logPath)
	if err != nil {
		t.Fatalf("read published output stats: %v", err)
	}
	if published == store.Len() {
		t.Fatalf("fixture: append published at once (sidecar %d, live %d); the barrier did not hold", published, store.Len())
	}
	jm := &jobmgr.Manager{}
	jm.TestStageRun(job.NewRun(&jobstore.JobRecord{
		JobID:          jobID,
		OwnerSessionID: owner,
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
	}, store, nil))
	sess := &Session{id: owner, stateDir: stateDir, jobManager: jm}
	return liveJobTranscriptFixture{
		sess:  sess,
		store: store,
		jobID: jobID,
	}
}

func TestReadJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		var envelope transcriptview.MarkdownEnvelope
		readBoundTranscript(t, fixture.sess.transcriptSources(), map[string]any{"transcript_ref": "job:" + fixture.jobID}, &envelope)
		if !strings.Contains(envelope.Content, "live line") {
			t.Fatalf("job transcript content %q does not contain the appended line", envelope.Content)
		}
	})
}

func TestPageJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		var envelope liveRetainedPage
		readBoundTranscript(t, fixture.sess.transcriptSources(), map[string]any{"transcript_ref": "job:" + fixture.jobID, "offset_bytes": 0}, &envelope)
		if envelope.Page.Data != "live line\n" || envelope.Page.TotalBytes != fixture.store.Len() {
			t.Fatalf("page = %+v, want %q at total %d", envelope.Page, "live line\n", fixture.store.Len())
		}
	})
}

func TestSearchJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		var search retainedoutput.SearchEnvelope
		readBoundTranscript(t, fixture.sess.transcriptSources(), map[string]any{"transcript_ref": "job:" + fixture.jobID, "output_match": "live line"}, &search)
		if len(search.Matches) != 1 || search.Matches[0].Line != "live line" {
			t.Fatalf("search matches = %+v, want one match for the appended line", search.Matches)
		}
	})
}

func TestOpenJobRetainedTargetFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		_, _, meta, err := codemode.OpenJobRetainedTarget(fixture.sess.transcriptSources(), "job:"+fixture.jobID)
		if err != nil {
			t.Fatalf("open job retained target: %v", err)
		}
		if meta.TotalBytes != fixture.store.Len() {
			t.Fatalf("retained target total = %d, want live total %d", meta.TotalBytes, fixture.store.Len())
		}
	})
}

type liveJobTreeFixture struct {
	root, coordinator, worker *Session
	rootJob, coordinatorJob   liveJob
	workerJob                 liveJob
}

// newLiveJobTreeFixture wires a root, a coordinator delegate below it, and a
// worker delegate below the coordinator, each running one job. Every session
// shares the live controller, as production sessions do, so the encoded owner
// is reachable from any reader.
func newLiveJobTreeFixture(t *testing.T) liveJobTreeFixture {
	t.Helper()
	stateDir := t.TempDir()
	rootID := identifier.MustNewSessionID()
	coordinatorID := identifier.MustNewSessionID()
	workerID := identifier.MustNewSessionID()
	root := &Session{id: rootID, jobManager: &jobmgr.Manager{}, subagents: newSubagentManager(nil)}
	coordinator := &Session{id: coordinatorID, jobManager: &jobmgr.Manager{}, subagents: newSubagentManager(nil)}
	worker := &Session{id: workerID, jobManager: &jobmgr.Manager{}}
	controller := &delegateTreeController{
		rootRuntime: root,
		live: map[string]*delegateLiveState{
			coordinatorID: {runtime: coordinator},
			workerID:      {runtime: worker},
		},
	}
	for _, sess := range []*Session{root, coordinator, worker} {
		sess.delegateController = controller
	}
	root.subagents.track(&subagent{id: coordinatorID, sess: coordinator})
	coordinator.subagents.track(&subagent{id: workerID, sess: worker})
	return liveJobTreeFixture{
		root:           root,
		coordinator:    coordinator,
		worker:         worker,
		rootJob:        startLiveJob(t, stateDir, root, "root line\n"),
		coordinatorJob: startLiveJob(t, stateDir, coordinator, "coordinator line\n"),
		workerJob:      startLiveJob(t, stateDir, worker, "worker line\n"),
	}
}

// startLiveJob opens a running job whose live store holds one appended line the
// sidecar has not published, and registers the store on its owner's manager.
func startLiveJob(t *testing.T, stateDir string, owner *Session, line string) liveJob {
	t.Helper()
	jobID := identifier.MustNewJobID(owner.id)
	logPath := filepath.Join(jobmgr.JobsDir(stateDir, owner.id), "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("create job output dir: %v", err)
	}
	store, err := jobstore.CreateOutput(logPath, job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Append([]byte(line)); err != nil {
		t.Fatalf("append output: %v", err)
	}
	published, _, err := jobstore.OutputFileStats(logPath)
	if err != nil {
		t.Fatalf("read published output stats: %v", err)
	}
	if published == store.Len() {
		t.Fatalf("fixture: append published at once (sidecar %d, live %d)", published, store.Len())
	}
	owner.jobManager.TestStageRun(job.NewRun(&jobstore.JobRecord{
		JobID:          jobID,
		OwnerSessionID: owner.id,
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
	}, store, nil))
	return liveJob{id: jobID, path: logPath, store: store}
}

// TestFlushLiveJobOutputFlushesEveryLiveOwner covers the owner directions a
// running job read can take: the reader's own manager, a direct child, a
// nested descendant, an ancestor, and a sibling delegate.
func TestFlushLiveJobOutputFlushesEveryLiveOwner(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		flush func(liveJobTreeFixture) error
		job   func(liveJobTreeFixture) liveJob
	}{
		{
			name:  "own job",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.rootJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.rootJob },
		},
		{
			name:  "direct child",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.coordinatorJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.coordinatorJob },
		},
		{
			name:  "nested descendant",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.workerJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.workerJob },
		},
		{
			name:  "ancestor from a delegate",
			flush: func(f liveJobTreeFixture) error { return f.worker.flushLiveJobOutput(f.rootJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.rootJob },
		},
		{
			name:  "sibling delegate",
			flush: func(f liveJobTreeFixture) error { return f.worker.flushLiveJobOutput(f.coordinatorJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.coordinatorJob },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fixture := newLiveJobTreeFixture(t)
				job := tc.job(fixture)
				if err := tc.flush(fixture); err != nil {
					t.Fatalf("flush live job output: %v", err)
				}
				got, _, err := jobstore.OutputFileStats(job.path)
				if err != nil {
					t.Fatalf("read output stats after flush: %v", err)
				}
				if got != job.store.Len() {
					t.Fatalf("sidecar total = %d, want live total %d", got, job.store.Len())
				}
			})
		})
	}
}

// journalJobRecord appends a start, and when terminalGen is set a finish with
// the given status and reason, for a job with the given owner and parent.
func journalJobRecord(t *testing.T, jm *jobmgr.Manager, jobID, owner, parent string, status jobstore.Status, reason, terminalGen string) {
	t.Helper()
	at := agenttest.ClockStart()
	events := []jobstore.Event{{Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: owner, VisibleToSession: jm.SessionID(), ParentJobID: parent, StartedAt: &at}}
	if status.IsTerminal() {
		events = append(events, jobstore.Event{Kind: jobstore.EventJobFinished, TS: at, JobID: jobID, Status: status, Reason: reason, EndedAt: &at, TerminalGen: terminalGen})
	}
	if err := jm.Store().AppendBatch(events); err != nil {
		t.Fatal(err)
	}
}

func seedRunningJobJournal(t *testing.T, stateDir, ownerSessionID, jobID, outputPath string) {
	t.Helper()
	store, err := jobstore.OpenNoSync(filepath.Join(jobmgr.JobsDir(stateDir, ownerSessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open event store: %v", err)
	}
	started := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	if err := store.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               started,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		OwnerSessionID:   ownerSessionID,
		VisibleToSession: ownerSessionID,
		StartedAt:        &started,
		OutputPath:       outputPath,
		Command:          "printf live",
	}); err != nil {
		_ = store.Close()
		t.Fatalf("append job start: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close event store: %v", err)
	}
}

type liveJob struct {
	id    string
	path  string
	store *jobstore.OutputStore
}
