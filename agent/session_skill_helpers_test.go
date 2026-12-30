package agent

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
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
