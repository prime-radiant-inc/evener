package agent

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/llm"
)

type reminderShellEnv struct {
	*execenv.LocalExecutionEnvironment
	mu       sync.Mutex
	releases []func()
}

func newReminderShellEnv(dir string) *reminderShellEnv {
	return &reminderShellEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir),
	}
}

func (e *reminderShellEnv) StreamCommand(_ context.Context, command, _ string, _ map[string]string, _ io.Writer) (*execenv.StreamHandle, error) {
	if strings.TrimSpace(command) == "true" {
		return &execenv.StreamHandle{
			Wait:   func() (int, error) { return 0, nil },
			Signal: func() {},
		}, nil
	}
	done := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(done) }) }
	e.mu.Lock()
	e.releases = append(e.releases, release)
	e.mu.Unlock()
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-done
			return 0, nil
		},
		Signal: release,
	}, nil
}

func (e *reminderShellEnv) releaseAll() {
	e.mu.Lock()
	releases := slices.Clone(e.releases)
	e.mu.Unlock()
	for _, fn := range releases {
		fn()
	}
}

// reminderRig is a session on a fake clock whose wake func counts kicks, so a
// test can tell an idle session was woken without running its serve loop.
type reminderRig struct {
	sess  *Session
	clock *agenttest.FakeClock
	woken chan struct{}
}

func newReminderRig(t *testing.T, opts ...sessionOpt) *reminderRig {
	t.Helper()
	env := newReminderShellEnv(t.TempDir())
	r := &reminderRig{clock: agenttest.NewFakeClock(), woken: make(chan struct{}, 16)}
	r.sess = newSession(t, append([]sessionOpt{withEnv(env), withClock(r.clock)}, opts...)...)
	t.Cleanup(func() {
		env.releaseAll()
		waitForAllJobsSettled(t, r.sess.jobManager)
	})
	r.sess.jobManager.reminderClock = r.clock
	r.sess.SetNotifyFunc(func() { r.woken <- struct{}{} })
	return r
}

func (r *reminderRig) startShell(t *testing.T) string {
	t.Helper()
	res := r.sess.reg.ExecuteCall(context.Background(), r.sess.env, llm.ToolCallData{
		ID: "start", Name: "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("shell: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil || out.JobID == "" {
		t.Fatalf("shell result has no job_id: %v (%s)", err, res.Output)
	}
	return out.JobID
}

// advance moves the fake clock and waits for the reminder callback it fired.
func (r *reminderRig) advance(d time.Duration) {
	r.clock.Advance(d)
	r.clock.Drain()
}

// reminders drains the session's pending notifications and returns the
// long-running-job reminders among them: watch-kind notifications that name no
// job. Everything else (job completions) is discarded.
func (r *reminderRig) reminders() []delivery.JobNotification {
	var out []delivery.JobNotification
	for _, n := range r.sess.drainJobNotifications() {
		if n.IsWatch() && n.JobID == "" {
			out = append(out, n)
		}
	}
	return out
}

// listed reports whether the reminder's rendered block names jobID.
func listed(n delivery.JobNotification, jobID string) bool {
	return strings.Contains(delivery.FormatJobNotificationBlock(n, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent), jobID)
}

func TestIdleSessionIsWokenWithLongRunningJobReminder(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	jobID := r.startShell(t)

	r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
	if got := len(r.woken); got != 0 {
		t.Fatalf("woken %d times before the job was %v old", got, delivery.LongRunningJobSilenceInterval)
	}

	for tick := 1; tick <= 2; tick++ {
		r.advance(delivery.LongRunningJobSilenceInterval)
		if got := len(r.woken); got != 1 {
			t.Fatalf("tick %d: wakes = %d, want 1", tick, got)
		}
		<-r.woken
		reminders := r.reminders()
		if len(reminders) != 1 || !listed(reminders[0], jobID) {
			t.Fatalf("tick %d: reminders = %+v, want one naming %s", tick, reminders, jobID)
		}
	}
}

func TestLongRunningJobReminderIsOnePerSession(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	ids := []string{r.startShell(t), r.startShell(t), r.startShell(t)}

	r.advance(delivery.LongRunningJobSilenceInterval)

	if got := len(r.woken); got != 1 {
		t.Fatalf("wakes = %d, want 1", got)
	}
	reminders := r.reminders()
	if len(reminders) != 1 {
		t.Fatalf("reminders = %d, want 1", len(reminders))
	}
	for _, id := range ids {
		if !listed(reminders[0], id) {
			t.Errorf("reminder does not list %s", id)
		}
	}
}

func TestActiveTurnReceivesLongRunningJobReminder(t *testing.T) {
	t.Parallel()
	var r *reminderRig
	age := llm.ToolCallData{ID: "age", Name: "age_jobs", Arguments: []byte(`{}`), Type: "function"}
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.ToolCallResponse(age) }, func(llm.Request) llm.Response { return agenttest.FinalResponse("noted") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("unexpected extra turn") })
	r = newReminderRig(t, withAdapter(adapter))
	jobID := r.startShell(t)
	r.sess.registerTool("age_jobs", "test-only: let the running job pass the reminder age",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			r.advance(delivery.LongRunningJobSilenceInterval)
			return "aged", nil
		})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := r.sess.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want 2 (the tool round, then one carrying the reminder)", len(requests))
	}
	if !requestsContain(requests[1:], "<job-notification", jobID) {
		t.Fatal("the request after the tool round does not carry the reminder naming the job")
	}
	if pending := r.sess.peekNotifications(); pending != 0 {
		t.Fatalf("pending job notifications after the turn = %d, want 0: the reminder must be consumed in-turn", pending)
	}
}

