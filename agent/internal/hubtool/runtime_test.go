package hubtool

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

type fakeHost struct {
	mu       sync.Mutex
	r        *Runtime
	closing  bool
	peers    bool
	spawning bool
	policy   ToolPolicy
	prov     *provenance.Causal
	watchFn  func(context.Context, map[string]any) (any, error)
}

func (h *fakeHost) ClientState() ClientState {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.r == nil {
		return ClientState{
			Closing:                h.closing,
			PeerMessagingEnabled:   h.peers,
			SessionSpawningEnabled: h.spawning,
			WaitEnabled:            h.peers || h.spawning,
			Policy:                 h.policy,
		}
	}
	return ClientState{
		Client:                 h.r.Client(),
		HubEnabled:             h.r.Enabled(),
		WaitEnabled:            h.r.Enabled() || h.peers || h.spawning,
		PeerMessagingEnabled:   h.peers,
		SessionSpawningEnabled: h.spawning,
		Closing:                h.closing,
		WatchSignal:            h.r.WatchSignal(),
		Policy:                 h.policy,
	}
}
func (h *fakeHost) InlineDelegate(context.Context) bool { return false }
func (h *fakeHost) ConfigureWatch(ctx context.Context, a map[string]any) (any, error) {
	return h.watchFn(ctx, a)
}
func (h *fakeHost) ActiveProvenance() *provenance.Causal {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.prov
}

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
		r, client := NewRuntime(true), &fakeClient{}
		host := &fakeHost{r: &r}
		sig, gotCh := r.WatchSignal(), make(chan Client, 1)
		go func() { gotCh <- r.WaitForClient(t.Context(), time.Second, host) }()
		synctest.Wait()
		host.mu.Lock()
		r.SetClientLocked(client)
		host.mu.Unlock()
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
	if disabled.WaitForClient(t.Context(), time.Second, &fakeHost{r: &disabled}) != nil {
		t.Fatal("disabled host returned client")
	}
	enabled := NewRuntime(true)
	if enabled.WaitForClient(t.Context(), time.Second, &fakeHost{r: &enabled, closing: true}) != nil {
		t.Fatal("closing host returned client")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if enabled.WaitForClient(ctx, time.Second, &fakeHost{r: &enabled}) != nil {
		t.Fatal("canceled ctx returned client")
	}
}

