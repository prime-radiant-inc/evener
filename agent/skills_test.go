package agent

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/skill"
)

// writeSkillDirect writes a SKILL.md directly into <dir>/<name>/SKILL.md.
// Use for extra dirs where the dir itself is the skills directory.
func writeSkillDirect(t *testing.T, dir, name, content string) {
	t.Helper()
	skillDir := filepath.Join(dir, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// writeSkillMD writes a SKILL.md into <dir>/skills/<name>/SKILL.md.
// Use for project directories where skills live in a skills/ subdirectory.
func writeSkillMD(t *testing.T, dir, name, content string) {
	t.Helper()
	skillDir := filepath.Join(dir, "skills", name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// discoverProjectSkills returns the available skills Discover finds for env and
// extraDirs outside the bundled set, keyed by catalog name.
func discoverProjectSkills(t *testing.T, env execenv.ExecutionEnvironment, extraDirs ...string) map[string]skill.SkillMeta {
	t.Helper()
	out := map[string]skill.SkillMeta{}
	for name, d := range skill.Discover(env, skill.DiscoverOptions{ExtraDirs: extraDirs}).Entries {
		if d.Unavailable || d.Bundled {
			continue
		}
		out[name] = d.Meta
	}
	return out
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