func TestNoReminderAfterLongJobsFinish(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	first, second := r.startShell(t), r.startShell(t)

	r.advance(delivery.LongRunningJobSilenceInterval)
	if reminders := r.reminders(); len(reminders) != 1 || !listed(reminders[0], first) || !listed(reminders[0], second) {
		t.Fatalf("first tick reminders = %+v, want one naming both jobs", reminders)
	}

	if _, err := r.sess.jobManager.stop(first); err != nil {
		t.Fatalf("stop %s: %v", first, err)
	}
	waitForShellDone(t, r.sess.jobManager, first)
	r.advance(delivery.LongRunningJobSilenceInterval)
	reminders := r.reminders()
	if len(reminders) != 1 || listed(reminders[0], first) || !listed(reminders[0], second) {
		t.Fatalf("second tick reminders = %+v, want one naming only %s", reminders, second)
	}

	if _, err := r.sess.jobManager.stop(second); err != nil {
		t.Fatalf("stop %s: %v", second, err)
	}
	waitForShellDone(t, r.sess.jobManager, second)
	r.sess.drainJobNotifications()
	for len(r.woken) > 0 {
		<-r.woken
	}
	r.advance(delivery.LongRunningJobSilenceInterval)
	r.advance(delivery.LongRunningJobSilenceInterval)
	if got := r.reminders(); len(got) != 0 {
		t.Fatalf("reminders after every job finished = %+v, want none", got)
	}
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes after every job finished = %d, want 0", got)
	}
}

func TestPendingLongRunningJobReminderIsReplacedNotQueued(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	first, second := r.startShell(t), r.startShell(t)

	// Nothing drains the queue, as when an open question parks the session.
	r.advance(delivery.LongRunningJobSilenceInterval)
	if _, err := r.sess.jobManager.stop(first); err != nil {
		t.Fatalf("stop %s: %v", first, err)
	}
	waitForShellDone(t, r.sess.jobManager, first)
	r.advance(delivery.LongRunningJobSilenceInterval)
	r.advance(delivery.LongRunningJobSilenceInterval)

	reminders := r.reminders()
	if len(reminders) != 1 {
		t.Fatalf("queued reminders = %d, want 1", len(reminders))
	}
	if listed(reminders[0], first) || !listed(reminders[0], second) {
		t.Fatalf("the surviving reminder must list only %s", second)
	}
}

func TestLongRunningJobReminderListsShellJobsOnly(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	shell := r.startShell(t)
	jm := r.sess.jobManager
	const delegateID = "job_delegate_not_listed"
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: &jobstore.JobRecord{JobID: delegateID, Type: jobstore.JobType(jobstore.DelegateResourceType), StartedAt: jm.now()}})
	jm.mu.Unlock()
	defer func() {
		jm.mu.Lock()
		jm.runs.Remove(delegateID)
		jm.mu.Unlock()
	}()

	r.advance(delivery.LongRunningJobSilenceInterval)

	reminders := r.reminders()
	if len(reminders) != 1 || !listed(reminders[0], shell) || listed(reminders[0], delegateID) {
		t.Fatalf("reminders = %+v, want one naming only the shell job", reminders)
	}
}

