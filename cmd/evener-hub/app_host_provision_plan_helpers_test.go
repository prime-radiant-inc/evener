package hub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	hostspkg "primeradiant.com/evener/cmd/evener-hub/internal/hosts"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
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
	admin := hostspkg.NewAdminController(newRecordingBroadcaster(), hosts, sources)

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
	instances := newHubInstancesController(InstancesConfig{
		Registry:            auth.reg,
		ProvidersConfigPath: tomlPath,
		Auth:                auth,
	})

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

func nonInitMethods(calls []hostAdminCall) []string {
	var out []string
	for _, call := range calls {
		if call.method != appwire.MethodInitialize {
			out = append(out, call.method)
		}
	}
	return out
}
