package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func TestTaskPatchPreservesFullyCancelledOutcome(t *testing.T) {
	got := taskPatch(appwire.TaskUpdatedParams{Total: 3, Cancelled: 3, Remaining: 0})
	if got == nil || got.Total != 3 || got.Done != 0 || got.Cancelled != 3 || got.Remaining != 0 || got.Current != nil {
		t.Fatalf("taskPatch() = %+v, want fully cancelled task state", got)
	}
}

// Steer, Interrupt and Queue say what the harness can do, whatever the thread
// is doing: each follows the registered handler its RPC dispatches through, and
// only a closed thread withholds them. Clients apply the status themselves.
func TestAppCapabilities_SteerInterruptAndQueueFollowTheirHandlers(t *testing.T) {
	t.Parallel()
	// Each handler is wired alone in turn, so a capability that reads another
	// one's handler fails.
	wirings := []struct {
		name string
		wire RetrySafeTurnFunctions
		want appwire.ThreadCapabilities
	}{
		{"none", RetrySafeTurnFunctions{}, appwire.ThreadCapabilities{}},
		{"steer", RetrySafeTurnFunctions{
			Steer: func(appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
				return appwire.TurnSteerResponse{}, nil
			},
		}, appwire.ThreadCapabilities{Steer: true}},
		{"interrupt", RetrySafeTurnFunctions{
			Interrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
				return appwire.TurnInterruptResponse{}, nil
			},
		}, appwire.ThreadCapabilities{Interrupt: true}},
		{"queue", RetrySafeTurnFunctions{
			Queue: func(appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
				return appwire.TurnQueueResponse{}, nil
			},
		}, appwire.ThreadCapabilities{Queue: true}},
	}
	states := []struct {
		state      string
		processing bool
	}{
		{appwire.ThreadStatusActive, true},
		{appwire.ThreadStatusIdle, false},
		{appwire.ThreadStatusAwaiting, false},
		{appwire.ThreadStatusClosed, false},
	}
	for _, wiring := range wirings {
		for _, at := range states {
			t.Run(wiring.name+" wired, "+at.state, func(t *testing.T) {
				s := NewServer(ServerConfig{})
				s.SetRetrySafeTurnFunctions(wiring.wire)
				want := wiring.want
				if at.state == appwire.ThreadStatusClosed {
					want = appwire.ThreadCapabilities{}
				}
				got := s.appCapabilities(at.state, at.processing)
				if got.Steer != want.Steer || got.Interrupt != want.Interrupt || got.Queue != want.Queue {
					t.Fatalf("steer=%v interrupt=%v queue=%v, want %v, %v, %v",
						got.Steer, got.Interrupt, got.Queue, want.Steer, want.Interrupt, want.Queue)
				}
			})
		}
	}
}

func TestAppCapabilities_AdvertisesClearWhenConfiguredAndSettled(t *testing.T) {
	t.Parallel()
	s := NewServer(ServerConfig{})
	s.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error { return nil })

	for _, tc := range []struct {
		name       string
		state      string
		processing bool
		wantClear  bool
	}{
		{name: "idle", state: appwire.ThreadStatusIdle, wantClear: true},
		{name: "active", state: appwire.ThreadStatusActive, processing: true},
		{name: "closed", state: appwire.ThreadStatusClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.appCapabilities(tc.state, tc.processing).Clear; got != tc.wantClear {
				t.Fatalf("Clear = %v, want %v", got, tc.wantClear)
			}
		})
	}
}

