package hub

import (
	"os"
	"path/filepath"
	"testing"
)

// writeTempHubTOML writes content to hub.toml in a fresh temporary directory
// at 0600 and returns the path.
func writeTempHubTOML(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	return path
}
