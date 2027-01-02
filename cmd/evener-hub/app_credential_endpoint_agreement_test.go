package hub

// Launch and the credentials pane must describe one instance's credential the
// same way, and the arbiter is the endpoint the adapter will actually contact.
// The registry resolves the credential the spawned child signs its requests
// with; if the launch preflight refuses that instance, or the pane names a
// different variable — or claims a sign-in for a child that will send no key at
// all — one of the two is lying about a session the user is running. Kata z1gm.
//
// Both hub surfaces now read the one registry the child resolves against, so
// each case seeds exactly one environment variable and requires the registry's
// own credential source, the pane, and the spawn gate to say the same thing.

import (
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/execsupport/valueexpr"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm/registry"
)

// TestCredentialAgreement_HubAgreesWithTheKeyTheChildSends holds the launch
// preflight and evener/auth/status to what the registry resolves, which is the
// only credential the spawned process has.
//
// Instances on the Codex transport are out of scope here: their OAuth record is
// a credential with no key at all. Every shape below authenticates with an API
// key or nothing.
func TestCredentialAgreement_HubAgreesWithTheKeyTheChildSends(t *testing.T) {
	// A base URL that is syntactically real and semantically unreachable: no
	// case here issues a request, and a loopback port nothing listens on keeps
	// it that way if one ever does.
	const gatewayBaseURL = "http://127.0.0.1:9/v1"

	// A chat-completions instance behind the openai row.
	compatInstance := func(baseURL string) registry.Provider {
		return registry.Provider{
			Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
			Transport: registry.Transport{BaseURL: baseURL},
		}
	}

	for _, tt := range []struct {
		name         string
		instance     string
		provider     registry.Provider
		envVar       string
		value        string
		wantInjected bool
		why          string
	}{
		{
			name:         "openai-chat instance with no base_url",
			instance:     "local",
			provider:     compatInstance(""),
			envVar:       "OPENAI_API_KEY",
			value:        "sk-openai-only",
			wantInjected: true,
			why:          "with no base_url the adapter targets api.openai.com, so OPENAI_API_KEY is the key that signs its requests",
		},
		{
			name:         "an instance named after the provider it is based on",
			instance:     "openai",
			provider:     compatInstance(""),
			envVar:       "OPENAI_API_KEY",
			value:        "sk-openai-only",
			wantInjected: true,
			why:          "two clicks in the instance dialog reach this shape from the curated openai provider",
		},
		{
			name:         "custom gateway at its own base_url",
			instance:     "gateway",
			provider:     compatInstance(gatewayBaseURL),
			envVar:       "OPENAI_API_KEY",
			value:        "sk-openai-only",
			wantInjected: false,
			why:          "credential inheritance stops at the endpoint (spec §10): a gateway never receives the vendor key, so the child sends no Authorization header at all",
		},
		{
			name:         "gateway named after another vendor",
			instance:     "glm",
			provider:     compatInstance(gatewayBaseURL),
			envVar:       "GLM_API_KEY",
			value:        "sk-glm-only",
			wantInjected: true,
			why:          "the name-scoped <NAME>_API_KEY layer resolves for any instance whose name is not a registry id, base_url or not",
		},
		{
			name:         "instance named after another vendor with no base_url",
			instance:     "glm",
			provider:     compatInstance(""),
			envVar:       "GLM_API_KEY",
			value:        "sk-glm-only",
			wantInjected: true,
			why:          "the preflight must resolve the layers the child resolves; a key the provider then rejects is the provider's 401 to give, not the gate's refusal to make",
		},
		{
			name:         "anthropic instance under a name of its own",
			instance:     "work",
			provider:     registry.Provider{Base: "anthropic"},
			envVar:       "ANTHROPIC_API_KEY",
			value:        "sk-ant-only",
			wantInjected: true,
			why:          "the control: a base whose endpoint and key have never disagreed",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			oaitest.IsolateOpenAIAuth(t)
			clearProviderKeysFromEnvironment(t)

			dir := t.TempDir()
			stateDir := t.TempDir()
			store, err := credentials.LoadStore(dir + "/credentials.toml")
			if err != nil {
				t.Fatalf("LoadStore: %v", err)
			}
			reg := newProbeRegistry(t, stateDir, store,
				map[string]string{tt.envVar: tt.value},
				map[string]registry.Provider{tt.instance: tt.provider})

			// The credential the child process is actually built with,
			// resolved on its own registry.
			resolved := childCredentialSource(t, t.TempDir(),
				map[string]string{tt.envVar: tt.value},
				map[string]registry.Provider{tt.instance: tt.provider}, tt.instance)
			if got := resolved != "" && resolved != "none"; got != tt.wantInjected {
				t.Fatalf("the registry resolves a credential = %v (source %q), want %v: %s", got, resolved, tt.wantInjected, tt.why)
			}

			c := newHubAuthControllerWithOptions(dir, AuthOptions{Store: store})
			c.stateDir = stateDir
			c.reg = reg

			status, err := c.Status(appwire.AuthStatusParams{Provider: tt.instance})
			if err != nil {
				t.Fatalf("Status(%q): %v", tt.instance, err)
			}
			preflight := validateProviderCredentials(tt.instance, "", reg)

			if tt.wantInjected {
				if preflight != nil {
					t.Errorf("validateProviderCredentials(%q) = %v, want nil: the child authenticates with %s, so the gate in front of it must not refuse (%s)",
						tt.instance, preflight, tt.envVar, tt.why)
				}
				if !status.SignedIn {
					t.Errorf("Status(%q).SignedIn = false, want true: the child authenticates with %s (%s)", tt.instance, tt.envVar, tt.why)
				}
				if status.EnvVar != tt.envVar {
					t.Errorf("Status(%q).EnvVar = %q, want %q: the pane must name the variable the child signs with (%s)",
						tt.instance, status.EnvVar, tt.envVar, tt.why)
				}
				if status.ActiveSource != resolved {
					t.Errorf("Status(%q).ActiveSource = %q, but the registry resolved %q — the pane must report the source the child used",
						tt.instance, status.ActiveSource, resolved)
				}
				return
			}
			if preflight == nil {
				t.Errorf("validateProviderCredentials(%q) = nil, want a refusal: the child sends no key (%s)", tt.instance, tt.why)
			}
			if status.SignedIn {
				t.Errorf("Status(%q).SignedIn = true (EnvVar %q), want false: the registry resolves nothing here, so the child sends no key (%s)",
					tt.instance, status.EnvVar, tt.why)
			}
			if status.EnvVar != "" {
				t.Errorf("Status(%q).EnvVar = %q, want \"\": naming a variable the child never sends describes a different client (%s)",
					tt.instance, status.EnvVar, tt.why)
			}
			if status.ActiveSource != "none" {
				t.Errorf("Status(%q).ActiveSource = %q, want none: the registry resolved nothing here", tt.instance, status.ActiveSource)
			}
		})
	}
}

