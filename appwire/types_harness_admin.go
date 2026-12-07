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
	ID                string            `json:"id"`
	Label             string            `json:"label"`
	BuiltIn           bool              `json:"builtIn"`
	Manual            bool              `json:"manual"`
	Registered        bool              `json:"registered"`
	Installed         bool              `json:"installed"`
	LaunchBlocked     bool              `json:"launchBlocked,omitempty"`
	ConfigPath        string            `json:"configPath,omitempty"`
	LoginCommand      string            `json:"loginCommand,omitempty"`
	Recipe            *HarnessRecipe    `json:"recipe,omitempty"`
	Operation         *HarnessOperation `json:"operation,omitempty"`
	Connection        string            `json:"connection,omitempty"`
	TurnLoginRequired bool              `json:"turnLoginRequired,omitempty"`
	RepairRequired    bool              `json:"repairRequired,omitempty"`
	RepairComponent   string            `json:"repairComponent,omitempty"`
	Inspecting        bool              `json:"inspecting,omitempty"`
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
