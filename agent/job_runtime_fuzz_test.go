//go:build evenerfuzz

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/oracle"
)

// FuzzJobManagerErrorRecoveryProgram exercises job-manager construction,
// durable shell-start failure, parent-forward failure, and restart
// reconciliation. All injected failures sit at filesystem/store boundaries;
// createShell only creates the durable record and output holder and never
// starts a process.
func FuzzJobManagerErrorRecoveryProgram(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		{0},
		{1, 2, 3, 4},
		[]byte("job manager durable recovery"),
		{255, 0, 255, 0, 127},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		p := decodeJobManagerErrorProgram(data)
		first := runJobManagerErrorProgram(t, p)
		if replay := runJobManagerErrorProgram(t, p); !reflect.DeepEqual(first, replay) {
			t.Fatalf("job-manager error replay changed:\nfirst:  %#v\nreplay: %#v", first, replay)
		}
	})
}

type jobManagerErrorProgram struct {
	command     string
	description string
	output      string
}

type jobManagerErrorTrace struct {
	ForwardedStatus jobstore.Status
	ForwardedReason string
	RecoveredStatus jobstore.Status
	RecoveredReason string
	RecoveredBytes  int64
	Notifications   int
}

func decodeJobManagerErrorProgram(data []byte) jobManagerErrorProgram {
	word := func(start, limit int) string {
		if start >= len(data) {
			return "empty"
		}
		end := start + limit
		if end > len(data) {
			end = len(data)
		}
		var b strings.Builder
		for _, c := range data[start:end] {
			const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789_-"
			b.WriteByte(alphabet[int(c)%len(alphabet)])
		}
		return b.String()
	}
	return jobManagerErrorProgram{
		command:     "command-" + word(0, 24),
		description: "description-" + word(3, 16),
		output:      "output-" + word(1, 48) + "\n",
	}
}

func runJobManagerErrorProgram(t *testing.T, p jobManagerErrorProgram) jobManagerErrorTrace {
	t.Helper()
	assertJobManagerConstructionFailures(t)
	assertJobManagerCreateFailures(t, p)
	forwardedStatus, forwardedReason := assertJobManagerStartForwardFailure(t, p)
	recoveredStatus, recoveredReason, recoveredBytes, notifications := assertJobManagerLostRuntimeRecovery(t, p)
	return jobManagerErrorTrace{
		ForwardedStatus: forwardedStatus,
		ForwardedReason: forwardedReason,
		RecoveredStatus: recoveredStatus,
		RecoveredReason: recoveredReason,
		RecoveredBytes:  recoveredBytes,
		Notifications:   notifications,
	}
}

func assertJobManagerConstructionFailures(t *testing.T) {
	t.Helper()

	t.Run("session_dir", func(t *testing.T) {
		stateFile := filepath.Join(t.TempDir(), "state-file")
		if err := os.WriteFile(stateFile, []byte("not a directory"), 0o600); err != nil {
			t.Fatalf("write state file: %v", err)
		}
		if jm, err := jobmgr.NewNoSync(stateFile, "mkdir-error", nil); jm != nil || err == nil {
			t.Fatalf("constructor session-dir failure = (%p, %v)", jm, err)
		}
	})

	t.Run("jobs_dir", func(t *testing.T) {
		stateDir := t.TempDir()
		dir := jobmgr.JobsDir(stateDir, "jobs-dir-error")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir session dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "jobs"), []byte("not a directory"), 0o600); err != nil {
			t.Fatalf("write jobs file: %v", err)
		}
		if jm, err := jobmgr.NewNoSync(stateDir, "jobs-dir-error", nil); jm != nil || err == nil {
			t.Fatalf("constructor jobs-dir failure = (%p, %v)", jm, err)
		}
	})

	want := errors.New("scripted store open failure")
	outputOpened := false
	jm, err := jobmgr.NewWithStoreOpen(t.TempDir(), "constructor-error", nil,
		func(string) (*jobstore.Store, error) { return nil, want },
		func(string, int64) (*jobstore.OutputStore, error) {
			outputOpened = true
			return nil, errors.New("unexpected output create")
		})
	if jm != nil || !errors.Is(err, want) || outputOpened {
		t.Fatalf("constructor store failure = (%p, %v, output=%v)", jm, err, outputOpened)
	}

	if got := jobmgr.JobsDir("", "fallback-session"); got != schema.SessionWorkDir("", "fallback-session") {
		t.Fatalf("fallback jobs dir = %q", got)
	}
	if err := (*jobmgr.Manager)(nil).CloseStoreOnly(); err != nil {
		t.Fatalf("nil manager close = %v", err)
	}
}

func assertJobManagerCreateFailures(t *testing.T, p jobManagerErrorProgram) {
	t.Helper()

	t.Run("output_open", func(t *testing.T) {
		jm := newTestJM(t)
		defer jm.CloseStoreOnly()
		want := errors.New("scripted output open failure")
		jm.SetTestHooks(jobmgr.TestHooks{CreateOutput: func(string, int64) (*jobstore.OutputStore, error) { return nil, want }})
		if rec, err := createTestShell(jm, createShellOpts{Command: p.command}); rec != nil || !errors.Is(err, want) {
			t.Fatalf("create with output failure = (%+v, %v)", rec, err)
		}
		if jm.HasLiveRuns() || len(jm.Listing().List(jobview.Filter{})) != 0 {
			t.Fatal("output-open failure left a job behind")
		}
	})

	t.Run("closing", func(t *testing.T) {
		jm := newTestJM(t)
		defer jm.CloseStoreOnly()
		jm.TestSetClosing(true)
		if rec, err := createTestShell(jm, createShellOpts{Command: p.command}); rec != nil || !errors.Is(err, jobmgr.ErrClosing) {
			t.Fatalf("create while closing = (%+v, %v)", rec, err)
		}
		entries, err := os.ReadDir(filepath.Join(jm.Dir(), "jobs"))
		if err != nil {
			t.Fatalf("read output dir: %v", err)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".log") {
				t.Fatalf("closing create retained output %q", entry.Name())
			}
		}
	})

	t.Run("start_append", func(t *testing.T) {
		jm := newTestJM(t)
		defer jm.CloseStoreOnly()
		want := errors.New("scripted job_started append failure")
		jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error {
			return func(jobstore.Event) error { return want }
		}})
		if rec, err := createTestShell(jm, createShellOpts{Command: p.command}); rec != nil || !errors.Is(err, want) {
			t.Fatalf("create with append failure = (%+v, %v)", rec, err)
		}
		if jm.HasLiveRuns() || len(jm.Listing().List(jobview.Filter{})) != 0 {
			t.Fatal("start-append failure left a durable or running job")
		}
	})
}

