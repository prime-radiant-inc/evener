package agent

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// drainToolInventories empties the session's event stream and returns the
// inventories it announced, in order.
func drainToolInventories(s *Session) [][]appwire.EvenerToolInfo {
	var got [][]appwire.EvenerToolInfo
	for len(s.Events()) > 0 {
		if data, ok := (<-s.Events()).Data.(events.ToolInventoryData); ok {
			got = append(got, data.Tools)
		}
	}
	return got
}

// assertToolInventoryAnnounced runs change and requires one announcement of the
// session's current inventory when wantChange is set, and none otherwise.
func assertToolInventoryAnnounced(t *testing.T, s *Session, step string, wantChange bool, change func() error) {
	t.Helper()
	before := s.sessionToolInfos()
	drainToolInventories(s)
	if err := change(); err != nil {
		t.Fatalf("%s: %v", step, err)
	}
	got, after := drainToolInventories(s), s.sessionToolInfos()
	if changed := !slices.Equal(before, after); changed != wantChange {
		t.Fatalf("%s: inventory changed = %v, want %v (before %+v, after %+v)", step, changed, wantChange, before, after)
	}
	if !wantChange {
		if len(got) != 0 {
			t.Fatalf("%s: announced %+v, want nothing for an unchanged inventory", step, got)
		}
		return
	}
	if len(got) != 1 || !slices.Equal(got[0], after) {
		t.Fatalf("%s: announced %+v, want exactly one announcement of %+v", step, got, after)
	}
}

func TestGoalConfigurationAnnouncesToolInventory(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	setGoal := func(objective string) func() error {
		return func() error {
			_, err := s.SetGoal(context.Background(), objective)
			return err
		}
	}
	for _, step := range []struct {
		name       string
		wantChange bool
		change     func() error
	}{
		{"clear without a goal", false, s.ClearGoal},
		{"first goal", true, setGoal("first objective")},
		{"replaced goal", false, setGoal("second objective")},
		{"completed goal", false, func() error {
			res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID: "g1", Name: "update_goal", Arguments: json.RawMessage(`{"status":"complete"}`),
			})
			if res.IsError {
				t.Fatalf("update_goal: %s", res.Output)
			}
			return nil
		}},
		{"goal set over a completed one", false, setGoal("third objective")},
		{"cleared goal", true, s.ClearGoal},
	} {
		assertToolInventoryAnnounced(t, s, step.name, step.wantChange, step.change)
	}
}

func TestModelSwitchAnnouncesToolInventory(t *testing.T) {
	t.Parallel()
	s := newSession(t,
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withAdapter(&fakeAdapter{name: "openrouter"}),
		withProfile(provider.NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{
			ResolveProfile: testResolverFull,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	for _, step := range []struct {
		provider, model string
		wantChange      bool
	}{
		{"openai", "gpt-5.4", false},
		{"anthropic", "claude-opus-5", true},
		{"openrouter", "anthropic/claude-opus-5", true},
	} {
		assertToolInventoryAnnounced(t, s, step.provider+"/"+step.model, step.wantChange, func() error {
			return s.SetModel(step.provider, step.model)
		})
	}
}
