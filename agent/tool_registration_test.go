package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestDelegateAdvertisesAgentTypeEnum(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxSubagentDepth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	sess.plugins.agents = map[string]plugin.Agent{
		"implementer": {Name: "implementer", Description: "implement"},
		"root-manager": {Name: "root-manager", Description: "manage agents", Tools: []string{
			"delegate",
		}},
		"explorer": {Name: "explorer", Description: "explore"},
	}
	sess.rebuildToolDefsCache()

	var delegate *llm.ToolDefinition
	defs := sess.ToolDefinitions()
	for i := range defs {
		if defs[i].Name == "delegate" {
			delegate = &defs[i]
			break
		}
	}
	if delegate == nil {
		t.Fatal("delegate not advertised")
	}

	props := delegate.Parameters["properties"].(map[string]any)
	agentType := props["agent_type"].(map[string]any)
	enum, ok := agentType["enum"].([]string)
	if !ok {
		t.Fatalf("agent_type enum = %T(%v), want []string", agentType["enum"], agentType["enum"])
	}
	// With allowance=2 (MaxSubagentDepth=2), the delegate-listing root-manager
	// type is grantable and must appear in the enum alongside non-delegate types.
	want := []string{"explorer", "implementer", "root-manager"}
	if !slices.Equal(enum, want) {
		t.Fatalf("agent_type enum = %v, want %v", enum, want)
	}
}

// TestAgentTypeRosterKeyedOnAllowance verifies that the roster is listed while
// the session may start delegates (allowance > 0), that it is filtered out at
// allowance 0, and that each role's advertised tools are the ones the session's
// default grant actually gives the child.
func TestAgentTypeRosterKeyedOnAllowance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	makeSession := func(allowance int) *Session {
		sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			MaxSubagentDepth: 1, // root default
		})
		if err != nil {
			t.Fatal(err)
		}
		// Override allowance directly (same-package test).
		sess.mu.Lock()
		sess.delegationAllowance = allowance
		sess.mu.Unlock()
		sess.plugins.agents = map[string]plugin.Agent{
			"implementer": {Name: "implementer", Description: "implement"},
			"coordinator": {Name: "coordinator", Description: "coordinates agents", Tools: []string{
				"delegate",
			}},
			"explorer": {Name: "explorer", Description: "explore"},
			"all":      {Name: "all", Description: "every tool", AllTools: true},
		}
		return sess
	}

	t.Run("allowance=1 advertises leaf tools", func(t *testing.T) {
		sess := makeSession(1)
		defer sess.Close()

		entries := sess.availableAgentEntries()
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name)
		}

		if !slices.Contains(names, "coordinator") {
			t.Errorf("availableAgentEntries: delegate-listing type %q missing at allowance=1; got %v", "coordinator", names)
		}

		typeNames := sess.delegateAgentTypeNames()
		if !slices.Contains(typeNames, "coordinator") {
			t.Errorf("delegateAgentTypeNames: delegate-listing type %q missing at allowance=1; got %v", "coordinator", typeNames)
		}

		// defaultDelegateGrant(1) is 0, so every delegate started here is a leaf:
		// the roles this roster offers must not claim the tools a leaf loses.
		for _, role := range []string{"coordinator", "all"} {
			tools := sess.defaultToolNamesForAgent(sess.plugins.agents[role])
			for _, name := range []string{"delegate", "manage_worktree", "model_list"} {
				if slices.Contains(tools, name) {
					t.Errorf("%s advertises %s at allowance=1, but a delegate started here gets allowance 0; tools %v", role, name, tools)
				}
			}
		}
		// The all-tools role's capability set must not advertise tools every
		// subagent loses at session init (#6080).
		if sess.reg.Get("urls_add") == nil {
			t.Fatal("session registry has no urls_add; the roster fixture cannot prove the strip")
		}
		allTools := sess.defaultToolNamesForAgent(sess.plugins.agents["all"])
		for _, tool := range []string{"ask_user", "urls_add", "urls_remove"} {
			if slices.Contains(allTools, tool) {
				t.Errorf("all-tools roster advertises %q; tools %v", tool, allTools)
			}
		}
	})

	t.Run("allowance=2 advertises delegation tools", func(t *testing.T) {
		sess := makeSession(2)
		defer sess.Close()

		// defaultDelegateGrant(2) is 1, so a delegate started here delegates in
		// turn and the roster must say so for the roles that carry the tool.
		coordinatorTools := sess.defaultToolNamesForAgent(sess.plugins.agents["coordinator"])
		if !slices.Contains(coordinatorTools, "delegate") {
			t.Errorf("coordinator does not advertise delegate at allowance=2; tools %v", coordinatorTools)
		}
		allTools := sess.defaultToolNamesForAgent(sess.plugins.agents["all"])
		for _, name := range []string{"delegate", "manage_worktree", "model_list"} {
			if !slices.Contains(allTools, name) {
				t.Errorf("all does not advertise %s at allowance=2; tools %v", name, allTools)
			}
		}
	})

	t.Run("allowance=0 filters delegate-listing type", func(t *testing.T) {
		sess := makeSession(0)
		defer sess.Close()

		entries := sess.availableAgentEntries()
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name)
		}

		if len(names) != 0 {
			t.Fatalf("availableAgentEntries: allowance=0 should advertise no agents; got %v", names)
		}
		if slices.Contains(names, "coordinator") {
			t.Errorf("availableAgentEntries: delegate-listing type %q should be absent at allowance=0; got %v", "coordinator", names)
		}

		typeNames := sess.delegateAgentTypeNames()
		if len(typeNames) != 0 {
			t.Fatalf("delegateAgentTypeNames: allowance=0 should advertise no agent types; got %v", typeNames)
		}
		if slices.Contains(typeNames, "coordinator") {
			t.Errorf("delegateAgentTypeNames: delegate-listing type %q should be absent at allowance=0; got %v", "coordinator", typeNames)
		}

		// A leaf grants nothing, so its roster claims no delegation tools.
		coordinatorTools := sess.defaultToolNamesForAgent(sess.plugins.agents["coordinator"])
		if slices.Contains(coordinatorTools, "delegate") {
			t.Errorf("coordinator roster advertises delegate at allowance=0; tools %v", coordinatorTools)
		}
	})
}