func assertJobManagerStartForwardFailure(t *testing.T, p jobManagerErrorProgram) (jobstore.Status, string) {
	t.Helper()
	jm := newTestJM(t)
	defer jm.CloseStoreOnly()
	jm.TestSetParentJobID("parent-job")
	want := errors.New("scripted parent forward failure")
	jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
		return func(jobstore.Event) error { return want }
	}})
	rec, err := createTestShell(jm, createShellOpts{Command: p.command, Description: p.description})
	if rec != nil || !errors.Is(err, want) || !errors.Is(err, jobmgr.ErrDelayedShellStartForwardFailed) {
		t.Fatalf("forwarded create = (%+v, %v)", rec, err)
	}
	recs, loadErr := loadStoredJobs(jm)
	if loadErr != nil {
		t.Fatalf("load forward-failed job: %v", loadErr)
	}
	if len(recs) != 1 {
		t.Fatalf("forward-failed records = %d, want 1", len(recs))
	}
	for _, got := range recs {
		if got.Status != jobstore.StatusFailed || got.Reason != "forward_failed" || got.Command != p.command {
			t.Fatalf("forward-failed record = %+v", got)
		}
		return got.Status, got.Reason
	}
	t.Fatal("missing forward-failed record")
	return "", ""
}

func assertJobManagerLostRuntimeRecovery(t *testing.T, p jobManagerErrorProgram) (jobstore.Status, string, int64, int) {
	t.Helper()
	stateDir := t.TempDir()
	jm, err := jobmgr.NewNoSync(stateDir, jobtest.OwnerSessionID, nil)
	if err != nil {
		t.Fatalf("new recovery source: %v", err)
	}
	rec, err := createTestShell(jm, createShellOpts{Command: p.command})
	if err != nil {
		t.Fatalf("create recovery source: %v", err)
	}
	run := jm.TestSnapshot().Runs[rec.JobID]
	if _, err := run.Output.Append([]byte(p.output)); err != nil {
		t.Fatalf("append recovery output: %v", err)
	}
	if err := run.Output.Close(); err != nil {
		t.Fatalf("close recovery output: %v", err)
	}
	jm.TestRemoveRun(rec.JobID)
	if err := jm.CloseStoreOnly(); err != nil {
		t.Fatalf("close recovery source store: %v", err)
	}

	var notifications []delivery.JobNotification
	restarted, err := jobmgr.NewNoSync(stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		notifications = append(notifications, n)
	})
	if err != nil {
		t.Fatalf("new recovery target: %v", err)
	}
	defer restarted.CloseStoreOnly()
	restarted.SetTestHooks(jobmgr.TestHooks{Now: func() time.Time { return time.Unix(123, 0).UTC() }})
	if err := restarted.ReconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost job: %v", err)
	}
	_, got, err := restarted.RecordForRead(rec.JobID)
	if err != nil {
		t.Fatalf("load reconciled job: %v", err)
	}
	if got == nil || got.Status != jobstore.StatusStopped || got.Reason != "runtime_lost" || got.OutputBytes != int64(len(p.output)) {
		t.Fatalf("reconciled record = %+v", got)
	}
	if len(notifications) != 1 || notifications[0].JobID != rec.JobID || notifications[0].OutputBytes != int64(len(p.output)) {
		t.Fatalf("recovery notifications = %+v", notifications)
	}
	assertJobEventBatchAndWatchFiltering(t, restarted)
	return got.Status, got.Reason, got.OutputBytes, len(notifications)
}

func assertJobEventBatchAndWatchFiltering(t *testing.T, jm *jobmgr.Manager) {
	t.Helper()
	if err := jm.TestAppendJobEvents(nil); err != nil {
		t.Fatalf("append empty event batch: %v", err)
	}

	var single, batch int
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error {
		return func(jobstore.Event) error { single++; return nil }
	}})
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvents: func(func([]jobstore.Event) error) func([]jobstore.Event) error {
		return func(events []jobstore.Event) error { batch += len(events); return nil }
	}})
	events := []jobstore.Event{{Kind: jobstore.EventWatchCleared}, {Kind: jobstore.EventWatchCleared}}
	if err := jm.TestAppendJobEvents(events[:1]); err != nil {
		t.Fatalf("append single event: %v", err)
	}
	if err := jm.TestAppendJobEvents(events); err != nil {
		t.Fatalf("append event batch: %v", err)
	}
	if single != 1 || batch != 2 {
		t.Fatalf("append dispatch = (single=%d, batch=%d)", single, batch)
	}

	watches := map[string]*jobstore.WatchRecord{
		"nil":      nil,
		"inactive": {Active: false, Generation: "inactive"},
		"no-gen":   {Active: true},
		"excluded": {Active: true, Generation: "excluded", Target: "other"},
		"z-active": {Active: true, Generation: "z", Target: "job"},
		"a-active": {Active: true, Generation: "a", Target: "job"},
	}
	clears := jobmgr.WatchClearEventsForRecords(watches, time.Unix(9, 0).UTC(), "watched_job_terminal", func(w *jobstore.WatchRecord) bool {
		return w.Target == "job"
	})
	if len(clears) != 2 || clears[0].WatchID != "a-active" || clears[1].WatchID != "z-active" {
		t.Fatalf("filtered watch clears = %+v", clears)
	}
	for _, event := range clears {
		if event.Watch == nil || event.Watch.EndReason != "auto_removed_terminal" {
			t.Fatalf("watch clear payload = %+v", event)
		}
	}
}

// FuzzJobRuntimeRecoveryProgram drives the durable shell-job lifecycle through
// three production paths that are awkward to reach with ordinary tool-call
// fuzzing: foreground max-runtime promotion, a running Session's output/read/
// stop cycle, and a restarted job manager's runtime-lost reconciliation.
//
// The stream executor is scripted at the process boundary, all timers use
// FakeClock, and the only filesystem state is each test's temp job store. The
// program never starts a subprocess, sends a provider request, or uses network
// state. Its oracles assert terminal durability, output identity, virtual-wait
// progress, restart recovery, and stable externally visible runtime results.
//
// Registry: native:agent:.:FuzzJobRuntimeRecoveryProgram::job_shell.go;jobs.go;session_tools_jobs.go
func FuzzJobRuntimeRecoveryProgram(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		{0},
		{1, 2, 3, 4, 5, 6, 7, 8},
		{255, 254, 253, 252, 251, 250, 249, 248},
		[]byte("runtime output and a longer fuzz program"),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		p := jrrpDecode(data)
		jrrpAssertStartOnlyContextContract(t)

		// A fresh replay cannot retain a job ID or terminal generation, but every
		// observable job result must still be identical.
		first := jrrpRunRuntimeTimeout(t, p)
		if replay := jrrpRunRuntimeTimeout(t, p); replay != first {
			t.Fatalf("runtime-timeout replay changed:\nfirst=%+v\nreplay=%+v", first, replay)
		}

		jrrpAssertForegroundPromotion(t, p)
		jrrpAssertFinalizationRetries(t, p)
		jrrpAssertShellFailureEdges(t, p)
		jrrpAssertSessionOutputAndStop(t, p)
		jrrpAssertPrunedOutputLifecycle(t, p)
		jrrpAssertStructuredValidation(t, p)
		jrrpAssertRestartReconciliation(t, p)
	})
}

// jrrpReader makes a finite semantic program from arbitrary fuzz bytes. Missing
// bytes are zero so appending input only extends later choices.
type jrrpReader struct {
	data []byte
	pos  int
}

func (r *jrrpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *jrrpReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *jrrpReader) word(max int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789_-"
	n := 1 + r.intn(max)
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.intn(len(alphabet))]
	}
	return string(b)
}

type jrrpProgram struct {
	runtimeOutput string
	liveOutput    string
	marker        string
	exitCode      int
}

