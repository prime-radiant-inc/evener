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
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
	"primeradiant.com/evener/internal/credentials"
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

// planProvidersTOML authors the instances the local half of the plan reads:
// two custom instances, one implicit-style provider a remote host may already
// resolve, a Codex instance that carries a stored OAuth login, a provider that
// resolves its credential from the controller's store, and one entry holding a
// literal key the wire must never echo.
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

// provisionPlanOption adjusts the fixture's manager config before it is
// constructed, so a worker fixture can add the durable operation store.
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
			// The supplementary credential read repeats what the inventory
			// already reported, so each fixture's hand-built Auth entries stay
			// authoritative and a host that omits nothing gains nothing.
			return hostAdminReply{result: appwire.InstanceListResponse{}}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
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
		Name:          "m4",
		SSH:           "m4.example",
		Generation:    7,
		IncarnationID: "inc-7",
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

	fixture.provisioner = &hubHostProvisioner{
		hosts:      manager,
		admin:      admin,
		instances:  instances,
		plugins:    pluginsController,
		agentsDoc:  newAgentsDocStore(agentsDocPath(configRoot)),
		creds:      creds,
		configRoot: configRoot,
	}
	fixture.calls = calls
	fixture.creds = creds
	fixture.configRoot = configRoot
	fixture.manager = manager
	fixture.hostEntry = hosts.All()[0]
	return fixture
}

// seedPlanPlugins writes one portable git marketplace with one installed
// plugin, a second portable marketplace whose plugin is not installed, and one
// local-directory marketplace holding its own installed plugin, the
// portability and dependency classes.
func seedPlanPlugins(t *testing.T, pluginRoot string) {
	t.Helper()
	marketplaces := map[string]any{
		"m": map[string]any{
			"source":          map[string]any{"source": "github", "repo": "owner/repo"},
			"installLocation": filepath.Join(pluginRoot, "marketplaces", "m"),
		},
		"u": map[string]any{
			"source":          map[string]any{"source": "github", "repo": "owner/unchanged"},
			"installLocation": filepath.Join(pluginRoot, "marketplaces", "u"),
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
	registry := `{"version":2,"plugins":{"p@m":[{"installPath":"` + filepath.Join(pluginRoot, "plugins", "p") + `","version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"github","repo":"owner/repo"}}],"q@u":[{"installPath":"` + filepath.Join(pluginRoot, "plugins", "q") + `","version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"github","repo":"owner/unchanged"}}],"r@local":[{"installPath":"` + filepath.Join(pluginRoot, "plugins", "r") + `","version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"directory","path":"` + filepath.Join(pluginRoot, "in-place") + `"}}]}}`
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
		// A healthy host with no launch.toml still reports an empty portable
		// layer, exactly as the real inspector does.
		LaunchGlobal: &appwire.LaunchConfigLayer{},
		MCPServers:   []appwire.ProvisionDigestEntry{},
		Skills:       []appwire.ProvisionDigestEntry{},
		Commands:     []appwire.ProvisionDigestEntry{},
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
	defaultProvider := wantPlanItem(t, items, "provider-default")
	if !slices.Contains(defaultProvider.DependsOn, "provider:lunaroute") {
		t.Fatalf("provider-default dependsOn = %v, want provider:lunaroute so the default cannot be selected without the provider it names", defaultProvider.DependsOn)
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
	if !slices.Contains(oauth.DependsOn, "provider:oai-jrv") {
		t.Fatalf("cred:oai-jrv dependsOn = %v, want provider:oai-jrv so the sign-in follows the provider add", oauth.DependsOn)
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
	// The target already defines lunaroute, so the default needs no provider
	// added first and stays independently selectable.
	defaultProvider := wantPlanItem(t, items, "provider-default")
	if len(defaultProvider.DependsOn) != 0 {
		t.Fatalf("provider-default dependsOn = %v, want none when the target already defines the default provider", defaultProvider.DependsOn)
	}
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

// TestProvisionPlan_StoredKeySkippedWhenIncomingProviderSetsInlineKey pins the
// credential rows for providers this plan adds: an authored api_key or the
// credential header its transport writes its credential to outranks the
// target's credential store, so a stored key for that name is an unselectable
// skip. A supplemental credential header and an api_key_env expression leave
// the auth slot to the store, so those keys stay selected adds behind the
// provider add.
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
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
	tomlPath := filepath.Join(filepath.Dir(fixture.configRoot), "providers.toml")
	if err := os.WriteFile(tomlPath, []byte(providersTOML), 0o600); err != nil {
		t.Fatalf("author providers.toml: %v", err)
	}
	for _, name := range []string{"inline-key", "auth-header-key", "xapikey-key", "tenant-header-key", "env-key"} {
		if err := fixture.creds.Set(name, planAPIKeySecret); err != nil {
			t.Fatalf("seed %s key: %v", name, err)
		}
	}

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	for _, id := range []string{"cred:inline-key", "cred:auth-header-key", "cred:xapikey-key"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect || item.DefaultSelected {
			t.Fatalf("%s = %+v, want an unselectable skip because the incoming provider shadows the stored key", id, item)
		}
	}
	for _, name := range []string{"tenant-header-key", "env-key"} {
		stored := wantPlanItem(t, items, "cred:"+name)
		if stored.Action != appwire.ProvisionPlanAdd || !stored.DefaultSelected || !stored.CanSelect {
			t.Fatalf("cred:%s = %+v, want a selected add because the incoming provider leaves the auth slot to the store", name, stored)
		}
		if !slices.Contains(stored.DependsOn, "provider:"+name) {
			t.Fatalf("cred:%s dependsOn = %v, want provider:%s", name, stored.DependsOn, name)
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
				{Name: "Vertex-Arc", Auth: "gcp-adc", ActiveSource: "none"},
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
	// An older host cannot take the controller's custom Codex provider, so a
	// sign-in there has no instance to target.
	wantRequiresUpgrade(t, items, "cred:oai-jrv")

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

// TestProvisionPlan_MarketplaceAndPluginNamesMatchCaseSensitively pins the
// matching internal/plugins performs: a host that spells a marketplace or
// plugin differently from the controller holds a different registration, so
// the plan adds the controller's name and links its plugin to that add.
func TestProvisionPlan_MarketplaceAndPluginNamesMatchCaseSensitively(t *testing.T) {
	inspect := freshPlanInspect()
	inspect.Marketplaces = []appwire.MarketplaceEntry{{
		Name:   "M",
		Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/repo"},
	}}
	inspect.Plugins = []appwire.PluginEntry{{Plugin: "p", Marketplace: "M", Enabled: true, AutoUpgrade: false}}
	fixture := newProvisionPlanFixture(t, true, inspect)

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	marketplace := wantPlanItem(t, items, "marketplace:m")
	if marketplace.Action != appwire.ProvisionPlanAdd || !marketplace.DefaultSelected || !marketplace.CanSelect {
		t.Fatalf("marketplace:m = %+v, want a selected add beside the host's differently spelled M entry", marketplace)
	}
	plugin := wantPlanItem(t, items, "plugin:p@m")
	if plugin.Action != appwire.ProvisionPlanAdd || !plugin.DefaultSelected || !plugin.CanSelect {
		t.Fatalf("plugin:p@m = %+v, want a selected add of the controller's plugin name", plugin)
	}
	if !slices.Contains(plugin.DependsOn, "marketplace:m") {
		t.Fatalf("plugin:p@m dependsOn = %v, want marketplace:m", plugin.DependsOn)
	}
}

// TestProvisionPlan_LegacyPartialReadFailureSkipsOnlyFailedCategory pins the
// v7 fallback's fail-soft reads: a category the older host cannot answer is an
// explicit unselectable skip, never a misleading add or a false "no instance
// on the host", while every healthy sibling category still plans accurately.
func TestProvisionPlan_LegacyPartialReadFailureSkipsOnlyFailedCategory(t *testing.T) {
	answers := legacyPlanAnswers()
	delete(answers, appwire.MethodEvenerInstanceList)
	delete(answers, appwire.MethodEvenerSettingsAgentsDocGet)
	client, calls := legacyPlanRemote(t, answers)
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, legacyHandshake("0.9.0", false))

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan(partial v7 host): %v", err)
	}
	if len(resp.Warnings) == 0 {
		t.Fatal("a partial v7 read produced no warnings")
	}
	items := planItemsByID(resp.Items)
	if item := wantPlanItem(t, items, "agents-doc"); item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
		t.Fatalf("agents-doc = %+v, want an unselectable skip after its read failed", item)
	}
	credentials := 0
	for _, item := range resp.Items {
		if item.Category != appwire.ProvisionCategoryCredentials {
			continue
		}
		credentials++
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
			t.Fatalf("%s = %+v, want an unselectable skip after the instance list read failed", item.ID, item)
		}
	}
	if credentials == 0 {
		t.Fatal("plan carries no credential rows to check")
	}
	if item := wantPlanItem(t, items, "marketplace:m"); item.Action != appwire.ProvisionPlanUnchanged {
		t.Fatalf("marketplace:m action = %q, want unchanged from the healthy v7 listing", item.Action)
	}
	if item := wantPlanItem(t, items, "plugin:p@m"); item.Action != appwire.ProvisionPlanUnchanged {
		t.Fatalf("plugin:p@m action = %q, want unchanged from the healthy v7 listing", item.Action)
	}
	for _, id := range []string{"launch:model", "launch:sandbox", "launch:env"} {
		if item := wantPlanItem(t, items, id); item.Action != appwire.ProvisionPlanUnchanged {
			t.Fatalf("%s action = %q, want unchanged from the healthy v7 launch layer", id, item.Action)
		}
	}
}

// TestProvisionPlan_LegacyMarketplaceOrPluginReadFailureSkipsThoseCategories
// pins the two listing failures that share the plugin category: an unread
// marketplace list skips every plugin whose marketplace was never seen, while
// an unread plugin list skips the plugin rows and leaves marketplaces intact.
func TestProvisionPlan_LegacyMarketplaceOrPluginReadFailureSkipsThoseCategories(t *testing.T) {
	for name, missing := range map[string]string{
		"marketplaces": appwire.MethodEvenerMarketplaceList,
		"plugins":      appwire.MethodEvenerPluginList,
	} {
		t.Run(name, func(t *testing.T) {
			answers := legacyPlanAnswers()
			delete(answers, missing)
			client, calls := legacyPlanRemote(t, answers)
			fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, legacyHandshake("0.9.0", false))

			resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
			if err != nil {
				t.Fatalf("Plan(partial v7 host): %v", err)
			}
			if len(resp.Warnings) == 0 {
				t.Fatal("a partial v7 read produced no warnings")
			}
			items := planItemsByID(resp.Items)
			if item := wantPlanItem(t, items, "agents-doc"); item.Action != appwire.ProvisionPlanConflict {
				t.Fatalf("agents-doc action = %q, want the healthy v7 conflict", item.Action)
			}
			switch name {
			case "marketplaces":
				if item := wantPlanItem(t, items, "marketplace:m"); item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
					t.Fatalf("marketplace:m = %+v, want an unselectable skip after its read failed", item)
				}
				if item := wantPlanItem(t, items, "plugin:p@m"); item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
					t.Fatalf("plugin:p@m = %+v, want an unselectable skip because its marketplace was never seen", item)
				}
			case "plugins":
				if item := wantPlanItem(t, items, "plugin:p@m"); item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
					t.Fatalf("plugin:p@m = %+v, want an unselectable skip after its read failed", item)
				}
				if item := wantPlanItem(t, items, "marketplace:m"); item.Action != appwire.ProvisionPlanUnchanged {
					t.Fatalf("marketplace:m action = %q, want the healthy v7 comparison", item.Action)
				}
			}
		})
	}
}

