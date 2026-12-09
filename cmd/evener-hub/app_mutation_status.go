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
				receipts, mergeErr := mergePersistedNativeReceipts(ctx, cfg, params, resp.Receipts)
				if mergeErr != nil {
					return appwire.MutationStatusResponse{}, mergeErr
				}
				resp.Receipts = receipts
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
			acpReceipts, err := acpbridge.ReadMutationStatus(entry.StateDir, entry.Row().Meta(), params.ClientMutationIDs)
			if err != nil {
				return appwire.MutationStatusResponse{}, appwire.InternalError("read persisted mutation status: " + err.Error())
			}
			nativeReceipts, err := agent.ReadPersistedClientMutationStatus(entry.StateDir, entry.Row().ID, params.ClientMutationIDs)
			if err != nil {
				return appwire.MutationStatusResponse{}, appwire.InternalError("read persisted mutation status: " + err.Error())
			}
			receipts = agent.MergeMutationReceipts(params.ClientMutationIDs, acpReceipts, nativeReceipts)
		}
		if receipts == nil {
			receipts = []appwire.MutationReceipt{}
		}
		return appwire.MutationStatusResponse{Receipts: receipts}, nil
	}
	return appwire.MutationStatusResponse{}, srcErr
}

// mergePersistedNativeReceipts folds the native mutation snapshot into a live
// source's answer. A live owner journals the vendor turns it dispatched in
// acp.json and the headless human verbs in mutations/<id>.json; its own status
// function reads only the former. Without this merge a live opted-in ACP root
// answers successfully with no receipts for a note it just applied. The
// saved/fallback branch reads both stores for the same reason, with the same
// same-ID precedence and requested-order rules.
func mergePersistedNativeReceipts(ctx context.Context, cfg hubcore.WebConfig, params appwire.MutationStatusParams, live []appwire.MutationReceipt) ([]appwire.MutationReceipt, error) {
	entry, ok := savedEntryForRead(ctx, cfg, appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID})
	if !ok || entry.StateDir == "" {
		return live, nil
	}
	nativeReceipts, err := agent.ReadPersistedClientMutationStatus(entry.StateDir, entry.Row().ID, params.ClientMutationIDs)
	if err != nil {
		return nil, appwire.InternalError("read persisted mutation status: " + err.Error())
	}
	return agent.MergeMutationReceipts(params.ClientMutationIDs, live, nativeReceipts), nil
}
