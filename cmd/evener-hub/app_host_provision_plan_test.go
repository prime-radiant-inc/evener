package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/llm/registry"
)

// The local fixtures seed these values so a plan response can be scanned for
// every one of them: no secret the controller holds may reach the wire.
const (
	planAPIKeySecret     = "sk-lunaroute-secret"
	planProvidersSecret  = "sk-providers-literal-secret"
	planCredentialSecret = "refresh-token-sentinel"
	planMCPEnvSecret     = "mcp-env-secret"
)

const planProvidersTOML = `schema = 2
default = "lunaroute"

[providers.lunaroute]
base = "openai"

[providers.vertex-arc]
base = "google-vertex"

[providers.claude]
base = "anthropic"

[providers.local-llm]
base = "openai"

[providers.oai-jrv]
base = "openai-codex"

[providers.shadowed-key]
base = "openai"
api_key = "` + planProvidersSecret + `"
`

const planCredentialJSON = `{"type":"authorized_user","client_id":"client-id","client_secret":"client-secret","refresh_token":"` + planCredentialSecret + `","token_uri":"https://oauth2.googleapis.com/token"}`

const planLaunchTOML = `model = "gpt-x"
sandbox = "none"
skills_dirs = ["/host/skills"]
plugin_dirs = ["/host/plugins"]
mcp_configs = ["/host/mcp.json"]
system_prompt_file = "/host/prompt.md"
env = { EDITOR = "vim" }
`

// provisionPlanFixture is the controller half of a plan call: real
// controllers over a temp config root, wired to one scripted remote hub.
type provisionPlanFixture struct {
	provisioner *hubHostProvisioner
	calls       func() []hostAdminCall
	creds       *credentials.Store
	configRoot  string
	manager     *hubHostManager
	hostEntry   hostreg.Host
	store       *hostops.Store
	storePath   string
}

type provisionPlanOption func(*hubcore.WebConfig, *provisionPlanFixture)

func newProvisionPlanFixture(t *testing.T, online bool, inspect appwire.HostProvisionInspectResponse) *provisionPlanFixture {
	t.Helper()
	client, calls, _ := newScriptedAdminClient(t, func(method string, _ json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerHostProvisionInspect:
			return hostAdminReply{result: inspect}
		case appwire.MethodEvenerLaunchGetLayer:
			return hostAdminReply{result: appwire.LaunchConfigLayer{}}
		case appwire.MethodEvenerInstanceList:
			return hostAdminReply{result: appwire.InstanceListResponse{}}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	})
	return newProvisionPlanFixtureWithRemote(t, online, client, calls, nil)
}