// TestProvisionPlan_LegacyLaunchReadFailureSkipsPortableItems pins that an
// unread host launch layer leaves portable launch items unselectable instead
// of reporting them as adds against an empty layer.
func TestProvisionPlan_LegacyLaunchReadFailureSkipsPortableItems(t *testing.T) {
	answers := legacyPlanAnswers()
	delete(answers, appwire.MethodEvenerLaunchGetLayer)
	client, calls := legacyPlanRemote(t, answers)
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, legacyHandshake("0.9.0", false))

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan(partial v7 host): %v", err)
	}
	items := planItemsByID(resp.Items)
	for _, id := range []string{"launch:model", "launch:sandbox", "launch:env"} {
		if item := wantPlanItem(t, items, id); item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
			t.Fatalf("%s = %+v, want an unselectable skip after the launch layer read failed", id, item)
		}
	}
	if item := wantPlanItem(t, items, "agents-doc"); item.Action != appwire.ProvisionPlanConflict {
		t.Fatalf("agents-doc action = %q, want the healthy v7 conflict", item.Action)
	}
}

// TestProvisionPlan_LocalLaunchInlineEntriesAreSkipped pins that inline
// launch.toml mcps and enabled_plugins are reported as explicit unselectable
// skips, matching the other host-local launch fields.
func TestProvisionPlan_LocalLaunchInlineEntriesAreSkipped(t *testing.T) {
	enabledPlugins := []string{"p@m"}
	local := planLocalState{launch: launchconfig.Layer{
		MCPs:           []launchconfig.MCPServerSpec{{Name: "local", Command: "run"}},
		EnabledPlugins: &enabledPlugins,
	}}
	items := planItemsByID(planLaunchDefaults(local, planInventory{HostProvisionInspectResponse: freshPlanInspect()}))
	for _, id := range []string{"launch:mcps", "launch:enabled_plugins"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
			t.Fatalf("%s = %+v, want an unselectable skip", id, item)
		}
	}
}

