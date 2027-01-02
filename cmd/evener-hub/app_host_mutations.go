package hub

// This file owns the three registry mutations' conversion to spec 08 §5's
// staged commit and §6's commit-point rule, as the union-returning handlers
// `evener/host/add|update|remove` return the §11 mutation-result union.
//
// Spec §6, verbatim on the commit point: "The commit point is the start of the
// post-commit rebind phase: once the first planned teardown executes, the
// mutation is committed and there is no compensation path back — a failure at
// or after the commit point is reported as a committed-with-teardown-failure
// with the seam named, and recovery is forward (retry the teardown / re-apply),
// never a restore of the prior bytes — through the teardown-repair operation,
// never a blind full-mutation retry (replaying the original mutationId stays a
// no-op receipt return, so the API has a repair path that is not the replay).
// Restoring bytes after a teardown cannot rebuild destroyed handles, so
// compensation covers pre-commit failures only."
//
// Spec §5, verbatim on the replay arms: "A replay naming a still-staged marker
// never re-applies. ... Once the lock is free and the marker persists ... the
// replay first reads the marker's persisted runtime phase and `swapStarted`
// intent and finalizes by phase ... a marker with `teardownStarted: false` AND
// `swapStarted: false` re-applies the staged runtime set to the live handles
// first (`hub.toml` already holds the new config, so the live runtime must
// converge to it before the receipt finalizes), then re-runs the pinned
// teardown to completion and finalizes from the observed result".
//
// Spec §6, verbatim on the remnant fence: "Any non-replay mutation (a same-key
// replay matching a current-generation receipt returns before this fence — §5)
// that would advance or remove the affected name while it holds an open remnant
// — re-add, `update` of the remnant's name, and `remove` of the remnant's name
// — is refused with the typed `remnant-open` conflict refusal carrying the
// blocking `remnantId`."

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hosts"
)

// teardownCommittedArm renders the union's teardown-failure arm for one
// mutation kind: "every committed-with-teardown-failure response carries that
// `remnantId` alongside the committed receipt", and "the committed row is
// always present so the UI renders the row with a teardown-retry affordance".
func teardownCommittedArm(kind hostMutationKind, seam, remnantID string, row appwire.HostRow) appwire.HostMutationResult {
	if kind == hostMutationRemove {
		return appwire.HostMutationResult{HostMutationTeardownFailureRemoved: &appwire.HostMutationTeardownFailureRemoved{
			Outcome:   appwire.HostMutationOutcomeTeardownFailure,
			Seam:      seam,
			RemnantID: remnantID,
			Host:      removedRowForRow(row),
		}}
	}
	return appwire.HostMutationResult{HostMutationTeardownFailure: &appwire.HostMutationTeardownFailure{
		Outcome:   appwire.HostMutationOutcomeTeardownFailure,
		Seam:      seam,
		RemnantID: remnantID,
		Host:      row,
	}}
}

// committedArm renders the union's committed arm for one mutation kind.
func committedArm(kind hostMutationKind, row appwire.HostRow) appwire.HostMutationResult {
	if kind == hostMutationRemove {
		return appwire.HostMutationResult{HostMutationCommittedRemoved: &appwire.HostMutationCommittedRemoved{
			Outcome: appwire.HostMutationOutcomeCommitted,
			Host:    removedRowForRow(row),
		}}
	}
	return appwire.HostMutationResult{HostMutationCommitted: &appwire.HostMutationCommitted{
		Outcome: appwire.HostMutationOutcomeCommitted,
		Host:    row,
	}}
}

// receiptArm renders the union arm one recorded receipt replays: "a replay
// carrying a known key returns the recorded receipt without re-applying".
func (m *hubHostManager) receiptArm(hit *hostReceiptHit, kind hostMutationKind) appwire.HostMutationResult {
	receipt := hit.Receipt
	switch receipt.Outcome {
	case hostReceiptOutcomeTeardownFailure:
		row := hostReceiptRow(receipt, kind)
		seam := seamForReceipt(receipt, kind)
		if remnant, ok := m.cfg.store.remnantByID(receipt.RemnantID); ok {
			if remnant.open() {
				row.OpenRemnantID = receipt.RemnantID
				row.EscalationAgeSec = m.escalationAgeSec(remnant)
			}
			if remnant.Seam != "" {
				seam = remnant.Seam
			}
		}
		return teardownCommittedArm(kind, seam, receipt.RemnantID, row)
	case hostReceiptOutcomeCollisionDropped:
		return m.collisionArm(receipt)
	default:
		return committedArm(kind, hostReceiptRow(receipt, kind))
	}
}

// collisionArm renders the recorded `collision-dropped` receipt as the union's
// dropped arm — "a replay renders the dropped arm from these receipt fields, so
// a lost-response retry, even after restart, reconstructs both what was dropped
// and which fingerprint won".
func (m *hubHostManager) collisionArm(receipt HostMutationReceipt) appwire.HostMutationResult {
	arm := appwire.HostMutationCollisionDropped{
		Outcome:            appwire.HostMutationOutcomeCollisionDropped,
		WinningFingerprint: receipt.WinningFingerprint,
		Removed:            receipt.Removed,
	}
	if receipt.DroppedEntry != nil {
		arm.DroppedEntry = hostRowForReceiptRow(*receipt.DroppedEntry)
	}
	if !receipt.Removed {
		row := hostRowForReceiptRow(receipt.Row)
		row.Generation = receipt.Generation
		row.IncarnationID = receipt.IncarnationID
		arm.Host = &row
	}
	return appwire.HostMutationResult{HostMutationCollisionDropped: &arm}
}

