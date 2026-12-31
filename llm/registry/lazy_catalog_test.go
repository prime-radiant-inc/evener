package registry

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
)

func TestLazyCatalog_MaterializesOnlyAccessedProviders(t *testing.T) {
	t.Parallel()
	snap, err := getEmbeddedRaw()
	if err != nil {
		t.Fatalf("getEmbeddedRaw: %v", err)
	}
	heads, err := scanModelsDevHeads(snap.data)
	if err != nil {
		t.Fatalf("scanModelsDevHeads: %v", err)
	}
	ov, err := loadEmbeddedOverlay()
	if err != nil {
		t.Fatalf("loadEmbeddedOverlay: %v", err)
	}
	isolated, err := mergeCuratedLazy(heads, ov)
	if err != nil {
		t.Fatalf("mergeCuratedLazy: %v", err)
	}
	for id, rec := range isolated.curated {
		if rec.lazy == nil {
			t.Fatalf("curated %s missing lazy state", id)
		}
		if rec.lazy.parsedRows != nil || rec.lazy.rows != nil {
			t.Fatalf("curated %s materialized during mergeCuratedLazy", id)
		}
	}

	copied := &Registry{
		presets:      isolated.presets,
		defaultOrder: isolated.defaultOrder,
		topGlobs:     isolated.topGlobs,
		curated:      make(map[string]*record, len(isolated.curated)),
		explicit:     map[string]*record{},
		env:          mapEnv(map[string]string{"ANTHROPIC_API_KEY": "sk-test"}),
		catalogTag:   LayerSnapshot,
	}
	for id, rec := range isolated.curated {
		own := *rec
		copied.curated[id] = &own
		copied.computeHidden(&own)
	}
	copied.computeInstances()
	if err := copied.validateDefault(); err != nil {
		t.Fatalf("validateDefault: %v", err)
	}
	res, err := copied.Resolve("anthropic/claude-opus-4-6")
	if err != nil {
		t.Fatalf("Resolve(anthropic): %v", err)
	}
	if res.ProviderID != "anthropic" || res.ModelID != "claude-opus-4-6" {
		t.Fatalf("resolved = %s/%s, want anthropic/claude-opus-4-6", res.ProviderID, res.ModelID)
	}

	var materialized []string
	for _, id := range sortedKeys(copied.curated) {
		rec := copied.curated[id]
		if rec.lazy.parsedRows != nil {
			materialized = append(materialized, id)
		} else if id == "anthropic" {
			t.Fatal("anthropic remained unmaterialized after Resolve")
		}
	}
	if limit := len(copied.curated) / 10; len(materialized) >= limit {
		t.Fatalf("materialized %d of %d providers (%v) after resolving anthropic, want < %d", len(materialized), len(copied.curated), materialized, limit)
	}
	for _, untouched := range []string{"openrouter", "nano-gpt", "google", "mistral", "togetherai", "xai", "deepseek"} {
		rec := copied.curated[untouched]
		if rec == nil || rec.lazy == nil {
			t.Fatalf("missing lazy record for %s", untouched)
		}
		if rec.lazy.parsedRows != nil || rec.lazy.rows != nil {
			t.Fatalf("%s materialized unexpectedly when only anthropic was resolved", untouched)
		}
	}

	ids, err := copied.CatalogModelIDs("openrouter")
	if err != nil {
		t.Fatalf("CatalogModelIDs(openrouter): %v", err)
	}
	if len(ids) == 0 {
		t.Fatal("CatalogModelIDs(openrouter) returned no models")
	}
	if copied.curated["openrouter"].lazy.rows == nil {
		t.Fatal("openrouter did not materialize after CatalogModelIDs")
	}
}

