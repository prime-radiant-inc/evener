package hubcore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

type probeDaemonConfig struct {
	sessionID   string
	state       string
	hubToken    string
	source      wireProbeEnvelopeSource
	descendants map[string]string
	// setup, when set, wires extra seams on the fixture server before the
	// envelope refresh, so a test can shape the daemon's own answers (its
	// capability set, for instance).
	setup func(*server.Server)
	// childWatches is installed as the daemon's descendant watch accessor, so
	// each listed child thread carries its own watches on read.
	childWatches map[string][]agent.WatchStatusInfo
}

// drainProberPoolAtCleanup closes the prober's pooled connections when the
// test finishes: a pooled prober holds live sockets that closing the
// fixture's listener never touches, and a fuzz worker iterating probe
// scenarios would otherwise accumulate them. Each close runs on its own so
// a stalled peer's close handshake cannot hang cleanup.
func drainProberPoolAtCleanup(t testing.TB, prober *StatusProber) {
	t.Cleanup(func() {
		for _, conn := range prober.pooled {
			retireProbeConn(conn)
		}
	})
}

const probeDaemonTestToken = "probe-daemon-test-token"

func startProbeDaemon(t testing.TB, cfg probeDaemonConfig) (*StatusProber, rendezvous.Entry) {
	t.Helper()
	token := cfg.hubToken
	if token == "" {
		token = probeDaemonTestToken
	}
	srv := server.NewServer(server.ServerConfig{HubToken: token})
	setAppIdentity(t, srv, "local", cfg.sessionID)
	srv.SetState(cfg.state)
	srv.SetThreadEnvelopeSource(cfg.source)
	if cfg.setup != nil {
		cfg.setup(srv)
	}
	if cfg.childWatches != nil {
		srv.SetDescendantLiveWatchesFunc(func(threadIDs []string) map[string][]agent.WatchStatusInfo {
			rows := make(map[string][]agent.WatchStatusInfo, len(threadIDs))
			for _, threadID := range threadIDs {
				if watches, ok := cfg.childWatches[threadID]; ok {
					rows[threadID] = watches
				}
			}
			return rows
		})
	}
	for id, state := range cfg.descendants {
		srv.RecordDescendantAppEvent(cfg.sessionID, events.SessionEvent{
			Kind:      events.EventExecutionStarted,
			SessionID: id,
			Data:      events.ExecutionStartedData{TurnID: "t_probe"},
		})
		if state != appwire.ThreadStatusActive {
			srv.RecordDescendantAppEvent(cfg.sessionID, events.SessionEvent{
				Kind:      events.EventSessionEnd,
				SessionID: id,
				Data:      events.SessionEndData{Reason: "input_complete", State: state},
			})
		}
	}
	srv.RefreshThreadEnvelope()
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(httpSrv.Close)
	prober := &StatusProber{client: httpSrv.Client()}
	drainProberPoolAtCleanup(t, prober)
	return prober, rendezvous.Entry{
		Endpoint: "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/rpc",
		HubToken: token,
	}
}

func TestHubProberDelegateUsesDescendantSessionsNotDetailedJobs(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "root",
		state:     appwire.ThreadStatusIdle,
		descendants: map[string]string{
			"child_stable": appwire.ThreadStatusActive,
		},
		source: wireProbeEnvelopeSource{detailed: server.DetailedStatus{Jobs: []server.JobStatusInfo{{
			JobID: "job_delegate", JobType: "delegate", Status: "running", TranscriptRef: "local:child_legacy",
		}}}},
	})
	got := prober.Probe(entry)
	if !got.OK {
		t.Fatal("probe failed")
	}
	if !reflect.DeepEqual(got.RunningSubagentIDs, []string{"child_stable"}) {
		t.Fatalf("descendants = %v, want typed thread/list descendants only", got.RunningSubagentIDs)
	}
	if !reflect.DeepEqual(got.RunningSubagentStates, map[string]string{"child_stable": "active"}) {
		t.Fatalf("descendant states = %#v", got.RunningSubagentStates)
	}
	if len(got.RunningJobs) != 0 {
		t.Fatalf("delegate job was duplicated as a running non-agent job: %+v", got.RunningJobs)
	}
}

