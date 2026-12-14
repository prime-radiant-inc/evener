package registry

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseConfig_DisabledRow(t *testing.T) {
	t.Parallel()
	l, err := ParseConfig([]byte("[providers.work.models.\"glm-5.2-nvfp4\"]\ndisabled = true\n"))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	row := l.Providers["work"].Models["glm-5.2-nvfp4"]
	if !BoolValue(row.Disabled) {
		t.Fatalf("row.Disabled = %v, want true: %+v", row.Disabled, row)
	}
}

func TestParseConfig_DisabledGlobRow(t *testing.T) {
	t.Parallel()
	l, err := ParseConfig([]byte("[providers.work.models.\"glm-*\"]\ndisabled = true\n[models.\"*gemini-3*\"]\ndisabled = true\n"))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if !BoolValue(l.Providers["work"].Models["glm-*"].Disabled) {
		t.Fatalf("provider glob row not disabled: %+v", l.Providers["work"].Models["glm-*"])
	}
	if !BoolValue(l.TopGlobs["*gemini-3*"].Disabled) {
		t.Fatalf("top-level glob row not disabled: %+v", l.TopGlobs["*gemini-3*"])
	}
}

func TestLoad_DisabledRowMerges(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = true\n")
	row := r.explicit["anthropic"].head.Models["claude-opus-4-6"]
	if !BoolValue(row.Disabled) {
		t.Fatalf("merged row.Disabled = %v, want true: %+v", row.Disabled, row)
	}
}

func TestResolve_DisabledRowIsBlocked(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = true\n")
	_, err := r.Resolve("anthropic/claude-opus-4-6")
	if !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve disabled = %v, want ErrModelDisabled", err)
	}
}

func TestResolve_DisabledGlobBlocksMatch(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-*\"]\ndisabled = true\n")
	_, err := r.Resolve("anthropic/claude-opus-4-6")
	if !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve glob-disabled = %v, want ErrModelDisabled", err)
	}
}

func TestResolve_DisabledGlobExactReEnable(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-*\"]\ndisabled = true\n[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = false\n")
	if _, err := r.Resolve("anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("exact disabled=false must re-enable the row: %v", err)
	}
}

func TestResolve_AliasOfDisabledTargetIsBlocked(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = true\n[providers.anthropic.models.\"house-model\"]\nalias_of = \"claude-opus-4-6\"\n")
	_, err := r.Resolve("anthropic/house-model")
	if !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve alias of disabled = %v, want ErrModelDisabled", err)
	}
}

func TestResolve_UserTopGlobBeatsLiveForImplicitInstance(t *testing.T) {
	t.Parallel()
	// Spec order is layers, then live, then user config: a user
	// top-level glob scalar must win over the live listing's value on
	// an implicit instance too — not just on explicit ones.
	r := fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "sk"}, "[models.\"gpt-*\"]\ncontext_window = 100\n")
	r.ApplyLive("openai", []Model{{ID: "gpt-5.6", Caps: Caps{ContextWindow: new(200)}}})
	res, err := r.Resolve("openai/gpt-5.6")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Caps.ContextWindow == nil || *res.Caps.ContextWindow != 100 {
		t.Fatalf("ContextWindow = %v, want 100 from user config over live 200", res.Caps.ContextWindow)
	}
}

func TestResolve_UserConfigBeatsOverlayTopGlobScalar(t *testing.T) {
	t.Parallel()
	// The curated overlay's *claude-opus-4-5* top glob sets a scalar;
	// a user exact row setting its own value must win. Disabled-only
	// tests cannot catch an ordering inversion because no overlay
	// glob sets Disabled today.
	r := fixtureLoad(t, nil, "[providers.custom]\nbase = \"openai-compatible\"\nbase_url = \"http://127.0.0.1:9/v1\"\napi_key = \"sk\"\n[providers.custom.models.\"claude-opus-4-5-x\"]\nthinking_shape = \"budget\"\n")
	res, err := r.Resolve("custom/claude-opus-4-5-x")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Caps.ThinkingShape == nil || *res.Caps.ThinkingShape != "budget" {
		t.Fatalf("ThinkingShape = %+v, want user budget over overlay budget+effort", res.Caps.ThinkingShape)
	}
}

func TestResolve_UserDisabledBeatsCuratedOverlayGlob(t *testing.T) {
	t.Parallel()
	// Standalone instance with a user exact disabled=true: layer rows
	// replay per layer in order, so the user's verdict must stand no
	// matter what any curated overlay glob carries. (Today no overlay
	// glob sets Disabled; this pins the ordering, not a current value.)
	r := fixtureLoad(t, nil, "[providers.custom]\nbase = \"openai-compatible\"\nbase_url = \"http://127.0.0.1:9/v1\"\napi_key = \"sk\"\n[providers.custom.models.\"claude-opus-4-5-x\"]\ndisabled = true\n")
	if _, err := r.Resolve("custom/claude-opus-4-5-x"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve user-disabled row = %v, want ErrModelDisabled", err)
	}
}

func TestResolve_UserTopGlobDisablesImplicitInstance(t *testing.T) {
	t.Parallel()
	// A user top-level [models."<glob>"] disabled=true applies to every
	// provider — including an implicit instance whose record has no
	// LayerConfig layer of its own.
	r := fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "sk"}, "[models.\"gpt-*\"]\ndisabled = true\n")
	if _, err := r.Resolve("openai/gpt-5.6"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve implicit under user top glob = %v, want ErrModelDisabled", err)
	}
	if got := r.FindModel("gpt-5.6"); len(got) != 0 {
		t.Fatalf("FindModel(gpt-5.6) = %v, want no serving instance", got)
	}
}

func TestResolve_CrossProviderAliasOfDisabledTargetIsBlocked(t *testing.T) {
	t.Parallel()
	// A cross-provider alias ("provider/id") must inherit its target's
	// Disabled verdict from the target's instance record, not the
	// curated-only record. The verdict's own repro:
	// [providers.mine] base=openai-codex + openai/gpt-5.6 disabled.
	r := fixtureLoad(t, nil, "[providers.mine]\nbase = \"openai-codex\"\napi_key = \"sk\"\n[providers.openai.models.\"gpt-5.6\"]\ndisabled = true\n[providers.mine.models.\"house-model\"]\nalias_of = \"openai/gpt-5.6\"\n")
	if _, err := r.Resolve("openai/gpt-5.6"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve target = %v, want ErrModelDisabled", err)
	}
	if _, err := r.Resolve("mine/house-model"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve cross-provider alias of disabled = %v, want ErrModelDisabled", err)
	}
	if got := r.FindModel("house-model"); len(got) != 0 {
		t.Fatalf("FindModel(house-model) = %v, want no serving instance", got)
	}
}