func TestLazyCatalog_EmbeddedCuratedValidatesAndMatchesEager(t *testing.T) {
	t.Parallel()
	raw, _, err := EmbeddedSnapshot()
	if err != nil {
		t.Fatalf("EmbeddedSnapshot: %v", err)
	}
	upstream, err := FromModelsDev(raw)
	if err != nil {
		t.Fatalf("FromModelsDev: %v", err)
	}
	ov, err := loadEmbeddedOverlay()
	if err != nil {
		t.Fatalf("loadEmbeddedOverlay: %v", err)
	}
	eager, err := mergeCurated(upstream, LayerSnapshot, ov)
	if err != nil {
		t.Fatalf("mergeCurated: %v", err)
	}

	heads, err := scanModelsDevHeads(raw)
	if err != nil {
		t.Fatalf("scanModelsDevHeads: %v", err)
	}
	lazy, err := mergeCuratedLazy(heads, ov)
	if err != nil {
		t.Fatalf("mergeCuratedLazy: %v", err)
	}
	lazy.env = mapEnv(nil)

	if got, want := sortedKeys(lazy.curated), sortedKeys(eager.curated); !slices.Equal(got, want) {
		t.Fatalf("curated keys mismatch: got %d, want %d", len(got), len(want))
	}

	var lazyWarnings []string
	for _, id := range sortedKeys(eager.curated) {
		lrec := lazy.curated[id]
		erec := eager.curated[id]
		lrows, llayers := lrec.modelState()
		if lrec.lazy.parseErr != nil {
			t.Fatalf("curated %s parse error: %v", id, lrec.lazy.parseErr)
		}
		if lrec.lazy.validateErr != nil {
			t.Fatalf("curated %s validate error: %v", id, lrec.lazy.validateErr)
		}
		lazyWarnings = append(lazyWarnings, lrec.lazy.warnings...)
		if !reflect.DeepEqual(lrec.head, erec.head) {
			t.Fatalf("curated %s head mismatch:\n got %#v\nwant %#v", id, lrec.head, erec.head)
		}
		if !reflect.DeepEqual(lrows, erec.rows) {
			t.Fatalf("curated %s rows mismatch (got %d, want %d)", id, len(lrows), len(erec.rows))
		}
		if !reflect.DeepEqual(llayers, erec.layers) {
			t.Fatalf("curated %s layers mismatch", id)
		}
		// computeInstances pre-checks rec.head.Transport before calling
		// connectionTransport on lazy curated implicit records; verify the
		// default row preserves Auth and AuthHeader.
		if BoolValue(lrec.head.Implicit) && lrec.head.Transport.Auth != AuthOAuthGitHubCopilot {
			if res, ok := lazy.resolveDefaultRow(lrec, resolveTransport); ok {
				if res.Transport.Auth != lrec.head.Transport.Auth {
					t.Fatalf("curated implicit %s default row auth %q != head auth %q", id, res.Transport.Auth, lrec.head.Transport.Auth)
				}
				if res.Transport.AuthHeader != lrec.head.Transport.AuthHeader {
					t.Fatalf("curated implicit %s default row auth header %q != head auth header %q", id, res.Transport.AuthHeader, lrec.head.Transport.AuthHeader)
				}
			}
		}
	}
	slices.Sort(lazyWarnings)
	eagerWarnings := slices.Clone(eager.warnings)
	slices.Sort(eagerWarnings)
	if !slices.Equal(lazyWarnings, eagerWarnings) {
		t.Fatalf("warnings mismatch:\n got %v\nwant %v", lazyWarnings, eagerWarnings)
	}
}

