package hostprovision

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
)

func outcomesByName(t *testing.T, outcomes []UserFileOutcome) map[string]UserFileOutcome {
	t.Helper()
	m := make(map[string]UserFileOutcome, len(outcomes))
	for _, o := range outcomes {
		m[o.Name] = o
	}
	return m
}

func providerActions(t *testing.T, outcomes []ProviderMergeOutcome) map[string]ProviderMergeOutcome {
	t.Helper()
	m := make(map[string]ProviderMergeOutcome, len(outcomes))
	for _, o := range outcomes {
		key := o.Name
		if key == "" {
			key = o.Kind
		}
		m[key] = o
	}
	return m
}

func TestMergeProvidersLayer_PreservesRemoteOnlyAndProtectsActiveImplicit(t *testing.T) {
	same := registry.Provider{Base: "https://same.example/v1", Protocol: registry.ProtocolOpenAIChat}
	remoteOnly := registry.Provider{Base: "https://remote-only.example/v1", Protocol: registry.ProtocolOpenAIChat}
	dst := &registry.Layer{
		Providers: map[string]registry.Provider{
			"remote-only": remoteOnly,
			"same":        same,
			"changed":     {Base: "https://old.example/v1", Protocol: registry.ProtocolOpenAIChat},
		},
	}
	incoming := &registry.Layer{
		Providers: map[string]registry.Provider{
			"same":      same,
			"changed":   {Base: "https://new.example/v1", Protocol: registry.ProtocolOpenAIChat},
			"fresh":     {Base: "https://fresh.example/v1", Protocol: registry.ProtocolOpenAIChat},
			"anthropic": {Base: "https://api.anthropic.com", Protocol: registry.ProtocolAnthropic},
		},
	}
	activeImplicit := map[string]string{"anthropic": "env:ANTHROPIC_API_KEY"}

	merged, outcomes, err := MergeProvidersLayer(dst, incoming, nil, false, false, activeImplicit)
	if err != nil {
		t.Fatalf("MergeProvidersLayer: %v", err)
	}
	if _, ok := merged.Providers["remote-only"]; !ok {
		t.Fatalf("remote-only provider was dropped")
	}
	actions := providerActions(t, outcomes)
	if got := actions["same"].Action; got != "unchanged" {
		t.Fatalf("same action = %q, want unchanged", got)
	}
	if got := actions["changed"].Action; got != "skipped" {
		t.Fatalf("changed action = %q, want skipped", got)
	}
	if got := actions["fresh"].Action; got != "added" {
		t.Fatalf("fresh action = %q, want added", got)
	}
	if got := actions["anthropic"].Action; got != "skipped" {
		t.Fatalf("active implicit action = %q, want skipped", got)
	}
	if _, ok := merged.Providers["anthropic"]; ok {
		t.Fatalf("active implicit provider was written without overwrite")
	}

	merged, outcomes, err = MergeProvidersLayer(dst, incoming, map[string]bool{"changed": true, "anthropic": true}, false, false, activeImplicit)
	if err != nil {
		t.Fatalf("MergeProvidersLayer overwrite: %v", err)
	}
	actions = providerActions(t, outcomes)
	if got := actions["changed"].Action; got != "updated" {
		t.Fatalf("changed overwrite action = %q, want updated", got)
	}
	if got := actions["anthropic"].Action; got != "added" {
		t.Fatalf("active implicit overwrite action = %q, want added", got)
	}
	if merged.Providers["changed"].Base != "https://new.example/v1" {
		t.Fatalf("changed provider base = %q", merged.Providers["changed"].Base)
	}
	if _, ok := merged.Providers["anthropic"]; !ok {
		t.Fatalf("active implicit provider was not shadowed with overwrite")
	}
}

func TestMergeProvidersLayer_DefaultAndGlobs(t *testing.T) {
	dst := &registry.Layer{Default: "old", TopGlobs: map[string]registry.Model{"*": {WireID: "old-wire"}}}
	incoming := &registry.Layer{
		Default:  "new",
		TopGlobs: map[string]registry.Model{"*": {WireID: "new-wire"}},
	}
	merged, outcomes, err := MergeProvidersLayer(dst, incoming, nil, false, false, nil)
	if err != nil {
		t.Fatalf("MergeProvidersLayer: %v", err)
	}
	actions := providerActions(t, outcomes)
	if got := actions["default"].Action; got != "skipped" {
		t.Fatalf("default action = %q, want skipped", got)
	}
	if got := actions["globs"].Action; got != "skipped" {
		t.Fatalf("globs action = %q, want skipped", got)
	}
	if merged.Default != "old" {
		t.Fatalf("default = %q, want old", merged.Default)
	}

	merged, outcomes, err = MergeProvidersLayer(dst, incoming, nil, true, true, nil)
	if err != nil {
		t.Fatalf("MergeProvidersLayer overwrite: %v", err)
	}
	actions = providerActions(t, outcomes)
	if got := actions["default"].Action; got != "updated" {
		t.Fatalf("default overwrite action = %q, want updated", got)
	}
	if got := actions["globs"].Action; got != "updated" {
		t.Fatalf("globs overwrite action = %q, want updated", got)
	}
	if merged.Default != "new" {
		t.Fatalf("default = %q, want new", merged.Default)
	}
	if merged.TopGlobs["*"].WireID != "new-wire" {
		t.Fatalf("top globs were not replaced")
	}
}