func TestRuntimeWatchInstallCancelLifecycle(t *testing.T) {
	t.Parallel()
	r := NewRuntime(true)
	host := &fakeHost{r: &r}
	present := map[string]bool{"w1": true, "w2": true}
	var canceled []string
	installed := 0
	install := func(id, tag string) ([]context.CancelFunc, bool) {
		host.mu.Lock()
		defer host.mu.Unlock()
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
	host.mu.Lock()
	r.CancelAllWatchesLocked()
	host.mu.Unlock()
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
	r := NewRuntime(true)
	host := &fakeHost{
		r:       &r,
		watchFn: func(context.Context, map[string]any) (any, error) { return map[string]any{"watch_id": "w-1"}, nil },
	}
	in := ComposeInput{
		Registry:       reg,
		CoreTools:      map[string]bool{"job_list": true, "job_stop": true},
		ProfileDefs:    []llm.ToolDefinition{{Name: "job_list"}, {Name: "job_stop"}},
		ResultToolName: tool.DefaultResultToolName,
		EventKindNames: []string{"exit"},
	}
	host.mu.Lock()
	r.SetClientLocked(client)
	managerOnly := r.Compose(host, in)
	host.mu.Unlock()
	if !r.Enabled() || r.Client() != client || !r.HasOrdinary("job_list") || !managerOnly["session_control"] || !managerOnly[ScheduleToolName] || managerOnly["job_list"] {
		t.Fatalf("unexpected state: enabled=%v managerOnly=%v", r.Enabled(), managerOnly)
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
	host.mu.Lock()
	r.SetEnabled(false)
	managerOnly = r.Compose(host, in)
	host.mu.Unlock()
	if managerOnly != nil || reg.Get(ScheduleToolName) != nil || reg.Get("session_control") != nil {
		t.Fatalf("disable left state: managerOnly=%v schedule=%v control=%v", managerOnly, reg.Get(ScheduleToolName), reg.Get("session_control"))
	}
}

type peerTestClient struct {
	peers     []appwire.SessionPeer
	peerReqs  []appwire.SessionPeersRequest
	messages  []appwire.SessionMessageRequest
	sendErrs  []error
	spawns    []appwire.SessionSpawnRequest
	spawnErrs []error
	create    *appwire.ThreadStartResponse
	nilCreate bool
}

func (*peerTestClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}
func (*peerTestClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidRequest("unexpected watch")
}
func (c *peerTestClient) Invoke(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if req.Message != nil {
		c.messages = append(c.messages, *req.Message)
		if n := len(c.messages); n <= len(c.sendErrs) {
			return appwire.SessionOperationResponse{}, c.sendErrs[n-1]
		}
		return appwire.SessionOperationResponse{Message: &appwire.SessionMessageResponse{Delivery: appwire.SessionMessageWoken, MessageID: req.Message.ClientMutationID}}, nil
	}
	if req.Peers != nil {
		c.peerReqs = append(c.peerReqs, *req.Peers)
		if c.peers != nil {
			return appwire.SessionOperationResponse{Peers: &appwire.SessionPeersResponse{Peers: c.peers}}, nil
		}
		return appwire.SessionOperationResponse{Peers: &appwire.SessionPeersResponse{
			Peers:      []appwire.SessionPeer{{Ref: "local:other", Name: "Other"}},
			NextCursor: "next",
		}}, nil
	}
	if req.Spawn != nil {
		c.spawns = append(c.spawns, *req.Spawn)
		if n := len(c.spawns); n <= len(c.spawnErrs) && c.spawnErrs[n-1] != nil {
			return appwire.SessionOperationResponse{}, c.spawnErrs[n-1]
		}
		if c.nilCreate {
			return appwire.SessionOperationResponse{}, nil
		}
		create := c.create
		if create == nil {
			create = &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{
				Ref: "local:new-session", InstanceID: "new-instance",
			}}}
		}
		return appwire.SessionOperationResponse{Create: create}, nil
	}
	return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected operation")
}

func newPeerTestRuntime(client Client, peers, spawning bool) (*Runtime, *fakeHost) {
	r := NewRuntime(false)
	if client != nil {
		r.SetClientLocked(client)
	}
	return &r, &fakeHost{r: &r, peers: peers, spawning: spawning}
}

func TestListPeersValidationAndBounds(t *testing.T) {
	t.Parallel()
	const listMaxChars = 20_000
	t.Run("reaches hub and rejects filters", func(t *testing.T) {
		t.Parallel()
		client := &peerTestClient{}
		r, host := newPeerTestRuntime(client, true, false)
		out, err := r.ListPeers(t.Context(), host, map[string]any{"peers": map[string]any{"search": "scroll", "cursor": "c1"}}, listMaxChars)
		if err != nil {
			t.Fatalf("ListPeers: %v", err)
		}
		if len(client.peerReqs) != 1 || client.peerReqs[0].Search != "scroll" || client.peerReqs[0].Cursor != "c1" {
			t.Fatalf("hub requests = %+v", client.peerReqs)
		}
		var got appwire.SessionPeersResponse
		if err := json.Unmarshal([]byte(out.(string)), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Peers) != 1 || got.Peers[0].Ref != "local:other" || got.NextCursor != "next" {
			t.Fatalf("result = %+v", got)
		}
		if _, err := r.ListPeers(t.Context(), host, map[string]any{"peers": map[string]any{}, "status": []string{"running"}}, listMaxChars); err == nil {
			t.Fatal("peers combined with an ordinary filter was accepted")
		}
	})
	t.Run("waits for hub binding", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r, host := newPeerTestRuntime(nil, true, false)
			done := make(chan error, 1)
			go func() {
				_, err := r.ListPeers(t.Context(), host, map[string]any{"peers": map[string]any{}}, listMaxChars)
				done <- err
			}()
			synctest.Wait()
			host.mu.Lock()
			r.SetClientLocked(&peerTestClient{})
			host.mu.Unlock()
			if err := <-done; err != nil {
				t.Fatalf("ListPeers before binding: %v", err)
			}
		})
	})
	t.Run("largest page is not cut", func(t *testing.T) {
		t.Parallel()
		client := &peerTestClient{}
		for range 25 {
			client.peers = append(client.peers, appwire.SessionPeer{Ref: "local:other", Name: "Other", Status: "idle", Whiteboard: strings.Repeat("w", 570)})
		}
		r, host := newPeerTestRuntime(client, true, false)
		out, err := r.ListPeers(t.Context(), host, map[string]any{"peers": map[string]any{}}, listMaxChars)
		if err != nil {
			t.Fatalf("ListPeers: %v", err)
		}
		var got appwire.SessionPeersResponse
		if err := json.Unmarshal([]byte(out.(string)), &got); err != nil {
			t.Fatalf("a page within the limit was cut: %v", err)
		}
		if len(got.Peers) != len(client.peers) {
			t.Fatalf("peers = %d, want %d", len(got.Peers), len(client.peers))
		}
	})
}