func TestLazyCatalog_ResolveInstanceMatchesEager(t *testing.T) {
	t.Parallel()
	raw, _, err := EmbeddedSnapshot()
	if err != nil {
		t.Fatalf("EmbeddedSnapshot: %v", err)
	}
	env := mapEnv(map[string]string{
		"OPENAI_API_KEY":    "sk-openai",
		"ANTHROPIC_API_KEY": "sk-anthropic",
	})
	lazy, err := Load(
		WithOffline(true),
		WithoutCache(),
		WithNoUserLayer(),
		WithStateRoot(t.TempDir()),
		WithEnv(env),
	)
	if err != nil {
		t.Fatalf("lazy Load: %v", err)
	}
	eager, err := Load(
		WithSnapshot(raw),
		WithOverlay(EmbeddedOverlay()),
		WithOffline(true),
		WithoutCache(),
		WithNoUserLayer(),
		WithStateRoot(t.TempDir()),
		WithEnv(env),
	)
	if err != nil {
		t.Fatalf("eager Load: %v", err)
	}
	for _, name := range []string{"openai", "anthropic"} {
		for _, tc := range []struct {
			label string
			fn    func(*Registry, string) (Resolved, error)
		}{
			{"ResolveInstance", (*Registry).ResolveInstance},
			{"ResolveInstancePresence", (*Registry).ResolveInstancePresence},
		} {
			got, err := tc.fn(lazy, name)
			if err != nil {
				t.Fatalf("lazy %s(%s): %v", tc.label, name, err)
			}
			want, err := tc.fn(eager, name)
			if err != nil {
				t.Fatalf("eager %s(%s): %v", tc.label, name, err)
			}
			if !reflect.DeepEqual(got.Caps, want.Caps) {
				t.Fatalf("%s(%s) caps mismatch:\n got %#v\nwant %#v", tc.label, name, got.Caps, want.Caps)
			}
			if !reflect.DeepEqual(got.Provenance, want.Provenance) {
				t.Fatalf("%s(%s) provenance mismatch:\n got %#v\nwant %#v", tc.label, name, got.Provenance, want.Provenance)
			}
		}
	}
}

