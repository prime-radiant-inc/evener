package agent

import "testing"

// A plugin's skill is listed under its catalog name, which carries the plugin
// prefix, rather than under the name its own file gives.
func TestSkillEntryIsListedUnderItsCatalogName(t *testing.T) {
	t.Parallel()
	entry := skillEntry{Name: "name", CatalogName: "plugin:name"}
	if got := entry.CatalogNameOrName(); got != "plugin:name" {
		t.Fatalf("CatalogNameOrName = %q, want the catalog name", got)
	}
}