func fuzzScenarioStatusProber_Success(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{sessionID: "01SESS001", state: appwire.ThreadStatusIdle})
	got := prober.Probe(entry)
	if !got.OK {
		t.Fatal("expected ok=true")
	}
	if got.SessionID != "01SESS001" {
		t.Errorf("session_id: got %q", got.SessionID)
	}
	if got.Status != "idle" {
		t.Errorf("state: got %q", got.Status)
	}
}

func fuzzScenarioStatusProber_NetworkFailure(t *testing.T) {
	p := &StatusProber{Timeout: 100 * time.Millisecond}
	if p.Probe(rendezvous.Entry{Endpoint: "ws://127.0.0.1:1/rpc"}).OK { // port 1 not listening
		t.Fatal("expected ok=false on closed port")
	}
}

func fuzzScenarioStatusProber_BadJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_ = conn.Write(context.Background(), websocket.MessageText, []byte("{not json"))
	}))
	defer srv.Close()
	p := &StatusProber{Timeout: 100 * time.Millisecond, client: srv.Client()}
	if p.Probe(rendezvous.Entry{Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http")}).OK {
		t.Fatal("expected ok=false on malformed AppWire frame")
	}
}

func TestProbeDoesNotDialUnverifiedEndpointWithToken(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	prober := &StatusProber{Timeout: 100 * time.Millisecond, client: srv.Client()}
	drainProberPoolAtCleanup(t, prober)
	entry := rendezvous.Entry{Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http") + "/rpc", HubToken: "fixture-token", PID: 1}
	if prober.Probe(entry).OK {
		t.Fatal("probe succeeded against unverified endpoint")
	}
	if requests.Load() != 0 {
		t.Fatalf("unverified endpoint received %d requests", requests.Load())
	}
}

func TestProbeDoesNotDialForUnverifiedProcessIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity ProcessIdentity
	}{
		{"not-owner", ProcessNotOwner},
		{"unknown", ProcessIdentityUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer srv.Close()
			prober := &StatusProber{Timeout: 100 * time.Millisecond, client: srv.Client(), identity: func(rendezvous.Entry) ProcessIdentity { return tc.identity }}
			drainProberPoolAtCleanup(t, prober)
			entry := rendezvous.Entry{Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http") + "/rpc", HubToken: "fixture-token"}
			if prober.Probe(entry).OK {
				t.Fatal("probe succeeded without verified process identity")
			}
			if requests.Load() != 0 {
				t.Fatalf("unverified endpoint received %d requests", requests.Load())
			}
		})
	}
}

func fuzzScenarioStatusProberSendsHubTokenBearer(t *testing.T) {
	const token = "secret-token"
	srv := server.NewServer(server.ServerConfig{HubToken: token})
	setAppIdentity(t, srv, "local", "01SESS001")
	srv.SetState(appwire.ThreadStatusIdle)
	gotAuth := make(chan string, 1)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth <- r.Header.Get("Authorization")
		srv.ServeHTTP(w, r)
	}))
	defer httpSrv.Close()
	p := &StatusProber{Timeout: 500 * time.Millisecond, client: httpSrv.Client(), identity: func(rendezvous.Entry) ProcessIdentity { return ProcessOwnsEntry }}
	drainProberPoolAtCleanup(t, p)
	entry := rendezvous.Entry{Endpoint: "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/rpc", HubToken: token}
	if !p.Probe(entry).OK {
		t.Fatal("expected ok=true")
	}
	select {
	case auth := <-gotAuth:
		if auth != "Bearer "+token {
			t.Fatalf("Authorization=%q, want bearer token", auth)
		}
	default:
		t.Fatal("server did not receive probe")
	}
}

func fuzzScenarioStatusProber_NonOKStatus(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	p := &StatusProber{Timeout: 100 * time.Millisecond, client: srv.Client()}
	got := p.Probe(rendezvous.Entry{Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http") + "/rpc"})
	if got.OK || got.SessionID != "" || got.Status != "" {
		t.Fatalf("non-101 AppWire handshake produced status: %+v", got)
	}
}

func fuzzScenarioStatusProber_DecodesPendingAsk(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "01A", state: appwire.ThreadStatusAwaiting,
		source: wireProbeEnvelopeSource{askPending: true},
	})
	got := prober.Probe(entry)
	if !got.OK || got.SessionID != "01A" || got.Status != "awaiting" || !got.PendingAsk {
		t.Fatalf("Probe() = %+v; want 01A, awaiting, pending ask, ok", got)
	}
}