func TestResolve_CrossProviderAliasOwnFlagOverridesTarget(t *testing.T) {
	t.Parallel()
	// The target's verdict is the cross-provider alias's default; a flag on
	// the alias's own row — what this instance's toggle writes — overrides
	// it both ways, so one connection can disable or re-enable the model
	// without touching the target's record.
	const mine = "[providers.mine]\nbase = \"openai-codex\"\napi_key = \"sk\"\n"

	// Disabled here, served there.
	r := fixtureLoad(t, nil, mine+"[providers.mine.models.\"house-model\"]\nalias_of = \"openai/gpt-5.6\"\ndisabled = true\n")
	if _, err := r.Resolve("mine/house-model"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve(own-disabled alias) = %v, want ErrModelDisabled", err)
	}
	if _, err := r.Resolve("openai/gpt-5.6"); err != nil {
		t.Fatalf("Resolve(target) = %v, want nil: the target's connection is untouched", err)
	}
	if got := r.FindModel("house-model"); len(got) != 0 {
		t.Fatalf("FindModel(house-model) = %v, want no serving instance", got)
	}

	// Served here, disabled there: the explicit false wins over the
	// inherited verdict, and the facts still seed from the target's row.
	control := fixtureLoad(t, nil, mine+"[providers.mine.models.\"house-model\"]\nalias_of = \"openai/gpt-5.6\"\n")
	r2 := fixtureLoad(t, nil, mine+"[providers.mine.models.\"house-model\"]\nalias_of = \"openai/gpt-5.6\"\ndisabled = false\n[providers.openai.models.\"gpt-5.6\"]\ndisabled = true\n")
	if _, err := r2.Resolve("openai/gpt-5.6"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve(target) = %v, want ErrModelDisabled", err)
	}
	res, err := r2.Resolve("mine/house-model")
	if err != nil {
		t.Fatalf("Resolve(own-enabled alias over disabled target) = %v, want nil", err)
	}
	// The control is the same alias with the target still served: the
	// override path must resolve to the same facts, which proves the facts
	// still seed from the target the flag disables (only the verdict differs).
	want, err := control.Resolve("mine/house-model")
	if err != nil {
		t.Fatalf("control Resolve(alias) = %v", err)
	}
	if !reflect.DeepEqual(res.Caps, want.Caps) {
		t.Fatalf("seeded caps = %+v, want the enabled target's %+v", res.Caps, want.Caps)
	}
	if got := r2.FindModel("house-model"); len(got) != 1 || got[0].Instance != "mine" {
		t.Fatalf("FindModel(house-model) = %v, want the alias's own instance", got)
	}
}

func TestResolve_CrossProviderAliasTopGlobOverridesTarget(t *testing.T) {
	t.Parallel()
	// A user top-level glob matching the alias id is an own flag too: it
	// overrides the inherited verdict the way an exact row does, and the
	// target's own connection stays served.
	r := fixtureLoad(t, nil, "[models.\"house-*\"]\ndisabled = true\n[providers.mine]\nbase = \"openai-codex\"\napi_key = \"sk\"\n[providers.mine.models.\"house-model\"]\nalias_of = \"openai/gpt-5.6\"\n")
	if _, err := r.Resolve("mine/house-model"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve(alias under top glob) = %v, want ErrModelDisabled", err)
	}
	if _, err := r.Resolve("openai/gpt-5.6"); err != nil {
		t.Fatalf("Resolve(target) = %v, want nil", err)
	}
	if got := r.FindModel("house-model"); len(got) != 0 {
		t.Fatalf("FindModel(house-model) = %v, want no serving instance", got)
	}
}

func TestResolve_CuratedCrossProviderAliasOwnFlagOverrides(t *testing.T) {
	t.Parallel()
	// The shape the sheet shows: openai-codex's curated gpt-5.6-sol aliases
	// onto openai's row, and a toggle authors a providers.toml row for it
	// carrying only the flag (the hub's shadow shape: no provider header,
	// which keeps the curated overlay in play). The alias stays an alias,
	// and the flag overrides the verdict inherited from the disabled target.
	r := fixtureLoad(t, nil, "[providers.openai.models.\"gpt-5.6-sol\"]\ndisabled = true\n[providers.openai-codex.models.\"gpt-5.6-sol\"]\ndisabled = false\n")
	res, err := r.Resolve("openai-codex/gpt-5.6-sol")
	if err != nil {
		t.Fatalf("Resolve(curated alias, own enabled over disabled target) = %v, want nil", err)
	}
	if res.Model.AliasOf != "openai/gpt-5.6-sol" {
		t.Fatalf("authored flag row de-aliased the curated row: %+v", res.Model)
	}
	if _, err := r.Resolve("openai/gpt-5.6-sol"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve(target) = %v, want ErrModelDisabled", err)
	}
	got := r.FindModel("gpt-5.6-sol")
	if !slices.Contains(got, Ref{Instance: "openai-codex", Model: "gpt-5.6-sol"}) {
		t.Fatalf("FindModel(gpt-5.6-sol) = %v, want the codex alias served", got)
	}
	if slices.ContainsFunc(got, func(ref Ref) bool { return ref.Instance == "openai" }) {
		t.Fatalf("FindModel(gpt-5.6-sol) = %v, want the disabled target's instance dropped", got)
	}
}

func TestRecordMayDisable_AliasCycleDoesNotOverflow(t *testing.T) {
	t.Parallel()
	// A mutual cross-provider alias cycle loads (each target exists) but
	// must not recurse forever when browse paths ask whether anything
	// may be disabled: the cycle carries no Disabled flag anywhere.
	r := fixtureLoad(t, nil, "[providers.anthropic]\nbase = \"anthropic\"\napi_key = \"sk\"\n[providers.anthropic.models.\"gpt-5.5\"]\nalias_of = \"openai/gpt-5.5\"\n[providers.openai]\nbase = \"openai\"\napi_key = \"sk\"\n[providers.openai.models.\"claude-opus-4-6\"]\nalias_of = \"anthropic/claude-opus-4-6\"\n")
	done := make(chan bool, 1)
	go func() {
		defer func() { done <- recover() == nil }()
		_ = r.FindModel("gpt-5.5")
		if _, err := r.InstanceModels("anthropic"); err != nil {
			t.Errorf("InstanceModels: %v", err)
		}
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("alias cycle panicked")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("alias cycle did not terminate")
	}
}

func TestResolve_AliasIgnoresOwnDisabledFlag(t *testing.T) {
	t.Parallel()
	// Lockstep: the alias follows its target. Its own Disabled never
	// applies, so an alias-own disable with an enabled target resolves.
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"house-model\"]\nalias_of = \"claude-opus-4-6\"\ndisabled = true\n")
	if _, err := r.Resolve("anthropic/house-model"); err != nil {
		t.Fatalf("Resolve(alias, own-disabled, target-enabled) = %v, want nil", err)
	}
}

func TestAliasTarget_ResolvesSameProviderPassthroughAndDangling(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"house-model\"]\nalias_of = \"claude-opus-4-6\"\n")
	got, err := r.AliasTarget("anthropic", "house-model")
	if err != nil || got != (Ref{Instance: "anthropic", Model: "claude-opus-4-6"}) {
		t.Fatalf("AliasTarget(alias) = %+v, %v; want anthropic/claude-opus-4-6", got, err)
	}
	got, err = r.AliasTarget("anthropic", "claude-opus-4-6")
	if err != nil || got != (Ref{Instance: "anthropic", Model: "claude-opus-4-6"}) {
		t.Fatalf("AliasTarget(exact) = %+v, %v; want passthrough", got, err)
	}
	// A dangling config alias never loads (validateRecord refuses it), so
	// the reachable refusals are glob ids and unknown instances.
	if _, err := r.AliasTarget("anthropic", "claude-*"); err == nil {
		t.Fatal("AliasTarget(glob) must error")
	}
	if _, err := r.AliasTarget("anthropic", "not-a-model"); err == nil {
		t.Fatal("AliasTarget(unknown) must error")
	}
	if _, err := r.AliasTarget("nope", "m"); err == nil {
		t.Fatal("AliasTarget(unknown instance) must error")
	}
}

