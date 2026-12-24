package hub

// TestHostProvisionTwoHubE2E is PR 4's end-to-end proof: two real hubs, built
// through NewWebServer, each with its own state, config, and plugin roots,
// connected by a real loopback bridge. The controller plans and runs
// evener/host/provision against the remote and the assertions read the remote
// hub's own disk and its live RPCs, not a scripted stand-in. The one external
// program is git, for the local marketplace both hubs clone.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
)

// The values below are both the fixtures' real content and the sentinels the
// end-to-end run must never copy into a durable record.
const (
	twoHubHostName   = "managed-host"
	twoHubGatewayKey = "sk-twohub-gateway-key-4f19"
	twoHubGoogleKey  = "twohub-google-private-key-id-8b27"
	twoHubGoogleMail = "twohub-svc@example.iam.gserviceaccount.com"
	twoHubCodexToken = "twohub-codex-refresh-token-63bd"
	twoHubMCPToken   = "twohub-mcp-session-token-c05a"

	twoHubMarketplace = "acme"
	twoHubPlugin      = "widget"
	twoHubSandbox     = "workspace-write"
	twoHubLocalSkill  = "my-skill"
	twoHubLocalCmd    = "greet.md"

	twoHubPollInterval     = 10 * time.Millisecond
	twoHubOperationTimeout = 2 * time.Minute
)

// twoHubControllerProvidersTOML is the controller's authored layer: the
// gateway with one custom model, the two implicit-auth instances, and the
// default pointer the plan carries as its own item.
const twoHubControllerProvidersTOML = `schema = 2
default = "gw"

[providers.gw]
base = "openai"

[providers.gw.models."gw-custom"]
context_window = 131072
max_output_tokens = 8192
reasoning = true

[providers.gcp-inst]
base = "google-vertex"

[providers.codex-inst]
base = "openai-codex"
`

// twoHubLaunchTOML carries one portable field and one host-local path list:
// only the sandbox travels, and skills_dirs is reported as unselectable.
const twoHubLaunchTOML = `sandbox = "workspace-write"
skills_dirs = ["/local/only"]
`

// twoHubAgentsDoc is the controller's personal instructions.
const twoHubAgentsDoc = "Controller standing instructions for the managed host.\n"

// twoHubRemoteAgentsDoc is the edit written on the remote's disk to create the
// AGENTS.md conflict the last step resolves, first refusing overwrite and then
// asking for it.
const twoHubRemoteAgentsDoc = "Remote host's own instructions, edited in place.\n"

// twoHubProvisionFixture is one controller/remote pair plus every path a
// disk-level assertion names.
type twoHubProvisionFixture struct {
	controller              *appwire.Client
	remote                  *appwire.Client
	hostEntry               hostreg.Host
	controllerConfig        string
	remoteConfig            string
	controllerState         string
	remoteState             string
	remoteCredsPath         string
	controllerProvidersPath string
	remoteProvidersPath     string
	opsStorePath            string
	privateKeyPEM           string
	serviceAccount          string
}

