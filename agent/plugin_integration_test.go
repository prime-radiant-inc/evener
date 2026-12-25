package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// --- initPlugins tests ---

// initPlugins merges the skills, agents and hooks of every configured plugin
// into the session, each under its own plugin's name.
func TestInitPlugins_MergesEveryPlugin(t *testing.T) {
	t.Parallel()
	var dirs []string
	for _, name := range []string{"plugin-a", "plugin-b"} {
		dir := makePluginDir(t, name)
		for file, content := range map[string]string{
			"skills/helper/SKILL.md": "---\nname: helper\ndescription: test\n---\nbody",
			"agents/helper.md":       "---\nname: helper\ndescription: A helper agent\n---\nYou are a helper.",
			"hooks/hooks.json":       `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"echo ` + name + `"}]}]}}`,
		} {
			path := filepath.Join(dir, file)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		dirs = append(dirs, dir)
	}
	sess := newSession(t, withConfig(SessionConfig{PluginDirs: dirs}))

	var commands []string
	for _, hook := range sess.hookRunner.MatchHooks(plugin.HookPreToolUse, "Write") {
		commands = append(commands, hook.Command)
	}
	for _, name := range []string{"plugin-a", "plugin-b"} {
		if _, ok := sess.skills.Entries[name+":helper"]; !ok {
			t.Errorf("session skills lack %s:helper: %v", name, keys(sess.skills.Entries))
		}
		if _, ok := sess.pluginAgents[name+":helper"]; !ok {
			t.Errorf("session agents lack %s:helper: %v", name, keys(sess.pluginAgents))
		}
		if !slices.Contains(commands, "echo "+name) {
			t.Errorf("session hooks lack %s's: %v", name, commands)
		}
	}
}

// TestResume_DualFlavorPlugin_DoesNotReinject is the regression guard for the
// using-superpowers re-read on resume (session 01KVYB5S...). The superpowers
// plugin ships BOTH a .claude-plugin manifest (hooks.json, SessionStart matcher
// startup|clear|compact — resume excluded) and a .codex-plugin manifest
// (hooks-codex.json, matcher startup|resume|clear — resume INCLUDED). evener must
// load the Claude flavor, so resuming an existing session does NOT re-fire the
// SessionStart hook. With the old .codex-plugin-first precedence this delivered
// the bootstrap again on every resume.
func TestResume_DualFlavorPlugin_DoesNotReinject(t *testing.T) {
	t.Parallel()
	dir := makePluginDir(t, "dual-flavor") // writes .claude-plugin/plugin.json
	// Claude default hooks: resume excluded.
	hooksDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"),
		[]byte(`{"hooks":{"SessionStart":[{"matcher":"startup|clear|compact","hooks":[{"type":"command","command":"echo claude-bootstrap"}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}
	// Codex flavor: resume included (the trap). evener must not pick this.
	codexDir := filepath.Join(dir, ".codex-plugin")
	if err := os.MkdirAll(codexDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "plugin.json"),
		[]byte(`{"name":"dual-flavor-codex","hooks":"./hooks/hooks-codex.json"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks-codex.json"),
		[]byte(`{"hooks":{"SessionStart":[{"matcher":"startup|resume|clear","hooks":[{"type":"command","command":"echo codex-bootstrap"}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	client.Register(adapter)
	workDir := t.TempDir()
	stateDir := t.TempDir()
	cfg := SessionConfig{PluginDirs: []string{dir}, StateDir: stateDir}

	fresh, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// Fresh startup fires the Claude bootstrap exactly once.
	if got := fresh.SteeringQueueSnapshot(); len(got) != 1 || got[0].Text != "<SYSTEM-REMINDER>claude-bootstrap</SYSTEM-REMINDER>" {
		t.Fatalf("fresh bootstrap steering = %+v, want claude-bootstrap (Claude flavor must load)", got)
	}
	fresh.appendTurn(schema.TurnUserInput, llm.User("hello"))
	fresh.Close()

	meta := schema.SessionMeta{ID: fresh.id, ProfileID: "openai", Model: "gpt-5.2", Config: cfg.toSnapshot(), TurnCount: 1}
	restored, err := RestoreSessionFromMeta(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workDir), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()
	// A resume leaves its SessionStart hooks to the next user turn.
	if _, err := restored.ProcessInput(t.Context(), "carry on", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) == 0 {
		t.Fatal("the resumed turn made no request")
	}
	for _, msg := range requests[0].Messages {
		if strings.Contains(msg.Text(), "-bootstrap") {
			t.Fatalf("resume re-fired a SessionStart hook (re-injection): %q", msg.Text())
		}
	}
}

// loadPluginDirs loads every dir as a plugin and fails the test if any is
// skipped.
func loadPluginDirs(t *testing.T, dirs []string) []plugin.Instance {
	t.Helper()
	plugins, skipped := plugin.LoadAllFailSoft(dirs)
	if len(skipped) != 0 {
		t.Fatalf("plugins skipped: %+v", skipped)
	}
	return plugins
}

// TestPluginLoadedData_PopulatedByInitPlugins verifies that the PLUGIN_LOADED
// event emitted by initPlugins correctly reflects the actual plugin content —
// name, dir, skill count, agent count, and manifest flavor. This exercises the
// production mapping in session_init.go, not just struct field reads.
func TestPluginLoadedData_PopulatedByInitPlugins(t *testing.T) {
	t.Parallel()
	dir := makePluginDir(t, "count-plugin")

	// Add 2 skills.
	for _, name := range []string{"alpha", "beta"} {
		sd := filepath.Join(dir, "skills", name)
		if err := os.MkdirAll(sd, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sd, "SKILL.md"),
			[]byte("---\nname: "+name+"\ndescription: test\n---\nbody"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Add 1 agent.
	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "helper.md"),
		[]byte("---\nname: helper\ndescription: A helper agent\nmodel: gpt-4\ncolor: blue\n---\nYou are a helper."), 0644); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient()
	workDir := t.TempDir()
	cfg := SessionConfig{PluginDirs: []string{dir}}
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.Close()

	var got *events.PluginLoadedData
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.PluginLoadedData); ok && d.Name == "count-plugin" {
			got = &d
		}
	}
	if got == nil {
		t.Fatal("no PLUGIN_LOADED event emitted for count-plugin")
	}
	if got.Name != "count-plugin" {
		t.Errorf("Name = %q, want %q", got.Name, "count-plugin")
	}
	if got.Dir != dir {
		t.Errorf("Dir = %q, want %q", got.Dir, dir)
	}
	if got.SkillCount != 2 {
		t.Errorf("SkillCount = %d, want 2", got.SkillCount)
	}
	if got.AgentCount != 1 {
		t.Errorf("AgentCount = %d, want 1", got.AgentCount)
	}
	if got.ManifestFlavor != "claude" {
		t.Errorf("ManifestFlavor = %q, want %q", got.ManifestFlavor, "claude")
	}
}
