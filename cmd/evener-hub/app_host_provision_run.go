package hub

// evener/host/provision/run (spec §8.1): the admission half of the durable
// provisioning run. It mirrors evener/host/deploy and evener/host/restart —
// dedup first, the remnant fence, the per-host gate with the under-gate
// registration and attachment re-checks, one atomic durable record, the gate
// holder publication, then a worker under the controller-lifetime context. The
// RPC answers as soon as the record exists; the caller polls
// evener/host/operations for the report.
//
// The worker body here is the controller-lifetime execution shell Task 9 grows
// the six-step execution from: it records `running`, runs whatever follows
// under the controller's context (never the RPC's), and settles `interrupted`
// when that context ended — preserving any report already flushed.

import (
	"context"
	"fmt"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
)

// Run implements evener/host/provision/run. Admission order is spec §8.1's:
// validate, resolve the live host, dedup, fence a remnant, take the gate,
// re-check the registration and the attached channel, write the durable
// record, publish the gate holder, and launch the worker.
func (p *hubHostProvisioner) Run(ctx context.Context, params appwire.HostProvisionRunParams) (appwire.HostProvisionRunResponse, error) {
	if err := guardControllerLocalHosts(ctx); err != nil {
		return appwire.HostProvisionRunResponse{}, err
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return appwire.HostProvisionRunResponse{}, appwire.InvalidParams("evener/host/provision/run needs a host name")
	}
	if err := validateClientOperationID(params.OperationID); err != nil {
		return appwire.HostProvisionRunResponse{}, err
	}
	if params.Generation == 0 || strings.TrimSpace(params.IncarnationID) == "" {
		return appwire.HostProvisionRunResponse{}, appwire.InvalidParams(
			"evener/host/provision/run needs the intended (generation, incarnationId) pair")
	}
	selections, err := validateProvisionSelections(params.Selections)
	if err != nil {
		return appwire.HostProvisionRunResponse{}, err
	}

	entry, ok := p.hosts.liveHost(name)
	if !ok {
		return appwire.HostProvisionRunResponse{}, appwire.InvalidParams(fmt.Sprintf("unknown host %q", name))
	}
	ops := p.hosts.opsStore()
	if ops == nil {
		return appwire.HostProvisionRunResponse{}, appwire.InternalError(
			"the host operation store is not configured, so no provisioning run can be recorded")
	}

	pair := hostops.OperationPair{Generation: entry.Generation, IncarnationID: entry.IncarnationID}
	intended := hostops.OperationPair{Generation: params.Generation, IncarnationID: params.IncarnationID}
	query := hostops.OperationDedupQuery{
		ClientOperationID: params.OperationID,
		Host:              entry.Name,
		Kind:              hostops.KindProvision,
		Current:           pair,
		Intended:          &intended,
	}

	// Dedup first: a lost-response replay returns the existing record with no
	// stale-pair check, no gate acquisition, and no second worker.
	record, hit, err := ops.LookupOperation(query)
	if err != nil {
		return appwire.HostProvisionRunResponse{}, operationRefusal(entry.Name, err)
	}
	if hit {
		return provisionRunResponse(record)
	}

	if remnantID := p.hosts.remnantOpen(entry.Name); remnantID != "" {
		return appwire.HostProvisionRunResponse{}, appwire.RemnantOpen(remnantID, fmt.Sprintf(
			"host %q has an open teardown remnant; resume it through teardown-retry before provisioning", entry.Name))
	}

	release, err := p.hosts.acquireHostGate(entry.Name, hostops.Holder{Kind: hostops.HolderOperation})
	if err != nil {
		return appwire.HostProvisionRunResponse{}, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			release()
		}
	}()

	// The under-gate re-checks: a mutation can legally commit between the
	// resolution above and this gate.
	if !p.hosts.cfg.hosts.SameRegistration(entry.Name, entry) {
		return appwire.HostProvisionRunResponse{}, appwire.StaleEntry(appwire.StaleEntryBindingGeneration, fmt.Sprintf(
			"host %q's registration moved while this run was being resolved; retry", entry.Name))
	}
	client, attached := p.hosts.attachedClient(entry)
	if !attached || client == nil {
		return appwire.HostProvisionRunResponse{}, hostDetachedRefusal(entry.Name)
	}
	if p.hosts.cfg.handshake != nil {
		if handshake, ok := p.hosts.cfg.handshake(entry.Name, client); ok && !handshake.Features.HostProvisionV1 {
			return appwire.HostProvisionRunResponse{}, appwire.Conflict(fmt.Sprintf(
				"host %q runs an older hub build that does not support provisioning; deploy the latest build to upgrade it before provisioning",
				entry.Name))
		}
	}
	if p.admin == nil {
		return appwire.HostProvisionRunResponse{}, appwire.InternalError(
			"the host admin controller is not configured, so the run cannot resolve its remote source")
	}
	if _, err := p.admin.remoteSourceFor(entry.Name); err != nil {
		return appwire.HostProvisionRunResponse{}, err
	}

	sequenceBefore := ops.Sequence()
	outcome, err := ops.Create(hostops.OperationCreateRequest{
		ClientOperationID: params.OperationID,
		Host:              entry.Name,
		Kind:              hostops.KindProvision,
		Pair:              pair,
		BootID:            p.hosts.cfg.bootID,
		SequenceBefore:    sequenceBefore,
		Dedup:             &query,
	})
	if err != nil && !hostops.RenameLanded(err) {
		return appwire.HostProvisionRunResponse{}, operationRefusal(entry.Name, err)
	}
	if err != nil {
		p.hosts.logf("host %q: provision operation %s's directory sync failed after its rename landed; the record is durable: %v",
			entry.Name, outcome.Record.ID, err)
	}
	if outcome.Replayed {
		// A concurrent call with this operation ID created the record while this
		// one waited for the gate: answer with that record and launch no worker.
		return provisionRunResponse(outcome.Record)
	}
	created := outcome.Record

	if err := p.hosts.cfg.gate.HoldAs(entry.Name, hostops.Holder{Kind: hostops.HolderOperation, OperationID: created.ID}); err != nil {
		p.hosts.logf("host %q: provision operation %s could not publish itself as the gate holder: %v",
			entry.Name, created.ID, err)
	}
	handedOff = true
	p.startProvisionWorker(provisionWork{
		record:     created,
		selections: selections,
		release:    release,
	})
	return provisionRunResponse(created)
}

