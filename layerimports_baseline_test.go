package evener_test

// layerImportBaseline lists every upward layer import the repository has,
// split into production and test edges. The test fails when an upward edge is
// missing from this table, so the table shrinks with the code, and when an
// upward edge appears that the table does not list.
var layerImportBaseline = struct {
	production []layerImportEdge
	test       []layerImportEdge
}{
	production: []layerImportEdge{
		{"primeradiant.com/evener/agent/argrepair", "primeradiant.com/evener/agent/internal/tool"},
		{"primeradiant.com/evener/agent/argrepair", "primeradiant.com/evener/agent/internal/tool/repair"},
		{"primeradiant.com/evener/agent/events", "primeradiant.com/evener/agent/diagnostic"},
		{"primeradiant.com/evener/agent/schema", "primeradiant.com/evener/agent/envctx"},
		{"primeradiant.com/evener/agent/schema", "primeradiant.com/evener/agent/internal/runetrim"},
		{"primeradiant.com/evener/agent/transcript", "primeradiant.com/evener/agent/task"},
		{"primeradiant.com/evener/appwire", "primeradiant.com/evener/agent/activitybound"},
		{"primeradiant.com/evener/appwire", "primeradiant.com/evener/agent/provenance"},
		{"primeradiant.com/evener/internal/appoverlay", "primeradiant.com/evener/agent/diagnostic"},
		{"primeradiant.com/evener/internal/plugins", "primeradiant.com/evener/agent/plugin"},
	},
	test: []layerImportEdge{
		{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/appprojector"},
		{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/appserver"},
		{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/credentials"},
		{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/devtool/shardrun"},
		{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/loopbackguard"},
		{"primeradiant.com/evener/agent", "primeradiant.com/evener/server"},
		{"primeradiant.com/evener/agent", "primeradiant.com/evener/test/e2e/fakellm"},
		{"primeradiant.com/evener/agent/execenv", "primeradiant.com/evener/internal/e2ecap"},
		{"primeradiant.com/evener/agent/internal/mcp", "primeradiant.com/evener/internal/oauthservertest"},
		{"primeradiant.com/evener/agent/internal/mcphttp", "primeradiant.com/evener/internal/oauthservertest"},
		{"primeradiant.com/evener/agent/mcpauth", "primeradiant.com/evener/internal/launchconfig"},
		{"primeradiant.com/evener/agent/mcpauth", "primeradiant.com/evener/internal/oauthservertest"},
		{"primeradiant.com/evener/agent/schema", "primeradiant.com/evener/agent/internal/agenttest"},
		{"primeradiant.com/evener/appwire", "primeradiant.com/evener/agent/provenance"},
		{"primeradiant.com/evener/internal/acpinstall", "primeradiant.com/evener/internal/acpclient"},
		{"primeradiant.com/evener/internal/apptranscript", "primeradiant.com/evener/internal/transcriptindex"},
		{"primeradiant.com/evener/internal/plugins", "primeradiant.com/evener/agent/plugin"},
		{"primeradiant.com/evener/internal/transcriptindex", "primeradiant.com/evener/internal/devtool/shardrun"},
	},
}