func TestNoLongRunningJobReminderAfterClose(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	r.startShell(t)

	r.sess.Close()
	for len(r.woken) > 0 {
		<-r.woken
	}
	r.sess.drainJobNotifications()
	r.advance(delivery.LongRunningJobSilenceInterval)

	if got := r.reminders(); len(got) != 0 {
		t.Fatalf("reminders after close = %+v, want none", got)
	}
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes after close = %d, want 0", got)
	}
}

func TestForegroundShellThatCompletesNeverArmsTheReminder(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	before := r.clock.PendingCallbacks()

	res := r.sess.reg.ExecuteCall(context.Background(), r.sess.env, llm.ToolCallData{
		ID: "fg", Name: "shell",
		Arguments: json.RawMessage(`{"command":"true"}`),
	})
	if res.IsError {
		t.Fatalf("shell: %s", res.Output)
	}

	if got := r.clock.PendingCallbacks(); got != before {
		t.Fatalf("armed clock callbacks after a completed foreground shell = %d, want %d", got, before)
	}
}

func TestActiveShellOutputSuppressesLongRunningReminder(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	jobID := r.startShell(t)

	var offset int64
	chunk := []byte("progress\n")
	for step := range 9 {
		r.advance(20 * time.Minute)
		offset += int64(len(chunk))
		r.sess.jobManager.feedJobOutputWithProvenance(jobID, chunk, offset, nil)
		if got := len(r.woken); got != 0 {
			t.Fatalf("step %d: wakes = %d while shell produces output, want 0", step, got)
		}
		if got := r.reminders(); len(got) != 0 {
			t.Fatalf("step %d: reminders = %+v while shell produces output, want none", step, got)
		}
	}

	r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes before %v of silence = %d, want 0", delivery.LongRunningJobSilenceInterval, got)
	}

	r.advance(time.Minute)
	if got := len(r.woken); got != 1 {
		t.Fatalf("wakes after %v of silence = %d, want 1", delivery.LongRunningJobSilenceInterval, got)
	}
	<-r.woken
	reminders := r.reminders()
	if len(reminders) != 1 || !listed(reminders[0], jobID) {
		t.Fatalf("reminders after silence = %+v, want one naming %s", reminders, jobID)
	}
}

func TestLongRunningReminderCapsAtTwoAndResetsOnNewOutput(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	jobID := r.startShell(t)

	r.advance(delivery.LongRunningJobSilenceInterval)
	if got := len(r.woken); got != 1 {
		t.Fatalf("first wake count = %d, want 1", got)
	}
	<-r.woken
	first := r.reminders()
	if len(first) != 1 || !listed(first[0], jobID) {
		t.Fatalf("first reminder = %+v, want one naming %s", first, jobID)
	}
	if len(first[0].FinalSilenceReminderJobs) != 0 {
		t.Fatalf("first reminder FinalSilenceReminderJobs = %v, want empty", first[0].FinalSilenceReminderJobs)
	}

	r.advance(delivery.LongRunningJobSilenceInterval)
	if got := len(r.woken); got != 1 {
		t.Fatalf("second wake count = %d, want 1", got)
	}
	<-r.woken
	second := r.reminders()
	if len(second) != 1 || !listed(second[0], jobID) {
		t.Fatalf("second reminder = %+v, want one naming %s", second, jobID)
	}
	if !slices.Equal(second[0].FinalSilenceReminderJobs, []string{jobID}) {
		t.Fatalf("second reminder FinalSilenceReminderJobs = %v, want [%s]", second[0].FinalSilenceReminderJobs, jobID)
	}

	// Past the two-reminder cap, the silent stretch emits no further wakes and drops its timer.
	if got := r.clock.PendingCallbacks(); got != 0 {
		t.Fatalf("pending clock callbacks after cap = %d, want 0", got)
	}
	r.advance(delivery.LongRunningJobSilenceInterval)
	r.advance(2 * time.Hour)
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes after cap = %d, want 0", got)
	}
	if got := r.reminders(); len(got) != 0 {
		t.Fatalf("reminders after cap = %+v, want none", got)
	}

	// New output proves the job is alive and resets the cadence for a future silent stretch.
	chunk := []byte("alive again\n")
	r.sess.jobManager.feedJobOutputWithProvenance(jobID, chunk, int64(len(chunk)), nil)
	r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes before fresh silence window = %d, want 0", got)
	}
	r.advance(time.Minute)
	if got := len(r.woken); got != 1 {
		t.Fatalf("wakes after fresh silence window = %d, want 1", got)
	}
	<-r.woken
	restarted := r.reminders()
	if len(restarted) != 1 || !listed(restarted[0], jobID) {
		t.Fatalf("restarted reminder = %+v, want one naming %s", restarted, jobID)
	}
	if len(restarted[0].FinalSilenceReminderJobs) != 0 {
		t.Fatalf("restarted first reminder FinalSilenceReminderJobs = %v, want empty", restarted[0].FinalSilenceReminderJobs)
	}
}

