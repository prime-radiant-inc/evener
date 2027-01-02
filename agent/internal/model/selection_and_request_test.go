package model

import (
	"fmt"
	"strings"
	"testing"
	"time"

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

// ResolveRequestEffort is the one rule for what effort a request carries.
func TestResolveRequestEffort(t *testing.T) {
	t.Parallel()
	levels := []string{"low", "medium", "high"}
	withNone := []string{"none", "low", "high"}
	str := func(s string) *string { return &s }
	cases := []struct {
		name         string
		configured   string
		supports     bool
		levels       []string
		modelDefault string
		want         *string
	}{
		{"non-reasoning model gets nothing even when configured", "high", false, []string{}, "", nil},
		// The off is carried whatever the ladder holds; which models can be
		// told off on the wire, and how, is the adapters' call (spec §8.4).
		{"explicit none is carried when the model has no off level", "none", true, levels, "", str("none")},
		{"explicit none is carried when the model lists it", "none", true, withNone, "", str("none")},
		{"a mixed-case configured off is still an off", "None", true, levels, "", str("none")},
		{"a ladder-cased off level still carries the explicit off", "none", true, []string{"None", "low", "high"}, "", str("none")},
		{"a stored disable alias is still an off", "off", true, levels, "", str("none")},
		{"an off is never clamped into a thinking tier", "none", true, []string{"high", "max"}, "", str("none")},
		{"configured effort is clamped", "xhigh", true, levels, "", str("high")},
		{"configured low effort is kept", "low", true, levels, "", str("low")},
		{"configured medium effort is kept", "medium", true, levels, "", str("medium")},
		{"configured high effort is kept", "high", true, levels, "", str("high")},
		{"configured xhigh effort is kept when the model lists it", "xhigh", true, []string{"low", "medium", "high", "xhigh"}, "", str("xhigh")},
		{"configured low effort beats the model's stated default", "low", true, levels, "high", str("low")},
		{"configured low effort clamps up to the model's lowest level", "low", true, []string{"high", "max"}, "", str("high")},
		{"unset uses the model's stated default", "", true, levels, "high", str("high")},
		{"a model default of none is held to the same off rule", "", true, levels, "none", str("none")},
		{"a model default of none is carried when the model lists it", "", true, withNone, "none", str("none")},
		{"unset falls back to medium", "", true, levels, "", str("medium")},
		{"fallback medium is clamped to the model's levels", "", true, []string{"high", "max"}, "", str("high")},
		{"unset with unknown levels still sends medium", "", true, nil, "", str("medium")},
		// A provider-only level is this model's only when its ladder lists it;
		// one kept from another model runs at this model's default instead of
		// reaching a provider that never advertised it.
		{"a provider-only level the model lists is carried", "persistent", true, []string{"persistent", "low", "high"}, "", str("persistent")},
		{"a provider-only level kept from another model runs at the stated default", "persistent", true, levels, "high", str("high")},
		{"a provider-only level kept from another model runs at medium by default", "persistent", true, levels, "", str("medium")},
		{"a provider-only level kept from another model runs at the stated default on a row with no ladder", "persistent", true, nil, "high", str("high")},
		{"a provider-only level kept from another model runs at medium by default on a row with no ladder", "persistent", true, nil, "", str("medium")},
		{"a fixed tier on a row with no ladder still sizes from the requested level", "high", true, nil, "", str("high")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveRequestEffort(tc.configured, tc.supports, tc.levels, tc.modelDefault)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("got %q, want nil", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("got nil, want %q", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("got %q, want %q", *got, *tc.want)
			}
		})
	}
}

// TestUnrepresentableContentKinds_ProtocolTable pins the per-protocol policy so
// the switch preflight and the request builders cannot drift: every protocol
// whose builder hard-errors or silently drops a kind must be named here.
func TestUnrepresentableContentKinds_ProtocolTable(t *testing.T) {
	t.Parallel()
	doc := llm.ContentDocument
	aud := llm.ContentAudio
	both := map[llm.ContentKind]bool{doc: true, aud: true}
	audioOnly := map[llm.ContentKind]bool{aud: true}
	cases := []struct {
		protocol string
		want     map[llm.ContentKind]bool
	}{
		{registry.ProtocolAnthropic, audioOnly},
		{registry.ProtocolGoogle, both},
		{registry.ProtocolOpenAIChat, both},
		{registry.ProtocolOpenAIResponses, audioOnly},
		{"some-future-protocol", nil},
	}
	for _, tc := range cases {
		got := unrepresentableContentKinds(tc.protocol)
		if len(got) != len(tc.want) {
			t.Errorf("unrepresentableContentKinds(%q) = %v, want %v", tc.protocol, got, tc.want)
			continue
		}
		for k, v := range tc.want {
			if got[k] != v {
				t.Errorf("unrepresentableContentKinds(%q)[%v] = %v, want %v", tc.protocol, k, got[k], v)
			}
		}
	}
}

// TestUnrepresentableHistoryKinds_UnknownProtocol covers the early return
// when unrepresentableContentKinds returns nil for a protocol with no
// restricted kinds.
func TestUnrepresentableHistoryKinds_UnknownProtocol(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{{
		Message: llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentDocument, Text: "test"},
			},
		},
	}}
	got := UnrepresentableHistoryKinds(history, "unknown-protocol")
	if got != nil {
		t.Fatalf("expected nil for an unknown protocol, got %v", got)
	}
}

