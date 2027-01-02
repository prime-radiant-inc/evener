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
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/fuzz/oracle"
	"primeradiant.com/evener/llm"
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
		if jm, err := newJobManagerNoSync(stateFile, "mkdir-error", nil); jm != nil || err == nil {
			t.Fatalf("constructor session-dir failure = (%p, %v)", jm, err)
		}
	})

	t.Run("jobs_dir", func(t *testing.T) {
		stateDir := t.TempDir()
		dir := jobsDir(stateDir, "jobs-dir-error")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir session dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "jobs"), []byte("not a directory"), 0o600); err != nil {
			t.Fatalf("write jobs file: %v", err)
		}
		if jm, err := newJobManagerNoSync(stateDir, "jobs-dir-error", nil); jm != nil || err == nil {
			t.Fatalf("constructor jobs-dir failure = (%p, %v)", jm, err)
		}
	})

	want := errors.New("scripted store open failure")
	outputOpened := false
	jm, err := newJobManagerWithStoreOpen(t.TempDir(), "constructor-error", nil,
		func(string) (*jobstore.Store, error) { return nil, want },
		func(string, int64) (*jobstore.OutputStore, error) {
			outputOpened = true
			return nil, errors.New("unexpected output create")
		})
	if jm != nil || !errors.Is(err, want) || outputOpened {
		t.Fatalf("constructor store failure = (%p, %v, output=%v)", jm, err, outputOpened)
	}

	if got := jobsDir("", "fallback-session"); got != schema.SessionWorkDir("", "fallback-session") {
		t.Fatalf("fallback jobs dir = %q", got)
	}
	if err := (*jobManager)(nil).closeStoreOnly(); err != nil {
		t.Fatalf("nil manager close = %v", err)
	}
}

func assertJobManagerCreateFailures(t *testing.T, p jobManagerErrorProgram) {
	t.Helper()

	t.Run("output_open", func(t *testing.T) {
		jm := newTestJM(t)
		defer jm.closeStoreOnly()
		want := errors.New("scripted output open failure")
		jm.createOutput = func(string, int64) (*jobstore.OutputStore, error) { return nil, want }
		if rec, err := jm.createShell(createShellOpts{Command: p.command}); rec != nil || !errors.Is(err, want) {
			t.Fatalf("create with output failure = (%+v, %v)", rec, err)
		}
		if jm.hasLiveRuns() || len(jm.listing().List(jobview.Filter{})) != 0 {
			t.Fatal("output-open failure left a job behind")
		}
	})

	t.Run("closing", func(t *testing.T) {
		jm := newTestJM(t)
		defer jm.closeStoreOnly()
		jm.closing = true
		if rec, err := jm.createShell(createShellOpts{Command: p.command}); rec != nil || !errors.Is(err, errJobManagerClosing) {
			t.Fatalf("create while closing = (%+v, %v)", rec, err)
		}
		entries, err := os.ReadDir(filepath.Join(jm.dir, "jobs"))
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
		defer jm.closeStoreOnly()
		want := errors.New("scripted job_started append failure")
		jm.appendEvent = func(jobstore.Event) error { return want }
		if rec, err := jm.createShell(createShellOpts{Command: p.command}); rec != nil || !errors.Is(err, want) {
			t.Fatalf("create with append failure = (%+v, %v)", rec, err)
		}
		if jm.hasLiveRuns() || len(jm.listing().List(jobview.Filter{})) != 0 {
			t.Fatal("start-append failure left a durable or running job")
		}
	})
}

func assertJobManagerStartForwardFailure(t *testing.T, p jobManagerErrorProgram) (jobstore.Status, string) {
	t.Helper()
	jm := newTestJM(t)
	defer jm.closeStoreOnly()
	jm.parentJobID = "parent-job"
	want := errors.New("scripted parent forward failure")
	jm.forward = func(jobstore.Event) error { return want }
	rec, err := jm.createShell(createShellOpts{Command: p.command, Description: p.description})
	if rec != nil || !errors.Is(err, want) || !errors.Is(err, errDelayedShellStartForwardFailed) {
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
	jm, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, nil)
	if err != nil {
		t.Fatalf("new recovery source: %v", err)
	}
	rec, err := jm.createShell(createShellOpts{Command: p.command})
	if err != nil {
		t.Fatalf("create recovery source: %v", err)
	}
	run := jm.runs.Get(rec.JobID)
	if _, err := run.Output.Append([]byte(p.output)); err != nil {
		t.Fatalf("append recovery output: %v", err)
	}
	if err := run.Output.Close(); err != nil {
		t.Fatalf("close recovery output: %v", err)
	}
	jm.runs.Remove(rec.JobID)
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatalf("close recovery source store: %v", err)
	}

	var notifications []delivery.JobNotification
	restarted, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		notifications = append(notifications, n)
	})
	if err != nil {
		t.Fatalf("new recovery target: %v", err)
	}
	defer restarted.closeStoreOnly()
	restarted.now = func() time.Time { return time.Unix(123, 0).UTC() }
	if err := restarted.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost job: %v", err)
	}
	_, got, err := restarted.recordForRead(rec.JobID)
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

