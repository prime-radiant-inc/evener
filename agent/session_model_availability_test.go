package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

type modelAvailabilityAdapter struct {
	fakeAdapter
	models  []registry.Model
	calls   atomic.Int32
	observe func(context.Context)
	listErr error
}

func (a *modelAvailabilityAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	a.calls.Add(1)
	if a.observe != nil {
		a.observe(ctx)
	}
	if a.listErr != nil {
		return nil, a.listErr
	}
	return append([]registry.Model(nil), a.models...), nil
}

func TestNewSessionReusesValidatedModelsAndBoundsDelegateSchema(t *testing.T) {
	t.Parallel()
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 16))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)

	sess, err := NewSession(client, NewOpenAIProfile(models[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if got := adapter.calls.Load(); got != 1 {
		t.Fatalf("selected provider listing calls = %d, want one validation fetch reused by startup snapshot", got)
	}
	props := sess.delegateToolDefinition().Parameters["properties"].(map[string]any)
	modelDescription := props["model"].(map[string]any)["description"].(string)
	if got := len([]byte(modelDescription)); got > modelavailability.DefaultInlineMaxBytes {
		t.Fatalf("delegate model description = %d bytes, exceeds %d-byte contract", got, modelavailability.DefaultInlineMaxBytes)
	}
	if !sess.reg.RegisteredNames()["model_list"] {
		t.Fatal("model_list is not registered when the verified choices do not fit in the bounded schema description")
	}
}

func TestNewSessionEnumeratesOtherProvidersUnderLifetimeContext(t *testing.T) {
	t.Parallel()
	type ownerContextKey struct{}
	const ownerMarker = "one-shot-run"

	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
	selected.name = "openai"
	var inheritedOwner atomic.Bool
	other := &modelAvailabilityAdapter{
		models: []registry.Model{{ID: "claude-opus-4-6"}},
		observe: func(ctx context.Context) {
			inheritedOwner.Store(ctx.Value(ownerContextKey{}) == ownerMarker)
		},
	}
	other.name = "anthropic"
	client := llm.NewClient()
	client.Register(selected)
	client.Register(other)
	owner := context.WithValue(context.Background(), ownerContextKey{}, ownerMarker)

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{LifetimeContext: owner})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if !inheritedOwner.Load() {
		t.Fatal("other-provider model enumeration did not inherit the session lifetime context")
	}
}

func TestRestoreSessionReusesSelectedModelsAndAdvertisesSnapshot(t *testing.T) {
	t.Parallel()
	type ownerContextKey struct{}
	const ownerMarker = "restored-run"

	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
	selected.name = "openai"
	var inheritedOwner atomic.Bool
	other := &modelAvailabilityAdapter{
		models: []registry.Model{{ID: "claude-opus-4-6"}},
		observe: func(ctx context.Context) {
			inheritedOwner.Store(ctx.Value(ownerContextKey{}) == ownerMarker)
		},
	}
	other.name = "anthropic"
	client := llm.NewClient()
	client.Register(selected)
	client.Register(other)
	owner := context.WithValue(context.Background(), ownerContextKey{}, ownerMarker)
	stateDir := t.TempDir()
	meta := schema.SessionMeta{
		ID:        ulid.Make().String(),
		ProfileID: "openai",
		Model:     "gpt-5.5",
		Config:    (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}

	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.5"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{
			LifetimeContext: owner,
			StateDir:        stateDir,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	if got := selected.calls.Load(); got != 1 {
		t.Fatalf("selected provider listing calls = %d, want one metadata fetch reused by restored snapshot", got)
	}
	if got := other.calls.Load(); got != 1 {
		t.Fatalf("other provider listing calls = %d, want one restored snapshot fetch", got)
	}
	if !inheritedOwner.Load() {
		t.Fatal("other-provider model enumeration did not inherit the restored session lifetime context")
	}
	wantChoices := []string{"anthropic/claude-opus-4-6", "openai/gpt-5.5"}
	if sess.modelSnapshot == nil || !slices.Equal(sess.modelSnapshot.Choices, wantChoices) {
		t.Fatalf("restored model snapshot choices = %#v, want %q", sess.modelSnapshot, wantChoices)
	}
	properties := sess.delegateToolDefinition().Parameters["properties"].(map[string]any)
	modelDescription := properties["model"].(map[string]any)["description"].(string)
	if sess.delegateModelDescription == "" || !strings.HasSuffix(modelDescription, sess.delegateModelDescription) {
		t.Fatal("restored delegate schema does not advertise its captured model snapshot")
	}
}

func TestSessionsWithoutDelegateCapabilitySkipModelAvailabilityCapture(t *testing.T) {
	t.Parallel()
	newClient := func() (*llm.Client, *modelAvailabilityAdapter, *modelAvailabilityAdapter) {
		selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
		selected.name = "openai"
		other := &modelAvailabilityAdapter{models: []registry.Model{{ID: "claude-opus-4-6"}}}
		other.name = "anthropic"
		client := llm.NewClient()
		client.Register(selected)
		client.Register(other)
		return client, selected, other
	}
	assertLeaf := func(t *testing.T, sess *Session, selected, other *modelAvailabilityAdapter) {
		t.Helper()
		if got := selected.calls.Load(); got != 1 {
			t.Fatalf("selected provider listing calls = %d, want one live metadata fetch", got)
		}
		if got := other.calls.Load(); got != 0 {
			t.Fatalf("other provider listing calls = %d, want none for a leaf session", got)
		}
		if sess.modelSnapshot != nil {
			t.Fatalf("leaf model snapshot = %#v, want nil", sess.modelSnapshot)
		}
		if sess.reg.Get("model_list") != nil {
			t.Fatal("leaf registry contains model_list")
		}
		if sess.reg.Get("delegate") != nil {
			t.Fatal("leaf registry contains delegate")
		}
	}

	t.Run("fresh", func(t *testing.T) {
		client, selected, other := newClient()
		cfg := SessionConfig{}
		cfg.spawn.depth = 1
		cfg.spawn.parentSessionID = "parent-session"
		cfg.spawn.delegationAllowance = 0
		cfg.testOnly = testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		assertLeaf(t, sess, selected, other)
	})

	t.Run("restored", func(t *testing.T) {
		client, selected, other := newClient()
		meta := schema.SessionMeta{
			ID:         ulid.Make().String(),
			ProfileID:  "openai",
			Model:      "gpt-5.5",
			IsSubagent: true,
			Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
		}
		restoreCfg := RestoreSessionConfig{
			StateDir: t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}
		restoreCfg.spawn.depth = 1
		restoreCfg.spawn.parentSessionID = "parent-session"
		restoreCfg.spawn.delegationAllowance = 0
		sess, err := RestoreSessionFromMetaWithConfig(
			client,
			NewOpenAIProfile("gpt-5.5"),
			execenv.NewLocalExecutionEnvironment(t.TempDir()),
			meta,
			restoreCfg,
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer sess.Close()
		assertLeaf(t, sess, selected, other)
	})

	t.Run("fresh restricted by allowed tools", func(t *testing.T) {
		client, selected, other := newClient()
		cfg := SessionConfig{}
		cfg.spawn.depth = 1
		cfg.spawn.parentSessionID = "parent-session"
		cfg.spawn.delegationAllowance = 1
		cfg.spawn.allowedToolNames = []string{"read_file"}
		cfg.testOnly = testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		assertLeaf(t, sess, selected, other)
	})

	t.Run("restored under tool ceiling", func(t *testing.T) {
		client, selected, other := newClient()
		meta := schema.SessionMeta{
			ID:         ulid.Make().String(),
			ProfileID:  "openai",
			Model:      "gpt-5.5",
			IsSubagent: true,
			Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
		}
		restoreCfg := RestoreSessionConfig{
			StateDir: t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}
		restoreCfg.spawn.depth = 1
		restoreCfg.spawn.parentSessionID = "parent-session"
		restoreCfg.spawn.delegationAllowance = 1
		restoreCfg.spawn.toolNameCeiling = []string{"communicate"}
		sess, err := RestoreSessionFromMetaWithConfig(
			client,
			NewOpenAIProfile("gpt-5.5"),
			execenv.NewLocalExecutionEnvironment(t.TempDir()),
			meta,
			restoreCfg,
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer sess.Close()
		assertLeaf(t, sess, selected, other)
	})
}

// TestNewSessionSnapshotOmitsInvisibleRows pins the delegate snapshot to the
// client's visibility rule: a row an instance's own listing marks hidden or
// tool-less is never offered as a delegate choice (spec §5). The rule lives in
// Client.Models, so the session must not need a second filter of its own.
func TestNewSessionSnapshotOmitsInvisibleRows(t *testing.T) {
	t.Parallel()
	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
	selected.name = "openai"
	other := &modelAvailabilityAdapter{models: []registry.Model{
		{ID: "tool-model"},
		{ID: "tool-less-model", Caps: registry.Caps{Tools: new(false)}},
		{ID: "hidden-model", Hidden: true},
	}}
	other.name = "router"
	client := llm.NewClient()
	client.Register(selected)
	client.Register(other)

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	want := []string{"openai/gpt-5.5", "router/tool-model"}
	if sess.modelSnapshot == nil || !slices.Equal(sess.modelSnapshot.Choices, want) {
		t.Fatalf("visible startup choices = %#v, want %q", sess.modelSnapshot, want)
	}
}

func TestNewSessionBoundedSnapshotRetainsSelectedProvider(t *testing.T) {
	t.Parallel()
	const selectedName = "zz-selected-provider"
	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
	selected.name = selectedName
	client := llm.NewClient()
	client.Register(selected)
	for i := range 16 {
		name := fmt.Sprintf("provider-%02d", i)
		adapter := &modelAvailabilityAdapter{models: []registry.Model{{ID: "model"}}}
		adapter.name = name
		client.Register(adapter)
	}
	profile := namedInstanceProfile(selectedName, "openai", "gpt-5.5")

	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	want := selectedName + "/gpt-5.5"
	if sess.modelSnapshot == nil || !slices.Contains(sess.modelSnapshot.Choices, want) {
		t.Fatalf("bounded snapshot omitted selected provider choice %q: %#v", want, sess.modelSnapshot)
	}
	if sess.modelSnapshot.Complete {
		t.Fatal("provider-bounded snapshot claimed to be complete")
	}
}

func TestModelListToolReturnsEveryChoiceExactlyOnceWithinPageBound(t *testing.T) {
	t.Parallel()
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 16))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile(models[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("model_list") == nil {
		t.Fatal("model_list is not registered")
	}
	const maxBytes = 512
	var got []string
	cursor := ""
	pages := 0
	for {
		page := executeModelListPage(t, sess, cursor, modelavailability.DefaultPageMaxCount, maxBytes)
		if len(page.Oversized) != 0 {
			t.Fatalf("page %d marked ordinary choices oversized: %v", pages, page.Oversized)
		}
		got = append(got, page.Choices...)
		pages++
		if page.Terminal {
			if page.Next != "" {
				t.Fatalf("terminal page has continuation %q", page.Next)
			}
			break
		}
		if page.Next == "" {
			t.Fatalf("non-terminal page %d has no continuation", pages-1)
		}
		cursor = page.Next
		if pages > len(models) {
			t.Fatal("model_list did not terminate")
		}
	}
	if pages < 3 {
		t.Fatalf("model_list returned %d pages, want first, middle, and terminal pages", pages)
	}
	if !slices.Equal(got, sess.modelSnapshot.Choices) {
		t.Fatalf("paged choices differ from snapshot:\n got %q\nwant %q", got, sess.modelSnapshot.Choices)
	}
}

// TestModelListContinuationWithoutBoundsReusesTheCursors pins the recovery
// for a continuation that omits max_count and max_bytes: it pages with the
// bounds the cursor was issued for instead of failing on the defaults.
func TestModelListContinuationWithoutBoundsReusesTheCursors(t *testing.T) {
	t.Parallel()
	// Enough models that the snapshot is listed by model_list, not inlined.
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 16))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile(models[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	const maxBytes = 512
	first := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, maxBytes)
	if first.Next == "" {
		t.Fatalf("first page = %+v, want a continuation", first)
	}
	args, err := json.Marshal(map[string]any{"cursor": first.Next})
	if err != nil {
		t.Fatal(err)
	}
	result := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "model-list-continue", Name: "model_list", Arguments: args,
	})
	if result.IsError {
		t.Fatalf("continuation without bounds failed: %s", result.Output)
	}
	var next modelavailability.Page
	if err := json.Unmarshal([]byte(result.Output), &next); err != nil {
		t.Fatalf("decode model_list output: %v", err)
	}
	if len(next.Choices) == 0 || next.Choices[0] != sess.modelSnapshot.Choices[len(first.Choices)] {
		t.Fatalf("continuation choices = %q, want them to start at %q", next.Choices, sess.modelSnapshot.Choices[len(first.Choices)])
	}
	if len([]byte(result.Output)) > maxBytes {
		t.Fatalf("continuation output = %d bytes, want the cursor's max_bytes of %d", len([]byte(result.Output)), maxBytes)
	}
}

// TestModelListContinuationWithChangedBoundsNamesTheCursors pins the error a
// model sees when it changes page bounds mid-listing: the message names the
// cursor's bounds, never an empty page object.
func TestModelListContinuationWithChangedBoundsNamesTheCursors(t *testing.T) {
	t.Parallel()
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 16))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile(models[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	first := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, 512)
	args, err := json.Marshal(map[string]any{"cursor": first.Next, "max_count": 5, "max_bytes": 512})
	if err != nil {
		t.Fatal(err)
	}
	result := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "model-list-changed", Name: "model_list", Arguments: args,
	})
	const want = "cursor was issued for max_count=128 and max_bytes=512; omit max_count and max_bytes or repeat those values with this cursor, or omit the cursor to start a new listing"
	if !result.IsError || result.Output != want {
		t.Fatalf("changed-bounds continuation = error %v, output %q; want error %q", result.IsError, result.Output, want)
	}
}

