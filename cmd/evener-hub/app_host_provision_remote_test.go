package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/plugins"
)

func dialProvisionBridge(t *testing.T, hub *httptest.Server) *appwire.Client {
	t.Helper()
	header := http.Header{}
	header.Set(bridgeOriginHeader, "1")
	transport, err := appwire.DialWebSocketWithHeaders(context.Background(),
		"ws"+strings.TrimPrefix(hub.URL, "http")+"/rpc", nil, header)
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	client := appwire.NewClient(transport)
	t.Cleanup(func() { _ = client.Close() })
	client.Start(context.Background())
	mustInitializeHubClient(t, client)
	return client
}

func startProvisionBridge(t *testing.T, cfg hubcore.WebConfig) *appwire.Client {
	t.Helper()
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(hub.Close)
	return dialProvisionBridge(t, hub)
}

func mustBridgeInspect(t *testing.T, bridge *appwire.Client) appwire.HostProvisionInspectResponse {
	t.Helper()
	var inspect appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspect); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	return inspect
}

func mustBridgeApplyConfig(t *testing.T, bridge *appwire.Client, params appwire.HostProvisionApplyConfigParams) appwire.HostProvisionApplyConfigResponse {
	t.Helper()
	var resp appwire.HostProvisionApplyConfigResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, params, &resp); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	return resp
}

func provisionActionFor(results []appwire.ProvisionItemResult, id string) appwire.ProvisionResultAction {
	for _, result := range results {
		if result.ID == id {
			return result.Action
		}
	}
	return ""
}

func assertApplyActions(t *testing.T, results []appwire.ProvisionItemResult, want map[string]appwire.ProvisionResultAction) {
	t.Helper()
	for id, action := range want {
		if got := provisionActionFor(results, id); got != action {
			t.Errorf("%s action = %q, want %q; results = %+v", id, got, action, results)
		}
	}
}

func writeRelFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func writeProvisionUserFiles(t *testing.T, configRoot string) {
	t.Helper()
	writeRelFile(t, configRoot, "mcp.json", `{"mcpServers":{"local":{"command":"run","env":{"TOKEN":"mcp-env-secret"}}},"otherKey":true}`)
	writeRelFile(t, configRoot, filepath.Join("skills", "review", "SKILL.md"), "skill-body-secret\n")
	writeRelFile(t, configRoot, filepath.Join("commands", "hello.md"), "command-body-secret\n")
	writeRelFile(t, configRoot, agent.UserDocFile, "agents-doc-secret\n")
	writeRelFile(t, configRoot, "launch.toml", `model = "gpt-x"
mcp_configs = ["/host/local/path"]
env = { MY_TOKEN = "launch-secret", EDITOR = "vim", HTTPS_PROXY = "http://proxyuser:proxy-secret-pass@proxy.corp:8080" }

[[mcps]]
name = "inline"
command = "inline-cmd"
args = ["--token=inline-mcp-arg-secret"]
`)
}

func writeAuthoredProvidersToml(t *testing.T, path string) {
	t.Helper()
	body := "schema = 2\ndefault = \"personal\"\n\n[providers.personal]\nbase = \"openai\"\napi_key = \"sk-authored-secret\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
}

func writeAuthoredProvidersTomlWithGlobs(t *testing.T, path, globAuth, apiKey string) {
	t.Helper()
	body := "schema = 2\ndefault = \"personal\"\n\n[models.\"*\"]\nheaders = { Authorization = \"" + globAuth + "\" }\n\n[providers.personal]\nbase = \"openai\"\napi_key = \"" + apiKey + "\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
}

