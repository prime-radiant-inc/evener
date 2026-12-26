package registry

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/execsupport/valueexpr"
)

func cutoverRegistry(t *testing.T, env map[string]string, instances map[string]Provider) *Registry {
	t.Helper()
	r, err := Load(
		WithOffline(true), WithoutCache(), WithNoUserLayer(), WithStateRoot(t.TempDir()),
		WithEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok }),
		WithInstances(instances),
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return r
}

func TestResolveInstanceCarriesTransportCredentialAndProviderCaps(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, map[string]string{"GROQ_API_KEY": "gk"}, nil)
	res, err := r.ResolveInstance("groq")
	if err != nil {
		t.Fatalf("ResolveInstance: %v", err)
	}
	if res.Instance != "groq" || res.ProviderID != "groq" || res.Protocol != ProtocolOpenAIChat {
		t.Fatalf("identity: %+v", res)
	}
	if res.ModelID != "" || res.WireID != "" {
		t.Fatalf("model-less resolve must leave ModelID/WireID empty: %q %q", res.ModelID, res.WireID)
	}
	if res.Transport.BaseURL != "https://api.groq.com/openai/v1" || res.Transport.ModelsEndpoint == "" {
		t.Fatalf("transport: %+v", res.Transport)
	}
	if res.Credential.Value != "gk" || res.Credential.Source != "env:GROQ_API_KEY" {
		t.Fatalf("credential: %+v", res.Credential)
	}
	if res.DefaultModel == "" || res.CheapModel == "" {
		t.Fatalf("groq is on the implicit list and must carry default_model and cheap_model: %+v", res)
	}
}

func TestResolveInstanceUnknownNamesAvailableInstances(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, map[string]string{"GROQ_API_KEY": "gk"}, nil)
	_, err := r.ResolveInstance("nope")
	if !errors.Is(err, ErrUnknownInstance) || !strings.Contains(err.Error(), "groq") {
		t.Fatalf("want unknown-instance error naming groq, got %v", err)
	}
}

func TestResolveCarriesDefaultAndCheapModel(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, nil, map[string]Provider{"work": {Base: "openai", APIKey: "k", DefaultModel: "gpt-5.5", CheapModel: "gpt-4.1-nano", Transport: Transport{BaseURL: "https://gw.example.com/v1"}}})
	res, err := r.Resolve("work/gpt-5.5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.DefaultModel != "gpt-5.5" || res.CheapModel != "gpt-4.1-nano" {
		t.Fatalf("default/cheap: %q %q", res.DefaultModel, res.CheapModel)
	}
	if res.Synthesized {
		t.Fatal("gpt-5.5 is a catalog row on the openai base")
	}
	if made, err := r.Resolve("work/never-heard-of-it"); err != nil || !made.Synthesized {
		t.Fatalf("an unknown id resolves as synthesized (spec §7.3): %v %+v", err, made.Synthesized)
	}
}

func TestInstanceViewCarriesBaseURLVarsAndDefaultModel(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "tok"}, map[string]Provider{
		"bedrock": {Base: "amazon-bedrock", Transport: Transport{Vars: map[string]string{"AWS_REGION": "us-east-1"}}},
	})
	inst, ok := r.Instance("bedrock")
	if !ok {
		t.Fatal("bedrock must be an instance")
	}
	if inst.Vars["AWS_REGION"] != "us-east-1" {
		t.Fatalf("vars: %+v", inst.Vars)
	}
	if !strings.Contains(inst.BaseURL, "us-east-1") {
		t.Fatalf("base url must be resolved with the var: %q", inst.BaseURL)
	}
	if inst.DefaultModel == "" {
		t.Fatalf("amazon-bedrock carries a curated default_model: %+v", inst)
	}
	if _, ok := r.Instance("nope"); ok {
		t.Fatal("unknown name must not be an instance")
	}
	if r.StateRoot() == "" {
		t.Fatal("StateRoot must be the load-time state root")
	}
}

func TestResolve_CopilotEndpointAndCustomInstance(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	saveCopilotRecordForTest(t, state, "github-copilot", healthyCopilotRecord("github-copilot"))

	r := fixtureLoad(t, nil, "", WithStateRoot(state))
	res, err := r.Resolve("github-copilot/gpt-5.6-sol")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Transport.BaseURL != "https://api.githubcopilot.com" {
		t.Fatalf("default Copilot endpoint = %q", res.Transport.BaseURL)
	}
	if inst, _ := r.Instance("github-copilot"); inst.BaseURL != "https://api.githubcopilot.com" {
		t.Fatalf("listing base URL = %q", inst.BaseURL)
	}

	const override = "https://copilot.example.invalid/v1"
	r = fixtureLoad(t, map[string]string{"GITHUB_COPILOT_BASE_URL": override}, "", WithStateRoot(state))
	res, err = r.Resolve("github-copilot/gpt-5.6-sol")
	if err != nil {
		t.Fatalf("Resolve with endpoint override: %v", err)
	}
	if res.Transport.BaseURL != override {
		t.Fatalf("GITHUB_COPILOT_BASE_URL did not reach resolution: %q", res.Transport.BaseURL)
	}
	if inst, _ := r.Instance("github-copilot"); inst.BaseURL != override {
		t.Fatalf("GITHUB_COPILOT_BASE_URL did not reach the listing: %q", inst.BaseURL)
	}

	cfg := `
[providers.work]
base = "github-copilot"
base_url = "https://work.example.invalid/copilot"
default_model = "gpt-5.6-sol"
`
	r = fixtureLoad(t, nil, cfg, WithStateRoot(state))
	work, ok := r.Instance("work")
	if !ok || work.BaseURL != "https://work.example.invalid/copilot" {
		t.Fatalf("a custom Copilot instance must keep its own endpoint: %+v ok=%v", work, ok)
	}
}

