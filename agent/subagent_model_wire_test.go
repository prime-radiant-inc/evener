package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appprojector"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// pluginModelListAdapter is an override that serves a scripted live listing
// and counts the listing calls. Its rows settle membership; the model facts a
// selected profile carries come from the registry (spec §5).
type pluginModelListAdapter struct {
	fakeAdapter

	mu     sync.Mutex
	models []registry.Model
	err    error
	calls  int
}

func (a *pluginModelListAdapter) LiveModels(context.Context) ([]registry.Model, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return append([]registry.Model(nil), a.models...), a.err
}

// listedModels builds a scripted listing from bare model ids.
func listedModels(ids ...string) []registry.Model {
	models := make([]registry.Model, len(ids))
	for i, id := range ids {
		models[i] = registry.Model{ID: id}
	}
	return models
}

// modelRows declares instance rows for the hermetic test registry, so
// Registry.FindModel can find the ids a plugin agent asks for.
func modelRows(ids ...string) map[string]registry.Model {
	rows := make(map[string]registry.Model, len(ids))
	for _, id := range ids {
		rows[id] = registry.Model{}
	}
	return rows
}

func (a *pluginModelListAdapter) listCalls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *pluginModelListAdapter) resetListCalls() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = 0
}

func TestSelectSubagentModel_BuiltinExplorerUsesSelectedModel(t *testing.T) {
	t.Parallel()

	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.6-luna", "gpt-5.6-sol", "gpt-5.4-mini")}
	adapter.name = "openai"
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.6-luna")),
		withAdapter(adapter),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	sess.plugins.agents = agents

	tests := []struct {
		name          string
		explicitModel string
		wantModel     string
	}{
		{name: "inherits parent", wantModel: "gpt-5.6-luna"},
		{name: "honors explicit model", explicitModel: "gpt-5.6-sol", wantModel: "gpt-5.6-sol"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			selected, err := sess.selectSubagentModel(context.Background(), tc.explicitModel, "explorer")
			if err != nil {
				t.Fatalf("selectSubagentModel: %v", err)
			}
			if selected.profile.Model() != tc.wantModel {
				t.Errorf("selected model = %q, want %q", selected.profile.Model(), tc.wantModel)
			}
			if selected.warning != nil {
				t.Errorf("unexpected model selection warning: %#v", selected.warning)
			}
		})
	}
}

func TestSelectSubagentModel_PluginAvailabilityPrecedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		parentModel        string
		pluginModel        string
		explicitModel      string
		initialLiveModels  []registry.Model
		liveModels         []registry.Model
		listErr            error
		wantRequestedModel string
		wantProfileID      string
		wantModel          string
		wantWarning        bool
		wantReason         string
		wantResolverCalls  int
		wantListCalls      int
	}{
		{
			name:               "available exact plugin model wins",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-5.3",
			explicitModel:      "anthropic/boom",
			liveModels:         listedModels("gpt-5.2", "gpt-5.3"),
			wantRequestedModel: "gpt-5.3",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.3",
			wantWarning:        false,
			wantResolverCalls:  0,
			wantListCalls:      1,
		},
		{
			name:               "unusable listing cannot reject plugin model",
			parentModel:        "gpt-5.2",
			pluginModel:        "openai/company-special-v9",
			initialLiveModels:  listedModels("gpt-5.2"),
			liveModels:         listedModels("text-embedding-3-small"),
			wantRequestedModel: "openai/company-special-v9",
			wantProfileID:      "openai",
			wantModel:          "company-special-v9",
			wantResolverCalls:  0,
			wantListCalls:      1,
		},
		{
			// gpt-4.1-nano is a catalog row the instance serves, so the ref
			// resolves and only the live listing can rule it out. The explicit
			// fallback model must itself pass membership, so gpt-5.3 is
			// included alongside gpt-5.2 here.
			name:               "unavailable plugin model uses explicit fallback",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-4.1-nano",
			explicitModel:      "gpt-5.3",
			liveModels:         listedModels("gpt-5.2", "gpt-5.3"),
			wantRequestedModel: "gpt-5.3",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.3",
			wantWarning:        true,
			wantReason:         "unavailable",
			wantResolverCalls:  0,
			wantListCalls:      2,
		},
		{
			// A model no instance serves is refused by the registry alone, so
			// nothing is listed for it at all.
			name:               "unservable plugin model is refused without listing",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-9.9-does-not-exist",
			liveModels:         listedModels("gpt-5.2"),
			wantRequestedModel: "",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.2",
			wantWarning:        true,
			wantReason:         "unavailable",
			wantResolverCalls:  0,
			wantListCalls:      0,
		},
		{
			name:               "unenumerable plugin model inherits parent",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-5.3",
			listErr:            errors.New("models endpoint disabled"),
			wantRequestedModel: "",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.2",
			wantWarning:        true,
			wantReason:         "unverified",
			wantResolverCalls:  0,
			wantListCalls:      1,
		},
		{
			// Both the launch profile's own model (validated at NewSession)
			// and the explicit override must pass membership here.
			name:               "inherit uses explicit model",
			parentModel:        "gpt-5.2",
			pluginModel:        "inherit",
			explicitModel:      "gpt-5.3",
			liveModels:         listedModels("gpt-5.2", "gpt-5.3"),
			wantRequestedModel: "gpt-5.3",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.3",
			wantResolverCalls:  0,
			wantListCalls:      1,
		},
		{
			name:               "inherit without explicit model uses parent",
			parentModel:        "gpt-5.2",
			pluginModel:        "inherit",
			liveModels:         listedModels("gpt-5.2"),
			wantRequestedModel: "",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.2",
			wantResolverCalls:  0,
			wantListCalls:      0,
		},
		{
			name:               "plugin model identical to parent skips enumeration",
			parentModel:        "gpt-5.2",
			pluginModel:        "gpt-5.2",
			liveModels:         listedModels("gpt-5.2"),
			wantRequestedModel: "gpt-5.2",
			wantProfileID:      "openai",
			wantModel:          "gpt-5.2",
			wantResolverCalls:  0,
			wantListCalls:      0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			initialLiveModels := tc.liveModels
			if tc.initialLiveModels != nil {
				initialLiveModels = tc.initialLiveModels
			}
			adapter := &pluginModelListAdapter{models: initialLiveModels, err: tc.listErr}
			adapter.name = "openai"
			client := registryClient(t, map[string]registry.Provider{
				"openai": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{
					"gpt-5.3": {Caps: registry.Caps{ContextWindow: new(753_001)}},
				}},
			}, adapter)
			resolverCalls := 0
			sess := newSession(t,
				withProfile(NewOpenAIProfile(tc.parentModel)),
				withClient(client),
				withConfig(SessionConfig{
					MaxSubagentDepth: 1,
					ResolveProfile: func(string) (*provider.Profile, error) {
						resolverCalls++
						return nil, errors.New("explicit fallback must not be resolved")
					},
					testOnly: testConfig{skipGitSnapshot: true},
				}),
			)
			adapter.mu.Lock()
			adapter.models = tc.liveModels
			adapter.mu.Unlock()
			adapter.resetListCalls()
			sess.plugins.agents = map[string]plugin.Agent{
				"reviewer": {
					Name:       "reviewer",
					Model:      tc.pluginModel,
					PluginName: "test-plugin",
				},
			}

			got, err := sess.selectSubagentModel(context.Background(), tc.explicitModel, "reviewer")
			if err != nil {
				t.Fatalf("selectSubagentModel: %v", err)
			}
			if got.requestedModel != tc.wantRequestedModel {
				t.Errorf("requestedModel = %q, want %q", got.requestedModel, tc.wantRequestedModel)
			}
			if got.profile.ID() != tc.wantProfileID {
				t.Errorf("profile ID = %q, want %q", got.profile.ID(), tc.wantProfileID)
			}
			if got.profile.Model() != tc.wantModel {
				t.Errorf("profile model = %q, want %q", got.profile.Model(), tc.wantModel)
			}
			if (got.warning != nil) != tc.wantWarning {
				t.Fatalf("warning present = %t, want %t", got.warning != nil, tc.wantWarning)
			}
			if got.warning != nil {
				if got.warning.Source != "plugin" ||
					got.warning.Title != "plugin agent model unavailable" ||
					got.warning.PluginName != "test-plugin" {
					t.Errorf("warning = %#v, want plugin fallback warning", got.warning)
				}
				if !strings.Contains(got.warning.Message, tc.wantReason) {
					t.Errorf("warning message = %q, want reason %q", got.warning.Message, tc.wantReason)
				}
			}
			if resolverCalls != tc.wantResolverCalls {
				t.Errorf("resolver calls = %d, want %d", resolverCalls, tc.wantResolverCalls)
			}
			if adapter.listCalls() != tc.wantListCalls {
				t.Errorf("listing calls = %d, want %d", adapter.listCalls(), tc.wantListCalls)
			}
			if tc.name == "available exact plugin model wins" && got.profile.ContextWindowSize() != 753_001 {
				t.Errorf("profile context window = %d, want the registry's 753001", got.profile.ContextWindowSize())
			}
		})
	}
}

