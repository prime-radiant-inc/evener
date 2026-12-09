package hub

import (
	"context"
	"errors"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/acpbridge"
)

// hubMutationStatus answers evener/mutation/status: which of the named client
// mutations the target already settled, so a reconnecting client settles them
// by id instead of resending attachment payloads.
//
// A live target answers from its own journal: the local daemon through the
// local source, or the owning host through its remote hub. A local session with
// no live owner — retired, closed, or saved with no daemon running — answers
// from its persisted journal without spawning a daemon, the same way a
// daemonless history read does. Unknown ids are omitted; a target that knows
// none of them still answers successfully with no receipts.
func hubMutationStatus(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
	if err := appwire.ValidateMutationStatusParams(params); err != nil {
		return appwire.MutationStatusResponse{}, err
	}
	source, srcErr := sourceForThread(sources, params.Ref, params.ThreadID)
	if srcErr == nil {
		status, ok := source.(appsource.MutationStatusSource)
		if ok {
			resp, callErr := status.MutationStatus(ctx, params)
			if callErr == nil {
				if resp.Receipts == nil {
					resp.Receipts = []appwire.MutationReceipt{}
				}
				return resp, nil
			}
			srcErr = callErr
		} else {
			srcErr = appwire.Unavailable("mutation status not available")
		}
		if !isDeadSessionError(srcErr) && !errors.Is(srcErr, appsource.ErrSourceNotFound) {
			return appwire.MutationStatusResponse{}, srcErr
		}
	}
	if entry, ok := savedEntryForRead(ctx, cfg, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID}); ok {
		var receipts []appwire.MutationReceipt
		if entry.StateDir != "" {
			acpReceipts, acpErr := acpbridge.ReadMutationStatus(entry.StateDir, entry.Row().Meta(), params.ClientMutationIDs)
			nativeReceipts, nativeErr := agent.ReadPersistedClientMutationStatus(entry.StateDir, entry.Row().ID, params.ClientMutationIDs)
			receipts = agent.MergeMutationReceipts(params.ClientMutationIDs, acpReceipts, nativeReceipts)
			if readErr := errors.Join(acpErr, nativeErr); readErr != nil && !allMutationIDsResolved(params.ClientMutationIDs, receipts) {
				return appwire.MutationStatusResponse{}, appwire.InternalError("read persisted mutation status: " + readErr.Error())
			}
		}
		if receipts == nil {
			receipts = []appwire.MutationReceipt{}
		}
		return appwire.MutationStatusResponse{Receipts: receipts}, nil
	}
	return appwire.MutationStatusResponse{}, srcErr
}

func allMutationIDsResolved(requested []string, receipts []appwire.MutationReceipt) bool {
	if len(requested) == 0 {
		return false
	}
	found := make(map[string]struct{}, len(receipts))
	for _, receipt := range receipts {
		found[receipt.ClientMutationID] = struct{}{}
	}
	for _, id := range requested {
		if _, ok := found[id]; !ok {
			return false
		}
	}
	return true
}
