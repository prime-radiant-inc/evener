package hub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/plugins"
)

// The local fixtures seed these values so a plan response can be scanned for
// every one of them: no secret the controller holds may reach the wire.
const (
	planAPIKeySecret     = "sk-lunaroute-secret"
	planProvidersSecret  = "sk-providers-literal-secret"
	planCredentialSecret = "refresh-token-sentinel"
	planMCPEnvSecret     = "mcp-env-secret"
)

// planProvidersTOML authors the instances the local half of the plan reads:
// two custom instances, one implicit-style provider a remote host may already
// resolve, a Codex instance that carries a stored OAuth login, and one entry
// holding a literal key the wire must never echo.
const planProvidersTOML = `schema = 2
default = "lunaroute"

[providers.lunaroute]
base = "openai"
api_key = "` + planProvidersSecret + `"

[providers.vertex-arc]
base = "openai"

[providers.claude]
base = "anthropic"

[providers.local-llm]
base = "openai"

[providers.oai-jrv]
base = "openai-codex"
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
}

func newProvisionPlanFixture(t *testing.T, online bool, inspect appwire.HostProvisionInspectResponse) *provisionPlanFixture {
	t.Helper()
	client, calls, _ := newScriptedAdminClient(t, func(method string, _ json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionInspect {
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		return hostAdminReply{result: inspect}
	})
	return newProvisionPlanFixtureWithRemote(t, online, client, calls, nil)
}

// newProvisionPlanFixtureWithRemote is the fixture over a remote the caller
// scripted. The older-host fallback needs the v7 read methods the bundle
// fixture refuses, and an optional handshake seam to report the host's
// features before any call.
func newProvisionPlanFixtureWithRemote(
	t *testing.T,
	online bool,
	client *appwire.Client,
	calls func() []hostAdminCall,
	handshake func(string, *appwire.Client) (appwire.InitializeResponse, bool),
) *provisionPlanFixture {
	t.Helper()
	source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return online })
	sources := appsource.NewRegistry()
	sources.Add(source)
	hosts, err := hostreg.New([]hostreg.Host{{
		Name:          "m4",
		SSH:           "m4.example",
		Generation:    7,
		IncarnationID: "inc-7",
	}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	manager := newHubHostManager(sources, nil, hubcore.WebConfig{
		RemoteHostClientIfAttached: func(host string) (*appwire.Client, bool) {
			if !online || host != "m4" {
				return nil, false
			}
			return client, true
		},
		RemoteHostHandshake: handshake,
	}, "", hosts, nil)
	admin := newHubHostAdminController(newRecordingBroadcaster(), hosts, sources)

	dir := t.TempDir()
	configRoot := filepath.Join(dir, "config")
	tomlPath := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(tomlPath, []byte(planProvidersTOML), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatalf("mkdir config root: %v", err)
	}
	writePlanFile := func(rel, content string) {
		t.Helper()
		path := filepath.Join(configRoot, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writePlanFile("launch.toml", planLaunchTOML)
	writePlanFile("mcp.json", `{"mcpServers":{"local":{"command":"run","env":{"TOKEN":"`+planMCPEnvSecret+`"}}}}`)
	writePlanFile(filepath.Join("skills", "review", "SKILL.md"), "skill body\n")
	writePlanFile(filepath.Join("commands", "hello.md"), "command body\n")
	writePlanFile(agent.UserDocFile, "local agents doc\n")

	// The stored OAuth record must exist before the registry loads so the
	// instance listing reports it as signed in.
	if err := authopenai.SaveAuth(dir, "oai-jrv", makeOAuthRecord("oai-jrv", "oai@example.com")); err != nil {
		t.Fatalf("seed OAuth record: %v", err)
	}
	auth := newTestAuthController(t, dir, dir, tomlPath)
	creds, credsErr := auth.credentialStore()
	if credsErr != nil || creds == nil {
		t.Fatalf("credential store = %v, %v", creds, credsErr)
	}
	if err := creds.Set("lunaroute", planAPIKeySecret); err != nil {
		t.Fatalf("seed api key: %v", err)
	}
	if err := creds.Set("vertex-arc", planCredentialJSON); err != nil {
		t.Fatalf("seed credential json: %v", err)
	}
	if err := creds.Set("broken-json", `{"type":`); err != nil {
		t.Fatalf("seed unrecognized json: %v", err)
	}
	instances := &hubInstancesController{reg: auth.reg, providersConfigPath: tomlPath, auth: auth}

	pluginRoot := filepath.Join(dir, "plugins")
	if err := os.MkdirAll(pluginRoot, 0o700); err != nil {
		t.Fatalf("mkdir plugin root: %v", err)
	}
	seedPlanPlugins(t, pluginRoot)
	pluginsController := &hubPluginsController{mgr: plugins.NewManager(pluginRoot), launchConfigRoot: configRoot}

	return &provisionPlanFixture{
		provisioner: &hubHostProvisioner{
			hosts:      manager,
			admin:      admin,
			instances:  instances,
			plugins:    pluginsController,
			agentsDoc:  newAgentsDocStore(agentsDocPath(configRoot)),
			creds:      creds,
			configRoot: configRoot,
		},
		calls:      calls,
		creds:      creds,
		configRoot: configRoot,
	}
}

// seedPlanPlugins writes one portable git marketplace with one installed
// plugin and one local-directory marketplace, the two portability classes.
func seedPlanPlugins(t *testing.T, pluginRoot string) {
	t.Helper()
	marketplaces := map[string]any{
		"m": map[string]any{
			"source":          map[string]any{"source": "github", "repo": "owner/repo"},
			"installLocation": filepath.Join(pluginRoot, "marketplaces", "m"),
		},
		"local": map[string]any{
			"source":          map[string]any{"source": "directory", "path": filepath.Join(pluginRoot, "in-place")},
			"installLocation": filepath.Join(pluginRoot, "in-place"),
		},
	}
	body, err := json.Marshal(marketplaces)
	if err != nil {
		t.Fatalf("encode marketplaces: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "known_marketplaces.json"), body, 0o600); err != nil {
		t.Fatalf("write known_marketplaces.json: %v", err)
	}
	registry := `{"version":2,"plugins":{"p@m":[{"installPath":"` + filepath.Join(pluginRoot, "plugins", "p") + `","version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"github","repo":"owner/repo"}}]}}`
	if err := os.WriteFile(filepath.Join(pluginRoot, "installed_plugins.json"), []byte(registry), 0o600); err != nil {
		t.Fatalf("write installed_plugins.json: %v", err)
	}
}

// freshPlanInspect is a host that holds none of the controller's items.
func freshPlanInspect() appwire.HostProvisionInspectResponse {
	return appwire.HostProvisionInspectResponse{
		ConfigRootAvailable: true,
		Providers:           []appwire.ProvisionProviderDigest{},
		Auth:                []appwire.ProvisionAuthSummary{},
		Marketplaces:        []appwire.MarketplaceEntry{},
		Plugins:             []appwire.PluginEntry{},
		MCPServers:          []appwire.ProvisionDigestEntry{},
		Skills:              []appwire.ProvisionDigestEntry{},
		Commands:            []appwire.ProvisionDigestEntry{},
	}
}

// planItemsByID indexes a plan's items so an assertion names the item it
// proves instead of a slice position.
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

// TestProvisionPlan_UnattachedHostReturnsOfflinePlanWithoutDialing pins the
// no-dial rule: an offline configured host answers with its identity and no
// items, and an unknown name is a params refusal.
func TestProvisionPlan_UnattachedHostReturnsOfflinePlanWithoutDialing(t *testing.T) {
	fixture := newProvisionPlanFixture(t, false, freshPlanInspect())

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan(offline) = %v, want a plan", err)
	}
	if resp.Attached {
		t.Fatal("offline host reported Attached=true")
	}
	if resp.Host != "m4" || resp.Generation != 7 || resp.IncarnationID != "inc-7" {
		t.Fatalf("offline plan identity = %+v, want m4 generation 7 incarnation inc-7", resp)
	}
	if len(resp.Items) != 0 {
		t.Fatalf("offline plan items = %+v, want none", resp.Items)
	}
	for _, call := range fixture.calls() {
		if call.method == appwire.MethodEvenerHostProvisionInspect {
			t.Fatal("offline plan dialed the host's provisioning inspect")
		}
	}

	if _, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "ghost"}); err == nil {
		t.Fatal("Plan(ghost) succeeded, want InvalidParams")
	} else {
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}
}

// TestProvisionPlan_FreshHostDiffAndDependencyLinks pins the selectable plan
// for a host holding none of the controller's items: what is added, what is
// skipped as non-portable, and the dependency links that keep a dependent
// item from being selected alone.
func TestProvisionPlan_FreshHostDiffAndDependencyLinks(t *testing.T) {
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if !resp.Attached || !resp.RemoteSupportsBundle {
		t.Fatalf("plan flags = attached %v, supports bundle %v; want both true", resp.Attached, resp.RemoteSupportsBundle)
	}
	items := planItemsByID(resp.Items)

	for _, id := range []string{"provider:lunaroute", "provider:vertex-arc", "provider-default"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanAdd || !item.DefaultSelected {
			t.Fatalf("%s = action %q defaultSelected %v, want add and selected", id, item.Action, item.DefaultSelected)
		}
	}

	apiKey := wantPlanItem(t, items, "cred:lunaroute")
	if apiKey.Action != appwire.ProvisionPlanAdd || !apiKey.DefaultSelected || !apiKey.CanSelect {
		t.Fatalf("cred:lunaroute = %+v, want a selected add", apiKey)
	}
	if !slices.Contains(apiKey.DependsOn, "provider:lunaroute") {
		t.Fatalf("cred:lunaroute dependsOn = %v, want provider:lunaroute", apiKey.DependsOn)
	}

	credentialJSON := wantPlanItem(t, items, "cred:vertex-arc")
	if credentialJSON.Action != appwire.ProvisionPlanAdd || credentialJSON.Kind != "credential-json" {
		t.Fatalf("cred:vertex-arc = %+v, want an add of kind credential-json", credentialJSON)
	}
	if credentialJSON.DefaultSelected || !credentialJSON.CanSelect {
		t.Fatalf("cred:vertex-arc selection = default %v selectable %v, want opt-in", credentialJSON.DefaultSelected, credentialJSON.CanSelect)
	}
	if !slices.Contains(credentialJSON.DependsOn, "provider:vertex-arc") {
		t.Fatalf("cred:vertex-arc dependsOn = %v, want provider:vertex-arc", credentialJSON.DependsOn)
	}

	unrecognized := wantPlanItem(t, items, "cred:broken-json")
	if unrecognized.Action != appwire.ProvisionPlanSkip || unrecognized.CanSelect {
		t.Fatalf("cred:broken-json = %+v, want an unselectable skip", unrecognized)
	}

	oauth := wantPlanItem(t, items, "cred:oai-jrv")
	if oauth.Action != appwire.ProvisionPlanActionNeeded || oauth.CanSelect {
		t.Fatalf("cred:oai-jrv = action %q selectable %v, want action-needed and unselectable", oauth.Action, oauth.CanSelect)
	}
	if oauth.InstanceName != "oai-jrv" {
		t.Fatalf("cred:oai-jrv instanceName = %q, want oai-jrv", oauth.InstanceName)
	}

	marketplace := wantPlanItem(t, items, "marketplace:m")
	if marketplace.Action != appwire.ProvisionPlanAdd || !marketplace.DefaultSelected {
		t.Fatalf("marketplace:m = %+v, want a selected add", marketplace)
	}
	plugin := wantPlanItem(t, items, "plugin:p@m")
	if plugin.Action != appwire.ProvisionPlanAdd || !plugin.DefaultSelected {
		t.Fatalf("plugin:p@m = %+v, want a selected add", plugin)
	}
	if !slices.Contains(plugin.DependsOn, "marketplace:m") {
		t.Fatalf("plugin:p@m dependsOn = %v, want marketplace:m", plugin.DependsOn)
	}
	local := wantPlanItem(t, items, "marketplace:local")
	if local.Action != appwire.ProvisionPlanSkip || local.CanSelect {
		t.Fatalf("marketplace:local = %+v, want an unselectable skip", local)
	}

	for _, id := range []string{"launch:model", "launch:sandbox", "launch:env"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanAdd || !item.DefaultSelected {
			t.Fatalf("%s = %+v, want a selected add", id, item)
		}
	}
	for _, id := range []string{"launch:skills_dirs", "launch:plugin_dirs", "launch:mcp_configs", "launch:system_prompt_file"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
			t.Fatalf("%s = %+v, want an unselectable skip", id, item)
		}
	}

	mcp := wantPlanItem(t, items, "mcp:local")
	if mcp.Action != appwire.ProvisionPlanAdd || !mcp.DefaultSelected {
		t.Fatalf("mcp:local = %+v, want a selected add", mcp)
	}
	if mcp.Advisory == "" {
		t.Fatal("mcp:local carries no stdio advisory")
	}
	if skill := wantPlanItem(t, items, "skill:review"); skill.Action != appwire.ProvisionPlanAdd || !skill.DefaultSelected {
		t.Fatalf("skill:review = %+v, want a selected add", skill)
	}
	if command := wantPlanItem(t, items, "command:hello"); command.Action != appwire.ProvisionPlanAdd || !command.DefaultSelected {
		t.Fatalf("command:hello = %+v, want a selected add", command)
	}
}

