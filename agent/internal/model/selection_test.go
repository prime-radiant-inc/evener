package model

import (
	"testing"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Selection owns the ordering and acceptance of model choices. These tests
// exercise the value directly for the decision points that race in a live
// session: out-of-order issue arrival, a boundary rejection that must not
// cancel an earlier valid choice, acceptance superseding older queued and
// validating choices, and the validating window's advertised and metadata
// outcomes.
func TestModelSelectionIssuedOrderAndAcceptance(t *testing.T) {
	t.Parallel()

	first := provider.NewOpenAIProfile("gpt-5.2")
	second := provider.NewOpenAIProfile("gpt-5.4")

	t.Run("newest queued choice wins by issue not arrival", func(t *testing.T) {
		t.Parallel()
		var m Selection
		a, b := m.Issue(), m.Issue()
		if a == 0 || b <= a {
			t.Fatalf("issued picks = %d, %d; want a nonzero issue followed by a newer one", a, b)
		}
		// The newer pick stores first; the older pick's slower preflight
		// finishes after it.
		m.Enqueue(PendingSwitch{Seq: b, Profile: second})
		m.Enqueue(PendingSwitch{Seq: a, Profile: first})
		if !m.HasAnyQueued() {
			t.Fatal("queued picks reported empty")
		}
		got, ok := m.Newest()
		if !ok || got.Seq != b || got.Profile != second {
			t.Fatalf("newest queued pick = seq %d profile %v; want newest issue %d", got.Seq, got.Profile, b)
		}
		popped, ok := m.popNewest()
		if !ok || popped.Seq != b {
			t.Fatalf("first pop = seq %d (ok=%t); want newest issue %d", popped.Seq, ok, b)
		}
		popped, ok = m.popNewest()
		if !ok || popped.Seq != a || popped.Profile != first {
			t.Fatalf("second pop = seq %d profile %v (ok=%t); want older issue %d", popped.Seq, popped.Profile, ok, a)
		}
		if _, ok := m.popNewest(); ok {
			t.Fatal("pop returned an entry after the queue drained")
		}
		if m.HasAnyQueued() {
			t.Fatal("drained queue still reported queued picks")
		}
	})

	t.Run("rejected choice leaves earlier valid choice queued", func(t *testing.T) {
		t.Parallel()
		var m Selection
		a, b := m.Issue(), m.Issue()
		m.Enqueue(PendingSwitch{Seq: a, Profile: first})
		m.Enqueue(PendingSwitch{Seq: b, Profile: second})
		got, ok := m.TakeForValidation()
		if !ok || got.Seq != b {
			t.Fatalf("validating pick = seq %d (ok=%t); want newest issue %d", got.Seq, ok, b)
		}
		// The boundary rejects the newer pick: its validation failure is not
		// an acceptance and must not advance the accepted issue.
		m.SettleValidation(false, false)
		if m.Superseded(a) || m.Superseded(b) {
			t.Fatal("a rejected choice superseded an earlier issued choice")
		}
		if !m.NewerThanAccepted(a) {
			t.Fatal("a rejected choice advanced the accepted issue")
		}
		got, ok = m.TakeForValidation()
		if !ok || got.Seq != a || got.Profile != first {
			t.Fatalf("next validating pick = seq %d profile %v (ok=%t); want the earlier valid issue %d", got.Seq, got.Profile, ok, a)
		}
	})

	t.Run("newer accepted pick supersedes older queued and validating choices", func(t *testing.T) {
		t.Parallel()
		var m Selection
		a, b, c := m.Issue(), m.Issue(), m.Issue()
		m.Enqueue(PendingSwitch{Seq: a, Profile: first})
		m.Enqueue(PendingSwitch{Seq: b, Profile: second})
		if got, ok := m.TakeForValidation(); !ok || got.Seq != b {
			t.Fatalf("validating pick = seq %d (ok=%t); want issue %d", got.Seq, ok, b)
		}
		m.RecordAccepted(c)
		if !m.Superseded(a) || !m.Superseded(b) {
			t.Fatal("a newer accepted pick did not supersede older choices")
		}
		if m.Superseded(c) {
			t.Fatal("the accepted pick was reported superseded by itself")
		}
		if m.NewerThanAccepted(c) {
			t.Fatal("the accepted issue was reported newer than itself")
		}
		if got := m.AdvertisedProfile(); got != nil {
			t.Fatalf("advertised profile = %v while every choice is superseded; want none", got)
		}
		m.SettleValidation(true, false)
		if _, ok := m.TakeForValidation(); ok {
			t.Fatal("a superseded queued pick survived the accepted newer issue")
		}
		d := m.Issue()
		if !m.NewerThanAccepted(d) {
			t.Fatal("a pick issued after the accepted one was not eligible to queue")
		}
	})
}

func TestModelSelectionValidatingLifecycle(t *testing.T) {
	t.Parallel()

	first := provider.NewOpenAIProfile("gpt-5.2")
	second := provider.NewOpenAIProfile("gpt-5.4")

	t.Run("advertised choice prefers queued then validating", func(t *testing.T) {
		t.Parallel()
		var m Selection
		if got := m.AdvertisedProfile(); got != nil {
			t.Fatalf("empty selection advertised %v; want none", got)
		}
		a, b := m.Issue(), m.Issue()
		m.Enqueue(PendingSwitch{Seq: a, Profile: first})
		if got := m.AdvertisedProfile(); got != first {
			t.Fatalf("advertised profile = %v with a queued pick; want %v", got, first)
		}
		if _, ok := m.TakeForValidation(); !ok {
			t.Fatal("TakeForValidation found no queued pick")
		}
		if got := m.AdvertisedProfile(); got != first {
			t.Fatalf("advertised profile = %v while the pick validates; want %v", got, first)
		}
		m.Enqueue(PendingSwitch{Seq: b, Profile: second})
		if got := m.AdvertisedProfile(); got != second {
			t.Fatalf("advertised profile = %v with a newer queued pick; want %v", got, second)
		}
	})

	t.Run("close cut requeues uncommitted validating pick", func(t *testing.T) {
		t.Parallel()
		var m Selection
		a := m.Issue()
		m.Enqueue(PendingSwitch{Seq: a, Profile: first})
		if _, ok := m.TakeForValidation(); !ok {
			t.Fatal("TakeForValidation found no queued pick")
		}
		// A close cut the application short after it returned no error: the
		// pick was not committed, so it stays owed.
		m.SettleValidation(true, true)
		if got, ok := m.Newest(); !ok || got.Seq != a || got.Profile != first {
			t.Fatalf("requeued pick = seq %d profile %v (ok=%t); want issue %d", got.Seq, got.Profile, ok, a)
		}
		if got := m.AdvertisedProfile(); got != first {
			t.Fatalf("advertised profile after close-cut requeue = %v; want %v", got, first)
		}
	})

	t.Run("rejected application does not requeue even while closing", func(t *testing.T) {
		t.Parallel()
		var m Selection
		a := m.Issue()
		m.Enqueue(PendingSwitch{Seq: a, Profile: first})
		if _, ok := m.TakeForValidation(); !ok {
			t.Fatal("TakeForValidation found no queued pick")
		}
		m.SettleValidation(false, true)
		if _, ok := m.Newest(); ok {
			t.Fatal("a rejected application requeued its pick")
		}
		if got := m.AdvertisedProfile(); got != nil {
			t.Fatalf("advertised profile after rejected application = %v; want none", got)
		}
	})
}

func TestModelSelectionSavedPickSkipsSupersededAndUnrepresentableChoices(t *testing.T) {
	t.Parallel()

	responses := provider.NewOpenAIProfile("gpt-5.4")
	chat := provider.FromResolved(registry.Resolved{
		Instance: "glm",
		ModelID:  "glm-4.6",
		Protocol: registry.ProtocolOpenAIChat,
		Surface:  registry.SurfaceGeneric,
	}, nil)
	doc := selectionDocumentTurn()
	doc.Message.Role = llm.RoleAssistant
	history := []schema.Turn{doc}
	if len(UnrepresentableHistoryKinds(history, chat.Protocol())) == 0 {
		t.Fatal("precondition: a non-user document must be unrepresentable for the chat target")
	}
	if got := len(UnrepresentableHistoryKinds(history, responses.Protocol())); got != 0 {
		t.Fatalf("precondition: the responses target must carry the document, got %d offending kinds", got)
	}

	t.Run("newest carryable choice wins", func(t *testing.T) {
		t.Parallel()
		var m Selection
		older, blocked := m.Issue(), m.Issue()
		m.Enqueue(PendingSwitch{Seq: older, Profile: responses})
		m.Enqueue(PendingSwitch{Seq: blocked, Profile: chat})
		got := m.SavedPick(history)
		if got == nil || got.Seq != older || got.Profile != responses {
			t.Fatalf("saved pick = %+v; want the older carryable choice (seq %d)", got, older)
		}
	})

	t.Run("validating choice is included", func(t *testing.T) {
		t.Parallel()
		var m Selection
		older := m.Issue()
		m.Enqueue(PendingSwitch{Seq: older, Profile: responses})
		validating := m.Issue()
		m.Enqueue(PendingSwitch{Seq: validating, Profile: responses})
		if got, ok := m.TakeForValidation(); !ok || got.Seq != validating {
			t.Fatalf("validating pick = seq %d (ok=%t); want issue %d", got.Seq, ok, validating)
		}
		got := m.SavedPick(history)
		if got == nil || got.Seq != validating || got.Profile != responses {
			t.Fatalf("saved pick = %+v; want the validating choice (seq %d)", got, validating)
		}
	})

	t.Run("accepted issue excludes its own and older choices", func(t *testing.T) {
		t.Parallel()
		var m Selection
		older := m.Issue()
		m.Enqueue(PendingSwitch{Seq: older, Profile: responses})
		accepted := m.Issue()
		m.Enqueue(PendingSwitch{Seq: accepted, Profile: responses})
		pick, ok := m.TakeForValidation()
		if !ok || pick.Seq != accepted {
			t.Fatalf("validating pick = %d (ok=%t); want issue %d", pick.Seq, ok, accepted)
		}
		m.RecordAccepted(pick.Seq)
		if got := m.SavedPick(history); got != nil {
			t.Fatalf("saved pick = %+v; want none once the accepted issue owns the selection", got)
		}
	})

	t.Run("no carryable choice leaves metadata unchanged", func(t *testing.T) {
		t.Parallel()
		var m Selection
		blocked := m.Issue()
		m.Enqueue(PendingSwitch{Seq: blocked, Profile: chat})
		if got := m.SavedPick(history); got != nil {
			t.Fatalf("saved pick = %+v; want none when no queued choice can carry the history", got)
		}
	})
}

// selectionDocumentTurn builds a user-role turn carrying a document directly,
// so the saved-pick representability checks do not depend on the tool path
// that produces these parts in production.
func selectionDocumentTurn() schema.Turn {
	return schema.NewTurn(schema.TurnUserInput, llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{
			{Kind: llm.ContentDocument, Document: &llm.DocumentData{Data: []byte("pdf-bytes"), MediaType: "application/pdf"}},
		},
	})
}