func TestAliasTarget_CanonicalizesDatedVariant(t *testing.T) {
	t.Parallel()
	// Toggling a dated-suffix variant must write the canonical row the
	// variant resolves to, not author a new exact row for the variant:
	// one logical model, one toggleable row. The custom provider below
	// carries ONLY the canonical row, so the dated reference reaches
	// lookupRow's dated step (in the sample catalog the dated id is
	// itself an exact row, which correctly wins).
	cfg := "[providers.acme]\nbase = \"openai-compatible\"\nbase_url = \"http://127.0.0.1:9/v1\"\napi_key = \"k\"\n[providers.acme.models.\"model-x\"]\n"
	r := fixtureLoad(t, nil, cfg)
	got, err := r.AliasTarget("acme", "model-x-20250929")
	if err != nil {
		t.Fatalf("AliasTarget(dated) = %v", err)
	}
	if got != (Ref{Instance: "acme", Model: "model-x"}) {
		t.Fatalf("AliasTarget(dated) = %+v, want acme/model-x", got)
	}
	// And the exact dated row still wins when it exists: authoring a
	// distinct row is then intentional, not a split.
	r2 := fixtureLoad(t, nil, cfg+"[providers.acme.models.\"model-x-20250929\"]\n")
	got2, err := r2.AliasTarget("acme", "model-x-20250929")
	if err != nil {
		t.Fatalf("AliasTarget(exact dated) = %v", err)
	}
	if got2 != (Ref{Instance: "acme", Model: "model-x-20250929"}) {
		t.Fatalf("AliasTarget(exact dated) = %+v, want the exact row", got2)
	}
}

func TestAliasTarget_CrossProviderAliasWritesItsOwnRow(t *testing.T) {
	t.Parallel()
	// A cross-provider alias is a row of this instance, so the toggle writes
	// the alias's own row here: the config layer cannot author the target's
	// record, and each connection carries its own flag.
	r := fixtureLoad(t, nil, "[providers.mine]\nbase = \"openai-codex\"\napi_key = \"sk\"\n[providers.mine.models.\"house-model\"]\nalias_of = \"openai/gpt-5.6\"\n")
	got, err := r.AliasTarget("mine", "house-model")
	if err != nil {
		t.Fatalf("AliasTarget(cross-provider alias) = %v", err)
	}
	if got != (Ref{Instance: "mine", Model: "house-model"}) {
		t.Fatalf("AliasTarget(cross-provider alias) = %+v, want mine/house-model", got)
	}
}

func TestAliasTarget_CanonicalizesVariantOfAlias(t *testing.T) {
	t.Parallel()
	// A dated-suffix or region-prefixed spelling of an alias id strips down
	// to the alias row itself. A same-provider alias's flag still lives on
	// its target (lockstep: the alias's own flag replays for nothing), so
	// the variant has to route through the alias branch. Writing the alias
	// row instead is a silent no-op: the toggle reports success and nothing
	// changes.
	cfg := "[providers.acme]\nbase = \"openai-compatible\"\nbase_url = \"http://127.0.0.1:9/v1\"\napi_key = \"k\"\n[providers.acme.models.\"model-x\"]\n[providers.acme.models.\"house-model\"]\nalias_of = \"model-x\"\n"
	r := fixtureLoad(t, nil, cfg)
	for _, variant := range []string{"house-model-20250929", "us.house-model"} {
		got, err := r.AliasTarget("acme", variant)
		if err != nil {
			t.Fatalf("AliasTarget(%q) = %v", variant, err)
		}
		if got != (Ref{Instance: "acme", Model: "model-x"}) {
			t.Fatalf("AliasTarget(%q) = %+v, want the alias's target acme/model-x", variant, got)
		}
	}
}

func TestAliasTarget_ResolvesDisabledTargetForReEnable(t *testing.T) {
	t.Parallel()
	// Write-through must work in both directions: re-enabling through the
	// alias resolves the target even though the target currently fails
	// Resolve with ErrModelDisabled.
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = true\n[providers.anthropic.models.\"house-model\"]\nalias_of = \"claude-opus-4-6\"\n")
	got, err := r.AliasTarget("anthropic", "house-model")
	if err != nil || got != (Ref{Instance: "anthropic", Model: "claude-opus-4-6"}) {
		t.Fatalf("AliasTarget(alias of disabled) = %+v, %v; want the target ref", got, err)
	}
}

func TestFindModel_SkipsDisabled(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = true\n")
	for _, ref := range r.FindModel("claude-opus-4-6") {
		if ref.Instance == "anthropic" {
			t.Fatalf("FindModel returned disabled row: %v", r.FindModel("claude-opus-4-6"))
		}
	}
}

// TestFindModelAgreesWithResolve pins the lightweight modelDisabled replay
// to resolveOn's verdict across exact, glob, and re-enable shapes: a row
// FindModel keeps must resolve, and one it drops must fail disabled.
func TestFindModelAgreesWithResolve(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-*\"]\ndisabled = true\n[providers.anthropic.models.\"claude-opus-5\"]\ndisabled = false\n[providers.openai.models.\"gpt-5.6-sol\"]\ndisabled = true\n")
	// Every instance's inventory must agree with Resolve, alias rows
	// included: a cross-provider alias only agrees when the inventory's
	// replay (modelDisabled) applies the same inherited default and own-flag
	// override the full one does. The codex aliases above are the shapes
	// that would drift.
	for _, inst := range r.rankedInstances() {
		models, err := r.InstanceModels(inst.name)
		if err != nil {
			t.Fatalf("InstanceModels(%s): %v", inst.name, err)
		}
		for _, m := range models {
			ref := inst.name + "/" + m.ID
			_, err := r.Resolve(ref)
			if m.Disabled && !errors.Is(err, ErrModelDisabled) {
				t.Fatalf("Resolve(%s) = %v, want ErrModelDisabled", ref, err)
			}
			if !m.Disabled && errors.Is(err, ErrModelDisabled) {
				t.Fatalf("Resolve(%s) disabled, but the inventory says enabled", ref)
			}
		}
	}
	kept := slices.ContainsFunc(r.FindModel("claude-opus-5"), func(ref Ref) bool { return ref.Instance == "anthropic" })
	if !kept {
		t.Fatal("FindModel dropped a re-enabled row")
	}
	if _, err := r.Resolve("anthropic/claude-opus-5"); err != nil {
		t.Fatalf("Resolve(re-enabled) = %v, want nil", err)
	}
}