func TestResolve_CopilotStripsCostAndKeepsFamilySurfaces(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	saveCopilotRecordForTest(t, state, "github-copilot", healthyCopilotRecord("github-copilot"))
	r := fixtureLoad(t, nil, "", WithStateRoot(state))
	if _, err := r.Resolve("github-copilot/gpt-5.6-sol"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	curated, ok := r.curated["github-copilot"]
	priced := false
	if ok {
		for _, layer := range curated.layers {
			if row, found := layer.rows["gpt-5.6-sol"]; found && row.Caps.Cost != nil {
				priced = true
			}
		}
	}
	if !priced {
		t.Fatal("fixture precondition: the upstream Copilot row must carry a price")
	}
	for _, tc := range []struct {
		model   string
		surface string
	}{
		{"gpt-5.6-sol", SurfaceOpenAI},
		{"claude-opus-5", SurfaceAnthropic},
		{"gemini-3.7-flash", SurfaceGoogle},
	} {
		res, err := r.Resolve("github-copilot/" + tc.model)
		if err != nil {
			t.Fatalf("%s: Resolve: %v", tc.model, err)
		}
		if res.Caps.Cost != nil {
			t.Errorf("%s: resolved cost = %+v, want nil (absent, not zero)", tc.model, *res.Caps.Cost)
		}
		if source, ok := res.Provenance["Cost"]; ok {
			t.Errorf("%s: provenance still credits a cost to %q", tc.model, source)
		}
		if res.Surface != tc.surface {
			t.Errorf("%s: surface = %q, want %q", tc.model, res.Surface, tc.surface)
		}
	}
}

func TestReasoningDisabled(t *testing.T) {
	t.Parallel()
	if (Caps{}).ReasoningDisabled() {
		t.Fatal("nil is not disabled")
	}
	if (Caps{Reasoning: new(true)}).ReasoningDisabled() {
		t.Fatal("true is not disabled")
	}
	if !(Caps{Reasoning: new(false)}).ReasoningDisabled() {
		t.Fatal("false is disabled")
	}
}

func TestStrayOAuthRecords(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "auth"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"openai.json", "openai-codex.json", "work.json", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(root, "auth", name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Load(WithOffline(true), WithoutCache(), WithNoUserLayer(), WithStateRoot(root),
		WithEnv(func(string) (string, bool) { return "", false }),
		WithInstances(map[string]Provider{"work": {Base: "openai", APIKey: "k", Transport: Transport{BaseURL: "https://gw.example.com/v1"}}}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := r.StrayOAuthRecords()
	if len(got) != 2 {
		t.Fatalf("want 2 notices (openai, work), got %d: %v", len(got), got)
	}
	for _, want := range []string{
		`"openai" is not an instance on the Codex transport`, "evener openai logout --instance openai",
		`"work" is not an instance on the Codex transport`, "evener openai logout --instance work",
	} {
		if !strings.Contains(strings.Join(got, "\n"), want) {
			t.Fatalf("missing %q in %v", want, got)
		}
	}
}

// TestResolveInstancePurgesFieldsProvenanceOnProtocolReset pins parity with
// resolveOn (resolve.go): a layer that changes the record's protocol
// mid-chain must purge any "Fields.*" provenance already recorded by an
// earlier layer, not just clear caps.Fields itself. "work" inherits from
// openai (protocol openai-responses, whose overlay layer sets several
// provider-level Fields with recorded provenance) and overrides the
// protocol to openai-chat, the same cross-protocol fixture load_test.go's
// TestLoad_ExplicitInstances uses to pin resetFields itself.
func TestResolveInstancePurgesFieldsProvenanceOnProtocolReset(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, map[string]string{"OPENAI_API_KEY": "k"}, map[string]Provider{
		"work": {Base: "openai", Protocol: ProtocolOpenAIChat},
	})
	res, err := r.ResolveInstance("work")
	if err != nil {
		t.Fatalf("ResolveInstance: %v", err)
	}
	for k := range res.Provenance {
		if strings.HasPrefix(k, "Fields.") {
			t.Fatalf("cross-protocol reset must purge stale Fields provenance, found %q: %+v", k, res.Provenance)
		}
	}
}

// TestResolveInstanceCarriesHiddenProviderWarning pins parity with
// resolveOn: a hidden record (here, an injected instance whose base_url
// template variable is never set) must explain itself through
// ResolveInstance the same way a model-based Resolve already does.
func TestResolveInstanceCarriesHiddenProviderWarning(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, nil, map[string]Provider{"nobedrockregion": {Base: "amazon-bedrock"}})
	res, err := r.ResolveInstance("nobedrockregion")
	if err != nil {
		t.Fatalf("ResolveInstance: %v", err)
	}
	want := "hidden: provider has no resolvable base URL or protocol"
	if !strings.Contains(strings.Join(res.Warnings, "\n"), want) {
		t.Fatalf("hidden instance must explain itself: %v", res.Warnings)
	}
}

// TestResolveInstanceCarriesConverterNotes pins parity with resolveOn: a
// record's converter notes (spec: "protocol unverified" and similar,
// populated by the models.dev conversion in modelsdev.go) must ride
// through ResolveInstance's Warnings the same way they ride through
// Resolve's. Setting the unexported notes field directly is the simplest
// way to construct "a record whose converter notes are non-empty" — notes
// is ordinary Provider input data (like DefaultModel, which other tests in
// this file already set directly), just usually populated by the
// converter instead of a literal.
func TestResolveInstanceCarriesConverterNotes(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, map[string]string{"OPENAI_API_KEY": "k"}, map[string]Provider{
		"noted": {Base: "openai", notes: []string{"protocol unverified: unknown npm test-sdk"}},
	})
	res, err := r.ResolveInstance("noted")
	if err != nil {
		t.Fatalf("ResolveInstance: %v", err)
	}
	want := "protocol unverified: unknown npm test-sdk"
	if !strings.Contains(strings.Join(res.Warnings, "\n"), want) {
		t.Fatalf("converter notes must ride through to Warnings: %v", res.Warnings)
	}
}

// TestResolveInstanceCarriesWebSearchDisabledWarning pins parity with
// resolveOn: a record that is not reaching its provider's
// first-party endpoint must explain a stripped web_search through
// ResolveInstance the same way a model-based Resolve already does
// (gateWebSearch, resolve.go, is the one function both call), and an
// explicit web_search on the instance's own entry must suppress the
// warning identically on both paths. It also pins that the strip lands as
// an explicit false at this call site too, not nil: every protocol
// adapter's own gate treats caps.WebSearch == nil as permissive, so a
// caller reading Resolved straight from ResolveInstance (not through
// profile.SupportsWebSearch's BoolValue, which happens to collapse nil and
// false alike) must still see an unambiguous deny.
func TestResolveInstanceCarriesWebSearchDisabledWarning(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, map[string]string{"OPENAI_API_KEY": "k"}, map[string]Provider{
		"gw":      {Base: "openai", Transport: Transport{BaseURL: "https://gw.example.com/v1"}},
		"optedin": {Base: "openai", Transport: Transport{BaseURL: "https://gw.example.com/v1"}, Caps: Caps{WebSearch: new(true)}},
	})
	want := "web_search disabled: this endpoint is not openai's first-party API (set web_search = true on the instance to opt back in)"

	instRes, err := r.ResolveInstance("gw")
	if err != nil {
		t.Fatalf("ResolveInstance(gw): %v", err)
	}
	if !strings.Contains(strings.Join(instRes.Warnings, "\n"), want) {
		t.Fatalf("ResolveInstance must explain a stripped web_search: %v", instRes.Warnings)
	}
	if instRes.Caps.WebSearch == nil || *instRes.Caps.WebSearch {
		t.Fatalf("ResolveInstance must strip to an explicit false, not nil (nil is fail-open at the adapter layer): %v", bp(instRes.Caps.WebSearch))
	}
	modelRes, err := r.Resolve("gw/gpt-5.5")
	if err != nil {
		t.Fatalf("Resolve(gw/gpt-5.5): %v", err)
	}
	if !strings.Contains(strings.Join(modelRes.Warnings, "\n"), want) {
		t.Fatalf("resolveOn must carry the identical warning ResolveInstance does: %v", modelRes.Warnings)
	}
	if modelRes.Caps.WebSearch == nil || *modelRes.Caps.WebSearch {
		t.Fatalf("resolveOn must strip to an explicit false too, identically: %v", bp(modelRes.Caps.WebSearch))
	}

	instOK, err := r.ResolveInstance("optedin")
	if err != nil {
		t.Fatalf("ResolveInstance(optedin): %v", err)
	}
	if strings.Contains(strings.Join(instOK.Warnings, "\n"), "web_search disabled") {
		t.Fatalf("ResolveInstance: an explicit web_search = true must suppress the warning: %v", instOK.Warnings)
	}
	if instOK.Caps.WebSearch == nil || !*instOK.Caps.WebSearch {
		t.Fatalf("ResolveInstance: the explicit opt-in must survive as a non-nil true, not merely avoid the warning: %v", bp(instOK.Caps.WebSearch))
	}
	modelOK, err := r.Resolve("optedin/gpt-5.5")
	if err != nil {
		t.Fatalf("Resolve(optedin/gpt-5.5): %v", err)
	}
	if strings.Contains(strings.Join(modelOK.Warnings, "\n"), "web_search disabled") {
		t.Fatalf("resolveOn: an explicit web_search = true must suppress the warning too: %v", modelOK.Warnings)
	}
}