// TestProvisionPlan_ConflictsAndActiveImplicitProviders pins the conflict
// class: an item the host already holds differently is unselected by default
// but overwritable, and a host that already resolves an instance implicitly
// (an environment credential, or the keyless optional-bearer scheme) is a
// conflict rather than an add.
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

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	wantConflict := func(id string) {
		t.Helper()
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanConflict {
			t.Fatalf("%s action = %q, want conflict", id, item.Action)
		}
		if !item.CanOverwrite || item.DefaultOverwrite || item.DefaultSelected {
			t.Fatalf("%s overwrite = can %v default %v selected %v, want opt-in overwrite", id, item.CanOverwrite, item.DefaultOverwrite, item.DefaultSelected)
		}
	}
	// An authored entry the host defines differently.
	wantConflict("provider:lunaroute")
	// An instance the host already resolves from a live environment credential.
	wantConflict("provider:claude")
	// An implicit optional-bearer instance whose source is "none" is still a
	// live resolution the authored entry would shadow.
	wantConflict("provider:local-llm")
	// A stored API key the host already holds.
	wantConflict("cred:lunaroute")
	wantConflict("agents-doc")
	wantConflict("mcp:local")
	wantConflict("skill:review")
}

// TestProvisionPlan_SecretFreeResponse pins that no controller-held secret or
// raw document reaches the plan: not a stored key, not a literal providers.toml
// key, not credential JSON, and not an mcp.json env value.
func TestProvisionPlan_SecretFreeResponse(t *testing.T) {
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	body := string(raw)
	for name, secret := range map[string]string{
		"stored API key":     planAPIKeySecret,
		"providers.toml key": planProvidersSecret,
		"credential JSON":    planCredentialSecret,
		"mcp.json env value": planMCPEnvSecret,
	} {
		if strings.Contains(body, secret) {
			t.Fatalf("plan response carries the %s", name)
		}
	}
}

