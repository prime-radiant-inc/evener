package hostprovision

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

// TestSubsetProvidersTOML_KeepsOnlyRequestedRows pins the subset: the named
// providers travel, the default and globs travel only when asked, and every
// other authored row is left behind. Naming an absent provider is an error.
func TestSubsetProvidersTOML_KeepsOnlyRequestedRows(t *testing.T) {
	src := &registry.Layer{
		Default: "alpha",
		Providers: map[string]registry.Provider{
			"alpha": {Base: "openai"},
			"beta":  {Base: "anthropic"},
			"gamma": {Base: "openai"},
		},
		TopGlobs: map[string]registry.Model{"*": {}},
	}
	rendered, err := SubsetProvidersTOML(src, []string{"alpha", "gamma"}, true, true)
	if err != nil {
		t.Fatalf("SubsetProvidersTOML: %v", err)
	}
	parsed, err := registry.ParseConfig([]byte(rendered))
	if err != nil {
		t.Fatalf("the subset does not load back: %v\n%s", err, rendered)
	}
	if len(parsed.Providers) != 2 || parsed.Providers["alpha"].Base != "openai" || parsed.Providers["gamma"].Base != "openai" {
		t.Fatalf("subset providers = %+v, want alpha and gamma only", parsed.Providers)
	}
	if _, ok := parsed.Providers["beta"]; ok {
		t.Fatal("the subset carried an unrequested provider")
	}
	if parsed.Default != "alpha" {
		t.Fatalf("subset default = %q, want alpha", parsed.Default)
	}
	if len(parsed.TopGlobs) != 1 {
		t.Fatalf("subset top globs = %v, want the requested globs", parsed.TopGlobs)
	}

	rendered, err = SubsetProvidersTOML(src, []string{"alpha"}, false, false)
	if err != nil {
		t.Fatalf("SubsetProvidersTOML without default or globs: %v", err)
	}
	parsed, err = registry.ParseConfig([]byte(rendered))
	if err != nil {
		t.Fatalf("the minimal subset does not load back: %v\n%s", err, rendered)
	}
	if parsed.Default != "" || len(parsed.TopGlobs) != 0 {
		t.Fatalf("minimal subset carried default %q globs %v", parsed.Default, parsed.TopGlobs)
	}

	if _, err := SubsetProvidersTOML(src, []string{"missing"}, false, false); err == nil {
		t.Fatal("SubsetProvidersTOML accepted a provider the layer does not hold")
	}
	if _, err := SubsetProvidersTOML(nil, nil, false, false); err == nil {
		t.Fatal("SubsetProvidersTOML accepted a nil layer")
	}
}

// TestReadUserSkillFiles_ReturnsContentsAndAdmitsOnlyTheManifestLink pins the
// payload reader: file bodies and exec bits travel, an immediate-child skill
// directory symlink is followed, a root SKILL.md symlink is admitted, and any
// other symlink is refused instead of silently omitted.
func TestReadUserSkillFiles_ReturnsContentsAndAdmitsOnlyTheManifestLink(t *testing.T) {
	configRoot := t.TempDir()
	skillDir := filepath.Join(configRoot, "skills", "review")
	if err := os.MkdirAll(filepath.Join(skillDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("skill body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(skillDir, "bin", "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	files, err := ReadUserSkillFiles(configRoot, "review")
	if err != nil {
		t.Fatalf("ReadUserSkillFiles: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("files = %+v, want SKILL.md and bin/run.sh", files)
	}
	byPath := map[string]SkillFile{}
	for _, file := range files {
		byPath[file.RelPath] = file
	}
	if string(byPath["SKILL.md"].Content) != "skill body\n" || byPath["SKILL.md"].Executable {
		t.Fatalf("SKILL.md = %+v, want its body without the exec bit", byPath["SKILL.md"])
	}
	if !byPath["bin/run.sh"].Executable || !strings.Contains(string(byPath["bin/run.sh"].Content), "echo ok") {
		t.Fatalf("bin/run.sh = %+v, want its body with the exec bit", byPath["bin/run.sh"])
	}

	// A nested symlink is refused.
	if err := os.Symlink(filepath.Join(skillDir, "SKILL.md"), filepath.Join(skillDir, "bin", "link.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadUserSkillFiles(configRoot, "review"); err == nil {
		t.Fatal("ReadUserSkillFiles accepted a nested symlink")
	}
	if err := os.Remove(filepath.Join(skillDir, "bin", "link.md")); err != nil {
		t.Fatal(err)
	}

	// The skill directory itself may be an immediate-child symlink.
	dotfiles := filepath.Join(t.TempDir(), "dotfiles-skill")
	if err := os.MkdirAll(dotfiles, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dotfiles, "SKILL.md"), []byte("linked body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dotfiles, filepath.Join(configRoot, "skills", "linked")); err != nil {
		t.Fatal(err)
	}
	linked, err := ReadUserSkillFiles(configRoot, "linked")
	if err != nil {
		t.Fatalf("ReadUserSkillFiles over an immediate-child symlink: %v", err)
	}
	if len(linked) != 1 || string(linked[0].Content) != "linked body\n" {
		t.Fatalf("linked skill files = %+v, want the target's SKILL.md", linked)
	}

	// A root SKILL.md symlink is admitted.
	manifestTarget := filepath.Join(t.TempDir(), "manifest.md")
	if err := os.WriteFile(manifestTarget, []byte("manifest body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestSkill := filepath.Join(configRoot, "skills", "manifest-link")
	if err := os.MkdirAll(manifestSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(manifestTarget, filepath.Join(manifestSkill, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	manifestFiles, err := ReadUserSkillFiles(configRoot, "manifest-link")
	if err != nil {
		t.Fatalf("ReadUserSkillFiles over a root manifest symlink: %v", err)
	}
	if len(manifestFiles) != 1 || string(manifestFiles[0].Content) != "manifest body\n" {
		t.Fatalf("manifest-link files = %+v, want the target's body", manifestFiles)
	}
}