func seedGitURLMarketplace(t *testing.T, pluginRoot, name, cloneURL string) {
	t.Helper()
	if err := os.MkdirAll(pluginRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	store := map[string]any{
		name: map[string]any{
			"source":          map[string]any{"source": "url", "url": cloneURL},
			"installLocation": filepath.Join(pluginRoot, "marketplaces", name),
			"lastUpdated":     "2026-01-01T00:00:00Z",
		},
	}
	body, err := json.Marshal(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "known_marketplaces.json"), append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func provisionTestConfig(t *testing.T, env map[string]string) (hubcore.WebConfig, *credentials.Store) {
	t.Helper()
	dir := t.TempDir()
	configRoot := filepath.Join(dir, "config")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatalf("mkdir config root: %v", err)
	}
	tomlPath := filepath.Join(dir, "providers.toml")
	writeAuthoredProvidersToml(t, tomlPath)
	writeProvisionUserFiles(t, configRoot)
	credsStore := newTestCredentialsStore(t)
	if err := credsStore.Set("personal", "sk-stored-secret"); err != nil {
		t.Fatalf("seed stored credential: %v", err)
	}
	record := authopenai.AuthRecord{
		Version: 1, Provider: "openai", Source: "oauth",
		ObtainedAt: time.Now().Add(-time.Hour), TokenType: "Bearer",
		AccessToken: "oauth-access-secret", RefreshToken: "PRIVATE_KEY_SENTINEL",
		Expiry: time.Now().Add(time.Hour),
	}
	if err := authopenai.SaveAuth(dir, "personal", record); err != nil {
		t.Fatalf("seed OAuth record: %v", err)
	}
	return hubcore.WebConfig{
		Past:                hubcore.NewPastIndex(""),
		Registry:            newTestRegistry(t, dir, tomlPath, credsStore, env),
		ProvidersConfigPath: tomlPath,
		HubStateRoot:        dir,
		LaunchConfigRoot:    configRoot,
		CredsStore:          credsStore,
	}, credsStore
}

func TestProvisionRemote_RefusesBrowserAndAllowsBridge(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	browser := dialHubRPCInitialized(t, hub)
	for _, method := range []string{appwire.MethodEvenerHostProvisionInspect, appwire.MethodEvenerHostProvisionApplyConfig} {
		var response json.RawMessage
		assertWireCode(t, browser.Request(context.Background(), method, map[string]any{}, &response), appwire.CodeInvalidParams)
	}

	inspect := mustBridgeInspect(t, dialProvisionBridge(t, hub))
	if len(inspect.Providers) != 1 || inspect.Providers[0].Name != "personal" {
		t.Fatalf("inspect providers = %+v, want personal", inspect.Providers)
	}
}

func TestProvisionRemote_InspectExcludesAllSecrets(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	marketplaceURL := "https://gituser:mkt-secret-token@github.com/org/private-plugins.git"
	pluginRoot := filepath.Join(cfg.HubStateRoot, "plugins")
	seedGitURLMarketplace(t, pluginRoot, "private-plugins", marketplaceURL)
	cfg.PluginRoot = pluginRoot
	writeAuthoredProvidersTomlWithGlobs(t, cfg.ProvidersConfigPath, "Bearer glob-secret", "sk-authored-secret")
	mcpPath := filepath.Join(cfg.LaunchConfigRoot, "mcp.json")
	writeMCP := func(authHeader string) {
		body := `{"mcpServers":{"local":{"url":"https://mcpuser:mcp-url-secret@gw.example/mcp?signature=mcp-query-secret","headers":{"Authorization":"` + authHeader + `"},"env":{"TOKEN":"mcp-env-secret"}}},"otherKey":true}`
		if err := os.WriteFile(mcpPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMCP("Bearer mcp-header-secret")

	bridge := startProvisionBridge(t, cfg)
	inspect := mustBridgeInspect(t, bridge)
	if len(inspect.Warnings) != 0 || !inspect.ConfigRootAvailable || inspect.ProvidersDefault != "personal" {
		t.Fatalf("inspect meta = warnings:%v configRoot:%v default:%q", inspect.Warnings, inspect.ConfigRootAvailable, inspect.ProvidersDefault)
	}
	if len(inspect.Providers) != 1 || inspect.Providers[0].Name != "personal" || len(inspect.Providers[0].SHA256) != 64 || !inspect.Providers[0].HasAuthoredCredential {
		t.Fatalf("provider digests = %+v", inspect.Providers)
	}
	if len(inspect.ProviderGlobsSHA256) != 64 || !inspect.AgentsDocExists {
		t.Fatalf("globs=%q agentsDocExists=%v", inspect.ProviderGlobsSHA256, inspect.AgentsDocExists)
	}
	wantDoc := sha256.Sum256([]byte("agents-doc-secret\n"))
	if inspect.AgentsDocSHA256 != hex.EncodeToString(wantDoc[:]) {
		t.Errorf("AGENTS.md digest = %q, want %x", inspect.AgentsDocSHA256, wantDoc)
	}
	if inspect.LaunchGlobal == nil || inspect.LaunchGlobal.Model != "gpt-x" || inspect.LaunchGlobal.Env["EDITOR"] != "vim" {
		t.Errorf("launch global = %+v", inspect.LaunchGlobal)
	}
	if _, ok := inspect.LaunchGlobal.Env["HTTPS_PROXY"]; ok {
		t.Errorf("launch global env carries HTTPS_PROXY")
	}
	for name, rows := range map[string][]appwire.ProvisionDigestEntry{
		"mcp": inspect.MCPServers, "skills": inspect.Skills, "commands": inspect.Commands,
	} {
		if len(rows) != 1 || len(rows[0].SHA256) != 64 {
			t.Errorf("%s rows = %+v, want one digest", name, rows)
		}
	}

	var list appwire.InstanceListResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &list); err != nil {
		t.Fatalf("instance/list: %v", err)
	}
	listed := make(map[string]appwire.InstanceEntry, len(list.Instances))
	for _, entry := range list.Instances {
		listed[entry.Name] = entry
	}
	byInstance := make(map[string]appwire.ProvisionAuthSummary, len(inspect.Auth))
	for _, auth := range inspect.Auth {
		byInstance[auth.Instance] = auth
	}
	for name, entry := range listed {
		want := appwire.ProvisionAuthSummary{
			Instance: entry.Name, Implicit: entry.Implicit, AuthScheme: entry.Auth,
			ActiveSource: entry.ActiveSource, HasStoredFile: entry.HasStoredFile,
			HasStoredOAuth: entry.HasStoredOAuth, ConfigRevision: entry.ConfigRevision,
		}
		if got := byInstance[name]; got != want {
			t.Errorf("auth summary %q = %+v, want %+v", name, got, want)
		}
	}
	implicitProviders := 0
	for _, p := range list.AvailableProviders {
		if _, materialized := listed[p.ID]; p.Implicit && !materialized {
			implicitProviders++
			if _, ok := byInstance[p.ID]; !ok {
				t.Errorf("auth summaries omit implicit provider %q", p.ID)
			}
		}
	}
	if implicitProviders == 0 || len(inspect.Auth) != len(listed)+implicitProviders {
		t.Errorf("auth=%d listed=%d implicit=%d", len(inspect.Auth), len(listed), implicitProviders)
	}
	if personal := listed["personal"]; personal.ActiveSource != "api_key" || !personal.HasStoredFile || personal.ConfigRevision == "" {
		t.Errorf("live personal row = %+v", personal)
	}

	raw, err := json.Marshal(inspect)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{
		"sk-authored-secret", "sk-stored-secret", "oauth-access-secret", "PRIVATE_KEY_SENTINEL",
		"mcp-env-secret", "mcp-header-secret", "mcp-url-secret", "mcp-query-secret", "glob-secret",
		"mkt-secret-token", "launch-secret", "proxy-secret-pass", "inline-mcp-arg-secret",
		"/host/local/path", "skill-body-secret", "command-body-secret", "agents-doc-secret",
	} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("inspect response carries %q", secret)
		}
	}

	if len(inspect.Marketplaces) != 1 || inspect.Marketplaces[0].Source.URL != "https://github.com/org/private-plugins.git" {
		t.Fatalf("marketplaces = %+v", inspect.Marketplaces)
	}
	onHost, err := plugins.NewManager(pluginRoot).ListMarketplaces(context.Background())
	if err != nil || onHost["private-plugins"].Source.URL != marketplaceURL {
		t.Fatalf("host marketplace URL = %q err=%v, want %q", onHost["private-plugins"].Source.URL, err, marketplaceURL)
	}
	// Verify repo-field URL scrubbing too.
	scrubbed := scrubMarketplaceRows([]appwire.MarketplaceEntry{{
		Name: "r", Source: appwire.MarketplaceSourceInput{Kind: "url", Repo: "https://token:secret@github.com/o/r"},
	}})
	if strings.Contains(scrubbed[0].Source.Repo, "secret") {
		t.Fatalf("scrubMarketplaceRows kept Repo credential: %+v", scrubbed)
	}

	// Rotating every literal secret must not move any wire digest.
	writeAuthoredProvidersTomlWithGlobs(t, cfg.ProvidersConfigPath, "Bearer glob-rotated", "sk-different-secret")
	writeMCP("Bearer mcp-header-rotated")
	rekeyed := mustBridgeInspect(t, bridge)
	if rekeyed.Providers[0].SHA256 != inspect.Providers[0].SHA256 ||
		rekeyed.ProviderGlobsSHA256 != inspect.ProviderGlobsSHA256 ||
		rekeyed.MCPServers[0].SHA256 != inspect.MCPServers[0].SHA256 {
		t.Errorf("wire digest moved on secret-only rotation")
	}
}