func TestSendToPeerTargetsAndRetryID(t *testing.T) {
	t.Parallel()
	retried := identifier.MustNewClientMutationID()
	for _, tc := range []struct {
		name     string
		args     map[string]any
		wantText string
		wantID   string
	}{
		{"first send", map[string]any{"to": "project", "content": "hello"}, "hello", ""},
		{"retry", map[string]any{"to": "project", "retryMessageId": retried}, "", retried},
		{"retry with text", map[string]any{"to": "project", "retryMessageId": retried, "content": "again"}, "again", retried},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &peerTestClient{}
			r, host := newPeerTestRuntime(client, true, false)
			if _, err := r.SendToPeer(t.Context(), host, tc.args); err != nil {
				t.Fatalf("SendToPeer: %v", err)
			}
			if len(client.messages) != 1 {
				t.Fatalf("messages = %+v", client.messages)
			}
			got := client.messages[0]
			if !got.ToProject || got.Ref != "" || got.Text != tc.wantText {
				t.Fatalf("message = %+v, want project send with text %q", got, tc.wantText)
			}
			if tc.wantID == "" && got.ClientMutationID == "" {
				t.Fatalf("message = %+v, want fresh message ID", got)
			} else if tc.wantID != "" && got.ClientMutationID != tc.wantID {
				t.Fatalf("message ID = %q, want %q", got.ClientMutationID, tc.wantID)
			}
		})
	}
	t.Run("rejects malformed retry ID and accepts valid retry", func(t *testing.T) {
		t.Parallel()
		client := &peerTestClient{}
		r, host := newPeerTestRuntime(client, true, false)
		if _, err := r.SendToPeer(t.Context(), host, map[string]any{"to": "local:other", "content": "hello", "retryMessageId": "made-up"}); err == nil {
			t.Fatal("malformed retryMessageId accepted")
		}
		if len(client.messages) != 0 {
			t.Fatalf("malformed retry sent %+v", client.messages)
		}
		if _, err := r.SendToPeer(t.Context(), host, map[string]any{"to": "local:other", "retryMessageId": retried}); err != nil {
			t.Fatalf("valid retry failed: %v", err)
		}
		if len(client.messages) != 1 || client.messages[0].ClientMutationID != retried {
			t.Fatalf("messages = %+v, want one send with ID %q", client.messages, retried)
		}
	})
}

func retryErrorFixtures() (lost, unknown, blocked error) {
	lost = appwire.Unavailable("runtime binding disconnected")
	unknown = appwire.WireError{Code: appwire.CodeInternalError, Message: "daemon answer lost", Data: map[string]any{
		"mutationOutcome": string(appwire.MutationOutcomeUnknown),
	}}
	blocked = appwire.WireError{Code: appwire.CodeUnavailable, Message: "resume failed", Data: map[string]any{
		"mutationOutcome": string(appwire.MutationOutcomeUnknown), "retryDisposition": string(appwire.RetryDispositionBlocked),
	}}
	return lost, unknown, blocked
}