func TestDelegateSurfaceUsesAgentRegistryCapabilities(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxSubagentDepth: 2,
		testOnly: testConfig{
			sandboxProber: bwrapCapableProber(dir),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	defs := sess.ToolDefinitions()
	var delegate *llm.ToolDefinition
	for i := range defs {
		if defs[i].Name == "delegate" {
			delegate = &defs[i]
			break
		}
	}
	if delegate == nil {
		t.Fatal("delegate not advertised")
	}
	props := delegate.Parameters["properties"].(map[string]any)
	agentType := props["agent_type"].(map[string]any)
	enum, ok := agentType["enum"].([]string)
	if !ok {
		t.Fatalf("agent_type enum = %T(%v), want []string", agentType["enum"], agentType["enum"])
	}
	if want := sess.delegateAgentTypeNames(); !slices.Equal(enum, want) {
		t.Fatalf("agent_type enum = %v, want registry names %v", enum, want)
	}

	sandboxParam := props["sandbox"].(map[string]any)
	sandboxEnum, ok := sandboxParam["enum"].([]string)
	if !ok {
		t.Fatalf("sandbox enum = %T(%v), want []string", sandboxParam["enum"], sandboxParam["enum"])
	}
	wantSandboxEnum := []string{
		sandbox.ModeOff.String(),
		sandbox.ModeReadOnly.String(),
		sandbox.ModeReadOnly.String() + "+nonet",
		sandbox.ModeWorkspaceWrite.String(),
		sandbox.ModeWorkspaceWrite.String() + "+nonet",
		sandbox.ModeRestricted.String(),
		sandbox.ModeRestricted.String() + "+nonet",
	}
	if !slices.Equal(sandboxEnum, wantSandboxEnum) {
		t.Fatalf("sandbox enum = %v, want %v", sandboxEnum, wantSandboxEnum)
	}
	if _, hasNet := props["sandbox_net"]; hasNet {
		t.Fatal("sandbox_net property should not exist in the combined-enum schema")
	}

	data, _ := sess.buildPromptData(sess.currentEnv())
	entryNames := make([]string, 0, len(data.AvailableAgents))
	for _, entry := range data.AvailableAgents {
		entryNames = append(entryNames, entry.Name)
	}
	if !slices.Equal(entryNames, enum) {
		t.Fatalf("available-agents typed input = %v, want schema enum %v", entryNames, enum)
	}
	explorerTools := delegateToolsForRegisteredAgent(t, sess, "explorer")
	defaultTools := delegateToolsForRegisteredAgent(t, sess, "default")
	if !slices.Contains(explorerTools, "shell") || slices.Contains(explorerTools, "write_file") {
		t.Fatalf("explorer tools = %v, want shell without write_file", explorerTools)
	}
	if !slices.Contains(defaultTools, "write_file") {
		t.Fatalf("default tools = %v, want write_file", defaultTools)
	}
	for name, tools := range map[string][]string{"explorer": explorerTools, "default": defaultTools} {
		if slices.Contains(tools, "ask_user") {
			t.Fatalf("%s tools = %v, ask_user is root-only", name, tools)
		}
	}
}

func TestDelegateCallResponseReportsSelectedAgentCapabilities(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	wantTools := root.providerVisibleToolNames(delegateToolsForRegisteredAgent(t, root, "explorer"))

	call := root.reg.ExecuteCall(context.Background(), root.currentEnv(), llm.ToolCallData{
		ID:   "delegate-capability-response",
		Name: "delegate",
		Arguments: json.RawMessage(`{
			"prompt":"TASK_SENTINEL",
			"agent_type":"explorer"
		}`),
	})
	if call.IsError {
		t.Fatalf("delegate call: %s", call.Output)
	}
	var state delegateCreateResult
	if err := json.Unmarshal(toolResultJSON(call), &state); err != nil {
		t.Fatalf("decode delegate result: %v", err)
	}
	if state.AgentType != "explorer" {
		t.Fatalf("delegate result agent_type = %q, want explorer", state.AgentType)
	}
	if !slices.Equal(state.Tools, wantTools) {
		t.Fatalf("delegate result tools = %v, want registry-derived %v", state.Tools, wantTools)
	}
	if state.Sandbox == nil || state.Sandbox.Mode != "read-only" || !state.Sandbox.Network {
		t.Fatalf("delegate result sandbox = %#v, want effective read-only sandbox with network", state.Sandbox)
	}
}

func delegateToolsForRegisteredAgent(t *testing.T, sess *Session, name string) []string {
	t.Helper()
	agent, ok := sess.plugins.agents[name]
	if !ok {
		t.Fatalf("agent registry missing %q", name)
	}
	grant := newSubagentToolGrant(&agent, false, "", sess.reg.RegisteredNames(), sess.reg, sess.resultToolName())
	return grant.ceiling(nil, nil)
}

func TestCoreToolNamesAreSortedNonEmptyAndKnown(t *testing.T) {
	t.Parallel()
	names, err := CoreToolNames()
	if err != nil {
		t.Fatalf("CoreToolNames: %v", err)
	}
	if len(names) == 0 {
		t.Fatal("expected at least one core tool name")
	}
	if !slices.IsSorted(names) {
		t.Fatalf("names not sorted: %v", names)
	}
	// read_file is a stable core tool with a schema; its presence guards against
	// the standup silently registering nothing.
	found := false
	for _, n := range names {
		if n == "read_file" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected read_file among core tools, got %v", names)
	}
}

// CoreToolNames stands up a throwaway session no hub will ever archive, so it
// removes the session's scratch tree itself rather than leaving one per call.
func TestCoreToolNamesLeavesNoScratchTree(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	if _, err := CoreToolNames(); err != nil {
		t.Fatalf("CoreToolNames: %v", err)
	}
	left, err := filepath.Glob(filepath.Join(sandbox.UserTempDir(tmp), "scratch", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("CoreToolNames left scratch trees %v", left)
	}
}

// A temp directory that cannot be created is reported with its cause, and no
// names are returned. Not parallel: it points TMPDIR at a missing directory.
func TestCoreToolNamesReportsAnUnusableTempDir(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	names, err := CoreToolNames()
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("CoreToolNames error = %v, want one wrapping fs.ErrNotExist", err)
	}
	if names != nil {
		t.Fatalf("CoreToolNames returned %v alongside an error", names)
	}
}

// TestSessionRegisteredToolsDocumentParameters audits the registration seam:
// every tool a session actually registers must document every parameter,
// including tools defined outside the Def* constructors (compact_context
// today) and any future inline-schema tool. The constructor-level gate in
// agent/internal/tool cannot see these, so a tool registered here but
// omitted there would otherwise ship bare parameters with both gates green.
func TestSessionRegisteredToolsDocumentParameters(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	defs := s.reg.Definitions()
	if len(defs) < 20 {
		t.Fatalf("session registered only %d tools; the production path should register the full builtin set", len(defs))
	}
	for _, def := range defs {
		if missing := tool.UndocumentedProperties(def); len(missing) > 0 {
			t.Errorf("%s parameters carry no description: %s", def.Name, strings.Join(missing, ", "))
		}
	}
}

// descriptionMentions asserts desc carries n at a word boundary, so a longer
// number containing the same digits (10000 vs 1000) cannot satisfy the pin.
func descriptionMentions(desc string, n int) bool {
	return regexp.MustCompile(`\b` + strconv.Itoa(n) + `\b`).MatchString(desc)
}

// The registry's map order used to leak into the advertised list, which is both the
// provider's tool list and the system prompt's "Currently callable tools", so a
// session rebuilt from the same configuration advertised the registry-only
// tools in a different order. Rebuilding the cache re-ranges the registry map,
// so an unsorted Definitions yields a different name order on the next build.
func TestSessionToolDefinitionsStayOrderedAcrossRebuilds(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	for _, name := range []string{"apricot_probe", "banana_probe", "walnut_probe", "zebra_probe"} {
		if err := s.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        name,
				Description: "a registry-only tool",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return "ok", nil
			},
		}); err != nil {
			t.Fatalf("Register(%s): %v", name, err)
		}
	}
	s.rebuildToolDefsCache()
	first := toolNamesFromDefinitions(s.ToolDefinitions())
	// Each rebuild re-ranges the registry map, so five comparisons make an
	// accidental match between two random orders negligible.
	for i := range 5 {
		s.rebuildToolDefsCache()
		if got := toolNamesFromDefinitions(s.ToolDefinitions()); !slices.Equal(got, first) {
			t.Fatalf("rebuild %d advertised a different tool order:\nfirst = %v\n  got = %v", i, first, got)
		}
	}
}

