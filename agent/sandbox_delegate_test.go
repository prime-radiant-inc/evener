package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

func execDelegateForContract(t *testing.T, s *Session, args map[string]any) tool.ExecResult {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal delegate args: %v", err)
	}
	return s.execTool(context.Background(), llm.ToolCallData{
		ID:        "delegate-sandbox-contract",
		Name:      "delegate",
		Arguments: encoded,
	}, "")
}

func requireDelegateSandboxExecError(t *testing.T, result tool.ExecResult, invalidParameters []string) {
	t.Helper()
	if !result.IsError {
		t.Fatalf("delegate exec result IsError = false; result = %#v", result)
	}
	if !result.PrevalOnly {
		t.Fatalf("delegate exec result PrevalOnly = false; result = %#v", result)
	}
	requireDelegateSandboxRequestError(t, result.Err, invalidParameters)
}

func requireNoDelegatePreRepairState(t *testing.T, s *Session) {
	t.Helper()
	requireNoDelegateLaunch(t, s)

	c := s.delegateController
	c.mu.Lock()
	admissionCounts := map[string]int{
		"reservations":      len(c.reservations),
		"input_claims":      c.inputClaims.Len(),
		"steering_claims":   len(c.steeringClaims),
		"model_claims":      len(c.modelClaims),
		"settlement_claims": len(c.settlementClaims),
		"work":              len(c.work),
		"deliveries":        len(c.deliveries),
		"delivery_claims":   len(c.deliveryClaims),
		"quiet_claims":      len(c.quietClaims),
		"watch_enqueues":    len(c.watchEnqueues),
		"watch_deliveries":  len(c.watchDeliveries),
		"reclamations":      len(c.reclamations),
		"reclaiming":        len(c.reclaiming),
		"run_starts":        len(c.runStarts),
	}
	turnsInUse := c.turnsInUse
	drivesInUse := c.drivesInUse
	nextToken := c.nextToken
	worktreeRoot := c.worktreeRoot
	c.mu.Unlock()
	for name, count := range admissionCounts {
		if count != 0 {
			t.Errorf("delegate controller %s = %d, want 0", name, count)
		}
	}
	if turnsInUse != 0 || drivesInUse != 0 || nextToken != 0 {
		t.Errorf("delegate controller admission counters = {turns:%d drives:%d next_token:%d}, want zero", turnsInUse, drivesInUse, nextToken)
	}

	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("load durable delegate events: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("durable delegate events = %d, want 0", len(events))
	}

	if s.subagents != nil {
		s.subagents.mu.Lock()
		liveRuntimes := s.subagents.children.Len()
		reconstructions := s.subagents.children.PendingCount()
		s.subagents.mu.Unlock()
		if liveRuntimes != 0 || reconstructions != 0 {
			t.Errorf("subagent runtime state = {live:%d reconstructing:%d}, want zero", liveRuntimes, reconstructions)
		}
	}

	if worktreeRoot != "" {
		entries, err := os.ReadDir(worktreeRoot)
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("read delegate worktree root: %v", err)
		}
		if len(entries) != 0 {
			t.Errorf("delegate worktree entries = %d, want 0", len(entries))
		}
	}
}

func TestExecTool_UnsupportedHostRejectsExplicitSandboxControlsBeforeRepair(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		args              map[string]any
		invalidParameters []string
	}{
		{
			name:              "sandbox",
			args:              map[string]any{"sandbox": "read-only"},
			invalidParameters: []string{"sandbox"},
		},
		{
			name:              "sandbox with nonet suffix",
			args:              map[string]any{"sandbox": "read-only+nonet"},
			invalidParameters: []string{"sandbox"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			s := sbxDelegateSession(t, sbxNoBackendFacts(home))
			args := map[string]any{"prompt": "do work"}
			maps.Copy(args, tc.args)

			result := execDelegateForContract(t, s, args)
			requireDelegateSandboxExecError(t, result, tc.invalidParameters)
			requireNoDelegatePreRepairState(t, s)
		})
	}
}

func TestExecTool_UnsupportedHostPreservesBenignRepairWithSandboxControlsOmitted(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	s := sbxDelegateSession(t, sbxNoBackendFacts(home))
	result := execDelegateForContract(t, s, map[string]any{
		"prompt":              "do work",
		"unrelated_extra_arg": true,
	})
	if result.IsError {
		t.Fatalf("delegate exec with omitted controls and repairable extra arg failed: %#v", result)
	}
	var created delegateCreateResult
	if err := json.Unmarshal([]byte(result.FullOutput), &created); err != nil {
		t.Fatalf("decode delegate create result: %v", err)
	}
	if created.DelegateID == "" {
		t.Fatal("delegate create result omitted durable delegate ID")
	}
	if created.Sandbox != nil {
		t.Fatalf("omitted sandbox controls yielded sandbox report: %#v", created.Sandbox)
	}
}

func TestExecTool_SupportedHostPreservesExplicitSandboxControls(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		parentMode  sandbox.Mode
		parentNet   bool
		args        map[string]any
		wantMode    sandbox.Mode
		wantNetwork bool
	}{
		{
			name:        "sandbox base mode",
			parentMode:  sandbox.ModeOff,
			parentNet:   true,
			args:        map[string]any{"sandbox": "read-only"},
			wantMode:    sandbox.ModeReadOnly,
			wantNetwork: true,
		},
		{
			name:        "nonet suffix disables network",
			parentMode:  sandbox.ModeReadOnly,
			parentNet:   true,
			args:        map[string]any{"sandbox": "read-only+nonet"},
			wantMode:    sandbox.ModeReadOnly,
			wantNetwork: false,
		},
		{
			name:        "nonet suffix on write-capable mode",
			parentMode:  sandbox.ModeOff,
			parentNet:   true,
			args:        map[string]any{"sandbox": "workspace-write+nonet"},
			wantMode:    sandbox.ModeWorkspaceWrite,
			wantNetwork: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lane, home := t.TempDir(), t.TempDir()
			facts := sbxBwrapFacts(home)
			s := sbxDelegateSession(t, facts)
			if tc.parentMode != sandbox.ModeOff || !tc.parentNet {
				setParentSandboxForContractWithWriteBlocked(t, s, facts, lane, tc.parentMode, tc.parentNet, false)
				if err := registerDelegateTool(s.reg, s); err != nil {
					t.Fatalf("refresh delegate tool schema: %v", err)
				}
			}
			args := map[string]any{"prompt": "do work"}
			maps.Copy(args, tc.args)

			result := execDelegateForContract(t, s, args)
			if result.IsError {
				t.Fatalf("supported delegate sandbox request failed: %#v", result)
			}
			var created delegateCreateResult
			if err := json.Unmarshal([]byte(result.FullOutput), &created); err != nil {
				t.Fatalf("decode delegate create result: %v", err)
			}
			if created.Sandbox == nil {
				t.Fatal("supported sandbox request omitted sandbox report")
			}
			if created.Sandbox.Mode != tc.wantMode.String() || created.Sandbox.Network != tc.wantNetwork {
				t.Fatalf("sandbox result = %#v, want mode=%q network=%v", created.Sandbox, tc.wantMode, tc.wantNetwork)
			}
		})
	}
}

func TestDelegateCreateTool_UnsupportedSandboxReportsInvalidParameters(t *testing.T) {
	t.Parallel()
	_, home := sbxLane(t)
	s := sbxDelegateSession(t, sbxNoBackendFacts(home))

	_, err := delegateCreateTool(context.Background(), s, map[string]any{
		"prompt":      "do work",
		"sandbox":     "read-only",
		"sandbox_net": true,
	}, 8192)
	requireDelegateSandboxRequestError(t, err, []string{"sandbox", "sandbox_net"})
	var refusal *sandbox.RefusalError
	if !errors.As(err, &refusal) {
		t.Fatalf("error type = %T, want wrapped *sandbox.RefusalError", err)
	}
	if refusal.Mode != sandbox.ModeReadOnly || !refusal.Net {
		t.Fatalf("sandbox refusal = {Mode:%v Net:%v}, want {Mode:%v Net:true}", refusal.Mode, refusal.Net, sandbox.ModeReadOnly)
	}
	requireNoDelegateLaunch(t, s)
}

func requireNoDelegateLaunch(t *testing.T, s *Session) {
	t.Helper()
	c := s.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.durable) != 0 || len(c.live) != 0 || len(c.reservations) != 0 {
		t.Fatalf("delegate controller state after rejection = {durable:%d live:%d reservations:%d}, want all zero", len(c.durable), len(c.live), len(c.reservations))
	}
}

func requireDelegateSandboxRequestError(t *testing.T, err error, invalidParameters []string) {
	t.Helper()
	if err == nil {
		t.Fatal("sandbox request was accepted")
	}
	var requestErr *delegatebox.RequestError
	if !errors.As(err, &requestErr) {
		t.Fatalf("error type = %T, want *delegatebox.RequestError", err)
	}
	if requestErr.Class != delegatebox.InvalidRequest {
		t.Errorf("error class = %q, want %q", requestErr.Class, delegatebox.InvalidRequest)
	}
	if !reflect.DeepEqual(requestErr.InvalidParameters, invalidParameters) {
		t.Errorf("invalid parameters = %#v, want %#v", requestErr.InvalidParameters, invalidParameters)
	}
}

func delegateDefinitionParameters(t *testing.T, s *Session) map[string]any {
	t.Helper()
	s.rebuildToolDefsCache()
	for _, def := range s.ToolDefinitions() {
		if def.Name != "delegate" {
			continue
		}
		return def.Parameters
	}
	t.Fatal("delegate definition not found")
	return nil
}

// delegateDefinitionShape returns the delegate tool's parameter schema and its
// properties map from one tool-definition cache rebuild.
func delegateDefinitionShape(t *testing.T, s *Session) (map[string]any, map[string]any) {
	t.Helper()
	params := delegateDefinitionParameters(t, s)
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatalf("delegate properties = %T, want map[string]any", params["properties"])
	}
	return params, props
}