// ResolveInstancePresence is the depth the hub's automatic views resolve
// at (spec §10.1): every field those views read must match a full
// resolve, with no wire map built and no command executed, so the depth
// can never silently lose a field.
func TestResolveInstancePresenceMatchesFullDepth(t *testing.T) {
	t.Parallel()
	// An explicit instance with an environment credential: presence keeps
	// the source label the full resolve would report, without the value.
	const cfgEnv = "[providers.work]\nbase = \"anthropic\"\napi_key_env = [\"WORK_KEY\"]\n"
	full, err := fixtureLoad(t, map[string]string{"WORK_KEY": "sk-test"}, cfgEnv).ResolveInstance("work")
	if err != nil {
		t.Fatal(err)
	}
	presence, err := fixtureLoad(t, map[string]string{"WORK_KEY": "sk-test"}, cfgEnv).ResolveInstancePresence("work")
	if err != nil {
		t.Fatal(err)
	}
	if presence.Credential.Source != full.Credential.Source {
		t.Fatalf("presence source = %q, want the full resolve's %q", presence.Credential.Source, full.Credential.Source)
	}
	if presence.Credential.Value != full.Credential.Value {
		t.Fatalf("presence credential material = %q, want the full resolve's (label parity, same reading as the listing judgment)", full.Credential.Value)
	}
	if presence.Protocol != full.Protocol || presence.Surface != full.Surface {
		t.Fatalf("presence protocol/surface drifted: %q/%q want %q/%q", presence.Protocol, presence.Surface, full.Protocol, full.Surface)
	}
	if presence.Transport.Auth != full.Transport.Auth || presence.Transport.BaseURL != full.Transport.BaseURL {
		t.Fatal("presence transport drifted from the full resolve")
	}
	if presence.ShadowedEnvVar != full.ShadowedEnvVar {
		t.Fatalf("presence shadowed env var = %q, want %q", presence.ShadowedEnvVar, full.ShadowedEnvVar)
	}
	if len(presence.CredentialHeaders) != 0 {
		t.Fatal("presence resolve built a credential-headers wire map; no hub view builds a request")
	}
}