// TestAppStatusAndCapabilitiesAreOneDecision is the invariant that makes this
// whole family of bugs unrepresentable rather than merely unlikely.
//
// The status a thread publishes and the capability set published beside it used
// to be separate expressions over overlapping state: appStatus read `state` and
// `processing`, appCapabilities read `processing` and never `state`. Each
// therefore had a window the other could not see, and in it a client was handed
// one frame describing two different threads:
//
//   - state active with the daemon's flag already cleared: status=active beside
//     steer=false interrupt=false send=true -- a busy composer with nothing on
//     it, which is exactly kata 06t8's report.
//
// appCapabilities now derives `active` and `closed` from appStatus's result, so
// there is one decision and the two cannot drift. This test is the guard on
// that, not on either value: it asserts only that they answer the same
// question the same way. What each flag folds in has since narrowed: Steer,
// Interrupt and Queue advertise harness support and fold in `closed` alone,
// while Send alone stays the complement of `active` (#1363, #1375).
func TestAppStatusAndCapabilitiesAreOneDecision(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		state      string
		processing bool
	}{
		{"session state active, daemon flag cleared", "active", false},
		{"processing", "active", true},
		{"idle", "idle", false},
		{"awaiting", "awaiting", false},
		{"closed", "closed", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(ServerConfig{})
			wireRetrySafeCapabilities(s)

			status := appStatus(tc.state, tc.processing)
			caps := s.appCapabilities(tc.state, tc.processing)
			working := status == appwire.ThreadStatusActive

			// Steer, Interrupt and Queue advertise harness support, withheld
			// only by closed: they do not follow `working`. The harness is
			// wired for all three (see
			// TestAppCapabilities_SteerInterruptAndQueueFollowTheirHandlers), so
			// the guard reads the same rule the comment claims.
			wantHarnessSupport := status != appwire.ThreadStatusClosed
			if caps.Steer != wantHarnessSupport {
				t.Fatalf("status=%q but steer=%v, want %v (harness support, closed withholds)", status, caps.Steer, wantHarnessSupport)
			}
			if caps.Interrupt != wantHarnessSupport {
				t.Fatalf("status=%q but interrupt=%v, want %v (harness support, closed withholds)", status, caps.Interrupt, wantHarnessSupport)
			}
			if caps.Queue != wantHarnessSupport {
				t.Fatalf("status=%q but queue=%v, want %v (harness support, closed withholds)", status, caps.Queue, wantHarnessSupport)
			}
			// Send is the complement, and closed removes it outright.
			wantSend := !working && status != appwire.ThreadStatusClosed
			if caps.Send != wantSend {
				t.Fatalf("status=%q (working=%v) but send=%v, want %v", status, working, caps.Send, wantSend)
			}
		})
	}
}

func TestAppDiagnosticsFromDetailedStatus_MCPStatusError(t *testing.T) {
	ds := DetailedStatus{
		MCP: []MCPServerInfo{{Name: "test-server", Tools: []string{"tool1"}, Status: "degraded", Error: "boom"}},
	}
	got := appDiagnosticsFromDetailedStatus(ds)
	if len(got.MCP) != 1 {
		t.Fatalf("MCP = %v, want 1", got.MCP)
	}
	m := got.MCP[0]
	if m.Name != "test-server" || len(m.Tools) != 1 || m.Tools[0] != "tool1" {
		t.Errorf("MCP[0] = %+v, want Name:test-server Tools:[tool1]", m)
	}
	if m.Status != "degraded" {
		t.Errorf("MCP[0].Status = %q, want degraded", m.Status)
	}
	if m.Error != "boom" {
		t.Errorf("MCP[0].Error = %q, want boom", m.Error)
	}
}

func TestAppDiagnosticsFromDetailedStatus_PreservesPluginPresence(t *testing.T) {
	empty := appDiagnosticsFromDetailedStatus(DetailedStatus{Plugins: []PluginStatusInfo{}})
	if empty.Plugins == nil {
		t.Fatal("explicit empty Plugins became nil")
	}
	raw, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("marshal empty diagnostics: %v", err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode empty diagnostics: %v", err)
	}
	if got := string(wire["plugins"]); got != "[]" {
		t.Fatalf("serialized empty plugins = %s, want []", got)
	}

	legacy := appDiagnosticsFromDetailedStatus(DetailedStatus{})
	if legacy.Plugins != nil {
		t.Fatalf("nil Plugins became non-nil: %#v", legacy.Plugins)
	}
	raw, err = json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy diagnostics: %v", err)
	}
	wire = nil
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode legacy diagnostics: %v", err)
	}
	if _, ok := wire["plugins"]; ok {
		t.Fatalf("nil plugins must remain absent: %s", raw)
	}
}