// childCredentialSource is what the spawned child's registry resolves for one
// instance — the third party the two hub surfaces have to agree with. It loads
// its own registry from the same inputs the child would get rather than
// reading the holder the pane reads, so agreement here is between two
// independent resolutions.
func childCredentialSource(t *testing.T, stateDir string, env map[string]string, instances map[string]registry.Provider, name string) string {
	t.Helper()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(stateDir),
		registry.WithEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok }),
		registry.WithInstances(instances),
	)
	if err != nil {
		t.Fatalf("registry twin for %q: %v", name, err)
	}
	if inst, ok := r.Instance(name); ok {
		return inst.CredentialSource
	}
	res, err := r.ResolveInstance(name)
	if err != nil {
		t.Fatalf("the registry twin has no instance %q: %v", name, err)
	}
	return res.Credential.Source
}

// A default model row overriding auth to none makes the bare-name launch
// credentialless by design: the listing resolves under the row's scheme and
// warns nothing. The spawn gate reads that same listing, so it must accept
// the launch — refusing it because the provider-level scheme still says
// header would block a session the registry says needs no credential at all.
func TestCredentialAgreement_RowAuthOverrideNeedsNoCredential(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearProviderKeysFromEnvironment(t)

	dir := t.TempDir()
	stateDir := t.TempDir()
	store, err := credentials.LoadStore(dir + "/credentials.toml")
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	reg := newProbeRegistry(t, stateDir, store, nil,
		map[string]registry.Provider{
			"gw": {
				Base:     "openai-compatible",
				Protocol: registry.ProtocolOpenAIChat,
				Transport: registry.Transport{
					BaseURL:    "https://gw.internal.example/v1",
					Auth:       registry.AuthHeader,
					AuthHeader: "X-K",
				},
				CredentialHeaders: map[string]string{"X-K": "$MISSING"},
				DefaultModel:      "house-model",
				Models: map[string]registry.Model{
					"house-model": {Transport: &registry.Transport{Auth: registry.AuthNone}},
				},
			},
		})
	if err := validateProviderCredentials("gw", "", reg); err != nil {
		t.Fatalf("the spawn gate refused a launch whose default row overrides auth to none: %v", err)
	}
}