// TestPresenceFollowsLaunchForDefaultRow pins the fields the hub's presence
// view shares with the bare launch's default row: the row's auth and
// credential source, its protocol, its transport diagnostics, and its
// host-rule provenance.
func TestPresenceFollowsLaunchForDefaultRow(t *testing.T) {
	t.Parallel()
	const gwHead = "[providers.gw]\n" +
		"base = \"openai-compatible\"\n" +
		"base_url = \"http://127.0.0.1:9/v1\"\n"
	cases := []struct {
		name              string
		env               map[string]string
		config            string
		wantProtocol      string
		wantAuth          string
		wantCredSource    string
		wantWarning       string
		wantWarningsEqual bool
		wantHostDerived   *bool
	}{
		{
			name: "top glob row auth sets the launch scheme and credential source",
			config: gwHead +
				"protocol = \"openai-chat\"\n" +
				"auth = \"header\"\n" +
				"api_key = \"sk-lit\"\n" +
				"default_model = \"house-model\"\n" +
				"[providers.gw.models.\"house-model\"]\n" +
				"[models.\"*house*\"]\n" +
				"auth = \"none\"\n",
			wantAuth:       "none",
			wantCredSource: "none",
		},
		{
			name: "default row protocol override",
			config: gwHead +
				"protocol = \"openai-chat\"\n" +
				"auth = \"none\"\n" +
				"default_model = \"house-model\"\n" +
				"[providers.gw.models.\"house-model\"]\n" +
				"protocol = \"openai-responses\"\n",
			wantProtocol: "openai-responses",
		},
		{
			name: "default row transport warnings",
			config: gwHead +
				"protocol = \"openai-chat\"\n" +
				"auth = \"none\"\n" +
				"models_endpoint = \"/models/{NEVER_SET}\"\n" +
				"default_model = \"house-model\"\n" +
				"[providers.gw.models.\"house-model\"]\n",
			wantWarning:       "unresolved variable NEVER_SET",
			wantWarningsEqual: true,
		},
		{
			name: "default row host-rule provenance",
			env: map[string]string{
				"GOOGLE_VERTEX_PROJECT":  "p",
				"GOOGLE_VERTEX_LOCATION": "europe-west1",
			},
			config: "[providers.gw]\n" +
				"base = \"google-vertex-anthropic\"\n" +
				"base_url = \"{GOOGLE_VERTEX_HOST}/v1/custom\"\n" +
				"default_model = \"claude-opus-5\"\n",
			wantHostDerived: new(true),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := fixtureLoad(t, tc.env, tc.config)
			launch, err := r.ResolveInstanceListing("gw")
			if err != nil {
				t.Fatal(err)
			}
			pres, err := r.ResolveInstancePresence("gw")
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantProtocol != "" && (launch.Protocol != tc.wantProtocol || pres.Protocol != tc.wantProtocol) {
				t.Fatalf("protocol launch=%q presence=%q, want %q", launch.Protocol, pres.Protocol, tc.wantProtocol)
			}
			if tc.wantAuth != "" && (launch.Transport.Auth != tc.wantAuth || pres.Transport.Auth != tc.wantAuth) {
				t.Fatalf("auth launch=%q presence=%q, want %q", launch.Transport.Auth, pres.Transport.Auth, tc.wantAuth)
			}
			if tc.wantCredSource != "" && (launch.Credential.Source != tc.wantCredSource || pres.Credential.Source != tc.wantCredSource) {
				t.Fatalf("credential source launch=%q presence=%q, want %q", launch.Credential.Source, pres.Credential.Source, tc.wantCredSource)
			}
			if tc.wantWarning != "" {
				if !strings.Contains(strings.Join(launch.Warnings, "\n"), tc.wantWarning) {
					t.Fatalf("launch warnings = %v, want %q", launch.Warnings, tc.wantWarning)
				}
				if !strings.Contains(strings.Join(pres.Warnings, "\n"), tc.wantWarning) {
					t.Fatalf("presence warnings = %v, want %q", pres.Warnings, tc.wantWarning)
				}
			}
			if tc.wantWarningsEqual && !slices.Equal(pres.Warnings, launch.Warnings) {
				t.Fatalf("presence warnings = %v, want exactly the launch's %v", pres.Warnings, launch.Warnings)
			}
			if tc.wantHostDerived != nil && (launch.HostDerivedByRule != *tc.wantHostDerived || pres.HostDerivedByRule != *tc.wantHostDerived) {
				t.Fatalf("HostDerivedByRule launch=%v presence=%v, want %v", launch.HostDerivedByRule, pres.HostDerivedByRule, *tc.wantHostDerived)
			}
		})
	}
}

