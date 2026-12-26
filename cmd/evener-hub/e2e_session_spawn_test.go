package hub

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// The hub, daemons and session operations are real; only the model boundary is
// scripted. Each session's spawning permission comes from its own launch: an
// explicit per-launch override wins over the hub's current global default.
func TestE2E_AgentStartsIndependentSessionsWithPermission(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	const (
		defaultOpening    = "EVENER-SPAWN-DEFAULT-OPENING-7Q"
		overrideOpening   = "EVENER-SPAWN-OVERRIDE-OPENING-7Q"
		overrideChildTask = "EVENER-SPAWN-OVERRIDE-CHILD-TASK-7Q"
		globalOpening     = "EVENER-SPAWN-GLOBAL-OPENING-7Q"
		globalChildTask   = "EVENER-SPAWN-GLOBAL-CHILD-TASK-7Q"
		grandchildTask    = "EVENER-SPAWN-GRANDCHILD-TASK-7Q"
		offOpening        = "EVENER-SPAWN-OFF-OPENING-7Q"
	)

	next := func() *fakellm.Call {
		t.Helper()
		call, err := provider.Next(ctx.Done())
		if err != nil {
			t.Fatalf("waiting for scripted provider request: %v", err)
		}
		return call
	}
	known := map[string]bool{}

	// No global default and no override: the tool is not advertised.
	defaultSession := startSpawnSession(ctx, t, client, stack, defaultOpening, nil)
	known[defaultSession.Ref] = true
	defaultCall := next()
	if !defaultCall.Contains(defaultOpening) {
		t.Fatalf("default session first request does not carry opening: %v", defaultCall.Texts())
	}
	requireNoStartSessionTool(t, defaultCall, "default session")
	requireNoManagerTools(t, defaultCall, "default session")
	assertSpawnPermission(t, awaitSpawnThread(ctx, t, client, defaultSession.Ref, defaultSession.InstanceID), false)
	defaultCall.RespondToolCall("communicate", communicateArgs("default spawning unavailable"))

	// Per-launch On under a default-off hub: the parent can start a child, and
	// the child resolves the hub's default at its own startup, so it cannot spawn.
	enabled := true
	overrideParent := startSpawnSession(ctx, t, client, stack, overrideOpening, &enabled)
	known[overrideParent.Ref] = true
	overrideCall := next()
	if !overrideCall.Contains(overrideOpening) {
		t.Fatalf("override-On session first request does not carry opening: %v", overrideCall.Texts())
	}
	requireStartSessionTool(t, overrideCall, "override-On session")
	requireNoManagerTools(t, overrideCall, "override-On session")
	assertSpawnPermission(t, awaitSpawnThread(ctx, t, client, overrideParent.Ref, overrideParent.InstanceID), true)
	overrideCall.RespondToolCall("start_session", map[string]any{"task": overrideChildTask})
	var overrideChildCall *fakellm.Call
	var overrideChildRef string
	for overrideChildCall == nil || overrideChildRef == "" {
		call := next()
		switch {
		case call.Contains(overrideOpening):
			overrideChildRef = childRefFromSpawnResult(t, latestToolContent(call), known)
			known[overrideChildRef] = true
			registerSpawnShutdown(t, client, overrideChildRef)
			childState := awaitSpawnThread(ctx, t, client, overrideChildRef, "")
			assertSpawnedSessionIndependent(t, childState, overrideParent.Ref)
			assertSpawnPermission(t, childState, false)
			call.RespondToolCall("communicate", communicateArgs("override child started"))
		case call.Contains(overrideChildTask):
			if overrideChildCall != nil {
				t.Fatalf("duplicate model request for override child: %v", call.Texts())
			}
			overrideChildCall = call
		default:
			t.Fatalf("unexpected provider request while starting override child: %v", call.Texts())
		}
	}
	requireNoStartSessionTool(t, overrideChildCall, "override-On child")
	requireNoManagerTools(t, overrideChildCall, "override-On child")
	overrideChildCall.RespondToolCall("communicate", communicateArgs("override child task delivered"))

	// Raise the global default on the running hub. New launches read the file,
	// while an already-started session keeps its startup permission.
	globalOn := true
	resolved, err := clientRequest[spawnLaunchResolved](ctx, client, appwire.MethodEvenerLaunchSetLayer, spawnLaunchSetLayerParams{
		CWD: stack.workDir, Layer: "global", Config: spawnLaunchOverrides{SessionSpawning: &globalOn},
	})
	if err != nil {
		t.Fatalf("set global session_spawning: %v", err)
	}
	if resolved.Effective.SessionSpawning == nil || !*resolved.Effective.SessionSpawning {
		t.Fatalf("global launch.toml session_spawning did not resolve true: %+v", resolved)
	}
	assertSpawnPermission(t, awaitSpawnThread(ctx, t, client, defaultSession.Ref, defaultSession.InstanceID), false)

	// Global On: a new launch can start a child, and that child can start a
	// grandchild because it sees the same hub default at its own startup.
	globalParent := startSpawnSession(ctx, t, client, stack, globalOpening, nil)
	known[globalParent.Ref] = true
	globalParentCall := next()
	if !globalParentCall.Contains(globalOpening) {
		t.Fatalf("global-On session first request does not carry opening: %v", globalParentCall.Texts())
	}
	requireStartSessionTool(t, globalParentCall, "global-On session")
	requireNoManagerTools(t, globalParentCall, "global-On session")
	assertSpawnPermission(t, awaitSpawnThread(ctx, t, client, globalParent.Ref, globalParent.InstanceID), true)
	globalParentCall.RespondToolCall("start_session", map[string]any{"task": globalChildTask})
	var globalChildCall *fakellm.Call
	var globalChildRef string
	for globalChildCall == nil || globalChildRef == "" {
		call := next()
		switch {
		case call.Contains(globalOpening):
			globalChildRef = childRefFromSpawnResult(t, latestToolContent(call), known)
			known[globalChildRef] = true
			registerSpawnShutdown(t, client, globalChildRef)
			childState := awaitSpawnThread(ctx, t, client, globalChildRef, "")
			assertSpawnedSessionIndependent(t, childState, globalParent.Ref)
			assertSpawnPermission(t, childState, true)
			call.RespondToolCall("communicate", communicateArgs("global child started"))
		case call.Contains(globalChildTask):
			if globalChildCall != nil {
				t.Fatalf("duplicate model request for global child: %v", call.Texts())
			}
			globalChildCall = call
		default:
			t.Fatalf("unexpected provider request while starting global child: %v", call.Texts())
		}
	}
	requireStartSessionTool(t, globalChildCall, "global-On child")
	requireNoManagerTools(t, globalChildCall, "global-On child")
	globalChildCall.RespondToolCall("start_session", map[string]any{"task": grandchildTask})
	var grandchildCall *fakellm.Call
	var grandchildRef string
	for grandchildCall == nil || grandchildRef == "" {
		call := next()
		switch {
		case call.Contains(globalChildTask):
			grandchildRef = childRefFromSpawnResult(t, latestToolContent(call), known)
			known[grandchildRef] = true
			registerSpawnShutdown(t, client, grandchildRef)
			grandchildState := awaitSpawnThread(ctx, t, client, grandchildRef, "")
			assertSpawnedSessionIndependent(t, grandchildState, globalChildRef)
			assertSpawnPermission(t, grandchildState, true)
			call.RespondToolCall("communicate", communicateArgs("grandchild started"))
		case call.Contains(grandchildTask):
			if grandchildCall != nil {
				t.Fatalf("duplicate model request for grandchild: %v", call.Texts())
			}
			grandchildCall = call
		default:
			t.Fatalf("unexpected provider request while starting grandchild: %v", call.Texts())
		}
	}
	requireNoManagerTools(t, grandchildCall, "global-On grandchild")
	grandchildCall.RespondToolCall("communicate", communicateArgs("grandchild task delivered"))

	// Per-launch Off under a global-On hub disables spawning for that session.
	disabled := false
	offSession := startSpawnSession(ctx, t, client, stack, offOpening, &disabled)
	known[offSession.Ref] = true
	offCall := next()
	if !offCall.Contains(offOpening) {
		t.Fatalf("override-Off session first request does not carry opening: %v", offCall.Texts())
	}
	requireNoStartSessionTool(t, offCall, "override-Off session")
	requireNoManagerTools(t, offCall, "override-Off session")
	assertSpawnPermission(t, awaitSpawnThread(ctx, t, client, offSession.Ref, offSession.InstanceID), false)
	offCall.RespondToolCall("communicate", communicateArgs("override spawning disabled"))
}

