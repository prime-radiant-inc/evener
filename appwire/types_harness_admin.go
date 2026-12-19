package appwire

type HarnessInventoryResponse struct {
	Host    string         `json:"host"`
	Account string         `json:"account"`
	Entries []HarnessEntry `json:"entries"`
}

type HarnessActionParams struct {
	ID     string `json:"id"`
	Action string `json:"action"`
}

type HarnessActionResponse struct {
	Operation HarnessOperation `json:"operation"`
}

type HarnessEntry struct {
	ID                string             `json:"id"`
	Label             string             `json:"label"`
	BuiltIn           bool               `json:"builtIn"`
	Manual            bool               `json:"manual"`
	Registered        bool               `json:"registered"`
	Installed         bool               `json:"installed"`
	LaunchBlocked     bool               `json:"launchBlocked,omitempty"`
	ConfigPath        string             `json:"configPath,omitempty"`
	LoginCommand      string             `json:"loginCommand,omitempty"`
	Recipe            *HarnessRecipe     `json:"recipe,omitempty"`
	Operation         *HarnessOperation  `json:"operation,omitempty"`
	Connection        string             `json:"connection,omitempty"`
	TurnLoginRequired bool               `json:"turnLoginRequired,omitempty"`
	RepairRequired    bool               `json:"repairRequired,omitempty"`
	RepairComponent   string             `json:"repairComponent,omitempty"`
	Inspecting        bool               `json:"inspecting,omitempty"`
	Connector         string             `json:"connector,omitempty"`
	ConnectorVersion  string             `json:"connectorVersion,omitempty"`
	Agent             string             `json:"agent,omitempty"`
	AgentPath         string             `json:"agentPath,omitempty"`
	AgentSource       string             `json:"agentSource,omitempty"`
	AgentVersion      string             `json:"agentVersion,omitempty"`
	Missing           *HarnessMissing    `json:"missing,omitempty"`
	Leftover          bool               `json:"leftover,omitempty"`
	Shadowed          []HarnessCandidate `json:"shadowed,omitempty"`
}

// HarnessMissing names a program a harness needs and the vendor source that
// installs it. Connectors carry no install pointer because Settings installs
// them.
type HarnessMissing struct {
	Program string `json:"program"`
	Install string `json:"install,omitempty"`
}

// HarnessCandidate is a copy of a program on PATH that is not the one launched.
// State is "shadowed" for an executable copy behind the chosen one and
// "not_executable" for a present entry the launcher would reject.
type HarnessCandidate struct {
	Program string `json:"program"`
	Path    string `json:"path"`
	State   string `json:"state"`
}

type HarnessRecipe struct {
	Packages          []string `json:"packages"`
	Versions          []string `json:"versions"`
	Sources           []string `json:"sources"`
	Supported         bool     `json:"supported"`
	UnsupportedReason string   `json:"unsupportedReason,omitempty"`
}

type HarnessOperation struct {
	ID          string `json:"id"`
	Action      string `json:"action"`
	Stage       string `json:"stage"`
	FailedStage string `json:"failedStage,omitempty"`
	// FailureReason is disk_full, download, verification, or other for a failed install action.
	FailureReason string `json:"failureReason,omitempty"`
}