// TestProvisionPlan_ProviderCredentialExpression pins the expression forms a
// providers.toml credential value may carry: the advisory fires for a $VAR
// reference or a $(command) expression, never for a literal.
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
// planLaunchFields table to hostprovision.PortableLayerSubset: every row reads
// a field the subset carries from a fully populated layer, and the subset
// carries no field without a row.
func TestProvisionPlan_LaunchFieldsMatchPortableLayerSubset(t *testing.T) {
	portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(fullyPopulatedLaunchLayer()))
	raw, err := json.Marshal(portable)
	if err != nil {
		t.Fatalf("marshal the fully populated portable layer: %v", err)
	}
	var carried map[string]json.RawMessage
	if err := json.Unmarshal(raw, &carried); err != nil {
		t.Fatalf("decode the fully populated portable layer: %v", err)
	}
	if len(carried) != len(planLaunchFields) {
		t.Fatalf("PortableLayerSubset carries %d fields from a fully populated layer, planLaunchFields pins %d", len(carried), len(planLaunchFields))
	}
	seen := make(map[uintptr]string, len(planLaunchFields))
	for _, field := range planLaunchFields {
		getter := reflect.ValueOf(field.get).Pointer()
		if previous, ok := seen[getter]; ok {
			t.Fatalf("planLaunchFields names %q twice", previous)
		}
		seen[getter] = field.name
		if !launchValueSet(field.get(portable)) {
			t.Fatalf("planLaunchFields pins %q, but PortableLayerSubset did not carry it from a fully populated layer", field.name)
		}
	}
}

// writeFreshProvidersToml authors an empty providers.toml, the state a host
// that never added a provider reports.
func writeFreshProvidersToml(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("schema = 2\n"), 0o600); err != nil {
		t.Fatalf("write fresh providers.toml: %v", err)
	}
}

// provisionPlanRealHub starts a real hub and returns the bridge client its
// provisioning inspect answers on, so a plan test compares against the
// inspector's own inventory instead of a hand-built one.
func provisionPlanRealHub(t *testing.T, cfg hubcore.WebConfig) *appwire.Client {
	t.Helper()
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(hub.Close)
	return dialProvisionBridge(t, hub)
}

// TestProvisionPlan_BundleInspectAdvertisesImplicitProviders pins that the
// bundle inventory carries the addressable implicit providers a fresh host
// resolves without an authored entry, so a key the host's credential write
// accepts is planned as an add instead of "no instance on the host".
func TestProvisionPlan_BundleInspectAdvertisesImplicitProviders(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	writeFreshProvidersToml(t, cfg.ProvidersConfigPath)
	if err := cfg.Registry.Reload(); err != nil {
		t.Fatalf("reload fresh registry: %v", err)
	}
	client := provisionPlanRealHub(t, cfg)
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, nil, nil)
	if err := fixture.creds.Set("openai", planAPIKeySecret); err != nil {
		t.Fatalf("seed openai key: %v", err)
	}

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	item := wantPlanItem(t, planItemsByID(resp.Items), "cred:openai")
	if item.Action != appwire.ProvisionPlanAdd || !item.DefaultSelected || !item.CanSelect {
		t.Fatalf("cred:openai = %+v, want a selected add against the host's implicit provider", item)
	}
	if len(item.DependsOn) != 0 {
		t.Fatalf("cred:openai dependsOn = %v, want no provider dependency for an already-resolvable instance", item.DependsOn)
	}
}

// TestProvisionPlan_CredentialSchemeEligibility pins the target scheme each
// credential writer accepts and the host sources it must skip: a key cannot
// land on a scheme that reads none, ADC, or an OAuth record, and a Google
// credential document reaches only a gcp-adc instance.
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
		"claude-key":  planAPIKeySecret,
		"local-none":  planAPIKeySecret,
		"copilot-key": planAPIKeySecret,
		"local-llm":   planCredentialJSON,
	} {
		if err := fixture.creds.Set(name, value); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	for _, id := range []string{"cred:lunaroute", "cred:claude-key", "cred:local-none", "cred:copilot-key", "cred:local-llm"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
			t.Fatalf("%s = %+v, want an unselectable skip for a scheme its writer refuses", id, item)
		}
	}
	// The same credential document reaches a gcp-adc instance, and stays an
	// opt-in add.
	vertex := wantPlanItem(t, items, "cred:vertex-arc")
	if vertex.Action != appwire.ProvisionPlanAdd || !vertex.CanSelect || vertex.DefaultSelected {
		t.Fatalf("cred:vertex-arc = %+v, want a selectable opt-in add", vertex)
	}
	if !slices.Contains(vertex.DependsOn, "provider:vertex-arc") {
		t.Fatalf("cred:vertex-arc dependsOn = %v, want provider:vertex-arc", vertex.DependsOn)
	}
}

// TestProvisionPlan_EmptyPlanSerializesItemsArray pins the attached plan's JSON
// shape: a host with nothing to plan carries "items": [], never null.
func TestProvisionPlan_EmptyPlanSerializesItemsArray(t *testing.T) {
	resp := appwire.HostProvisionPlanResponse{
		Items: planItems(planLocalState{}, planInventory{HostProvisionInspectResponse: freshPlanInspect()}, true),
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("empty plan JSON = %s, want an empty items array", raw)
	}
}

// TestProvisionPlan_PluginDependsOnConflictingMarketplace pins the plugin's
// dependency on its marketplace: a conflicting marketplace stays unselected
// until the operator opts into overwriting it, and a plugin from an unchanged
// marketplace is selected without a dependency.
func TestProvisionPlan_PluginDependsOnConflictingMarketplace(t *testing.T) {
	inspect := freshPlanInspect()
	inspect.Marketplaces = []appwire.MarketplaceEntry{
		{Name: "m", Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "other/repo"}},
		{Name: "u", Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/unchanged"}},
	}
	fixture := newProvisionPlanFixture(t, true, inspect)

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	if item := wantPlanItem(t, items, "marketplace:m"); item.Action != appwire.ProvisionPlanConflict {
		t.Fatalf("marketplace:m action = %q, want conflict against the host's different source", item.Action)
	}
	conflicting := wantPlanItem(t, items, "plugin:p@m")
	if !slices.Equal(conflicting.DependsOn, []string{"marketplace:m"}) {
		t.Fatalf("plugin:p@m dependsOn = %v, want marketplace:m", conflicting.DependsOn)
	}
	if conflicting.DefaultSelected || !conflicting.CanSelect {
		t.Fatalf("plugin:p@m selection = default %v selectable %v, want opt-in", conflicting.DefaultSelected, conflicting.CanSelect)
	}

	if item := wantPlanItem(t, items, "marketplace:u"); item.Action != appwire.ProvisionPlanUnchanged {
		t.Fatalf("marketplace:u action = %q, want unchanged", item.Action)
	}
	healthy := wantPlanItem(t, items, "plugin:q@u")
	if healthy.Action != appwire.ProvisionPlanAdd || !healthy.DefaultSelected {
		t.Fatalf("plugin:q@u = %+v, want a selected add", healthy)
	}
	if len(healthy.DependsOn) != 0 {
		t.Fatalf("plugin:q@u dependsOn = %v, want no dependency on an unchanged marketplace", healthy.DependsOn)
	}
}