func toolImageMessage() llm.Message {
	return llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID:     "img-1",
			ImageData:      []byte("png-bytes"),
			ImageMediaType: "image/png",
		},
	}}}
}

// TestImageCountLimitDetection pins the rejection classifier: it recognizes the
// cap phrasings providers use, parses a stated cap, and never reads a
// capability rejection into a count limit.
func TestImageCountLimitDetection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		message string
		wantMax int
		want    bool
	}{
		{name: "unnumbered", message: "too many images", want: true},
		{name: "observed gateway", message: "lunaroute error (status=400): chat.completions(stream) failed: too many images: max 16 images per request, got 18", wantMax: 16, want: true},
		{name: "at most", message: "at most 8 images per request", wantMax: 8, want: true},
		{name: "more than", message: "model does not support more than 1 image per request", wantMax: 1, want: true},
		{name: "maximum of", message: "maximum of 4 images", wantMax: 4, want: true},
		{name: "limit of", message: "limit of 10 images", wantMax: 10, want: true},
		{name: "maximum number of", message: "request exceeds the maximum number of images", want: true},
		{name: "after noun", message: "maximum number of images: 16", wantMax: 16, want: true},
		{name: "max_images snake", message: "max_images=16 exceeded", wantMax: 16, want: true},
		{name: "too_many_images code", message: "code too_many_images", want: true},
		{name: "invalid image number", message: "invalid image: 400"},
		{name: "decode image bytes", message: "failed to decode image: 12345 bytes"},
		{name: "invalid parameter", message: "invalid parameter: temperature"},
		{name: "image normalization", message: "image normalization failed"},
		{name: "minimum", message: "request requires more than 1 image"},
		{name: "image too large", message: "image exceeds maximum dimensions"},
		{name: "context length", message: "maximum context length exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := llm.ErrorFromHTTPStatus("anthropic", 400, tc.message, nil, nil)
			maxImages, ok := imageCountLimit(err)
			if ok != tc.want || maxImages != tc.wantMax {
				t.Fatalf("imageCountLimit(%q) = (%d, %v), want (%d, %v)", tc.message, maxImages, ok, tc.wantMax, tc.want)
			}
			if IsUnsupportedImageRejection(err) {
				t.Fatalf("IsUnsupportedImageRejection(%q) = true; a cap or unrelated error is not a vision-capability rejection", tc.message)
			}
		})
	}
}

// TestRecoverToolResultImageCapDoesNotRetry pins that retryable classes, auth
// failures, unrelated invalid requests, and requests with no evictable
// tool-result image never trigger the eviction retry.
func TestRecoverToolResultImageCapDoesNotRetry(t *testing.T) {
	t.Parallel()
	req := llm.Request{Messages: []llm.Message{toolImageMessage()}}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "rate limit", err: llm.ErrorFromHTTPStatus("gw", 429, "too many images: max 16 images per request", nil, nil)},
		{name: "server", err: llm.ErrorFromHTTPStatus("gw", 500, "too many images: max 16 images per request", nil, nil)},
		{name: "auth", err: llm.ErrorFromHTTPStatus("gw", 401, "too many images: max 16 images per request", nil, nil)},
		{name: "unrelated 400", err: llm.ErrorFromHTTPStatus("gw", 400, "invalid parameter: temperature", nil, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var retries ImageCapRetries
			if len(retries.Claim(tc.err, req)) != 0 {
				t.Fatalf("retried image eviction on %v", tc.err)
			}
		})
	}

	userOnly := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png-bytes"), MediaType: "image/png"}},
	}}}}
	capErr := llm.ErrorFromHTTPStatus("gw", 400, "too many images: max 16 images per request", nil, nil)
	var retries ImageCapRetries
	if len(retries.Claim(capErr, userOnly)) != 0 {
		t.Fatal("retried user-only images; there is nothing evictable")
	}
}