func newProvisionPlanFixtureWithRemote(
	t *testing.T,
	online bool,
	client *appwire.Client,
	calls func() []hostAdminCall,
	handshake func(string, *appwire.Client) (appwire.InitializeResponse, bool),
	options ...provisionPlanOption,
) *provisionPlanFixture {
	t.Helper()
	source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return online })
	sources := appsource.NewRegistry()
	sources.Add(source)
	hosts, err := hostreg.New([]hostreg.Host{{
		Name: "m4", SSH: "m4.example", Generation: 7, IncarnationID: "inc-7",
	}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	cfg := hubcore.WebConfig{
		RemoteHostClientIfAttached: func(host string) (*appwire.Client, bool) {
			if !online || host != "m4" {
				return nil, false
			}
			return client, true
		},
		RemoteHostHandshake: handshake,
	}
	fixture := &provisionPlanFixture{}
	for _, option := range options {
		option(&cfg, fixture)
	}
	manager := newHubHostManager(sources, nil, cfg, "", hosts, nil)
	admin := newHubHostAdminController(newRecordingBroadcaster(), hosts, sources)

	dir := t.TempDir()
	configRoot := filepath.Join(dir, "config")
	tomlPath := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(tomlPath, []byte(planProvidersTOML), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
	writePlanFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(configRoot, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	writePlanFile("launch.toml", planLaunchTOML)
	writePlanFile("mcp.json", `{"mcpServers":{"local":{"command":"run","env":{"TOKEN":"`+planMCPEnvSecret+`"}}}}`)
	writePlanFile(filepath.Join("skills", "review", "SKILL.md"), "skill body\n")
	writePlanFile(filepath.Join("commands", "hello.md"), "command body\n")
	writePlanFile(agent.UserDocFile, "local agents doc\n")

	if err := authopenai.SaveAuth(dir, "oai-jrv", makeOAuthRecord("oai-jrv", "oai@example.com")); err != nil {
		t.Fatalf("seed OAuth record: %v", err)
	}
	auth := newTestAuthController(t, dir, dir, tomlPath)
	creds, credsErr := auth.credentialStore()
	if credsErr != nil || creds == nil {
		t.Fatalf("credential store = %v, %v", creds, credsErr)
	}
	for k, v := range map[string]string{
		"lunaroute":   planAPIKeySecret,
		"vertex-arc":  planCredentialJSON,
		"broken-json": `{"type":`,
	} {
		if err := creds.Set(k, v); err != nil {
			t.Fatalf("seed cred %s: %v", k, err)
		}
	}
	instances := &hubInstancesController{reg: auth.reg, providersConfigPath: tomlPath, auth: auth}

	pluginRoot := filepath.Join(dir, "plugins")
	if err := os.MkdirAll(pluginRoot, 0o700); err != nil {
		t.Fatalf("mkdir plugin root: %v", err)
	}
	seedPlanPlugins(t, pluginRoot)
	pluginsController := &hubPluginsController{mgr: plugins.NewManager(pluginRoot), launchConfigRoot: configRoot}

	fixture.provisioner = &hubHostProvisioner{
		hosts:      manager,
		admin:      admin,
		instances:  instances,
		plugins:    pluginsController,
		agentsDoc:  newAgentsDocStore(agentsDocPath(configRoot)),
		creds:      creds,
		configRoot: configRoot,
		userRoot:   configRoot,
	}
	fixture.calls = calls
	fixture.creds = creds
	fixture.configRoot = configRoot
	fixture.manager = manager
	fixture.hostEntry = hosts.All()[0]
	return fixture
}

func seedPlanPlugins(t *testing.T, pluginRoot string) {
	t.Helper()
	marketplaces := map[string]any{
		"m":     map[string]any{"source": map[string]any{"source": "github", "repo": "owner/repo"}, "installLocation": filepath.Join(pluginRoot, "marketplaces", "m")},
		"u":     map[string]any{"source": map[string]any{"source": "github", "repo": "owner/unchanged"}, "installLocation": filepath.Join(pluginRoot, "marketplaces", "u")},
		"local": map[string]any{"source": map[string]any{"source": "directory", "path": filepath.Join(pluginRoot, "in-place")}, "installLocation": filepath.Join(pluginRoot, "in-place")},
	}
	body, err := json.Marshal(marketplaces)
	if err != nil {
		t.Fatalf("encode marketplaces: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "known_marketplaces.json"), body, 0o600); err != nil {
		t.Fatalf("write known_marketplaces.json: %v", err)
	}
	reg := `{"version":2,"plugins":{"p@m":[{"installPath":"` + filepath.Join(pluginRoot, "plugins", "p") + `","version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"github","repo":"owner/repo"}}],"q@u":[{"installPath":"` + filepath.Join(pluginRoot, "plugins", "q") + `","version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"github","repo":"owner/unchanged"}}],"r@local":[{"installPath":"` + filepath.Join(pluginRoot, "plugins", "r") + `","version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"directory","path":"` + filepath.Join(pluginRoot, "in-place") + `"}}]}}`
	if err := os.WriteFile(filepath.Join(pluginRoot, "installed_plugins.json"), []byte(reg), 0o600); err != nil {
		t.Fatalf("write installed_plugins.json: %v", err)
	}
}

func freshPlanInspect() appwire.HostProvisionInspectResponse {
	return appwire.HostProvisionInspectResponse{
		ConfigRootAvailable: true,
		Providers:           []appwire.ProvisionProviderDigest{},
		Auth:                []appwire.ProvisionAuthSummary{},
		Marketplaces:        []appwire.MarketplaceEntry{},
		Plugins:             []appwire.PluginEntry{},
		LaunchGlobal:        &appwire.LaunchConfigLayer{},
		MCPServers:          []appwire.ProvisionDigestEntry{},
		Skills:              []appwire.ProvisionDigestEntry{},
		Commands:            []appwire.ProvisionDigestEntry{},
	}
}

func mustPlan(t *testing.T, fixture *provisionPlanFixture) appwire.HostProvisionPlanResponse {
	t.Helper()
	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return resp
}

func planItemsByID(items []appwire.ProvisionPlanItem) map[string]appwire.ProvisionPlanItem {
	out := make(map[string]appwire.ProvisionPlanItem, len(items))
	for _, item := range items {
		out[item.ID] = item
	}
	return out
}

func wantPlanItem(t *testing.T, items map[string]appwire.ProvisionPlanItem, id string) appwire.ProvisionPlanItem {
	t.Helper()
	item, ok := items[id]
	if !ok {
		ids := make([]string, 0, len(items))
		for key := range items {
			ids = append(ids, key)
		}
		slices.Sort(ids)
		t.Fatalf("plan has no item %q; got %v", id, ids)
	}
	return item
}

func assertPlanSelectedAdd(t *testing.T, items map[string]appwire.ProvisionPlanItem, ids ...string) {
	t.Helper()
	for _, id := range ids {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanAdd || !item.DefaultSelected || !item.CanSelect {
			t.Fatalf("%s = %+v, want selected add", id, item)
		}
	}
}

func assertPlanSkip(t *testing.T, items map[string]appwire.ProvisionPlanItem, ids ...string) {
	t.Helper()
	for _, id := range ids {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect || item.DefaultSelected {
			t.Fatalf("%s = %+v, want unselectable skip", id, item)
		}
	}
}

func assertPlanConflict(t *testing.T, items map[string]appwire.ProvisionPlanItem, ids ...string) {
	t.Helper()
	for _, id := range ids {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanConflict || !item.CanSelect || !item.CanOverwrite || item.DefaultOverwrite || item.DefaultSelected {
			t.Fatalf("%s = %+v, want opt-in overwrite conflict", id, item)
		}
	}
}

func assertPlanUnchanged(t *testing.T, items map[string]appwire.ProvisionPlanItem, ids ...string) {
	t.Helper()
	for _, id := range ids {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanUnchanged || item.CanSelect {
			t.Fatalf("%s = %+v, want unchanged", id, item)
		}
	}
}

func assertPlanJSONNoSecrets(t *testing.T, resp appwire.HostProvisionPlanResponse, secrets map[string]string) {
	t.Helper()
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	assertNoSecrets(t, "plan response", string(raw), secrets)
}

func handshakeWithProvision(version string, provision bool) func(string, *appwire.Client) (appwire.InitializeResponse, bool) {
	return func(string, *appwire.Client) (appwire.InitializeResponse, bool) {
		return appwire.InitializeResponse{
			ServerInfo: appwire.ServerInfo{Version: version},
			Features:   appwire.FeatureSet{HostProvisionV1: provision},
		}, true
	}
}

func authorPlanProvidersTOML(t *testing.T, fixture *provisionPlanFixture, body string) {
	t.Helper()
	if err := os.WriteFile(fixture.provisioner.instances.providersConfigPath, []byte(body), 0o600); err != nil {
		t.Fatalf("author providers.toml: %v", err)
	}
	if err := fixture.provisioner.instances.reg.Reload(); err != nil {
		t.Fatalf("reload providers.toml: %v", err)
	}
}

func provisionPlanRealHub(t *testing.T, cfg hubcore.WebConfig) *appwire.Client {
	t.Helper()
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(hub.Close)
	return dialProvisionBridge(t, hub)
}

func nonInitMethods(calls []hostAdminCall) []string {
	var out []string
	for _, call := range calls {
		if call.method != appwire.MethodInitialize {
			out = append(out, call.method)
		}
	}
	return out
}

func TestProvisionPlan_UnattachedAndAdmissionRefusals(t *testing.T) {
	t.Run("offline host returns identity without dialing", func(t *testing.T) {
		fixture := newProvisionPlanFixture(t, false, freshPlanInspect())
		resp := mustPlan(t, fixture)
		if resp.Attached || resp.Host != "m4" || resp.Generation != 7 || resp.IncarnationID != "inc-7" || len(resp.Items) != 0 {
			t.Fatalf("offline plan = %+v, want unattached m4(7, inc-7) with no items", resp)
		}
		if got := nonInitMethods(fixture.calls()); len(got) != 0 {
			t.Fatalf("offline plan dialed host: %v", got)
		}
		if _, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "ghost"}); err == nil {
			t.Fatal("Plan(ghost) succeeded, want InvalidParams")
		} else {
			assertWireCode(t, err, appwire.CodeInvalidParams)
		}
	})

	t.Run("bridge origin refused before inspecting host", func(t *testing.T) {
		fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
		ctx := withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)
		if _, err := fixture.provisioner.Plan(ctx, appwire.HostProvisionPlanParams{Name: "m4"}); err == nil {
			t.Fatal("bridge-originated Plan accepted, want InvalidParams")
		} else {
			assertWireCode(t, err, appwire.CodeInvalidParams)
		}
		if got := nonInitMethods(fixture.calls()); len(got) != 0 {
			t.Fatalf("refused bridge-originated plan dialed host: %v", got)
		}
	})
}

func TestProvisionPlan_FreshHostDiffAndDependencyLinks(t *testing.T) {
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
	resp := mustPlan(t, fixture)
	if !resp.Attached || !resp.RemoteSupportsBundle {
		t.Fatalf("plan flags = attached %v, supports bundle %v; want both true", resp.Attached, resp.RemoteSupportsBundle)
	}
	items := planItemsByID(resp.Items)

	assertPlanSelectedAdd(t, items,
		"provider:lunaroute", "provider:vertex-arc", "provider-default",
		"cred:lunaroute", "marketplace:m", "plugin:p@m",
		"launch:model", "launch:sandbox", "launch:env",
		"mcp:local", "skill:review", "command:hello",
	)
	assertPlanSkip(t, items,
		"cred:broken-json", "marketplace:local",
		"launch:skills_dirs", "launch:plugin_dirs", "launch:mcp_configs", "launch:system_prompt_file",
	)

	for id, dep := range map[string]string{
		"provider-default": "provider:lunaroute",
		"cred:lunaroute":   "provider:lunaroute",
		"cred:vertex-arc":  "provider:vertex-arc",
		"cred:oai-jrv":     "provider:oai-jrv",
		"plugin:p@m":       "marketplace:m",
	} {
		if got := wantPlanItem(t, items, id).DependsOn; !slices.Contains(got, dep) {
			t.Fatalf("%s dependsOn = %v, want %s", id, got, dep)
		}
	}

	credJSON := wantPlanItem(t, items, "cred:vertex-arc")
	if credJSON.Action != appwire.ProvisionPlanAdd || credJSON.Kind != "credential-json" || credJSON.DefaultSelected || !credJSON.CanSelect {
		t.Fatalf("cred:vertex-arc = %+v, want opt-in credential-json add", credJSON)
	}
	oauth := wantPlanItem(t, items, "cred:oai-jrv")
	if oauth.Action != appwire.ProvisionPlanActionNeeded || oauth.CanSelect || oauth.InstanceName != "oai-jrv" {
		t.Fatalf("cred:oai-jrv = %+v, want unselectable action-needed for oai-jrv", oauth)
	}
	if wantPlanItem(t, items, "mcp:local").Advisory == "" {
		t.Fatal("mcp:local carries no stdio advisory")
	}

	assertPlanJSONNoSecrets(t, resp, map[string]string{
		"stored API key":     planAPIKeySecret,
		"providers.toml key": planProvidersSecret,
		"credential JSON":    planCredentialSecret,
		"mcp.json env value": planMCPEnvSecret,
	})
}

func TestProvisionPlan_ConflictsAndActiveImplicitProviders(t *testing.T) {
	inspect := freshPlanInspect()
	inspect.Providers = []appwire.ProvisionProviderDigest{{Name: "lunaroute", SHA256: strings.Repeat("a", 64)}}
	inspect.Auth = []appwire.ProvisionAuthSummary{
		{Instance: "claude", Implicit: true, AuthScheme: "api-key", ActiveSource: "env:ANTHROPIC_API_KEY"},
		{Instance: "local-llm", Implicit: true, AuthScheme: "optional-bearer", ActiveSource: "none"},
		{Instance: "lunaroute", ActiveSource: "store"},
	}
	inspect.AgentsDocExists = true
	inspect.AgentsDocSHA256 = hostprovision.SHA256Hex([]byte("remote agents doc\n"))
	inspect.MCPServers = []appwire.ProvisionDigestEntry{{Name: "local", SHA256: strings.Repeat("b", 64)}}
	inspect.Skills = []appwire.ProvisionDigestEntry{{Name: "review", SHA256: strings.Repeat("c", 64)}}
	fixture := newProvisionPlanFixture(t, true, inspect)

	items := planItemsByID(mustPlan(t, fixture).Items)
	assertPlanConflict(t, items,
		"provider:lunaroute", "provider:claude", "provider:local-llm",
		"cred:lunaroute", "agents-doc", "mcp:local", "skill:review",
	)
	if deps := wantPlanItem(t, items, "provider-default").DependsOn; len(deps) != 0 {
		t.Fatalf("provider-default dependsOn = %v, want none when host already defines default provider", deps)
	}
}

func TestProvisionPlan_StoredKeySkippedWhenIncomingProviderSetsInlineKey(t *testing.T) {
	const providersTOML = `schema = 2

[providers.inline-key]
base = "openai"
api_key = "` + planProvidersSecret + `"

[providers.auth-header-key]
base = "openai"
credential_headers = { Authorization = "` + planProvidersSecret + `" }

[providers.xapikey-key]
base = "anthropic"
auth = "header"
auth_header = "x-api-key"
credential_headers = { X-Api-Key = "` + planProvidersSecret + `" }

[providers.tenant-header-key]
base = "openai"
credential_headers = { X-Tenant-Secret = "tenant-val" }

[providers.env-key]
base = "openai"
api_key_env = ["ENV_KEY_SENTINEL"]
`
	for _, tc := range []struct {
		name   string
		reload bool
	}{{"from disk", false}, {"reloaded registry", true}} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
			if tc.reload {
				authorPlanProvidersTOML(t, fixture, providersTOML)
			} else if err := os.WriteFile(fixture.provisioner.instances.providersConfigPath, []byte(providersTOML), 0o600); err != nil {
				t.Fatalf("author providers.toml: %v", err)
			}
			for _, name := range []string{"inline-key", "auth-header-key", "xapikey-key", "tenant-header-key", "env-key"} {
				if err := fixture.creds.Set(name, planAPIKeySecret); err != nil {
					t.Fatalf("seed %s key: %v", name, err)
				}
			}
			items := planItemsByID(mustPlan(t, fixture).Items)
			assertPlanSkip(t, items, "cred:inline-key", "cred:auth-header-key", "cred:xapikey-key")
			for _, name := range []string{"tenant-header-key", "env-key"} {
				assertPlanSelectedAdd(t, items, "cred:"+name)
				if deps := wantPlanItem(t, items, "cred:"+name).DependsOn; !slices.Contains(deps, "provider:"+name) {
					t.Fatalf("cred:%s dependsOn = %v, want provider:%s", name, deps, name)
				}
			}
		})
	}
}

