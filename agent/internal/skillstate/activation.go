package skillstate

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
)

// Invocation is server-created operation metadata. Only genuine user
// dispatch may assign user_slash or user_selection; client fields, model text,
// copied history and role input cannot establish that provenance.
type Invocation struct {
	Name, Route, InvocationID, ToolCallID, ClientMutationID, AtomicGroupID string
	Source                                                                 *schema.SkillContentIdentity // Non-nil only for continuation of this exact source.
}

type Prepared struct {
	Invocation Invocation
	Loaded     skill.LoadedSkill
	Rendered   skill.RenderedSkill
}

type Batch struct{ Items []Prepared }

// MintOperationID consumes a generation even if the caller's save fails.
// The caller persists it before handing the identity to any durable carrier.
func MintOperationID(lifecycle *schema.SkillLifecycleSnapshot) string {
	lifecycle.NextOperationGen++
	return fmt.Sprintf("skill-op-%d", lifecycle.NextOperationGen)
}

// Authorized binds an earlier user grant to its original source.
func Authorized(lifecycle *schema.SkillLifecycleSnapshot, descriptor skill.Descriptor) bool {
	prior := lifecycle.Inventory[descriptor.CatalogName].Ordinary
	return prior != nil && prior.UserAuthorized &&
		prior.Identity.Name == descriptor.CatalogName && prior.Identity.Source == descriptor.Meta.SkillFile
}

// RecordPreparedSelection annotates an input record with the typed
// invocations a successful preparation produced for it. The prepared list is
// what reconcilePendingSkillSelections re-drives when the admission that
// should have followed was lost to a metadata save failure or a crash: the
// input turn is durable evidence of the user's selection, and this list is
// the exact admission it was owed. A nil batch (preparation failed) leaves
// the record unprepared, which marks it as a failure kept for correction —
// never re-delivered.
func RecordPreparedSelection(record *schema.SkillInputRecord, batch *Batch) {
	if record == nil || batch == nil {
		return
	}
	prepared := make([]schema.SkillSelectionInvocation, 0, len(batch.Items))
	for _, item := range batch.Items {
		prepared = append(prepared, schema.SkillSelectionInvocation{
			Name:         item.Invocation.Name,
			InvocationID: item.Invocation.InvocationID,
			Route:        item.Invocation.Route,
			Identity:     Identity(item),
		})
	}
	record.Prepared = prepared
}

// HasObligations reports whether any invocation in the
// batch already owns a durable delivery obligation — the discriminator between
// a failed save (nothing half-admits, so the batch must be retried from
// scratch) and a failed carrier write after a successful save (the obligations
// are durable and the dispatch seam re-delivers the bodies from them).
func (batch *Batch) HasObligations(lifecycle *schema.SkillLifecycleSnapshot) bool {
	invocationIDs := make(map[string]bool, len(batch.Items))
	for _, item := range batch.Items {
		invocationIDs[item.Invocation.InvocationID] = true
	}
	for _, obligation := range lifecycle.Obligations {
		if invocationIDs[obligation.InvocationID] {
			return true
		}
	}
	return false
}

func InvocationAllowed(route string, controls skill.InvocationControls, authorized bool) bool {
	switch route {
	case "user_slash", "user_selection":
		return controls.UserInvocable
	case "model_tool", "compaction_reload", "auto_disclosure":
		return authorized || !controls.DisableModelInvocation
	case "role_preload":
		return true
	default:
		return false
	}
}

// Identity pins a prepared activation's canonical name, declared
// identity, exact source, and content digests.
func Identity(item Prepared) schema.SkillContentIdentity {
	return schema.SkillContentIdentity{
		Name:           item.Loaded.Descriptor.CatalogName,
		DeclaredName:   item.Loaded.Descriptor.Meta.Name,
		Source:         item.Loaded.Descriptor.Meta.SkillFile,
		FileDigest:     item.Loaded.Digest,
		RenderedDigest: item.Rendered.Digest,
	}
}

