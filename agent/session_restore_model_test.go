package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// A restored meta.json is untrusted input: a pre-normalization file may carry
// a mixed-case level or disable alias (canonicalized), and a corrupted or
// retired level falls back to unset — resuming with the default beats
// bricking the session or letting garbage reach a provider. A level the
// restored model itself advertises is none of those: the provider takes what
// its own ladder lists, so it survives the sanitize.
func TestRestoreSession_SanitizesReasoningEffort(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		persisted  string
		levels     []string // when set, the restored model advertises exactly these levels
		wantEffort string   // "" means no reasoning control reaches the request
	}{
		// A disable alias canonicalizes to the off level; a level survives
		// its casing; garbage is dropped and the session takes the default
		// every unconfigured session gets (medium, on gpt-5.2's ladder).
		{name: "disable alias canonicalizes to the off level", persisted: "OFF", wantEffort: "none"},
		{name: "mixed-case level canonicalizes", persisted: "High", wantEffort: "high"},
		{name: "garbage falls back to the default", persisted: "ultra", wantEffort: "medium"},
		// A provider-only level survives when the restored model's ladder
		// lists it (gpt-6.3-astra's "persistent"), and still falls back on a
		// model that does not.
		{name: "a level the restored model advertises survives", persisted: "persistent", levels: []string{"persistent", "low", "medium", "high"}, wantEffort: "persistent"},
		{name: "a provider-only level on a model without it falls back", persisted: "persistent", wantEffort: "medium"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := llm.NewClient()
			f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
			c.Register(f)

			meta := schema.SessionMeta{
				// Unpersisted sessions of one process share a state root, and each
				// removes its own work dir when it closes.
				ID:        identifier.MustNewSessionID(),
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    schema.ConfigSnapshot{ReasoningEffort: tc.persisted},
			}
			profile := NewOpenAIProfile("gpt-5.2")
			if tc.levels != nil {
				profile = withEffortLevels(profile, tc.levels...)
			}
			sess, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, profile), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer sess.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			reqs := f.Requests()
			if len(reqs) == 0 {
				t.Fatal("no requests recorded")
			}
			got := ""
			if reqs[0].ReasoningEffort != nil {
				got = *reqs[0].ReasoningEffort
			}
			if got != tc.wantEffort {
				t.Fatalf("ReasoningEffort = %q, want %q", got, tc.wantEffort)
			}
		})
	}
}

// The saved effort is judged against the restored model's ladder as the
// launcher's live listing resolved it, so a level only that listing
// advertises survives a restart instead of being cleared.
func TestRestoreSession_KeepsEffortTheLiveListingAdvertises(t *testing.T) {
	t.Parallel()
	const protocolID = "test-proto-agent-restore-live-effort-ladder"
	stagedCodexProtocol(protocolID)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-plan": {Base: "openai-codex", Protocol: protocolID},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "codex-plan" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	profile, err := provider.Resolve(r, "codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	// The launcher's listing applied a ladder the catalog row lacks.
	r.ApplyLive("codex-plan", []registry.Model{{ID: "gpt-6-astra", Caps: registry.Caps{EffortValues: []string{"persistent", "low", "medium", "high"}}}})
	res, err := r.Resolve("codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("resolve row: %v", err)
	}
	meta := schema.SessionMeta{
		ID:        identifier.MustNewSessionID(),
		ProfileID: "codex-plan",
		Model:     "gpt-reserve",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "persistent"},
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StartupModelListing: &StartupModelListing{
			Instance: "codex-plan",
			Listing:  llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{res}},
		},
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()
	if got := sess.ReasoningEffort(); got != "persistent" {
		t.Fatalf("restored reasoning effort = %q, want the level the live listing advertises", got)
	}
}