func assertJobEventBatchAndWatchFiltering(t *testing.T, jm *jobManager) {
	t.Helper()
	if err := jm.appendJobEvents(nil); err != nil {
		t.Fatalf("append empty event batch: %v", err)
	}

	var single, batch int
	jm.appendEvent = func(jobstore.Event) error { single++; return nil }
	jm.appendEvents = func(events []jobstore.Event) error { batch += len(events); return nil }
	events := []jobstore.Event{{Kind: jobstore.EventWatchCleared}, {Kind: jobstore.EventWatchCleared}}
	if err := jm.appendJobEvents(events[:1]); err != nil {
		t.Fatalf("append single event: %v", err)
	}
	if err := jm.appendJobEvents(events); err != nil {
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
	clears := recoveredTerminalWatchClearEvents(watches, "job", time.Unix(9, 0).UTC())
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
// Registry: native:agent:.:FuzzJobRuntimeRecoveryProgram::job_shell.go;jobs.go;session_tool_registry.go;watch_runtime.go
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
	jm.clock = clk
	jm.now = clk.Now
	defer func() {
		if err := jm.close(); err != nil {
			t.Fatalf("close runtime job manager: %v", err)
		}
	}()

	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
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

	_, rec, err := jm.recordForRead(res.JobID)
	if err != nil {
		t.Fatalf("load runtime record: %v", err)
	}
	if rec == nil || rec.Status != jobstore.StatusStopped || rec.Reason != "run_timeout" || rec.OutputBytes != int64(len(p.runtimeOutput)) || rec.WorkingDir != "/virtual/runtime" {
		t.Fatalf("durable runtime record = %+v", rec)
	}
	if len(notifications) != 1 || notifications[0].JobID != res.JobID || notifications[0].Status != string(jobstore.StatusStopped) {
		t.Fatalf("runtime notifications = %+v, want one terminal notification", notifications)
	}
	output, total, truncated, err := jm.readOutput(res.JobID, shellInlineOutputBytes)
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
	jm.clock = clk
	jm.now = clk.Now
	defer func() {
		if err := jm.close(); err != nil {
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
	for _, handle := range jm.liveShellHandles() {
		if handle.dir == "/virtual/promoted" && strings.Contains(handle.handle, res.JobID) {
			foundLiveWork = true
		}
	}
	if !foundLiveWork {
		t.Fatalf("live work handles = %+v, want promoted shell %q", jm.liveShellHandles(), res.JobID)
	}
	done, ok := jm.jobDone(res.JobID)
	if !ok {
		t.Fatalf("promoted job %q has no done channel", res.JobID)
	}
	if _, err := jm.stop(res.JobID); err != nil {
		t.Fatalf("stop promoted job: %v", err)
	}
	<-done
	if got := exec.signals.Load(); got != 1 {
		t.Fatalf("promoted job signal count = %d, want 1", got)
	}
	_, rec, err := jm.recordForRead(res.JobID)
	if err != nil {
		t.Fatalf("load promoted job: %v", err)
	}
	if rec == nil || rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("stopped promoted record = %+v", rec)
	}

	// A delayed shell that never reaches durable start still has to release its
	// output store and done waiters when the manager abandons that one runtime.
	delayed, err := jm.newDelayedShell(shelltool.Request{Command: "abandon-only"})
	if err != nil {
		t.Fatalf("new delayed shell: %v", err)
	}
	jm.abandonRunningJobs()
	select {
	case <-delayed.Done():
	default:
		t.Fatal("abandoned delayed shell left its done channel open")
	}
	if _, ok := jm.jobDone(delayed.Rec.JobID); ok {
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
	jm.clock = clk
	jm.now = clk.Now
	defer func() {
		if err := jm.close(); err != nil {
			t.Fatalf("close retry job manager: %v", err)
		}
	}()

	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
	origAppend := jm.appendEvent
	const retryFailures = job.FinalizeAttempts - 1
	installFinishedFailures := func(n int) *int {
		attempts := 0
		jm.appendEvent = func(e jobstore.Event) error {
			if e.Kind == jobstore.EventJobFinished && attempts < n {
				attempts++
				return errors.New("scripted job_finished persistence failure")
			}
			return origAppend(e)
		}
		return &attempts
	}
	advanceRetries := func(n int) {
		for i := 0; i < n; i++ {
			clk.BlockUntil(1)
			clk.Advance(time.Second)
		}
	}

	first, err := jm.createShell(createShellOpts{Command: "retry-bounded"})
	if err != nil {
		t.Fatalf("create retry job: %v", err)
	}
	firstAttempts := installFinishedFailures(retryFailures)
	code := p.exitCode
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- jm.shellFinalization(first.JobID, jobstore.StatusCompleted, "exit_zero", &code).WithRetry(jm.clock)
	}()
	advanceRetries(retryFailures)
	if err := <-firstDone; err != nil {
		t.Fatalf("bounded finalizer retry: %v", err)
	}
	if *firstAttempts != retryFailures {
		t.Fatalf("bounded finalizer failures = %d, want %d", *firstAttempts, retryFailures)
	}

	second, err := jm.createShell(createShellOpts{Command: "retry-until-durable"})
	if err != nil {
		t.Fatalf("create detached retry job: %v", err)
	}
	secondAttempts := installFinishedFailures(2)
	secondDone := make(chan struct{})
	go func() {
		jm.shellFinalization(second.JobID, jobstore.StatusCompleted, "exit_zero", &code).UntilDurable(jm.clock)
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
	jm.appendEvent = origAppend
	kept, err := jm.newDelayedShell(shelltool.Request{Command: "retry-kept"})
	if err != nil {
		t.Fatalf("new kept delayed shell: %v", err)
	}
	if err := jm.commitDelayedShell(kept); err != nil {
		t.Fatalf("commit kept delayed shell: %v", err)
	}
	beforeKeptNotifications := len(notifications)
	keptAttempts := installFinishedFailures(2)
	keptDone := make(chan struct{})
	go func() {
		jm.keptSyncFinalization(kept, jobstore.StatusCompleted, "exit_zero", &code).UntilDurable(jm.clock)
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
			if err := jm.close(); err != nil {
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
		if jobs := jm.listing().List(jobview.Filter{}); len(jobs) != 0 {
			t.Fatalf("start error left durable jobs: %+v", jobs)
		}
	})

	t.Run("foreground_cancel", func(t *testing.T) {
		jm := newTestJM(t)
		clk := agenttest.NewFakeClock()
		jm.clock = clk
		jm.now = clk.Now
		defer func() {
			if err := jm.close(); err != nil {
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
		if jobs := jm.listing().List(jobview.Filter{}); len(jobs) != 0 {
			t.Fatalf("foreground cancellation left durable jobs: %+v", jobs)
		}
	})

	t.Run("background_start_persist_error", func(t *testing.T) {
		jm := newTestJM(t)
		defer func() {
			if err := jm.close(); err != nil {
				t.Fatalf("close start-persist manager: %v", err)
			}
		}()
		origAppend := jm.appendEvent
		jm.appendEvent = func(e jobstore.Event) error {
			if e.Kind == jobstore.EventJobStarted {
				return errors.New("scripted job_started persistence error")
			}
			return origAppend(e)
		}
		exec := &jrrpRuntimeExecutor{output: []byte(p.runtimeOutput), done: make(chan struct{})}
		res := runShell(context.Background(), jm, exec, shelltool.Request{Command: "persist-error", Background: true})
		if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
			t.Fatalf("background start persistence result = %+v", res)
		}
		if got := exec.signals.Load(); got != 1 {
			t.Fatalf("background start persistence signal count = %d, want 1", got)
		}
		if jobs := jm.listing().List(jobview.Filter{}); len(jobs) != 0 {
			t.Fatalf("background start persistence left durable jobs: %+v", jobs)
		}
	})

	t.Run("runtime_finalizer_exhaustion", func(t *testing.T) {
		jm := newTestJM(t)
		clk := agenttest.NewFakeClock()
		jm.clock = clk
		jm.now = clk.Now
		defer func() {
			if err := jm.close(); err != nil {
				t.Fatalf("close runtime-finalizer manager: %v", err)
			}
		}()
		origAppend := jm.appendEvent
		finishFailures := 0
		jm.appendEvent = func(e jobstore.Event) error {
			if e.Kind == jobstore.EventJobFinished && finishFailures < job.FinalizeAttempts {
				finishFailures++
				return errors.New("scripted terminal persistence error")
			}
			return origAppend(e)
		}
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
		if done, ok := jm.jobDone(res.JobID); ok {
			<-done
		}
		_, rec, err := jm.recordForRead(res.JobID)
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
	jm.clock = clk
	jm.now = clk.Now

	rec, err := jm.createShell(createShellOpts{Command: "scripted-session", Description: "fuzz runtime output"})
	if err != nil {
		t.Fatalf("create session job: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	if run == nil || run.Output == nil {
		t.Fatalf("session job %q has no runtime output store", rec.JobID)
	}
	if n, err := jm.appendJobOutput(rec.JobID, run.Output, []byte(p.liveOutput)); err != nil || n != len(p.liveOutput) {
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
				terminalStatus, terminalReason, exitCode := jm.shellTerminal(run, p.exitCode, false, nil)
				if err := jm.finalize(rec.JobID, terminalStatus, terminalReason, exitCode); err != nil {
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

	output, total, truncated, err := jm.readOutput(rec.JobID, shellInlineOutputBytes)
	if err != nil || output != p.liveOutput || total != int64(len(p.liveOutput)) || truncated {
		t.Fatalf("terminal session output = %q, %d, %v, %v", output, total, truncated, err)
	}
	head, headTotal, headTruncated, err := jm.readOutputFromHead(rec.JobID, shellInlineOutputBytes)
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
		if err := jm.close(); err != nil {
			t.Fatalf("close pruned-output job manager: %v", err)
		}
	}()
	origCreateOutput := jm.createOutput
	jm.createOutput = func(path string, _ int64) (*jobstore.OutputStore, error) {
		return jobstore.CreateOutputNoSync(path, 64)
	}
	defer func() { jm.createOutput = origCreateOutput }()

	rec, err := jm.createShell(createShellOpts{Command: "retained-tail"})
	if err != nil {
		t.Fatalf("create pruned-output job: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	if run == nil {
		t.Fatalf("pruned-output job %q is not running", rec.JobID)
	}
	payload := strings.Repeat("discard-", 24) + "retained-" + p.marker + "\n"
	if len(payload) <= 64 {
		t.Fatalf("pruned-output payload is too small: %d", len(payload))
	}
	if n, err := jm.appendJobOutput(rec.JobID, run.Output, []byte(payload)); err != nil || n != len(payload) {
		t.Fatalf("append pruned-output payload = %d, %v", n, err)
	}
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize pruned-output job: %v", err)
	}

	output, total, truncated, err := jm.readOutput(rec.JobID, shellInlineOutputBytes)
	if err != nil || total != int64(len(payload)) || !truncated || !strings.Contains(output, p.marker) {
		t.Fatalf("pruned terminal tail = %q, %d, %v, %v", output, total, truncated, err)
	}
	head, headTotal, headTruncated, err := jm.readOutputFromHead(rec.JobID, shellInlineOutputBytes)
	if err != nil || headTotal != int64(len(payload)) || !headTruncated || !strings.Contains(head, p.marker) {
		t.Fatalf("pruned terminal head = %q, %d, %v, %v", head, headTotal, headTruncated, err)
	}
	parts, err := jm.readOutputHeadTail(rec.JobID, shellInlineOutputBytes, shellInlineOutputBytes, shellInlineOutputBytes)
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
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, nil)
	if err != nil {
		t.Fatalf("new original job manager: %v", err)
	}
	freezeClock(original)
	rec, err := original.createShell(createShellOpts{Command: "scripted-restart"})
	if err != nil {
		t.Fatalf("create restart job: %v", err)
	}
	run, _, _ := original.recordForRead(rec.JobID)
	if run == nil {
		t.Fatalf("restart job %q is not running", rec.JobID)
	}
	if _, err := original.appendJobOutput(rec.JobID, run.Output, []byte(p.liveOutput)); err != nil {
		t.Fatalf("append restart output: %v", err)
	}
	// Simulate a process restart: runtime state disappears without a terminal
	// event, while the durable started event and output remain on disk.
	original.abandonRunningJobs()
	if err := original.closeStoreOnly(); err != nil {
		t.Fatalf("close original job store: %v", err)
	}

	var notifications []delivery.JobNotification
	restarted, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		notifications = append(notifications, n)
	})
	if err != nil {
		t.Fatalf("new restarted job manager: %v", err)
	}
	freezeClock(restarted)
	defer func() {
		if err := restarted.close(); err != nil {
			t.Fatalf("close restarted job manager: %v", err)
		}
	}()
	if err := restarted.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost job: %v", err)
	}

	_, recovered, err := restarted.recordForRead(rec.JobID)
	if err != nil {
		t.Fatalf("load reconciled job: %v", err)
	}
	if recovered == nil || recovered.Status != jobstore.StatusStopped || recovered.Reason != "runtime_lost" || recovered.OutputBytes != int64(len(p.liveOutput)) {
		t.Fatalf("reconciled record = %+v", recovered)
	}
	if len(notifications) != 1 || notifications[0].JobID != rec.JobID || notifications[0].Status != string(jobstore.StatusStopped) || notifications[0].OutputBytes != int64(len(p.liveOutput)) {
		t.Fatalf("reconcile notifications = %+v", notifications)
	}
	output, total, truncated, err := restarted.readOutput(rec.JobID, shellInlineOutputBytes)
	if err != nil || output != p.liveOutput || total != int64(len(p.liveOutput)) || truncated {
		t.Fatalf("reconciled output = %q, %d, %v, %v", output, total, truncated, err)
	}
	if err := restarted.reconcileLostJobs(); err != nil {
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
	defer func() { _ = jm.close() }()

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
		defer func() { _ = jm.close() }()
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
func shfz_drainBackground(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	done, live := jm.jobDone(jobID)
	if !live || done == nil {
		return // already finalized and reaped
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("background job %s did not finish", jobID)
	}
}

// This file fuzzes the job-tool surface in session_tools_jobs.go — the read /
// list / stop / watch tools an agent calls to inspect and control its jobs, plus
// the pure formatters those tools render through. Two targets split the surface
// by what property is truthful to assert:
//
//   - FuzzJobtoolsExec drives the STATEFUL tool handlers (jobListTool,
//     jobStopTool, jobWatchTool) against a real Session whose
//     jobstore is populated from fuzzed job/watch events, with fuzzed tool-call
//     args and a fuzzer-derived FAULT PLAN wired onto the store's append seams so
//     the persist-error branches (which adversarial input alone cannot reach) run.
//     Oracles: never-panic; the clean-error contract (a rejected call returns the
//     empty string and a non-nil error, never a partial value or a panic); a
//     success result is a well-formed StateResult whose State marshals to JSON;
//     and read-only tools are deterministic across back-to-back calls on an
//     unchanged store.
//
//   - FuzzJobtoolsFormat drives the PURE formatters (formatJobList, formatJobWatch,
//     formatJobStop, formatJobReadOutput) on fuzzed result structs, asserting they
//     are deterministic and never panic on adversarial field content that the exec
//     path rarely reaches (deep watch/delegate/recent-watch rows, every optional
//     pointer field set).
//
// The jobstore's afero-fs fault path (open/read/write/sync failures at the file
// layer) is owned by internal/jobstore/store_fault_fuzz_test.go, which can reach
// the unexported openFs seam. From the agent package the reachable effect seam is
// the appendEvent/appendEvents closure the jobManager persists through, so this
// harness injects fault.ErrInjected there — the same clean-error contract a real
// disk-write failure surfaces.

// jobtools_reader is a stable cursor over the fuzzer's bytes: out of bytes -> 0,
// so a short input decodes deterministically and a longer one is a strict
// superset (append new draws, never reorder, to keep the corpus meaning stable).

type jobtools_reader struct {
	data []byte
	pos  int
}

func (r *jobtools_reader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

// intn returns next() reduced into [0,n). n<=0 yields 0.
func (r *jobtools_reader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

// booln draws a bool.
func (r *jobtools_reader) booln() bool { return r.next()%2 == 0 }

// str draws a short string from a fixed adversarial alphabet, so ids, reasons,
// commands, and grep patterns stay legible while still exercising escaping,
// unicode, and empty values.
func (r *jobtools_reader) str() string {
	n := r.intn(len(jobtools_strings))
	return jobtools_strings[n]
}

// bytesN draws up to n raw bytes for a job's output log.
func (r *jobtools_reader) bytesN(n int) []byte {
	if n <= 0 {
		return nil
	}
	out := make([]byte, r.intn(n))
	for i := range out {
		out[i] = r.next()
	}
	return out
}

// jobtools_strings is the adversarial value alphabet: empty, plain, whitespace,
// a path-traversal shape, unicode, a lone-surrogate-ish escape, a regex
// metacharacter run, and long-ish content, plus real job-id prefixes the tools
// special-case (dlg_/job_).
var jobtools_strings = []string{
	"",
	"job_a",
	"job_",
	"dlg_x",
	"self",
	"parent",
	"caller",
	"*",
	"  spaced  ",
	"../escape",
	"ünïçødé",
	"line1\nline2\nline3\n",
	"a(b|c)*d",
	"[",
	`"quoted"`,
	"stop_pending",
}

// jobtools_jobTypes / jobtools_statuses are the enum draws for seeded records.
var jobtools_jobTypes = []jobstore.JobType{jobstore.JobShell, "bogus"}
var jobtools_statuses = []jobstore.Status{
	jobstore.StatusRunning,
	jobstore.StatusCompleted,
	jobstore.StatusCommandExitedNonzero,
	jobstore.StatusCommandKilled,
	jobstore.StatusFailed,
	jobstore.StatusCancelled,
	jobstore.StatusStopped,
	"weird",
}

// jobtools_faultPlan trips sparse, deterministic persist faults from fuzzer
// bytes, mirroring fault.Schedule's ~1-in-4 cadence (whose trip() is unexported)
// so the success paths still run and the fuzzer explores interleavings of
// failure and progress. It returns fault.ErrInjected — the same generic disk
// fault the fs-level rig injects — honoring the append seam's contract (return an
// error OR delegate to the real store, never both).
type jobtools_faultPlan struct {
	plan []byte
	n    atomic.Uint64
}

func (p *jobtools_faultPlan) trip() error {
	if p == nil || len(p.plan) == 0 {
		return nil
	}
	i := p.n.Add(1) - 1
	if p.plan[int(i%uint64(len(p.plan)))]%4 != 0 {
		return nil
	}
	return fault.ErrInjected
}

// FuzzJobtoolsExec fuzzes the stateful job-tool handlers against a real Session
// seeded from fuzzed events, with fuzzed args and an injected persist-fault plan.
func FuzzJobtoolsExec(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 1, 0, 0, 0, 0, 2, 3, 5})
	f.Add([]byte{2, 0, 1, 3, 4, 1, 0, 0, 7, 9, 2, 5, 6, 8, 1, 1, 1})
	f.Add([]byte{3, 4, 2, 1, 0, 2, 5, 7, 9, 11, 13, 3, 3, 3, 3, 3, 0, 0, 0, 0, 200})
	f.Add([]byte{1, 3, 3, 0, 12, 5, 1, 1, 1, 1, 255, 255, 255, 255})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jobtools_reader{data: data}
		sess := newSession(t)
		jm := sess.jobManager

		// Deterministic clock so seeded timestamps and any now() reads are stable.
		freezeClock(jm)
		now := agenttest.ClockStart()

		// Seed 0..4 jobs from fuzzed events. Each is a started (+ maybe finished)
		// record owned by and visible to this session, with an optional on-disk
		// output log so the read/grep/line-slice windows have bytes to slice.
		nJobs := r.intn(5)
		seededIDs := make([]string, 0, nJobs)
		for i := 0; i < nJobs; i++ {
			jobID := "job_seed" + string(rune('a'+i))
			started := now
			startEv := jobstore.Event{
				Kind:             jobstore.EventJobStarted,
				TS:               now,
				JobID:            jobID,
				Type:             jobtools_jobTypes[r.intn(len(jobtools_jobTypes))],
				OwnerSessionID:   sess.ID(),
				VisibleToSession: sess.ID(),
				StartedAt:        &started,
				Command:          r.str(),
				Description:      r.str(),
			}
			if err := jm.appendEvent(startEv); err != nil {
				continue // a marshal/write hiccup on seeding is not the target
			}
			seededIDs = append(seededIDs, jobID)

			// Optional on-disk output within the temp-dir sandbox. The byte count
			// is recorded on the finished event below so the terminal
			// output-metadata check accepts it and the read/grep/line-slice
			// windows actually read content instead of short-circuiting on a
			// mismatch error.
			var outBytes int64
			if out := r.bytesN(96); len(out) > 0 {
				logPath := filepath.Join(jm.dir, "jobs", jobID+".log")
				if os.WriteFile(logPath, out, 0o644) == nil {
					outBytes = int64(len(out))
				}
			}

			if r.booln() {
				ended := now
				exit := r.intn(4) - 1
				finEv := jobstore.Event{
					Kind:        jobstore.EventJobFinished,
					TS:          now,
					JobID:       jobID,
					Status:      jobtools_statuses[r.intn(len(jobtools_statuses))],
					Reason:      r.str(),
					EndedAt:     &ended,
					ExitCode:    &exit,
					OutputBytes: outBytes,
					TerminalGen: jobstore.NewTerminalGeneration(),
				}
				_ = jm.appendEvent(finEv)
			}
		}

		ctx := context.Background()
		const maxChars = jobToolResultDefaultMaxChar

		// A job id the tools will operate on: a seeded one, or a fuzzed value that
		// drives the not-found / bad-prefix rejection branches.
		targetID := r.str()
		if len(seededIDs) > 0 && r.booln() {
			targetID = seededIDs[r.intn(len(seededIDs))]
		}

		// Determinism oracle (PRE-fault, read-only): job_list must render
		// byte-identically across back-to-back calls on an unchanged store. Faults
		// are armed only afterward, so this stays a pure read.
		listArgs := jobtools_listArgs(r)
		jobtools_assertReadDeterministic(t, func() (any, error) {
			return jobListTool(sess, jobtools_cloneArgs(listArgs), maxChars)
		})

		// Arm the persist-fault plan on the append seams.
		plan := &jobtools_faultPlan{plan: r.bytesN(16)}
		origAppend := jm.appendEvent
		jm.appendEvent = func(e jobstore.Event) error {
			if err := plan.trip(); err != nil {
				return err
			}
			return origAppend(e)
		}
		origAppends := jm.appendEvents
		jm.appendEvents = func(es []jobstore.Event) error {
			if err := plan.trip(); err != nil {
				return err
			}
			return origAppends(es)
		}

		// Never-panic + clean-error + well-formed across the whole family, now
		// with faults live. A rejected call must return ("", non-nil err).
		res, err := jobListTool(sess, jobtools_cloneArgs(listArgs), maxChars)
		jobtools_assertClean(t, "job_list", res, err)

		res, err = jobWatchTool(sess, jobtools_watchArgs(r, targetID), maxChars)
		jobtools_assertClean(t, "job_watch", res, err)

		res, err = jobStopTool(ctx, sess, jobtools_stopArgs(r, targetID), maxChars)
		jobtools_assertClean(t, "job_stop", res, err)
	})
}

// jobtools_listArgs builds a fuzzed job_list arg map. status/type arrays draw
// from valid + invalid values so both the accept and the reject branches run.
func jobtools_listArgs(r *jobtools_reader) map[string]any {
	args := map[string]any{}
	if r.booln() {
		args["limit"] = float64(r.intn(220) - 10) // spans <=0, valid, and over-cap
	}
	if r.booln() {
		args["include_nested"] = r.booln()
	}
	if r.booln() {
		args["include_descendants"] = r.booln()
	}
	if r.booln() {
		args["status"] = []any{jobtools_statusArg(r)}
	}
	if r.booln() {
		args["type"] = []any{string(jobtools_jobTypes[r.intn(len(jobtools_jobTypes))])}
	}
	return args
}

func jobtools_statusArg(r *jobtools_reader) any {
	return string(jobtools_statuses[r.intn(len(jobtools_statuses))])
}

// jobtools_watchArgs builds a fuzzed job_watch arg map across all operations.
func jobtools_watchArgs(r *jobtools_reader, jobID string) map[string]any {
	ops := []string{"create", "clear", "list", "inspect", "", "bogus"}
	args := map[string]any{"operation": ops[r.intn(len(ops))]}
	if r.booln() {
		args["source"] = r.str()
	}
	if r.booln() {
		args["watch_id"] = r.str()
	}
	if r.booln() {
		args["output_match"] = r.str()
	}
	if r.booln() {
		args["events"] = []any{r.str()}
	}
	if r.booln() {
		args["progress_interval_ms"] = float64(r.intn(120000) - 1000)
	}
	if r.booln() {
		args["event_filter"] = map[string]any{"tool_name": r.str(), "status": r.str()}
	}
	return args
}

// jobtools_stopArgs builds a fuzzed job_stop arg map.
func jobtools_stopArgs(r *jobtools_reader, jobID string) map[string]any {
	args := map[string]any{"job_id": jobID}
	if r.booln() {
		args["max_wait_ms"] = float64(r.intn(120000) - 1000)
	}
	if r.booln() {
		args["include_children"] = r.booln()
	}
	return args
}

func jobtools_cloneArgs(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// jobtools_assertClean enforces the tool contract: never panic (a panic aborts
// the test), and either a non-nil error with the empty-string sentinel result,
// or a nil error with a well-formed StateResult / string whose State marshals to
// JSON and whose text output is valid UTF-8.
func jobtools_assertClean(t *testing.T, name string, res any, err error) {
	t.Helper()
	if err != nil {
		if s, ok := res.(string); !ok || s != "" {
			t.Fatalf("%s: error result must be the empty string, got %T %#v (err=%v)", name, res, res, err)
		}
		return
	}
	switch v := res.(type) {
	case string:
		if !utf8.ValidString(v) {
			t.Fatalf("%s: success string is not valid UTF-8", name)
		}
	case tooldefs.StateResult:
		if !utf8.ValidString(v.Output) {
			t.Fatalf("%s: StateResult.Output is not valid UTF-8", name)
		}
		if _, mErr := json.Marshal(v.State); mErr != nil {
			t.Fatalf("%s: StateResult.State is not JSON-marshalable: %v", name, mErr)
		}
	default:
		t.Fatalf("%s: unexpected success result type %T", name, res)
	}
}

// jobtools_assertReadDeterministic calls a read-only tool twice and requires the
// rendered (error, output) to agree — a hidden clock read, map-iteration order,
// or global-state dependency reddens the target.
func jobtools_assertReadDeterministic(t *testing.T, call func() (any, error)) {
	t.Helper()
	oracle.Deterministic(t, func(_ struct{}) string {
		res, err := call()
		return jobtools_render(res, err)
	}, struct{}{}, func(a, b string) bool { return a == b })
}

// jobtools_render canonicalizes a tool result for comparison.
func jobtools_render(res any, err error) string {
	if err != nil {
		return "ERR:" + err.Error()
	}
	switch v := res.(type) {
	case string:
		return "S:" + v
	case tooldefs.StateResult:
		state, _ := json.Marshal(v.State)
		return "OUT:" + v.Output + "|STATE:" + string(state)
	default:
		return "?"
	}
}

// FuzzJobtoolsFormat fuzzes the pure job-tool formatters on adversarial result
// structs: deterministic output, never-panic, valid UTF-8.
func FuzzJobtoolsFormat(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 1, 1, 1, 1, 1, 1, 1})
	f.Add([]byte{2, 3, 0, 5, 7, 9, 11, 1, 1, 0, 0, 4, 6})
	f.Add([]byte{3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3})
	// Zero jobs/events keep the prefix short; the tail selects a delegate stop
	// with a non-empty previous status, pinning the delegate-only footer oracle.
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 0, 1, 1, 1})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jobtools_reader{data: data}

		list := jobtools_buildListResult(r)
		oracle.Deterministic(t, func(out delegatetree.JobListResult) string {
			return delegatetree.FormatJobList(out, jobToolResultDefaultMaxChar)
		}, list, func(a, b string) bool { return a == b })
		if s := delegatetree.FormatJobList(list, jobToolResultDefaultMaxChar); !utf8.ValidString(s) {
			t.Fatalf("formatJobList produced invalid UTF-8")
		}

		result := jobtools_buildWatchResult(r)
		oracle.Deterministic(t, watch.FormatResult, result, func(a, b string) bool { return a == b })
		if s := watch.FormatResult(result); !utf8.ValidString(s) {
			t.Fatalf("watch.FormatResult produced invalid UTF-8")
		}

		stop := jobStopResult{
			JobID:          r.str(),
			Status:         r.str(),
			Reason:         jobtools_optStr(r),
			PreviousStatus: r.str(),
			Outcome:        r.str(),
		}
		// Append new draws after the established fields so existing corpus inputs
		// retain their stable cursor meaning.
		stop.Type = []string{"shell", "delegate"}[r.intn(2)]
		oracle.Deterministic(t, delegatetree.FormatJobStop, stop, func(a, b string) bool { return a == b })
	})
}