// TestSelectSubagentModel_BareIDPrefersTheSessionInstance pins spec §7.5's
// ranking rule: an id the session's own instance serves stays there even when
// a higher-ranked instance serves it too, and the selected profile carries
// that instance's registry facts.
func TestSelectSubagentModel_BareIDPrefersTheSessionInstance(t *testing.T) {
	t.Parallel()

	base := namedInstanceProfile("work", "anthropic", "claude-opus-4-6")
	adapter := &pluginModelListAdapter{models: listedModels("claude-opus-4-6", "claude-sonnet-4-6")}
	adapter.name = "work"
	client := registryClient(t, map[string]registry.Provider{
		// "elsewhere" outranks "work" by name and serves the same id; the
		// session's own instance must still win.
		"elsewhere": {Base: "anthropic", APIKey: "k", Models: modelRows("claude-sonnet-4-6")},
		"work": {Base: "anthropic", APIKey: "k", Models: map[string]registry.Model{
			"claude-opus-4-6":   {},
			"claude-sonnet-4-6": {Caps: registry.Caps{ContextWindow: new(764_002), EffortValues: []string{"low", "high"}, Reasoning: new(true)}},
		}},
	}, adapter)
	sess := newPluginModelSelectionSession(t, base, client, adapter, "claude-sonnet-4-6", nil)

	got, err := sess.selectSubagentModel(context.Background(), "", "reviewer")
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	assertSelectedPluginModel(t, got, "claude-sonnet-4-6", "work", "claude-sonnet-4-6", 764_002)
	if got.profile.Surface() != registry.SurfaceAnthropic {
		t.Errorf("surface = %q, want anthropic", got.profile.Surface())
	}
	if levels := strings.Join(got.profile.ReasoningEffortLevels(), ","); levels != "low,high" {
		t.Errorf("reasoning effort levels = %q, want the registry's low,high", levels)
	}
	if adapter.listCalls() != 1 {
		t.Errorf("listing calls = %d, want 1", adapter.listCalls())
	}
}

// TestSelectSubagentModel_UnservedIDIsUnavailableWithoutListing pins that a
// model no instance serves costs no provider round trip: the registry alone
// refuses it.
func TestSelectSubagentModel_UnservedIDIsUnavailableWithoutListing(t *testing.T) {
	t.Parallel()

	adapter := &pluginModelListAdapter{models: listedModels("k3")}
	adapter.name = "kimi-anthropic"
	client := registryClient(t, map[string]registry.Provider{
		"kimi-anthropic": {Base: "moonshotai", APIKey: "k", Models: modelRows("k3")},
	}, adapter)
	base := resolveTestProfile("kimi-anthropic", map[string]registry.Provider{
		"kimi-anthropic": {Base: "moonshotai", APIKey: "k", Models: modelRows("k3")},
	}, "k3")
	sess := newPluginModelSelectionSession(t, base, client, adapter, "sonnet", nil)

	got, err := sess.selectSubagentModel(context.Background(), "k3", "reviewer")
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	assertPluginFallback(t, got, "k3", "kimi-anthropic", "k3", "unavailable")
	// The plugin model ("sonnet") is refused by the registry without any
	// listing; the one call here is the explicit override "k3"'s membership
	// validation (resolveModelSwitchTarget).
	if adapter.listCalls() != 1 {
		t.Errorf("listing calls = %d, want 1", adapter.listCalls())
	}
}

// TestSelectSubagentModel_QualifiedPluginRefUsesTheSessionResolver pins spec
// §7.5: a plugin ref naming another instance resolves through the session's
// resolver, and the cross-instance profile keeps the parent's communicate
// override.
func TestSelectSubagentModel_QualifiedPluginRefUsesTheSessionResolver(t *testing.T) {
	t.Parallel()

	resolverCalls := 0
	base := WithAllowedDecisions(newKimiAnthropicProfile("k3"), []string{"keep_config"})
	wantCommunicate := subagentModelCommunicateDefinition(t, base)
	kimi := &pluginModelListAdapter{models: listedModels("k3")}
	kimi.name = "kimi-anthropic"
	anthropic := &pluginModelListAdapter{models: listedModels("claude-sonnet-4-6")}
	anthropic.name = "anthropic"
	client := registryClient(t, map[string]registry.Provider{
		"kimi-anthropic": {Base: "moonshotai", APIKey: "k", Models: modelRows("k3")},
		"anthropic": {Base: "anthropic", APIKey: "k", Models: map[string]registry.Model{
			"claude-sonnet-4-6": {Caps: registry.Caps{ContextWindow: new(775_003)}},
		}},
	}, kimi, anthropic)
	sess := newPluginModelSelectionSession(
		t,
		base,
		client,
		kimi,
		"anthropic/claude-sonnet-4-6",
		func(string) (*provider.Profile, error) {
			resolverCalls++
			return newAnthropicProfile("claude-sonnet-4-6"), nil
		},
	)
	// The startup snapshot lists every instance; count only what the plugin
	// selection itself asks the target for.
	anthropic.resetListCalls()

	got, err := sess.selectSubagentModel(context.Background(), "", "reviewer")
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	assertSelectedPluginModel(t, got, "anthropic/claude-sonnet-4-6", "anthropic", "claude-sonnet-4-6", 775_003)
	if resolverCalls != 1 {
		t.Errorf("resolver calls = %d, want 1", resolverCalls)
	}
	if gotCommunicate := subagentModelCommunicateDefinition(t, got.profile); !reflect.DeepEqual(gotCommunicate, wantCommunicate) {
		t.Error("cross-instance selection dropped the parent's communicate override")
	}
	if anthropic.listCalls() != 1 {
		t.Errorf("target instance listing calls = %d, want 1", anthropic.listCalls())
	}
}