// TestProviderDigest_ExcludesSecretValuesWhileMergeDetectsChanges pins both
// halves of the digest contract: credential values and secret URL parts never
// enter the wire digest, while the local merge still notices a credential-only
// difference and honors overwrite.
func TestProviderDigest_ExcludesSecretValuesWhileMergeDetectsChanges(t *testing.T) {
	provider := func(mutate func(*registry.Provider)) registry.Provider {
		p := registry.Provider{Base: "openai", Protocol: registry.ProtocolOpenAIChat}
		mutate(&p)
		return p
	}
	digest := func(t *testing.T, p registry.Provider) string {
		t.Helper()
		d, err := ProviderDigest("gw", p)
		if err != nil {
			t.Fatalf("ProviderDigest: %v", err)
		}
		return d
	}

	secretPairs := []struct {
		name string
		a, b registry.Provider
	}{
		{
			name: "api_key",
			a:    provider(func(p *registry.Provider) { p.APIKey = "secret-1" }),
			b:    provider(func(p *registry.Provider) { p.APIKey = "secret-2" }),
		},
		{
			name: "credential_headers",
			a: provider(func(p *registry.Provider) {
				p.CredentialHeaders = map[string]string{"Authorization": "Bearer a"}
			}),
			b: provider(func(p *registry.Provider) {
				p.CredentialHeaders = map[string]string{"Authorization": "Bearer b"}
			}),
		},
		{
			name: "base_url_secret_parts",
			a:    provider(func(p *registry.Provider) { p.Transport.BaseURL = "https://u:p1@gw.example/v1?key=k1" }),
			b:    provider(func(p *registry.Provider) { p.Transport.BaseURL = "https://u:p2@gw.example/v1?key=k2" }),
		},
	}
	for _, tc := range secretPairs {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := digest(t, tc.a), digest(t, tc.b); got != want {
				t.Fatalf("ProviderDigest differs on a secret-only change: %q vs %q", got, want)
			}
			dst := &registry.Layer{Providers: map[string]registry.Provider{"gw": tc.a}}
			incoming := &registry.Layer{Providers: map[string]registry.Provider{"gw": tc.b}}
			_, outcomes, err := MergeProvidersLayer(dst, incoming, nil, false, false, nil)
			if err != nil {
				t.Fatalf("MergeProvidersLayer: %v", err)
			}
			if got := providerActions(t, outcomes)["gw"].Action; got != "skipped" {
				t.Fatalf("secret-only difference without overwrite action = %q, want skipped", got)
			}
			_, outcomes, err = MergeProvidersLayer(dst, incoming, map[string]bool{"gw": true}, false, false, nil)
			if err != nil {
				t.Fatalf("MergeProvidersLayer overwrite: %v", err)
			}
			if got := providerActions(t, outcomes)["gw"].Action; got != "updated" {
				t.Fatalf("secret-only difference with overwrite action = %q, want updated", got)
			}
		})
	}

	distinctPairs := []struct {
		name string
		a, b registry.Provider
	}{
		{
			name: "base_url_host",
			a:    provider(func(p *registry.Provider) { p.Transport.BaseURL = "https://a.example/v1" }),
			b:    provider(func(p *registry.Provider) { p.Transport.BaseURL = "https://b.example/v1" }),
		},
		{
			name: "default_model",
			a:    provider(func(p *registry.Provider) { p.DefaultModel = "one" }),
			b:    provider(func(p *registry.Provider) { p.DefaultModel = "two" }),
		},
	}
	for _, tc := range distinctPairs {
		if got, want := digest(t, tc.a), digest(t, tc.b); got == want {
			t.Fatalf("ProviderDigest collapsed a non-secret difference in %s", tc.name)
		}
	}
}

// TestTopGlobsDigest_ExcludesSecretValuesWhileMergeDetectsChanges pins the same
// digest contract for the top-level model globs: a credential-only header or
// transport change never moves the wire digest, while the local merge still
// notices it and honors overwrite.
func TestTopGlobsDigest_ExcludesSecretValuesWhileMergeDetectsChanges(t *testing.T) {
	globs := func(mutate func(*registry.Model)) map[string]registry.Model {
		model := registry.Model{WireID: "wire"}
		mutate(&model)
		return map[string]registry.Model{"*": model}
	}
	digest := func(t *testing.T, g map[string]registry.Model) string {
		t.Helper()
		d, err := TopGlobsDigest(g)
		if err != nil {
			t.Fatalf("TopGlobsDigest: %v", err)
		}
		return d
	}

	secretPairs := []struct {
		name string
		a, b map[string]registry.Model
	}{
		{
			name: "headers_authorization",
			a:    globs(func(m *registry.Model) { m.Headers = map[string]string{"Authorization": "Bearer a"} }),
			b:    globs(func(m *registry.Model) { m.Headers = map[string]string{"Authorization": "Bearer b"} }),
		},
		{
			name: "transport_base_url_secret_parts",
			a: globs(func(m *registry.Model) {
				m.Transport = &registry.Transport{BaseURL: "https://u:p1@gw.example/v1?key=k1"}
			}),
			b: globs(func(m *registry.Model) {
				m.Transport = &registry.Transport{BaseURL: "https://u:p2@gw.example/v1?key=k2"}
			}),
		},
	}
	for _, tc := range secretPairs {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := digest(t, tc.a), digest(t, tc.b); got != want {
				t.Fatalf("TopGlobsDigest differs on a secret-only change: %q vs %q", got, want)
			}
			dst := &registry.Layer{TopGlobs: tc.a}
			incoming := &registry.Layer{TopGlobs: tc.b}
			_, outcomes, err := MergeProvidersLayer(dst, incoming, nil, false, false, nil)
			if err != nil {
				t.Fatalf("MergeProvidersLayer: %v", err)
			}
			if got := providerActions(t, outcomes)["globs"].Action; got != "skipped" {
				t.Fatalf("secret-only glob difference without overwrite action = %q, want skipped", got)
			}
			_, outcomes, err = MergeProvidersLayer(dst, incoming, nil, false, true, nil)
			if err != nil {
				t.Fatalf("MergeProvidersLayer overwrite: %v", err)
			}
			if got := providerActions(t, outcomes)["globs"].Action; got != "updated" {
				t.Fatalf("secret-only glob difference with overwrite action = %q, want updated", got)
			}
		})
	}

	distinct := []struct {
		name string
		a, b map[string]registry.Model
	}{
		{
			name: "wire_id",
			a:    globs(func(m *registry.Model) { m.WireID = "one" }),
			b:    globs(func(m *registry.Model) { m.WireID = "two" }),
		},
		{
			name: "transport_host",
			a:    globs(func(m *registry.Model) { m.Transport = &registry.Transport{BaseURL: "https://a.example/v1"} }),
			b:    globs(func(m *registry.Model) { m.Transport = &registry.Transport{BaseURL: "https://b.example/v1"} }),
		},
	}
	for _, tc := range distinct {
		if got, want := digest(t, tc.a), digest(t, tc.b); got == want {
			t.Fatalf("TopGlobsDigest collapsed a non-secret difference in %s", tc.name)
		}
	}
}