func jrrpDecode(data []byte) jrrpProgram {
	r := &jrrpReader{data: data}
	marker := "needle-" + r.word(18)
	return jrrpProgram{
		runtimeOutput: "runtime-" + r.word(24) + "\n" + marker + "\n",
		liveOutput: strings.Join([]string{
			"first-" + r.word(24),
			marker,
			"middle-" + r.word(24),
			"last-" + r.word(24),
			"",
		}, "\n"),
		marker:   marker,
		exitCode: []int{0, 1, 42, 143, -1}[r.intn(5)],
	}
}

type jrrpContextKey struct{}

// jrrpAssertStartOnlyContextContract validates the context transferred to a
// process start: it inherits parent values before launch, observes a cancellation
// before detach, and deliberately stops observing cancellation after detach.
func jrrpAssertStartOnlyContextContract(t *testing.T) {
	t.Helper()
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), jrrpContextKey{}, "start-value"))
	start, detach := job.NewStartOnlyContext(parent)
	if _, ok := start.Deadline(); ok {
		t.Fatal("start-only context unexpectedly invented a deadline")
	}
	if got, _ := start.Value(jrrpContextKey{}).(string); got != "start-value" {
		t.Fatalf("start-only context value = %q, want inherited value", got)
	}
	if start.Err() != nil {
		t.Fatalf("fresh start-only context error = %v", start.Err())
	}
	_ = start.Done()
	detach()
	start.DetachAfterStart()
	cancel()
	select {
	case <-start.Done():
		t.Fatal("start-only context observed cancellation after detach")
	default:
	}
	if start.Err() != nil {
		t.Fatalf("detached start-only context error = %v", start.Err())
	}

	preStart, preCancel := context.WithCancel(context.Background())
	pre, _ := job.NewStartOnlyContext(preStart)
	preCancel()
	<-pre.Done()
	if pre.Err() != context.Canceled {
		t.Fatalf("pre-detach cancellation = %v, want context.Canceled", pre.Err())
	}
}

// jrrpRuntimeExecutor is a process-boundary fake. It writes a fixed bounded
// stream, then waits until runShell's signal path releases it. No host process
// can be created by this executor.
type jrrpRuntimeExecutor struct {
	output    []byte
	exitCode  int
	done      chan struct{}
	once      sync.Once
	startOnce sync.Once
	signals   atomic.Int32
	start     context.Context
	startOnly interface{ DetachAfterStart() }
	started   chan struct{}
	accepted  chan struct{}
	startErr  error
}

func (e *jrrpRuntimeExecutor) StreamCommand(ctx context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	e.start = ctx
	e.startOnly, _ = ctx.(interface{ DetachAfterStart() })
	if e.started != nil {
		e.startOnce.Do(func() { close(e.started) })
	}
	// These calls exercise the context contract at the real process boundary.
	_, _ = ctx.Deadline()
	_ = ctx.Done()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_ = ctx.Value(jrrpContextKey{})
	if e.startErr != nil {
		return nil, e.startErr
	}
	if _, err := out.Write(e.output); err != nil {
		return nil, err
	}
	if e.accepted != nil {
		close(e.accepted)
	}
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.done
			return e.exitCode, nil
		},
		Signal: func() {
			e.signals.Add(1)
			e.once.Do(func() { close(e.done) })
		},
	}, nil
}

type jrrpRuntimeSummary struct {
	Status            string
	Reason            string
	Output            string
	TotalBytes        int64
	DroppedBytes      int64
	HasExitCode       bool
	ExitCode          int
	NotificationCount int
}

func jrrpRunRuntimeTimeout(t *testing.T, p jrrpProgram) jrrpRuntimeSummary {
	t.Helper()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
	jm.SetTestHooks(jobmgr.TestHooks{Now: clk.Now})
	defer func() {
		if err := jm.Close(); err != nil {
			t.Fatalf("close runtime job manager: %v", err)
		}
	}()

	var notifications []delivery.JobNotification
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notifications = append(notifications, n) }
	}})
	exec := &jrrpRuntimeExecutor{
		output:   []byte(p.runtimeOutput),
		exitCode: p.exitCode,
		done:     make(chan struct{}),
	}
	resultCh := make(chan shelltool.Result, 1)
	go func() {
		resultCh <- runShell(context.Background(), jm, exec, shelltool.Request{
			Command:        "scripted-runtime",
			BlockTimeoutMS: 5000,
			MaxRuntimeMS:   100,
			WorkingDir:     "/virtual/runtime",
		})
	}()

	// One foreground-block timer and one max-runtime timer must both be armed
	// before virtual time can advance. This avoids wall-clock coordination.
	clk.BlockUntil(2)
	clk.Advance(100 * time.Millisecond)
	res := <-resultCh
	if exec.start == nil || exec.startOnly == nil {
		t.Fatal("runtime executor did not receive a start context")
	}
	exec.startOnly.DetachAfterStart()
	if exec.start.Err() != nil {
		t.Fatalf("detached runtime start context error = %v", exec.start.Err())
	}
	if got := exec.signals.Load(); got != 1 {
		t.Fatalf("runtime signal count = %d, want 1", got)
	}
	if res.JobID == "" || res.Status != string(jobstore.StatusStopped) || res.Reason != "run_timeout" || res.RunningInBackground || res.TimedOut {
		t.Fatalf("runtime result = %+v, want durable stopped/run_timeout foreground result", res)
	}
	if res.Output != p.runtimeOutput || res.TotalBytes != int64(len(p.runtimeOutput)) || res.DroppedBytes != 0 || res.Truncated {
		t.Fatalf("runtime output result = %+v, want exact bounded output", res)
	}
	if res.ExitCode == nil || *res.ExitCode != p.exitCode {
		t.Fatalf("runtime exit code = %v, want %d", res.ExitCode, p.exitCode)
	}

	_, rec, err := jm.RecordForRead(res.JobID)
	if err != nil {
		t.Fatalf("load runtime record: %v", err)
	}
	if rec == nil || rec.Status != jobstore.StatusStopped || rec.Reason != "run_timeout" || rec.OutputBytes != int64(len(p.runtimeOutput)) || rec.WorkingDir != "/virtual/runtime" {
		t.Fatalf("durable runtime record = %+v", rec)
	}
	if len(notifications) != 1 || notifications[0].JobID != res.JobID || notifications[0].Status != string(jobstore.StatusStopped) {
		t.Fatalf("runtime notifications = %+v, want one terminal notification", notifications)
	}
	output, total, truncated, err := jm.ReadOutput(res.JobID, shellInlineOutputBytes)
	if err != nil || output != p.runtimeOutput || total != int64(len(p.runtimeOutput)) || truncated {
		t.Fatalf("durable runtime output = %q, %d, %v, %v", output, total, truncated, err)
	}

	return jrrpRuntimeSummary{
		Status:            res.Status,
		Reason:            res.Reason,
		Output:            res.Output,
		TotalBytes:        res.TotalBytes,
		DroppedBytes:      res.DroppedBytes,
		HasExitCode:       res.ExitCode != nil,
		ExitCode:          p.exitCode,
		NotificationCount: len(notifications),
	}
}