// TestSelectSubagentModel_UpstreamNamespaceRefKeepsItsSlash pins that a
// slashed id whose prefix is not an instance stays a model id: an
// OpenRouter-style upstream namespace reaches the provider verbatim.
func TestSelectSubagentModel_UpstreamNamespaceRefKeepsItsSlash(t *testing.T) {
	t.Parallel()

	orInstance := map[string]registry.Provider{
		"openrouter-anthropic": {Base: "openrouter", Protocol: registry.ProtocolAnthropic, Surface: registry.SurfaceAnthropic, APIKey: "k", Models: map[string]registry.Model{
			"anthropic/claude-opus-4-6":   {},
			"anthropic/claude-sonnet-4-6": {Caps: registry.Caps{ContextWindow: new(775_003)}},
		}},
	}
	base := resolveTestProfile("openrouter-anthropic", orInstance, "anthropic/claude-opus-4-6")
	adapter := &pluginModelListAdapter{models: listedModels("anthropic/claude-opus-4-6", "anthropic/claude-sonnet-4-6")}
	adapter.name = "openrouter-anthropic"
	client := registryClient(t, orInstance, adapter)
	sess := newPluginModelSelectionSession(t, base, client, adapter, "anthropic/claude-sonnet-4-6", nil)

	got, err := sess.selectSubagentModel(context.Background(), "", "reviewer")
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	assertSelectedPluginModel(
		t,
		got,
		"anthropic/claude-sonnet-4-6",
		"openrouter-anthropic",
		"anthropic/claude-sonnet-4-6",
		775_003,
	)
}

func TestResolvePluginAgentModel_CustomAndExactMembership(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		requested  string
		rows       map[string]registry.Model
		models     []registry.Model
		wantModel  string
		wantCtx    int
		wantReason string
	}{
		{
			name:      "an instance's own custom row is accepted when advertised",
			requested: "company-special-v9",
			rows: map[string]registry.Model{
				"claude-opus-4-6":    {},
				"company-special-v9": {Caps: registry.Caps{ContextWindow: new(786_004)}},
			},
			// The launch profile's own model (claude-opus-4-6) must also pass
			// membership: NewSession validates it.
			models:    listedModels("claude-opus-4-6", "company-special-v9"),
			wantModel: "company-special-v9",
			wantCtx:   786_004,
		},
		{
			name:       "dated exact ID does not match undated family",
			requested:  "claude-sonnet-4-6-20260729",
			rows:       modelRows("claude-opus-4-6", "claude-sonnet-4-6"),
			models:     listedModels("claude-opus-4-6", "claude-sonnet-4-6"),
			wantReason: "unavailable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			adapter := &pluginModelListAdapter{models: tc.models}
			adapter.name = "anthropic"
			client := registryClient(t, map[string]registry.Provider{
				"anthropic": {Base: "anthropic", APIKey: "k", Models: tc.rows},
			}, adapter)
			sess := newPluginModelSelectionSession(
				t,
				newAnthropicProfile("claude-opus-4-6"),
				client,
				adapter,
				"",
				nil,
			)

			got := sess.resolvePluginAgentModel(context.Background(), sess.currentProfile(), tc.requested)
			if got.reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", got.reason, tc.wantReason)
			}
			if tc.wantReason != "" {
				if got.profile != nil {
					t.Errorf("profile = %#v, want nil on failed membership", got.profile)
				}
				return
			}
			if got.profile == nil {
				t.Fatal("profile = nil, want successful custom model")
			}
			if got.profile.Model() != tc.wantModel {
				t.Errorf("model = %q, want %q", got.profile.Model(), tc.wantModel)
			}
			if got.profile.ContextWindowSize() != tc.wantCtx {
				t.Errorf("context window = %d, want the registry's %d", got.profile.ContextWindowSize(), tc.wantCtx)
			}
		})
	}
}

// TestResolvePluginAgentModel_CarriesRegistryFactsAndKeepsCommunicateOverride
// pins the overlay half of the plugin path: the selected profile takes the
// registry's caps for the chosen row — including a reasoning = false that
// clears the effort ladder — while the parent's communicate override survives.
func TestResolvePluginAgentModel_CarriesRegistryFactsAndKeepsCommunicateOverride(t *testing.T) {
	t.Parallel()

	base := WithAllowedDecisions(namedInstanceProfile("work", "openai", "gpt-5.2"), []string{"keep_config"})
	wantCommunicate := subagentModelCommunicateDefinition(t, base)
	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.2", "gpt-5.3")}
	adapter.name = "work"
	client := registryClient(t, map[string]registry.Provider{
		"work": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{
			"gpt-5.3": {Caps: registry.Caps{ContextWindow: new(654_321), Reasoning: new(false)}},
		}},
	}, adapter)
	sess := newPluginModelSelectionSession(t, base, client, adapter, "", nil)

	got := sess.resolvePluginAgentModel(context.Background(), sess.currentProfile(), "gpt-5.3")
	if got.reason != "" {
		t.Fatalf("reason = %q, want success", got.reason)
	}
	if got.profile == nil {
		t.Fatal("profile = nil, want the selected row")
	}
	if got.profile.ID() != "work" || got.profile.Model() != "gpt-5.3" {
		t.Errorf("profile = %q/%q, want work/gpt-5.3", got.profile.ID(), got.profile.Model())
	}
	if got.profile.ContextWindowSize() != 654_321 {
		t.Errorf("context window = %d, want the registry's 654321", got.profile.ContextWindowSize())
	}
	if got.profile.SupportsReasoning() {
		t.Error("SupportsReasoning = true, want the registry's reasoning = false")
	}
	if levels := got.profile.ReasoningEffortLevels(); len(levels) != 0 {
		t.Errorf("reasoning effort levels = %v, want none for reasoning = false", levels)
	}
	if gotCommunicate := subagentModelCommunicateDefinition(t, got.profile); !reflect.DeepEqual(gotCommunicate, wantCommunicate) {
		t.Error("communicate override changed after the plugin selection")
	}
	if adapter.listCalls() != 1 {
		t.Errorf("listing calls = %d, want 1", adapter.listCalls())
	}
}

func TestSelectSubagentModel_AllowanceGuardPrecedesEnumeration(t *testing.T) {
	t.Parallel()

	// The launch profile's own model (gpt-5.2) must also pass membership.
	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.2", "gpt-5.3")}
	adapter.name = "openai"
	client := registryClient(t, map[string]registry.Provider{
		"openai": {Base: "openai", APIKey: "k", Models: modelRows("gpt-5.3")},
	}, adapter)
	sess := newPluginModelSelectionSession(t, NewOpenAIProfile("gpt-5.2"), client, adapter, "gpt-5.3", nil)
	sess.mu.Lock()
	sess.delegationAllowance = 0
	sess.mu.Unlock()

	_, err := sess.selectSubagentModel(context.Background(), "", "reviewer")
	if err == nil || err.Error() != "delegation not permitted: your delegation_allowance is 0" {
		t.Fatalf("selectSubagentModel error = %v, want allowance guard error", err)
	}
	if adapter.listCalls() != 0 {
		t.Errorf("listing calls = %d, want 0", adapter.listCalls())
	}
}