// TestProvisionPlan_RefusesBridgeOrigin pins the controller-local admission:
// a request a peer hub forwarded over its attach bridge is refused before any
// host is read or inspected.
func TestProvisionPlan_RefusesBridgeOrigin(t *testing.T) {
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
	ctx := withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)

	if _, err := fixture.provisioner.Plan(ctx, appwire.HostProvisionPlanParams{Name: "m4"}); err == nil {
		t.Fatal("bridge-originated Plan accepted, want InvalidParams")
	} else {
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}
	for _, call := range fixture.calls() {
		if call.method == appwire.MethodEvenerHostProvisionInspect {
			t.Fatal("refused bridge-originated plan still inspected the host")
		}
	}
}

// legacyPlanRemote is a hub that predates the provisioning bundle: it answers
// the v7 read methods in answers and refuses evener/host/provision/inspect.
func legacyPlanRemote(t *testing.T, answers map[string]any) (*appwire.Client, func() []hostAdminCall) {
	t.Helper()
	client, calls, _ := newScriptedAdminClient(t, func(method string, _ json.RawMessage) hostAdminReply {
		result, ok := answers[method]
		if !ok {
			refusal := appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "method not found"}
			return hostAdminReply{wireErr: &refusal}
		}
		return hostAdminReply{result: result}
	})
	return client, calls
}