// TestProvisionPlan_UnsupportedRemoteRequiresUpgrade pins both ways a host
// predating HostProvisionV1 answers: missing handshake capability (never sends
// inspect) and CodeMethodNotFound on inspect. Both return RemoteSupportsBundle=false,
// an empty non-nil Items slice, and a warning, with zero legacy reads.
func TestProvisionPlan_UnsupportedRemoteRequiresUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name        string
		handshake   func(string, *appwire.Client) (appwire.InitializeResponse, bool)
		wantVersion string
		wantInspect bool
	}{
		{"handshake omits HostProvisionV1", handshakeWithProvision("0.9.0", false), "0.9.0", false},
		{"no handshake seam, inspect MethodNotFound", nil, "", true},
		{"advertised HostProvisionV1, inspect MethodNotFound", handshakeWithProvision("1.4.0", true), "1.4.0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, calls, _ := newScriptedAdminClient(t, func(method string, _ json.RawMessage) hostAdminReply {
				refusal := appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "method not found"}
				return hostAdminReply{wireErr: &refusal}
			})
			fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, tc.handshake)

			resp := mustPlan(t, fixture)
			if !resp.Attached || resp.RemoteSupportsBundle {
				t.Fatalf("plan flags = attached %v supportsBundle %v, want attached=true supportsBundle=false", resp.Attached, resp.RemoteSupportsBundle)
			}
			if resp.RemoteHubVersion != tc.wantVersion {
				t.Fatalf("RemoteHubVersion = %q, want %q", resp.RemoteHubVersion, tc.wantVersion)
			}
			if resp.Items == nil || len(resp.Items) != 0 {
				t.Fatalf("Items = %#v, want empty non-nil slice", resp.Items)
			}
			if len(resp.Warnings) == 0 {
				t.Fatal("unsupported host plan returned no upgrade warning")
			}
			gotCalls := nonInitMethods(fixture.calls())
			if tc.wantInspect {
				if !slices.Equal(gotCalls, []string{appwire.MethodEvenerHostProvisionInspect}) {
					t.Fatalf("calls = %v, want only [%s]", gotCalls, appwire.MethodEvenerHostProvisionInspect)
				}
			} else if len(gotCalls) != 0 {
				t.Fatalf("calls = %v, want zero RPCs when handshake omits HostProvisionV1", gotCalls)
			}
		})
	}
}

func TestProvisionPlan_InspectFailurePropagates(t *testing.T) {
	client, calls, _ := newScriptedAdminClient(t, func(method string, _ json.RawMessage) hostAdminReply {
		refusal := appwire.InvalidParams("inspect rejected the attached session")
		return hostAdminReply{wireErr: &refusal}
	})
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, handshakeWithProvision("1.4.0", true))

	if _, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"}); err == nil {
		t.Fatal("Plan succeeded through a failed inspect, want InvalidParams")
	} else {
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}
	if got := nonInitMethods(fixture.calls()); !slices.Equal(got, []string{appwire.MethodEvenerHostProvisionInspect}) {
		t.Fatalf("calls = %v, want only [%s]", got, appwire.MethodEvenerHostProvisionInspect)
	}
}