type spawnLaunchOverrides struct {
	Sandbox         string `json:"sandbox,omitempty"`
	SessionSpawning *bool  `json:"sessionSpawning,omitempty"`
}

type spawnThreadStartParams struct {
	Harness         string                `json:"harness,omitempty"`
	CWD             string                `json:"cwd"`
	Model           string                `json:"model"`
	LaunchOverrides *spawnLaunchOverrides `json:"launchOverrides,omitempty"`
}

type spawnThreadEvener struct {
	Ref             string `json:"ref"`
	InstanceID      string `json:"instanceId"`
	Manager         bool   `json:"manager"`
	Kind            string `json:"kind"`
	ParentRef       string `json:"parentRef"`
	SessionSpawning bool   `json:"sessionSpawning"`
}

type spawnThreadSnapshot struct {
	Evener spawnThreadEvener `json:"evener"`
}

type spawnThreadStartResponse struct {
	Thread spawnThreadSnapshot `json:"thread"`
}

type spawnThreadReadResponse struct {
	Thread spawnThreadSnapshot `json:"thread"`
}

type spawnLaunchSetLayerParams struct {
	CWD    string               `json:"cwd"`
	Layer  string               `json:"layer"`
	Config spawnLaunchOverrides `json:"config"`
}

type spawnLaunchResolved struct {
	Effective spawnLaunchOverrides `json:"effective"`
}

