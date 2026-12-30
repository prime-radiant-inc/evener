package branch_test

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

// A fork child is written as a root, so it must keep a restricted root parent's
// persisted memory-save verdict but must not inherit a delegate parent's
// save-tool removal: the child registers the save tools on launch.
func TestForkSessionPreservesMemorySaveUnavailable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		unavailable bool
		delegate    bool
		want        bool
	}{
		{"restricted-root", true, false, true},
		{"delegate-parent", true, true, false},
		{"capable-root", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir, parentID := parentWithMeta(t, func(meta *schema.SessionMeta) {
				meta.MemorySaveUnavailable = tc.unavailable
				meta.IsSubagent = tc.delegate
			})
			childID, _, err := agent.ForkSessionAtUserTurn(stateDir, parentID, 3, "")
			if err != nil {
				t.Fatalf("ForkSessionAtUserTurn: %v", err)
			}
			childMeta := loadMeta(t, stateDir, childID)
			if childMeta.MemorySaveUnavailable != tc.want {
				t.Fatalf("child MemorySaveUnavailable = %t, want %t", childMeta.MemorySaveUnavailable, tc.want)
			}
		})
	}
}

// An aside can carry a different config from its parent. Its child meta must
// take an explicit memory disable from that config, keep a restricted root
// parent's verdict, and still not inherit a delegate parent's save-tool removal.
func TestAsideSessionPreservesMemorySaveUnavailable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		parentUnavailable  bool
		parentDelegate     bool
		childDisableMemory bool
		want               bool
	}{
		{"capable-parent-disabled-aside", false, false, true, true},
		{"restricted-parent-capable-aside", true, false, false, true},
		{"delegate-parent-capable-aside", true, true, false, false},
		{"capable-parent-capable-aside", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir, parentID := parentWithMeta(t, func(meta *schema.SessionMeta) {
				meta.MemorySaveUnavailable = tc.parentUnavailable
				meta.IsSubagent = tc.parentDelegate
			})
			childID, err := agent.AsideSessionWithConfig(stateDir, parentID, schema.ConfigSnapshot{DisableMemory: tc.childDisableMemory})
			if err != nil {
				t.Fatalf("AsideSessionWithConfig: %v", err)
			}
			childMeta := loadMeta(t, stateDir, childID)
			if childMeta.MemorySaveUnavailable != tc.want {
				t.Fatalf("child MemorySaveUnavailable = %t, want %t", childMeta.MemorySaveUnavailable, tc.want)
			}
		})
	}
}

func TestForkAndAsidePreserveCheapModel(t *testing.T) {
	t.Parallel()
	operations := []struct {
		name   string
		create func(string, string) (string, error)
	}{
		{
			name: "fork",
			create: func(stateDir, parentID string) (string, error) {
				return agent.ForkSession(stateDir, parentID, 3, "edited", "")
			},
		},
		{
			name: "aside",
			create: func(stateDir, parentID string) (string, error) {
				return agent.AsideSession(stateDir, parentID)
			},
		},
	}
	routes := []struct {
		name         string
		ref          string
		wantProvider string
		wantModel    string
	}{
		{name: "relative", ref: "gpt-5-mini", wantProvider: "openai", wantModel: "gpt-5-mini"},
		{name: "qualified", ref: "anthropic/claude-haiku-4-5-20251001", wantProvider: "anthropic", wantModel: "claude-haiku-4-5-20251001"},
	}
	for _, operation := range operations {
		for _, route := range routes {
			t.Run(operation.name+"/"+route.name, func(t *testing.T) {
				stateDir, parentID := parentWithMeta(t, func(meta *schema.SessionMeta) {
					meta.CheapModel = route.ref
				})

				childID, err := operation.create(stateDir, parentID)
				if err != nil {
					t.Fatalf("%s: %v", operation.name, err)
				}
				childMeta := loadMeta(t, stateDir, childID)
				if childMeta.CheapModel != route.ref {
					t.Fatalf("child CheapModel = %q, want %q", childMeta.CheapModel, route.ref)
				}

				client := llm.NewClient()
				client.Register(&agenttest.FakeAdapter{Provider: "openai"})
				client.Register(&agenttest.FakeAdapter{Provider: "anthropic"})
				restored, err := agent.RestoreSessionFromMetaWithConfig(
					client,
					provider.NewOpenAIProfile(childMeta.Model),
					execenv.NewLocalExecutionEnvironment(t.TempDir()),
					childMeta,
					agent.RestoreSessionConfig{StateDir: stateDir},
				)
				if err != nil {
					t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
				}
				defer restored.Close()
				providerName, model := restored.Profile().CheapModelRef()
				if providerName != route.wantProvider || model != route.wantModel {
					t.Fatalf("restored CheapModelRef() = (%q, %q), want (%q, %q)",
						providerName, model, route.wantProvider, route.wantModel)
				}
			})
		}
	}
}