func TestLongRunningReminderPullsTimerForwardAndRearmsAfterCap(t *testing.T) {
	t.Parallel()

	t.Run("pulls timer forward for earlier promoted shell", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jm := r.sess.jobManager

		// Job B starts in foreground at T=0 (not armed yet).
		t0 := r.clock.Now()
		r.advance(time.Minute)
		// Job A starts in background at T=1m, arming the timer for T=56m.
		jobA := r.startShell(t)

		r.advance(time.Minute) // T=2m
		const jobB = "job_promoted_earlier"
		jm.mu.Lock()
		jm.runs.Put(&job.Run{
			Rec: &jobstore.JobRecord{
				JobID:        jobB,
				Type:         jobstore.JobShell,
				Command:      "slow-build",
				StartedAt:    t0,
				LastActivity: &t0,
			},
		})
		jm.mu.Unlock()
		t.Cleanup(func() {
			jm.mu.Lock()
			jm.runs.Remove(jobB)
			jm.mu.Unlock()
		})
		jm.armLongRunningReminder()

		// At T=55m (53m later), Job B must wake before Job A's T=56m deadline.
		r.advance(delivery.LongRunningJobSilenceInterval - 2*time.Minute)
		if got := len(r.woken); got != 1 {
			t.Fatalf("wakes at T=55m = %d, want 1", got)
		}
		<-r.woken
		first := r.reminders()
		if len(first) != 1 || !listed(first[0], jobB) || listed(first[0], jobA) {
			t.Fatalf("T=55m reminder = %+v, want only %s", first, jobB)
		}

		// One minute later (T=56m), Job A wakes on its own 55m silence mark.
		r.advance(time.Minute)
		if got := len(r.woken); got != 1 {
			t.Fatalf("wakes at T=56m = %d, want 1", got)
		}
		<-r.woken
		second := r.reminders()
		if len(second) != 1 || !listed(second[0], jobA) || listed(second[0], jobB) {
			t.Fatalf("T=56m reminder = %+v, want only %s", second, jobA)
		}
	})

	t.Run("rearms timer for new job after earlier job hit cap", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		// Exhaust Job A's two reminders so the manager timer goes dormant.
		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()
		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		jobB := r.startShell(t)
		r.advance(delivery.LongRunningJobSilenceInterval)
		if got := len(r.woken); got != 1 {
			t.Fatalf("wakes for new job after earlier cap = %d, want 1", got)
		}
		<-r.woken
		got := r.reminders()
		if len(got) != 1 || !listed(got[0], jobB) || listed(got[0], jobA) {
			t.Fatalf("new-job reminder = %+v, want only %s", got, jobB)
		}
	})

	t.Run("defers to in-flight callback when pull-forward Stop returns false", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jm := r.sess.jobManager
		t0 := r.clock.Now()
		jobA := r.startShell(t)

		// Hold jm.mu while advancing the clock so the armed timer fires and its
		// callback blocks waiting for jm.mu. Calling reconcileLongRunningTimerLocked
		// with an earlier deadline then observes Timer.Stop() == false and must
		// let the in-flight callback process both jobs without leaking a second timer.
		const jobB = "job_earlier_during_fire"
		earlier := t0.Add(-time.Minute)
		jm.mu.Lock()
		r.clock.Advance(delivery.LongRunningJobSilenceInterval)
		jm.runs.Put(&job.Run{
			Rec: &jobstore.JobRecord{
				JobID:        jobB,
				Type:         jobstore.JobShell,
				Command:      "slow-earlier",
				StartedAt:    earlier,
				LastActivity: &earlier,
			},
		})
		jm.reconcileLongRunningTimerLocked(jm.now())
		jm.mu.Unlock()
		t.Cleanup(func() {
			jm.mu.Lock()
			jm.runs.Remove(jobB)
			jm.mu.Unlock()
		})
		r.clock.Drain()

		if got := len(r.woken); got != 1 {
			t.Fatalf("wakes = %d, want 1", got)
		}
		<-r.woken
		got := r.reminders()
		if len(got) != 1 || !listed(got[0], jobA) || !listed(got[0], jobB) {
			t.Fatalf("reminder = %+v, want one naming both %s and %s", got, jobA, jobB)
		}
		if pending := r.clock.PendingCallbacks(); pending != 1 {
			t.Fatalf("pending clock callbacks after reconcile = %d, want 1 (no leaked timer)", pending)
		}
	})
}