// TestProvisionPlan_UnreadableHostLaunchLayerSkipsPortableFields pins that a
// host launch layer the inventory could not read is not treated as an empty
// one: every portable launch row is an unselectable skip, while a healthy host
// with an empty layer still plans adds.
func TestProvisionPlan_UnreadableHostLaunchLayerSkipsPortableFields(t *testing.T) {
	unread := freshPlanInspect()
	unread.LaunchGlobal = nil
	unread.Warnings = []string{"launch.toml: boom"}
	fixture := newProvisionPlanFixture(t, true, unread)

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	for _, id := range []string{"launch:model", "launch:sandbox", "launch:env"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect || item.DefaultSelected {
			t.Fatalf("%s = %+v, want an unselectable skip after the host's launch layer could not be read", id, item)
		}
	}

	healthy := newProvisionPlanFixture(t, true, freshPlanInspect())
	healthyResp, err := healthy.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan(healthy): %v", err)
	}
	healthyItems := planItemsByID(healthyResp.Items)
	for _, id := range []string{"launch:model", "launch:sandbox", "launch:env"} {
		item := wantPlanItem(t, healthyItems, id)
		if item.Action != appwire.ProvisionPlanAdd || !item.DefaultSelected {
			t.Fatalf("%s = %+v, want a selected add against an empty host layer", id, item)
		}
	}
}

// TestProvisionPlan_BundleInspectMalformedLaunchSkipsPortableFields pins the
// same skip through the real inspector: a malformed remote launch.toml leaves
// LaunchGlobal unset with a warning, and the plan must not treat that as an
// empty layer.
func TestProvisionPlan_BundleInspectMalformedLaunchSkipsPortableFields(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "launch.toml"), []byte("[broken\n"), 0o600); err != nil {
		t.Fatalf("write malformed launch.toml: %v", err)
	}
	client := provisionPlanRealHub(t, cfg)
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, nil, nil)

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	for _, id := range []string{"launch:model", "launch:sandbox", "launch:env"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect || item.DefaultSelected {
			t.Fatalf("%s = %+v, want an unselectable skip after the host's launch.toml failed to parse", id, item)
		}
	}
}

// TestProvisionPlan_CodexActionNeededNeedsTargetInstance pins that a Codex
// sign-in is only planned where the target can actually take it: an instance
// the host resolves as Codex, or a provider this plan adds. A same-named
// instance with another scheme and a host with neither is a skip.
func TestProvisionPlan_CodexActionNeededNeedsTargetInstance(t *testing.T) {
	local := planLocalState{
		listing: appwire.InstanceListResponse{Instances: []appwire.InstanceEntry{
			{Name: "oai-custom", Auth: "oauth-openai-codex", HasStoredOAuth: true},
		}},
	}

	t.Run("same name with another scheme", func(t *testing.T) {
		inspect := freshPlanInspect()
		inspect.Auth = []appwire.ProvisionAuthSummary{{Instance: "oai-custom", AuthScheme: "api-key", ActiveSource: "none"}}
		item := wantPlanItem(t, planItemsByID(planCredentials(local, planInventory{HostProvisionInspectResponse: inspect, supportsBundle: true}, nil, nil)), "cred:oai-custom")
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
			t.Fatalf("cred:oai-custom = %+v, want an unselectable skip", item)
		}
	})

	t.Run("no instance and no provider add", func(t *testing.T) {
		item := wantPlanItem(t, planItemsByID(planCredentials(local, planInventory{HostProvisionInspectResponse: freshPlanInspect(), supportsBundle: true}, nil, nil)), "cred:oai-custom")
		if item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
			t.Fatalf("cred:oai-custom = %+v, want an unselectable skip", item)
		}
	})

	t.Run("host resolves the Codex instance", func(t *testing.T) {
		inspect := freshPlanInspect()
		inspect.Auth = []appwire.ProvisionAuthSummary{{Instance: "oai-custom", AuthScheme: "oauth-openai-codex", ActiveSource: "none"}}
		item := wantPlanItem(t, planItemsByID(planCredentials(local, planInventory{HostProvisionInspectResponse: inspect, supportsBundle: true}, nil, nil)), "cred:oai-custom")
		if item.Action != appwire.ProvisionPlanActionNeeded || item.CanSelect {
			t.Fatalf("cred:oai-custom = %+v, want an unselectable action-needed", item)
		}
	})
}

// TestProvisionPlan_LegacyHostWithoutCodexInstanceRequiresUpgrade pins the
// older-host branch: a v7 target that lacks the custom Codex provider cannot
// provision it, so the sign-in is a requires-upgrade row, never an
// action-needed promise. A v7 target that already resolves the Codex instance
// still offers the sign-in.
func TestProvisionPlan_LegacyHostWithoutCodexInstanceRequiresUpgrade(t *testing.T) {
	answers := legacyPlanAnswers()
	answers[appwire.MethodEvenerInstanceList] = appwire.InstanceListResponse{
		Instances: []appwire.InstanceEntry{
			{Name: "Vertex-Arc", Auth: "gcp-adc", ActiveSource: "none"},
		},
	}
	client, calls := legacyPlanRemote(t, answers)
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, legacyHandshake("0.9.0", false))
	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	wantRequiresUpgrade(t, planItemsByID(resp.Items), "cred:oai-jrv")

	withCodex := legacyPlanAnswers()
	withCodex[appwire.MethodEvenerInstanceList] = appwire.InstanceListResponse{
		Instances: []appwire.InstanceEntry{
			{Name: "Vertex-Arc", Auth: "gcp-adc", ActiveSource: "none"},
			{Name: "oai-jrv", Auth: "oauth-openai-codex", ActiveSource: "none"},
		},
	}
	codexClient, codexCalls := legacyPlanRemote(t, withCodex)
	codexFixture := newProvisionPlanFixtureWithRemote(t, true, codexClient, codexCalls, legacyHandshake("0.9.0", false))
	codexResp, err := codexFixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan(with Codex instance): %v", err)
	}
	item := wantPlanItem(t, planItemsByID(codexResp.Items), "cred:oai-jrv")
	if item.Action != appwire.ProvisionPlanActionNeeded || item.CanSelect || item.InstanceName != "oai-jrv" {
		t.Fatalf("cred:oai-jrv = %+v, want an unselectable action-needed against the host's Codex instance", item)
	}
}