// The hub's automatic views describe the launch the bare instance name
// makes: with a concrete default row, that launch signs through the
// row's own merged transport (ResolveInstanceListing), top-level globs
// included. A presence that builds the provider's model-less transport
// instead shows setup and status a scheme the launch never uses.
func TestPresenceTransportMatchesLaunchForDefaultRow(t *testing.T) {
	t.Parallel()
	const config = "[providers.gw]\n" +
		"base = \"openai-compatible\"\n" +
		"base_url = \"http://127.0.0.1:9/v1\"\n" +
		"protocol = \"openai-chat\"\n" +
		"auth = \"header\"\n" +
		"api_key = \"sk-lit\"\n" +
		"default_model = \"house-model\"\n" +
		"[providers.gw.models.\"house-model\"]\n" +
		"[models.\"*house*\"]\n" +
		"auth = \"none\"\n"
	r := fixtureLoad(t, nil, config)
	launch, err := r.ResolveInstanceListing("gw")
	if err != nil {
		t.Fatal(err)
	}
	pres, err := r.ResolveInstancePresence("gw")
	if err != nil {
		t.Fatal(err)
	}
	if pres.Transport.Auth != launch.Transport.Auth {
		t.Fatalf("presence auth = %q, want the launch's %q: the hub's views must show the scheme the bare launch signs with", pres.Transport.Auth, launch.Transport.Auth)
	}
	if pres.Credential.Source != launch.Credential.Source {
		t.Fatalf("presence source = %q, want the launch's %q: the credential judgment follows the launch's scheme", pres.Credential.Source, launch.Credential.Source)
	}
}

// A default row can pin its own protocol, and the launch the bare name
// makes speaks that protocol (ResolveInstanceListing). Presence must
// report and gate under the same one, or the hub's views describe a
// launch that is never made.
func TestPresenceMatchesLaunchRowProtocol(t *testing.T) {
	t.Parallel()
	const config = "[providers.gw]\n" +
		"base = \"openai-compatible\"\n" +
		"base_url = \"http://127.0.0.1:9/v1\"\n" +
		"protocol = \"openai-chat\"\n" +
		"auth = \"none\"\n" +
		"default_model = \"house-model\"\n" +
		"[providers.gw.models.\"house-model\"]\n" +
		"protocol = \"openai-responses\"\n"
	r := fixtureLoad(t, nil, config)
	launch, err := r.ResolveInstanceListing("gw")
	if err != nil {
		t.Fatal(err)
	}
	if launch.Protocol != "openai-responses" {
		t.Fatalf("fixture: the default row's launch protocol = %q; want the row's openai-responses", launch.Protocol)
	}
	pres, err := r.ResolveInstancePresence("gw")
	if err != nil {
		t.Fatal(err)
	}
	if pres.Protocol != launch.Protocol {
		t.Fatalf("presence protocol = %q, want the launch's %q", pres.Protocol, launch.Protocol)
	}
}