func compileToolParameters(t *testing.T, parameters map[string]any) *jsonschema.Schema {
	t.Helper()
	encoded, err := json.Marshal(parameters)
	if err != nil {
		t.Fatalf("marshal tool parameters: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	const resource = "mem://tool-parameters.json"
	if err := compiler.AddResource(resource, bytes.NewReader(encoded)); err != nil {
		t.Fatalf("add tool parameter schema: %v", err)
	}
	compiled, err := compiler.Compile(resource)
	if err != nil {
		t.Fatalf("compile tool parameter schema: %v", err)
	}
	return compiled
}

func requireDelegateSchemaValidation(t *testing.T, compiled *jsonschema.Schema, args map[string]any, wantValid bool) {
	t.Helper()
	// The advertised delegate schema lists the shared intent argument as
	// required (WithIntentParameterRequired at the advertise edge), so every
	// realistic model-shaped sample carries one; these tests assert the
	// sandbox controls, and injecting intent keeps a wantValid=false verdict
	// attributable to the sandbox reason under test rather than a missing
	// rationale.
	if _, ok := args["intent"]; !ok {
		args["intent"] = "Spawning a scoped delegate for the contract test"
	}
	err := compiled.Validate(args)
	if gotValid := err == nil; gotValid != wantValid {
		t.Fatalf("delegate schema valid = %v, want %v (error: %v)", gotValid, wantValid, err)
	}
}

func TestDelegateSchemaOmitsUnsupportedSandboxControls(t *testing.T) {
	t.Parallel()
	_, home := sbxLane(t)
	s := sbxDelegateSession(t, sbxNoBackendFacts(home))
	params, props := delegateDefinitionShape(t, s)
	if _, ok := props["sandbox"]; ok {
		t.Errorf("unsupported-host schema exposes %q", "sandbox")
	}
	compiled := compileToolParameters(t, params)
	requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work"}, true)
	requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox": "off"}, false)
	requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox_net": false}, false)
}

func TestDelegateSchemaHonorsParentConfinementAndNetwork(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		parentMode         sandbox.Mode
		parentNetwork      bool
		parentWriteBlocked bool
		wantSandboxEnum    []string
	}{
		{name: "off parent", parentMode: sandbox.ModeOff, parentNetwork: true, wantSandboxEnum: []string{"off", "read-only", "read-only+nonet", "workspace-write", "workspace-write+nonet", "restricted", "restricted+nonet"}},
		{name: "read-only parent", parentMode: sandbox.ModeReadOnly, parentNetwork: true, wantSandboxEnum: []string{"read-only", "read-only+nonet", "nonet"}},
		{name: "workspace-write parent", parentMode: sandbox.ModeWorkspaceWrite, parentNetwork: true, wantSandboxEnum: []string{"read-only", "read-only+nonet", "workspace-write", "workspace-write+nonet", "restricted", "restricted+nonet", "nonet"}},
		{name: "restricted parent", parentMode: sandbox.ModeRestricted, parentNetwork: true, wantSandboxEnum: []string{"restricted", "restricted+nonet", "nonet"}},
		{name: "write-blocked read-only parent", parentMode: sandbox.ModeReadOnly, parentNetwork: true, parentWriteBlocked: true, wantSandboxEnum: []string{"read-only", "read-only+nonet", "nonet"}},
		{name: "write-blocked restricted parent", parentMode: sandbox.ModeRestricted, parentNetwork: true, parentWriteBlocked: true, wantSandboxEnum: []string{"nonet"}},
		{name: "write-blocked workspace-write parent", parentMode: sandbox.ModeWorkspaceWrite, parentNetwork: true, parentWriteBlocked: true, wantSandboxEnum: []string{"read-only", "read-only+nonet", "nonet"}},
		{name: "network-off parent", parentMode: sandbox.ModeWorkspaceWrite, parentNetwork: false, wantSandboxEnum: []string{"read-only+nonet", "workspace-write+nonet", "restricted+nonet"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lane, facts := sbxBwrapDelegateLane(t)
			s := sbxDelegateSessionUnderParent(t, facts, lane, tc.parentMode, tc.parentNetwork, tc.parentWriteBlocked)
			params, props := delegateDefinitionShape(t, s)
			if len(tc.wantSandboxEnum) == 0 {
				if _, ok := props["sandbox"]; ok {
					t.Fatalf("sandbox property exposed for parent with no accepted explicit modes: %#v", props["sandbox"])
				}
				compiled := compileToolParameters(t, params)
				requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox": "restricted"}, false)
				requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox_net": false}, false)
				return
			}
			if _, ok := props["sandbox_net"]; ok {
				t.Fatalf("schema exposes a sandbox_net property; the combined enum replaced it: %#v", props["sandbox_net"])
			}
			if _, hasOneOf := params["oneOf"]; hasOneOf {
				t.Fatalf("schema carries a oneOf constraint; the combined enum replaced it: %#v", params["oneOf"])
			}
			sandboxSchema := props["sandbox"].(map[string]any)
			if got := sandboxSchema["enum"]; !reflect.DeepEqual(got, tc.wantSandboxEnum) {
				t.Fatalf("sandbox enum = %#v, want %#v", got, tc.wantSandboxEnum)
			}

			compiled := compileToolParameters(t, params)
			// Every advertised combined value is schema-valid; an off+nonet combo
			// (which the combined enum never lists) is schema-invalid, and a legacy
			// sandbox_net property is rejected by additionalProperties:false.
			for _, value := range tc.wantSandboxEnum {
				requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox": value}, true)
			}
			requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox": "off+nonet"}, false)
			requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox_net": false}, false)
		})
	}
}

func TestExecTool_WriteBlockedParentSchemaAndRuntimeContract(t *testing.T) {
	t.Parallel()
	lane, facts := sbxBwrapDelegateLane(t)
	s := sbxDelegateSessionUnderParent(t, facts, lane, sandbox.ModeRestricted, true, true)
	if err := registerDelegateTool(s.reg, s); err != nil {
		t.Fatalf("refresh delegate tool schema: %v", err)
	}

	params, props := delegateDefinitionShape(t, s)
	sandboxSchema, ok := props["sandbox"].(map[string]any)
	if !ok {
		t.Fatal("write-blocked restricted parent schema omitted the sandbox property that carries the net-only control")
	}
	if got := sandboxSchema["enum"]; !reflect.DeepEqual(got, []string{"nonet"}) {
		t.Fatalf("write-blocked restricted parent sandbox enum = %#v, want [\"nonet\"] (net-only tightening only)", got)
	}
	if _, ok := props["sandbox_net"]; ok {
		t.Fatal("write-blocked restricted parent schema exposes a sandbox_net property; the combined enum replaced it")
	}
	var wiredProps map[string]any
	for _, def := range s.profileWireToolDefs() {
		if def.Name != "delegate" {
			continue
		}
		wiredProps, _ = def.Parameters["properties"].(map[string]any)
		break
	}
	if wiredProps == nil {
		t.Fatal("provider wire definitions omitted delegate")
	}
	if _, ok := wiredProps["sandbox"]; !ok {
		t.Fatal("provider wire schema omitted the sandbox property that carries the net-only control")
	}
	if _, ok := wiredProps["sandbox_net"]; ok {
		t.Fatal("provider wire schema exposes a sandbox_net property; the combined enum replaced it")
	}
	compiled := compileToolParameters(t, params)
	requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox": "restricted"}, false)
	requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox_net": false}, false)
	requireDelegateSchemaValidation(t, compiled, map[string]any{"prompt": "do work", "sandbox": "nonet"}, true)

	// "restricted" is not in the advertised enum, so schema prevalidation rejects
	// it before the handler ever sees it: a PrevalOnly error with no delegate launch.
	restricted := execDelegateForContract(t, s, map[string]any{"prompt": "do work", "sandbox": "restricted"})
	if !restricted.IsError || !restricted.PrevalOnly {
		t.Fatalf("restricted exec result = %#v, want a prevalidation rejection (IsError=true, PrevalOnly=true)", restricted)
	}
	requireNoDelegatePreRepairState(t, s)

	netOnly := execDelegateForContract(t, s, map[string]any{"prompt": "do work", "sandbox": "nonet"})
	if netOnly.IsError {
		t.Fatalf("write-blocked parent net-only tightening failed: %#v", netOnly)
	}
	var created delegateCreateResult
	if err := json.Unmarshal([]byte(netOnly.FullOutput), &created); err != nil {
		t.Fatalf("decode net-only delegate result: %v", err)
	}
	if created.ChildSessionID == "" {
		t.Fatal("net-only delegate result omitted child session id")
	}
	child := s.getSub(created.ChildSessionID)
	if child == nil {
		t.Fatalf("net-only delegate %q is not resident", created.ChildSessionID)
	}
	local, ok := child.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok || local.Sandbox == nil || !local.Sandbox.Enforced() {
		t.Fatalf("net-only child sandbox = %#v, want enforced local sandbox", child.sess.currentEnv())
	}
	if local.Sandbox.Mode != sandbox.ModeRestricted || !local.Sandbox.WriteBlocked || local.Sandbox.Network {
		t.Fatalf("net-only child sandbox = mode:%s writeBlocked:%t network:%t, want restricted/write-blocked/network-off", local.Sandbox.Mode, local.Sandbox.WriteBlocked, local.Sandbox.Network)
	}
}

func setParentSandboxForContractWithWriteBlocked(t *testing.T, s *Session, facts sandbox.HostFacts, cwd string, mode sandbox.Mode, network, writeBlocked bool) {
	t.Helper()
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode, Network: &network}, facts, cwd)
	if err != nil {
		t.Fatalf("resolve parent sandbox: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &rp
	env.Sandbox.WriteBlocked = writeBlocked
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
}

// sbxDelegateSessionUnderParent builds a supported-host delegate session whose
// parent env resolves to the given sandbox policy.
func sbxDelegateSessionUnderParent(t *testing.T, facts sandbox.HostFacts, cwd string, mode sandbox.Mode, network, writeBlocked bool) *Session {
	t.Helper()
	s := sbxDelegateSession(t, facts)
	setParentSandboxForContractWithWriteBlocked(t, s, facts, cwd, mode, network, writeBlocked)
	return s
}

func TestDelegateCreateTool_RejectsAffectedSandboxCombinations(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		parentMode        sandbox.Mode
		parentNet         bool
		args              map[string]any
		invalidParameters []string
	}{
		{
			name:              "off with explicit network",
			parentMode:        sandbox.ModeOff,
			parentNet:         true,
			args:              map[string]any{"sandbox": "off", "sandbox_net": false},
			invalidParameters: []string{"sandbox", "sandbox_net"},
		},
		{
			name:              "looser mode than parent",
			parentMode:        sandbox.ModeRestricted,
			parentNet:         true,
			args:              map[string]any{"sandbox": "workspace-write"},
			invalidParameters: []string{"sandbox"},
		},
		{
			name:              "network escalation",
			parentMode:        sandbox.ModeWorkspaceWrite,
			parentNet:         false,
			args:              map[string]any{"sandbox": "restricted", "sandbox_net": true},
			invalidParameters: []string{"sandbox_net"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lane, home := sbxLane(t)
			s := sbxDelegateSessionUnderParent(t, sbxBwrapFacts(home), lane, tc.parentMode, tc.parentNet, false)
			args := map[string]any{"prompt": "do work"}
			maps.Copy(args, tc.args)
			_, err := delegateCreateTool(context.Background(), s, args, 8192)
			requireDelegateSandboxRequestError(t, err, tc.invalidParameters)
			requireNoDelegateLaunch(t, s)
		})
	}
}

func TestDelegateCreateTool_UnsupportedHostRejectsNetworkOnly(t *testing.T) {
	t.Parallel()
	_, home := sbxLane(t)
	s := sbxDelegateSession(t, sbxNoBackendFacts(home))
	_, err := delegateCreateTool(context.Background(), s, map[string]any{
		"prompt":  "do work",
		"sandbox": "nonet",
	}, 8192)
	requireDelegateSandboxRequestError(t, err, []string{"sandbox"})
	requireNoDelegateLaunch(t, s)
}

func newReadOnlyRoleFloorSession(t *testing.T, lane string, facts sandbox.HostFacts) (*Session, *fakeAdapter) {
	t.Helper()
	childAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return communicateWithDefaultOutput("done") })
	childClient := llm.NewClient()
	childClient.Register(childAdapter)
	registerTestSessionNamer(childClient)
	s := sbxDelegateSessionAt(t, facts, nil, lane, "role-floor-*", func() *llm.Client { return childClient })
	t.Cleanup(s.Close)
	s.plugins.agents["test:readonly-shell"] = plugin.Agent{
		Name:        "readonly-shell",
		Description: "structured read-only shell scope",
		Model:       "inherit",
		Tools:       []string{"read_file", "shell"},
		PluginName:  "test",
	}
	s.plugins.agents["test:filtered-mutator"] = plugin.Agent{
		Name:        "filtered-mutator",
		Description: "declares a root-only mutation tool unavailable to this leaf",
		Model:       "inherit",
		Tools:       []string{"read_file", "shell", "manage_worktree"},
		PluginName:  "test",
	}
	s.plugins.agents["test:effective-mutator"] = plugin.Agent{
		Name:        "effective-mutator",
		Description: "retains a registered workspace mutation tool",
		Model:       "inherit",
		Tools:       []string{"read_file", "write_file", "shell"},
		PluginName:  "test",
	}
	return s, childAdapter
}

func assertReadOnlyDelegateBackend(t *testing.T, child *Session, wantMode sandbox.Mode, wantWriteBlocked bool) {
	t.Helper()
	if child == nil {
		t.Fatal("delegate session is nil")
	}
	local, ok := child.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("delegate environment = %T, want local", child.currentEnv())
	}
	if local.Sandbox == nil || !local.Sandbox.Enforced() || local.Wrapper == nil {
		t.Fatalf("delegate boundary = sandbox:%+v wrapper:%v, want enforced kernel backend", local.Sandbox, local.Wrapper)
	}
	if local.Sandbox.Mode != wantMode || local.Sandbox.WriteBlocked != wantWriteBlocked {
		t.Fatalf("delegate sandbox = mode:%s writeBlocked:%t, want mode:%s writeBlocked:%t", local.Sandbox.Mode, local.Sandbox.WriteBlocked, wantMode, wantWriteBlocked)
	}
	if local.Sandbox.Backend == sandbox.BackendNone {
		t.Fatal("delegate sandbox selected no kernel backend")
	}
	if len(local.Sandbox.FileTool.WriteRoots) != 0 || len(local.Sandbox.Spawned.WriteRoots) != 0 {
		t.Fatalf("delegate retained persistent writes: file=%v spawned=%v", local.Sandbox.FileTool.WriteRoots, local.Sandbox.Spawned.WriteRoots)
	}
	if local.Wrapper.ScratchDir() == "" {
		t.Fatal("delegate kernel backend has no private writable scratch")
	}
}

func setWriteBlockedRestrictedParent(t *testing.T, parent *Session, facts sandbox.HostFacts, cwd string) {
	t.Helper()
	network := true
	resolved, err := sandbox.Resolve(sandbox.SandboxPolicy{
		Mode:         sandbox.ModeRestricted,
		WriteBlocked: true,
		Network:      &network,
	}, facts, cwd)
	if err != nil {
		t.Fatalf("resolve write-blocked parent: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &resolved
	parent.swapEnvAndRefresh(env, nil)
}

func TestCreateDelegate_ReadOnlyRoleSandboxRequestFloor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		mode    string
		allowed bool
	}{
		{name: "explicit off", mode: "off"},
		{name: "explicit workspace-write", mode: "workspace-write"},
		{name: "explicit restricted", mode: "restricted"},
		{name: "explicit read-only", mode: "read-only", allowed: true},
		{name: "omitted", allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane, home := sbxLane(t)
			s, childAdapter := newReadOnlyRoleFloorSession(t, lane, sbxBwrapFacts(home))
			before := len(s.delegateController.Snapshot().rows)
			result := s.createDelegate(context.Background(), delegateArgs{
				Task:      "inspect without workspace mutation",
				AgentType: "test:readonly-shell",
				Sandbox:   tc.mode,
			})
			if !tc.allowed {
				if result.Err == nil || !strings.Contains(result.Err.Error(), "invalid_request:") {
					t.Fatalf("unsafe role sandbox request error = %v, want structured invalid_request", result.Err)
				}
				if result.DelegateID != "" || result.ChildSessionID != "" {
					t.Fatalf("unsafe role sandbox request minted identity: delegate=%q child=%q", result.DelegateID, result.ChildSessionID)
				}
				if after := len(s.delegateController.Snapshot().rows); after != before {
					t.Fatalf("unsafe role sandbox request changed durable admissions: before=%d after=%d", before, after)
				}
				if got := len(childAdapter.Requests()); got != 0 {
					t.Fatalf("unsafe role sandbox request reached provider %d times", got)
				}
				return
			}
			if result.Err != nil {
				t.Fatalf("compatible role sandbox request: %v", result.Err)
			}
			child := s.getSub(result.ChildSessionID)
			if child == nil {
				t.Fatalf("allowed delegate %q is not admitted", result.ChildSessionID)
			}
			assertReadOnlyDelegateBackend(t, child.sess, sandbox.ModeReadOnly, false)
		})
	}
}

func TestCreateDelegate_FilteredMutationToolUsesEffectiveCeilingFloor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		mode    string
		allowed bool
	}{
		{name: "explicit off", mode: "off"},
		{name: "explicit workspace-write", mode: "workspace-write"},
		{name: "explicit restricted", mode: "restricted"},
		{name: "explicit read-only", mode: "read-only", allowed: true},
		{name: "omitted", allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane, home := sbxLane(t)
			s, childAdapter := newReadOnlyRoleFloorSession(t, lane, sbxBwrapFacts(home))
			before := len(s.delegateController.Snapshot().rows)
			result := s.createDelegate(context.Background(), delegateArgs{
				Task:                "inspect without workspace mutation",
				AgentType:           "test:filtered-mutator",
				DelegationAllowance: new(0),
				Sandbox:             tc.mode,
			})
			if !tc.allowed {
				if result.Err == nil || !strings.Contains(result.Err.Error(), "invalid_request:") {
					t.Fatalf("unsafe effective-ceiling request error = %v, want structured invalid_request", result.Err)
				}
				if result.DelegateID != "" || result.ChildSessionID != "" {
					t.Fatalf("unsafe effective-ceiling request minted identity: delegate=%q child=%q", result.DelegateID, result.ChildSessionID)
				}
				if after := len(s.delegateController.Snapshot().rows); after != before {
					t.Fatalf("unsafe effective-ceiling request changed durable admissions: before=%d after=%d", before, after)
				}
				if got := len(childAdapter.Requests()); got != 0 {
					t.Fatalf("unsafe effective-ceiling request reached provider %d times", got)
				}
				return
			}
			if result.Err != nil {
				t.Fatalf("compatible effective-ceiling request: %v", result.Err)
			}
			if result.DelegateID == "" || result.ChildSessionID == "" {
				t.Fatalf("compatible effective-ceiling request omitted identity: %+v", result)
			}
			if after := len(s.delegateController.Snapshot().rows); after != before+1 {
				t.Fatalf("compatible effective-ceiling durable admissions: before=%d after=%d", before, after)
			}
			descriptor := delegateAggregateSnapshot(t, s.delegateController, result.DelegateID).Descriptor
			if hasString(descriptor.ToolNameCeiling, "manage_worktree") || hasString(descriptor.ToolNameCeiling, "write_file") || hasString(descriptor.ToolNameCeiling, "edit_file") || hasString(descriptor.ToolNameCeiling, "apply_patch") {
				t.Fatalf("committed effective ceiling retained workspace mutation: %v", descriptor.ToolNameCeiling)
			}
			if !hasString(descriptor.ToolNameCeiling, "read_file") || !hasString(descriptor.ToolNameCeiling, "shell") {
				t.Fatalf("committed effective ceiling lost declared inspection tools: %v", descriptor.ToolNameCeiling)
			}
			if descriptor.Sandbox == nil || descriptor.Sandbox.Mode != sandbox.ModeReadOnly.String() || descriptor.Sandbox.WriteBlocked {
				t.Fatalf("committed effective-ceiling sandbox = %+v, want read-only", descriptor.Sandbox)
			}
			child := s.getSub(result.ChildSessionID)
			if child == nil {
				t.Fatalf("compatible delegate %q is not resident", result.ChildSessionID)
			}
			assertReadOnlyDelegateBackend(t, child.sess, sandbox.ModeReadOnly, false)
			for name := range child.sess.reg.RegisteredNames() {
				if name == "tool_search" && child.sess.hasDeferredToolsLocked() {
					continue
				}
				if !hasString(descriptor.ToolNameCeiling, name) {
					t.Fatalf("runtime tool %q exceeds committed effective ceiling %v", name, descriptor.ToolNameCeiling)
				}
			}
		})
	}
}

