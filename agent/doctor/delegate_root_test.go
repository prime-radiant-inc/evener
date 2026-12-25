package doctor

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// A session's delegates journal is always one beside it in its own bucket,
// whatever its metadata names as the root.
func TestDelegateRootStaysInTheSessionsDirectory(t *testing.T) {
	for root, want := range map[string]string{
		"":              "self",
		"root":          "root",
		"..":            "self",
		"../../b/s/sid": "self",
		"/abs":          "self",
	} {
		if got := delegateRootFromMeta(schema.SessionMeta{JobTreeRootSessionID: root}, "self"); got != want {
			t.Errorf("root %q resolves to %q, want %q", root, got, want)
		}
	}
}