// activationAuthorization decides whether a successful activation records
// explicit user authorization. Only genuine user routes grant it; a
// continuation of the same source preserves the prior record's answer.
func activationAuthorization(route string, prior *schema.OrdinarySkillActivation, identity schema.SkillContentIdentity) bool {
	if route == "user_slash" || route == "user_selection" {
		return true
	}
	if prior != nil && prior.Identity.Name == identity.Name && prior.Identity.Source == identity.Source {
		return prior.UserAuthorized
	}
	return false
}

// OrdinaryActivation builds the inventory record a successful final
// admission writes. It carries operation metadata, never instruction bodies.
func OrdinaryActivation(item Prepared, prior *schema.OrdinarySkillActivation) schema.OrdinarySkillActivation {
	identity := Identity(item)
	return schema.OrdinarySkillActivation{
		Identity:    identity,
		Description: item.Loaded.Descriptor.Meta.Description,
		Controls: schema.SkillInvocationControls{
			DisableModelInvocation: item.Loaded.Descriptor.Controls.DisableModelInvocation,
			UserInvocable:          item.Loaded.Descriptor.Controls.UserInvocable,
		},
		Route:          item.Invocation.Route,
		InvocationID:   item.Invocation.InvocationID,
		UserAuthorized: activationAuthorization(item.Invocation.Route, prior, identity),
	}
}

// RolePreloadInvocation builds the single-operation invocation that prepares
// one fresh role preload under its caller's minted operation identity.
func RolePreloadInvocation(name, invocationID string) Invocation {
	return Invocation{
		Name:          name,
		Route:         "role_preload",
		InvocationID:  invocationID,
		AtomicGroupID: invocationID,
	}
}

// FrozenPreload returns the catalog name, rendered body and typed provenance a
// fresh role preload freezes from its prepared activation. Blank rendered
// content freezes nothing.
func FrozenPreload(item Prepared) (name, body string, metadata schema.FrozenSkillPreload, ok bool) {
	if strings.TrimSpace(item.Rendered.Content) == "" {
		return "", "", schema.FrozenSkillPreload{}, false
	}
	name = item.Loaded.Descriptor.CatalogName
	return name, item.Rendered.Content, schema.FrozenSkillPreload{
		Name:           name,
		Description:    item.Loaded.Descriptor.Meta.Description,
		Source:         item.Loaded.Descriptor.Meta.SkillFile,
		FileDigest:     item.Loaded.Digest,
		RenderedDigest: item.Rendered.Digest,
	}, true
}

// SeedPreloads preserves any restored role metadata independently of ordinary activations.
func SeedPreloads(lifecycle *schema.SkillLifecycleSnapshot, preloads []schema.FrozenSkillPreload) {
	changed := false
	for _, metadata := range preloads {
		if metadata.Name == "" {
			continue
		}
		entry := lifecycle.Inventory[metadata.Name]
		if entry.Preload != nil {
			continue
		}
		record := metadata
		entry.Preload = &record
		lifecycle.Inventory[metadata.Name] = entry
		changed = true
	}
	if changed {
		lifecycle.Revision++
	}
}

// DropPreloads removes only the unavailable role provenance. An independent
// ordinary activation of the same name survives.
func DropPreloads(lifecycle *schema.SkillLifecycleSnapshot, dropped map[string]bool) {
	changed := false
	for name := range dropped {
		entry := lifecycle.Inventory[name]
		if entry.Preload == nil {
			continue
		}
		entry.Preload = nil
		if entry.Ordinary == nil {
			delete(lifecycle.Inventory, name)
		} else {
			lifecycle.Inventory[name] = entry
		}
		changed = true
	}
	if changed {
		lifecycle.Revision++
	}
}

// DeliverExternal records a tools-only result, which has no later native
// dispatch at which to finalize the activation.
func DeliverExternal(lifecycle *schema.SkillLifecycleSnapshot, activation schema.OrdinarySkillActivation) {
	if lifecycle.Inventory == nil {
		lifecycle.Inventory = map[string]schema.SkillInventoryEntry{}
	}
	entry := lifecycle.Inventory[activation.Identity.Name]
	entry.Ordinary = &activation
	lifecycle.Inventory[activation.Identity.Name] = entry
	lifecycle.Revision++
}