// newTwoHubProvisionFixture builds both hubs, seeds the controller's seven
// provisioning categories, and returns the pair.
func newTwoHubProvisionFixture(t *testing.T) *twoHubProvisionFixture {
	t.Helper()
	serviceAccount, privateKeyPEM := twoHubServiceAccountJSON(t)
	fx := &twoHubProvisionFixture{
		serviceAccount: serviceAccount,
		privateKeyPEM:  privateKeyPEM,
	}

	// The controller: its registry reads the authored providers.toml and the
	// store the plan and the worker both read credentials from.
	fx.controllerState = t.TempDir()
	fx.controllerConfig = t.TempDir()
	controllerPlugins := t.TempDir()
	controllerProvidersPath := filepath.Join(t.TempDir(), "providers.toml")
	twoHubWriteFile(t, controllerProvidersPath, twoHubControllerProvidersTOML, 0o600)
	fx.controllerProvidersPath = controllerProvidersPath
	controllerCreds := twoHubCredentials(t, filepath.Join(t.TempDir(), "credentials.toml"))
	if err := controllerCreds.Set("gw", twoHubGatewayKey); err != nil {
		t.Fatalf("seed gateway key: %v", err)
	}
	if err := controllerCreds.Set("gcp-inst", serviceAccount); err != nil {
		t.Fatalf("seed Google credential: %v", err)
	}
	codexRecord := makeOAuthRecord("codex-inst", "codex@example.com")
	codexRecord.RefreshToken = twoHubCodexToken
	if err := authopenai.SaveAuth(fx.controllerState, "codex-inst", codexRecord); err != nil {
		t.Fatalf("seed Codex OAuth record: %v", err)
	}
	twoHubWriteFile(t, filepath.Join(fx.controllerConfig, agent.UserDocFile), twoHubAgentsDoc, 0o600)
	twoHubWriteFile(t, filepath.Join(fx.controllerConfig, "launch.toml"), twoHubLaunchTOML, 0o600)
	twoHubWriteFile(t, filepath.Join(fx.controllerConfig, "mcp.json"),
		`{"mcpServers":{"srv-a":{"command":"mcp-srv-a-binary","env":{"TOKEN":"`+twoHubMCPToken+`"}}}}`, 0o600)
	twoHubWriteFile(t, filepath.Join(fx.controllerConfig, "skills", twoHubLocalSkill, "SKILL.md"), "skill body\n", 0o600)
	twoHubWriteFile(t, filepath.Join(fx.controllerConfig, "skills", twoHubLocalSkill, "run.sh"), "#!/bin/sh\nexit 0\n", 0o755)
	twoHubWriteFile(t, filepath.Join(fx.controllerConfig, "commands", twoHubLocalCmd), "Greet the operator.\n", 0o600)

	// The remote: a fresh hubs whose roots hold none of the controller's state.
	fx.remoteState = t.TempDir()
	fx.remoteConfig = t.TempDir()
	remotePlugins := t.TempDir()
	remoteProvidersPath := filepath.Join(t.TempDir(), "providers.toml")
	twoHubWriteFile(t, remoteProvidersPath, "schema = 2\n", 0o600)
	fx.remoteProvidersPath = remoteProvidersPath
	fx.remoteCredsPath = filepath.Join(t.TempDir(), "credentials.toml")
	remoteCreds := twoHubCredentials(t, fx.remoteCredsPath)
	remoteCfg := hubcore.WebConfig{
		HubStateRoot:        fx.remoteState,
		LaunchConfigRoot:    fx.remoteConfig,
		UserConfigRoot:      fx.remoteConfig,
		PluginRoot:          remotePlugins,
		ProvidersConfigPath: remoteProvidersPath,
		Registry:            newTestRegistry(t, fx.remoteState, remoteProvidersPath, remoteCreds, nil),
		CredsStore:          remoteCreds,
		CredentialsPath:     remoteCreds.Path(),
		HubBootID:           "two-hub-remote-boot",
	}
	remoteSrv, _ := newHubRPCTestServerWithWeb(t, testWebConfig(t, remoteCfg))
	fx.remote = dialProvisionBridge(t, remoteSrv)

	// The controller's own hub, wired the way runMain wires a remote host: the
	// live registry, the attached-only lookups, and the dial seam that hands
	// out the bridge channel this test opened.
	hostRegistry, hostEntry := twoHubHostRegistry(t)
	fx.hostEntry = hostEntry
	opsStore, err := hostops.Open(hostops.StorePath(fx.controllerState), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatalf("open operation store: %v", err)
	}
	fx.opsStorePath = hostops.StorePath(fx.controllerState)
	controllerCfg := hubcore.WebConfig{
		HubStateRoot:               fx.controllerState,
		LaunchConfigRoot:           fx.controllerConfig,
		UserConfigRoot:             fx.controllerConfig,
		PluginRoot:                 controllerPlugins,
		ProvidersConfigPath:        controllerProvidersPath,
		Registry:                   newTestRegistry(t, fx.controllerState, controllerProvidersPath, controllerCreds, nil),
		CredsStore:                 controllerCreds,
		CredentialsPath:            controllerCreds.Path(),
		RemoteHosts:                []hostreg.Host{fx.hostEntry},
		RemoteHostRegistry:         hostRegistry,
		RemoteHostClient:           func(context.Context, string) (*appwire.Client, error) { return fx.remote, nil },
		RemoteHostClientIfAttached: func(string) (*appwire.Client, bool) { return fx.remote, true },
		RemoteHostOnline:           func(string) bool { return true },
		RemoteHostOpsStore:         opsStore,
		HubBootID:                  "two-hub-controller-boot",
	}
	controllerSrv, _ := newHubRPCTestServerWithWeb(t, testWebConfig(t, controllerCfg))
	fx.controller = dialHubRPCInitialized(t, controllerSrv)

	// The controller's marketplace is a real local bare git repository holding
	// one plugin, registered and installed through the controller's own RPCs.
	marketplaceURL := twoHubBareMarketplace(t)
	twoHubCall[appwire.MarketplaceListResponse](t, fx.controller, appwire.MethodEvenerMarketplaceAdd,
		appwire.MarketplaceAddParams{Name: twoHubMarketplace, Source: appwire.MarketplaceSourceInput{
			Kind: "url", URL: marketplaceURL,
		}})
	twoHubCall[appwire.PluginListResponse](t, fx.controller, appwire.MethodEvenerPluginInstall,
		appwire.PluginRefParams{Plugin: twoHubPlugin, Marketplace: twoHubMarketplace})
	twoHubCall[appwire.PluginListResponse](t, fx.controller, appwire.MethodEvenerPluginSetAutoUpgrade,
		appwire.PluginSetAutoUpgradeParams{Plugin: twoHubPlugin, Marketplace: twoHubMarketplace, AutoUpgrade: true})
	return fx
}

