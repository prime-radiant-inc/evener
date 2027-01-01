package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// Discovery resolves symlinks for project and plugin directories. Tests that
// compare reported sources and base directories need the same path spelling.
func skillFixtureRoot(t *testing.T) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}

// isolateSkillHomes returns the user-config root for a session that also
// scans project, plugin and home skills.
func isolateSkillHomes(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return filepath.Join(config, "evener")
}

// writeSkillDirect writes a SKILL.md directly into <dir>/<name>/SKILL.md.
// Use for extra dirs where the dir itself is the skills directory.
func writeSkillDirect(t *testing.T, dir, name, content string) string {
	t.Helper()
	skillDir := filepath.Join(dir, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	source := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(source, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return source
}

// writeSkillMD writes a SKILL.md into <dir>/skills/<name>/SKILL.md.
// Use for project directories where skills live in a skills/ subdirectory.
func writeSkillMD(t *testing.T, dir, name, content string) string {
	t.Helper()
	return writeSkillDirect(t, filepath.Join(dir, "skills"), name, content)
}

// writeOpaqueSkill writes the standard opaque skill fixture under root and
// returns its complete instruction body and source path.
func writeOpaqueSkill(t *testing.T, root string) (body, source string) {
	t.Helper()
	body = strings.Repeat("BODY_7f2a\n", 64)
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\n"+body)
	return body, filepath.Join(root, "skills", "opaque", "SKILL.md")
}

// newOpaqueSkillProject creates a canonical Git project root carrying the
// standard opaque skill fixture.
func newOpaqueSkillProject(t *testing.T) (root, body, source string) {
	t.Helper()
	root = skillFixtureRoot(t)
	markGitRoot(t, root)
	body, source = writeOpaqueSkill(t, root)
	return root, body, source
}

// newAnthropicSkillSession starts a real session over root against a scripted
// provider adapter with the anthropic test profile.
func newAnthropicSkillSession(t *testing.T, adapter *agenttest.ScriptedAdapter, root string, opts ...sessionOpt) *Session {
	t.Helper()
	base := []sessionOpt{
		withAdapter(adapter),
		withDir(root),
		withProfile(newAnthropicProfile("claude-test")),
	}
	return newSession(t, append(base, opts...)...)
}

// newSingleRoundSkillAdapter scripts one use_skill call and the final reply
// for a provider-boundary skill round.
func newSingleRoundSkillAdapter() *agenttest.ScriptedAdapter {
	return newSingleRoundNamedSkillAdapter("opaque")
}

// newSingleRoundNamedSkillAdapter scripts one use_skill call for name and the
// final reply for a provider-boundary skill round.
func newSingleRoundNamedSkillAdapter(name string) *agenttest.ScriptedAdapter {
	calls := 0
	return &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		calls++
		if calls == 1 {
			return agenttest.ToolCallResponse(useSkillCall("skill-1", name))
		}
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
}

// newRepeatedSkillAdapter scripts a use_skill call and final reply for each
// input round, numbering the tool calls across rounds.
func newRepeatedSkillAdapter() *agenttest.ScriptedAdapter {
	calls := 0
	return &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		calls++
		if calls%2 == 1 {
			return agenttest.ToolCallResponse(useSkillCall("skill-"+strconv.Itoa((calls+1)/2), "opaque"))
		}
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
}

// newCommunicateOnlySkillAdapter returns a scripted adapter that finishes each
// provider round without tool calls.
func newCommunicateOnlySkillAdapter() *agenttest.ScriptedAdapter {
	return &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
}

// newSkillPublicationSession starts a real-fold fixture with metadata under a
// fresh StateDir, session naming silenced, and twenty numbered turns seeded.
func newSkillPublicationSession(t *testing.T, provider string, responder func(llm.Request) llm.Response) (*Session, string) {
	t.Helper()
	stateDir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, provider, responder,
		withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: stateDir}))
	disableSessionNaming(s)
	seedNumberedSessionHistory(t, s, 20)
	return s, stateDir
}

// newStateDirSkillSession starts a default test session with metadata persisted
// under a fresh StateDir.
func newStateDirSkillSession(t *testing.T) (*Session, string) {
	t.Helper()
	stateDir := t.TempDir()
	return newSession(t, withConfig(SessionConfig{StateDir: stateDir})), stateDir
}

// newUserSkillProject isolates home and config roots and returns the user
// skill directory plus a marked Git project root.
func newUserSkillProject(t *testing.T) (user, project string) {
	t.Helper()
	user = isolateSkillHomes(t)
	project = t.TempDir()
	markGitRoot(t, project)
	return user, project
}

// newSkillDiscoverySession starts a session that skips Git snapshots for
// discovery-only checks.
func newSkillDiscoverySession(t *testing.T, project string, cfg SessionConfig) *Session {
	t.Helper()
	cfg.testOnly = testConfig{skipGitSnapshot: true}
	sess, err := NewSession(llm.NewClient(), newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(project), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

// loadSkillBody loads meta through skill.Load under its own name and returns
// the instruction body.
func loadSkillBody(meta skill.SkillMeta) (string, error) {
	loaded, _, err := skill.Load(skill.Descriptor{CatalogName: meta.Name, Meta: meta})
	if err != nil {
		return "", err
	}
	return loaded.Body, nil
}

func userMessageTexts(req llm.Request) []string {
	var out []string
	for _, msg := range req.Messages {
		if msg.Role == llm.RoleUser {
			out = append(out, msg.Text())
		}
	}
	return out
}

func opaqueReloadSelection() schema.SkillReloadSelection {
	return schema.SkillReloadSelection{State: "valid", Names: []string{"opaque"}}
}

// breakSessionMetaPath replaces the session's real meta.json path with a
// directory so the real filesystem refuses every subsequent metadata write,
// and returns the repair that restores writability.
func breakSessionMetaPath(t *testing.T, s *Session) func() {
	t.Helper()
	metaPath := schema.SessionMetaPath(s.stateDir, s.Meta().ID)
	if err := os.Remove(metaPath); err != nil {
		t.Fatalf("remove meta file: %v", err)
	}
	if err := os.Mkdir(metaPath, 0o755); err != nil {
		t.Fatalf("break meta path: %v", err)
	}
	return func() { _ = os.Remove(metaPath) }
}

// Each restart reads the latest saved metadata. Some tests restore twice
// across a retry while the original session is still alive.
func restartSkillSession(t *testing.T, root, stateDir, id string) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	restored := restoreSkillSession(t, root, stateDir, meta)
	t.Cleanup(restored.Close)
	return restored
}

// The caller chooses whether the original skill directory remains discoverable
// and owns the lifetime of the restored session.
func restoreSkillSession(t *testing.T, root, stateDir string, meta schema.SessionMeta) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	restored, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(root), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	return restored
}