// TestMCPServerWireDigest_ExcludesSecretValuesWhileMergeDetectsChanges pins the
// same contract for global mcp.json entries: literal header, env, URL, and
// argument credentials never enter the wire digest, while the local merge still
// notices a credential-only difference and honors overwrite.
func TestMCPServerWireDigest_ExcludesSecretValuesWhileMergeDetectsChanges(t *testing.T) {
	entry := func(body string) json.RawMessage { return json.RawMessage(body) }
	secretPairs := []struct {
		name string
		a, b json.RawMessage
	}{
		{
			name: "headers_authorization",
			a:    entry(`{"command":"serve","headers":{"Authorization":"Bearer a","Accept":"json"}}`),
			b:    entry(`{"command":"serve","headers":{"Authorization":"Bearer b","Accept":"json"}}`),
		},
		{
			name: "env_api_token",
			a:    entry(`{"command":"serve","env":{"API_TOKEN":"token-a","MODE":"strict"}}`),
			b:    entry(`{"command":"serve","env":{"API_TOKEN":"token-b","MODE":"strict"}}`),
		},
		{
			name: "url_secret_parts",
			a:    entry(`{"url":"https://u:p1@gw.example/mcp?signature=k1"}`),
			b:    entry(`{"url":"https://u:p2@gw.example/mcp?signature=k2"}`),
		},
		{
			name: "args_flag_value",
			a:    entry(`{"command":"serve","args":["--token=mcp-secret-a","--port","9000"]}`),
			b:    entry(`{"command":"serve","args":["--token=mcp-secret-b","--port","9000"]}`),
		},
		{
			name: "args_value_after_flag",
			a:    entry(`{"command":"serve","args":["--header","Authorization: Bearer a"]}`),
			b:    entry(`{"command":"serve","args":["--header","Authorization: Bearer b"]}`),
		},
	}
	for _, tc := range secretPairs {
		t.Run(tc.name, func(t *testing.T) {
			ah, err := MCPServerWireDigest(tc.a)
			if err != nil {
				t.Fatalf("MCPServerWireDigest: %v", err)
			}
			bh, err := MCPServerWireDigest(tc.b)
			if err != nil {
				t.Fatalf("MCPServerWireDigest: %v", err)
			}
			if ah != bh {
				t.Fatalf("MCPServerWireDigest differs on a secret-only change: %q vs %q", ah, bh)
			}

			root := t.TempDir()
			if _, err := MergeGlobalMCPServers(root, []MCPServerUpdate{{Name: "srv", RawJSON: tc.a}}); err != nil {
				t.Fatalf("MergeGlobalMCPServers: %v", err)
			}
			outcomes, err := MergeGlobalMCPServers(root, []MCPServerUpdate{{Name: "srv", RawJSON: tc.b}})
			if err != nil {
				t.Fatalf("MergeGlobalMCPServers: %v", err)
			}
			if got := outcomes[0].Action; got != "skipped" {
				t.Fatalf("secret-only difference without overwrite action = %q, want skipped", got)
			}
			outcomes, err = MergeGlobalMCPServers(root, []MCPServerUpdate{{Name: "srv", RawJSON: tc.b, Overwrite: true}})
			if err != nil {
				t.Fatalf("MergeGlobalMCPServers overwrite: %v", err)
			}
			if got := outcomes[0].Action; got != "updated" {
				t.Fatalf("secret-only difference with overwrite action = %q, want updated", got)
			}
		})
	}

	// An empty value is still present: scrubbing replaces only non-empty
	// values, so the key's presence keeps its own identity.
	empty, err := MCPServerWireDigest(entry(`{"command":"serve","env":{"API_TOKEN":""}}`))
	if err != nil {
		t.Fatalf("MCPServerWireDigest: %v", err)
	}
	absent, err := MCPServerWireDigest(entry(`{"command":"serve"}`))
	if err != nil {
		t.Fatalf("MCPServerWireDigest: %v", err)
	}
	redacted, err := MCPServerWireDigest(entry(`{"command":"serve","env":{"API_TOKEN":"secret"}}`))
	if err != nil {
		t.Fatalf("MCPServerWireDigest: %v", err)
	}
	if empty == absent || empty == redacted {
		t.Fatalf("MCPServerWireDigest collapsed an empty env entry into absent or redacted")
	}
}

