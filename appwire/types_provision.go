package appwire

import "encoding/json"

// ProvisionCategory names the family a provisioning item belongs to. It is a
// closed wire vocabulary: every item carries exactly one of these values.
type ProvisionCategory string

const (
	ProvisionCategoryProviders      ProvisionCategory = "providers"
	ProvisionCategoryCredentials    ProvisionCategory = "credentials"
	ProvisionCategoryPlugins        ProvisionCategory = "plugins"
	ProvisionCategoryAgentsDoc      ProvisionCategory = "agentsDoc"
	ProvisionCategoryLaunchDefaults ProvisionCategory = "launchDefaults"
	ProvisionCategoryUserFiles      ProvisionCategory = "userFiles"
)

// Valid reports whether the category is one this build records.
func (c ProvisionCategory) Valid() bool {
	switch c {
	case ProvisionCategoryProviders, ProvisionCategoryCredentials, ProvisionCategoryPlugins,
		ProvisionCategoryAgentsDoc, ProvisionCategoryLaunchDefaults, ProvisionCategoryUserFiles:
		return true
	}
	return false
}

// ProvisionResultAction is what a run reports it did with one item. It is the
// closed vocabulary the per-item report carries.
type ProvisionResultAction string

const (
	ProvisionResultAdded        ProvisionResultAction = "added"
	ProvisionResultUpdated      ProvisionResultAction = "updated"
	ProvisionResultUnchanged    ProvisionResultAction = "unchanged"
	ProvisionResultSkipped      ProvisionResultAction = "skipped"
	ProvisionResultFailed       ProvisionResultAction = "failed"
	ProvisionResultActionNeeded ProvisionResultAction = "action-needed"
)

// Valid reports whether the action is one this build records.
func (a ProvisionResultAction) Valid() bool {
	switch a {
	case ProvisionResultAdded, ProvisionResultUpdated, ProvisionResultUnchanged, ProvisionResultSkipped,
		ProvisionResultFailed, ProvisionResultActionNeeded:
		return true
	}
	return false
}

// ProvisionPlanAction is what a dry run proposes for one item. It is the
// closed vocabulary a plan's items carry: "add" is work the run would do,
// "unchanged" is already satisfied, "conflict" is held differently and needs
// overwrite, "skip" is an item this kind of host cannot take,
// "action-needed" is work only the operator can do (a device login), and
// "requires-upgrade" is an item the attached host is too old to take.
type ProvisionPlanAction string

const (
	ProvisionPlanAdd             ProvisionPlanAction = "add"
	ProvisionPlanUnchanged       ProvisionPlanAction = "unchanged"
	ProvisionPlanConflict        ProvisionPlanAction = "conflict"
	ProvisionPlanSkip            ProvisionPlanAction = "skip"
	ProvisionPlanActionNeeded    ProvisionPlanAction = "action-needed"
	ProvisionPlanRequiresUpgrade ProvisionPlanAction = "requires-upgrade"
)

// HostProvisionPlanParams names the host a dry run is computed for.
type HostProvisionPlanParams struct {
	Name string `json:"name"`
}

// ProvisionPlanItem is one selectable line of a provisioning dry run.
// DefaultSelected is what the dialog checks when it opens; CanSelect is
// whether checking it means anything at all. CanOverwrite/DefaultOverwrite
// describe the conflict class, DependsOn names the items this one cannot be
// provisioned without, and InstanceName is populated on action-needed Codex
// OAuth items so the UI can launch the device-code flow against the target
// host.
type ProvisionPlanItem struct {
	ID               string              `json:"id"`
	Category         ProvisionCategory   `json:"category"`
	Label            string              `json:"label"`
	Kind             string              `json:"kind,omitempty"`
	Action           ProvisionPlanAction `json:"action"`
	DefaultSelected  bool                `json:"defaultSelected"`
	CanSelect        bool                `json:"canSelect"`
	CanOverwrite     bool                `json:"canOverwrite,omitempty"`
	DefaultOverwrite bool                `json:"defaultOverwrite,omitempty"`
	DependsOn        []string            `json:"dependsOn,omitempty"`
	Reason           string              `json:"reason,omitempty"`
	Advisory         string              `json:"advisory,omitempty"`
	InstanceName     string              `json:"instanceName,omitempty"`
}

