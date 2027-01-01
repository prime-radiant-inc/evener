package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// startSessionHubClient scripts only the hub boundary; everything below it is
// the real session, tool registry, and execution code.
type startSessionHubClient struct {
	spawns    []appwire.SessionSpawnRequest
	errs      []error
	create    *appwire.ThreadStartResponse
	nilCreate bool
}

func (*startSessionHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}

func (*startSessionHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidParams("unexpected watch")
}

func (c *startSessionHubClient) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if request.Spawn == nil {
		return appwire.SessionOperationResponse{}, appwire.InvalidParams("unexpected operation")
	}
	c.spawns = append(c.spawns, *request.Spawn)
	if n := len(c.spawns); n <= len(c.errs) && c.errs[n-1] != nil {
		return appwire.SessionOperationResponse{}, c.errs[n-1]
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

func newStartSessionTestSession(t *testing.T, change func(*SessionConfig)) *Session {
	t.Helper()
	cfg := minimalTestSessionConfig(t)
	cfg.SessionSpawning = true
	if change != nil {
		change(&cfg)
	}
	return newSession(t, withConfig(cfg))
}

func newStartSessionWithHub(t *testing.T, change func(*SessionConfig), hub *startSessionHubClient) *Session {
	t.Helper()
	root := newStartSessionTestSession(t, change)
	root.SetHubClient(hub)
	return root
}

func TestStartSessionOffersTaskOnlyAndReturnsCanonicalLink(t *testing.T) {
	t.Parallel()
	hub := &startSessionHubClient{create: &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{
		Ref: "local:child-session", InstanceID: "child-instance",
	}}}}
	root := newStartSessionWithHub(t, nil, hub)
	if root.cfg.Manager || root.peerMessagingEnabled() {
		t.Fatal("fixture must be a spawning-only root")
	}

	def, ok := findToolDef(root.ToolDefinitions(), startSessionToolName)
	if !ok {
		t.Fatal("start_session unavailable")
	}
	props, _ := def.Parameters["properties"].(map[string]any)
	if _, ok := props["task"]; !ok || len(props) != 1 {
		t.Fatalf("start_session properties = %v", props)
	}

	call := func(id, args string) tool.ExecResult {
		t.Helper()
		return root.reg.ExecuteCall(t.Context(), root.env, llm.ToolCallData{ID: id, Name: startSessionToolName, Arguments: json.RawMessage(args)})
	}
	first := call("start-1", `{"task":"build the thing"}`)
	if first.IsError {
		t.Fatalf("start_session failed: %s", first.Output)
	}
	if !strings.Contains(first.Output, "(session:local:child-session)") {
		t.Fatalf("start_session result = %q, want canonical session link", first.Output)
	}
	second := call("start-2", `{"task":"build another thing"}`)
	if second.IsError {
		t.Fatalf("second start_session failed: %s", second.Output)
	}
	if len(hub.spawns) != 2 {
		t.Fatalf("spawn calls = %d, want 2", len(hub.spawns))
	}
	if hub.spawns[0].Task != "build the thing" || hub.spawns[1].Task != "build another thing" {
		t.Fatalf("spawn tasks = %+v", hub.spawns)
	}
	if hub.spawns[0].ClientMutationID == "" || hub.spawns[1].ClientMutationID == "" {
		t.Fatalf("missing generated mutation ids: %+v", hub.spawns)
	}
	if hub.spawns[0].ClientMutationID == hub.spawns[1].ClientMutationID {
		t.Fatalf("separate calls reused mutation id %q", hub.spawns[0].ClientMutationID)
	}

	before := len(hub.spawns)
	for _, args := range []string{
		`{"task":"forged","client_mutation_id":"forged-id"}`,
		`{"task":"   "}`,
	} {
		if got := call("invalid-"+args, args); !got.IsError {
			t.Fatalf("invalid start_session args accepted: %s", args)
		}
	}
	if len(hub.spawns) != before {
		t.Fatalf("invalid calls reached hub: spawns = %+v", hub.spawns[before:])
	}
}

func TestStartSessionUsesOneStableKeyAcrossRetries(t *testing.T) {
	lost := appwire.Unavailable("runtime binding disconnected")
	unknown := appwire.WireError{Code: appwire.CodeInternalError, Message: "daemon answer lost", Data: map[string]any{
		"mutationOutcome": string(appwire.MutationOutcomeUnknown),
	}}
	blocked := appwire.WireError{Code: appwire.CodeUnavailable, Message: "resume failed", Data: map[string]any{
		"mutationOutcome": string(appwire.MutationOutcomeUnknown), "retryDisposition": string(appwire.RetryDispositionBlocked),
	}}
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
			synctest.Test(t, func(t *testing.T) {
				hub := &startSessionHubClient{errs: tc.errs}
				root := newStartSessionWithHub(t, nil, hub)
				got, err := root.startSession(t.Context(), map[string]any{"task": "do the work"})
				if (err == nil) != tc.wantSuccess {
					t.Fatalf("error = %v, want success %v", err, tc.wantSuccess)
				}
				if len(hub.spawns) != tc.wantCalls {
					t.Fatalf("spawn calls = %d, want %d", len(hub.spawns), tc.wantCalls)
				}
				for _, spawn := range hub.spawns {
					if spawn.ClientMutationID == "" || spawn.ClientMutationID != hub.spawns[0].ClientMutationID {
						t.Fatalf("retry changed mutation id: %+v", hub.spawns)
					}
				}
				if tc.wantSuccess && !strings.Contains(got.(string), "(session:local:new-session)") {
					t.Fatalf("result = %v, want canonical link", got)
				}
			})
		})
	}
}

func TestStartSessionStaysUncertainWhenRetryRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lost := appwire.Unavailable("bridge closed")
		hub := &startSessionHubClient{errs: []error{
			lost,
			appwire.InvalidRequest("archived").NotAccepted("m"),
		}}
		root := newStartSessionWithHub(t, nil, hub)
		_, err := root.startSession(t.Context(), map[string]any{"task": "work"})
		if err == nil || definiteRefusal(err) {
			t.Fatalf("err = %v, want an uncertain outcome", err)
		}
		if len(hub.spawns) != 2 || hub.spawns[0].ClientMutationID != hub.spawns[1].ClientMutationID {
			t.Fatalf("spawns = %+v", hub.spawns)
		}
	})
}

func TestStartSessionSurfacesPartialSpawnWithoutRetrying(t *testing.T) {
	t.Parallel()
	const createdRef = "local:partial-child"
	partial := appwire.InvalidRequest("session started but initial turn failed").
		WithThreadStartPartial(createdRef, "partial-instance")
	hub := &startSessionHubClient{errs: []error{partial}}
	root := newStartSessionWithHub(t, nil, hub)
	_, err := root.startSession(t.Context(), map[string]any{"task": "work"})
	if err == nil {
		t.Fatal("partial start returned success")
	}
	if len(hub.spawns) != 1 {
		t.Fatalf("partial start retried: spawns = %d", len(hub.spawns))
	}
	_, target, opened := strings.Cut(err.Error(), "(session:")
	ref, _, closed := strings.Cut(target, ")")
	if !opened || !closed || ref != createdRef {
		t.Fatalf("partial start error = %q, want link to %s", err, createdRef)
	}
	if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != partial.Code {
		t.Fatalf("partial start error lost its wire classification: %v", err)
	}
}

func TestStartSessionRejectsMissingResponseIdentity(t *testing.T) {
	t.Parallel()
	for name, hub := range map[string]*startSessionHubClient{
		"no create": {nilCreate: true},
		"empty ref": {create: &appwire.ThreadStartResponse{}},
	} {
		t.Run(name, func(t *testing.T) {
			root := newStartSessionWithHub(t, nil, hub)
			if _, err := root.startSession(t.Context(), map[string]any{"task": "work"}); err == nil {
				t.Fatal("missing authoritative identity was accepted")
			}
			if len(hub.spawns) != 1 {
				t.Fatalf("spawn calls = %d, want 1", len(hub.spawns))
			}
		})
	}
}

func TestStartSessionWaitsForFirstTurnHubBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := newStartSessionTestSession(t, nil)
		hub := &startSessionHubClient{}
		done := make(chan tool.ExecResult, 1)
		go func() {
			done <- root.reg.ExecuteCall(t.Context(), root.env, llm.ToolCallData{
				ID: "start", Name: startSessionToolName, Arguments: json.RawMessage(`{"task":"wait for binding"}`),
			})
		}()
		synctest.Wait()
		root.SetHubClient(hub)
		if call := <-done; call.IsError {
			t.Fatalf("start_session before binding: %s", call.Output)
		}
		if len(hub.spawns) != 1 {
			t.Fatalf("spawn calls = %d, want 1", len(hub.spawns))
		}
	})
}

func requireStartSessionAccess(t *testing.T, root *Session, task string, want bool) {
	t.Helper()
	hub := &startSessionHubClient{}
	root.SetHubClient(hub)
	if _, got := findToolDef(root.ToolDefinitions(), startSessionToolName); got != want {
		t.Fatalf("advertised start_session = %v, want %v", got, want)
	}
	_, err := root.startSession(t.Context(), map[string]any{"task": task})
	if (err == nil) != want {
		t.Fatalf("execution error = %v, want success %v", err, want)
	}
	if want && len(hub.spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(hub.spawns))
	}
	if !want && len(hub.spawns) != 0 {
		t.Fatalf("unauthorized session reached hub: %+v", hub.spawns)
	}
}