// jrrpAssertForegroundPromotion covers the other durable branch of a
// foreground shell: its block timeout promotes the job, exposes the live-work
// handle while it is running, and then a caller stop wins the terminal race.
func jrrpAssertForegroundPromotion(t *testing.T, p jrrpProgram) {
	t.Helper()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
	jm.SetTestHooks(jobmgr.TestHooks{Now: clk.Now})
	defer func() {
		if err := jm.Close(); err != nil {
			t.Fatalf("close promoted job manager: %v", err)
		}
	}()

	exec := &jrrpRuntimeExecutor{
		output:   []byte(p.runtimeOutput),
		exitCode: p.exitCode,
		done:     make(chan struct{}),
	}
	resultCh := make(chan shelltool.Result, 1)
	go func() {
		resultCh <- runShell(context.Background(), jm, exec, shelltool.Request{
			Command:        "scripted-promotion",
			BlockTimeoutMS: 1000,
			WorkingDir:     "/virtual/promoted",
		})
	}()
	clk.BlockUntil(1)
	clk.Advance(time.Second)
	res := <-resultCh
	if res.JobID == "" || res.Status != string(jobstore.StatusRunning) || res.Reason != "foreground_timeout" || !res.RunningInBackground || !res.TimedOut {
		t.Fatalf("foreground promotion result = %+v", res)
	}
	if res.Output != p.runtimeOutput || res.TotalBytes != int64(len(p.runtimeOutput)) || res.Truncated || res.DroppedBytes != 0 {
		t.Fatalf("foreground promotion output = %+v", res)
	}
	foundLiveWork := false
	for _, handle := range jm.LiveShellHandles() {
		if handle.Dir == "/virtual/promoted" && strings.Contains(handle.Handle, res.JobID) {
			foundLiveWork = true
		}
	}
	if !foundLiveWork {
		t.Fatalf("live work handles = %+v, want promoted shell %q", jm.LiveShellHandles(), res.JobID)
	}
	done, ok := jm.JobDone(res.JobID)
	if !ok {
		t.Fatalf("promoted job %q has no done channel", res.JobID)
	}
	if _, err := jm.Stop(res.JobID); err != nil {
		t.Fatalf("stop promoted job: %v", err)
	}
	<-done
	if got := exec.signals.Load(); got != 1 {
		t.Fatalf("promoted job signal count = %d, want 1", got)
	}
	_, rec, err := jm.RecordForRead(res.JobID)
	if err != nil {
		t.Fatalf("load promoted job: %v", err)
	}
	if rec == nil || rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("stopped promoted record = %+v", rec)
	}

	// A delayed shell that never reaches durable start still has to release its
	// output store and done waiters when the manager abandons that one runtime.
	delayed, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "abandon-only"})
	if err != nil {
		t.Fatalf("new delayed shell: %v", err)
	}
	jm.AbandonRunningJobs()
	select {
	case <-delayed.Done():
	default:
		t.Fatal("abandoned delayed shell left its done channel open")
	}
	if _, ok := jm.JobDone(delayed.Rec.JobID); ok {
		t.Fatalf("abandoned delayed shell %q is still running", delayed.Rec.JobID)
	}
}

// jrrpAssertFinalizationRetries drives each durable retry loop with a fake
// clock. The write seam fails a bounded number of job_finished events, then
// heals; each loop must converge to one terminal record without duplicate owner
// notification for a synchronous kept shell result.
func jrrpAssertFinalizationRetries(t *testing.T, p jrrpProgram) {
	t.Helper()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
	jm.SetTestHooks(jobmgr.TestHooks{Now: clk.Now})
	defer func() {
		if err := jm.Close(); err != nil {
			t.Fatalf("close retry job manager: %v", err)
		}
	}()

	var notifications []delivery.JobNotification
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notifications = append(notifications, n) }
	}})
	const retryFailures = job.FinalizeAttempts - 1
	failFinished := true
	installFinishedFailures := func(n int) *int {
		attempts := 0
		jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(origAppend func(jobstore.Event) error) func(jobstore.Event) error {
			return func(e jobstore.Event) error {
				if failFinished && e.Kind == jobstore.EventJobFinished && attempts < n {
					attempts++
					return errors.New("scripted job_finished persistence failure")
				}
				return origAppend(e)
			}
		}})
		return &attempts
	}
	advanceRetries := func(n int) {
		for i := 0; i < n; i++ {
			clk.BlockUntil(1)
			clk.Advance(time.Second)
		}
	}

	first, err := createTestShell(jm, createShellOpts{Command: "retry-bounded"})
	if err != nil {
		t.Fatalf("create retry job: %v", err)
	}
	firstAttempts := installFinishedFailures(retryFailures)
	code := p.exitCode
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- jm.ShellFinalization(first.JobID, jobstore.StatusCompleted, "exit_zero", &code).WithRetry(jm.Clock())
	}()
	advanceRetries(retryFailures)
	if err := <-firstDone; err != nil {
		t.Fatalf("bounded finalizer retry: %v", err)
	}
	if *firstAttempts != retryFailures {
		t.Fatalf("bounded finalizer failures = %d, want %d", *firstAttempts, retryFailures)
	}

	second, err := createTestShell(jm, createShellOpts{Command: "retry-until-durable"})
	if err != nil {
		t.Fatalf("create detached retry job: %v", err)
	}
	secondAttempts := installFinishedFailures(2)
	secondDone := make(chan struct{})
	go func() {
		jm.ShellFinalization(second.JobID, jobstore.StatusCompleted, "exit_zero", &code).UntilDurable(jm.Clock())
		close(secondDone)
	}()
	advanceRetries(2)
	<-secondDone
	if *secondAttempts != 2 {
		t.Fatalf("detached finalizer failures = %d, want 2", *secondAttempts)
	}

	// This shell is intentionally delayed until its result is kept. Its retry
	// path must converge without arming an owner notification because the result
	// is already delivered inline to the caller.
	failFinished = false
	kept, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "retry-kept"})
	if err != nil {
		t.Fatalf("new kept delayed shell: %v", err)
	}
	if err := jm.CommitDelayedShell(kept); err != nil {
		t.Fatalf("commit kept delayed shell: %v", err)
	}
	beforeKeptNotifications := len(notifications)
	keptAttempts := installFinishedFailures(2)
	keptDone := make(chan struct{})
	go func() {
		jm.KeptSyncFinalization(kept, jobstore.StatusCompleted, "exit_zero", &code).UntilDurable(jm.Clock())
		close(keptDone)
	}()
	advanceRetries(2)
	<-keptDone
	if *keptAttempts != 2 {
		t.Fatalf("kept finalizer failures = %d, want 2", *keptAttempts)
	}
	if len(notifications) != beforeKeptNotifications {
		t.Fatalf("kept shell enqueued duplicate owner notification: before=%d after=%d", beforeKeptNotifications, len(notifications))
	}

	recs, err := loadStoredJobs(jm)
	if err != nil {
		t.Fatalf("load retried records: %v", err)
	}
	for _, jobID := range []string{first.JobID, second.JobID, kept.Rec.JobID} {
		rec := recs[jobID]
		if rec == nil || rec.Status != jobstore.StatusCompleted || rec.Reason != "exit_zero" {
			t.Fatalf("retried record %q = %+v", jobID, rec)
		}
	}
}

