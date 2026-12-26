package llm

import (
	"reflect"
	"strings"
	"testing"
)

func TestDefaultResponsesContinuationSupportRegistryPublicEnabledCodexDisabled(t *testing.T) {
	t.Parallel()
	registry := DefaultResponsesContinuationSupportRegistry()

	public, ok := registry[ResponsesEndpointFamilyOpenAIPublic]
	if !ok {
		t.Fatalf("registry missing endpoint family %q", ResponsesEndpointFamilyOpenAIPublic)
	}
	if public.EndpointFamily != ResponsesEndpointFamilyOpenAIPublic {
		t.Fatalf("public EndpointFamily = %q, want %q", public.EndpointFamily, ResponsesEndpointFamilyOpenAIPublic)
	}
	if !public.Enabled || !public.StorageShapeProven || !public.ProductionPathProven {
		t.Fatalf("public support = %+v, want enabled with proven storage and production path", public)
	}
	if public.MaxAnchorAgeSeconds != 3600 {
		t.Fatalf("public MaxAnchorAgeSeconds = %d, want 3600", public.MaxAnchorAgeSeconds)
	}
	if public.StorageShapeProofID != "2026-06-24-responses-continuation-phase-0b" {
		t.Fatalf("public StorageShapeProofID = %q", public.StorageShapeProofID)
	}
	if public.ProductionPathProofID != "2026-06-24-responses-continuation-phase-12a-public" {
		t.Fatalf("public ProductionPathProofID = %q", public.ProductionPathProofID)
	}

	codex, ok := registry[ResponsesEndpointFamilyOpenAICodex]
	if !ok {
		t.Fatalf("registry missing endpoint family %q", ResponsesEndpointFamilyOpenAICodex)
	}
	if codex.EndpointFamily != ResponsesEndpointFamilyOpenAICodex {
		t.Fatalf("codex EndpointFamily = %q, want %q", codex.EndpointFamily, ResponsesEndpointFamilyOpenAICodex)
	}
	if codex.Enabled {
		t.Fatalf("codex support = %+v, want disabled", codex)
	}
	if codex.StorageShapeProven || codex.ProductionPathProven || codex.MaxAnchorAgeSeconds != 0 || codex.StorageShapeProofID != "" || codex.ProductionPathProofID != "" {
		t.Fatalf("codex support = %+v, want unproven disabled defaults", codex)
	}
}

func TestResponsesContinuationSupportForUnknownFamilyDisabled(t *testing.T) {
	t.Parallel()
	support := ResponsesContinuationSupportFor(
		DefaultResponsesContinuationSupportRegistry(),
		ResponsesEndpointFamily("unknown_endpoint"),
	)

	if support.EndpointFamily != ResponsesEndpointFamily("unknown_endpoint") {
		t.Fatalf("EndpointFamily = %q, want requested family", support.EndpointFamily)
	}
	if support.Enabled {
		t.Fatal("unknown endpoint family must be disabled")
	}
}