func TestProvisionRemote_ApplyConfigProvidersLocksReloadsAndBroadcasts(t *testing.T) {
	dir := t.TempDir()
	dotfiles := filepath.Join(dir, "dotfiles")
	if err := os.MkdirAll(dotfiles, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dotfiles, "providers.toml")
	writeAuthoredProvidersToml(t, target)
	tomlPath := filepath.Join(dir, "providers.toml")
	if err := os.Symlink(target, tomlPath); err != nil {
		t.Fatal(err)
	}
	configRoot := filepath.Join(dir, "config")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	credsStore := newTestCredentialsStore(t)
	bridge := startProvisionBridge(t, hubcore.WebConfig{
		Past:                hubcore.NewPastIndex(""),
		Registry:            newTestRegistry(t, dir, tomlPath, credsStore, map[string]string{"ANTHROPIC_API_KEY": "sk-live-secret"}),
		ProvidersConfigPath: tomlPath, HubStateRoot: dir, LaunchConfigRoot: configRoot, CredsStore: credsStore,
	})
	incoming := "schema = 2\ndefault = \"custom\"\n\n[providers.custom]\nbase = \"openai\"\napi_key_env = [\"CUSTOM_KEY\"]\n\n[providers.anthropic]\nbase = \"anthropic\"\napi_key_env = [\"AUTHORED_KEY\"]\n"

	applied := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
		ProvidersTOML: incoming, OverwriteDefault: true,
	})
	assertApplyActions(t, applied.Results, map[string]appwire.ProvisionResultAction{
		"provider:custom":    appwire.ProvisionResultAdded,
		"provider:anthropic": appwire.ProvisionResultSkipped,
		"provider-default":   appwire.ProvisionResultUpdated,
	})

	select {
	case got := <-bridge.Notifications():
		if got.Method != appwire.NotifyEvenerAuthUpdated {
			t.Fatalf("broadcast = %q, want %q", got.Method, appwire.NotifyEvenerAuthUpdated)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no evener/auth/updated broadcast after providers.toml apply")
	}

	if info, err := os.Lstat(tomlPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("providers.toml symlink severed: %v", err)
	}
	if written, err := os.ReadFile(target); err != nil || !strings.Contains(string(written), "custom") {
		t.Fatalf("symlink target missing custom provider: %v", err)
	}
	var list appwire.InstanceListResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, inst := range list.Instances {
		found = found || inst.Name == "custom"
	}
	if !found {
		t.Fatalf("instance/list missing reloaded custom instance: %+v", list.Instances)
	}

	overwritten := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
		ProvidersTOML: incoming, ProvidersOverwrite: map[string]bool{"anthropic": true}, OverwriteDefault: true,
	})
	assertApplyActions(t, overwritten.Results, map[string]appwire.ProvisionResultAction{"provider:anthropic": appwire.ProvisionResultAdded})
}