func jobtools_optStr(r *jobtools_reader) *string {
	if r.booln() {
		return nil
	}
	s := r.str()
	return &s
}

func jobtools_optInt(r *jobtools_reader) *int {
	if r.booln() {
		return nil
	}
	n := r.intn(512) - 128
	return &n
}

func jobtools_buildListResult(r *jobtools_reader) delegatetree.JobListResult {
	nJobs := r.intn(4)
	jobs := make([]jobListEntry, 0, nJobs)
	for i := 0; i < nJobs; i++ {
		e := jobListEntry{
			JobID:          r.str(),
			Kind:           r.str(),
			Type:           r.str(),
			Status:         r.str(),
			Reason:         jobtools_optStr(r),
			Description:    r.str(),
			OwnerSessionID: r.str(),
			StartedAt:      r.str(),
			ExitCode:       jobtools_optInt(r),
			TotalBytes:     int64(r.intn(1 << 20)),
			Depth:          r.intn(4),
		}
		if r.booln() {
			cmd := r.str()
			e.Command = &cmd
		}
		if r.booln() {
			b := r.booln()
			e.Resumable = &b
		}
		jobs = append(jobs, e)
	}
	res := delegatetree.JobListResult{Jobs: jobs, Count: len(jobs), DelegationAllowance: r.intn(6)}
	nW := r.intn(3)
	for i := 0; i < nW; i++ {
		res.Watches = append(res.Watches, watch.Summary{
			ID:         r.str(),
			Source:     r.str(),
			Condition:  r.str(),
			Deliveries: r.intn(10),
			CreatedAt:  r.str(),
		})
	}
	nR := r.intn(3)
	for i := 0; i < nR; i++ {
		res.RecentWatches = append(res.RecentWatches, watch.RecentSummary{
			ID:         r.str(),
			Source:     r.str(),
			Condition:  r.str(),
			Deliveries: r.intn(10),
			EndReason:  r.str(),
			EndedAt:    r.str(),
		})
	}
	return res
}

