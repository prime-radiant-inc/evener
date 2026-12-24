package appwire

import "encoding/json"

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

type HarnessSetModeParams struct {
	ID   string `json:"id"`
	Mode string `json:"mode"`
}

type HarnessSetModeResponse struct {
	ID      string `json:"id"`
	MCPMode string `json:"mcpMode"`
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
	ConfiguredCommand string             `json:"configuredCommand,omitempty"`
	Agent             string             `json:"agent,omitempty"`
	AgentPath         string             `json:"agentPath,omitempty"`
	AgentSource       string             `json:"agentSource,omitempty"`
	AgentVersion      string             `json:"agentVersion,omitempty"`
	Missing           *HarnessMissing    `json:"missing,omitempty"`
	Leftover          bool               `json:"leftover,omitempty"`
	Shadowed          []HarnessCandidate `json:"shadowed,omitempty"`
	LastFailure       *HarnessDiagnostic `json:"lastFailure,omitempty"`
	MCPMode           string             `json:"mcpMode,omitempty"`
	FullModeSupported bool               `json:"fullModeSupported,omitempty"`
	FullModeError     string             `json:"fullModeError,omitempty"`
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

// HarnessDiagnostic is a failed harness launch. Each key mirrors the record's
// snake_case key, plus Headline, the line a report leads with. Path, Account,
// DeclaredEnv, Peer, Stderr, Error and Resolution.RegistryError are the Detail
// tier and are absent from the summary on a Settings row. Class and Launcher are
// open strings so a new class needs no client change. Time is Unix epoch
// milliseconds, omitted when the record has none.
type HarnessDiagnostic struct {
	ID                string            `json:"id"`
	Time              int64             `json:"time,omitempty"`
	Launcher          string            `json:"launcher"`
	WorkingDir        string            `json:"workingDir,omitempty"`
	Class             string            `json:"class"`
	Headline          string            `json:"headline"`
	NextStep          string            `json:"nextStep"`
	Step              string            `json:"step,omitempty"`
	ElapsedMS         int64             `json:"elapsedMs"`
	Exit              HarnessExit       `json:"exit"`
	Resolution        HarnessResolution `json:"resolution"`
	InitializeName    string            `json:"initializeName,omitempty"`
	InitializeVersion string            `json:"initializeVersion,omitempty"`
	AgentVersion      string            `json:"agentVersion,omitempty"`
	Path              string            `json:"path,omitempty"`
	Account           string            `json:"account,omitempty"`
	DeclaredEnv       []HarnessEnvName  `json:"declaredEnv,omitempty"`
	Peer              *HarnessPeerError `json:"peer,omitempty"`
	Stderr            string            `json:"stderr,omitempty"`
	Error             string            `json:"error,omitempty"`
}

// HarnessExit is how the harness process ended. ByEvener means Evener killed
// it; Confirmed means the process was reaped.
type HarnessExit struct {
	Code      int    `json:"code"`
	Signal    string `json:"signal"`
	ByEvener  bool   `json:"byEvener"`
	Confirmed bool   `json:"confirmed"`
}

// HarnessPeerError is the JSON-RPC error the harness answered with.
type HarnessPeerError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// HarnessEnvName is a declared environment variable's name and whether the
// harness received it. Values are never carried.
type HarnessEnvName struct {
	Name string `json:"name"`
	Set  bool   `json:"set"`
}

// HarnessResolution is what Evener resolved for the profile when the launch
// failed.
type HarnessResolution struct {
	Source           string             `json:"source,omitempty"`
	RegistryPath     string             `json:"registryPath,omitempty"`
	Connector        string             `json:"connector,omitempty"`
	ConnectorVersion string             `json:"connectorVersion,omitempty"`
	Agent            string             `json:"agent,omitempty"`
	AgentPath        string             `json:"agentPath,omitempty"`
	Command          string             `json:"command,omitempty"`
	AgentRealPath    string             `json:"agentRealPath,omitempty"`
	Node             string             `json:"node,omitempty"`
	Missing          *HarnessMissing    `json:"missing,omitempty"`
	LaunchBlocked    bool               `json:"launchBlocked,omitempty"`
	Shadowed         []HarnessCandidate `json:"shadowed,omitempty"`
	// RegistryError is Evener's own registry parse error. It can quote the
	// offending token of a manual entry, so it is Detail tier only and absent
	// from the summary.
	RegistryError string `json:"registryError,omitempty"`
}

type HarnessDiagnosticParams struct {
	ID string `json:"id"`
}

// HarnessDiagnosticResponse answers with the harness's latest recorded failure
// at Detail tier and its plain-text rendering. Both are empty when no failure
// is recorded.
type HarnessDiagnosticResponse struct {
	Diagnostic *HarnessDiagnostic `json:"diagnostic,omitempty"`
	Text       string             `json:"text,omitempty"`
}