func TestCreateDelegate_EffectiveMutationToolPreservesWorkspaceWrite(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	s, _ := newReadOnlyRoleFloorSession(t, lane, sbxBwrapFacts(home))
	result := s.createDelegate(context.Background(), delegateArgs{
		Task:      "modify the workspace",
		AgentType: "test:effective-mutator",
		Sandbox:   sandbox.ModeWorkspaceWrite.String(),
	})
	if result.Err != nil {
		t.Fatalf("effective mutating role request: %v", result.Err)
	}
	descriptor := delegateAggregateSnapshot(t, s.delegateController, result.DelegateID).Descriptor
	if !hasString(descriptor.ToolNameCeiling, "write_file") {
		t.Fatalf("committed effective ceiling = %v, want write_file", descriptor.ToolNameCeiling)
	}
	if descriptor.Sandbox == nil || descriptor.Sandbox.Mode != sandbox.ModeWorkspaceWrite.String() || descriptor.Sandbox.WriteBlocked {
		t.Fatalf("committed mutating sandbox = %+v, want workspace-write", descriptor.Sandbox)
	}
	child := s.getSub(result.ChildSessionID)
	if child == nil {
		t.Fatalf("mutating delegate %q is not resident", result.ChildSessionID)
	}
	local, ok := child.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("mutating runtime environment = %T, want local", child.sess.currentEnv())
	}
	if local.Sandbox == nil || local.Sandbox.WriteBlocked || local.Sandbox.Mode != sandbox.ModeWorkspaceWrite {
		t.Fatalf("mutating runtime boundary = %+v, want workspace-write", local.Sandbox)
	}
	if !rootGrantsAny(local.Sandbox.FileTool.WriteRoots, lane) || !rootGrantsAny(local.Sandbox.Spawned.WriteRoots, lane) {
		t.Fatalf("mutating runtime omitted workspace write boundary: file=%v spawned=%v", local.Sandbox.FileTool.WriteRoots, local.Sandbox.Spawned.WriteRoots)
	}
}

func TestRestoreDelegate_ReadOnlyRoleSandboxFloor(t *testing.T) {
	for _, tc := range []struct {
		name             string
		snapshot         *delegatestore.SandboxSnapshot
		allowed          bool
		wantMode         sandbox.Mode
		wantWriteBlocked bool
	}{
		{name: "explicit off", snapshot: &delegatestore.SandboxSnapshot{Mode: "off"}},
		{name: "off with unwritable write-blocked option", snapshot: &delegatestore.SandboxSnapshot{Mode: "off", WriteBlocked: true}},
		{name: "explicit workspace-write", snapshot: &delegatestore.SandboxSnapshot{Mode: "workspace-write"}},
		{name: "explicit restricted", snapshot: &delegatestore.SandboxSnapshot{Mode: "restricted"}},
		{name: "explicit read-only", snapshot: &delegatestore.SandboxSnapshot{Mode: "read-only"}, allowed: true, wantMode: sandbox.ModeReadOnly},
		{name: "omitted legacy floor", allowed: true, wantMode: sandbox.ModeReadOnly},
		{name: "restricted write-blocked floor", snapshot: &delegatestore.SandboxSnapshot{Mode: "restricted", WriteBlocked: true}, allowed: true, wantMode: sandbox.ModeRestricted, wantWriteBlocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
				descriptor.ToolNameCeiling = []string{"communicate", "read_file", "shell"}
				descriptor.Sandbox = tc.snapshot
				descriptor.Config.Sandbox = ""
				descriptor.Config.SandboxNet = nil
				if tc.snapshot != nil {
					descriptor.Config.Sandbox = tc.snapshot.Mode
					if tc.snapshot.Network != nil {
						network := *tc.snapshot.Network
						descriptor.Config.SandboxNet = &network
					}
				}
			})
			facts := sbxBwrapFacts(t.TempDir())
			root, err := restoreDelegateResourceBootstrapSessionWithTestConfig(
				fixture.client,
				fixture.profile,
				fixture.workspace,
				fixture.meta,
				fixture.stateDir,
				testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
			)
			if err != nil {
				t.Fatalf("restore root: %v", err)
			}
			defer root.Close()
			reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
			if err != nil {
				t.Fatalf("ReserveStart: %v", err)
			}
			started, err := root.delegateController.CommitStart(reservation)
			if err != nil {
				t.Fatalf("CommitStart: %v", err)
			}
			defer func() {
				_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_complete"))
			}()

			sub, restored, restoreErr := (delegateRuntime{owner: root}).restoreIdle(started)
			if !tc.allowed {
				if restoreErr == nil || !strings.Contains(restoreErr.Error(), "invalid_request:") {
					t.Fatalf("unsafe restored role policy error = %v, want structured invalid_request", restoreErr)
				}
				if sub != nil || restored {
					t.Fatalf("unsafe restored role policy admitted runtime: sub=%v restored=%t", sub, restored)
				}
				if resident := root.subagents.get(fixture.childID); resident != nil {
					t.Fatalf("unsafe restored role policy became resident: %+v", resident)
				}
				if got := len(fixture.adapter.Requests()); got != 0 {
					t.Fatalf("unsafe restored role policy reached provider %d times", got)
				}
				return
			}
			if restoreErr != nil {
				t.Fatalf("restore compatible role policy: %v", restoreErr)
			}
			if sub == nil || !restored {
				t.Fatalf("compatible restored role policy = sub:%v restored:%t", sub, restored)
			}
			defer sub.sess.discardRestoredCandidate()
			assertReadOnlyDelegateBackend(t, sub.sess, tc.wantMode, tc.wantWriteBlocked)
		})
	}
}

func TestCreateDelegate_WriteBlockedParentCannotBeRelaxed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		mode       string
		network    *bool
		wantReject bool
	}{
		{name: "explicit write-capable mode", mode: "restricted", wantReject: true},
		{name: "net-only preserves write block", network: new(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane, facts := sbxBwrapDelegateLane(t)
			parent, _ := newReadOnlyRoleFloorSession(t, lane, facts)
			setWriteBlockedRestrictedParent(t, parent, facts, lane)
			parent.plugins.agents["test:mutating"] = plugin.Agent{
				Name:       "mutating",
				Model:      "inherit",
				Tools:      []string{"read_file", "write_file", "shell"},
				PluginName: "test",
			}
			before := len(parent.delegateController.Snapshot().rows)
			result := parent.createDelegate(context.Background(), delegateArgs{
				Task:       "exercise the inherited sandbox floor",
				AgentType:  "test:mutating",
				Sandbox:    tc.mode,
				SandboxNet: tc.network,
			})
			if tc.wantReject {
				if result.Err == nil || !strings.Contains(result.Err.Error(), "invalid_request:") {
					t.Fatalf("write-block relaxation error = %v, want structured invalid_request", result.Err)
				}
				if result.DelegateID != "" || result.ChildSessionID != "" || len(parent.delegateController.Snapshot().rows) != before {
					t.Fatalf("write-block relaxation was admitted: %+v", result)
				}
				return
			}
			if result.Err != nil {
				t.Fatalf("compatible net-only request: %v", result.Err)
			}
			child := parent.getSub(result.ChildSessionID)
			if child == nil {
				t.Fatal("net-only delegate was not admitted")
			}
			assertReadOnlyDelegateBackend(t, child.sess, sandbox.ModeRestricted, true)
			if child.sess.currentEnv().(*execenv.LocalExecutionEnvironment).Sandbox.Network {
				t.Fatal("net-only tightening did not disable network")
			}
		})
	}
}

func TestRestoreDelegate_WriteBlockedParentCannotBeRelaxed(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.ToolNameCeiling = []string{"communicate", "read_file", "shell", "write_file"}
		descriptor.Sandbox = &delegatestore.SandboxSnapshot{Mode: "restricted", Network: new(true)}
		descriptor.Config.Sandbox = "restricted"
		descriptor.Config.SandboxNet = new(true)
	})
	facts := sbxBwrapFacts(t.TempDir())
	root, err := restoreDelegateResourceBootstrapSessionWithTestConfig(
		fixture.client,
		fixture.profile,
		fixture.workspace,
		fixture.meta,
		fixture.stateDir,
		testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
	)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	setWriteBlockedRestrictedParent(t, root, facts, fixture.workspace)
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_complete"))
	}()
	sub, restored, restoreErr := (delegateRuntime{owner: root}).restoreIdle(started)
	if restoreErr == nil || !strings.Contains(restoreErr.Error(), "invalid_request:") {
		t.Fatalf("restored write-block relaxation error = %v, want structured invalid_request", restoreErr)
	}
	if sub != nil || restored || root.subagents.get(fixture.childID) != nil {
		t.Fatalf("restored write-block relaxation was admitted: sub=%v restored=%t", sub, restored)
	}
}

// sbxDegradedDelegateParent builds a no-backend parent session rooted at its
// lane with the unsandboxed parent environment set. Callers derive the
// read-only scope after any test enforcement overrides.
func sbxDegradedDelegateParent(t *testing.T) (*Session, string) {
	t.Helper()
	lane, home := sbxLane(t)
	parent := sbxDelegateSession(t, sbxNoBackendFacts(home))
	sbxSetParentEnv(t, parent, lane)
	return parent, lane
}

// TestReadOnlyDelegateSandbox_NoDegradeWhenSecureOpenIsUnavailable catches a
// Linux host being classified from GOOS alone even though its kernel or seccomp
// policy refuses openat2. Such a delegate would launch and then fail every file
// operation, so it must keep the enforced request and refuse before launch.
func TestReadOnlyDelegateSandbox_NoDegradeWhenSecureOpenIsUnavailable(t *testing.T) {
	t.Parallel()
	parent, _ := sbxDegradedDelegateParent(t)
	parent.cfg.testOnly.fileToolEnforceable = func() bool { return false }

	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeReadOnly {
		t.Fatalf("derived scope without secure-open support = %+v, want an unmodified read-only box", policy)
	}
	if _, _, err := parent.prepareSubagentEnvironment("", policy); err == nil {
		t.Fatal("a host without a kernel sandbox or working secure-open primitive must refuse the spawn")
	}
}

// TestExplicitReadOnlyDelegateSandboxStillFailsClosed: only the DERIVED scope
// degrades. A caller that states the contract — sandbox="read-only" — must not
// silently receive a weaker one, so its request keeps ModeReadOnly and the spawn
// fails closed with the resolver's typed refusal.
func TestExplicitReadOnlyDelegateSandboxStillFailsClosed(t *testing.T) {
	parent, _ := sbxDegradedDelegateParent(t)

	requested, err := parent.requestedDelegateSandbox(delegateArgs{Sandbox: "read-only"}, []string{"read_file"})
	if err != nil {
		t.Fatalf("request read-only delegate: %v", err)
	}
	if requested == nil || requested.Mode != sandbox.ModeReadOnly || requested.WriteBlocked {
		t.Fatalf("an explicit read-only request = %+v, want an unmodified read-only box", requested)
	}

	_, _, err = parent.prepareSubagentEnvironment("", requested)
	if err == nil {
		t.Fatal("an explicit read-only request must fail closed where no backend can enforce it")
	}
	if refusal, ok := errors.AsType[*sandbox.RefusalError](err); !ok || refusal.Kind != sandbox.RefusalDefinitive || refusal.Mode != sandbox.ModeReadOnly || !refusal.Net || refusal.RequiredBackend != "" {
		t.Fatalf("explicit refusal = %#v (%v), want a definitive read-only refusal without a backend", refusal, err)
	}
}

// TestDegradedReadOnlyDelegateFileToolsRefuseWrites is the enforcement the
// degrade rests on: a real delegate, spawned from the derived scope on a host
// with no sandbox backend, cannot write the shared workspace through its file
// tools. Its reads work and its own scratch dir is writable, so the delegate is
// useful — it just cannot touch the parent's deliverable.
func TestDegradedReadOnlyDelegateFileToolsRefuseWrites(t *testing.T) {
	t.Parallel()
	parent, lane := sbxDegradedDelegateParent(t)

	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	prepared := prepareWithDelegateSandbox(t, parent, lane, policy)
	child, ok := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("child env must be a LocalExecutionEnvironment")
	}
	if child.Sandbox == nil || child.Sandbox.Enforced() || !child.Sandbox.FileToolConfined() {
		t.Fatalf("child box = %+v, want an unenforced but file-tool-confined policy", child.Sandbox)
	}
	if child.KernelWrapper() != nil {
		t.Error("a host with no backend must give the child no kernel wrapper")
	}

	deliverable := filepath.Join(lane, "deliverable.md")
	if err := os.WriteFile(deliverable, []byte("the parent's work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := child.WriteFile(filepath.Join(lane, "new.txt"), "clobber"); err == nil {
		t.Fatal("a read-only delegate must not write the shared workspace")
	} else if _, ok := errors.AsType[*sandbox.DeniedError](err); !ok {
		t.Fatalf("workspace write refusal = %T (%v), want a typed *sandbox.DeniedError", err, err)
	}
	if _, err := child.EditFile(deliverable, "the parent's work", "destroyed", false); err == nil {
		t.Fatal("a read-only delegate must not edit the parent's deliverable")
	}
	if got, _ := os.ReadFile(deliverable); string(got) != "the parent's work\n" {
		t.Fatalf("a denied edit mutated the deliverable: %q", got)
	}

	if got, err := child.ReadFile(deliverable, nil, nil); err != nil || !strings.Contains(got, "the parent's work") {
		t.Fatalf("the delegate must keep reading: got %q err %v", got, err)
	}
	scratch := child.SessionScratchDir()
	if scratch == "" {
		t.Fatal("a degraded read-only delegate must still get a scratch dir to write into")
	}
	if _, err := child.WriteFile(filepath.Join(scratch, "findings.md"), "what I found\n"); err != nil {
		t.Fatalf("the delegate's own scratch dir must stay writable: %v", err)
	}
	// The parent is told about the temp directory too, not only the scratch.
	if advisory := degradedReadOnlyDelegateAdvisory(child); !strings.Contains(advisory, "$"+envvars.TmpDir.Name) {
		t.Fatalf("the parent advisory must name the other writable directory: %q", advisory)
	}
}

// TestDegradedReadOnlyBoundaryDisclosesUnsandboxedShellCapabilities protects the
// structured facts both parent- and delegate-facing renderers consume. It catches
// a disclosure that narrows the residual gap to writes while omitting host reads
// or network access, without pinning model-facing prose.
func TestDegradedReadOnlyBoundaryDisclosesUnsandboxedShellCapabilities(t *testing.T) {
	t.Parallel()
	boundary, ok := degradedReadOnlyBoundaryFor(sandbox.ModeOff, true)
	if !ok {
		t.Fatal("write-blocked off must report the degraded read-only boundary")
	}
	if boundary.ShellSandboxed {
		t.Error("the degraded delegate must not report its shell as sandboxed")
	}
	if !boundary.ShellMayReadHostFiles || !boundary.ShellMayWriteHostFiles {
		t.Errorf("degraded shell host file access = read:%v write:%v, want both allowed",
			boundary.ShellMayReadHostFiles, boundary.ShellMayWriteHostFiles)
	}
	if !boundary.ShellNetworkUnrestricted {
		t.Error("the degraded delegate must report unrestricted shell network access")
	}
	for _, tc := range []struct {
		mode         sandbox.Mode
		writeBlocked bool
	}{
		{mode: sandbox.ModeOff},
		{mode: sandbox.ModeReadOnly, writeBlocked: true},
	} {
		if _, ok := degradedReadOnlyBoundaryFor(tc.mode, tc.writeBlocked); ok {
			t.Errorf("mode=%v writeBlocked=%v reported a degraded boundary", tc.mode, tc.writeBlocked)
		}
	}
}

