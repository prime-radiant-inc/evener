package branch_test

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/transcriptindex"
)

func promptParent(t *testing.T, stateDir, marker string, manager bool) (*agent.Session, int) {
	t.Helper()
	parent := newParent(t, agent.SessionConfig{
		StateDir: stateDir, MaxSubagentDepth: 2, Manager: manager,
		ForceRealIO: true, UserInstructionOverride: marker,
	})
	if _, err := parent.ProcessInput(t.Context(), "fork me", nil); err != nil {
		t.Fatal(err)
	}
	entries := storedTranscript(t, stateDir, parent.ID()).Entries
	return parent, userInputPosition(t, entries, "fork me")
}

func TestRootForkReusesParentSystemPromptVerbatim(t *testing.T) {
	t.Parallel()
	const rootMarker = "PARENT_LAUNCH_PROMPT_9c17"
	// The child keeps the parent's launch prompt and environment baseline only
	// while it is the same role. Each case names what makes it a different one;
	// `reconfigure` is the --resume-with selection, which reaches the same writer.
	// The marker keeps every assertion off template prose.
	for _, tc := range []struct {
		name   string
		opts   []agent.ForkOption
		resave func(*schema.SessionMeta)
		resume *schema.ConfigSnapshot
		shares bool
	}{
		{name: "root-to-root", shares: true},
		{name: "same-provider-model-override", opts: []agent.ForkOption{agent.WithForkModel("openai", "gpt-5.4")}, shares: true},
		{name: "manager", resave: func(m *schema.SessionMeta) { m.Manager, m.Config.Manager = true, true }},
		{name: "delegate", resave: func(m *schema.SessionMeta) { m.IsSubagent = true }},
		{name: "agent-reselected", resume: &schema.ConfigSnapshot{AgentName: "other-agent"}},
		{name: "plugins-reselected", resume: &schema.ConfigSnapshot{PluginDirs: []string{"/plugins/fresh"}}},
		{name: "cross-provider-model-override", opts: []agent.ForkOption{agent.WithForkModel("anthropic", "claude-opus-4-5")}, shares: false},
	} {
		stateDir := t.TempDir()
		parent, divergence := promptParent(t, stateDir, rootMarker, false)
		parentID, launchPrompt, baseline := parent.ID(), parent.SystemPrompt(), parent.Meta().LaunchEnvBaseline
		if tc.resave != nil {
			parent.Close()
			meta := loadMeta(t, stateDir, parentID)
			tc.resave(&meta)
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatalf("SaveSessionMeta(parent): %v", err)
			}
		}
		var childID string
		var err error
		if tc.resume != nil {
			childID, err = agent.AsideSessionWithConfig(stateDir, parentID, *tc.resume)
		} else {
			childID, err = agent.ForkSession(stateDir, parentID, divergence, "forked", "", tc.opts...)
		}
		if err != nil {
			t.Fatalf("%s: fork: %v", tc.name, err)
		}
		childMeta := loadMeta(t, stateDir, childID)
		want, wantBaseline := launchPrompt, baseline
		if !tc.shares {
			want, wantBaseline = "", envctx.Snapshot{}
		}
		if hdr := storedTranscript(t, stateDir, childID).Header; hdr.SystemPrompt != want {
			t.Fatalf("%s fork recorded %q, want %q", tc.name, hdr.SystemPrompt, want)
		} else if childMeta.LaunchEnvBaseline != wantBaseline {
			t.Fatalf("%s fork baseline = %+v, want %+v", tc.name, childMeta.LaunchEnvBaseline, wantBaseline)
		}
		if tc.shares && !strings.Contains(want, rootMarker) {
			t.Fatalf("setup: the inherited prompt does not carry the fixture marker:\n%s", want)
		}
	}
}