func TestProvisionPlan_CaseMatchingRules(t *testing.T) {
	t.Run("providers fold case", func(t *testing.T) {
		inspect := freshPlanInspect()
		inspect.Providers = []appwire.ProvisionProviderDigest{{Name: "LUNAROUTE", SHA256: strings.Repeat("a", 64)}}
		fixture := newProvisionPlanFixture(t, true, inspect)
		assertPlanConflict(t, planItemsByID(mustPlan(t, fixture).Items), "provider:lunaroute")
	})

	t.Run("marketplaces and plugins match case-sensitively", func(t *testing.T) {
		inspect := freshPlanInspect()
		inspect.Marketplaces = []appwire.MarketplaceEntry{{Name: "M", Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/repo"}}}
		inspect.Plugins = []appwire.PluginEntry{{Plugin: "p", Marketplace: "M", Enabled: true}}
		fixture := newProvisionPlanFixture(t, true, inspect)
		items := planItemsByID(mustPlan(t, fixture).Items)
		assertPlanSelectedAdd(t, items, "marketplace:m", "plugin:p@m")
		if deps := wantPlanItem(t, items, "plugin:p@m").DependsOn; !slices.Contains(deps, "marketplace:m") {
			t.Fatalf("plugin:p@m dependsOn = %v, want marketplace:m", deps)
		}
	})
}

func TestProvisionPlan_LaunchDefaultsEdgeCases(t *testing.T) {
	t.Run("local inline mcps and enabled_plugins are skipped", func(t *testing.T) {
		enabledPlugins := []string{"p@m"}
		local := planLocalState{launch: launchconfig.Layer{
			MCPs:           []launchconfig.MCPServerSpec{{Name: "local", Command: "run"}},
			EnabledPlugins: &enabledPlugins,
		}}
		items := planItemsByID(planLaunchDefaults(local, planInventory{HostProvisionInspectResponse: freshPlanInspect()}))
		assertPlanSkip(t, items, "launch:mcps", "launch:enabled_plugins")
	})

	t.Run("explicit empty model_fallbacks compares as set", func(t *testing.T) {
		empty := func() *[]string { v := []string{}; return &v }
		list := func(xs ...string) *[]string { return &xs }
		itemFor := func(local, host *[]string) appwire.ProvisionPlanItem {
			portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(launchconfig.Layer{ModelFallbacks: host}))
			var inv planInventory
			inv.LaunchGlobal = &portable
			return wantPlanItem(t, planItemsByID(planLaunchDefaults(planLocalState{launch: launchconfig.Layer{ModelFallbacks: local}}, inv)), "launch:model_fallbacks")
		}
		if got := itemFor(empty(), nil); got.Action != appwire.ProvisionPlanAdd || !got.DefaultSelected {
			t.Fatalf("empty vs unset = %+v, want selected add", got)
		}
		if got := itemFor(empty(), empty()); got.Action != appwire.ProvisionPlanUnchanged {
			t.Fatalf("empty vs empty = %+v, want unchanged", got)
		}
		for name, got := range map[string]appwire.ProvisionPlanItem{
			"list vs empty": itemFor(list("a"), empty()),
			"empty vs list": itemFor(empty(), list("a")),
		} {
			if got.Action != appwire.ProvisionPlanConflict || !got.CanOverwrite || got.DefaultOverwrite || got.DefaultSelected {
				t.Fatalf("%s = %+v, want opt-in conflict", name, got)
			}
		}
	})

	t.Run("inline prompt conflicts with file-backed host prompt without leaking paths", func(t *testing.T) {
		const promptPath, appendPath = "/remote/private/system-prompt.md", "/remote/private/append-prompt.md"
		local := planLocalState{launch: launchconfig.Layer{
			SystemPromptMode: "inline", SystemPromptText: "controller prompt",
			SystemPromptAppendMode: "inline", SystemPromptAppendText: "controller append",
		}}
		remoteLayer := launchconfig.Layer{
			SystemPromptMode: "file", SystemPromptFile: promptPath, SystemPromptText: "remote inline text",
			SystemPromptAppend: []string{appendPath}, SystemPromptAppendText: "remote append text",
		}
		portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(remoteLayer))
		inspect := freshPlanInspect()
		inspect.LaunchGlobal = &portable
		resp := appwire.HostProvisionPlanResponse{Items: planItems(local, planInventory{HostProvisionInspectResponse: inspect})}
		assertPlanConflict(t, planItemsByID(resp.Items),
			"launch:system_prompt_mode", "launch:system_prompt_text",
			"launch:system_prompt_append_mode", "launch:system_prompt_append_text",
		)
		assertPlanJSONNoSecrets(t, resp, map[string]string{"prompt path": promptPath, "append path": appendPath})
	})
}

func TestProvisionPlan_ProviderCredentialExpression(t *testing.T) {
	for value, want := range map[string]bool{
		"sk-literal-key":   false,
		"$PORTKEY_KEY":     true,
		"$(pass show key)": true,
		"Bearer $TOKEN":    true,
		"cmd:not-prefix":   false,
		"literal$$only":    false,
	} {
		if got := configValueIsExpression(value); got != want {
			t.Fatalf("configValueIsExpression(%q) = %v, want %v", value, got, want)
		}
	}
}

func fullyPopulatedLaunchLayer() launchconfig.Layer {
	var layer launchconfig.Layer
	value := reflect.ValueOf(&layer).Elem()
	typ := value.Type()
	for i := range typ.NumField() {
		field := typ.Field(i)
		switch field.Type {
		case reflect.TypeFor[string]():
			value.Field(i).SetString("set")
		case reflect.TypeFor[int]():
			value.Field(i).SetInt(1)
		case reflect.TypeFor[*bool]():
			set := true
			value.Field(i).Set(reflect.ValueOf(&set))
		case reflect.TypeFor[*int]():
			n := 1
			value.Field(i).Set(reflect.ValueOf(&n))
		case reflect.TypeFor[[]string]():
			value.Field(i).Set(reflect.ValueOf([]string{"set"}))
		case reflect.TypeFor[*[]string]():
			items := []string{"set"}
			value.Field(i).Set(reflect.ValueOf(&items))
		case reflect.TypeFor[map[string]string]():
			value.Field(i).Set(reflect.ValueOf(map[string]string{"EVENER_LOCKSTEP": "set"}))
		case reflect.TypeFor[[]launchconfig.MCPServerSpec]():
			value.Field(i).Set(reflect.ValueOf([]launchconfig.MCPServerSpec{{Name: "set", Command: "set"}}))
		default:
			panic("unhandled launchconfig.Layer field " + field.Name + " of type " + field.Type.String())
		}
	}
	layer.SystemPromptMode = "inline"
	layer.SystemPromptAppendMode = "inline"
	return layer
}

func TestProvisionPlan_LaunchFieldsMatchPortableLayerSubset(t *testing.T) {
	portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(fullyPopulatedLaunchLayer()))
	raw, err := json.Marshal(portable)
	if err != nil {
		t.Fatalf("marshal portable layer: %v", err)
	}
	var carried map[string]json.RawMessage
	if err := json.Unmarshal(raw, &carried); err != nil {
		t.Fatalf("decode portable layer: %v", err)
	}
	if len(carried) != len(planLaunchFields) {
		t.Fatalf("PortableLayerSubset carries %d fields, planLaunchFields pins %d", len(carried), len(planLaunchFields))
	}
	seen := make(map[uintptr]string, len(planLaunchFields))
	for _, field := range planLaunchFields {
		getter := reflect.ValueOf(field.get).Pointer()
		if prev, ok := seen[getter]; ok {
			t.Fatalf("planLaunchFields names %q twice", prev)
		}
		seen[getter] = field.name
		if !launchValueSet(field.get(portable)) {
			t.Fatalf("planLaunchFields pins %q, but PortableLayerSubset omitted it", field.name)
		}
	}
}

func TestProvisionPlan_BundleInspectAdvertisesImplicitProviders(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	if err := os.WriteFile(cfg.ProvidersConfigPath, []byte("schema = 2\n"), 0o600); err != nil {
		t.Fatalf("write fresh providers.toml: %v", err)
	}
	if err := cfg.Registry.Reload(); err != nil {
		t.Fatalf("reload fresh registry: %v", err)
	}
	fixture := newProvisionPlanFixtureWithRemote(t, true, provisionPlanRealHub(t, cfg), nil, nil)
	if err := fixture.creds.Set("openai", planAPIKeySecret); err != nil {
		t.Fatalf("seed openai key: %v", err)
	}

	items := planItemsByID(mustPlan(t, fixture).Items)
	assertPlanSelectedAdd(t, items, "cred:openai")
	if deps := wantPlanItem(t, items, "cred:openai").DependsOn; len(deps) != 0 {
		t.Fatalf("cred:openai dependsOn = %v, want none for already-resolvable implicit provider", deps)
	}
}