// legacyPlanAnswers is the v7 read surface an older hub serves. The remote
// spells the instance "Vertex-Arc" although the controller's store key is
// lower-case, it resolves the implicit provider "poolside" with no credential
// source, and it holds a different AGENTS.md than the controller.
func legacyPlanAnswers() map[string]any {
	return map[string]any{
		appwire.MethodEvenerInstanceList: appwire.InstanceListResponse{
			Instances: []appwire.InstanceEntry{
				{Name: "Vertex-Arc", Auth: "api-key", ActiveSource: "none"},
			},
			AvailableProviders: []appwire.ProviderDescriptor{
				{
					ID:       "poolside",
					Auth:     "api-key",
					Implicit: true,
					Setup:    &appwire.InstanceEntry{Name: "poolside", Auth: "api-key", ActiveSource: "none"},
				},
			},
		},
		appwire.MethodEvenerMarketplaceList: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{
			{Name: "m", Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/repo"}},
			{Name: "local", Source: appwire.MarketplaceSourceInput{Kind: "directory", Path: "/remote/in-place"}},
		}},
		appwire.MethodEvenerPluginList: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{
			{Plugin: "p", Marketplace: "m", Enabled: true, AutoUpgrade: false},
		}},
		appwire.MethodEvenerSettingsAgentsDocGet: appwire.AgentsDocResponse{
			Path:    "/remote/AGENTS.md",
			Exists:  true,
			Content: "remote agents doc\n",
		},
		appwire.MethodEvenerLaunchGetLayer: appwire.LaunchConfigLayer{
			Model:      "gpt-x",
			Sandbox:    "none",
			SkillsDirs: []string{"/remote/skills"},
			TraceFile:  "/remote/trace.jsonl",
			Env:        map[string]string{"EDITOR": "vim", "HTTPS_PROXY": "http://proxy.internal:3128"},
		},
	}
}