func TestProvisionRemote_ApplyConfigFailureIsolation(t *testing.T) {
	userFilesParams := appwire.HostProvisionApplyConfigParams{
		MCPServers: []appwire.ProvisionMCPServerPayload{{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)}},
		Skills:     []appwire.ProvisionSkillPayload{{Name: "added-skill", Files: []appwire.ProvisionSkillFile{{RelPath: "SKILL.md", ContentBase64: "c2tpbGwgYm9keQo="}}}},
		Commands:   []appwire.ProvisionCommandPayload{{Name: "added-command", Content: "command body\n"}},
	}

	t.Run("unreadable providers.toml still applies user files", func(t *testing.T) {
		dir := t.TempDir()
		configRoot := filepath.Join(dir, "config")
		_ = os.MkdirAll(configRoot, 0o755)
		tomlPath := filepath.Join(dir, "providers.toml")
		writeAuthoredProvidersToml(t, tomlPath)
		credsStore := newTestCredentialsStore(t)
		broken := hubcore.NewProviderRegistry(testRegistryLoader(dir, tomlPath, credsStore, nil))
		if err := broken.Reload(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tomlPath, []byte("this is not toml [[[\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := broken.Reload(); err == nil {
			t.Fatal("expected malformed providers.toml reload error")
		}
		bridge := startProvisionBridge(t, hubcore.WebConfig{
			Past: hubcore.NewPastIndex(""), Registry: broken,
			ProvidersConfigPath: tomlPath, HubStateRoot: dir, LaunchConfigRoot: configRoot, CredsStore: credsStore,
		})
		params := userFilesParams
		params.ProvidersTOML = "[providers.custom]\nbase = \"openai\"\napi_key_env = [\"CUSTOM_KEY\"]\n"
		resp := mustBridgeApplyConfig(t, bridge, params)
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{
			"provider:custom":       appwire.ProvisionResultFailed,
			"mcp:added":             appwire.ProvisionResultAdded,
			"skill:added-skill":     appwire.ProvisionResultAdded,
			"command:added-command": appwire.ProvisionResultAdded,
		})
		for _, rel := range []string{"mcp.json", filepath.Join("skills", "added-skill", "SKILL.md"), filepath.Join("commands", "added-command.md")} {
			if _, err := os.Stat(filepath.Join(configRoot, rel)); err != nil {
				t.Errorf("%s not written: %v", rel, err)
			}
		}
	})

	t.Run("no user layer refuses providers but applies user files", func(t *testing.T) {
		dir := t.TempDir()
		configRoot := filepath.Join(dir, "config")
		_ = os.MkdirAll(configRoot, 0o755)
		credsStore := newTestCredentialsStore(t)
		bridge := startProvisionBridge(t, hubcore.WebConfig{
			Past: hubcore.NewPastIndex(""),
			Registry: newTestRegistry(t, dir, "", credsStore, map[string]string{
				"OPENAI_COMPATIBLE_BASE_URL": "https://local.example/v1",
			}),
			NoUserLayer: true, HubStateRoot: dir, LaunchConfigRoot: configRoot, CredsStore: credsStore,
		})
		inspect := mustBridgeInspect(t, bridge)
		if !inspect.ProvidersWritesRefused {
			t.Error("providers writes not refused with no user layer")
		}
		found := false
		for _, s := range inspect.Auth {
			found = found || s.Instance == "openai-compatible"
		}
		if !found {
			t.Errorf("inspect auth omitted live implicit openai-compatible: %+v", inspect.Auth)
		}
		resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
			ProvidersTOML: "[providers.custom]\nbase = \"openai\"\napi_key_env = [\"CUSTOM_KEY\"]\n",
			Commands:      []appwire.ProvisionCommandPayload{{Name: "no-layer", Content: "command body\n"}},
		})
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{
			"provider:custom":  appwire.ProvisionResultFailed,
			"command:no-layer": appwire.ProvisionResultAdded,
		})
	})

	t.Run("null mcp.json document merges and keeps other categories", func(t *testing.T) {
		cfg, _ := provisionTestConfig(t, nil)
		if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "mcp.json"), []byte("null"), 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := startProvisionBridge(t, cfg)
		resp := mustBridgeApplyConfig(t, bridge, userFilesParams)
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{
			"mcp:added": appwire.ProvisionResultAdded, "skill:added-skill": appwire.ProvisionResultAdded, "command:added-command": appwire.ProvisionResultAdded,
		})
		data, err := os.ReadFile(filepath.Join(cfg.LaunchConfigRoot, "mcp.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("merged mcp.json = %s err=%v", data, err)
		}
		var servers map[string]struct{ Command string }
		if err := json.Unmarshal(doc["mcpServers"], &servers); err != nil || servers["added"].Command != "added-cmd" {
			t.Fatalf("merged mcpServers = %+v err=%v", servers, err)
		}
	})

	t.Run("oversized payload rejected without writing", func(t *testing.T) {
		cfg, _ := provisionTestConfig(t, nil)
		bridge := startProvisionBridge(t, cfg)
		var resp appwire.HostProvisionApplyConfigResponse
		err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
			Commands: []appwire.ProvisionCommandPayload{{Name: "huge", Content: strings.Repeat("x", 17<<20)}},
		}, &resp)
		assertWireCode(t, err, appwire.CodeInvalidParams)
		if _, err := os.Stat(filepath.Join(cfg.LaunchConfigRoot, "commands", "huge.md")); err == nil {
			t.Fatal("oversized payload wrote command file")
		}
	})

	t.Run("without config root fails without writing CWD", func(t *testing.T) {
		cwd := t.TempDir()
		t.Chdir(cwd)
		ctx := withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)
		resp, err := (&hostProvisionRemote{}).ApplyConfig(ctx, userFilesParams)
		if err != nil {
			t.Fatal(err)
		}
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{
			"mcp:added": appwire.ProvisionResultFailed, "skill:added-skill": appwire.ProvisionResultFailed, "command:added-command": appwire.ProvisionResultFailed,
		})
		for _, rel := range []string{"mcp.json", "skills", "commands"} {
			if _, err := os.Stat(filepath.Join(cwd, rel)); !os.IsNotExist(err) {
				t.Errorf("%s created in CWD", rel)
			}
		}
	})
}