// TestSelectSubagentModel_ExplicitModelRejectedWhenAbsentFromLiveList verifies
// the delegate-dispatch wiring: an explicit delegate model override that a
// successfully-fetched live listing doesn't contain fails the model selection
// (not just a warn-and-fallback), naming the requested model and a live
// alternative.
func TestSelectSubagentModel_ExplicitModelRejectedWhenAbsentFromLiveList(t *testing.T) {
	t.Parallel()

	// The launch profile's own model (gpt-5.2) must pass membership; the
	// requested override (gpt-9.9-does-not-exist) is deliberately absent.
	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.2", "gpt-5.3")}
	adapter.name = "openai"
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.2")),
		withAdapter(adapter),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)

	_, err := sess.selectSubagentModel(context.Background(), "gpt-9.9-does-not-exist", "")
	if err == nil {
		t.Fatal("selectSubagentModel with an unavailable explicit model = nil error, want non-nil")
	}
	if !strings.Contains(err.Error(), "gpt-9.9-does-not-exist") {
		t.Fatalf("error = %q, want it to name the requested model", err.Error())
	}
	if !strings.Contains(err.Error(), "gpt-5.3") {
		t.Fatalf("error = %q, want it to name a live alternative %q", err.Error(), "gpt-5.3")
	}
}

// TestSelectSubagentModel_ExplicitModelEnumerationFailure_FailsOpen verifies
// that an explicit delegate model override still succeeds unvalidated when the
// instance can't be listed (fail-open, matching resolveModelSwitchTarget's
// SetModel behavior).
func TestSelectSubagentModel_ExplicitModelEnumerationFailure_FailsOpen(t *testing.T) {
	t.Parallel()

	adapter := &pluginModelListAdapter{models: listedModels("gpt-5.2")}
	adapter.name = "openai"
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.2")),
		withAdapter(adapter),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)
	adapter.err = errors.New("models endpoint disabled")

	got, err := sess.selectSubagentModel(context.Background(), "gpt-9.9-unverifiable", "")
	if err != nil {
		t.Fatalf("selectSubagentModel with an unlistable instance should fail open, got error: %v", err)
	}
	if got.profile.Model() != "gpt-9.9-unverifiable" {
		t.Fatalf("profile model = %q, want unverified override %q", got.profile.Model(), "gpt-9.9-unverifiable")
	}
}

func newPluginModelSelectionSession(
	t *testing.T,
	base *provider.Profile,
	client *llm.Client,
	adapter *pluginModelListAdapter,
	pluginModel string,
	resolver func(string) (*provider.Profile, error),
) *Session {
	t.Helper()
	sess := newSession(t,
		withProfile(base),
		withClient(client),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			ResolveProfile:   resolver,
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)
	adapter.resetListCalls()
	sess.plugins.agents = map[string]plugin.Agent{
		"reviewer": {
			Name:       "reviewer",
			Model:      pluginModel,
			PluginName: "test-plugin",
		},
	}
	return sess
}

func assertSelectedPluginModel(
	t *testing.T,
	got subagentModelSelection,
	wantRequested string,
	wantProfileID string,
	wantModel string,
	wantContextWindow int,
) {
	t.Helper()
	if got.requestedModel != wantRequested {
		t.Errorf("requestedModel = %q, want %q", got.requestedModel, wantRequested)
	}
	if got.profile == nil {
		t.Fatal("profile = nil")
	}
	if got.profile.ID() != wantProfileID || got.profile.Model() != wantModel {
		t.Errorf(
			"profile = %q/%q, want %q/%q",
			got.profile.ID(),
			got.profile.Model(),
			wantProfileID,
			wantModel,
		)
	}
	if got.profile.ContextWindowSize() != wantContextWindow {
		t.Errorf(
			"context window = %d, want the registry's %d",
			got.profile.ContextWindowSize(),
			wantContextWindow,
		)
	}
	if got.warning != nil {
		t.Errorf("warning = %#v, want nil", got.warning)
	}
}

func assertPluginFallback(
	t *testing.T,
	got subagentModelSelection,
	wantRequested string,
	wantProfileID string,
	wantModel string,
	wantReason string,
) {
	t.Helper()
	if got.requestedModel != wantRequested {
		t.Errorf("requestedModel = %q, want %q", got.requestedModel, wantRequested)
	}
	if got.profile == nil {
		t.Fatal("profile = nil")
	}
	if got.profile.ID() != wantProfileID || got.profile.Model() != wantModel {
		t.Errorf(
			"profile = %q/%q, want %q/%q",
			got.profile.ID(),
			got.profile.Model(),
			wantProfileID,
			wantModel,
		)
	}
	if got.warning == nil {
		t.Fatal("warning = nil, want plugin fallback warning")
	}
	if !strings.Contains(got.warning.Message, wantReason) {
		t.Errorf("warning message = %q, want reason %q", got.warning.Message, wantReason)
	}
}

func subagentModelCommunicateDefinition(t *testing.T, profile *provider.Profile) llm.ToolDefinition {
	t.Helper()
	for _, def := range profile.ToolDefinitions() {
		if def.Name == "communicate" {
			return def
		}
	}
	t.Fatal("profile has no communicate definition")
	return llm.ToolDefinition{}
}

// A subagent reaches the transcript first as the coordinator's `delegate` tool
// call: a commandExecution item whose callId is the one the subagent's own
// record names as originToolCallId, whose description is the call's intent,
// and whose output is the launch receipt, settled as soon as the receipt
// returns. A client that loses that callId, or reads a settled call as a
// finished subagent, shows every running subagent as "done"; a hand-built item
// can't catch that, because it only carries the fields its author thought of.
//
// This test is the corpus for those rows. It announces the calls and returns
// their results the way a session records them (one ASSISTANT entry, one
// TOOL_RESULTS entry) and projects both turns through apptranscript the way
// history reaches the wire. The delegate and both delegate_send calls run for
// real, on a session whose child blocks in its first model call until the
// recording lets it answer. The first send waits for the child to reach that
// call, so it always steers a running delegate. The second waits for the
// delegate's reply: it is sent once the delegate has gone idle, and returns
// the reply the child's next generation gives it. The shell and task_list
// outputs are hand-written text, since those rows read only their calls'
// intents and states. The phone's transcript row tests read the file this
// test pins.
//
// Regenerate after an intentional change with `make fuzz-goldens`
// (wire_fixture_test.go).

// subagentWireFixturePath is the committed corpus the phone reads.
const subagentWireFixturePath = "testdata/subagentwire/calls.json"

type subagentWireCall struct {
	id     string
	tool   string
	args   map[string]any
	output string
	state  json.RawMessage
}

