package agent

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// liveModelMetadataAdapter is an override that can list models. Its rows
// settle membership; the model facts a session picks up come from the
// registry, which is the only thing that speaks for an instance (spec §5).
type liveModelMetadataAdapter struct {
	fakeAdapter

	models    []registry.Model
	listCalls int
	observe   func(context.Context)
}

func (a *liveModelMetadataAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	if a.observe != nil {
		a.observe(ctx)
	}
	a.listCalls++
	return append([]registry.Model(nil), a.models...), nil
}

func newLiveModelMetadataAdapter(name string, models ...registry.Model) *liveModelMetadataAdapter {
	return &liveModelMetadataAdapter{fakeAdapter: fakeAdapter{name: name}, models: models}
}

// liveModelMetadataClient registers one openai-backed metadata adapter with the
// registry's optional model facts for its instance.
func liveModelMetadataClient(t *testing.T, adapter *liveModelMetadataAdapter, models map[string]registry.Model) *llm.Client {
	t.Helper()
	return registryClient(t, map[string]registry.Provider{
		adapter.name: {Base: "openai", APIKey: "k", Models: models},
	}, adapter)
}

// Every session-owned enumeration must forward the session policy while retaining
// its independent caller enumeration deadline.
func TestSessionListingsForwardIdlePolicy(t *testing.T) {
	t.Parallel()
	adapter := newLiveModelMetadataAdapter("openai", registry.Model{ID: "gpt-5.4"}, registry.Model{ID: "gpt-5.5"})
	client := liveModelMetadataClient(t, adapter, nil)
	phase := "startup"
	wantBudget := liveModelMetadataTimeout
	calls := 0
	adapter.observe = func(ctx context.Context) {
		calls++
		want := llm.AdapterTimeout{Connect: 10 * time.Second, StreamRead: 37 * time.Second}
		if got := *llm.ModelListingTimeout(ctx); got != want {
			t.Errorf("%s policy=%+v want %+v", phase, got, want)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > wantBudget {
			t.Errorf("%s lost caller enumeration budget %v", phase, wantBudget)
		}
	}
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{ProviderIdleTimeout: "37s"})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if calls != 1 {
		t.Fatalf("startup calls=%d want 1", calls)
	}
	phase, wantBudget = "model-switch", modelSwitchEnumerationTimeout
	if err := sess.SetModel("", "gpt-5.5"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("switch calls=%d want 2", calls)
	}
	phase, wantBudget = "plugin", liveModelMetadataTimeout
	result := sess.resolvePluginAgentModel(context.Background(), sess.profile, "gpt-5.4")
	if result.reason != "" {
		t.Fatalf("plugin reason=%s", result.reason)
	}
	if calls != 3 {
		t.Fatalf("plugin calls=%d want 3", calls)
	}
	phase, wantBudget = "explicit-subagent", modelSwitchEnumerationTimeout
	sess.delegationAllowance = 1
	if _, err := sess.selectSubagentModel(context.Background(), "gpt-5.4", ""); err != nil {
		t.Fatal(err)
	}
	if calls != 4 {
		t.Fatalf("subagent calls=%d want 4", calls)
	}
	phase, wantBudget = "availability", liveModelMetadataTimeout
	sess.delegationAllowance = 1
	other := newLiveModelMetadataAdapter("other", adapter.models...)
	other.observe = adapter.observe
	client.Register(other)
	sess.captureModelAvailability(liveModelEnumeration{listing: llm.ModelListing{Live: true}})
	if other.listCalls != 1 {
		t.Fatalf("availability calls=%d want 1", other.listCalls)
	}
	phase, wantBudget = "restore", liveModelMetadataTimeout
	before := adapter.listCalls
	meta := schema.SessionMeta{ID: "01RESTORELISTPOLICY000001", ProfileID: "openai", Model: "gpt-5.4", Config: schema.ConfigSnapshot{ProviderIdleTimeout: "37s"}}
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if adapter.listCalls != before+1 {
		t.Fatalf("restore calls=%d want %d", adapter.listCalls, before+1)
	}
}

func TestNewSessionAppliesRegistryModelContextWindow(t *testing.T) {
	t.Parallel()
	adapter := newLiveModelMetadataAdapter("openai", registry.Model{ID: "gpt-5.5"})
	client := liveModelMetadataClient(t, adapter, map[string]registry.Model{
		"gpt-5.5": {Caps: registry.Caps{ContextWindow: new(1_000_000)}},
	})

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if adapter.listCalls == 0 {
		t.Fatal("the instance was never listed")
	}
	if got := sess.profile.ContextWindowSize(); got != 1_000_000 {
		t.Fatalf("profile ContextWindowSize() = %d, want the registry's 1000000", got)
	}
	if got := sess.contextMetrics().Window; got != 1_000_000 {
		t.Fatalf("context manager window via ContextMetrics = %d, want 1000000", got)
	}
}

func TestSessionSetModelAppliesRegistryModelContextWindow(t *testing.T) {
	t.Parallel()
	adapter := newLiveModelMetadataAdapter("openai", registry.Model{ID: "gpt-5.4"}, registry.Model{ID: "gpt-5.5"})
	client := liveModelMetadataClient(t, adapter, map[string]registry.Model{
		"gpt-5.4": {Caps: registry.Caps{ContextWindow: new(400_000)}},
		"gpt-5.5": {Caps: registry.Caps{ContextWindow: new(1_000_000)}},
	})

	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.4")), withDir(t.TempDir()), withConfig(SessionConfig{}))

	if err := sess.SetModel("", "gpt-5.5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	if got := sess.profile.Model(); got != "gpt-5.5" {
		t.Fatalf("Model() = %q, want gpt-5.5", got)
	}
	if got := sess.profile.ContextWindowSize(); got != 1_000_000 {
		t.Fatalf("profile ContextWindowSize() = %d, want the registry's 1000000", got)
	}
	if got := sess.contextMetrics().Window; got != 1_000_000 {
		t.Fatalf("context manager window via ContextMetrics = %d, want 1000000", got)
	}
}

// Live metadata is an enrichment: a failed listing hands back the caller's
// profile with the failure recorded, never a nil profile.
func TestFillLiveModelMetadataKeepsTheProfileWhenItCannotEnumerate(t *testing.T) {
	t.Parallel()
	profile := NewOpenAIProfile("gpt-5")

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"}) // cannot list
	got, enumeration := fillLiveModelMetadata(t.Context(), client, profile)
	if got != profile || enumeration.err == nil {
		t.Fatalf("listing failure: profile kept = %v, err = %v; want the profile and an error", got == profile, enumeration.err)
	}
}