func TestForkSession_PreservesSelectedPluginDirs(t *testing.T) {
	t.Parallel()
	want := []string{"/plugins/selected-alpha", "/plugins/selected-beta"}
	stateDir, parentID := parentWithMeta(t, func(meta *schema.SessionMeta) {
		meta.Config.PluginDirs = want
	})

	childID, err := agent.ForkSession(stateDir, parentID, 3, "second task, selected plugins", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	childMeta := loadMeta(t, stateDir, childID)
	if !slices.Equal(childMeta.Config.PluginDirs, want) {
		t.Fatalf("child PluginDirs = %v, want %v", childMeta.Config.PluginDirs, want)
	}
}

func TestForkSession_WithForkModel(t *testing.T) {
	t.Parallel()
	t.Run("fork session overrides child profile and model", func(t *testing.T) {
		t.Parallel()
		stateDir, parentID := transcripttest.BuildParentSession(t)

		childID, err := agent.ForkSession(stateDir, parentID, 3, "second task, switched", "", agent.WithForkModel("anthropic", "claude-opus-4-5"))
		if err != nil {
			t.Fatalf("ForkSession: %v", err)
		}
		childMeta := loadMeta(t, stateDir, childID)
		if childMeta.ProfileID != "anthropic" || childMeta.Model != "claude-opus-4-5" {
			t.Fatalf("childMeta profile/model = (%q, %q), want (%q, %q)", childMeta.ProfileID, childMeta.Model, "anthropic", "claude-opus-4-5")
		}
		childHeader := storedTranscript(t, stateDir, childID).Header
		if childHeader.ProfileID != "anthropic" || childHeader.Model != "claude-opus-4-5" {
			t.Fatalf("childHeader profile/model = (%q, %q), want (%q, %q)", childHeader.ProfileID, childHeader.Model, "anthropic", "claude-opus-4-5")
		}
		parentMeta := loadMeta(t, stateDir, parentID)
		if parentMeta.ProfileID != "openai" || parentMeta.Model != "gpt-5.2" {
			t.Fatalf("parentMeta mutated: (%q, %q)", parentMeta.ProfileID, parentMeta.Model)
		}
	})

	t.Run("fork session at user turn overrides child profile and model", func(t *testing.T) {
		t.Parallel()
		stateDir, parentID := transcripttest.BuildParentSession(t)

		childID, originalInput, err := agent.ForkSessionAtUserTurn(stateDir, parentID, 3, "", agent.WithForkModel("openai", "gpt-5.4"))
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn: %v", err)
		}
		if originalInput != "second task" {
			t.Fatalf("originalInput = %q, want %q", originalInput, "second task")
		}
		childMeta := loadMeta(t, stateDir, childID)
		if childMeta.ProfileID != "openai" || childMeta.Model != "gpt-5.4" {
			t.Fatalf("childMeta profile/model = (%q, %q), want (%q, %q)", childMeta.ProfileID, childMeta.Model, "openai", "gpt-5.4")
		}
		childHeader := storedTranscript(t, stateDir, childID).Header
		if childHeader.ProfileID != "openai" || childHeader.Model != "gpt-5.4" {
			t.Fatalf("childHeader profile/model = (%q, %q), want (%q, %q)", childHeader.ProfileID, childHeader.Model, "openai", "gpt-5.4")
		}
	})

	t.Run("rejects profile without model before creating child", func(t *testing.T) {
		t.Parallel()
		stateDir, parentID := transcripttest.BuildParentSession(t)
		before := transcripttest.SessionArtifactNames(t, stateDir)

		if _, err := agent.ForkSession(stateDir, parentID, 3, "edited", "", agent.WithForkModel("anthropic", "")); err == nil {
			t.Fatal("ForkSession accepted profileID without model")
		}
		if after := transcripttest.SessionArtifactNames(t, stateDir); after != before {
			t.Fatalf("artifacts changed on error:\nbefore:\n%s\nafter:\n%s", before, after)
		}
	})
}

