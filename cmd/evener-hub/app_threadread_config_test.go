package hub

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm/registry"
)

// effortRegistry is pricingRegistry's shape for the reasoning facts: the
// curated openai-codex rows, offline, uncached, no user layer, so a past
// session's ProfileID/Model resolve gpt-6-luna's ladder at facts depth.
func effortRegistry(tb testing.TB) *hubcore.ProviderRegistry {
	tb.Helper()
	stateRoot := tb.TempDir()
	holder := hubcore.NewProviderRegistry(func(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
		r, err := registry.Load(append([]registry.Option{
			registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
			registry.WithStateRoot(stateRoot),
			registry.WithEnv(func(string) (string, bool) { return "", false }),
			registry.WithInstances(map[string]registry.Provider{
				"openai-codex": {Base: "openai-codex", APIKey: "test"},
				// A custom-gateway row that states no reasoning verdict: it
				// resolves, but Caps.Reasoning stays nil.
				"gateway": {Base: "openai", APIKey: "test", Models: map[string]registry.Model{
					"house-model": {},
					// A row that states the effort it runs at when a
					// request carries none.
					"stated-model": {Caps: registry.Caps{
						Reasoning:     new(true),
						EffortValues:  []string{"low", "medium", "high"},
						DefaultEffort: new("High"),
					}},
					"chat-model": {Caps: registry.Caps{Reasoning: new(false)}},
					// A reasoning row whose ladder vouches for the medium
					// fallback, so a cold read can name the tier the daemon
					// would send.
					"laddered-model": {Caps: registry.Caps{
						Reasoning:    new(true),
						EffortValues: []string{"low", "medium", "high"},
					}},
				}},
			}),
		}, extra...)...)
		return r, nil, err
	})
	if err := holder.Reload(); err != nil {
		tb.Fatalf("registry: %v", err)
	}
	return holder
}

// TestPastEntryThread_CarriesReasoningFacts proves a cold session's read
// carries the live envelope's reasoning trio — current effort from the
// persisted Config, ladder and supportsReasoning from the registry row the
// session's own ProfileID/Model resolve to — so the web footer's effort
// control renders beside the model picker without a daemon. Mirrors
// server/appwire_runtime.go's TestAppThread_CarriesReasoningInfoFromLiveSessionState
// for the daemonless read path.
func TestPastEntryThread_CarriesReasoningFacts(t *testing.T) {
	entry := pastEntryWithMeta(t, schema.SessionMeta{
		ID:        "01EFFORT",
		ProfileID: "openai-codex",
		Model:     "gpt-6-luna",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "high"},
	})

	thread := requirePastEntryThread(t, hubcore.WebConfig{Registry: effortRegistry(t)}, entry, false)

	if thread.Evener.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want the persisted Config value high", thread.Evener.ReasoningEffort)
	}
	if !slices.Equal(thread.Evener.ReasoningEffortLevels, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("ReasoningEffortLevels = %v, want gpt-6-luna's curated ladder", thread.Evener.ReasoningEffortLevels)
	}
	if !thread.Evener.SupportsReasoning {
		t.Fatal("SupportsReasoning = false, want true for gpt-6-luna")
	}
}

// TestPastEntryThread_ReasoningFactsUnspecifiedModel pins a resolved row that
// states no reasoning verdict: the live profile answers SupportsReasoning with
// !Caps.ReasoningDisabled(), so a nil verdict is supported, not unsupported. A
// cold read that answered false would hide the effort picker the live session
// offers, and the model's empty ladder is what earns the web's fallback ladder.
func TestPastEntryThread_ReasoningFactsUnspecifiedModel(t *testing.T) {
	entry := pastEntryWithMeta(t, schema.SessionMeta{
		ID:        "01EFFORT",
		ProfileID: "gateway",
		Model:     "house-model",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "high"},
	})

	thread := requirePastEntryThread(t, hubcore.WebConfig{Registry: effortRegistry(t)}, entry, false)

	if len(thread.Evener.ReasoningEffortLevels) != 0 {
		t.Fatalf("ReasoningEffortLevels = %v, want none: the row names no ladder", thread.Evener.ReasoningEffortLevels)
	}
	if !thread.Evener.SupportsReasoning {
		t.Fatal("SupportsReasoning = false for an unspecified row, want true: the live profile only disables reasoning on an explicit false")
	}
}