// validateProvisionSelections normalizes a run's selection IDs and refuses an
// empty list, an empty ID, and a repeated ID. The IDs are the plan's opaque
// item identifiers; the run itself resolves what each names.
func validateProvisionSelections(selections []appwire.ProvisionSelection) ([]appwire.ProvisionSelection, error) {
	if len(selections) == 0 {
		return nil, appwire.InvalidParams("evener/host/provision/run needs at least one selected item")
	}
	seen := make(map[string]bool, len(selections))
	normalized := make([]appwire.ProvisionSelection, 0, len(selections))
	for _, selection := range selections {
		id := strings.TrimSpace(selection.ID)
		if id == "" {
			return nil, appwire.InvalidParams("evener/host/provision/run selections need non-empty item IDs")
		}
		if seen[id] {
			return nil, appwire.InvalidParams(fmt.Sprintf(
				"evener/host/provision/run selection %q names the same item twice", id))
		}
		seen[id] = true
		selection.ID = id
		normalized = append(normalized, selection)
	}
	return normalized, nil
}

// provisionRunResponse renders one durable record as the admission answer.
func provisionRunResponse(record hostops.Record) (appwire.HostProvisionRunResponse, error) {
	state, err := validOperationState(record.State)
	if err != nil {
		return appwire.HostProvisionRunResponse{}, appwire.InternalError(err.Error())
	}
	return appwire.HostProvisionRunResponse{
		ID:                record.ID,
		ClientOperationID: record.ClientOperationID,
		State:             state,
	}, nil
}

// provisionWork is what one run's worker carries from admission: the durable
// record, the normalized selections, and the gate release the worker owns.
// The worker releases it before writing the record's terminal state: the
// release must happen-before the write that makes the terminal record
// observable, or a client that polls the record to its terminal state and
// immediately starts the next run is refused with a spurious busy naming
// this operation.
type provisionWork struct {
	record     hostops.Record
	selections []appwire.ProvisionSelection
	release    func()
}

// startProvisionWorker launches the run's worker under the controller-lifetime
// context — never the RPC's — so a client disconnect cannot cancel a persisted
// run. Only the controller's shutdown cancels it: the worker then records
// `interrupted` (with the shutdown note) and releases the host's gate.
func (p *hubHostProvisioner) startProvisionWorker(work provisionWork) {
	ctx := p.hosts.operationContext()
	p.hosts.cfg.opsWG.Go(func() {
		p.runProvisionWork(ctx, work)
	})
}

// runProvisionWork executes one persisted provisioning run under the
// controller lifetime: the record moves `pending` to `running`, the six
// ordered steps execute, a shutdown settles the record `interrupted` without
// clearing any provision report already flushed, and the gate is released on
// every path — before the terminal state is written, so a client that observes
// a terminal record can never be refused busy by this run's teardown.
func (p *hubHostProvisioner) runProvisionWork(ctx context.Context, work provisionWork) {
	defer work.release()
	ops := p.hosts.opsStore()
	if ops == nil {
		p.hosts.logf("provision operation %s: the host operation store is not configured, so the run cannot settle", work.record.ID)
		return
	}
	if _, err := ops.Transition(work.record.ID, hostops.StateRunning, nil); err != nil {
		p.hosts.logf("provision operation %s: could not record it running: %v", work.record.ID, err)
		return
	}
	p.hosts.recordProgress(work.record.ID, fmt.Sprintf("%d selected items", len(work.selections)))
	if p.hosts.testOnlyProvisionWork != nil {
		p.hosts.testOnlyProvisionWork(ctx, work.record.ID)
		work.release()
		if ctx.Err() != nil {
			p.hosts.recordTerminal(work.record.ID, hostops.StateInterrupted, false, operationsShutdownNote)
			return
		}
		p.hosts.recordTerminal(work.record.ID, hostops.StateComplete, true, "Provisioned "+work.record.Host)
		return
	}
	p.executeProvisionWork(ctx, work)
}
