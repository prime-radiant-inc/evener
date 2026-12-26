package agent

import (
	"testing"

	"primeradiant.com/evener/agent/plugin"
)

// The coordinator workflow plugin exposes its agents under their public names;
// every other plugin keeps the key its agent file was loaded under.
func TestExposedAgentCatalogKey(t *testing.T) {
	t.Parallel()
	agentDef := plugin.Agent{Name: "public"}
	for _, tc := range []struct {
		name   string
		plugin plugin.Instance
		want   string
	}{
		{name: "coordinator workflow plugin uses the agent name", plugin: plugin.Instance{Manifest: plugin.Manifest{Name: coordinatorWorkflowPluginName}}, want: "public"},
		{name: "other plugin keeps the raw key", plugin: plugin.Instance{Manifest: plugin.Manifest{Name: "other"}}, want: "raw"},
		{name: "unnamed plugin keeps the raw key", plugin: plugin.Instance{}, want: "raw"},
	} {
		if got := exposedAgentCatalogKey(tc.plugin, "raw", agentDef); got != tc.want {
			t.Errorf("%s: key = %q, want %q", tc.name, got, tc.want)
		}
	}
}