func startSpawnSession(ctx context.Context, t *testing.T, client *appwire.Client, stack hubStack, opening string, spawning *bool) spawnThreadEvener {
	t.Helper()
	started, err := clientRequest[spawnThreadStartResponse](ctx, client, appwire.MethodThreadStart, spawnThreadStartParams{
		Harness: "evener", CWD: stack.workDir, Model: stack.model,
		LaunchOverrides: &spawnLaunchOverrides{Sandbox: "off", SessionSpawning: spawning},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	evener := started.Thread.Evener
	if evener.Ref == "" || evener.InstanceID == "" {
		t.Fatalf("thread/start returned no live identity: %+v", evener)
	}
	registerSpawnShutdown(t, client, evener.Ref)
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, client, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: evener.Ref, ClientMutationID: newMutationID(t), ExpectedInstanceID: evener.InstanceID,
		Input: []appwire.InputItem{{Type: "text", Text: opening}},
	}); err != nil {
		t.Fatalf("turn/start %s: %v", evener.Ref, err)
	}
	return evener
}

func registerSpawnShutdown(t *testing.T, client *appwire.Client, ref string) {
	t.Helper()
	t.Cleanup(func() {
		shutdownCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("session shutdown %s: %v", ref, err)
		}
	})
}

func awaitSpawnThread(ctx context.Context, t *testing.T, client *appwire.Client, ref, instanceID string) spawnThreadEvener {
	t.Helper()
	var last spawnThreadEvener
	testwait.UntilSeen(t, "session "+ref+" snapshot", func() (bool, string) {
		read, err := clientRequest[spawnThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
		if err != nil {
			last = spawnThreadEvener{}
			return false, err.Error()
		}
		last = read.Thread.Evener
		done := last.Ref == ref && last.InstanceID != "" && (instanceID == "" || last.InstanceID == instanceID)
		return done, fmt.Sprintf("%+v", last)
	})
	return last
}

func assertSpawnPermission(t *testing.T, state spawnThreadEvener, want bool) {
	t.Helper()
	if state.SessionSpawning != want {
		t.Fatalf("session %s sessionSpawning = %v, want %v: %+v", state.Ref, state.SessionSpawning, want, state)
	}
}

func assertSpawnedSessionIndependent(t *testing.T, state spawnThreadEvener, parentRef string) {
	t.Helper()
	if state.Ref == "" || state.Ref == parentRef {
		t.Fatalf("spawned session ref = %q, parent ref = %q", state.Ref, parentRef)
	}
	if state.Manager {
		t.Fatalf("spawned session %s is a Manager: %+v", state.Ref, state)
	}
	if state.Kind == "subagent" || state.ParentRef != "" {
		t.Fatalf("spawned session %s is not an independent top-level session: %+v", state.Ref, state)
	}
}

func spawnToolFunction(call *fakellm.Call, name string) map[string]any {
	tools, _ := call.Body["tools"].([]any)
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if fn["name"] == name {
			return fn
		}
	}
	return nil
}