func TestFinalLongRunningReminderEmitsSystemNotificationForCappedJobsOnly(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	jobA := r.startShell(t)

	// First wake for jobA must not carry a final-wake system notification.
	r.advance(delivery.LongRunningJobSilenceInterval)
	<-r.woken
	first := r.reminders()
	if len(first) != 1 {
		t.Fatalf("first reminder count = %d, want 1", len(first))
	}
	firstRendered := r.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: first[0]}})
	if strings.Contains(firstRendered, llm.SystemNotificationOpenTag) {
		t.Fatalf("first reminder unexpectedly carried %s:\n%s", llm.SystemNotificationOpenTag, firstRendered)
	}

	// Start jobB at T=55m; at T=110m jobA hits its second (final) reminder while
	// jobB hits its first. One block lists both jobs; the trailing system
	// notification names only jobA.
	jobB := r.startShell(t)
	r.advance(delivery.LongRunningJobSilenceInterval)
	<-r.woken
	second := r.reminders()
	if len(second) != 1 {
		t.Fatalf("second reminder count = %d, want 1", len(second))
	}
	if !slices.Equal(second[0].FinalSilenceReminderJobs, []string{jobA}) {
		t.Fatalf("FinalSilenceReminderJobs = %v, want [%s]", second[0].FinalSilenceReminderJobs, jobA)
	}

	withWatch := r.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: second[0]}})
	if !strings.Contains(withWatch, jobA) || !strings.Contains(withWatch, jobB) {
		t.Fatalf("second reminder must list both %s and %s:\n%s", jobA, jobB, withWatch)
	}
	_, tailWithWatch, found := strings.Cut(withWatch, llm.SystemNotificationOpenTag)
	if !found {
		t.Fatalf("second reminder missing %s:\n%s", llm.SystemNotificationOpenTag, withWatch)
	}
	if !strings.Contains(tailWithWatch, jobA) || strings.Contains(tailWithWatch, jobB) {
		t.Fatalf("final system-notification tail must name only %s, got:\n%s", jobA, tailWithWatch)
	}
	if !strings.Contains(tailWithWatch, "job_watch") {
		t.Fatalf("session with job_watch missing job_watch in final system-notification tail:\n%s", tailWithWatch)
	}

	// Verify live Session rendering honors tool revocation on job_watch.
	r.sess.reg.Remove("job_watch")
	refreshModelFacingCaches(r.sess)
	liveRendered := r.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: second[0]}})
	_, liveTail, found := strings.Cut(liveRendered, llm.SystemNotificationOpenTag)
	if !found {
		t.Fatalf("live session final reminder missing %s:\n%s", llm.SystemNotificationOpenTag, liveRendered)
	}
	if !strings.Contains(liveTail, jobA) || strings.Contains(liveTail, "job_watch") {
		t.Fatalf("live session with unregistered job_watch must name %s and omit job_watch, got:\n%s", jobA, liveTail)
	}
}