func TestAsideSession_PreservesSelectedPluginDirs(t *testing.T) {
	t.Parallel()
	want := []string{"/plugins/selected-alpha", "/plugins/selected-beta"}
	stateDir, parentID := buildAsideParentSession(t, want...)

	childID, err := agent.AsideSession(stateDir, parentID)
	if err != nil {
		t.Fatalf("AsideSession: %v", err)
	}
	childMeta := loadMeta(t, stateDir, childID)
	if !slices.Equal(childMeta.Config.PluginDirs, want) {
		t.Fatalf("child PluginDirs = %v, want %v", childMeta.Config.PluginDirs, want)
	}
	parentAfter := loadMeta(t, stateDir, parentID)
	if !slices.Equal(parentAfter.Config.PluginDirs, want) {
		t.Fatalf("parent PluginDirs = %v, want unchanged %v", parentAfter.Config.PluginDirs, want)
	}
}

func TestAsideSessionWithConfigPublishesFinalPluginDirs(t *testing.T) {
	t.Parallel()
	historical := []string{"/plugins/historical"}
	stateDir, parentID := buildAsideParentSession(t, historical...)
	fresh := schema.ConfigSnapshot{PluginDirs: []string{"/plugins/fresh-alpha", "/plugins/fresh-beta"}}
	childID, err := agent.AsideSessionWithConfig(stateDir, parentID, fresh)
	if err != nil {
		t.Fatalf("AsideSessionWithConfig: %v", err)
	}
	childMeta := loadMeta(t, stateDir, childID)
	if !slices.Equal(childMeta.Config.PluginDirs, fresh.PluginDirs) {
		t.Fatalf("child PluginDirs = %v, want final %v", childMeta.Config.PluginDirs, fresh.PluginDirs)
	}
	parentAfter := loadMeta(t, stateDir, parentID)
	if !slices.Equal(parentAfter.Config.PluginDirs, historical) {
		t.Fatalf("parent PluginDirs = %v, want unchanged %v", parentAfter.Config.PluginDirs, historical)
	}
}

func TestAsideSession_WithForkModel(t *testing.T) {
	t.Parallel()
	stateDir, parentID := buildAsideParentSession(t)

	childID, err := agent.AsideSession(stateDir, parentID, agent.WithForkModel("anthropic", "claude-opus-4-5"))
	if err != nil {
		t.Fatalf("AsideSession: %v", err)
	}
	childMeta := loadMeta(t, stateDir, childID)
	if childMeta.ProfileID != "anthropic" || childMeta.Model != "claude-opus-4-5" {
		t.Fatalf("childMeta profile/model = (%q, %q), want (%q, %q)", childMeta.ProfileID, childMeta.Model, "anthropic", "claude-opus-4-5")
	}
	if childMeta.Config.Sandbox != "workspace-write" {
		t.Fatalf("childMeta sandbox = %q, want inherited %q", childMeta.Config.Sandbox, "workspace-write")
	}
	child := storedTranscript(t, stateDir, childID)
	childHeader, entries := child.Header, child.Entries
	if childHeader.ProfileID != "anthropic" || childHeader.Model != "claude-opus-4-5" {
		t.Fatalf("childHeader profile/model = (%q, %q), want (%q, %q)", childHeader.ProfileID, childHeader.Model, "anthropic", "claude-opus-4-5")
	}
	if childHeader.SystemPrompt != "" {
		t.Fatalf("cross-provider aside childHeader.SystemPrompt = %q, want empty", childHeader.SystemPrompt)
	}
	if len(entries) != 4 {
		t.Fatalf("aside entries = %d, want 4", len(entries))
	}
	if parentMeta, err := schema.LoadSessionMeta(stateDir, parentID); err != nil || parentMeta.ProfileID != "openai" || parentMeta.Model != "gpt-5.2" {
		t.Fatalf("parentMeta mutated or unloadable: %+v, err=%v", parentMeta, err)
	}
}

func TestForkStartsMetricsAtZero(t *testing.T) {
	t.Parallel()
	stateDir, parentID := parentWithMeta(t, func(meta *schema.SessionMeta) {
		meta.WorkMillis = 5000
		meta.CumulativeUsage = schema.CumulativeUsage{
			InputTokens:     100,
			OutputTokens:    200,
			CacheReadTokens: 50,
			TotalTokens:     300,
		}
	})

	childID, err := agent.ForkSession(stateDir, parentID, 3, "second task, table-driven", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}

	childMeta := loadMeta(t, stateDir, childID)
	if childMeta.WorkMillis != 0 {
		t.Fatalf("child WorkMillis = %d, want 0 (fork must not inherit parent work time)", childMeta.WorkMillis)
	}
	if childMeta.CumulativeUsage != (schema.CumulativeUsage{}) {
		t.Fatalf("child CumulativeUsage = %+v, want zero value (fork must not inherit parent token totals)", childMeta.CumulativeUsage)
	}
}