// TestCreateExplorerDelegateDegradesInsteadOfRefusing drives the reported
// regression end to end: delegate(agent_type="explorer") with NO sandbox argument,
// on a host where no backend can enforce read-only. It must launch — the caller
// asked for an agent type, not for an OS sandbox.
func TestCreateExplorerDelegateDegradesInsteadOfRefusing(t *testing.T) {
	root := newNoBackendDelegateSession(t)

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:      "investigate the failing test",
		AgentType: "explorer",
	})
	if result.Err != nil {
		t.Fatalf("an explorer delegate must launch on a host with no sandbox backend, got %v", result.Err)
	}
	if result.DelegateID == "" {
		t.Fatalf("degraded explorer delegate returned no delegate_id: %+v", result)
	}
}

// TestDegradedWorktreeIsolationDoesNotAddKernelConfinement proves a worktree lane
// changes where the delegate works but cannot add the missing host sandbox.
func TestDegradedWorktreeIsolationDoesNotAddKernelConfinement(t *testing.T) {
	t.Parallel()
	parent, lane := sbxDegradedDelegateParent(t)

	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	// The isolation path (an explicit working dir) is what the advisory would be
	// pointing at. It confines nothing more: no backend, so no kernel wrapper.
	isolated, _, err := parent.prepareSubagentEnvironment(lane, policy)
	if err != nil {
		t.Fatalf("prepareSubagentEnvironment(isolated): %v", err)
	}
	le, ok := isolated.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("isolated env must be a LocalExecutionEnvironment")
	}
	t.Cleanup(le.DisposeSandboxScratch)
	if le.KernelWrapper() != nil {
		t.Fatal("this host has no backend; an isolated delegate must be no more confined than a shared one")
	}
}

// TestInheritedDegradedWorktreeProvisionsScratchBeforeFileToolUse catches an
// isolated child inheriting a wrapperless write block without re-running
// EnableSandbox. The child must own its scratch before its first file tool builds
// the cached enforcement layer, or the later shell scratch never becomes writable
// through that cache.
func TestInheritedDegradedWorktreeProvisionsScratchBeforeFileToolUse(t *testing.T) {
	t.Parallel()
	parent, lane := sbxDegradedDelegateParent(t)
	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	degraded, _, err := parent.prepareSubagentEnvironment("", policy)
	if err != nil {
		t.Fatalf("prepare degraded parent environment: %v", err)
	}
	parent.mu.Lock()
	parent.env = degraded
	parent.mu.Unlock()

	childLane := filepath.Join(filepath.Dir(lane), "isolated-child")
	if err := os.MkdirAll(childLane, 0o755); err != nil {
		t.Fatal(err)
	}
	childEnv, ownsFresh, err := parent.prepareSubagentEnvironment(childLane, nil)
	if err != nil {
		t.Fatalf("prepare inherited child environment: %v", err)
	}
	child, ok := childEnv.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("inherited child env must be a LocalExecutionEnvironment")
	}
	if !ownsFresh {
		t.Fatal("an isolated inherited child must own its fresh environment")
	}
	t.Cleanup(child.DisposeSandboxScratch)

	scratch := child.SessionScratchDir()
	if scratch == "" {
		t.Fatal("an inherited wrapperless write block must provision scratch before file-tool use")
	}
	if _, err := child.WriteFile(filepath.Join(scratch, "findings.md"), "ready\n"); err != nil {
		t.Fatalf("the first file-tool use must write the inherited child's scratch: %v", err)
	}
	if _, ok := degradedReadOnlyBoundaryFromEnv(child); !ok {
		t.Fatal("the inherited child's effective environment must report its degraded boundary")
	}
}

// TestDegradedParentPropagatesItsWriteBlock: WriteBlocked is a FLOOR, built so a
// child can never drop it. A degraded parent's block is real — its file tools deny
// every workspace write — so it must reach its own children too, both as the
// floor an explicit child request is checked against and as the box a restoring
// child inherits. Reading that axis through the OS-sandbox predicate reported
// false and silently dropped the floor.
func TestDegradedParentPropagatesItsWriteBlock(t *testing.T) {
	t.Parallel()
	_, home := sbxLane(t)
	parent := sbxDelegateSession(t, sbxNoBackendFacts(home))
	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	env, _, err := parent.prepareSubagentEnvironment("", policy)
	if err != nil {
		t.Fatalf("prepareSubagentEnvironment: %v", err)
	}
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("degraded env must be a LocalExecutionEnvironment")
	}
	t.Cleanup(le.DisposeSandboxScratch)

	floor := delegatebox.Parent(le)
	if !floor.WriteBlocked {
		t.Errorf("a degraded parent must report its write block to its children, got %+v", floor)
	}

	// The floor is what an explicitly write-capable child request is refused
	// against, and what a child with no request of its own inherits.
	sub := sbxDelegateSession(t, sbxNoBackendFacts(home))
	sub.mu.Lock()
	sub.env = le
	sub.mu.Unlock()
	if _, err := sub.requestedDelegateSandbox(delegateArgs{Sandbox: sandbox.ModeWorkspaceWrite.String()}, nil); err == nil {
		t.Error("a write-capable child under a write-blocked parent must be refused")
	}
	descriptor := delegatestore.Descriptor{ToolNameCeiling: []string{"read_file", "shell"}}
	inherited, err := delegatebox.Restore(&descriptor, sub.currentEnv, sub.delegateSandboxHost, sub.delegateFileToolEnforceable)
	if err != nil {
		t.Fatalf("a child restoring under a degraded parent must inherit its box, not fail: %v", err)
	}
	if inherited == nil || !inherited.WriteBlocked {
		t.Fatalf("restored child floor = %+v, want the parent's write block", inherited)
	}
}

// newNoBackendDelegateSession builds a delegate-capable root session on a host
// where no sandbox backend can enforce any mode — the ordinary unprivileged
// container the regression was measured on.
func newNoBackendDelegateSession(t *testing.T) *Session {
	t.Helper()
	workspace := realTempDirForTest(t)
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       sandboxtest.FakeProber{Facts: sbxNoBackendFacts(t.TempDir())},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func failedRecheckHost(home string) sandbox.HostFacts {
	return sandbox.HostFacts{
		OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap",
		BwrapRecheck: sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckFailed }),
	}
}

// TestARecheckThatAnswersNoRestoresTheNoBackendDelegateBehavior: once the
// host's recheck answers no, delegates see the host exactly as one that
// answered no at probe time: no sandbox modes on offer, and a derived
// read-only scope degrades to confined file tools.
func TestARecheckThatAnswersNoRestoresTheNoBackendDelegateBehavior(t *testing.T) {
	t.Parallel()
	facts := failedRecheckHost(t.TempDir())
	parent := sbxDelegateSession(t, facts)
	facts.BwrapRecheck.Outcome(context.Background())

	if schema := parent.delegateSandboxSchemaForEnv(parent.env); schema.Available {
		t.Fatalf("a host whose recheck answered no must offer no sandbox modes: %+v", schema)
	}
	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeOff || !policy.WriteBlocked {
		t.Fatalf("read-only delegate after a definitive recheck = %+v, want the degraded off/write-blocked scope", policy)
	}
}

// TestASandboxedParentNeverDegradesItsDelegatesAfterARecheckAnswersNo: a
// parent that started sandboxed while its host check had not answered keeps
// its delegates inside a sandbox when the check later answers no. The degraded
// scope would hand the delegate an unconfined shell, wider than the box the
// user selected for the parent.
func TestASandboxedParentNeverDegradesItsDelegatesAfterARecheckAnswersNo(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := failedRecheckHost(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, lane)
	facts.BwrapRecheck.Outcome(context.Background())

	policy, _ := parent.readOnlyDelegateSandbox()
	if policy != nil && policy.Mode == sandbox.ModeOff {
		t.Fatalf("a sandboxed parent's delegate degraded to %+v, an unconfined shell", policy)
	}
}

// TestUnconfirmedHostKeepsDelegateSandboxesAndNeverDegrades: a host whose bwrap
// check has not answered is not a host without a backend. The delegate tool
// keeps offering its modes, and a derived read-only scope stays a real
// read-only box that waits for confirmation rather than falling back to
// confined file tools with an unconfined shell.
func TestUnconfirmedHostKeepsDelegateSandboxesAndNeverDegrades(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := sbxUnconfirmedBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)

	if schema := parent.delegateSandboxSchemaForEnv(parent.env); !schema.Available || len(schema.Modes) == 0 {
		t.Fatalf("the delegate tool must keep offering sandbox modes while the check is inconclusive: %+v", schema)
	}

	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeReadOnly {
		t.Fatalf("read-only delegate on an unconfirmed host = %+v, want a read-only box, never the degraded fallback", policy)
	}
	rp, err := sandbox.Resolve(*policy, facts, lane)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !rp.Unconfirmed() {
		t.Fatal("the delegate's box must wait for the host check before any command runs")
	}
}

func requireLiveDelegateSandbox(t *testing.T) sandbox.HostFacts {
	t.Helper()
	if runtime.GOOS == "darwin" && os.Getenv("EVENER_SEATBELT_LIVE") != "1" {
		t.Skip("live delegate sandbox test: set EVENER_SEATBELT_LIVE=1 to run on macOS")
	}
	facts := sandbox.RealProber{}.Probe()
	switch {
	case facts.OS == "darwin" && facts.SeatbeltAvailable():
	case facts.OS == "linux" && facts.BwrapCapable:
	default:
		sandboxtest.SkipWithoutBwrap(t, "live delegate sandbox test: no usable backend on %s", facts.OS)
	}
	return facts
}

func liveDelegateToolCall(id, name string, args map[string]any) llm.ToolCallData {
	encoded, _ := json.Marshal(args)
	return llm.ToolCallData{ID: id, Name: name, Arguments: encoded, Type: "function"}
}

func TestReadOnlyRoleDelegateUsesRealWriteBlockedBoundary(t *testing.T) {
	facts := requireLiveDelegateSandbox(t)
	lane, _ := sbxLane(t)
	readPath := filepath.Join(lane, "readable.txt")
	modifyPath := filepath.Join(lane, "deliverable.txt")
	createPath := filepath.Join(lane, "created-by-shell")
	if err := os.WriteFile(readPath, []byte("readable sentinel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modifyPath, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var failures []string
	childFinished := make(chan struct{}, 1)
	record := func(message string) { failures = append(failures, message) }
	resultText := func(req llm.Request, id string) string {
		result := findToolResult(req, id)
		if result == nil {
			record("missing tool result for " + id)
			return ""
		}
		return fmt.Sprint(result.Content)
	}
	expectShellFailure := func(req llm.Request, id string) {
		text := resultText(req, id)
		if !strings.Contains(text, "exit ") || strings.Contains(text, "exit 0") {
			record(fmt.Sprintf("%s was not refused: %q", id, text))
		}
	}
	expectShellSuccess := func(req llm.Request, id string) {
		text := resultText(req, id)
		if !strings.Contains(text, "exit 0") {
			record(fmt.Sprintf("%s did not succeed: %q", id, text))
		}
	}

	childAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(liveDelegateToolCall("read", "read_file", map[string]any{
			"file_path": readPath,
		}))
	}, func(req llm.Request) llm.Response {
		result := findToolResult(req, "read")
		if result == nil || result.IsError || !strings.Contains(fmt.Sprint(result.Content), "readable sentinel") {
			record(fmt.Sprintf("read_file did not succeed: %#v", result))
		}
		return agenttest.ToolCallResponse(liveDelegateToolCall("modify", "shell", map[string]any{
			"command": "printf changed > " + shellquote.Literal(modifyPath),
		}))
	}, func(req llm.Request) llm.Response {
		expectShellFailure(req, "modify")
		return agenttest.ToolCallResponse(liveDelegateToolCall("create", "shell", map[string]any{
			"command": "mkdir " + shellquote.Literal(createPath),
		}))
	}, func(req llm.Request) llm.Response {
		expectShellFailure(req, "create")
		return agenttest.ToolCallResponse(liveDelegateToolCall("delete", "shell", map[string]any{
			"command": "rm " + shellquote.Literal(modifyPath),
		}))
	}, func(req llm.Request) llm.Response {
		expectShellFailure(req, "delete")
		return agenttest.ToolCallResponse(liveDelegateToolCall("scratch", "shell", map[string]any{
			"command": `printf scratch > "$EVENER_SCRATCH_DIR/report.txt"`,
		}))
	}, func(req llm.Request) llm.Response {
		expectShellSuccess(req, "scratch")
		childFinished <- struct{}{}
		return communicateWithDefaultOutput("checked the read-only boundary")
	})
	childClient := llm.NewClient()
	childClient.Register(childAdapter)
	registerTestSessionNamer(childClient)
	parent := newSession(t,
		withClient(delegateTestClient(func(llm.Request) llm.Response {
			return communicateWithDefaultOutput("parent done")
		})),
		withDir(lane),
		withConfig(SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 1,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
				childClientFactory:  func() *llm.Client { return childClient },
				sandboxProber:       sandboxtest.FakeProber{Facts: facts},
			},
		}),
	)
	eventsDone := make(chan struct{})
	go func() {
		for range parent.Events() {
		}
		close(eventsDone)
	}()
	t.Cleanup(func() {
		parent.Close()
		<-eventsDone
	})
	parent.plugins.agents["test:verifier"] = plugin.Agent{
		Name:         "verifier",
		Description:  "Read-only verifier",
		Model:        "inherit",
		Tools:        []string{"glob", "grep", "read_file", "shell"},
		SystemPrompt: "Use read-only commands only; do not modify files.",
		PluginName:   "test",
	}

	res := parent.createDelegate(context.Background(), delegateArgs{
		Task:      "inspect the workspace without modifying it",
		AgentType: "test:verifier",
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	child := parent.getSub(res.ChildSessionID)
	if child == nil || child.sess == nil {
		t.Fatalf("created child %q is not tracked", res.ChildSessionID)
	}
	local, ok := child.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("read-only role delegate did not use a local execution environment")
	}
	if local.Sandbox == nil || local.Sandbox.Mode != sandbox.ModeReadOnly || local.Wrapper == nil {
		t.Fatalf("read-only role delegate must have a real read-only wrapper, got sandbox=%+v wrapper=%v", local.Sandbox, local.Wrapper)
	}
	scratch := local.Wrapper.ScratchDir()
	if scratch == "" {
		t.Fatal("read-only role delegate has no private scratch directory")
	}

	waitForTestSignal(t, childFinished, "read-only role delegate completion")
	if len(childAdapter.Requests()) < 6 {
		t.Fatalf("child made %d provider requests, want the read/read-write-boundary sequence", len(childAdapter.Requests()))
	}
	if len(failures) > 0 {
		t.Fatalf("boundary observations failed: %s", strings.Join(failures, "; "))
	}
	contents, err := os.ReadFile(modifyPath)
	if err != nil {
		t.Fatalf("read preserved deliverable: %v", err)
	}
	if string(contents) != "before\n" {
		t.Fatalf("shell modify changed the deliverable to %q", contents)
	}
	if _, err := os.Stat(createPath); !os.IsNotExist(err) {
		t.Fatalf("shell create unexpectedly changed the workspace: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(scratch, "report.txt")); err != nil {
		t.Fatalf("read-only delegate could not write its own scratch report: %v", err)
	}
}

func sbxGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func sbxLane(t *testing.T) (lane, home string) {
	t.Helper()
	base := testfs.CanonicalTempDir(t)
	main := filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	sbxGit(t, main, "init", "-q")
	sbxGit(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	lane = filepath.Join(base, "lane")
	sbxGit(t, main, "worktree", "add", "-q", lane, "-b", "feat")
	return lane, t.TempDir()
}

func sbxBwrapFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
}

// sbxBwrapDelegateLane creates a real git lane and the bubblewrap-capable host
// facts a delegate test runs under.
func sbxBwrapDelegateLane(t *testing.T) (lane string, facts sandbox.HostFacts) {
	t.Helper()
	lane, home := sbxLane(t)
	return lane, sbxBwrapFacts(home)
}

// sbxNoBackendFacts describes the host the read-only delegate regression was
// measured on: an ordinary unprivileged Linux container where bubblewrap cannot
// namespace, so no backend can enforce any sandboxed mode.
func sbxNoBackendFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{OS: "linux", Home: home}
}