func TestLazyCatalog_WarningsAndTargetParseError(t *testing.T) {
	t.Parallel()
	snap, err := getEmbeddedRaw()
	if err != nil {
		t.Fatalf("getEmbeddedRaw: %v", err)
	}
	heads, err := scanModelsDevHeads(snap.data)
	if err != nil {
		t.Fatalf("scanModelsDevHeads: %v", err)
	}
	ov, err := loadEmbeddedOverlay()
	if err != nil {
		t.Fatalf("loadEmbeddedOverlay: %v", err)
	}
	shared, err := mergeCuratedLazy(heads, ov)
	if err != nil {
		t.Fatalf("mergeCuratedLazy: %v", err)
	}

	// Simulate a target provider parse failure before validating an aliaser.
	// The alias row must stay visible (not degraded to dangling/hidden) and
	// both lazy warnings and validateErr must surface in Registry.Warnings()
	// without duplication.
	target := shared.curated["azure"]
	if target == nil || target.lazy == nil {
		t.Fatal("missing lazy azure record")
	}
	targetErr := errors.New("synthetic target parse failure")
	target.lazy.parseOnce.Do(func() {
		target.lazy.parseErr = targetErr
	})
	anth := shared.curated["anthropic"]
	if anth == nil || anth.lazy == nil {
		t.Fatal("missing lazy anthropic record")
	}
	rows, _ := anth.modelState()
	if anth.lazy.validateErr == nil || !errors.Is(anth.lazy.validateErr, targetErr) {
		t.Fatalf("validateErr = %v, want wrapping %v", anth.lazy.validateErr, targetErr)
	}
	if rows["claude-mythos-5"].Hidden {
		t.Fatal("cross-provider alias was hidden when target failed to parse")
	}
	if len(anth.lazy.warnings) != 0 {
		t.Fatalf("unexpected dangling warnings when target failed to parse: %v", anth.lazy.warnings)
	}

	const dup = "shared-warning"
	anth.lazy.warnings = []string{dup}
	shared.warnings = []string{dup}
	gotWarnings := shared.Warnings()
	count := 0
	for _, w := range gotWarnings {
		if w == dup {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("duplicate warning count = %d, want 1 (%v)", count, gotWarnings)
	}
	if !slices.Contains(gotWarnings, anth.lazy.validateErr.Error()) {
		t.Fatalf("Warnings() missing validateErr %q (%v)", anth.lazy.validateErr.Error(), gotWarnings)
	}

	// An explicit instance basing a lazy curated provider with a parse error
	// must fail cleanly instead of silently inheriting empty models.
	if _, err := shared.instanceRecord(Provider{ID: "myazure", Base: "azure"}); err == nil || !errors.Is(err, targetErr) {
		t.Fatalf("instanceRecord(base=azure) error = %v, want wrapping %v", err, targetErr)
	}

	// A dangling alias encountered before a two-hop alias error must preserve
	// the prior warning without publishing partially mutated rows.
	partial := &record{
		name:       "partial",
		providerID: "partial",
		curated:    true,
		head:       Provider{ID: "partial", Protocol: ProtocolOpenAIChat},
		lazy: &lazyModels{
			registry:     shared,
			id:           "partial",
			headProtocol: ProtocolOpenAIChat,
		},
	}
	partial.lazy.parseOnce.Do(func() {
		partial.lazy.parsedRows = map[string]mergedRow{
			"a-dangling": {ID: "a-dangling", AliasOf: "missing"},
			"base":       {ID: "base"},
			"m-hop":      {ID: "m-hop", AliasOf: "base"},
			"z-two-hop":  {ID: "z-two-hop", AliasOf: "m-hop"},
		}
	})
	partialRows, _ := partial.modelState()
	if partial.lazy.validateErr == nil {
		t.Fatal("expected validateErr for two-hop alias")
	}
	if len(partial.lazy.warnings) != 1 {
		t.Fatalf("warnings = %v, want prior dangling-alias warning preserved", partial.lazy.warnings)
	}
	if partialRows["a-dangling"].Hidden {
		t.Fatal("lazyModels.validate published partially mutated hidden row alongside validateErr")
	}
}

func TestLazyCatalog_TemplateVarsEnvDoesNotMaterialize(t *testing.T) {
	t.Parallel()
	raw, _, err := EmbeddedSnapshot()
	if err != nil {
		t.Fatalf("EmbeddedSnapshot: %v", err)
	}
	upstream, err := FromModelsDev(raw)
	if err != nil {
		t.Fatalf("FromModelsDev: %v", err)
	}
	ov, err := loadEmbeddedOverlay()
	if err != nil {
		t.Fatalf("loadEmbeddedOverlay: %v", err)
	}
	eager, err := mergeCurated(upstream, LayerSnapshot, ov)
	if err != nil {
		t.Fatalf("mergeCurated: %v", err)
	}
	heads, err := scanModelsDevHeads(raw)
	if err != nil {
		t.Fatalf("scanModelsDevHeads: %v", err)
	}
	lazy, err := mergeCuratedLazy(heads, ov)
	if err != nil {
		t.Fatalf("mergeCuratedLazy: %v", err)
	}

	for _, id := range lazy.ProviderIDs() {
		head, ok := lazy.ProviderHead(id)
		if !ok {
			t.Fatalf("ProviderHead(%s) missing", id)
		}
		if head.Models != nil {
			t.Fatalf("ProviderHead(%s) populated Models", id)
		}
		got := lazy.TemplateVarsEnv(id)
		want := eager.TemplateVarsEnv(id)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("TemplateVarsEnv(%s) mismatch:\n got %#v\nwant %#v", id, got, want)
		}
		rec := lazy.curated[id]
		if rec.lazy.parsedRows != nil || rec.lazy.rows != nil {
			t.Fatalf("ProviderHead + TemplateVarsEnv materialized %s", id)
		}
	}

	// Ensure user top-level globs with Transport vars are also honored without
	// materializing lazy models.
	lazy.topGlobs[LayerConfig] = map[string]Model{
		"*claude-opus*": {
			Transport: &Transport{
				BaseURL: "https://{CUSTOM_HOST}/v1",
				VarsEnv: map[string]string{"CUSTOM_HOST": "MY_CUSTOM_HOST"},
			},
		},
		// Auth-only glob contributes no template vars and must stay on the
		// cached fast path without decoding models.
		"*": {
			Transport: &Transport{Auth: AuthNone},
		},
	}
	eager.topGlobs[LayerConfig] = lazy.topGlobs[LayerConfig]
	got := lazy.TemplateVarsEnv("anthropic")
	want := eager.TemplateVarsEnv("anthropic")
	if !reflect.DeepEqual(got, want) || got["CUSTOM_HOST"] != "MY_CUSTOM_HOST" {
		t.Fatalf("TemplateVarsEnv(anthropic) with config topGlob = %#v, want %#v", got, want)
	}
	if lazy.curated["anthropic"].lazy.parsedRows != nil || lazy.curated["anthropic"].lazy.rows != nil {
		t.Fatal("TemplateVarsEnv with config topGlob materialized anthropic")
	}

	// Row VarsEnv must win over top-level glob VarsEnv identically before and
	// after materialization (google-vertex rows map GOOGLE_VERTEX_ENDPOINT).
	vertexGlob := map[string]Model{
		"*": {
			Transport: &Transport{
				BaseURL: "https://{GOOGLE_VERTEX_ENDPOINT}/v1",
				VarsEnv: map[string]string{"GOOGLE_VERTEX_ENDPOINT": "GLOB_OVERRIDE_ENDPOINT"},
			},
		},
	}
	lazy.topGlobs[LayerConfig] = vertexGlob
	eager.topGlobs[LayerConfig] = vertexGlob
	gotVertex := lazy.TemplateVarsEnv("google-vertex")
	wantVertex := eager.TemplateVarsEnv("google-vertex")
	if !reflect.DeepEqual(gotVertex, wantVertex) {
		t.Fatalf("TemplateVarsEnv(google-vertex) lazy/eager mismatch:\n got %#v\nwant %#v", gotVertex, wantVertex)
	}
	if gotVertex["GOOGLE_VERTEX_ENDPOINT"] != "GOOGLE_VERTEX_ENDPOINT" {
		t.Fatalf("TemplateVarsEnv(google-vertex) row mapping lost to glob: %#v", gotVertex)
	}
	if lazy.curated["google-vertex"].lazy.parsedRows != nil || lazy.curated["google-vertex"].lazy.rows != nil {
		t.Fatal("TemplateVarsEnv(google-vertex) with transport topGlob materialized google-vertex")
	}

	// Auth-only top-level glob alone takes the cached fast path and leaves
	// models unmaterialized.
	authOnly := map[string]Model{
		"*": {Transport: &Transport{Auth: AuthNone}},
	}
	lazy.topGlobs[LayerConfig] = authOnly
	eager.topGlobs[LayerConfig] = authOnly
	gotAuth := lazy.TemplateVarsEnv("openrouter")
	wantAuth := eager.TemplateVarsEnv("openrouter")
	if !reflect.DeepEqual(gotAuth, wantAuth) {
		t.Fatalf("TemplateVarsEnv(openrouter) auth-only glob mismatch:\n got %#v\nwant %#v", gotAuth, wantAuth)
	}
	if lazy.curated["openrouter"].lazy.parsedRows != nil || lazy.curated["openrouter"].lazy.rows != nil {
		t.Fatal("TemplateVarsEnv(openrouter) with auth-only topGlob materialized openrouter")
	}
}