// legacyHandshake is the attach handshake an older hub reports: its version,
// and no HostProvisionV1 feature.
func legacyHandshake(version string, provision bool) func(string, *appwire.Client) (appwire.InitializeResponse, bool) {
	return func(string, *appwire.Client) (appwire.InitializeResponse, bool) {
		return appwire.InitializeResponse{
			ServerInfo: appwire.ServerInfo{Version: version},
			Features:   appwire.FeatureSet{HostProvisionV1: provision},
		}, true
	}
}

// wantRequiresUpgrade fails t unless every named item is an unselectable,
// non-overwritable requires-upgrade row.
func wantRequiresUpgrade(t *testing.T, items map[string]appwire.ProvisionPlanItem, ids ...string) {
	t.Helper()
	for _, id := range ids {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanRequiresUpgrade {
			t.Fatalf("%s action = %q, want requires-upgrade", id, item.Action)
		}
		if item.CanSelect || item.DefaultSelected || item.CanOverwrite || item.DefaultOverwrite {
			t.Fatalf("%s = selectable %v default %v overwrite %v defaultOverwrite %v, want none",
				id, item.CanSelect, item.DefaultSelected, item.CanOverwrite, item.DefaultOverwrite)
		}
	}
}

// TestProvisionPlan_OlderRemoteWithoutFeatureDegradesCleanly pins the fallback
// for a host whose handshake does not advertise HostProvisionV1: the planner
// never sends inspect, providers and user files require an upgrade, and the
// categories the v7 reads do answer — credentials matched against the remote
// instance list, plugins, AGENTS.md, and portable launch defaults — still plan
// accurately.
func TestProvisionPlan_OlderRemoteWithoutFeatureDegradesCleanly(t *testing.T) {
	client, calls := legacyPlanRemote(t, legacyPlanAnswers())
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, legacyHandshake("0.9.0", false))
	// A key for an implicit provider the older host already resolves.
	if err := fixture.creds.Set("poolside", planAPIKeySecret); err != nil {
		t.Fatalf("seed implicit-provider key: %v", err)
	}

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan(older host): %v", err)
	}
	if resp.RemoteSupportsBundle {
		t.Fatal("older host reported RemoteSupportsBundle=true")
	}
	if resp.RemoteHubVersion != "0.9.0" {
		t.Fatalf("remote hub version = %q, want the handshake's 0.9.0", resp.RemoteHubVersion)
	}
	for _, call := range fixture.calls() {
		if call.method == appwire.MethodEvenerHostProvisionInspect {
			t.Fatal("a host whose handshake omits HostProvisionV1 was still sent inspect")
		}
	}

	items := planItemsByID(resp.Items)
	wantRequiresUpgrade(t, items,
		"provider:claude", "provider:local-llm", "provider:lunaroute", "provider:oai-jrv",
		"provider:vertex-arc", "provider-default",
	)
	wantRequiresUpgrade(t, items, "mcp:local", "skill:review", "command:hello")

	// The controller's lower-case key matches the host's mixed-case instance.
	vertex := wantPlanItem(t, items, "cred:vertex-arc")
	if vertex.Action != appwire.ProvisionPlanAdd || !vertex.CanSelect {
		t.Fatalf("cred:vertex-arc = %+v, want a selectable add", vertex)
	}
	if len(vertex.DependsOn) != 0 {
		t.Fatalf("cred:vertex-arc dependsOn = %v, want no provider dependency on a v7 host", vertex.DependsOn)
	}
	// A key for an implicit provider the host already resolves.
	poolside := wantPlanItem(t, items, "cred:poolside")
	if poolside.Action != appwire.ProvisionPlanAdd || !poolside.CanSelect {
		t.Fatalf("cred:poolside = %+v, want a selectable add", poolside)
	}
	// No instance on the host, and providers cannot be added there, so this
	// key must not promise anything.
	lunaroute := wantPlanItem(t, items, "cred:lunaroute")
	if lunaroute.Action != appwire.ProvisionPlanSkip || lunaroute.CanSelect {
		t.Fatalf("cred:lunaroute = %+v, want an unselectable skip", lunaroute)
	}

	if item := wantPlanItem(t, items, "marketplace:m"); item.Action != appwire.ProvisionPlanUnchanged {
		t.Fatalf("marketplace:m action = %q, want unchanged from the v7 listing", item.Action)
	}
	if item := wantPlanItem(t, items, "plugin:p@m"); item.Action != appwire.ProvisionPlanUnchanged {
		t.Fatalf("plugin:p@m action = %q, want unchanged from the v7 listing", item.Action)
	}
	if item := wantPlanItem(t, items, "marketplace:local"); item.Action != appwire.ProvisionPlanSkip {
		t.Fatalf("marketplace:local action = %q, want an unselectable skip", item.Action)
	}
	if item := wantPlanItem(t, items, "agents-doc"); item.Action != appwire.ProvisionPlanConflict {
		t.Fatalf("agents-doc action = %q, want conflict against the v7 digest", item.Action)
	}
	for _, id := range []string{"launch:model", "launch:sandbox", "launch:env"} {
		if item := wantPlanItem(t, items, id); item.Action != appwire.ProvisionPlanUnchanged {
			t.Fatalf("%s action = %q, want unchanged from the v7 launch layer", id, item.Action)
		}
	}
	if item := wantPlanItem(t, items, "launch:skills_dirs"); item.Action != appwire.ProvisionPlanSkip {
		t.Fatalf("launch:skills_dirs action = %q, want an unselectable skip", item.Action)
	}
}