func jobtools_buildWatchResult(r *jobtools_reader) watch.ToolResult {
	out := watch.ToolResult{
		WatchID:            r.str(),
		Source:             r.str(),
		Watching:           r.booln(),
		OutputMatch:        r.str(),
		ProgressIntervalMS: r.intn(120000),
		ReplacedExisting:   r.booln(),
		Fired:              r.booln(),
		TerminalCatchup:    r.booln(),
		Status:             r.str(),
	}
	nE := r.intn(3)
	for i := 0; i < nE; i++ {
		out.Events = append(out.Events, r.str())
	}
	if r.booln() {
		out.EventFilter = &watch.ToolEventFilter{ToolName: r.str(), Status: r.str()}
	}
	if r.booln() {
		out.Send = &watch.ToolSend{To: r.str()}
	}
	out.Every = r.intn(5)
	return out
}

// FuzzJobtoolsContractProgram covers the job-tool result and validation branches
// that do not require a live provider. It uses a real durable job manager for
// status, list, and idempotent terminal-stop behavior, then exercises the same
// bounded result encoders used by stable delegate create/send tools.
func FuzzJobtoolsContractProgram(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 0, 1, 0, 1, 0, 1, 0})
	f.Add([]byte{2, 1, 2, 1, 2, 1, 2, 1, 32})
	f.Add([]byte{255, 254, 253, 252, 251, 250, 249, 248, 247})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jobtools_reader{data: data}
		s := newSession(t)
		freezeClock(s.jobManager)

		jobID := "job_contract"
		started := agenttest.ClockStart().Add(-2 * time.Second)
		ended := agenttest.ClockStart().Add(-time.Second)
		exitCode := r.intn(4)
		if err := s.jobManager.appendEvents([]jobstore.Event{
			{
				Kind:             jobstore.EventJobStarted,
				TS:               started,
				JobID:            jobID,
				Type:             jobstore.JobShell,
				OwnerSessionID:   s.ID(),
				VisibleToSession: s.ID(),
				StartedAt:        &started,
				Command:          "contract shell",
				Description:      "contract job",
			},
			{
				Kind:        jobstore.EventJobFinished,
				TS:          ended,
				JobID:       jobID,
				Status:      jobstore.StatusCompleted,
				Reason:      "done",
				EndedAt:     &ended,
				ExitCode:    &exitCode,
				TerminalGen: jobstore.NewTerminalGeneration(),
			},
		}); err != nil {
			t.Fatalf("seed terminal job: %v", err)
		}

		for name, call := range map[string]func() (any, error){
			"status": func() (any, error) {
				return jobStatusTool(s, map[string]any{"job_id": jobID}, jobToolResultDefaultMaxChar)
			},
			"list": func() (any, error) {
				return jobListTool(s, map[string]any{
					"status": []any{string(jobstore.StatusCompleted)},
					"type":   []any{string(jobstore.JobShell)},
				}, jobToolResultDefaultMaxChar)
			},
			"stop": func() (any, error) {
				return jobStopTool(context.Background(), s, map[string]any{
					"job_id": jobID, "include_children": r.booln(),
				}, jobToolResultDefaultMaxChar)
			},
		} {
			result, err := call()
			if err != nil {
				t.Fatalf("%s terminal job: %v", name, err)
			}
			state, ok := result.(tooldefs.StateResult)
			if !ok || state.Output == "" {
				t.Fatalf("%s result = %#v, want non-empty StateResult", name, result)
			}
			if _, err := json.Marshal(state.State); err != nil {
				t.Fatalf("%s state: %v", name, err)
			}
		}

		output := strings.Repeat(r.str()+"\n", 1+r.intn(16))
		ordinarySend := sendMessageResult{
			DelegateID:               "dlg_contract",
			Type:                     jobstore.DelegateResourceType,
			Status:                   jobstore.StatusCompleted,
			Reason:                   "complete",
			Action:                   "started",
			Output:                   output,
			Truncated:                r.booln(),
			StructuredResult:         map[string]any{"value": r.str()},
			StructuredResultValidSet: true,
			StructuredResultValid:    r.booln(),
		}
		jobtoolsAssertStableStateResult(t, func() (any, error) {
			return marshalDelegateSendResult(ordinarySend, 1+r.intn(2048))
		})

		delegate := delegateCreateResult{
			DelegateID:     "dlg_contract",
			ChildSessionID: "child-dlg_contract",
			Type:           jobstore.DelegateResourceType,
			Status:         string(jobstore.StatusRunning),
			TranscriptRef:  "local:child-dlg_contract",
			Model:          r.str(),
			Sandbox:        &delegateSandboxReport{Mode: "workspace-write", Network: r.booln()},
		}
		maxChars := 800 + r.intn(1200)
		first, firstErr := marshalDelegateCreateResult(delegate, maxChars)
		second, secondErr := marshalDelegateCreateResult(delegate, maxChars)
		if (firstErr == nil) != (secondErr == nil) || first != second {
			t.Fatalf("delegate result is non-deterministic: (%q, %v) != (%q, %v)", first, firstErr, second, secondErr)
		}
		if firstErr == nil {
			if !json.Valid([]byte(first)) || utf8.RuneCount([]byte(first)) > maxChars {
				t.Fatalf("delegate result violates JSON budget %d: %q", maxChars, first)
			}
		}
	})
}