func TestProvisionRemote_HostProvisionFeatureFollowsRegistry(t *testing.T) {
	without, _ := startHubRPCTestServer(t, hubcore.WebConfig{
		HubStateRoot: t.TempDir(), PluginRoot: t.TempDir(), CredsStore: newTestCredentialsStore(t),
	})
	defer without.Close()
	c1 := dialHubRPCInitialized(t, without)
	if c1.Features().HostProvisionV1 {
		t.Error("HostProvisionV1 advertised without registry")
	}

	cfg, _ := provisionTestConfig(t, nil)
	with, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer with.Close()
	c2 := dialHubRPCInitialized(t, with)
	if !c2.Features().HostProvisionV1 {
		t.Error("HostProvisionV1 not advertised with registry")
	}
}

func TestProvisionRemote_ApplyConfigRollsBackUnloadableProviders(t *testing.T) {
	const badIncoming = "schema = 2\ndefault = \"missing-provider\"\n\n[providers.custom]\nbase = \"openai\"\napi_key_env = [\"CUSTOM_KEY\"]\n"

	t.Run("symlinked dotfiles preserves bytes mode link and keeps commands", func(t *testing.T) {
		cfg, _ := provisionTestConfig(t, nil)
		dotfiles := filepath.Join(t.TempDir(), "dotfiles")
		_ = os.MkdirAll(dotfiles, 0o700)
		original := []byte("# hand-edited\nschema = 2\ndefault = \"personal\"\n\n[providers.personal]\nbase = \"openai\"\napi_key = \"sk-authored-secret\"\n")
		target := filepath.Join(dotfiles, "providers.toml")
		if err := os.WriteFile(target, original, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(cfg.ProvidersConfigPath)
		if err := os.Symlink(target, cfg.ProvidersConfigPath); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Registry.Reload(); err != nil {
			t.Fatal(err)
		}
		bridge := startProvisionBridge(t, cfg)
		resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
			ProvidersTOML: badIncoming, OverwriteDefault: true,
			Commands: []appwire.ProvisionCommandPayload{{Name: "independent", Content: "command body\n"}},
		})
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{
			"provider:custom":     appwire.ProvisionResultFailed,
			"provider-default":    appwire.ProvisionResultFailed,
			"command:independent": appwire.ProvisionResultAdded,
		})
		if restored, err := os.ReadFile(cfg.ProvidersConfigPath); err != nil || !bytes.Equal(restored, original) {
			t.Fatalf("providers.toml bytes changed across rejected apply: %v", err)
		}
		if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("dotfiles mode = %v err=%v, want 0600", info, err)
		}
		if linfo, err := os.Lstat(cfg.ProvidersConfigPath); err != nil || linfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink broken after rollback: %v", err)
		}
		if got, err := os.Readlink(cfg.ProvidersConfigPath); err != nil || got != target {
			t.Fatalf("link target = %q err=%v, want %q", got, err, target)
		}
		inspect := mustBridgeInspect(t, bridge)
		if inspect.ProvidersWritesRefused || inspect.ProvidersDefault != "personal" {
			t.Fatalf("inspect after rollback = refused:%v default:%q", inspect.ProvidersWritesRefused, inspect.ProvidersDefault)
		}
		followUp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
			ProvidersTOML: "[providers.followup]\nbase = \"openai\"\napi_key_env = [\"FOLLOWUP_KEY\"]\n",
		})
		assertApplyActions(t, followUp.Results, map[string]appwire.ProvisionResultAction{"provider:followup": appwire.ProvisionResultAdded})
	})

	t.Run("absent providers.toml stays absent", func(t *testing.T) {
		cfg, _ := provisionTestConfig(t, nil)
		_ = os.Remove(cfg.ProvidersConfigPath)
		if err := cfg.Registry.Reload(); err != nil {
			t.Fatal(err)
		}
		bridge := startProvisionBridge(t, cfg)
		resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{ProvidersTOML: badIncoming, OverwriteDefault: true})
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{"provider:custom": appwire.ProvisionResultFailed})
		if _, err := os.Lstat(cfg.ProvidersConfigPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("providers.toml survived rejected apply: %v", err)
		}
	})

	t.Run("dangling dotfiles symlink stays dangling", func(t *testing.T) {
		cfg, _ := provisionTestConfig(t, nil)
		dotfiles := filepath.Join(t.TempDir(), "dotfiles")
		_ = os.MkdirAll(dotfiles, 0o700)
		target := filepath.Join(dotfiles, "providers.toml")
		_ = os.Remove(cfg.ProvidersConfigPath)
		if err := os.Symlink(target, cfg.ProvidersConfigPath); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Registry.Reload(); err != nil {
			t.Fatal(err)
		}
		bridge := startProvisionBridge(t, cfg)
		resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{ProvidersTOML: badIncoming, OverwriteDefault: true})
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{"provider:custom": appwire.ProvisionResultFailed})
		if info, err := os.Lstat(cfg.ProvidersConfigPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("dangling symlink destroyed: %v", err)
		}
		if got, err := os.Readlink(cfg.ProvidersConfigPath); err != nil || got != target {
			t.Fatalf("link target = %q, want %q", got, target)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected apply created dotfiles target: %v", err)
		}
		if mustBridgeInspect(t, bridge).ProvidersWritesRefused {
			t.Error("providers writes refused after rollback")
		}
	})
}

