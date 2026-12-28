package evener_test

// layerImportBaseline lists every upward layer import in test code that the
// repository has. Production upward imports are forbidden and have no
// baseline. The test fails when an upward test edge is missing from this
// table, so the table shrinks with the code, and when an upward test edge
// appears that the table does not list.
var layerImportBaseline = []layerImportEdge{
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/appprojector"},
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/appserver"},
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/credentials"},
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/internal/loopbackguard"},
	{"primeradiant.com/evener/agent", "primeradiant.com/evener/server"},
	{"primeradiant.com/evener/agent/execenv", "primeradiant.com/evener/agent"},
	{"primeradiant.com/evener/agent/execenv", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/execenv", "primeradiant.com/evener/agent/provider"},
	{"primeradiant.com/evener/agent/internal/tool", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/mcpauth", "primeradiant.com/evener/internal/launchconfig"},
	{"primeradiant.com/evener/agent/mcpconfig", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/plugin", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/schema", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/agent/skill", "primeradiant.com/evener/agent/internal/agenttest"},
	{"primeradiant.com/evener/internal/acpinstall", "primeradiant.com/evener/internal/acpclient"},
	{"primeradiant.com/evener/internal/apptranscript", "primeradiant.com/evener/internal/transcriptindex"},
	{"primeradiant.com/evener/llm/registry", "primeradiant.com/evener/llm/internal/transporttest"},
}