// The delegate's id, its child session's id and the session's state
// directory are minted per run; the corpus records each as one of these.
const (
	subagentWireDelegateID   = "dlg_02wMz5TxvSettleRace001"
	subagentWireChildSession = "02wMz5TxvChildSession1"
	subagentWireStateDir     = "/home/jesse/.local/state/evener"
)

// The waiting send's question, and the reply the delegate gives it.
const (
	subagentWireQuestion = "Is drain ordering safe now?"
	subagentWireReply    = "Yes: tree settle now waits for the drain, and a test pins the order."
)

// subagentWireSession is a session that can delegate, whose children block
// in their first model call until the returned answer func is called (or the
// test ends): a delegate it starts stays running until the recording lets it
// answer. The channel it returns closes when a child reaches that call. A
// child answers through its result tool, and answers the waiting send's
// question with subagentWireReply.
func subagentWireSession(t *testing.T) (*Session, string, <-chan struct{}, func()) {
	t.Helper()
	stateDir := realTempDirForTest(t)
	reached := make(chan struct{})
	var reachedOnce, releaseOnce sync.Once
	release := make(chan struct{})
	answer := func() { releaseOnce.Do(func() { close(release) }) }
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
		reachedOnce.Do(func() { close(reached) })
		<-release
		// The request carries the whole history, so only the generation the
		// question started sees it.
		if requestContainsText(req, subagentWireQuestion) {
			return agenttest.FinalResponse(subagentWireReply)
		}
		return agenttest.FinalResponse("Fixed the race between tree settle and the drain.")
	}})
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	workspace := realTempDirForTest(t)
	s, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		// The host's sandbox facts fixed, so the receipt is the same on every
		// machine.
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(workspace)},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// Cleanups run last-registered first: the child's model call returns
	// before the session closes.
	t.Cleanup(s.Close)
	t.Cleanup(answer)
	return s, stateDir, reached, answer
}

// arguments is the call's arguments as the model sends them.
func (c subagentWireCall) arguments(t *testing.T) json.RawMessage {
	t.Helper()
	args, err := json.Marshal(c.args)
	if err != nil {
		t.Fatalf("%s arguments: %v", c.id, err)
	}
	return args
}

// run executes one call on the session the way its tool round does, failing
// the test on an error result.
func (c subagentWireCall) run(t *testing.T, s *Session) subagentWireCall {
	t.Helper()
	res := executeDelegateTool(context.Background(), s, c.id, c.tool, c.args)
	if res.IsError {
		t.Fatalf("%s: the %s call failed: %s", c.id, c.tool, res.Output)
	}
	c.output, c.state = res.Output, res.ToolState
	return c
}

func TestSubagentCallWireFixtures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, stateDir, childRunning, answer := subagentWireSession(t)
		delegate := subagentWireCall{
			id:   "call_delegate_1",
			tool: "delegate",
			args: map[string]any{
				"prompt": "Find and fix the race between tree settle and the drain.",
				"name":   "settle-race",
				"intent": "Fix race in tree settle",
			},
		}.run(t, s)
		var receipt delegateCreateResult
		if err := json.Unmarshal([]byte(delegate.output), &receipt); err != nil || receipt.DelegateID == "" {
			t.Fatalf("delegate receipt %q names no delegate: %v", delegate.output, err)
		}
		// The send steers the delegate only once its child is in its model call,
		// so it always finds the delegate running.
		select {
		case <-childRunning:
		case <-time.After(30 * time.Second):
			t.Fatal("the delegate's child never reached its first model call")
		}
		steer := subagentWireCall{
			id:   "call_send_1",
			tool: "delegate_send",
			args: map[string]any{"to": receipt.DelegateID, "content": "Also check drain ordering.", "intent": "Tell it to check drain ordering"},
		}.run(t, s)
		// Let the child answer, and send the question once the delegate is idle.
		answer()
		requireDelegateIdle(t, s, receipt.DelegateID)
		waiting := subagentWireCall{
			id:   "call_send_2",
			tool: "delegate_send",
			args: map[string]any{"to": receipt.DelegateID, "content": subagentWireQuestion, "max_wait_ms": 60000, "intent": "Ask whether drain ordering is safe"},
		}.run(t, s)
		calls := []subagentWireCall{
			delegate,
			steer,
			waiting,
			{
				id:     "call_shell_1",
				tool:   "shell",
				args:   map[string]any{"command": "go test ./agent/...", "intent": "Run the agent tests"},
				output: "ok  \tprimeradiant.com/evener/agent\t12.3s",
			},
			{
				id:     "call_tasks_1",
				tool:   "task_list",
				args:   map[string]any{"operation": "update", "id": 3, "status": "done"},
				output: `{"tasks":[{"id":3,"status":"done"}]}`,
			},
		}

		announce := llm.Message{Role: llm.RoleAssistant}
		results := llm.Message{Role: llm.RoleTool}
		for _, call := range calls {
			announce.Content = append(announce.Content, llm.ContentPart{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: call.id, Name: call.tool, Arguments: call.arguments(t)},
			})
			results.Content = append(results.Content, llm.ContentPart{
				Kind:       llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{ToolCallID: call.id, Name: call.tool, Content: call.output, ToolState: call.state},
			})
		}
		reg := apptranscript.NewToolCallRegistry()
		items, _ := apptranscript.ProjectTurnParts("turn_1", 1, schema.Turn{Kind: schema.TurnAssistant, Message: announce, Timestamp: wireFixtureStart}, reg, nil, nil)
		resultItems, _ := apptranscript.ProjectTurnParts("turn_1", 2, schema.Turn{Kind: schema.TurnToolResults, Message: results, Timestamp: wireFixtureStart.Add(2 * time.Second)}, reg, nil, nil)
		items = append(items, resultItems...)

		relocate := strings.NewReplacer(
			receipt.DelegateID, subagentWireDelegateID,
			receipt.ChildSessionID, subagentWireChildSession,
			stateDir, subagentWireStateDir,
		)
		checkWireFixture(t, subagentWireFixturePath, struct {
			Note  string               `json:"note"`
			Items []appwire.ThreadItem `json:"items"`
		}{
			Note:  "One ASSISTANT entry announcing delegate, two delegate_sends, shell (with an intent) and task_list (without one), and the TOOL_RESULTS entry answering them, projected through apptranscript. The delegate and delegate_send calls ran for real (the delegate's id, its child session's id and the state directory fixed): the first send steered the running delegate, and the second, sent once it was idle, waited for and returned its reply (its run times fixed too). The shell and task_list outputs are hand-written text.",
			Items: toolWireRelocated(t, items, func(encoded string) string { return subagentWireRunTimesFixed(t, relocate.Replace(encoded)) }),
		}, "the AppWire package, frontend and iPhone tests that read it")
	})
}

// requireDelegateIdle waits until every other goroutine in the test's synctest
// bubble is blocked, then asserts delegateID's generation has finished and the
// delegate reads idle. It reads the controller's own state: the session's
// event stream is best effort and could drop the idle event.
func requireDelegateIdle(t *testing.T, s *Session, delegateID string) {
	t.Helper()
	synctest.Wait()
	aggregate := delegateAggregateSnapshot(t, s.delegateController, delegateID)
	if aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
		t.Fatalf("the quiet delegate reads phase %v with run open %v, want idle with no run open", aggregate.Phase, aggregate.CurrentRunOpen)
	}
}