func TestSendToPeerRetryOutcomes(t *testing.T) {
	t.Parallel()
	lost, unknown, blocked := retryErrorFixtures()
	for name, tc := range map[string]struct {
		errs    []error
		sends   int
		wantErr bool
	}{
		"recovered":  {[]error{lost}, 2, false},
		"unknown":    {[]error{unknown}, 2, false},
		"blocked":    {[]error{blocked}, 1, true},
		"still lost": {[]error{lost, lost}, 2, true},
		"refused":    {[]error{appwire.InvalidRequest("archived").NotAccepted("m")}, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client := &peerTestClient{sendErrs: tc.errs}
				r, host := newPeerTestRuntime(client, true, false)
				_, err := r.SendToPeer(t.Context(), host, map[string]any{"to": "local:other", "content": "hello"})
				if (err != nil) != tc.wantErr || len(client.messages) != tc.sends {
					t.Fatalf("err=%v after %d sends, wantErr=%v sends=%d", err, len(client.messages), tc.wantErr, tc.sends)
				}
				if first, last := client.messages[0], client.messages[len(client.messages)-1]; first.ClientMutationID != last.ClientMutationID {
					t.Fatalf("retry changed message ID from %q to %q", first.ClientMutationID, last.ClientMutationID)
				}
			})
		})
	}
	t.Run("retry refusal stays uncertain and preserves both errors and ID", func(t *testing.T) {
		t.Parallel()
		for name, refusal := range map[string]error{
			"no route": appwire.Unavailable("no such hub is connected").NotAccepted("m"),
			"archived": appwire.InvalidRequest("archived").NotAccepted("m"),
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					firstErr := appwire.Unavailable("bridge closed")
					client := &peerTestClient{sendErrs: []error{firstErr, refusal}}
					r, host := newPeerTestRuntime(client, true, false)
					_, err := r.SendToPeer(t.Context(), host, map[string]any{"to": "alpha:other", "content": "hello"})
					id := client.messages[0].ClientMutationID
					if err == nil || DefiniteRefusal(err) || len(client.messages) != 2 ||
						!strings.Contains(err.Error(), refusal.Error()) || !strings.Contains(err.Error(), firstErr.Error()) || !strings.Contains(err.Error(), id) {
						t.Fatalf("err=%q sends=%d id=%q, want uncertain error preserving both errors and ID", err, len(client.messages), id)
					}
				})
			})
		}
	})
	t.Run("still lost names the message ID", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			firstErr := appwire.Unavailable("bridge closed")
			client := &peerTestClient{sendErrs: []error{firstErr, firstErr}}
			r, host := newPeerTestRuntime(client, true, false)
			_, err := r.SendToPeer(t.Context(), host, map[string]any{"to": "local:other", "content": "hello"})
			if err == nil || len(client.messages) != 2 || !strings.Contains(err.Error(), client.messages[0].ClientMutationID) {
				t.Fatalf("err=%v messages=%+v, want message ID in error", err, client.messages)
			}
		})
	})
	t.Run("unannotated error treated as unknown", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			unmarked := appwire.WireError{Code: appwire.CodeInternalError, Message: "daemon answer lost"}
			client := &peerTestClient{sendErrs: []error{unmarked, unmarked}}
			r, host := newPeerTestRuntime(client, true, false)
			_, err := r.SendToPeer(t.Context(), host, map[string]any{"to": "local:other", "content": "hello"})
			if len(client.messages) != 2 || err == nil || MessageRefused(err) {
				t.Fatalf("err=%v sends=%d, want unknown error after 2 sends", err, len(client.messages))
			}
		})
	})
}