func TestProvisionRemote_LaunchEnvXDGConfigHomeRoutesUserFiles(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	hubRoot := cfg.LaunchConfigRoot
	for _, rel := range []string{"mcp.json", "skills", "commands"} {
		_ = os.RemoveAll(filepath.Join(hubRoot, rel))
	}
	altXDG := filepath.Join(t.TempDir(), "xdg")
	altRoot := filepath.Join(altXDG, "evener")
	const commandBody = "alt command body\n"
	writeRelFile(t, altRoot, "mcp.json", `{"mcpServers":{"alt":{"command":"alt-cmd"}}}`)
	writeRelFile(t, altRoot, filepath.Join("skills", "existing", "SKILL.md"), "alt skill body\n")
	writeRelFile(t, altRoot, filepath.Join("commands", "existing.md"), commandBody)
	writeRelFile(t, hubRoot, "launch.toml", "model = \"gpt-x\"\n\n[env]\nXDG_CONFIG_HOME = '"+altXDG+"'\n")
	wantMCPDigest, err := hostprovision.CanonicalJSONDigest(json.RawMessage(`{"command":"alt-cmd"}`))
	if err != nil {
		t.Fatal(err)
	}

	bridge := startProvisionBridge(t, cfg)
	inspect := mustBridgeInspect(t, bridge)
	if !inspect.ConfigRootAvailable || inspect.LaunchGlobal == nil || inspect.LaunchGlobal.Model != "gpt-x" {
		t.Fatalf("inspect = %+v", inspect)
	}
	if _, ok := inspect.LaunchGlobal.Env["XDG_CONFIG_HOME"]; ok {
		t.Error("launch global env leaked XDG_CONFIG_HOME")
	}
	if len(inspect.MCPServers) != 1 || inspect.MCPServers[0].Name != "alt" || inspect.MCPServers[0].SHA256 != wantMCPDigest ||
		len(inspect.Skills) != 1 || inspect.Skills[0].Name != "existing" ||
		len(inspect.Commands) != 1 || inspect.Commands[0].Name != "existing" || inspect.Commands[0].SHA256 != hostprovision.SHA256Hex([]byte(commandBody)) {
		t.Fatalf("unexpected alt-root inspect rows: mcp=%+v skills=%+v cmds=%+v", inspect.MCPServers, inspect.Skills, inspect.Commands)
	}

	resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
		MCPServers: []appwire.ProvisionMCPServerPayload{{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)}},
		Skills:     []appwire.ProvisionSkillPayload{{Name: "added-skill", Files: []appwire.ProvisionSkillFile{{RelPath: "SKILL.md", ContentBase64: "c2tpbGwgYm9keQo="}}}},
		Commands:   []appwire.ProvisionCommandPayload{{Name: "added-command", Content: "added command body\n"}},
	})
	assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{
		"mcp:added": appwire.ProvisionResultAdded, "skill:added-skill": appwire.ProvisionResultAdded, "command:added-command": appwire.ProvisionResultAdded,
	})
	for _, rel := range []string{"mcp.json", filepath.Join("skills", "added-skill", "SKILL.md"), filepath.Join("commands", "added-command.md")} {
		if _, err := os.Stat(filepath.Join(altRoot, rel)); err != nil {
			t.Errorf("%s missing under alt root: %v", rel, err)
		}
	}
	for _, rel := range []string{"mcp.json", "skills", "commands"} {
		if _, err := os.Lstat(filepath.Join(hubRoot, rel)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s unexpectedly created under hub root", rel)
		}
	}

	after := mustBridgeInspect(t, bridge)
	names := func(rows []appwire.ProvisionDigestEntry) string {
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.Name
		}
		return strings.Join(out, ",")
	}
	if names(after.MCPServers) != "added,alt" || names(after.Skills) != "added-skill,existing" || names(after.Commands) != "added-command,existing" {
		t.Errorf("after apply names: mcp=%q skills=%q cmds=%q", names(after.MCPServers), names(after.Skills), names(after.Commands))
	}

	t.Run("relative XDG_CONFIG_HOME is unavailable and writes nothing", func(t *testing.T) {
		relCfg, _ := provisionTestConfig(t, nil)
		relRoot := relCfg.LaunchConfigRoot
		for _, rel := range []string{"mcp.json", "skills", "commands"} {
			_ = os.RemoveAll(filepath.Join(relRoot, rel))
		}
		writeRelFile(t, relRoot, "launch.toml", "model = \"gpt-x\"\n\n[env]\nXDG_CONFIG_HOME = 'relative/xdg'\n")
		relBridge := startProvisionBridge(t, relCfg)
		relInspect := mustBridgeInspect(t, relBridge)
		if relInspect.ConfigRootAvailable || len(relInspect.MCPServers) != 0 || len(relInspect.Skills) != 0 || len(relInspect.Commands) != 0 {
			t.Fatalf("relative XDG_CONFIG_HOME inspect = %+v", relInspect)
		}
		relResp := mustBridgeApplyConfig(t, relBridge, appwire.HostProvisionApplyConfigParams{
			MCPServers: []appwire.ProvisionMCPServerPayload{{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)}},
			Commands:   []appwire.ProvisionCommandPayload{{Name: "added-command", Content: "added command body\n"}},
		})
		assertApplyActions(t, relResp.Results, map[string]appwire.ProvisionResultAction{
			"mcp:added": appwire.ProvisionResultFailed, "command:added-command": appwire.ProvisionResultFailed,
		})
		cwd, _ := os.Getwd()
		if _, err := os.Lstat(filepath.Join(cwd, "relative")); !errors.Is(err, os.ErrNotExist) {
			t.Error("applyConfig wrote relative path in CWD")
		}
		if _, err := os.Lstat(filepath.Join(relRoot, "mcp.json")); !errors.Is(err, os.ErrNotExist) {
			t.Error("applyConfig wrote mcp.json under hub root")
		}
	})
}