// jrrpAssertShellFailureEdges covers the shell paths where starting is refused,
// a foreground tool context is cancelled after the process boundary accepts it,
// durable start persistence fails, and a runtime timeout outlives its bounded
// synchronous finalization retry before the detached retry converges.
func jrrpAssertShellFailureEdges(t *testing.T, p jrrpProgram) {
	t.Helper()

	t.Run("start_error", func(t *testing.T) {
		jm := newTestJM(t)
		defer func() {
			if err := jm.Close(); err != nil {
				t.Fatalf("close start-error manager: %v", err)
			}
		}()
		exec := &jrrpRuntimeExecutor{
			done:     make(chan struct{}),
			startErr: errors.New("scripted stream start error"),
		}
		res := runShell(context.Background(), jm, exec, shelltool.Request{Command: "start-error", BlockTimeoutMS: 1000})
		if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
			t.Fatalf("start error result = %+v", res)
		}
		if jobs := jm.Listing().List(jobview.Filter{}); len(jobs) != 0 {
			t.Fatalf("start error left durable jobs: %+v", jobs)
		}
	})

	t.Run("foreground_cancel", func(t *testing.T) {
		jm := newTestJM(t)
		clk := agenttest.NewFakeClock()
		jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
		jm.SetTestHooks(jobmgr.TestHooks{Now: clk.Now})
		defer func() {
			if err := jm.Close(); err != nil {
				t.Fatalf("close cancellation manager: %v", err)
			}
		}()
		ctx, cancel := context.WithCancel(context.Background())
		exec := &jrrpRuntimeExecutor{
			output:   []byte(p.runtimeOutput),
			exitCode: p.exitCode,
			done:     make(chan struct{}),
			started:  make(chan struct{}),
			accepted: make(chan struct{}),
		}
		resultCh := make(chan shelltool.Result, 1)
		go func() {
			resultCh <- runShell(ctx, jm, exec, shelltool.Request{Command: "cancel-after-start", BlockTimeoutMS: 1000})
		}()
		<-exec.started
		<-exec.accepted
		cancel()
		res := <-resultCh
		if res.Status != string(jobstore.StatusStopped) || res.Reason != "cancelled" || res.RunningInBackground || res.TimedOut || res.Output != p.runtimeOutput {
			t.Fatalf("foreground cancellation result = %+v", res)
		}
		if got := exec.signals.Load(); got != 1 {
			t.Fatalf("foreground cancellation signal count = %d, want 1", got)
		}
		if jobs := jm.Listing().List(jobview.Filter{}); len(jobs) != 0 {
			t.Fatalf("foreground cancellation left durable jobs: %+v", jobs)
		}
	})

	t.Run("background_start_persist_error", func(t *testing.T) {
		jm := newTestJM(t)
		defer func() {
			if err := jm.Close(); err != nil {
				t.Fatalf("close start-persist manager: %v", err)
			}
		}()
		jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(origAppend func(jobstore.Event) error) func(jobstore.Event) error {
			return func(e jobstore.Event) error {
				if e.Kind == jobstore.EventJobStarted {
					return errors.New("scripted job_started persistence error")
				}
				return origAppend(e)
			}
		}})
		exec := &jrrpRuntimeExecutor{output: []byte(p.runtimeOutput), done: make(chan struct{})}
		res := runShell(context.Background(), jm, exec, shelltool.Request{Command: "persist-error", Background: true})
		if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
			t.Fatalf("background start persistence result = %+v", res)
		}
		if got := exec.signals.Load(); got != 1 {
			t.Fatalf("background start persistence signal count = %d, want 1", got)
		}
		if jobs := jm.Listing().List(jobview.Filter{}); len(jobs) != 0 {
			t.Fatalf("background start persistence left durable jobs: %+v", jobs)
		}
	})

	t.Run("runtime_finalizer_exhaustion", func(t *testing.T) {
		jm := newTestJM(t)
		clk := agenttest.NewFakeClock()
		jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
		jm.SetTestHooks(jobmgr.TestHooks{Now: clk.Now})
		defer func() {
			if err := jm.Close(); err != nil {
				t.Fatalf("close runtime-finalizer manager: %v", err)
			}
		}()
		finishFailures := 0
		jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(origAppend func(jobstore.Event) error) func(jobstore.Event) error {
			return func(e jobstore.Event) error {
				if e.Kind == jobstore.EventJobFinished && finishFailures < job.FinalizeAttempts {
					finishFailures++
					return errors.New("scripted terminal persistence error")
				}
				return origAppend(e)
			}
		}})
		exec := &jrrpRuntimeExecutor{
			output:   []byte(p.runtimeOutput),
			exitCode: p.exitCode,
			done:     make(chan struct{}),
		}
		resultCh := make(chan shelltool.Result, 1)
		go func() {
			resultCh <- runShell(context.Background(), jm, exec, shelltool.Request{
				Command:        "runtime-finalizer-exhaustion",
				BlockTimeoutMS: 5000,
				MaxRuntimeMS:   100,
			})
		}()
		clk.BlockUntil(2)
		clk.Advance(100 * time.Millisecond)
		for i := 0; i < job.FinalizeAttempts-1; i++ {
			// The foreground block timer remains armed until runShell returns;
			// wait for it plus the retry sleep before advancing virtual time.
			clk.BlockUntil(2)
			clk.Advance(time.Second)
		}
		res := <-resultCh
		if res.JobID == "" || res.Status != string(jobstore.StatusFailed) || res.Reason != "finalize_failed" || !res.RunningInBackground || res.TimedOut {
			t.Fatalf("runtime finalizer exhaustion result = %+v", res)
		}
		if finishFailures != job.FinalizeAttempts {
			t.Fatalf("runtime finalizer failures = %d, want %d", finishFailures, job.FinalizeAttempts)
		}
		if done, ok := jm.JobDone(res.JobID); ok {
			<-done
		}
		_, rec, err := jm.RecordForRead(res.JobID)
		if err != nil {
			t.Fatalf("load detached runtime record: %v", err)
		}
		if rec == nil || rec.Status != jobstore.StatusStopped || rec.Reason != "run_timeout" {
			t.Fatalf("detached runtime record = %+v", rec)
		}
	})
}

func jrrpStopState(t *testing.T, value any) jobStopResult {
	t.Helper()
	state, ok := value.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("job_stop value type = %T, want StateResult", value)
	}
	b, err := json.Marshal(state.State)
	if err != nil {
		t.Fatalf("marshal job_stop state: %v", err)
	}
	var out jobStopResult
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal job_stop state: %v", err)
	}
	return out
}

