package skillstate

import (
	"maps"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
)

// DeliveryCommit is one final-admission transaction: the lifecycle
// revision it was planned against, the causal outcomes it records, and the
// invocation identities whose delivery obligations it satisfies.
type DeliveryCommit struct {
	Revision               uint64
	Outcomes               []schema.SkillActivationOutcome
	SatisfiedInvocationIDs []string

	// AppendedNotifications reports that prepare appended typed activation
	// notification turns to the real history — restored carriers AND failure
	// explanations alike; the caller rebuilds the request so every appended
	// notification joins this dispatch.
	AppendedNotifications bool
}

func removeObligations(lifecycle *schema.SkillLifecycleSnapshot, drop map[string]bool) {
	kept := lifecycle.Obligations[:0]
	for _, obligation := range lifecycle.Obligations {
		if !drop[obligation.InvocationID] {
			kept = append(kept, obligation)
		}
	}
	lifecycle.Obligations = kept
}

// FinalizeFailure retires the obligation whose explanation is already durable.
// Any earlier successful activation stays in the inventory.
func FinalizeFailure(lifecycle *schema.SkillLifecycleSnapshot, invocationID string) {
	removeObligations(lifecycle, map[string]bool{invocationID: true})
	lifecycle.Revision++
}

// AddObligations advances the lifecycle once for the entire admission.
// A reload can consume receipts without adding any new obligations.
func AddObligations(lifecycle *schema.SkillLifecycleSnapshot, obligations []schema.SkillDeliveryObligation) {
	lifecycle.Obligations = append(lifecycle.Obligations, obligations...)
	lifecycle.Revision++
}

func RollbackObligations(lifecycle *schema.SkillLifecycleSnapshot, added []schema.SkillDeliveryObligation) {
	if len(added) != 0 {
		drop := make(map[string]bool, len(added))
		for _, obligation := range added {
			drop[obligation.InvocationID] = true
		}
		removeObligations(lifecycle, drop)
	}
	lifecycle.Revision++
}

// AdmitActivation records an explicit activation even if its delivered body
// is unchanged. Only a new body needs a carrier before dispatch.
func AdmitActivation(lifecycle *schema.SkillLifecycleSnapshot, item Prepared) (schema.SkillDeliveryObligation, bool) {
	identity := Identity(item)
	obligation := schema.SkillDeliveryObligation{
		InvocationID:     item.Invocation.InvocationID,
		ToolCallID:       item.Invocation.ToolCallID,
		ClientMutationID: item.Invocation.ClientMutationID,
		AtomicGroupID:    item.Invocation.AtomicGroupID,
		Identity:         identity,
		Route:            item.Invocation.Route,
	}
	prior := lifecycle.Inventory[identity.Name].Ordinary
	duplicate := prior != nil && prior.Identity == identity
	AddObligations(lifecycle, []schema.SkillDeliveryObligation{obligation})
	return obligation, duplicate
}

// CorrectIdentity advances a pending obligation only after its new carrier
// is durable, so dispatch revalidates the exact content in that turn.
func CorrectIdentity(lifecycle *schema.SkillLifecycleSnapshot, corrected schema.SkillDeliveryObligation) {
	for i := range lifecycle.Obligations {
		if lifecycle.Obligations[i].InvocationID == corrected.InvocationID {
			lifecycle.Obligations[i].Identity = corrected.Identity
		}
	}
	lifecycle.Revision++
}

// PlanDelivery adds a complete body to the final dispatch group. Only new
// content and newly authorized user invocations need an inventory update.
func (commit *DeliveryCommit) PlanDelivery(sessionID string, obligation schema.SkillDeliveryObligation, prior *schema.OrdinarySkillActivation) *schema.OrdinarySkillActivation {
	status := "already_present"
	var activation *schema.OrdinarySkillActivation
	if prior == nil || prior.Identity != obligation.Identity {
		// A genuinely new body joins the context.
		status = "delivered"
		activation = activationRecord(obligation, prior)
	} else if (obligation.Route == "user_slash" || obligation.Route == "user_selection") && !prior.UserAuthorized {
		// An explicit user invocation reusing an unchanged body suppresses
		// the duplicate, but its source-scoped authorization must still be
		// recorded: without it a later source that disables model invocation
		// would deny the reload the user's own activation authorized.
		activation = activationRecord(obligation, prior)
	}
	commit.Outcomes = append(commit.Outcomes, schema.SkillActivationOutcome{
		Revision:         commit.Revision,
		SessionID:        sessionID,
		InvocationID:     obligation.InvocationID,
		ToolCallID:       obligation.ToolCallID,
		ClientMutationID: obligation.ClientMutationID,
		Identity:         obligation.Identity,
		Activation:       activation,
		Status:           status,
	})
	commit.SatisfiedInvocationIDs = append(commit.SatisfiedInvocationIDs, obligation.InvocationID)
	return activation
}

