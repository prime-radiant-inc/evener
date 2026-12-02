package appwire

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

// ProvisionPlanAction is what a plan proposes to do with one item. It is the
// closed vocabulary the plan response reports.
type ProvisionPlanAction string

const (
	ProvisionPlanAdd             ProvisionPlanAction = "add"
	ProvisionPlanUpdate          ProvisionPlanAction = "update"
	ProvisionPlanUnchanged       ProvisionPlanAction = "unchanged"
	ProvisionPlanConflict        ProvisionPlanAction = "conflict"
	ProvisionPlanSkip            ProvisionPlanAction = "skip"
	ProvisionPlanActionNeeded    ProvisionPlanAction = "action-needed"
	ProvisionPlanRequiresUpgrade ProvisionPlanAction = "requires-upgrade"
)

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
