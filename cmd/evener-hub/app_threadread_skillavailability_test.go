package hub

import (
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
)

// TestPastThreadSkillCatalogHonorsSessionMemoryAvailability proves the hub's
// real past-thread/composer catalog applies the same session-scoped skill
// availability activation enforces. A session that cannot save memory must not
// be offered gardening-memory, while a memory-capable root still sees it and
// every unrelated skill keeps its place.
func TestPastThreadSkillCatalogHonorsSessionMemoryAvailability(t *testing.T) {
	_, base := seedPastSessionWithSkillFixtures(t)
	for _, tc := range []struct {
		name    string
		mutate  func(*schema.SessionMeta)
		offered bool
	}{
		{"memory-capable-root", nil, true},
		{"delegate", func(meta *schema.SessionMeta) { meta.IsSubagent = true }, false},
		{"memory-disabled", func(meta *schema.SessionMeta) { meta.Config.DisableMemory = true }, false},
		{"save-tool-denied-root", func(meta *schema.SessionMeta) { meta.MemorySaveUnavailable = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := base
			meta, err := entry.MetaFor()
			if err != nil {
				t.Fatal(err)
			}
			if tc.mutate != nil {
				tc.mutate(&meta)
				if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
					t.Fatal(err)
				}
			}
			catalog := discoverPastThreadSkills(meta)
			if got := hasSkill(catalog.Skills, "gardening-memory"); got != tc.offered {
				t.Fatalf("gardening-memory offered = %t, want %t; catalog = %+v", got, tc.offered, catalog.Skills)
			}
			if !hasSkill(catalog.Skills, "project-skill") {
				t.Fatalf("unrelated project skill dropped from the catalog: %+v", catalog.Skills)
			}
		})
	}

	// The attachment thread/read uses must apply the same filter, not only the
	// raw catalog function.
	denied := base
	deniedMeta, err := denied.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	deniedMeta.MemorySaveUnavailable = true
	if err := schema.SaveSessionMeta(denied.StateDir, deniedMeta); err != nil {
		t.Fatal(err)
	}
	thread := attachPastThreadSkillCatalog(deniedMeta, appwire.Thread{ID: denied.Row().ID})
	if thread.Evener.Diagnostics == nil || hasSkill(thread.Evener.Diagnostics.Skills, "gardening-memory") {
		t.Fatalf("attached past-thread diagnostics still offer gardening-memory: %+v", thread.Evener.Diagnostics)
	}
}

func TestPastThreadSkillCatalogAsideBeforeFirstMessage(t *testing.T) {
	isolateThreadSkillHome(t)
	for _, interactive := range []bool{false, true} {
		cwd := t.TempDir()
		project, state, err := agent.RuntimeDirWithStateHome(cwd, "", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		config := agent.SessionConfig{StateDir: state, Project: project, NonInteractive: !interactive}
		parent, err := agent.NewSession(llm.NewClient(), provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(cwd), config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(parent.Close)
		const guide = "building-html-apps"
		if live := slices.ContainsFunc(parent.DetailedStatus().Skills, func(s skill.SkillMeta) bool { return s.Name == guide }); live != interactive {
			t.Fatalf("live parent guide = %t, want %t", live, interactive)
		}
		oneShot, cliErr := agent.AsideSessionWithConfig(state, parent.ID(), parent.Meta().Config.Clone())
		switched, switchErr := agent.AsideSession(state, parent.ID(), agent.WithForkModel("anthropic", "claude-opus-4-5"))
		if cliErr != nil || switchErr != nil {
			t.Fatalf("explicit config: %v; provider switch: %v", cliErr, switchErr)
		}
		cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(filepath.Dir(state), "*"))}
		check := func(id, parentID string, want bool) {
			t.Helper()
			indexPastTranscriptForTest(t, state, id)
			params := appwire.ThreadReadParams{Ref: "local:" + id, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline, ItemLimit: 40}
			read, ok, err := unavailableThreadReadResponse(t.Context(), cfg, nil, params)
			if err != nil || !ok || read.Thread.Status.Type != appwire.ThreadStatusNotLoaded {
				t.Fatalf("saved read: ok=%t status=%s err=%v", ok, read.Thread.Status.Type, err)
			}
			ev := read.Thread.Evener
			if !ev.Capabilities.SkillInput || !ev.Capabilities.ForkFromTurn || ev.Diagnostics == nil || !hasSkill(ev.Diagnostics.Skills, "building-js-workbenches") {
				t.Fatal("saved composer catalog or fork action unavailable")
			}
			present := hasSkill(ev.Diagnostics.Skills, guide)
			offered := slices.ContainsFunc(ev.Diagnostics.Skills, func(s appwire.EvenerSkillInfo) bool {
				return s.Name == guide && s.Available && s.UserInvocable
			})
			meta, err := schema.LoadSessionMeta(state, id)
			if err != nil || meta.ParentSessionID != parentID || meta.AcceptedInputTurns != 0 || meta.Config.NonInteractive != config.NonInteractive ||
				meta.DisplayHTMLAvailable != want || present != want || offered != want {
				t.Fatalf("parent=%q inputs=%d headless=%t DisplayHTMLAvailable=%t present=%t offered=%t want=%t err=%v", meta.ParentSessionID, meta.AcceptedInputTurns, meta.Config.NonInteractive, meta.DisplayHTMLAvailable, present, offered, want, err)
			}
		}
		check(parent.ID(), "", interactive)
		check(oneShot, parent.ID(), false)
		check(switched, parent.ID(), false)
		aside, err := hubThreadFork(t.Context(), cfg, nil, appwire.ThreadForkParams{Ref: "local:" + parent.ID(), Aside: true})
		if err != nil {
			t.Fatal(err)
		}
		check(aside.Thread.ID, parent.ID(), interactive)
	}
}