func TestProvisionRemote_ApplyConfigProtectsKeylessImplicitInstance(t *testing.T) {
	const incoming = "schema = 2\n\n[providers.openai-compatible]\nbase = \"openai-compatible\"\nbase_url = \"https://authored.example/v1\"\napi_key_env = [\"AUTHORED_KEY\"]\n"
	keyless := map[string]string{"OPENAI_COMPATIBLE_BASE_URL": "https://local.example/v1"}
	for _, tc := range []struct {
		name      string
		env       map[string]string
		overwrite bool
		want      appwire.ProvisionResultAction
	}{
		{"keyless implicit without overwrite", keyless, false, appwire.ProvisionResultSkipped},
		{"keyless implicit with overwrite", keyless, true, appwire.ProvisionResultAdded},
		{"absent base URL without overwrite", nil, false, appwire.ProvisionResultAdded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := provisionTestConfig(t, tc.env)
			resp := mustBridgeApplyConfig(t, startProvisionBridge(t, cfg), appwire.HostProvisionApplyConfigParams{
				ProvidersTOML:      incoming,
				ProvidersOverwrite: map[string]bool{"openai-compatible": tc.overwrite},
			})
			assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{"provider:openai-compatible": tc.want})
		})
	}
}

// writeUserFileSet seeds mcp.json, skills, and commands under root.
func writeUserFileSet(t *testing.T, root string) {
	t.Helper()
	writeRelFile(t, root, "mcp.json", `{"mcpServers":{"local":{"command":"run"}}}`)
	writeRelFile(t, root, filepath.Join("skills", "review", "SKILL.md"), "skill body\n")
	writeRelFile(t, root, filepath.Join("commands", "hello.md"), "command body\n")
}

func provisionDigestNames(rows []appwire.ProvisionDigestEntry) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = row.Name
	}
	slices.Sort(out)
	return out
}

// provisionSplitRootsConfig is the shape an absolute EVENER_LAUNCH_CONFIG_ROOT
// produces: launch settings under one root and the host user files under
// another.
func provisionSplitRootsConfig(t *testing.T, launchRoot, userRoot string) hubcore.WebConfig {
	t.Helper()
	cfg, _ := provisionTestConfig(t, nil)
	cfg.LaunchConfigRoot = launchRoot
	cfg.UserConfigRoot = userRoot
	return cfg
}