// pluginAgentRefFixture loads a real registry with the given instances and
// resolves baseRef on it for plugin agent reference resolution tests.
func pluginAgentRefFixture(
	t *testing.T,
	instances map[string]registry.Provider,
	baseRef string,
) (*registry.Registry, *provider.Profile) {
	t.Helper()
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(instances),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	base, err := provider.Resolve(r, baseRef)
	if err != nil {
		t.Fatalf("resolve %s: %v", baseRef, err)
	}
	return r, base
}

// TestResolvePluginAgentRef covers spec §7.5's four outcomes for a plugin
// agent's model string, against a registry that knows two instances.
func TestResolvePluginAgentRef(t *testing.T) {
	t.Parallel()

	r, base := pluginAgentRefFixture(t, map[string]registry.Provider{
		"alpha": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{
			"shared-model": {},
			"alpha-only":   {},
		}},
		"work": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{
			"shared-model": {},
			"work-only":    {},
		}},
	}, "work/shared-model")

	tests := []struct {
		name       string
		requested  string
		wantRef    string
		wantReason string
	}{
		{name: "qualified ref naming an instance", requested: "alpha/alpha-only", wantRef: "alpha/alpha-only"},
		{name: "bare id the session instance serves", requested: "shared-model", wantRef: "shared-model"},
		{name: "bare id only another instance serves", requested: "alpha-only", wantRef: "alpha/alpha-only"},
		{name: "id nobody serves", requested: "nowhere-model", wantReason: "unavailable"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ref, reason := ResolvePluginAgentRef(r, base, tc.requested)
			if ref != tc.wantRef || reason != tc.wantReason {
				t.Fatalf("ResolvePluginAgentRef(%q) = (%q, %q), want (%q, %q)", tc.requested, ref, reason, tc.wantRef, tc.wantReason)
			}
		})
	}
}