// subagentWireRunTimes are the run times a delegate_send result carries,
// which are the clock's, in the order a run's times must fall, each with the
// time after the fixture's start the fixture records it at.
var subagentWireRunTimes = []struct {
	field string
	after time.Duration
}{
	{"run_started_at", time.Second},
	{"latest_activity_at", 1500 * time.Millisecond},
	{"run_ended_at", 2 * time.Second},
}

// subagentWireRunTimesFixed records each run time as a fixed time after the
// fixture's start, by field, so two equal times can't swap places. It first
// checks the recorded times are real and in order (started, then latest
// activity, then ended), and that none appears escaped inside a string the
// replacement can't reach.
func subagentWireRunTimesFixed(t *testing.T, encoded string) string {
	t.Helper()
	var previous time.Time
	for i, run := range subagentWireRunTimes {
		if strings.Contains(encoded, `\"`+run.field+`\"`) {
			t.Fatalf("a %s appears escaped inside a string, where the fixture can't fix it", run.field)
		}
		pattern := regexp.MustCompile(`"` + run.field + `":"([^"]*)"`)
		matches := pattern.FindAllStringSubmatch(encoded, -1)
		if len(matches) == 0 {
			t.Fatalf("the waiting send's result carries no %s", run.field)
		}
		var recorded time.Time
		for _, match := range matches {
			at, err := time.Parse(time.RFC3339Nano, match[1])
			if err != nil {
				t.Fatalf("%s %q isn't a time: %v", run.field, match[1], err)
			}
			recorded = at
		}
		if i > 0 && recorded.Before(previous) {
			t.Fatalf("%s %v is before %s %v", run.field, recorded, subagentWireRunTimes[i-1].field, previous)
		}
		previous = recorded
		encoded = pattern.ReplaceAllLiteralString(encoded, `"`+run.field+`":"`+wireFixtureStart.Add(run.after).Format(time.RFC3339Nano)+`"`)
	}
	return encoded
}

// A finished subagent's outcome reaches the phone through delegates/list.
// This corpus records the compact domain response and a resumed run with
// identical timestamps, so clients must join reports by run generation.
// The legacy tree response remains recorded for consumers of that fixture:
// the thread/read roster drops the report (appwire.SlimDelegateForRoster), so
// the transcript's subagent row reads it from the same tree the Subagents list
// does. The row picks its line from the delegate's outcome, packet kind and
// message, and a hand-built tree carries only the fields its author thought
// of — a report the hub sends JSON-encoded, or a stop that arrives as a
// cancelled outcome with the stop message, would pass a hand-built test and
// fail on the wire.
//
// This test is the corpus for those rows. It finishes three subagents the way
// a run does (delegateFinishFromRun, the journal events the controller
// appends) — one that reported, one the user stopped, one that failed — and
// reads the session's activity tree as evener/jobs/list answers it.
//
// Regenerate after an intentional change with `make fuzz-goldens`
// (wire_fixture_test.go).

// subagentOutcomeWireFixturePath is the committed corpus the phone reads.
const subagentOutcomeWireFixturePath = "testdata/subagentwire/outcomes.json"