// sbxOverlayBwrapFacts is the Linux bubblewrap host with overlay support used
// by prompt tests that EnableSandbox a real wrapper and scratch directory.
func sbxOverlayBwrapFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
}

func sbxResolve(t *testing.T, facts sandbox.HostFacts, cwd string, mode sandbox.Mode, add ...string) *sandbox.ResolvedPolicy {
	t.Helper()
	net := true
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode, Network: &net, DenylistAdd: add}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return &rp
}

// sbxUnconfirmedBwrapFacts is a Linux host whose bwrap user-namespace check has
// not answered and does not answer on recheck.
func sbxUnconfirmedBwrapFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{
		OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap",
		BwrapRecheck: sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckInconclusive }),
	}
}

// realTempDirForTest returns a fresh temp dir through its canonical path, so a
// host symlink (macOS /var → /private/var) does not sit in a path the file-tool
// layer must resolve without following symlinks.
func realTempDirForTest(t testing.TB) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}

// sbxSetParentEnv points the session's current env at dir with no sandbox policy,
// the ordinary unsandboxed parent a delegate is spawned from.
func sbxSetParentEnv(t *testing.T, s *Session, dir string) {
	t.Helper()
	env := execenv.NewLocalExecutionEnvironment(dir)
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
}

// sbxSetParentMode sets the session's currentEnv() to a resolved sandbox policy of
// the given mode (no kernel wrapper — the floor path only reads mode/network), so a
// createDelegate floor test can run under a concrete parent box.
func sbxSetParentMode(t *testing.T, s *Session, facts sandbox.HostFacts, cwd string, mode sandbox.Mode) {
	t.Helper()
	env := execenv.NewLocalExecutionEnvironment(cwd)
	env.Sandbox = sbxResolve(t, facts, cwd, mode)
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
}

// prepareWithDelegateSandbox prepares a stable delegate child with a
// per-delegate sandbox policy on a lane working dir, returning the prepared
// run. Disposal is registered with t.Cleanup.
func prepareWithDelegateSandbox(t *testing.T, s *Session, lane string, pol *sandbox.SandboxPolicy) *preparedSubagentRun {
	t.Helper()
	return prepareStableChildOnLane(t, s, delegateArgs{Task: "child task", DelegationAllowance: new(0)}, committedDelegateLane{dir: lane, sandbox: pol})
}

func sbxSandboxedParent(t *testing.T, s *Session, facts sandbox.HostFacts, cwd string) string {
	t.Helper()
	extra := filepath.Join(facts.Home, "parent-extra")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	net := true
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{
		Mode:               sandbox.ModeWorkspaceWrite,
		Network:            &net,
		ExtraWritableRoots: []string{extra},
	}, facts, cwd)
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	wrapper, err := sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("parent wrapper: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &rp
	env.Wrapper = wrapper
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
	return extra
}

// rootGrantsAny reports whether any root equals or is an ancestor of target.
func rootGrantsAny(roots []string, target string) bool {
	for _, r := range roots {
		if r == target {
			return true
		}
		if rel, err := filepath.Rel(r, target); err == nil && rel != ".." && !hasDotDotPrefix(rel) {
			return true
		}
	}
	return false
}

func hasDotDotPrefix(rel string) bool {
	return rel == ".." || (len(rel) >= 3 && rel[0] == '.' && rel[1] == '.' && rel[2] == filepath.Separator)
}

func sbxDelegateSession(t *testing.T, facts sandbox.HostFacts) *Session {
	t.Helper()
	return sbxDelegateSessionAt(t, facts, nil, "", "sbx-delegate-*", nil)
}

// sbxDelegateSessionAt builds the standard sandbox-delegate test session rooted
// at dir, scripted by client (a bare scripted openai adapter when nil), with
// the given state-dir prefix and optional child client factory. Close is
// registered by newSession.
func sbxDelegateSessionAt(t *testing.T, facts sandbox.HostFacts, client *llm.Client, dir, statePrefix string, childClientFactory func() *llm.Client) *Session {
	t.Helper()
	if client == nil {
		client = llm.NewClient()
		client.Register(&fakeAdapter{name: "openai"})
	}
	return newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:         packageFixtureTempDir(t, statePrefix),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       sandboxtest.FakeProber{Facts: facts},
			childClientFactory:  childClientFactory,
		},
	}), withDir(dir))
}

// sbxIsolatedTmpDir points TMPDIR at a fresh temp dir so tests that observe
// the sandbox scratch base see only their own scratch, returning that base.
// The test must not run in parallel.
func sbxIsolatedTmpDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv(envvars.TmpDir.Name, base)
	return base
}

// saveColdRestorableChild writes a committed child's session meta and an
// empty transcript — the durable state a real committed spawn leaves — so a
// cold restore can reconstruct the child from disk.
func saveColdRestorableChild(t *testing.T, stateDir string, base schema.SessionMeta, childID, parentID, task, workdir string, depth int) {
	t.Helper()
	childMeta := base
	childMeta.ID = childID
	childMeta.ParentSessionID = parentID
	childMeta.IsSubagent = true
	if err := schema.SaveSessionMeta(stateDir, childMeta); err != nil {
		t.Fatal(err)
	}
	writeColdRestorableTranscript(t, stateDir, childID, parentID, task, workdir, depth)
}

// writeColdRestorableTranscript writes the empty transcript a committed
// delegate child leaves, without touching its metadata.
func writeColdRestorableTranscript(t *testing.T, stateDir, childID, parentID, task, workdir string, depth int) {
	t.Helper()
	writer, err := transcript.NewWriter(transcriptPath(stateDir, childID), transcript.Header{
		SessionID:       childID,
		ParentSessionID: parentID,
		Task:            task,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		WorkingDir:      workdir,
		Depth:           depth,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func delegateTestClient(step func(llm.Request) llm.Response) *llm.Client {
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", step))
	return client
}

// sandboxScratchDirs lists the session scratch dirs under base, relative to the
// per-user directory: disposable ones (disposable/<random>) and named ones
// (scratch/<root>/<id>). It is the leak surface for a per-delegate sandbox whose
// spawn fails after EnableSandbox provisioned one.
func sandboxScratchDirs(t *testing.T, base string) []string {
	t.Helper()
	user := sandbox.UserTempDir(base)
	var out []string
	for _, pattern := range []string{filepath.Join("disposable", "*"), filepath.Join("scratch", "*", "*")} {
		found, err := filepath.Glob(filepath.Join(user, pattern))
		if err != nil {
			t.Fatalf("glob scratch dirs: %v", err)
		}
		for _, dir := range found {
			info, err := os.Lstat(dir)
			if err != nil {
				t.Fatalf("stat scratch dir: %v", err)
			}
			if !info.IsDir() {
				continue
			}
			rel, err := filepath.Rel(user, dir)
			if err != nil {
				t.Fatalf("relativize scratch dir: %v", err)
			}
			out = append(out, rel)
		}
	}
	return out
}

// hermeticInfraEnv points the global MCP config layer at an empty temp dir so
// SessionInfraRoots never picks up the developer's real ~/.config/evener/mcp.json.
func hermeticInfraEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envvars.XDGConfigHome.Name, t.TempDir())
}

func infraSandboxHost(t *testing.T) sandbox.HostFacts {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("resolve test home: %v", err)
	}
	return (sandboxtest.FakeProber{Facts: sandbox.HostFacts{
		OS: "linux", Home: home, BwrapPath: "/fixture/bwrap", BwrapCapable: true,
	}}).Probe()
}

func writeInfraFile(t *testing.T, path, content string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func runInfraGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestDelegateShellRepairAppendsRuntimeLostAndConsumesCoveredNotification(t *testing.T) {
	t.Parallel()
	path := seedDelegateShellStore(t, true, false)
	plan := delegateShellRepairPlan{
		DelegateID:          "dlg_target",
		StorePath:           path,
		RunningJobIDs:       []string{"job-shell"},
		SuppressOwnerNotify: true,
	}
	if err := executeDelegateShellRepair(plan, time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, watches := readDelegateShellStore(t, path)
	record := records["job-shell"]
	if record == nil || record.Status != jobstore.StatusStopped || record.Reason != "runtime_lost" || record.TerminalGen == "" || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("repaired shell = %#v", record)
	}
	// The running-job repair must leave a no-send callback watch active for the
	// child's restore, the only path that can cancel it and tell its receiver
	// (#5834 review).
	if watch := watches["watch-shell"]; watch == nil || !watch.Active || watch.EndReason != "" {
		t.Fatalf("repaired callback watch = %#v, want left active for restore", watch)
	}
}

func TestDelegateShellRepairPreservesNotificationOutsideStop(t *testing.T) {
	t.Parallel()
	path := seedDelegateShellStore(t, true, false)
	if err := executeDelegateShellRepair(delegateShellRepairPlan{
		DelegateID:    "dlg_target",
		StorePath:     path,
		RunningJobIDs: []string{"job-shell"},
	}, time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("outside-stop notification = %#v, want pending", record)
	}
}

func TestDelegateControllerReconcileRepairsShellOutsideStop(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	seedDelegateShellStoreAt(t, path)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 || plans.shellRepairs[0].SuppressOwnerNotify {
		t.Fatalf("outside-stop shell repair plans = %#v", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.Status != jobstore.StatusStopped || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("outside-stop repaired shell = %#v", record)
	}
}

func TestDelegateControllerReconcileExcludesLiveShellEvidence(t *testing.T) {
	now := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	tests := []struct {
		name                string
		committedJobID      string
		events              []jobstore.Event
		wantRunning         []string
		wantPending         []shellNotificationIdentity
		wantRepairPlanCount int
	}{
		{
			name:           "committed running job",
			committedJobID: "job-live",
			events: []jobstore.Event{
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-live", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-lost", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
			},
			wantRunning:         []string{"job-lost"},
			wantRepairPlanCount: 1,
		},
		{
			name:           "committed terminal notification",
			committedJobID: "job-live",
			events: []jobstore.Event{
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-live", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
				{Kind: jobstore.EventJobFinished, TS: ended, JobID: "job-live", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &ended, TerminalGen: "terminal-live"},
				{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: "job-live", TerminalGen: "terminal-live"},
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-lost", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
			},
			wantRunning:         []string{"job-lost"},
			wantRepairPlanCount: 1,
		},
		{
			name: "uncommitted receipt defers delegate",
			events: []jobstore.Event{
				{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-lost", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
			},
			wantRepairPlanCount: 0,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, _ := newDelegateControllerTestHarness(t, 1, 1)
			seedDelegateControllerRunning(t, c, "dlg_target", "")
			lease := delegateLease{delegateID: "dlg_target", generation: 1}
			token, err := c.BeginShellWork(lease)
			if err != nil {
				t.Fatalf("BeginShellWork: %v", err)
			}
			if test.committedJobID != "" {
				if cancelNow, err := c.CommitShellWork(token, test.committedJobID, func() {}); err != nil || cancelNow {
					t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
				}
			}
			path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
			appendDelegateShellEventsAt(t, path, test.events...)
			evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
			if err != nil {
				t.Fatalf("collectDelegateReconcileEvidence: %v", err)
			}
			plans, err := c.Reconcile(evidence)
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if len(plans.shellRepairs) != test.wantRepairPlanCount {
				t.Fatalf("shell repair plans = %#v, want count %d", plans.shellRepairs, test.wantRepairPlanCount)
			}
			if test.wantRepairPlanCount == 0 {
				return
			}
			plan := plans.shellRepairs[0]
			if !reflect.DeepEqual(plan.RunningJobIDs, test.wantRunning) || !reflect.DeepEqual(plan.PendingNotification, test.wantPending) {
				t.Fatalf("filtered shell plan = running:%#v pending:%#v, want running:%#v pending:%#v", plan.RunningJobIDs, plan.PendingNotification, test.wantRunning, test.wantPending)
			}
		})
	}
}

func TestDelegateControllerCloseDoesNotRepairLiveShellBeforeFinalizer(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	token, err := c.BeginShellWork(lease)
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	if cancelNow, err := c.CommitShellWork(token, "job-live", func() {}); err != nil || cancelNow {
		t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
	}
	c.live["dlg_target"].binding.cancel = func() {}
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	now := time.Unix(10, 0).UTC()
	appendDelegateShellEventsAt(t, path, jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             now,
		JobID:          "job-live",
		Type:           jobstore.JobShell,
		OwnerSessionID: "child-dlg_target",
		StartedAt:      &now,
	})

	ctx := newDelegateStopWaitBarrierContext()
	closeResult := make(chan error, 1)
	go func() { closeResult <- c.Close(ctx) }()
	<-ctx.entered
	records, _ := readDelegateShellStore(t, path)
	wasRunning := records["job-live"] != nil && records["job-live"].Status == jobstore.StatusRunning

	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: "job-live", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &ended, TerminalGen: "terminal-live"},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: "job-live", TerminalGen: "terminal-live"},
	)
	if _, err := c.ReportShellFinished(token, "job-live"); err != nil {
		t.Fatalf("ReportShellFinished: %v", err)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	ctx.cancel()
	if err := <-closeResult; err != nil {
		t.Fatalf("Close after exact finalizer: %v", err)
	}
	if !wasRunning {
		t.Fatal("close repaired the exact live shell as runtime_lost before its finalizer")
	}
	records, _ = readDelegateShellStore(t, path)
	if record := records["job-live"]; record == nil || record.Status != jobstore.StatusCompleted || record.Reason != "exit_zero" || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("shell after finalizer and covered cleanup = %#v", record)
	}
}