// TestNativeVisionTryOnce_NonImageErrorsDoNotTripLatch ensures 429, 5xx,
// 401/403, context-length overflow, non-image 400s, and image-normalization
// 400s never trip the native-image-unsupported latch.
func TestNativeVisionTryOnce_NonImageErrorsDoNotTripLatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{"429 rate limit", llm.ErrorFromHTTPStatus("gw", 429, "rate limit exceeded", nil, nil)},
		{"500 server", llm.ErrorFromHTTPStatus("gw", 500, "internal server error", nil, nil)},
		{"503 server", llm.ErrorFromHTTPStatus("gw", 503, "service unavailable", nil, nil)},
		{"401 auth", llm.ErrorFromHTTPStatus("gw", 401, "invalid api key", nil, nil)},
		{"403 access denied", llm.ErrorFromHTTPStatus("gw", 403, "forbidden: image_url", nil, nil)},
		{"413 context length", llm.ErrorFromHTTPStatus("gw", 413, "payload too large", nil, nil)},
		{"400 context length", llm.ErrorFromHTTPStatus("gw", 400, "maximum context length exceeded with image", nil, nil)},
		{"400 non-image param", llm.ErrorFromHTTPStatus("gw", 400, "invalid parameter: temperature", nil, nil)},
		{"400 image normalization", llm.ErrorFromHTTPStatus("gw", 400, "image normalization failed", nil, nil)},
		{"400 image too large", llm.ErrorFromHTTPStatus("gw", 400, "image exceeds maximum dimensions", nil, nil)},
		{"400 provider named vision", llm.ErrorFromHTTPStatus("vision", 400, "unsupported parameter: top_k", nil, nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if IsUnsupportedImageRejection(tc.err) {
				t.Fatalf("IsUnsupportedImageRejection(%v) = true, want false", tc.err)
			}
		})
	}
}

func TestImageByteBudgetRecognition(t *testing.T) {
	t.Parallel()
	body := []byte(`{"error":{"message":"images normalize to 31563895 bytes, over this endpoint's 31457280-byte request budget"}}`)
	wrapped := fmt.Errorf("send: %w", llm.ClassifyHTTPError("messages.create", 413, nil, body, registry.Resolved{Instance: "anthropic"}))
	if used, limit, ok := ImageByteRejection(wrapped); !ok || used != 31563895 || limit != 31457280 {
		t.Fatalf("budget = %d/%d, recognized = %t", used, limit, ok)
	}
	for _, err := range []error{
		llm.ErrorFromHTTPStatus("test", 413, "images normalize to 100 bytes, over this endpoint's 101-byte request budget", nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "images normalize to 100 bytes, over this endpoint's 0-byte request budget", nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "payload too large", nil, nil),
		llm.ErrorFromHTTPStatus("test", 400, wrapped.Error(), nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "image too large: 10000 bytes", nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "request exceeds 10000-byte request budget", nil, nil),
	} {
		if _, _, ok := ImageByteRejection(err); ok {
			t.Errorf("unexpected image budget for %v", err)
		}
	}
}