// The transport the presence view shows carries its own diagnostics —
// what the launch's transport says, warnings included.
func TestPresenceKeepsTransportWarningsForDefaultRow(t *testing.T) {
	t.Parallel()
	const config = "[providers.gw]\n" +
		"base = \"openai-compatible\"\n" +
		"base_url = \"http://127.0.0.1:9/v1\"\n" +
		"protocol = \"openai-chat\"\n" +
		"auth = \"none\"\n" +
		"models_endpoint = \"/models/{NEVER_SET}\"\n" +
		"default_model = \"house-model\"\n" +
		"[providers.gw.models.\"house-model\"]\n"
	r := fixtureLoad(t, nil, config)
	launch, err := r.ResolveInstanceListing("gw")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(launch.Warnings, "\n"), "unresolved variable NEVER_SET") {
		t.Fatalf("fixture: the launch's warnings = %v; want the unresolved-variable diagnostic", launch.Warnings)
	}
	pres, err := r.ResolveInstancePresence("gw")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(pres.Warnings, "\n"), "unresolved variable NEVER_SET") {
		t.Fatalf("presence warnings = %v; want the row transport's unresolved-variable diagnostic", pres.Warnings)
	}
	if !slices.Equal(pres.Warnings, launch.Warnings) {
		t.Fatalf("presence warnings = %v; want exactly the launch's %v: the view describes the row's destination, warnings included", pres.Warnings, launch.Warnings)
	}
}

// The default row's transport carries the vertex host-rule provenance,
// and presence must keep the flag the row's resolution computed rather
// than the provider shape's default.
func TestPresenceKeepsHostDerivedFlagForDefaultRow(t *testing.T) {
	t.Parallel()
	const config = "[providers.gw]\n" +
		"base = \"google-vertex-anthropic\"\n" +
		"base_url = \"{GOOGLE_VERTEX_HOST}/v1/custom\"\n" +
		"default_model = \"claude-opus-5\"\n"
	r := fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"}, config)
	launch, err := r.ResolveInstanceListing("gw")
	if err != nil {
		t.Fatal(err)
	}
	if !launch.HostDerivedByRule {
		t.Fatalf("fixture: the default row's launch transport = %+v; want a rule-derived host", launch.Transport)
	}
	pres, err := r.ResolveInstancePresence("gw")
	if err != nil {
		t.Fatal(err)
	}
	if !pres.HostDerivedByRule {
		t.Fatal("presence dropped the row's host-rule provenance at the transport depth")
	}
}

// A command-bearing api_key counts as present at presence depth and keeps
// its field's label, without ever running the command: that judgment is
// the launch gate's (spec §10.1), and this is the depth the gate's
// judgment feeds.
func TestResolveInstancePresenceCountsCommandWithoutMinting(t *testing.T) {
	// Not parallel: swaps valueexpr.RunCommand; valueexpr.ResetForTest resets valueexpr's package-level seams.
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "token", nil
	}
	const cfgCmd = "[providers.gw]\nbase = \"anthropic\"\napi_key = '''$(gw-mint)'''\n"
	presence, err := fixtureLoad(t, nil, cfgCmd).ResolveInstancePresence("gw")
	if err != nil {
		t.Fatal(err)
	}
	if presence.Credential.Source != "api_key" {
		t.Fatalf("presence source = %q, want api_key: a command-bearing slot counts as present", presence.Credential.Source)
	}
	if presence.Credential.Value != "" {
		t.Fatal("presence resolve materialized the command's mint")
	}
	if runs != 0 {
		t.Fatalf("presence resolve executed the credential command %d time(s)", runs)
	}
}

