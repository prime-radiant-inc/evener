package skillstate

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
)

// Runtime owns a session's discovered skill catalog, startup collision
// diagnostics, durable lifecycle metadata, and in-process pending admission
// retry queue. Access to mutable fields is serialized by the host's lock.
type Runtime struct {
	catalog           skill.Catalog
	collisions        map[string][]skill.Diagnostic
	collisionWarned   map[string]bool
	lifecycle         schema.SkillLifecycleSnapshot
	pendingAdmissions []*Batch
}

// NewRuntime initializes a Runtime with an allocated lifecycle inventory map.
func NewRuntime() Runtime {
	return Runtime{
		lifecycle: schema.SkillLifecycleSnapshot{
			Inventory: make(map[string]schema.SkillInventoryEntry),
		},
	}
}

// Host supplies the narrow session-owned lock, persistence, event,
// availability, history, and compaction-note seams required by Runtime.
type Host interface {
	SessionID() string
	ToolsOnly() bool
	Lock()
	Unlock()
	SaveMeta() error
	// SaveMetaAtomically serializes mutate, metadata save, and rollback under
	// the host's meta-save lock so a concurrent autosave cannot persist
	// transient state between a failed save and its rollback. The host lock is
	// held only during mutate and rollback, never during the save itself.
	SaveMetaAtomically(mutate func() bool, rollback func()) error
	EmitWarning(prefix string, err error)
	EmitWarningMessage(msg string)
	EmitCollisionWarning(name, winner string, shadowed []string)
	EmitSkillActivated(name string)
	AppendTurnDurably(live, persisted schema.Turn, onCommit func()) error
	HistoryCopy() []schema.Turn
	HydrateHistory(turns []schema.Turn) []schema.Turn
	HydrateResidentHistory() []schema.Turn
	SkillAvailable(name string) bool
	DescriptorAvailable(d skill.Descriptor) bool
	CanUseSkillTool() bool
	ReminderFits(content string) bool
	PinnedNoteGenLocked() uint64
	SetPinnedNoteLocked(note string, gen uint64)
	SetForceCompactLocked(requested bool, instructions string)
}

// ActivationError preserves machine-readable failure identity and the
// original error for callers. Preparation never claims a successful delivery.
type ActivationError struct {
	Invocation Invocation
	Code       string
	Err        error
}

func (e *ActivationError) Error() string {
	return fmt.Sprintf("skill %q (%s): %v", e.Invocation.Name, e.Code, e.Err)
}

func (e *ActivationError) Unwrap() error { return e.Err }

// UnavailableActivationError is the typed denial for a skill this session
// cannot follow. Fresh activation and resumed delivery share it so the code and
// message cannot drift between the two paths.
func UnavailableActivationError(invocation Invocation, canonicalName string) error {
	need := "tools"
	if canonicalName == skill.GardeningMemorySkillName {
		need = "the memory save tools"
	}
	return &ActivationError{
		Invocation: invocation,
		Code:       "policy_denied",
		Err:        fmt.Errorf("skill %q needs %s this session does not have", canonicalName, need),
	}
}

// ActivationErrorCode extracts the machine-readable failure code.
func ActivationErrorCode(err error) string {
	if failure, ok := errors.AsType[*ActivationError](err); ok {
		return failure.Code
	}
	return "invalid_metadata"
}

// DocError marks a companion-doc failure, which is not an activation failure
// and must not project a failed SkillActivationOutcome.
type DocError struct{ Err error }

func (e *DocError) Error() string { return e.Err.Error() }
func (e *DocError) Unwrap() error { return e.Err }

func docFailure(err error) (any, error) { return nil, &DocError{Err: err} }

// CompactionSaveError is the typed outcome of an accepted compaction operation
// whose metadata save failed. It retains the failed operation's generation and
// retirement reason; the request is retryable because the operation was
// retired from memory, leaving the cycle free.
type CompactionSaveError struct {
	Generation uint64
	Reason     string
	Err        error
}

func (e *CompactionSaveError) Error() string {
	return fmt.Sprintf("compaction operation %d not durable (%s): %v", e.Generation, e.Reason, e.Err)
}

func (e *CompactionSaveError) Unwrap() error { return e.Err }