// TestAppDiagnosticsFromDetailedStatus_ProjectsWatches proves the structured
// watch rows reach the wire verbatim, including the cadence list, and that the
// projection copies the mutable event slice rather than aliasing agent state.
func TestAppDiagnosticsFromDetailedStatus_ProjectsWatches(t *testing.T) {
	ds := DetailedStatus{Watches: []agent.WatchStatusInfo{{
		ID:          "w1",
		Source:      "self",
		Target:      "caller",
		SendTo:      "caller",
		Note:        "wake me",
		Cadence:     []agent.WatchCadenceInfo{{Kind: "after", Seconds: 600}, {Kind: "events"}},
		OutputMatch: "",
		Events:      []string{"assistant.tool"},
		Deliveries:  3,
		DeliveryTimes: []string{
			"1970-01-01T00:16:40Z",
			"1970-01-01T00:16:41Z",
		},
		CreatedAt: "1970-01-01T00:16:40Z",
		Active:    true,
		EndReason: "",
	}}}
	got := appDiagnosticsFromDetailedStatus(ds)
	if len(got.Watches) != 1 {
		t.Fatalf("Watches = %+v, want 1 row", got.Watches)
	}
	w := got.Watches[0]
	if w.ID != "w1" || w.Source != "self" || w.Target != "caller" || w.SendTo != "caller" ||
		w.Note != "wake me" || w.Deliveries != 3 || w.CreatedAt != "1970-01-01T00:16:40Z" || !w.Active {
		t.Fatalf("watch row = %+v, want the projected fields", w)
	}
	wantCadence := []appwire.EvenerWatchCadence{{Kind: "after", Seconds: 600}, {Kind: "events"}}
	if !reflect.DeepEqual(w.Cadence, wantCadence) {
		t.Fatalf("Cadence = %+v, want %+v", w.Cadence, wantCadence)
	}
	if !reflect.DeepEqual(w.Events, []string{"assistant.tool"}) {
		t.Fatalf("Events = %+v, want [assistant.tool]", w.Events)
	}
	wantDeliveryTimes := []string{"1970-01-01T00:16:40Z", "1970-01-01T00:16:41Z"}
	if !reflect.DeepEqual(w.DeliveryTimes, wantDeliveryTimes) {
		t.Fatalf("DeliveryTimes = %+v, want %+v", w.DeliveryTimes, wantDeliveryTimes)
	}
	got.Watches[0].Events[0] = "mutated"
	if ds.Watches[0].Events[0] != "assistant.tool" {
		t.Fatal("projection aliased the agent event slice")
	}
	got.Watches[0].DeliveryTimes[0] = "mutated"
	if ds.Watches[0].DeliveryTimes[0] != "1970-01-01T00:16:40Z" {
		t.Fatal("projection aliased the agent delivery-time slice")
	}
}

// TestAppDiagnosticsFromDetailedStatus_ProjectsEventEveryAndFilter proves the
// events cadence's every-Nth count and filter summary survive the wire
// projection: without the carry a throttled or filtered event watch would be
// indistinguishable from one that fires on every matching event.
func TestAppDiagnosticsFromDetailedStatus_ProjectsEventEveryAndFilter(t *testing.T) {
	ds := DetailedStatus{Watches: []agent.WatchStatusInfo{{
		ID:        "w2",
		Source:    "self",
		Cadence:   []agent.WatchCadenceInfo{{Kind: "events", Every: 3, Filter: "tool_name=Bash, status=error"}},
		Events:    []string{"assistant.tool"},
		CreatedAt: "1970-01-01T00:16:40Z",
		Active:    true,
	}}}
	got := appDiagnosticsFromDetailedStatus(ds)
	if len(got.Watches) != 1 {
		t.Fatalf("Watches = %+v, want 1 row", got.Watches)
	}
	wantCadence := []appwire.EvenerWatchCadence{{Kind: "events", Every: 3, Filter: "tool_name=Bash, status=error"}}
	if !reflect.DeepEqual(got.Watches[0].Cadence, wantCadence) {
		t.Fatalf("Cadence = %+v, want %+v", got.Watches[0].Cadence, wantCadence)
	}
}