// twoHubHostRegistry seeds the one configured host and returns both the live
// registry the server reads and the entry the plan and run pin: the identity
// is whatever the registry minted, never a number this test chose.
func twoHubHostRegistry(t *testing.T) (*hostreg.Registry, hostreg.Host) {
	t.Helper()
	reg, err := hostreg.New([]hostreg.Host{{Name: twoHubHostName, SSH: "managed.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	entries := reg.All()
	if len(entries) != 1 {
		t.Fatalf("seeded %d hosts, want exactly the configured one", len(entries))
	}
	return reg, entries[0]
}

// twoHubCredentials loads a credential store over a file of its own.
func twoHubCredentials(t *testing.T, path string) *credentials.Store {
	t.Helper()
	store, err := credentials.LoadStore(path)
	if err != nil {
		t.Fatalf("LoadStore(%s): %v", path, err)
	}
	return store
}

// twoHubServiceAccountJSON builds a real service-account document: the
// credentialJson writer parses its key exactly the way Google's signer will, so
// the fixture's key must be a usable RSA key.
func twoHubServiceAccountJSON(t *testing.T) (doc, privateKeyPEM string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	privateKeyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	body, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "twohub-e2e",
		"private_key_id": twoHubGoogleKey,
		"private_key":    privateKeyPEM,
		"client_email":   twoHubGoogleMail,
		"client_id":      "109876543210987654321",
		"token_uri":      "https://oauth2.googleapis.com/token",
	})
	if err != nil {
		t.Fatalf("encode service account: %v", err)
	}
	return string(body), privateKeyPEM
}

// twoHubBareMarketplace builds a real marketplace repository holding one plugin
// and clones it bare, both with git, so the controller and the remote each
// clone it from the filesystem alone.
func twoHubBareMarketplace(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "marketplace")
	twoHubWriteFile(t, filepath.Join(repo, ".claude-plugin", "marketplace.json"),
		`{"name":"acme","owner":{"name":"twohub"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`, 0o644)
	twoHubWriteFile(t, filepath.Join(repo, "plugins", twoHubPlugin, ".claude-plugin", "plugin.json"),
		`{"name":"`+twoHubPlugin+`","version":"1.0.0"}`, 0o644)
	twoHubWriteFile(t, filepath.Join(repo, "plugins", twoHubPlugin, "README.md"), "widget plugin\n", 0o644)
	gittest.Run(t, repo, "init", "-q", "-b", "main")
	gittest.Run(t, repo, "add", "-A")
	gittest.Run(t, repo, "commit", "-q", "-m", "marketplace")
	bare := filepath.Join(base, "marketplace.git")
	gittest.Run(t, base, "clone", "-q", "--bare", repo, bare)
	return bare
}

// twoHubCall sends one request through the given hub connection and fails on a
// transport or typed error.
func twoHubCall[Resp any](t *testing.T, client *appwire.Client, method string, params any) Resp {
	t.Helper()
	var out Resp
	if err := client.Request(context.Background(), method, params, &out); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return out
}