func TestSubagentOutcomeWireFixtures(t *testing.T) {
	t.Parallel()
	stateDir := realTempDirForTest(t)
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	runs := []struct {
		id     string
		title  string
		inputs delegateTerminalRunInputs
	}{
		{
			id:    "dlg_reported",
			title: "Fix race in tree settle",
			inputs: delegateTerminalRunInputs{
				result:       "Fixed the race: settle now waits for the drain.\n\nThe new test covers both orders.",
				communicated: true,
			},
		},
		{
			id:     "dlg_stopped",
			title:  "Bisect the flaky test",
			inputs: delegateTerminalRunInputs{runErr: context.Canceled, stoppedByUser: true},
		},
		{
			id:     "dlg_failed",
			title:  "Update the lockfile",
			inputs: delegateTerminalRunInputs{runErr: errors.New("provider returned 500\nretry-after: 30")},
		},
	}
	for i, run := range runs {
		descriptor := stableReadonlyDescriptor(s, run.id)
		descriptor.Name = strings.TrimPrefix(run.id, "dlg_") + "-delegate"
		descriptor.Task = run.title
		descriptor.Description = run.title
		started := wireFixtureStart.Add(time.Duration(i) * time.Minute)
		inputs := run.inputs
		inputs.descriptor = descriptor
		inputs.startedAt = started
		inputs.latestActivityAt = started.Add(20 * time.Second)
		inputs.endedAt = started.Add(30 * time.Second)
		seedStableReadonlyFinish(t, s, run.id, descriptor, started, delegateFinishFromRun(inputs), true)
	}

	delegates, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	delegates.Context.Epoch = "fixture"
	delegateWire, err := json.Marshal(delegates)
	if err != nil {
		t.Fatal(err)
	}
	delegateWire = []byte(strings.ReplaceAll(string(delegateWire), s.ID(), "root"))

	tree, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("JobActivityTree: %v", err)
	}
	for _, run := range runs {
		stableReadonlyActivityRow(t, tree, run.id)
	}
	// A failed run's cause rides beside its reason code: the error's first
	// line, on the activity tree, the status roster and delegate/updated.
	if got := stableReadonlyActivityRow(t, tree, "dlg_failed"); got["reason"] != "run_error" || got["error"] != "provider returned 500" {
		t.Fatalf("failed row reason=%v error=%v, want reason run_error and error %q", got["reason"], got["error"], "provider returned 500")
	}
	if got := stableReadonlyActivityRow(t, tree, "dlg_reported"); got["error"] != nil {
		t.Fatalf("reported row error=%v, want none", got["error"])
	}
	var failedRow delegateSnapshot
	for _, row := range s.delegateController.Snapshot().rows {
		if row.id == "dlg_failed" {
			failedRow = row
		}
	}
	status := delegateStatusInfoFromSnapshot(wireFixtureStart, s.ID(), failedRow)
	if status.Error != "provider returned 500" {
		t.Fatalf("status error=%q, want %q", status.Error, "provider returned 500")
	}
	if updated := delegateUpdatedDataFromStatus(status); updated.Error != "provider returned 500" {
		t.Fatalf("delegate/updated error=%q, want %q", updated.Error, "provider returned 500")
	}
	// The session's id is minted per run; the corpus names it "root".
	encoded, err := json.Marshal(appwire.JobsListResponse{Data: tree})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var response json.RawMessage = []byte(strings.ReplaceAll(string(encoded), s.ID(), "root"))

	projectedNotification := func(row delegateSnapshot) (json.RawMessage, appwire.EvenerDelegateInfo) {
		t.Helper()
		data := delegateUpdatedDataFromStatus(delegateFrameStatusInfo(wireFixtureStart, s.ID(), row))
		projector := appprojector.NewAppEventProjector(s.ID(), bucketref.RefFor("", s.ID()))
		notifications := projector.Project(events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: s.ID(), Data: data})
		if len(notifications) != 1 {
			t.Fatalf("projected notifications = %+v, want one", notifications)
		}
		params, ok := notifications[0].Params.(appwire.EvenerDelegateParams)
		if !ok {
			t.Fatalf("projected params = %T, want appwire.EvenerDelegateParams", notifications[0].Params)
		}
		wire, err := json.Marshal(struct {
			Method string                       `json:"method"`
			Params appwire.EvenerDelegateParams `json:"params"`
		}{Method: notifications[0].Method, Params: params})
		if err != nil {
			t.Fatal(err)
		}
		wire = []byte(strings.ReplaceAll(string(wire), s.ID(), "root"))
		return wire, params.Delegate
	}
	snapshot := func(delegateID string) delegateSnapshot {
		t.Helper()
		for _, row := range s.delegateController.Snapshot().rows {
			if row.id == delegateID {
				return row
			}
		}
		t.Fatalf("controller snapshot missing %s", delegateID)
		return delegateSnapshot{}
	}
	delegateRow := func(page appwire.SessionDelegatesResponse, delegateID string) appwire.SessionDelegate {
		t.Helper()
		for _, row := range page.Delegates {
			if row.DelegateID == delegateID {
				return row
			}
		}
		t.Fatalf("delegates response missing %s", delegateID)
		return appwire.SessionDelegate{}
	}
	encodeDelegates := func(page appwire.SessionDelegatesResponse) json.RawMessage {
		t.Helper()
		page.Context.Epoch = "fixture"
		wire, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		return []byte(strings.ReplaceAll(string(wire), s.ID(), "root"))
	}

	// Same timestamps deliberately demonstrate that generation, not a clock,
	// distinguishes a resumed run's report from its predecessor.
	c := s.delegateController
	nextPacket := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"Second run report."`)}
	c.mu.Lock()
	_, err = c.appendLocked(
		delegateControllerRunStartedEvent("dlg_reported", 2, delegatestore.TriggerOwnerInput, wireFixtureStart),
		// An update the resumed run posted before reporting: delegates/list
		// and its reportPreview read only the report.
		delegatestore.Event{
			Kind:         delegatestore.EventDelegateUpdatePosted,
			DelegateID:   "dlg_reported",
			UpdatePosted: &delegatestore.UpdatePosted{Generation: 2, Message: "Need the schema before I continue."},
		},
	)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	resumedOpen, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	resumedOpenWire := encodeDelegates(resumedOpen)
	resumedOpenNotification, openFrame := projectedNotification(snapshot("dlg_reported"))
	openRow := delegateRow(resumedOpen, "dlg_reported")
	if openFrame.RunGeneration != openRow.RunGeneration || openFrame.ProjectionRevision != openRow.ProjectionRevision {
		t.Fatalf("resumed-open frame generation/revision=%d/%d, read=%d/%d", openFrame.RunGeneration, openFrame.ProjectionRevision, openRow.RunGeneration, openRow.ProjectionRevision)
	}
	if openFrame.Outcome != "" || openFrame.Reason != "" || openFrame.Error != "" || openFrame.RunEndedAt != "" || openFrame.Terminal || openFrame.ReportPreview != "" {
		t.Fatalf("resumed-open frame retained a prior ending: %+v", openFrame)
	}

	c.mu.Lock()
	_, err = c.appendLocked(delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: "dlg_reported", generation: 2}), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", wireFixtureStart.Add(30*time.Second), delegatetree.DeliveryID("dlg_reported", 2), &nextPacket))
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	resumedWire := encodeDelegates(resumed)
	resumedFinishedNotification, finishedFrame := projectedNotification(snapshot("dlg_reported"))
	finishedRow := delegateRow(resumed, "dlg_reported")
	if finishedFrame.RunGeneration != finishedRow.RunGeneration || finishedFrame.ProjectionRevision != finishedRow.ProjectionRevision || finishedFrame.Outcome != finishedRow.Outcome || finishedFrame.ReportPreview != finishedRow.ReportPreview {
		t.Fatalf("resumed-finished frame/read mismatch: frame=%+v read=%+v", finishedFrame, finishedRow)
	}
	checkWireFixture(t, subagentOutcomeWireFixturePath, struct {
		Note                         string          `json:"note"`
		Response                     json.RawMessage `json:"response"`
		DelegatesResponse            json.RawMessage `json:"delegatesResponse"`            //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
		ResumedDelegatesResponse     json.RawMessage `json:"resumedDelegatesResponse"`     //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
		ResumedOpenDelegatesResponse json.RawMessage `json:"resumedOpenDelegatesResponse"` //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
		ResumedOpenNotification      json.RawMessage `json:"resumedOpenNotification"`      //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
		ResumedFinishedNotification  json.RawMessage `json:"resumedFinishedNotification"`  //nolint:tagliatelle // AppWire corpus key consumed by the typed phone fixture.
	}{
		Note:                         "evener/jobs/list's answer for a coordinator with three finished subagents: one that reported, one the user stopped, one whose provider failed. Each is finished through delegateFinishFromRun and the controller's journal events, and read through Session.JobActivityTree; the session id is written as root.",
		Response:                     response,
		DelegatesResponse:            delegateWire,
		ResumedDelegatesResponse:     resumedWire,
		ResumedOpenDelegatesResponse: resumedOpenWire,
		ResumedOpenNotification:      resumedOpenNotification,
		ResumedFinishedNotification:  resumedFinishedNotification,
	}, "the AppWire package, frontend and iPhone tests that read it")
}

// TestSubagentSeesFailingInputExcerpt drives the real delegate path with a
// scripted child whose first model turn emits a write_file call with truncated
// JSON arguments — the production failure mode behind "unexpected end of JSON
// input" — and asserts the subagent's NEXT model-facing request carries the
// failing-input excerpt in the error tool result. This proves the coaching a
// subagent actually receives quotes the bit of its own output that failed
// parsing, not just a bare parse error.
func TestSubagentSeesFailingInputExcerpt(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	env := &agenttest.DenyEnv{WorkDir: lifecycleWorkDir}
	stateDir := t.TempDir()

	parentClient := llm.NewClient()
	parentClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("parent")
	}})

	// The child's script: turn 1 emits a write_file call whose arguments are
	// truncated mid-string (unrepairable; RepairJSON only fixes escapes).
	const truncatedArgs = `{"content": "# Report\n\nall work so far...", "file_path": "/tmp/report.md`
	var childAdapter *agenttest.FakeAdapter
	var factoryCalls atomic.Int64
	factory := func() *llm.Client {
		factoryCalls.Add(1)
		childAdapter = &agenttest.FakeAdapter{Provider: "openai"}
		childAdapter.SetSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "call_truncated",
					Name:      "write_file",
					Arguments: []byte(truncatedArgs),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("child recovered and done")
			},
		})
		c := llm.NewClient()
		c.Register(childAdapter)
		registerTestSessionNamer(c)
		return c
	}

	cfg := SessionConfig{
		StateDir:              stateDir,
		clock:                 clk,
		MaxSubagentDepth:      1,
		MaxToolRoundsPerInput: 10,
		LLMSleep:              func(_ context.Context, d time.Duration) error { clk.Sleep(d); return nil },
	}
	cfg.testOnly.childClientFactory = factory

	sess, err := NewSession(parentClient, withTestSessionNamer(parentClient, NewOpenAIProfile("gpt-5.2")), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		for range sess.Events() {
		}
		close(drainDone)
	}()
	defer func() {
		sess.Close()
		<-drainDone
	}()

	ctx := tripwireCtx(t)
	res := sess.createDelegate(ctx, delegateArgs{Task: "write the report", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", res.TranscriptRef, err)
	}
	child := sess.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	<-done
	if factoryCalls.Load() != 1 {
		t.Fatalf("childClientFactory calls = %d, want 1", factoryCalls.Load())
	}
	if childAdapter == nil {
		t.Fatal("child adapter was never created")
	}

	reqs := childAdapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("child adapter requests = %d, want 2 (malformed turn + recovery turn)", len(reqs))
	}

	// The second request is what the subagent's model sees AFTER the failed
	// call: it must carry the error tool result quoting the failing input.
	recovery, err := json.Marshal(reqs[1])
	if err != nil {
		t.Fatalf("marshal recovery request: %v", err)
	}
	got := string(recovery)
	for _, want := range []string{
		"arguments were not valid JSON",
		"unexpected end of JSON input",
		"near byte",
		`\u003e\u003e\u003e`, // json.Marshal escapes ">" as \u003e
		"/tmp/report.md",
		"Send a single JSON object",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("subagent recovery request missing %q\nrequest: %s", want, got)
		}
	}
	packet := loadDelegateTerminalPacket(t, sess, res.DelegateID)
	var output string
	if err := json.Unmarshal(packet.Message, &output); err != nil {
		t.Fatalf("decode stable terminal message: %v", err)
	}
	if !strings.Contains(output, "child recovered") {
		t.Fatalf("subagent did not report recovery: output=%q", output)
	}

	// The child's durable transcript must preserve the model's raw argument
	// bytes verbatim — the post-mortem sees what the child actually sent,
	// not just the replay-safe empty object.
	childTranscriptPath := schema.SessionTranscriptPath(stateDir, childID)
	childLines := readTranscriptLines(t, childTranscriptPath)
	requireTranscriptRawArguments(t, childLines, truncatedArgs)
	_, childEntries, _, err := transcriptview.ReadTranscript(context.Background(), childTranscriptPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	childCall, ok := findToolCallInHistory(ResumeHistory(childEntries), "call_truncated")
	if !ok {
		t.Fatalf("child history missing the truncated call_truncated")
	}
	if got := string(childCall.Arguments); got != "{}" {
		t.Fatalf("child call_truncated arguments = %q, want the replay-safe {}", got)
	}
	if got := childCall.RawArguments; got != truncatedArgs {
		t.Fatalf("child call_truncated raw arguments = %q, want the truncated bytes verbatim %q", got, truncatedArgs)
	}
}