func TestInstanceModels_ReportsDisabledState(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = true\n[providers.anthropic.models.\"claude-*\"]\ndisabled = true\n[providers.anthropic.models.\"claude-opus-5\"]\ndisabled = false\n")
	models, err := r.InstanceModels("anthropic")
	if err != nil {
		t.Fatalf("InstanceModels: %v", err)
	}
	byID := map[string]InstanceModel{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if !byID["claude-opus-4-6"].Disabled {
		t.Fatalf("exact disabled row not flagged: %+v", byID["claude-opus-4-6"])
	}
	if !byID["claude-sonnet-5"].Disabled {
		t.Fatalf("glob-disabled row not flagged: %+v", byID["claude-sonnet-5"])
	}
	if byID["claude-opus-5"].Disabled {
		t.Fatalf("re-enabled row flagged disabled: %+v", byID["claude-opus-5"])
	}
	if len(models) == 0 || !slices.IsSortedFunc(models, func(a, b InstanceModel) int { return strings.Compare(a.ID, b.ID) }) {
		t.Fatalf("InstanceModels must be sorted by id: %+v", models)
	}
}

// The cross-provider spelling of the same rule - the Codex family aliases
// gpt-5.6-sol/terra/luna onto openai's rows, which is the case that made these
// names invisible in the sheet while the picker offered them.
func TestInstanceModels_ListsCrossProviderAliasRows(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.openai-codex]\nbase = \"openai\"\napi_key = \"sk\"\n[providers.openai.models.\"gpt-5.6-sol\"]\ndisabled = true\n[providers.openai-codex.models.\"gpt-5.6-sol\"]\nalias_of = \"openai/gpt-5.6-sol\"\n")
	models, err := r.InstanceModels("openai-codex")
	if err != nil {
		t.Fatalf("InstanceModels: %v", err)
	}
	byID := map[string]InstanceModel{}
	for _, m := range models {
		byID[m.ID] = m
	}
	alias, ok := byID["gpt-5.6-sol"]
	if !ok {
		t.Fatalf("alias row missing from the inventory: %+v", models)
	}
	if !alias.Disabled {
		t.Fatalf("alias row must report its target's state: %+v", alias)
	}
}

func TestInstanceModels_EveryListedRowIsToggleable(t *testing.T) {
	t.Parallel()
	// The sheet renders one switch per listed row, so every id the inventory
	// returns must name a row a toggle can write: AliasTarget answers for all
	// of them. A cross-provider alias answers with its own row on this
	// instance, which is what makes its switch work per connection.
	r := fixtureLoad(t, nil, "[providers.openai-codex]\nbase = \"openai\"\napi_key = \"sk\"\n[providers.openai.models.\"gpt-5.6-sol\"]\ndisabled = true\n[providers.openai-codex.models.\"gpt-5.6-sol\"]\nalias_of = \"openai/gpt-5.6-sol\"\n")
	for _, instance := range []string{"openai-codex", "openai"} {
		models, err := r.InstanceModels(instance)
		if err != nil {
			t.Fatalf("InstanceModels(%s): %v", instance, err)
		}
		if len(models) == 0 {
			t.Fatalf("InstanceModels(%s) returned no rows", instance)
		}
		for _, m := range models {
			if _, err := r.AliasTarget(instance, m.ID); err != nil {
				t.Errorf("AliasTarget(%s, %q) = %v; every listed row must be toggleable", instance, m.ID, err)
			}
		}
	}
}

func TestInstanceModels_SkipsDanglingAliasRows(t *testing.T) {
	t.Parallel()
	// A curated dangling alias — its target is gone upstream, so load hides
	// the row with a warning — names nothing a toggle could write: AliasTarget
	// refuses it. Listing it would render a switch that can only fail, so the
	// inventory leaves it out and every row it does list stays toggleable.
	r := fixtureLoad(t, nil, "", WithOverlay(overlayWith("[providers.anthropic.models.\"gone\"]\nalias_of = \"claude-nope\"\n")))
	models, err := r.InstanceModels("anthropic")
	if err != nil {
		t.Fatalf("InstanceModels: %v", err)
	}
	if slices.ContainsFunc(models, func(m InstanceModel) bool { return m.ID == "gone" }) {
		t.Fatalf("dangling alias listed in the inventory: %+v", models)
	}
	for _, m := range models {
		if _, err := r.AliasTarget("anthropic", m.ID); err != nil {
			t.Errorf("AliasTarget(%q) = %v; every listed row must be toggleable", m.ID, err)
		}
	}
	if _, err := r.AliasTarget("anthropic", "gone"); err == nil {
		t.Fatal("AliasTarget(dangling alias) must still refuse the write")
	}
}

func TestInstanceModels_CrossProviderAliasMatchesTargetIDGlob(t *testing.T) {
	t.Parallel()
	// Globs replay against the reference and the target row id (spec §4.1
	// order), which is what gives a provider's shaping glob to its aliases.
	// The light browse replay has to match the same set, or the sheet reports
	// the opposite of what Resolve does.
	r := fixtureLoad(t, nil, "[providers.mine]\nbase = \"openai-codex\"\napi_key = \"sk\"\n[providers.mine.models.\"house-model\"]\nalias_of = \"openai/gpt-5.6\"\n[providers.mine.models.\"gpt-5.6*\"]\ndisabled = true\n")
	if _, err := r.Resolve("mine/house-model"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve(alias under target-id glob) = %v, want ErrModelDisabled", err)
	}
	if got := r.FindModel("house-model"); len(got) != 0 {
		t.Fatalf("FindModel(house-model) = %v, want no serving instance", got)
	}
	models, err := r.InstanceModels("mine")
	if err != nil {
		t.Fatalf("InstanceModels: %v", err)
	}
	byID := map[string]InstanceModel{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if !byID["house-model"].Disabled {
		t.Fatalf("inventory says enabled while Resolve fails: %+v", byID["house-model"])
	}
}

func TestInstanceModels_IncludesLiveOnlyIDs(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-*\"]\ndisabled = true\n")
	r.ApplyLive("anthropic", []Model{{ID: "claude-live-new"}, {ID: "embedding-thing"}})
	models, err := r.InstanceModels("anthropic")
	if err != nil {
		t.Fatalf("InstanceModels: %v", err)
	}
	byID := map[string]InstanceModel{}
	for _, m := range models {
		byID[m.ID] = m
	}
	live, ok := byID["claude-live-new"]
	if !ok {
		t.Fatalf("live-only id missing from inventory: %+v", models)
	}
	if !live.Disabled {
		t.Fatalf("live id caught by the user glob must flag disabled: %+v", live)
	}
	if _, ok := byID["embedding-thing"]; ok {
		t.Fatalf("non-chat live id must not list: %+v", models)
	}
	if _, err := r.Resolve("anthropic/claude-live-new"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve(live, glob-disabled) = %v, want ErrModelDisabled", err)
	}
}

func TestInstanceModels_ListsAliasRowsWithTheirTargetsState(t *testing.T) {
	t.Parallel()
	// An alias row names a model the provider serves under another id, and the
	// picker offers that name, so the inventory lists it too: the toggle path
	// names the row to write (AliasTarget), which is what makes every listed
	// row - alias or not - directly writable. A same-provider alias writes its
	// target, so the state it reports is the target's: the flag lives there.
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = true\n[providers.anthropic.models.\"house-model\"]\nalias_of = \"claude-opus-4-6\"\n")
	models, err := r.InstanceModels("anthropic")
	if err != nil {
		t.Fatalf("InstanceModels: %v", err)
	}
	byID := map[string]InstanceModel{}
	for _, m := range models {
		byID[m.ID] = m
	}
	alias, ok := byID["house-model"]
	if !ok {
		t.Fatalf("alias row missing from the inventory: %+v", models)
	}
	if !alias.Disabled {
		t.Fatalf("alias row must report its target's disabled state: %+v", alias)
	}
	if !byID["claude-opus-4-6"].Disabled {
		t.Fatalf("target row must stay listed and disabled: %+v", byID["claude-opus-4-6"])
	}
	if _, err := r.Resolve("anthropic/house-model"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Resolve(alias) = %v, want ErrModelDisabled (the state the row reported)", err)
	}
}