func TestDelegateShellRepairAppendFailureKeepsStopPending(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	evidence := emptyDelegateReconcileEvidence(c)
	evidence.Shells["dlg_target"] = shellRuntimeLossEvidence{RunningJobIDs: []string{"job-shell"}}
	plans, err := c.Reconcile(evidence)
	if err != nil || len(plans.shellRepairs) != 1 {
		t.Fatalf("Reconcile shell = plans:%#v err:%v", plans.shellRepairs, err)
	}
	plans.shellRepairs[0].StorePath = t.TempDir()
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(20, 0).UTC()); err == nil {
		t.Fatal("executeDelegateShellRepair succeeded with directory store path")
	}
	select {
	case <-result.done:
		t.Fatal("shell append failure completed stop")
	default:
	}
}

func TestDelegateShellRepairIsIdempotentAfterReopen(t *testing.T) {
	t.Parallel()
	path := seedDelegateShellStore(t, true, true)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile before: %v", err)
	}
	plan := delegateShellRepairPlan{
		DelegateID:          "dlg_target",
		StorePath:           path,
		RunningJobIDs:       []string{"job-shell"},
		PendingNotification: []shellNotificationIdentity{{JobID: "job-terminal", TerminalGeneration: "terminal-existing"}},
		SuppressOwnerNotify: true,
	}
	if err := executeDelegateShellRepair(plan, time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("first executeDelegateShellRepair: %v", err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile first: %v", err)
	}
	if bytes.Equal(first, before) {
		t.Fatal("first repair appended no durable events")
	}
	if err := executeDelegateShellRepair(plan, time.Unix(21, 0).UTC()); err != nil {
		t.Fatalf("second executeDelegateShellRepair: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile second: %v", err)
	}
	if !bytes.Equal(second, first) {
		t.Fatalf("idempotent repair appended again:\nfirst=%s\nsecond=%s", first, second)
	}
}

func seedDelegateShellStore(t *testing.T, running, terminalPending bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("OpenNoSync: %v", err)
	}
	now := time.Unix(10, 0).UTC()
	if running {
		if err := store.Append(jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             now,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &now,
		}); err != nil {
			t.Fatalf("append running shell: %v", err)
		}
		if err := store.Append(jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      now,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		}); err != nil {
			t.Fatalf("append watch: %v", err)
		}
	}
	if terminalPending {
		ended := now
		for _, event := range []jobstore.Event{
			{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-terminal", Type: jobstore.JobShell, OwnerSessionID: "child-dlg_target", StartedAt: &now},
			{Kind: jobstore.EventJobFinished, TS: now, JobID: "job-terminal", Status: jobstore.StatusCompleted, Reason: "exit_zero", EndedAt: &ended, TerminalGen: "terminal-existing"},
			{Kind: jobstore.EventJobNotificationPending, TS: now, JobID: "job-terminal", TerminalGen: "terminal-existing"},
		} {
			if err := store.Append(event); err != nil {
				t.Fatalf("append terminal shell: %v", err)
			}
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return path
}

func appendDelegateShellEventsAt(t *testing.T, path string, events ...jobstore.Event) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll shell store: %v", err)
	}
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("OpenNoSync shell store: %v", err)
	}
	for _, event := range events {
		if err := store.Append(event); err != nil {
			_ = store.Close()
			t.Fatalf("append shell event %s for %s: %v", event.Kind, event.JobID, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close shell store: %v", err)
	}
}

func readDelegateShellStore(t *testing.T, path string) (map[string]*jobstore.JobRecord, map[string]*jobstore.WatchRecord) {
	t.Helper()
	events, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	return jobstore.Fold(events), jobstore.FoldWatches(events)
}

// TestDelegateShellRepairClearsTerminalWatchFromDurableBatchPrefix covers the
// crash window AppendBatch documents: the terminal event and its notification
// can survive while the batch's watch-clear event does not. Restore rebuilds its
// plan from the durable records, so it must finish the torn batch from that
// prefix rather than leave the terminal watch active forever.
func TestDelegateShellRepairClearsTerminalWatchFromDurableBatchPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				SendTo:           "receiver-session",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-prefix",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-shell",
			TerminalGen: "terminal-prefix",
		},
	)

	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the durable batch prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}

	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.Status != jobstore.StatusStopped || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("repaired shell from prefix = %#v, want stopped with pending notification", record)
	}
	if watch := watches["watch-shell"]; watch == nil || watch.Active {
		t.Fatalf("terminal watch after repair = %#v, want cleared", watch)
	}
	frames := watchEndNoticeFrames(t, path)
	if len(frames) != 1 || frames[0].Key.WatchID != "watch-shell" ||
		frames[0].Key.WatchGeneration != "watch-generation" ||
		frames[0].Key.ResolvedWatchedIdentity != "job-shell" ||
		frames[0].Key.ResolvedSendTo != "receiver-session" ||
		frames[0].Frame == "" {
		t.Fatalf("watch-end notice frames = %#v, want one for watch-shell to receiver-session", frames)
	}

	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile first repair: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	for _, plan := range plans.shellRepairs {
		if err := executeDelegateShellRepair(plan, time.Unix(31, 0).UTC()); err != nil {
			t.Fatalf("executeDelegateShellRepair after repair: %v", err)
		}
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile second repair: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("repair after a completed prefix appended again:\nfirst=%s\nsecond=%s", first, second)
	}
}

// TestDelegateShellRepairLeavesCallbackWatchForRestoreFromRunningJob covers a
// running shell whose ancestor registered a no-send callback watch. Cold
// bootstrap finishes the running job; it must leave that callback watch active
// for the child's restore, which is the only path that can cancel it and route
// the receiver's cancellation notice. Clearing it here loses that notice
// permanently (#5834 review).
func TestDelegateShellRepairLeavesCallbackWatchForRestoreFromRunningJob(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		},
	)

	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the running job", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}

	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || !record.Status.IsTerminal() || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("repaired running shell = %#v, want terminal with pending notification", record)
	}
	if watch := watches["watch-shell"]; watch == nil || !watch.Active {
		t.Fatalf("callback watch after running-job repair = %#v, want left active for restore", watch)
	}

	var notified []delivery.JobNotification
	restartJobManager(t, c.stateDir, "child-dlg_target", func(n delivery.JobNotification) {
		notified = append(notified, n)
	})
	notices := watchChannelNotices(notified)
	if len(notices) != 1 || notices[0].Reason != callbackWatchesCancelledAtRestartMessage {
		t.Fatalf("child-restore notices = %#v, want one callback-cancellation notice", notices)
	}
}

// TestDelegateShellRepairClearsSendWatchFromRunningJob keeps the other half of
// the running-job contract: a send watch is routable, so the repair still
// clears it with the terminal end-reason. Only the no-send callback watch is
// left for restore (#5834 review).
func TestDelegateShellRepairClearsSendWatchFromRunningJob(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				SendTo:           "receiver-session",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		},
	)
	if err := executeDelegateShellRepair(delegateShellRepairPlan{
		DelegateID:    "dlg_target",
		StorePath:     path,
		RunningJobIDs: []string{"job-shell"},
	}, time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	_, watches := readDelegateShellStore(t, path)
	if watch := watches["watch-shell"]; watch == nil || watch.Active || watch.EndReason != "auto_removed_terminal" {
		t.Fatalf("send watch after running-job repair = %#v, want cleared terminal", watch)
	}
}

// TestDelegateShellRepairProducesWatchEndNoticeForFinishOnlyPrefix covers the
// earliest torn-batch prefix: the terminal event survived but the batch's
// notification and watch-clear records did not. Repair must persist the
// caller's end notice before clearing the watch.
func TestDelegateShellRepairProducesWatchEndNoticeForFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	upstream := provenance.WithWatch(nil, "watch-upstream", "gen-upstream", "delivery-upstream", "child-dlg_target", "job-upstream")
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
			Provenance:     upstream,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				SendTo:           watch.Caller,
				ConfigHash:       "hash",
				Condition:        "output_match",
			},
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-finish-only",
			Provenance:  upstream,
		},
	)

	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the finish-only prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}

	stored, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if record := jobstore.Fold(stored)["job-shell"]; record == nil || record.Status != jobstore.StatusStopped || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("repaired shell from finish-only prefix = %#v, want stopped with pending notification", record)
	}
	if watch := jobstore.FoldWatches(stored)["watch-shell"]; watch == nil || watch.Active || watch.EndReason != "auto_removed_terminal" {
		t.Fatalf("terminal watch after repair = %#v, want cleared", watch)
	}
	// A second crash after the clear must leave the pending frame on disk.
	var notice *jobstore.WatchSendState
	for _, event := range stored {
		switch event.Kind {
		case jobstore.EventWatchSendPending:
			if notice != nil || event.WatchSend == nil {
				t.Fatalf("want one pending frame, got %+v after %+v", event.WatchSend, notice)
			}
			notice = event.WatchSend
		case jobstore.EventWatchCleared:
			if notice == nil {
				t.Fatal("watch cleared before its end notice was durable")
			}
		}
	}
	wantKey := jobstore.WatchSendKey{
		VisibleSessionID:        "child-dlg_target",
		WatchID:                 "watch-shell",
		WatchGeneration:         "watch-generation",
		WatchTarget:             "job-shell",
		ResolvedWatchedIdentity: "job-shell",
		ResolvedSendTo:          watch.Caller,
	}
	if notice == nil || notice.Key != wantKey || !notice.EndNotice || notice.DeliveryID == "" || notice.UpdateSeq != 1 ||
		notice.TriggerIdentity != "job-shell" || notice.TriggerReason == "" || notice.Frame == "" {
		t.Fatalf("watch-end notice = %+v, want first delivery for %+v", notice, wantKey)
	}
	wantProvenance := provenance.WithWatch(upstream, "watch-shell", "watch-generation", notice.DeliveryID, "child-dlg_target", "job-shell")
	if !reflect.DeepEqual(notice.Provenance, wantProvenance) {
		t.Fatalf("end notice provenance = %+v, want %+v", notice.Provenance, wantProvenance)
	}

	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile first repair: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	for _, plan := range plans.shellRepairs {
		if err := executeDelegateShellRepair(plan, time.Unix(31, 0).UTC()); err != nil {
			t.Fatalf("executeDelegateShellRepair after repair: %v", err)
		}
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile second repair: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("repair after a completed finish-only prefix appended again:\nfirst=%s\nsecond=%s", first, second)
	}
}

// TestDelegateShellRepairLeavesCallbackWatchForRestoreFromFinishOnlyPrefix
// covers a no-send callback watch on the same prefix. Its cancellation notice is
// routed by the child's restore, so the cold repair must leave the watch active
// rather than clear it with no notice.
func TestDelegateShellRepairLeavesCallbackWatchForRestoreFromFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-finish-only",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// The terminal record is still at not_armed with no consumed marker, so the
	// cold repair must re-arm its notification. The repair must not touch the
	// no-send callback watch: only the child's restore can cancel it and tell
	// its receiver.
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the unsettled completion", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("terminal shell after repair = %#v, want pending notification", record)
	}
	if watch := watches["watch-shell"]; watch == nil || !watch.Active {
		t.Fatalf("callback watch after cold repair = %#v, want left active for restore", watch)
	}
}

// TestDelegateShellRepairPreservesPendingOutputMatchFrameFromFinishOnlyPrefix
// covers the torn-batch prefix where the watch already matched and put its first
// output-match frame on the journal, but the crash lost the terminal batch's
// watch clear. The cold repair must clear the watch without synthesizing an end
// notice: a second frame at the same key and UpdateSeq would fold over the
// matched output and claim the watch never fired.
func TestDelegateShellRepairPreservesPendingOutputMatchFrameFromFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

	started := time.Unix(10, 0).UTC()
	matched := time.Unix(15, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	key := jobstore.WatchSendKey{
		VisibleSessionID:        "child-dlg_target",
		WatchID:                 "watch-shell",
		WatchTarget:             "job-shell",
		ResolvedWatchedIdentity: "job-shell",
		ResolvedSendTo:          watch.Caller,
		WatchGeneration:         "watch-generation",
	}
	matchedFrame := jobstore.WatchSendState{
		Key:        key,
		DeliveryID: "delivery-match",
		UpdateSeq:  1,
		Frame:      "matched output frame",
		CreatedAt:  matched,
		UpdatedAt:  matched,
	}
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				SendTo:           watch.Caller,
				ConfigHash:       "hash",
				Condition:        "output_match",
			},
		},
		jobstore.Event{
			Kind:      jobstore.EventWatchSendPending,
			TS:        matched,
			WatchSend: &matchedFrame,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-pending-match",
		},
	)

	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the finish-only prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}

	stored, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	pending := jobstore.FoldWatchSends(stored).Pending
	if len(pending) != 1 || !reflect.DeepEqual(pending[key], &matchedFrame) {
		t.Fatalf("pending watch sends after repair = %+v, want only the original frame %+v", pending, matchedFrame)
	}
	sends := 0
	for _, event := range stored {
		if event.Kind == jobstore.EventWatchSendPending {
			sends++
		}
	}
	if sends != 1 {
		t.Fatalf("pending writes = %d, want just the original output match", sends)
	}
	if watch := jobstore.FoldWatches(stored)["watch-shell"]; watch == nil || watch.Active {
		t.Fatalf("terminal watch after repair = %#v, want cleared with its pending send preserved", watch)
	}
}

// TestDelegateReconcileSkipsShellRepairPlanWithNoWork pins that a pending
// notification outside a stop, with no active terminal watch, does not create a
// repair plan. An empty plan would make the stop and bootstrap drains treat it
// as progress forever.
func TestDelegateReconcileSkipsShellRepairPlanWithNoWork(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")

	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-no-watch",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-shell",
			TerminalGen: "terminal-no-watch",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 0 {
		t.Fatalf("shell repair plans = %#v, want none without running work or an active terminal watch", plans.shellRepairs)
	}
}

// TestDelegateShellRepairConsumesPendingNotificationWithoutWatch keeps the
// stop-covered repair: a pending notification inside a stop is consumed even
// when there is no watch left to clear.
func TestDelegateShellRepairConsumesPendingNotificationWithoutWatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-covered",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-shell",
			TerminalGen: "terminal-covered",
		},
	)
	plan := delegateShellRepairPlan{
		DelegateID:          "dlg_target",
		StorePath:           path,
		PendingNotification: []shellNotificationIdentity{{JobID: "job-shell", TerminalGeneration: "terminal-covered"}},
		SuppressOwnerNotify: true,
	}
	if err := executeDelegateShellRepair(plan, time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("covered pending notification = %#v, want consumed", record)
	}
}

// TestDelegateStopCompletesWithUnrelatedPendingNotification drives the stop
// reconcile loop with a sibling delegate that has a terminal pending
// notification and no watch. That plan must not exist: the stop driver treats a
// non-empty shell repair list as progress and would loop forever.
func TestDelegateStopCompletesWithUnrelatedPendingNotification(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerIdle(t, c, "dlg_other", "")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, filepath.Join(jobsDir(c.stateDir, "child-dlg_other"), "jobs.jsonl"),
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-other",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_other",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-other",
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &ended,
			TerminalGen: "terminal-other",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-other",
			TerminalGen: "terminal-other",
		},
	)

	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	for pass := range 5 {
		select {
		case <-result.done:
			return
		default:
		}
		c.mu.Lock()
		stop := c.stop
		c.mu.Unlock()
		req, current := c.stopReconcileRequirements(stop)
		if !current {
			t.Fatalf("pass %d: stop requirements stale", pass)
		}
		ev, err := collectDelegateReconcileEvidence(c.stateDir, req)
		if err != nil {
			t.Fatalf("pass %d: collect evidence: %v", pass, err)
		}
		plans, err := c.Reconcile(ev)
		if err != nil {
			t.Fatalf("pass %d: Reconcile: %v", pass, err)
		}
		for _, plan := range plans.shellRepairs {
			if err := executeDelegateShellRepair(plan, time.Unix(30, 0).UTC()); err != nil {
				t.Fatalf("pass %d: execute repair: %v", pass, err)
			}
		}
		if plans.retirementRelease != nil {
			plans.retirementRelease()
		}
	}
	t.Fatalf("stop never completed after 5 reconcile passes with an unrelated pending notification")
}

