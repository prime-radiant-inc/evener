package skill

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSkillFile writes content as name under dir, creating dir when it does
// not exist, and returns the file path.
func writeSkillFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func decodeSkillDocument(t *testing.T, content string) SkillDocument {
	t.Helper()
	const open, closeTag = "<skill-context>\n", "\n</skill-context>"
	encoded, ok := strings.CutPrefix(content, open)
	if !ok {
		t.Fatal("missing typed context envelope")
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatal("missing typed context envelope terminator")
	}
	var doc SkillDocument
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}