func TestProvisionPlan_CredentialSchemeEligibility(t *testing.T) {
	inspect := freshPlanInspect()
	inspect.Auth = []appwire.ProvisionAuthSummary{
		{Instance: "lunaroute", AuthScheme: "api-key", ActiveSource: "api_key"},
		{Instance: "claude-key", AuthScheme: "bearer", ActiveSource: "credential_headers"},
		{Instance: "local-none", AuthScheme: "none", ActiveSource: "none"},
		{Instance: "copilot-key", AuthScheme: "oauth-github-copilot", ActiveSource: "oauth"},
		{Instance: "local-llm", AuthScheme: "bearer"},
	}
	fixture := newProvisionPlanFixture(t, true, inspect)
	for name, value := range map[string]string{
		"claude-key": planAPIKeySecret, "local-none": planAPIKeySecret,
		"copilot-key": planAPIKeySecret, "local-llm": planCredentialJSON,
	} {
		if err := fixture.creds.Set(name, value); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	items := planItemsByID(mustPlan(t, fixture).Items)
	assertPlanSkip(t, items, "cred:lunaroute", "cred:claude-key", "cred:local-none", "cred:copilot-key", "cred:local-llm")
	vertex := wantPlanItem(t, items, "cred:vertex-arc")
	if vertex.Action != appwire.ProvisionPlanAdd || !vertex.CanSelect || vertex.DefaultSelected || !slices.Contains(vertex.DependsOn, "provider:vertex-arc") {
		t.Fatalf("cred:vertex-arc = %+v, want opt-in add depending on provider:vertex-arc", vertex)
	}
}

// TestProvisionPlan_IncomingProviderSchemeOutranksHostScheme pins that a
// credential depending on a provider add is classified against the incoming
// provider's resolved auth scheme, not the host's pre-apply scheme; the
// host's own stored credentials still gate the push.
func TestProvisionPlan_IncomingProviderSchemeOutranksHostScheme(t *testing.T) {
	seedVertexKey := func(t *testing.T, storedFile bool) *provisionPlanFixture {
		t.Helper()
		inspect := freshPlanInspect()
		inspect.Auth = []appwire.ProvisionAuthSummary{{
			Instance:      "google-vertex",
			Implicit:      true,
			AuthScheme:    registry.AuthGCPADC,
			HasStoredFile: storedFile,
		}}
		fixture := newProvisionPlanFixture(t, true, inspect)
		authorPlanProvidersTOML(t, fixture, "schema = 2\n\n[providers.google-vertex]\nauth = \"header\"\n")
		if err := fixture.creds.Set("google-vertex", planAPIKeySecret); err != nil {
			t.Fatalf("seed google-vertex key: %v", err)
		}
		return fixture
	}
	wantCredDependsOnProvider := func(t *testing.T, items map[string]appwire.ProvisionPlanItem) {
		t.Helper()
		if deps := wantPlanItem(t, items, "cred:google-vertex").DependsOn; !slices.Contains(deps, "provider:google-vertex") {
			t.Fatalf("cred:google-vertex dependsOn = %v, want provider:google-vertex", deps)
		}
	}

	t.Run("dependent key is offered against the incoming scheme", func(t *testing.T) {
		items := planItemsByID(mustPlan(t, seedVertexKey(t, false)).Items)
		assertPlanSelectedAdd(t, items, "provider:google-vertex", "cred:google-vertex")
		wantCredDependsOnProvider(t, items)
	})

	t.Run("host-stored credential stays an opt-in conflict", func(t *testing.T) {
		items := planItemsByID(mustPlan(t, seedVertexKey(t, true)).Items)
		assertPlanSelectedAdd(t, items, "provider:google-vertex")
		assertPlanConflict(t, items, "cred:google-vertex")
		wantCredDependsOnProvider(t, items)
	})

	t.Run("keyless incoming scheme refuses the stored key", func(t *testing.T) {
		inspect := freshPlanInspect()
		inspect.Auth = []appwire.ProvisionAuthSummary{{Instance: "openai", Implicit: true, AuthScheme: "api-key"}}
		fixture := newProvisionPlanFixture(t, true, inspect)
		authorPlanProvidersTOML(t, fixture, "schema = 2\n\n[providers.openai]\nauth = \"none\"\n")
		if err := fixture.creds.Set("openai", planAPIKeySecret); err != nil {
			t.Fatalf("seed openai key: %v", err)
		}
		items := planItemsByID(mustPlan(t, fixture).Items)
		assertPlanSelectedAdd(t, items, "provider:openai")
		assertPlanSkip(t, items, "cred:openai")
	})
}

func TestProvisionPlan_EmptyPlanSerializesItemsArray(t *testing.T) {
	resp := appwire.HostProvisionPlanResponse{
		Items: planItems(planLocalState{}, planInventory{HostProvisionInspectResponse: freshPlanInspect()}),
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("empty plan JSON = %s, want empty items array", raw)
	}
}

func TestProvisionPlan_PluginDependsOnConflictingMarketplace(t *testing.T) {
	inspect := freshPlanInspect()
	inspect.Marketplaces = []appwire.MarketplaceEntry{
		{Name: "m", Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "other/repo"}},
		{Name: "u", Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/unchanged"}},
	}
	fixture := newProvisionPlanFixture(t, true, inspect)
	items := planItemsByID(mustPlan(t, fixture).Items)

	assertPlanConflict(t, items, "marketplace:m")
	conflicting := wantPlanItem(t, items, "plugin:p@m")
	if !slices.Equal(conflicting.DependsOn, []string{"marketplace:m"}) || conflicting.DefaultSelected || !conflicting.CanSelect {
		t.Fatalf("plugin:p@m = %+v, want opt-in depending on marketplace:m", conflicting)
	}
	assertPlanUnchanged(t, items, "marketplace:u")
	assertPlanSelectedAdd(t, items, "plugin:q@u")
	if deps := wantPlanItem(t, items, "plugin:q@u").DependsOn; len(deps) != 0 {
		t.Fatalf("plugin:q@u dependsOn = %v, want none for unchanged marketplace", deps)
	}
}

func TestProvisionPlan_UnreadableHostLaunchLayerSkipsPortableFields(t *testing.T) {
	portableIDs := []string{"launch:model", "launch:sandbox", "launch:env"}
	t.Run("scripted unread layer vs healthy empty layer", func(t *testing.T) {
		unread := freshPlanInspect()
		unread.LaunchGlobal = nil
		unread.Warnings = []string{"launch.toml: boom"}
		assertPlanSkip(t, planItemsByID(mustPlan(t, newProvisionPlanFixture(t, true, unread)).Items), portableIDs...)
		assertPlanSelectedAdd(t, planItemsByID(mustPlan(t, newProvisionPlanFixture(t, true, freshPlanInspect())).Items), portableIDs...)
	})

	t.Run("real hub malformed launch.toml", func(t *testing.T) {
		cfg, _ := provisionTestConfig(t, nil)
		if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "launch.toml"), []byte("[broken\n"), 0o600); err != nil {
			t.Fatalf("write malformed launch.toml: %v", err)
		}
		fixture := newProvisionPlanFixtureWithRemote(t, true, provisionPlanRealHub(t, cfg), nil, nil)
		assertPlanSkip(t, planItemsByID(mustPlan(t, fixture).Items), portableIDs...)
	})
}

