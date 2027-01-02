package skillstate

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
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

// PrepareSelectedInput prepares the skill activations a durable client input
// selected, as ONE atomic group tied to the input's durable identity.
// Catalog.ResolveExact pins the canonical identity the client named -- a bare
// suffix or unknown name is a consumption-time failure, never a silent
// retarget to a different collision winner. Route is supplied by the trusted
// session caller. Preparation publishes no inventory, so a failure needs no
// rollback.
func (r *Runtime) PrepareSelectedInput(ctx context.Context, host Host, skillNames []string, inputID, clientMutationID, route string) (*Batch, error) {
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
	return r.PrepareActivations(ctx, host, invocations)
}

// AdmitPreparedSelection admits one prepared selection whose input turn is
// already durably recorded. A failure that left no durable obligation keeps
// the batch in pendingAdmissions, where the next model request retries it
// before building anything (AdmitPendingSelections). A failure whose
// obligations DID reach disk is already recoverable at the next dispatch seam,
// so it is not retained.
func (r *Runtime) AdmitPreparedSelection(host Host, batch *Batch) {
	if batch == nil {
		return
	}
	if err := r.AdmitActivationBatch(host, batch); err != nil {
		host.Lock()
		if !batch.HasObligations(&r.lifecycle) {
			r.pendingAdmissions = append(r.pendingAdmissions, batch)
		}
		host.Unlock()
		host.EmitWarning("admitting a prepared skill selection failed", err)
	}
}