// The spawn gate judges the launch being made, and a launch names a model:
// the child resolves instance/model through that model's own row-merged
// transport, so the gate must too. Judged from the per-instance listing the
// gate both refuses launches that would authenticate (a row override carries
// the credential the listing cannot see) and passes launches that 401
// mid-session (the default row is credentialed, the launched model's row is
// not) — the exact failure the gate exists to prevent.
func TestCredentialAgreement_GateJudgesTheLaunchedModel(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearProviderKeysFromEnvironment(t)

	// Provider-level auth_header names a header nothing carries; the
	// Authorization credential header carries the real key. A row that
	// overrides auth_header to Authorization is the row that can
	// authenticate — the provider-level shape never can.
	gw := registry.Provider{
		Base:     "openai-compatible",
		Protocol: registry.ProtocolOpenAIChat,
		Transport: registry.Transport{
			BaseURL:    "https://gw.internal.example/v1",
			Auth:       registry.AuthHeader,
			AuthHeader: "X-Provider-Key",
		},
		CredentialHeaders: map[string]string{"Authorization": "$K"},
		Models: map[string]registry.Model{
			"house-model": {Transport: &registry.Transport{AuthHeader: "Authorization"}},
		},
	}
	// The same provider with a credentialed default row and a bare second
	// row: the listing (the bare-name launch) is credentialed, a launch of
	// the bare row is not.
	credentialedDefault := gw
	credentialedDefault.DefaultModel = "house-model"
	credentialedDefault.Models = map[string]registry.Model{
		"house-model": {Transport: &registry.Transport{AuthHeader: "Authorization"}},
		"bare-model":  {},
	}

	dir := t.TempDir()
	stateDir := t.TempDir()
	store, err := credentials.LoadStore(dir + "/credentials.toml")
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	env := map[string]string{"K": "k-1"}
	gwReg := newProbeRegistry(t, stateDir, store, env, map[string]registry.Provider{"gw": gw})
	defReg := newProbeRegistry(t, t.TempDir(), store, env, map[string]registry.Provider{"gw": credentialedDefault})

	t.Run("a row override carries the credential the listing cannot see", func(t *testing.T) {
		// The production call site passes the launch's model exactly as
		// launchconfig materialized it: provider-qualified. Both forms must
		// judge the row's own credential.
		for _, model := range []string{"house-model", "gw/house-model"} {
			if err := validateProviderCredentials("gw", model, gwReg); err != nil {
				t.Fatalf("the gate refused %q, a launch whose row override carries the credential: %v", model, err)
			}
		}
	})
	t.Run("the instance view keeps the bare-name approximation", func(t *testing.T) {
		if err := validateProviderCredentials("gw", "", gwReg); err == nil {
			t.Fatal("with no default row the instance view stays provider-level, and the gate must keep refusing it")
		}
	})
	t.Run("a bare row is judged, not the default row's credential", func(t *testing.T) {
		if err := validateProviderCredentials("gw", "bare-model", defReg); err == nil {
			t.Fatal("the gate passed a launch whose own row resolves no credential — the mid-session 401 it exists to prevent")
		}
	})
	t.Run("the default model still passes", func(t *testing.T) {
		for _, model := range []string{"house-model", "gw/house-model"} {
			if err := validateProviderCredentials("gw", model, defReg); err != nil {
				t.Fatalf("the gate refused %q, the default model's own launch: %v", model, err)
			}
		}
	})
}

// The spawn gate counts command expressions as credential material and
// never executes them. The child process alone runs the command — the
// spec's evaluation contract is resolve time, per request, on the agent
// path — so a preflight execution would mint a second token for every
// stateful or one-time command, double-hit rate limits, and a transient
// failure would block a launch the child's own retry would survive.
func TestCredentialAgreement_GateNeverMintsCommandCredentials(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(cmd string, _ []string) (string, error) {
		runs++
		return "token-for-" + cmd, nil
	}

	dir := t.TempDir()
	stateDir := t.TempDir()
	store, err := credentials.LoadStore(dir + "/credentials.toml")
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	reg := newProbeRegistry(t, stateDir, store, nil,
		map[string]registry.Provider{
			"gw": {
				Base:     "openai-compatible",
				Protocol: registry.ProtocolOpenAIChat,
				Transport: registry.Transport{
					BaseURL: "https://gw.internal.example/v1",
					Auth:    registry.AuthBearer,
				},
				CredentialHeaders: map[string]string{"Authorization": `$(mint-token)`},
				DefaultModel:      "house-model",
				Models: map[string]registry.Model{
					"house-model": {},
				},
			},
		})
	// The hub's registry load fingerprints instance identities through the
	// listing — the pane's pinned surface, which reads the credential it
	// displays, and its mint now sits in the evaluator's cache. Clear both,
	// so the preflight is judged on its own against an empty cache: a gate
	// that expanded command material would have to run it, not borrow it.
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs = 0
	valueexpr.RunCommand = func(cmd string, _ []string) (string, error) {
		runs++
		return "token-for-" + cmd, nil
	}
	if err := validateProviderCredentials("gw", "gw/house-model", reg); err != nil {
		t.Fatalf("the gate refused a model launch whose credential header carries a command: %v", err)
	}
	if err := validateProviderCredentials("gw", "", reg); err != nil {
		t.Fatalf("the gate refused the bare-name view of a command-backed credential: %v", err)
	}
	if runs != 0 {
		t.Fatalf("the gate ran the credential command %d time(s); the preflight must count command material without executing it", runs)
	}
}