func TestProvisionPlan_CodexActionNeededNeedsTargetInstance(t *testing.T) {
	local := planLocalState{
		listing: appwire.InstanceListResponse{Instances: []appwire.InstanceEntry{
			{Name: "oai-custom", Auth: "oauth-openai-codex", HasStoredOAuth: true},
		}},
	}
	for _, tc := range []struct {
		name       string
		auth       []appwire.ProvisionAuthSummary
		wantAction appwire.ProvisionPlanAction
	}{
		{"same name different scheme", []appwire.ProvisionAuthSummary{{Instance: "oai-custom", AuthScheme: "api-key", ActiveSource: "none"}}, appwire.ProvisionPlanSkip},
		{"no instance and no provider add", nil, appwire.ProvisionPlanSkip},
		{"host resolves Codex", []appwire.ProvisionAuthSummary{{Instance: "oai-custom", AuthScheme: "oauth-openai-codex", ActiveSource: "none"}}, appwire.ProvisionPlanActionNeeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inspect := freshPlanInspect()
			inspect.Auth = tc.auth
			item := wantPlanItem(t, planItemsByID(planCredentials(local, planInventory{HostProvisionInspectResponse: inspect}, nil, nil)), "cred:oai-custom")
			if item.Action != tc.wantAction || item.CanSelect {
				t.Fatalf("cred:oai-custom = %+v, want unselectable %q", item, tc.wantAction)
			}
		})
	}
}

func TestProvisionPlan_UnresolvedOpenAICompatibleIsNotConflict(t *testing.T) {
	const authored = `schema = 2

[providers.openai-compatible]
base = "openai-compatible"
base_url = "https://authored.example/v1"
api_key_env = ["AUTHORED_KEY"]
`
	planFor := func(t *testing.T, env map[string]string) map[string]appwire.ProvisionPlanItem {
		t.Helper()
		cfg, _ := provisionTestConfig(t, env)
		fixture := newProvisionPlanFixtureWithRemote(t, true, provisionPlanRealHub(t, cfg), nil, nil)
		authorPlanProvidersTOML(t, fixture, authored)
		return planItemsByID(mustPlan(t, fixture).Items)
	}
	assertPlanSelectedAdd(t, planFor(t, nil), "provider:openai-compatible")
	assertPlanConflict(t, planFor(t, map[string]string{"OPENAI_COMPATIBLE_BASE_URL": "https://local.example/v1"}), "provider:openai-compatible")
}

func TestProvisionPlan_BundleInspectorCategoryWarningsSkipUnreadCategories(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "mcp.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatalf("write malformed mcp.json: %v", err)
	}
	for _, rel := range []string{filepath.Join("skills", "review"), filepath.Join("commands", "hello.md"), agent.UserDocFile} {
		if err := os.RemoveAll(filepath.Join(cfg.LaunchConfigRoot, rel)); err != nil {
			t.Fatalf("remove %s: %v", rel, err)
		}
	}
	fixture := newProvisionPlanFixtureWithRemote(t, true, provisionPlanRealHub(t, cfg), nil, nil)
	resp := mustPlan(t, fixture)
	items := planItemsByID(resp.Items)

	assertPlanSkip(t, items, "mcp:local")
	if !slices.ContainsFunc(resp.Warnings, func(w string) bool { return strings.HasPrefix(w, "mcp.json:") }) {
		t.Fatalf("warnings = %v, want mcp.json: prefix", resp.Warnings)
	}
	assertPlanSelectedAdd(t, items, "skill:review", "command:hello", "agents-doc")
}