func TestSnapshotLive_RoundTripsListings(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "")
	r.ApplyLiveListing("anthropic", LiveListing{Rows: []Model{{ID: "claude-live-new"}, {ID: "embedding-thing"}}})
	snap := r.SnapshotLive()
	listing, ok := snap["anthropic"]
	if !ok || len(listing.Rows) != 1 || listing.Rows[0].ID != "claude-live-new" {
		t.Fatalf("SnapshotLive = %+v, want the single chat id", snap)
	}
	r2 := fixtureLoad(t, nil, "")
	for inst, listing := range snap {
		r2.ApplyLiveListing(inst, listing)
	}
	if got := r2.LiveModels("anthropic"); len(got) != 1 || got[0].ID != "claude-live-new" {
		t.Fatalf("restored live = %+v, want claude-live-new", got)
	}
}

// copilotTestRegistry loads an instance pointed at the Copilot subscription
// with a stored credential, so its listing transport carries the OAuth scheme
// that makes the roster authoritative.
func copilotTestRegistry(t *testing.T, cfg string) *Registry {
	t.Helper()
	state := t.TempDir()
	saveCopilotRecordForTest(t, state, "github-copilot", healthyCopilotRecord("github-copilot"))
	return fixtureLoad(t, nil, cfg, WithStateRoot(state))
}

// TestApplyLiveListingAuthoritativeHidesStaticRows pins the account-owned
// catalog rule: the live roster is the only source of ids, an authoritative
// empty answer leaves a launchable model set empty, and the authority survives
// the snapshot round trip a Reload performs. A non-authoritative ApplyLive
// clears it, which is what every other provider keeps.
func TestApplyLiveListingAuthoritativeHidesStaticRows(t *testing.T) {
	t.Parallel()
	r := copilotTestRegistry(t, "")
	if !r.LiveListingAuthoritative("github-copilot") {
		t.Fatal("a Copilot instance's roster must be authoritative")
	}
	if r.LiveListingAuthoritative("anthropic") {
		t.Fatal("another provider must opt out of authority")
	}
	static, err := r.ModelIDs("github-copilot")
	if err != nil || len(static) == 0 {
		t.Fatalf("fixture precondition: the Copilot catalog carries static rows: %v %v", static, err)
	}
	r.ApplyLiveListing("github-copilot", LiveListing{Rows: []Model{{ID: "live-only"}}, Authoritative: true})
	ids, err := r.ModelIDs("github-copilot")
	if err != nil || len(ids) != 1 || ids[0] != "live-only" {
		t.Fatalf("authoritative ids = %v, %v, want only live-only", ids, err)
	}

	snap := r.SnapshotLive()
	carried, ok := snap["github-copilot"]
	if !ok || !carried.Authoritative || len(carried.Rows) != 1 {
		t.Fatalf("snapshot = %+v, want authoritative live-only", snap)
	}
	r2 := copilotTestRegistry(t, "")
	r2.ApplyLiveListing("github-copilot", carried)
	ids, err = r2.ModelIDs("github-copilot")
	if err != nil || len(ids) != 1 || ids[0] != "live-only" {
		t.Fatalf("carried ids = %v, %v, want only live-only", ids, err)
	}

	r.ApplyLive("github-copilot", []Model{{ID: "other"}})
	if listing, _ := r.LiveListingFor("github-copilot"); listing.Authoritative {
		t.Fatal("ApplyLive must record a non-authoritative listing")
	}
}

// TestLiveListingAuthoritativeFollowsConfiguredListingTransport pins the
// authority rule to the transport that actually fetches the roster, not to a
// default row that may override generation to a separate gateway. Discovery
// for a Copilot account always uses the configured provider transport, so the
// roster it fetched is authoritative even when the default row's own transport
// authenticates differently.
func TestLiveListingAuthoritativeFollowsConfiguredListingTransport(t *testing.T) {
	t.Parallel()
	r := copilotTestRegistry(t, `
[providers.github-copilot]
base = "github-copilot"
default_model = "claude-x"
[providers.github-copilot.models."claude-x"]
auth = "bearer"
base_url = "https://gateway.example.com/v1"
`)
	if !r.LiveListingAuthoritative("github-copilot") {
		t.Fatal("the roster is fetched through the configured Copilot transport; its answer must be authoritative even though the default row routes generation with a separate auth scheme")
	}
	res, err := r.ResolveInstanceListing("github-copilot")
	if err != nil {
		t.Fatalf("ResolveInstanceListing: %v", err)
	}
	if res.Transport.Auth != AuthOAuthGitHubCopilot {
		t.Fatalf("listing transport auth = %q, want the configured Copilot transport %q", res.Transport.Auth, AuthOAuthGitHubCopilot)
	}
}

// gatewayCopilotConfig is one Copilot instance whose default model generates
// through a separate API-key gateway. The provider head keeps the account's
// configured Copilot transport, so the roster and the connection identity
// come from the account while generation leaves through the gateway.
const gatewayCopilotConfig = `
[providers.work]
base = "github-copilot"
api_key_env = ["GATEWAY_KEY"]
default_model = "claude-x"
[providers.work.models."claude-x"]
auth = "bearer"
base_url = "https://gateway.example.com/v1"
`

// TestCopilotConnectionMetadataFollowsConfiguredTransport pins the connection
// half of the boundary: an instance whose default row generates through a
// gateway still authenticates with its Copilot account, reports the account's
// credential and endpoint, and keeps the gateway credential for generation.
func TestCopilotConnectionMetadataFollowsConfiguredTransport(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	saveCopilotRecordForTest(t, state, "work", healthyCopilotRecord("work"))
	r := fixtureLoad(t, map[string]string{"GATEWAY_KEY": "gw-secret"}, gatewayCopilotConfig, WithStateRoot(state))

	gen, err := r.Resolve("work/claude-x")
	if err != nil {
		t.Fatalf("Resolve(work/claude-x): %v", err)
	}
	inst, ok := r.Instance("work")
	if !ok {
		t.Fatal("Instance(work) missing")
	}
	if inst.Auth != AuthOAuthGitHubCopilot {
		t.Fatalf("connection auth = %q, want the configured Copilot transport %q", inst.Auth, AuthOAuthGitHubCopilot)
	}
	if inst.CredentialSource != "oauth" {
		t.Fatalf("connection credential source = %q, want oauth", inst.CredentialSource)
	}
	if inst.BaseURL != "https://api.githubcopilot.com" {
		t.Fatalf("connection base URL = %q, want the Copilot endpoint", inst.BaseURL)
	}
	if inst.Protocol != gen.Protocol {
		t.Fatalf("connection protocol = %q, want the generation protocol %q", inst.Protocol, gen.Protocol)
	}
	if inst.DefaultModel != "claude-x" {
		t.Fatalf("default model = %q, want the generation default claude-x", inst.DefaultModel)
	}
	if gen.Transport.Auth != AuthBearer || gen.Transport.BaseURL != "https://gateway.example.com/v1" {
		t.Fatalf("generation transport = %+v, want the gateway bearer transport", gen.Transport)
	}
	if gen.Credential.Value != "gw-secret" || gen.Credential.Source != "env:GATEWAY_KEY" {
		t.Fatalf("generation credential = %+v, want the gateway key", gen.Credential)
	}
	gate, err := r.ResolveGateCredential("work", "claude-x")
	if err != nil {
		t.Fatalf("ResolveGateCredential(work, claude-x): %v", err)
	}
	if gate.Transport.Auth != AuthBearer || gate.Credential.Source != "env:GATEWAY_KEY" {
		t.Fatalf("generation gate transport/credential = %q/%q, want the gateway bearer credential", gate.Transport.Auth, gate.Credential.Source)
	}

	listing, err := r.ResolveInstanceListing("work")
	if err != nil {
		t.Fatalf("ResolveInstanceListing(work): %v", err)
	}
	if listing.Transport.Auth != AuthOAuthGitHubCopilot || listing.Transport.BaseURL != "https://api.githubcopilot.com" {
		t.Fatalf("listing transport = %+v, want the configured Copilot endpoint", listing.Transport)
	}

	// A gateway-key rotation is not a connection change: the roster still
	// comes from the same account. An account switch is.
	first, ok := r.AuthFingerprint("work")
	if !ok {
		t.Fatal("no connection fingerprint")
	}
	rotated := fixtureLoad(t, map[string]string{"GATEWAY_KEY": "gw-other"}, gatewayCopilotConfig, WithStateRoot(state))
	if next, _ := rotated.AuthFingerprint("work"); next != first {
		t.Fatal("a gateway key rotation moved the connection identity; the roster did not come from it")
	}
	switched := healthyCopilotRecord("work")
	switched.AccountID = "account-2"
	saveCopilotRecordForTest(t, state, "work", switched)
	if next, _ := rotated.AuthFingerprint("work"); next == first {
		t.Fatal("a Copilot account switch kept the connection identity of the old account's roster")
	}
}

