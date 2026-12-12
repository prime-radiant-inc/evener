package hubcore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// benchPastMetaCount is the live history's scale, so a whole-tree rebuild
// benchmark measures the cost the sweep pays at production size.
const benchPastMetaCount = 20000

// benchPastTree writes benchPastMetaCount session metas into one project and
// returns the index glob over it. Setup runs outside every benchmark's timer.
func benchPastTree(b *testing.B) string {
	b.Helper()
	root := b.TempDir()
	project := filepath.Join(root, "projects", "bench-project-0123456789")
	if err := os.MkdirAll(schema.SessionsDir(project), 0o755); err != nil {
		b.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)
	// Live prompts run to kilobytes; a 45-byte fixture would hide the decode
	// and projection cost the benchmark exists to measure.
	prompt := strings.Repeat("measure a whole-tree rebuild at live scale ", 100)
	for n := range benchPastMetaCount {
		meta := schema.SessionMeta{
			ID:             identifier.MustNewSessionID(),
			CreatedAt:      base.Add(time.Duration(n) * time.Second),
			UpdatedAt:      base.Add(time.Duration(n) * time.Second),
			Name:           "benchmark session",
			OriginalPrompt: prompt,
			EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/work/bench-project", GitBranch: "main"},
			TurnCount:      n % 20,
			Model:          "gpt-5",
		}
		if err := schema.SaveSessionMeta(project, meta); err != nil {
			b.Fatal(err)
		}
	}
	return filepath.Join(root, "projects", "*")
}

// BenchmarkPastIndexRebuildCold is a rebuild with no decode cache: every meta
// is read and decoded. It is the cost the sweep paid on every changed tick
// before the identity cache.
func BenchmarkPastIndexRebuildCold(b *testing.B) {
	glob := benchPastTree(b)
	b.ResetTimer()
	for range b.N {
		idx := NewPastIndex(glob)
		if _, err := idx.Rebuild(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPastIndexRebuildUnchanged is the sweep's steady state: the tree has
// not moved since the last rebuild. With the identity cache this is the listing
// plus the container and fingerprint work, not a second decode of every meta.
func BenchmarkPastIndexRebuildUnchanged(b *testing.B) {
	glob := benchPastTree(b)
	idx := NewPastIndex(glob)
	if _, err := idx.Rebuild(); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := idx.Rebuild(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPastIndexRebuildUnchangedFTS is the unchanged sweep tick with the
// FTS mirror present: each rebuild plans an incremental delta over the whole
// index, so this measures the publish path's whole-index work as well as the
// scan.
func BenchmarkPastIndexRebuildUnchangedFTS(b *testing.B) {
	glob := benchPastTree(b)
	idx := NewPastIndexWithDB(glob, filepath.Join(b.TempDir(), "index.db"))
	b.Cleanup(func() { _ = idx.Close() })
	if _, err := idx.Rebuild(); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := idx.Rebuild(); err != nil {
			b.Fatal(err)
		}
	}
}