func TestProvisionPlan_InvalidLocalMCPServerSchemaSkipsWithoutLeakingValues(t *testing.T) {
	const brokenArgs = "secret-bad-args-sentinel"
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
	body := `{"mcpServers":{"broken":{"command":"run","args":"` + brokenArgs + `"},"healthy":{"command":"ok"}}}`
	if err := os.WriteFile(filepath.Join(fixture.configRoot, "mcp.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("author mcp.json: %v", err)
	}
	resp := mustPlan(t, fixture)
	items := planItemsByID(resp.Items)
	assertPlanSkip(t, items, "mcp:broken")
	assertPlanSelectedAdd(t, items, "mcp:healthy")
	assertPlanJSONNoSecrets(t, resp, map[string]string{"refused mcp.json args": brokenArgs})
}

func TestProvisionPlan_InventoryWarningsSkipOnlyTheirCategory(t *testing.T) {
	local := planLocalState{
		mcpServers:   map[string]json.RawMessage{"local": json.RawMessage(`{"command":"run"}`)},
		skills:       []hostprovision.LocalSkill{{Name: "review", SHA256: "skill-digest"}},
		commands:     []hostprovision.LocalCommand{{Name: "hello", SHA256: "command-digest"}},
		marketplaces: []appwire.MarketplaceEntry{{Name: "m", Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/repo"}}},
		plugins:      []appwire.PluginEntry{{Plugin: "p", Marketplace: "m", Enabled: true}},
		agentsDoc:    appwire.AgentsDocResponse{Exists: true, Content: "local agents doc\n"},
	}
	all := []string{"mcp:local", "skill:review", "command:hello", "marketplace:m", "plugin:p@m", "agents-doc"}
	itemsFor := func(warnings ...string) map[string]appwire.ProvisionPlanItem {
		inv := planInventory{HostProvisionInspectResponse: freshPlanInspect()}
		inv.Warnings = warnings
		items := planUserFiles(local, inv)
		items = append(items, planPlugins(local, inv)...)
		items = append(items, planAgentsDoc(local, inv)...)
		return planItemsByID(items)
	}

	for _, tc := range []struct {
		name    string
		warning string
		skipped []string
	}{
		{"mcp", "mcp.json: unreadable", []string{"mcp:local"}},
		{"skills", "skills: unreadable", []string{"skill:review"}},
		{"commands", "commands: unreadable", []string{"command:hello"}},
		{"marketplaces", "marketplaces: unreadable", []string{"marketplace:m", "plugin:p@m"}},
		{"plugins", "plugins: unreadable", []string{"plugin:p@m"}},
		{"agents doc", "AGENTS.md: unreadable", []string{"agents-doc"}},
		{"per-item warning", `skill "broken": unreadable`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := itemsFor(tc.warning)
			skipped := make(map[string]bool, len(tc.skipped))
			for _, id := range tc.skipped {
				skipped[id] = true
				assertPlanSkip(t, items, id)
			}
			for _, id := range all {
				if !skipped[id] && wantPlanItem(t, items, id).Action == appwire.ProvisionPlanSkip {
					t.Fatalf("%s was skipped by unrelated warning %q", id, tc.warning)
				}
			}
		})
	}
}

func TestProvisionPlan_DoesNotBlockLocalRequestsOnSameConnection(t *testing.T) {
	gate, openGate := remoteGate()
	defer openGate()
	remote, calls, _ := scriptedAdminRemote(t, func(method string, _ json.RawMessage) hostAdminReply {
		if method == appwire.MethodEvenerHostProvisionInspect {
			<-gate
		}
		return hostAdminReply{result: freshPlanInspect()}
	}, true)
	sources, hosts := scriptedRemoteHost(t, remote, true)
	cfg := testWebConfig(t, hubcore.WebConfig{
		RemoteHostRegistry: hosts,
		RemoteHostClientIfAttached: func(host string) (*appwire.Client, bool) {
			return remote, host == "m4"
		},
	})
	server := newHubAppServer(cfg, sources)
	wire := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(wire.Close)
	client := dialHubRPC(t, wire)
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)

	plan := make(chan error, 1)
	go func() {
		var out appwire.HostProvisionPlanResponse
		plan <- client.Request(context.Background(), appwire.MethodEvenerHostProvisionPlan,
			appwire.HostProvisionPlanParams{Name: "m4"}, &out)
	}()
	forwardedCallSeen(t, calls, appwire.MethodEvenerHostProvisionInspect)

	local := make(chan error, 1)
	go func() {
		var out appwire.AgentsDocResponse
		local <- client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &out)
	}()
	select {
	case err := <-local:
		if err != nil {
			t.Fatalf("local request beside pending plan: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("local request waited behind pending remote inspect")
	}
	select {
	case err := <-plan:
		t.Fatalf("plan answered before inspect released: %v", err)
	default:
	}
	openGate()
	select {
	case err := <-plan:
		if err != nil {
			t.Fatalf("plan after releasing inspect: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("plan never answered after releasing inspect")
	}
}

func TestProvisionPlan_RedactedWireDigestMatchAllowsOverwrite(t *testing.T) {
	const (
		providerSecret = "providers-literal-secret-sentinel"
		globSecret     = "top-glob-header-secret-sentinel"
		mcpSecret      = "mcp-env-secret-sentinel"
	)
	const providersTOML = `schema = 2

[models."*secret-model*"]
headers = { Authorization = "Bearer ` + globSecret + `" }

[models."*plain-model*"]
headers = { X-Tenant = "tenant-a" }

[providers.lunaroute]
base = "openai"
api_key = "` + providerSecret + `"

[providers.claude]
base = "anthropic"
`
	var inspect appwire.HostProvisionInspectResponse
	client, calls, _ := newScriptedAdminClient(t, func(method string, _ json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerHostProvisionInspect:
			return hostAdminReply{result: inspect}
		case appwire.MethodEvenerInstanceList:
			return hostAdminReply{result: appwire.InstanceListResponse{}}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	})
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, nil)
	authorPlanProvidersTOML(t, fixture, providersTOML)
	mcpRaw := json.RawMessage(`{"command":"run","env":{"TOKEN":"` + mcpSecret + `"}}`)
	if err := os.WriteFile(filepath.Join(fixture.configRoot, "mcp.json"), []byte(`{"mcpServers":{"local":`+string(mcpRaw)+`}}`), 0o600); err != nil {
		t.Fatalf("author mcp.json: %v", err)
	}
	layer, _, err := registry.ReadConfigFile(fixture.provisioner.instances.providersConfigPath)
	if err != nil {
		t.Fatalf("read providers.toml: %v", err)
	}
	providerDigest, err := hostprovision.ProviderDigest("lunaroute", layer.Providers["lunaroute"])
	if err != nil {
		t.Fatal(err)
	}
	plainDigest, err := hostprovision.ProviderDigest("claude", layer.Providers["claude"])
	if err != nil {
		t.Fatal(err)
	}
	globDigest, err := hostprovision.TopGlobsDigest(layer.TopGlobs)
	if err != nil {
		t.Fatal(err)
	}
	mcpDigest, err := hostprovision.MCPServerWireDigest(mcpRaw)
	if err != nil {
		t.Fatal(err)
	}
	inspect = freshPlanInspect()
	inspect.Providers = []appwire.ProvisionProviderDigest{
		{Name: "lunaroute", SHA256: providerDigest},
		{Name: "claude", SHA256: plainDigest},
	}
	inspect.ProviderGlobsSHA256 = globDigest
	inspect.MCPServers = []appwire.ProvisionDigestEntry{{Name: "local", SHA256: mcpDigest}}

	resp := mustPlan(t, fixture)
	items := planItemsByID(resp.Items)
	assertPlanConflict(t, items, "provider:lunaroute", "provider-globs", "mcp:local")
	assertPlanUnchanged(t, items, "provider:claude")
	assertPlanJSONNoSecrets(t, resp, map[string]string{
		"provider wire digest": providerDigest, "plain wire digest": plainDigest,
		"top glob wire digest": globDigest, "mcp wire digest": mcpDigest,
		"provider secret": providerSecret, "top glob secret": globSecret, "mcp env secret": mcpSecret,
	})
}

func TestProvisionPlan_OlderBundleInspectSupplementedForPromptModesAndImplicitCreds(t *testing.T) {
	const (
		promptPath   = "/secret/host/prompt.md"
		appendPath   = "/secret/host/append.md"
		remotePrompt = "remote prompt text must not travel"
		localLaunch  = `model = "gpt-x"
sandbox = "none"
system_prompt_mode = "inline"
system_prompt_text = "controller prompt"
system_prompt_append_mode = "inline"
system_prompt_append_text = "controller append"
`
	)
	promptIDs := []string{
		"launch:system_prompt_mode", "launch:system_prompt_text",
		"launch:system_prompt_append_mode", "launch:system_prompt_append_text",
	}
	build := func(t *testing.T, failSupplement bool, configure func(*appwire.HostProvisionInspectResponse, *provisionPlanFixture)) *provisionPlanFixture {
		t.Helper()
		inspect := freshPlanInspect()
		layer := appwire.LaunchConfigLayer{
			SystemPromptMode: "file", SystemPromptFile: promptPath, SystemPromptText: remotePrompt,
			SystemPromptAppend: []string{appendPath},
		}
		listing := appwire.InstanceListResponse{AvailableProviders: []appwire.ProviderDescriptor{{
			ID: "openai", Auth: "api-key", Implicit: true,
			Setup: &appwire.InstanceEntry{Name: "openai", Auth: "api-key", ActiveSource: "none"},
		}}}
		client, calls, _ := newScriptedAdminClient(t, func(method string, _ json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerHostProvisionInspect:
				return hostAdminReply{result: inspect}
			case appwire.MethodEvenerLaunchGetLayer:
				if failSupplement {
					r := appwire.InternalError("launch layer unavailable")
					return hostAdminReply{wireErr: &r}
				}
				return hostAdminReply{result: layer}
			case appwire.MethodEvenerInstanceList:
				if failSupplement {
					r := appwire.InternalError("instance list unavailable")
					return hostAdminReply{wireErr: &r}
				}
				return hostAdminReply{result: listing}
			}
			r := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &r}
		})
		fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, nil)
		if err := os.WriteFile(filepath.Join(fixture.configRoot, "launch.toml"), []byte(localLaunch), 0o600); err != nil {
			t.Fatalf("author launch.toml: %v", err)
		}
		if err := fixture.creds.Set("openai", planAPIKeySecret); err != nil {
			t.Fatalf("seed openai key: %v", err)
		}
		if configure != nil {
			configure(&inspect, fixture)
		}
		return fixture
	}

	t.Run("supplemented", func(t *testing.T) {
		fixture := build(t, false, nil)
		resp := mustPlan(t, fixture)
		if !resp.RemoteSupportsBundle {
			t.Fatal("supplemented bundle host reported RemoteSupportsBundle=false")
		}
		items := planItemsByID(resp.Items)
		assertPlanConflict(t, items, promptIDs...)
		assertPlanSelectedAdd(t, items, "cred:openai")
		for _, method := range []string{appwire.MethodEvenerLaunchGetLayer, appwire.MethodEvenerInstanceList} {
			if methodIndex(fixture.calls(), method) < 0 {
				t.Fatalf("plan never sent %s", method)
			}
		}
		assertPlanJSONNoSecrets(t, resp, map[string]string{
			"promptPath": promptPath, "appendPath": appendPath, "remotePrompt": remotePrompt,
		})
	})

	t.Run("supplementary read failure", func(t *testing.T) {
		fixture := build(t, true, nil)
		resp := mustPlan(t, fixture)
		items := planItemsByID(resp.Items)
		assertPlanSkip(t, items, append(slices.Clone(promptIDs), "cred:openai")...)
		assertPlanSelectedAdd(t, items, "launch:model", "launch:sandbox", "provider:lunaroute", "mcp:local")
		if len(resp.Warnings) == 0 {
			t.Fatal("failed supplementary reads produced no warnings")
		}
	})

	t.Run("writes-refused host still reads implicit providers", func(t *testing.T) {
		fixture := build(t, false, func(inspect *appwire.HostProvisionInspectResponse, fixture *provisionPlanFixture) {
			inspect.ProvidersWritesRefused = true
			authorPlanProvidersTOML(t, fixture, planProvidersTOML+"\n[providers.openai]\nbase = \"openai\"\n")
		})
		resp := mustPlan(t, fixture)
		if methodIndex(fixture.calls(), appwire.MethodEvenerInstanceList) < 0 {
			t.Fatal("plan never sent supplementary instance list for writes-refused host")
		}
		items := planItemsByID(resp.Items)
		assertPlanSkip(t, items, "provider:openai")
		assertPlanSelectedAdd(t, items, "cred:openai")
	})
}