func spawnToolNames(call *fakellm.Call) []string {
	tools, _ := call.Body["tools"].([]any)
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if name, _ := fn["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func requireStartSessionTool(t *testing.T, call *fakellm.Call, label string) {
	t.Helper()
	fn := spawnToolFunction(call, "start_session")
	if fn == nil {
		t.Fatalf("%s did not advertise start_session; tools=%v", label, spawnToolNames(call))
	}
	params, _ := fn["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	if len(props) != 1 || props["task"] == nil {
		t.Fatalf("%s start_session properties = %v, want only task", label, props)
	}
	required, _ := params["required"].([]any)
	taskRequired := false
	for _, raw := range required {
		if raw == "task" {
			taskRequired = true
		}
	}
	if !taskRequired {
		t.Fatalf("%s start_session required = %v, want task", label, required)
	}
}

func requireNoStartSessionTool(t *testing.T, call *fakellm.Call, label string) {
	t.Helper()
	if managerRequestHasTool(call, "start_session") {
		t.Fatalf("%s advertised start_session", label)
	}
}

func requireNoManagerTools(t *testing.T, call *fakellm.Call, label string) {
	t.Helper()
	for _, name := range []string{"session_control", "schedule"} {
		if managerRequestHasTool(call, name) {
			t.Fatalf("%s advertised Manager tool %s; tools=%v", label, name, spawnToolNames(call))
		}
	}
}

func latestToolContent(call *fakellm.Call) string {
	messages, _ := call.Body["messages"].([]any)
	for i := len(messages) - 1; i >= 0; i-- {
		message, _ := messages[i].(map[string]any)
		if message["role"] != "tool" {
			continue
		}
		content, _ := message["content"].(string)
		return content
	}
	return ""
}

var canonicalSessionLinkPattern = regexp.MustCompile(`session:([A-Za-z0-9._~-]+:[A-Za-z0-9._~-]+)`)

func childRefFromSpawnResult(t *testing.T, result string, known map[string]bool) string {
	t.Helper()
	refs := map[string]bool{}
	for _, match := range canonicalSessionLinkPattern.FindAllStringSubmatch(result, -1) {
		ref := match[1]
		if _, err := appwire.ParseRef(ref); err != nil || known[ref] {
			continue
		}
		refs[ref] = true
	}
	if len(refs) != 1 {
		shown := result
		if len(shown) > 400 {
			shown = shown[:400] + "..."
		}
		t.Fatalf("start_session result has %d new canonical session links, want 1: %q", len(refs), shown)
	}
	for ref := range refs {
		return ref
	}
	return ""
}
