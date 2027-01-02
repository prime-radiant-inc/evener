package skillstate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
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

// ActivationAdmission holds one prepared batch entry staged into the runtime
// lifecycle before metadata persistence and carrier publication.
type ActivationAdmission struct {
	Obligation schema.SkillDeliveryObligation
	Carrier    schema.Turn
	Duplicate  bool
}

// SelectedInvocations builds the deduplicated atomic invocation group for a
// durable client selection. Caller holds the session lock.
func (r *Runtime) SelectedInvocations(skillNames []string, inputID, clientMutationID, route string) ([]Invocation, error) {
	if len(skillNames) == 0 {
		return nil, nil
	}
	invocations := make([]Invocation, 0, len(skillNames))
	// Normalization deliberately retains duplicate client selections, but one
	// atomic group must not carry two invocations under the SAME identity
	// (InvocationID derives from the name): the first occurrence wins and the
	// request order is preserved.
	seen := make(map[string]bool, len(skillNames))
	for _, name := range skillNames {
		descriptor, err := r.catalog.ResolveExact(name)
		if err != nil {
			return nil, &ActivationError{
				Invocation: Invocation{Name: name, Route: route},
				Code:       "source_missing",
				Err:        err,
			}
		}
		if seen[descriptor.CatalogName] {
			continue
		}
		seen[descriptor.CatalogName] = true
		invocations = append(invocations, Invocation{
			Name:             descriptor.CatalogName,
			Route:            route,
			InvocationID:     inputID + ":" + name,
			ClientMutationID: clientMutationID,
			AtomicGroupID:    inputID,
		})
	}
	return invocations, nil
}

// QueuePendingIfUnobligated retains batch in the in-process retry queue when
// none of its invocations reached durable obligations. Caller holds the session lock.
func (r *Runtime) QueuePendingIfUnobligated(batch *Batch) {
	if batch != nil && !batch.HasObligations(&r.lifecycle) {
		r.pendingAdmissions = append(r.pendingAdmissions, batch)
	}
}

// TakePendingAdmissions drains and returns the in-process retry queue.
// Caller holds the session lock.
func (r *Runtime) TakePendingAdmissions() []*Batch {
	pending := r.pendingAdmissions
	r.pendingAdmissions = nil
	return pending
}

// RequeuePendingAdmissions appends failed retry batches back onto the
// in-process retry queue. Caller holds the session lock.
func (r *Runtime) RequeuePendingAdmissions(failed []*Batch) {
	if len(failed) > 0 {
		r.pendingAdmissions = append(r.pendingAdmissions, failed...)
	}
}

// ResolveInvocation resolves one invocation's descriptor and claims the
// first-activation collision notice if one has not yet been emitted.
// Caller holds the session lock.
func (r *Runtime) ResolveInvocation(invocation Invocation) (Invocation, skill.Descriptor, *CollisionNotice, error) {
	var descriptor skill.Descriptor
	if source := invocation.Source; source != nil {
		// A legacy name/body has no reliable declared identity or source. Never
		// infer these from the current catalog or silently retarget a collision.
		if source.Name == "" || source.DeclaredName == "" || source.Source == "" {
			return invocation, skill.Descriptor{}, nil, &ActivationError{
				Invocation: invocation,
				Code:       "invalid_metadata",
				Err:        errors.New("continuation requires recorded name, declared name and source"),
			}
		}
		copiedSource := *source
		invocation.Source = &copiedSource
		descriptor = skill.Descriptor{
			CatalogName: source.Name,
			Meta:        skill.SkillMeta{Name: source.DeclaredName, SkillFile: source.Source, Dir: filepath.Dir(source.Source)},
		}
		return invocation, descriptor, nil, nil
	}
	resolved, err := r.catalog.Resolve(invocation.Name)
	if err != nil {
		code := "source_missing"
		var resolution *skill.ResolutionError
		if errors.As(err, &resolution) && resolution.Kind == "ambiguous" {
			code = "invalid_metadata"
		}
		return invocation, skill.Descriptor{}, nil, &ActivationError{Invocation: invocation, Code: code, Err: err}
	}
	return invocation, resolved, r.claimCollisionWarning(invocation, resolved), nil
}

func (r *Runtime) claimCollisionWarning(invocation Invocation, descriptor skill.Descriptor) *CollisionNotice {
	if invocation.Source != nil {
		return nil
	}
	switch invocation.Route {
	case "model_tool", "user_slash", "user_selection":
	default:
		return nil
	}
	name := descriptor.CatalogName
	collisions := r.collisions[name]
	if len(collisions) == 0 {
		return nil
	}
	winner := descriptor.Meta.SkillFile
	var shadowed []string
	seen := make(map[string]bool, len(collisions))
	for _, diagnostic := range collisions {
		if diagnostic.OtherSource == "" || diagnostic.OtherSource == winner || seen[diagnostic.OtherSource] {
			continue
		}
		seen[diagnostic.OtherSource] = true
		shadowed = append(shadowed, diagnostic.OtherSource)
	}
	if len(shadowed) == 0 || r.collisionWarned[name] {
		return nil
	}
	if r.collisionWarned == nil {
		r.collisionWarned = make(map[string]bool)
	}
	r.collisionWarned[name] = true
	return &CollisionNotice{Name: name, Winner: winner, Shadowed: shadowed}
}

