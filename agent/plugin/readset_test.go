package plugin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Validation reads manifest-declared agents and commands and hook configs
// wherever they resolve, including outside the plugin directory through
// overrides, ${CLAUDE_PLUGIN_ROOT} expansion, and symlinks. LoadWithReadSet
// records those paths; MCP warnings and skill discovery cannot change Broken,
// so their inputs are deliberately absent from the read set.
func TestLoadWithReadSetRecordsOutsideValidationReads(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := filepath.Join(root, "installed")
	shared := filepath.Join(root, "shared")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}

	helper := filepath.Join(shared, "helper.md")
	validHelper := []byte("---\nname: helper\ndescription: helps\n---\nbody\n")
	if err := os.WriteFile(helper, validHelper, 0o644); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(shared, "hooks.json")
	if err := os.WriteFile(hooks, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	mcpConfig := filepath.Join(pluginDir, ".mcp.json")
	if err := os.WriteFile(mcpConfig, []byte(`{"mcpServers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(shared, "skills", "s")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("---\nname: s\ndescription: d\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(shared, "skills"), filepath.Join(pluginDir, "skills")); err != nil {
		t.Fatal(err)
	}

	relHelper, err := filepath.Rel(pluginDir, helper)
	if err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(shared, "missing.md")
	relMissing, err := filepath.Rel(pluginDir, missing)
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"name":"widget","version":"1.0.0","agents":[%q],"commands":[%q],"hooks":"${CLAUDE_PLUGIN_ROOT}/../shared/hooks.json"}`, relHelper, relMissing)
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	_, reads, err := LoadWithReadSet(pluginDir)
	if err != nil {
		t.Fatalf("LoadWithReadSet: %v", err)
	}
	byPath := map[string]ReadStamp{}
	for _, read := range reads {
		byPath[read.Path] = read
	}
	wantPaths := []string{
		helper,
		pluginDir + "/../shared/hooks.json",
	}
	for _, path := range wantPaths {
		stamp, ok := byPath[path]
		if !ok || !stamp.Exists {
			t.Fatalf("read set lacks existing outside path %q: %+v", path, reads)
		}
	}
	if stamp := byPath[missing]; stamp.Exists || stamp.StatError != "not-exist" {
		t.Fatalf("missing path stamp = %+v, want a missing identity", stamp)
	}
	if _, ok := byPath[mcpConfig]; ok {
		t.Fatalf("read set recorded MCP config %q, whose warnings cannot change Broken: %+v", mcpConfig, reads)
	}
	if _, ok := byPath[filepath.Join(pluginDir, "skills", "s", "SKILL.md")]; ok {
		t.Fatalf("read set recorded a skill path, whose discovery cannot change Broken: %+v", reads)
	}

	// A broken outside component fails validation but still returns the read
	// set naming that path, so the gate can cache and later clear the broken
	// answer when the file changes.
	if err := os.WriteFile(helper, []byte("not an agent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	brokenInstance, brokenReads, err := LoadWithReadSet(pluginDir)
	if err != nil {
		t.Fatalf("LoadWithReadSet: %v", err)
	}
	if len(brokenInstance.SkippedComponents) == 0 {
		t.Fatal("LoadWithReadSet did not skip a broken outside agent")
	}
	var found bool
	for _, read := range brokenReads {
		if read.Path == helper && read.Exists {
			found = true
		}
	}
	if !found {
		t.Fatalf("broken LoadWithReadSet error read set = %+v, want the outside helper path", brokenReads)
	}
}

func TestLoadWithReadSetReturnsReadSetOnLoadError(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := filepath.Join(root, "installed")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(root, "hooks.json")
	if err := os.WriteFile(hooks, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"widget","version":"1.0.0","hooks":"${CLAUDE_PLUGIN_ROOT}/../hooks.json"}`
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	_, reads, err := LoadWithReadSet(pluginDir)
	if err == nil {
		t.Fatal("LoadWithReadSet accepted a malformed hooks file")
	}
	var found bool
	for _, read := range reads {
		if read.Path == pluginDir+"/../hooks.json" && read.Exists {
			found = true
		}
	}
	if !found {
		t.Fatalf("LoadWithReadSet error read set = %+v, want the failing hooks path", reads)
	}
}

func TestLoadWithReadSetRecordsManifestFallback(t *testing.T) {
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(resolved, ".codex-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	codexManifest := filepath.Join(resolved, ".codex-plugin", "plugin.json")
	if err := os.WriteFile(codexManifest, []byte(`{"name":"widget","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	instance, reads, err := LoadWithReadSet(resolved)
	if err != nil {
		t.Fatalf("LoadWithReadSet: %v", err)
	}
	if instance.ManifestFlavor != "codex" || instance.ManifestPath != codexManifest {
		t.Fatalf("LoadWithReadSet manifest = flavor %q path %q, want codex at %q", instance.ManifestFlavor, instance.ManifestPath, codexManifest)
	}
	byPath := map[string]ReadStamp{}
	for _, read := range reads {
		byPath[read.Path] = read
	}
	claudeManifest := filepath.Join(resolved, ".claude-plugin", "plugin.json")
	if stamp := byPath[claudeManifest]; stamp.Exists || stamp.StatError != "not-exist" {
		t.Fatalf("missing Claude manifest stamp = %+v, want a missing identity", stamp)
	}
	if stamp := byPath[codexManifest]; !stamp.Exists {
		t.Fatalf("Codex manifest stamp = %+v, want an existing identity", stamp)
	}
}

func TestLoadWithReadSetRecordsStatErrorClasses(t *testing.T) {
	root := t.TempDir()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := filepath.Join(resolvedRoot, "installed")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(resolvedRoot, "blocked", "helper.md")
	rel, err := filepath.Rel(pluginDir, outside)
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"name":"widget","version":"1.0.0","agents":[%q]}`, rel)
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	stampForOutside := func() ReadStamp {
		t.Helper()
		_, reads, _ := LoadWithReadSet(pluginDir)
		for _, read := range reads {
			if read.Path == outside {
				return read
			}
		}
		t.Fatalf("read set lacks %q: %+v", outside, reads)
		return ReadStamp{}
	}

	if stamp := stampForOutside(); stamp.Exists || stamp.StatError != "not-exist" {
		t.Fatalf("missing outside component stamp = %+v, want not-exist", stamp)
	}

	if err := os.WriteFile(filepath.Join(resolvedRoot, "blocked"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if stamp := stampForOutside(); stamp.Exists || stamp.StatError != "not-directory" {
		t.Fatalf("ENOTDIR outside component stamp = %+v, want not-directory", stamp)
	}
	if err := os.Remove(filepath.Join(resolvedRoot, "blocked")); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Dir(outside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, outside); err != nil {
		t.Fatal(err)
	}
	if stamp := stampForOutside(); stamp.Exists || stamp.StatError != "loop" {
		t.Fatalf("ELOOP outside component stamp = %+v, want loop", stamp)
	}
}

func TestStatErrorClass(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{nil, ""},
		{fs.ErrNotExist, "not-exist"},
		{fs.ErrPermission, "permission"},
		{syscall.ENOTDIR, "not-directory"},
		{syscall.ELOOP, "loop"},
		{errors.New("other"), "error"},
	}
	for _, tc := range cases {
		if got := StatErrorClass(tc.err); got != tc.want {
			t.Errorf("StatErrorClass(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