// TestProvisionPlan_ExplicitEmptyModelFallbacks pins that an explicit
// model_fallbacks = [] is a configured value: it survives the portable layer
// as a non-nil empty slice and compares as set, never as absent.
func TestProvisionPlan_ExplicitEmptyModelFallbacks(t *testing.T) {
	empty := func() *[]string {
		value := []string{}
		return &value
	}
	list := func(items ...string) *[]string { return &items }
	remote := func(fallbacks *[]string) planInventory {
		portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(launchconfig.Layer{ModelFallbacks: fallbacks}))
		inspected := appwire.HostProvisionInspectResponse{LaunchGlobal: &portable}
		return planInventory{HostProvisionInspectResponse: inspected}
	}
	item := func(local, host *[]string) appwire.ProvisionPlanItem {
		items := planItemsByID(planLaunchDefaults(
			planLocalState{launch: launchconfig.Layer{ModelFallbacks: local}},
			remote(host),
		))
		return wantPlanItem(t, items, "launch:model_fallbacks")
	}

	if got := item(empty(), nil); got.Action != appwire.ProvisionPlanAdd || !got.DefaultSelected {
		t.Fatalf("explicit empty controller vs unset host = %+v, want a selected add", got)
	}
	if got := item(empty(), empty()); got.Action != appwire.ProvisionPlanUnchanged {
		t.Fatalf("explicit empty controller vs explicit empty host = %+v, want unchanged", got)
	}
	for name, got := range map[string]appwire.ProvisionPlanItem{
		"controller list vs empty host": item(list("a"), empty()),
		"controller empty vs host list": item(empty(), list("a")),
	} {
		if got.Action != appwire.ProvisionPlanConflict || !got.CanOverwrite || got.DefaultOverwrite || got.DefaultSelected {
			t.Fatalf("%s = %+v, want an opt-in conflict", name, got)
		}
	}
}

// TestProvisionPlan_UnresolvedOpenAICompatibleIsNotConflict pins the
// distinction between a live keyless implicit instance and a setup-only
// provider the host advertises without a destination: only the live one
// conflicts with an authored entry, because the merge rule only protects an
// instance whose BaseURL is set.
func TestProvisionPlan_UnresolvedOpenAICompatibleIsNotConflict(t *testing.T) {
	const authored = `schema = 2

[providers.openai-compatible]
base = "openai-compatible"
base_url = "https://authored.example/v1"
api_key_env = ["AUTHORED_KEY"]
`
	plan := func(t *testing.T, env map[string]string) appwire.ProvisionPlanItem {
		t.Helper()
		cfg, _ := provisionTestConfig(t, env)
		client := provisionPlanRealHub(t, cfg)
		fixture := newProvisionPlanFixtureWithRemote(t, true, client, nil, nil)
		tomlPath := filepath.Join(filepath.Dir(fixture.configRoot), "providers.toml")
		if err := os.WriteFile(tomlPath, []byte(authored), 0o600); err != nil {
			t.Fatalf("author openai-compatible: %v", err)
		}
		resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		return wantPlanItem(t, planItemsByID(resp.Items), "provider:openai-compatible")
	}

	unresolved := plan(t, nil)
	if unresolved.Action != appwire.ProvisionPlanAdd || !unresolved.DefaultSelected || !unresolved.CanSelect {
		t.Fatalf("unresolved openai-compatible = %+v, want a selected add", unresolved)
	}
	live := plan(t, map[string]string{"OPENAI_COMPATIBLE_BASE_URL": "https://local.example/v1"})
	if live.Action != appwire.ProvisionPlanConflict || !live.CanOverwrite || live.DefaultOverwrite || live.DefaultSelected {
		t.Fatalf("live openai-compatible = %+v, want an opt-in conflict", live)
	}
}

// TestProvisionPlan_BundleInspectorCategoryWarningsSkipUnreadCategories pins
// that a bundle inspector's category-level read failure degrades only the
// category it could not read: an unread mcp.json is an unselectable skip while
// the healthy user-file siblings still plan adds.
func TestProvisionPlan_BundleInspectorCategoryWarningsSkipUnreadCategories(t *testing.T) {
	cfg, _ := provisionTestConfig(t, nil)
	if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "mcp.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatalf("write malformed mcp.json: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(cfg.LaunchConfigRoot, "skills", "review")); err != nil {
		t.Fatalf("remove remote skill: %v", err)
	}
	if err := os.Remove(filepath.Join(cfg.LaunchConfigRoot, "commands", "hello.md")); err != nil {
		t.Fatalf("remove remote command: %v", err)
	}
	if err := os.Remove(filepath.Join(cfg.LaunchConfigRoot, agent.UserDocFile)); err != nil {
		t.Fatalf("remove remote agents doc: %v", err)
	}
	client := provisionPlanRealHub(t, cfg)
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, nil, nil)

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	mcp := wantPlanItem(t, items, "mcp:local")
	if mcp.Action != appwire.ProvisionPlanSkip || mcp.CanSelect || mcp.DefaultSelected {
		t.Fatalf("mcp:local = %+v, want an unselectable skip after its category was unread", mcp)
	}
	if !slices.ContainsFunc(resp.Warnings, func(warning string) bool {
		return strings.HasPrefix(warning, "mcp.json:")
	}) {
		t.Fatalf("plan warnings = %v, want the inspector's mcp.json failure", resp.Warnings)
	}
	for _, id := range []string{"skill:review", "command:hello", "agents-doc"} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanAdd || !item.DefaultSelected {
			t.Fatalf("%s = %+v, want a selected add from a healthy sibling category", id, item)
		}
	}
}

