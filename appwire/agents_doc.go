package appwire

// The personal file lives at <user config root>/AGENTS.md. The host
// replaces it whole with no revision check. The last write wins.
const (
	MethodEvenerSettingsAgentsDocGet     = "evener/settings/agentsDoc/get"
	MethodEvenerSettingsAgentsDocSet     = "evener/settings/agentsDoc/set"
	NotifyEvenerSettingsAgentsDocChanged = "evener/settings/agentsDoc/changed"
)

// AgentsDocResponse is the file as the hub sees it: the get result, the set
// result, and the changed broadcast all carry this shape. A missing file is
// Exists=false with empty Content, never an error.
type AgentsDocResponse struct {
	Path    string `json:"path"`
	Exists  bool   `json:"exists"`
	Content string `json:"content"`
}

// AgentsDocSetParams replaces the whole file with Content, byte for byte.
type AgentsDocSetParams struct {
	Content string `json:"content"`
}
