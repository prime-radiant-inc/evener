package agent

import "testing"

// A skill is listed under its catalog name when it has one, and under its own
// name otherwise.
func TestSkillEntryCatalogNameOrName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		entry skillEntry
		want  string
	}{
		{name: "catalog name wins", entry: skillEntry{Name: "name", CatalogName: "plugin:name"}, want: "plugin:name"},
		{name: "empty catalog name falls back", entry: skillEntry{Name: "name"}, want: "name"},
		{name: "blank catalog name falls back", entry: skillEntry{Name: "name", CatalogName: "  "}, want: "name"},
	} {
		if got := tc.entry.CatalogNameOrName(); got != tc.want {
			t.Errorf("%s: CatalogNameOrName = %q, want %q", tc.name, got, tc.want)
		}
	}
}
