//go:build unix

package skill

import (
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
)

// TestDiscoverSkipsAFIFOSkillSourceWithoutBlocking pins the live discovery
// path against a writerless FIFO named SKILL.md: discovery must refuse it
// before any read instead of blocking session init on its open. The bounded
// wait is the same tripwire shape as execenv's offArmReadOrFailFast; a
// regression that opens the source with a blocking open fails visibly rather
// than hanging the suite.
func TestDiscoverSkipsAFIFOSkillSourceWithoutBlocking(t *testing.T) {
	t.Parallel()
	extra := t.TempDir()
	source := filepath.Join(extra, "probe", "SKILL.md")
	agenttest.MkfifoAt(t, source)

	catalog := agenttest.WithinFIFODeadline(t, 5*time.Second, "Discover", func() Catalog {
		return Discover(execenv.NewLocalExecutionEnvironment(t.TempDir()), DiscoverOptions{ExtraDirs: []string{extra}})
	})
	if _, ok := catalog.Entries["probe"]; ok {
		t.Fatalf("Discover admitted a FIFO source at %s", source)
	}
	for _, d := range catalog.Diagnostics {
		if d.Category == "unreadable_source" && d.Source == source {
			return
		}
	}
	t.Fatalf("Discover reported no unreadable-source diagnostic for %s: %+v", source, catalog.Diagnostics)
}