func TestPendingLongRunningJobReminderPreservesStillSilentJobsOnReplacement(t *testing.T) {
	t.Parallel()

	t.Run("preserves undelivered cap notice when another job ticks", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		// Model sees jobA's first reminder at T=55m.
		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		// jobB starts at T=56m; the session is then parked with no queue drains.
		r.advance(time.Minute)
		jobB := r.startShell(t)

		// At T=110m, jobA hits its second (final) reminder while parked.
		r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
		// At T=111m, jobB hits its first reminder and replaces the queued snapshot.
		r.advance(time.Minute)

		reminders := r.reminders()
		if len(reminders) != 1 {
			t.Fatalf("queued reminders = %d, want 1", len(reminders))
		}
		if !listed(reminders[0], jobA) || !listed(reminders[0], jobB) {
			t.Fatalf("surviving reminder must list both %s and %s, got:\n%s", jobA, jobB, reminders[0].Note)
		}
		if !slices.Equal(reminders[0].FinalSilenceReminderJobs, []string{jobA}) {
			t.Fatalf("FinalSilenceReminderJobs = %v, want [%s]", reminders[0].FinalSilenceReminderJobs, jobA)
		}
		rendered := r.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: reminders[0]}})
		_, tail, found := strings.Cut(rendered, llm.SystemNotificationOpenTag)
		if !found || !strings.Contains(tail, jobA) || strings.Contains(tail, jobB) {
			t.Fatalf("rendered tail must carry final notice for %s only, got:\n%s", jobA, rendered)
		}

		// Once drained, advancing 55m brings jobB to its #2 (final) reminder and jobC
		// to its #1; already-delivered capped jobA must not reappear in the listing
		// or in FinalSilenceReminderJobs.
		jobC := r.startShell(t)
		r.advance(delivery.LongRunningJobSilenceInterval)
		afterDrain := r.reminders()
		if len(afterDrain) != 1 || !listed(afterDrain[0], jobB) || !listed(afterDrain[0], jobC) || listed(afterDrain[0], jobA) {
			t.Fatalf("post-drain reminder must list %s and %s without already-delivered %s, got:\n%+v", jobB, jobC, jobA, afterDrain)
		}
		if !slices.Equal(afterDrain[0].FinalSilenceReminderJobs, []string{jobB}) {
			t.Fatalf("post-drain FinalSilenceReminderJobs = %v, want [%s]", afterDrain[0].FinalSilenceReminderJobs, jobB)
		}
	})

	t.Run("drops carried job if it emits output before replacement", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		r.advance(time.Minute)
		jobB := r.startShell(t)

		// At T=110m, jobA hits cap while parked.
		r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
		// Before jobB fires at T=111m, jobA emits output and leaves the silent stretch.
		chunk := []byte("alive\n")
		r.sess.jobManager.feedJobOutputWithProvenance(jobA, chunk, int64(len(chunk)), nil)
		r.advance(time.Minute)

		reminders := r.reminders()
		if len(reminders) != 1 {
			t.Fatalf("queued reminders = %d, want 1", len(reminders))
		}
		if listed(reminders[0], jobA) || !listed(reminders[0], jobB) {
			t.Fatalf("surviving reminder must list only %s after %s emitted output, got:\n%s", jobB, jobA, reminders[0].Note)
		}
		if len(reminders[0].FinalSilenceReminderJobs) != 0 {
			t.Fatalf("FinalSilenceReminderJobs = %v, want empty", reminders[0].FinalSilenceReminderJobs)
		}
	})

	t.Run("requeue preserves undelivered cap notice across later tick", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		r.advance(time.Minute)
		jobB := r.startShell(t)

		// At T=110m, jobA's final reminder is drained for an in-flight turn that later requeues it.
		r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
		inFlight := r.reminders()
		if len(inFlight) != 1 || !slices.Equal(inFlight[0].FinalSilenceReminderJobs, []string{jobA}) {
			t.Fatalf("in-flight reminder = %+v, want final reminder for %s", inFlight, jobA)
		}

		// While in-flight, jobB ticks at T=111m, then the failed turn requeues inFlight.
		r.advance(time.Minute)
		r.sess.requeueJobNotifications(inFlight)

		reminders := r.reminders()
		if len(reminders) != 1 {
			t.Fatalf("requeued reminders = %d, want 1", len(reminders))
		}
		if !listed(reminders[0], jobA) || !listed(reminders[0], jobB) {
			t.Fatalf("requeued reminder must list both %s and %s, got:\n%s", jobA, jobB, reminders[0].Note)
		}
		if !slices.Equal(reminders[0].FinalSilenceReminderJobs, []string{jobA}) {
			t.Fatalf("requeued FinalSilenceReminderJobs = %v, want [%s]", reminders[0].FinalSilenceReminderJobs, jobA)
		}
	})

	t.Run("drops stale queued reminder on delivery when output resumes", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		// Model sees jobA's first reminder at T=55m.
		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		// jobA hits its second (final) reminder at T=110m while the session is parked.
		r.advance(delivery.LongRunningJobSilenceInterval)
		// Before delivery, jobA resumes printing and ends its silent stretch.
		chunk := []byte("resumed\n")
		r.sess.jobManager.feedJobOutputWithProvenance(jobA, chunk, int64(len(chunk)), nil)

		survivors, _, _ := r.sess.filterDeliverableJobNotifications(r.sess.drainJobNotifications())
		if len(survivors) != 0 {
			t.Fatalf("deliverable reminders after %s resumed output = %+v, want none", jobA, survivors)
		}

		// When two jobs are queued and only one resumes printing before delivery,
		// the surviving reminder drops the active job and keeps the still-silent one.
		r2 := newReminderRig(t)
		stillSilent := r2.startShell(t)
		resumed := r2.startShell(t)
		r2.advance(delivery.LongRunningJobSilenceInterval)
		<-r2.woken
		r2.reminders()
		// Both hit their final reminder at T=110m while parked, then resumed prints.
		r2.advance(delivery.LongRunningJobSilenceInterval)
		r2.sess.jobManager.feedJobOutputWithProvenance(resumed, chunk, int64(len(chunk)), nil)

		kept, _, _ := r2.sess.filterDeliverableJobNotifications(r2.sess.drainJobNotifications())
		if len(kept) != 1 {
			t.Fatalf("deliverable reminders with one still-silent job = %d, want 1", len(kept))
		}
		if listed(kept[0].Notification, resumed) || !listed(kept[0].Notification, stillSilent) {
			t.Fatalf("surviving reminder must list only %s, got:\n%s", stillSilent, kept[0].Notification.Note)
		}
		if !slices.Equal(kept[0].Notification.FinalSilenceReminderJobs, []string{stillSilent}) {
			t.Fatalf("surviving FinalSilenceReminderJobs = %v, want [%s]", kept[0].Notification.FinalSilenceReminderJobs, stillSilent)
		}
	})
}