func TestPrimaryGroupSequence(t *testing.T) {
	t.Parallel()
	denied := llm.ErrorFromHTTPStatus("openai", 403, "denied", nil, nil)
	busy := llm.ErrorFromHTTPStatus("openai", 503, "busy", nil, nil)
	chain := []string{"second"}
	missing := llm.ErrorFromHTTPStatus("openai", 404, "previous_response resp_anchor not found", nil, nil)
	delta := continuationRecoveryRequest()
	delta.Messages = append(delta.Messages, toolImageMessage())
	rejected := GroupResult{Err: missing, Request: &delta}
	denial := GroupResult{Err: denied, Request: &delta}
	tooLarge := llm.ErrorFromHTTPStatus("openai", 413, "previous_response resp_anchor not found", nil, nil)
	unsupported := llm.ErrorFromHTTPStatus("openai", 400, "image input unsupported", nil, nil)
	for _, tc := range []struct {
		name      string
		result    GroupResult
		history   bool
		fallbacks []string
		want      GroupAction
	}{
		{"recover before fallback", rejected, true, chain, RetryFullHistory},
		{"recover without fallbacks", rejected, true, nil, RetryFullHistory},
		{"no empty retry", rejected, false, chain, TryFallback},
		{"context before recovery", GroupResult{Err: tooLarge, Request: &delta}, true, chain, FinishSequence},
		{"primary image recovery", GroupResult{Err: unsupported, Request: &delta}, true, chain, FinishSequence},
		{"no primary image to recover", GroupResult{Err: unsupported, Request: &llm.Request{}}, false, chain, TryFallback},
		{"retry failed permanently", denial, false, chain, TryFallback},
		{"retry failed transiently", GroupResult{Err: busy, Request: &delta}, false, chain, FinishSequence},
		{"no fallback", denial, false, nil, FinishSequence},
		{"answered", GroupResult{}, true, chain, FinishSequence},
	} {
		if got := tc.result.AfterPrimary(tc.history, tc.fallbacks, llm.DefaultRetryPolicy()); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFallbackGroupSequence(t *testing.T) {
	t.Parallel()
	busy := llm.ErrorFromHTTPStatus("openai", 503, "busy", nil, nil)
	req := llm.Request{Messages: []llm.Message{toolImageMessage()}}
	tooLarge := llm.ErrorFromHTTPStatus("openai", 413, "payload too large", nil, nil)
	capErr := llm.ErrorFromHTTPStatus("openai", 400, "too many images", nil, nil)
	for _, tc := range []struct {
		name   string
		result GroupResult
		want   GroupAction
	}{
		{"answered", GroupResult{}, UseFallback},
		{"compact on the fallback", GroupResult{Err: tooLarge, Request: &req}, UseFallback},
		{"recover images on the fallback", GroupResult{Err: capErr, Request: &req}, UseFallback},
		{"no fallback image to recover", GroupResult{Err: capErr, Request: &llm.Request{}}, TryFallback},
		{"halt on unhealthy", GroupResult{Err: &llm.ProviderUnhealthyError{LastErr: busy}, Request: &req}, FinishSequence},
		{"keep walking after transient failure", GroupResult{Err: busy, Request: &req}, TryFallback},
	} {
		if got := tc.result.AfterFallback(); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestModelFallbackEligible_ResponsesEmptyStream pins that a Responses
// endpoint answering 200 OK with no events routes the round to the configured
// model fallbacks. The model does not speak the protocol, so no amount of
// retrying the same request helps; the next model is the only way forward.
func TestModelFallbackEligible_ResponsesEmptyStream(t *testing.T) {
	t.Parallel()
	err := llm.NewUnsupportedEndpointError("openai", "responses stream closed with no events", nil)
	if !FallbackEligible(err, llm.DefaultRetryPolicy()) {
		t.Fatalf("FallbackEligible(%v) = false, want true", err)
	}
}

// TestModelFallbackEligible_ProviderUnhealthy pins the dedicated
// non-eligibility arm. The verdict wraps its last attempt error, so deriving
// the class through llm.Classify would walk into that wrapped error: a
// permanent-class one reports the chain eligible (the case that fails without
// the arm), and a retryable-class one only happens to report non-eligible.
func TestModelFallbackEligible_ProviderUnhealthy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		lastErr error
	}{
		{"WrappedPermanent", llm.ErrorFromHTTPStatus("openai", 403, "denied", nil, nil)},
		{"WrappedRetryable", llm.ErrorFromHTTPStatus("openai", 503, "upstream stream died", nil, nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 4, Elapsed: 2 * time.Minute, LastErr: tc.lastErr}
			if FallbackEligible(err, llm.DefaultRetryPolicy()) {
				t.Fatalf("FallbackEligible(%v) = true, want false", err)
			}
		})
	}
}

// TestModelSwitchMarkerCarriesTheOrphanCount pins the marker plumbing without
// pinning prose: a nonzero count changes the marker and the count appears in
// it; a zero count leaves the bare switch line.
func TestModelSwitchMarkerCarriesTheOrphanCount(t *testing.T) {
	t.Parallel()
	from, to := provider.NewOpenAIProfile("gpt-5.2"), provider.NewOpenAIProfile("gpt-5.4")
	bare := BuildSwitchMarkerText(SwitchMarkerParams{OldProfile: from, NextProfile: to})
	one := BuildSwitchMarkerText(SwitchMarkerParams{OldProfile: from, NextProfile: to, OrphanedToolResultMedia: 1})
	if one == bare {
		t.Fatal("a nonzero orphan count did not change the marker")
	}
	if !strings.Contains(one, "1") {
		t.Fatalf("marker = %q, want the orphan count", one)
	}
	if zero := BuildSwitchMarkerText(SwitchMarkerParams{OldProfile: from, NextProfile: to, OrphanedToolResultMedia: 0}); zero != bare {
		t.Fatalf("a zero count changed the marker: %q", zero)
	}
}
