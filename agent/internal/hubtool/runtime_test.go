package hubtool

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

type fakeHost struct {
	mu          sync.Mutex
	closing     bool
	reg         *tool.Registry
	core        map[string]bool
	profileDefs []llm.ToolDefinition
	policy      ToolPolicy
	allowance   int
	managerOnly map[string]bool
	watchFn     func(context.Context, map[string]any) (any, error)
}

func (h *fakeHost) Lock()                                             { h.mu.Lock() }
func (h *fakeHost) Unlock()                                           { h.mu.Unlock() }
func (h *fakeHost) Closing() bool                                     { return h.closing }
func (h *fakeHost) Registry() *tool.Registry                          { return h.reg }
func (h *fakeHost) IsCoreTool(name string) bool                       { return h.core[name] }
func (h *fakeHost) ProfileToolDefinitions() []llm.ToolDefinition      { return h.profileDefs }
func (h *fakeHost) ResultToolName() string                            { return tool.DefaultResultToolName }
func (h *fakeHost) AvailableEventKindNames() []string                 { return []string{"exit"} }
func (h *fakeHost) ToolPolicy() ToolPolicy                            { return h.policy }
func (h *fakeHost) DelegationAllowance() int                          { return h.allowance }
func (h *fakeHost) ApplyDelegateCapabilityRoster(*llm.ToolDefinition) {}
func (h *fakeHost) InlineDelegate(context.Context) bool               { return false }
func (h *fakeHost) PeerMessagingEnabled() bool                        { return false }
func (h *fakeHost) SessionSpawningEnabled() bool                      { return false }
func (h *fakeHost) AddressesPeer(string) bool                         { return false }
func (h *fakeHost) SendToPeer(context.Context, map[string]any) (any, error) {
	return nil, errors.New("unused")
}
func (h *fakeHost) ConfigureWatch(ctx context.Context, a map[string]any) (any, error) {
	return h.watchFn(ctx, a)
}
func (h *fakeHost) SetManagerOnlyTools(names map[string]bool) { h.managerOnly = names }

type fakeClient struct {
	invokeFn func(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)
	requests []appwire.SessionOperationRequest
}

func (*fakeClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Manager: true}, nil
}
func (c *fakeClient) Invoke(ctx context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	c.requests = append(c.requests, req)
	if c.invokeFn != nil {
		return c.invokeFn(ctx, req)
	}
	return appwire.SessionOperationResponse{}, nil
}
func (*fakeClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, errors.New("unused")
}

