package agent

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func assertMinimalDeferredProperty(t *testing.T, stubName, path string, raw any) {
	t.Helper()
	prop, ok := raw.(map[string]any)
	if !ok {
		t.Errorf("stub %q property %s = %#v, want object schema", stubName, path, raw)
		return
	}
	for key, value := range prop {
		switch key {
		case "type", "enum":
		case "items":
			assertMinimalDeferredProperty(t, stubName, path+".items", value)
		default:
			t.Errorf("stub %q property %s carries unexpected key %q (%#v)", stubName, path, key, value)
		}
	}
}

func assertMinimalProjection(t *testing.T, stubName, path string, full, got map[string]any) {
	t.Helper()
	for key, value := range got {
		switch key {
		case "type", "enum":
			if !reflect.DeepEqual(value, full[key]) {
				t.Errorf("%s.%s minimal %s = %#v, want %#v", stubName, path, key, value, full[key])
			}
		case "items":
			fullItems, ok := full["items"].(map[string]any)
			if !ok {
				t.Errorf("%s.%s unexpected items = %#v", stubName, path, value)
				continue
			}
			gotItems, ok := value.(map[string]any)
			if !ok {
				t.Errorf("%s.%s items = %#v, want object schema", stubName, path, value)
				continue
			}
			assertMinimalProjection(t, stubName, path+".items", fullItems, gotItems)
		default:
			t.Errorf("%s.%s carries unexpected key %q (%#v)", stubName, path, key, value)
		}
	}
	for _, key := range []string{"type", "enum"} {
		if _, has := full[key]; has {
			if _, ok := got[key]; !ok {
				t.Errorf("%s.%s missing minimal %s", stubName, path, key)
			}
		}
	}
	if _, has := full["items"]; has {
		if _, ok := got["items"]; !ok {
			t.Errorf("%s.%s missing minimal items", stubName, path)
		}
	}
}

func minimalSchemaTestSession(t *testing.T, cfg SessionConfig) *Session {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	if cfg.AgentsDocPath == "" {
		cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	}
	cfg.testOnly = testConfig{skipGitSnapshot: true, noSyncJobStore: true}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func deferredStubAndFull(t *testing.T, sess *Session, canonical string) (llm.ToolDefinition, llm.ToolDefinition) {
	t.Helper()
	sess.mu.Lock()
	defer sess.mu.Unlock()
	full, ok := sess.deferredToolDefinitionLocked(canonical)
	if !ok {
		t.Fatalf("%q is not deferred", canonical)
	}
	name := providerToolName(canonical, sess.toolNameMap())
	for _, td := range sess.cachedToolDefs {
		if td.Name == name {
			return td, full
		}
	}
	t.Fatalf("advertised stub %q missing from cached tool definitions", name)
	return llm.ToolDefinition{}, llm.ToolDefinition{}
}

func TestDeferredStubProjectsAllTopLevelProperties(t *testing.T) {
	t.Parallel()
	sess := minimalSchemaTestSession(t, SessionConfig{
		NonInteractive:   true,
		MemoryStateRoot:  t.TempDir(),
		MemoryProjectID:  "fixture-project",
		MaxSubagentDepth: 2,
	})
	deferred := map[string]bool{}
	sess.mu.Lock()
	for name := range sess.cachedDeferredFullDefs {
		deferred[name] = true
	}
	sess.mu.Unlock()
	if len(deferred) == 0 {
		t.Fatal("expected deferred tools in a non-interactive session")
	}

	for canonical := range deferred {
		stub, full := deferredStubAndFull(t, sess, canonical)
		if stub.Description != "" {
			t.Errorf("stub %q Description = %q, want empty", canonical, stub.Description)
		}
		if stub.Strict == nil || *stub.Strict {
			t.Errorf("stub %q Strict = %v, want false", canonical, stub.Strict)
		}
		if stub.Parameters["type"] != "object" || stub.Parameters["additionalProperties"] != true {
			t.Errorf("stub %q parameters = %#v, want open object", canonical, stub.Parameters)
		}
		fullProps, _ := full.Parameters["properties"].(map[string]any)
		stubProps, _ := stub.Parameters["properties"].(map[string]any)
		if len(stubProps) != len(fullProps) {
			t.Errorf("stub %q exposes %d properties, want all %d: got %v", canonical, len(stubProps), len(fullProps), sortedKeys(stubProps))
		}
		for name, fullRaw := range fullProps {
			gotRaw, ok := stubProps[name]
			if !ok {
				t.Errorf("stub %q omitted property %q", canonical, name)
				continue
			}
			fullProp, _ := fullRaw.(map[string]any)
			gotProp, _ := gotRaw.(map[string]any)
			assertMinimalProjection(t, canonical, name, fullProp, gotProp)
		}
		wantRequired := make([]string, 0)
		for _, name := range hubListStrings(full.Parameters["required"]) {
			if name == "" || slices.Contains(wantRequired, name) {
				continue
			}
			wantRequired = append(wantRequired, name)
		}
		gotRequired := hubListStrings(stub.Parameters["required"])
		if !slices.Equal(gotRequired, wantRequired) {
			t.Errorf("stub %q required = %v, want %v", canonical, gotRequired, wantRequired)
		}
	}

	urlsStub, _ := deferredStubAndFull(t, sess, "urls_add")
	urlsProps := urlsStub.Parameters["properties"].(map[string]any)
	label, ok := urlsProps["label"].(map[string]any)
	if !ok || label["type"] != "string" {
		t.Errorf("urls_add stub label = %#v, want string property", urlsProps["label"])
	}
	if slices.Contains(hubListStrings(urlsStub.Parameters["required"]), "label") {
		t.Error("urls_add stub made optional label required")
	}
	if !slices.Contains(hubListStrings(urlsStub.Parameters["required"]), "url") {
		t.Error("urls_add stub missing required url")
	}

	readStub, _ := deferredStubAndFull(t, sess, "read_transcript")
	readProps := readStub.Parameters["properties"].(map[string]any)
	if _, ok := readProps["transcript_ref"]; !ok {
		t.Errorf("read_transcript stub properties = %v, want transcript_ref", sortedKeys(readProps))
	}
	if req := hubListStrings(readStub.Parameters["required"]); !slices.Equal(req, []string{"intent"}) {
		t.Errorf("read_transcript stub required = %v, want only intent", req)
	}
	if _, ok := readProps["format"]; !ok {
		t.Errorf("read_transcript stub properties = %v, want optional format", sortedKeys(readProps))
	}

	memStub, _ := deferredStubAndFull(t, sess, "memory_read")
	memProps := memStub.Parameters["properties"].(map[string]any)
	if _, ok := memProps["offset"]; !ok {
		t.Errorf("memory_read stub properties = %v, want optional offset", sortedKeys(memProps))
	}
	if slices.Contains(hubListStrings(memStub.Parameters["required"]), "offset") {
		t.Error("memory_read stub made optional offset required")
	}

	urlsSchema := compileProjectionSchema(t, urlsStub.Parameters)
	if err := urlsSchema.Validate(map[string]any{"url": "https://example.test", "label": "evidence", "intent": "save link"}); err != nil {
		t.Errorf("urls_add stub rejected optional label: %v", err)
	}
	if err := urlsSchema.Validate(map[string]any{"label": "evidence", "intent": "save link"}); err == nil {
		t.Error("urls_add stub accepted missing required url")
	}
}

func TestMinimalDeferredParametersPreservesUndeclaredRequiredKeys(t *testing.T) {
	params := minimalDeferredParameters(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a": map[string]any{"type": "string"},
		},
		"required": []string{"a", "b"},
	})
	if got := hubListStrings(params["required"]); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("required = %v, want [a b]", got)
	}
}

