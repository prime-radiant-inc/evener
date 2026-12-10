package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/bundled"
	"primeradiant.com/evener/llm"
)

// skillInvocation is server-created operation metadata. Only genuine user
// dispatch may assign user_slash or user_selection; client fields, model text,
// copied history and role input cannot establish that provenance.
type skillInvocation struct {
	Name, Route, InvocationID, ToolCallID, ClientMutationID, AtomicGroupID string
	Source                                                                 *schema.SkillContentIdentity // Non-nil only for continuation of this exact source.
}

type preparedSkillActivation struct {
	Invocation skillInvocation
	Loaded     skill.LoadedSkill
	Rendered   skill.RenderedSkill
}

type skillActivationBatch struct{ Items []preparedSkillActivation }

// durableSkillSelection carries a claimed durable input's prepared skill
// selection into the turn that consumes it. Err holds the preparation failure
// for a selection that could not be prepared: the turn records a visible
// failed input instead of dispatching dependent work, and the Selection still
// keeps the names and original prose.
type durableSkillSelection struct {
	Selection     *schema.SkillInputRecord
	Batch         *skillActivationBatch
	Err           error
	CommandInput  *schema.CommandInputRecord
	CommandBodies []string
}

type durableSkillSelectionContextKey struct{}

func withDurableSkillSelection(ctx context.Context, selection *durableSkillSelection) context.Context {
	return context.WithValue(ctx, durableSkillSelectionContextKey{}, selection)
}

func durableSkillSelectionFromContext(ctx context.Context) *durableSkillSelection {
	selection, _ := ctx.Value(durableSkillSelectionContextKey{}).(*durableSkillSelection)
	return selection
}

// durableSkillGroupID returns the durable identity one consumed input's
// invocations are grouped under: the queue entry's stable ID when the input
// was queued, otherwise the stable turn the mutation reserved (turn/start and
// every steering mutation reserve one), and the mutation ID as a last resort.
func durableSkillGroupID(input queuedInput) string {
	if input.ID != "" {
		return input.ID
	}
	if input.StableTurnID != "" {
		return input.StableTurnID
	}
	return input.ClientMutationID
}

// skillInputRecordFromQueued builds the typed input record for a durable
// selection: the user's original prose, the canonical names, and the atomic
// group identity the consumption tied the invocations to.
func skillInputRecordFromQueued(input queuedInput) *schema.SkillInputRecord {
	return &schema.SkillInputRecord{
		OriginalText:  input.Text,
		Names:         append([]string(nil), input.SkillNames...),
		AtomicGroupID: durableSkillGroupID(input),
	}
}

// recordPreparedSelection annotates an input record with the typed
// invocations a successful preparation produced for it. The prepared list is
// what reconcilePendingSkillSelections re-drives when the admission that
// should have followed was lost to a metadata save failure or a crash: the
// input turn is durable evidence of the user's selection, and this list is
// the exact admission it was owed. A nil batch (preparation failed) leaves
// the record unprepared, which marks it as a failure kept for correction —
// never re-delivered.
func recordPreparedSelection(record *schema.SkillInputRecord, batch *skillActivationBatch) {
	if record == nil || batch == nil {
		return
	}
	prepared := make([]schema.SkillSelectionInvocation, 0, len(batch.Items))
	for _, item := range batch.Items {
		prepared = append(prepared, schema.SkillSelectionInvocation{
			Name:         item.Invocation.Name,
			InvocationID: item.Invocation.InvocationID,
			Route:        item.Invocation.Route,
			Identity:     skillContentIdentity(item),
		})
	}
	record.Prepared = prepared
}

// prepareSelectedInput prepares the skill activations a durable client input
// selected, as ONE atomic group tied to the input's durable identity: every
// invocation shares the input's group ID and carries the causal client
// mutation. Catalog.ResolveExact pins the canonical identity the client named
// -- a bare suffix or unknown name is a consumption-time failure, never a
// silent retarget to a different collision winner. Route is supplied by the
// trusted session caller. Preparation, policy, and combined final admission
// are all-or-nothing: preparation publishes no inventory, so a failure needs
// no rollback.
func (s *Session) prepareSelectedInput(ctx context.Context, input queuedInput, route string) (*skillActivationBatch, error) {
	if len(input.SkillNames) == 0 {
		return nil, nil
	}
	inputID := durableSkillGroupID(input)
	invocations := make([]skillInvocation, 0, len(input.SkillNames))
	// Normalization deliberately retains duplicate client selections, but one
	// atomic group must not carry two invocations under the SAME identity
	// (InvocationID derives from the name): the first occurrence wins and the
	// request order is preserved.
	seen := make(map[string]bool, len(input.SkillNames))
	for _, name := range input.SkillNames {
		descriptor, err := s.skills.ResolveExact(name)
		if err != nil {
			return nil, &skillActivationError{
				Invocation: skillInvocation{Name: name, Route: route},
				Code:       "source_missing",
				Err:        err,
			}
		}
		if seen[descriptor.CatalogName] {
			continue
		}
		seen[descriptor.CatalogName] = true
		invocations = append(invocations, skillInvocation{
			Name:             descriptor.CatalogName,
			Route:            route,
			InvocationID:     inputID + ":" + name,
			ClientMutationID: input.ClientMutationID,
			AtomicGroupID:    inputID,
		})
	}
	return s.prepareSkillActivations(ctx, invocations)
}