// ToolState is the typed pending identity a use_skill execution hands the
// session through the tool-state side channel (TOOL_CALL_END's tool_state;
// never model-facing prose). The round's tool-results append decodes it into
// the turn's SkillTurnState and persists the obligation.
type ToolState struct {
	Outcome    schema.SkillActivationOutcome   `json:"outcome"`
	Obligation *schema.SkillDeliveryObligation `json:"obligation,omitempty"`
}

// Catalog returns the discovered skill catalog. Callers hold the host lock
// when concurrent mutation is possible.
func (r *Runtime) Catalog() skill.Catalog { return r.catalog }

// SetDiscovery replaces the discovered catalog and startup collision map.
func (r *Runtime) SetDiscovery(catalog skill.Catalog, collisions map[string][]skill.Diagnostic) {
	r.catalog = catalog
	r.collisions = collisions
}

// Lifecycle returns the live durable skill lifecycle snapshot. Callers hold
// the host lock when accessing it concurrently.
func (r *Runtime) Lifecycle() *schema.SkillLifecycleSnapshot { return &r.lifecycle }

// SetLifecycle replaces the live durable skill lifecycle snapshot.
func (r *Runtime) SetLifecycle(lifecycle schema.SkillLifecycleSnapshot) { r.lifecycle = lifecycle }

// PendingAdmissions returns the queued prepared batches whose admission has
// not yet reached durable obligations. Callers hold the host lock.
func (r *Runtime) PendingAdmissions() []*Batch { return r.pendingAdmissions }

// ClearPendingAdmissions clears the in-process retry queue. Callers hold the
// host lock.
func (r *Runtime) ClearPendingAdmissions() { r.pendingAdmissions = nil }

// RestoreLifecycle hydrates the runtime's durable lifecycle from metadata,
// dropping any obligations matched by dropObligation.
func (r *Runtime) RestoreLifecycle(meta *schema.SkillLifecycleSnapshot, dropObligation func(schema.SkillDeliveryObligation) bool) {
	if meta == nil {
		return
	}
	r.lifecycle = meta.Clone()
	if dropObligation != nil {
		r.lifecycle.Obligations = slices.DeleteFunc(r.lifecycle.Obligations, dropObligation)
	}
}

// SetExternalLifecycle installs a cloned lifecycle snapshot from an external
// metadata sync (ToolsOnly host).
func (r *Runtime) SetExternalLifecycle(skills *schema.SkillLifecycleSnapshot) {
	if skills == nil {
		return
	}
	r.lifecycle = skills.Clone()
	if r.lifecycle.Inventory == nil {
		r.lifecycle.Inventory = map[string]schema.SkillInventoryEntry{}
	}
}

// HasPersistedState reports whether the lifecycle carries any durable state
// worth writing back to external session metadata.
func (r *Runtime) HasPersistedState() bool {
	return r.lifecycle.Revision > 0 || len(r.lifecycle.Inventory) > 0 || r.lifecycle.NextOperationGen > 0
}

// InventorySnapshot returns a detached copy of the session's successful skill
// inventory (activation metadata only, never bodies).
func (r *Runtime) InventorySnapshot(host Host) map[string]schema.SkillInventoryEntry {
	host.Lock()
	defer host.Unlock()
	return schema.CloneSkillInventory(r.lifecycle.Inventory)
}

// AdvertisedInventory returns the self-compact advertisement view: the loaded
// inventory minus anything this session cannot load, so the compact
// elicitation and its nudge never offer an unfollowable skill.
func (r *Runtime) AdvertisedInventory(host Host) map[string]schema.SkillInventoryEntry {
	inventory := r.InventorySnapshot(host)
	for name := range inventory {
		if !host.SkillAvailable(name) {
			delete(inventory, name)
		}
	}
	return inventory
}

// PreloadAvailable reports whether a preload with the given canonical name and
// optional frozen source path is followable by the host session.
func (r *Runtime) PreloadAvailable(host Host, name, recordedSource string) bool {
	if d, ok := r.catalog.Entries[name]; ok {
		// If the parent froze a non-bundled source (for example, an uncommitted
		// project override absent from a worktree child's checkout), keep the
		// frozen preload available even when the child's catalog winner is bundled.
		if recordedSource != "" && d.Bundled && filepath.Clean(recordedSource) != filepath.Clean(d.Meta.SkillFile) {
			d.Bundled = false
		}
		return host.DescriptorAvailable(d)
	}
	return host.SkillAvailable(name)
}