// TestGoalHoldActiveOutputShellReceivesBoundedWakes reproduces the continuously
// producing unwatched shell scenario: while an active goal is parked on a
// background shell, ongoing output cannot postpone the timer indefinitely — the
// existing job timer delivers bounded wakes and releases the hold once its wake
// budget is exhausted, while non-goal sessions keep silence-only reminders.
func TestGoalHoldActiveOutputShellReceivesBoundedWakes(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on background shell","next":"log_quietly_and_end_turn"}`

	t.Run("parked goal wakes on bounded cadence and releases hold when budget exhausts", func(t *testing.T) {
		t.Parallel()
		kicks := 0
		r := newReminderRig(t, withSteps(
			func(llm.Request) llm.Response { return quietYieldResponse("q1", quietArgs) },
			func(llm.Request) llm.Response { return quietYieldResponse("q2", quietArgs) },
			func(llm.Request) llm.Response { return quietYieldResponse("q3", quietArgs) },
		))
		r.sess.SetKickFunc(func(string) { kicks++ })
		jobID := r.startShell(t)
		r.sess.getOrCreateGoalStore().Set("investigate service logs", r.clock.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := r.sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("initial continuation: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after initial park = %d, want 0", kicks)
		}

		// Continuously emit output every 20m (well inside the 55m silence window).
		var offset int64
		emitHeartbeat := func() {
			chunk := []byte("heartbeat\n")
			offset += int64(len(chunk))
			r.sess.jobManager.feedJobOutputWithProvenance(jobID, chunk, offset, nil)
		}

		// Wake 1: three 20m intervals (60m > 55m) must still fire a bounded wake
		// despite continuous output.
		for range 3 {
			r.advance(20 * time.Minute)
			emitHeartbeat()
		}
		if got := len(r.woken); got == 0 {
			t.Fatal("parked goal received no wake after 60m of continuous background shell output")
		}
		for len(r.woken) > 0 {
			<-r.woken
		}
		// Ongoing output after the wake fired must not drop the queued goal-hold reminder.
		emitHeartbeat()
		if _, err := r.sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("first reminder notification turn: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after first wake re-park = %d, want 0 (one reminder still remaining)", kicks)
		}

		// Wake 2 (final): another 60m of continuous output fires the final wake
		// and exhausts the shell's automatic goal-hold wake budget without
		// falsely labeling an actively printing job as a final silence reminder.
		for range 3 {
			r.advance(20 * time.Minute)
			emitHeartbeat()
		}
		if got := len(r.woken); got == 0 {
			t.Fatal("parked goal received no second (final) wake after 120m of continuous output")
		}
		for len(r.woken) > 0 {
			<-r.woken
		}
		r.sess.pendingJobNotifsMu.Lock()
		for _, n := range pendingJobNotifications(&r.sess.jobNotifs) {
			if n.IsLongRunningJobsReminder() && len(n.FinalSilenceReminderJobs) > 0 {
				r.sess.pendingJobNotifsMu.Unlock()
				t.Fatalf("continuously printing job check-in set FinalSilenceReminderJobs = %v, want empty", n.FinalSilenceReminderJobs)
			}
		}
		r.sess.pendingJobNotifsMu.Unlock()
		if r.sess.jobManager.hasSupervisedRunningJobs() {
			t.Fatal("after exhausting automatic goal-hold wakes, unwatched shell must stop holding the goal")
		}
		if _, err := r.sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("final reminder notification turn: %v", err)
		}
		if kicks != 1 {
			t.Fatalf("kicks after final wake exhausted budget = %d, want 1 (goal hold must release)", kicks)
		}
	})

	t.Run("non-goal session preserves silence-only reminders for active output", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobID := r.startShell(t)
		var offset int64
		for range 6 {
			r.advance(20 * time.Minute)
			chunk := []byte("heartbeat\n")
			offset += int64(len(chunk))
			r.sess.jobManager.feedJobOutputWithProvenance(jobID, chunk, offset, nil)
		}
		if got := len(r.woken); got != 0 {
			t.Fatalf("wakes for actively printing shell with no parked goal = %d, want 0", got)
		}
		if reminders := r.reminders(); len(reminders) != 0 {
			t.Fatalf("reminders for actively printing shell with no parked goal = %+v, want none", reminders)
		}
	})

	t.Run("fresh output after exhausted silence stretch re-arms goal hold", func(t *testing.T) {
		t.Parallel()
		kicks := 0
		r := newReminderRig(t, withSteps(
			func(llm.Request) llm.Response { return quietYieldResponse("q1", quietArgs) },
			func(llm.Request) llm.Response { return quietYieldResponse("q2", quietArgs) },
			func(llm.Request) llm.Response { return quietYieldResponse("q3", quietArgs) },
		))
		r.sess.SetKickFunc(func(string) { kicks++ })
		jobID := r.startShell(t)
		r.sess.getOrCreateGoalStore().Set("wait across phases", r.clock.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := r.sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("initial continuation: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after initial park = %d, want 0", kicks)
		}

		// Advance silently through both 55m silence reminders so both counters cap out.
		r.advance(delivery.LongRunningJobSilenceInterval)
		for len(r.woken) > 0 {
			<-r.woken
		}
		if _, err := r.sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("first silence reminder turn: %v", err)
		}
		r.advance(delivery.LongRunningJobSilenceInterval)
		for len(r.woken) > 0 {
			<-r.woken
		}
		if r.sess.jobManager.hasSupervisedRunningJobs() {
			t.Fatal("after exhausting both silence reminders, unwatched silent shell must not hold the goal")
		}

		// Fresh output ends the exhausted silence stretch and re-arms the reminder
		// budget so a subsequent quiet yield holds the goal for the next phase.
		chunk := []byte("phase 2 started\n")
		r.sess.jobManager.feedJobOutputWithProvenance(jobID, chunk, int64(len(chunk)), nil)
		if !r.sess.jobManager.hasSupervisedRunningJobs() {
			t.Fatal("fresh output after an exhausted silence stretch must re-arm goal supervision")
		}
		if _, err := r.sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("post-output continuation: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after fresh output re-armed hold = %d, want 0", kicks)
		}
	})

	t.Run("exhausted silent shell does not fire check-in while another shell holds goal", func(t *testing.T) {
		t.Parallel()
		kicks := 0
		r := newReminderRig(t, withSteps(
			func(llm.Request) llm.Response { return quietYieldResponse("q1", quietArgs) },
		))
		r.sess.SetKickFunc(func(string) { kicks++ })
		exhaustedJob := r.startShell(t)
		holderJob := r.startShell(t)

		// Exhaust exhaustedJob's silence reminders while holderJob keeps printing
		// and no goal is parked yet, leaving the goal check-in budget unused.
		var holderOff int64
		pingHolder := func() {
			chunk := []byte("still running\n")
			holderOff += int64(len(chunk))
			r.sess.jobManager.feedJobOutputWithProvenance(holderJob, chunk, holderOff, nil)
		}
		for range 6 {
			r.advance(20 * time.Minute)
			pingHolder()
		}
		for len(r.woken) > 0 {
			<-r.woken
		}
		r.reminders()

		// Park an active goal: holderJob sustains the hold, while exhaustedJob
		// is ineligible and must not receive another check-in.
		r.sess.getOrCreateGoalStore().Set("wait on holder", r.clock.Now())
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := r.sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("park continuation: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after parking on holderJob = %d, want 0", kicks)
		}

		for range 3 {
			r.advance(20 * time.Minute)
			pingHolder()
		}
		reminders := r.reminders()
		if len(reminders) != 1 {
			t.Fatalf("reminders = %d, want 1 (for %s)", len(reminders), holderJob)
		}
		if !listed(reminders[0], holderJob) {
			t.Fatalf("reminder must list %s, got:\n%s", holderJob, reminders[0].Note)
		}
		if listed(reminders[0], exhaustedJob) {
			t.Fatalf("exhausted silent shell %s must not receive a goal-hold check-in, got:\n%s", exhaustedJob, reminders[0].Note)
		}
	})
}