// TestProvisionPlan_InvalidLocalMCPServerSchemaSkipsWithoutLeakingValues pins
// that a controller mcp.json entry the runtime's own validator refuses is an
// unselectable skip, that a healthy sibling still plans, and that the refused
// entry's values never reach the plan.
func TestProvisionPlan_InvalidLocalMCPServerSchemaSkipsWithoutLeakingValues(t *testing.T) {
	const brokenArgs = "secret-bad-args-sentinel"
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
	body := `{"mcpServers":{` +
		`"broken":{"command":"run","args":"` + brokenArgs + `"},` +
		`"healthy":{"command":"ok"}}}`
	if err := os.WriteFile(filepath.Join(fixture.configRoot, "mcp.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("author mcp.json: %v", err)
	}

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	broken := wantPlanItem(t, items, "mcp:broken")
	if broken.Action != appwire.ProvisionPlanSkip || broken.CanSelect || broken.DefaultSelected {
		t.Fatalf("mcp:broken = %+v, want an unselectable skip for an entry the runtime schema refuses", broken)
	}
	healthy := wantPlanItem(t, items, "mcp:healthy")
	if healthy.Action != appwire.ProvisionPlanAdd || !healthy.DefaultSelected || !healthy.CanSelect {
		t.Fatalf("mcp:healthy = %+v, want a selected add beside the refused entry", healthy)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if strings.Contains(string(raw), brokenArgs) {
		t.Fatalf("plan response carries the refused mcp.json value %q", brokenArgs)
	}
}

// TestProvisionPlan_InventoryWarningsSkipOnlyTheirCategory pins the warning
// prefix each category-level inspector failure maps to, and that a per-item
// warning (a broken skill beside healthy ones) does not degrade its category.
func TestProvisionPlan_InventoryWarningsSkipOnlyTheirCategory(t *testing.T) {
	local := planLocalState{
		mcpServers: map[string]json.RawMessage{"local": json.RawMessage(`{"command":"run"}`)},
		skills:     []hostprovision.LocalSkill{{Name: "review", SHA256: "skill-digest"}},
		commands:   []hostprovision.LocalCommand{{Name: "hello", SHA256: "command-digest"}},
		marketplaces: []appwire.MarketplaceEntry{{
			Name:   "m",
			Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/repo"},
		}},
		plugins:   []appwire.PluginEntry{{Plugin: "p", Marketplace: "m", Enabled: true}},
		agentsDoc: appwire.AgentsDocResponse{Exists: true, Content: "local agents doc\n"},
	}
	all := []string{"mcp:local", "skill:review", "command:hello", "marketplace:m", "plugin:p@m", "agents-doc"}
	itemsFor := func(warnings ...string) map[string]appwire.ProvisionPlanItem {
		inventory := planInventory{HostProvisionInspectResponse: freshPlanInspect()}
		inventory.Warnings = warnings
		populateBundleReadErrors(&inventory)
		items := planUserFiles(local, inventory)
		items = append(items, planPlugins(local, inventory)...)
		items = append(items, planAgentsDoc(local, inventory)...)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := itemsFor(tc.warning)
			skipped := make(map[string]bool, len(tc.skipped))
			for _, id := range tc.skipped {
				skipped[id] = true
				item := wantPlanItem(t, items, id)
				if item.Action != appwire.ProvisionPlanSkip || item.CanSelect {
					t.Fatalf("%s = %+v, want an unselectable skip", id, item)
				}
			}
			for _, id := range all {
				if skipped[id] {
					continue
				}
				if item := wantPlanItem(t, items, id); item.Action == appwire.ProvisionPlanSkip {
					t.Fatalf("%s was skipped by the unrelated warning %q", id, tc.warning)
				}
			}
		})
	}

	t.Run("per-item warning", func(t *testing.T) {
		items := itemsFor(`skill "broken": unreadable`)
		for _, id := range all {
			if item := wantPlanItem(t, items, id); item.Action == appwire.ProvisionPlanSkip {
				t.Fatalf("%s was skipped by a per-item warning", id)
			}
		}
	})
}

// TestProvisionPlan_InlinePromptConflictsWithFileBackedRemotePrompt pins that
// an inline controller prompt never silently replaces a file-backed host
// prompt: the host's file path does not travel, but its mode does, so every
// prompt item is an opt-in conflict and the path stays off the wire.
func TestProvisionPlan_InlinePromptConflictsWithFileBackedRemotePrompt(t *testing.T) {
	const (
		promptPath = "/remote/private/system-prompt.md"
		appendPath = "/remote/private/append-prompt.md"
	)
	local := planLocalState{launch: launchconfig.Layer{
		SystemPromptMode:       "inline",
		SystemPromptText:       "controller prompt",
		SystemPromptAppendMode: "inline",
		SystemPromptAppendText: "controller append",
	}}
	remoteLayer := launchconfig.Layer{
		SystemPromptMode: "file",
		SystemPromptFile: promptPath,
		SystemPromptText: "remote inline text must not travel",
		// A legacy append list with no mode is file-backed once merged.
		SystemPromptAppend:     []string{appendPath},
		SystemPromptAppendText: "remote append text must not travel",
	}
	portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(remoteLayer))
	inspect := freshPlanInspect()
	inspect.LaunchGlobal = &portable
	resp := appwire.HostProvisionPlanResponse{
		Items: planItems(local, planInventory{HostProvisionInspectResponse: inspect}, true),
	}
	items := planItemsByID(resp.Items)
	for _, id := range []string{
		"launch:system_prompt_mode",
		"launch:system_prompt_text",
		"launch:system_prompt_append_mode",
		"launch:system_prompt_append_text",
	} {
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanConflict || !item.CanOverwrite || item.DefaultOverwrite || item.DefaultSelected {
			t.Fatalf("%s = %+v, want an opt-in conflict against the file-backed prompt", id, item)
		}
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	for _, leaked := range []string{promptPath, appendPath} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("plan response carries the host's prompt path %q", leaked)
		}
	}
}