// HostProvisionPlanResponse is the secret-free dry run a controller serves for
// one host: the host's live identity, whether a bundle can be planned for it
// at all, and every item the run could touch.
type HostProvisionPlanResponse struct {
	Host                 string              `json:"host"`
	Generation           uint64              `json:"generation"`
	IncarnationID        string              `json:"incarnationId"`
	Attached             bool                `json:"attached"`
	RemoteSupportsBundle bool                `json:"remoteSupportsBundle"`
	RemoteHubVersion     string              `json:"remoteHubVersion,omitempty"`
	Items                []ProvisionPlanItem `json:"items"`
	Warnings             []string            `json:"warnings,omitempty"`
}

// ProvisionSelection is one plan item a run asks the controller to provision.
// Overwrite opts a conflict-class item into replacing what the target already
// holds.
type ProvisionSelection struct {
	ID        string `json:"id"`
	Overwrite bool   `json:"overwrite,omitempty"`
}

// HostProvisionRunParams asks the controller to start one durable provisioning
// run against a named host. The (generation, incarnationId) pair names the
// registration the caller planned against, and every selection names one plan
// item.
type HostProvisionRunParams struct {
	Name          string               `json:"name"`
	OperationID   string               `json:"operationId"`
	Generation    uint64               `json:"generation"`
	IncarnationID string               `json:"incarnationId"`
	Selections    []ProvisionSelection `json:"selections"`
}

// HostProvisionRunResponse is the durable record a run admission created or
// replayed. The client polls evener/host/operations for the run's report.
type HostProvisionRunResponse struct {
	ID                string         `json:"id"`
	ClientOperationID string         `json:"clientOperationId"`
	State             OperationState `json:"state"`
}

// ProvisionItemResult is one line of a provision operation's report.
// InstanceName is populated on action-needed Codex OAuth items so the UI can
// launch the device-code flow against the target host.
type ProvisionItemResult struct {
	ID           string                `json:"id"`
	Category     ProvisionCategory     `json:"category"`
	Label        string                `json:"label"`
	Action       ProvisionResultAction `json:"action"`
	Reason       string                `json:"reason,omitempty"`
	InstanceName string                `json:"instanceName,omitempty"`
}

// ProvisionReport is the outcome carried on a provision operation record. The
// aggregate counts are exact even when Items holds only a priority-ranked
// subset of the work; ItemsTruncated marks that subset.
type ProvisionReport struct {
	Added          int                   `json:"added"`
	Updated        int                   `json:"updated"`
	Unchanged      int                   `json:"unchanged"`
	Skipped        int                   `json:"skipped"`
	Failed         int                   `json:"failed"`
	ActionNeeded   int                   `json:"actionNeeded"`
	Items          []ProvisionItemResult `json:"items,omitempty"`
	ItemsTruncated bool                  `json:"itemsTruncated,omitempty"`
}

// ProvisionProviderDigest identifies one authored providers.toml entry by its
// canonical digest. HasAuthoredCredential says whether the entry itself names
// a credential source, never what that source is.
type ProvisionProviderDigest struct {
	Name                  string `json:"name"`
	SHA256                string `json:"sha256"`
	HasAuthoredCredential bool   `json:"hasAuthoredCredential,omitempty"`
}

// ProvisionAuthSummary is one instance's credential state as the host resolves
// it. ConfigRevision is the keyed revision a credential write fences against,
// never a secret value.
type ProvisionAuthSummary struct {
	Instance       string `json:"instance"`
	Implicit       bool   `json:"implicit,omitempty"`
	AuthScheme     string `json:"authScheme,omitempty"`
	ActiveSource   string `json:"activeSource"`
	HasStoredFile  bool   `json:"hasStoredFile,omitempty"`
	HasStoredOAuth bool   `json:"hasStoredOAuth,omitempty"`
	ConfigRevision string `json:"configRevision,omitempty"`
}