// The start event's description is the call's own "intent" string. The args
// are decoded the way execTool decodes them, so a non-string intent arrives as
// the JSON type the model sent, and another key such as a shell call's
// "description" is never promoted in its place.
func TestToolStartDescriptionPromotesOnlyAStringIntent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args string
		want string
	}{
		{"whitespace-only intent is kept as sent", `{"intent":"  "}`, "  "},
		{"numeric intent is ignored", `{"intent":42}`, ""},
		{"description is not an intent", `{"description":"run the build"}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var args map[string]any
			if err := json.Unmarshal([]byte(tt.args), &args); err != nil {
				t.Fatal(err)
			}
			if got := toolStartDescription(args); got != tt.want {
				t.Fatalf("toolStartDescription(%s) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

// assertToolAdvertisementIsComplete checks that one advertised version carries
// matching parts: the measured size of exactly its own list, and a full schema
// beside every deferred stub and a stub beside every full schema.
func assertToolAdvertisementIsComplete(t *testing.T, a toolcatalog.Advertisement) {
	t.Helper()
	if got, want := a.JSONBytes, serializeToolDefsSize(t, a.Advertised); got != want {
		t.Fatalf("advertised jsonBytes = %d, want the serialized list's %d", got, want)
	}
	isStub := func(td llm.ToolDefinition) bool {
		additional, _ := td.Parameters["additionalProperties"].(bool)
		return td.Description == "" && additional
	}
	stubs := map[string]bool{}
	for _, td := range a.Advertised {
		if isStub(td) {
			stubs[td.Name] = true
		}
	}
	if len(stubs) != len(a.DeferredFull) {
		t.Fatalf("advertised %d deferred stubs, but the version carries %d full schemas", len(stubs), len(a.DeferredFull))
	}
	for canonical, full := range a.DeferredFull {
		if !stubs[full.Name] {
			t.Fatalf("deferred tool %q has a full schema under wire name %q but no advertised stub", canonical, full.Name)
		}
		if full.Name == "" || full.Description == "" {
			t.Fatalf("deferred tool %q carries no provider-facing schema", canonical)
		}
	}
}

// TestToolAdvertisementRebuildInstallsOneVersion pins the owner's contract on
// the real rebuild path: a rebuild measures and installs a complete version
// under the session lock, advances the generation, and leaves the version a
// reader already holds unchanged.
func TestToolAdvertisementRebuildInstallsOneVersion(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.mu.Lock()
	before := s.toolAdvert
	s.mu.Unlock()
	if before.Generation == 0 {
		t.Fatal("fixture session installed no tool advertisement")
	}
	if len(before.Advertised) == 0 {
		t.Fatal("fixture session advertised no tools")
	}
	assertToolAdvertisementIsComplete(t, before)

	public := s.ToolDefinitions()
	public[0].Name = "mutated_through_copy"
	s.mu.Lock()
	untouched := s.toolAdvert.Advertised[0].Name
	s.mu.Unlock()
	if untouched == "mutated_through_copy" {
		t.Fatal("ToolDefinitions handed out the advertised list itself rather than a copy")
	}
	if untouched != before.Advertised[0].Name {
		t.Fatalf("advertised first tool changed from %q to %q without a rebuild", before.Advertised[0].Name, untouched)
	}

	s.registerTool("advert_probe_tool", "test-only: measures advertised versions", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return "done", nil })
	s.mu.Lock()
	after := s.toolAdvert
	s.mu.Unlock()
	if got, want := after.Generation, before.Generation+1; got != want {
		t.Fatalf("generation after rebuild = %d, want %d", got, want)
	}
	assertToolAdvertisementIsComplete(t, after)
	if after.JSONBytes <= before.JSONBytes {
		t.Fatalf("advertised jsonBytes after adding a tool = %d, want more than %d", after.JSONBytes, before.JSONBytes)
	}
	if !hasToolDef(after.Advertised, "advert_probe_tool") {
		t.Fatal("newly registered tool is not advertised after the rebuild")
	}
	// The version captured before the rebuild keeps describing its own list.
	assertToolAdvertisementIsComplete(t, before)
	if hasToolDef(before.Advertised, "advert_probe_tool") {
		t.Fatal("the earlier version absorbed a tool registered after it was captured")
	}
}

// Clearing a goal retires its tool and the measurement of the larger list.
func TestToolAdvertisementResetClearsAndAdvances(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if _, err := s.SetGoal(tripwireCtx(t), "review files"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	before := s.toolAdvert
	s.mu.Unlock()
	if err := s.ClearGoal(); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	after := s.toolAdvert
	s.mu.Unlock()
	if !hasToolDef(before.Advertised, "update_goal") || hasToolDef(after.Advertised, "update_goal") {
		t.Fatal("clearing the goal did not retire update_goal")
	}
	assertToolAdvertisementIsComplete(t, after)
	if after.Generation <= before.Generation || after.JSONBytes >= before.JSONBytes {
		t.Fatalf("generation %d -> %d, advertised bytes %d -> %d", before.Generation, after.Generation, before.JSONBytes, after.JSONBytes)
	}
}

// serializeToolDefsSize measures a definition list the way the estimator
// bills it, independently of the cache under test.
func serializeToolDefsSize(t *testing.T, defs any) int {
	t.Helper()
	b, err := json.Marshal(defs)
	if err != nil {
		t.Fatalf("marshal tool defs: %v", err)
	}
	return len(b)
}

// TestCachedToolDefsJSONBytesTracksTheCachedList pins the cache's one
// invariant: the byte count a request stamps is exactly the serialized length
// of the tool list beside it. A rebuild that changes the list without
// re-measuring it would price every later round from a stale length, which
// silently changes the estimate rather than merely serving a stale cache
// (#6406).
func TestCachedToolDefsJSONBytesTracksTheCachedList(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	advert := s.toolAdvert
	if len(advert.Advertised) == 0 {
		t.Fatal("fixture session advertised no tools")
	}
	if got, want := advert.JSONBytes, serializeToolDefsSize(t, advert.Advertised); got != want {
		t.Fatalf("advertised jsonBytes = %d, want %d", got, want)
	}
	before := advert.JSONBytes

	// registerTool is the lifecycle path that grows the advertised list at
	// runtime; it rebuilds the cache, so the byte count must move with it.
	s.registerTool("byte_probe_tool", "test-only: measures cache invalidation", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return "done", nil })
	s.mu.Lock()
	advert = s.toolAdvert
	s.mu.Unlock()
	defs, bytes := advert.Advertised, advert.JSONBytes
	if got, want := bytes, serializeToolDefsSize(t, defs); got != want {
		t.Fatalf("after registering a tool advertised jsonBytes = %d, want %d", got, want)
	}
	if bytes <= before {
		t.Fatalf("after registering a tool advertised jsonBytes = %d, want more than %d", bytes, before)
	}

	// A request built from that snapshot carries exactly the cached length.
	built := s.buildModelRequest(s.currentProfile(), "sys", nil, defs, "", bytes)
	if built.ToolsJSONBytes != bytes {
		t.Fatalf("built request ToolsJSONBytes = %d, want the cached %d", built.ToolsJSONBytes, bytes)
	}
	if len(built.Tools) == 0 {
		t.Fatal("built request carried no tools")
	}
}

// TestPreparedRoundRequestCarriesTheToolByteStamp covers what the builder test
// above cannot: that the real per-round path threads the session's cached
// length into the request it prepares. Without this, dropping the snapshot in
// prepareModelRequestWithError would silently restore the per-round marshal
// with every other test still green — the estimate stays correct, only its
// cost returns (#6406).
func TestPreparedRoundRequestCarriesTheToolByteStamp(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.toolAdvert.JSONBytes <= 0 {
		t.Fatalf("fixture session cached no tool byte length")
	}
	var timings events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(context.Background(), 0, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if len(req.Tools) == 0 {
		t.Fatal("prepared request carried no tools")
	}
	if got, want := req.ToolsJSONBytes, serializeToolDefsSize(t, req.Tools); got != want {
		t.Fatalf("prepared request ToolsJSONBytes = %d, want the serialized list's %d", got, want)
	}
	// The stamp must price the same request the marshal would: compare against
	// the same request stripped of its stamp.
	unstamped := req
	unstamped.ToolsJSONBytes = 0
	if got, want := llm.EstimateInputTokensForResolved(s.currentProfile().Resolved(), req).Tokens,
		llm.EstimateInputTokensForResolved(s.currentProfile().Resolved(), unstamped).Tokens; got != want {
		t.Fatalf("stamped estimate = %d, want the unstamped %d", got, want)
	}
}

// A registration rejected for a built-in tool must fail session construction
// rather than leaving the session silently without that tool.
func TestCoreToolRegistrationFailuresReachSessionConstruction(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"edit_file", "list_dir", "apply_patch",
		"job_status", "read_transcript",
		"ask_user", "use_skill", "compact_context", "update_goal",
		"notes_agent_set", "urls_add", "urls_remove", "notes_read",
		"task_list", "web_fetch", "doctor_evener", "manage_worktree",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := minimalTestSessionConfig(t)
			seen := false
			cfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
				if rt.Definition.Name == name {
					seen = true
					rt.Definition.Name = "invalid tool name"
				}
				return reg.Register(rt)
			}
			sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
			if sess != nil {
				sess.Close()
			}
			if !seen {
				t.Fatalf("registration of %q did not reach the session's registration seam", name)
			}
			if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
				t.Fatalf("NewSession error for rejected %q = %v, want *llm.ConfigurationError", name, err)
			}
		})
	}
}

// A failed dispose-only manage_worktree replacement fails session construction
// rather than leaving the full worktree surface in place.
func TestDisposeOnlyWorktreeRegistrationFailureReachesSessionConstruction(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "exited.marker")
	cfg := minimalTestSessionConfig(t)
	cfg.spawn.isolation = "worktree"
	cfg.spawn.delegationAllowance = 1
	cfg.MCPInline = []string{"intgsvc:" + bin + " " + marker}
	registrations := 0
	cfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
		if rt.Definition.Name == "manage_worktree" {
			registrations++
			if registrations == 2 {
				rt.Definition.Name = "invalid tool name"
			}
		}
		return reg.Register(rt)
	}
	sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
	if sess != nil {
		sess.Close()
	}
	if registrations != 2 {
		t.Fatalf("manage_worktree registered %d times, want the dispose-only replacement to be attempted", registrations)
	}
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("NewSession error for rejected dispose-only manage_worktree = %v, want *llm.ConfigurationError", err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("MCP server exit marker %s missing after synchronous cleanup: %v", marker, statErr)
	}
}

func TestSkippedToolResultCarriesTheReasonAndIdentity(t *testing.T) {
	call := llm.ToolCallData{ID: "skipped", Name: "probe"}
	reason := errors.New("injected-skip-reason")
	got := skippedToolResult(call, reason)
	if !got.IsError || got.CallID != call.ID || got.ToolName != call.Name || !strings.Contains(got.Output, reason.Error()) {
		t.Fatalf("skipped result = %#v, want an error for the call naming its reason", got)
	}
}

// A hook's updatedInput overlays the call's own arguments; the rest are kept.
func TestApplyUpdatedToolInputMergesIntoTheOriginalArguments(t *testing.T) {
	call := llm.ToolCallData{Arguments: json.RawMessage(`{"before":"kept","both":"old"}`)}
	if err := applyUpdatedToolInput(&call, tool.RegisteredTool{}, map[string]any{"after": "added", "both": "new"}); err != nil {
		t.Fatal(err)
	}
	var merged map[string]any
	if err := json.Unmarshal(call.Arguments, &merged); err != nil || merged["before"] != "kept" || merged["after"] != "added" || merged["both"] != "new" {
		t.Fatalf("merged arguments = %s (%v)", call.Arguments, err)
	}
}

func TestChildSessionSharesItsSpawnedTaskStore(t *testing.T) {
	dir := t.TempDir()
	shared := taskpkg.NewTaskStore(dir, "owner")
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	cfg.spawn.sharedTaskStore = shared
	child := newSession(t, withConfig(cfg))
	if child.getOrCreateTaskStore() != shared {
		t.Fatal("the child created its own task store instead of using the shared one")
	}
	if _, err := shared.Append([]taskpkg.TaskInput{{Type: taskpkg.TaskTypeImplement, Description: "shared", Prompt: "shared"}}); err != nil {
		t.Fatal(err)
	}
	if tasks := child.Tasks(); len(tasks) != 1 || tasks[0].Description != "shared" {
		t.Fatalf("child tasks = %#v, want the shared store's task", tasks)
	}
}

// regTool builds a RegisteredTool with a no-op executor so registration succeeds.
func regTool(def llm.ToolDefinition) tool.RegisteredTool {
	return tool.RegisteredTool{
		Definition: def,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	}
}

// prepareNamedCall prepares call against its own registered tool under the
// session's ordinary result tool and empty finish reason.
func prepareNamedCall(call llm.ToolCallData, registered *tool.RegisteredTool) toolexec.PrepareResult {
	return toolexec.PrepareToolCall(call, registered, []string{call.Name}, call.Name, "communicate", "")
}

// TestToolDeps_ShellTimeoutClamp drives the shell tool through registerShellTools
// with a fake toolDeps (no real *Session). It proves the seam: the handler reads
// its timeout policy from deps.cmdTimeouts and clamps an over-long request to the
// max, with the clamped value reaching the environment's ExecCommand.
func TestToolDeps_ShellTimeoutClamp(t *testing.T) {
	t.Parallel()
	// Shell has no per-call wait knob (its wait knob is `background`), so the
	// session default command timeout is the value clamped to maxTimeout.
	run := func(t *testing.T, defTimeout, maxTimeout, want int) {
		t.Helper()
		deps := &toolDeps{
			cmdTimeouts: func() (int, int) { return defTimeout, maxTimeout },
		}
		reg := tool.NewRegistry()
		if err := registerShellTools(reg, nil, deps); err != nil {
			t.Fatalf("registerShellTools: %v", err)
		}
		env := &captureEnv{wd: "/work"}
		res := reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
			ID:        "c1",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo hi"}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %q", res.Output)
		}
		if got := env.LastTimeoutMS(); got != want {
			t.Fatalf("timeout: got %d, want %d", got, want)
		}
	}

	// Default above the max is clamped to the max.
	t.Run("default clamped to max", func(t *testing.T) { run(t, 120_000, 30_000, 30_000) })
	// Default below the max is used as-is.
	t.Run("default under max", func(t *testing.T) { run(t, 5_000, 30_000, 5_000) })
}

func TestToolDeps_ReadBeforeWriteWarning(t *testing.T) {
	t.Parallel()

	write := func(readFirst bool) string {
		t.Helper()
		s := newSession(t, withDir(t.TempDir()))
		env := s.currentEnv()
		if _, err := env.WriteFile("target.txt", "a"); err != nil {
			t.Fatal(err)
		}
		if readFirst {
			read := callRegisteredTool(t, s.reg, env, "read_file", `{"file_path":"target.txt"}`)
			if read.IsError {
				t.Fatal(read.Output)
			}
		}
		result := callRegisteredTool(t, s.reg, env, "write_file", `{"file_path":"target.txt","content":"b"}`)
		if result.IsError || result.Output == "" {
			t.Fatalf("write_file: %+v", result)
		}
		return result.Output
	}

	unread, read := write(false), write(true)
	if unread == read || !strings.HasSuffix(unread, read) {
		t.Fatalf("expected a warning prefix only for the unread file: unread=%q, read=%q", unread, read)
	}
}

func TestToolDeps_WriteFileCreditsEditFile(t *testing.T) {
	t.Parallel()

	// The environment returns the same operation summaries without tool warnings.
	control := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(control.Cleanup)
	created, err := control.WriteFile("target.txt", "a")
	if err != nil {
		t.Fatal(err)
	}
	edited, err := control.EditFile("target.txt", "a", "b", false)
	if err != nil {
		t.Fatal(err)
	}
	edit := func(priorTool string) string {
		t.Helper()
		s := newSession(t, withDir(t.TempDir()))
		env := s.currentEnv()
		if priorTool == "write_file" {
			write := callRegisteredTool(t, s.reg, env, "write_file", `{"file_path":"target.txt","content":"a"}`)
			if write.IsError || write.Output != created {
				t.Fatalf("creation = %q, want %q", write.Output, created)
			}
		} else if _, err := env.WriteFile("target.txt", "a"); err != nil {
			t.Fatal(err)
		}
		if priorTool == "read_file" {
			read := callRegisteredTool(t, s.reg, env, "read_file", `{"file_path":"target.txt"}`)
			if read.IsError {
				t.Fatal(read.Output)
			}
		}
		result := callRegisteredTool(t, s.reg, env, "edit_file", `{"file_path":"target.txt","edits":[{"old_string":"a","new_string":"b"}]}`)
		if result.IsError || result.Output == "" {
			t.Fatalf("edit_file: %+v", result)
		}
		return result.Output
	}

	external, written, read := edit(""), edit("write_file"), edit("read_file")
	if written != edited || read != edited || external == edited || !strings.HasSuffix(external, edited) {
		t.Fatalf("edit after external write=%q, write_file=%q, read_file=%q, raw=%q", external, written, read, edited)
	}
}

// The ACP server passes a client's arguments to these decoders without a schema
// check, so the decoders refuse the malformed shapes themselves.
func TestDecodeTaskListArgsRejectsMalformedArguments(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"add entry that is not an object":    {"add": []any{"bad"}},
		"update entry that is not an object": {"update": []any{"bad"}},
		"retired action argument":            {"action": "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			if adds, updates, err := DecodeTaskListArgs(args, false); err == nil {
				t.Fatalf("accepted %#v as adds %#v and updates %#v", args, adds, updates)
			}
		})
	}
}

func TestDecodeMemoryEditsRejectsANonBooleanReplaceAll(t *testing.T) {
	args := map[string]any{"edits": []any{map[string]any{"old_string": "a", "new_string": "b", "replace_all": "yes"}}}
	if edits, err := DecodeMemoryEdits(args); err == nil {
		t.Fatalf("accepted a non-boolean replace_all as %#v", edits)
	}
}

func TestPrepareToolCallForAnUnknownToolSynthesizesAnIDAndReportsTheError(t *testing.T) {
	call := llm.ToolCallData{Arguments: []byte(`{"x":1}`)}
	got := toolexec.PrepareToolCall(call, nil, []string{"known"}, "missing", "communicate", "")
	if got.Call.ID == "" {
		t.Fatal("a call without an id was left without one")
	}
	if got.PrevalErr == "" {
		t.Fatal("an unknown tool produced no error for the model")
	}
}

func TestChangeStringsEncodeKindFieldAndDetail(t *testing.T) {
	got := toolexec.ChangeStrings([]repair.Change{{Kind: repair.ChangeKind("fixture"), Field: "x", Detail: "y"}})
	if len(got) != 1 || got[0] != "fixture:x:y" {
		t.Fatalf("toolexec.ChangeStrings = %q, want kind:field:detail", got)
	}
}

// writeTestFile writes content creating parent dirs.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeDoctorFixtureSession(t *testing.T, bucket string) string {
	t.Helper()
	sid := identifier.MustNewSessionID()
	transcripttest.WriteTranscript(t, bucket, sid)
	return sid
}

func doctorToolForTest(t *testing.T, stateHome string) *tool.RegisteredTool {
	t.Helper()
	sess := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(stateHome))
	rt := sess.reg.Get("doctor_evener")
	if rt == nil {
		t.Fatal("session has no doctor_evener tool")
	}
	return rt
}

// TestDoctorEvener_LocateResolvesSelector proves the tool executes a locate
// against the session's own state root with no state_dir argument: the
// invocation class that failed with `evener: command not found` when the
// skill shelled out.
func TestDoctorEvener_LocateResolvesSelector(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command":  "locate",
		"selector": sid,
	})
	if err != nil {
		t.Fatalf("doctor_evener locate: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if paths.SessionID != sid {
		t.Errorf("session_id = %q, want fixture sid %q", paths.SessionID, sid)
	}
	if !strings.HasSuffix(paths.TranscriptPath, sid+".transcript.jsonl") {
		t.Errorf("transcript_path = %q, want flat SID-prefixed path", paths.TranscriptPath)
	}
}

// The registry uses ReadOnly for parallel batching and Limit for rendering.
func TestDoctorEvener_ReadOnlyEnforced(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	rt := doctorToolForTest(t, stateHome)
	if !rt.ReadOnly {
		t.Fatal("doctor_evener must be registered ReadOnly:true")
	}
	if want := (schema.ToolOutputLimit{MaxChars: transcripttool.MaxChars, Strategy: schema.TruncTail}); rt.Limit != want {
		t.Errorf("doctor_evener output limit = %+v, want %+v", rt.Limit, want)
	}
}

// TestDoctorEvener_LocateFromBucketStateDirSweepsSiblingBuckets proves the
// daemon's own invocation shape (the session's state dir is its project
// bucket directory — see userdirs.StateHomeForBucketDir): a bare-id locate
// with no state_dir argument must still resolve a session living in a
// sibling project bucket — the forensic scenario the doctoring diagnosis
// hit, where a sibling-bucket session was invisible to every bare-id lookup.
func TestDoctorEvener_LocateFromBucketStateDirSweepsSiblingBuckets(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucketA := transcripttest.NewBucketUnder(t, stateHome)
	bucketB := transcripttest.NewBucketUnder(t, stateHome)
	sidA := writeDoctorFixtureSession(t, bucketA)
	writeDoctorFixtureSession(t, bucketB)

	// The session's own state dir is bucketB — the per-project bucket shape.
	rt := doctorToolForTest(t, bucketB)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": sidA,
	})
	if err != nil {
		t.Fatalf("doctor_evener locate from bucket state dir: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if want := filepath.Join(bucketA, "sessions", sidA+".transcript.jsonl"); paths.TranscriptPath != want {
		t.Errorf("transcript_path = %q, want sibling-bucket path %q", paths.TranscriptPath, want)
	}
	if paths.ProjectID != filepath.Base(bucketA) {
		t.Errorf("project_id = %q, want sibling bucket dir name %q", paths.ProjectID, filepath.Base(bucketA))
	}
}

// TestDoctorTranscriptTurnNumbersAgreeWithReadTranscript pins one coordinate
// system for both transcript readers. doctor_evener's transcript rows carry
// read_transcript's turn numbers, its range selects by them, and an entry
// read_transcript omits (here a notice) carries no turn number. A number read
// in one tool and passed to the other names the same turn.
func TestDoctorTranscriptTurnNumbersAgreeWithReadTranscript(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, bucket, schema.SessionMeta{ID: sid},
		schema.NewTurn(schema.TurnUserInput, llm.User("first ask")),
		schema.Turn{Kind: schema.TurnNotice, Notice: &schema.NoticeInfo{
			Kind:       schema.NoticeToolRepair,
			ToolRepair: &schema.ToolRepairNotice{ToolName: "shell", CallID: "call_shell_1", Changes: []string{"drop_unknown:timeout:dropped timeout"}},
		}},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("the reply")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second ask")),
	)
	transcripttest.SaveSessionSpec(t, bucket, transcripttest.SessionSpec{ID: sid, Name: "coordinates", UpdatedAt: time.Now().UTC()})

	whole, err := doctor.Transcript(t.Context(), stateHome, sid, doctor.TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range whole.Turns {
		number := "-"
		if row.Turn != nil {
			number = strconv.Itoa(*row.Turn)
		}
		got = append(got, number+" "+row.Text)
	}
	want := []string{"0 first ask", "- ", "1 the reply", "2 second ask"}
	if !slices.Equal(got, want) {
		t.Fatalf("doctor rows = %q, want %q", got, want)
	}
	if whole.TurnsTotal != 3 || whole.TurnsRendered != 3 || whole.Elided != 0 {
		t.Fatalf("doctor counts total/rendered/elided = %d/%d/%d, want 3/3/0", whole.TurnsTotal, whole.TurnsRendered, whole.Elided)
	}

	deps := &transcripttool.Sources{StateDir: bucket, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	for _, row := range whole.Turns {
		if row.Turn == nil {
			continue
		}
		window := fmt.Sprintf("%d-%d", *row.Turn, *row.Turn)
		narrowed, err := doctor.Transcript(t.Context(), stateHome, sid, doctor.TranscriptOpts{Range: window})
		if err != nil {
			t.Fatal(err)
		}
		if len(narrowed.Turns) == 0 || narrowed.Turns[0].Turn == nil || *narrowed.Turns[0].Turn != *row.Turn || narrowed.TurnsRendered != 1 {
			t.Fatalf("doctor range %s = %+v, want turn %d first and alone among turns", window, narrowed.Turns, *row.Turn)
		}
		var env transcriptview.MarkdownEnvelope
		readBoundTranscript(t, deps, map[string]any{"transcript_ref": "local:" + sid, "range": window}, &env)
		content := env.Content
		if !strings.Contains(content, fmt.Sprintf("## Turn %d ", *row.Turn)) || !strings.Contains(content, row.Text) {
			t.Errorf("read_transcript range %s does not show doctor's turn %d (%q):\n%s", window, *row.Turn, row.Text, content)
		}
	}
}

func TestScheduleToolManagerOnly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		manager bool
		want    bool
	}{
		{"ordinary", false, false},
		{"manager", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = tc.manager })
			root.SetHubClient(&managerStateForUnit{err: errors.New("no state read may gate Manager tools")})
			if got := root.reg.Get("schedule") != nil; got != tc.want {
				t.Fatalf("schedule registered = %v, want %v", got, tc.want)
			}
			var advertised bool
			for _, td := range root.ToolDefinitions() {
				advertised = advertised || td.Name == "schedule"
			}
			if advertised != tc.want {
				t.Fatalf("schedule advertised = %v, want %v", advertised, tc.want)
			}
		})
	}
}

type scheduleHubStub struct {
	requests []appwire.SessionOperationRequest
	handler  func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)
}

func (*scheduleHubStub) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Ref: "local:manager", InstanceID: "inst-mgr", Manager: true}, nil
}

func (s *scheduleHubStub) Invoke(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	s.requests = append(s.requests, req)
	return s.handler(req)
}

func (*scheduleHubStub) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, errors.New("not implemented")
}

func newScheduleToolSession(t *testing.T) (*Session, *scheduleHubStub) {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	stub := &scheduleHubStub{}
	root.SetHubClient(stub)
	return root, stub
}

func TestScheduleToolDispatch(t *testing.T) {
	root, stub := newScheduleToolSession(t)
	stub.handler = func(req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		resp := &appwire.ScheduleResponse{Action: req.Schedule.Action}
		switch req.Schedule.Action {
		case appwire.ScheduleActionList:
			resp.List = &appwire.ScheduleListResponse{Jobs: []appwire.ScheduleJobView{{ID: "morning"}}}
		case appwire.ScheduleActionGet:
			resp.Job = &appwire.ScheduleJobView{ID: req.Schedule.ID}
		case appwire.ScheduleActionCreate:
			resp.Job = &appwire.ScheduleJobView{ID: "sch_1", NextOccurrences: []string{"2026-12-08T00:00:00Z"}}
		case appwire.ScheduleActionUpdate:
			resp.Updated = true
		case appwire.ScheduleActionDelete:
			resp.Deleted = true
		case appwire.ScheduleActionRunNow:
			resp.Run = &appwire.ScheduleRun{RunID: "run_now_1", Status: "running"}
		case appwire.ScheduleActionRuns:
			resp.Runs = &appwire.ScheduleRunsResponse{Runs: []appwire.ScheduleRun{{RunID: "run_1"}}}
		}
		return appwire.SessionOperationResponse{Schedule: resp}, nil
	}

	calls := []struct {
		action string
		args   string
		arm    string
	}{
		{"list", `{"action":"list","intent":"Listing jobs"}`, "list"},
		{"get", `{"action":"get","id":"morning","intent":"Reading job"}`, "job"},
		{"create", `{"action":"create","job":{"name":"Morning","cron":"30 8 * * MON-FRI","timezone":"UTC","session":"sticky","cwd":"/repo","prompt":"Check","grace":"6h","max_run":"45m","keep_runs":15,"enabled":false},"intent":"Creating job"}`, "job"},
		{"update", `{"action":"update","id":"morning","job":{"cron":"@hourly","timezone":"UTC","cwd":"/repo","prompt":"Check"},"intent":"Updating job"}`, "updated"},
		{"delete", `{"action":"delete","id":"morning","intent":"Deleting job"}`, "deleted"},
		{"run_now", `{"action":"run_now","id":"morning","intent":"Running job"}`, "run"},
		{"runs", `{"action":"runs","id":"morning","limit":10,"offset":5,"intent":"Listing runs"}`, "runs"},
	}
	for i, c := range calls {
		res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: c.action, Name: "schedule", Arguments: json.RawMessage(c.args)})
		if res.IsError {
			t.Fatalf("%s failed: %s", c.action, res.Output)
		}
		if len(stub.requests) != i+1 || stub.requests[i].Schedule == nil || stub.requests[i].Schedule.Action != c.action {
			t.Fatalf("%s request = %+v", c.action, stub.requests)
		}
		if err := stub.requests[i].Validate(); err != nil {
			t.Fatalf("%s request arms: %v", c.action, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(res.Output), &decoded); err != nil {
			t.Fatalf("%s output: %v", c.action, err)
		}
		if _, ok := decoded[c.arm]; !ok {
			t.Fatalf("%s output = %s, missing %q arm", c.action, res.Output, c.arm)
		}
	}

	create := stub.requests[2].Schedule
	if create.Job == nil || create.Job.KeepRuns == nil || *create.Job.KeepRuns != 15 ||
		create.Job.MaxRun != "45m" || create.Job.Enabled == nil || *create.Job.Enabled {
		t.Fatalf("create job mapping = %+v", create.Job)
	}
	if runs := stub.requests[6].Schedule; runs.Limit != 10 || runs.Offset != 5 {
		t.Fatalf("runs paging = %+v", runs)
	}
}

func TestScheduleToolPropagatesWireRefusal(t *testing.T) {
	root, stub := newScheduleToolSession(t)
	stub.handler = func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		return appwire.SessionOperationResponse{}, appwire.TargetBusy("schedule target is busy")
	}
	res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{
		ID: "busy", Name: "schedule", Arguments: json.RawMessage(`{"action":"run_now","id":"morning","intent":"Running job"}`),
	})
	var wire appwire.WireError
	if !res.IsError || !errors.As(res.Err, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("res.Err = %T (%v), want CodeConflict WireError", res.Err, res.Err)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorTargetBusy {
		t.Fatalf("wire.Data = %#v, want targetBusy", wire.Data)
	}
}

func TestScheduleToolRejectsMissingArgumentsBeforeHub(t *testing.T) {
	root, stub := newScheduleToolSession(t)
	stub.handler = func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		t.Fatal("invalid call reached the hub")
		return appwire.SessionOperationResponse{}, nil
	}
	for _, args := range []string{
		`{"action":"create","intent":"x"}`,
		`{"action":"get","intent":"x"}`,
		`{"action":"update","id":"morning","intent":"x"}`,
	} {
		res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "bad", Name: "schedule", Arguments: json.RawMessage(args)})
		if !res.IsError {
			t.Fatalf("args %s: expected error, got %+v", args, res)
		}
	}
}

func TestDetailedStatusIncludesProviderNativeWebSearch(t *testing.T) {
	profile := newAnthropicProfile("claude-sonnet-4-6")
	if !profile.SupportsWebSearch() {
		t.Fatal("pre-condition: Anthropic profile must support provider-native web search")
	}
	session := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(profile), withConfig(SessionConfig{StateDir: t.TempDir()}))
	count := 0
	for _, ti := range session.DetailedStatus().Tools {
		if ti.Name == "web_search" {
			count++
			if ti.Source != "provider" {
				t.Fatalf("web_search source = %q, want provider", ti.Source)
			}
		}
	}
	if count != 1 {
		t.Fatalf("web_search entries = %d, want 1 in %+v", count, session.DetailedStatus().Tools)
	}
}

func TestDetailedStatusOmitsProviderNativeWebSearchInCodeModeOnly(t *testing.T) {
	profile := newAnthropicProfile("claude-sonnet-4-6")
	session := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(profile), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	for _, ti := range session.DetailedStatus().Tools {
		if ti.Name == "web_search" {
			t.Fatalf("code_mode_only inventory listed provider-native web_search: %+v", session.DetailedStatus().Tools)
		}
	}
}

func TestDetailedStatusToolsOnlyListCallableTools(t *testing.T) {
	toolNames := func(ds DetailedStatus) map[string]bool {
		out := make(map[string]bool, len(ds.Tools))
		for _, ti := range ds.Tools {
			out[ti.Name] = true
		}
		return out
	}

	codeMode := newSession(t, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	got := toolNames(codeMode.DetailedStatus())
	if got["update_goal"] {
		t.Fatal("code_mode_only session without a goal listed update_goal in its tool inventory")
	}
	if !got["read_file"] {
		t.Fatal("code_mode_only session tool inventory missing read_file reachable through run_code")
	}

	codeMode.registerTool("custom_tool", "fixture", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		return nil, nil
	})
	if !toolNames(codeMode.DetailedStatus())["custom_tool"] {
		t.Fatal("code_mode_only session tool inventory missing custom tool reachable through run_code")
	}

	if _, err := codeMode.SetGoal(context.Background(), "test goal"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if !toolNames(codeMode.DetailedStatus())["update_goal"] {
		t.Fatal("code_mode_only session with a goal did not list update_goal")
	}
	if err := codeMode.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	if toolNames(codeMode.DetailedStatus())["update_goal"] {
		t.Fatal("code_mode_only session after ClearGoal listed update_goal")
	}

	hybrid := newSession(t, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	mcpDef := llm.ToolDefinition{
		Name:        "demo__search",
		Description: "synthetic MCP tool",
		Parameters:  map[string]any{"type": "object"},
	}
	hybrid.mu.Lock()
	if err := hybrid.reg.Register(tool.RegisteredTool{
		Definition: mcpDef,
		ReadOnly:   true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}); err != nil {
		hybrid.mu.Unlock()
		t.Fatalf("register MCP tool: %v", err)
	}
	hybrid.mcp.SetToolDefinitions(append(hybrid.mcp.ToolDefinitions(), mcpDef))
	hybrid.rebuildToolDefsCache()
	hybrid.mu.Unlock()
	if !toolNames(hybrid.DetailedStatus())["demo__search"] {
		t.Fatal("hybrid session tool inventory dropped MCP tool callable through run_code")
	}
}

func TestS3Cov_ToolDefinitions(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	defs := s.ToolDefinitions()
	if len(defs) == 0 {
		t.Fatal("expected some advertised tool definitions")
	}
	// The returned slice must be a copy — mutating it must not affect the cache.
	defs[0] = llm.ToolDefinition{Name: "clobbered"}
	again := s.ToolDefinitions()
	if again[0].Name == "clobbered" {
		t.Fatal("ToolDefinitions must return a defensive copy")
	}
}

// TestS3Cov_DetailedStatus_MCPBranch drives DetailedStatus with a real in-memory
// MCP manager attached, so the tool-categorization arm that labels a tool
// "mcp:<server>" (and populates ds.MCP) is exercised.
func TestS3Cov_DetailedStatus_MCPBranch(t *testing.T) {
	t.Parallel()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "ext", Version: "1.0.0"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "greet",
		Description: "greets",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "hi"}}}, nil
	})

	st, ct := mcpsdk.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	mgr, err := mcp.NewManager(ctx, []mcpconfig.ServerConfig{{Name: "ext", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){
			func(context.Context) (mcpsdk.Transport, error) { return ct, nil },
		})
	if err != nil {
		t.Fatalf("mcp.NewManager: %v", err)
	}

	sess := newSession(t)
	if err := mgr.RegisterTools(sess.reg); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}
	sess.mcp.SetManager(mgr)
	sess.mu.Lock()
	sess.rebuildToolDefsCache()
	sess.mu.Unlock()

	ds := sess.DetailedStatus()
	if len(ds.MCP) == 0 {
		t.Fatal("expected MCP servers in DetailedStatus")
	}
	var found bool
	for _, ti := range ds.Tools {
		if ti.Name == "ext__greet" {
			found = true
			if ti.Source != "mcp:ext" {
				t.Fatalf("ext__greet source = %q, want mcp:ext", ti.Source)
			}
		}
	}
	if !found {
		t.Fatalf("ext__greet tool not categorized in DetailedStatus: %+v", ds.Tools)
	}
}

func TestS5Cov_ToolDefinitionHelpers(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{
		{Name: "a", Description: "does a"},
		{Name: "b"}, // no description
		{Name: "a"}, // duplicate
		{Name: ""},  // empty
	}
	names := toolNamesFromDefinitions(defs)
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Errorf("toolNamesFromDefinitions = %v, want [a b] (deduped, empty dropped)", names)
	}
	set := toolNameSetFromDefinitions(defs)
	if !set["a"] || !set["b"] || set[""] {
		t.Errorf("toolNameSetFromDefinitions = %v", set)
	}
}