func jrrpAssertSessionOutputAndStop(t *testing.T, p jrrpProgram) {
	t.Helper()
	s := newTestSession(t)
	jm := s.jobManager
	clk := agenttest.NewFakeClock()
	jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
	jm.SetTestHooks(jobmgr.TestHooks{Now: clk.Now})

	rec, err := createTestShell(jm, createShellOpts{Command: "scripted-session", Description: "fuzz runtime output"})
	if err != nil {
		t.Fatalf("create session job: %v", err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
	if run == nil || run.Output == nil {
		t.Fatalf("session job %q has no runtime output store", rec.JobID)
	}
	if n, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte(p.liveOutput)); err != nil || n != len(p.liveOutput) {
		t.Fatalf("append session job output = %d, %v", n, err)
	}

	statusValue, err := jobStatusTool(s, map[string]any{"job_id": rec.JobID}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("job_status: %v", err)
	}
	statusState, ok := statusValue.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("job_status value type = %T, want StateResult", statusValue)
	}
	if !strings.Contains(statusState.Output, rec.JobID) {
		t.Fatalf("job_status output = %q, want job id", statusState.Output)
	}
	listValue, err := jobListTool(s, map[string]any{"limit": 10}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("job_list: %v", err)
	}
	listState, ok := listValue.(tooldefs.StateResult)
	if !ok || !strings.Contains(listState.Output, rec.JobID) {
		t.Fatalf("job_list value = %#v, want running job", listValue)
	}

	// Stop drives the public Session wrapper, its bounded done wait, and the
	// shell terminal precedence rule. The signal completes only the scripted run.
	var finalizeOnce sync.Once
	run.Signal = func() {
		finalizeOnce.Do(func() {
			go func() {
				terminalStatus, terminalReason, exitCode := shellTerminalForTest(jm, run, p.exitCode, false, nil)
				if err := jm.Finalize(rec.JobID, terminalStatus, terminalReason, exitCode); err != nil {
					t.Errorf("finalize stopped session job: %v", err)
				}
			}()
		})
	}
	stopValue, err := jobStopTool(context.Background(), s, map[string]any{
		"job_id":      rec.JobID,
		"max_wait_ms": 1000,
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("job_stop: %v", err)
	}
	stop := jrrpStopState(t, stopValue)
	if stop.ID != rec.JobID || stop.Status != string(jobstore.StatusCancelled) || stop.PreviousStatus != string(jobstore.StatusRunning) || stop.Outcome != "cancelled_by_request" {
		t.Fatalf("job_stop result = %+v", stop)
	}

	output, total, truncated, err := jm.ReadOutput(rec.JobID, shellInlineOutputBytes)
	if err != nil || output != p.liveOutput || total != int64(len(p.liveOutput)) || truncated {
		t.Fatalf("terminal session output = %q, %d, %v, %v", output, total, truncated, err)
	}
	head, headTotal, headTruncated, err := jm.ReadOutputFromHead(rec.JobID, shellInlineOutputBytes)
	if err != nil || head != p.liveOutput || headTotal != int64(len(p.liveOutput)) || headTruncated {
		t.Fatalf("terminal session output head = %q, %d, %v, %v", head, headTotal, headTruncated, err)
	}
}

// jrrpAssertPrunedOutputLifecycle runs a real OutputStore at a minimized
// retention cap. This makes the retained-tail contract cheap to fuzz while
// preserving the production job-manager and durable metadata paths.
func jrrpAssertPrunedOutputLifecycle(t *testing.T, p jrrpProgram) {
	t.Helper()
	jm := newTestJM(t)
	defer func() {
		if err := jm.Close(); err != nil {
			t.Fatalf("close pruned-output job manager: %v", err)
		}
	}()
	jm.SetTestHooks(jobmgr.TestHooks{CreateOutput: func(path string, _ int64) (*jobstore.OutputStore, error) {
		return jobstore.CreateOutputNoSync(path, 64)
	}})

	rec, err := createTestShell(jm, createShellOpts{Command: "retained-tail"})
	if err != nil {
		t.Fatalf("create pruned-output job: %v", err)
	}
	run, _, _ := jm.RecordForRead(rec.JobID)
	if run == nil {
		t.Fatalf("pruned-output job %q is not running", rec.JobID)
	}
	payload := strings.Repeat("discard-", 24) + "retained-" + p.marker + "\n"
	if len(payload) <= 64 {
		t.Fatalf("pruned-output payload is too small: %d", len(payload))
	}
	if n, err := jm.AppendJobOutput(rec.JobID, run.Output, []byte(payload)); err != nil || n != len(payload) {
		t.Fatalf("append pruned-output payload = %d, %v", n, err)
	}
	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize pruned-output job: %v", err)
	}

	output, total, truncated, err := jm.ReadOutput(rec.JobID, shellInlineOutputBytes)
	if err != nil || total != int64(len(payload)) || !truncated || !strings.Contains(output, p.marker) {
		t.Fatalf("pruned terminal tail = %q, %d, %v, %v", output, total, truncated, err)
	}
	head, headTotal, headTruncated, err := jm.ReadOutputFromHead(rec.JobID, shellInlineOutputBytes)
	if err != nil || headTotal != int64(len(payload)) || !headTruncated || !strings.Contains(head, p.marker) {
		t.Fatalf("pruned terminal head = %q, %d, %v, %v", head, headTotal, headTruncated, err)
	}
	parts, err := jm.ReadOutputHeadTail(rec.JobID, shellInlineOutputBytes, shellInlineOutputBytes, shellInlineOutputBytes)
	if err != nil || parts.RetainedStart <= 0 {
		t.Fatalf("pruned output dropped bytes = %d, %v", parts.RetainedStart, err)
	}
}

func jrrpAssertStructuredValidation(t *testing.T, p jrrpProgram) {
	t.Helper()
	const schema = `{"type":"object","properties":{"value":{"type":"string"}},"required":["value"]}`
	value := map[string]any{"value": p.marker}
	for _, tc := range []struct {
		name, resultSchema string
		value              any
		reason             string
	}{
		{name: "valid marker", value: value, resultSchema: schema},
		{name: "invalid value", value: map[string]any{"value": 7}, resultSchema: schema, reason: "schema_validation_failed"},
		{name: "invalid schema", value: value, resultSchema: `{"type":"not-a-json-schema-type"}`, reason: "schema_validation_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finish := delegateFinishFromRun(delegateTerminalRunInputs{
				communicated:            true,
				structuredResult:        tc.value,
				structuredResultPresent: true,
				descriptor:              delegatestore.Descriptor{ResultSchema: json.RawMessage(tc.resultSchema)},
			})
			packet := finish.packet
			if packet.StructuredResultSource != "schema" || packet.StructuredResultValid == nil || *packet.StructuredResultValid != (tc.reason == "") || packet.StructuredResultReason != tc.reason {
				t.Fatalf("structured result = %#v, want reason %q", packet, tc.reason)
			}
		})
	}
}