// TestCopilotConnectionAuthDecidesAutomaticSelection pins that automatic
// default selection reads the account sign-in, not the gateway credential a
// default row uses for generation.
func TestCopilotConnectionAuthDecidesAutomaticSelection(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"GATEWAY_KEY": "gw-secret"}, gatewayCopilotConfig, WithStateRoot(t.TempDir()))
	if name, _, err := r.DefaultInstance(); err == nil {
		t.Fatalf("DefaultInstance = %q, want no instance: a gateway key is not a Copilot sign-in", name)
	}
	inst, ok := r.Instance("work")
	if !ok {
		t.Fatal("Instance(work) missing")
	}
	if inst.Auth != AuthOAuthGitHubCopilot || inst.CredentialSource != "none" {
		t.Fatalf("connection = auth %q source %q, want the Copilot account with no sign-in", inst.Auth, inst.CredentialSource)
	}
}

// TestCopilotImplicitInstanceUsesTheAccountNotTheGenerationScheme pins the
// implicit half of the same boundary: a curated Copilot instance whose default
// model resolves through a gateway row still lists, and still shows the
// account's credential and endpoint, because its connection is the account.
func TestCopilotImplicitInstanceUsesTheAccountNotTheGenerationScheme(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	saveCopilotRecordForTest(t, state, "github-copilot", healthyCopilotRecord("github-copilot"))
	r := fixtureLoad(t, nil, "[models.\"gpt-5*\"]\nauth = \"bearer\"\nbase_url = \"https://gateway.example.com/v1\"\n", WithStateRoot(state))

	gen, err := r.Resolve("github-copilot/gpt-5.6-sol")
	if err != nil {
		t.Fatalf("Resolve(github-copilot/gpt-5.6-sol): %v", err)
	}
	if gen.Transport.Auth != AuthBearer || gen.Transport.BaseURL != "https://gateway.example.com/v1" {
		t.Fatalf("generation transport = %+v, want the gateway bearer transport", gen.Transport)
	}
	inst, ok := r.Instance("github-copilot")
	if !ok {
		t.Fatal("the signed-in implicit Copilot instance disappeared because its generation row resolves no credential")
	}
	if inst.Auth != AuthOAuthGitHubCopilot || inst.CredentialSource != "oauth" {
		t.Fatalf("connection = auth %q source %q, want the Copilot account", inst.Auth, inst.CredentialSource)
	}
	if inst.BaseURL != "https://api.githubcopilot.com" {
		t.Fatalf("connection base URL = %q, want the Copilot endpoint", inst.BaseURL)
	}
}

// TestCopilotConnectionProtocolFollowsConfiguredHead pins that a Copilot
// instance's listing Protocol follows its configured account head rather than
// its default model's generation protocol, matching connectionTransport and
// ResolveInstancePresence. A model row that routes generation to Responses or
// Messages (via models.dev provider.npm, user config, or the live roster) keeps
// its generation protocol while the instance's connection view stays aligned
// with the pre-sign-in presence resolve.
func TestCopilotConnectionProtocolFollowsConfiguredHead(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	saveCopilotRecordForTest(t, state, "github-copilot", healthyCopilotRecord("github-copilot"))

	assertCopilotProtocol := func(t *testing.T, r *Registry) {
		t.Helper()
		gen, err := r.Resolve("github-copilot/gpt-5.6-sol")
		if err != nil {
			t.Fatalf("Resolve(github-copilot/gpt-5.6-sol): %v", err)
		}
		if gen.Protocol != ProtocolOpenAIResponses {
			t.Fatalf("generation protocol = %q, want %q", gen.Protocol, ProtocolOpenAIResponses)
		}
		presence, err := r.ResolveInstancePresence("github-copilot")
		if err != nil {
			t.Fatalf("ResolveInstancePresence(github-copilot): %v", err)
		}
		inst, ok := r.Instance("github-copilot")
		if !ok {
			t.Fatal("Instance(github-copilot) missing")
		}
		if inst.Protocol != presence.Protocol || inst.Protocol != ProtocolOpenAIChat {
			t.Fatalf("connection protocol = %q (presence = %q), want configured head %q", inst.Protocol, presence.Protocol, ProtocolOpenAIChat)
		}
	}

	t.Run("models.dev per-model protocol override on default model", func(t *testing.T) {
		snapshot := []byte(`{
			"github-copilot": {
				"id": "github-copilot",
				"name": "GitHub Copilot",
				"npm": "@ai-sdk/openai-compatible",
				"api": "https://api.githubcopilot.com",
				"models": {
					"gpt-5.6-sol": {
						"id": "gpt-5.6-sol",
						"name": "GPT-5.6 Sol",
						"modalities": {"input": ["text"], "output": ["text"]},
						"provider": {"npm": "@ai-sdk/openai"}
					}
				}
			}
		}`)
		r := fixtureLoad(t, nil, "", WithSnapshot(snapshot), WithStateRoot(state))
		assertCopilotProtocol(t, r)
	})

	t.Run("live Copilot roster protocol on default model", func(t *testing.T) {
		r := fixtureLoad(t, nil, "", WithStateRoot(state))
		r.ApplyLiveListing("github-copilot", LiveListing{
			Authoritative: true,
			Rows: []Model{{
				ID:       "gpt-5.6-sol",
				Protocol: ProtocolOpenAIResponses,
				Surface:  SurfaceOpenAI,
				Family:   "gpt",
				Caps:     Caps{Tools: new(true)},
			}},
		})
		assertCopilotProtocol(t, r)
	})
}

// liveClaudeRow is the advertised Copilot routing for the one live-proven
// Claude row.
func liveClaudeRow() Model {
	return Model{
		ID: "claude-haiku-5.5", Protocol: ProtocolAnthropic, Surface: SurfaceAnthropic, Family: "claude",
		Transport: &Transport{Endpoint: "/v1/messages", StreamEndpoint: "/v1/messages", CountTokensEndpoint: EndpointUnsupported},
		Caps:      Caps{Tools: new(true), MaxInputTokens: new(200000), MaxOutputTokens: new(32000)},
	}
}