func TestAppDiagnosticsFromDetailedStatus_Exhaustion(t *testing.T) {
	resumable := true
	got := appDiagnosticsFromDetailedStatus(DetailedStatus{Jobs: []JobStatusInfo{{
		JobID:            "job_exhausted",
		JobType:          "delegate",
		Status:           "exhausted",
		Reason:           "tool_round_budget_exhausted",
		ExhaustionBudget: "max_tool_rounds_per_input",
		ExhaustionLimit:  1,
		Resumable:        &resumable,
	}}})
	if len(got.Jobs) != 1 {
		t.Fatalf("jobs = %+v, want one exhausted job", got.Jobs)
	}
	job := got.Jobs[0]
	if job.Status != "exhausted" || job.Reason != "tool_round_budget_exhausted" ||
		job.ExhaustionBudget != "max_tool_rounds_per_input" || job.ExhaustionLimit != 1 ||
		job.Resumable == nil || !*job.Resumable {
		t.Fatalf("job = %+v", job)
	}
}

func TestAppDiagnosticsFromDetailedStatus_DelegateRosterKeepsClientFields(t *testing.T) {
	valid := true
	message := json.RawMessage("null")
	input := DelegateStatusInfo{
		RunGeneration: 3, DelegateID: "dlg_wire", OwnerSessionID: "root", RootSessionID: "root", ChildSessionID: "child", TranscriptRef: "local:child",
		ParentDelegateID: "dlg_parent", Type: "delegate", Lifecycle: "idle", Phase: "idle", Status: "idle", Outcome: "completed",
		Resumable: true, NeedsAttention: true, ProjectionRevision: 6, Task: "task", Message: message, StructuredResult: json.RawMessage("null"), StructuredValid: &valid,
		Warnings: []string{"warning"}, Diagnostics: []string{"diagnostic"}, Usage: &appwire.EvenerUsage{InputTokens: 3, TotalTokens: 3},
		Worktree: &appwire.JobActivityWorktree{Path: "/tmp/lane", Branch: "delegate/lane"},
	}
	got := appDiagnosticsFromDetailedStatus(DetailedStatus{Delegates: []DelegateStatusInfo{input}, TurnSlots: &TurnSlotStatus{InUse: 2, Cap: 50, Jobs: 1, Drives: 1}})
	if len(got.Delegates) != 1 {
		t.Fatalf("delegates = %+v", got.Delegates)
	}
	delegate := got.Delegates[0]
	if delegate.RunGeneration != input.RunGeneration || delegate.DelegateID != input.DelegateID || delegate.ParentDelegateID != input.ParentDelegateID || !delegate.NeedsAttention || delegate.ProjectionRevision != input.ProjectionRevision ||
		len(delegate.Message) != 0 || len(delegate.StructuredResult) != 0 || delegate.StructuredValid == nil || !*delegate.StructuredValid || delegate.Usage == nil || delegate.Worktree == nil ||
		!reflect.DeepEqual(delegate.Warnings, input.Warnings) || !reflect.DeepEqual(delegate.Diagnostics, input.Diagnostics) {
		t.Fatalf("app delegate diagnostics = %+v", delegate)
	}
	if got.TurnSlots == nil || got.TurnSlots.InUse != 2 || got.TurnSlots.Cap != 50 || got.TurnSlots.Jobs != 1 || got.TurnSlots.Drives != 1 {
		t.Fatalf("app turn slots = %+v", got.TurnSlots)
	}
	raw, err := json.Marshal(delegate)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("waitIgnoredReason")) || bytes.Contains(raw, []byte("wait_ignored_reason")) {
		t.Fatalf("stable diagnostics leaked call-scoped wait result: %s", raw)
	}
}