// TestProvisionPlan_MethodNotFoundFallback pins the two ways a host that never
// answered a feature check still degrades: no handshake seam at all, and a
// handshake that advertises HostProvisionV1 while the method itself answers
// CodeMethodNotFound. Neither fails the plan.
func TestProvisionPlan_MethodNotFoundFallback(t *testing.T) {
	for name, handshake := range map[string]func(string, *appwire.Client) (appwire.InitializeResponse, bool){
		"no handshake seam":     nil,
		"advertised but absent": legacyHandshake("1.4.0", true),
	} {
		t.Run(name, func(t *testing.T) {
			client, calls := legacyPlanRemote(t, legacyPlanAnswers())
			fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, handshake)

			resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if resp.RemoteSupportsBundle {
				t.Fatal("host answering CodeMethodNotFound reported RemoteSupportsBundle=true")
			}
			items := planItemsByID(resp.Items)
			wantRequiresUpgrade(t, items, "provider:lunaroute")
			if item := wantPlanItem(t, items, "cred:vertex-arc"); item.Action != appwire.ProvisionPlanAdd || !item.CanSelect {
				t.Fatalf("cred:vertex-arc = %+v, want a selectable add", item)
			}
			// The inspect was attempted, and only then fell back.
			probed := false
			for _, call := range fixture.calls() {
				probed = probed || call.method == appwire.MethodEvenerHostProvisionInspect
			}
			if !probed {
				t.Fatal("plan never asked the host for its provisioning inventory")
			}
		})
	}
}

