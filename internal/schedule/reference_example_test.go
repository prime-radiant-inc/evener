package schedule

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/bundled"
)

// Agents copy the job file in the bundled reference, so it has to load.
func TestBundledReferenceExampleLoads(t *testing.T) {
	doc, err := fs.ReadFile(bundled.Skills(), "operating-evener/references/schedules.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(doc), "```toml\n")
	if !ok {
		t.Fatal("the reference has no TOML example")
	}
	example, _, _ := strings.Cut(rest, "```")
	path := filepath.Join(t.TempDir(), "example.toml")
	if err := os.WriteFile(path, []byte(example), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDefinition(path); err != nil {
		t.Fatalf("the reference example does not load: %v", err)
	}
}