// TestProvisionPlan_DoesNotBlockLocalRequestsOnSameConnection pins that a plan
// whose remote inventory is slow leaves the browser connection's serial worker
// free: a local request on the same connection answers before the remote
// inspect is released.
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
			t.Fatalf("local request beside a pending plan: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a local request waited behind the plan's pending remote inspect")
	}
	select {
	case err := <-plan:
		t.Fatalf("plan answered before its remote inspect was released: %v", err)
	default:
	}
	openGate()
	select {
	case err := <-plan:
		if err != nil {
			t.Fatalf("plan after releasing its remote inspect: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("plan never answered after its remote inspect was released")
	}
}

// TestProvisionPlan_RedactedWireDigestMatchAllowsOverwrite pins that a matching
// redacted wire digest cannot prove an entry is unchanged: the digest omits
// credential and secret URL values, so a provider, top-level model glob, or MCP
// server that scrubbed something must stay overwritable instead of collapsing
// to an unselectable unchanged row.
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

	tomlPath := filepath.Join(filepath.Dir(fixture.configRoot), "providers.toml")
	if err := os.WriteFile(tomlPath, []byte(providersTOML), 0o600); err != nil {
		t.Fatalf("author providers.toml: %v", err)
	}
	mcpRaw := json.RawMessage(`{"command":"run","env":{"TOKEN":"` + mcpSecret + `"}}`)
	if err := os.WriteFile(filepath.Join(fixture.configRoot, "mcp.json"), []byte(`{"mcpServers":{"local":`+string(mcpRaw)+`}}`), 0o600); err != nil {
		t.Fatalf("author mcp.json: %v", err)
	}
	layer, _, err := registry.ReadConfigFile(tomlPath)
	if err != nil {
		t.Fatalf("read authored providers.toml: %v", err)
	}

	providerDigest, err := hostprovision.ProviderDigest("lunaroute", layer.Providers["lunaroute"])
	if err != nil {
		t.Fatalf("digest authored provider: %v", err)
	}
	plainDigest, err := hostprovision.ProviderDigest("claude", layer.Providers["claude"])
	if err != nil {
		t.Fatalf("digest plain provider: %v", err)
	}
	globDigest, err := hostprovision.TopGlobsDigest(layer.TopGlobs)
	if err != nil {
		t.Fatalf("digest authored globs: %v", err)
	}
	mcpDigest, err := hostprovision.MCPServerWireDigest(mcpRaw)
	if err != nil {
		t.Fatalf("digest authored mcp server: %v", err)
	}
	inspect = freshPlanInspect()
	inspect.Providers = []appwire.ProvisionProviderDigest{
		{Name: "lunaroute", SHA256: providerDigest},
		{Name: "claude", SHA256: plainDigest},
	}
	inspect.ProviderGlobsSHA256 = globDigest
	inspect.MCPServers = []appwire.ProvisionDigestEntry{{Name: "local", SHA256: mcpDigest}}

	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	wantOverwritable := func(id string) {
		t.Helper()
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanConflict {
			t.Fatalf("%s action = %q, want conflict against a redacted wire digest match", id, item.Action)
		}
		if !item.CanSelect || item.DefaultSelected || !item.CanOverwrite || item.DefaultOverwrite {
			t.Fatalf("%s = selectable %v default %v overwrite %v defaultOverwrite %v, want opt-in",
				id, item.CanSelect, item.DefaultSelected, item.CanOverwrite, item.DefaultOverwrite)
		}
	}
	wantUnchanged := func(id string) {
		t.Helper()
		item := wantPlanItem(t, items, id)
		if item.Action != appwire.ProvisionPlanUnchanged || item.CanSelect {
			t.Fatalf("%s = %+v, want unchanged when no value was redacted", id, item)
		}
	}
	wantOverwritable("provider:lunaroute")
	wantOverwritable("provider-globs")
	wantOverwritable("mcp:local")
	wantUnchanged("provider:claude")

	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	body := string(raw)
	for name, value := range map[string]string{
		"provider wire digest": providerDigest,
		"plain wire digest":    plainDigest,
		"top glob wire digest": globDigest,
		"mcp wire digest":      mcpDigest,
		"provider secret":      providerSecret,
		"top glob secret":      globSecret,
		"mcp env secret":       mcpSecret,
	} {
		if strings.Contains(body, value) {
			t.Fatalf("plan response carries the %s", name)
		}
	}
}

// TestProvisionPlan_OlderBundleInspectSupplementedForPromptModesAndImplicitCreds
// pins the supplement for a target that advertises HostProvisionV1 but whose
// inspect omits prompt modes and addressable implicit providers: the planner
// reads launch/getLayer and instance/list itself, never lets the host's prompt
// path or text travel, and degrades only the ambiguous rows when those reads
// fail.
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
	build := func(t *testing.T, failSupplement bool, configure func(*appwire.HostProvisionInspectResponse, *provisionPlanFixture)) *provisionPlanFixture {
		t.Helper()
		inspect := freshPlanInspect()
		inspect.LaunchGlobal = &appwire.LaunchConfigLayer{}
		inspect.Auth = []appwire.ProvisionAuthSummary{}
		layer := appwire.LaunchConfigLayer{
			SystemPromptMode: "file",
			SystemPromptFile: promptPath,
			SystemPromptText: remotePrompt,
			// A legacy append list with no mode is file-backed once merged.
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
					refusal := appwire.InternalError("launch layer unavailable")
					return hostAdminReply{wireErr: &refusal}
				}
				return hostAdminReply{result: layer}
			case appwire.MethodEvenerInstanceList:
				if failSupplement {
					refusal := appwire.InternalError("instance list unavailable")
					return hostAdminReply{wireErr: &refusal}
				}
				return hostAdminReply{result: listing}
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		})
		fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, nil)
		if err := os.WriteFile(filepath.Join(fixture.configRoot, "launch.toml"), []byte(localLaunch), 0o600); err != nil {
			t.Fatalf("author inline launch.toml: %v", err)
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
		resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if !resp.RemoteSupportsBundle {
			t.Fatal("a supplemented bundle host reported RemoteSupportsBundle=false")
		}
		items := planItemsByID(resp.Items)
		for _, id := range []string{
			"launch:system_prompt_mode", "launch:system_prompt_text",
			"launch:system_prompt_append_mode", "launch:system_prompt_append_text",
		} {
			item := wantPlanItem(t, items, id)
			if item.Action != appwire.ProvisionPlanConflict || !item.CanSelect || item.DefaultSelected || !item.CanOverwrite || item.DefaultOverwrite {
				t.Fatalf("%s = %+v, want an opt-in conflict from the supplemented file-backed mode", id, item)
			}
		}
		openai := wantPlanItem(t, items, "cred:openai")
		if openai.Action != appwire.ProvisionPlanAdd || !openai.DefaultSelected || !openai.CanSelect {
			t.Fatalf("cred:openai = %+v, want a selected add from the supplementary instance list", openai)
		}
		sent := make(map[string]bool, len(fixture.calls()))
		for _, call := range fixture.calls() {
			sent[call.method] = true
		}
		for _, method := range []string{appwire.MethodEvenerLaunchGetLayer, appwire.MethodEvenerInstanceList} {
			if !sent[method] {
				t.Fatalf("plan never sent %s", method)
			}
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		for _, leaked := range []string{promptPath, appendPath, remotePrompt} {
			if strings.Contains(string(raw), leaked) {
				t.Fatalf("plan response carries the host's prompt value %q", leaked)
			}
		}
	})

	t.Run("supplementary read failure", func(t *testing.T) {
		fixture := build(t, true, nil)
		resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		items := planItemsByID(resp.Items)
		for _, id := range []string{
			"launch:system_prompt_mode", "launch:system_prompt_text",
			"launch:system_prompt_append_mode", "launch:system_prompt_append_text",
			"cred:openai",
		} {
			item := wantPlanItem(t, items, id)
			if item.Action != appwire.ProvisionPlanSkip || item.CanSelect || item.DefaultSelected {
				t.Fatalf("%s = %+v, want an unselectable skip after the supplementary read failed", id, item)
			}
		}
		for _, id := range []string{"launch:model", "launch:sandbox", "provider:lunaroute", "mcp:local"} {
			item := wantPlanItem(t, items, id)
			if item.Action != appwire.ProvisionPlanAdd || !item.DefaultSelected || !item.CanSelect {
				t.Fatalf("%s = %+v, want a healthy add beside the failed supplementary read", id, item)
			}
		}
		if len(resp.Warnings) == 0 {
			t.Fatal("failed supplementary reads produced no warnings")
		}
	})

	t.Run("writes-refused host still reads implicit providers", func(t *testing.T) {
		fixture := build(t, false, func(inspect *appwire.HostProvisionInspectResponse, fixture *provisionPlanFixture) {
			inspect.ProvidersWritesRefused = true
			tomlPath := filepath.Join(filepath.Dir(fixture.configRoot), "providers.toml")
			authored := planProvidersTOML + "\n[providers.openai]\nbase = \"openai\"\n"
			if err := os.WriteFile(tomlPath, []byte(authored), 0o600); err != nil {
				t.Fatalf("author openai override: %v", err)
			}
		})
		resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		sent := make(map[string]bool, len(fixture.calls()))
		for _, call := range fixture.calls() {
			sent[call.method] = true
		}
		if !sent[appwire.MethodEvenerInstanceList] {
			t.Fatal("plan never sent the supplementary instance list for a writes-refused host's omitted implicit provider")
		}
		items := planItemsByID(resp.Items)
		provider := wantPlanItem(t, items, "provider:openai")
		if provider.Action != appwire.ProvisionPlanSkip || provider.CanSelect {
			t.Fatalf("provider:openai = %+v, want an unselectable skip because the host refuses providers.toml writes", provider)
		}
		credential := wantPlanItem(t, items, "cred:openai")
		if credential.Action != appwire.ProvisionPlanAdd || !credential.DefaultSelected || !credential.CanSelect {
			t.Fatalf("cred:openai = %+v, want a selected add discovered through the supplementary instance list", credential)
		}
	})
}