func TestToolPolicyDeniedAndAgainst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tool string
		policy     ToolPolicy
		ceiling    []string
		want       bool
	}{
		{"empty_allows", "job_list", ToolPolicy{}, nil, false},
		{"denied_list", "job_list", ToolPolicy{DeniedList: []string{"job_list"}}, nil, true},
		{"allowed_list_miss", "job_list", ToolPolicy{Allowed: []string{"job_status"}}, nil, true},
		{"allowed_list_hit", "job_list", ToolPolicy{Allowed: []string{"job_list"}}, nil, false},
		{"ceiling_miss", "job_list", ToolPolicy{Ceiling: []string{"job_status"}}, []string{"job_status"}, true},
		{"explicit_ceiling_readmits", "job_list", ToolPolicy{Ceiling: []string{"job_status"}}, []string{"job_status", "job_list"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.policy.Denied(tc.tool)
			if tc.ceiling != nil {
				got = tc.policy.DeniedAgainst(tc.ceiling, tc.tool)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRuntimeBindingWaitAndSignal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, host, client := NewRuntime(true), &fakeHost{}, &fakeClient{}
		sig, gotCh := r.WatchSignal(), make(chan Client, 1)
		go func() { gotCh <- r.WaitForClient(t.Context(), time.Second, host) }()
		synctest.Wait()
		host.Lock()
		r.SetClientLocked(client)
		host.Unlock()
		synctest.Wait()
		if got := <-gotCh; got != client {
			t.Fatalf("WaitForClient = %v, want bound client", got)
		}
		select {
		case <-sig:
		default:
			t.Fatal("SetClientLocked did not close previous watch signal")
		}
	})
	disabled := NewRuntime(false)
	if disabled.WaitForClient(t.Context(), time.Second, &fakeHost{}) != nil {
		t.Fatal("disabled host returned client")
	}
	enabled := NewRuntime(true)
	if enabled.WaitForClient(t.Context(), time.Second, &fakeHost{closing: true}) != nil {
		t.Fatal("closing host returned client")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if enabled.WaitForClient(ctx, time.Second, &fakeHost{}) != nil {
		t.Fatal("canceled ctx returned client")
	}
}

func TestRuntimeWatchInstallCancelLifecycle(t *testing.T) {
	t.Parallel()
	r, host := NewRuntime(true), &fakeHost{}
	present := map[string]bool{"w1": true, "w2": true}
	var canceled []string
	installed := 0
	install := func(id, tag string) ([]context.CancelFunc, bool) {
		host.Lock()
		defer host.Unlock()
		return r.InstallWatchLocked(id, func() { canceled = append(canceled, tag) }, func(k string) bool { return present[k] }, func() { installed++ })
	}
	if retired, ok := install("w1", "w1"); !ok || len(retired) != 0 || installed != 1 || r.WatchCancelCount() != 1 || !r.HasWatchCancel("w1") {
		t.Fatalf("install w1 failed: ok=%v retired=%d installed=%d count=%d", ok, len(retired), installed, r.WatchCancelCount())
	}
	if _, ok := install("w1", "dup"); ok || r.WatchCancelCount() != 1 {
		t.Fatalf("duplicate install succeeded: ok=%v count=%d", ok, r.WatchCancelCount())
	}
	delete(present, "w1")
	retired, ok := install("w2", "w2")
	if !ok || len(retired) != 1 || r.HasWatchCancel("w1") || !r.HasWatchCancel("w2") {
		t.Fatalf("install w2 failed: ok=%v retired=%d count=%d", ok, len(retired), r.WatchCancelCount())
	}
	retired[0]()
	r.CancelWatch(&host.mu, "w2")
	present["w3"] = true
	_, _ = install("w3", "w3")
	host.Lock()
	r.CancelAllWatchesLocked()
	host.Unlock()
	if r.WatchCancelCount() != 0 || !reflect.DeepEqual(canceled, []string{"w1", "w2", "w3"}) {
		t.Fatalf("count=%d canceled=%v, want 0 [w1 w2 w3]", r.WatchCancelCount(), canceled)
	}
}

func TestRuntimeComposeAndOperations(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	noop := func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil }
	_ = reg.Register(tool.RegisteredTool{Definition: tool.DefJobListNamed(tool.DefaultResultToolName), Exec: noop})
	_ = reg.Register(tool.RegisteredTool{Definition: tool.DefJobStop(), Exec: noop})
	client := &fakeClient{invokeFn: func(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		if req.Schedule != nil {
			return appwire.SessionOperationResponse{Schedule: &appwire.ScheduleResponse{Action: req.Schedule.Action}}, nil
		}
		if req.Create != nil {
			resp := &appwire.ThreadStartResponse{}
			resp.Thread.Evener.Ref, resp.Thread.Evener.InstanceID = "local:worker", "inst-1"
			return appwire.SessionOperationResponse{Create: resp}, nil
		}
		return appwire.SessionOperationResponse{}, nil
	}}
	host := &fakeHost{
		reg: reg, core: map[string]bool{"job_list": true, "job_stop": true},
		profileDefs: []llm.ToolDefinition{{Name: "job_list"}, {Name: "job_stop"}},
		watchFn:     func(context.Context, map[string]any) (any, error) { return map[string]any{"watch_id": "w-1"}, nil },
	}
	r := NewRuntime(true)
	host.Lock()
	r.SetClientLocked(client)
	r.Compose(host)
	host.Unlock()
	if !r.Enabled() || r.Client() != client || !r.HasOrdinary("job_list") || !host.managerOnly["session_control"] || !host.managerOnly[ScheduleToolName] || host.managerOnly["job_list"] {
		t.Fatalf("unexpected state: enabled=%v managerOnly=%v", r.Enabled(), host.managerOnly)
	}
	for _, tc := range []struct {
		name string
		fn   func() (any, error)
	}{
		{"read", func() (any, error) {
			return r.InvokeRead(t.Context(), host, "job_list", map[string]any{"hub": map[string]any{"mode": "discovery"}})
		}},
		{"input", func() (any, error) {
			return r.InvokeInput(t.Context(), host, map[string]any{"to": "local:w", "input_mode": "start", "content": "hi", "client_mutation_id": "m1", "expected_instance_id": "i1"})
		}},
		{"control", func() (any, error) {
			return r.InvokeControl(t.Context(), host, map[string]any{"action": "resume", "arguments": map[string]any{"ref": "local:w"}})
		}},
		{"stop", func() (any, error) {
			return r.InvokeStop(t.Context(), host, map[string]any{"hub": map[string]any{"mode": "shutdown", "arguments": map[string]any{"ref": "local:w"}}})
		}},
		{"schedule", func() (any, error) { return r.InvokeSchedule(t.Context(), host, map[string]any{"action": "list"}) }},
		{"create", func() (any, error) {
			return r.CreateDelegate(t.Context(), host, map[string]any{"prompt": "work", "hub": map[string]any{"cwd": "/tmp", "model": "m", "watch": map[string]any{"completion": true}}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.fn(); err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
		})
	}
	if len(client.requests) != 7 {
		t.Fatalf("got %d client requests, want 7", len(client.requests))
	}
	host.Lock()
	r.SetEnabled(false)
	r.Compose(host)
	host.Unlock()
	if host.managerOnly != nil || reg.Get(ScheduleToolName) != nil || reg.Get("session_control") != nil {
		t.Fatalf("disable left state: managerOnly=%v schedule=%v control=%v", host.managerOnly, reg.Get(ScheduleToolName), reg.Get("session_control"))
	}
}