func TestProvisionPlan_BrokenLocalProviderIsUnselectable(t *testing.T) {
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
	authorPlanProvidersTOML(t, fixture, planProvidersTOML+"\n[providers.broken-gw]\nbase = \"no-such-base\"\n")
	items := planItemsByID(mustPlan(t, fixture).Items)
	assertPlanSelectedAdd(t, items, "provider:lunaroute")
	assertPlanSkip(t, items, "provider:broken-gw")
}

// TestProvisionPlan_DefaultNamingBrokenProviderIsUnselectable pins that a
// default naming a LoadError stanza is an unselectable skip: the target's
// reload would reject a default it cannot resolve.
func TestProvisionPlan_DefaultNamingBrokenProviderIsUnselectable(t *testing.T) {
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
	toml := strings.Replace(planProvidersTOML, `default = "lunaroute"`, `default = "broken-gw"`, 1) +
		"\n[providers.broken-gw]\nbase = \"no-such-base\"\n"
	authorPlanProvidersTOML(t, fixture, toml)
	items := planItemsByID(mustPlan(t, fixture).Items)
	assertPlanSelectedAdd(t, items, "provider:lunaroute")
	assertPlanSkip(t, items, "provider:broken-gw", "provider-default")
}

func TestProvisionPlan_CredentialFollowsConflictingProvider(t *testing.T) {
	t.Run("conflicting provider clears default and adds dependency", func(t *testing.T) {
		inspect := freshPlanInspect()
		inspect.Providers = []appwire.ProvisionProviderDigest{{Name: "lunaroute", SHA256: strings.Repeat("a", 64)}}
		inspect.Auth = []appwire.ProvisionAuthSummary{{Instance: "lunaroute", AuthScheme: "api-key", ActiveSource: "none"}}
		items := planItemsByID(mustPlan(t, newProvisionPlanFixture(t, true, inspect)).Items)
		assertPlanConflict(t, items, "provider:lunaroute")
		cred := wantPlanItem(t, items, "cred:lunaroute")
		if cred.Action != appwire.ProvisionPlanAdd || cred.DefaultSelected || !cred.CanSelect || !slices.Contains(cred.DependsOn, "provider:lunaroute") {
			t.Fatalf("cred:lunaroute = %+v, want opt-in add depending on provider:lunaroute", cred)
		}
	})

	t.Run("unchanged provider keeps credential selected without dependency", func(t *testing.T) {
		probe := newProvisionPlanFixture(t, true, freshPlanInspect())
		layer, _, err := registry.ReadConfigFile(probe.provisioner.instances.providersConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := hostprovision.ProviderDigest("lunaroute", layer.Providers["lunaroute"])
		if err != nil {
			t.Fatal(err)
		}
		inspect := freshPlanInspect()
		inspect.Providers = []appwire.ProvisionProviderDigest{{Name: "lunaroute", SHA256: digest}}
		inspect.Auth = []appwire.ProvisionAuthSummary{{Instance: "lunaroute", AuthScheme: "api-key", ActiveSource: "none"}}
		items := planItemsByID(mustPlan(t, newProvisionPlanFixture(t, true, inspect)).Items)
		assertPlanUnchanged(t, items, "provider:lunaroute")
		assertPlanSelectedAdd(t, items, "cred:lunaroute")
		if deps := wantPlanItem(t, items, "cred:lunaroute").DependsOn; len(deps) != 0 {
			t.Fatalf("cred:lunaroute dependsOn = %v, want none", deps)
		}
	})
}

// TestProvisionPlan_CollectLocalSeparatesLaunchAndUserRoots pins that the
// planner reads launch.toml under the launch root and mcp.json, skills, and
// commands under the host user config root: following the launch layer's env
// overlay, keeping the user files when the launch layer is disabled, and
// reporting no root rather than falling back to the launch root.
func TestProvisionPlan_CollectLocalSeparatesLaunchAndUserRoots(t *testing.T) {
	const decoyMCP = `{"mcpServers":{"decoy":{"command":"decoy-cmd"}}}`
	seedLaunchRoot := func(t *testing.T) string {
		t.Helper()
		launchRoot := filepath.Join(t.TempDir(), "launch")
		writeRelFile(t, launchRoot, "launch.toml", planLaunchTOML)
		writeRelFile(t, launchRoot, "mcp.json", decoyMCP)
		return launchRoot
	}
	wantUserFiles := func(t *testing.T, state planLocalState) {
		t.Helper()
		if len(state.mcpServers) != 1 {
			t.Fatalf("mcp servers = %v, want only the user root's local server", state.mcpServers)
		}
		if _, ok := state.mcpServers["local"]; !ok {
			t.Fatalf("mcp servers = %v, want local", state.mcpServers)
		}
		if len(state.skills) != 1 || state.skills[0].Name != "review" ||
			len(state.commands) != 1 || state.commands[0].Name != "hello" {
			t.Fatalf("user files = skills %v commands %v", state.skills, state.commands)
		}
	}

	t.Run("separate launch and user roots", func(t *testing.T) {
		launchRoot := seedLaunchRoot(t)
		userRoot := filepath.Join(t.TempDir(), "xdg", "evener")
		writeUserFileSet(t, userRoot)
		p := &hubHostProvisioner{configRoot: launchRoot, userRoot: userRoot}
		state, _ := p.collectLocal(context.Background())
		if state.userRoot != userRoot {
			t.Fatalf("user root = %q, want %q", state.userRoot, userRoot)
		}
		if state.launch.Model != "gpt-x" {
			t.Fatalf("launch model = %q, want the launch root's gpt-x", state.launch.Model)
		}
		wantUserFiles(t, state)
	})

	t.Run("launch env override moves user files", func(t *testing.T) {
		launchRoot := filepath.Join(t.TempDir(), "launch")
		movedXDG := filepath.Join(t.TempDir(), "moved")
		writeRelFile(t, launchRoot, "launch.toml", strings.Replace(planLaunchTOML,
			`env = { EDITOR = "vim" }`, `env = { EDITOR = "vim", XDG_CONFIG_HOME = '`+movedXDG+`' }`, 1))
		movedRoot := filepath.Join(movedXDG, "evener")
		writeUserFileSet(t, movedRoot)
		p := &hubHostProvisioner{configRoot: launchRoot, userRoot: filepath.Join(t.TempDir(), "unused")}
		state, _ := p.collectLocal(context.Background())
		if state.userRoot != movedRoot {
			t.Fatalf("user root = %q, want the launch layer's %q", state.userRoot, movedRoot)
		}
		wantUserFiles(t, state)
	})

	t.Run("disabled launch layer keeps user files", func(t *testing.T) {
		userRoot := filepath.Join(t.TempDir(), "xdg", "evener")
		writeUserFileSet(t, userRoot)
		p := &hubHostProvisioner{userRoot: userRoot}
		state, _ := p.collectLocal(context.Background())
		if state.userRoot != userRoot || state.launchErr != nil || state.launch.Model != "" {
			t.Fatalf("user root = %q launchErr = %v launch = %+v", state.userRoot, state.launchErr, state.launch)
		}
		wantUserFiles(t, state)
	})

	t.Run("no resolvable user root never reads the launch root", func(t *testing.T) {
		launchRoot := seedLaunchRoot(t)
		// hubUserConfigRoot already reduced an unresolvable root to "".
		p := &hubHostProvisioner{configRoot: launchRoot}
		state, _ := p.collectLocal(context.Background())
		if state.userRootErr != "config root unavailable" {
			t.Fatalf("user root error = %q, want config root unavailable", state.userRootErr)
		}
		if state.userRoot != "" || state.mcpServers != nil || state.skills != nil || state.commands != nil {
			t.Fatalf("user files read without a root: root=%q mcp=%v skills=%v commands=%v",
				state.userRoot, state.mcpServers, state.skills, state.commands)
		}
	})
}