// The probe keeps the blocked cards themselves, in the order the daemon raised
// them, beside the flag: a row names the oldest card's action and target, and
// the hub's own list rows hand the cards on to a controller hub.
func fuzzScenarioStatusProber_DecodesPendingEscalation(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "01A", state: appwire.ThreadStatusActive,
		source: wireProbeEnvelopeSource{escalations: []appwire.SandboxEscalationRequested{
			{EscalationID: "esc_1", Tool: "write_file", Kind: "file_tool", DeniedPath: "/home/me/sites/docs/index.md"},
			{EscalationID: "esc_2", Tool: "edit_file", Kind: "file_tool", DeniedPath: "/etc/hosts"},
		}},
	})
	got := prober.Probe(entry)
	if !got.OK || got.SessionID != "01A" || got.Status != "active" || !got.PendingEscalation {
		t.Fatalf("Probe() pendingEscalation path = %+v; want 01A, active, pending escalation, ok", got)
	}
	if len(got.PendingEscalations) != 2 {
		t.Fatalf("Probe() cards = %+v; want both blocked cards", got.PendingEscalations)
	}
	first, second := got.PendingEscalations[0], got.PendingEscalations[1]
	if first.EscalationID != "esc_1" || first.Tool != "write_file" || first.DeniedPath != "/home/me/sites/docs/index.md" || second.EscalationID != "esc_2" {
		t.Fatalf("Probe() cards = %+v; want esc_1 (write_file, its full path) then esc_2, in raise order", got.PendingEscalations)
	}
}

func fuzzScenarioStatusProber_AbsentPendingAskDecodesFalse(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{sessionID: "01A", state: appwire.ThreadStatusActive})
	if prober.Probe(entry).PendingAsk {
		t.Fatal("absent AppWire ask state must project false")
	}
}

func fuzzScenarioStatusProber_DecodesRunningSubagentIDs(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "parent", state: appwire.ThreadStatusIdle,
		descendants: map[string]string{"child-b": appwire.ThreadStatusActive, "child-a": appwire.ThreadStatusActive},
	})
	result := prober.Probe(entry)
	if !result.OK {
		t.Fatal("expected successful status probe")
	}
	want := []string{"child-a", "child-b"}
	if !reflect.DeepEqual(result.RunningSubagentIDs, want) {
		t.Fatalf("running subagent IDs = %v, want %v", result.RunningSubagentIDs, want)
	}
}

func TestProbeRunningSubagent(t *testing.T) { fuzzScenarioStatusProber_DecodesRunningSubagentIDs(t) }

func fuzzScenarioStatusProber_DecodesRunningSubagentStates(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "parent", state: appwire.ThreadStatusIdle,
		descendants: map[string]string{"child-a": appwire.ThreadStatusIdle, "child-b": appwire.ThreadStatusAwaiting},
	})
	result := prober.Probe(entry)
	if !result.OK {
		t.Fatal("expected successful status probe")
	}
	if want := []string{"child-a", "child-b"}; !reflect.DeepEqual(result.RunningSubagentIDs, want) {
		t.Fatalf("running subagent IDs = %v, want %v", result.RunningSubagentIDs, want)
	}
	wantStates := map[string]string{"child-a": "idle", "child-b": "awaiting"}
	if !reflect.DeepEqual(result.RunningSubagentStates, wantStates) {
		t.Fatalf("running subagent states = %v, want %v", result.RunningSubagentStates, wantStates)
	}
}

func TestProbeRunningSubagentStates(t *testing.T) {
	fuzzScenarioStatusProber_DecodesRunningSubagentStates(t)
}