// A statusOnly thread/list is what the hub's liveness probe asks for every few
// seconds per daemon. Its root diagnostics carry only what a probe reads --
// jobs, watches, and each delegate's identity and lifecycle -- and none of the
// catalog or per-delegate payload (task text, final message, structured
// result) that make a full answer megabytes on a session with many delegates.
// A plain list is unchanged.
func TestThreadListStatusOnlyCarriesProbeDiagnosticsOnly(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "root")
	exitCode := 0
	srv.mu.Lock()
	srv.appEnvelope.Detailed = &DetailedStatus{
		Tools:  []ToolInfo{{Name: "read_file", Source: "builtin"}},
		Skills: []SkillInfo{{Name: "skill", Description: "a skill"}},
		Jobs:   []JobStatusInfo{{JobID: "job_shell", JobType: "shell", Status: "completed", ExitCode: &exitCode, Command: "make", Intent: "build"}},
		Delegates: []DelegateStatusInfo{{
			DelegateID: "dlg_1", OwnerSessionID: "root", RootSessionID: "root", ChildSessionID: "child-1",
			Lifecycle: "idle", Phase: "idle", Status: "idle", Task: "a long task", Description: "desc",
			Message: json.RawMessage(`"final report"`), StructuredResult: json.RawMessage(`{"k":"v"}`),
		}},
		Watches:   []agent.WatchStatusInfo{{ID: "watch-root", Source: "timer"}},
		TurnSlots: &TurnSlotStatus{InUse: 1, Cap: 50},
	}
	srv.mu.Unlock()

	full, err := srv.handleAppThreadList(context.Background(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("thread/list: %v", err)
	}
	if got := full.Data[0].Evener.Diagnostics; got == nil || len(got.Tools) != 1 || len(got.Delegates) != 1 || got.Delegates[0].Task != "a long task" {
		t.Fatalf("plain list root diagnostics = %+v, want the full answer", got)
	}

	slim, err := srv.handleAppThreadList(context.Background(), appwire.ThreadListParams{StatusOnly: true})
	if err != nil {
		t.Fatalf("statusOnly thread/list: %v", err)
	}
	want := &appwire.EvenerDiagnostics{
		Jobs:      []appwire.EvenerJobInfo{{JobID: "job_shell", JobType: "shell", Status: "completed", ExitCode: &exitCode, Command: "make", Intent: "build"}},
		Delegates: []appwire.EvenerDelegateInfo{{DelegateID: "dlg_1", ChildSessionID: "child-1", Lifecycle: "idle"}},
		Watches:   []appwire.EvenerWatchInfo{{ID: "watch-root", Source: "timer"}},
	}
	if got := slim.Data[0].Evener.Diagnostics; !reflect.DeepEqual(got, want) {
		t.Fatalf("statusOnly root diagnostics = %+v, want %+v", got, want)
	}
}

func TestAppThread_OverlaysPendingAskFunc(t *testing.T) {
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "awaiting"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.askPending = true })
	thread := srv.appThread()
	if !thread.Evener.AskPending {
		t.Fatal("expected appThread().Evener.AskPending=true")
	}
}