func TestResolvePluginAgentRefUsesHubOffSessionInstance(t *testing.T) {
	t.Parallel()
	r, base := pluginAgentRefFixture(t, map[string]registry.Provider{
		"alpha": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"shared-model": {}}},
		"work":  {Base: "openai", APIKey: "k", Disabled: new(true), Models: map[string]registry.Model{"shared-model": {}}},
	}, "work/shared-model")
	ref, reason := ResolvePluginAgentRef(r, base, "shared-model")
	if ref != "shared-model" || reason != "" {
		t.Fatalf("hub-off session's plugin model = (%q, %q), want its own shared-model", ref, reason)
	}
}

func TestResolvePluginAgentRefUsesHubOffSessionInstanceNamespacedID(t *testing.T) {
	t.Parallel()
	const namespaced = "anthropic/claude-opus-5"
	r, base := pluginAgentRefFixture(t, map[string]registry.Provider{
		"openrouter": {Base: "openai", APIKey: "k", Disabled: new(true), Models: map[string]registry.Model{namespaced: {}}},
	}, "openrouter/"+namespaced)
	ref, reason := ResolvePluginAgentRef(r, base, namespaced)
	if ref != namespaced || reason != "" {
		t.Fatalf("hub-off session's namespaced plugin model = (%q, %q), want its own %q", ref, reason, namespaced)
	}
}