func TestDeferredStubDoesNotAliasFullSchema(t *testing.T) {
	t.Parallel()
	sess := minimalSchemaTestSession(t, SessionConfig{NonInteractive: true, MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"})
	stub, full := deferredStubAndFull(t, sess, "memory_read")
	before, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	props := stub.Parameters["properties"].(map[string]any)
	scope := props["scope"].(map[string]any)
	scope["enum"].([]any)[0] = "changed"
	scope["type"] = "number"
	after, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("mutating stub changed cached full definition:\nbefore: %s\nafter: %s", before, after)
	}
}

func TestManagerSessionImmediatelyDisclosesAllTools(t *testing.T) {
	adapter := newMessagingAdapter()
	adapter.script("root", func(llm.Request) llm.Response { return agenttest.FinalResponse("captured") })
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.NonInteractive = true
		cfg.MemoryStateRoot = t.TempDir()
		cfg.MemoryProjectID = "fixture-project"
	})
	if _, err := root.ProcessInput(t.Context(), "capture", nil); err != nil {
		t.Fatal(err)
	}
	req := adapter.waitForRequests(t, "root", 1)[0]
	root.mu.Lock()
	deferred := len(root.cachedDeferredFullDefs)
	root.mu.Unlock()
	if deferred != 0 {
		t.Errorf("Manager session deferred %d tools, want none", deferred)
	}
	byName := map[string]llm.ToolDefinition{}
	for _, td := range req.Tools {
		byName[td.Name] = td
	}
	if _, ok := byName["tool_search"]; ok {
		t.Error("Manager request advertised tool_search despite preloading every tool")
	}
	for _, name := range []string{"compact_context", "urls_add"} {
		td, ok := byName[name]
		if !ok {
			t.Fatalf("Manager request missing %q", name)
		}
		if td.Description == "" {
			t.Errorf("Manager tool %q has empty Description", name)
		}
		if _, ok := td.Parameters["properties"].(map[string]any); !ok {
			t.Errorf("Manager tool %q has no properties: %#v", name, td.Parameters)
		}
	}
	if _, ok := byName["urls_add"].Parameters["properties"].(map[string]any)["label"]; !ok {
		t.Error("Manager urls_add schema missing label")
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