// replayArm returns the arm a retained receipt of this mutation replays, or nil
// when the request is not a replay: "a replay carrying a known key returns the
// recorded receipt without re-applying". It takes no lock (spec §5 orders dedup
// before both the mutation lock and the host gate).
func (m *hubHostManager) replayArm(kind hostMutationKind, name, mutationID string) (*appwire.HostMutationResult, error) {
	current, currentKnown := m.currentHostIdentity(name)
	hit, err := m.lookupHostMutationReceipt(hostReceiptQuery{
		MutationID:   mutationID,
		Name:         name,
		Kind:         kind,
		Current:      current,
		CurrentKnown: currentKnown,
	})
	if err != nil || hit == nil {
		return nil, err
	}
	arm := m.receiptArm(hit, kind)
	return &arm, nil
}

// settleOrphanMarker finalizes a leftover staged-receipt marker for name and
// then looks the request up again (spec §5's foreign-marker rule): "Any
// mutation-path write that finds a marker it did not stage for its own host
// finalizes that marker first". The finalization runs before this mutation
// stages anything. The pair is read AFTER it, because the phase-aware recovery
// re-applies the staged runtime set and can advance the name's identity, so the
// lookup sees the receipt the finalizer just wrote: a marker whose key is this
// request's own key is exactly the lost-response replay that must return the
// finalized receipt instead of re-applying.
func (m *hubHostManager) settleOrphanMarker(ctx context.Context, kind hostMutationKind, name, mutationID string) (*appwire.HostMutationResult, error) {
	if _, err := m.finalizeOrphanMarkerIfAny(ctx, name, false); err != nil {
		return nil, err
	}
	return m.replayArm(kind, name, mutationID)
}

// admitMutation is the guarded mutations' admission: the dedup lookup, the
// orphan-marker settlement, then the per-host gate. It returns the replay arm
// when the request is a replay (the gate is then not taken), and otherwise the
// release of the gate it holds.
func (m *hubHostManager) admitMutation(ctx context.Context, kind hostMutationKind, name, mutationID string, holder hostops.Holder) (release func(), replay *appwire.HostMutationResult, err error) {
	// The pause comes first: while records are unsettled a staged receipt for a
	// change hub.toml may not hold would otherwise replay as a committed one.
	if refusal := m.mutationRefusal(); refusal != nil {
		return nil, nil, refusal
	}
	if replay, err = m.replayArm(kind, name, mutationID); err != nil || replay != nil {
		return nil, replay, err
	}
	if replay, err = m.settleOrphanMarker(ctx, kind, name, mutationID); err != nil || replay != nil {
		return nil, replay, err
	}
	release, err = m.acquireHostGate(name, holder)
	return release, nil, err
}

// lockMutations takes the mutation mutex and returns its release. The release
// may be called any number of times, so a function can unlock early for the
// lock-free tail of a mutation and still defer the release for its early
// returns.
func (m *hubHostManager) lockMutations() (unlock func()) {
	m.cfg.mu.Lock()
	var once sync.Once
	return func() { once.Do(m.cfg.mu.Unlock) }
}

