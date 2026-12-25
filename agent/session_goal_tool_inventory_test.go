package agent

import (
	"context"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/appwire"
)

// TestGoalAnnouncesTheToolsItChanges holds the announced tool list to the one a
// new reader gets: every goal change that moves it is announced once, and no
// other is.
func TestGoalAnnouncesTheToolsItChanges(t *testing.T) {
	t.Parallel()

	s := newSession(t, withDir(t.TempDir()))
	announced := func() [][]appwire.EvenerToolInfo {
		var lists [][]appwire.EvenerToolInfo
		for len(s.Events()) > 0 {
			if data, ok := (<-s.Events()).Data.(events.ToolInventoryData); ok {
				lists = append(lists, data.Tools)
			}
		}
		return lists
	}
	hasGoalTool := func(tools []appwire.EvenerToolInfo) bool {
		return slices.ContainsFunc(tools, func(tool appwire.EvenerToolInfo) bool { return tool.Name == "update_goal" })
	}
	setGoal := func(objective string) func() error {
		return func() error {
			_, err := s.SetGoal(context.Background(), objective)
			return err
		}
	}
	if hasGoalTool(s.sessionToolInfos()) {
		t.Fatal("a session without a goal lists the goal's tool")
	}
	announced()

	for _, step := range []struct {
		name        string
		change      func() error
		wantChanged bool
		wantTool    bool
	}{
		{name: "clearing no goal", change: s.ClearGoal},
		{name: "the first goal", change: setGoal("first"), wantChanged: true, wantTool: true},
		{name: "another goal", change: setGoal("second"), wantTool: true},
		{name: "a finished goal", change: func() error {
			s.setGoalTerminal(goal.StatusComplete, "")
			return nil
		}, wantTool: true},
		{name: "a goal after a finished one", change: setGoal("third"), wantTool: true},
		{name: "clearing the goal", change: s.ClearGoal, wantChanged: true},
	} {
		if err := step.change(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		lists, current := announced(), s.sessionToolInfos()
		if got := hasGoalTool(current); got != step.wantTool {
			t.Fatalf("%s: the session lists the goal's tool = %v, want %v", step.name, got, step.wantTool)
		}
		switch {
		case !step.wantChanged && len(lists) != 0:
			t.Errorf("%s: announced %d tool lists although none changed", step.name, len(lists))
		case step.wantChanged && (len(lists) != 1 || !slices.Equal(lists[0], current)):
			t.Errorf("%s: announced tool lists = %+v, want once %+v", step.name, lists, current)
		}
	}
}