// TestAppThread_CarriesReasoningInfoFromLiveSessionState verifies (Task 4e)
// that a cold-attached client's thread snapshot carries reasoningEffort,
// reasoningEffortLevels, supportsReasoning and defaultReasoningEffort from the
// envelope source with no prior thread/model/changed or
// thread/reasoning-effort/changed notification.
func TestAppThread_CarriesReasoningInfoFromLiveSessionState(t *testing.T) {
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "idle"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
		e.reasoningEffort = "high"
		e.reasoningLevels = []string{"low", "medium", "high"}
		e.supportsReason = true
		e.defaultReasoningEffort = "medium"
	})

	thread := srv.appThread()
	if thread.Evener.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want high", thread.Evener.ReasoningEffort)
	}
	if len(thread.Evener.ReasoningEffortLevels) != 3 {
		t.Fatalf("ReasoningEffortLevels = %v, want 3 levels", thread.Evener.ReasoningEffortLevels)
	}
	if !thread.Evener.SupportsReasoning {
		t.Fatal("SupportsReasoning = false, want true")
	}
	if thread.Evener.DefaultReasoningEffort != "medium" {
		t.Fatalf("DefaultReasoningEffort = %q, want medium", thread.Evener.DefaultReasoningEffort)
	}
}

func TestAppThread_UsesGeneratedSessionNameFromMeta(t *testing.T) {
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{
		SessionID:  "01TITLE",
		State:      "idle",
		WorkingDir: "/tmp/project",
	})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
		e.meta = schema.SessionMeta{
			ID:             "01TITLE",
			Name:           "Fix appwire titles",
			NameSource:     "prompt",
			OriginalPrompt: "please fix the appwire title plumbing because the sidebar uses this whole prompt",
		}
	})

	thread := srv.appThread()
	if thread.Name != "Fix appwire titles" {
		t.Fatalf("thread.Name = %q, want generated session name", thread.Name)
	}
	if thread.Preview == thread.SessionID || thread.Preview == "" {
		t.Fatalf("thread.Preview = %q, want human preview rather than session id", thread.Preview)
	}
}

func TestAppWireItemPagingSubscriptionCut(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_1", schema.NewTurn(schema.TurnUserInput, llm.User("prompt")))
	srv := st.srv
	httpServer := httptest.NewServer(http.HandlerFunc(srv.AppServer().ServeWebSocket))
	t.Cleanup(httpServer.Close)
	ctx := context.Background()
	transport, err := appwire.DialWebSocket(ctx, "ws"+httpServer.URL[len("http"):], httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transport.Close() })
	client := appwire.NewClient(transport)
	client.Start(ctx)
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}

	var reads int
	restore := apptranscript.InstallReadObserverForTesting(func(apptranscript.ReadStats) { reads++ })
	t.Cleanup(restore)
	response, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: "local:th_1", IncludeTurns: true, Subscribe: true, ItemLimit: 1})
	if err != nil {
		t.Fatalf("item read: %v", err)
	}
	if len(response.Thread.Turns) == 0 || len(response.Thread.Turns[0].Items) != 1 {
		t.Fatalf("item read response = %+v, want one positioned item fragment", response)
	}
	if !response.Thread.Evener.MutationStateAuthoritative {
		t.Fatal("daemon read must carry authoritative mutation state")
	}
	item := response.Thread.Turns[0].Items[0]
	if item.TranscriptKey == "" || item.Position == nil {
		t.Fatalf("item metadata = %+v, want transcript key and position", item)
	}
	if reads != 0 {
		t.Fatalf("subscribed item read went through the legacy transcript reader %d time(s); history comes from the transcript index", reads)
	}
}

func TestHandleAppThreadReadUnknownThreadRemainsEmpty(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "known")

	itemResponse, err := srv.handleAppThreadRead(context.Background(), appwire.ThreadReadParams{
		Subscribe:    false,
		Ref:          "local:missing",
		IncludeTurns: true,
		ItemLimit:    1,
	})
	if err != nil {
		t.Fatalf("item-mode thread/read: %v", err)
	}
	wantItemResponse := appwire.ThreadReadResponse{}
	if !reflect.DeepEqual(itemResponse, wantItemResponse) {
		t.Errorf("item-mode response = %+v, want otherwise empty response %+v", itemResponse, wantItemResponse)
	}
	if err := appwire.ValidateThreadReadItemResponse(itemResponse); err != nil {
		t.Errorf("ValidateThreadReadItemResponse: %v", err)
	}

	turnResponse, err := srv.handleAppThreadRead(context.Background(), appwire.ThreadReadParams{
		Subscribe:    false,
		Ref:          "local:missing",
		IncludeTurns: true,
	})
	if err != nil {
		t.Fatalf("item-only thread/read: %v", err)
	}
	if want := (appwire.ThreadReadResponse{}); !reflect.DeepEqual(turnResponse, want) {
		t.Fatalf("item-only response = %+v, want empty response %+v", turnResponse, want)
	}
}