func TestStartSessionToolRequiresSpawningGrantAndRoot(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*SessionConfig)
		want   bool
	}{
		"root spawning":  {nil, true},
		"root off":       {func(c *SessionConfig) { c.SessionSpawning = false }, false},
		"manager only":   {func(c *SessionConfig) { c.SessionSpawning = false; c.Manager = true }, false},
		"subagent":       {func(c *SessionConfig) { c.spawn.parentSessionID = "parent" }, false},
		"denied":         {func(c *SessionConfig) { c.spawn.deniedToolNames = []string{startSessionToolName} }, false},
		"allowlist miss": {func(c *SessionConfig) { c.spawn.allowedToolNames = []string{"communicate"} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := newStartSessionTestSession(t, tc.change)
			if got := root.reg.Get(startSessionToolName) != nil; got != tc.want {
				t.Fatalf("registry start_session = %v, want %v", got, tc.want)
			}
			requireStartSessionAccess(t, root, "work", tc.want)
		})
	}
}

func TestStartSessionDoesNotDependOnDelegationManagerOrPeers(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*SessionConfig){
		"spawning only":       nil,
		"manager also":        func(c *SessionConfig) { c.Manager = true },
		"peer messaging also": func(c *SessionConfig) { c.PeerMessaging = true },
		"delegation disabled": func(c *SessionConfig) { c.DisableSubagents = true },
	} {
		t.Run(name, func(t *testing.T) {
			root := newStartSessionTestSession(t, change)
			requireStartSessionAccess(t, root, "independent", true)
		})
	}
}

func TestStartSessionPromptSectionGatedByRootGrant(t *testing.T) {
	t.Parallel()
	root := newManagerPromptRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.SessionSpawning = true
	})
	if !strings.Contains(root.SystemPrompt(), startSessionToolName) {
		t.Fatal("spawning root prompt does not mention start_session")
	}
	withoutGrant := newManagerPromptRoot(t, newMessagingAdapter(), nil)
	if strings.Contains(withoutGrant.SystemPrompt(), startSessionToolName) {
		t.Fatal("non-spawning root prompt mentions start_session")
	}

	prepared, err := prepareSubagentRunForTest(root, "default", root.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare subagent: %v", err)
	}
	defer prepared.disposeUnadopted()
	if strings.Contains(prepared.sub.sess.SystemPrompt(), startSessionToolName) {
		t.Fatal("subagent prompt mentions start_session")
	}
}

func TestSpawningGrantClearedForForkAsideAndPromptInheritance(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	parent := newStartSessionTestSession(t, func(cfg *SessionConfig) {
		cfg.StateDir = stateDir
		cfg.ForceRealIO = true
		cfg.testOnly.minimalSystemPrompt = false
	})
	parent.appendTurn(schema.TurnUserInput, llm.User("fork me"))
	parentID := parent.ID()
	parent.Close()
	parentMeta := mustSessionMetaForTest(t, stateDir, parentID)
	if !parentMeta.Config.SessionSpawning || sessionHeader(t, stateDir, parentID).SystemPrompt == "" {
		t.Fatal("expected a saved spawning parent with a launch prompt")
	}

	forkID, err := ForkSession(stateDir, parentID, 1, "edited", "")
	if err != nil {
		t.Fatal(err)
	}
	asideID, err := AsideSessionWithConfig(stateDir, parentID, parentMeta.Config.Clone())
	if err != nil {
		t.Fatal(err)
	}
	for kind, id := range map[string]string{"fork": forkID, "aside": asideID} {
		if mustSessionMetaForTest(t, stateDir, id).Config.SessionSpawning {
			t.Errorf("%s inherited the spawning grant", kind)
		}
		if sessionHeader(t, stateDir, id).SystemPrompt != "" {
			t.Errorf("%s inherited the spawning parent's prompt", kind)
		}
	}
}

func TestSpawningGrantClearedForSubagentsAndDelegates(t *testing.T) {
	t.Parallel()
	root := newStartSessionTestSession(t, func(cfg *SessionConfig) {
		cfg.StateDir = t.TempDir()
		cfg.MaxSubagentDepth = 3
	})

	prepared, err := prepareSubagentRunForTest(root, "default", root.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare subagent: %v", err)
	}
	child := prepared.sub.sess
	if child.cfg.SessionSpawning {
		t.Fatal("subagent inherited the spawning grant")
	}
	if child.reg.Get(startSessionToolName) != nil {
		t.Fatal("subagent registered start_session")
	}
	prepared.disposeUnadopted()

	args := delegateArgs{Task: "delegate work", DelegationAllowance: new(0)}
	selection, err := root.selectSubagentModel(t.Context(), args.Model, args.AgentType)
	if err != nil {
		t.Fatal(err)
	}
	ceiling, _ := root.delegateEffectiveToolNameCeiling(t.Context(), selection, args, "")
	descriptor, _, err := (delegateRuntime{owner: root}).describe(t.Context(), args, args.Task, "", nil, selection, ceiling)
	if err != nil {
		t.Fatalf("describe delegate: %v", err)
	}
	if descriptor.Config.SessionSpawning {
		t.Fatal("delegate descriptor inherited the spawning grant")
	}
	if descriptor.Config.Manager {
		t.Fatal("delegate descriptor inherited the Manager role")
	}
}