// LoadInvocation reads the invocation's complete source from disk after
// verifying session availability. Must be called without holding the session lock.
func LoadInvocation(ctx context.Context, invocation Invocation, descriptor skill.Descriptor, available bool) (skill.LoadedSkill, error) {
	if err := ctx.Err(); err != nil {
		return skill.LoadedSkill{}, err
	}
	if !available {
		return skill.LoadedSkill{}, UnavailableActivationError(invocation, descriptor.CatalogName)
	}
	loaded, diagnostics, err := LoadInvocationSource(invocation, descriptor)
	if err != nil {
		code := "invalid_metadata"
		for _, diagnostic := range diagnostics {
			switch diagnostic.Category {
			case "unreadable_source":
				code = "source_missing"
			case "source_identity_changed":
				code = "source_changed"
			}
		}
		return skill.LoadedSkill{}, &ActivationError{Invocation: invocation, Code: code, Err: err}
	}
	return loaded, nil
}

// CheckInvocationPolicy verifies current invocation controls against the
// runtime's source-bound user authorization. Caller holds the session lock.
func (r *Runtime) CheckInvocationPolicy(invocation Invocation, loaded skill.LoadedSkill) error {
	if !InvocationAllowed(invocation.Route, loaded.Descriptor.Controls, Authorized(&r.lifecycle, loaded.Descriptor)) {
		return &ActivationError{Invocation: invocation, Code: "policy_denied", Err: errors.New("current invocation controls deny this route")}
	}
	return nil
}

// MintNextOperationID assigns the next lifecycle operation identity.
// Caller holds the session lock and persists meta before exposing the ID.
func (r *Runtime) MintNextOperationID() string {
	return MintOperationID(&r.lifecycle)
}

// StageActivationBatch adds obligations for batch to the runtime lifecycle and
// prepares carrier turns for non-duplicate bodies. Caller holds the session lock.
func (r *Runtime) StageActivationBatch(sessionID string, batch *Batch) []ActivationAdmission {
	if batch == nil {
		return nil
	}
	admissions := make([]ActivationAdmission, 0, len(batch.Items))
	for _, item := range batch.Items {
		obligation, duplicate := AdmitActivation(&r.lifecycle, item)
		adm := ActivationAdmission{Obligation: obligation, Duplicate: duplicate}
		if !duplicate {
			outcome := schema.SkillActivationOutcome{
				SessionID:        sessionID,
				InvocationID:     item.Invocation.InvocationID,
				ToolCallID:       item.Invocation.ToolCallID,
				ClientMutationID: item.Invocation.ClientMutationID,
				Identity:         obligation.Identity,
				Status:           "pending",
			}
			carrier := schema.NewTurn(schema.TurnSystem, llm.UserMachinery(item.Rendered.Content))
			carrier.SkillState = &schema.SkillTurnState{
				Outcomes:    []schema.SkillActivationOutcome{outcome},
				Obligations: []schema.SkillDeliveryObligation{obligation},
			}
			adm.Carrier = carrier
		}
		admissions = append(admissions, adm)
	}
	return admissions
}

// RecordActivationCarriers durably appends each non-duplicate carrier turn
// after the batch's obligations have been persisted.
func (r *Runtime) RecordActivationCarriers(host Host, admissions []ActivationAdmission) error {
	for _, adm := range admissions {
		if adm.Duplicate {
			continue
		}
		if err := r.RecordCarrierDurably(host, adm.Carrier, adm.Carrier); err != nil {
			return err
		}
	}
	return nil
}

