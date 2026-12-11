package agent

import (
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/skill"
)

// Read_file-only sessions are told to load a bundled skill by reading its
// advertised bundled:// SKILL.md path. That path has no filesystem location, so
// read_file must serve the embedded body directly.
func TestReadFileServesAdvertisedBundledSkill(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	s.reg.Remove("use_skill")
	if s.reg.Get("use_skill") != nil {
		t.Fatal("use_skill is still registered")
	}
	before := bundledSkillCacheTempEntries(t)

	const source = "bundled://building-js-workbenches/SKILL.md"
	descriptor, ok := s.skills.Entries["building-js-workbenches"]
	if !ok {
		t.Fatal("catalog lacks building-js-workbenches")
	}
	loaded, _, err := skill.Load(descriptor)
	if err != nil {
		t.Fatalf("loading embedded skill: %v", err)
	}
	marker, _, _ := strings.Cut(strings.TrimSpace(loaded.Body), "\n")
	res := s3cov_exec(t, s, "read_file", `{"file_path":"`+source+`"}`)
	if res.IsError {
		t.Fatalf("read_file(%s): %s", source, res.Output)
	}
	if !strings.Contains(res.Output, marker) {
		t.Fatalf("read_file(%s) did not return the embedded body: %q", source, res.Output)
	}
	for name := range bundledSkillCacheTempEntries(t) {
		if !before[name] {
			t.Fatalf("read_file created temp cache entry %q", name)
		}
	}

	// The launch prompt omits auto-disclosed guide skills, so their paths are
	// not advertised and stay outside read_file's bundled source access.
	guide := s3cov_exec(t, s, "read_file", `{"file_path":"bundled://using-code-mode/SKILL.md"}`)
	if !guide.IsError {
		t.Fatalf("read_file served an unadvertised bundled guide: %q", guide.Output)
	}
}

func bundledSkillCacheTempEntries(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatalf("ReadDir(os.TempDir()): %v", err)
	}
	out := make(map[string]bool)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "evener-skills-") {
			out[entry.Name()] = true
		}
	}
	return out
}