func TestSubscribedThreadReadWithoutConnectionPreservesTheTarget(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_1", schema.NewTurn(schema.TurnUserInput, llm.User("root history")))
	srv := st.srv
	childPath := writeDelegateTranscript(t, "child", "child history")
	srv.SetDescendantTranscriptPathFunc(func(threadID string) string {
		if threadID == "child" {
			return childPath
		}
		return ""
	})
	srv.RecordDescendantAppEvent("th_1", threadEvent("child", events.SessionStartData{}))
	for ref, want := range map[string]string{"local:th_1": "root history", "local:child": "child history"} {
		response, err := srv.handleAppThreadRead(context.Background(), appwire.ThreadReadParams{Ref: ref, Subscribe: true, IncludeTurns: true})
		if err != nil {
			t.Fatalf("subscribed thread/read without connection (%s): %v", ref, err)
		}
		if texts := readTexts(response); len(texts) != 1 || texts[0] != want {
			t.Fatalf("subscribed no-connection response (%s) items = %q, want %q", ref, texts, want)
		}
	}
}

func TestHistoryUpdatedItemCarriesItsIdentity(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{}), "th_identity")
	cursor := st.srv.appNotifier.CurrentSequence()
	st.record(t, schema.NewTurn(schema.TurnUserInput, llm.User("identity")))
	st.settle(t)

	for _, record := range st.srv.AppNotificationsAfter(cursor, "th_identity") {
		if record.Notification.Method != appwire.NotifyHistoryUpdated {
			continue
		}
		update := notificationParams[appwire.HistoryUpdatedParams](t, record)
		if len(update.Items) != 1 || update.Items[0].TranscriptKey == "" || update.Items[0].Position == nil || update.Items[0].Version == 0 {
			t.Fatalf("history/updated items = %+v, want one item with transcriptKey, position and version", update.Items)
		}
		return
	}
	t.Fatal("the recorded entry produced no history/updated notification")
}

func TestResumedThreadPublishesItsNextEntryWithTheReadsIdentity(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{}), "resume", schema.NewTurn(schema.TurnUserInput, llm.User("historical")))
	cursor := st.srv.appNotifier.CurrentSequence()
	st.record(t, schema.NewTurn(schema.TurnUserInput, llm.User("live")))
	st.settle(t)

	var published appwire.ThreadItem
	for _, record := range st.srv.AppNotificationsAfter(cursor, "resume") {
		if record.Notification.Method != appwire.NotifyHistoryUpdated {
			continue
		}
		for _, item := range notificationParams[appwire.HistoryUpdatedParams](t, record).Items {
			if item.Text == "live" {
				published = item
			}
		}
	}
	if published.TranscriptKey == "" {
		t.Fatal("the resumed thread's next entry produced no history/updated item")
	}
	if published.TurnID != "turn_2" {
		t.Fatalf("published item turn = %q, want the entry's own turn_2", published.TurnID)
	}
	var read appwire.ThreadItem
	for _, turn := range st.read(t).Thread.Turns {
		for _, item := range turn.Items {
			switch item.Text {
			case "live":
				read = item
			case "historical":
				if item.TurnID != "turn_1" {
					t.Fatalf("the historical item moved to turn %q", item.TurnID)
				}
			}
		}
	}
	if !reflect.DeepEqual(read, published) {
		t.Fatalf("read item=%+v differs from the published item=%+v", read, published)
	}
}