func jobtoolsAssertStableStateResult(t *testing.T, call func() (any, error)) {
	t.Helper()
	first, firstErr := call()
	second, secondErr := call()
	if firstErr != nil || secondErr != nil {
		t.Fatalf("state result errors: (%v, %v)", firstErr, secondErr)
	}
	firstState, firstOK := first.(tooldefs.StateResult)
	secondState, secondOK := second.(tooldefs.StateResult)
	if !firstOK || !secondOK {
		t.Fatalf("state result types = (%T, %T)", first, second)
	}
	firstJSON, err := json.Marshal(firstState.State)
	if err != nil {
		t.Fatalf("marshal first state: %v", err)
	}
	secondJSON, err := json.Marshal(secondState.State)
	if err != nil {
		t.Fatalf("marshal second state: %v", err)
	}
	if firstState.Output != secondState.Output || string(firstJSON) != string(secondJSON) {
		t.Fatalf("state result is non-deterministic")
	}
}

// FuzzJobtoolsLifecycleProgram drives the job-tool lifecycle through a real
// parent Session and a real durable shell job.
//
// The program verifies durable job identity across the tool results, stable
// list rendering on unchanged state, and the watch create/list/inspect/clear
// lifecycle. The existing FuzzJobtoolsExec owns adversarial handler maps; this
// target specifically covers the public wrapper and shell lifecycle.
func FuzzJobtoolsLifecycleProgram(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0, 0, 0})
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	f.Add([]byte{255, 254, 253, 252, 251, 250, 249, 248})
	// The fixed replay drives every shell, list, and watch-message control below.
	// Short corpus inputs still exercise defaulting.
	for readMode := byte(0); readMode < 6; readMode++ {
		f.Add([]byte{
			1, 2, 3, 4, 0, 1, 2, // message and shell controls
			readMode & 1, // include_nested
			readMode,     // read-window mode
			5 - readMode, // watch message
		})
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jtlpReader{data: data}
		root := jtlpNewRootSession(t)
		freezeClock(root.jobManager)

		for _, name := range []string{"job_status", "job_list", "job_watch"} {
			if registered := root.reg.Get(name); registered == nil || registered.Exec == nil {
				t.Fatalf("jobtools lifecycle: %q is not executable", name)
			}
		}

		shell := jtlpSeedTerminalShell(t, root, r)

		statusCall := jtlpExecute(t, root, "job_status", map[string]any{"job_id": shell.JobID})
		if statusCall.IsError {
			t.Fatalf("job_status(%q) failed: %s", shell.JobID, statusCall.Output)
		}
		var status jobview.JobStatus
		jtlpDecode(t, statusCall, &status)
		if status.JobID != shell.JobID || status.Status == "" || !utf8.ValidString(status.TranscriptRef) {
			t.Fatalf("job_status(%q) = %+v", shell.JobID, status)
		}

		listArgs := map[string]any{"limit": float64(defaultJobListLimit), "include_nested": r.bool()}
		first := jtlpExecute(t, root, "job_list", listArgs)
		second := jtlpExecute(t, root, "job_list", listArgs)
		if first.IsError || second.IsError {
			t.Fatalf("job_list errors = (%q, %q)", first.Output, second.Output)
		}
		if len(first.ToolState) == 0 || len(second.ToolState) == 0 {
			t.Fatalf("job_list public wrapper omitted structured state: (%q, %q)", first.ToolState, second.ToolState)
		}
		var list, secondList delegatetree.JobListResult
		jtlpDecode(t, first, &list)
		jtlpDecode(t, second, &secondList)
		if list.Count != len(list.Items) || !jtlpContainsJob(list.Items, shell.JobID) {
			t.Fatalf("job_list state = %#v, want shell row", list)
		}
		if secondList.Count != list.Count || !jtlpContainsJob(secondList.Items, shell.JobID) {
			t.Fatalf("second job_list state = %#v, want same stable shell identity as %#v", secondList, list)
		}

		watchCall := jtlpExecute(t, root, "job_watch", map[string]any{
			"operation": "create",
			"source":    "self",
			"events":    []string{"communicate"},
		})
		if watchCall.IsError {
			t.Fatalf("job_watch create failed: %s", watchCall.Output)
		}
		var result watch.ToolResult
		jtlpDecode(t, watchCall, &result)
		if result.WatchID == "" || !result.Watching {
			t.Fatalf("job_watch create = %+v", result)
		}

		listWatch := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "list"})
		if listWatch.IsError {
			t.Fatalf("job_watch list failed: %s", listWatch.Output)
		}
		var watches watch.ListResult
		jtlpDecode(t, listWatch, &watches)
		if !jtlpContainsWatch(watches.Watches, result.WatchID) {
			t.Fatalf("job_watch list = %+v, want %q", watches, result.WatchID)
		}

		inspect := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "inspect", "watch_id": result.WatchID})
		if inspect.IsError {
			t.Fatalf("job_watch inspect failed: %s", inspect.Output)
		}
		var inspected watch.InspectResult
		jtlpDecode(t, inspect, &inspected)
		if !inspected.Watching || inspected.WatchID != result.WatchID {
			t.Fatalf("job_watch inspect = %+v", inspected)
		}

		cleared := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "clear", "watch_id": result.WatchID})
		if cleared.IsError {
			t.Fatalf("job_watch clear failed: %s", cleared.Output)
		}
		jtlpDecode(t, cleared, &result)
		if result.Watching {
			t.Fatalf("job_watch clear left watch active: %+v", result)
		}
		if got := root.jobManager.watchCount(); got != 0 {
			t.Fatalf("job_watch clear left %d live watches", got)
		}
		listedAfterClear := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "list"})
		if listedAfterClear.IsError {
			t.Fatalf("job_watch list after clear failed: %s", listedAfterClear.Output)
		}
		var watchesAfterClear watch.ListResult
		jtlpDecode(t, listedAfterClear, &watchesAfterClear)
		if jtlpContainsWatch(watchesAfterClear.Watches, result.WatchID) {
			t.Fatalf("job_watch list retained cleared watch %q: %+v", result.WatchID, watchesAfterClear)
		}
		inspectAfterClear := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "inspect", "watch_id": result.WatchID})
		if inspectAfterClear.IsError {
			t.Fatalf("job_watch inspect after clear failed: %s", inspectAfterClear.Output)
		}
		var clearedInspect watch.InspectResult
		jtlpDecode(t, inspectAfterClear, &clearedInspect)
		if clearedInspect.Watching || clearedInspect.WatchID != result.WatchID {
			t.Fatalf("job_watch inspect retained cleared watch: %+v", clearedInspect)
		}
	})
}