func TestPortableLayerSubset_FiltersHostPathsAndCredentialEnv(t *testing.T) {
	layer := launchconfig.Layer{
		Model:                       "model",
		FastCheapModel:              "cheap",
		Agent:                       "agent",
		ReasoningEffort:             "high",
		ContextStrategy:             "strategy",
		CompactAtPercent:            new(50),
		OpenAIResponsesContinuation: "auto",
		ProviderIdleTimeout:         "5m",
		Sandbox:                     "workspace",
		CommitProvenance:            "always",
		SandboxNet:                  new(true),
		MaxRounds:                   new(3),
		MaxSubagentDepth:            new(2),
		MaxConcurrentDelegateTurns:  new(4),
		MaxRetainedTerminal:         new(10),
		NonInteractive:              new(true),
		MemoryEnabled:               new(false),
		AppReplaySize:               new(20),
		ModelFallbacks:              new([]string{"one", "two"}),
		Verbose:                     new(true),
		APILog:                      new(true),
		ExportATIFProviderHandles:   "handles",
		SystemPromptMode:            "file",
		SystemPromptFile:            "/local/system.md",
		SystemPromptText:            "inline text",
		SystemPromptAppendMode:      "file",
		SystemPromptAppendFile:      "/local/append.md",
		SystemPromptAppendText:      "append text",
		SystemPromptAppend:          []string{"/local/fragment.md"},
		MCPs:                        []launchconfig.MCPServerSpec{{Name: "srv", Command: "cmd", Args: []string{"--token=inline-mcp-arg-secret"}}},
		Env: map[string]string{
			"SAFE_VALUE":              "1",
			"ANTHROPIC_API_KEY":       "sk-secret",
			"XDG_CONFIG_HOME":         "/host/xdg-config",
			"HOME":                    "/host/home",
			"XDG_STATE_HOME":          "/host/xdg-state",
			"TMPDIR":                  "/host/tmp",
			"EVENER_PROVIDERS_CONFIG": "/host/providers.toml",
			"EDITOR":                  "vim",
			"LOG_LEVEL":               "debug",
			"NO_COLOR":                "1",
			"HTTPS_PROXY":             "http://proxyuser:proxy-secret-pass@proxy.corp:8080",
			"HTTP_PROXY":              "http://proxy.corp:8080",
			"NO_PROXY":                "localhost,127.0.0.1",
			"CUSTOM_ENDPOINT":         "https://u:inline-url-secret@db.internal/app",
			"CUSTOM_HEADER":           "Bearer inline-bearer-secret",
		},
		SkillsDirs:     []string{"/local/skills"},
		PluginDirs:     []string{"/local/plugins"},
		MCPConfigs:     []string{"/local/mcp.json"},
		TraceFile:      "/local/trace.json",
		CPUProfile:     "/local/cpu.prof",
		ExportATIFPath: "/local/atif.json",
	}

	portable := PortableLayerSubset(layer)

	if portable.Model != "model" || portable.Agent != "agent" || portable.Sandbox != "workspace" {
		t.Fatalf("portable scalars were not copied: %+v", portable)
	}
	if portable.CompactAtPercent == nil || *portable.CompactAtPercent != 50 {
		t.Fatalf("compact_at_percent was not copied")
	}
	if portable.ModelFallbacks == nil || len(*portable.ModelFallbacks) != 2 {
		t.Fatalf("model_fallbacks was not copied")
	}
	if len(portable.MCPs) != 0 {
		t.Fatalf("inline mcps leaked into the portable layer: %+v", portable.MCPs)
	}
	if got := portable.Env["SAFE_VALUE"]; got != "1" {
		t.Fatalf("non-credential env was not copied: %q", got)
	}
	if _, ok := portable.Env["ANTHROPIC_API_KEY"]; ok {
		t.Fatalf("credential env key was copied")
	}
	for _, key := range []string{"XDG_CONFIG_HOME", "HOME", "XDG_STATE_HOME", "TMPDIR", "EVENER_PROVIDERS_CONFIG"} {
		if _, ok := portable.Env[key]; ok {
			t.Fatalf("host directory env key %q was copied", key)
		}
	}
	for _, key := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "CUSTOM_ENDPOINT", "CUSTOM_HEADER"} {
		if _, ok := portable.Env[key]; ok {
			t.Fatalf("host-specific or credential-bearing env key %q was copied", key)
		}
	}
	if got := portable.Env["EDITOR"]; got != "vim" {
		t.Fatalf("non-path env EDITOR = %q, want it copied", got)
	}
	if got := portable.Env["LOG_LEVEL"]; got != "debug" {
		t.Fatalf("non-path env LOG_LEVEL = %q, want it copied", got)
	}
	if got := portable.Env["NO_COLOR"]; got != "1" {
		t.Fatalf("non-path env NO_COLOR = %q, want it copied", got)
	}

	if portable.SkillsDirs != nil || portable.PluginDirs != nil || portable.MCPConfigs != nil {
		t.Fatalf("path lists leaked into portable layer")
	}
	if portable.SystemPromptFile != "" || portable.SystemPromptAppendFile != "" {
		t.Fatalf("path scalars leaked into portable layer")
	}
	if portable.TraceFile != "" || portable.CPUProfile != "" || portable.ExportATIFPath != "" {
		t.Fatalf("trace/profile paths leaked into portable layer")
	}
	if portable.SystemPromptMode != "file" || portable.SystemPromptAppendMode != "file" {
		t.Fatalf("file prompt modes were not preserved: %+v", portable)
	}
	if portable.SystemPromptText != "" || portable.SystemPromptAppendText != "" {
		t.Fatalf("prompt text leaked without inline mode")
	}

	inline := launchconfig.Layer{SystemPromptMode: "inline", SystemPromptText: "hello", SystemPromptAppendMode: "inline", SystemPromptAppendText: "more"}
	inlinePortable := PortableLayerSubset(inline)
	if inlinePortable.SystemPromptText != "hello" || inlinePortable.SystemPromptAppendText != "more" {
		t.Fatalf("inline prompt text was not copied: %+v", inlinePortable)
	}
	if inlinePortable.SystemPromptMode != "inline" || inlinePortable.SystemPromptAppendMode != "inline" {
		t.Fatalf("inline prompt modes were not copied")
	}

	// A legacy system_prompt_append list with no mode resolves to the file
	// mode the launch merge applies, and its paths still never travel.
	legacy := launchconfig.Layer{SystemPromptAppend: []string{"/host/a.md"}}
	legacyPortable := PortableLayerSubset(legacy)
	if legacyPortable.SystemPromptAppendMode != "file" {
		t.Fatalf("legacy file-backed append mode = %q, want the effective file mode", legacyPortable.SystemPromptAppendMode)
	}
	if legacyPortable.SystemPromptAppend != nil {
		t.Fatalf("legacy append paths leaked into the portable layer: %v", legacyPortable.SystemPromptAppend)
	}
}