// lockName takes the mutation mutex for a mutation of name and refuses, with
// the lock already released, a name that has a mutation in flight or an open
// remnant fencing it.
func (m *hubHostManager) lockName(name string) (unlock func(), err error) {
	unlock = m.lockMutations()
	if m.isMutating(name) {
		unlock()
		return nil, hostMutationConflict(name)
	}
	if err := m.remnantRefusal(name); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// finalizeOrCollide writes the mutation's finalizing receipt. It returns the
// collision-dropped arm when a hand edit won the race for hub.toml, and nil when
// the mutation's own write stands.
func (m *hubHostManager) finalizeOrCollide(plan *hostCommitPlan, receipt HostMutationReceipt, remnantID string, remnant *HostTeardownRemnant, afterFinalize func()) (*appwire.HostMutationResult, error) {
	finalized, err := m.finalizeReceipt(plan, receipt, remnantID, remnant)
	if err != nil {
		return nil, err
	}
	if finalized.Outcome == hostReceiptOutcomeCollisionDropped {
		// Every committed host mutation converges here after its live phase
		// and after the collision reconcile, so this is the one point the
		// sink may fire: a scheduler woken by it can never read a manifest
		// that predates the source changes the commit made. It emits under
		// the mutation lock like agentsDoc does — the sink busts a navigation
		// memo and cannot re-enter the manager. Receipt replays, pre-commit
		// refusals, and compensations that un-commit never reach this point.
		m.hook.EmitCommitted(hostCommitted{})
		arm := m.collisionArm(finalized)
		return &arm, nil
	}
	// The committed outcome's live-phase tail runs before the sink fires,
	// so the wake observes it: a removal drops its derived state here.
	if afterFinalize != nil {
		afterFinalize()
	}
	m.hook.EmitCommitted(hostCommitted{})
	return nil, nil
}

// finishMutation finalizes a mutation whose live phase succeeded. A clean
// finalize leaves no remnant record, so the receipt carries no remnantId (§6:
// the field is present exactly when a remnant exists). afterFinalize runs on
// the committed outcome after receipt finalization and before the shared
// hook fires. It returns the collision-dropped arm when one applies and nil
// otherwise.
func (m *hubHostManager) finishMutation(plan *hostCommitPlan, receipt HostMutationReceipt, afterFinalize func()) (*appwire.HostMutationResult, error) {
	receipt.RemnantID = ""
	return m.finalizeOrCollide(plan, receipt, "", nil, afterFinalize)
}

// teardownFailureArm finalizes a mutation committed with a failed teardown and
// renders its response. The receipt keeps the pair its scoped key pins, and the
// row names the open remnant it is waiting on exactly as every replayed failure
// arm does: §11's `openRemnantId`/`escalationAgeSec` are "present exactly on
// rows whose name holds an open remnant", and the immediate response must
// render what its replay renders.
func (m *hubHostManager) teardownFailureArm(plan *hostCommitPlan, kind hostMutationKind, seam string, receipt HostMutationReceipt, remnantID string, remnant HostTeardownRemnant) (appwire.HostMutationResult, error) {
	receipt.Outcome = hostReceiptOutcomeTeardownFailure
	collision, err := m.finalizeOrCollide(plan, receipt, remnantID, &remnant, nil)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	if collision != nil {
		return *collision, nil
	}
	row := hostReceiptRow(receipt, kind)
	row.OpenRemnantID = remnantID
	row.EscalationAgeSec = m.escalationAgeSec(remnant)
	return teardownCommittedArm(kind, seam, remnantID, row), nil
}

// hostRowForReceiptRow renders a stored receipt row as the wire's row shape.
func hostRowForReceiptRow(row HostMutationReceiptRow) appwire.HostRow {
	return appwire.HostRow{
		Name:       row.Name,
		Address:    row.Address,
		User:       row.User,
		KeyPath:    row.KeyPath,
		EvenerPath: row.EvenerPath,
		ConfigPath: row.ConfigPath,
		Addr:       row.Addr,
		Roots:      append([]string(nil), row.Roots...),
		Origin:     hostOriginHubTOML,
	}
}

// seamForReceipt names the failed rebind step a replay reports. §6's receipt
// record does not carry the seam — the durable remnant does — so the remnant is
// the authority while it survives (the caller looks it up), and a receipt whose
// remnant is gone derives the same name from the mutation kind the scoped key
// pins: a removal's rebind step is "remove-host", every other mutation's is
// "update-host". The value is never the generic placeholder a client could not
// act on.
func seamForReceipt(receipt HostMutationReceipt, kind hostMutationKind) string {
	if kind == hostMutationRemove {
		return "remove-host"
	}
	return "update-host"
}

// ---------------------------------------------------------------------------
// Add
// ---------------------------------------------------------------------------

// AddResult is `evener/host/add` (registry spec 08 §5/§11), returning the
// mutation-result union.
func (m *hubHostManager) AddResult(ctx context.Context, params appwire.HostAddParams) (appwire.HostMutationResult, error) {
	if err := guardControllerLocalHosts(ctx); err != nil {
		return appwire.HostMutationResult{}, err
	}
	name := strings.TrimSpace(params.Entry.Name)
	if params.MutationID != "" {
		if err := mutationIDShapeRefusal(name, params.MutationID); err != nil {
			return appwire.HostMutationResult{}, err
		}
	}
	if err := m.mutationRefusal(); err != nil {
		return appwire.HostMutationResult{}, err
	}
	if params.MutationID != "" {
		replay, err := m.replayArm(hostMutationAdd, name, params.MutationID)
		if err != nil {
			return appwire.HostMutationResult{}, err
		}
		if replay != nil {
			return *replay, nil
		}
	}
	auditKey := params.MutationID
	if auditKey == "" {
		auditKey = mintRemnantID()
	}
	entry := hostreg.Normalize(hostEntryToHost(params.Entry.Name, params.Entry))
	if err := validateHostEntry(entry); err != nil {
		return appwire.HostMutationResult{}, hostValidationRefusal(entry.Name, err)
	}
	replay, err := m.settleOrphanMarker(ctx, hostMutationAdd, name, params.MutationID)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	if replay != nil && params.MutationID != "" {
		return *replay, nil
	}
	// The in-flight conflict and the remnant fence, past the dedup check and under
	// the mutation lock: "re-add ... is refused with the typed `remnant-open`
	// conflict refusal carrying the blocking `remnantId`". The fence outranks the
	// keyless read-after-unknown path below — a keyless route is a non-replay
	// mutation too, and a new incarnation must never start while the old
	// lifecycle still owns supervisors, channels, or fan-outs (spec §6: "The
	// remnant fence takes precedence over the tombstone not-found rule").
	unlock, err := m.lockName(entry.Name)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	defer unlock()
	// The keyless read-after-unknown path: "a keyless `add` retry that observes
	// a matching listed row (the listed entry hash equals the intended entry)
	// returns the explicit ambiguous outcome ... instead of claiming the
	// mutation committed".
	if params.MutationID == "" {
		if observed, ok := m.keylessAddObservedRowLocked(entry); ok {
			return appwire.HostMutationResult{HostMutationAmbiguous: &appwire.HostMutationAmbiguous{
				Outcome:     appwire.HostMutationOutcomeAmbiguous,
				ObservedRow: observed,
			}}, nil
		}
	}
	if _, ok := m.cfg.hosts.Get(entry.Name); ok {
		return appwire.HostMutationResult{}, appwire.InvalidParams(fmt.Sprintf("host %q: %v", entry.Name, hostreg.ErrDuplicateHost))
	}
	priorState := m.cfg.state.Detach(entry.Name)
	if m.testOnlyParkInCommit != nil {
		// The park lands after the retained-state reset and before the first
		// store take: that is the window a concurrent attach's lifecycle event
		// can land in, and the reset's position relative to it is exactly what
		// the seam exists to pin.
		m.testOnlyParkInCommit(entry.Name)
	}
	reAddedFromTombstone := m.cfg.store.hasTombstone(entry.Name)
	identity, err := m.cfg.hosts.Stamp(entry)
	if err != nil {
		m.cfg.state.Restore(entry.Name, priorState)
		return appwire.HostMutationResult{}, err
	}
	entry = stampedEntry(entry, identity)
	receipt := newHostMutationReceipt(auditKey, hostMutationAdd, entry, m.nowTime())
	receipt.Audit = params.MutationID == ""
	// The marker's staged payload always carries a pre-minted `remnantId` (spec
	// §5). An add plans no teardown — its pinned target is empty — so the id is
	// cleared again on a clean finalize: §6 has the receipt carry `remnantId`
	// exactly when a remnant record exists, and a clean add leaves none.
	receipt.RemnantID = mintRemnantID()
	receiptKey := hostMutationReceiptKey(auditKey, entry.Name, hostMutationAdd, hostMutationIdentity{
		Generation:    entry.Generation,
		IncarnationID: entry.IncarnationID,
	})
	prev := m.cfg.store.snapshot()
	plan := &hostCommitPlan{
		Kind:    hostMutationAdd,
		Name:    entry.Name,
		Key:     receiptKey,
		Receipt: receipt,
		Entries: append(append([]hostreg.Host(nil), prev...), entry),
		Known:   prev,
		Pinned:  pendingTeardownFor(entry, hostTeardownKindUpdate),
		Entry:   entry,
	}
	plan.reconcileFingerprint, _ = hubTOMLFingerprintAt(m.cfg.configPath)
	if err := m.stageCommit(plan, m.nowTime()); err != nil {
		err = m.compensateStagedWrite(plan, prev, err)
		m.cfg.state.Restore(entry.Name, priorState)
		return appwire.HostMutationResult{}, err
	}
	// The add's runtime transition is the registry insert below, and it has no
	// planned teardown (its pinned target is empty), so its marker goes straight
	// to the post-swap phase: the flip carries `runtime-swapped` +
	// `teardownStarted`, and the finalizing write the observed committed outcome.
	// A crash after the flip leaves a marker whose boot recovery finalizes from
	// the re-run, which for an empty pinned target is the no-op §5 defines.
	//
	// The flip is persisted before the insert, so recovery knows the runtime
	// transition began whatever hub.toml says by then; a registration that
	// refuses takes it back with the host file (compensateStagedCommit).
	if err := m.flipAddRuntimeSwapped(plan); err != nil {
		return m.compensateStagedCommit(plan, prev, priorState, err)
	}
	if err := m.addHostToRegistry(entry); err != nil {
		m.cfg.state.Restore(entry.Name, priorState)
		err = m.rollbackHubTOML(prev, unionHosts(prev, append([]hostreg.Host(nil), entry)), err, m.compensationChange(plan))
		return appwire.HostMutationResult{}, err
	}
	if stored, ok := m.cfg.hosts.Get(entry.Name); ok {
		entry = stored
	}
	m.cfg.store.add(entry)
	m.cfg.store.addReceipt(receiptKey, receipt)
	if reAddedFromTombstone {
		if m.cfg.remoteCache != nil {
			m.cfg.remoteCache.RemoveSource(entry.Name)
		}
		if m.cfg.forgetLastGoodThreads != nil {
			m.cfg.forgetLastGoodThreads(entry.Name)
		}
	}
	m.registerSource(entry)
	// The add's post-commit rebind is the registry insert and the source
	// registration above — there are no superseded handles to destroy — so its
	// pinned target is empty and the re-run is a no-op (spec §5: "where the
	// pinned target is empty the re-run is a no-op").
	collision, err := m.finishMutation(plan, receipt, nil)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	unlock()
	if collision != nil {
		return *collision, nil
	}
	return committedArm(hostMutationAdd, m.hostRow(ctx, entry)), nil
}

// compensateStagedWrite is the step-(2) write's compensation: a failure the
// rename already committed left the file holding the staged change while
// nothing live changed, so the file is restored to the pre-mutation set (with
// any foreign edit adopted, spec §6 step (4)) and the failure is returned. A
// pre-rename failure wrote nothing and passes through.
func (m *hubHostManager) compensateStagedWrite(plan *hostCommitPlan, previous []hostreg.Host, cause error) error {
	if !hubTOMLRenameCommitted(cause) {
		return cause
	}
	adopted := m.adoptedPreimage(plan, previous)
	// The staged records go with the write that failed: the compensation drops
	// the marker and the provisional receipt the staged write installed.
	return m.rollbackHubTOML(adopted, unionHosts(adopted, plan.Entries), cause, m.compensationChange(plan))
}

// compensateStagedCommit is the pre-commit compensation for a staged commit
// whose flip refused: nothing live changed, so the store's rows are already the
// pre-mutation set; the file is restored to the re-read preimage so a foreign
// edit in the window survives (spec §6 step (4)), the staged records go with it,
// and the typed refusal is returned.
func (m *hubHostManager) compensateStagedCommit(plan *hostCommitPlan, previous []hostreg.Host, priorState *hosts.AttachRecord, cause error) (appwire.HostMutationResult, error) {
	adopted := m.adoptedPreimage(plan, previous)
	err := m.rollbackHubTOML(adopted, unionHosts(adopted, plan.Entries), cause, m.compensationChange(plan))
	m.cfg.state.Restore(plan.Name, priorState)
	return appwire.HostMutationResult{}, err
}

// compensationStepFailure consults the test-only compensation-step seam. It is
// nil in production, where the store's own write failures are the only way a
// step fails.
func (m *hubHostManager) compensationStepFailure(host, step string) error {
	if m.testOnlyFailCompensationStep == nil {
		return nil
	}
	return m.testOnlyFailCompensationStep(host, step)
}

// keylessAddObservedRowLocked is spec §5's read-after-unknown comparison for a keyless
// add: it reads the listed entry for the name and reports it when the effective
// fields plus `generation`/`origin` match the intended entry — "a keyless `add`
// retry that observes a matching listed row (the listed entry hash equals the
// intended entry) returns the explicit ambiguous outcome". Volatile live state
// and age counters are deliberately not compared.
func (m *hubHostManager) keylessAddObservedRowLocked(entry hostreg.Host) (appwire.HostRow, bool) {
	stored, ok := m.cfg.hosts.Get(entry.Name)
	if !ok {
		return appwire.HostRow{}, false
	}
	if !sameEffectiveHostEntryFields(stored, entry) {
		return appwire.HostRow{}, false
	}
	row := hostEntryRow(stored)
	return row, true
}

// sameEffectiveHostEntry compares the effective HostConfig fields plus the
// pinned pair — never volatile live state or age counters (spec §5: "Read-after-
// unknown compares only the effective `HostConfig` fields plus
// `generation`/`origin`").
func sameEffectiveHostEntry(a, b hostreg.Host) bool {
	return sameEffectiveHostEntryFields(a, b) &&
		a.Generation == b.Generation && a.IncarnationID == b.IncarnationID
}

// sameEffectiveHostEntryFields compares the effective HostConfig fields alone.
// It is the keyless add's comparison: the intended entry of a fresh add carries
// no (generation, incarnation id) pair yet — the commit mints it — so a
// keyless retry cannot compare one, and comparing the fields plus the origin
// marker is the whole effective-row test the spec's read-after-unknown rule can
// apply there.
func sameEffectiveHostEntryFields(a, b hostreg.Host) bool {
	return a.Name == b.Name && a.SSH == b.SSH && a.User == b.User &&
		a.EvenerPath == b.EvenerPath && a.ConfigPath == b.ConfigPath &&
		a.Addr == b.Addr && a.KeyPath == b.KeyPath &&
		strings.Join(a.Roots, "\x00") == strings.Join(b.Roots, "\x00")
}

// ---------------------------------------------------------------------------
// Update
// ---------------------------------------------------------------------------

// UpdateResult is `evener/host/update` (registry spec 08 §5/§11), returning the
// mutation-result union.
func (m *hubHostManager) UpdateResult(ctx context.Context, params appwire.HostUpdateParams) (appwire.HostMutationResult, error) {
	if err := guardControllerLocalHosts(ctx); err != nil {
		return appwire.HostMutationResult{}, err
	}
	name := strings.TrimSpace(params.Name)
	if err := hostGuardedMutationRefusal(name, params.MutationID, params.ExpectedGeneration, params.ExpectedIncarnationID); err != nil {
		return appwire.HostMutationResult{}, err
	}
	// Spec 08 §4's "gate released last" (deploy pipeline 08b §5's mutation
	// rebind ordering): the reservation is held through the staged commit AND
	// the post-commit rebind/teardown, and released last — the defer below fires
	// at function exit, after the finish phase. The manager call below is the
	// gate-inheriting UpdateHostUnderGate, which runs the rebind under this very
	// hold, so no gate waiter can acquire a half-rebound host.
	gateHolder := hostops.Holder{Kind: hostops.HolderManager, Activity: "update"}
	releaseGate, replay, err := m.admitMutation(ctx, hostMutationUpdate, name, params.MutationID, gateHolder)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	if replay != nil {
		return *replay, nil
	}
	defer releaseGate()
	entry := hostreg.Normalize(hostEntryToHost(name, params.Entry))
	// The in-flight conflict and the remnant fence, past the dedup check and
	// under the mutation lock: "`update` of the remnant's name ... is refused
	// with the typed `remnant-open` conflict refusal carrying the blocking
	// `remnantId`".
	unlock, err := m.lockName(name)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	defer unlock()
	before, ok := m.cfg.hosts.Get(name)
	if !ok {
		return appwire.HostMutationResult{}, appwire.InvalidParams(fmt.Sprintf("unknown host %q", name))
	}
	if before.Generation != params.ExpectedGeneration || before.IncarnationID != params.ExpectedIncarnationID {
		return appwire.HostMutationResult{}, hostStaleEntryRefusal(name, hostMutationIdentity{
			Generation:    params.ExpectedGeneration,
			IncarnationID: params.ExpectedIncarnationID,
		}, hostMutationIdentity{Generation: before.Generation, IncarnationID: before.IncarnationID})
	}
	if err := validateHostEntry(entry); err != nil {
		return appwire.HostMutationResult{}, hostValidationRefusal(name, err)
	}
	identity, err := m.cfg.hosts.Stamp(entry)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	entry = stampedEntry(entry, identity)
	remnantID := mintRemnantID()
	receipt := newHostMutationReceipt(params.MutationID, hostMutationUpdate, entry, m.nowTime())
	receipt.RemnantID = remnantID
	receiptKey := hostMutationReceiptKey(params.MutationID, entry.Name, hostMutationUpdate, hostMutationIdentity{
		Generation:    entry.Generation,
		IncarnationID: entry.IncarnationID,
	})
	// The pinned teardown target is the *retired* identity's: the handles the
	// rebind destroys are the ones tagged with the pair the edit replaced.
	pinned := pendingTeardownFor(before, hostTeardownKindUpdate)
	// An identity-only edit — no effective field changed — has nothing to tear
	// down even though the commit bumped the generation, so its pinned target is
	// empty and the finalization's re-run is the no-op §5 defines. The comparison
	// is over the effective fields alone: `entry` is already stamped, so a
	// pair-including check could never be true here.
	if sameEffectiveHostEntryFields(before, entry) {
		pinned = HostPendingTeardown{Name: before.Name, Kind: hostTeardownKindUpdate,
			Generation: before.Generation, IncarnationID: before.IncarnationID}
	}
	prev := m.cfg.store.snapshot()
	plan := &hostCommitPlan{
		Kind:    hostMutationUpdate,
		Name:    name,
		Key:     receiptKey,
		Receipt: receipt,
		Entries: m.cfg.store.withReplaced(entry),
		Known:   prev,
		Pinned:  pinned,
		Entry:   entry,
	}
	plan.reconcileFingerprint, _ = hubTOMLFingerprintAt(m.cfg.configPath)
	if err := m.stageCommit(plan, m.nowTime()); err != nil {
		err = m.compensateStagedWrite(plan, prev, err)
		return appwire.HostMutationResult{}, err
	}
	// The intent flip lands as the post-swap form: for an edit and a removal the
	// runtime transition and the planned teardown are one manager call
	// (UpdateHostUnderGate / RemoveHostUnderGate tears down as it swaps, under
	// the mutation's held reservation), so there is no window a
	// separate `swapStarted`-only flip could describe — a crash inside the call
	// leaves either side applied, which is exactly what
	// `runtime-swapped` + `teardownStarted: true` records. The phase-aware
	// recovery then re-runs the pinned teardown to completion, and that re-run is
	// idempotent ("an already-applied swap lands on the same values").
	if err := m.flipRuntimeSwapped(plan); err != nil {
		return m.compensateStagedCommit(plan, prev, nil, err)
	}
	m.cfg.store.replace(entry)
	m.cfg.store.addReceipt(receiptKey, receipt)
	m.markMutating(name)
	unlock()
	// The reservation is deliberately NOT released here: the post-commit live
	// phase below (the manager's rebind/teardown, through the gate-inheriting
	// entry) runs under it, and the deferred release fires last. The mutation
	// mark still fences the name across this window — it is what refuses a
	// same-name `add`, which checks its mark before any gate acquisition —
	// while every gate consumer (attach, plan, deploy, another mutation) is
	// refused busy by the held reservation.
	if m.testOnlyParkPostCommit != nil {
		m.testOnlyParkPostCommit(name)
	}

	var liveErr error
	switch {
	case m.testOnlyTeardown != nil:
		if err := m.testOnlyTeardown(ctx, name); err != nil {
			liveErr = fmt.Errorf("update host %q: %w", name, err)
		}
	case m.cfg.manager != nil:
		if err := m.cfg.manager.UpdateHostUnderGate(entry, gateHolder, func(retired hostreg.Host) {
			m.retireHostRegistration(name, retired.Generation)
		}); err != nil {
			liveErr = fmt.Errorf("update host %q: %w", name, err)
		}
	default:
		prior, _ := m.cfg.hosts.Get(name)
		if err := m.cfg.hosts.Update(entry); err != nil {
			liveErr = err
		} else {
			m.retireHostRegistration(name, prior.Generation)
		}
	}

	unlockFinish := m.lockMutations()
	defer unlockFinish()
	m.unmarkMutating(name)
	stored, ok := m.cfg.hosts.Get(name)
	if !ok && liveErr == nil {
		// A directly driven registry dropped the name while the edit's rebind
		// ran: the swap landed (the registry no longer carries the name, so the
		// rebind had nothing left to retire) and the commit stands, so this is
		// the same forward-repair state a refused rebind leaves — the committed
		// entry plus a remnant whose retry re-applies the staged runtime set,
		// never an un-commit of an edit the file already holds.
		liveErr = fmt.Errorf("update host %q: the live entry vanished during the rebind", name)
	}
	if liveErr != nil {
		// The commit point: the staged runtime transition is durable and the
		// planned teardown is running, so a failure here is
		// committed-with-teardown-failure — forward repair through
		// `teardown-retry`, never a restore of the prior bytes (spec §6).
		// The remnant pins the identity whose handles the rebind could not
		// finish destroying — the entry the edit replaced. The receipt keeps the
		// pair its scoped key pins (the post-bump identity the commit landed),
		// because the record and its key must agree (§6).
		remnant := newTeardownRemnant(hostRemnantKindUpdate, "update-host", before, receiptKey, m.nowTime())
		return m.teardownFailureArm(plan, hostMutationUpdate, "update-host", receipt, remnantID, remnant)
	}
	if !slicesEqualStrs(before.Roots, stored.Roots) {
		if m.cfg.remoteCache != nil {
			m.cfg.remoteCache.RemoveSource(name)
		}
		if m.cfg.sources != nil {
			m.cfg.sources.Remove(name)
		}
		if m.cfg.forgetLastGoodThreads != nil {
			m.cfg.forgetLastGoodThreads(name)
		}
		m.registerSource(stored)
	}
	collision, err := m.finishMutation(plan, receipt, nil)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	unlockFinish()
	if collision != nil {
		return *collision, nil
	}
	// The row's retained-state fold is fenced on the entry's generation, so the
	// reread above is what makes the returned row the identity this call
	// committed; it is built lock-free, like every other row (hostRow's lookups
	// run on the network).
	return committedArm(hostMutationUpdate, m.hostRow(ctx, stored)), nil
}

// slicesEqualStrs compares two string slices element-wise.
func slicesEqualStrs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Remove
// ---------------------------------------------------------------------------

// RemoveResult is `evener/host/remove` (registry spec 08 §5/§6/§11), returning
// the mutation-result union whose committed and teardown-failure arms carry the
// dedicated RemovedRow row shape.
func (m *hubHostManager) RemoveResult(ctx context.Context, params appwire.HostRemoveParams) (appwire.HostMutationResult, error) {
	if err := guardControllerLocalHosts(ctx); err != nil {
		return appwire.HostMutationResult{}, err
	}
	name := strings.TrimSpace(params.Name)
	if err := hostGuardedMutationRefusal(name, params.MutationID, params.ExpectedGeneration, params.ExpectedIncarnationID); err != nil {
		return appwire.HostMutationResult{}, err
	}
	// Spec 08 §4's "gate released last" (deploy pipeline 08b §5's mutation
	// rebind ordering): the reservation is held through the staged commit AND
	// the post-commit teardown, and released last — the defer below fires at
	// function exit, after the finish phase. The manager call below is the
	// gate-inheriting RemoveHostUnderGate, which runs the teardown under this
	// very hold, so no gate waiter can acquire a half-rebound host.
	gateHolder := hostops.Holder{Kind: hostops.HolderManager, Activity: "remove"}
	releaseGate, replay, err := m.admitMutation(ctx, hostMutationRemove, name, params.MutationID, gateHolder)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	if replay != nil {
		return *replay, nil
	}
	defer releaseGate()
	// The in-flight conflict and the remnant fence, past the dedup check and
	// under the mutation lock: a tombstone-only name WITH an open remnant
	// refuses `remnant-open`, never not-found (spec §6: "The remnant fence takes
	// precedence over the tombstone not-found rule").
	unlock, err := m.lockName(name)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	defer unlock()
	host, ok := m.cfg.hosts.Get(name)
	if !ok {
		return appwire.HostMutationResult{}, appwire.InvalidParams(fmt.Sprintf("unknown host %q", name))
	}
	if host.Generation != params.ExpectedGeneration || host.IncarnationID != params.ExpectedIncarnationID {
		return appwire.HostMutationResult{}, hostStaleEntryRefusal(name, hostMutationIdentity{
			Generation:    params.ExpectedGeneration,
			IncarnationID: params.ExpectedIncarnationID,
		}, hostMutationIdentity{Generation: host.Generation, IncarnationID: host.IncarnationID})
	}
	advanced, err := m.cfg.hosts.NextPresenceEpoch(host.Name)
	if err != nil {
		return appwire.HostMutationResult{}, fmt.Errorf("remove host %q: %w", name, err)
	}
	var retainedRows []appwire.Thread
	if m.cfg.lastGoodThreads != nil {
		retainedRows = m.cfg.lastGoodThreads(host.Name)
	}
	tombstone := newHostTombstone(host, advanced, retainedRows, m.nowTime(), m.cfg.policy)
	remnantID := mintRemnantID()
	receipt := newHostMutationReceipt(params.MutationID, hostMutationRemove, host, m.nowTime())
	receipt.RemnantID = remnantID
	receiptKey := hostMutationReceiptKey(params.MutationID, host.Name, hostMutationRemove, hostMutationIdentity{
		Generation:    host.Generation,
		IncarnationID: host.IncarnationID,
	})
	prev := m.cfg.store.snapshot()
	// A removal is judged at recovery by the entry hub.toml held for the host
	// when it staged; a file that cannot be read gives no such evidence, so the
	// removal waits for one that can.
	hostFingerprint, err := hubTOMLHostFingerprint(m.cfg.configPath, host.Name)
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	plan := &hostCommitPlan{
		Kind:      hostMutationRemove,
		Name:      host.Name,
		Key:       receiptKey,
		Receipt:   receipt,
		Entries:   m.cfg.store.without(host.Name),
		Known:     prev,
		Tombstone: &hostTombstoneStage{Tombstone: tombstone},
		Pinned:    pendingTeardownFor(host, hostTeardownKindRemove),
		Entry:     host,
	}
	plan.reconcileFingerprint, _ = hubTOMLFingerprintAt(m.cfg.configPath)
	plan.hostFingerprint = hostFingerprint
	if err := m.stageCommit(plan, m.nowTime()); err != nil {
		err = m.compensateStagedWrite(plan, prev, err)
		return appwire.HostMutationResult{}, err
	}
	// The intent flip lands as the post-swap form: for an edit and a removal the
	// runtime transition and the planned teardown are one manager call
	// (UpdateHostUnderGate / RemoveHostUnderGate tears down as it swaps, under
	// the mutation's held reservation), so there is no window a
	// separate `swapStarted`-only flip could describe — a crash inside the call
	// leaves either side applied, which is exactly what
	// `runtime-swapped` + `teardownStarted: true` records. The phase-aware
	// recovery then re-runs the pinned teardown to completion, and that re-run is
	// idempotent ("an already-applied swap lands on the same values").
	if err := m.flipRuntimeSwapped(plan); err != nil {
		result, cerr := m.compensateStagedCommit(plan, prev, nil, err)
		unlock()
		return result, cerr
	}
	m.cfg.store.remove(host.Name)
	m.cfg.store.addReceipt(receiptKey, receipt)
	m.markMutating(host.Name)
	m.dropOutstandingTokens(host)
	unlock()
	// The reservation is deliberately NOT released here: the post-commit
	// teardown below (the manager's, through the gate-inheriting entry) runs
	// under it, and the deferred release fires last. The mutation mark still
	// fences the name across this window — it is what refuses a same-name
	// `add`, which checks its mark before any gate acquisition — while every
	// gate consumer is refused busy by the held reservation.
	if m.testOnlyParkPostCommit != nil {
		m.testOnlyParkPostCommit(host.Name)
	}

	var teardownErr error
	switch {
	case m.testOnlyTeardown != nil:
		if err := m.testOnlyTeardown(ctx, host.Name); err != nil {
			teardownErr = fmt.Errorf("remove host %q: %w", host.Name, err)
		}
	case m.cfg.manager != nil:
		if err := m.cfg.manager.RemoveHostUnderGate(host.Name, gateHolder); err != nil {
			teardownErr = fmt.Errorf("remove host %q: %w", host.Name, err)
		}
	default:
		if err := m.cfg.hosts.Remove(host.Name); err != nil {
			teardownErr = err
		}
	}

	unlockFinish := m.lockMutations()
	defer unlockFinish()
	m.unmarkMutating(host.Name)
	removedRow := hostEntryRow(host)
	removedRow.Removed = true
	if teardownErr != nil {
		// The commit point: the tombstone and the receipt are durable and the
		// planned teardown has run, so the failure is forward-repair only.
		remnant := newTeardownRemnant(hostRemnantKindRemove, "remove-host", host, receiptKey, m.nowTime())
		receipt.Row = hostReceiptRowFor(host)
		return m.teardownFailureArm(plan, hostMutationRemove, "remove-host", receipt, remnantID, remnant)
	}
	// The removal's derived state drops after receipt finalization and before
	// the shared hook fires, so a woken scheduler never observes the removed
	// host's source or threads.
	collision, err := m.finishMutation(plan, receipt, func() { m.dropHostDerivedState(host.Name) })
	if err != nil {
		return appwire.HostMutationResult{}, err
	}
	if collision != nil {
		return *collision, nil
	}
	return committedArm(hostMutationRemove, removedRow), nil
}

// dropOutstandingTokens drops the removed host's outstanding confirmation token
// row after the removal passed its point of no return. The row cannot be used:
// it names a registration that no longer exists. A failed drop is logged, and
// boot's host-removed pass drops the row again from the tombstone.
func (m *hubHostManager) dropOutstandingTokens(host hostreg.Host) {
	ops := m.opsStore()
	if ops == nil {
		return
	}
	row, ok := ops.OutstandingToken(host.Name)
	if !ok {
		return
	}
	if _, err := ops.ApplyStoreSync(hostops.StoreSyncIntent{
		Host:       host.Name,
		Generation: host.Generation,
		Values:     []string{row.Value},
	}); err != nil {
		m.logf("remove %q: outstanding confirmation tokens not dropped: %v", host.Name, err)
	}
}