// AdmitPendingSelections retries every prepared selection whose admission
// never reached durable obligations, before the caller builds its request. A
// persistent failure is returned so the whole request fails visibly instead of
// being dispatched without the instructions the selection asked for, and the
// batch stays pending for the next attempt.
func (r *Runtime) AdmitPendingSelections(host Host) error {
	host.Lock()
	pending := r.pendingAdmissions
	r.pendingAdmissions = nil
	host.Unlock()
	if len(pending) == 0 {
		return nil
	}
	var failed []*Batch
	var firstErr error
	for _, batch := range pending {
		if err := r.AdmitActivationBatch(host, batch); err != nil {
			failed = append(failed, batch)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if len(failed) > 0 {
		host.Lock()
		r.pendingAdmissions = append(r.pendingAdmissions, failed...)
		host.Unlock()
	}
	return firstErr
}

// ReconcilePendingSelections re-drives user selections whose durable typed
// input record survived but whose admission did not. It runs once at restore,
// before any dispatch, over ALL decoded transcript entries. It reports whether
// any carrier turn joined the history.
func (r *Runtime) ReconcilePendingSelections(ctx context.Context, host Host, entries iter.Seq2[int, transcript.Entry]) bool {
	host.Lock()
	covered := CoveredSelections(&r.lifecycle)
	host.Unlock()
	covered.IncludeTranscript(entries)
	appended := false
	for _, entry := range entries {
		invocations := covered.Missing(&entry.Turn)
		if len(invocations) == 0 {
			continue
		}
		historyBefore := len(host.HistoryCopy())
		batch, err := r.PrepareActivations(ctx, host, invocations)
		if err != nil {
			host.EmitWarning("reconciling lost skill selection failed", err)
			continue
		}
		r.AdmitPreparedSelection(host, batch)
		appended = len(host.HistoryCopy()) > historyBefore || appended
	}
	return appended
}

// PrepareActivations reads complete sources and checks current controls.
// It neither changes inventory/obligations nor persists or publishes success.
func (r *Runtime) PrepareActivations(ctx context.Context, host Host, invocations []Invocation) (*Batch, error) {
	batch := &Batch{Items: make([]Prepared, 0, len(invocations))}
	for _, invocation := range invocations {
		loaded, err := r.PrepareInvocation(ctx, host, invocation)
		if err != nil {
			return nil, err
		}
		rendered := skill.Render(loaded)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch.Items = append(batch.Items, Prepared{Invocation: invocation, Loaded: loaded, Rendered: rendered})
	}
	return batch, nil
}

// PrepareInvocation resolves one invocation's exact source, reports the
// catalog collision, refuses a skill this session cannot follow, and applies
// the current invocation controls. It neither changes inventory nor persists.
func (r *Runtime) PrepareInvocation(ctx context.Context, host Host, invocation Invocation) (skill.LoadedSkill, error) {
	if err := ctx.Err(); err != nil {
		return skill.LoadedSkill{}, err
	}
	var descriptor skill.Descriptor
	if source := invocation.Source; source != nil {
		// A legacy name/body has no reliable declared identity or source. Never
		// infer these from the current catalog or silently retarget a collision.
		if source.Name == "" || source.DeclaredName == "" || source.Source == "" {
			return skill.LoadedSkill{}, &ActivationError{Invocation: invocation, Code: "invalid_metadata", Err: errors.New("continuation requires recorded name, declared name and source")}
		}
		copiedSource := *source
		invocation.Source = &copiedSource
		descriptor = skill.Descriptor{CatalogName: source.Name, Meta: skill.SkillMeta{Name: source.DeclaredName, SkillFile: source.Source, Dir: filepath.Dir(source.Source)}}
	} else {
		host.Lock()
		resolved, err := r.catalog.Resolve(invocation.Name)
		host.Unlock()
		if err != nil {
			code := "source_missing"
			var resolution *skill.ResolutionError
			if errors.As(err, &resolution) && resolution.Kind == "ambiguous" {
				code = "invalid_metadata"
			}
			return skill.LoadedSkill{}, &ActivationError{Invocation: invocation, Code: code, Err: err}
		}
		descriptor = resolved
	}
	// A genuine activation that resolves the name reports the catalog choice
	// before any source read or control check can refuse it.
	r.warnFirstCollision(host, invocation, descriptor)
	// A skill this session cannot follow is refused before its source is
	// read, on every route, whatever the source controls say.
	if !host.SkillAvailable(descriptor.CatalogName) {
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
	host.Lock()
	authorized := Authorized(&r.lifecycle, loaded.Descriptor)
	host.Unlock()
	if !InvocationAllowed(invocation.Route, loaded.Descriptor.Controls, authorized) {
		return skill.LoadedSkill{}, &ActivationError{Invocation: invocation, Code: "policy_denied", Err: errors.New("current invocation controls deny this route")}
	}
	return loaded, nil
}

// warnFirstCollision reports one warning for a catalog name the first time a
// genuine model or user activation resolves it.
func (r *Runtime) warnFirstCollision(host Host, invocation Invocation, descriptor skill.Descriptor) {
	if invocation.Source != nil {
		return
	}
	switch invocation.Route {
	case "model_tool", "user_slash", "user_selection":
	default:
		return
	}
	name := descriptor.CatalogName
	collisions := r.collisions[name]
	if len(collisions) == 0 {
		return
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
	if len(shadowed) == 0 {
		return
	}
	host.Lock()
	if r.collisionWarned[name] {
		host.Unlock()
		return
	}
	if r.collisionWarned == nil {
		r.collisionWarned = make(map[string]bool)
	}
	r.collisionWarned[name] = true
	host.Unlock()
	host.EmitCollisionWarning(name, winner, shadowed)
}

// MintOperationID assigns the session's next lifecycle operation identity and
// persists the counter BEFORE the identity can reach any durable carrier.
func (r *Runtime) MintOperationID(host Host) (string, error) {
	host.Lock()
	id := MintOperationID(&r.lifecycle)
	host.Unlock()
	if err := host.SaveMeta(); err != nil {
		host.EmitWarning("persisting skill operation identity failed", err)
		return "", err
	}
	return id, nil
}

// AdmitActivationBatch admits a prepared activation batch: each activation's
// complete rendered instructions are recorded as a separately identifiable
// typed context turn, and the pending delivery obligations are persisted
// before any dispatch or restart can lose them.
func (r *Runtime) AdmitActivationBatch(host Host, batch *Batch) error {
	if batch == nil {
		return nil
	}
	type admission struct {
		obligation schema.SkillDeliveryObligation
		carrier    schema.Turn
		duplicate  bool
	}
	admissions := make([]admission, 0, len(batch.Items))
	sessionID := host.SessionID()
	for _, item := range batch.Items {
		host.Lock()
		obligation, duplicate := AdmitActivation(&r.lifecycle, item)
		host.Unlock()
		adm := admission{obligation: obligation, duplicate: duplicate}
		if duplicate {
			admissions = append(admissions, adm)
			continue
		}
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
		adm.carrier = carrier
		admissions = append(admissions, adm)
	}
	// Obligations must be durable BEFORE any carrier is published.
	if err := host.SaveMeta(); err != nil {
		added := make([]schema.SkillDeliveryObligation, 0, len(admissions))
		for _, adm := range admissions {
			added = append(added, adm.obligation)
		}
		host.Lock()
		RollbackObligations(&r.lifecycle, added)
		host.Unlock()
		host.EmitWarning("saving skill delivery obligations failed", err)
		return err
	}
	for _, adm := range admissions {
		if adm.duplicate {
			continue
		}
		if err := r.RecordCarrierDurably(host, adm.carrier, adm.carrier); err != nil {
			return err
		}
	}
	return nil
}

// SeedFrozenPreloads enters this session's role preloads into the lifecycle
// inventory. It runs only after the permanent prompt carrying them was admitted.
func (r *Runtime) SeedFrozenPreloads(host Host, preloads []schema.FrozenSkillPreload) {
	if len(preloads) == 0 {
		return
	}
	host.Lock()
	defer host.Unlock()
	SeedPreloads(&r.lifecycle, preloads)
}

// DropUnavailablePreloads removes role preloads this session cannot follow
// from the supplied parallel name/body slices, frozen preload metadata, and
// restored lifecycle inventory.
func (r *Runtime) DropUnavailablePreloads(host Host, names, bodies []string, frozen []schema.FrozenSkillPreload) ([]string, []string, []schema.FrozenSkillPreload, bool) {
	pairsAligned := len(names) > 0 && len(names) == len(bodies)
	candidates := make([]string, 0, len(names)+len(frozen))
	if pairsAligned {
		candidates = append(candidates, names...)
	}
	for _, metadata := range frozen {
		candidates = append(candidates, metadata.Name)
	}
	host.Lock()
	for name, entry := range r.lifecycle.Inventory {
		if entry.Preload != nil {
			candidates = append(candidates, name)
		}
	}
	host.Unlock()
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
		if !r.PreloadAvailable(host, name, frozenSource[name]) {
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
	host.Lock()
	DropPreloads(&r.lifecycle, dropped)
	host.Unlock()
	return names, bodies, frozen, true
}

// ToolActivate is the use_skill handler body.
func (r *Runtime) ToolActivate(ctx context.Context, host Host, skillName, toolCallID string) (any, error) {
	descriptor, err := r.catalog.Resolve(skillName)
	if err != nil {
		return nil, err
	}
	invocationID, err := r.MintOperationID(host)
	if err != nil {
		return nil, err
	}
	invocation := Invocation{
		Name:          descriptor.CatalogName,
		Route:         "model_tool",
		InvocationID:  invocationID,
		ToolCallID:    toolCallID,
		AtomicGroupID: invocationID,
	}
	batch, err := r.PrepareActivations(ctx, host, []Invocation{invocation})
	if err != nil {
		return nil, err
	}
	item := batch.Items[0]
	identity := Identity(item)
	toolsOnly := host.ToolsOnly()
	host.Lock()
	prior := r.lifecycle.Inventory[identity.Name].Ordinary
	provisional := !toolsOnly && prior != nil && prior.Identity == identity
	host.Unlock()
	activation := OrdinaryActivation(item, prior)
	if toolsOnly {
		host.Lock()
		DeliverExternal(&r.lifecycle, activation)
		host.Unlock()
		_ = host.SaveMeta()
		host.EmitSkillActivated(identity.Name)
	}
	outcome := schema.SkillActivationOutcome{
		SessionID:    host.SessionID(),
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
		}, nil
	}
	return tool.StateResult{
		Output:                item.Rendered.Content,
		RequireCompleteOutput: true,
		State:                 ToolState{Outcome: outcome, Obligation: obligation},
	}, nil
}

// DocReadFunc executes a read_file call for a filesystem companion doc,
// applying pre/post hooks, containment checks, and sandbox escalation.
type DocReadFunc func(ctx context.Context, callID, skillRoot, readPath, skillName, doc string, confined bool, cenv execenv.FileStater) (tool.ExecResult, string, error)

// LoadDoc reads one companion document. Bundled skills read the embedded tree
// directly; filesystem skills delegate to readDoc so read_file's
// authorization, hooks, sandbox confinement, and escalation all apply.
func (r *Runtime) LoadDoc(ctx context.Context, host Host, env execenv.ExecutionEnvironment, canReadFile bool, skillName, rawDoc, toolCallID string, readDoc DocReadFunc) (any, error) {
	doc, err := NormalizeDocPath(rawDoc)
	if err != nil {
		return docFailure(err)
	}
	loaded, err := r.PrepareInvocation(ctx, host, Invocation{Name: skillName, Route: "model_tool", ToolCallID: toolCallID})
	if err != nil {
		return docFailure(err)
	}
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