func TestDecideResponsesContinuationRequiresAutoEnabledAndAnchorAge(t *testing.T) {
	t.Parallel()
	enabled := enabledResponsesContinuationSupport()

	tests := []struct {
		name    string
		mode    ResponsesContinuationMode
		support ResponsesContinuationSupport
		want    ResponsesContinuationDecision
	}{
		{
			name:    "off ignores enabled support",
			mode:    ResponsesContinuationOff,
			support: enabled,
			want: ResponsesContinuationDecision{
				HistoryMode: HistoryModeFullHistory,
				Reason:      "continuation_off",
			},
		},
		{
			name: "auto with default disabled codex support uses full history",
			mode: ResponsesContinuationAuto,
			support: ResponsesContinuationSupportFor(
				DefaultResponsesContinuationSupportRegistry(),
				ResponsesEndpointFamilyOpenAICodex,
			),
			want: ResponsesContinuationDecision{
				HistoryMode: HistoryModeFullHistory,
				Reason:      "continuation_endpoint_not_enabled",
			},
		},
		{
			name: "auto with default enabled public support allows responses delta",
			mode: ResponsesContinuationAuto,
			support: ResponsesContinuationSupportFor(
				DefaultResponsesContinuationSupportRegistry(),
				ResponsesEndpointFamilyOpenAIPublic,
			),
			want: ResponsesContinuationDecision{
				HistoryMode: HistoryModeResponsesDelta,
				Reason:      "continuation_enabled",
			},
		},
		{
			name: "auto with enabled support but no anchor age uses full history",
			mode: ResponsesContinuationAuto,
			support: ResponsesContinuationSupport{
				EndpointFamily:       ResponsesEndpointFamilyOpenAIPublic,
				StorageShapeProven:   true,
				ProductionPathProven: true,
				Enabled:              true,
			},
			want: ResponsesContinuationDecision{
				HistoryMode: HistoryModeFullHistory,
				Reason:      "continuation_anchor_age_unbounded",
			},
		},
		{
			name:    "auto with proven enabled support allows responses delta",
			mode:    ResponsesContinuationAuto,
			support: enabled,
			want: ResponsesContinuationDecision{
				HistoryMode: HistoryModeResponsesDelta,
				Reason:      "continuation_enabled",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DecideResponsesContinuation(tc.mode, tc.support)
			if got != tc.want {
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestDecideResponsesContinuationForRequestDisablesExplicitConversationID(t *testing.T) {
	t.Parallel()
	enabled := enabledResponsesContinuationSupport()

	got := DecideResponsesContinuationForRequest(ResponsesContinuationAuto, enabled, Request{
		Model:          "gpt-5.2",
		ConversationID: " conv_public ",
	})

	want := ResponsesContinuationDecision{
		HistoryMode: HistoryModeFullHistory,
		Reason:      "continuation_conversation_id_present",
	}
	if got != want {
		t.Fatalf("decision = %+v, want %+v", got, want)
	}
}

func TestDecideResponsesContinuationForRequestAllowsNoConversationID(t *testing.T) {
	t.Parallel()
	enabled := enabledResponsesContinuationSupport()

	got := DecideResponsesContinuationForRequest(ResponsesContinuationAuto, enabled, Request{
		Model: "gpt-5.2",
	})

	want := ResponsesContinuationDecision{
		HistoryMode: HistoryModeResponsesDelta,
		Reason:      "continuation_enabled",
	}
	if got != want {
		t.Fatalf("decision = %+v, want %+v", got, want)
	}
}

func TestResponsesContinuationPlanInputDoesNotExposeRawScopeFields(t *testing.T) {
	t.Parallel()
	inputType := reflect.TypeFor[ResponsesContinuationPlanInput]()
	for field := range inputType.Fields() {
		name := field.Name
		for _, sensitive := range []string{"APIKey", "Bearer", "Token", "Raw"} {
			if strings.Contains(name, sensitive) {
				t.Fatalf("planner input field %s exposes raw/sensitive scope data", name)
			}
		}
		for _, identifier := range []string{"OrgID", "ProjectID"} {
			if strings.Contains(name, identifier) && !strings.HasSuffix(name, "Hash") {
				t.Fatalf("planner input field %s exposes raw %s instead of a hash", name, identifier)
			}
		}
	}
}

func TestPlanResponsesContinuationCopiesSanitizedScopeOnly(t *testing.T) {
	t.Parallel()
	input := ResponsesContinuationPlanInput{
		EndpointFamily: ResponsesEndpointFamilyOpenAIPublic,
		AuthScopeIdentity: AuthScopeIdentity{
			Version:        "cont-scope-v1",
			AuthSource:     "api_key",
			CredentialHash: "cont-scope-v1:credential:abc",
		},
		OrgIDHash:     " cont-scope-v1:org_id:def ",
		ProjectIDHash: " cont-scope-v1:project_id:ghi ",
		Request: Request{
			Provider: "openai",
			Model:    "gpt-5.4",
		},
	}

	plan := PlanResponsesContinuation(input)
	if plan.EndpointFamily != ResponsesEndpointFamilyOpenAIPublic {
		t.Fatalf("EndpointFamily = %q, want %q", plan.EndpointFamily, ResponsesEndpointFamilyOpenAIPublic)
	}
	if plan.AuthScopeIdentity != input.AuthScopeIdentity {
		t.Fatalf("AuthScopeIdentity = %+v, want %+v", plan.AuthScopeIdentity, input.AuthScopeIdentity)
	}
	if plan.OrgIDHash != "cont-scope-v1:org_id:def" {
		t.Fatalf("OrgIDHash = %q", plan.OrgIDHash)
	}
	if plan.ProjectIDHash != "cont-scope-v1:project_id:ghi" {
		t.Fatalf("ProjectIDHash = %q", plan.ProjectIDHash)
	}
	if plan.RequestFingerprint != "" || plan.StorageScopeFingerprint != "" || plan.StoragePolicyLabel != "" || plan.ContinuationStorageAllowed {
		t.Fatalf("later-phase planner fields must remain zero, got %+v", plan)
	}
}

func TestContinuationStorageScopeDoesNotExposeRawScopeFields(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[ContinuationStorageScope]()
	for field := range typ.Fields() {
		name := field.Name
		for _, sensitive := range []string{"APIKey", "Bearer", "Token", "Raw"} {
			if strings.Contains(name, sensitive) {
				t.Fatalf("storage scope field %s exposes raw/sensitive scope data", name)
			}
		}
		for _, identifier := range []string{"OrgID", "ProjectID", "Account", "Workspace", "Credential", "ConversationID"} {
			if strings.Contains(name, identifier) && !strings.HasSuffix(name, "Hash") {
				t.Fatalf("storage scope field %s exposes raw %s instead of a hash", name, identifier)
			}
		}
	}
}

func TestContinuationStoreOverrideSetsAndClearsNilStore(t *testing.T) {
	t.Parallel()
	base := Request{Model: "gpt-5.4"}

	owned, override := ApplyResponsesContinuationStoreOverride(base, ResponsesStoragePolicyPublicOpenAIStore)
	if base.Store != nil {
		t.Fatalf("base request mutated: Store = %v", *base.Store)
	}
	if owned.Store == nil || !*owned.Store {
		t.Fatalf("owned Store = %v, want true", owned.Store)
	}
	if !override.StoreSetByContinuation || override.OriginalStore != nil {
		t.Fatalf("override = %+v, want continuation-owned nil original", override)
	}
	if override.StoragePolicy != ResponsesStoragePolicyPublicOpenAIStore {
		t.Fatalf("StoragePolicy = %q", override.StoragePolicy)
	}

	cleared := ClearResponsesContinuationStoreOverride(owned, override)
	if cleared.Store != nil {
		t.Fatalf("cleared Store = %v, want nil", *cleared.Store)
	}
}

func TestContinuationStoreOverrideRestoresExplicitFalse(t *testing.T) {
	t.Parallel()
	explicitFalse := false
	base := Request{Model: "gpt-5.4", Store: &explicitFalse}

	owned, override := ApplyResponsesContinuationStoreOverride(base, ResponsesStoragePolicyPublicOpenAIStore)
	if base.Store == nil || *base.Store {
		t.Fatalf("base Store mutated: %v", base.Store)
	}
	if owned.Store == nil || !*owned.Store {
		t.Fatalf("owned Store = %v, want true", owned.Store)
	}
	if !override.StoreSetByContinuation || override.OriginalStore == nil || *override.OriginalStore {
		t.Fatalf("override = %+v, want original false", override)
	}

	cleared := ClearResponsesContinuationStoreOverride(owned, override)
	if cleared.Store == nil || *cleared.Store {
		t.Fatalf("cleared Store = %v, want explicit false", cleared.Store)
	}
}

func TestContinuationStoreOverridePreservesExplicitTrue(t *testing.T) {
	t.Parallel()
	explicitTrue := true
	base := Request{Model: "gpt-5.4", Store: &explicitTrue}

	owned, override := ApplyResponsesContinuationStoreOverride(base, ResponsesStoragePolicyPublicOpenAIStore)
	if owned.Store == nil || !*owned.Store {
		t.Fatalf("owned Store = %v, want explicit true", owned.Store)
	}
	if override.StoreSetByContinuation {
		t.Fatalf("override = %+v, want no continuation-owned store field", override)
	}

	cleared := ClearResponsesContinuationStoreOverride(owned, override)
	if cleared.Store == nil || !*cleared.Store {
		t.Fatalf("cleared Store = %v, want explicit true", cleared.Store)
	}
}

func TestContinuationStoreOverrideAppliesAndClears(t *testing.T) {
	t.Parallel()
	boolPtr := func(v bool) *bool { return &v }
	sameBoolPtr := func(got, want *bool) bool {
		if got == nil || want == nil {
			return got == want
		}
		return *got == *want
	}
	cases := []struct {
		name                       string
		baseStore                  *bool
		wantStoreSetByContinuation bool
		wantOriginalStore          *bool
		wantClearedStore           *bool
	}{
		{name: "sets and clears nil store", wantStoreSetByContinuation: true},
		{
			name:                       "restores explicit false",
			baseStore:                  boolPtr(false),
			wantStoreSetByContinuation: true,
			wantOriginalStore:          boolPtr(false),
			wantClearedStore:           boolPtr(false),
		},
		{
			name:             "preserves explicit true",
			baseStore:        boolPtr(true),
			wantClearedStore: boolPtr(true),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := Request{Model: "gpt-5.4"}
			if tc.baseStore != nil {
				store := *tc.baseStore
				base.Store = &store
			}
			owned, override := ApplyResponsesContinuationStoreOverride(base, ResponsesStoragePolicyPublicOpenAIStore)
			if !sameBoolPtr(base.Store, tc.baseStore) {
				t.Fatalf("base Store mutated: %v, want %v", base.Store, tc.baseStore)
			}
			if owned.Store == nil || !*owned.Store {
				t.Fatalf("owned Store = %v, want true", owned.Store)
			}
			if override.StoreSetByContinuation != tc.wantStoreSetByContinuation || !sameBoolPtr(override.OriginalStore, tc.wantOriginalStore) {
				t.Fatalf("override = %+v, want StoreSetByContinuation=%v OriginalStore=%v", override, tc.wantStoreSetByContinuation, tc.wantOriginalStore)
			}
			if override.StoragePolicy != ResponsesStoragePolicyPublicOpenAIStore {
				t.Fatalf("StoragePolicy = %q", override.StoragePolicy)
			}
			cleared := ClearResponsesContinuationStoreOverride(owned, override)
			if !sameBoolPtr(cleared.Store, tc.wantClearedStore) {
				t.Fatalf("cleared Store = %v, want %v", cleared.Store, tc.wantClearedStore)
			}
		})
	}
}

func TestContinuationStoreOverrideClonesProviderOptions(t *testing.T) {
	t.Parallel()
	base := Request{
		Model: "gpt-5.4",
		ProviderOptions: map[string]any{
			"openai": map[string]any{
				"metadata": map[string]any{"trace": "base"},
			},
		},
	}

	owned, _ := ApplyResponsesContinuationStoreOverride(base, ResponsesStoragePolicyPublicOpenAIStore)
	ownedOpenAI := owned.ProviderOptions["openai"].(map[string]any)
	ownedMetadata := ownedOpenAI["metadata"].(map[string]any)
	ownedMetadata["trace"] = "owned"

	baseOpenAI := base.ProviderOptions["openai"].(map[string]any)
	baseMetadata := baseOpenAI["metadata"].(map[string]any)
	if baseMetadata["trace"] != "base" {
		t.Fatalf("base provider options mutated: %+v", base.ProviderOptions)
	}
}

func TestContinuationStoreOverrideIgnoresNonStoragePolicy(t *testing.T) {
	t.Parallel()
	base := Request{Model: "gpt-5.4"}

	owned, override := ApplyResponsesContinuationStoreOverride(base, ResponsesStoragePolicyPublicOpenAINoStore)
	if owned.Store != nil {
		t.Fatalf("owned Store = %v, want nil for no-store policy", *owned.Store)
	}
	if override.StoreSetByContinuation {
		t.Fatalf("override = %+v, want no continuation-owned store field", override)
	}
	if override.StoragePolicy != ResponsesStoragePolicyPublicOpenAINoStore {
		t.Fatalf("StoragePolicy = %q", override.StoragePolicy)
	}
}

func enabledResponsesContinuationSupport() ResponsesContinuationSupport {
	return ResponsesContinuationSupport{
		EndpointFamily:        ResponsesEndpointFamilyOpenAIPublic,
		StorageShapeProven:    true,
		ProductionPathProven:  true,
		Enabled:               true,
		MaxAnchorAgeSeconds:   3600,
		StorageShapeProofID:   "phase-0b-public",
		ProductionPathProofID: "phase-12a-public",
	}
}

func TestCloneProviderOptions_DeepIndependence(t *testing.T) {
	t.Parallel()
	if got := cloneProviderOptions(nil); got != nil {
		t.Fatalf("cloneProviderOptions(nil) = %v, want nil", got)
	}

	in := map[string]any{
		"nested":   map[string]any{"inner": "v"},
		"strmap":   map[string]string{"a": "b"},
		"anyslice": []any{"x", map[string]any{"deep": "y"}},
		"strslice": []string{"one", "two"},
		"scalar":   42,
	}

	out := cloneProviderOptions(in)

	// Mutate the clone's nested containers; the source must stay intact.
	out["nested"].(map[string]any)["inner"] = "MUTATED"
	out["strmap"].(map[string]string)["a"] = "MUTATED"
	out["anyslice"].([]any)[0] = "MUTATED"
	out["anyslice"].([]any)[1].(map[string]any)["deep"] = "MUTATED"
	out["strslice"].([]string)[0] = "MUTATED"

	if in["nested"].(map[string]any)["inner"] != "v" {
		t.Error("nested map aliased between source and clone")
	}
	if in["strmap"].(map[string]string)["a"] != "b" {
		t.Error("string map aliased between source and clone")
	}
	if in["anyslice"].([]any)[0] != "x" {
		t.Error("any slice aliased between source and clone")
	}
	if in["anyslice"].([]any)[1].(map[string]any)["deep"] != "y" {
		t.Error("nested map inside slice aliased between source and clone")
	}
	if in["strslice"].([]string)[0] != "one" {
		t.Error("string slice aliased between source and clone")
	}
	if out["scalar"] != 42 {
		t.Errorf("scalar clone = %v, want 42", out["scalar"])
	}
}