func TestModelListToolPreservesJSONUnderConfiguredOutputLimit(t *testing.T) {
	t.Parallel()
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount+1)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%02d-%s", i, strings.Repeat("x", 12))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(
		client,
		NewOpenAIProfile(models[0].ID),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"model_list": {MaxChars: 64, MaxLines: 1, Strategy: schema.TruncTail},
		}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	page := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, 512)
	if len(page.Choices) == 0 {
		t.Fatal("model_list returned no choices")
	}
	repeated := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, 512)
	if !slices.Equal(repeated.Choices, page.Choices) || repeated.Next != page.Next || repeated.Terminal != page.Terminal {
		t.Fatalf("repeated model_list page = %#v, want %#v", repeated, page)
	}
}

func TestModelListContinuationOmitsStatusUnderTightBudget(t *testing.T) {
	t.Parallel()
	models1 := []registry.Model{
		{ID: "model-01"},
		{ID: "model-02"},
	}
	adapter1 := &modelAvailabilityAdapter{models: models1}
	adapter1.name = "provider1"
	adapter2 := &modelAvailabilityAdapter{
		listErr: errors.New("enumeration unavailable"),
	}
	adapter2.name = "provider2"

	client := llm.NewClient()
	client.Register(adapter1)
	client.Register(adapter2)
	sess, err := NewSession(client, NewOpenAIProfile(models1[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	first := executeModelListPage(t, sess, "", 1, 2048)
	if first.Next == "" {
		t.Fatalf("first page = %+v, want a continuation", first)
	}
	if len(first.Status) < 2 {
		t.Fatalf("first page status = %#v, want multi-provider status", first.Status)
	}

	next := executeModelListPage(t, sess, first.Next, 1, 2048)
	if next.Status != nil {
		t.Fatalf("continuation page status = %#v, want nil", next.Status)
	}
}

func TestModelListToolReturnsBoundedEmptyTerminalPage(t *testing.T) {
	t.Parallel()
	adapter := &modelAvailabilityAdapter{listErr: errors.New("enumeration unavailable")}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("model_list") == nil {
		t.Fatal("model_list is not registered")
	}
	const maxBytes = 512
	page := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, maxBytes)
	if !page.Terminal || len(page.Choices) != 0 || page.Next != "" {
		t.Fatalf("empty page = %#v", page)
	}
}

// TestModelListFailedProviderRecoversThroughDelegateOverride pins the recovery
// path model_list advertises for a provider whose startup enumeration failed:
// paging keeps reporting the frozen failure, while a delegate model override
// naming that provider is checked against its live listing at spawn, so the
// provider's models are usable again once the problem clears.
func TestModelListFailedProviderRecoversThroughDelegateOverride(t *testing.T) {
	t.Parallel()
	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.4"}}}
	selected.name = "work"
	recovering := &modelAvailabilityAdapter{listErr: errors.New("enumeration unavailable")}
	recovering.name = "work2"
	client := llm.NewClient()
	client.Register(selected)
	client.Register(recovering)
	sess, err := NewSession(client, namedOpenAIInstanceProfile("work", "gpt-5.4"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		ResolveProfile: instanceTestResolver,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("model_list") == nil {
		t.Fatal("model_list is not registered for an incomplete snapshot")
	}
	assertFrozenFailure := func(when string) {
		t.Helper()
		page := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, modelavailability.DefaultPageMaxBytes)
		if got := page.Status["work2"].Kind; got != modelavailability.StatusFailure {
			t.Fatalf("%s: model_list status for work2 = %q, want %q", when, got, modelavailability.StatusFailure)
		}
		if page.Complete || !slices.Equal(page.Choices, []string{"work/gpt-5.4"}) {
			t.Fatalf("%s: model_list page = %+v, want the healthy provider's choice in an incomplete snapshot", when, page)
		}
	}
	assertFrozenFailure("before recovery")

	// The provider recovers after startup; the session is not restarted.
	recovering.listErr = nil
	recovering.models = []registry.Model{{ID: "gpt-5.2"}}
	listingsBefore := recovering.calls.Load()

	selection, err := sess.selectSubagentModel(context.Background(), "work2/gpt-5.2", "")
	if err != nil {
		t.Fatalf("delegate override for the recovered provider: %v", err)
	}
	if got := selection.profile.ID() + "/" + selection.profile.Model(); got != "work2/gpt-5.2" {
		t.Fatalf("delegate override resolved to %q, want work2/gpt-5.2", got)
	}
	if recovering.calls.Load() == listingsBefore {
		t.Fatal("delegate override did not consult the recovered provider's live listing")
	}
	if _, err := sess.selectSubagentModel(context.Background(), "work2/not-offered", ""); err == nil {
		t.Fatal("delegate override accepted a model the recovered provider's live listing does not offer")
	}
	assertFrozenFailure("after recovery")
}

func executeModelListPage(t *testing.T, sess *Session, cursor string, maxCount, maxBytes int) modelavailability.Page {
	t.Helper()
	args, err := json.Marshal(map[string]any{
		"cursor": cursor, "max_count": maxCount, "max_bytes": maxBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "model-list-page", Name: "model_list", Arguments: args,
	})
	if result.IsError {
		t.Fatalf("model_list: %s", result.Output)
	}
	if result.Truncated {
		t.Fatal("model_list output was generically truncated")
	}
	if len([]byte(result.Output)) > maxBytes {
		t.Fatalf("public model_list output = %d bytes, exceeds %d", len([]byte(result.Output)), maxBytes)
	}
	var page modelavailability.Page
	if err := json.Unmarshal([]byte(result.Output), &page); err != nil {
		t.Fatalf("decode model_list output: %v", err)
	}
	return page
}

func TestS5Cov_LiveModelFor(t *testing.T) {
	t.Parallel()
	models := []registry.Resolved{{ModelID: "gpt-5"}, {ModelID: "Claude-X"}}
	if _, ok := liveModelFor(models, ""); ok {
		t.Error("empty model should not match")
	}
	if row, ok := liveModelFor(models, "gpt-5"); !ok || row.ModelID != "gpt-5" {
		t.Errorf("exact match failed: %+v %v", row, ok)
	}
	if row, ok := liveModelFor(models, "claude-x"); !ok || row.ModelID != "Claude-X" {
		t.Errorf("case-insensitive match failed: %+v %v", row, ok)
	}
	if _, ok := liveModelFor(models, "unknown"); ok {
		t.Error("unknown model should not match")
	}
}

func TestLiveModelFor_PrefersExactIDBeforeWhitespaceNormalization(t *testing.T) {
	t.Parallel()
	models := []registry.Resolved{
		{ModelID: "gpt-5", WireID: "normalized"},
		{ModelID: "gpt-5 ", WireID: "exact"},
	}

	row, ok := liveModelFor(models, "gpt-5 ")
	if !ok || row.WireID != "exact" {
		t.Fatalf("liveModelFor exact match = (%+v, %v), want exact raw ID", row, ok)
	}
}

func TestS5Cov_ResolveLiveModelProfile_NilGuards(t *testing.T) {
	t.Parallel()
	if got := resolveLiveModelProfile(context.TODO(), nil, nil); got != nil {
		t.Error("nil client+profile should return the (nil) profile")
	}
}