func TestDescendantReadDoesNotClaimDurableMutationAuthority(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	serveRootWithoutHistory(t, srv, "root")
	childPath := writeDelegateTranscript(t, "child", "child work")
	srv.SetDescendantTranscriptPathFunc(func(string) string { return childPath })
	srv.RecordDescendantAppEvent("root", events.SessionEvent{
		Kind: events.EventUserInput, SessionID: "child", Data: events.UserInputData{Text: "child work"},
	})
	srv.RecordDescendantAppEvent("root", events.SessionEvent{
		Kind: events.EventSessionStart, SessionID: "child", Data: events.SessionStartData{},
	})
	started := false
	for _, notification := range srv.AppNotificationsAfter(0, "child") {
		if notification.Notification.Method != appwire.NotifyThreadStarted {
			continue
		}
		var params appwire.ThreadStartedParams
		if err := json.Unmarshal(notification.Notification.Params, &params); err != nil {
			t.Fatal(err)
		}
		if params.Thread.Evener.ParentRef != "local:root" {
			t.Fatalf("started owner = %q", params.Thread.Evener.ParentRef)
		}
		started = true
	}
	if !started {
		t.Fatal("child start was not published")
	}
	peer := httptest.NewServer(http.HandlerFunc(srv.AppServer().ServeWebSocket))
	defer peer.Close()
	transport, err := appwire.DialWebSocket(t.Context(), "ws"+strings.TrimPrefix(peer.URL, "http"), peer.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	for _, subscribe := range []bool{false, true} {
		for _, includeTurns := range []bool{false, true} {
			response, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:child", IncludeTurns: includeTurns, Subscribe: subscribe, ItemLimit: 1})
			if err != nil {
				t.Fatal(err)
			}
			if response.Thread.Evener.ParentRef != "local:root" {
				t.Fatalf("descendant owner = %q", response.Thread.Evener.ParentRef)
			}
			if response.Thread.ID != "child" || response.Thread.Evener.MutationStateAuthoritative {
				t.Fatalf("descendant subscribe=%v turns=%v thread=%+v", subscribe, includeTurns, response.Thread)
			}
			if includeTurns && len(response.Thread.Turns) == 0 {
				t.Fatal("descendant transcript was lost")
			}
		}
	}
	root, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:root"})
	if err != nil {
		t.Fatal(err)
	}
	if !root.Thread.Evener.MutationStateAuthoritative {
		t.Fatal("root durable projection lost authority")
	}
}

// A subagent's thread lists its subtree, so a delegate update emitted on its
// stream for a delegate below it is published to that thread, still naming
// the tree's root as the delegate's owner.
func TestDescendantThreadPublishesSubtreeDelegateUpdates(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	serveRootWithoutHistory(t, srv, "root")
	srv.RecordDescendantAppEvent("root", events.SessionEvent{Kind: events.EventSessionStart, SessionID: "middle", Data: events.SessionStartData{}})
	srv.RecordDescendantAppEvent("root", events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: "middle", Data: events.DelegateUpdatedData{
		DelegateID: "dlg_grandchild", OwnerSessionID: "root", RootSessionID: "root", ChildSessionID: "grandchild", ParentDelegateID: "dlg_middle",
		AncestorSessionIDs: []string{"middle"}, Type: "delegate", Lifecycle: "idle", Phase: "idle", Status: "idle", ProjectionRevision: 3,
	}})
	for _, notification := range srv.AppNotificationsAfter(0, "middle") {
		if notification.Notification.Method != appwire.NotifyEvenerDelegateUpdated {
			continue
		}
		var params appwire.EvenerDelegateParams
		if err := json.Unmarshal(notification.Notification.Params, &params); err != nil {
			t.Fatal(err)
		}
		if params.ThreadID != "middle" || params.Delegate.DelegateID != "dlg_grandchild" || params.Delegate.OwnerSessionID != "root" {
			t.Fatalf("middle thread delegate update = %+v", params)
		}
		return
	}
	t.Fatal("the grandchild's update was not published to the middle subagent's thread")
}