// TestProvisionPlan_LegacyInventoryScrubsAndFilters pins the synthesized
// inventory itself: clone-URL credentials are stripped, host-local launch
// fields and environment overlays are dropped, and the AGENTS.md answer is
// reduced to a digest.
func TestProvisionPlan_LegacyInventoryScrubsAndFilters(t *testing.T) {
	answers := legacyPlanAnswers()
	answers[appwire.MethodEvenerMarketplaceList] = appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{
		{
			Name:   "url-source",
			Source: appwire.MarketplaceSourceInput{Kind: "url", URL: "https://x-access-token:" + planAPIKeySecret + "@github.com/owner/repo"},
		},
		{
			Name:   "repo-source",
			Source: appwire.MarketplaceSourceInput{Kind: "url", Repo: "https://token:" + planAPIKeySecret + "@github.com/owner/repo"},
		},
	}}
	client, calls := legacyPlanRemote(t, answers)
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, nil)
	remote, err := fixture.provisioner.admin.remoteSourceFor("m4")
	if err != nil {
		t.Fatalf("remoteSourceFor: %v", err)
	}

	inspect, warnings := fixture.provisioner.legacyInventory(context.Background(), remote)
	if len(warnings) != 0 {
		t.Fatalf("healthy legacy host produced warnings: %v", warnings)
	}
	if len(inspect.Marketplaces) != 2 {
		t.Fatalf("legacy marketplaces = %+v, want both rows", inspect.Marketplaces)
	}
	if got, want := inspect.Marketplaces[0].Source.URL, hostprovision.ScrubURL(answers[appwire.MethodEvenerMarketplaceList].(appwire.MarketplaceListResponse).Marketplaces[0].Source.URL); got != want {
		t.Fatalf("legacy marketplace URL = %q, want scrubbed %q", got, want)
	}
	for _, entry := range inspect.Marketplaces {
		if strings.Contains(entry.Source.URL, planAPIKeySecret) || strings.Contains(entry.Source.Repo, planAPIKeySecret) {
			t.Fatalf("legacy marketplace %q carries its clone credentials", entry.Name)
		}
	}

	if inspect.LaunchGlobal == nil {
		t.Fatal("legacy launch layer missing")
	}
	if inspect.LaunchGlobal.TraceFile != "" {
		t.Fatalf("legacy launch carried host-local trace_file %q", inspect.LaunchGlobal.TraceFile)
	}
	if len(inspect.LaunchGlobal.SkillsDirs) != 0 {
		t.Fatalf("legacy launch carried host-local skills_dirs %v", inspect.LaunchGlobal.SkillsDirs)
	}
	if _, ok := inspect.LaunchGlobal.Env["HTTPS_PROXY"]; ok {
		t.Fatal("legacy launch carried the host's proxy route")
	}
	if inspect.LaunchGlobal.Env["EDITOR"] != "vim" {
		t.Fatalf("legacy launch env = %v, want EDITOR preserved", inspect.LaunchGlobal.Env)
	}

	if !inspect.AgentsDocExists || inspect.AgentsDocSHA256 != hostprovision.SHA256Hex([]byte("remote agents doc\n")) {
		t.Fatalf("legacy AGENTS.md = exists %v digest %q, want the remote document's digest", inspect.AgentsDocExists, inspect.AgentsDocSHA256)
	}

	auth := make(map[string]appwire.ProvisionAuthSummary, len(inspect.Auth))
	for _, entry := range inspect.Auth {
		auth[strings.ToLower(entry.Instance)] = entry
	}
	if entry, ok := auth["vertex-arc"]; !ok || entry.ActiveSource != "none" {
		t.Fatalf("legacy auth summaries = %+v, want the host's Vertex-Arc instance", inspect.Auth)
	}
	if entry, ok := auth["poolside"]; !ok || !entry.Implicit {
		t.Fatalf("legacy auth summaries = %+v, want the implicit poolside provider", inspect.Auth)
	}
}