func TestComputeInstances_TopGlobCopilotOverrideKeepsConfiguredDefault(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "providers.toml")
	cfg := "default = \"openai\"\n[models.\"gpt-5*\"]\nauth = \"oauth-github-copilot\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	r, err := Load(
		WithOffline(true),
		WithoutCache(),
		WithConfigPath(cfgPath),
		WithStateRoot(t.TempDir()),
		WithEnv(mapEnv(nil)),
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	inst, ok := r.Instance("openai")
	if !ok {
		t.Fatal("expected configured default openai to remain present when a top-level glob routes its default model to oauth-github-copilot")
	}
	if inst.Auth != AuthOAuthGitHubCopilot {
		t.Fatalf("openai inst.Auth = %q, want %q", inst.Auth, AuthOAuthGitHubCopilot)
	}
	if r.instances["openai"].autoSelectable {
		t.Fatal("expected unsigned-in copilot-routed default not to be auto-selectable")
	}
	gotDefault, _, err := r.DefaultInstance()
	if err != nil {
		t.Fatalf("DefaultInstance: %v", err)
	}
	if gotDefault != "openai" {
		t.Fatalf("DefaultInstance = %q, want openai", gotDefault)
	}
}

func TestLazyCatalog_ResolveInstancePresenceDoesNotMaterialize(t *testing.T) {
	t.Parallel()
	snap, err := getEmbeddedRaw()
	if err != nil {
		t.Fatalf("getEmbeddedRaw: %v", err)
	}
	heads, err := scanModelsDevHeads(snap.data)
	if err != nil {
		t.Fatalf("scanModelsDevHeads: %v", err)
	}
	ov, err := loadEmbeddedOverlay()
	if err != nil {
		t.Fatalf("loadEmbeddedOverlay: %v", err)
	}
	shared, err := mergeCuratedLazy(heads, ov)
	if err != nil {
		t.Fatalf("mergeCuratedLazy: %v", err)
	}
	shared.env = mapEnv(nil)
	for _, id := range []string{"openrouter", "openai-codex", "openai", "anthropic"} {
		if _, err := shared.ResolveInstance(id); err != nil {
			t.Fatalf("ResolveInstance(%s): %v", id, err)
		}
		if _, err := shared.ResolveInstancePresence(id); err != nil {
			t.Fatalf("ResolveInstancePresence(%s): %v", id, err)
		}
		rec := shared.curated[id]
		if rec.lazy.parsedRows != nil || rec.lazy.rows != nil {
			t.Fatalf("ResolveInstance / ResolveInstancePresence materialized %s", id)
		}
	}
}