type jtlpReader struct {
	data []byte
	pos  int
}

func (r *jtlpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *jtlpReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *jtlpReader) bool() bool { return r.next()&1 == 1 }

func jtlpMessage(r *jtlpReader) string {
	return []string{"alpha", "needle", "multi line", "unicode", "quoted value"}[r.intn(5)]
}

func jtlpNewRootSession(t *testing.T) *Session {
	t.Helper()
	cfg := SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		clock:            agenttest.NewFakeClock(),
	}
	cfg.testOnly = testConfig{
		skipGitSnapshot:     true,
		environmentInfo:     jtlpEnvironmentInfo,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
	}
	root := newSession(t, withConfig(cfg))
	return root
}

func jtlpEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "jtlp",
		OSVersion:  "jtlp",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func jtlpExecute(t *testing.T, s *Session, name string, args map[string]any) tooldefs.ExecResult {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "jtlp-" + name,
		Name:      name,
		Arguments: b,
		Type:      "function",
	})
}

func jtlpDecode(t *testing.T, res tooldefs.ExecResult, out any) {
	t.Helper()
	if err := json.Unmarshal(toolResultJSON(res), out); err != nil {
		t.Fatalf("decode %s result %q: %v", res.ToolName, res.Output, err)
	}
}

func jtlpDecodeValue(t *testing.T, value any, out any) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal tool state: %v", err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("decode tool state %q: %v", b, err)
	}
}