func TestMergeGlobalMCPServers_Mode0600AndSymlinkPreserve(t *testing.T) {
	root := t.TempDir()
	dotfiles := filepath.Join(root, "dotfiles")
	if err := os.MkdirAll(dotfiles, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dotfiles, "mcp.json")
	existing := `{"mcpServers":{"remote":{"command":"remote-cmd"}},"customTop":{"keep":true}}`
	if err := os.WriteFile(target, []byte(existing), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "mcp.json")); err != nil {
		t.Fatal(err)
	}

	outcomes, err := MergeGlobalMCPServers(root, []MCPServerUpdate{
		{Name: "remote", RawJSON: json.RawMessage(`{"command":"changed"}`)},
		{Name: "fresh", RawJSON: json.RawMessage(`{"command":"fresh-cmd"}`)},
	})
	if err != nil {
		t.Fatalf("MergeGlobalMCPServers: %v", err)
	}
	byName := outcomesByName(t, outcomes)
	if byName["remote"].Action != "skipped" {
		t.Fatalf("remote action = %q, want skipped", byName["remote"].Action)
	}
	if byName["fresh"].Action != "added" {
		t.Fatalf("fresh action = %q, want added", byName["fresh"].Action)
	}
	if info, err := os.Lstat(filepath.Join(root, "mcp.json")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("mcp.json symlink was severed: err=%v", err)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("merged mcp.json is not valid JSON: %v", err)
	}
	servers := map[string]struct {
		Command string `json:"command"`
	}{}
	if err := json.Unmarshal(document["mcpServers"], &servers); err != nil {
		t.Fatalf("merged mcpServers is not valid JSON: %v", err)
	}
	customTop := map[string]bool{}
	if err := json.Unmarshal(document["customTop"], &customTop); err != nil {
		t.Fatalf("unknown top-level key is not valid JSON: %v", err)
	}
	if servers["remote"].Command != "remote-cmd" {
		t.Fatalf("remote-only/unchanged server was overwritten")
	}
	if servers["fresh"].Command != "fresh-cmd" {
		t.Fatalf("fresh server missing")
	}
	if !customTop["keep"] {
		t.Fatalf("unknown top-level key was dropped")
	}
	if info, err := os.Stat(target); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v, want 0640", info.Mode().Perm())
	}

	if _, err := MergeGlobalMCPServers(root, []MCPServerUpdate{
		{Name: "remote", RawJSON: json.RawMessage(`{"command":"changed"}`), Overwrite: true},
	}); err != nil {
		t.Fatalf("MergeGlobalMCPServers overwrite: %v", err)
	}
	data, err = os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	servers = map[string]struct {
		Command string `json:"command"`
	}{}
	if err := json.Unmarshal(document["mcpServers"], &servers); err != nil {
		t.Fatal(err)
	}
	if servers["remote"].Command != "changed" {
		t.Fatalf("overwrite did not replace server")
	}

	freshRoot := t.TempDir()
	if _, err := MergeGlobalMCPServers(freshRoot, []MCPServerUpdate{
		{Name: "only", RawJSON: json.RawMessage(`{"command":"only-cmd"}`)},
	}); err != nil {
		t.Fatalf("MergeGlobalMCPServers new file: %v", err)
	}
	info, err := os.Stat(filepath.Join(freshRoot, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("new mcp.json mode = %v, want 0600", info.Mode().Perm())
	}

	// A top-level JSON null is an empty config to the reader, and a merge must
	// initialize the document rather than assigning into a nil map.
	nullRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(nullRoot, "mcp.json"), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	outcomes, err = MergeGlobalMCPServers(nullRoot, []MCPServerUpdate{
		{Name: "null-doc", RawJSON: json.RawMessage(`{"command":"null-doc-cmd"}`)},
	})
	if err != nil {
		t.Fatalf("MergeGlobalMCPServers over a null document: %v", err)
	}
	if byName := outcomesByName(t, outcomes); byName["null-doc"].Action != "added" {
		t.Fatalf("null-doc action = %q, want added", byName["null-doc"].Action)
	}
	rawServers, err := ReadGlobalMCPServers(nullRoot)
	if err != nil {
		t.Fatalf("ReadGlobalMCPServers over a merged null document: %v", err)
	}
	if rawServers == nil || len(rawServers) != 1 {
		t.Fatalf("merged null document servers = %+v, want one entry", rawServers)
	}

	nullServersRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(nullServersRoot, "mcp.json"), []byte(`{"mcpServers":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeGlobalMCPServers(nullServersRoot, []MCPServerUpdate{
		{Name: "null-servers", RawJSON: json.RawMessage(`{"command":"null-servers-cmd"}`)},
	}); err != nil {
		t.Fatalf("MergeGlobalMCPServers over null mcpServers: %v", err)
	}
	rawServers, err = ReadGlobalMCPServers(nullServersRoot)
	if err != nil {
		t.Fatalf("ReadGlobalMCPServers over merged null mcpServers: %v", err)
	}
	if rawServers == nil || len(rawServers) != 1 {
		t.Fatalf("merged null mcpServers = %+v, want one entry", rawServers)
	}

	readNull := t.TempDir()
	if err := os.WriteFile(filepath.Join(readNull, "mcp.json"), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	rawServers, err = ReadGlobalMCPServers(readNull)
	if err != nil {
		t.Fatalf("ReadGlobalMCPServers over a null document: %v", err)
	}
	if rawServers == nil || len(rawServers) != 0 {
		t.Fatalf("null document servers = %+v, want an empty non-nil map", rawServers)
	}
}

// A server entry that is valid JSON but not the runtime server shape must fail
// on its own, leaving a previously working definition in place while valid
// siblings in the same batch still merge, without expanding their expressions.
func TestMergeGlobalMCPServers_RejectsMalformedServerShapeKeepingExisting(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "mcp.json")
	seed := `{"mcpServers":{"existing":{"command":"ok","args":["--v"]}}}`
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	outcomes, err := MergeGlobalMCPServers(root, []MCPServerUpdate{
		{Name: "existing", RawJSON: json.RawMessage(`{"command":"ok","args":"not-an-array"}`), Overwrite: true},
		{Name: "bad-new", RawJSON: json.RawMessage(`null`)},
		{Name: "valid-env", RawJSON: json.RawMessage(`{"type":"http","url":"https://api.example/mcp","headers":{"Authorization":"Bearer ${UNSET_HOST_TOKEN}"}}`)},
	})
	if err != nil {
		t.Fatalf("MergeGlobalMCPServers: %v", err)
	}
	byName := outcomesByName(t, outcomes)
	if got := byName["existing"].Action; got != "failed" {
		t.Fatalf("existing action = %q, want failed for a malformed server shape", got)
	}
	if got := byName["bad-new"].Action; got != "failed" {
		t.Fatalf("bad-new action = %q, want failed for a non-object entry", got)
	}
	if got := byName["valid-env"].Action; got != "added" {
		t.Fatalf("valid-env action = %q, want added", got)
	}

	servers, err := ReadGlobalMCPServers(root)
	if err != nil {
		t.Fatalf("ReadGlobalMCPServers: %v", err)
	}
	var existing struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if err := json.Unmarshal(servers["existing"], &existing); err != nil {
		t.Fatalf("existing entry is not the working definition: %v", err)
	}
	if existing.Command != "ok" || len(existing.Args) != 1 || existing.Args[0] != "--v" {
		t.Fatalf("existing server = %+v, want the pre-existing working definition", existing)
	}
	if _, ok := servers["bad-new"]; ok {
		t.Fatalf("malformed bad-new entry was written to mcp.json")
	}
	var linked struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(servers["valid-env"], &linked); err != nil {
		t.Fatalf("valid-env entry is not valid JSON: %v", err)
	}
	if linked.Type != "http" || linked.URL != "https://api.example/mcp" {
		t.Fatalf("valid-env entry = %+v, want the incoming definition", linked)
	}
	if got := linked.Headers["Authorization"]; got != "Bearer ${UNSET_HOST_TOKEN}" {
		t.Fatalf("Authorization header = %q, want the unexpanded reference preserved", got)
	}
}

func TestGlobalMCPServers_CaseVariantKeyDetectedAndCanonicalized(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "mcp.json")
	seed := `{"MCPServers":{"existing":{"command":"old"},"untouched":{"command":"keep"}},"otherKey":true}`
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}

	servers, err := ReadGlobalMCPServers(root)
	if err != nil {
		t.Fatalf("ReadGlobalMCPServers: %v", err)
	}
	for _, name := range []string{"existing", "untouched"} {
		if _, ok := servers[name]; !ok {
			t.Errorf("case-variant server %q was not inventoried; servers = %v", name, servers)
		}
	}

	outcomes, err := MergeGlobalMCPServers(root, []MCPServerUpdate{
		{Name: "existing", RawJSON: json.RawMessage(`{"command":"different"}`)},
	})
	if err != nil {
		t.Fatalf("MergeGlobalMCPServers over a different case-variant entry: %v", err)
	}
	if byName := outcomesByName(t, outcomes); byName["existing"].Action != "skipped" {
		t.Errorf("existing action = %q, want skipped", byName["existing"].Action)
	}
	untouched, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read mcp.json: %v", err)
	}
	if string(untouched) != seed {
		t.Errorf("a skipped merge rewrote mcp.json:\n got %s\nwant %s", untouched, seed)
	}

	outcomes, err = MergeGlobalMCPServers(root, []MCPServerUpdate{
		{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)},
	})
	if err != nil {
		t.Fatalf("MergeGlobalMCPServers adding a server: %v", err)
	}
	if byName := outcomesByName(t, outcomes); byName["added"].Action != "added" {
		t.Errorf("added action = %q, want added", byName["added"].Action)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read merged mcp.json: %v", err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("merged mcp.json is not valid JSON: %v", err)
	}
	mcpKeys := 0
	for key := range document {
		if strings.EqualFold(key, "mcpServers") {
			mcpKeys++
		}
	}
	if mcpKeys != 1 {
		t.Fatalf("merged mcp.json has %d mcpServers keys, want exactly one: %s", mcpKeys, data)
	}
	rawServers, ok := document["mcpServers"]
	if !ok {
		t.Fatalf("merged mcp.json has no canonical mcpServers key: %s", data)
	}
	merged := map[string]struct {
		Command string `json:"command"`
	}{}
	if err := json.Unmarshal(rawServers, &merged); err != nil {
		t.Fatalf("merged mcpServers is not valid JSON: %v", err)
	}
	for name, want := range map[string]string{"existing": "old", "untouched": "keep", "added": "added-cmd"} {
		if merged[name].Command != want {
			t.Errorf("merged server %q = %q, want %q", name, merged[name].Command, want)
		}
	}
	var other bool
	if err := json.Unmarshal(document["otherKey"], &other); err != nil {
		t.Fatalf("otherKey is not a boolean: %v", err)
	}
	if !other {
		t.Error("unrelated top-level key otherKey was not preserved")
	}
}

func writeSkill(t *testing.T, root, name string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		dest := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUserSkills_ImmediateChildSymlinkAllowedInternalRejected(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	writeSkill(t, skillsRoot, "alpha", map[string]string{"SKILL.md": "# alpha", "bin/run.sh": "#!/bin/sh\n"})
	external := t.TempDir()
	writeSkill(t, external, "beta", map[string]string{"SKILL.md": "# beta", "data.txt": "beta"})
	if err := os.Symlink(filepath.Join(external, "beta"), filepath.Join(skillsRoot, "beta")); err != nil {
		t.Fatal(err)
	}

	skills, warnings, err := ReadUserSkills(root)
	if err != nil {
		t.Fatalf("ReadUserSkills: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("healthy skills produced warnings: %v", warnings)
	}
	if len(skills) != 2 {
		t.Fatalf("ReadUserSkills returned %d skills, want 2", len(skills))
	}
	digests := map[string]string{}
	for _, s := range skills {
		digests[s.Name] = s.SHA256
		if s.SHA256 == "" {
			t.Fatalf("skill %q has empty digest", s.Name)
		}
	}

	realRoot := t.TempDir()
	writeSkill(t, filepath.Join(realRoot, "skills"), "beta", map[string]string{"SKILL.md": "# beta", "data.txt": "beta"})
	realSkills, _, err := ReadUserSkills(realRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(realSkills) != 1 || realSkills[0].SHA256 != digests["beta"] {
		t.Fatalf("symlinked skill digest does not match its real directory")
	}

	internalRoot := t.TempDir()
	internalSkills := filepath.Join(internalRoot, "skills")
	writeSkill(t, internalSkills, "healthy", map[string]string{"SKILL.md": "# healthy"})
	writeSkill(t, internalSkills, "bad", map[string]string{"SKILL.md": "# bad"})
	if err := os.Symlink(filepath.Join(external, "beta", "data.txt"), filepath.Join(internalSkills, "bad", "link")); err != nil {
		t.Fatal(err)
	}
	loaded, warnings, err := ReadUserSkills(internalRoot)
	if err != nil {
		t.Fatalf("ReadUserSkills with one broken skill: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Name != "healthy" {
		t.Fatalf("healthy sibling was hidden by a broken skill: %+v", loaded)
	}
	if len(warnings) == 0 {
		t.Fatalf("broken skill produced no warning")
	}

	deepRoot := t.TempDir()
	deepSkills := filepath.Join(deepRoot, "skills")
	writeSkill(t, deepSkills, "healthy", map[string]string{"SKILL.md": "# healthy"})
	deepRel := "a/b/c/d/e/f/g/h/file.txt"
	writeSkill(t, deepSkills, "deep", map[string]string{"SKILL.md": "# deep", deepRel: "too deep"})
	loaded, warnings, err = ReadUserSkills(deepRoot)
	if err != nil {
		t.Fatalf("ReadUserSkills with a too-deep skill: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Name != "healthy" {
		t.Fatalf("healthy sibling was hidden by a too-deep skill: %+v", loaded)
	}
	if len(warnings) == 0 {
		t.Fatalf("too-deep skill produced no warning")
	}

	bigRoot := t.TempDir()
	bigSkills := filepath.Join(bigRoot, "skills")
	writeSkill(t, bigSkills, "healthy", map[string]string{"SKILL.md": "# healthy"})
	writeSkill(t, bigSkills, "big", map[string]string{"SKILL.md": "# big"})
	bigFile := filepath.Join(bigSkills, "big", "big.bin")
	if err := os.WriteFile(bigFile, make([]byte, MaxSkillFileBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, warnings, err = ReadUserSkills(bigRoot)
	if err != nil {
		t.Fatalf("ReadUserSkills with an oversized skill: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Name != "healthy" {
		t.Fatalf("healthy sibling was hidden by an oversized skill: %+v", loaded)
	}
	if len(warnings) == 0 {
		t.Fatalf("oversized skill produced no warning")
	}

	nameRoot := t.TempDir()
	nameSkills := filepath.Join(nameRoot, "skills")
	writeSkill(t, nameSkills, "healthy", map[string]string{"SKILL.md": "# healthy"})
	writeSkill(t, nameSkills, "bad name", map[string]string{"SKILL.md": "# bad name"})
	loaded, warnings, err = ReadUserSkills(nameRoot)
	if err != nil {
		t.Fatalf("ReadUserSkills with an invalid name: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Name != "healthy" {
		t.Fatalf("healthy sibling was hidden by an invalid skill name: %+v", loaded)
	}
	if len(warnings) == 0 {
		t.Fatalf("invalid skill name produced no warning")
	}

	applyRoot := t.TempDir()
	outcomes, err := ApplyUserSkills(applyRoot, []SkillWrite{
		{Name: "escape", Files: []SkillFile{{RelPath: "../escape", Content: []byte("x")}}},
		{Name: "absolute", Files: []SkillFile{{RelPath: "/tmp/escape", Content: []byte("x")}}},
		{Name: "deep", Files: []SkillFile{{RelPath: "a/b/c/d/e/f/g/h/i", Content: []byte("x")}}},
		{Name: "oversize", Files: []SkillFile{{RelPath: "SKILL.md", Content: make([]byte, MaxSkillFileBytes+1)}}},
	})
	if err != nil {
		t.Fatalf("ApplyUserSkills: %v", err)
	}
	for _, o := range outcomes {
		if o.Action != "failed" {
			t.Fatalf("hostile skill %q action = %q, want failed", o.Name, o.Action)
		}
	}
	if _, err := os.Stat(filepath.Join(applyRoot, "escape")); !os.IsNotExist(err) {
		t.Fatalf("a skill payload wrote outside the skills root")
	}

	outcomes, err = ApplyUserSkills(applyRoot, []SkillWrite{{
		Name: "good",
		Files: []SkillFile{
			{RelPath: "SKILL.md", Content: []byte("# good")},
			{RelPath: "bin/run.sh", Content: []byte("#!/bin/sh\n"), Executable: true},
			{RelPath: "data/plain.txt", Content: []byte("plain")},
		},
	}})
	if err != nil {
		t.Fatalf("ApplyUserSkills good: %v", err)
	}
	if outcomes[0].Action != "added" {
		t.Fatalf("good skill action = %q, want added", outcomes[0].Action)
	}
	info, err := os.Stat(filepath.Join(applyRoot, "skills", "good", "bin", "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("executable bit was not preserved")
	}
	info, err = os.Stat(filepath.Join(applyRoot, "skills", "good", "data", "plain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 != 0 {
		t.Fatalf("non-executable file became executable")
	}

	if read, _, err := ReadUserSkills(applyRoot); err != nil {
		t.Fatalf("ReadUserSkills after apply: %v", err)
	} else if len(read) != 1 || read[0].Name != "good" {
		t.Fatalf("applied skill is not discoverable: %+v", read)
	}

	outcomes, err = ApplyUserSkills(applyRoot, []SkillWrite{{
		Name:      "good",
		Files:     []SkillFile{{RelPath: "SKILL.md", Content: []byte("# replaced")}},
		Overwrite: true,
	}})
	if err != nil {
		t.Fatalf("ApplyUserSkills overwrite: %v", err)
	}
	if outcomes[0].Action != "updated" {
		t.Fatalf("overwrite action = %q, want updated", outcomes[0].Action)
	}
	found := false
	entries, err := os.ReadDir(filepath.Join(applyRoot, "skills"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".provision-") {
			t.Fatalf("staging or backup directory %q was left behind", e.Name())
		}
		if e.Name() == "good" {
			found = true
		}
	}
	if !found {
		t.Fatalf("overwritten skill is missing")
	}
}

// TestStageSkillFiles_RefusesExistingDestinationCollision pins the staging
// guard: a skill file whose path already resolves to an entry in the fresh
// staging directory — which happens when an earlier file in the same skill
// collides on the target filesystem — fails the skill instead of silently
// overwriting the staged copy.
func TestStageSkillFiles_RefusesExistingDestinationCollision(t *testing.T) {
	stage := t.TempDir()
	const existing = "already staged"
	if err := os.WriteFile(filepath.Join(stage, "SKILL.md"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	err := stageSkillFiles(stage, []SkillFile{{RelPath: "SKILL.md", Content: []byte("replacement")}}, "")
	if err == nil {
		t.Fatal("stageSkillFiles accepted a file that collides with an existing staged path")
	}
	data, readErr := os.ReadFile(filepath.Join(stage, "SKILL.md"))
	if readErr != nil {
		t.Fatalf("read preserved staged file: %v", readErr)
	}
	if string(data) != existing {
		t.Fatalf("existing staged file = %q, want it preserved", data)
	}
}

// TestApplyUserSkills_DistinctCaseFilesMatchFilesystemCaseSensitivity pins the
// filesystem-dependent outcome for a skill that carries both README.md and
// readme.md: both survive where the volume distinguishes them by case, and the
// whole skill fails before the swap where it does not, leaving any installed
// copy untouched.
func TestApplyUserSkills_DistinctCaseFilesMatchFilesystemCaseSensitivity(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	if err := os.MkdirAll(skillsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	caseInsensitive := probeCaseInsensitivity(t, skillsRoot)
	if caseInsensitive {
		writeSkill(t, skillsRoot, "case", map[string]string{"SKILL.md": "installed"})
	}

	files := []SkillFile{
		{RelPath: "SKILL.md", Content: []byte("# case")},
		{RelPath: "README.md", Content: []byte("upper")},
		{RelPath: "readme.md", Content: []byte("lower")},
	}
	outcomes, err := ApplyUserSkills(root, []SkillWrite{{
		Name:      "case",
		Files:     files,
		Overwrite: caseInsensitive,
	}})
	if err != nil {
		t.Fatalf("ApplyUserSkills: %v", err)
	}
	byName := outcomesByName(t, outcomes)
	if caseInsensitive {
		if byName["case"].Action != "failed" {
			t.Fatalf("case-colliding skill action = %q, want failed on a case-insensitive volume", byName["case"].Action)
		}
		data, readErr := os.ReadFile(filepath.Join(skillsRoot, "case", "SKILL.md"))
		if readErr != nil {
			t.Fatalf("installed skill was not preserved: %v", readErr)
		}
		if string(data) != "installed" {
			t.Fatalf("installed skill content = %q, want the pre-existing copy", data)
		}
		return
	}
	if byName["case"].Action != "added" {
		t.Fatalf("distinct-case skill action = %q, want added on a case-sensitive volume", byName["case"].Action)
	}
	for rel, want := range map[string]string{"README.md": "upper", "readme.md": "lower"} {
		data, readErr := os.ReadFile(filepath.Join(skillsRoot, "case", rel))
		if readErr != nil {
			t.Fatalf("read %s: %v", rel, readErr)
		}
		if string(data) != want {
			t.Fatalf("%s content = %q, want %q", rel, data, want)
		}
	}
}

// probeCaseInsensitivity reports whether dir resolves names case-insensitively.
func probeCaseInsensitivity(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "case-probe.txt")
	if err := os.WriteFile(probe, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(probe) }()
	_, err := os.Lstat(filepath.Join(dir, "CASE-PROBE.TXT"))
	return err == nil
}

func TestUserCommands_ValidationAndAtomicWrite(t *testing.T) {
	root := t.TempDir()
	outcomes, err := ApplyUserCommands(root, []CommandWrite{
		{Name: "hello", Content: "hello body"},
		{Name: "bad:name", Content: "x"},
		{Name: "bad name", Content: "x"},
		{Name: "", Content: "x"},
		{Name: "too-big", Content: strings.Repeat("x", MaxCommandFileBytes+1)},
	})
	if err != nil {
		t.Fatalf("ApplyUserCommands: %v", err)
	}
	byName := outcomesByName(t, outcomes)
	if byName["hello"].Action != "added" {
		t.Fatalf("hello action = %q, want added", byName["hello"].Action)
	}
	for _, name := range []string{"bad:name", "bad name", "", "too-big"} {
		if byName[name].Action != "failed" {
			t.Fatalf("%q action = %q, want failed", name, byName[name].Action)
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, "commands"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "hello.md" {
		t.Fatalf("commands dir = %v, want only hello.md", entries)
	}
	info, err := os.Stat(filepath.Join(root, "commands", "hello.md"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("command mode = %v, want 0644", info.Mode().Perm())
	}

	if err := os.WriteFile(filepath.Join(root, "commands", "bad:name.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "commands", "big.md"), make([]byte, MaxCommandFileBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}

	read, warnings, err := ReadUserCommands(root)
	if err != nil {
		t.Fatalf("ReadUserCommands: %v", err)
	}
	if len(read) != 1 || read[0].Name != "hello" || read[0].SHA256 == "" {
		t.Fatalf("ReadUserCommands = %+v", read)
	}
	if len(warnings) < 2 {
		t.Fatalf("broken command files produced %d warnings, want at least 2", len(warnings))
	}

	outcomes, err = ApplyUserCommands(root, []CommandWrite{{Name: "hello", Content: "hello body"}})
	if err != nil {
		t.Fatal(err)
	}
	if outcomes[0].Action != "unchanged" {
		t.Fatalf("same content action = %q, want unchanged", outcomes[0].Action)
	}

	dotfiles := filepath.Join(root, "dotfiles")
	if err := os.MkdirAll(dotfiles, 0o700); err != nil {
		t.Fatal(err)
	}
	linkTarget := filepath.Join(dotfiles, "linked.md")
	if err := os.WriteFile(linkTarget, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkTarget, filepath.Join(root, "commands", "linked.md")); err != nil {
		t.Fatal(err)
	}
	outcomes, err = ApplyUserCommands(root, []CommandWrite{{Name: "linked", Content: "new"}})
	if err != nil {
		t.Fatal(err)
	}
	if outcomes[0].Action != "skipped" {
		t.Fatalf("differing command without overwrite action = %q, want skipped", outcomes[0].Action)
	}
	outcomes, err = ApplyUserCommands(root, []CommandWrite{{Name: "linked", Content: "new", Overwrite: true}})
	if err != nil {
		t.Fatal(err)
	}
	if outcomes[0].Action != "updated" {
		t.Fatalf("differing command with overwrite action = %q, want updated", outcomes[0].Action)
	}
	if info, err := os.Lstat(filepath.Join(root, "commands", "linked.md")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("command symlink was severed: err=%v", err)
	}
	data, err := os.ReadFile(linkTarget)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Fatalf("symlink target = %q, want new", data)
	}
}