func TestComputeInstances_TopGlobDoesNotMaterializeUnmatchedProviders(t *testing.T) {
	t.Parallel()
	snap, err := getEmbeddedRaw()
	if err != nil {
		t.Fatalf("getEmbeddedRaw: %v", err)
	}
	heads, err := scanModelsDevHeads(snap.data)
	if err != nil {
		t.Fatalf("scanModelsDevHeads: %v", err)
	}
	ov, err := loadEmbeddedOverlay()
	if err != nil {
		t.Fatalf("loadEmbeddedOverlay: %v", err)
	}
	shared, err := mergeCuratedLazy(heads, ov)
	if err != nil {
		t.Fatalf("mergeCuratedLazy: %v", err)
	}
	r := &Registry{
		presets:      shared.presets,
		defaultOrder: shared.defaultOrder,
		topGlobs: map[string]map[string]Model{
			LayerOverlay: shared.topGlobs[LayerOverlay],
			LayerConfig: {
				"gpt-5*": {Transport: &Transport{Auth: AuthNone}},
			},
		},
		curated:    make(map[string]*record, len(shared.curated)),
		explicit:   map[string]*record{},
		env:        mapEnv(nil),
		catalogTag: LayerSnapshot,
	}
	for id, rec := range shared.curated {
		own := *rec
		r.curated[id] = &own
		r.computeHidden(&own)
	}
	r.computeInstances()

	if _, ok := r.Instance("openrouter"); ok {
		t.Fatal("openrouter should be excluded from Instances() without credentials")
	}
	if rec := r.curated["openrouter"]; rec.lazy.parsedRows != nil || rec.lazy.rows != nil {
		t.Fatal("computeInstances materialized openrouter when a narrow top-level glob cannot match its default model")
	}
	openai, ok := r.Instance("openai")
	if !ok {
		t.Fatal("expected openai to be included when top-level glob routes its default model to auth = none")
	}
	if openai.Auth != AuthNone {
		t.Fatalf("openai.Auth = %q, want %q", openai.Auth, AuthNone)
	}
}