// ProvisionDigestEntry identifies one host-owned user-file item (a global
// MCP server, a skill, or a command) by its deterministic digest.
type ProvisionDigestEntry struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// HostProvisionInspectResponse is the secret-free inventory a host serves to
// its controller over the attach bridge. Every digest describes content the
// host already holds; no raw credential, provider TOML, or MCP server body
// crosses the wire.
type HostProvisionInspectResponse struct {
	ConfigRootAvailable    bool                      `json:"configRootAvailable"`
	ProvidersWritesRefused bool                      `json:"providersWritesRefused"`
	ProvidersDiagnostics   []string                  `json:"providersDiagnostics,omitempty"`
	ProvidersDefault       string                    `json:"providersDefault,omitempty"`
	Providers              []ProvisionProviderDigest `json:"providers"`
	ProviderGlobsSHA256    string                    `json:"providerGlobsSha256,omitempty"`
	Auth                   []ProvisionAuthSummary    `json:"auth"`
	Marketplaces           []MarketplaceEntry        `json:"marketplaces"`
	Plugins                []PluginEntry             `json:"plugins"`
	AgentsDocExists        bool                      `json:"agentsDocExists"`
	AgentsDocSHA256        string                    `json:"agentsDocSha256,omitempty"`
	LaunchGlobal           *LaunchConfigLayer        `json:"launchGlobal,omitempty"`
	MCPServers             []ProvisionDigestEntry    `json:"mcpServers"`
	Skills                 []ProvisionDigestEntry    `json:"skills"`
	Commands               []ProvisionDigestEntry    `json:"commands"`
	// Warnings reports items the host could not read or describe while still
	// serving every healthy sibling.
	Warnings []string `json:"warnings,omitempty"`
}

// ProvisionMCPServerPayload is one incoming global mcp.json server entry. The
// raw JSON is merged verbatim; env and header values never come back in a
// response.
type ProvisionMCPServerPayload struct {
	Name      string          `json:"name"`
	RawJSON   json.RawMessage `json:"rawJson"`
	Overwrite bool            `json:"overwrite,omitempty"`
}

// ProvisionSkillFile is one file in an incoming skill directory. Content
// travels base64-encoded so the payload is JSON-safe.
type ProvisionSkillFile struct {
	RelPath       string `json:"relPath"`
	ContentBase64 string `json:"contentBase64"`
	Executable    bool   `json:"executable,omitempty"`
}

// ProvisionSkillPayload is one incoming user skill directory.
type ProvisionSkillPayload struct {
	Name      string               `json:"name"`
	Files     []ProvisionSkillFile `json:"files"`
	Overwrite bool                 `json:"overwrite,omitempty"`
}

// ProvisionCommandPayload is one incoming user command file.
type ProvisionCommandPayload struct {
	Name      string `json:"name"`
	Content   string `json:"content"`
	Overwrite bool   `json:"overwrite,omitempty"`
}

// HostProvisionApplyConfigParams is the controller's request to merge selected
// providers.toml entries and user files into the host's own configuration.
// ProvidersTOML carries canonical registry.MarshalConfig bytes for the selected
// authored subset only.
type HostProvisionApplyConfigParams struct {
	ProvidersTOML      string                      `json:"providersToml,omitempty"`
	ProvidersOverwrite map[string]bool             `json:"providersOverwrite,omitempty"`
	OverwriteDefault   bool                        `json:"overwriteDefault,omitempty"`
	OverwriteGlobs     bool                        `json:"overwriteGlobs,omitempty"`
	MCPServers         []ProvisionMCPServerPayload `json:"mcpServers,omitempty"`
	Skills             []ProvisionSkillPayload     `json:"skills,omitempty"`
	Commands           []ProvisionCommandPayload   `json:"commands,omitempty"`
}

// HostProvisionApplyConfigResponse is the secret-free per-item outcome of an
// applyConfig call.
type HostProvisionApplyConfigResponse struct {
	Results []ProvisionItemResult `json:"results"`
}