// A listed child thread now carries its own watches; the prober must record them
// per child so the tree can attach them to that child's row. The root's own
// watches stay on the root, and the child's never leak onto the root's list.
func TestProbeCarriesChildWatches(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "parent", state: appwire.ThreadStatusIdle,
		descendants: map[string]string{"child-a": appwire.ThreadStatusIdle},
		childWatches: map[string][]agent.WatchStatusInfo{
			"child-a": {{ID: "watch-child", Source: "self", CreatedAt: "2026-09-12T10:00:00Z", Active: true}},
		},
	})
	result := prober.Probe(entry)
	if !result.OK {
		t.Fatal("expected successful status probe")
	}
	rows := result.ChildWatches["child-a"]
	if len(rows) != 1 || rows[0].ID != "watch-child" || !rows[0].Active {
		t.Fatalf("child watches = %+v, want the child's own watch", result.ChildWatches)
	}
	if len(result.Watches) != 0 {
		t.Fatalf("root watches = %+v, want none (the child's watch stays on the child)", result.Watches)
	}
}

func TestProbeIgnoresRetiredDetailedJobType(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "parent", state: appwire.ThreadStatusIdle,
		source: wireProbeEnvelopeSource{detailed: server.DetailedStatus{Jobs: []server.JobStatusInfo{{
			JobID: "job_delegate", JobType: "delegate", Status: "running", TranscriptRef: "local:child-type",
		}}}},
	})
	result := prober.Probe(entry)
	if len(result.RunningSubagentIDs) != 0 || len(result.RunningJobs) != 0 {
		t.Fatalf("delegate job inferred consumer status: %+v", result)
	}
}

func TestProbeSeparatesActiveAndCompletedNonAgentJobs(t *testing.T) {
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "parent", state: appwire.ThreadStatusIdle,
		source: wireProbeEnvelopeSource{detailed: server.DetailedStatus{Jobs: []server.JobStatusInfo{
			{JobID: "job-running", JobType: "shell", Status: "running"},
			{JobID: "job-completed", JobType: "shell", Status: "completed"},
			{JobID: "job-delegate", JobType: "delegate", Status: "completed"},
		}}},
	})
	result := prober.Probe(entry)
	if !result.OK {
		t.Fatal("expected successful status probe")
	}
	if len(result.RunningJobs) != 1 || result.RunningJobs[0].JobID != "job-running" {
		t.Fatalf("running jobs = %+v, want only active non-agent job", result.RunningJobs)
	}
	if len(result.CompletedJobs) != 1 || result.CompletedJobs[0].JobID != "job-completed" {
		t.Fatalf("completed jobs = %+v, want only terminal non-agent job", result.CompletedJobs)
	}
}

// The daemon's command-outcome statuses (command_exited_nonzero /
// command_killed) are terminal: a reaped nonzero exit or a signal death is a
// finished run, and SplitNonAgentJobs must file it with the completed jobs,
// not leave it on the running rail forever.
func TestTerminalJobStatusKnowsCommandOutcomes(t *testing.T) {
	for _, status := range []string{"command_exited_nonzero", "command_killed"} {
		if !terminalJobStatus(status) {
			t.Errorf("terminalJobStatus(%q) = false, want true", status)
		}
	}
}

func TestSplitNonAgentJobsFilesCommandOutcomeJobsAsCompleted(t *testing.T) {
	running, completed := SplitNonAgentJobs([]appwire.EvenerJobInfo{
		{JobID: "job_cf", JobType: "shell", Status: "command_exited_nonzero"},
		{JobID: "job_ck", JobType: "shell", Status: "command_killed"},
		{JobID: "job_run", JobType: "shell", Status: "running"},
	})
	if len(running) != 1 || running[0].JobID != "job_run" {
		t.Errorf("running = %+v, want only job_run", running)
	}
	if len(completed) != 2 {
		t.Fatalf("completed = %+v, want the two command-outcome jobs", completed)
	}
	got := map[string]bool{}
	for _, job := range completed {
		got[job.JobID] = true
	}
	if !got["job_cf"] || !got["job_ck"] {
		t.Errorf("completed = %+v, want job_cf and job_ck", completed)
	}
}