func TestLazyCatalog_ConcurrentMaterialization(t *testing.T) {
	t.Parallel()
	snap, err := getEmbeddedRaw()
	if err != nil {
		t.Fatalf("getEmbeddedRaw: %v", err)
	}
	heads, err := scanModelsDevHeads(snap.data)
	if err != nil {
		t.Fatalf("scanModelsDevHeads: %v", err)
	}
	ov, err := loadEmbeddedOverlay()
	if err != nil {
		t.Fatalf("loadEmbeddedOverlay: %v", err)
	}
	shared, err := mergeCuratedLazy(heads, ov)
	if err != nil {
		t.Fatalf("mergeCuratedLazy: %v", err)
	}

	targets := []struct {
		provider string
		model    string
	}{
		{"anthropic", "claude-opus-4-6"},
		{"anthropic", "claude-mythos-5"},
		{"openai", "gpt-5.6"},
		{"openai-codex", "gpt-5.6"},
		{"amazon-bedrock", "anthropic.claude-opus-5"},
		{"google", "gemini-2.5-pro"},
		{"openrouter", "anthropic/claude-opus-5"},
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(targets)*4)
	for range 4 {
		for _, target := range targets {
			wg.Go(func() {
				r := &Registry{
					presets:      shared.presets,
					defaultOrder: shared.defaultOrder,
					topGlobs:     shared.topGlobs,
					curated:      make(map[string]*record, len(shared.curated)),
					explicit:     map[string]*record{},
					env:          mapEnv(nil),
					catalogTag:   LayerSnapshot,
				}
				for id, rec := range shared.curated {
					own := *rec
					r.curated[id] = &own
				}
				if _, err := r.ResolveCatalog(target.provider, target.model); err != nil {
					errs <- err
				}
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestScanModelsDevHeads_MatchesFromModelsDevAndRejectsMalformed(t *testing.T) {
	t.Parallel()
	checkParity := func(t *testing.T, raw []byte) {
		t.Helper()
		want, err := FromModelsDev(raw)
		if err != nil {
			t.Fatalf("FromModelsDev: %v", err)
		}
		heads, err := scanModelsDevHeads(raw)
		if err != nil {
			t.Fatalf("scanModelsDevHeads: %v", err)
		}
		got := make([]Provider, 0, len(heads))
		for _, h := range heads {
			models, err := parseProviderModels(raw, h.modelsSpans, h.id)
			if err != nil {
				t.Fatalf("parseProviderModels(%s): %v", h.id, err)
			}
			p := h.head
			p.Models = models
			got = append(got, p)
		}
		slices.SortFunc(got, func(a, b Provider) int {
			return cmp.Compare(a.ID, b.ID)
		})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("scanModelsDevHeads + parseProviderModels mismatch:\n got %#v\nwant %#v", got, want)
		}
	}

	raw, _, err := EmbeddedSnapshot()
	if err != nil {
		t.Fatalf("EmbeddedSnapshot: %v", err)
	}
	checkParity(t, raw)

	// Duplicate provider keys replace the prior entry, and duplicate "models"
	// keys within one provider object match FromModelsDev's decode behavior.
	dupJSON := []byte(`{
		"dup": {
			"id": "dup",
			"name": "First",
			"npm": "@ai-sdk/openai",
			"models": {"m1": {"id": "m1", "modalities": {"output": ["text"]}}}
		},
		"dup": {
			"doc": "https://example.invalid",
			"models": {"m2": {"id": "m2", "modalities": {"output": ["text"]}}},
			"models": {"m3": {"id": "m3", "modalities": {"output": ["text"]}}}
		}
	}`)
	checkParity(t, dupJSON)

	malformed := []string{
		"",
		"[]",
		"{}",
		`{} trailing`,
		`{"a": 123}`,
		`{"a" {}}`,
		`{"a": {"models": {"x": "unterminated`,
		`{"a": {"name": "ok"}`,
	}
	for _, input := range malformed {
		if _, err := scanModelsDevHeads([]byte(input)); err == nil {
			t.Errorf("scanModelsDevHeads(%q) succeeded, want error", input)
		}
	}
}
