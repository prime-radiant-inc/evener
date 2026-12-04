package hostprovision

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func FuzzValidateSkillPayload(f *testing.F) {
	f.Add("alpha", "SKILL.md", "# alpha", false, false)
	f.Add("..", "../escape", "x", false, false)
	f.Add("deep", "a/b/c/d/e/f/g/h/i", "x", true, true)
	f.Add("", "/absolute", "", true, false)

	f.Fuzz(func(t *testing.T, name, relPath, content string, executable, overwrite bool) {
		if len(content) > MaxSkillFileBytes {
			content = content[:MaxSkillFileBytes]
		}
		root := t.TempDir()
		outcomes, err := ApplyUserSkills(root, []SkillWrite{{
			Name:      name,
			Files:     []SkillFile{{RelPath: relPath, Content: []byte(content), Executable: executable}},
			Overwrite: overwrite,
		}})
		if err != nil {
			t.Fatalf("ApplyUserSkills returned a fatal error: %v", err)
		}
		if len(outcomes) != 1 {
			t.Fatalf("got %d outcomes, want 1", len(outcomes))
		}
		skillsRoot := filepath.Join(root, "skills")
		if _, statErr := os.Stat(skillsRoot); statErr == nil {
			err := filepath.WalkDir(skillsRoot, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				rel, err := filepath.Rel(skillsRoot, path)
				if err != nil {
					return err
				}
				if rel == "." {
					return nil
				}
				if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					t.Fatalf("apply wrote outside the skills root: %q", rel)
				}
				if strings.HasPrefix(d.Name(), ".provision-") {
					t.Fatalf("apply left staging or backup entry %q behind", rel)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("walk applied skills: %v", err)
			}
			if _, _, err := ReadUserSkills(root); err != nil {
				t.Fatalf("applied skill tree is not readable: %v", err)
			}
		}
	})
}

func FuzzMergeGlobalMCPServers(f *testing.F) {
	f.Add(`{"mcpServers":{"old":{"command":"old-cmd"}},"keep":true}`, `{"command":"new-cmd"}`)
	f.Add(`not json`, `{"command":"new-cmd"}`)
	f.Add(`[]`, `{}`)
	f.Add(`{"mcpServers":[]}`, `{"command":"x"}`)
	f.Add(``, `null`)

	f.Fuzz(func(t *testing.T, existing, incoming string) {
		root := t.TempDir()
		path := filepath.Join(root, "mcp.json")
		if existing != "" {
			if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
				t.Fatalf("write existing mcp.json: %v", err)
			}
		}
		_, mergeErr := MergeGlobalMCPServers(root, []MCPServerUpdate{{
			Name:      "srv",
			RawJSON:   json.RawMessage(incoming),
			Overwrite: true,
		}})
		data, readErr := os.ReadFile(path)
		switch {
		case readErr == nil && mergeErr == nil:
			if !json.Valid(data) {
				t.Fatalf("merge published invalid JSON: %s", data)
			}
		case readErr == nil:
			if existing != "" && string(data) != existing {
				t.Fatalf("a failed merge modified mcp.json")
			}
		case errors.Is(readErr, fs.ErrNotExist):
		default:
			t.Fatalf("read mcp.json: %v", readErr)
		}
		if existing != "" && !json.Valid([]byte(existing)) {
			if mergeErr == nil {
				t.Fatalf("malformed existing mcp.json was accepted")
			}
		}
	})
}