func jrrpAssertRestartReconciliation(t *testing.T, p jrrpProgram) {
	t.Helper()
	stateDir := t.TempDir()
	original, err := jobmgr.NewNoSync(stateDir, jobtest.OwnerSessionID, nil)
	if err != nil {
		t.Fatalf("new original job manager: %v", err)
	}
	freezeClock(original)
	run, err := original.NewDelayedShell(jobmgr.ShellSpec{Command: "scripted-restart"})
	if err != nil {
		t.Fatalf("create restart job: %v", err)
	}
	if err := original.CommitDelayedShell(run); err != nil {
		t.Fatalf("commit restart job: %v", err)
	}
	rec := run.Rec
	run, _, _ = original.RecordForRead(rec.JobID)
	if run == nil {
		t.Fatalf("restart job %q is not running", rec.JobID)
	}
	if _, err := original.AppendJobOutput(rec.JobID, run.Output, []byte(p.liveOutput)); err != nil {
		t.Fatalf("append restart output: %v", err)
	}
	// Simulate a process restart: runtime state disappears without a terminal
	// event, while the durable started event and output remain on disk.
	original.AbandonRunningJobs()
	if err := original.CloseStoreOnly(); err != nil {
		t.Fatalf("close original job store: %v", err)
	}

	var notifications []delivery.JobNotification
	restarted, err := jobmgr.NewNoSync(stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		notifications = append(notifications, n)
	})
	if err != nil {
		t.Fatalf("new restarted job manager: %v", err)
	}
	freezeClock(restarted)
	defer func() {
		if err := restarted.Close(); err != nil {
			t.Fatalf("close restarted job manager: %v", err)
		}
	}()
	if err := restarted.ReconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost job: %v", err)
	}

	_, recovered, err := restarted.RecordForRead(rec.JobID)
	if err != nil {
		t.Fatalf("load reconciled job: %v", err)
	}
	if recovered == nil || recovered.Status != jobstore.StatusStopped || recovered.Reason != "runtime_lost" || recovered.OutputBytes != int64(len(p.liveOutput)) {
		t.Fatalf("reconciled record = %+v", recovered)
	}
	if len(notifications) != 1 || notifications[0].JobID != rec.JobID || notifications[0].Status != string(jobstore.StatusStopped) || notifications[0].OutputBytes != int64(len(p.liveOutput)) {
		t.Fatalf("reconcile notifications = %+v", notifications)
	}
	output, total, truncated, err := restarted.ReadOutput(rec.JobID, shellInlineOutputBytes)
	if err != nil || output != p.liveOutput || total != int64(len(p.liveOutput)) || truncated {
		t.Fatalf("reconciled output = %q, %d, %v, %v", output, total, truncated, err)
	}
	if err := restarted.ReconcileLostJobs(); err != nil {
		t.Fatalf("idempotent reconciliation: %v", err)
	}
	if len(notifications) != 1 {
		t.Fatalf("idempotent reconciliation re-enqueued notifications: %+v", notifications)
	}
}

// shfz_exitCodes spans the exit-code classes shellTerminal branches on: zero
// (completed), positive, a signal-ish 143, and negatives.
var shfz_exitCodes = []int{0, 1, 2, 127, 143, -1}

// shfz_foregroundInputs is the decoded fuzz program for the clean foreground
// path: a bounded output stream, an exit code, and whether Wait reports an error.
type shfz_foregroundInputs struct {
	chunks   [][]byte
	exitCode int
	waitErr  bool
}

// shfz_decodeForeground maps the fuzzer's bytes to bounded foreground inputs.
// Output is capped far below the 8 MiB retention cap so nothing is pruned and
// the captured tail equals the full stream (the faithful-output invariant).
func shfz_decodeForeground(data []byte) shfz_foregroundInputs {
	r := &seqReader{data: data}
	nChunks := r.intn(6)
	chunks := make([][]byte, 0, nChunks)
	for i := 0; i < nChunks; i++ {
		n := r.intn(200)
		b := make([]byte, n)
		for j := range b {
			b[j] = r.next()
		}
		chunks = append(chunks, b)
	}
	return shfz_foregroundInputs{
		chunks:   chunks,
		exitCode: shfz_exitCodes[r.intn(len(shfz_exitCodes))],
		waitErr:  r.next()&1 == 1,
	}
}

// shfz_summary is the comparable projection of a shelltool.Result used by the
// determinism oracle. JobID is excluded because it is a fresh random ID per run.
type shfz_summary struct {
	Status       string
	Reason       string
	Output       string
	TotalBytes   int64
	DroppedBytes int64
	Truncated    bool
	Background   bool
	HasExit      bool
	ExitCode     int
}

func shfz_summarize(res shelltool.Result) shfz_summary {
	s := shfz_summary{
		Status:       res.Status,
		Reason:       res.Reason,
		Output:       res.Output,
		TotalBytes:   res.TotalBytes,
		DroppedBytes: res.DroppedBytes,
		Truncated:    res.Truncated,
		Background:   res.RunningInBackground,
	}
	if res.ExitCode != nil {
		s.HasExit = true
		s.ExitCode = *res.ExitCode
	}
	return s
}

// shfz_runForeground drives one foreground runShell to completion on a fresh
// job manager and discards the ephemeral job, returning its summary. Each call
// is self-contained so it can be replayed for the determinism oracle.
func shfz_runForeground(t *testing.T, in shfz_foregroundInputs) shfz_summary {
	t.Helper()
	jm := newTestJM(t)
	defer func() { _ = jm.Close() }()

	se := &scriptedShellExecutor{chunks: in.chunks, exitCode: in.exitCode}
	if in.waitErr {
		se.waitErr = errFuzzShellWait
	}
	res := runShell(context.Background(), jm, se, shelltool.Request{
		Command:        "fuzz",
		BlockTimeoutMS: 60000,
	})
	if res.Settle != nil {
		_ = res.Settle(false)
	}
	return shfz_summarize(res)
}

// shfzShellError is a stable sentinel error class for the fake executor's
// Wait/StreamCommand failures, so the harness never depends on a real process.
type shfzShellError string

func (e shfzShellError) Error() string { return string(e) }

var errFuzzShellWait = shfzShellError("wait failed")

// FuzzShfz_RunShellForeground fuzzes the foreground shell path — the
// job-output capture/digest branch of runShell — with a fake StreamingExecutor
// that emits fuzzed output bytes and a fuzzed exit code (never a real process).
//
// Oracles:
//   - never panics (any decodable bytes);
//   - faithful bounded capture: the result's Output is exactly the concatenated
//     fake output, TotalBytes is its length, and (because output stays below the
//     retention cap) it is not truncated and drops nothing;
//   - exit-code contract: Wait error -> failed/wait_failed; else exit 0 ->
//     completed/exit_zero; else a negative exit -> command_killed/
//     killed_by_signal and other non-zero exits -> command_exited_nonzero/
//     exit_nonzero (the command's outcome, not a job failure); ExitCode
//     echoes the fake;
//   - deterministic: replaying the same inputs on a fresh manager yields an
//     identical result summary.
//
// Registry: native:agent:.:FuzzShfz_RunShellForeground::job_shell.go#runShell
func FuzzShfz_RunShellForeground(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 3, 'a', 'b', 'c', 0})            // one chunk, exit 0
	f.Add([]byte{2, 2, 'x', 'y', 2, 'z', 'w', 1, 1}) // two chunks, nonzero exit, wait err
	f.Add([]byte{3, 4, 1, 2, 3, 4, 0, 5, 'p', 'q', 'r', 's', 't', 3})
	f.Add([]byte{0, 3})                                                       // no chunks, exit 127
	f.Add([]byte{1, 10, 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'H', 'I', 'J', 5}) // negative exit

	f.Fuzz(func(t *testing.T, data []byte) {
		in := shfz_decodeForeground(data)

		got := shfz_runForeground(t, in)

		want := bytes.Join(in.chunks, nil)
		if got.Output != string(want) {
			t.Fatalf("captured output not faithful: got %d bytes, want %d bytes", len(got.Output), len(want))
		}
		if got.TotalBytes != int64(len(want)) {
			t.Fatalf("TotalBytes = %d, want %d", got.TotalBytes, len(want))
		}
		if got.Truncated {
			t.Fatalf("Truncated = true for a %d-byte (sub-cap) output", len(want))
		}
		if got.DroppedBytes != 0 {
			t.Fatalf("DroppedBytes = %d, want 0 for a sub-cap output", got.DroppedBytes)
		}
		if got.Background {
			t.Fatalf("foreground within-bound result marked background: %+v", got)
		}

		wantStatus, wantReason := shfz_wantForegroundStatus(in)
		if got.Status != wantStatus || got.Reason != wantReason {
			t.Fatalf("status/reason = %q/%q, want %q/%q (exit=%d waitErr=%v)",
				got.Status, got.Reason, wantStatus, wantReason, in.exitCode, in.waitErr)
		}
		if !got.HasExit {
			t.Fatalf("foreground result missing exit code: %+v", got)
		}
		if got.ExitCode != in.exitCode {
			t.Fatalf("ExitCode = %d, want %d", got.ExitCode, in.exitCode)
		}

		// Determinism: a replay on a fresh manager reproduces the summary.
		oracle.Deterministic(t, func(_ int) shfz_summary {
			return shfz_runForeground(t, in)
		}, 0, func(a, b shfz_summary) bool { return a == b })
	})
}