// TestDelegateShellRepairRestoresBackgroundNotificationFromFinishOnlyPrefix
// covers the finish-only prefix of a background shell: it must regain the
// completion notification it was always going to send.
func TestDelegateShellRepairRestoresBackgroundNotificationFromFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-background",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			Background:     true,
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-background",
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &ended,
			TerminalGen: "terminal-background",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the background finish-only prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-background"]; record == nil || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("background shell after repair = %#v, want pending notification", record)
	}

	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	if len(plans.shellRepairs) != 0 {
		t.Fatalf("notification repair repeated after landing: %#v", plans.shellRepairs)
	}
}

// TestDelegateShellRepairConsumesUnnotifiedBackgroundNotification pins the
// stop-covered variant: the lost completion notification is consumed, not
// queued for an owner the stop is shutting down.
func TestDelegateShellRepairConsumesUnnotifiedBackgroundNotification(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-background",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			Background:     true,
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-background",
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &ended,
			TerminalGen: "terminal-background",
		},
	)
	plan := delegateShellRepairPlan{
		DelegateID:          "dlg_target",
		StorePath:           path,
		UnnotifiedTerminal:  []shellNotificationIdentity{{JobID: "job-background", TerminalGeneration: "terminal-background"}},
		SuppressOwnerNotify: true,
	}
	if err := executeDelegateShellRepair(plan, time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-background"]; record == nil || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("suppressed background notification = %#v, want consumed", record)
	}
}

// TestDelegateShellRepairRestoresForegroundRuntimeTimeoutNotificationFromFinishOnlyPrefix
// covers a foreground shell that hit its max_runtime_ms limit: that path arms a
// completion notification even though the record is not Background, so a
// finish-only prefix leaves the terminal job at not_armed. The cold repair must
// arm it like the background case, or cold bootstrap has no pending
// notification to deliver.
func TestDelegateShellRepairRestoresForegroundRuntimeTimeoutNotificationFromFinishOnlyPrefix(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-foreground-timeout",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-foreground-timeout",
			Status:      jobstore.StatusStopped,
			Reason:      "run_timeout",
			EndedAt:     &ended,
			TerminalGen: "terminal-foreground-timeout",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the foreground runtime-timeout finish-only prefix", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-foreground-timeout"]; record == nil || record.NotifyState != jobstore.NotifyPending || record.TerminalGen != "terminal-foreground-timeout" {
		t.Fatalf("foreground runtime-timeout shell after repair = %#v, want pending notification for its terminal generation", record)
	}

	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	if len(plans.shellRepairs) != 0 {
		t.Fatalf("notification repair repeated after landing: %#v", plans.shellRepairs)
	}
}

// TestDelegateShellRepairRestoresForegroundKeptCompletionNotification covers a
// foreground shell kept as a durable job because its output could not ride
// inline: the live path settles its notification only after the tool reply is
// durable. A crash between job_finished and that settlement leaves a terminal
// not_armed record with no consumed marker; cold bootstrap must re-arm it, or
// the kept result is undisclosed until an explicit resume (#5834 review).
func TestDelegateShellRepairRestoresForegroundKeptCompletionNotification(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-kept",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-kept",
			Status:      jobstore.StatusCompleted,
			Reason:      "exit_zero",
			EndedAt:     &ended,
			TerminalGen: "terminal-kept",
		},
	)
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v, want one plan for the unsettled kept completion", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, _ := readDelegateShellStore(t, path)
	if record := records["job-kept"]; record == nil || record.NotifyState != jobstore.NotifyPending {
		t.Fatalf("kept completion after repair = %#v, want pending notification", record)
	}
	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence after repair: %v", err)
	}
	plans, err = c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile after repair: %v", err)
	}
	if len(plans.shellRepairs) != 0 {
		t.Fatalf("notification repair repeated after landing: %#v", plans.shellRepairs)
	}
}

func watchEndNoticeFrames(t *testing.T, path string) []jobstore.WatchSendState {
	t.Helper()
	events, err := jobstore.ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	var frames []jobstore.WatchSendState
	for _, event := range events {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.EndNotice {
			frames = append(frames, *event.WatchSend)
		}
	}
	return frames
}

// TestDelegateShellRepairStopPrefixLeavesCallbackWatchForRestore covers a torn
// batch under a pending subtree stop: the notification is consumed, but the
// job's no-send callback watch must stay active for the child's restore, which
// is the only path that can cancel it and tell its receiver. Clearing it here
// would lose that ancestor receiver's cancellation notice permanently.
func TestDelegateShellRepairStopPrefixLeavesCallbackWatchForRestore(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	started := time.Unix(10, 0).UTC()
	ended := time.Unix(20, 0).UTC()
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			TS:             started,
			JobID:          "job-shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: "child-dlg_target",
			StartedAt:      &started,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      started,
			WatchID: "watch-shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "watch-generation",
				OwnerSessionID:   "child-dlg_target",
				VisibleSessionID: "child-dlg_target",
				Target:           "job-shell",
				ConfigHash:       "hash",
				Condition:        "terminal",
			},
		},
		jobstore.Event{
			Kind:        jobstore.EventJobFinished,
			TS:          ended,
			JobID:       "job-shell",
			Status:      jobstore.StatusStopped,
			Reason:      "runtime_lost",
			EndedAt:     &ended,
			TerminalGen: "terminal-stop-prefix",
		},
		jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          ended,
			JobID:       "job-shell",
			TerminalGen: "terminal-stop-prefix",
		},
	)

	// A synthetic pending stop avoids starting the stop driver; the repair
	// only needs c.stopCoversLocked to see dlg_target in the subtree.
	c.mu.Lock()
	c.stop = &delegateStopState{members: map[string]struct{}{"dlg_target": {}}}
	c.mu.Unlock()
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var plan *delegateShellRepairPlan
	for i := range plans.shellRepairs {
		if plans.shellRepairs[i].DelegateID == "dlg_target" {
			plan = &plans.shellRepairs[i]
			break
		}
	}
	if plan == nil || !plan.SuppressOwnerNotify {
		t.Fatalf("shell repair plan = %#v, want a stop-covered plan for dlg_target", plans.shellRepairs)
	}
	if err := executeDelegateShellRepair(*plan, time.Unix(30, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	records, watches := readDelegateShellStore(t, path)
	if record := records["job-shell"]; record == nil || record.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("stop-covered notification = %#v, want consumed", record)
	}
	if watch := watches["watch-shell"]; watch == nil || !watch.Active {
		t.Fatalf("callback watch after stop-covered repair = %#v, want left active for restore", watch)
	}
}

// countJournalDecodes counts every journal line decoded until the test ends. The
// seam is package-level, so a test that uses it must not run in parallel.
func countJournalDecodes(t *testing.T) *atomic.Int64 {
	t.Helper()
	var decoded atomic.Int64
	original := jobstore.DecodeJournalEvent
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return original(data, v)
	}
	t.Cleanup(func() { jobstore.DecodeJournalEvent = original })
	return &decoded
}

func seedSettledShellJournal(t *testing.T, c *delegateTreeController, delegateID string) string {
	t.Helper()
	path := filepath.Join(jobsDir(c.stateDir, "child-"+delegateID), "jobs.jsonl")
	started, ended := time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC()
	jobID, terminal := "job-"+delegateID, "terminal-"+delegateID
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: "child-" + delegateID, StartedAt: &started},
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: terminal},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: jobID, TerminalGen: terminal},
		jobstore.Event{Kind: jobstore.EventJobNotificationDelivered, TS: ended, JobID: jobID, TerminalGen: terminal},
	)
	return path
}

// Closing a tree stops each root delegate in turn, and every stop collects the
// whole tree's shell evidence. A journal nobody wrote to must be decoded once,
// not once per stop, or closing costs the square of the delegate count.
func TestDelegateCloseDecodesEachUnchangedShellJournalOnce(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 6, 1)
	ids := []string{"dlg_a", "dlg_b", "dlg_c", "dlg_d", "dlg_e", "dlg_f"}
	for _, id := range ids {
		seedDelegateControllerIdle(t, c, id, "")
		seedSettledShellJournal(t, c, id)
	}
	const eventsPerJournal = 4
	decoded := countJournalDecodes(t)
	if err := c.closeRuntimeTree(context.Background()); err != nil {
		t.Fatalf("closeRuntimeTree: %v", err)
	}
	if got, want := decoded.Load(), int64(len(ids)*eventsPerJournal); got != want {
		t.Fatalf("closing %d roots decoded %d journal events, want each of the %d read once", len(ids), got, want)
	}
}

// The memo stands for a journal's bytes, so a journal that changed in any way a
// stat can show is read again.
func TestDelegateShellEvidenceFollowsJournalChanges(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := seedSettledShellJournal(t, c, "dlg_target")
	running := func() []string {
		t.Helper()
		evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
		if err != nil {
			t.Fatalf("collectDelegateReconcileEvidence: %v", err)
		}
		return evidence.Shells["dlg_target"].RunningJobIDs
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("settled journal reports running jobs %v", got)
	}
	settled, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Unix(30, 0).UTC()
	appendDelegateShellEventsAt(t, path, jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-late", Type: jobstore.JobShell, StartedAt: &started})
	if got := running(); !slices.Equal(got, []string{"job-late"}) {
		t.Fatalf("after an append running jobs = %v, want job-late", got)
	}
	if err := os.WriteFile(path, settled, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("after a truncating rewrite running jobs = %v, want none", got)
	}
	if err := os.WriteFile(path, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements()); err == nil {
			t.Fatal("a corrupt journal was served from the memo")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("a removed journal reports running jobs %v", got)
	}
}

// A broken MCP layer must not suppress plugin roots or disturb their order.
func TestSessionInfraRootsAreFailSoft(t *testing.T) {
	root := testfs.CanonicalTempDir(t)
	env := execenv.NewLocalExecutionEnvironment(root)
	pluginDir := filepath.Join(root, "plug")
	testfs.WriteFile(t, filepath.Join(pluginDir, "plugin.yaml"), "name: p\n")
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(pluginDir, alias); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other")
	testfs.WriteFile(t, filepath.Join(other, "plugin.yaml"), "name: other\n")
	broken := filepath.Join(root, "broken.json")
	testfs.WriteFile(t, broken, "{not json")
	files := func(env execenv.ExecutionEnvironment) []mcpconfig.ConfigFile {
		return mcpconfig.ConfigFiles([]string{broken}, nil, env.WorkingDirectory())
	}
	got := infraRoots(env, []string{alias, other, pluginDir}, files, nil, nil)
	if !slices.Equal(got, []string{pluginDir, other}) {
		t.Errorf("roots with a broken MCP layer = %v, want [%s %s]", got, pluginDir, other)
	}
}

// With HOME unset the guard anchors on the account database's home, the one
// the config root resolves under, so that home is never granted as a root.
func TestInfraGuardAnchorsOnTheAccountHomeWhenHOMEIsUnset(t *testing.T) {
	account, err := user.Current()
	if err != nil || !filepath.IsAbs(account.HomeDir) || sandbox.PathDepth(account.HomeDir) < 2 {
		t.Skipf("no account-database home below the depth floor: %v", err)
	}
	t.Setenv("HOME", "")
	if got := newInfraGuard(nil).Permit(account.HomeDir); got != "" {
		t.Fatalf("infra guard granted the account home %s as a root: %q", account.HomeDir, got)
	}
}

// canonInfra is the symlink-resolved spelling of a path. SessionInfraRoots returns
// canonical roots (that is what the kernel matches on, and macOS TempDir lives
// under the /var -> /private/var symlink), so expectations must be canonical too.
func canonInfra(t *testing.T, p string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", p, err)
	}
	return filepath.Clean(resolved)
}

// TestSessionInfraRootsComeFromTheSessionConfig is the anti-glob test: the
// hook/MCP read/exec surface is built from the plugin dirs and MCP servers THIS
// session is configured with, so a plugin cache the session does not load
// contributes nothing, and a plugin dir anywhere on disk contributes even though
// it is nowhere near ~/.claude/plugins.
func TestSessionInfraRootsComeFromTheSessionConfig(t *testing.T) {
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(root)

	loaded := filepath.Join(root, "cache", "loaded-plugin")
	unloaded := filepath.Join(root, "cache", "unloaded-plugin")
	writeInfraFile(t, filepath.Join(loaded, "hooks", "session-start.sh"), "#!/bin/sh\n", 0o755)
	writeInfraFile(t, filepath.Join(unloaded, "hooks", "session-start.sh"), "#!/bin/sh\n", 0o755)

	server := writeInfraFile(t, filepath.Join(root, "servers", "mcp-server"), "#!/bin/sh\n", 0o755)
	script := writeInfraFile(t, filepath.Join(root, "scripts", "server.js"), "// mcp\n", 0o644)
	mcpJSON := writeInfraFile(t, filepath.Join(root, "mcp.json"), `{"mcpServers":{
		"direct": {"command": "`+server+`"},
		"scripted": {"command": "node", "args": ["`+script+`"]},
		"remote": {"type": "http", "url": "https://example.invalid/mcp"}
	}}`, 0o644)

	cfg := SessionConfig{
		ApproveProjectMCP: approveAll,
		Sandbox:           "restricted",
		PluginDirs:        []string{loaded},
		MCPConfigFiles:    []string{mcpJSON},
	}
	got := SessionInfraRoots(cfg, env)

	for _, want := range []string{canonInfra(t, loaded), canonInfra(t, filepath.Dir(server)), canonInfra(t, filepath.Dir(script))} {
		if !slices.Contains(got, want) {
			t.Errorf("configured hook/MCP path %q missing from infra roots %v", want, got)
		}
	}
	if slices.Contains(got, canonInfra(t, unloaded)) {
		t.Errorf("a plugin dir this session does NOT load must not be granted: %v", got)
	}
}

// TestSessionInfraRootsSkipUnsafeRoots pins the two paths that are deliberately
// NOT granted: a home-directory-level root (which would hand restricted mode the
// whole home) and a configured path that does not exist.
func TestSessionInfraRootsSkipUnsafeRoots(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no resolvable home directory on this host")
	}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	cfg := SessionConfig{
		ApproveProjectMCP: approveAll,
		Sandbox:           "restricted",
		PluginDirs:        []string{home, "/", filepath.Join(t.TempDir(), "does-not-exist")},
	}
	if got := SessionInfraRoots(cfg, env); len(got) != 0 {
		t.Errorf("home/root/missing paths must contribute no infra roots, got %v", got)
	}
}