// contextWithSelectedSkills prepares a claimed input's skills and commands
// and hands it to the consuming turn through the context. A preparation
// failure rides the same value: the turn records the visible failed input and
// dispatches no dependent work.
func (s *Session) contextWithSelectedSkills(ctx context.Context, queued queuedInput) context.Context {
	if len(queued.SkillNames) == 0 && len(queued.CommandNames) == 0 {
		return ctx
	}
	var record *schema.SkillInputRecord
	if len(queued.SkillNames) > 0 {
		record = skillInputRecordFromQueued(queued)
	}
	batch, err := s.prepareSelectedInput(ctx, queued, "user_selection")
	var bodies []string
	if err == nil && len(queued.CommandNames) > 0 && !s.clientMutationUserTranscriptIncorporated(queued.ClientMutationID, queued.StableTurnID) {
		bodies, err = s.prepareSelectedCommands(ctx, queued.CommandNames)
	}
	if err == nil {
		recordPreparedSelection(record, batch)
	}
	return withDurableSkillSelection(ctx, &durableSkillSelection{
		Selection:     record,
		Batch:         batch,
		Err:           err,
		CommandInput:  commandInputRecordFromQueued(queued),
		CommandBodies: bodies,
	})
}

// admitPreparedSkillSelection admits one prepared selection whose input turn is
// already durably recorded — a consumed steering message's, or a restored
// session's reconciliation of one. The prose cannot be unwritten, so the
// selection must not be lost, in this process or the next. A failure that left
// no durable obligation keeps the batch in pendingSkillAdmissions, where the
// next model request retries it before building anything
// (admitPendingSkillSelections) — the request either carries the instructions
// or fails visibly, and is never dispatched without them. A failure whose
// obligations DID reach disk is already recoverable at the next dispatch seam,
// so it is not retained. Either way the turn's typed input record keeps the
// prepared invocations for the next restore's reconciliation.
func (s *Session) admitPreparedSkillSelection(batch *skillActivationBatch) {
	if batch == nil {
		return
	}
	if err := s.admitSkillActivationBatch(batch); err != nil {
		s.mu.Lock()
		if !s.skillBatchObligationsDurableLocked(batch) {
			s.pendingSkillAdmissions = append(s.pendingSkillAdmissions, batch)
		}
		s.mu.Unlock()
		s.emit(warningDataFromError("admitting a prepared skill selection failed", err))
	}
}

// skillBatchObligationsDurableLocked reports whether any invocation in the
// batch already owns a durable delivery obligation — the discriminator between
// a failed save (nothing half-admits, so the batch must be retried from
// scratch) and a failed carrier write after a successful save (the obligations
// are durable and the dispatch seam re-delivers the bodies from them).
// Caller holds s.mu.
func (s *Session) skillBatchObligationsDurableLocked(batch *skillActivationBatch) bool {
	invocationIDs := make(map[string]bool, len(batch.Items))
	for _, item := range batch.Items {
		invocationIDs[item.Invocation.InvocationID] = true
	}
	for _, obligation := range s.skillLifecycle.Obligations {
		if invocationIDs[obligation.InvocationID] {
			return true
		}
	}
	return false
}