// TestProvisionRemote_LaunchConfigRootDoesNotMoveUserFiles pins that
// launch.toml stays under the launch root while mcp.json, skills, and commands
// stay under the host user config root, including when the launch layer is
// disabled entirely and when its env overlay moves the user root.
func TestProvisionRemote_LaunchConfigRootDoesNotMoveUserFiles(t *testing.T) {
	const decoyMCP = `{"mcpServers":{"decoy":{"command":"decoy-cmd"}}}`

	t.Run("separate launch and user roots", func(t *testing.T) {
		dir := t.TempDir()
		launchRoot := filepath.Join(dir, "launch")
		userRoot := filepath.Join(dir, "xdg", "evener")
		writeRelFile(t, launchRoot, "launch.toml", "model = \"gpt-x\"\n")
		writeRelFile(t, launchRoot, "mcp.json", decoyMCP)
		writeUserFileSet(t, userRoot)

		bridge := startProvisionBridge(t, provisionSplitRootsConfig(t, launchRoot, userRoot))
		inspect := mustBridgeInspect(t, bridge)
		if !inspect.ConfigRootAvailable || inspect.LaunchGlobal == nil || inspect.LaunchGlobal.Model != "gpt-x" {
			t.Fatalf("inspect launch = %+v available=%v", inspect.LaunchGlobal, inspect.ConfigRootAvailable)
		}
		if !slices.Equal(provisionDigestNames(inspect.MCPServers), []string{"local"}) ||
			!slices.Equal(provisionDigestNames(inspect.Skills), []string{"review"}) ||
			!slices.Equal(provisionDigestNames(inspect.Commands), []string{"hello"}) {
			t.Fatalf("inspect rows leaked the launch root: mcp=%v skills=%v cmds=%v",
				provisionDigestNames(inspect.MCPServers), provisionDigestNames(inspect.Skills), provisionDigestNames(inspect.Commands))
		}

		resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
			MCPServers: []appwire.ProvisionMCPServerPayload{{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)}},
			Skills:     []appwire.ProvisionSkillPayload{{Name: "added-skill", Files: []appwire.ProvisionSkillFile{{RelPath: "SKILL.md", ContentBase64: "c2tpbGwgYm9keQo="}}}},
			Commands:   []appwire.ProvisionCommandPayload{{Name: "added-command", Content: "added command body\n"}},
		})
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{
			"mcp:added": appwire.ProvisionResultAdded, "skill:added-skill": appwire.ProvisionResultAdded, "command:added-command": appwire.ProvisionResultAdded,
		})
		for _, rel := range []string{"mcp.json", filepath.Join("skills", "added-skill", "SKILL.md"), filepath.Join("commands", "added-command.md")} {
			if _, err := os.Stat(filepath.Join(userRoot, rel)); err != nil {
				t.Errorf("%s missing under the user root: %v", rel, err)
			}
		}
		if body, err := os.ReadFile(filepath.Join(launchRoot, "mcp.json")); err != nil || string(body) != decoyMCP {
			t.Errorf("apply wrote through the launch root: body=%q err=%v", body, err)
		}
		if _, err := os.Lstat(filepath.Join(launchRoot, "skills")); !errors.Is(err, os.ErrNotExist) {
			t.Error("apply created skills under the launch root")
		}
	})

	t.Run("launch env override moves user files", func(t *testing.T) {
		dir := t.TempDir()
		launchRoot := filepath.Join(dir, "launch")
		movedXDG := filepath.Join(dir, "moved")
		movedRoot := filepath.Join(movedXDG, "evener")
		userRoot := filepath.Join(dir, "xdg", "evener")
		writeRelFile(t, launchRoot, "launch.toml", "model = \"gpt-x\"\n\n[env]\nXDG_CONFIG_HOME = '"+movedXDG+"'\n")
		writeUserFileSet(t, movedRoot)
		writeRelFile(t, userRoot, "mcp.json", decoyMCP)

		bridge := startProvisionBridge(t, provisionSplitRootsConfig(t, launchRoot, userRoot))
		inspect := mustBridgeInspect(t, bridge)
		if !inspect.ConfigRootAvailable || inspect.LaunchGlobal == nil || inspect.LaunchGlobal.Model != "gpt-x" {
			t.Fatalf("inspect launch = %+v available=%v", inspect.LaunchGlobal, inspect.ConfigRootAvailable)
		}
		if !slices.Equal(provisionDigestNames(inspect.MCPServers), []string{"local"}) {
			t.Fatalf("inspect read %v, want the moved root's local server", provisionDigestNames(inspect.MCPServers))
		}
		resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
			MCPServers: []appwire.ProvisionMCPServerPayload{{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)}},
		})
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{"mcp:added": appwire.ProvisionResultAdded})
		if _, err := os.Stat(filepath.Join(movedRoot, "mcp.json")); err != nil {
			t.Errorf("mcp.json missing under the moved root: %v", err)
		}
		if body, err := os.ReadFile(filepath.Join(userRoot, "mcp.json")); err != nil || string(body) != decoyMCP {
			t.Errorf("apply wrote through the static user root: body=%q err=%v", body, err)
		}
	})

	t.Run("unresolvable user root still follows the launch env override", func(t *testing.T) {
		dir := t.TempDir()
		launchRoot := filepath.Join(dir, "launch")
		movedXDG := filepath.Join(dir, "moved")
		movedRoot := filepath.Join(movedXDG, "evener")
		writeRelFile(t, launchRoot, "launch.toml", "model = \"gpt-x\"\n\n[env]\nXDG_CONFIG_HOME = '"+movedXDG+"'\n")
		writeUserFileSet(t, movedRoot)

		// What cmdutil.DefaultConfigRoot() returns when neither HOME nor
		// XDG_CONFIG_HOME resolves: a relative root the hub refuses.
		bridge := startProvisionBridge(t, provisionSplitRootsConfig(t, launchRoot, filepath.Join(".", ".config", "evener")))
		inspect := mustBridgeInspect(t, bridge)
		if !inspect.ConfigRootAvailable || !slices.Equal(provisionDigestNames(inspect.MCPServers), []string{"local"}) {
			t.Fatalf("inspect rows = %v available=%v, want the launch layer's XDG override", provisionDigestNames(inspect.MCPServers), inspect.ConfigRootAvailable)
		}
	})

	t.Run("disabled launch layer keeps user files", func(t *testing.T) {
		dir := t.TempDir()
		userRoot := filepath.Join(dir, "xdg", "evener")
		writeUserFileSet(t, userRoot)
		cfg := provisionSplitRootsConfig(t, "", userRoot)
		cfg.NoLaunchConfigUserLayer = true

		bridge := startProvisionBridge(t, cfg)
		inspect := mustBridgeInspect(t, bridge)
		if !inspect.ConfigRootAvailable || inspect.LaunchGlobal != nil {
			t.Fatalf("inspect = %+v, want user files available and no launch layer", inspect)
		}
		if !slices.Equal(provisionDigestNames(inspect.MCPServers), []string{"local"}) ||
			!slices.Equal(provisionDigestNames(inspect.Skills), []string{"review"}) ||
			!slices.Equal(provisionDigestNames(inspect.Commands), []string{"hello"}) {
			t.Fatalf("inspect rows = mcp=%v skills=%v cmds=%v", provisionDigestNames(inspect.MCPServers), provisionDigestNames(inspect.Skills), provisionDigestNames(inspect.Commands))
		}
		resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
			Commands: []appwire.ProvisionCommandPayload{{Name: "added-command", Content: "added command body\n"}},
		})
		assertApplyActions(t, resp.Results, map[string]appwire.ProvisionResultAction{"command:added-command": appwire.ProvisionResultAdded})
		if _, err := os.Stat(filepath.Join(userRoot, "commands", "added-command.md")); err != nil {
			t.Errorf("command missing under the user root: %v", err)
		}
	})

	t.Run("no resolvable user root writes nothing", func(t *testing.T) {
		dir := t.TempDir()
		launchRoot := filepath.Join(dir, "launch")
		writeRelFile(t, launchRoot, "launch.toml", "model = \"gpt-x\"\n")
		writeRelFile(t, launchRoot, "mcp.json", decoyMCP)

		// The relative root cmdutil.DefaultConfigRoot() yields when neither
		// HOME nor XDG_CONFIG_HOME resolves; the hub must never fall back to
		// the launch root.
		bridge := startProvisionBridge(t, provisionSplitRootsConfig(t, launchRoot, filepath.Join(".", ".config", "evener")))
		inspect := mustBridgeInspect(t, bridge)
		if inspect.ConfigRootAvailable || len(inspect.MCPServers) != 0 || len(inspect.Skills) != 0 || len(inspect.Commands) != 0 {
			t.Fatalf("inspect with no user root = %+v", inspect)
		}
		resp := mustBridgeApplyConfig(t, bridge, appwire.HostProvisionApplyConfigParams{
			MCPServers: []appwire.ProvisionMCPServerPayload{{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)}},
		})
		if got := provisionActionFor(resp.Results, "mcp:added"); got != appwire.ProvisionResultFailed {
			t.Fatalf("mcp:added action = %q, want failed", got)
		}
		if body, err := os.ReadFile(filepath.Join(launchRoot, "mcp.json")); err != nil || string(body) != decoyMCP {
			t.Errorf("apply wrote through the launch root: body=%q err=%v", body, err)
		}
	})
}