// A role- or plugin-changing fork starts with an empty transcript header, so
// only the session meta can say which prompt it launched with. The meta write
// must land by the time the restored session is exposed: a history read opened
// before the first turn computes its prelude once, at open, and a later save
// arrives too late for that handle.
func TestResumedForkFirstHistoryReadCarriesTheLaunchPrompt(t *testing.T) {
	t.Parallel()
	const parentPromptMarker = "MANAGER_PARENT_PROMPT_MARKER_8b41"
	stateDir := t.TempDir()

	parent, divergence := promptParent(t, stateDir, parentPromptMarker, true)
	parentID, parentPrompt := parent.ID(), parent.SystemPrompt()
	parent.Close()

	childID, err := agent.ForkSession(stateDir, parentID, divergence, "forked from manager", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if hdr := storedTranscript(t, stateDir, childID).Header; hdr.SystemPrompt != "" {
		t.Fatalf("setup: fork header prompt = %q, want none", hdr.SystemPrompt)
	}
	childMeta := loadMeta(t, stateDir, childID)
	if childMeta.LaunchSystemPrompt != "" {
		t.Fatalf("setup: fork meta already saved LaunchSystemPrompt %q", childMeta.LaunchSystemPrompt)
	}

	// An ordinary same-model resume, then a history read before any turn.
	restored := restoreBranch(t, stateDir, childMeta)
	launchPrompt := restored.SystemPrompt()
	if launchPrompt == "" || launchPrompt == parentPrompt {
		t.Fatalf("setup: restored prompt = %q, want the child's own non-empty prompt", launchPrompt)
	}

	saved := loadMeta(t, stateDir, childID)
	if saved.LaunchSystemPrompt != launchPrompt {
		t.Fatalf("restored fork meta LaunchSystemPrompt = %q, want the rendered prompt %q persisted before the session is exposed", saved.LaunchSystemPrompt, launchPrompt)
	}

	if item := indexPreludeSystemPrompt(t, stateDir, childID); item.Text != launchPrompt {
		t.Fatalf("first history read prelude = %q, want the launch prompt %q", item.Text, launchPrompt)
	}
}

// A fork that inherits its parent's prompt records it in the transcript header.
// The header stays authoritative: the prelude must show it, never a meta
// fallback.
func TestResumedForkFirstHistoryReadKeepsHeaderLaunchPrompt(t *testing.T) {
	t.Parallel()
	const marker = "INHERITING_FORK_PROMPT_MARKER_c510"
	stateDir := t.TempDir()

	parent, divergence := promptParent(t, stateDir, marker, false)
	parentID, parentPrompt := parent.ID(), parent.SystemPrompt()
	parent.Close()

	childID, err := agent.ForkSession(stateDir, parentID, divergence, "forked", "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if hdr := storedTranscript(t, stateDir, childID).Header; hdr.SystemPrompt != parentPrompt {
		t.Fatalf("setup: fork header prompt = %q, want the inherited parent prompt", hdr.SystemPrompt)
	}
	childMeta := loadMeta(t, stateDir, childID)

	restoreBranch(t, stateDir, childMeta)

	if item := indexPreludeSystemPrompt(t, stateDir, childID); item.Text != parentPrompt {
		t.Fatalf("first history read prelude = %q, want the header prompt %q", item.Text, parentPrompt)
	}
}

// indexPreludeSystemPrompt reads the session's system prelude through the
// transcript index, the way a history read does.
func indexPreludeSystemPrompt(t *testing.T, stateDir, id string) appwire.ThreadItem {
	t.Helper()
	path := schema.SessionTranscriptPath(stateDir, id)
	index, err := transcriptindex.Open(path, transcriptindex.DirFor(path))
	if err != nil {
		t.Fatalf("transcriptindex.Open: %v", err)
	}
	t.Cleanup(func() { _ = index.Close() })
	window, err := index.Latest(10)
	if err != nil {
		t.Fatalf("index.Latest: %v", err)
	}
	for _, candidate := range window.Candidates {
		if candidate.TurnID == appwire.SystemPreludeTurnID && candidate.Item.EventKind == appwire.ThreadItemEventKindSystemPrompt {
			return candidate.Item
		}
	}
	t.Fatalf("no system prelude item in the first read of %d candidates: %+v", len(window.Candidates), window.Candidates)
	return appwire.ThreadItem{}
}