// twoHubPlan asks the controller for the host's dry run.
func twoHubPlan(t *testing.T, fx *twoHubProvisionFixture) appwire.HostProvisionPlanResponse {
	t.Helper()
	return twoHubCall[appwire.HostProvisionPlanResponse](t, fx.controller,
		appwire.MethodEvenerHostProvisionPlan, appwire.HostProvisionPlanParams{Name: fx.hostEntry.Name})
}

// twoHubPlanItem names one plan row, failing when the plan does not carry it.
func twoHubPlanItem(t *testing.T, plan appwire.HostProvisionPlanResponse, id string) appwire.ProvisionPlanItem {
	t.Helper()
	for _, item := range plan.Items {
		if item.ID == id {
			return item
		}
	}
	ids := make([]string, 0, len(plan.Items))
	for _, item := range plan.Items {
		ids = append(ids, item.ID)
	}
	t.Fatalf("plan has no item %q; got %v (warnings %v)", id, ids, plan.Warnings)
	return appwire.ProvisionPlanItem{}
}

// twoHubRun admits one durable provisioning run and returns its record id.
func twoHubRun(t *testing.T, fx *twoHubProvisionFixture, operationID string, selections []appwire.ProvisionSelection) appwire.HostProvisionRunResponse {
	t.Helper()
	resp := twoHubCall[appwire.HostProvisionRunResponse](t, fx.controller, appwire.MethodEvenerHostProvisionRun,
		appwire.HostProvisionRunParams{
			Name:          fx.hostEntry.Name,
			OperationID:   operationID,
			Generation:    fx.hostEntry.Generation,
			IncarnationID: fx.hostEntry.IncarnationID,
			Selections:    selections,
		})
	if resp.ID == "" {
		t.Fatalf("admitted run for %q has no record id: %+v", operationID, resp)
	}
	return resp
}