// TestResolveLiveRowCarriesAccountRouting pins that the live layer supplies
// the protocol, endpoints, family, and surface a Copilot id needs: without
// them the row resolves as an unknown OpenAI chat model at the wrong URL.
func TestResolveLiveRowCarriesAccountRouting(t *testing.T) {
	t.Parallel()
	r := copilotTestRegistry(t, "")
	r.ApplyLiveListing("github-copilot", LiveListing{Rows: []Model{liveClaudeRow()}, Authoritative: true})
	res, err := r.Resolve("github-copilot/claude-haiku-5.5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Protocol != ProtocolAnthropic {
		t.Fatalf("protocol = %q, want %q", res.Protocol, ProtocolAnthropic)
	}
	if got, want := res.Transport.BaseURL+res.Transport.Endpoint, "https://api.githubcopilot.com/v1/messages"; got != want {
		t.Fatalf("final URL = %q, want %q", got, want)
	}
	if res.Transport.CountTokensEndpoint != EndpointUnsupported {
		t.Fatalf("count tokens = %q, want unsupported", res.Transport.CountTokensEndpoint)
	}
	if res.Surface != SurfaceAnthropic || res.Model.Family != "claude" {
		t.Fatalf("surface/family = %q/%q", res.Surface, res.Model.Family)
	}
}

// TestResolveAccountRoutingHonorsUserOverride pins the layer order: the
// account's live routing sits above the bundled catalog and below the user's
// own protocol and endpoint.
func TestResolveAccountRoutingHonorsUserOverride(t *testing.T) {
	t.Parallel()
	const cfg = `
[providers.work]
base = "github-copilot"

[providers.work.models."claude-haiku-5.5"]
protocol = "openai-chat"
endpoint = "/custom/chat"
`
	r := copilotTestRegistry(t, cfg)
	r.ApplyLiveListing("work", LiveListing{Rows: []Model{liveClaudeRow()}, Authoritative: true})
	res, err := r.Resolve("work/claude-haiku-5.5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Protocol != ProtocolOpenAIChat {
		t.Fatalf("protocol = %q, want the user's %q", res.Protocol, ProtocolOpenAIChat)
	}
	if res.Transport.Endpoint != "/custom/chat" {
		t.Fatalf("endpoint = %q, want the user's /custom/chat", res.Transport.Endpoint)
	}
}

// TestResolveProtocolOnlyOverrideUsesTheOverrideProtocol pins that a user
// protocol override retargets the transport: the account's Messages endpoints
// may not survive as the wire path of an openai-chat row.
func TestResolveProtocolOnlyOverrideUsesTheOverrideProtocol(t *testing.T) {
	t.Parallel()
	const cfg = `
[providers.work]
base = "github-copilot"

[providers.work.models."claude-haiku-5.5"]
protocol = "openai-chat"
`
	r := copilotTestRegistry(t, cfg)
	r.ApplyLiveListing("work", LiveListing{Rows: []Model{liveClaudeRow()}, Authoritative: true})
	res, err := r.Resolve("work/claude-haiku-5.5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Protocol != ProtocolOpenAIChat {
		t.Fatalf("protocol = %q, want the user's %q", res.Protocol, ProtocolOpenAIChat)
	}
	if res.Transport.Endpoint != "/chat/completions" || res.Transport.StreamEndpoint != "/chat/completions" {
		t.Fatalf("transport = %+v, want the chat endpoints, not the account's Messages path", res.Transport)
	}
	if res.Transport.CountTokensEndpoint != EndpointUnsupported {
		t.Fatalf("count tokens = %q, want unsupported", res.Transport.CountTokensEndpoint)
	}
	if got, want := res.Transport.BaseURL+res.Transport.Endpoint, "https://api.githubcopilot.com/chat/completions"; got != want {
		t.Fatalf("final URL = %q, want %q", got, want)
	}
}

// TestResolveProtocolChangeClearsInheritedEndpoints pins the partial authored
// transport on a row that changes protocols: the previous protocol's endpoint
// paths are cleared before the authored transport merges, so a Chat endpoint
// never streams down the live row's Messages path. A supplied completion
// endpoint survives, and the new protocol's default stream path applies unless
// the same row supplies one.
func TestResolveProtocolChangeClearsInheritedEndpoints(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		row        string
		wantStream string
	}{
		{
			name: "default stream endpoint",
			row: `[providers.work.models."claude-haiku-5.5"]
protocol = "openai-chat"
endpoint = "/chat/completions"
`,
			wantStream: "/chat/completions",
		},
		{
			name: "explicit stream endpoint",
			row: `[providers.work.models."claude-haiku-5.5"]
protocol = "openai-chat"
endpoint = "/chat/completions"
stream_endpoint = "/custom/stream"
`,
			wantStream: "/custom/stream",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := copilotTestRegistry(t, "[providers.work]\nbase = \"github-copilot\"\n\n"+tc.row)
			r.ApplyLiveListing("work", LiveListing{Rows: []Model{liveClaudeRow()}, Authoritative: true})
			res, err := r.Resolve("work/claude-haiku-5.5")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if res.Protocol != ProtocolOpenAIChat {
				t.Fatalf("protocol = %q, want the user's %q", res.Protocol, ProtocolOpenAIChat)
			}
			if res.Transport.Endpoint != "/chat/completions" {
				t.Fatalf("endpoint = %q, want the user's /chat/completions", res.Transport.Endpoint)
			}
			if res.Transport.StreamEndpoint != tc.wantStream {
				t.Fatalf("stream endpoint = %q, want %q", res.Transport.StreamEndpoint, tc.wantStream)
			}
			if res.Transport.CountTokensEndpoint != EndpointUnsupported {
				t.Fatalf("count tokens = %q, want unsupported", res.Transport.CountTokensEndpoint)
			}
		})
	}
}

// TestResolveEndpointOnlyOverrideKeepsAccountTransportFacts pins that an
// endpoint override changes only the endpoint: the account's protocol and the
// transport facts it advertised (stream path, unsupported count tokens) stay.
func TestResolveEndpointOnlyOverrideKeepsAccountTransportFacts(t *testing.T) {
	t.Parallel()
	const cfg = `
[providers.work]
base = "github-copilot"

[providers.work.models."claude-haiku-5.5"]
endpoint = "/custom/chat"
`
	r := copilotTestRegistry(t, cfg)
	r.ApplyLiveListing("work", LiveListing{Rows: []Model{liveClaudeRow()}, Authoritative: true})
	res, err := r.Resolve("work/claude-haiku-5.5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Protocol != ProtocolAnthropic {
		t.Fatalf("protocol = %q, want the account's %q", res.Protocol, ProtocolAnthropic)
	}
	if res.Transport.Endpoint != "/custom/chat" {
		t.Fatalf("endpoint = %q, want the user's /custom/chat", res.Transport.Endpoint)
	}
	if res.Transport.StreamEndpoint != "/v1/messages" {
		t.Fatalf("stream endpoint = %q, want the account's /v1/messages", res.Transport.StreamEndpoint)
	}
	if res.Transport.CountTokensEndpoint != EndpointUnsupported {
		t.Fatalf("count tokens = %q, want the account's unsupported verdict", res.Transport.CountTokensEndpoint)
	}
}