// TestProvisionPlan_InspectFailurePropagates pins that only the host's
// method-not-found answer falls back: a real failure of the inventory read
// ends the plan instead of being papered over with an empty v7 inventory.
func TestProvisionPlan_InspectFailurePropagates(t *testing.T) {
	answers := legacyPlanAnswers()
	client, calls, _ := newScriptedAdminClient(t, func(method string, _ json.RawMessage) hostAdminReply {
		if method == appwire.MethodEvenerHostProvisionInspect {
			refusal := appwire.InvalidParams("inspect rejected the attached session")
			return hostAdminReply{wireErr: &refusal}
		}
		return hostAdminReply{result: answers[method]}
	})
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, legacyHandshake("1.4.0", true))

	_, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err == nil {
		t.Fatal("Plan succeeded through a failed inspect, want the failure")
	}
	assertWireCode(t, err, appwire.CodeInvalidParams)
	for _, call := range fixture.calls() {
		switch call.method {
		case appwire.MethodEvenerInstanceList, appwire.MethodEvenerLaunchGetLayer:
			t.Fatalf("a failed inspect still fell back to %s", call.method)
		}
	}
}

// TestProvisionPlan_ProviderDigestLookupFoldsCase pins case-folded provider
// conflict detection: the registry resolves provider ids case-insensitively,
// so an authored entry differing from the host's only in case is a conflict,
// never an add the host would refuse.
func TestProvisionPlan_ProviderDigestLookupFoldsCase(t *testing.T) {
	inspect := freshPlanInspect()
	inspect.Providers = []appwire.ProvisionProviderDigest{
		{Name: "LUNAROUTE", SHA256: strings.Repeat("a", 64)},
	}
	fixture := newProvisionPlanFixture(t, true, inspect)

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	item := wantPlanItem(t, planItemsByID(resp.Items), "provider:lunaroute")
	if item.Action != appwire.ProvisionPlanConflict {
		t.Fatalf("provider:lunaroute action = %q, want conflict against the host's LUNAROUTE entry", item.Action)
	}
}

// fullyPopulatedLaunchLayer sets every launchconfig.Layer field to a value its
// portability filters keep, so PortableLayerSubset copies everything it can
// carry.
func fullyPopulatedLaunchLayer() launchconfig.Layer {
	var layer launchconfig.Layer
	value := reflect.ValueOf(&layer).Elem()
	typ := value.Type()
	for i := 0; i < typ.NumField(); i++ {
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
	// Inline prompt text only travels with its inline mode.
	layer.SystemPromptMode = "inline"
	layer.SystemPromptAppendMode = "inline"
	return layer
}

// TestProvisionPlan_LaunchFieldsMatchPortableLayerSubset pins the closed
// planLaunchFields table to hostprovision.PortableLayerSubset: every row names
// a field the subset carries, and the subset carries no field without a row.
func TestProvisionPlan_LaunchFieldsMatchPortableLayerSubset(t *testing.T) {
	portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(fullyPopulatedLaunchLayer()))
	value := reflect.ValueOf(portable)
	pinned := make(map[string]bool, len(planLaunchFields))
	for _, field := range planLaunchFields {
		if pinned[field.field] {
			t.Fatalf("planLaunchFields names %q twice", field.field)
		}
		pinned[field.field] = true
		if !value.FieldByName(field.field).IsValid() {
			t.Fatalf("planLaunchFields names %q, which appwire.LaunchConfigLayer does not have", field.field)
		}
		if !launchValueSet(launchFieldValue(portable, field.field)) {
			t.Fatalf("planLaunchFields pins %q, but PortableLayerSubset did not carry it from a fully populated layer", field.field)
		}
	}
	typ := value.Type()
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if pinned[name] {
			continue
		}
		if launchValueSet(value.Field(i).Interface()) {
			t.Fatalf("PortableLayerSubset carries %q but planLaunchFields has no row for it", name)
		}
	}
}
