package transcripttest

import (
	"os"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/internal/archivefixture"
	"primeradiant.com/evener/llm"
)

// Archive replaces a synthetic transcript with the same logical bytes in an archive.
func Archive(t testing.TB, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	archivefixture.Replace(t, path, data)
}

// OverwriteArchive copies a sealed backup over the existing inode.
func OverwriteArchive(t testing.TB, path string, plain []byte) {
	t.Helper()
	if err := os.WriteFile(path, archivefixture.Encode(t, plain), 0o600); err != nil {
		t.Fatal(err)
	}
}

// SeedIdle creates a private transcript with enough compressible data before
// turns to put their logical offsets beyond the end of the archive.
func SeedIdle(t *testing.T, root, id string, turns ...schema.Turn) (string, []byte) {
	t.Helper()
	prefix := schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("a", 128<<10)))
	SeedTranscript(t, root, schema.SessionMeta{ID: id}, append([]schema.Turn{prefix}, turns...)...)
	path := schema.SessionTranscriptPath(root, id)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	archivefixture.Replace(t, path, data)
	return path, data
}