// TestSubagentUnquotedKeyToolCallRecoversAndExecutes drives the real delegate
// path with a scripted child whose first model turn emits a task_list call
// with a bare identifier object key — the observed session-034TMrIEL8VtHauQnvpW0I
// failure shape. The unquoted-key repair must recover the call inside the
// child so it executes, and the child's next model-facing request must not
// carry the invalid-JSON coaching at all.
func TestSubagentUnquotedKeyToolCallRecoversAndExecutes(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	env := &agenttest.DenyEnv{WorkDir: lifecycleWorkDir}
	stateDir := t.TempDir()

	parentClient := llm.NewClient()
	parentClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("parent")
	}})

	// The child's script: turn 1 emits a task_list add call whose top-level
	// key is unquoted (recoverable by the unquoted-key repair); turn 2 wraps up.
	const unquotedArgs = `{add: [{"type": "implement", "description": "child task", "prompt": "do the work"}]}`
	var childAdapter *agenttest.FakeAdapter
	factory := func() *llm.Client {
		childAdapter = &agenttest.FakeAdapter{Provider: "openai"}
		childAdapter.SetSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "call_unq",
					Name:      "task_list",
					Arguments: []byte(unquotedArgs),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("child recovered and done")
			},
		})
		c := llm.NewClient()
		c.Register(childAdapter)
		registerTestSessionNamer(c)
		return c
	}

	cfg := SessionConfig{
		StateDir:              stateDir,
		clock:                 clk,
		MaxSubagentDepth:      1,
		MaxToolRoundsPerInput: 10,
		LLMSleep:              func(_ context.Context, d time.Duration) error { clk.Sleep(d); return nil },
	}
	cfg.testOnly.childClientFactory = factory

	sess, err := NewSession(parentClient, withTestSessionNamer(parentClient, NewOpenAIProfile("gpt-5.2")), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		for range sess.Events() {
		}
		close(drainDone)
	}()
	defer func() {
		sess.Close()
		<-drainDone
	}()

	ctx := tripwireCtx(t)
	res := sess.createDelegate(ctx, delegateArgs{Task: "track the child task", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", res.TranscriptRef, err)
	}
	child := sess.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	<-done
	if childAdapter == nil {
		t.Fatal("child adapter was never created")
	}

	reqs := childAdapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("child adapter requests = %d, want 2 (recovered call turn + final turn)", len(reqs))
	}
	recovery, err := json.Marshal(reqs[1])
	if err != nil {
		t.Fatalf("marshal recovery request: %v", err)
	}
	got := string(recovery)
	if strings.Contains(got, "arguments were not valid JSON") {
		t.Fatalf("recovered call still surfaced the invalid-JSON coaching:\n%s", got)
	}
	if !strings.Contains(got, `"name":"task_list"`) && !strings.Contains(got, `"Name":"task_list"`) {
		t.Fatalf("recovery request missing the executed task_list call or result:\n%s", got)
	}
	// The recovered call executed: its tool result is present and is not an error.
	var sawTaskResult bool
	for _, msg := range reqs[1].Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.Name == "task_list" {
				sawTaskResult = true
				if part.ToolResult.IsError {
					t.Fatalf("recovered task_list result is an error: %+v", part.ToolResult)
				}
			}
		}
	}
	if !sawTaskResult {
		t.Fatalf("recovery request has no task_list tool result:\n%s", got)
	}

	packet := loadDelegateTerminalPacket(t, sess, res.DelegateID)
	var output string
	if err := json.Unmarshal(packet.Message, &output); err != nil {
		t.Fatalf("decode stable terminal message: %v", err)
	}
	if !strings.Contains(output, "child recovered") {
		t.Fatalf("subagent did not report recovery: output=%q", output)
	}

	// The child's durable transcript preserves the raw unquoted text verbatim.
	childTranscriptPath := schema.SessionTranscriptPath(stateDir, childID)
	childLines := readTranscriptLines(t, childTranscriptPath)
	requireTranscriptRawArguments(t, childLines, unquotedArgs)
	_, childEntries, _, err := transcriptview.ReadTranscript(context.Background(), childTranscriptPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	childCall, ok := findToolCallInHistory(ResumeHistory(childEntries), "call_unq")
	if !ok {
		t.Fatalf("child history missing the recovered call_unq")
	}
	if got := string(childCall.Arguments); got != "{}" {
		t.Fatalf("child call_unq arguments = %q, want the replay-safe {}", got)
	}
	if got := childCall.RawArguments; got != unquotedArgs {
		t.Fatalf("child call_unq raw arguments = %q, want the unquoted bytes verbatim %q", got, unquotedArgs)
	}
}