func shfz_wantForegroundStatus(in shfz_foregroundInputs) (status, reason string) {
	switch {
	case in.waitErr:
		return string(jobstore.StatusFailed), "wait_failed"
	case in.exitCode == 0:
		return string(jobstore.StatusCompleted), "exit_zero"
	case in.exitCode < 0:
		return string(jobstore.StatusCommandKilled), "killed_by_signal"
	default:
		return string(jobstore.StatusCommandExitedNonzero), "exit_nonzero"
	}
}

// shfz_knownStatuses is the closed set of statuses a shelltool.Result may carry.
var shfz_knownStatuses = map[string]bool{
	string(jobstore.StatusRunning):              true,
	string(jobstore.StatusCompleted):            true,
	string(jobstore.StatusFailed):               true,
	string(jobstore.StatusCommandExitedNonzero): true,
	string(jobstore.StatusCommandKilled):        true,
	string(jobstore.StatusStopped):              true,
	string(jobstore.StatusCancelled):            true,
}

// shfz_modeInputs is the decoded fuzz program for the mode/fault sweep.
type shfz_modeInputs struct {
	background bool
	startErr   bool
	cancelCtx  bool
	faultStart bool
	settleKeep bool
	fg         shfz_foregroundInputs
}

func shfz_decodeModes(data []byte) shfz_modeInputs {
	r := &seqReader{data: data}
	flags := r.next()
	m := shfz_modeInputs{
		background: flags&1 == 1,
		startErr:   flags&2 == 2,
		cancelCtx:  flags&4 == 4,
		faultStart: flags&8 == 8,
		settleKeep: flags&16 == 16,
	}
	m.fg = shfz_decodeForeground(r.data[r.pos:])
	return m
}

// FuzzShfz_RunShellModes sweeps the non-happy control paths of runShell with the
// same fake executor: background promotion, a start error (StreamCommand returns
// an error), a pre-cancelled tool context, and an injected persist fault on the
// job-started event. It never forks a process and never waits on a real timer
// (Wait returns promptly), so it stays fast and deterministic.
//
// Oracles (all under never-panic):
//   - the result is always a well-formed shelltool.Result of the shell type with a
//     status drawn from the closed status set;
//   - a fake start error or a pre-cancelled context yields a clean
//     failed/start_failed result with no durable job — not a panic;
//   - a background start that both commits and finalizes reports a running job
//     with a job_id, and drains to a terminal record.
//
// Registry: native:agent:.:FuzzShfz_RunShellModes::job_shell.go#runShell
func FuzzShfz_RunShellModes(f *testing.F) {
	f.Add([]byte{0, 1, 3, 'a', 'b', 'c', 0})       // plain foreground
	f.Add([]byte{1, 0})                            // background, no output
	f.Add([]byte{2})                               // start error
	f.Add([]byte{4})                               // cancelled context
	f.Add([]byte{9, 1, 2, 'x', 'y', 0})            // background + fault on started event
	f.Add([]byte{16, 1, 4, 'd', 'a', 't', 'a', 0}) // foreground, settle keep
	f.Add([]byte{3})                               // background + start error

	f.Fuzz(func(t *testing.T, data []byte) {
		m := shfz_decodeModes(data)

		jm := newTestJM(t)
		defer func() { _ = jm.Close() }()
		if m.faultStart {
			failAppendN(jm, jobstore.EventJobStarted, 1)
		}

		se := &scriptedShellExecutor{
			chunks:   m.fg.chunks,
			exitCode: m.fg.exitCode,
			signaled: make(chan struct{}),
		}
		if m.fg.waitErr {
			se.waitErr = errFuzzShellWait
		}
		if m.startErr {
			se.startErr = errFuzzShellStart
		}

		ctx := context.Background()
		if m.cancelCtx {
			c, cancel := context.WithCancel(ctx)
			cancel()
			ctx = c
		}

		res := runShell(ctx, jm, se, shelltool.Request{
			Command:        "fuzz",
			Background:     m.background,
			BlockTimeoutMS: 60000,
		})

		if res.Type != string(jobstore.JobShell) {
			t.Fatalf("result type = %q, want shell", res.Type)
		}
		if !shfz_knownStatuses[res.Status] {
			t.Fatalf("result status = %q, not in the known status set", res.Status)
		}

		// A start error or a pre-cancelled context must fail cleanly with no
		// durable job. (A background fault on the started event is the same
		// clean start_failed shape but is checked implicitly below.)
		if m.startErr || m.cancelCtx {
			if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" {
				t.Fatalf("start-failure result = %+v, want failed/start_failed", res)
			}
			if res.JobID != "" || res.RunningInBackground {
				t.Fatalf("start-failure result must carry no durable job: %+v", res)
			}
			return
		}

		if m.background {
			if m.faultStart {
				if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" {
					t.Fatalf("background commit-fault = %+v, want failed/start_failed", res)
				}
				return
			}
			if res.JobID == "" || !res.RunningInBackground {
				t.Fatalf("background start = %+v, want running job with id", res)
			}
			shfz_drainBackground(t, jm, res.JobID)
			return
		}

		// Foreground within-bound: settle either commits (keep) or discards.
		if res.Settle != nil {
			jobID := res.Settle(m.settleKeep)
			if m.settleKeep && !m.faultStart && jobID == "" {
				t.Fatalf("settle(keep) returned no job_id for a healthy commit")
			}
			if !m.settleKeep && jobID != "" {
				t.Fatalf("settle(discard) returned a job_id %q", jobID)
			}
		}
	})
}

var errFuzzShellStart = shfzShellError("start failed")

// shfz_drainBackground waits for a promoted background job to reach its terminal
// done signal so the manager can be closed without abandoning a live job.
func shfz_drainBackground(t *testing.T, jm *jobmgr.Manager, jobID string) {
	t.Helper()
	done, live := jm.JobDone(jobID)
	if !live || done == nil {
		return // already finalized and reaped
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("background job %s did not finish", jobID)
	}
}