// An authored credential header that supplies the auth slot wins over the
// derived key on the wire (spec §10), so the api_key it overrides is never
// the credential and must never be evaluated: only the credential the
// launch actually sends is expanded. The registry's source names the
// winner too — a status pane reading "api_key" while the wire carries the
// header would misdescribe the launch.
func TestHeaderOverriddenAPIKeyIsNeverEvaluated(t *testing.T) {
	// Not parallel: swaps valueexpr.RunCommand; valueexpr.ResetForTest resets valueexpr's package-level seams.
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	var ran []string
	valueexpr.RunCommand = func(cmd string, _ []string) (string, error) {
		ran = append(ran, cmd)
		if cmd == "gw-hdr" {
			return "header-minted", nil
		}
		return "api-key-minted", nil
	}
	const config = "[providers.gw]\n" +
		"base = \"openai-compatible\"\n" +
		"base_url = \"http://127.0.0.1:9/v1\"\n" +
		"auth = \"bearer\"\n" +
		"api_key = '''$(gw-mint)'''\n" +
		"[providers.gw.credential_headers]\n" +
		"Authorization = \"Bearer $(gw-hdr)\"\n"
	r := fixtureLoad(t, nil, config)
	res, err := r.ResolveInstance("gw")
	if err != nil {
		t.Fatalf("ResolveInstance(gw): %v", err)
	}
	if res.Credential.Source != "credential_headers" {
		t.Fatalf("source = %q, want credential_headers: the authored header owns the wire slot a derived key would fill", res.Credential.Source)
	}
	if res.Credential.Value != "Bearer header-minted" {
		t.Fatalf("credential value = %q, want the header's expansion", res.Credential.Value)
	}
	if res.CredentialHeaders["Authorization"] != "Bearer header-minted" {
		t.Fatalf("credential header = %q, want the header's expansion", res.CredentialHeaders["Authorization"])
	}
	if slices.Equal(ran, []string{"gw-hdr"}) {
		// only the wire credential's command ran
	} else {
		t.Fatalf("commands ran = %v; want only the header's gw-hdr: the overridden api_key expression must not execute", ran)
	}
	presence, err := r.ResolveInstancePresence("gw")
	if err != nil {
		t.Fatalf("ResolveInstancePresence(gw): %v", err)
	}
	if presence.Credential.Source != "credential_headers" {
		t.Fatalf("presence source = %q, want credential_headers: the header is the credential at every depth", presence.Credential.Source)
	}
	if len(ran) != 1 {
		t.Fatalf("commands ran = %v; the presence resolve must not add any", ran)
	}
}

// A stale default row must not break the listing and the endpoint view:
// the same fallback listingTransport already makes — the provider's own
// transport — carries them, instead of an error. A Codex-based instance
// whose default names a model the transport does not serve is the shape
// that errors today.
func TestResolveInstanceListingFallsBackWhenDefaultUnresolvable(t *testing.T) {
	t.Parallel()
	const config = "[providers.gw]\n" +
		"base = \"openai-codex\"\n" +
		"default_model = \"gpt-not-a-real-codex-model\"\n"
	r := fixtureLoad(t, nil, config)
	listing, err := r.ResolveInstanceListing("gw")
	if err != nil {
		t.Fatalf("the listing broke on a stale default row: %v", err)
	}
	if listing.Protocol == "" || listing.Transport.BaseURL == "" {
		t.Fatalf("listing = %q/%q; want the provider transport's fallback shape", listing.Protocol, listing.Transport.BaseURL)
	}
	transport, err := r.ResolveInstanceTransport("gw")
	if err != nil {
		t.Fatalf("the endpoint view broke on a stale default row: %v", err)
	}
	if transport.Transport.BaseURL != listing.Transport.BaseURL || transport.Protocol != listing.Protocol {
		t.Fatal("the endpoint view's fallback drifted from the listing's")
	}
}

// A default row the config disabled is not the launch the hub's views
// describe: the child's Resolve refuses it (resolveOn, ErrModelDisabled),
// so every row-aware view must fall back to the provider's own shape —
// the same fallback a default that cannot resolve gets — instead of
// describing a launch that cannot happen. The fingerprint must not carry
// the disabled row's own headers either: the fetch that produced the
// cached live rows never sent them.
func TestDisabledDefaultRowFallsBackToTheProviderShape(t *testing.T) {
	t.Parallel()
	mk := func(t *testing.T, rowHeaders string) *Registry {
		t.Helper()
		config := "[providers.gw]\n" +
			"base = \"openai-compatible\"\n" +
			"base_url = \"http://127.0.0.1:9/v1\"\n" +
			"protocol = \"openai-chat\"\n" +
			"auth = \"none\"\n" +
			"default_model = \"house-model\"\n" +
			"[providers.gw.models.\"house-model\"]\n" +
			"auth = \"header\"\n" +
			"disabled = true\n" +
			"[providers.gw.models.\"house-model\".headers]\n" +
			rowHeaders
		return fixtureLoad(t, nil, config)
	}
	r := mk(t, "\"X-Row\" = \"a\"\n")
	// The premise: the child refuses the disabled row outright.
	if _, err := r.Resolve("gw/house-model"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve(gw/house-model) = %v; want ErrModelDisabled: the child refuses the disabled row", err)
	}
	presence, err := r.ResolveInstancePresence("gw")
	if err != nil {
		t.Fatalf("ResolveInstancePresence(gw): %v", err)
	}
	if presence.Transport.Auth != "none" || presence.Protocol != "openai-chat" {
		t.Fatalf("presence = %q/%q; want the provider's none/openai-chat shape, not the disabled row's", presence.Transport.Auth, presence.Protocol)
	}
	instances := r.Instances()
	var row *Instance
	for i := range instances {
		if instances[i].Name == "gw" {
			row = &instances[i]
		}
	}
	if row == nil {
		t.Fatal("no gw row in the listing")
	}
	if row.Auth != "none" || row.Protocol != "openai-chat" {
		t.Fatalf("listing row = %q/%q; want the provider's none/openai-chat shape", row.Auth, row.Protocol)
	}
	listing, err := r.ResolveInstanceListing("gw")
	if err != nil {
		t.Fatalf("ResolveInstanceListing(gw): %v", err)
	}
	if listing.Transport.Auth != "none" {
		t.Fatalf("listing fetch = %q; want the provider shape the fallback sends", listing.Transport.Auth)
	}
	endpoint, err := r.ResolveInstanceTransport("gw")
	if err != nil {
		t.Fatalf("ResolveInstanceTransport(gw): %v", err)
	}
	if endpoint.Transport.Auth != "none" || endpoint.Protocol != "openai-chat" {
		t.Fatalf("endpoint view = %q/%q; want the provider's none/openai-chat shape: the identity this view feeds must not name a disabled row's endpoint", endpoint.Transport.Auth, endpoint.Protocol)
	}
	plain, ok := r.AuthFingerprint("gw")
	if !ok {
		t.Fatal("no fingerprint for gw")
	}
	rotated, _ := mk(t, "\"X-Row\" = \"b\"\n").AuthFingerprint("gw")
	if plain != rotated {
		t.Fatal("fingerprint moved with a disabled row's headers; the request shape the fetch sends never included them")
	}
}