// A delegate whose model call waits out a usage limit is a working child of
// its root, with no live entry of its own. Its daemon attaches the limit's
// summary, with the resume time, to the child's list row, and the probe
// carries it on the root's entry for that child alone; a working child that
// is not waiting carries none.
func TestProbeCarriesAChildQuotaWait(t *testing.T) {
	resumesAt := time.Date(2026, 11, 10, 14, 0, 0, 0, time.UTC).UnixMilli()
	wait := &appwire.ThreadFailure{Title: "Usage limit reached", Cause: &appwire.DiagnosticCause{Kind: "provider", Provider: "openai", Status: 429}, ResumesAt: resumesAt}
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "parent", state: appwire.ThreadStatusIdle,
		descendants: map[string]string{"child-waiting": appwire.ThreadStatusActive, "child-working": appwire.ThreadStatusActive},
		setup: func(srv *server.Server) {
			srv.SetDescendantQuotaWaitsFunc(func(threadIDs []string) map[string]*appwire.ThreadFailure {
				if slices.Contains(threadIDs, "child-waiting") {
					return map[string]*appwire.ThreadFailure{"child-waiting": wait}
				}
				return nil
			})
		},
	})
	result := prober.Probe(entry)
	if !result.OK {
		t.Fatal("expected successful status probe")
	}
	got := liveEntryFromProbe(entry, result).ChildQuotaWaits
	if w := got["child-waiting"]; w == nil || w.ResumesAt != resumesAt || w.Cause == nil || w.Cause.Status != 429 {
		t.Fatalf("child quota waits = %+v, want the waiting child's usage limit resuming at %d", got, resumesAt)
	}
	if _, carried := got["child-working"]; carried || result.Failure != nil {
		t.Fatalf("child quota waits = %+v, root failure = %+v: want only the waiting child's", got, result.Failure)
	}
}

// A finished delegate whose parent-driven notification turn waits out a
// usage limit is working, though its durable lifecycle still reads idle.
// The probe's lifecycle correction must not turn the waiting child idle:
// the quota summary its row carries says it is working, for hours.
func TestProbeKeepsAQuotaWaitingFinishedDelegateWorking(t *testing.T) {
	wait := &appwire.ThreadFailure{Title: "Usage limit reached", Cause: &appwire.DiagnosticCause{Kind: "provider", Status: 429}, ResumesAt: time.Date(2026, 11, 10, 14, 0, 0, 0, time.UTC).UnixMilli()}
	prober, entry := startProbeDaemon(t, probeDaemonConfig{
		sessionID: "parent", state: appwire.ThreadStatusIdle,
		descendants: map[string]string{"child-driven": appwire.ThreadStatusActive, "child-quiet": appwire.ThreadStatusActive},
		source: wireProbeEnvelopeSource{detailed: server.DetailedStatus{Delegates: []server.DelegateStatusInfo{
			{DelegateID: "dlg_driven", ChildSessionID: "child-driven", Lifecycle: "idle"},
			{DelegateID: "dlg_quiet", ChildSessionID: "child-quiet", Lifecycle: "idle"},
		}}},
		setup: func(srv *server.Server) {
			srv.SetDescendantQuotaWaitsFunc(func([]string) map[string]*appwire.ThreadFailure {
				return map[string]*appwire.ThreadFailure{"child-driven": wait}
			})
		},
	})
	result := prober.Probe(entry)
	if !result.OK {
		t.Fatal("expected successful status probe")
	}
	if got := result.RunningSubagentStates["child-driven"]; got != appwire.ThreadStatusActive {
		t.Fatalf("waiting delegate state = %q, want active: its turn is waiting out a usage limit", got)
	}
	if got := result.RunningSubagentStates["child-quiet"]; got != appwire.ThreadStatusIdle {
		t.Fatalf("idle delegate state = %q, want the lifecycle's idle", got)
	}
}

// setAppIdentity prepares and installs an empty-history AppWire identity for
// srv, failing the test if PrepareAppIdentityForRef rejects the inputs.
func setAppIdentity(t testing.TB, srv *server.Server, sourceID, threadID string) {
	t.Helper()
	if sourceID == "" {
		sourceID = appwire.LocalSourceID
	}
	ref := appwire.Ref{SourceID: sourceID, ThreadID: threadID}.String()
	prepared, err := server.PrepareAppIdentityForRef(sourceID, threadID, ref, "")
	if err != nil {
		t.Fatalf("PrepareAppIdentityForRef(%q, %q, %q): %v", sourceID, threadID, ref, err)
	}
	srv.ReplaceAppIdentity(prepared, nil)
}
