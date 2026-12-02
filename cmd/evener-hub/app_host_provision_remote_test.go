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

// dialProvisionBridge opens a hub connection carrying the attach bridge's
// marker, the one origin the provisioning verbs admit.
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

// writeProvisionUserFiles seeds the user-config tree Inspect inventories.
func writeProvisionUserFiles(t *testing.T, configRoot string) {
	t.Helper()
	writeFile := func(rel, content string) {
		t.Helper()
		path := filepath.Join(configRoot, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeFile("mcp.json", `{"mcpServers":{"local":{"command":"run","env":{"TOKEN":"mcp-env-secret"}}},"otherKey":true}`)
	writeFile(filepath.Join("skills", "review", "SKILL.md"), "skill-body-secret\n")
	writeFile(filepath.Join("commands", "hello.md"), "command-body-secret\n")
	writeFile(agent.UserDocFile, "agents-doc-secret\n")
	writeFile("launch.toml", `model = "gpt-x"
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
	body := `schema = 2
default = "personal"

[providers.personal]
base = "openai"
api_key = "sk-authored-secret"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
}

// writeAuthoredProvidersTomlWithGlobs authors one provider plus a top-level
// model glob carrying a literal Authorization header, the glob-level credential
// the wire digest must not hash.
func writeAuthoredProvidersTomlWithGlobs(t *testing.T, path, globAuth, apiKey string) {
	t.Helper()
	body := `schema = 2
default = "personal"

[models."*"]
headers = { Authorization = "` + globAuth + `" }

[providers.personal]
base = "openai"
api_key = "` + apiKey + `"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
}

// seedGitURLMarketplace records a git-URL marketplace the way the plugin store
// persists it, so Inspect reads a clone URL with an embedded credential without
// fetching anything.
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

// provisionTestConfig builds the hub fixture: one authored provider on disk,
// one stored credential, and the user-config tree.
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
	// A stored OAuth record: the inventory reports its presence and no byte of
	// the record's secret-bearing fields.
	record := authopenai.AuthRecord{
		Version:      1,
		Provider:     "openai",
		Source:       "oauth",
		ObtainedAt:   time.Now().Add(-time.Hour),
		TokenType:    "Bearer",
		AccessToken:  "oauth-access-secret",
		RefreshToken: "PRIVATE_KEY_SENTINEL",
		Expiry:       time.Now().Add(time.Hour),
	}
	if err := authopenai.SaveAuth(dir, "personal", record); err != nil {
		t.Fatalf("seed OAuth record: %v", err)
	}
	if _, statErr := os.Stat(authopenai.AuthFilePath(dir, "personal")); statErr != nil {
		t.Fatalf("seeded OAuth record is not where the hub reads it: %v", statErr)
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

// TestProvisionRemoteRefusesBrowserAndAllowsBridge pins the origin boundary:
// both provisioning verbs refuse a browser-originated connection as invalid
// parameters, and the bridge origin reaches them.
func TestProvisionRemote_RefusesBrowserAndAllowsBridge(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	browser := dialHubRPCInitialized(t, hub)
	for _, method := range []string{
		appwire.MethodEvenerHostProvisionInspect,
		appwire.MethodEvenerHostProvisionApplyConfig,
	} {
		var response json.RawMessage
		err := browser.Request(context.Background(), method, map[string]any{}, &response)
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}

	bridge := dialProvisionBridge(t, hub)
	var inspect appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspect); err != nil {
		t.Fatalf("bridge inspect: %v", err)
	}
	if len(inspect.Providers) != 1 || inspect.Providers[0].Name != "personal" {
		t.Fatalf("inspect providers = %+v, want the authored provider", inspect.Providers)
	}
}

// TestProvisionRemoteInspectExcludesSecrets pins the read side's secret
// boundary: the inventory reports digests and credential metadata for every
// surface and carries no credential value, raw provider TOML, MCP environment,
// or user-file content.
func TestProvisionRemote_InspectExcludesAllSecrets(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	marketplaceURL := "https://gituser:mkt-secret-token@github.com/org/private-plugins.git"
	pluginRoot := filepath.Join(cfg.HubStateRoot, "plugins")
	seedGitURLMarketplace(t, pluginRoot, "private-plugins", marketplaceURL)
	cfg.PluginRoot = pluginRoot
	writeAuthoredProvidersTomlWithGlobs(t, cfg.ProvidersConfigPath, "Bearer glob-secret", "sk-authored-secret")
	// The global MCP server is an HTTP endpoint whose only credential-bearing
	// fields are a URL userinfo/query, an Authorization header, and an env
	// value, so the wire digest has something to redact.
	mcpPath := filepath.Join(cfg.LaunchConfigRoot, "mcp.json")
	writeMCPFixture := func(authHeader string) {
		t.Helper()
		body := `{"mcpServers":{"local":{"url":"https://mcpuser:mcp-url-secret@gw.example/mcp?signature=mcp-query-secret","headers":{"Authorization":"` + authHeader + `"},"env":{"TOKEN":"mcp-env-secret"}}},"otherKey":true}`
		if err := os.WriteFile(mcpPath, []byte(body), 0o600); err != nil {
			t.Fatalf("write mcp.json: %v", err)
		}
	}
	writeMCPFixture("Bearer mcp-header-secret")
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	var inspect appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspect); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if len(inspect.Warnings) != 0 {
		t.Errorf("inspect warnings = %v, want none", inspect.Warnings)
	}
	if !inspect.ConfigRootAvailable {
		t.Error("config root reported unavailable")
	}
	if inspect.ProvidersDefault != "personal" {
		t.Errorf("providers default = %q, want the authored default", inspect.ProvidersDefault)
	}
	if len(inspect.Providers) != 1 || inspect.Providers[0].Name != "personal" || len(inspect.Providers[0].SHA256) != 64 {
		t.Fatalf("provider digests = %+v, want one digest for the authored provider", inspect.Providers)
	}
	if !inspect.Providers[0].HasAuthoredCredential {
		t.Error("authored provider reported without an authored credential")
	}
	if len(inspect.ProviderGlobsSHA256) != 64 {
		t.Errorf("provider globs digest = %q, want a digest for the authored glob set", inspect.ProviderGlobsSHA256)
	}
	if !inspect.AgentsDocExists {
		t.Error("AGENTS.md reported absent")
	}
	wantDoc := sha256.Sum256([]byte("agents-doc-secret\n"))
	if inspect.AgentsDocSHA256 != hex.EncodeToString(wantDoc[:]) {
		t.Errorf("AGENTS.md digest = %q, want the file's digest", inspect.AgentsDocSHA256)
	}
	if inspect.LaunchGlobal == nil || inspect.LaunchGlobal.Model != "gpt-x" {
		t.Errorf("launch global = %+v, want the portable model default", inspect.LaunchGlobal)
	}
	if inspect.LaunchGlobal != nil {
		if _, ok := inspect.LaunchGlobal.Env["HTTPS_PROXY"]; ok {
			t.Errorf("launch global env carries the host proxy selector; env = %v", inspect.LaunchGlobal.Env)
		}
		if got := inspect.LaunchGlobal.Env["EDITOR"]; got != "vim" {
			t.Errorf("launch global env EDITOR = %q, want the portable default", got)
		}
	}
	for _, row := range []struct {
		name string
		rows []appwire.ProvisionDigestEntry
	}{
		{name: "mcp", rows: inspect.MCPServers},
		{name: "skills", rows: inspect.Skills},
		{name: "commands", rows: inspect.Commands},
	} {
		if len(row.rows) != 1 || len(row.rows[0].SHA256) != 64 {
			t.Errorf("%s rows = %+v, want one digest", row.name, row.rows)
		}
	}

	// The auth summaries are the live listing's own credential rows: compare
	// them field for field instead of re-deriving the registry's answers.
	var list appwire.InstanceListResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &list); err != nil {
		t.Fatalf("instance/list: %v", err)
	}
	listed := map[string]appwire.InstanceEntry{}
	for _, entry := range list.Instances {
		listed[entry.Name] = entry
	}
	byInstance := make(map[string]appwire.ProvisionAuthSummary, len(inspect.Auth))
	for _, auth := range inspect.Auth {
		byInstance[auth.Instance] = auth
	}
	for name, entry := range listed {
		want := appwire.ProvisionAuthSummary{
			Instance:       entry.Name,
			Implicit:       entry.Implicit,
			AuthScheme:     entry.Auth,
			ActiveSource:   entry.ActiveSource,
			HasStoredFile:  entry.HasStoredFile,
			HasStoredOAuth: entry.HasStoredOAuth,
			ConfigRevision: entry.ConfigRevision,
		}
		if got := byInstance[name]; got != want {
			t.Errorf("auth summary %q = %+v, want the listing's row %+v", name, got, want)
		}
	}
	// An implicit provider the listing advertises but has not materialized is
	// still addressable: the inventory names it so a credential push is planned
	// against it instead of reported as missing.
	implicitProviders := 0
	for _, provider := range list.AvailableProviders {
		if !provider.Implicit {
			continue
		}
		if _, materialized := listed[provider.ID]; materialized {
			continue
		}
		implicitProviders++
		if _, ok := byInstance[provider.ID]; !ok {
			t.Errorf("auth summaries omit the implicit provider %q", provider.ID)
		}
	}
	if implicitProviders == 0 {
		t.Fatal("live listing advertises no unmaterialized implicit provider to check")
	}
	if len(inspect.Auth) != len(listed)+implicitProviders {
		t.Errorf("auth summaries = %d rows, live instances = %d, implicit providers = %d", len(inspect.Auth), len(listed), implicitProviders)
	}
	personal, ok := listed["personal"]
	if !ok || personal.ActiveSource != "api_key" || !personal.HasStoredFile {
		t.Errorf("live personal row = %+v, want an authored api_key with a stored file", personal)
	}
	if personal.ConfigRevision == "" {
		t.Error("config revision is empty for an instance with credential material")
	}

	raw, err := json.Marshal(inspect)
	if err != nil {
		t.Fatalf("marshal inspect: %v", err)
	}
	for _, secret := range []string{
		"sk-authored-secret",
		"sk-stored-secret",
		"oauth-access-secret",
		"PRIVATE_KEY_SENTINEL",
		"mcp-env-secret",
		"mcp-header-secret",
		"mcp-url-secret",
		"mcp-query-secret",
		"glob-secret",
		"mkt-secret-token",
		"launch-secret",
		"proxy-secret-pass",
		"inline-mcp-arg-secret",
		"/host/local/path",
		"skill-body-secret",
		"command-body-secret",
		"agents-doc-secret",
	} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("inspect response carries %q", secret)
		}
	}

	// The marketplace clone URL's embedded credential is scrubbed on the wire,
	// while the host's own store keeps the original for its git operations.
	if len(inspect.Marketplaces) != 1 {
		t.Fatalf("marketplaces = %+v, want one entry", inspect.Marketplaces)
	}
	if got := inspect.Marketplaces[0].Source.URL; got != "https://github.com/org/private-plugins.git" {
		t.Errorf("advertised marketplace URL = %q, want the credential-free URL", got)
	}
	onHost, err := plugins.NewManager(pluginRoot).ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("read host marketplace store: %v", err)
	}
	if got := onHost["private-plugins"].Source.URL; got != marketplaceURL {
		t.Errorf("host marketplace URL = %q, want the saved URL %q", got, marketplaceURL)
	}

	// Rotating every literal credential is the same authored configuration, so
	// it must not move any wire digest: the digests cannot be an offline oracle
	// for secret bytes.
	writeAuthoredProvidersTomlWithGlobs(t, cfg.ProvidersConfigPath, "Bearer glob-rotated", "sk-different-secret")
	writeMCPFixture("Bearer mcp-header-rotated")
	var rekeyed appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &rekeyed); err != nil {
		t.Fatalf("inspect after api_key change: %v", err)
	}
	if len(rekeyed.Providers) != 1 || rekeyed.Providers[0].SHA256 != inspect.Providers[0].SHA256 {
		t.Errorf("provider digest moved on a literal api_key change: before %+v, after %+v", inspect.Providers, rekeyed.Providers)
	}
	if rekeyed.ProviderGlobsSHA256 != inspect.ProviderGlobsSHA256 {
		t.Errorf("globs digest moved on a literal glob header change: before %q, after %q", inspect.ProviderGlobsSHA256, rekeyed.ProviderGlobsSHA256)
	}
	if len(rekeyed.MCPServers) != 1 || rekeyed.MCPServers[0].SHA256 != inspect.MCPServers[0].SHA256 {
		t.Errorf("mcp digest moved on a literal header/URL/env credential change: before %+v, after %+v", inspect.MCPServers, rekeyed.MCPServers)
	}
}

// TestProvisionRemoteApplyConfigMergesProvidersPinsSymlinkAndBroadcast pins the
// write side for providers.toml: the merge lands through the dotfiles symlink
// rather than replacing it, an active implicit instance is skipped unless the
// caller overwrites it, the registry reloads the new instance, and the commit
// broadcasts evener/auth/updated.
func TestProvisionRemote_ApplyConfigProvidersLocksReloadsAndBroadcasts(t *testing.T) {
	dir := t.TempDir()
	dotfiles := filepath.Join(dir, "dotfiles")
	if err := os.MkdirAll(dotfiles, 0o755); err != nil {
		t.Fatalf("mkdir dotfiles: %v", err)
	}
	target := filepath.Join(dotfiles, "providers.toml")
	writeAuthoredProvidersToml(t, target)
	tomlPath := filepath.Join(dir, "providers.toml")
	if err := os.Symlink(target, tomlPath); err != nil {
		t.Fatalf("symlink providers.toml: %v", err)
	}
	configRoot := filepath.Join(dir, "config")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatalf("mkdir config root: %v", err)
	}
	credsStore := newTestCredentialsStore(t)
	hub, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{
		Past:                hubcore.NewPastIndex(""),
		Registry:            newTestRegistry(t, dir, tomlPath, credsStore, map[string]string{"ANTHROPIC_API_KEY": "sk-live-secret"}),
		ProvidersConfigPath: tomlPath,
		HubStateRoot:        dir,
		LaunchConfigRoot:    configRoot,
		CredsStore:          credsStore,
	})
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	incoming := `schema = 2
default = "custom"

[providers.custom]
base = "openai"
api_key_env = ["CUSTOM_KEY"]

[providers.anthropic]
base = "anthropic"
api_key_env = ["AUTHORED_KEY"]
`
	apply := func(overwrite map[string]bool) appwire.HostProvisionApplyConfigResponse {
		t.Helper()
		var response appwire.HostProvisionApplyConfigResponse
		if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
			ProvidersTOML:      incoming,
			ProvidersOverwrite: overwrite,
			OverwriteDefault:   true,
		}, &response); err != nil {
			t.Fatalf("applyConfig: %v", err)
		}
		return response
	}

	applied := apply(nil)
	actionFor := func(results []appwire.ProvisionItemResult, id string) appwire.ProvisionResultAction {
		t.Helper()
		for _, result := range results {
			if result.ID == id {
				return result.Action
			}
		}
		return ""
	}
	if got := actionFor(applied.Results, "provider:custom"); got != appwire.ProvisionResultAdded {
		t.Errorf("custom provider action = %q, want added; results = %+v", got, applied.Results)
	}
	if got := actionFor(applied.Results, "provider:anthropic"); got != appwire.ProvisionResultSkipped {
		t.Errorf("implicit anthropic action = %q, want skipped without overwrite; results = %+v", got, applied.Results)
	}
	// The authored default already exists, so an opted-in replace reports an
	// update rather than an addition.
	if got := actionFor(applied.Results, "provider-default"); got != appwire.ProvisionResultUpdated {
		t.Errorf("default action = %q, want updated; results = %+v", got, applied.Results)
	}

	select {
	case got := <-bridge.Notifications():
		if got.Method != appwire.NotifyEvenerAuthUpdated {
			t.Fatalf("broadcast method = %q, want %q", got.Method, appwire.NotifyEvenerAuthUpdated)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no evener/auth/updated broadcast after a providers.toml apply")
	}

	// The write landed in the dotfiles target, and the symlink still points at
	// it rather than having been replaced by a regular file.
	info, err := os.Lstat(tomlPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("providers.toml is no longer a symlink: %v mode=%v", err, info.Mode())
	}
	written, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read symlink target: %v", err)
	}
	if !strings.Contains(string(written), "custom") {
		t.Errorf("symlink target does not hold the merged provider:\n%s", written)
	}

	// The registry reloaded: the new instance answers through the live listing.
	var list appwire.InstanceListResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &list); err != nil {
		t.Fatalf("instance/list: %v", err)
	}
	found := false
	for _, instance := range list.Instances {
		if instance.Name == "custom" {
			found = true
		}
	}
	if !found {
		t.Fatalf("instance/list after apply = %+v, want the new instance", list.Instances)
	}

	// An explicit overwrite of the active implicit instance lands this time.
	if got := actionFor(apply(map[string]bool{"anthropic": true}).Results, "provider:anthropic"); got != appwire.ProvisionResultAdded {
		t.Errorf("overwritten anthropic action = %q, want added", got)
	}
}

// TestProvisionRemoteApplyConfigWritesUserFilesDespiteUnreadableProviders pins
// the failure containment: a host whose providers.toml cannot be read reports
// every requested provider as failed and still applies the mcp, skill, and
// command items in the same request.
func TestProvisionRemote_ApplyConfigUnreadableProvidersKeepsUserFiles(t *testing.T) {
	dir := t.TempDir()
	configRoot := filepath.Join(dir, "config")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatalf("mkdir config root: %v", err)
	}
	tomlPath := filepath.Join(dir, "providers.toml")
	writeAuthoredProvidersToml(t, tomlPath)
	credsStore := newTestCredentialsStore(t)
	// A registry whose load fails: the file is unreadable, so the controller
	// refuses to rewrite it while the user-file categories stay independent.
	broken := hubcore.NewProviderRegistry(testRegistryLoader(dir, tomlPath, credsStore, nil))
	if err := broken.Reload(); err != nil {
		t.Fatalf("initial registry load: %v", err)
	}
	if err := os.WriteFile(tomlPath, []byte("this is not toml [[[\n"), 0o600); err != nil {
		t.Fatalf("break providers.toml: %v", err)
	}
	if err := broken.Reload(); err == nil {
		t.Fatal("registry reloaded a malformed providers.toml")
	}
	hub, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{
		Past:                hubcore.NewPastIndex(""),
		Registry:            broken,
		ProvidersConfigPath: tomlPath,
		HubStateRoot:        dir,
		LaunchConfigRoot:    configRoot,
		CredsStore:          credsStore,
	})
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	var response appwire.HostProvisionApplyConfigResponse
	err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		ProvidersTOML: `[providers.custom]
base = "openai"
api_key_env = ["CUSTOM_KEY"]
`,
		MCPServers: []appwire.ProvisionMCPServerPayload{
			{Name: "local", RawJSON: json.RawMessage(`{"command":"run"}`)},
		},
		Skills: []appwire.ProvisionSkillPayload{
			{Name: "review", Files: []appwire.ProvisionSkillFile{
				{RelPath: "SKILL.md", ContentBase64: "c2tpbGwgYm9keQo="},
			}},
		},
		Commands: []appwire.ProvisionCommandPayload{
			{Name: "hello", Content: "command body\n"},
		},
	}, &response)
	if err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	actionFor := func(id string) appwire.ProvisionResultAction {
		t.Helper()
		for _, result := range response.Results {
			if result.ID == id {
				return result.Action
			}
		}
		return ""
	}
	if got := actionFor("provider:custom"); got != appwire.ProvisionResultFailed {
		t.Errorf("provider action = %q, want failed; results = %+v", got, response.Results)
	}
	for _, id := range []string{"mcp:local", "skill:review", "command:hello"} {
		if got := actionFor(id); got != appwire.ProvisionResultAdded && got != appwire.ProvisionResultUnchanged {
			t.Errorf("%s action = %q, want the item applied; results = %+v", id, got, response.Results)
		}
	}
	if _, err := os.Stat(filepath.Join(configRoot, "mcp.json")); err != nil {
		t.Errorf("mcp.json not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(configRoot, "skills", "review", "SKILL.md")); err != nil {
		t.Errorf("skill not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(configRoot, "commands", "hello.md")); err != nil {
		t.Errorf("command not written: %v", err)
	}
}

// TestProvisionRemoteApplyConfigRejectsOversizedPayload pins the pre-write size
// bound: a payload above the limit is refused and nothing is written.
func TestProvisionRemote_ApplyConfigRejectsOversizedPayload(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	huge := strings.Repeat("x", 17<<20)
	var response appwire.HostProvisionApplyConfigResponse
	err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		Commands: []appwire.ProvisionCommandPayload{{Name: "huge", Content: huge}},
	}, &response)
	assertWireCode(t, err, appwire.CodeInvalidParams)
	if _, statErr := os.Stat(filepath.Join(cfg.LaunchConfigRoot, "commands", "huge.md")); statErr == nil {
		t.Fatal("oversized payload wrote its command file")
	}
}

// TestProvisionRemoteApplyConfigWithoutConfigRootNeverWritesCWD pins the
// guard for a hub that resolved no user config root: every requested mcp,
// skill, and command item reports failed, and none of them is written into
// the process working directory.
func TestProvisionRemote_ApplyConfigWithoutConfigRootNeverWritesCWD(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	remote := &hostProvisionRemote{}
	ctx := withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)
	response, err := remote.ApplyConfig(ctx, appwire.HostProvisionApplyConfigParams{
		MCPServers: []appwire.ProvisionMCPServerPayload{
			{Name: "local", RawJSON: json.RawMessage(`{"command":"run"}`)},
		},
		Skills: []appwire.ProvisionSkillPayload{
			{Name: "review", Files: []appwire.ProvisionSkillFile{
				{RelPath: "SKILL.md", ContentBase64: "c2tpbGwgYm9keQo="},
			}},
		},
		Commands: []appwire.ProvisionCommandPayload{
			{Name: "hello", Content: "command body\n"},
		},
	})
	if err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	actionFor := func(id string) appwire.ProvisionResultAction {
		t.Helper()
		for _, result := range response.Results {
			if result.ID == id {
				return result.Action
			}
		}
		return ""
	}
	for _, id := range []string{"mcp:local", "skill:review", "command:hello"} {
		if got := actionFor(id); got != appwire.ProvisionResultFailed {
			t.Errorf("%s action = %q, want failed; results = %+v", id, got, response.Results)
		}
	}
	for _, rel := range []string{"mcp.json", "skills", "commands"} {
		if _, statErr := os.Stat(filepath.Join(cwd, rel)); !os.IsNotExist(statErr) {
			t.Errorf("%s exists in the working directory after an apply with no config root (stat err %v)", rel, statErr)
		}
	}
}

// TestProvisionRemoteHostProvisionFeatureFollowsRegistry pins the advertised
// feature on the same condition as the handlers: a hub that builds no
// registry serves no provisioning surface and must not advertise one.
func TestProvisionRemote_HostProvisionFeatureFollowsRegistry(t *testing.T) {
	without, _ := startHubRPCTestServer(t, hubcore.WebConfig{
		HubStateRoot: t.TempDir(),
		PluginRoot:   t.TempDir(),
		CredsStore:   newTestCredentialsStore(t),
	})
	defer without.Close()
	withoutClient := dialHubRPC(t, without)
	t.Cleanup(func() { _ = withoutClient.Close() })
	mustInitializeHubClient(t, withoutClient)
	if withoutClient.Features().HostProvisionV1 {
		t.Error("HostProvisionV1 advertised by a hub built with no registry")
	}

	cfg, _ := provisionTestConfig(t, nil)
	with, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer with.Close()
	withClient := dialHubRPC(t, with)
	t.Cleanup(func() { _ = withClient.Close() })
	mustInitializeHubClient(t, withClient)
	if !withClient.Features().HostProvisionV1 {
		t.Error("HostProvisionV1 not advertised by a hub built with a registry")
	}
}

// TestProvisionRemote_ApplyConfigRollsBackUnloadableProviders pins the
// transactional provider apply: a merged layer that parses but cannot load
// restores the prior providers.toml, so the host is not locked out of the
// corrective edit, and an independent command category still applies.
func TestProvisionRemote_ApplyConfigRollsBackUnloadableProviders(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	// The host's file is hand-edited and lives in a dotfiles repository: the
	// rollback has to put back the exact bytes, the owner's custom mode, and
	// the link itself, not a re-marshaled copy that drops comments and modes.
	dotfiles := filepath.Join(t.TempDir(), "dotfiles")
	if err := os.MkdirAll(dotfiles, 0o700); err != nil {
		t.Fatalf("mkdir dotfiles: %v", err)
	}
	original := []byte(`# hand-edited comment
schema = 2
default = "personal"

# why personal exists
[providers.personal]
base = "openai"
api_key = "sk-authored-secret"
`)
	target := filepath.Join(dotfiles, "providers.toml")
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatalf("write dotfiles providers.toml: %v", err)
	}
	if err := os.Remove(cfg.ProvidersConfigPath); err != nil {
		t.Fatalf("remove seeded providers.toml: %v", err)
	}
	if err := os.Symlink(target, cfg.ProvidersConfigPath); err != nil {
		t.Fatalf("symlink providers.toml: %v", err)
	}
	if err := cfg.Registry.Reload(); err != nil {
		t.Fatalf("reload registry over the symlinked config: %v", err)
	}
	linkTarget, err := os.Readlink(cfg.ProvidersConfigPath)
	if err != nil {
		t.Fatalf("read providers.toml link: %v", err)
	}
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	incoming := `schema = 2
default = "missing-provider"

[providers.custom]
base = "openai"
api_key_env = ["CUSTOM_KEY"]
`
	var response appwire.HostProvisionApplyConfigResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		ProvidersTOML:    incoming,
		OverwriteDefault: true,
		Commands: []appwire.ProvisionCommandPayload{
			{Name: "independent", Content: "command body\n"},
		},
	}, &response); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	if got := provisionActionFor(response.Results, "provider:custom"); got != appwire.ProvisionResultFailed {
		t.Errorf("provider action = %q, want failed; results = %+v", got, response.Results)
	}
	if got := provisionActionFor(response.Results, "provider-default"); got != appwire.ProvisionResultFailed {
		t.Errorf("default action = %q, want failed; results = %+v", got, response.Results)
	}
	if got := provisionActionFor(response.Results, "command:independent"); got != appwire.ProvisionResultAdded {
		t.Errorf("command action = %q, want added despite the provider refusal; results = %+v", got, response.Results)
	}

	restored, err := os.ReadFile(cfg.ProvidersConfigPath)
	if err != nil {
		t.Fatalf("read restored providers.toml: %v", err)
	}
	if !bytes.Equal(restored, original) {
		t.Errorf("providers.toml bytes changed across the rejected apply:\n got %q\nwant %q", restored, original)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat dotfiles providers.toml: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("dotfiles providers.toml mode = %#o, want the owner's 0o600", got)
	}
	linkInfo, err := os.Lstat(cfg.ProvidersConfigPath)
	if err != nil {
		t.Fatalf("lstat providers.toml: %v", err)
	}
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Errorf("providers.toml is no longer a symlink after the rejected apply: mode %v", linkInfo.Mode())
	}
	if got, err := os.Readlink(cfg.ProvidersConfigPath); err != nil || got != linkTarget {
		t.Errorf("providers.toml link target = %q (err %v), want %q", got, err, linkTarget)
	}

	var inspect appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspect); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inspect.ProvidersWritesRefused {
		t.Errorf("providers writes refused after the rolled-back apply; diagnostics = %v", inspect.ProvidersDiagnostics)
	}
	if inspect.ProvidersDefault != "personal" {
		t.Errorf("providers default = %q, want the prior authored default", inspect.ProvidersDefault)
	}

	var followUp appwire.HostProvisionApplyConfigResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		ProvidersTOML: `[providers.followup]
base = "openai"
api_key_env = ["FOLLOWUP_KEY"]
`,
	}, &followUp); err != nil {
		t.Fatalf("follow-up applyConfig: %v", err)
	}
	if got := provisionActionFor(followUp.Results, "provider:followup"); got != appwire.ProvisionResultAdded {
		t.Errorf("follow-up provider action = %q, want added; results = %+v", got, followUp.Results)
	}
}

// TestProvisionRemote_ApplyConfigRollbackRestoresAbsentProvidersToml pins the
// other rollback arm: a host with no providers.toml at all must still have
// none after a rejected apply, not the merged layer it could not load.
func TestProvisionRemote_ApplyConfigRollbackRestoresAbsentProvidersToml(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	if err := os.Remove(cfg.ProvidersConfigPath); err != nil {
		t.Fatalf("remove seeded providers.toml: %v", err)
	}
	if err := cfg.Registry.Reload(); err != nil {
		t.Fatalf("reload registry with no providers.toml: %v", err)
	}
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	var response appwire.HostProvisionApplyConfigResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		ProvidersTOML: `schema = 2
default = "missing-provider"

[providers.custom]
base = "openai"
api_key_env = ["CUSTOM_KEY"]
`,
		OverwriteDefault: true,
	}, &response); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	if got := provisionActionFor(response.Results, "provider:custom"); got != appwire.ProvisionResultFailed {
		t.Errorf("provider action = %q, want failed; results = %+v", got, response.Results)
	}
	if _, err := os.Lstat(cfg.ProvidersConfigPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("providers.toml survived a rejected apply on a host that had none: lstat err = %v", err)
	}
}

// TestProvisionRemote_ApplyConfigRollbackRestoresDanglingProvidersSymlink pins
// the rollback arm for a dotfiles link whose target does not exist yet: the
// rejected apply must put the link back, pointing at the same target, rather
// than leave the merged layer where the managed copy belongs.
func TestProvisionRemote_ApplyConfigRollbackRestoresDanglingProvidersSymlink(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	dotfiles := filepath.Join(t.TempDir(), "dotfiles")
	if err := os.MkdirAll(dotfiles, 0o700); err != nil {
		t.Fatalf("mkdir dotfiles: %v", err)
	}
	target := filepath.Join(dotfiles, "providers.toml")
	if err := os.Remove(cfg.ProvidersConfigPath); err != nil {
		t.Fatalf("remove seeded providers.toml: %v", err)
	}
	if err := os.Symlink(target, cfg.ProvidersConfigPath); err != nil {
		t.Fatalf("symlink providers.toml: %v", err)
	}
	if err := cfg.Registry.Reload(); err != nil {
		t.Fatalf("reload registry over the dangling link: %v", err)
	}
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	var response appwire.HostProvisionApplyConfigResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		ProvidersTOML: `schema = 2
default = "missing-provider"

[providers.custom]
base = "openai"
api_key_env = ["CUSTOM_KEY"]
`,
		OverwriteDefault: true,
	}, &response); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	if got := provisionActionFor(response.Results, "provider:custom"); got != appwire.ProvisionResultFailed {
		t.Errorf("provider action = %q, want failed; results = %+v", got, response.Results)
	}

	info, err := os.Lstat(cfg.ProvidersConfigPath)
	if err != nil {
		t.Fatalf("providers.toml link destroyed by the rejected apply: lstat err = %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("providers.toml is no longer a symlink after the rejected apply: mode %v", info.Mode())
	}
	if got, err := os.Readlink(cfg.ProvidersConfigPath); err != nil || got != target {
		t.Errorf("providers.toml link target = %q (err %v), want %q", got, err, target)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the rejected apply created the dotfiles target: lstat err = %v", err)
	}

	var inspect appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspect); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inspect.ProvidersWritesRefused {
		t.Errorf("providers writes refused after the rolled-back apply; diagnostics = %v", inspect.ProvidersDiagnostics)
	}
}

// TestProvisionRemote_LaunchEnvXDGConfigHomeRoutesUserFiles pins the root
// Inspect and ApplyConfig use for user files: a global launch.toml whose env
// overlay moves XDG_CONFIG_HOME for launched sessions moves the inventory and
// the writes to that same evener config root, while launch.toml itself stays
// under the hub's own config root.
func TestProvisionRemote_LaunchEnvXDGConfigHomeRoutesUserFiles(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	hubRoot := cfg.LaunchConfigRoot
	for _, rel := range []string{"mcp.json", "skills", "commands"} {
		if err := os.RemoveAll(filepath.Join(hubRoot, rel)); err != nil {
			t.Fatalf("remove fixture %s: %v", rel, err)
		}
	}
	altXDG := filepath.Join(t.TempDir(), "xdg")
	altRoot := filepath.Join(altXDG, "evener")
	writeAlt := func(rel, content string) {
		t.Helper()
		path := filepath.Join(altRoot, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	const commandBody = "alt command body\n"
	writeAlt("mcp.json", `{"mcpServers":{"alt":{"command":"alt-cmd"}}}`)
	writeAlt(filepath.Join("skills", "existing", "SKILL.md"), "alt skill body\n")
	writeAlt(filepath.Join("commands", "existing.md"), commandBody)
	launchTOML := "model = \"gpt-x\"\n\n[env]\nXDG_CONFIG_HOME = '" + altXDG + "'\n"
	if err := os.WriteFile(filepath.Join(hubRoot, "launch.toml"), []byte(launchTOML), 0o600); err != nil {
		t.Fatalf("write launch.toml: %v", err)
	}
	wantMCPDigest, err := hostprovision.CanonicalJSONDigest(json.RawMessage(`{"command":"alt-cmd"}`))
	if err != nil {
		t.Fatalf("canonical mcp digest: %v", err)
	}

	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()
	bridge := dialProvisionBridge(t, hub)

	var inspect appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspect); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inspect.LaunchGlobal == nil || inspect.LaunchGlobal.Model != "gpt-x" {
		t.Errorf("launch global = %+v, want the portable model default from the hub config root", inspect.LaunchGlobal)
	}
	if inspect.LaunchGlobal != nil {
		if _, ok := inspect.LaunchGlobal.Env["XDG_CONFIG_HOME"]; ok {
			t.Errorf("launch global env carries the host XDG_CONFIG_HOME selector; env = %v", inspect.LaunchGlobal.Env)
		}
	}
	if !inspect.ConfigRootAvailable {
		t.Error("config root reported unavailable for an absolute XDG_CONFIG_HOME override")
	}
	if len(inspect.MCPServers) != 1 || inspect.MCPServers[0].Name != "alt" || inspect.MCPServers[0].SHA256 != wantMCPDigest {
		t.Errorf("mcp rows = %+v, want the pre-seeded server from the launch env config root", inspect.MCPServers)
	}
	if len(inspect.Skills) != 1 || inspect.Skills[0].Name != "existing" || len(inspect.Skills[0].SHA256) != 64 {
		t.Errorf("skill rows = %+v, want the pre-seeded skill from the launch env config root", inspect.Skills)
	}
	if len(inspect.Commands) != 1 || inspect.Commands[0].Name != "existing" || inspect.Commands[0].SHA256 != hostprovision.SHA256Hex([]byte(commandBody)) {
		t.Errorf("command rows = %+v, want the pre-seeded command from the launch env config root", inspect.Commands)
	}

	var response appwire.HostProvisionApplyConfigResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		MCPServers: []appwire.ProvisionMCPServerPayload{
			{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)},
		},
		Skills: []appwire.ProvisionSkillPayload{
			{Name: "added-skill", Files: []appwire.ProvisionSkillFile{
				{RelPath: "SKILL.md", ContentBase64: "c2tpbGwgYm9keQo="},
			}},
		},
		Commands: []appwire.ProvisionCommandPayload{
			{Name: "added-command", Content: "added command body\n"},
		},
	}, &response); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	for _, id := range []string{"mcp:added", "skill:added-skill", "command:added-command"} {
		if got := provisionActionFor(response.Results, id); got != appwire.ProvisionResultAdded {
			t.Errorf("%s action = %q, want added; results = %+v", id, got, response.Results)
		}
	}
	for _, rel := range []string{
		"mcp.json",
		filepath.Join("skills", "added-skill", "SKILL.md"),
		filepath.Join("commands", "added-command.md"),
	} {
		if _, err := os.Stat(filepath.Join(altRoot, rel)); err != nil {
			t.Errorf("applied file %s is missing under the launch env config root: %v", rel, err)
		}
	}
	for _, rel := range []string{"mcp.json", "skills", "commands"} {
		if _, err := os.Lstat(filepath.Join(hubRoot, rel)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists under the hub config root, want user files routed through launch.toml's env", rel)
		}
	}

	var after appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &after); err != nil {
		t.Fatalf("inspect after apply: %v", err)
	}
	names := func(rows []appwire.ProvisionDigestEntry) []string {
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			out = append(out, row.Name)
		}
		return out
	}
	if got := strings.Join(names(after.MCPServers), ","); got != "added,alt" {
		t.Errorf("mcp names after apply = %q, want the applied and pre-seeded servers", got)
	}
	if got := strings.Join(names(after.Skills), ","); got != "added-skill,existing" {
		t.Errorf("skill names after apply = %q, want the applied and pre-seeded skills", got)
	}
	if got := strings.Join(names(after.Commands), ","); got != "added-command,existing" {
		t.Errorf("command names after apply = %q, want the applied and pre-seeded commands", got)
	}

	// A relative base is not a root any session can resolve: nothing may be
	// read from it and nothing may be written through it into the CWD.
	t.Run("relative XDG_CONFIG_HOME", func(t *testing.T) {
		relCfg, _ := provisionTestConfig(t, nil)
		relRoot := relCfg.LaunchConfigRoot
		for _, rel := range []string{"mcp.json", "skills", "commands"} {
			if err := os.RemoveAll(filepath.Join(relRoot, rel)); err != nil {
				t.Fatalf("remove fixture %s: %v", rel, err)
			}
		}
		relLaunch := "model = \"gpt-x\"\n\n[env]\nXDG_CONFIG_HOME = 'relative/xdg'\n"
		if err := os.WriteFile(filepath.Join(relRoot, "launch.toml"), []byte(relLaunch), 0o600); err != nil {
			t.Fatalf("write launch.toml: %v", err)
		}
		relHub, _ := newHubRPCTestServerWithWeb(t, relCfg)
		defer relHub.Close()
		relBridge := dialProvisionBridge(t, relHub)

		var relInspect appwire.HostProvisionInspectResponse
		if err := relBridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &relInspect); err != nil {
			t.Fatalf("inspect: %v", err)
		}
		if relInspect.ConfigRootAvailable {
			t.Error("config root reported available for a relative XDG_CONFIG_HOME override")
		}
		if len(relInspect.MCPServers) != 0 || len(relInspect.Skills) != 0 || len(relInspect.Commands) != 0 {
			t.Errorf("user files read from a relative config root: mcp %v, skills %v, commands %v",
				relInspect.MCPServers, relInspect.Skills, relInspect.Commands)
		}

		var relResponse appwire.HostProvisionApplyConfigResponse
		if err := relBridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
			MCPServers: []appwire.ProvisionMCPServerPayload{
				{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)},
			},
			Commands: []appwire.ProvisionCommandPayload{
				{Name: "added-command", Content: "added command body\n"},
			},
		}, &relResponse); err != nil {
			t.Fatalf("applyConfig: %v", err)
		}
		for _, id := range []string{"mcp:added", "command:added-command"} {
			if got := provisionActionFor(relResponse.Results, id); got != appwire.ProvisionResultFailed {
				t.Errorf("%s action = %q, want failed under an unresolvable config root; results = %+v", id, got, relResponse.Results)
			}
		}
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatalf("getwd: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(cwd, "relative")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("applyConfig created %q in the working directory", filepath.Join(cwd, "relative"))
		}
		if _, err := os.Lstat(filepath.Join(relRoot, "mcp.json")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("applyConfig wrote mcp.json under the hub config root")
		}
	})
}

// provisionActionFor returns one apply item's action.
func provisionActionFor(results []appwire.ProvisionItemResult, id string) appwire.ProvisionResultAction {
	for _, result := range results {
		if result.ID == id {
			return result.Action
		}
	}
	return ""
}

// TestProvisionRemoteApplyConfigNullMCPDocumentKeepsOtherCategories pins the
// JSON null document accepted by the MCP reader: an apply that merges an MCP
// server into a null top-level document also applies skills and commands.
func TestProvisionRemoteApplyConfigNullMCPDocumentKeepsOtherCategories(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "mcp.json"), []byte("null"), 0o600); err != nil {
		t.Fatalf("write null mcp.json: %v", err)
	}
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	var response appwire.HostProvisionApplyConfigResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		MCPServers: []appwire.ProvisionMCPServerPayload{
			{Name: "added", RawJSON: json.RawMessage(`{"command":"added-cmd"}`)},
		},
		Skills: []appwire.ProvisionSkillPayload{
			{Name: "added-skill", Files: []appwire.ProvisionSkillFile{
				{RelPath: "SKILL.md", ContentBase64: "c2tpbGwgYm9keQo="},
			}},
		},
		Commands: []appwire.ProvisionCommandPayload{
			{Name: "added-command", Content: "command body\n"},
		},
	}, &response); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	actionFor := func(id string) appwire.ProvisionResultAction {
		t.Helper()
		for _, result := range response.Results {
			if result.ID == id {
				return result.Action
			}
		}
		return ""
	}
	for _, id := range []string{"mcp:added", "skill:added-skill", "command:added-command"} {
		if got := actionFor(id); got != appwire.ProvisionResultAdded {
			t.Errorf("%s action = %q, want added; results = %+v", id, got, response.Results)
		}
	}
	data, err := os.ReadFile(filepath.Join(cfg.LaunchConfigRoot, "mcp.json"))
	if err != nil {
		t.Fatalf("read mcp.json: %v", err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("merged mcp.json is not a JSON object: %v", err)
	}
	var servers map[string]struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(document["mcpServers"], &servers); err != nil {
		t.Fatalf("merged mcpServers is not valid JSON: %v", err)
	}
	if servers["added"].Command != "added-cmd" {
		t.Errorf("merged mcpServers = %+v, want the added server", servers)
	}
}

// TestProvisionRemote_ApplyConfigProtectsKeylessImplicitInstance pins the
// conflict detection for an optional-bearer implicit instance resolved from
// OPENAI_COMPATIBLE_BASE_URL: an authored entry without overwrite is skipped,
// and the same provider is added when the base URL is unset.
func TestProvisionRemote_ApplyConfigProtectsKeylessImplicitInstance(t *testing.T) {
	const incoming = `schema = 2

[providers.openai-compatible]
base = "openai-compatible"
base_url = "https://authored.example/v1"
api_key_env = ["AUTHORED_KEY"]
`
	apply := func(t *testing.T, env map[string]string, overwrite bool) appwire.ProvisionResultAction {
		t.Helper()
		cfg, _ := provisionTestConfig(t, env)
		hub, _ := newHubRPCTestServerWithWeb(t, cfg)
		defer hub.Close()
		bridge := dialProvisionBridge(t, hub)
		var response appwire.HostProvisionApplyConfigResponse
		if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
			ProvidersTOML:      incoming,
			ProvidersOverwrite: map[string]bool{"openai-compatible": overwrite},
		}, &response); err != nil {
			t.Fatalf("applyConfig: %v", err)
		}
		for _, result := range response.Results {
			if result.ID == "provider:openai-compatible" {
				return result.Action
			}
		}
		t.Fatalf("no result for openai-compatible; results = %+v", response.Results)
		return ""
	}

	keyless := map[string]string{"OPENAI_COMPATIBLE_BASE_URL": "https://local.example/v1"}
	if got := apply(t, keyless, false); got != appwire.ProvisionResultSkipped {
		t.Errorf("keyless implicit action = %q, want skipped without overwrite", got)
	}
	if got := apply(t, keyless, true); got != appwire.ProvisionResultAdded {
		t.Errorf("keyless implicit overwrite action = %q, want added", got)
	}
	if got := apply(t, nil, false); got != appwire.ProvisionResultAdded {
		t.Errorf("absent base URL action = %q, want added without overwrite", got)
	}
}

// TestProvisionRemote_NoUserLayerRefusesProvidersButAppliesUserFiles pins the
// EVENER_PROVIDERS_CONFIG="" shape: Inspect advertises the refused provider
// layer while still reporting live implicit instances, and ApplyConfig fails
// only the provider rows.
func TestProvisionRemote_NoUserLayerRefusesProvidersButAppliesUserFiles(t *testing.T) {
	dir := t.TempDir()
	configRoot := filepath.Join(dir, "config")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatalf("mkdir config root: %v", err)
	}
	credsStore := newTestCredentialsStore(t)
	hub, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{
		Past:     hubcore.NewPastIndex(""),
		Registry: newTestRegistry(t, dir, "", credsStore, map[string]string{"OPENAI_COMPATIBLE_BASE_URL": "https://local.example/v1"}),
		// EVENER_PROVIDERS_CONFIG present and empty: no user layer at all.
		ProvidersConfigPath: "",
		NoUserLayer:         true,
		HubStateRoot:        dir,
		LaunchConfigRoot:    configRoot,
		CredsStore:          credsStore,
	})
	defer hub.Close()

	bridge := dialProvisionBridge(t, hub)
	var inspect appwire.HostProvisionInspectResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspect); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !inspect.ProvidersWritesRefused {
		t.Error("providers writes not refused with no user layer")
	}
	found := false
	for _, summary := range inspect.Auth {
		if summary.Instance == "openai-compatible" {
			found = true
		}
	}
	if !found {
		t.Errorf("inspect auth summaries = %+v, want the live implicit instance", inspect.Auth)
	}

	var response appwire.HostProvisionApplyConfigResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{
		ProvidersTOML: `[providers.custom]
base = "openai"
api_key_env = ["CUSTOM_KEY"]
`,
		Commands: []appwire.ProvisionCommandPayload{
			{Name: "no-layer", Content: "command body\n"},
		},
	}, &response); err != nil {
		t.Fatalf("applyConfig: %v", err)
	}
	actionFor := func(id string) appwire.ProvisionResultAction {
		t.Helper()
		for _, result := range response.Results {
			if result.ID == id {
				return result.Action
			}
		}
		return ""
	}
	if got := actionFor("provider:custom"); got != appwire.ProvisionResultFailed {
		t.Errorf("provider action = %q, want failed with no user layer; results = %+v", got, response.Results)
	}
	if got := actionFor("command:no-layer"); got != appwire.ProvisionResultAdded {
		t.Errorf("command action = %q, want added despite the disabled provider layer; results = %+v", got, response.Results)
	}
}