// authorPlanProvidersTOML replaces the fixture's authored providers.toml and
// reloads the registry, so one test's plan reads the authored layer and the
// instance listing of the same file.
func authorPlanProvidersTOML(t *testing.T, fixture *provisionPlanFixture, body string) {
	t.Helper()
	path := fixture.provisioner.instances.providersConfigPath
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("author providers.toml: %v", err)
	}
	if err := fixture.provisioner.instances.reg.Reload(); err != nil {
		t.Fatalf("reload providers.toml: %v", err)
	}
}

// TestProvisionPlan_BrokenLocalProviderIsUnselectable pins that an authored
// providers.toml entry the registry isolated (LoadError set) is never planned
// as a selectable add: the host would receive a stanza this controller itself
// could not load.
func TestProvisionPlan_BrokenLocalProviderIsUnselectable(t *testing.T) {
	fixture := newProvisionPlanFixture(t, true, freshPlanInspect())
	authorPlanProvidersTOML(t, fixture, planProvidersTOML+`
[providers.broken-gw]
base = "no-such-base"
`)
	resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	items := planItemsByID(resp.Items)
	healthy := wantPlanItem(t, items, "provider:lunaroute")
	if healthy.Action != appwire.ProvisionPlanAdd || !healthy.DefaultSelected || !healthy.CanSelect {
		t.Fatalf("provider:lunaroute = %+v, want a selected add", healthy)
	}
	broken := wantPlanItem(t, items, "provider:broken-gw")
	if broken.Action != appwire.ProvisionPlanSkip || broken.CanSelect || broken.DefaultSelected {
		t.Fatalf("provider:broken-gw = %+v, want an unselectable skip", broken)
	}
}

// TestProvisionPlan_CredentialFollowsConflictingProvider pins the destination
// fence's planner half: a credential whose same-named provider the host already
// defines differently is not selected by default, so a run cannot push the
// controller's key to a destination the host resolved itself.
func TestProvisionPlan_CredentialFollowsConflictingProvider(t *testing.T) {
	t.Run("conflicting provider clears the credential default and adds the dependency", func(t *testing.T) {
		inspect := freshPlanInspect()
		inspect.Providers = []appwire.ProvisionProviderDigest{{Name: "lunaroute", SHA256: strings.Repeat("a", 64)}}
		inspect.Auth = []appwire.ProvisionAuthSummary{{Instance: "lunaroute", AuthScheme: "api-key", ActiveSource: "none"}}
		fixture := newProvisionPlanFixture(t, true, inspect)
		resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		items := planItemsByID(resp.Items)
		provider := wantPlanItem(t, items, "provider:lunaroute")
		if provider.Action != appwire.ProvisionPlanConflict {
			t.Fatalf("provider:lunaroute action = %q, want conflict", provider.Action)
		}
		cred := wantPlanItem(t, items, "cred:lunaroute")
		if cred.Action != appwire.ProvisionPlanAdd || cred.DefaultSelected || !cred.CanSelect {
			t.Fatalf("cred:lunaroute = %+v, want a selectable add that is not selected by default", cred)
		}
		if !slices.Contains(cred.DependsOn, "provider:lunaroute") {
			t.Fatalf("cred:lunaroute dependsOn = %v, want provider:lunaroute", cred.DependsOn)
		}
	})

	t.Run("unchanged provider keeps the credential selected without a dependency", func(t *testing.T) {
		probe := newProvisionPlanFixture(t, true, freshPlanInspect())
		layer, _, err := registry.ReadConfigFile(probe.provisioner.instances.providersConfigPath)
		if err != nil {
			t.Fatalf("read authored providers.toml: %v", err)
		}
		digest, err := hostprovision.ProviderDigest("lunaroute", layer.Providers["lunaroute"])
		if err != nil {
			t.Fatalf("digest authored provider: %v", err)
		}
		inspect := freshPlanInspect()
		inspect.Providers = []appwire.ProvisionProviderDigest{{Name: "lunaroute", SHA256: digest}}
		inspect.Auth = []appwire.ProvisionAuthSummary{{Instance: "lunaroute", AuthScheme: "api-key", ActiveSource: "none"}}
		fixture := newProvisionPlanFixture(t, true, inspect)
		resp, err := fixture.provisioner.Plan(context.Background(), appwire.HostProvisionPlanParams{Name: "m4"})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		items := planItemsByID(resp.Items)
		if provider := wantPlanItem(t, items, "provider:lunaroute"); provider.Action != appwire.ProvisionPlanUnchanged {
			t.Fatalf("provider:lunaroute action = %q, want unchanged", provider.Action)
		}
		cred := wantPlanItem(t, items, "cred:lunaroute")
		if cred.Action != appwire.ProvisionPlanAdd || !cred.DefaultSelected || !cred.CanSelect {
			t.Fatalf("cred:lunaroute = %+v, want a selected add", cred)
		}
		if len(cred.DependsOn) != 0 {
			t.Fatalf("cred:lunaroute dependsOn = %v, want none for an unchanged provider", cred.DependsOn)
		}
	})
}