func jtlpSeedTerminalShell(t *testing.T, s *Session, r *jtlpReader) *jobstore.JobRecord {
	t.Helper()
	rec, err := s.jobManager.createShell(createShellOpts{Command: "jtlp shell " + jtlpMessage(r)})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	run, _, _ := s.jobManager.recordForRead(rec.JobID)
	if run == nil || run.Output == nil {
		t.Fatalf("missing shell runtime for %q", rec.JobID)
	}
	output := []byte("first line\nneedle " + jtlpMessage(r) + "\nlast line\n")
	if _, err := s.jobManager.appendJobOutput(rec.JobID, run.Output, output); err != nil {
		t.Fatalf("append shell output: %v", err)
	}
	if err := s.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "jtlp_done", nil); err != nil {
		t.Fatalf("finalize shell: %v", err)
	}
	return rec
}

func jtlpContainsJob(jobs []jobListEntry, id string) bool {
	for _, job := range jobs {
		if job.JobID == id {
			return true
		}
	}
	return false
}

func jtlpContainsWatch(watches []watch.InspectResult, id string) bool {
	for _, watch := range watches {
		if watch.WatchID == id {
			return true
		}
	}
	return false
}

// FuzzCtClampJobBlockTimeout drives clampJobBlockTimeout — the max_wait_ms
// clamp shared by the read-window and job-stop wait paths — over arbitrary ms.
// Oracles: determinism; the result always lands in the supported window
// [minJobBlockTimeoutMS, maxJobBlockTimeoutMS]; monotone non-decreasing in ms;
// and idempotence under re-clamp of the clamped value.
func FuzzCtClampJobBlockTimeout(f *testing.F) {
	f.Add(500)
	f.Add(1500)
	f.Add(999999)
	f.Add(-42)

	f.Fuzz(func(t *testing.T, ms int) {
		// Bound magnitude so the +1 monotonicity probe cannot overflow int.
		ms %= 1 << 30

		d := clampJobBlockTimeout(ms)
		if d2 := clampJobBlockTimeout(ms); d != d2 {
			t.Fatalf("non-deterministic: %v vs %v", d, d2)
		}

		minD := time.Duration(minJobBlockTimeoutMS) * time.Millisecond
		maxD := time.Duration(maxJobBlockTimeoutMS) * time.Millisecond
		if d < minD || d > maxD {
			t.Fatalf("out of window: %v not in [%v,%v] (ms=%d)", d, minD, maxD, ms)
		}

		// Monotone non-decreasing in ms.
		if more := clampJobBlockTimeout(ms + 1); more < d {
			t.Fatalf("not monotone: f(%d)=%v > f(%d)=%v", ms, d, ms+1, more)
		}

		// Idempotent: re-clamping the clamped ms-equivalent is stable.
		if reclamped := clampJobBlockTimeout(int(d / time.Millisecond)); reclamped != d {
			t.Fatalf("not idempotent: reclamp of %v -> %v", d, reclamped)
		}
	})
}