// twoHubAwaitOperation polls evener/host/operations until the record reaches a
// terminal state, waiting on timers rather than sleeping.
func twoHubAwaitOperation(t *testing.T, fx *twoHubProvisionFixture, id string) appwire.OperationRecord {
	t.Helper()
	deadline := time.Now().Add(twoHubOperationTimeout)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	for {
		var listing appwire.HostOperationsResponse
		err := fx.controller.Request(ctx, appwire.MethodEvenerHostOperations, appwire.HostOperationsParams{
			Name: fx.hostEntry.Name, ID: id, Latest: true,
		}, &listing)
		if err == nil {
			for _, record := range listing.Operations {
				if record.ID != id {
					continue
				}
				switch record.State {
				case appwire.OperationStateComplete, appwire.OperationStateFailed,
					appwire.OperationStateInterrupted, appwire.OperationStateOrphanUnverified:
					return record
				}
			}
		} else if ctx.Err() != nil {
			t.Fatalf("poll operation %s: %v", id, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation %s did not reach a terminal state within %s", id, twoHubOperationTimeout)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("operation %s did not reach a terminal state: %v", id, ctx.Err())
		case <-time.After(twoHubPollInterval):
		}
	}
}

// twoHubWriteFile writes one fixture file, creating its parents.
func twoHubWriteFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// twoHubFileMode reads one file's permission bits.
func twoHubFileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

// twoHubSentinelUnder walks root for any regular file whose bytes contain the
// sentinel, so an assertion can prove a secret never reached a tree at all.
func twoHubSentinelUnder(t *testing.T, root, sentinel string) string {
	t.Helper()
	found := ""
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || found != "" {
			return walkErr
		}
		if entry.IsDir() || !entry.Type().IsRegular() {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil && strings.Contains(string(data), sentinel) {
			found = path
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return found
}

// twoHubSecrets is every value the run handles, so one scan can prove a plan
// response or a durable record carries none of them.
func (fx *twoHubProvisionFixture) twoHubSecrets() map[string]string {
	return map[string]string{
		"gateway key":    twoHubGatewayKey,
		"Google key id":  twoHubGoogleKey,
		"Google key PEM": fx.privateKeyPEM,
		"Codex token":    twoHubCodexToken,
		"mcp.json token": twoHubMCPToken,
	}
}

// assertNoSecrets fails t when what carries any of the fixture's secrets.
func assertNoSecrets(t *testing.T, what, text string, secrets map[string]string) {
	t.Helper()
	for name, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Fatalf("%s carries the %s", what, name)
		}
	}
}

func TestHostProvisionTwoHubE2E(t *testing.T) {
	fx := newTwoHubProvisionFixture(t)

	// Step 1: the plan over the controller's seven seeded categories.
	plan := twoHubPlan(t, fx)
	if !plan.Attached || !plan.RemoteSupportsBundle {
		t.Fatalf("plan attached=%v supportsBundle=%v, want an attached bundle-speaking host", plan.Attached, plan.RemoteSupportsBundle)
	}
	type wantItem struct {
		action          appwire.ProvisionPlanAction
		canSelect       bool
		defaultSelected bool
	}
	want := map[string]wantItem{
		"provider:gw":         {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"provider:gcp-inst":   {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"provider:codex-inst": {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"provider-default":    {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"cred:gw":             {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"cred:gcp-inst":       {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: false},
		"cred:codex-inst":     {action: appwire.ProvisionPlanActionNeeded},
		"marketplace:acme":    {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"plugin:widget@acme":  {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"agents-doc":          {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"launch:sandbox":      {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"launch:skills_dirs":  {action: appwire.ProvisionPlanSkip},
		"mcp:srv-a":           {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"skill:my-skill":      {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
		"command:greet":       {action: appwire.ProvisionPlanAdd, canSelect: true, defaultSelected: true},
	}
	for id, expectation := range want {
		item := twoHubPlanItem(t, plan, id)
		if item.Action != expectation.action {
			t.Fatalf("plan %s action = %q, want %q (reason %q)", id, item.Action, expectation.action, item.Reason)
		}
		if item.CanSelect != expectation.canSelect {
			t.Fatalf("plan %s canSelect = %v, want %v", id, item.CanSelect, expectation.canSelect)
		}
		if item.Action == appwire.ProvisionPlanAdd && item.DefaultSelected != expectation.defaultSelected {
			t.Fatalf("plan %s defaultSelected = %v, want %v", id, item.DefaultSelected, expectation.defaultSelected)
		}
	}
	if item := twoHubPlanItem(t, plan, "launch:skills_dirs"); item.CanSelect {
		t.Fatalf("launch:skills_dirs canSelect = true, want the local path list unselectable")
	}
	if item := twoHubPlanItem(t, plan, "cred:codex-inst"); item.InstanceName != "codex-inst" {
		t.Fatalf("cred:codex-inst instanceName = %q, want the instance the sign-in targets", item.InstanceName)
	}
	if deps := twoHubPlanItem(t, plan, "provider-default").DependsOn; len(deps) != 1 || deps[0] != "provider:gw" {
		t.Fatalf("provider-default dependsOn = %v, want [provider:gw]", deps)
	}

	// The plan itself is secret-free.
	rawPlan, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	assertNoSecrets(t, "the plan response", string(rawPlan), fx.twoHubSecrets())

	// Step 2: run every selectable add, opting into the Google credential.
	var selections []appwire.ProvisionSelection
	for _, item := range plan.Items {
		if item.Action != appwire.ProvisionPlanAdd || !item.CanSelect {
			continue
		}
		selections = append(selections, appwire.ProvisionSelection{ID: item.ID})
	}
	if len(selections) == 0 {
		t.Fatal("plan selected nothing to provision")
	}
	run := twoHubRun(t, fx, "twohub-provision-run", selections)
	record := twoHubAwaitOperation(t, fx, run.ID)
	if record.State != appwire.OperationStateComplete {
		t.Fatalf("provision run state = %q, want complete (result %+v, report %+v)", record.State, record.Result, record.Provision)
	}
	report := record.Provision
	if report == nil {
		t.Fatalf("complete provision run carries no report: %+v", record)
	}
	if report.Failed != 0 {
		t.Fatalf("provision report has %d failures: %+v", report.Failed, report.Items)
	}
	wantResults := map[string]appwire.ProvisionResultAction{
		"provider:gw":         appwire.ProvisionResultAdded,
		"provider:gcp-inst":   appwire.ProvisionResultAdded,
		"provider:codex-inst": appwire.ProvisionResultAdded,
		"provider-default":    appwire.ProvisionResultAdded,
		"cred:gw":             appwire.ProvisionResultAdded,
		"cred:gcp-inst":       appwire.ProvisionResultAdded,
		"marketplace:acme":    appwire.ProvisionResultAdded,
		"plugin:widget@acme":  appwire.ProvisionResultAdded,
		"agents-doc":          appwire.ProvisionResultAdded,
		"launch:sandbox":      appwire.ProvisionResultAdded,
		"mcp:srv-a":           appwire.ProvisionResultAdded,
		"skill:my-skill":      appwire.ProvisionResultAdded,
		"command:greet":       appwire.ProvisionResultAdded,
	}
	for id, action := range wantResults {
		if item := recordItem(t, report, id); item.Action != action {
			t.Fatalf("report %s action = %q, want %q (reason %q)", id, item.Action, action, item.Reason)
		}
	}

	// Step 3: the remote hub's own disk and live RPCs.
	remoteLayer := twoHubRemoteProvidersLayer(t, fx)
	if remoteLayer.Default != "gw" {
		t.Fatalf("remote default = %q, want gw", remoteLayer.Default)
	}
	gateway, ok := remoteLayer.Providers["gw"]
	if !ok {
		t.Fatalf("remote providers.toml has no gw entry: %v", remoteLayer.Providers)
	}
	if gateway.Base != "openai" {
		t.Fatalf("remote gw base = %q, want openai", gateway.Base)
	}
	model, ok := gateway.Models["gw-custom"]
	if !ok {
		t.Fatalf("remote gw has no gw-custom model: %v", gateway.Models)
	}
	if model.Caps.ContextWindow == nil || *model.Caps.ContextWindow != 131072 {
		t.Fatalf("remote gw-custom context_window = %v, want 131072", model.Caps.ContextWindow)
	}
	if model.Caps.MaxOutputTokens == nil || *model.Caps.MaxOutputTokens != 8192 {
		t.Fatalf("remote gw-custom max_output_tokens = %v, want 8192", model.Caps.MaxOutputTokens)
	}
	if model.Caps.Reasoning == nil || !*model.Caps.Reasoning {
		t.Fatalf("remote gw-custom reasoning = %v, want true", model.Caps.Reasoning)
	}

	remoteInstances := twoHubCall[appwire.InstanceListResponse](t, fx.remote, appwire.MethodEvenerInstanceList, appwire.EmptyParams{})
	gatewayRow, ok := twoHubInstanceRow(remoteInstances, "gw")
	if !ok {
		t.Fatalf("remote instance list has no gw: %+v", remoteInstances.Instances)
	}
	if gatewayRow.Auth != registry.AuthBearer {
		t.Fatalf("remote gw auth = %q, want %q", gatewayRow.Auth, registry.AuthBearer)
	}
	if !gatewayRow.IsDefault {
		t.Fatalf("remote gw is not the default instance")
	}

	// credentials.toml holds the stored gateway key and Google document, is
	// owner-only, and never gained a Codex OAuth record.
	remoteStore := twoHubCredentials(t, fx.remoteCredsPath)
	if got, ok := remoteStore.Get("gw"); !ok || got != twoHubGatewayKey {
		t.Fatalf("remote credentials.toml gateway key = %q, %v; want the pushed stored key", got, ok)
	}
	if got, ok := remoteStore.Get("gcp-inst"); !ok || got != fx.serviceAccount {
		t.Fatalf("remote credentials.toml Google document did not hold the pushed service account")
	}
	if mode := twoHubFileMode(t, fx.remoteCredsPath); mode != 0o600 {
		t.Fatalf("remote credentials.toml mode = %o, want 600", mode)
	}
	codexStatus := twoHubCall[appwire.AuthStatusResponse](t, fx.remote, appwire.MethodEvenerAuthStatus,
		appwire.AuthStatusParams{Provider: "codex-inst"})
	if codexStatus.HasStoredOAuth {
		t.Fatalf("remote codex-inst reports a stored OAuth record the run must never copy")
	}
	if leaked := twoHubSentinelUnder(t, fx.remoteState, twoHubCodexToken); leaked != "" {
		t.Fatalf("remote state root carries the Codex refresh token in %s", leaked)
	}

	remotePluginsListing := twoHubCall[appwire.PluginListResponse](t, fx.remote, appwire.MethodEvenerPluginList, appwire.EmptyParams{})
	remotePlugin, ok := twoHubPluginRow(remotePluginsListing, twoHubPlugin, twoHubMarketplace)
	if !ok {
		t.Fatalf("remote plugin list has no %s@%s: %+v", twoHubPlugin, twoHubMarketplace, remotePluginsListing.Plugins)
	}
	if !remotePlugin.Enabled || !remotePlugin.AutoUpgrade {
		t.Fatalf("remote plugin enabled=%v autoUpgrade=%v, want both true", remotePlugin.Enabled, remotePlugin.AutoUpgrade)
	}

	if got := twoHubReadFile(t, filepath.Join(fx.remoteConfig, agent.UserDocFile)); got != twoHubAgentsDoc {
		t.Fatalf("remote AGENTS.md = %q, want the controller's bytes", got)
	}
	remoteLaunch, err := launchconfig.LoadLayer(filepath.Join(fx.remoteConfig, "launch.toml"))
	if err != nil {
		t.Fatalf("load remote launch.toml: %v", err)
	}
	if remoteLaunch.Sandbox != twoHubSandbox {
		t.Fatalf("remote launch.toml sandbox = %q, want %q", remoteLaunch.Sandbox, twoHubSandbox)
	}
	if len(remoteLaunch.SkillsDirs) != 0 {
		t.Fatalf("remote launch.toml carries controller-local skills_dirs %v", remoteLaunch.SkillsDirs)
	}
	remoteMCPPath := filepath.Join(fx.remoteConfig, "mcp.json")
	if mode := twoHubFileMode(t, remoteMCPPath); mode != 0o600 {
		t.Fatalf("remote mcp.json mode = %o, want 600", mode)
	}
	if got := twoHubReadFile(t, remoteMCPPath); !strings.Contains(got, "srv-a") || !strings.Contains(got, twoHubMCPToken) {
		t.Fatalf("remote mcp.json does not hold the pushed server: %s", got)
	}
	if mode := twoHubFileMode(t, filepath.Join(fx.remoteConfig, "skills", twoHubLocalSkill, "run.sh")); mode&0o100 == 0 {
		t.Fatalf("remote skills/%s/run.sh mode = %o, want the executable bit", twoHubLocalSkill, mode)
	}
	if got := twoHubReadFile(t, filepath.Join(fx.remoteConfig, "commands", twoHubLocalCmd)); got != "Greet the operator.\n" {
		t.Fatalf("remote commands/%s = %q, want the controller's bytes", twoHubLocalCmd, got)
	}

	// The durable record holds none of the values the run handled.
	opsRAW := twoHubReadFile(t, fx.opsStorePath)
	assertNoSecrets(t, "the durable record", opsRAW, fx.twoHubSecrets())

	// Step 4: a second plan proves the whole flow idempotent: what the run
	// wrote reads back unchanged, except the two rows that can never be proven
	// from a digest (a stored credential and a redacted MCP body) and the two
	// the host cannot take.
	replan := twoHubPlan(t, fx)
	wantReplan := map[string]appwire.ProvisionPlanAction{
		"provider:gw":         appwire.ProvisionPlanUnchanged,
		"provider:gcp-inst":   appwire.ProvisionPlanUnchanged,
		"provider:codex-inst": appwire.ProvisionPlanUnchanged,
		"provider-default":    appwire.ProvisionPlanUnchanged,
		"cred:gw":             appwire.ProvisionPlanConflict,
		"cred:gcp-inst":       appwire.ProvisionPlanConflict,
		"cred:codex-inst":     appwire.ProvisionPlanActionNeeded,
		"marketplace:acme":    appwire.ProvisionPlanUnchanged,
		"plugin:widget@acme":  appwire.ProvisionPlanUnchanged,
		"agents-doc":          appwire.ProvisionPlanUnchanged,
		"launch:sandbox":      appwire.ProvisionPlanUnchanged,
		"launch:skills_dirs":  appwire.ProvisionPlanSkip,
		"mcp:srv-a":           appwire.ProvisionPlanConflict,
		"skill:my-skill":      appwire.ProvisionPlanUnchanged,
		"command:greet":       appwire.ProvisionPlanUnchanged,
	}
	for id, action := range wantReplan {
		if item := twoHubPlanItem(t, replan, id); item.Action != action {
			t.Fatalf("second plan %s action = %q, want %q (reason %q)", id, item.Action, action, item.Reason)
		}
	}

	// Step 5: a remote AGENTS.md edit is a conflict the operator resolves.
	twoHubWriteFile(t, filepath.Join(fx.remoteConfig, agent.UserDocFile), twoHubRemoteAgentsDoc, 0o600)
	conflictPlan := twoHubPlan(t, fx)
	docItem := twoHubPlanItem(t, conflictPlan, "agents-doc")
	if docItem.Action != appwire.ProvisionPlanConflict || !docItem.CanOverwrite || docItem.DefaultOverwrite || docItem.DefaultSelected {
		t.Fatalf("edited remote AGENTS.md plan = %+v, want an opt-in overwrite conflict", docItem)
	}

	// Overwrite refused: the remote's own edit wins.
	refused := twoHubRun(t, fx, "twohub-agents-refuse", []appwire.ProvisionSelection{{ID: "agents-doc"}})
	refusedRecord := twoHubAwaitOperation(t, fx, refused.ID)
	if refusedRecord.State != appwire.OperationStateComplete || refusedRecord.Provision == nil {
		t.Fatalf("overwrite-refused run state = %q, want complete with a report", refusedRecord.State)
	}
	if item := recordItem(t, refusedRecord.Provision, "agents-doc"); item.Action != appwire.ProvisionResultSkipped {
		t.Fatalf("overwrite-refused agents-doc action = %q, want skipped", item.Action)
	}
	if got := twoHubReadFile(t, filepath.Join(fx.remoteConfig, agent.UserDocFile)); got != twoHubRemoteAgentsDoc {
		t.Fatalf("overwrite-refused run replaced the remote AGENTS.md with %q", got)
	}

	// Overwrite requested: the controller's copy replaces the remote one.
	accepted := twoHubRun(t, fx, "twohub-agents-overwrite", []appwire.ProvisionSelection{{ID: "agents-doc", Overwrite: true}})
	acceptedRecord := twoHubAwaitOperation(t, fx, accepted.ID)
	if acceptedRecord.State != appwire.OperationStateComplete || acceptedRecord.Provision == nil {
		t.Fatalf("overwrite run state = %q, want complete with a report", acceptedRecord.State)
	}
	if item := recordItem(t, acceptedRecord.Provision, "agents-doc"); item.Action != appwire.ProvisionResultUpdated {
		t.Fatalf("overwrite agents-doc action = %q, want updated", item.Action)
	}
	if got := twoHubReadFile(t, filepath.Join(fx.remoteConfig, agent.UserDocFile)); got != twoHubAgentsDoc {
		t.Fatalf("overwrite run left the remote AGENTS.md as %q, want the controller's bytes", got)
	}

	// And the resolved document plans unchanged again.
	finalPlan := twoHubPlan(t, fx)
	if item := twoHubPlanItem(t, finalPlan, "agents-doc"); item.Action != appwire.ProvisionPlanUnchanged {
		t.Fatalf("final plan agents-doc action = %q, want unchanged", item.Action)
	}
}

// twoHubReadFile reads one file whole.
func twoHubReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// twoHubRemoteProvidersLayer parses the remote hub's providers.toml off disk.
func twoHubRemoteProvidersLayer(t *testing.T, fx *twoHubProvisionFixture) *registry.Layer {
	t.Helper()
	raw := twoHubReadFile(t, fx.remoteProvidersPath)
	layer, err := registry.ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("parse remote providers.toml: %v", err)
	}
	return layer
}

// twoHubInstanceRow finds one instance in a listing.
func twoHubInstanceRow(listing appwire.InstanceListResponse, name string) (appwire.InstanceEntry, bool) {
	for _, entry := range listing.Instances {
		if entry.Name == name {
			return entry, true
		}
	}
	return appwire.InstanceEntry{}, false
}

// twoHubPluginRow finds one installed plugin in a listing.
func twoHubPluginRow(listing appwire.PluginListResponse, plugin, marketplace string) (appwire.PluginEntry, bool) {
	for _, entry := range listing.Plugins {
		if entry.Plugin == plugin && entry.Marketplace == marketplace {
			return entry, true
		}
	}
	return appwire.PluginEntry{}, false
}