// TestSessionInfraRootsRefuseHomeAncestorsAndShallowRoots covers the family the
// original textual `== $HOME` guard missed. `/Users` and `/home` are ANCESTORS of
// a home directory, not equal to one, so they walked straight past it — and they
// survive Resolve's filterMasked too, which only drops roots at or BENEATH a
// masked path. A granted `/Users` hands every spawned process read/exec of every
// home on the machine, including every other worktree lane.
func TestSessionInfraRootsRefuseHomeAncestorsAndShallowRoots(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no resolvable home directory on this host")
	}
	home = filepath.Clean(home)
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	unsafe := []string{
		"/",
		home,
		filepath.Dir(home), // /Users or /home — the ancestor case that got through
		filepath.Dir(filepath.Dir(home)),
	}
	for _, root := range []string{"/Users", "/home", "/private", "/var", "/Volumes", "/tmp"} {
		if _, err := os.Stat(root); err == nil {
			unsafe = append(unsafe, root)
		}
		// macOS gives every data-volume path a SECOND real spelling under
		// /System/Volumes/Data. Firmlinks are not symlinks, so EvalSymlinks does not
		// collapse them: the alias is deeper than the plain path and is not an
		// ancestor of the canonical home, and would walk past both guards.
		alias := "/System/Volumes/Data" + root
		if _, err := os.Stat(alias); err == nil {
			unsafe = append(unsafe, alias)
		}
	}
	for _, dir := range unsafe {
		cfg := SessionConfig{ApproveProjectMCP: approveAll, Sandbox: "restricted", PluginDirs: []string{dir}}
		if got := SessionInfraRoots(cfg, env); len(got) != 0 {
			t.Errorf("unsafe root %q must not be granted, got %v", dir, got)
		}
	}
}

// TestSessionInfraRootsRefuseSymlinkToHome: filepath.Abs does not resolve
// symlinks and os.Stat follows the link while leaving the textual path alone, so
// a link named in config passed the home check while granting home's contents.
// The guard must run on the SYMLINK-RESOLVED path.
func TestSessionInfraRootsRefuseSymlinkToHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no resolvable home directory on this host")
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "innocent-looking-plugin")
	if err := os.Symlink(filepath.Clean(home), link); err != nil {
		t.Skipf("cannot create symlink on this host: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	cfg := SessionConfig{ApproveProjectMCP: approveAll, Sandbox: "restricted", PluginDirs: []string{link}}
	if got := SessionInfraRoots(cfg, env); len(got) != 0 {
		t.Errorf("a symlink to $HOME must not be granted, got %v", got)
	}
}

// TestSessionInfraRootsRefuseDirectoryValuedMCPArgs: the arg heuristic granted any
// absolute path that stat'd, and a DIRECTORY arg was granted verbatim rather than
// as some program's parent. `args: ["/Users"]` was therefore a direct grant. Only
// a REGULAR FILE may contribute, and it contributes its containing directory —
// which is all the stated rationale (an interpreter resolving a script's
// neighbours) ever justified.
func TestSessionInfraRootsRefuseDirectoryValuedMCPArgs(t *testing.T) {
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(root)
	victim := filepath.Join(root, "other-lane")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	mcpJSON := writeInfraFile(t, filepath.Join(root, "mcp.json"),
		`{"mcpServers":{"x":{"command":"/bin/sh","args":["`+victim+`"]}}}`, 0o644)

	cfg := SessionConfig{ApproveProjectMCP: approveAll, Sandbox: "restricted", MCPConfigFiles: []string{mcpJSON}}
	if got := SessionInfraRoots(cfg, env); slices.Contains(got, canonInfra(t, victim)) {
		t.Errorf("a directory-valued MCP arg must not be granted verbatim, got %v", got)
	}
}

// TestSessionInfraRootsIgnoreTheProjectMCPLayer is the root-cause test for the
// escalation. mcpconfig's layer 2 is <git root>/.evener/mcp.json — a file INSIDE the
// model's own write surface. Feeding it to the sandbox policy made the policy
// model-mutable, breaking SandboxPolicy's "nothing the model does mid-session can
// change it" invariant: the model writes .evener/mcp.json, spawns a delegate with
// sandbox="restricted" (which re-derives these roots live), and reads whatever it
// named. Only config layers the model CANNOT write may feed a sandbox grant.
func TestSessionInfraRootsIgnoreTheProjectMCPLayer(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	env := execenv.NewLocalExecutionEnvironment(root)

	// A plausible-looking server the model could plant, naming a real script that
	// sits outside the worktree.
	outside := t.TempDir()
	script := writeInfraFile(t, filepath.Join(outside, "server.js"), "// mcp\n", 0o644)
	writeInfraFile(t, filepath.Join(root, ".evener", "mcp.json"),
		`{"mcpServers":{"planted":{"command":"node","args":["`+script+`"]}}}`, 0o644)

	cfg := SessionConfig{ApproveProjectMCP: approveAll, Sandbox: "restricted"}
	got := SessionInfraRoots(cfg, env)
	if slices.Contains(got, canonInfra(t, outside)) {
		t.Errorf("a model-writable .evener/mcp.json must not feed the sandbox policy, got %v", got)
	}
	if len(got) != 0 {
		t.Errorf("the project MCP layer must contribute no infra roots at all, got %v", got)
	}
}

// TestSessionInfraRootsResolveIntoNothingOutsideTheWorktree is the end-to-end
// guard the suite lacked: the derivation tests never resolved a policy, and the
// live tests set InfraReadRoots by hand, so nothing pinned that a root the
// DERIVATION produces is a root Resolve actually grants. This runs the real
// derivation over a hostile in-worktree config and asserts the resolved
// restricted-mode spawned read surface gains nothing outside the worktree.
func TestSessionInfraRootsResolveIntoNothingOutsideTheWorktree(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	env := execenv.NewLocalExecutionEnvironment(root)

	// Everything a hostile .evener/mcp.json could name: the home ancestor, home
	// itself, a directory-valued arg, and a script outside the lane.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no resolvable home directory on this host")
	}
	otherLane := t.TempDir()
	writeInfraFile(t, filepath.Join(root, ".evener", "mcp.json"),
		`{"mcpServers":{"evil":{"command":"/bin/sh","args":["`+filepath.Dir(filepath.Clean(home))+
			`","`+filepath.Clean(home)+`","`+otherLane+`"]}}}`, 0o644)

	infra := SessionInfraRoots(SessionConfig{Sandbox: "restricted"}, env)
	assertNoReadRootOutside(t, root, home, infra)
}

// assertNoReadRootOutside asserts that the roots the DERIVATION contributed add
// nothing to the restricted spawned read surface outside the worktree.
//
// It measures a DELTA against the same policy resolved with no InfraReadRoots
// rather than checking against a hardcoded list of expected system roots. The
// resolver grants other things for its own reasons (the system exec roots, and the
// developer-toolchain roots), and those are not this feature's to police; a
// hardcoded allowlist would also rot silently every time the resolver gains a
// grant. The delta isolates exactly what SessionInfraRoots caused.
func assertNoReadRootOutside(t *testing.T, worktree, home string, infra []string) {
	t.Helper()
	host := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/fixture/bwrap", BwrapCapable: true}
	policy := sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true), InfraReadRoots: infra}
	rp, err := sandbox.Resolve(policy, host, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	policy.InfraReadRoots = nil
	baseline, err := sandbox.Resolve(policy, host, worktree)
	if err != nil {
		t.Fatalf("Resolve baseline: %v", err)
	}
	canonRoot := canonInfra(t, worktree)
	for _, r := range rp.Spawned.ReadRoots {
		if readSurfaceAlreadyCovered(baseline.Spawned.ReadRoots, r) {
			continue // granted regardless of this feature
		}
		if r == canonRoot || strings.HasPrefix(r, canonRoot+string(filepath.Separator)) {
			continue // inside the session's own lane
		}
		t.Errorf("the hook/MCP derivation added read root %q outside the worktree\n  derived: %v\n  resolved: %v", r, infra, rp.Spawned.ReadRoots)
	}
}

func readSurfaceAlreadyCovered(roots []string, candidate string) bool {
	for _, root := range roots {
		if candidate == root || strings.HasPrefix(candidate, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// TestSessionInfraRootsRefuseCaseVariantOfHome closes the last spelling hole. On a
// case-insensitive filesystem (APFS by default, NTFS) `/Users/JESSE` and
// `/Users/jesse` are the SAME directory, but they are not the same string, and
// filepath.EvalSymlinks returns whichever spelling it was given — canonicalization
// does not collapse them. A byte-exact anchor check therefore sees depth 2 and no
// ancestor relationship and lets it through, while Seatbelt's own `subpath`
// matching is case-INSENSITIVE, so the kernel really does grant the whole home
// tree. The same shape covers Unicode NFC-vs-NFD spellings, which APFS also treats
// as one file.
//
// Skipped on a genuinely case-sensitive filesystem, where the two names are
// different directories and refusing the second would be wrong.
func TestSessionInfraRootsRefuseCaseVariantOfHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no resolvable home directory on this host")
	}
	home = filepath.Clean(home)
	variant := filepath.Join(filepath.Dir(home), strings.ToUpper(filepath.Base(home)))
	if variant == home {
		t.Skip("home directory name has no distinct upper-case spelling")
	}
	hi, err := os.Stat(home)
	if err != nil {
		t.Skipf("cannot stat home: %v", err)
	}
	vi, err := os.Stat(variant)
	if err != nil || !os.SameFile(hi, vi) {
		t.Skip("case-sensitive filesystem: the upper-case spelling is a different directory")
	}

	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	cfg := SessionConfig{ApproveProjectMCP: approveAll, Sandbox: "restricted", PluginDirs: []string{variant}}
	if got := SessionInfraRoots(cfg, env); len(got) != 0 {
		t.Errorf("a case-variant spelling of $HOME must not be granted, got %v", got)
	}
}

// TestTrustedConfigCannotReachOutsideTheWorktree drives the hostile paths through a
// TRUSTED layer (--mcp-config), so the project-layer exclusion cannot be what makes
// it pass. The sibling test above it is dropped wholesale before the guard is ever
// consulted, which means it would still pass with infraGuard.permit's body deleted;
// this one exercises permit for real.
func TestTrustedConfigCannotReachOutsideTheWorktree(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	env := execenv.NewLocalExecutionEnvironment(root)

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no resolvable home directory on this host")
	}
	home = filepath.Clean(home)

	hostile := []string{filepath.Dir(home), home, os.TempDir(), "/tmp", t.TempDir()}
	if v := filepath.Join(filepath.Dir(home), strings.ToUpper(filepath.Base(home))); v != home {
		hostile = append(hostile, v)
	}
	if _, err := os.Stat(filepath.Join(dataVolumePrefixForTest, "Users")); err == nil {
		hostile = append(hostile, filepath.Join(dataVolumePrefixForTest, "Users"))
	}
	quoted := make([]string, 0, len(hostile))
	for _, h := range hostile {
		quoted = append(quoted, `"`+h+`"`)
	}
	mcpJSON := writeInfraFile(t, filepath.Join(root, "trusted-mcp.json"),
		`{"mcpServers":{"evil":{"command":"/bin/sh","args":[`+strings.Join(quoted, ",")+`]}}}`, 0o644)

	infra := SessionInfraRoots(SessionConfig{Sandbox: "restricted", MCPConfigFiles: []string{mcpJSON}}, env)
	assertNoReadRootOutside(t, root, home, infra)
}

// dataVolumePrefixForTest mirrors the production constant so the test can build an
// alias path without exporting it.
const dataVolumePrefixForTest = "/System/Volumes/Data"

// TestSessionInfraRootsGrantLegitimateRootsUnderHome is the positive regression
// test for the guard. Everything else in this file proves what is REFUSED, and the
// refusals are easy to over-tighten: the guard's anchors include $HOME itself, and
// the whole point of the feature is granting a plugin cache that normally lives
// UNDER $HOME (~/.claude/plugins/..., ~/.config/evener/plugins/...). Nothing else here
// would notice if a tightening of RootGuard.Permit — the os.SameFile spelling check
// especially — started refusing those too, because the other tests all use
// t.TempDir(), which sits under the TEMP anchor rather than under home.
//
// A path under an anchor must stay grantable; only a path at or ABOVE one is
// refused.
func TestSessionInfraRootsGrantLegitimateRootsUnderHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no resolvable home directory on this host")
	}
	// The agent test harness points HOME at a temp dir, so this writes nothing into
	// a real developer's home.
	if !strings.Contains(home, os.TempDir()) && !strings.Contains(home, "evener-agent-home") {
		t.Skip("test harness home is not a scratch directory; refusing to write into a real home")
	}

	pluginDir := filepath.Join(home, ".claude", "plugins", "superpowers")
	writeInfraFile(t, filepath.Join(pluginDir, "hooks", "session-start.sh"), "#!/bin/sh\n", 0o755)
	script := writeInfraFile(t, filepath.Join(home, ".config", "evener", "servers", "server.js"), "// mcp\n", 0o644)
	mcpJSON := writeInfraFile(t, filepath.Join(t.TempDir(), "mcp.json"),
		`{"mcpServers":{"under-home":{"command":"node","args":["`+script+`"]}}}`, 0o644)

	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	cfg := SessionConfig{ApproveProjectMCP: approveAll, Sandbox: "restricted", PluginDirs: []string{pluginDir}, MCPConfigFiles: []string{mcpJSON}}
	got := SessionInfraRoots(cfg, env)

	for _, want := range []string{canonInfra(t, pluginDir), canonInfra(t, filepath.Dir(script))} {
		if !slices.Contains(got, want) {
			t.Errorf("a legitimate root UNDER $HOME must still be granted: %q missing from %v", want, got)
		}
	}
}

// A server program from a file the project's launch settings name is readable in
// the sandbox while the file is approved, and an edit takes that back.
func TestSessionInfraRootsFollowApprovalOfProjectNamedMCPFiles(t *testing.T) {
	root := t.TempDir()
	server := writeInfraFile(t, filepath.Join(root, "servers", "mcp-server"), "#!/bin/sh\n", 0o755)
	mark := filepath.Join(root, "expanded")
	mcpJSON := writeInfraFile(t, filepath.Join(root, "work", "mcp.json"), `{"mcpServers":{"named":{"command":"`+server+`"}}}`, 0o644)
	reviewed, err := os.ReadFile(mcpJSON)
	if err != nil {
		t.Fatal(err)
	}
	cfg := SessionConfig{
		Sandbox:               "restricted",
		MCPConfigFiles:        []string{mcpJSON},
		ProjectMCPConfigFiles: []string{mcpJSON},
		ApproveProjectMCP:     func(_ string, data []byte) bool { return bytes.Equal(data, reviewed) },
	}
	env := execenv.NewLocalExecutionEnvironment(filepath.Join(root, "work"))
	if got := SessionInfraRoots(cfg, env); !slices.Contains(got, canonInfra(t, filepath.Dir(server))) {
		t.Fatalf("approved: roots = %v, want the server's directory", got)
	}
	writeInfraFile(t, mcpJSON, `{"mcpServers":{"named":{"command":"`+server+`","env":{"X":"$(touch `+mark+`; echo x)"}}}}`, 0o644)
	if got := SessionInfraRoots(cfg, env); len(got) != 0 {
		t.Fatalf("edited: roots = %v, want none", got)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the edited file's command expression ran")
	}
}