func TestStartSessionRetriesAndIdentityValidation(t *testing.T) {
	t.Parallel()
	const toolName = "start_session"
	lost, unknown, blocked := retryErrorFixtures()
	for name, tc := range map[string]struct {
		errs        []error
		wantCalls   int
		wantSuccess bool
	}{
		"recovered":  {[]error{lost}, 2, true},
		"unknown":    {[]error{unknown}, 2, true},
		"blocked":    {[]error{blocked}, 1, false},
		"still lost": {[]error{lost, lost}, 2, false},
		"definite":   {[]error{appwire.InvalidRequest("this session cannot start sessions")}, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client := &peerTestClient{spawnErrs: tc.errs}
				r, host := newPeerTestRuntime(client, false, true)
				got, err := r.StartSession(t.Context(), host, toolName, map[string]any{"task": "do the work"})
				if (err == nil) != tc.wantSuccess || len(client.spawns) != tc.wantCalls {
					t.Fatalf("err=%v calls=%d, wantSuccess=%v calls=%d", err, len(client.spawns), tc.wantSuccess, tc.wantCalls)
				}
				for _, spawn := range client.spawns {
					if spawn.ClientMutationID == "" || spawn.ClientMutationID != client.spawns[0].ClientMutationID {
						t.Fatalf("retry changed mutation id: %+v", client.spawns)
					}
				}
				if tc.wantSuccess && !strings.Contains(got.(string), "(session:local:new-session)") {
					t.Fatalf("result = %v, want canonical link", got)
				}
			})
		})
	}
	t.Run("retry refusal stays uncertain", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			client := &peerTestClient{spawnErrs: []error{appwire.Unavailable("bridge closed"), appwire.InvalidRequest("archived").NotAccepted("m")}}
			r, host := newPeerTestRuntime(client, false, true)
			_, err := r.StartSession(t.Context(), host, toolName, map[string]any{"task": "work"})
			if err == nil || DefiniteRefusal(err) || len(client.spawns) != 2 || client.spawns[0].ClientMutationID != client.spawns[1].ClientMutationID {
				t.Fatalf("err=%v spawns=%+v", err, client.spawns)
			}
		})
	})
	t.Run("surfaces partial spawn without retrying", func(t *testing.T) {
		t.Parallel()
		const createdRef = "local:partial-child"
		partial := appwire.InvalidRequest("session started but initial turn failed").
			WithThreadStartPartial(createdRef, "partial-instance")
		client := &peerTestClient{spawnErrs: []error{partial}}
		r, host := newPeerTestRuntime(client, false, true)
		_, err := r.StartSession(t.Context(), host, toolName, map[string]any{"task": "work"})
		if err == nil || len(client.spawns) != 1 {
			t.Fatalf("err=%v spawns=%d, want partial error without retry", err, len(client.spawns))
		}
		if _, target, opened := strings.Cut(err.Error(), "(session:"); !opened || !strings.HasPrefix(target, createdRef+")") {
			t.Fatalf("partial start error = %q, want link to %s", err, createdRef)
		}
		if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != partial.Code {
			t.Fatalf("partial start error lost wire classification: %v", err)
		}
	})
	t.Run("rejects missing response identity", func(t *testing.T) {
		t.Parallel()
		for name, client := range map[string]*peerTestClient{
			"no create": {nilCreate: true},
			"empty ref": {create: &appwire.ThreadStartResponse{}},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r, host := newPeerTestRuntime(client, false, true)
				if _, err := r.StartSession(t.Context(), host, toolName, map[string]any{"task": "work"}); err == nil || len(client.spawns) != 1 {
					t.Fatalf("expected error after 1 spawn, got %+v", client.spawns)
				}
			})
		}
	})
	t.Run("waits for first turn hub binding", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r, host := newPeerTestRuntime(nil, false, true)
			client := &peerTestClient{}
			done := make(chan error, 1)
			go func() {
				_, err := r.StartSession(t.Context(), host, toolName, map[string]any{"task": "wait for binding"})
				done <- err
			}()
			synctest.Wait()
			host.mu.Lock()
			r.SetClientLocked(client)
			host.mu.Unlock()
			if err := <-done; err != nil || len(client.spawns) != 1 {
				t.Fatalf("err=%v spawns=%d", err, len(client.spawns))
			}
		})
	})
	t.Run("validates canonical link", func(t *testing.T) {
		t.Parallel()
		if CanonicalSessionLink("local:child") != "(session:local:child)" || CanonicalSessionLink("not-a-ref") != "" || CanonicalSessionLink("") != "" {
			t.Fatal("CanonicalSessionLink mismatch")
		}
	})
}
