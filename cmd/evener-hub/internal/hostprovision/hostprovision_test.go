package hostprovision

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/launchconfig"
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

func assertProviderMergeActions(t *testing.T, outcomes []ProviderMergeOutcome, want map[string]string) {
	t.Helper()
	actions := providerActions(t, outcomes)
	for k, w := range want {
		if got := actions[k].Action; got != w {
			t.Fatalf("%s action = %q, want %q", k, got, w)
		}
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

func TestMergeProvidersLayer_PreservesRemoteOnlyAndProtectsActiveImplicit(t *testing.T) {
	same := registry.Provider{Base: "https://same.example/v1", Protocol: registry.ProtocolOpenAIChat}
	dst := &registry.Layer{
		Providers: map[string]registry.Provider{
			"remote-only": {Base: "https://remote-only.example/v1", Protocol: registry.ProtocolOpenAIChat},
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
		t.Fatal("remote-only provider was dropped")
	}
	if _, ok := merged.Providers["anthropic"]; ok {
		t.Fatal("active implicit provider written without overwrite")
	}
	assertProviderMergeActions(t, outcomes, map[string]string{
		"same": "unchanged", "changed": "skipped", "fresh": "added", "anthropic": "skipped",
	})

	merged, outcomes, err = MergeProvidersLayer(dst, incoming, map[string]bool{"changed": true, "anthropic": true}, false, false, activeImplicit)
	if err != nil {
		t.Fatalf("MergeProvidersLayer overwrite: %v", err)
	}
	assertProviderMergeActions(t, outcomes, map[string]string{"changed": "updated", "anthropic": "added"})
	if merged.Providers["changed"].Base != "https://new.example/v1" {
		t.Fatalf("changed base = %q", merged.Providers["changed"].Base)
	}
	if _, ok := merged.Providers["anthropic"]; !ok {
		t.Fatal("active implicit provider not shadowed with overwrite")
	}
}

func TestMergeProvidersLayer_DefaultAndGlobs(t *testing.T) {
	dst := &registry.Layer{Default: "old", TopGlobs: map[string]registry.Model{"*": {WireID: "old-wire"}}}
	incoming := &registry.Layer{Default: "new", TopGlobs: map[string]registry.Model{"*": {WireID: "new-wire"}}}

	merged, outcomes, err := MergeProvidersLayer(dst, incoming, nil, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertProviderMergeActions(t, outcomes, map[string]string{"default": "skipped", "globs": "skipped"})
	if merged.Default != "old" {
		t.Fatalf("default = %q, want old", merged.Default)
	}

	merged, outcomes, err = MergeProvidersLayer(dst, incoming, nil, true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertProviderMergeActions(t, outcomes, map[string]string{"default": "updated", "globs": "updated"})
	if merged.Default != "new" || merged.TopGlobs["*"].WireID != "new-wire" {
		t.Fatalf("overwrite did not update default/globs: %+v", merged)
	}
}

func TestProviderDigest_ExcludesSecretValuesWhileMergeDetectsChanges(t *testing.T) {
	prov := func(fn func(*registry.Provider)) registry.Provider {
		p := registry.Provider{Base: "openai", Protocol: registry.ProtocolOpenAIChat}
		fn(&p)
		return p
	}
	mustDigest := func(p registry.Provider) string {
		d, err := ProviderDigest("gw", p)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	for _, tc := range []struct {
		name string
		a, b registry.Provider
	}{
		{"api_key", prov(func(p *registry.Provider) { p.APIKey = "s1" }), prov(func(p *registry.Provider) { p.APIKey = "s2" })},
		{"credential_headers",
			prov(func(p *registry.Provider) { p.CredentialHeaders = map[string]string{"Authorization": "Bearer a"} }),
			prov(func(p *registry.Provider) { p.CredentialHeaders = map[string]string{"Authorization": "Bearer b"} })},
		{"base_url_secret_parts",
			prov(func(p *registry.Provider) { p.Transport.BaseURL = "https://u:p1@gw.example/v1?key=k1" }),
			prov(func(p *registry.Provider) { p.Transport.BaseURL = "https://u:p2@gw.example/v1?key=k2" })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if mustDigest(tc.a) != mustDigest(tc.b) {
				t.Fatalf("ProviderDigest moved on secret-only change")
			}
			dst := &registry.Layer{Providers: map[string]registry.Provider{"gw": tc.a}}
			inc := &registry.Layer{Providers: map[string]registry.Provider{"gw": tc.b}}
			_, outcomes, err := MergeProvidersLayer(dst, inc, nil, false, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertProviderMergeActions(t, outcomes, map[string]string{"gw": "skipped"})
			_, outcomes, err = MergeProvidersLayer(dst, inc, map[string]bool{"gw": true}, false, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertProviderMergeActions(t, outcomes, map[string]string{"gw": "updated"})
		})
	}

	for _, tc := range []struct {
		name string
		a, b registry.Provider
	}{
		{"base_url_host", prov(func(p *registry.Provider) { p.Transport.BaseURL = "https://a.example/v1" }), prov(func(p *registry.Provider) { p.Transport.BaseURL = "https://b.example/v1" })},
		{"default_model", prov(func(p *registry.Provider) { p.DefaultModel = "one" }), prov(func(p *registry.Provider) { p.DefaultModel = "two" })},
	} {
		if mustDigest(tc.a) == mustDigest(tc.b) {
			t.Fatalf("ProviderDigest collapsed non-secret difference in %s", tc.name)
		}
	}
}

func TestTopGlobsDigest_ExcludesSecretValuesWhileMergeDetectsChanges(t *testing.T) {
	globs := func(fn func(*registry.Model)) map[string]registry.Model {
		m := registry.Model{WireID: "wire"}
		fn(&m)
		return map[string]registry.Model{"*": m}
	}
	mustDigest := func(g map[string]registry.Model) string {
		d, err := TopGlobsDigest(g)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	for _, tc := range []struct {
		name string
		a, b map[string]registry.Model
	}{
		{"headers_authorization",
			globs(func(m *registry.Model) { m.Headers = map[string]string{"Authorization": "Bearer a"} }),
			globs(func(m *registry.Model) { m.Headers = map[string]string{"Authorization": "Bearer b"} })},
		{"transport_base_url_secret_parts",
			globs(func(m *registry.Model) {
				m.Transport = &registry.Transport{BaseURL: "https://u:p1@gw.example/v1?key=k1"}
			}),
			globs(func(m *registry.Model) {
				m.Transport = &registry.Transport{BaseURL: "https://u:p2@gw.example/v1?key=k2"}
			})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if mustDigest(tc.a) != mustDigest(tc.b) {
				t.Fatalf("TopGlobsDigest moved on secret-only change")
			}
			_, outcomes, err := MergeProvidersLayer(&registry.Layer{TopGlobs: tc.a}, &registry.Layer{TopGlobs: tc.b}, nil, false, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertProviderMergeActions(t, outcomes, map[string]string{"globs": "skipped"})
			_, outcomes, err = MergeProvidersLayer(&registry.Layer{TopGlobs: tc.a}, &registry.Layer{TopGlobs: tc.b}, nil, false, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertProviderMergeActions(t, outcomes, map[string]string{"globs": "updated"})
		})
	}

	for _, tc := range []struct {
		name string
		a, b map[string]registry.Model
	}{
		{"wire_id", globs(func(m *registry.Model) { m.WireID = "one" }), globs(func(m *registry.Model) { m.WireID = "two" })},
		{"transport_host",
			globs(func(m *registry.Model) { m.Transport = &registry.Transport{BaseURL: "https://a.example/v1"} }),
			globs(func(m *registry.Model) { m.Transport = &registry.Transport{BaseURL: "https://b.example/v1"} })},
	} {
		if mustDigest(tc.a) == mustDigest(tc.b) {
			t.Fatalf("TopGlobsDigest collapsed non-secret difference in %s", tc.name)
		}
	}
}

func TestMCPServerWireDigest_ExcludesSecretValuesWhileMergeDetectsChanges(t *testing.T) {
	mustDigest := func(raw string) string {
		d, err := MCPServerWireDigest(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tc := range []struct {
		name string
		a, b string
	}{
		{"headers_authorization", `{"command":"serve","headers":{"Authorization":"Bearer a","Accept":"json"}}`, `{"command":"serve","headers":{"Authorization":"Bearer b","Accept":"json"}}`},
		{"env_api_token", `{"command":"serve","env":{"API_TOKEN":"token-a","MODE":"strict"}}`, `{"command":"serve","env":{"API_TOKEN":"token-b","MODE":"strict"}}`},
		{"url_secret_parts", `{"url":"https://u:p1@gw.example/mcp?signature=k1"}`, `{"url":"https://u:p2@gw.example/mcp?signature=k2"}`},
		{"args_flag_value", `{"command":"serve","args":["--token=mcp-secret-a","--port","9000"]}`, `{"command":"serve","args":["--token=mcp-secret-b","--port","9000"]}`},
		{"args_value_after_flag", `{"command":"serve","args":["--header","Authorization: Bearer a"]}`, `{"command":"serve","args":["--header","Authorization: Bearer b"]}`},
		{"mixed_case_url", `{"URL":"https://u:p1@gw.example/mcp?signature=k1"}`, `{"URL":"https://u:p2@gw.example/mcp?signature=k2"}`},
		{"mixed_case_headers", `{"command":"serve","Headers":{"Authorization":"Bearer a","Accept":"json"}}`, `{"command":"serve","Headers":{"Authorization":"Bearer b","Accept":"json"}}`},
		{"mixed_case_env", `{"command":"serve","Env":{"API_TOKEN":"token-a","MODE":"strict"}}`, `{"command":"serve","Env":{"API_TOKEN":"token-b","MODE":"strict"}}`},
		{"mixed_case_args", `{"command":"serve","Args":["--token=mcp-secret-a","--port","9000"]}`, `{"command":"serve","Args":["--token=mcp-secret-b","--port","9000"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if mustDigest(tc.a) != mustDigest(tc.b) {
				t.Fatalf("MCPServerWireDigest moved on secret-only change")
			}
			if redacted, err := MCPServerDigestRedacted(json.RawMessage(tc.a)); err != nil || !redacted {
				t.Fatalf("MCPServerDigestRedacted = (%v, %v), want (true, nil)", redacted, err)
			}
			root := t.TempDir()
			if _, err := MergeGlobalMCPServers(root, []MCPServerUpdate{{Name: "srv", RawJSON: json.RawMessage(tc.a)}}); err != nil {
				t.Fatal(err)
			}
			outcomes, err := MergeGlobalMCPServers(root, []MCPServerUpdate{{Name: "srv", RawJSON: json.RawMessage(tc.b)}})
			if err != nil || outcomes[0].Action != "skipped" {
				t.Fatalf("no-overwrite merge = (%+v, %v), want skipped", outcomes, err)
			}
			outcomes, err = MergeGlobalMCPServers(root, []MCPServerUpdate{{Name: "srv", RawJSON: json.RawMessage(tc.b), Overwrite: true}})
			if err != nil || outcomes[0].Action != "updated" {
				t.Fatalf("overwrite merge = (%+v, %v), want updated", outcomes, err)
			}
		})
	}

	empty := mustDigest(`{"command":"serve","env":{"API_TOKEN":""}}`)
	absent := mustDigest(`{"command":"serve"}`)
	redacted := mustDigest(`{"command":"serve","env":{"API_TOKEN":"secret"}}`)
	if empty == absent || empty == redacted {
		t.Fatal("MCPServerWireDigest collapsed empty env entry into absent or redacted")
	}
}

func TestMCPServerWireDigest_RedactsOAuthSecrets(t *testing.T) {
	t.Parallel()
	mustDigest := func(raw string) string {
		t.Helper()
		digest, err := MCPServerWireDigest(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	mustRedacted := func(raw string) bool {
		t.Helper()
		redacted, err := MCPServerDigestRedacted(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		return redacted
	}

	secretA := `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-1","clientSecret":"secret-a"}}`
	secretB := `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-1","clientSecret":"secret-b"}}`
	if mustDigest(secretA) != mustDigest(secretB) {
		t.Fatal("MCPServerWireDigest moved on oauth.clientSecret-only change")
	}
	if !mustRedacted(secretA) {
		t.Fatal("MCPServerDigestRedacted = false for non-empty oauth.clientSecret")
	}

	emptySecret := `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-1","clientSecret":""}}`
	absentSecret := `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-1"}}`
	if mustDigest(emptySecret) == mustDigest(absentSecret) || mustDigest(emptySecret) == mustDigest(secretA) {
		t.Fatal("MCPServerWireDigest collapsed empty oauth.clientSecret into absent or redacted")
	}
	if mustRedacted(emptySecret) {
		t.Fatal("MCPServerDigestRedacted = true for empty oauth.clientSecret")
	}
	clientIDB := `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-2","clientSecret":"secret-a"}}`
	if mustDigest(secretA) == mustDigest(clientIDB) {
		t.Fatal("MCPServerWireDigest collapsed non-secret oauth.clientId difference")
	}

	for _, tc := range []struct {
		name string
		a, b string
	}{
		{
			name: "clientMetadataUrl query",
			a:    `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientMetadataUrl":"https://client.example.test/client.json?token=token-a"}}`,
			b:    `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientMetadataUrl":"https://client.example.test/client.json?token=token-b"}}`,
		},
		{
			name: "clientMetadataUrl userinfo",
			a:    `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientMetadataUrl":"https://user:pass-a@client.example.test/client.json"}}`,
			b:    `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientMetadataUrl":"https://user:pass-b@client.example.test/client.json"}}`,
		},
		{
			name: "redirectUri query",
			a:    `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"redirectUri":"https://client.example.test/callback?code=code-a"}}`,
			b:    `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"redirectUri":"https://client.example.test/callback?code=code-b"}}`,
		},
		{
			name: "redirectUri userinfo",
			a:    `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"redirectUri":"https://user:pass-a@client.example.test/callback"}}`,
			b:    `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"redirectUri":"https://user:pass-b@client.example.test/callback"}}`,
		},
		{
			name: "mixed-case OAuth ClientSecret",
			a:    `{"type":"http","url":"https://mcp.example.test/mcp","OAuth":{"ClientID":"client-1","ClientSecret":"secret-a"}}`,
			b:    `{"type":"http","url":"https://mcp.example.test/mcp","OAuth":{"ClientID":"client-1","ClientSecret":"secret-b"}}`,
		},
		{
			name: "mixed-case OAuth ClientMetadataURL query",
			a:    `{"type":"http","url":"https://mcp.example.test/mcp","OAUTH":{"ClientMetadataURL":"https://client.example.test/client.json?token=token-a"}}`,
			b:    `{"type":"http","url":"https://mcp.example.test/mcp","OAUTH":{"ClientMetadataURL":"https://client.example.test/client.json?token=token-b"}}`,
		},
		{
			name: "mixed-case OAuth RedirectURI query",
			a:    `{"type":"http","url":"https://mcp.example.test/mcp","OAuth":{"RedirectURI":"https://client.example.test/callback?code=code-a"}}`,
			b:    `{"type":"http","url":"https://mcp.example.test/mcp","OAuth":{"RedirectURI":"https://client.example.test/callback?code=code-b"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if mustDigest(tc.a) != mustDigest(tc.b) {
				t.Fatalf("MCPServerWireDigest moved on %s secret-only change", tc.name)
			}
			if !mustRedacted(tc.a) {
				t.Fatalf("MCPServerDigestRedacted = false for %s secret URL part", tc.name)
			}
		})
	}

	plain := `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientMetadataUrl":"https://client.example.test/client.json","redirectUri":"https://client.example.test/callback"}}`
	if mustRedacted(plain) {
		t.Fatal("MCPServerDigestRedacted = true for oauth URLs without secret parts")
	}
	noOAuth := `{"type":"http","url":"https://mcp.example.test/mcp"}`
	wire, err := MCPServerWireDigest(json.RawMessage(noOAuth))
	if err != nil {
		t.Fatal(err)
	}
	full, err := CanonicalJSONDigest(json.RawMessage(noOAuth))
	if err != nil {
		t.Fatal(err)
	}
	if wire != full {
		t.Fatal("oauth scrubbing changed the wire digest of an entry without oauth")
	}
}

func TestPortableLayerSubset_FiltersHostPathsAndCredentialEnv(t *testing.T) {
	layer := launchconfig.Layer{
		Model: "model", FastCheapModel: "cheap", Agent: "agent", ReasoningEffort: "high",
		ContextStrategy: "strategy", CompactAtPercent: new(50), OpenAIResponsesContinuation: "auto",
		ProviderIdleTimeout: "5m", Sandbox: "workspace", CommitProvenance: "always",
		SandboxNet: new(true), MaxRounds: new(3), MaxSubagentDepth: new(2),
		MaxConcurrentDelegateTurns: new(4), MaxRetainedTerminal: new(10), NonInteractive: new(true),
		MemoryEnabled: new(false), AppReplaySize: new(20), ModelFallbacks: new([]string{"one", "two"}),
		Verbose: new(true), APILog: new(true), ExportATIFProviderHandles: "handles",
		SystemPromptMode: "file", SystemPromptFile: "/local/system.md", SystemPromptText: "inline text",
		SystemPromptAppendMode: "file", SystemPromptAppendFile: "/local/append.md", SystemPromptAppendText: "append text",
		SystemPromptAppend: []string{"/local/fragment.md"},
		MCPs:               []launchconfig.MCPServerSpec{{Name: "srv", Command: "cmd", Args: []string{"--token=inline-mcp-arg-secret"}}},
		Env: map[string]string{
			"SAFE_VALUE": "1", "ANTHROPIC_API_KEY": "sk-secret", "XDG_CONFIG_HOME": "/host/xdg-config",
			"HOME": "/host/home", "XDG_STATE_HOME": "/host/xdg-state", "TMPDIR": "/host/tmp",
			"EVENER_PROVIDERS_CONFIG": "/host/providers.toml", "EDITOR": "vim", "LOG_LEVEL": "debug",
			"NO_COLOR": "1", "HTTPS_PROXY": "http://proxyuser:proxy-secret-pass@proxy.corp:8080",
			"HTTP_PROXY": "http://proxy.corp:8080", "NO_PROXY": "localhost,127.0.0.1",
			"CUSTOM_ENDPOINT": "https://u:inline-url-secret@db.internal/app", "CUSTOM_HEADER": "Bearer inline-bearer-secret",
		},
		SkillsDirs: []string{"/local/skills"}, PluginDirs: []string{"/local/plugins"},
		MCPConfigs: []string{"/local/mcp.json"}, TraceFile: "/local/trace.json",
		CPUProfile: "/local/cpu.prof", ExportATIFPath: "/local/atif.json",
	}

	portable := PortableLayerSubset(layer)
	if portable.Model != "model" || portable.Agent != "agent" || portable.Sandbox != "workspace" ||
		portable.CompactAtPercent == nil || *portable.CompactAtPercent != 50 ||
		portable.ModelFallbacks == nil || len(*portable.ModelFallbacks) != 2 || len(portable.MCPs) != 0 {
		t.Fatalf("unexpected portable scalar/list copy: %+v", portable)
	}
	for k, want := range map[string]string{"SAFE_VALUE": "1", "EDITOR": "vim", "LOG_LEVEL": "debug", "NO_COLOR": "1"} {
		if portable.Env[k] != want {
			t.Fatalf("portable.Env[%q] = %q, want %q", k, portable.Env[k], want)
		}
	}
	for _, blocked := range []string{
		"ANTHROPIC_API_KEY", "XDG_CONFIG_HOME", "HOME", "XDG_STATE_HOME", "TMPDIR",
		"EVENER_PROVIDERS_CONFIG", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "CUSTOM_ENDPOINT", "CUSTOM_HEADER",
	} {
		if _, ok := portable.Env[blocked]; ok {
			t.Fatalf("blocked env key %q leaked into portable layer", blocked)
		}
	}
	if portable.SkillsDirs != nil || portable.PluginDirs != nil || portable.MCPConfigs != nil ||
		portable.SystemPromptFile != "" || portable.SystemPromptAppendFile != "" ||
		portable.TraceFile != "" || portable.CPUProfile != "" || portable.ExportATIFPath != "" ||
		portable.SystemPromptMode != "file" || portable.SystemPromptAppendMode != "file" ||
		portable.SystemPromptText != "" || portable.SystemPromptAppendText != "" {
		t.Fatalf("host-local fields leaked or prompt modes broken: %+v", portable)
	}

	inline := PortableLayerSubset(launchconfig.Layer{
		SystemPromptMode: "inline", SystemPromptText: "hello",
		SystemPromptAppendMode: "inline", SystemPromptAppendText: "more",
	})
	if inline.SystemPromptMode != "inline" || inline.SystemPromptText != "hello" ||
		inline.SystemPromptAppendMode != "inline" || inline.SystemPromptAppendText != "more" {
		t.Fatalf("inline prompt fields dropped: %+v", inline)
	}

	legacy := PortableLayerSubset(launchconfig.Layer{SystemPromptAppend: []string{"/host/a.md"}})
	if legacy.SystemPromptAppendMode != "file" || legacy.SystemPromptAppend != nil {
		t.Fatalf("legacy append mode = %q paths = %v", legacy.SystemPromptAppendMode, legacy.SystemPromptAppend)
	}
}

func TestMergeGlobalMCPServers_Mode0600SymlinkAndNullDocs(t *testing.T) {
	root := t.TempDir()
	dotfiles := filepath.Join(root, "dotfiles")
	_ = os.MkdirAll(dotfiles, 0o700)
	target := filepath.Join(dotfiles, "mcp.json")
	if err := os.WriteFile(target, []byte(`{"mcpServers":{"remote":{"command":"remote-cmd"}},"customTop":{"keep":true}}`), 0o640); err != nil {
		t.Fatal(err)
	}
	// os.WriteFile applies the process umask; force the mode the test expects
	// the merge to preserve.
	if err := os.Chmod(target, 0o640); err != nil {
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
		t.Fatal(err)
	}
	byName := outcomesByName(t, outcomes)
	if byName["remote"].Action != "skipped" || byName["fresh"].Action != "added" {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	if info, err := os.Lstat(filepath.Join(root, "mcp.json")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("mcp.json symlink severed: %v", err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("target mode = %v err=%v, want 0640", info, err)
	}

	readServers := func(p string) (map[string]struct{ Command string }, map[string]bool) {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		srvs := map[string]struct{ Command string }{}
		_ = json.Unmarshal(doc["mcpServers"], &srvs)
		top := map[string]bool{}
		_ = json.Unmarshal(doc["customTop"], &top)
		return srvs, top
	}
	srvs, top := readServers(target)
	if srvs["remote"].Command != "remote-cmd" || srvs["fresh"].Command != "fresh-cmd" || !top["keep"] {
		t.Fatalf("merged doc = srvs:%+v top:%+v", srvs, top)
	}

	if _, err := MergeGlobalMCPServers(root, []MCPServerUpdate{
		{Name: "remote", RawJSON: json.RawMessage(`{"command":"changed"}`), Overwrite: true},
	}); err != nil {
		t.Fatal(err)
	}
	if srvs, _ = readServers(target); srvs["remote"].Command != "changed" {
		t.Fatalf("overwrite failed: %+v", srvs)
	}

	freshRoot := t.TempDir()
	if _, err := MergeGlobalMCPServers(freshRoot, []MCPServerUpdate{{Name: "only", RawJSON: json.RawMessage(`{"command":"only-cmd"}`)}}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(freshRoot, "mcp.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("new mcp.json mode = %v err=%v, want 0600", info, err)
	}

	for name, seed := range map[string]string{"null document": "null", "null mcpServers": `{"mcpServers":null}`} {
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "mcp.json"), []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			if raw, err := ReadGlobalMCPServers(d); err != nil || raw == nil || len(raw) != 0 {
				t.Fatalf("ReadGlobalMCPServers(%s) = %+v err=%v", seed, raw, err)
			}
			out, err := MergeGlobalMCPServers(d, []MCPServerUpdate{{Name: "entry", RawJSON: json.RawMessage(`{"command":"cmd"}`)}})
			if err != nil || outcomesByName(t, out)["entry"].Action != "added" {
				t.Fatalf("merge over %s = (%+v, %v)", seed, out, err)
			}
			if raw, err := ReadGlobalMCPServers(d); err != nil || len(raw) != 1 {
				t.Fatalf("read after merge = (%+v, %v)", raw, err)
			}
		})
	}
}

func TestMergeGlobalMCPServers_RejectsMalformedServerShapeKeepingExisting(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "mcp.json"), []byte(`{"mcpServers":{"existing":{"command":"ok","args":["--v"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	outcomes, err := MergeGlobalMCPServers(root, []MCPServerUpdate{
		{Name: "existing", RawJSON: json.RawMessage(`{"command":"ok","args":"not-an-array"}`), Overwrite: true},
		{Name: "bad-new", RawJSON: json.RawMessage(`null`)},
		{Name: "valid-env", RawJSON: json.RawMessage(`{"type":"http","url":"https://api.example/mcp","headers":{"Authorization":"Bearer ${UNSET_HOST_TOKEN}"}}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	byName := outcomesByName(t, outcomes)
	if byName["existing"].Action != "failed" || byName["bad-new"].Action != "failed" || byName["valid-env"].Action != "added" {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	servers, err := ReadGlobalMCPServers(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := servers["bad-new"]; ok {
		t.Fatal("bad-new was written")
	}
	var existing struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if err := json.Unmarshal(servers["existing"], &existing); err != nil || existing.Command != "ok" || len(existing.Args) != 1 || existing.Args[0] != "--v" {
		t.Fatalf("existing server corrupted: %+v", existing)
	}
	var linked struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(servers["valid-env"], &linked); err != nil || linked.Headers["Authorization"] != "Bearer ${UNSET_HOST_TOKEN}" {
		t.Fatalf("valid-env = %+v err=%v", linked, err)
	}
}

func TestGlobalMCPServers_CaseVariantKeyDetectedAndCanonicalized(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "mcp.json")
	seed := `{"MCPServers":{"existing":{"command":"old"},"untouched":{"command":"keep"}},"otherKey":true}`
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	servers, err := ReadGlobalMCPServers(root)
	if err != nil || len(servers) != 2 {
		t.Fatalf("ReadGlobalMCPServers = (%+v, %v)", servers, err)
	}
	outcomes, err := MergeGlobalMCPServers(root, []MCPServerUpdate{{Name: "existing", RawJSON: json.RawMessage(`{"command":"different"}`)}})
	if err != nil || outcomesByName(t, outcomes)["existing"].Action != "skipped" {
		t.Fatalf("skip merge = (%+v, %v)", outcomes, err)
	}
	if got, _ := os.ReadFile(path); string(got) != seed {
		t.Fatalf("skipped merge rewrote mcp.json")
	}
	outcomes, err = MergeGlobalMCPServers(root, []MCPServerUpdate{{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)}})
	if err != nil || outcomesByName(t, outcomes)["added"].Action != "added" {
		t.Fatalf("add merge = (%+v, %v)", outcomes, err)
	}
	data, _ := os.ReadFile(path)
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	mcpKeys := 0
	for k := range doc {
		if strings.EqualFold(k, "mcpServers") {
			mcpKeys++
		}
	}
	if mcpKeys != 1 || doc["mcpServers"] == nil {
		t.Fatalf("merged mcp.json keys wrong: %s", data)
	}
	merged := map[string]struct{ Command string }{}
	_ = json.Unmarshal(doc["mcpServers"], &merged)
	if merged["existing"].Command != "old" || merged["untouched"].Command != "keep" || merged["added"].Command != "added-cmd" {
		t.Fatalf("merged servers = %+v", merged)
	}
	var other bool
	if err := json.Unmarshal(doc["otherKey"], &other); err != nil || !other {
		t.Fatal("otherKey dropped")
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
	if err != nil || len(warnings) != 0 || len(skills) != 2 {
		t.Fatalf("ReadUserSkills = (%+v, warnings=%v, err=%v)", skills, warnings, err)
	}
	digests := map[string]string{}
	for _, s := range skills {
		digests[s.Name] = s.SHA256
	}
	realRoot := t.TempDir()
	writeSkill(t, filepath.Join(realRoot, "skills"), "beta", map[string]string{"SKILL.md": "# beta", "data.txt": "beta"})
	if realSkills, _, err := ReadUserSkills(realRoot); err != nil || len(realSkills) != 1 || realSkills[0].SHA256 != digests["beta"] {
		t.Fatalf("symlinked skill digest mismatch: %+v vs %q", realSkills, digests["beta"])
	}

	// Each broken skill emits a warning without hiding its healthy sibling.
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, skillsDir string)
	}{
		{"internal symlink", func(t *testing.T, d string) {
			writeSkill(t, d, "bad", map[string]string{"SKILL.md": "# bad"})
			if err := os.Symlink(filepath.Join(external, "beta", "data.txt"), filepath.Join(d, "bad", "link")); err != nil {
				t.Fatal(err)
			}
		}},
		{"too deep", func(t *testing.T, d string) {
			writeSkill(t, d, "deep", map[string]string{"SKILL.md": "# deep", "a/b/c/d/e/f/g/h/file.txt": "too deep"})
		}},
		{"oversized file", func(t *testing.T, d string) {
			writeSkill(t, d, "big", map[string]string{"SKILL.md": "# big"})
			if err := os.WriteFile(filepath.Join(d, "big", "big.bin"), make([]byte, MaxSkillFileBytes+1), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"invalid name", func(t *testing.T, d string) {
			writeSkill(t, d, "bad name", map[string]string{"SKILL.md": "# bad name"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := t.TempDir()
			writeSkill(t, filepath.Join(r, "skills"), "healthy", map[string]string{"SKILL.md": "# healthy"})
			tc.seed(t, filepath.Join(r, "skills"))
			loaded, warns, err := ReadUserSkills(r)
			if err != nil || len(loaded) != 1 || loaded[0].Name != "healthy" || len(warns) == 0 {
				t.Fatalf("ReadUserSkills(%s) = (%+v, warns=%v, err=%v)", tc.name, loaded, warns, err)
			}
		})
	}

	applyRoot := t.TempDir()
	outcomes, err := ApplyUserSkills(applyRoot, []SkillWrite{
		{Name: "escape", Files: []SkillFile{{RelPath: "../escape", Content: []byte("x")}}},
		{Name: "absolute", Files: []SkillFile{{RelPath: "/tmp/escape", Content: []byte("x")}}},
		{Name: "deep", Files: []SkillFile{{RelPath: "a/b/c/d/e/f/g/h/i", Content: []byte("x")}}},
		{Name: "oversize", Files: []SkillFile{{RelPath: "SKILL.md", Content: make([]byte, MaxSkillFileBytes+1)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range outcomes {
		if o.Action != "failed" {
			t.Fatalf("hostile skill %q action = %q, want failed", o.Name, o.Action)
		}
	}
	if _, err := os.Stat(filepath.Join(applyRoot, "escape")); !os.IsNotExist(err) {
		t.Fatal("hostile payload wrote outside skills root")
	}

	outcomes, err = ApplyUserSkills(applyRoot, []SkillWrite{{
		Name: "good",
		Files: []SkillFile{
			{RelPath: "SKILL.md", Content: []byte("# good")},
			{RelPath: "bin/run.sh", Content: []byte("#!/bin/sh\n"), Executable: true},
			{RelPath: "data/plain.txt", Content: []byte("plain")},
		},
	}})
	if err != nil || outcomes[0].Action != "added" {
		t.Fatalf("ApplyUserSkills good = (%+v, %v)", outcomes, err)
	}
	if info, err := os.Stat(filepath.Join(applyRoot, "skills", "good", "bin", "run.sh")); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("executable bit lost: %v", err)
	}
	if info, err := os.Stat(filepath.Join(applyRoot, "skills", "good", "data", "plain.txt")); err != nil || info.Mode().Perm()&0o111 != 0 {
		t.Fatalf("non-executable became executable: %v", err)
	}
	if read, _, err := ReadUserSkills(applyRoot); err != nil || len(read) != 1 || read[0].Name != "good" {
		t.Fatalf("applied skill not discoverable: %+v err=%v", read, err)
	}

	outcomes, err = ApplyUserSkills(applyRoot, []SkillWrite{{
		Name: "good", Files: []SkillFile{{RelPath: "SKILL.md", Content: []byte("# replaced")}}, Overwrite: true,
	}})
	if err != nil || outcomes[0].Action != "updated" {
		t.Fatalf("overwrite = (%+v, %v)", outcomes, err)
	}
	entries, err := os.ReadDir(filepath.Join(applyRoot, "skills"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "good" {
		t.Fatalf("skills dir after overwrite = %v err=%v, want only good", entries, err)
	}
}

// TestUserSkills_ExcludesGitMetadataAndAllowsReprovisioning pins that local
// git-backed skills (with a .git directory, a .git worktree/submodule file, or
// nested .git metadata) omit .git during discovery and transfer while keeping
// sibling dotfiles like .gitignore, so the remote copy matches digests and can
// be re-provisioned with overwrite without tripping containsGitMetadata.
func TestUserSkills_ExcludesGitMetadataAndAllowsReprovisioning(t *testing.T) {
	for _, tc := range []struct {
		name  string
		seed  func(t *testing.T, skillDir string)
		extra map[string]string
	}{
		{
			name: "git-dir",
			seed: func(t *testing.T, skillDir string) {
				writeSkill(t, skillDir, ".git", map[string]string{
					"HEAD":                  "ref: refs/heads/main\n",
					"objects/a/b/c/d/e/f/g": "deep git object",
				})
			},
			extra: map[string]string{".gitignore": "*.tmp\n"},
		},
		{
			name: "git-file",
			seed: func(t *testing.T, skillDir string) {
				if err := os.WriteFile(filepath.Join(skillDir, ".git"), []byte("gitdir: /elsewhere/.git/worktrees/s\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "nested-git",
			seed: func(t *testing.T, skillDir string) {
				writeSkill(t, filepath.Join(skillDir, "sub"), ".git", map[string]string{"HEAD": "ref: refs/heads/main\n"})
			},
			extra: map[string]string{"sub/helper.txt": "keep"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srcRoot, cleanRoot := t.TempDir(), t.TempDir()
			baseFiles := map[string]string{"SKILL.md": "# v1\n"}
			maps.Copy(baseFiles, tc.extra)
			writeSkill(t, filepath.Join(srcRoot, "skills"), tc.name, baseFiles)
			writeSkill(t, filepath.Join(cleanRoot, "skills"), tc.name, baseFiles)
			tc.seed(t, filepath.Join(srcRoot, "skills", tc.name))

			srcSkills, warnings, err := ReadUserSkills(srcRoot)
			if err != nil || len(warnings) != 0 || len(srcSkills) != 1 {
				t.Fatalf("ReadUserSkills(src) = (%+v, warnings=%v, err=%v)", srcSkills, warnings, err)
			}
			cleanSkills, _, err := ReadUserSkills(cleanRoot)
			if err != nil || len(cleanSkills) != 1 || srcSkills[0].SHA256 != cleanSkills[0].SHA256 {
				t.Fatalf("digest mismatch: src=%+v clean=%+v err=%v", srcSkills, cleanSkills, err)
			}

			files, err := ReadUserSkillFiles(srcRoot, tc.name)
			if err != nil {
				t.Fatalf("ReadUserSkillFiles: %v", err)
			}
			for _, f := range files {
				if f.RelPath == ".git" || strings.HasPrefix(f.RelPath, ".git/") || strings.Contains(f.RelPath, "/.git/") || strings.HasSuffix(f.RelPath, "/.git") {
					t.Fatalf("transferred skill includes git metadata %q", f.RelPath)
				}
			}
			if len(files) != len(baseFiles) {
				t.Fatalf("transferred file count = %d, want %d (%+v)", len(files), len(baseFiles), files)
			}

			dstRoot := t.TempDir()
			outcomes, err := ApplyUserSkills(dstRoot, []SkillWrite{{Name: tc.name, Files: files}})
			if err != nil || len(outcomes) != 1 || outcomes[0].Action != ActionAdded {
				t.Fatalf("initial ApplyUserSkills = (%+v, %v), want added", outcomes, err)
			}
			if hasGit, err := containsGitMetadata(filepath.Join(dstRoot, "skills", tc.name)); err != nil || hasGit {
				t.Fatalf("remote skill contains git metadata: hasGit=%v err=%v", hasGit, err)
			}

			if err := os.WriteFile(filepath.Join(srcRoot, "skills", tc.name, "SKILL.md"), []byte("# v2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			v2Files, err := ReadUserSkillFiles(srcRoot, tc.name)
			if err != nil {
				t.Fatal(err)
			}
			outcomes, err = ApplyUserSkills(dstRoot, []SkillWrite{{Name: tc.name, Files: v2Files, Overwrite: true}})
			if err != nil || len(outcomes) != 1 || outcomes[0].Action != ActionUpdated {
				t.Fatalf("re-provision ApplyUserSkills = (%+v, %v), want updated", outcomes, err)
			}
		})
	}
}

func TestStageSkillFiles_RefusesExistingDestinationCollision(t *testing.T) {
	stage := t.TempDir()
	const existing = "already staged"
	if err := os.WriteFile(filepath.Join(stage, "SKILL.md"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := stageSkillFiles(stage, []SkillFile{{RelPath: "SKILL.md", Content: []byte("replacement")}}, ""); err == nil {
		t.Fatal("stageSkillFiles accepted colliding path")
	}
	if data, err := os.ReadFile(filepath.Join(stage, "SKILL.md")); err != nil || string(data) != existing {
		t.Fatalf("existing staged file = %q err=%v", data, err)
	}
}

func TestApplyUserSkills_DistinctCaseFilesMatchFilesystemCaseSensitivity(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	_ = os.MkdirAll(skillsRoot, 0o700)
	probe := filepath.Join(skillsRoot, "case-probe.txt")
	if err := os.WriteFile(probe, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, lerr := os.Lstat(filepath.Join(skillsRoot, "CASE-PROBE.TXT"))
	_ = os.Remove(probe)
	caseInsensitive := lerr == nil
	if caseInsensitive {
		writeSkill(t, skillsRoot, "case", map[string]string{"SKILL.md": "installed"})
	}

	outcomes, err := ApplyUserSkills(root, []SkillWrite{{
		Name: "case", Overwrite: caseInsensitive,
		Files: []SkillFile{
			{RelPath: "SKILL.md", Content: []byte("# case")},
			{RelPath: "README.md", Content: []byte("upper")},
			{RelPath: "readme.md", Content: []byte("lower")},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := outcomesByName(t, outcomes)["case"].Action
	if caseInsensitive {
		if got != "failed" {
			t.Fatalf("action = %q, want failed on case-insensitive volume", got)
		}
		if data, err := os.ReadFile(filepath.Join(skillsRoot, "case", "SKILL.md")); err != nil || string(data) != "installed" {
			t.Fatalf("installed skill not preserved: %q err=%v", data, err)
		}
		return
	}
	if got != "added" {
		t.Fatalf("action = %q, want added on case-sensitive volume", got)
	}
	for rel, want := range map[string]string{"README.md": "upper", "readme.md": "lower"} {
		if data, err := os.ReadFile(filepath.Join(skillsRoot, "case", rel)); err != nil || string(data) != want {
			t.Fatalf("%s = %q err=%v, want %q", rel, data, err, want)
		}
	}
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
		t.Fatal(err)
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
	if entries, err := os.ReadDir(filepath.Join(root, "commands")); err != nil || len(entries) != 1 || entries[0].Name() != "hello.md" {
		t.Fatalf("commands dir = %v err=%v", entries, err)
	}
	if info, err := os.Stat(filepath.Join(root, "commands", "hello.md")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("command mode = %v err=%v, want 0644", info, err)
	}

	_ = os.WriteFile(filepath.Join(root, "commands", "bad:name.md"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "commands", "big.md"), make([]byte, MaxCommandFileBytes+1), 0o644)
	read, warnings, err := ReadUserCommands(root)
	if err != nil || len(read) != 1 || read[0].Name != "hello" || read[0].SHA256 == "" || len(warnings) < 2 {
		t.Fatalf("ReadUserCommands = (%+v, warnings=%v, err=%v)", read, warnings, err)
	}
	if outcomes, err := ApplyUserCommands(root, []CommandWrite{{Name: "hello", Content: "hello body"}}); err != nil || outcomes[0].Action != "unchanged" {
		t.Fatalf("same content = (%+v, %v)", outcomes, err)
	}

	dotfiles := filepath.Join(root, "dotfiles")
	_ = os.MkdirAll(dotfiles, 0o700)
	linkTarget := filepath.Join(dotfiles, "linked.md")
	_ = os.WriteFile(linkTarget, []byte("old"), 0o644)
	_ = os.Symlink(linkTarget, filepath.Join(root, "commands", "linked.md"))
	if outcomes, err := ApplyUserCommands(root, []CommandWrite{{Name: "linked", Content: "new"}}); err != nil || outcomes[0].Action != "skipped" {
		t.Fatalf("no-overwrite symlink = (%+v, %v)", outcomes, err)
	}
	if outcomes, err := ApplyUserCommands(root, []CommandWrite{{Name: "linked", Content: "new", Overwrite: true}}); err != nil || outcomes[0].Action != "updated" {
		t.Fatalf("overwrite symlink = (%+v, %v)", outcomes, err)
	}
	if info, err := os.Lstat(filepath.Join(root, "commands", "linked.md")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("command symlink severed: %v", err)
	}
	if data, err := os.ReadFile(linkTarget); err != nil || string(data) != "new" {
		t.Fatalf("symlink target = %q err=%v", data, err)
	}
}