// A saved level only the live listing advertises outlives a failed listing
// lookup: the catalog row that stands in cannot rule it out, so the choice is
// kept for the next healthy start (requests run at the model's default
// meanwhile) instead of being cleared and persisted for good.
func TestRestoreSession_KeepsAnUnverifiedEffortWhenTheListingLookupFails(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-plan": {Base: "openai-codex"},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		adapter := &fakeAdapter{name: inst.Name}
		if inst.Name == "codex-plan" {
			// The instance's listing lookup fails transiently, so restore
			// continues on the catalog row, which cannot judge the saved level.
			adapter.liveModels = func(context.Context) ([]registry.Model, error) {
				return nil, errors.New("listing unavailable")
			}
		}
		client.Register(adapter)
	}
	profile, err := provider.Resolve(r, "codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	meta := schema.SessionMeta{
		ID:        identifier.MustNewSessionID(),
		ProfileID: "codex-plan",
		Model:     "gpt-6-astra",
		Config:    schema.ConfigSnapshot{ReasoningEffort: "persistent"},
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()
	if got := sess.ReasoningEffort(); got != "persistent" {
		t.Fatalf("restored reasoning effort = %q, want the saved level kept for the next healthy listing", got)
	}
}

// TestRestoreSessionWithModelChange_RevalidatesFallbacksPerEntry pins the
// resume-with-a-different-model fallback contract: the saved list was
// validated against a model the session no longer runs, so the same
// per-entry revalidation a mid-session switch applies runs before the
// all-or-nothing startup check — compatible entries stay, incompatible ones
// drop, and a valid pick no longer strands the session. An ordinary resume
// (the persisted model unchanged) keeps the strict all-or-nothing validation.
func TestRestoreSessionWithModelChange_RevalidatesFallbacksPerEntry(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()

	changed := schema.SessionMeta{
		ID:        "01RESTOREMODELFB0000001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			ModelFallbacks: []string{"openai/gpt-4o-mini", "anthropic/claude-haiku-test"},
		},
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, newAnthropicProfile("claude-pick")), execenv.NewLocalExecutionEnvironment(t.TempDir()), changed, RestoreSessionConfig{})
	if err != nil {
		t.Fatalf("restore with an explicit model change: %v", err)
	}
	defer restored.Close()
	if got := restored.cfg.ModelFallbacks; len(got) != 1 || got[0] != "anthropic/claude-haiku-test" {
		t.Fatalf("restored model_fallbacks = %v, want only the compatible anthropic/claude-haiku-test", got)
	}
	if got := restored.lastDroppedModelFallbacks; len(got) != 1 || got[0] != "openai/gpt-4o-mini" {
		t.Fatalf("dropped fallbacks = %v, want the incompatible openai/gpt-4o-mini surfaced in the session diagnostics", got)
	}

	ordinary := schema.SessionMeta{
		ID:        "01RESTOREMODELFB0000002",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			ModelFallbacks: []string{"anthropic/claude-haiku-test"},
		},
	}
	if _, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), ordinary, RestoreSessionConfig{}); err == nil {
		t.Fatal("ordinary restore accepted a cross-surface fallback, want the strict all-or-nothing validation")
	}
}

// TestRestoreWithModelChangeRefusesUnlistedPick pins that an explicit pick on
// a resume faces the same live-listing membership judgment the live setter
// applies: a model that resolves in the catalog but is absent from the
// instance's usable live listing must refuse the restore before the session
// starts. The hub's launch preflight cannot catch this shape — judging a
// command-backed credential's live listing would run the credential command
// in the hub process — so the restore is the refusal point.
func TestRestoreWithModelChangeRefusesUnlistedPick(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	// The instance's live listing carries the persisted model but not the pick.
	client.Register(newFakeEnumerableAdapter("openai", "gpt-5.2"))
	meta := schema.SessionMeta{
		ID:        "01PICKLIVEMEMBERSHIP001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		TurnCount: 1,
	}
	_, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-9.9-unlisted")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{},
	)
	if err == nil {
		t.Fatal("restore accepted a picked model the instance's live listing does not carry, want the pick refused before the session starts")
	}
}

// TestRestoreWithSelectedSavedModelRefusesUnlistedPick pins the picker's
// re-selection shape: the web picker submits its row even when it equals the
// saved model, so an explicit selection runs the membership judgment on the
// identity it selected — the instance's usable live listing may have dropped
// a model the static catalog still offers. An ordinary resume that supplies
// no model keeps the fail-open form.
func TestRestoreWithSelectedSavedModelRefusesUnlistedPick(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	// The instance's usable live listing no longer carries the saved model.
	client.Register(newFakeEnumerableAdapter("openai", "gpt-5.5"))
	meta := schema.SessionMeta{
		ID:        "01PICKSAVEDMODELUNLIST01",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		TurnCount: 1,
	}
	_, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{SelectedModel: true},
	)
	if err == nil {
		t.Fatal("re-selecting the saved model accepted a pick the instance's live listing no longer carries, want the restore refused")
	}
	relived, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{},
	)
	if err != nil {
		t.Fatalf("ordinary resume without a model was refused: %v", err)
	}
	relived.Close()
}