// admitPendingSkillSelections retries every prepared selection whose admission
// never reached durable obligations, before the caller builds its request. A
// persistent failure is returned so the whole request fails visibly instead of
// being dispatched without the instructions the selection asked for, and the
// batch stays pending for the next attempt.
func (s *Session) admitPendingSkillSelections() error {
	s.mu.Lock()
	pending := s.pendingSkillAdmissions
	s.pendingSkillAdmissions = nil
	s.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	var failed []*skillActivationBatch
	var firstErr error
	for _, batch := range pending {
		if err := s.admitSkillActivationBatch(batch); err != nil {
			failed = append(failed, batch)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if len(failed) > 0 {
		s.mu.Lock()
		s.pendingSkillAdmissions = append(s.pendingSkillAdmissions, failed...)
		s.mu.Unlock()
	}
	return firstErr
}

// reconcilePendingSkillSelections re-drives user selections whose durable
// typed input record survived but whose admission did not: a metadata save
// failure or a crash between the input turn and the obligation persist left
// the prepared invocations on the input record with no obligation, carrier,
// or delivery record anywhere. It runs once at restore, before any dispatch,
// over ALL decoded transcript entries — the input turn may predate the
// resume anchor, exactly like the compaction receipts.
//
// A prepared invocation is already covered — and never re-driven — when the
// snapshot still holds its obligation, the inventory recorded its delivery,
// or any transcript entry carries its identity in an outcome or obligation
// (a carrier or notification is published only after the obligation save
// succeeded, and a finalized failure keeps its record too). Re-admission
// goes through the same atomic prepare/admit path as a live selection, one
// input record at a time so one unavailable source cannot block another
// selection's group; a failure warns and leaves the durable record for the
// next restore. It reports whether any carrier turn joined the history, so
// the caller can refresh its retained transcript entry list.
func (s *Session) reconcilePendingSkillSelections(ctx context.Context, entries []transcript.Entry) bool {
	covered := map[string]bool{}
	s.mu.Lock()
	for _, obligation := range s.skillLifecycle.Obligations {
		covered[obligation.InvocationID] = true
	}
	for _, entry := range s.skillLifecycle.Inventory {
		if entry.Ordinary != nil && entry.Ordinary.InvocationID != "" {
			covered[entry.Ordinary.InvocationID] = true
		}
	}
	s.mu.Unlock()
	for i := range entries {
		state := entries[i].Turn.SkillState
		if state == nil {
			continue
		}
		for _, outcome := range state.Outcomes {
			covered[outcome.InvocationID] = true
		}
		for _, obligation := range state.Obligations {
			covered[obligation.InvocationID] = true
		}
	}
	appended := false
	for i := range entries {
		turn := &entries[i].Turn
		if turn.SkillState == nil || turn.SkillState.Input == nil {
			continue
		}
		input := turn.SkillState.Input
		var invocations []skillInvocation
		for _, prepared := range input.Prepared {
			if prepared.InvocationID == "" || covered[prepared.InvocationID] {
				continue
			}
			// One re-drive per invocation identity, even if a duplicated
			// record repeats it. The recorded identity pins the exact source
			// the preparation resolved: a name that now resolves elsewhere
			// (a same-name source change during the admission-loss window)
			// fails visibly here rather than silently retargeting.
			covered[prepared.InvocationID] = true
			source := prepared.Identity
			invocations = append(invocations, skillInvocation{
				Name:             prepared.Name,
				Route:            prepared.Route,
				InvocationID:     prepared.InvocationID,
				ClientMutationID: turn.ClientMutationID,
				AtomicGroupID:    input.AtomicGroupID,
				Source:           &source,
			})
		}
		if len(invocations) == 0 {
			continue
		}
		historyBefore := len(s.history)
		batch, err := s.prepareSkillActivations(ctx, invocations)
		if err != nil {
			s.emit(warningDataFromError("reconciling lost skill selection failed", err))
			continue
		}
		// Admission gates the next request on its own failure (it retains the
		// batch when nothing durable was written), while the durable input
		// record stays for the next restore either way. A preparation failure
		// above only warns: its source is gone, so there is nothing to admit,
		// and the durable record re-drives the same preparation at the next
		// restore rather than wedging this session on a source the user may
		// still repair.
		s.admitPreparedSkillSelection(batch)
		appended = len(s.history) > historyBefore || appended
	}
	return appended
}

// skillActivationError preserves machine-readable failure identity and the
// original error for callers. Preparation never claims a successful delivery.
type skillActivationError struct {
	Invocation skillInvocation
	Code       string
	Err        error
}

func (e *skillActivationError) Error() string {
	return fmt.Sprintf("skill %q (%s): %v", e.Invocation.Name, e.Code, e.Err)
}

func (e *skillActivationError) Unwrap() error { return e.Err }

func skillInvocationAllowed(route string, controls skill.InvocationControls, authorized bool) bool {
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

// unavailableSkillActivationError is the typed denial for a skill this session
// cannot follow. Fresh activation and resumed delivery share it so the code and
// message cannot drift between the two paths.
func unavailableSkillActivationError(invocation skillInvocation, canonicalName string) error {
	need := "tools"
	if canonicalName == gardeningMemorySkillName {
		need = "the memory save tools"
	}
	return &skillActivationError{
		Invocation: invocation,
		Code:       "policy_denied",
		Err:        fmt.Errorf("skill %q needs %s this session does not have", canonicalName, need),
	}
}

// prepareSkillActivations reads complete sources and checks current controls.
// It neither changes inventory/obligations nor persists or publishes success.
// Final admission and obligation satisfaction are separate transactions.
// admitSkillInvocationSource performs the shared admission ladder for one
// skill invocation (resolve, collision warning, session availability, live
// source load, and route-scoped invocation controls) without rendering the
// body or mutating durable operation counters.
func (s *Session) admitSkillInvocationSource(ctx context.Context, invocation skillInvocation) (skill.LoadedSkill, skillInvocation, error) {
	if err := ctx.Err(); err != nil {
		return skill.LoadedSkill{}, invocation, err
	}
	var descriptor skill.Descriptor
	if source := invocation.Source; source != nil {
		// A legacy name/body has no reliable declared identity or source. Never
		// infer these from the current catalog or silently retarget a collision.
		if source.Name == "" || source.DeclaredName == "" || source.Source == "" {
			return skill.LoadedSkill{}, invocation, &skillActivationError{Invocation: invocation, Code: "invalid_metadata", Err: errors.New("continuation requires recorded name, declared name and source")}
		}
		copiedSource := *source
		invocation.Source = &copiedSource
		descriptor = skill.Descriptor{CatalogName: source.Name, Meta: skill.SkillMeta{Name: source.DeclaredName, SkillFile: source.Source, Dir: filepath.Dir(source.Source)}}
	} else {
		s.mu.Lock()
		resolved, err := s.skills.Resolve(invocation.Name)
		s.mu.Unlock()
		if err != nil {
			code := "source_missing"
			var resolution *skill.ResolutionError
			if errors.As(err, &resolution) && resolution.Kind == "ambiguous" {
				code = "invalid_metadata"
			}
			return skill.LoadedSkill{}, invocation, &skillActivationError{Invocation: invocation, Code: code, Err: err}
		}
		descriptor = resolved
	}
	// A genuine activation that resolves the name reports the catalog choice
	// before any source read or control check can refuse it: the collision is
	// about which copy the catalog selected, not about whether this route may
	// use it.
	s.warnFirstSkillCollision(invocation, descriptor)
	// A skill this session cannot follow is refused before its source is
	// read, on every route, whatever the source controls say.
	if !s.skillAvailableToSession(descriptor.CatalogName) {
		return skill.LoadedSkill{}, invocation, unavailableSkillActivationError(invocation, descriptor.CatalogName)
	}
	loaded, diagnostics, err := loadSkillInvocationSource(invocation, descriptor)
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
		return skill.LoadedSkill{}, invocation, &skillActivationError{Invocation: invocation, Code: code, Err: err}
	}
	s.mu.Lock()
	entry := s.skillLifecycle.Inventory[loaded.Descriptor.CatalogName]
	authorized := entry.Ordinary != nil && entry.Ordinary.UserAuthorized &&
		entry.Ordinary.Identity.Name == loaded.Descriptor.CatalogName &&
		entry.Ordinary.Identity.Source == loaded.Descriptor.Meta.SkillFile
	s.mu.Unlock()
	if !skillInvocationAllowed(invocation.Route, loaded.Descriptor.Controls, authorized) {
		return skill.LoadedSkill{}, invocation, &skillActivationError{Invocation: invocation, Code: "policy_denied", Err: errors.New("current invocation controls deny this route")}
	}
	return loaded, invocation, nil
}

func (s *Session) prepareSkillActivations(ctx context.Context, invocations []skillInvocation) (*skillActivationBatch, error) {
	batch := &skillActivationBatch{Items: make([]preparedSkillActivation, 0, len(invocations))}
	for _, invocation := range invocations {
		loaded, normalized, err := s.admitSkillInvocationSource(ctx, invocation)
		if err != nil {
			return nil, err
		}
		rendered := skill.Render(loaded)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch.Items = append(batch.Items, preparedSkillActivation{Invocation: normalized, Loaded: loaded, Rendered: rendered})
	}
	return batch, nil
}

// warnFirstSkillCollision reports one warning for a catalog name the first time
// a genuine model or user activation resolves it. The warning names the source
// the catalog selected and every source it shadowed. Background routes (role
// preload, compaction reload, auto disclosure) and continuations pinned to a
// recorded source go through the same preparation without re-reporting a
// catalog choice the user did not just make.
func (s *Session) warnFirstSkillCollision(invocation skillInvocation, descriptor skill.Descriptor) {
	if invocation.Source != nil {
		return
	}
	switch invocation.Route {
	case "model_tool", "user_slash", "user_selection":
	default:
		return
	}
	name := descriptor.CatalogName
	collisions := s.skillCollisions[name]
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
	s.mu.Lock()
	if s.skillCollisionWarned[name] {
		s.mu.Unlock()
		return
	}
	if s.skillCollisionWarned == nil {
		s.skillCollisionWarned = make(map[string]bool)
	}
	s.skillCollisionWarned[name] = true
	s.mu.Unlock()
	s.emitDiagnosticWarning(skillCollisionWarning(name, winner, shadowed))
}

// mintSkillOperationID assigns the session's next lifecycle operation identity
// and persists the counter BEFORE the identity can reach any durable carrier
// (a transcript SkillState or the lifecycle snapshot): an unpersisted mint
// followed by a crash would let a post-restart mint reissue an identity that
// is already recorded. The counter lives in the lifecycle snapshot so an
// identity is never reused across a restart; it is not random and never comes
// from client fields, model text, or copied history. A failed save burns the
// in-memory generation (harmless gap) and reports the error rather than
// handing out an identity the next restart could reissue.
func (s *Session) mintSkillOperationID() (string, error) {
	s.mu.Lock()
	s.skillLifecycle.NextOperationGen++
	id := fmt.Sprintf("skill-op-%d", s.skillLifecycle.NextOperationGen)
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		s.emit(warningDataFromError("persisting skill operation identity failed", err))
		return "", err
	}
	return id, nil
}

// skillContentIdentity pins a prepared activation's canonical name, declared
// identity, exact source, and content digests.
func skillContentIdentity(item preparedSkillActivation) schema.SkillContentIdentity {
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

// ordinaryActivationRecord builds the inventory record a successful final
// admission writes. It carries operation metadata, never instruction bodies.
func ordinaryActivationRecord(item preparedSkillActivation, prior *schema.OrdinarySkillActivation) schema.OrdinarySkillActivation {
	identity := skillContentIdentity(item)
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

// admitSkillActivationBatch admits a prepared activation batch: each
// activation's complete rendered instructions are recorded as a separately
// identifiable typed context turn, and the pending delivery obligations are
// persisted before any dispatch or restart can lose them. An activation whose
// identical content is already recorded omits the duplicate body but keeps
// its obligation. No success event fires here: EventSkillActivated is
// published only by the final dispatch admission (commitSkillDelivery).
func (s *Session) admitSkillActivationBatch(batch *skillActivationBatch) error {
	if batch == nil {
		return nil
	}
	type admission struct {
		obligation schema.SkillDeliveryObligation
		carrier    schema.Turn
		duplicate  bool
	}
	admissions := make([]admission, 0, len(batch.Items))
	for _, item := range batch.Items {
		identity := skillContentIdentity(item)
		obligation := schema.SkillDeliveryObligation{
			InvocationID:     item.Invocation.InvocationID,
			ToolCallID:       item.Invocation.ToolCallID,
			ClientMutationID: item.Invocation.ClientMutationID,
			AtomicGroupID:    item.Invocation.AtomicGroupID,
			Identity:         identity,
			Route:            item.Invocation.Route,
		}
		s.mu.Lock()
		prior := s.skillLifecycle.Inventory[identity.Name].Ordinary
		duplicate := prior != nil && prior.Identity == identity
		s.skillLifecycle.Obligations = append(s.skillLifecycle.Obligations, obligation)
		s.skillLifecycle.Revision++
		s.mu.Unlock()
		adm := admission{obligation: obligation, duplicate: duplicate}
		if duplicate {
			// Identical complete content was already admitted; the obligation
			// stands and final dispatch revalidation decides whether the carrier
			// survived. No duplicate body joins the history.
			admissions = append(admissions, adm)
			continue
		}
		outcome := schema.SkillActivationOutcome{
			SessionID:        s.id,
			InvocationID:     item.Invocation.InvocationID,
			ToolCallID:       item.Invocation.ToolCallID,
			ClientMutationID: item.Invocation.ClientMutationID,
			Identity:         identity,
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
	// Obligations must be durable BEFORE any carrier is published: a crash or
	// failed save in between must never leave a durable carrier whose
	// obligation a restart would lose. The reverse window is safe — an
	// obligation whose carrier never landed re-delivers from its recorded
	// source at the next dispatch seam.
	if err := s.saveMeta(); err != nil {
		// Roll the batch's obligations back out of memory: no carrier has been
		// published for them yet, so nothing half-admits.
		added := make([]schema.SkillDeliveryObligation, 0, len(admissions))
		for _, adm := range admissions {
			added = append(added, adm.obligation)
		}
		s.mu.Lock()
		s.skillLifecycle.Obligations = withoutObligationsByInvocationID(s.skillLifecycle.Obligations, added)
		s.skillLifecycle.Revision++
		s.mu.Unlock()
		s.emit(warningDataFromError("saving skill delivery obligations failed", err))
		return err
	}
	for _, adm := range admissions {
		if adm.duplicate {
			continue
		}
		// The batch's obligations are durable above, so a failed carrier write
		// returns instead of advancing: the next dispatch seam re-delivers the
		// complete body from its recorded source.
		if err := s.recordSkillCarrierDurably(adm.carrier, adm.carrier); err != nil {
			return err
		}
	}
	return nil
}

// frozenPreloadRecord builds the typed provenance metadata for one fresh
// role preload from its prepared activation.
func frozenPreloadRecord(item preparedSkillActivation) schema.FrozenSkillPreload {
	return schema.FrozenSkillPreload{
		Name:           item.Loaded.Descriptor.CatalogName,
		Description:    item.Loaded.Descriptor.Meta.Description,
		Source:         item.Loaded.Descriptor.Meta.SkillFile,
		FileDigest:     item.Loaded.Digest,
		RenderedDigest: item.Rendered.Digest,
	}
}

// seedFrozenSkillPreloads enters this session's role preloads into the skill
// lifecycle inventory. It runs only after the permanent prompt carrying them
// was admitted. Preloads keep independent provenance and never grant ordinary
// invocation authorization; an existing record (restored state) is never
// overwritten.
func (s *Session) seedFrozenSkillPreloads() {
	if len(s.cfg.spawn.frozenSkillMetadata) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, metadata := range s.cfg.spawn.frozenSkillMetadata {
		if metadata.Name == "" {
			continue
		}
		entry := s.skillLifecycle.Inventory[metadata.Name]
		if entry.Preload != nil {
			continue
		}
		record := metadata
		entry.Preload = &record
		s.skillLifecycle.Inventory[metadata.Name] = entry
		changed = true
	}
	if changed {
		s.skillLifecycle.Revision++
	}
}

// dropUnavailableSkillPreloads removes role preloads this session cannot
// follow before the permanent prompt and the frozen preload inventory carry
// them. A role preload is prepared on the creating parent, and a frozen
// descriptor replays the body frozen at creation, so construction is the first
// point either path can ask this session's own registry. It runs after the
// tool registry is final (filterUnavailableMemoryTools) and before
// refreshSystemPromptCache and seedFrozenSkillPreloads.
//
// The name and body slices are parallel; every production producer appends or
// replaces them together. A body without a parallel name (a direct fixture that
// predates the field) is left untouched because its capability cannot be
// decided. A preload record already restored from SessionMeta.Skills is pruned
// the same way, preserving an ordinary activation record for the same name, so
// the durable inventory agrees with the prompt.
func (s *Session) dropUnavailableSkillPreloads() {
	names := s.cfg.spawn.activatedSkillNames
	bodies := s.cfg.spawn.activatedSkillBodies
	pairsAligned := len(names) > 0 && len(names) == len(bodies)
	candidates := make([]string, 0, len(names)+len(s.cfg.spawn.frozenSkillMetadata))
	if pairsAligned {
		candidates = append(candidates, names...)
	}
	for _, metadata := range s.cfg.spawn.frozenSkillMetadata {
		candidates = append(candidates, metadata.Name)
	}
	// A preload record restored from SessionMeta.Skills can outlive the spawn
	// carrier that delivered it; include it in the same capability pass.
	s.mu.Lock()
	for name, entry := range s.skillLifecycle.Inventory {
		if entry.Preload != nil {
			candidates = append(candidates, name)
		}
	}
	s.mu.Unlock()
	if len(candidates) == 0 {
		return
	}
	availability := s.skillAvailability()
	dropped := make(map[string]bool)
	for _, name := range candidates {
		if !availability.SkillAvailable(name) {
			dropped[name] = true
		}
	}
	if len(dropped) == 0 {
		return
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
		s.cfg.spawn.activatedSkillNames = keptNames
		s.cfg.spawn.activatedSkillBodies = keptBodies
	}
	if len(s.cfg.spawn.frozenSkillMetadata) > 0 {
		kept := make([]schema.FrozenSkillPreload, 0, len(s.cfg.spawn.frozenSkillMetadata))
		for _, metadata := range s.cfg.spawn.frozenSkillMetadata {
			if dropped[metadata.Name] {
				continue
			}
			kept = append(kept, metadata)
		}
		s.cfg.spawn.frozenSkillMetadata = kept
	}

	s.mu.Lock()
	inventoryChanged := false
	for name := range dropped {
		entry, ok := s.skillLifecycle.Inventory[name]
		if !ok || entry.Preload == nil {
			continue
		}
		entry.Preload = nil
		if entry.Ordinary == nil {
			delete(s.skillLifecycle.Inventory, name)
		} else {
			s.skillLifecycle.Inventory[name] = entry
		}
		inventoryChanged = true
	}
	if inventoryChanged {
		s.skillLifecycle.Revision++
	}
	s.mu.Unlock()
}

// skillToolState is the typed pending identity a use_skill execution hands
// the session through the tool-state side channel (TOOL_CALL_END's tool_state;
// never model-facing prose). The round's tool-results append decodes it into
// the turn's SkillTurnState and persists the obligation.
type skillToolState struct {
	Outcome    schema.SkillActivationOutcome   `json:"outcome"`
	Obligation *schema.SkillDeliveryObligation `json:"obligation,omitempty"`
}

// skillActivationErrorCode extracts the machine-readable failure code.
func skillActivationErrorCode(err error) string {
	if failure, ok := errors.AsType[*skillActivationError](err); ok {
		return failure.Code
	}
	return "invalid_metadata"
}

// skillToolActivate is the use_skill handler body: it resolves against the
// full canonical catalog (hidden authorized names stay resolvable), prepares
// the activation through the shared loader/renderer under current controls,
// and returns the complete rendered document with its pending identity. A
// successful identical prior activation yields a provisional already-present
// notice; the delivery obligation stands either way. No success event fires
// here — EventSkillActivated belongs to final dispatch admission.
func (s *Session) skillToolActivate(ctx context.Context, skillName, toolCallID string) (any, error) {
	descriptor, err := s.skills.Resolve(skillName)
	if err != nil {
		return nil, err
	}
	invocationID, err := s.mintSkillOperationID()
	if err != nil {
		return nil, err
	}
	invocation := skillInvocation{
		Name:          descriptor.CatalogName,
		Route:         "model_tool",
		InvocationID:  invocationID,
		ToolCallID:    toolCallID,
		AtomicGroupID: invocationID,
	}
	batch, err := s.prepareSkillActivations(ctx, []skillInvocation{invocation})
	if err != nil {
		return nil, err
	}
	item := batch.Items[0]
	identity := skillContentIdentity(item)
	s.mu.Lock()
	prior := s.skillLifecycle.Inventory[identity.Name].Ordinary
	provisional := prior != nil && prior.Identity == identity
	s.mu.Unlock()
	activation := ordinaryActivationRecord(item, prior)
	outcome := schema.SkillActivationOutcome{
		SessionID:    s.id,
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
		// The hit is provisional: compaction or projection can still remove the
		// body before dispatch. The obligation stands until final admission.
		outcome.Status = "already_present"
		out := systemNotificationf("Skill %q is already active with identical content (source %s); its complete instructions remain in this conversation.", identity.Name, identity.Source)
		return tool.StateResult{
			Output: out,
			State:  skillToolState{Outcome: outcome, Obligation: obligation},
		}, nil
	}
	return tool.StateResult{
		Output:                item.Rendered.Content,
		RequireCompleteOutput: true,
		State:                 skillToolState{Outcome: outcome, Obligation: obligation},
	}, nil
}

const maxSkillCompanionDocBytes = 256 << 10

// skillToolActivateDoc handles use_skill({ skill_name, doc? }). Empty doc or
// the advertised SKILL.md entry path delegates to ordinary skillToolActivate.
// Any companion path first passes full ordinary skill admission (live source
// reload, availability, and source-scoped invocation controls) without minting
// an unused durable operation ID or rendering SKILL.md. Filesystem docs are
// read through the session's execution environment so its sandbox read grants
// and masks apply; trusted bundled docs come from the embedded asset FS, which
// stays readable in a restricted session whose extracted cache sits outside
// the worktree grants.
func (s *Session) skillToolActivateDoc(ctx context.Context, skillName, docPath, toolCallID string) (any, error) {
	docPath = strings.TrimSpace(docPath)
	if docPath == "" || strings.EqualFold(filepath.Clean(docPath), "SKILL.md") {
		return s.skillToolActivate(ctx, skillName, toolCallID)
	}
	loaded, _, err := s.admitSkillInvocationSource(ctx, skillInvocation{
		Name:       skillName,
		Route:      "model_tool",
		ToolCallID: toolCallID,
	})
	if err != nil {
		return nil, err
	}
	admitted := loaded.Descriptor
	// A SKILL.md that is itself a symlink must still be recognized as the entry
	// point: following it would either reject an external target or return an
	// internal target as a companion doc instead of the ordinary activation.
	cleanDoc := filepath.Clean(docPath)
	if admitted.Meta.SkillFile != "" {
		cleanEntry := filepath.Clean(admitted.Meta.SkillFile)
		if cleanDoc == cleanEntry || (admitted.Meta.Dir != "" && !filepath.IsAbs(cleanDoc) && filepath.Clean(filepath.Join(admitted.Meta.Dir, cleanDoc)) == cleanEntry) {
			return s.skillToolActivate(ctx, admitted.CatalogName, toolCallID)
		}
	}
	cleaned, err := resolveSkillCompanionRelPath(admitted, docPath)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(cleaned, "SKILL.md") {
		return s.skillToolActivate(ctx, admitted.CatalogName, toolCallID)
	}
	body, err := s.readSkillCompanionDoc(ctx, admitted, cleaned)
	if err != nil {
		return nil, err
	}
	return fmt.Sprintf("<skill-doc name=%q path=%q>\n%s\n</skill-doc>", admitted.CatalogName, filepath.ToSlash(cleaned), strings.TrimRight(body, "\n")), nil
}

// resolveSkillCompanionRelPath turns a requested doc path into a clean path
// relative to the skill base_directory, rejecting escapes. Absolute paths are
// accepted lexically when they already name a location inside the base dir;
// otherwise canonical symlink resolution is tried, so a path that reaches the
// base through a symlinked ancestor still works.
func resolveSkillCompanionRelPath(descriptor skill.Descriptor, rawPath string) (string, error) {
	baseDir := strings.TrimSpace(descriptor.Meta.Dir)
	if baseDir == "" {
		return "", fmt.Errorf("skill %q has no base_directory for companion docs", descriptor.CatalogName)
	}
	relInput := rawPath
	if filepath.IsAbs(rawPath) {
		rel, relErr := filepath.Rel(filepath.Clean(baseDir), filepath.Clean(rawPath))
		if relErr != nil || !filepath.IsLocal(rel) || rel == "." {
			realBase, baseErr := filepath.EvalSymlinks(baseDir)
			if baseErr != nil {
				return "", fmt.Errorf("doc path %q must be relative to the skill base_directory", rawPath)
			}
			realIn, inErr := filepath.EvalSymlinks(rawPath)
			if inErr != nil {
				return "", fmt.Errorf("doc path %q must be relative to the skill base_directory", rawPath)
			}
			rel, relErr = filepath.Rel(realBase, realIn)
			if relErr != nil || !filepath.IsLocal(rel) || rel == "." {
				return "", fmt.Errorf("doc path %q resolves outside skill base_directory", rawPath)
			}
		}
		relInput = rel
	}
	cleaned := filepath.Clean(relInput)
	if !filepath.IsLocal(cleaned) || cleaned == "." {
		return "", fmt.Errorf("doc path %q escapes skill base_directory", rawPath)
	}
	return cleaned, nil
}

// readSkillCompanionDoc reads one companion doc and returns it with YAML
// frontmatter stripped. Bundled docs are trusted assets read from the embedded
// FS. Filesystem docs are read through the session environment first — which
// enforces read grants, masks, symlink resolution, and regular-file admission —
// then cross-checked against the skill directory, so an in-workspace symlink
// cannot escape the skill.
func (s *Session) readSkillCompanionDoc(ctx context.Context, descriptor skill.Descriptor, cleaned string) (string, error) {
	if descriptor.Bundled {
		return readBundledSkillCompanionDoc(descriptor, cleaned)
	}
	env := s.currentEnv()
	targetPath := filepath.Join(descriptor.Meta.Dir, cleaned)
	var (
		data []byte
		err  error
	)
	switch r := env.(type) {
	case execenv.NodeFileReader:
		data, err = r.ReadNodeFileCtx(ctx, targetPath)
	case execenv.ContextualFileMutator:
		data, err = r.ReadFileRawCtx(ctx, targetPath)
	case execenv.FileMutator:
		data, err = r.ReadFileRaw(targetPath)
	default:
		return "", errors.New("companion doc read requires a file-capable execution environment")
	}
	if err != nil {
		return "", fmt.Errorf("companion doc %q not accessible in skill %q: %w", cleaned, descriptor.CatalogName, err)
	}
	realBase, err := filepath.EvalSymlinks(descriptor.Meta.Dir)
	if err != nil {
		return "", fmt.Errorf("resolve skill base_directory: %w", err)
	}
	root, err := os.OpenRoot(realBase)
	if err != nil {
		return "", fmt.Errorf("open skill base_directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	info, err := root.Stat(cleaned)
	if err != nil {
		return "", fmt.Errorf("companion doc %q not accessible in skill %q: %w", cleaned, descriptor.CatalogName, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("doc path %q is not a regular file", cleaned)
	}
	return skillCompanionDocText(cleaned, data)
}

func readBundledSkillCompanionDoc(descriptor skill.Descriptor, cleaned string) (string, error) {
	name := descriptor.CatalogName + "/" + filepath.ToSlash(cleaned)
	f, err := bundled.Skills().Open(name)
	if err != nil {
		return "", fmt.Errorf("companion doc %q not accessible in skill %q: %w", cleaned, descriptor.CatalogName, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("doc path %q is not a regular file", cleaned)
	}
	if info.Size() > maxSkillCompanionDocBytes {
		return "", fmt.Errorf("companion doc %q exceeds %d bytes", cleaned, maxSkillCompanionDocBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSkillCompanionDocBytes+1))
	if err != nil {
		return "", err
	}
	return skillCompanionDocText(cleaned, data)
}

func skillCompanionDocText(cleaned string, data []byte) (string, error) {
	if len(data) > maxSkillCompanionDocBytes {
		return "", fmt.Errorf("companion doc %q exceeds %d bytes", cleaned, maxSkillCompanionDocBytes)
	}
	text := string(data)
	if parsed, perr := frontmatter.Parse(text); perr == nil && parsed.Framing == frontmatter.Framed {
		text = parsed.Body
	}
	return text, nil
}