// TestPastEntryThread_ReasoningFactsHonestWithoutRegistry pins the
// no-registry read: an unresolvable row must not fabricate a ladder or claim
// support. The current effort still reports — it is the session's own
// persisted setting, a fact of the saved state, not a registry lookup.
func TestPastEntryThread_ReasoningFactsHonestWithoutRegistry(t *testing.T) {
	entry := pastEntryWithMeta(t, schema.SessionMeta{
		ID:     "01EFFORT",
		Config: schema.ConfigSnapshot{ReasoningEffort: "high"},
	})

	thread := requirePastEntryThread(t, hubcore.WebConfig{}, entry, false)

	if thread.Evener.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want the persisted Config value even with no registry", thread.Evener.ReasoningEffort)
	}
	if len(thread.Evener.ReasoningEffortLevels) != 0 {
		t.Fatalf("ReasoningEffortLevels = %v, want none: no registry means no honest ladder", thread.Evener.ReasoningEffortLevels)
	}
	if thread.Evener.SupportsReasoning {
		t.Fatal("SupportsReasoning = true with no registry, want false: nothing resolves the claim")
	}
}

// TestPastEntryThread_DefaultReasoningEffort pins the cold read's unset-effort
// default to the rule the live envelope applies (agent.DefaultReasoningEffort):
// the row's stated default, normalized, else the medium fallback when the row's
// ladder vouches for it; nothing for a row that does not reason, for one whose
// dialect would drop the fallback (an empty ladder on a level-name dialect), or
// that no registry resolves. A session left at "(default)" reads the same tier
// whether or not its daemon is running.
func TestPastEntryThread_DefaultReasoningEffort(t *testing.T) {
	cases := []struct {
		name     string
		registry bool
		model    string
		want     string
	}{
		{name: "the row's stated default", registry: true, model: "stated-model", want: "high"},
		{name: "the medium fallback the ladder vouches for", registry: true, model: "laddered-model", want: "medium"},
		{name: "nothing for a row whose dialect drops an unvouched fallback", registry: true, model: "house-model", want: ""},
		{name: "nothing for a row that does not reason", registry: true, model: "chat-model", want: ""},
		{name: "nothing without a registry", registry: false, model: "stated-model", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry := pastEntryWithMeta(t, schema.SessionMeta{
				ID:        "01EFFORT",
				ProfileID: "gateway",
				Model:     tc.model,
			})
			cfg := hubcore.WebConfig{}
			if tc.registry {
				cfg.Registry = effortRegistry(t)
			}

			thread := requirePastEntryThread(t, cfg, entry, false)

			if thread.Evener.ReasoningEffort != "" {
				t.Fatalf("ReasoningEffort = %q, want unset", thread.Evener.ReasoningEffort)
			}
			if thread.Evener.DefaultReasoningEffort != tc.want {
				t.Fatalf("DefaultReasoningEffort = %q, want %q", thread.Evener.DefaultReasoningEffort, tc.want)
			}
		})
	}
}

// A past session's read carries the sandbox mode and network setting its meta
// persisted (S15), so the Session sheet's Access section reads the same after
// the session ends as while it ran.
func TestPastThreadReadCarriesThePersistedAccess(t *testing.T) {
	cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	networkOff := false
	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.Config.Sandbox = "restricted"
		meta.Config.SandboxNet = &networkOff
	})

	thread := requirePastEntryThread(t, cfg, entry, false)
	want := appwire.ThreadAccess{Sandbox: "restricted", Network: false}
	if got := thread.Evener.Access; got == nil || *got != want {
		t.Fatalf("past access = %+v, want %+v", got, want)
	}

	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.Config.Sandbox = ""
		meta.Config.SandboxNet = nil
	})
	thread = requirePastEntryThread(t, cfg, entry, false)
	if got := thread.Evener.Access; got == nil || *got != (appwire.ThreadAccess{Sandbox: "off", Network: true}) {
		t.Fatalf("unsandboxed past access = %+v, want off with the network on", got)
	}
}