// activationRecord preserves the metadata of an exact recorded source if
// that source no longer resolves in the current catalog.
func activationRecord(obligation schema.SkillDeliveryObligation, prior *schema.OrdinarySkillActivation) *schema.OrdinarySkillActivation {
	description := ""
	controls := schema.SkillInvocationControls{}
	if prior != nil && prior.Identity.Name == obligation.Identity.Name && prior.Identity.Source == obligation.Identity.Source {
		description = prior.Description
		controls = prior.Controls
	}
	return &schema.OrdinarySkillActivation{
		Identity:       obligation.Identity,
		Description:    description,
		Controls:       controls,
		Route:          obligation.Route,
		InvocationID:   obligation.InvocationID,
		UserAuthorized: activationAuthorization(obligation.Route, prior, obligation.Identity),
	}
}

// RefreshMetadata fills in the current description and controls when the
// activation still resolves in the dispatch catalog.
func RefreshMetadata(activation *schema.OrdinarySkillActivation, catalog skill.Catalog) {
	if descriptor, err := catalog.ResolveExact(activation.Identity.Name); err == nil {
		activation.Description = descriptor.Meta.Description
		activation.Controls = schema.SkillInvocationControls{
			DisableModelInvocation: descriptor.Controls.DisableModelInvocation,
			UserInvocable:          descriptor.Controls.UserInvocable,
		}
	}
}

// DeliveryAdmission retains the whole pre-commit inventory and obligations.
// NewBodies are published only after the caller persists the admission.
type DeliveryAdmission struct {
	NewBodies   []string
	revision    uint64
	obligations []schema.SkillDeliveryObligation
	inventory   map[string]schema.SkillInventoryEntry
}

// Apply commits the explicit group atomically. A nil result means dispatch
// must revalidate against a newer lifecycle revision.
func (commit DeliveryCommit) Apply(lifecycle *schema.SkillLifecycleSnapshot) *DeliveryAdmission {
	if lifecycle.Revision != commit.Revision {
		return nil
	}
	satisfied := map[string]bool{}
	for _, id := range commit.SatisfiedInvocationIDs {
		satisfied[id] = true
	}
	var newBodies []string
	// Snapshot what this transaction is about to change so a failed metadata
	// save can restore it. Without the rollback the in-memory snapshot keeps
	// clean state while the durable one still holds the satisfied obligations,
	// and a same-process retry sees no pending delivery and skips the
	// revalidation those obligations exist to force.
	priorObligations := append([]schema.SkillDeliveryObligation(nil), lifecycle.Obligations...)
	priorInventory := make(map[string]schema.SkillInventoryEntry, len(lifecycle.Inventory))
	maps.Copy(priorInventory, lifecycle.Inventory)
	removeObligations(lifecycle, satisfied)
	for _, outcome := range commit.Outcomes {
		switch outcome.Status {
		case "delivered":
			entry := lifecycle.Inventory[outcome.Identity.Name]
			changed := entry.Ordinary == nil || entry.Ordinary.Identity != outcome.Identity
			if outcome.Activation != nil {
				record := *outcome.Activation
				entry.Ordinary = &record
			}
			lifecycle.Inventory[outcome.Identity.Name] = entry
			if changed {
				newBodies = append(newBodies, outcome.Identity.Name)
			}
		case "already_present":
			// Unchanged content satisfied an outstanding obligation: the body is
			// not re-delivered and fires no new-body event, but an explicit user
			// invocation's provenance still joins the inventory.
			if outcome.Activation != nil {
				entry := lifecycle.Inventory[outcome.Identity.Name]
				record := *outcome.Activation
				entry.Ordinary = &record
				lifecycle.Inventory[outcome.Identity.Name] = entry
			}
		case "failed":
			// A failed reinvocation preserves the earlier successful record.
		}
	}
	lifecycle.Revision++
	return &DeliveryAdmission{NewBodies: newBodies, revision: commit.Revision, obligations: priorObligations, inventory: priorInventory}
}

// Rollback may restore the whole inventory only if no intervening writer
// advanced the lifecycle while the caller saved it.
func (a *DeliveryAdmission) Rollback(lifecycle *schema.SkillLifecycleSnapshot) {
	if lifecycle.Revision == a.revision+1 {
		lifecycle.Obligations = a.obligations
		lifecycle.Inventory = a.inventory
		lifecycle.Revision = a.revision
	}
}