// The spawn gate judges the very launch the child makes: a named model the
// child refuses — one the config disabled, or an alias following its
// disabled target — is a launch that always fails after spawning, so the
// gate refuses it before the spawn instead of silently judging the
// listing transport.
func TestResolveGateCredentialRefusesAModelTheLaunchRefuses(t *testing.T) {
	t.Parallel()
	const config = "[providers.gw]\n" +
		"base = \"openai-compatible\"\n" +
		"base_url = \"http://127.0.0.1:9/v1\"\n" +
		"protocol = \"openai-chat\"\n" +
		"auth = \"none\"\n" +
		"default_model = \"house-model\"\n" +
		"[providers.gw.models.\"house-model\"]\n" +
		"disabled = true\n" +
		"[providers.gw.models.\"alias-model\"]\n" +
		"alias_of = \"house-model\"\n"
	r := fixtureLoad(t, nil, config)

	if _, err := r.ResolveGateCredential("gw", "house-model"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("gate(gw/house-model) = %v; want ErrModelDisabled: the child refuses this launch", err)
	}
	if _, err := r.ResolveGateCredential("gw", "alias-model"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("gate(gw/alias-model) = %v; want ErrModelDisabled: the alias follows its target's verdict", err)
	}
}

// An empty instance names the default instance, the rule Resolve applies:
// a legacy session recorded without a profile still resolves through the
// default at facts depth, or it loses every hub-side read.
func TestResolveInstanceModelFactsDefaultsEmptyInstance(t *testing.T) {
	t.Parallel()
	const config = "[providers.gw]\n" +
		"base = \"anthropic\"\n" +
		"api_key_env = [\"WORK_KEY\"]\n" +
		"[providers.gw.models.\"claude-opus-4-5\"]\n"
	r := fixtureLoad(t, map[string]string{"WORK_KEY": "sk-test"}, config)
	res, err := r.ResolveInstanceModelFacts("", "claude-opus-4-5")
	if err != nil {
		t.Fatalf("facts resolve with an empty instance: %v", err)
	}
	direct, err := r.ResolveInstanceModelFacts("gw", "claude-opus-4-5")
	if err != nil {
		t.Fatal(err)
	}
	if res.Instance != direct.Instance || res.Model.ID != direct.Model.ID {
		t.Fatalf("defaulted resolve = %s/%s, want %s/%s", res.Instance, res.Model.ID, direct.Instance, direct.Model.ID)
	}
}

// A Codex id the bundled roster lacks is not the gate's refusal: the child
// applies the instance's live roster before resolving the model, so the gate
// judges the credential at the instance's transport and leaves the model
// verdict to the child. Resolve itself still refuses the unlisted id.
func TestResolveGateCredentialLeavesAnUnlistedCodexIDToTheChild(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.subscription]\nbase = \"openai-codex\"\n")
	const unlisted = "gpt-not-in-any-bundled-roster"
	if _, err := r.Resolve("subscription/" + unlisted); !errors.Is(err, ErrCodexModelNotListed) {
		t.Fatalf("Resolve(unlisted) = %v; want ErrCodexModelNotListed", err)
	}
	res, err := r.ResolveGateCredential("subscription", unlisted)
	if err != nil {
		t.Fatalf("gate(unlisted codex id) = %v; want the instance's transport judged", err)
	}
	if res.Transport.Auth != AuthOAuthOpenAICodex {
		t.Fatalf("gate transport auth = %q; want the codex oauth scheme", res.Transport.Auth)
	}
	if res.Credential.MissingReason == "" {
		t.Fatal("no login stored: the gate must still judge the credential missing")
	}
}