// TestApplyLiveStripsSyntheticAccountCost is Task 4's deferred regression:
// a live row that carries a price must not become a live dollar price on a
// Copilot instance, and no provenance may claim one.
func TestApplyLiveStripsSyntheticAccountCost(t *testing.T) {
	t.Parallel()
	r := copilotTestRegistry(t, "")
	row := liveClaudeRow()
	row.Caps.Cost = &Cost{Input: 5, Output: 25}
	r.ApplyLiveListing("github-copilot", LiveListing{Rows: []Model{row}, Authoritative: true})
	res, err := r.Resolve("github-copilot/claude-haiku-5.5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Caps.Cost != nil || res.Model.Caps.Cost != nil {
		t.Fatalf("cost = %+v/%+v, want absent after the live apply", res.Caps.Cost, res.Model.Caps.Cost)
	}
	if got := res.Provenance["Cost"]; got != "" {
		t.Fatalf("cost provenance = %q, want none", got)
	}
}

func TestMarshalConfig_RoundTripsDisabled(t *testing.T) {
	t.Parallel()
	l := &Layer{Tag: LayerConfig, Providers: map[string]Provider{
		"work": {ID: "work", Base: "openai", Models: map[string]Model{
			"m1": {ID: "m1", Disabled: new(true)},
		}},
	}}
	data, err := MarshalConfig(l)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseConfig(data)
	if err != nil {
		t.Fatalf("ParseConfig of marshaled output: %v\n%s", err, data)
	}
	if !BoolValue(back.Providers["work"].Models["m1"].Disabled) {
		t.Fatalf("disabled lost in round trip:\n%s", data)
	}
}

func TestMarshalConfig_RoundTripsProviderDisabledSparsely(t *testing.T) {
	t.Parallel()
	l := &Layer{Tag: LayerConfig, Providers: map[string]Provider{
		"work":  {ID: "work", Base: "openai", Disabled: new(true)},
		"other": {ID: "other", Base: "openai"},
	}}
	data, err := MarshalConfig(l)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseConfig(data)
	if err != nil {
		t.Fatalf("ParseConfig of marshaled output: %v\n%s", err, data)
	}
	if !BoolValue(back.Providers["work"].Disabled) {
		t.Fatalf("provider disabled lost in round trip:\n%s", data)
	}
	if back.Providers["other"].Disabled != nil {
		t.Fatalf("omitted provider disabled = %v, want nil", back.Providers["other"].Disabled)
	}
}

func TestInstanceDisabledNilRegistryIsUnknown(t *testing.T) {
	t.Parallel()
	var r *Registry
	if disabled, ok := r.InstanceDisabled("openai"); disabled || ok {
		t.Fatalf("InstanceDisabled = %t, %t, want unknown on an unavailable registry", disabled, ok)
	}
}

func TestProviderDisabledShadowKeepsImplicitInstance(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.ollama]\ndisabled = true\n")
	inst, ok := r.Instance("ollama")
	if !ok || !inst.Implicit || !inst.Disabled {
		t.Fatalf("availability shadow = %+v, ok=%v, want an implicit hub-off instance", inst, ok)
	}
}

func TestProviderEnabledSparseShadowWithoutCredentialDoesNotWinDefault(t *testing.T) {
	t.Parallel()
	for _, namedDefault := range []bool{false, true} {
		t.Run(fmt.Sprintf("named_default=%t", namedDefault), func(t *testing.T) {
			t.Parallel()
			config := "[providers.openai]\ndisabled = false\n[providers.ollama]\ndefault_model = \"llama3:8b\"\n"
			if namedDefault {
				config = "default = \"openai\"\n" + config
			}
			r := fixtureLoad(t, nil, config)
			name, _, err := r.DefaultInstance()
			if err != nil || name != "ollama" {
				t.Fatalf("default = %q, %v, want the credentialed keyless sibling", name, err)
			}
			inst, ok := r.Instance("openai")
			if !ok || !inst.Implicit || inst.Disabled {
				t.Fatalf("openai shadow = %+v, ok=%v, want an enabled implicit instance", inst, ok)
			}
			if _, err := r.Resolve("openai/gpt-5.6"); err != nil {
				t.Fatalf("explicit Resolve on the credential-less shadow: %v", err)
			}
		})
	}
}

func TestProviderDisabled_SkipsDiscoveryButResolvesExplicitly(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "default = \"work\"\n[providers.work]\nbase = \"openai\"\napi_key = \"work-key\"\ndefault_model = \"gpt-5.6\"\ndisabled = true\n[providers.other]\nbase = \"openai\"\napi_key = \"other-key\"\ndefault_model = \"gpt-5.6\"\n")
	name, _, err := r.DefaultInstance()
	if err != nil || name != "other" {
		t.Fatalf("default = %q, %v, want the enabled sibling", name, err)
	}
	if got := r.FindModel("gpt-5.6"); !reflect.DeepEqual(got, []Ref{{Instance: "other", Model: "gpt-5.6"}}) {
		t.Fatalf("FindModel = %v, want only the enabled sibling", got)
	}
	if _, err := r.Resolve("work/gpt-5.6"); err != nil {
		t.Fatalf("explicit Resolve on a hub-off instance: %v", err)
	}
	if _, err := r.ResolveInstanceModelFacts("work", "gpt-5.6"); err != nil {
		t.Fatalf("explicit facts resolution on a hub-off instance: %v", err)
	}
	work, ok := r.Instance("work")
	if !ok || !work.Disabled {
		t.Fatalf("work listing = %+v, ok=%v, want disabled", work, ok)
	}
	other, ok := r.Instance("other")
	if !ok || other.Disabled {
		t.Fatalf("other listing = %+v, ok=%v, want enabled", other, ok)
	}
}

func TestInstance_BaseURLIsDefaultIgnoresHostRuleEnvironment(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"OLLAMA_BASE_URL": "http://127.0.0.1:9/v1"}, "")
	inst, ok := r.Instance("ollama")
	if !ok || inst.BaseURL != "http://127.0.0.1:9/v1" {
		t.Fatalf("ollama listing = %+v, ok=%v, want the live custom endpoint", inst, ok)
	}
	if inst.BaseURLIsDefault {
		t.Fatal("live OLLAMA_BASE_URL override must not classify as the canonical default")
	}
}

func TestInstance_BaseURLIsDefault(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		env    map[string]string
		config string
		want   bool
	}{
		{name: "implicit default", env: map[string]string{"OPENAI_API_KEY": "k"}, want: true},
		{name: "copied default with trailing slash", config: "[providers.openai]\napi_key = \"k\"\nbase_url = \"https://api.openai.com/v1/\"\n", want: true},
		{name: "custom endpoint", config: "[providers.openai]\napi_key = \"k\"\nbase_url = \"http://127.0.0.1:9/v1\"\n"},
		{name: "environment redirect", env: map[string]string{"OPENAI_API_KEY": "k", "OPENAI_BASE_URL": "http://127.0.0.1:9/v1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fixtureLoad(t, tt.env, tt.config)
			inst, ok := r.Instance("openai")
			if !ok {
				t.Fatal("openai instance missing")
			}
			if inst.BaseURLIsDefault != tt.want {
				t.Fatalf("BaseURLIsDefault = %v, want %v; BaseURL = %q", inst.BaseURLIsDefault, tt.want, inst.BaseURL)
			}
		})
	}
}