// TestRestorePersistsModelChangeBeforeAck pins that the picked model reaches
// meta.json during the restore itself: the fold acknowledges the pick when
// the resumed daemon reports ready, so a daemon that exits before the next
// periodic save must not leave the acknowledged choice reverted on the next
// resume. The live setter's switch already flushes meta on commit
// (applyModelSwitch); the restore earns the same durability.
func TestRestorePersistsModelChangeBeforeAck(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	client := llm.NewClient()
	meta := schema.SessionMeta{
		ID:        "01PICKPERSISTBEFOREACK01",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Name:      "Prior session",
		TurnCount: 1,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("seed the dead daemon's meta: %v", err)
	}
	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("prior task"))}
	transcripttest.SeedTranscript(t, stateDir, meta, history...)
	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.5-picked")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("restore on the picked model: %v", err)
	}
	defer restored.Close()
	// The daemon dies before any periodic save or a graceful close's flush:
	// the ack must not depend on either. What is on disk right now is what a
	// subsequent resume would read.
	persisted, err := schema.LoadSessionMeta(stateDir, meta.ID)
	if err != nil {
		t.Fatalf("reload meta after the exit: %v", err)
	}
	if persisted.Model != "gpt-5.5-picked" {
		t.Fatalf("persisted model after the exit = %q, want the acknowledged pick gpt-5.5-picked", persisted.Model)
	}
	// The next resume lands on the pick instead of silently reverting it.
	relived, err := RestoreSessionFromMetaWithConfig(
		client,
		withTestSessionNamer(client, NewOpenAIProfile(persisted.Model)),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		persisted,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("resume after the exit: %v", err)
	}
	defer relived.Close()
	if relived.profile.Model() != "gpt-5.5-picked" {
		t.Fatalf("resumed model = %q, want the acknowledged pick", relived.profile.Model())
	}
}

// TestRestoreMeasurementSeedsOnlyForTheSavedTarget drives the resume path the
// contextmgr tests only split up: a restored session seeds the saved input count
// when it resumes on the target that produced it, and drops it when the resume
// switches models.
func TestRestoreMeasurementSeedsOnlyForTheSavedTarget(t *testing.T) {
	const saved = 5000
	for _, tc := range []struct {
		name       string
		resume     string
		wantSeeded bool
	}{
		{name: "same target", resume: "gpt-5.2", wantSeeded: true},
		{name: "different model", resume: "gpt-5.2-mini", wantSeeded: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			sess := newSession(t, withStateDir(stateDir), withSteps(func(llm.Request) llm.Response {
				resp := agenttest.FinalResponse("done")
				resp.Usage.InputTokens = saved
				return resp
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			meta := sess.Meta()
			if meta.LastInputTokens != saved {
				t.Fatalf("meta LastInputTokens = %d, want %d", meta.LastInputTokens, saved)
			}
			if meta.LastInputMeasuredLen == nil || meta.LastInputAnchor == "" || meta.LastInputTarget == "" {
				t.Fatalf("meta did not persist the measurement prefix: len=%v anchor=%q target=%q", meta.LastInputMeasuredLen, meta.LastInputAnchor, meta.LastInputTarget)
			}
			sess.Close()

			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("again") }))
			restored, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile(tc.resume)), execenv.NewLocalExecutionEnvironment(stateDir), meta, RestoreSessionConfig{
				StateDir: stateDir,
				testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer restored.Close()

			metrics, _ := restored.ContextStatus()
			if tc.wantSeeded {
				if metrics.Used <= saved {
					t.Fatalf("ContextStatus after restore = %d, want more than the saved %d: the reply appended after the measured prefix was not priced on top of it", metrics.Used, saved)
				}
				if metrics.Used > saved+64 {
					t.Fatalf("ContextStatus after restore = %d, want at most %d: the restored history was re-estimated on top of the saved count", metrics.Used, saved+64)
				}
				return
			}
			if metrics.Used >= saved {
				t.Fatalf("ContextStatus after a model switch = %d, want less than the old target's saved %d: a count from another model was inherited", metrics.Used, saved)
			}
		})
	}
}