// DropUnavailablePreloads removes role preloads this session cannot follow
// from the supplied parallel name/body slices, frozen preload metadata, and
// restored lifecycle inventory. Caller holds the session lock.
func (r *Runtime) DropUnavailablePreloads(avail skill.SessionAvailability, names, bodies []string, frozen []schema.FrozenSkillPreload) ([]string, []string, []schema.FrozenSkillPreload, bool) {
	pairsAligned := len(names) > 0 && len(names) == len(bodies)
	candidates := make([]string, 0, len(names)+len(frozen))
	if pairsAligned {
		candidates = append(candidates, names...)
	}
	for _, metadata := range frozen {
		candidates = append(candidates, metadata.Name)
	}
	for name, entry := range r.lifecycle.Inventory {
		if entry.Preload != nil {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return names, bodies, frozen, false
	}
	frozenSource := make(map[string]string, len(frozen))
	for _, metadata := range frozen {
		if metadata.Source != "" {
			frozenSource[metadata.Name] = metadata.Source
		}
	}
	dropped := make(map[string]bool)
	for _, name := range candidates {
		if !r.PreloadAvailable(avail, name, frozenSource[name]) {
			dropped[name] = true
		}
	}
	if len(dropped) == 0 {
		return names, bodies, frozen, false
	}
	if pairsAligned {
		keptNames := make([]string, 0, len(names))
		keptBodies := make([]string, 0, len(bodies))
		for i, name := range names {
			if dropped[name] {
				continue
			}
			keptNames = append(keptNames, name)
			keptBodies = append(keptBodies, bodies[i])
		}
		names, bodies = keptNames, keptBodies
	}
	if len(frozen) > 0 {
		kept := make([]schema.FrozenSkillPreload, 0, len(frozen))
		for _, metadata := range frozen {
			if dropped[metadata.Name] {
				continue
			}
			kept = append(kept, metadata)
		}
		frozen = kept
	}
	DropPreloads(&r.lifecycle, dropped)
	return names, bodies, frozen, true
}

// BuildToolResult constructs the use_skill tool result and, in tools-only
// mode, records external delivery into the runtime inventory. Caller holds the
// session lock.
func (r *Runtime) BuildToolResult(sessionID, toolCallID, invocationID string, item Prepared, toolsOnly bool) (tool.StateResult, string) {
	identity := Identity(item)
	prior := r.lifecycle.Inventory[identity.Name].Ordinary
	provisional := !toolsOnly && prior != nil && prior.Identity == identity
	activation := OrdinaryActivation(item, prior)
	if toolsOnly {
		DeliverExternal(&r.lifecycle, activation)
	}
	outcome := schema.SkillActivationOutcome{
		SessionID:    sessionID,
		InvocationID: invocationID,
		ToolCallID:   toolCallID,
		Identity:     identity,
		Activation:   &activation,
		Status:       "pending",
	}
	obligation := &schema.SkillDeliveryObligation{
		InvocationID:  invocationID,
		ToolCallID:    toolCallID,
		AtomicGroupID: invocationID,
		Identity:      identity,
		Route:         "model_tool",
	}
	if provisional {
		outcome.Status = "already_present"
		out := sysmsg.Notification(fmt.Sprintf("Skill %q is already active with identical content (source %s); its complete instructions remain in this conversation.", identity.Name, identity.Source))
		return tool.StateResult{
			Output: out,
			State:  ToolState{Outcome: outcome, Obligation: obligation},
		}, identity.Name
	}
	return tool.StateResult{
		Output:                item.Rendered.Content,
		RequireCompleteOutput: true,
		State:                 ToolState{Outcome: outcome, Obligation: obligation},
	}, identity.Name
}

// DocReadFunc executes a read_file call for a filesystem companion doc,
// applying pre/post hooks, containment checks, and sandbox escalation.
type DocReadFunc func(ctx context.Context, callID, skillRoot, readPath, skillName, doc string, confined bool, cenv execenv.FileStater) (tool.ExecResult, string, error)

// LoadDoc reads one companion document from an already-prepared skill. Bundled
// skills read the embedded tree directly; filesystem skills delegate to readDoc
// so read_file's authorization, hooks, sandbox confinement, and escalation apply.
func LoadDoc(ctx context.Context, env execenv.ExecutionEnvironment, canReadFile bool, loaded skill.LoadedSkill, doc, toolCallID string, readDoc DocReadFunc) (any, error) {
	name := loaded.Descriptor.CatalogName
	if loaded.Descriptor.Bundled {
		content, source, err := skill.ReadBundledDoc(loaded.Descriptor, doc)
		if err != nil {
			return docFailure(err)
		}
		return tool.StateResult{
			Output:                skill.RenderDoc(skill.SkillDocDocument{Skill: name, Doc: doc, Source: source, Content: content}),
			RequireCompleteOutput: true,
		}, nil
	}
	if !canReadFile {
		return docFailure(errors.New("use_skill: read_file is not authorized in this session"))
	}
	cenv, confined := env.(execenv.FileStater)
	skillRoot, readPath := ResolveDocPath(cenv, loaded.Descriptor.Meta, doc)
	res, sourcePath, err := readDoc(ctx, toolCallID, skillRoot, readPath, name, doc, confined, cenv)
	if err != nil {
		return docFailure(err)
	}
	if res.IsError {
		err := res.Err
		if err == nil {
			err = errors.New(res.Output)
		} else if res.Output != "" && res.Output != err.Error() {
			err = fmt.Errorf("%s: %w", res.Output, err)
		}
		return docFailure(err)
	}
	if len(res.ImageData) > 0 {
		return docFailure(fmt.Errorf("use_skill: companion doc %q is binary/media; use read_file directly", doc))
	}
	content, notice := DocContent(res)
	return tool.StateResult{
		Output:                skill.RenderDoc(skill.SkillDocDocument{Skill: name, Doc: doc, Source: sourcePath, Content: content, Notice: notice}),
		RequireCompleteOutput: true,
	}, nil
}
